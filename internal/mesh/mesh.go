// Package mesh embeds an Agent Mesh member (github.com/google/agentmesh/sdk/meshnet)
// inside the OpsMini binary and exposes this host as an operations A2A agent
// (a2a://opsmini.<host>).
//
// It exists only when OpsAnt hands an enrollment to the agent at registration
// time; a standalone OpsMini never constructs a Runtime, so nothing about the
// panel changes when the platform is not used.
package mesh

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/agentmesh/sdk/meshnet"
)

// Enrollment is the RegisterAck.mesh payload translated into plain Go values.
type Enrollment struct {
	Enabled         bool
	ControlPlaneURL string
	BootstrapToken  string
	ServiceName     string
	Labels          map[string]string
	CACertPEM       string
}

// Executor turns one inbound task into a reply. caller is the verified mesh
// identity description (peer id / principal), used for audit and prompting.
type Executor func(ctx context.Context, caller, prompt string) (string, error)

// Status is the panel-facing snapshot of the embedded member.
type Status struct {
	Running          bool   `json:"running"`
	Starting         bool   `json:"starting,omitempty"`
	Expected         bool   `json:"expected,omitempty"`
	Enrolled         bool   `json:"enrolled"`
	PeerID           string `json:"peer_id,omitempty"`
	ServiceName      string `json:"service_name,omitempty"`
	A2AURL           string `json:"a2a_url,omitempty"`
	MCPService       string `json:"mcp_service_name,omitempty"`
	MCPURL           string `json:"mcp_url,omitempty"`
	MCPError         string `json:"mcp_error,omitempty"`
	ControlPlaneURL  string `json:"control_plane_url,omitempty"`
	Routers          int    `json:"routers"`
	CredentialExpiry string `json:"credential_expiry,omitempty"`
	CredentialLapsed bool   `json:"credential_lapsed,omitempty"`
	Error            string `json:"error,omitempty"`
}

// MCPPublisher describes the panel's own MCP endpoint, published on the mesh
// as mcp://<service_name>-mcp. TargetURL is the Streamable HTTP endpoint
// (normally http://127.0.0.1:<port>/mcp), Token supplies the bearer token the
// MCP server requires, and Enabled reports whether publishing is allowed (the
// same "MCP Server" switch that gates the panel endpoint). When Token or
// Enabled is nil the corresponding check is skipped.
type MCPPublisher struct {
	TargetURL string
	Token     func() string
	Enabled   func() bool
}

// MCPServiceName is the mesh service name of the MCP endpoint derived from the
// A2A service name (one name cannot serve two service types on a mesh node, so
// the MCP service gets its own "-mcp" suffix).
func MCPServiceName(serviceName string) string {
	base := strings.TrimRight(strings.TrimSpace(serviceName), ".-")
	if base == "" {
		base = "opsmini"
	}
	return base + "-mcp"
}

// LocalPanelMCPURL returns the URL of the panel's /mcp endpoint as reachable
// from the same process, given the panel listen host and port.
func LocalPanelMCPURL(host string, port int) string {
	h := strings.TrimSpace(host)
	if h == "" || h == "0.0.0.0" || h == "::" || h == "[::]" {
		h = "127.0.0.1"
	}
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		h = "[" + h + "]"
	}
	return fmt.Sprintf("http://%s:%d/mcp", h, port)
}

// StateDirName is the directory under the panel data dir holding identity.key
// and credential.json (same layout as agentmesh-node, so state can be exported).
const StateDirName = "mesh"

// Runtime owns the embedded member's lifecycle. One instance per process; the
// service layer calls Apply on every enrollment and Stop on disconnect.
type Runtime struct {
	exec    Executor
	dataDir string

	// mcp describes the panel's MCP endpoint to publish. Zero value = do not
	// publish mcp:// (A2A only). Set via SetMCP at any time: before Apply it is
	// picked up on join, while running it triggers an in-place republication.
	mcp MCPPublisher
	// mcpSeq increments on every SetMCP so run() can tell the config changed
	// while it was joining and republish before going idle.
	mcpSeq uint64
	// repubMu serializes in-place MCP republications so two quick SetMCP calls
	// cannot race the same service name.
	repubMu sync.Mutex

	mu          sync.Mutex
	gen         int
	cancel      context.CancelFunc
	srv         *meshnet.Server
	ep          *meshnet.Endpoints
	mcpEp       *meshnet.MCPEndpoint
	serviceName string
	httpSrv     *http.Server
	starting    bool
	enr         Enrollment
	lastErr     string
	mcpErr      string
	// mcpRetry counts token-unavailable retries for the current member lifetime
	// (guarded by mu), bounded by mcpMaxTokenRetries.
	mcpRetry int
}

