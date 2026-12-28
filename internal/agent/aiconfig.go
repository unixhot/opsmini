package agent

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"strconv"

	agentpb "github.com/opsmini/opsmini/internal/agent/pb"
)

const (
	aiConfigKeyContext = "opsmini-ai-config-v1:"
	settingAIConfigRev = "ai_config_revision"
	settingAIConfigFP  = "ai_config_fingerprint"
	settingAIProvider  = "ai_provider"
	settingAIBaseURL   = "ai_base_url"
	settingAIModel     = "ai_model"
	settingAIAPIKey    = "ai_api_key"
	settingAIEnabled   = "ai_enabled"
)

// SettingStore is the subset of the panel's settings service the Agent needs
// to persist a pushed AI config. It lives here as an interface so the agent
// package stays independent of the service/router layers.
type SettingStore interface {
	Get(key string) (string, error)
	Set(kv map[string]string) error
}

func deriveAIConfigKey(token string) []byte {
	h := sha256.Sum256([]byte(aiConfigKeyContext + token))
	return h[:]
}

func decryptAPIKey(token string, nonce, ciphertext []byte) (string, error) {
	if len(ciphertext) == 0 {
		return "", nil
	}
	block, err := aes.NewCipher(deriveAIConfigKey(token))
	if err != nil {
		return "", err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(nonce) != g.NonceSize() {
		return "", fmt.Errorf("invalid api key nonce length %d", len(nonce))
	}
	plain, err := g.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt api key: %w", err)
	}
	return string(plain), nil
}

func fingerprintAPIKey(plain string) string {
	if plain == "" {
		return ""
	}
	h := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(h[:])[:12]
}

func (c *Client) setting(key string) string {
	if c.settings == nil {
		return ""
	}
	v, err := c.settings.Get(key)
	if err != nil || v == "" {
		return ""
	}
	return v
}

// applyAIConfig decrypts, validates and persists one AI config payload.
// It is deliberately pure with respect to the gRPC stream: the caller only
// sends the returned ConfigAck.
func (c *Client) applyAIConfig(cfg *agentpb.AIConfig) *agentpb.ConfigAck {
	ack := &agentpb.ConfigAck{Revision: cfg.GetRevision(), Ok: true, Action: "applied"}
	if c.settings == nil {
		ack.Ok = false
		ack.Error = "settings store is not wired"
		return ack
	}

	localRev, _ := strconv.ParseInt(c.setting(settingAIConfigRev), 10, 64)
	if cfg.GetRevision() <= localRev && !cfg.GetForce() {
		ack.Action = "unchanged"
		ack.Fingerprint = c.setting(settingAIConfigFP)
		return ack
	}

	if cfg.GetClear() {
		if err := c.settings.Set(map[string]string{
			settingAIProvider: "", settingAIBaseURL: "", settingAIModel: "",
			settingAIAPIKey: "", settingAIEnabled: "",
			settingAIConfigRev: strconv.FormatInt(cfg.GetRevision(), 10),
			settingAIConfigFP:  "",
		}); err != nil {
			ack.Ok, ack.Error = false, err.Error()
			return ack
		}
		ack.Action, ack.Fingerprint = "cleared", ""
		log.Printf("agent: cleared local AI config (revision %d)", cfg.GetRevision())
		return ack
	}

	kv := map[string]string{
		settingAIProvider: cfg.GetProvider(),
		settingAIBaseURL:  cfg.GetBaseUrl(),
		settingAIModel:    cfg.GetModel(),
		settingAIEnabled:  strconv.FormatBool(cfg.GetEnabled()),
	}

	existingKey := c.setting(settingAIAPIKey)
	if len(cfg.GetApiKeyCiphertext()) > 0 {
		if existingKey != "" && cfg.GetApiKeyPolicy() == "skip" {
			// Keep the locally configured key, still apply the other fields.
			ack.Action = "skipped"
			ack.Fingerprint = fingerprintAPIKey(existingKey)
		} else {
			plain, err := decryptAPIKey(c.cfg.Token, cfg.GetApiKeyNonce(), cfg.GetApiKeyCiphertext())
			if err != nil {
				ack.Ok, ack.Error = false, err.Error()
				return ack
			}
			kv[settingAIAPIKey] = plain
			ack.Fingerprint = fingerprintAPIKey(plain)
		}
	} else {
		// No key in this payload (OpsAnt has no key configured): leave the
		// local one alone rather than wiping it.
		ack.Fingerprint = fingerprintAPIKey(existingKey)
	}

	kv[settingAIConfigRev] = strconv.FormatInt(cfg.GetRevision(), 10)
	kv[settingAIConfigFP] = ack.Fingerprint
	if err := c.settings.Set(kv); err != nil {
		ack.Ok, ack.Error = false, err.Error()
		return ack
	}
	log.Printf("agent: applied AI config revision %d (action=%s fingerprint=%s)",
		cfg.GetRevision(), ack.Action, ack.Fingerprint)
	return ack
}

func (c *Client) sendConfigAck(cfg *agentpb.AIConfig, sendCh chan<- *agentpb.AgentMessage) {
	if cfg == nil {
		return
	}
	ack := c.applyAIConfig(cfg)
	sendCh <- &agentpb.AgentMessage{Payload: &agentpb.AgentMessage_ConfigAck{ConfigAck: ack}}
}
