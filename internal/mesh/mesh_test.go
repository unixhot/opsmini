package mesh

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/agentmesh/sdk/meshnet"
)

func TestInvokePassesCallerAndPrompt(t *testing.T) {
	var gotCaller, gotPrompt string
	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) {
		gotCaller, gotPrompt = caller, prompt
		return "ok", nil
	})
	reply, err := r.invoke(context.Background(), "mesh:peer=abc", "  检查磁盘  ")
	if err != nil || reply != "ok" {
		t.Fatalf("invoke = %q, %v", reply, err)
	}
	if gotCaller != "mesh:peer=abc" || gotPrompt != "检查磁盘" {
		t.Fatalf("caller=%q prompt=%q", gotCaller, gotPrompt)
	}
}

func TestInvokeRejectsEmptyPromptAndMissingExecutor(t *testing.T) {
	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) { return "x", nil })
	if _, err := r.invoke(context.Background(), "mesh:x", "   "); err == nil {
		t.Fatal("empty prompt must fail")
	}
	nilExec := New(t.TempDir(), nil)
	if _, err := nilExec.invoke(context.Background(), "mesh:x", "hi"); err == nil {
		t.Fatal("nil executor must fail")
	}
}

func TestInvokeAppliesServerSideTimeout(t *testing.T) {
	old := remoteTaskTimeout
	remoteTaskTimeout = 40 * time.Millisecond
	defer func() { remoteTaskTimeout = old }()

	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	start := time.Now()
	_, err := r.invoke(context.Background(), "mesh:test", "long task")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("error should name the timeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout not enforced promptly: %s", elapsed)
	}
}

func TestInvokePropagatesExecutorError(t *testing.T) {
	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) {
		return "", errors.New("AI API Key 未配置")
	})
	_, err := r.invoke(context.Background(), "mesh:test", "hi")
	if err == nil || !strings.Contains(err.Error(), "AI API Key") {
		t.Fatalf("err = %v", err)
	}
}

func TestMCPServiceName(t *testing.T) {
	cases := map[string]string{
		"opsmini.jason":     "opsmini.jason-mcp",
		" opsmini.web-01. ": "opsmini.web-01-mcp",
		"":                  "opsmini-mcp",
		"...":               "opsmini-mcp",
	}
	for in, want := range cases {
		if got := MCPServiceName(in); got != want {
			t.Errorf("MCPServiceName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLocalPanelMCPURL(t *testing.T) {
	cases := []struct {
		host string
		port int
		want string
	}{
		{"", 8080, "http://127.0.0.1:8080/mcp"},
		{"0.0.0.0", 8888, "http://127.0.0.1:8888/mcp"},
		{"::", 8888, "http://127.0.0.1:8888/mcp"},
		{"127.0.0.1", 18888, "http://127.0.0.1:18888/mcp"},
		{"192.168.1.26", 8888, "http://192.168.1.26:8888/mcp"},
		{"::1", 8888, "http://[::1]:8888/mcp"},
	}
	for _, c := range cases {
		if got := LocalPanelMCPURL(c.host, c.port); got != c.want {
			t.Errorf("LocalPanelMCPURL(%q, %d) = %q, want %q", c.host, c.port, got, c.want)
		}
	}
}

func TestStatusReportsMCPServiceAndStopClosesIt(t *testing.T) {
	r := New(t.TempDir(), nil)
	u, _ := url.Parse("http://agentmesh.local/mesh/12D3KooWtest/mcp/opsmini.box-mcp")
	closed := false
	r.mcpEp = &meshnet.MCPEndpoint{Name: "opsmini.box-mcp", PrivateURL: u, Close: func() error { closed = true; return nil }}

	st := r.Status()
	if st.MCPService != "opsmini.box-mcp" || st.MCPURL != u.String() || st.MCPError != "" {
		t.Fatalf("status = %+v", st)
	}
	r.Stop()
	if !closed {
		t.Fatal("Stop must close the published MCP service")
	}
	if st2 := r.Status(); st2.MCPService != "" || st2.MCPURL != "" {
		t.Fatalf("status after stop = %+v", st2)
	}
}