// MCP publication waits for a usable bearer token: the panel persists its MCP
// token lazily, and at startup the settings table can still be locked by seed
// goroutines, so Token() legitimately returns "" for a moment. Publishing with
// an empty token would register a service that answers every call with 401.
const (
	mcpRetryDelay      = 5 * time.Second
	mcpMaxTokenRetries = 12
)

// New creates a Runtime. dataDir is the panel data directory (the state lives
// in <dataDir>/mesh).
func New(dataDir string, exec Executor) *Runtime {
	return &Runtime{dataDir: dataDir, exec: exec}
}

// SetMCP configures the MCP endpoint to publish as mcp://<name>-mcp alongside
// the A2A service. Safe to call at any time: while the member is running the
// MCP publication is refreshed in place, so toggling the panel's MCP server
// or rotating its token takes effect without rejoining the mesh (A2A stays up).
func (r *Runtime) SetMCP(p MCPPublisher) {
	r.mu.Lock()
	r.mcp = p
	r.mcpSeq++
	running := r.srv != nil && r.serviceName != ""
	r.mu.Unlock()
	if running {
		go r.republishMCP()
	}
}

// republishMCP closes the current MCP endpoint (if any) and publishes a fresh
// one from the latest mcp config. Serialized by repubMu; a stopped or
// restarting member makes it a no-op (run picks the latest config on next join).
func (r *Runtime) republishMCP() {
	r.repubMu.Lock()
	defer r.repubMu.Unlock()

	r.mu.Lock()
	srv, serviceName, gen := r.srv, r.serviceName, r.gen
	old := r.mcpEp
	r.mcpEp = nil
	r.mcpErr = ""
	p := r.mcp
	r.mu.Unlock()

	if old != nil && old.Close != nil {
		_ = old.Close()
	}
	if srv == nil || serviceName == "" {
		return
	}
	name := MCPServiceName(serviceName)
	if strings.TrimSpace(p.TargetURL) == "" || (p.Enabled != nil && !p.Enabled()) {
		log.Printf("mesh: 面板 MCP Server 未启用，已停止发布 mcp://%s", name)
		return
	}
	tok := ""
	if p.Token != nil {
		tok = p.Token()
	}
	if tok == "" {
		r.mu.Lock()
		if r.gen == gen && r.srv == srv {
			r.mcpErr = "MCP Server 令牌暂不可用，稍后重试"
		}
		r.mu.Unlock()
		log.Printf("mesh: MCP Server 令牌暂不可用，跳过发布 mcp://%s（稍后重试）", name)
		r.scheduleMCPRetry()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ep, err := srv.ListenMCP(ctx, meshnet.MCPOptions{
		Name:        name,
		Description: "OpsMini MCP 工具集（" + hostnameOr(serviceName) + "）",
		TargetURL:   p.TargetURL,
		BearerToken: tok,
	})
	if err != nil {
		r.mu.Lock()
		if r.gen == gen && r.srv == srv {
			r.mcpErr = err.Error()
		}
		r.mu.Unlock()
		log.Printf("mesh: 重新发布 MCP 服务 mcp://%s 失败：%v", name, err)
		return
	}
	r.mu.Lock()
	if r.gen != gen || r.srv != srv {
		r.mu.Unlock()
		if ep.Close != nil {
			_ = ep.Close()
		}
		return
	}
	r.mcpEp = ep
	r.mcpErr = ""
	r.mcpRetry = 0
	r.mu.Unlock()
	log.Printf("mesh: republished MCP service mcp://%s", name)
}

// scheduleMCPRetry re-attempts MCP publication after a short delay when the
// bearer token was not ready yet. Bounded per member lifetime so a broken
// token source cannot spin forever; Stop/restart resets the counter.
func (r *Runtime) scheduleMCPRetry() {
	r.mu.Lock()
	if r.mcpRetry >= mcpMaxTokenRetries {
		r.mu.Unlock()
		return
	}
	r.mcpRetry++
	gen := r.gen
	r.mu.Unlock()
	time.AfterFunc(mcpRetryDelay, func() {
		r.mu.Lock()
		ok := r.gen == gen && r.srv != nil && r.serviceName != "" && r.mcpEp == nil
		r.mu.Unlock()
		if ok {
			go r.republishMCP()
		}
	})
}

// StateDir returns the directory holding identity.key / credential.json.
func (r *Runtime) StateDir() string { return filepath.Join(r.dataDir, StateDirName) }

// HasCredential reports whether a usable mesh credential is already persisted.
// The agent registration reports this as mesh_enrolled so OpsAnt does not mint
// a fresh bootstrap token on every reconnect.
func (r *Runtime) HasCredential() bool {
	st, err := os.Stat(filepath.Join(r.StateDir(), "credential.json"))
	return err == nil && st.Size() > 0
}

// DefaultServiceName yields the mesh service name for this host:
// opsmini.<hostname>, lowercased and restricted to the characters the mesh
// accepts in a service name.
func DefaultServiceName(hostname string) string {
	h := strings.ToLower(strings.TrimSpace(hostname))
	var b strings.Builder
	for _, c := range h {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteRune(c)
		case c == '.':
			b.WriteRune(c)
		}
	}
	h = strings.Trim(b.String(), ".-")
	if h == "" {
		h = "node"
	}
	return "opsmini." + h
}

