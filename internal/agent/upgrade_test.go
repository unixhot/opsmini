package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	agentpb "github.com/opsmini/opsmini/internal/agent/pb"
)

func TestSameVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"v1.6.3", "v1.6.3", true},
		{"v1.6.3", "1.6.3", true},
		{"v1.6.2", "v1.6.3", false},
		{"v1.6.2-dirty", "v1.6.2", false},
	}
	for _, c := range cases {
		if got := sameVersion(c.a, c.b); got != c.want {
			t.Errorf("sameVersion(%q,%q)=%v want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestUpgradeMarkRoundTrip(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "opsmini")
	m := &upgradeMark{JobID: "job-1", TargetVersion: "v1.6.3", Backup: exe + ".bak",
		Exe: exe, RestartTimeout: 120, Phase: "installed"}
	if err := writeUpgradeMark(exe, m); err != nil {
		t.Fatal(err)
	}
	got, err := readUpgradeMark(exe)
	if err != nil || got == nil {
		t.Fatalf("read mark: %v", err)
	}
	if got.JobID != m.JobID || got.TargetVersion != m.TargetVersion || got.Phase != "installed" {
		t.Fatalf("mark mismatch: %+v", got)
	}
	clearUpgradeMark(exe)
	if got, _ := readUpgradeMark(exe); got != nil {
		t.Fatal("mark should be gone")
	}
}

func TestVerifyUpgradeSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "opsmini")
	digest := "abc123"
	good := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(digest)))
	bad := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte("other")))

	// No key configured: sha256 alone is authoritative.
	if err := verifyUpgradeSignature(exe, digest, ""); err != nil {
		t.Fatalf("no key should pass: %v", err)
	}
	t.Setenv(upgradePubKeyEnv, base64.StdEncoding.EncodeToString(pub))
	if err := verifyUpgradeSignature(exe, digest, good); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	for _, sig := range []string{"", bad} {
		if err := verifyUpgradeSignature(exe, digest, sig); err == nil {
			t.Fatalf("expected signature failure for %q", sig)
		}
	}
}

func TestReplaceAndRestoreExecutable(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "opsmini"+filepath.Ext("opsmini"))
	if filepath.Ext(exe) == "" {
		// Windows builds append .exe; the test only cares about the paths.
		exe = filepath.Join(dir, "opsmini")
	}
	newBin := filepath.Join(dir, "downloaded")
	if err := os.WriteFile(exe, []byte("old-binary"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newBin, []byte("new-binary"), 0755); err != nil {
		t.Fatal(err)
	}
	bak, err := replaceExecutable(exe, newBin)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil || string(data) != "new-binary" {
		t.Fatalf("new binary not installed: %q %v", string(data), err)
	}
	if err := restoreExecutable(exe, bak); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(exe)
	if err != nil || string(data) != "old-binary" {
		t.Fatalf("backup not restored: %q %v", string(data), err)
	}
}

func TestHandleUpgradeTaskSkipsSameVersion(t *testing.T) {
	c := &Client{version: "v1.6.3"}
	ch := make(chan *agentpb.AgentMessage, 4)
	c.handleUpgradeTask(context.Background(), &agentpb.UpgradeTask{
		JobId: "job-1", TargetVersion: "v1.6.3",
		SourceUrl: "https://opsant/uploads/agent/opsmini/opsmini-v1.6.3-linux-amd64",
		Sha256:    "deadbeef",
	}, ch)
	select {
	case msg := <-ch:
		ack := msg.GetUpgradeAck()
		if ack == nil || ack.Phase != "skipped" || !ack.Ok {
			t.Fatalf("unexpected ack: %+v", ack)
		}
	default:
		t.Fatal("no ack sent")
	}
}
