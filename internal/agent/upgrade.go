// Package agent: OpsMini self-upgrade (v1.6.3).
//
// OpsAnt only pushes a package URL and its sha256 over the gRPC stream; the
// Agent pulls the binary itself so a ~90MB artefact never occupies the task
// channel. Replacing the running executable necessarily breaks the connection,
// so UpgradeAck messages are *phase progress only*: the authoritative success
// signal is the version reported by Register after the reconnect.
//
// A marker file next to the executable survives the restart. The new process
// starts a watchdog: if it fails to register before the deadline, it restores
// the backup binary and restarts again, so a bad package can never leave a node
// offline with no way back.
package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	agentpb "github.com/opsmini/opsmini/internal/agent/pb"
)

const (
	upgradeMarkName        = "upgrade.pending.json"
	defaultRestartTimeout  = 120 * time.Second
	upgradeAckFlush        = 300 * time.Millisecond
	maxUpgradeBackups      = 3
	upgradePubKeyEnv       = "OPSMINI_UPGRADE_PUBKEY"
	upgradePubKeyFile      = "upgrade.pub"
	upgradeRestartExitCode = 70
)

// upgradeMark is the hand-off between the old process and the restarted one.
type upgradeMark struct {
	JobID          string `json:"job_id"`
	TargetVersion  string `json:"target_version"`
	Backup         string `json:"backup"`
	Exe            string `json:"exe"`
	RestartTimeout int    `json:"restart_timeout"`
	StartedAt      int64  `json:"started_at"`
	Phase          string `json:"phase"` // installed | rolled_back
}

func executablePath() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

func markPath(exe string) string {
	return filepath.Join(filepath.Dir(exe), upgradeMarkName)
}

func readUpgradeMark(exe string) (*upgradeMark, error) {
	data, err := os.ReadFile(markPath(exe))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m upgradeMark
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("升级标记损坏：%w", err)
	}
	return &m, nil
}

func writeUpgradeMark(exe string, m *upgradeMark) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(markPath(exe), data, 0600)
}

func clearUpgradeMark(exe string) {
	if err := os.Remove(markPath(exe)); err != nil && !os.IsNotExist(err) {
		log.Printf("upgrade: 清理升级标记失败：%v", err)
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// pruneBackups keeps the most recent few backups so repeated upgrades do not
// fill the install directory with ~90MB files.
func pruneBackups(exe string) {
	dir, base := filepath.Dir(exe), filepath.Base(exe)
	ext := filepath.Ext(base)
	prefix := "opsmini.bak."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.HasPrefix(n, prefix) && strings.HasSuffix(n, ext) {
			names = append(names, n)
		}
	}
	if len(names) <= maxUpgradeBackups {
		return
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, n := range names[maxUpgradeBackups:] {
		_ = os.Remove(filepath.Join(dir, n))
	}
}

// verifyUpgradeSignature is optional: when no ed25519 public key is configured
// (env var or upgrade.pub next to the executable) the sha256 check stands alone.
// Once a key is configured, an upgrade without a valid signature is refused.
func verifyUpgradeSignature(exe, digestHex, sigB64 string) error {
	keyB64 := strings.TrimSpace(os.Getenv(upgradePubKeyEnv))
	if keyB64 == "" {
		if data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), upgradePubKeyFile)); err == nil {
			keyB64 = strings.TrimSpace(string(data))
		}
	}
	if keyB64 == "" {
		return nil
	}
	pub, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("升级公钥配置无效")
	}
	if strings.TrimSpace(sigB64) == "" {
		return fmt.Errorf("已配置升级公钥，但任务未携带签名")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil {
		return fmt.Errorf("升级签名格式无效：%w", err)
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), []byte(strings.ToLower(digestHex)), sig) {
		return fmt.Errorf("升级包签名校验失败")
	}
	return nil
}