// Apply starts (or restarts) the member from a fresh enrollment, or stops it
// when Enabled is false. It returns immediately; Up runs in the background so
// a slow or unreachable control plane never blocks registration or the panel.
func (r *Runtime) Apply(enr Enrollment) {
	if !enr.Enabled {
		r.Stop()
		return
	}

	r.mu.Lock()
	r.gen++
	gen := r.gen
	// Same settings and already running: keep the live member (a reconnect
	// re-delivers the same enrollment).
	if r.srv != nil && r.httpSrv != nil && sameEnrollment(r.enr, enr) {
		r.mu.Unlock()
		return
	}
	r.stopLocked()
	r.enr = enr
	r.starting = true
	r.lastErr = ""
	r.mu.Unlock()

	go r.run(gen, enr)
}

// Stop tears the member down and drops the enrollment. The credential/identity
// files are left in place: a restart resumes from them without a new token.
func (r *Runtime) Stop() {
	r.mu.Lock()
	r.gen++
	r.stopLocked()
	r.enr = Enrollment{}
	r.mu.Unlock()
}

// ClearState removes the persisted identity and credential (disconnect).
func (r *Runtime) ClearState() {
	dir := r.StateDir()
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("mesh: clear state %s: %v", dir, err)
	}
}

// stopLocked must be called with r.mu held.
func (r *Runtime) stopLocked() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	if r.httpSrv != nil {
		_ = r.httpSrv.Close()
		r.httpSrv = nil
	}
	if r.mcpEp != nil {
		if r.mcpEp.Close != nil {
			_ = r.mcpEp.Close()
		}
		r.mcpEp = nil
	}
	if r.ep != nil {
		if r.ep.Close != nil {
			_ = r.ep.Close()
		}
		r.ep = nil
	}
	if r.srv != nil {
		_ = r.srv.Close()
		r.srv = nil
	}
	r.serviceName = ""
	r.starting = false
	r.mcpErr = ""
	r.mcpRetry = 0
}

func sameEnrollment(a, b Enrollment) bool {
	if a.ControlPlaneURL != b.ControlPlaneURL || a.ServiceName != b.ServiceName ||
		a.CACertPEM != b.CACertPEM || len(a.Labels) != len(b.Labels) {
		return false
	}
	for k, v := range a.Labels {
		if b.Labels[k] != v {
			return false
		}
	}
	return true
}

