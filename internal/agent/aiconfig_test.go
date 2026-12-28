package agent

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	agentpb "github.com/opsmini/opsmini/internal/agent/pb"
)

type memSettings struct {
	kv map[string]string
}

func newMemSettings() *memSettings { return &memSettings{kv: map[string]string{}} }

func (m *memSettings) Get(k string) (string, error) { return m.kv[k], nil }
func (m *memSettings) Set(kv map[string]string) error {
	for k, v := range kv {
		m.kv[k] = v
	}
	return nil
}

func sealForTest(t *testing.T, token, plain string) ([]byte, []byte) {
	t.Helper()
	block, err := aes.NewCipher(deriveAIConfigKey(token))
	if err != nil {
		t.Fatal(err)
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return nonce, g.Seal(nil, nonce, []byte(plain), nil)
}

func configForTest(t *testing.T, token, key string, rev int64, policy string) *agentpb.AIConfig {
	t.Helper()
	nonce, ct := sealForTest(t, token, key)
	h := sha256.Sum256([]byte(key))
	return &agentpb.AIConfig{
		Revision:         rev,
		Provider:         "openai",
		BaseUrl:          "https://api.example.com/v1",
		Model:            "gpt-4o-mini",
		Enabled:          true,
		ApiKeyNonce:      nonce,
		ApiKeyCiphertext: ct,
		Fingerprint:      hex.EncodeToString(h[:])[:12],
		ApiKeyPolicy:     policy,
	}
}

func newTestClient(s SettingStore) *Client {
	return &Client{cfg: Config{Token: "test-token"}, settings: s}
}

func TestApplyAIConfigWritesSettings(t *testing.T) {
	s := newMemSettings()
	c := newTestClient(s)
	cfg := configForTest(t, "test-token", "sk-platform", 1, "overwrite")

	ack := c.applyAIConfig(cfg)
	if !ack.Ok || ack.Action != "applied" {
		t.Fatalf("ack = %+v", ack)
	}
	if s.kv[settingAIAPIKey] != "sk-platform" {
		t.Fatalf("api key = %q", s.kv[settingAIAPIKey])
	}
	if s.kv[settingAIProvider] != "openai" || s.kv[settingAIModel] != "gpt-4o-mini" {
		t.Fatalf("settings = %v", s.kv)
	}
	if s.kv[settingAIConfigRev] != "1" || ack.Fingerprint != s.kv[settingAIConfigFP] {
		t.Fatalf("revision/fingerprint not persisted: %v", s.kv)
	}
	if ack.Fingerprint == "sk-platform" {
		t.Fatal("ack must not leak the plaintext key")
	}
}

func TestApplyAIConfigSkipKeepsLocalKey(t *testing.T) {
	s := newMemSettings()
	s.kv[settingAIAPIKey] = "sk-local"
	c := newTestClient(s)
	cfg := configForTest(t, "test-token", "sk-platform", 2, "skip")

	ack := c.applyAIConfig(cfg)
	if !ack.Ok || ack.Action != "skipped" {
		t.Fatalf("ack = %+v", ack)
	}
	if s.kv[settingAIAPIKey] != "sk-local" {
		t.Fatalf("local key overwritten: %q", s.kv[settingAIAPIKey])
	}
	if s.kv[settingAIModel] != "gpt-4o-mini" {
		t.Fatal("other fields should still be applied")
	}
	if ack.Fingerprint != fingerprintAPIKey("sk-local") {
		t.Fatalf("fingerprint = %q", ack.Fingerprint)
	}
}

func TestApplyAIConfigOverwriteDefault(t *testing.T) {
	s := newMemSettings()
	s.kv[settingAIAPIKey] = "sk-local"
	c := newTestClient(s)
	cfg := configForTest(t, "test-token", "sk-platform", 2, "")

	ack := c.applyAIConfig(cfg)
	if !ack.Ok || ack.Action != "applied" || s.kv[settingAIAPIKey] != "sk-platform" {
		t.Fatalf("ack = %+v, key = %q", ack, s.kv[settingAIAPIKey])
	}
}

func TestApplyAIConfigRevisionIdempotency(t *testing.T) {
	s := newMemSettings()
	c := newTestClient(s)
	first := configForTest(t, "test-token", "sk-one", 3, "overwrite")
	if ack := c.applyAIConfig(first); !ack.Ok {
		t.Fatalf("first ack = %+v", ack)
	}
	second := configForTest(t, "test-token", "sk-two", 3, "overwrite")
	ack := c.applyAIConfig(second)
	if ack.Action != "unchanged" || s.kv[settingAIAPIKey] != "sk-one" {
		t.Fatalf("ack = %+v, key = %q", ack, s.kv[settingAIAPIKey])
	}
	second.Force = true
	ack = c.applyAIConfig(second)
	if ack.Action != "applied" || s.kv[settingAIAPIKey] != "sk-two" {
		t.Fatalf("forced ack = %+v, key = %q", ack, s.kv[settingAIAPIKey])
	}
}

func TestApplyAIConfigClear(t *testing.T) {
	s := newMemSettings()
	s.kv[settingAIAPIKey] = "sk-local"
	c := newTestClient(s)
	ack := c.applyAIConfig(&agentpb.AIConfig{Revision: 4, Clear: true})
	if !ack.Ok || ack.Action != "cleared" || s.kv[settingAIAPIKey] != "" {
		t.Fatalf("ack = %+v, settings = %v", ack, s.kv)
	}
}

func TestApplyAIConfigRejectsBadCiphertext(t *testing.T) {
	s := newMemSettings()
	c := newTestClient(s)
	cfg := configForTest(t, "test-token", "sk-platform", 1, "overwrite")
	cfg.ApiKeyCiphertext = []byte("tampered")
	ack := c.applyAIConfig(cfg)
	if ack.Ok || ack.Error == "" {
		t.Fatalf("expected failure, got %+v", ack)
	}
	if s.kv[settingAIConfigRev] != "" {
		t.Fatal("failed config must not advance the revision")
	}
}

func TestApplyAIConfigWrongTokenFails(t *testing.T) {
	s := newMemSettings()
	c := newTestClient(s)
	cfg := configForTest(t, "other-token", "sk-platform", 1, "overwrite")
	ack := c.applyAIConfig(cfg)
	if ack.Ok {
		t.Fatal("decrypting with a different derived key must fail")
	}
}