// handleUpgradeTask downloads, verifies, installs and restarts. It runs in its
// own goroutine like every other task handler, so a slow download never stalls
// the gRPC receive loop.
func (c *Client) handleUpgradeTask(ctx context.Context, t *agentpb.UpgradeTask, sendCh chan<- *agentpb.AgentMessage) {
	base := agentpb.UpgradeAck{
		JobId:         t.GetJobId(),
		OldVersion:    c.version,
		TargetVersion: t.GetTargetVersion(),
	}
	send := func(phase string, ok bool, errMsg, digest string) {
		a := base
		a.Phase, a.Ok, a.Error, a.PackageSha256 = phase, ok, errMsg, digest
		sendCh <- &agentpb.AgentMessage{Payload: &agentpb.AgentMessage_UpgradeAck{UpgradeAck: &a}}
	}
	fail := func(phase string, err error) {
		log.Printf("upgrade: %s 失败（job=%s）: %v", phase, t.GetJobId(), err)
		send(phase, false, err.Error(), "")
	}

	digest := strings.ToLower(strings.TrimSpace(t.GetSha256()))
	if digest == "" || t.GetTargetVersion() == "" || t.GetSourceUrl() == "" {
		fail("downloaded", fmt.Errorf("升级任务缺少 sha256 / target_version / source_url"))
		return
	}
	if sameVersion(c.version, t.GetTargetVersion()) {
		send("skipped", true, "已是目标版本", "")
		return
	}
	exe, err := executablePath()
	if err != nil {
		fail("downloaded", err)
		return
	}

	pkg, err := fetchPackage(ctx, t.GetSourceUrl(), digest,
		"opsmini-upgrade-*"+filepath.Ext(exe), true)
	if err != nil {
		fail("downloaded", err)
		return
	}
	defer os.Remove(pkg)
	send("downloaded", true, "", digest)

	if err := verifyUpgradeSignature(exe, digest, t.GetSignature()); err != nil {
		fail("verified", err)
		return
	}
	if t.GetDryRun() {
		send("skipped", true, "dry_run：仅校验包，未替换未重启", digest)
		return
	}

	backup, err := replaceExecutable(exe, pkg)
	if err != nil {
		fail("installed", fmt.Errorf("替换二进制失败：%w", err))
		return
	}
	timeout := defaultRestartTimeout
	if t.GetRestartTimeout() > 0 {
		timeout = time.Duration(t.GetRestartTimeout()) * time.Second
	}
	mark := &upgradeMark{
		JobID:          t.GetJobId(),
		TargetVersion:  t.GetTargetVersion(),
		Backup:         backup,
		Exe:            exe,
		RestartTimeout: int(timeout / time.Second),
		StartedAt:      time.Now().Unix(),
		Phase:          "installed",
	}
	if err := writeUpgradeMark(exe, mark); err != nil {
		// 标记写不下来就不能保证回滚，先把旧二进制换回去再报错。
		_ = restoreExecutable(exe, backup)
		fail("installed", fmt.Errorf("写入升级标记失败：%w", err))
		return
	}

	send("verified", true, "", digest)
	send("installed", true, "", digest)
	send("restarting", true, "", digest)
	// The writer goroutine owns the stream; give it a moment to flush the
	// progress acks before the process image is replaced. Losing an ack is
	// harmless — the control plane confirms success from Register.version.
	time.Sleep(upgradeAckFlush)
	log.Printf("upgrade: 已安装 %s（%s），即将重启", t.GetTargetVersion(), digest[:12])
	if err := restartSelf(); err != nil {
		log.Printf("upgrade: 重启失败，尝试回滚：%v", err)
		rollbackAndRestart(exe, mark)
	}
}

func sameVersion(a, b string) bool {
	return strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(a), "v"),
		strings.TrimPrefix(strings.TrimSpace(b), "v"))
}

// StartUpgradeWatchdog must be called once at startup, after the Agent manager
// exists. It is a no-op when there is no pending upgrade marker.
func StartUpgradeWatchdog(version string, connected func() bool) {
	exe, err := executablePath()
	if err != nil {
		return
	}
	mark, err := readUpgradeMark(exe)
	if err != nil {
		log.Printf("upgrade: 读取升级标记失败：%v", err)
		return
	}
	if mark == nil || mark.Phase == "rolled_back" {
		return
	}
	if !sameVersion(version, mark.TargetVersion) {
		log.Printf("upgrade: 重启后版本 %s 与期望 %s 不符，回滚", version, mark.TargetVersion)
		rollbackAndRestart(exe, mark)
		return
	}
	timeout := time.Duration(mark.RestartTimeout) * time.Second
	if timeout <= 0 {
		timeout = defaultRestartTimeout
	}
	log.Printf("upgrade: 检测到升级标记（%s），%s 内等待注册成功", mark.TargetVersion, timeout)
	go func() {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if connected != nil && connected() {
				log.Printf("upgrade: 注册成功，升级到 %s 完成", version)
				clearUpgradeMark(exe)
				return
			}
			time.Sleep(2 * time.Second)
		}
		// An upgrade task only ever arrives over the control-plane link, so a
		// node being upgraded necessarily has server_addr configured. If it
		// never registers again, the new binary is broken — roll back.
		log.Printf("upgrade: %s 内未成功注册，回滚到 %s", timeout, mark.Backup)
		rollbackAndRestart(exe, mark)
	}()
}

func rollbackAndRestart(exe string, mark *upgradeMark) {
	if mark.Backup == "" {
		log.Printf("upgrade: 没有可用备份，无法回滚")
		return
	}
	if err := restoreExecutable(exe, mark.Backup); err != nil {
		log.Printf("upgrade: 回滚失败：%v", err)
		return
	}
	// Persist the rolled_back phase so the restarted process does not run the
	// watchdog against the same marker and roll back in a loop.
	mark.Phase = "rolled_back"
	if err := writeUpgradeMark(exe, mark); err != nil {
		log.Printf("upgrade: 写入回滚标记失败：%v", err)
	}
	time.Sleep(upgradeAckFlush)
	if err := restartSelf(); err != nil {
		log.Printf("upgrade: 回滚后重启失败：%v", err)
	}
}