// run performs Up + ListenA2A for generation gen.
func (r *Runtime) run(gen int, enr Enrollment) {
	stateDir := r.StateDir()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		r.fail(gen, fmt.Errorf("创建 Mesh 状态目录 %s 失败：%w", stateDir, err))
		return
	}

	caPath := filepath.Join(stateDir, "ca.pem")
	if strings.TrimSpace(enr.CACertPEM) != "" {
		if err := os.WriteFile(caPath, []byte(enr.CACertPEM), 0o600); err != nil {
			r.fail(gen, fmt.Errorf("写入 Mesh CA 证书失败：%w", err))
			return
		}
	} else {
		_ = os.Remove(caPath)
		caPath = ""
	}

	serviceName := enr.ServiceName
	if serviceName == "" {
		host, _ := os.Hostname()
		serviceName = DefaultServiceName(host)
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Existing credential: skip the bootstrap token entirely, resume from state.
	token := enr.BootstrapToken
	if r.HasCredential() {
		token = ""
	}

	serv := &meshnet.Server{
		StateDir:        stateDir,
		ControlPlaneURL: enr.ControlPlaneURL,
		BootstrapToken:  token,
		CACertPath:      caPath,
		Labels:          enr.Labels,
		// Plain http:// is only accepted for a loopback control plane (local
		// development). A remote control plane must be https — it is the trust root.
		AllowInsecure: isLoopbackHTTP(enr.ControlPlaneURL),
	}

	if status, err := serv.Up(ctx); err != nil {
		cancel()
		r.fail(gen, fmt.Errorf("加入 Agent Mesh 失败：%w", err))
		return
	} else {
		log.Printf("mesh: joined control plane %s as peer %s", enr.ControlPlaneURL, status.PeerID)
	}

	ep, err := serv.ListenA2A(ctx, meshnet.A2AOptions{
		Name:        serviceName,
		Description: "OpsMini 主机运维 Agent（" + hostnameOr(serviceName) + "）",
	})
	if err != nil {
		cancel()
		_ = serv.Close()
		r.fail(gen, fmt.Errorf("发布 A2A 服务 %s 失败：%w", serviceName, err))
		return
	}

	// MCP（mcp://<service>-mcp）：把面板自己的 /mcp 端点发布到网格，调用方经
	// 网格原生 MCP 流或 HTTP 路由到达，由本机 MCP Server 原有鉴权与风险策略处理
	// （高危工具默认不暴露）。附加能力：未启用或发布失败不影响 A2A，原因记入状态。
	var mcpEP *meshnet.MCPEndpoint
	mcpErrMsg := ""
	retryMCP := false
	r.mu.Lock()
	mcpPub := r.mcp
	mcpSeq := r.mcpSeq
	r.mu.Unlock()
	if strings.TrimSpace(mcpPub.TargetURL) != "" {
		if mcpPub.Enabled != nil && !mcpPub.Enabled() {
			log.Printf("mesh: 面板 MCP Server 未启用，跳过发布 mcp://%s", MCPServiceName(serviceName))
		} else {
			tok := ""
			if mcpPub.Token != nil {
				tok = mcpPub.Token()
			}
			mcpName := MCPServiceName(serviceName)
			if tok == "" {
				// 面板 MCP 令牌是懒生成的；启动期设置表可能正被占用。
				// 用空令牌发布只会得到一个始终 401 的服务，留给重试。
				mcpErrMsg = "MCP Server 令牌暂不可用，稍后重试"
				retryMCP = true
				log.Printf("mesh: MCP Server 令牌暂不可用，跳过发布 mcp://%s（稍后重试）", mcpName)
			} else {
				pubEP, mErr := serv.ListenMCP(ctx, meshnet.MCPOptions{
					Name:        mcpName,
					Description: "OpsMini MCP 工具集（" + hostnameOr(serviceName) + "）",
					TargetURL:   mcpPub.TargetURL,
					BearerToken: tok,
				})
				if mErr != nil {
					mcpErrMsg = mErr.Error()
					log.Printf("mesh: 发布 MCP 服务 mcp://%s 失败：%v", mcpName, mErr)
				} else {
					mcpEP = pubEP
					log.Printf("mesh: published MCP service mcp://%s", mcpName)
				}
			}
		}
	}

	mux := r.handler(serv, ep, serviceName)
	httpSrv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	// Generation check: a Stop/restart may have happened while Up was running.
	r.mu.Lock()
	if r.gen != gen {
		r.mu.Unlock()
		cancel()
		if mcpEP != nil && mcpEP.Close != nil {
			_ = mcpEP.Close()
		}
		if ep.Close != nil {
			_ = ep.Close()
		}
		_ = serv.Close()
		return
	}
	r.srv = serv
	r.ep = ep
	r.mcpEp = mcpEP
	r.serviceName = serviceName
	r.mcpErr = mcpErrMsg
	if mcpEP != nil {
		r.mcpRetry = 0
	}
	r.httpSrv = httpSrv
	r.cancel = cancel
	r.starting = false
	r.lastErr = ""
	// SetMCP may have run while we were joining (it saw srv == nil and left the
	// republication to us); re-publish MCP with the latest config in that case.
	needRepublish := r.mcpSeq != mcpSeq
	r.mu.Unlock()

	if retryMCP {
		r.scheduleMCPRetry()
	}
	if needRepublish {
		go r.republishMCP()
	}

	go func() {
		if err := httpSrv.Serve(ep.PrivateListener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Printf("mesh: A2A listener stopped: %v", err)
		}
	}()
}

func hostnameOr(serviceName string) string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return serviceName
	}
	return h
}

func (r *Runtime) fail(gen int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	r.starting = false
	r.lastErr = err.Error()
	log.Printf("mesh: %v", err)
}

