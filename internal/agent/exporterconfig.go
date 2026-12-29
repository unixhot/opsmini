package agent

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"strconv"

	agentpb "github.com/opsmini/opsmini/internal/agent/pb"
)

const (
	// exporterKeyContext 与 AI 配置分开派生，避免两个用途共用同一把密钥。
	exporterKeyContext = "opsmini-exporter-config-v1:"

	settingExporterRev     = "exporter_config_revision"
	settingExporterFP      = "exporter_config_fingerprint"
	settingMetricsUser    = "metrics_user"
	settingMetricsPass    = "metrics_pass"
	settingMetricsCIDRs   = "metrics_allowed_cidrs"
	settingMetricsEnabled = "metrics_enabled"
)

// deriveExporterKey 与 opsmini-server 侧一致：由双方已知的 server_token 派生
// AES-256 密钥，无需额外的密钥交换。
func deriveExporterKey(token string) []byte {
	h := sha256.Sum256([]byte(exporterKeyContext + token))
	return h[:]
}

func decryptExporterPassword(token string, nonce, ciphertext []byte) (string, error) {
	if len(ciphertext) == 0 {
		return "", nil
	}
	block, err := aes.NewCipher(deriveExporterKey(token))
	if err != nil {
		return "", err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(nonce) != g.NonceSize() {
		return "", fmt.Errorf("invalid exporter password nonce length %d", len(nonce))
	}
	plain, err := g.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt exporter password: %w", err)
	}
	return string(plain), nil
}

func fingerprintPassword(plain string) string {
	if plain == "" {
		return ""
	}
	h := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(h[:])[:12]
}

// advertiseAddrs 上报面板可达地址候选。external 由控制面按 gRPC 连接的
// 来源地址补齐（Agent 自己未必知道公网出口 IP）。
func (c *Client) advertiseAddrs() map[string]string {
	addrs := map[string]string{"hostname": c.hostname}
	if ip := firstPrivateIPv4(); ip != "" {
		addrs["internal"] = ip
	}
	return addrs
}

func firstPrivateIPv4() string {
	ifaces, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, addr := range ifaces {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		ip4 := ipnet.IP.To4()
		if ip4 == nil {
			continue
		}
		return ip4.String()
	}
	return ""
}

// metricsAuthEnabled 读取面板当前设置：用户手动清空 metrics_user 即可关闭认证
// （例如独立接其它 Prometheus 免认证抓取），OpsAnt 不会强行覆盖回去。
func (c *Client) metricsAuthEnabled() bool {
	return c.setting(settingMetricsUser) != ""
}

// applyExporterConfig 解密、校验并持久化一条采集配置。
// 面板本来就支持 /metrics 免认证；下发只是把「纳管即默认开启认证」落地。
func (c *Client) applyExporterConfig(cfg *agentpb.ExporterConfig) *agentpb.ExporterAck {
	ack := &agentpb.ExporterAck{
		Revision:       cfg.GetRevision(),
		Ok:             true,
		Action:         "applied",
		Port:           c.panelPort,
		AdvertiseAddrs: c.advertiseAddrs(),
	}
	if c.settings == nil {
		ack.Ok = false
		ack.Error = "settings store is not wired"
		return ack
	}
	defer func() {
		ack.AuthEnabled = c.metricsAuthEnabled()
		ack.Fingerprint = fingerprintPassword(c.setting(settingMetricsPass))
	}()

	localRev, _ := strconv.ParseInt(c.setting(settingExporterRev), 10, 64)
	if cfg.GetRevision() <= localRev && !cfg.GetForce() {
		ack.Action = "unchanged"
		return ack
	}

	// 关闭认证：清空凭据，/metrics 回到免认证状态。用户也可自行在面板清空。
	if cfg.GetClear() || !cfg.GetEnabled() {
		if err := c.settings.Set(map[string]string{
			settingMetricsUser:  "",
			settingMetricsPass:  "",
			settingMetricsCIDRs: "",
			settingExporterRev:  strconv.FormatInt(cfg.GetRevision(), 10),
			settingExporterFP:   "",
		}); err != nil {
			ack.Ok, ack.Error = false, err.Error()
			return ack
		}
		ack.Action = "cleared"
		if !cfg.GetEnabled() {
			ack.Action = "disabled"
		}
		log.Printf("agent: exporter auth disabled (revision %d, action=%s)", cfg.GetRevision(), ack.Action)
		return ack
	}

	plain, err := decryptExporterPassword(c.cfg.Token, cfg.GetPasswordNonce(), cfg.GetPasswordCiphertext())
	if err != nil {
		ack.Ok, ack.Error = false, err.Error()
		return ack
	}
	if plain == "" || cfg.GetUsername() == "" {
		ack.Ok, ack.Error = false, "empty exporter credentials"
		return ack
	}

	kv := map[string]string{
		settingMetricsUser:    cfg.GetUsername(),
		settingMetricsPass:    plain,
		settingMetricsCIDRs:   cfg.GetAllowedCidrs(),
		settingMetricsEnabled: "true",
		settingExporterRev:    strconv.FormatInt(cfg.GetRevision(), 10),
		settingExporterFP:     cfg.GetFingerprint(),
	}
	if err := c.settings.Set(kv); err != nil {
		ack.Ok, ack.Error = false, err.Error()
		return ack
	}
	log.Printf("agent: applied exporter config revision %d (action=%s fingerprint=%s)",
		cfg.GetRevision(), ack.Action, ack.Fingerprint)
	return ack
}

func (c *Client) sendExporterAck(cfg *agentpb.ExporterConfig, sendCh chan<- *agentpb.AgentMessage) {
	if cfg == nil {
		return
	}
	ack := c.applyExporterConfig(cfg)
	sendCh <- &agentpb.AgentMessage{Payload: &agentpb.AgentMessage_ExporterAck{ExporterAck: ack}}
}
