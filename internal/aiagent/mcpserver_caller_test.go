package aiagent

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestMCPCallerFromRequestLoopbackOnly(t *testing.T) {
	h := http.Header{}
	h.Set(meshHeaderPeerID, url.PathEscape("12D3KooWabcdefgh1234"))
	h.Set(meshHeaderPrincipal, url.PathEscape("alice@example.com"))
	h.Set(meshHeaderRoles, url.PathEscape("ops,mesh:role:node"))
	h.Set(meshHeaderActorNode, url.PathEscape("12D3KooWactor"))

	req := &http.Request{Header: h, RemoteAddr: "127.0.0.1:54321"}
	c := mcpCallerFromRequest(req)
	if c == nil {
		t.Fatal("expected caller from loopback request")
	}
	if c.PeerID != "12D3KooWabcdefgh1234" || c.Principal != "alice@example.com" || c.ActorNode != "12D3KooWactor" {
		t.Fatalf("parsed caller = %+v", c)
	}
	if len(c.Roles) != 2 || c.Roles[0] != "ops" || c.Roles[1] != "mesh:role:node" {
		t.Fatalf("roles = %v", c.Roles)
	}
	if name := c.auditName(); !strings.HasPrefix(name, "mesh:alice@example.com@12D3KooW") {
		t.Fatalf("auditName = %q", name)
	}

	// Headers from a non-loopback peer are ignored: a remote MCP client holding
	// the bearer token must not be able to claim another mesh identity.
	remote := &http.Request{Header: h, RemoteAddr: "192.168.1.10:5555"}
	if c := mcpCallerFromRequest(remote); c != nil {
		t.Fatalf("remote request must not yield a caller, got %+v", c)
	}

	// No attribution headers -> ordinary MCP client.
	plain := &http.Request{Header: http.Header{}, RemoteAddr: "127.0.0.1:9999"}
	if c := mcpCallerFromRequest(plain); c != nil {
		t.Fatalf("plain request must not yield a caller, got %+v", c)
	}
}

func TestMCPCallerAuditName(t *testing.T) {
	if got := (*mcpCaller)(nil).auditName(); got != "mcp-client" {
		t.Fatalf("nil caller = %q", got)
	}
	cases := []struct {
		c    *mcpCaller
		want string
	}{
		{&mcpCaller{PeerID: "12D3KooWabcdefgh1234"}, "mesh:12D3KooWabcd..."},
		{&mcpCaller{Principal: "运维"}, "mesh:运维"},
		{&mcpCaller{Email: "bob@example.com", PeerID: "12D3KooW"}, "mesh:bob@example.com@12D3KooW"},
		{&mcpCaller{ActorNode: "12D3KooWactor"}, "mesh:12D3KooWacto..."},
		{&mcpCaller{}, "mcp-client"},
	}
	for _, tc := range cases {
		if got := tc.c.auditName(); got != tc.want {
			t.Errorf("auditName(%+v) = %q, want %q", tc.c, got, tc.want)
		}
	}
	long := &mcpCaller{Principal: strings.Repeat("a", 100)}
	if got := long.auditName(); len([]rune(got)) != 64 {
		t.Errorf("long auditName length = %d, want 64", len([]rune(got)))
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true,
		"[::1]:8080":     true,
		"127.0.0.1":      true,
		"10.0.0.5:8080":  false,
		"":               false,
	} {
		if got := isLoopbackAddr(addr); got != want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}
