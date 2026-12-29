// Package agent implements the OpsMini Agent gRPC client.
//
// The Agent (this process) actively dials an OpsAnt "OpsMini Server" over a
// single gRPC bidirectional stream: it registers itself, sends periodic
// heartbeats, receives Execute / PushFile tasks, executes them, and reports
// results back. It reconnects with exponential backoff on failure.
//
// This is an OPTIONAL capability. It is enabled only when configured
// (agent.server_addr + agent.token) and runs independently of the standalone
// single-host panel, which continues to work exactly as before.
package agent

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"github.com/opsmini/opsmini/internal/platform/shell"

	agentpb "github.com/opsmini/opsmini/internal/agent/pb"
)

// Config holds the Agent connection configuration.
type Config struct {
	ServerAddr  string        // OpsMini Server address (host:port)
	Token       string        // authentication token
	PanelPort   int32         // 面板 Web 端口（上报给 Server，用于 OpsAnt 免认证跳转）
	Heartbeat   time.Duration // heartbeat interval (default 30s)
	RetryMin    time.Duration // min reconnect backoff (default 1s)
	RetryMax    time.Duration // max reconnect backoff (default 30s)
	ExecTimeout time.Duration // default command/script timeout (default 300s)
}

// withDefaults fills zero-valued durations with sane defaults.
func (c Config) withDefaults() Config {
	if c.Heartbeat <= 0 {
		c.Heartbeat = 30 * time.Second
	}
	if c.RetryMin <= 0 {
		c.RetryMin = time.Second
	}
	if c.RetryMax <= 0 {
		c.RetryMax = 30 * time.Second
	}
	if c.ExecTimeout <= 0 {
		c.ExecTimeout = 300 * time.Second
	}
	return c
}

// Client is the Agent gRPC client. Run blocks until ctx is cancelled.
type Client struct {
	cfg        Config
	hostname   string
	version    string
	panelPort  int32
	instanceID string // 面板实例 ID（本机持久化），注册时上报，用于主机名/IP 重复时区分主机
	agentID    string // Server 回执的 Agent ID
	// ctrl holds the subsystems that platform tasks act on (plugin manager).
	// Nil means the feature is not wired.
	ctrl controls
	// onState reports link state changes: nil after a successful registration,
	// the error otherwise. Without it the reconnect loop is entirely silent —
	// the settings page says "运行中" while the agent retries forever.
	onState func(error)
	// meshEnrolled reports whether a usable Agent Mesh credential is already
	// persisted locally. It is sent as Register.mesh_enrolled so OpsAnt only
	// mints a bootstrap token when one is actually needed.
	meshEnrolled func() bool
	// onMesh receives the Agent Mesh enrollment carried by RegisterAck.mesh.
	// Nil when the server predates mesh support (or no mesh is configured).
	onMesh func(*MeshConfig)
	// settings is the panel's settings store used to persist pushed AI config.
	// Nil means this Agent does not advertise config_capable (pre-v1.6.1 behaviour).
	settings SettingStore
}

// New creates an Agent client. hostname is usually os.Hostname(); version is the build
// version; instanceID is the panel's persisted instance ID (opsmini-xxxxxxxxxxxx).
func New(cfg Config, hostname, version, instanceID string) *Client {
	return &Client{
		cfg:        cfg.withDefaults(),
		hostname:   hostname,
		version:    version,
		panelPort:  cfg.PanelPort,
		instanceID: instanceID,
	}
}

// SetStateHandler registers a callback invoked on every link state change
// (nil = registered, non-nil = failure). Set it before Run.
func (c *Client) SetStateHandler(fn func(error)) { c.onState = fn }

// SetMeshWiring registers the mesh enrollment hooks. enrolled reports whether a
// credential exists; onMesh is called whenever a RegisterAck carries mesh config.
func (c *Client) SetMeshWiring(enrolled func() bool, onMesh func(*MeshConfig)) {
	c.meshEnrolled = enrolled
	c.onMesh = onMesh
}

// SetSettings wires the panel settings store. Without it the Agent does not
// advertise config_capable and OpsAnt will not push AI config to it.
func (c *Client) SetSettings(s SettingStore) { c.settings = s }