// handler builds the A2A HTTP handler served on the private mesh listener.
func (r *Runtime) handler(serv *meshnet.Server, ep *meshnet.Endpoints, serviceName string) http.Handler {
	exec := a2asrv.AgentExecutorFunc(func(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			prompt := ""
			if ec.Message != nil && len(ec.Message.Parts) > 0 {
				prompt = ec.Message.Parts[0].Text()
			}
			caller := callerFrom(ctx)
			reply, err := r.invoke(ctx, caller, prompt)
			if err != nil {
				// A2A reports task errors as an agent message; it must not
				// surface as an empty internal error.
				reply = "任务执行失败：" + err.Error()
			}
			yield(a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, a2a.NewTextPart(reply)), nil)
		}
	})

	card := &a2a.AgentCard{
		Name:        serviceName,
		Description: "OpsMini 主机运维 Agent：通过任务委托在本机执行 AI 运维操作（诊断、清理、服务与安全管理）",
		Version:     "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{{
			URL:             ep.PrivateURL.String() + "/invoke",
			ProtocolBinding: a2a.TransportProtocolJSONRPC,
			ProtocolVersion: "1.0",
		}},
	}

	rpc := a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(exec))
	mux := http.NewServeMux()
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/invoke", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if ci, ok := serv.WhoIs(req.RemoteAddr); ok && ci != nil {
			req = req.WithContext(withCaller(req.Context(), ci))
		}
		rpc.ServeHTTP(w, req)
	}))
	return mux
}

// remoteTaskTimeout caps one delegated task. The caller normally sets its own
// deadline (opsmini-server uses 120s), but a task arriving from any other mesh
// member must not be able to hold the local AI Agent loop open indefinitely.
// Var rather than const so tests can shorten it.
var remoteTaskTimeout = 5 * time.Minute

// invoke runs one task through the panel's AI Agent executor.
func (r *Runtime) invoke(ctx context.Context, caller, prompt string) (string, error) {
	if r.exec == nil {
		return "", errors.New("本机 AI Agent 未接入 Mesh 执行器")
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "", errors.New("任务内容为空")
	}
	// 服务端自身的时长上限：调用方取消/超时也通过 ctx 传入，两者取先到者。
	ctx, cancel := context.WithTimeout(ctx, remoteTaskTimeout)
	defer cancel()
	reply, err := r.exec(ctx, caller, prompt)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("远端任务执行超时（超过 %s）", remoteTaskTimeout)
	}
	return reply, err
}

// Status returns the current snapshot. Live fields (routers, expiry, lapse)
// come from meshnet so they do not go stale between events.
func (r *Runtime) Status() Status {
	r.mu.Lock()
	st := Status{
		Starting:        r.starting,
		Expected:        r.enr.Enabled,
		ServiceName:     r.enr.ServiceName,
		ControlPlaneURL: r.enr.ControlPlaneURL,
		Error:           r.lastErr,
	}
	srv := r.srv
	ep := r.ep
	mcpEp := r.mcpEp
	st.MCPError = r.mcpErr
	if r.cancel != nil {
		st.Running = true
	}
	r.mu.Unlock()

	if mcpEp != nil {
		st.MCPService = mcpEp.Name
		if mcpEp.PrivateURL != nil {
			st.MCPURL = mcpEp.PrivateURL.String()
		}
	}
	if srv != nil {
		ns := srv.Status()
		st.PeerID = ns.PeerID
		st.Routers = len(ns.AttachedRouters)
		st.CredentialLapsed = ns.CredentialLapsed
		if !ns.ExpireTime.IsZero() {
			st.CredentialExpiry = ns.ExpireTime.Format(time.RFC3339)
		}
	}
	if ep != nil && ep.PrivateURL != nil {
		st.A2AURL = ep.PrivateURL.String()
	}
	st.Enrolled = r.HasCredential()
	return st
}

// ---- caller identity in context -------------------------------------------

type callerKey struct{}

func withCaller(ctx context.Context, c *meshnet.CallerInfo) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

func callerFrom(ctx context.Context) string {
	v, _ := ctx.Value(callerKey{}).(*meshnet.CallerInfo)
	if v == nil {
		return "mesh:unknown"
	}
	parts := []string{}
	if v.PeerID != "" {
		parts = append(parts, "peer="+v.PeerID)
	}
	if v.Principal != "" {
		parts = append(parts, "principal="+v.Principal)
	}
	if len(v.Roles) > 0 {
		parts = append(parts, "roles="+strings.Join(v.Roles, ","))
	}
	if v.Task != "" {
		parts = append(parts, "task="+v.Task)
	}
	if len(parts) == 0 {
		return "mesh:unknown"
	}
	return "mesh:" + strings.Join(parts, " ")
}

// isLoopbackHTTP reports whether rawURL is an http:// URL pointing at loopback.
func isLoopbackHTTP(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