// Run connects and reconnects until ctx is cancelled. Safe to call once per process.
func (c *Client) Run(ctx context.Context) {
	backoff := c.cfg.RetryMin
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		log.Printf("agent: disconnected from %s: %v (retry in %s)", c.cfg.ServerAddr, err, backoff)
		if c.onState != nil {
			c.onState(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > c.cfg.RetryMax {
			backoff = c.cfg.RetryMax
		}
	}
}

// connect performs a single dial + register + receive loop; returns when the stream breaks.
func (c *Client) connect(ctx context.Context) error {
	conn, err := grpc.NewClient(c.cfg.ServerAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	if err != nil {
		return err
	}
	defer conn.Close()

	stream, err := agentpb.NewAgentServiceClient(conn).Stream(ctx)
	if err != nil {
		return err
	}

	// Register first. mesh_capable tells OpsAnt this Agent understands
	// RegisterAck.mesh; mesh_enrolled avoids minting a token we will not use.
	enrolled := false
	if c.meshEnrolled != nil {
		enrolled = c.meshEnrolled()
	}
	if err := stream.Send(&agentpb.AgentMessage{Payload: &agentpb.AgentMessage_Register{
		Register: &agentpb.Register{
			Token:           c.cfg.Token,
			Hostname:        c.hostname,
			Version:         c.version,
			Os:              runtime.GOOS,
			Arch:            runtime.GOARCH,
			PanelPort:       c.panelPort,
			AgentId:         c.instanceID,
			MeshCapable:     true,
			MeshEnrolled:    enrolled,
			ConfigCapable:   c.settings != nil,
			ExporterCapable: c.settings != nil,
			// v1.6.3: this binary implements UpgradeTask on every supported
			// platform, so it always advertises self-upgrade capability.
			UpgradeCapable: true,
			AdvertiseAddrs: c.advertiseAddrs(),
		},
	}}); err != nil {
		return err
	}

	// Await RegisterAck.
	ackMsg, err := stream.Recv()
	if err != nil {
		return err
	}
	ack := ackMsg.GetRegisterAck()
	if ack == nil {
		return fmt.Errorf("expected RegisterAck, got %T", ackMsg.Payload)
	}
	if !ack.Ok {
		return fmt.Errorf("registration rejected: %s", ack.Message)
	}
	c.agentID = ack.AgentId
	log.Printf("agent: registered with %s as agent_id=%s", c.cfg.ServerAddr, ack.AgentId)
	if c.onState != nil {
		c.onState(nil)
	}
	// OpsAnt may deliver a mesh enrollment with the ack. The handler only starts
	// the embedded member in the background, but run it in its own goroutine so
	// a slow handler can never stall the gRPC receive loop.
	if mc := meshFromPB(ack.GetMesh()); mc != nil {
		if c.onMesh != nil {
			go c.onMesh(mc)
		}
	}

	// Single writer goroutine: all sends (heartbeat / result / file ack) go through sendCh,
	// so only one goroutine ever calls stream.Send (gRPC streams are not safe for concurrent Send).
	sendCh := make(chan *agentpb.AgentMessage, 32)
	sendDone := make(chan struct{})
	go func() {
		defer close(sendDone)
		ticker := time.NewTicker(c.cfg.Heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := stream.Send(&agentpb.AgentMessage{Payload: &agentpb.AgentMessage_Heartbeat{
					Heartbeat: &agentpb.Heartbeat{AgentId: ack.AgentId, Timestamp: time.Now().Unix()},
				}}); err != nil {
					return
				}
			case m := <-sendCh:
				if err := stream.Send(m); err != nil {
					return
				}
			}
		}
	}()

	// A capable Agent inherits the current global AI config on registration.
	// sendCh already exists here, so the ConfigAck can flow back immediately.
	if inherited := ack.GetAiConfig(); inherited != nil {
		c.sendConfigAck(inherited, sendCh)
	}
	// 纳管即默认开启认证：注册/重连时继承本节点已有的采集凭据。
	if inherited := ack.GetExporterConfig(); inherited != nil {
		c.sendExporterAck(inherited, sendCh)
	}

	// Receive loop: dispatch tasks to worker goroutines; results flow back via sendCh.
	for {
		msg, err := stream.Recv()
		if err != nil {
			<-sendDone
			return err
		}
		switch p := msg.Payload.(type) {
		case *agentpb.ServerMessage_Execute:
			go c.handleExecute(ctx, p.Execute, sendCh)
		case *agentpb.ServerMessage_PushFile:
			go c.handlePushFile(ctx, p.PushFile, sendCh)
		case *agentpb.ServerMessage_PullFile:
			go c.handlePullFile(ctx, p.PullFile, sendCh)
		case *agentpb.ServerMessage_PluginTask:
			go c.handlePluginTask(ctx, p.PluginTask, sendCh)
		case *agentpb.ServerMessage_ApplyConfig:
			go c.sendConfigAck(p.ApplyConfig.GetConfig(), sendCh)
		case *agentpb.ServerMessage_ApplyExporterConfig:
			go c.sendExporterAck(p.ApplyExporterConfig.GetConfig(), sendCh)
		case *agentpb.ServerMessage_UpgradeTask:
			go c.handleUpgradeTask(ctx, p.UpgradeTask, sendCh)
		case *agentpb.ServerMessage_Ping:
			sendCh <- &agentpb.AgentMessage{Payload: &agentpb.AgentMessage_Heartbeat{
				Heartbeat: &agentpb.Heartbeat{AgentId: ack.AgentId, Timestamp: time.Now().Unix()},
			}}
		}
	}
}

// handleExecute runs an Execute task and reports a TaskResult.
func (c *Client) handleExecute(ctx context.Context, t *agentpb.ExecuteTask, sendCh chan<- *agentpb.AgentMessage) {
	result := c.execute(ctx, t)
	sendCh <- &agentpb.AgentMessage{Payload: &agentpb.AgentMessage_Result{Result: result}}
}

// execute performs a command or script task and builds a TaskResult.
func (c *Client) execute(ctx context.Context, t *agentpb.ExecuteTask) *agentpb.TaskResult {
	result := &agentpb.TaskResult{JobId: t.JobId}

	timeout := c.cfg.ExecTimeout
	if t.Timeout > 0 {
		timeout = time.Duration(t.Timeout) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	switch kind := t.Kind.(type) {
	case *agentpb.ExecuteTask_Command:
		cmd = shell.Command(ctx, kind.Command.Command)
	case *agentpb.ExecuteTask_Script:
		script := kind.Script.Script
		// The language names the intent ("shell"), not the interpreter, so the
		// same task runs natively on whatever host it lands on.
		language := shell.NormalizeLanguage(kind.Script.Language)
		if err := shell.Validate(language); err != nil {
			result.Status = "failed"
			result.Stderr = err.Error()
			return result
		}
		tmp, err := os.CreateTemp("", "opsmini-agent-*"+shell.ExtFor(language))
		if err != nil {
			result.Status = "failed"
			result.Stderr = "create temp file: " + err.Error()
			return result
		}
		tmpPath := tmp.Name()
		defer os.Remove(tmpPath)
		if _, err := tmp.WriteString(script); err != nil {
			tmp.Close()
			result.Status = "failed"
			result.Stderr = "write temp file: " + err.Error()
			return result
		}
		tmp.Close()
		cmd = shell.Script(ctx, language, tmpPath)
	default:
		result.Status = "failed"
		result.Stderr = "execute task has no command or script"
		return result
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	runErr := cmd.Run()
	result.DurationMs = time.Since(start).Milliseconds()

	result.Stdout = stdout.String()
	result.Stderr = stderr.String()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		result.Status = "timeout"
		result.ExitCode = -1
	case runErr == nil:
		result.Status = "success"
		result.ExitCode = 0
	default:
		result.Status = "failed"
		if ee, ok := runErr.(*exec.ExitError); ok {
			result.ExitCode = int32(ee.ExitCode())
		} else {
			result.ExitCode = -1
			result.Stderr += runErr.Error()
		}
	}
	return result
}

// handlePushFile receives file chunks for a PushFile task and reports a FileChunkAck.
func (c *Client) handlePushFile(ctx context.Context, t *agentpb.PushFileTask, sendCh chan<- *agentpb.AgentMessage) {
	ack := c.receiveFile(ctx, t)
	sendCh <- &agentpb.AgentMessage{Payload: &agentpb.AgentMessage_FileAck{FileAck: ack}}
}

// receiveFile writes chunk data to the target path and returns an ack.
// The last chunk triggers an MD5 verification before the ack is reported.
func (c *Client) receiveFile(ctx context.Context, t *agentpb.PushFileTask) *agentpb.FileChunkAck {
	ack := &agentpb.FileChunkAck{JobId: t.JobId}

	if t.Path == "" || !filepath.IsAbs(t.Path) {
		ack.Error = "invalid absolute path: " + t.Path
		return ack
	}

	// 目标路径解析：若 path 是已存在的目录，则把文件放入该目录并保留原文件名；
	// 否则视为文件路径（重命名）。
	targetPath := t.Path
	if st, err := os.Stat(t.Path); err == nil && st.IsDir() {
		if t.Filename == "" {
			ack.Error = "target is a directory but no filename provided"
			return ack
		}
		targetPath = filepath.Join(t.Path, t.Filename)
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		ack.Error = "mkdir: " + err.Error()
		return ack
	}

	// Write (append) this chunk at the given offset for resumable transfer.
	f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		ack.Error = "open: " + err.Error()
		return ack
	}
	defer f.Close()
	if _, err := f.WriteAt(t.Chunk, t.Offset); err != nil {
		ack.Error = "write: " + err.Error()
		return ack
	}
	ack.Received = t.Offset + int64(len(t.Chunk))

	// Last chunk: verify size + md5, then apply mode.
	if t.Last {
		if st, err := os.Stat(targetPath); err == nil && t.Size > 0 && st.Size() != t.Size {
			ack.Error = fmt.Sprintf("size mismatch: want %d got %d", t.Size, st.Size())
			return ack
		}
		if t.Md5 != "" {
			data, err := os.ReadFile(targetPath)
			if err != nil {
				ack.Error = "read for md5: " + err.Error()
				return ack
			}
			sum := md5.Sum(data)
			if hex.EncodeToString(sum[:]) != t.Md5 {
				ack.Error = "md5 mismatch"
				return ack
			}
		}
		ack.Md5 = t.Md5
		if t.Mode != "" {
			if m, err := strconv.ParseUint(t.Mode, 8, 32); err == nil {
				_ = os.Chmod(targetPath, os.FileMode(m))
			}
		}
	}
	return ack
}

// chunkSize is the fixed chunk size for file transfer (64 KiB).
const chunkSize = 64 * 1024

// handlePullFile responds to a file-pull request by uploading the file in chunks.
func (c *Client) handlePullFile(ctx context.Context, t *agentpb.PullFileTask, sendCh chan<- *agentpb.AgentMessage) {
	send := func(d *agentpb.FileChunkData) {
		sendCh <- &agentpb.AgentMessage{Payload: &agentpb.AgentMessage_FileData{FileData: d}}
	}
	fail := func(jobID, path, msg string) {
		send(&agentpb.FileChunkData{JobId: jobID, Path: path, Error: msg})
	}

	f, err := os.Open(t.Path)
	if err != nil {
		fail(t.JobId, t.Path, err.Error())
		return
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		fail(t.JobId, t.Path, err.Error())
		return
	}
	total := st.Size()

	sum := md5.New()
	buf := make([]byte, chunkSize)
	var offset int64
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = sum.Write(buf[:n])
			offset += int64(n)
			last := offset >= total // offset reaching total means the final chunk
			d := &agentpb.FileChunkData{
				JobId:  t.JobId,
				Path:   t.Path,
				Offset: offset - int64(n),
				Chunk:  buf[:n],
				Size:   total,
				Last:   last,
			}
			if last {
				d.Md5 = hex.EncodeToString(sum.Sum(nil))
			}
			send(d)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			fail(t.JobId, t.Path, readErr.Error())
			return
		}
	}
}
