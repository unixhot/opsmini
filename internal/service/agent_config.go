package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/opsmini/opsmini/internal/agent"
	"github.com/opsmini/opsmini/internal/config"
	"github.com/opsmini/opsmini/internal/mesh"
)

const (
	// settingAgentServerAddr is the panel-overridable OpsAnt "OpsMini Server" address.
	settingAgentServerAddr = "agent_server_addr"
	// settingAgentServerToken is the panel-overridable token for the OpsAnt Server.
	settingAgentServerToken = "agent_server_token"
)

// AgentConfigService manages the OpsAnt connection configuration. The effective
// config is: panel settings (database) override config.yaml; when the setting is
// absent, config.yaml's agent section is used as the fallback.
type AgentConfigService struct {
	settings  *SettingService
	mgr       *agent.Manager
	cfg       config.Agent // fallback from config.yaml
	panelPort int32
	// probeMu serializes connectivity tests: they are operator-triggered and
	// short, and running two at once only produces confusing interleaved
	// registrations on the Server side.
	probeMu sync.Mutex
	// mesh is the embedded Agent Mesh member. Nil when the feature is not wired
	// (tests, standalone use), in which case everything degrades to gRPC only.
	mesh *mesh.Runtime
}

// NewAgentConfigService creates an AgentConfigService.
func NewAgentConfigService(settings *SettingService, mgr *agent.Manager, cfg config.Agent, panelPort int32) *AgentConfigService {
	return &AgentConfigService{settings: settings, mgr: mgr, cfg: cfg, panelPort: panelPort}
}

// effective returns the effective (addr, token), with panel settings taking precedence.
func (s *AgentConfigService) effective() (string, string) {
	addr, token := s.cfg.ServerAddr, s.cfg.ServerToken
	if kv, err := s.settings.List(); err == nil {
		if v, ok := kv[settingAgentServerAddr]; ok {
			addr = v
		}
		if v, ok := kv[settingAgentServerToken]; ok {
			token = v
		}
	}
	return addr, token
}

// Current returns the current configuration, running state and the last link
// error (empty when the link is healthy). The error is what the settings page
// needs to explain a save that "took" but never actually connected.
func (s *AgentConfigService) Current() (addr, token string, running, connected bool, linkErr string) {
	addr, token = s.effective()
	if err := s.mgr.LastError(); err != nil {
		linkErr = err.Error()
	}
	return addr, token, s.mgr.Running(), s.mgr.Connected(), linkErr
}

// Init starts the Agent with the effective config (without persisting settings),
// called once on process startup.
func (s *AgentConfigService) Init() {
	addr, token := s.effective()
	s.apply(addr, token)
}

// Save persists the configuration to settings and applies it immediately
// (reconnecting the Agent). An empty addr disconnects the Agent.
func (s *AgentConfigService) Save(addr, token string) error {
	addr = NormalizeAddr(addr)
	token = strings.TrimSpace(token)
	if err := s.settings.Set(map[string]string{
		settingAgentServerAddr:  addr,
		settingAgentServerToken: token,
	}); err != nil {
		return err
	}
	s.apply(addr, token)
	return nil
}

func (s *AgentConfigService) apply(addr, token string) {
	// Disconnect: drop the link and the embedded mesh member together. The
	// persisted identity/credential go too, so a later connect to a different
	// OpsAnt does not inherit an old peer identity (user decision 2026-12-21).
	if strings.TrimSpace(addr) == "" {
		if s.mesh != nil {
			s.mesh.Stop()
			s.mesh.ClearState()
		}
	}
	heartbeat := time.Duration(s.cfg.HeartbeatSeconds) * time.Second
	s.mgr.Start(agent.Config{
		ServerAddr: addr,
		Token:      token,
		PanelPort:  s.panelPort,
		Heartbeat:  heartbeat,
	})
}

// SetMesh wires the embedded Agent Mesh runtime. The enrollment itself arrives
// later in RegisterAck.mesh; the hooks registered here carry it to the runtime.
func (s *AgentConfigService) SetMesh(rt *mesh.Runtime) {
	s.mesh = rt
	if rt == nil {
		return
	}
	s.mgr.SetMeshWiring(rt.HasCredential, func(mc *agent.MeshConfig) {
		rt.Apply(mesh.Enrollment{
			Enabled:         mc.Enabled,
			ControlPlaneURL: mc.ControlPlaneURL,
			BootstrapToken:  mc.BootstrapToken,
			ServiceName:     mc.ServiceName,
			Labels:          mc.Labels,
			CACertPEM:       mc.CACertPEM,
		})
	})
}

// MeshStatus returns the embedded member's snapshot (zero value when not wired).
func (s *AgentConfigService) MeshStatus() mesh.Status {
	if s.mesh == nil {
		return mesh.Status{}
	}
	return s.mesh.Status()
}

// Overall collapses the two channels into the single state the panel shows:
//
//	stopped    未接入
//	connecting 连接中（gRPC 未确认，或 Mesh 正在入网）
//	failed     连接失败（gRPC 链路错误）
//	degraded   已接入，但 Mesh 实时通道未就绪（OpsAnt 下发了入网配置却没连上）
//	ok         已接入（Mesh 在线，或服务端未启用 Mesh）
func (s *AgentConfigService) Overall() string {
	addr, _ := s.effective()
	if strings.TrimSpace(addr) == "" || !s.mgr.Running() {
		return "stopped"
	}
	if s.mgr.LastError() != nil {
		return "failed"
	}
	if !s.mgr.Connected() {
		return "connecting"
	}
	if s.mesh == nil {
		return "ok"
	}
	ms := s.mesh.Status()
	switch {
	case ms.Running && ms.PeerID != "":
		return "ok"
	case ms.Starting:
		return "connecting"
	case ms.Expected:
		return "degraded"
	default:
		return "ok"
	}
}

// Probe tests whether the given address + token can actually register with the
// OpsAnt Server, without persisting anything. It answers the question the
// settings page could not: "is what I typed usable?", with the failure reason
// split into address / network / token.
//
// The probe registers under a fresh throwaway identity (<hostname>-probe-xxxx)
// rather than reusing the panel's hostname. The Server keys agents by identity
// and kicks the previous stream when the same one registers again, so reusing
// it would drop the production link on every test. A unique name also keeps the
// probe away from the double-close panic that unpatched Servers hit when a host
// re-registers (fixed in opsant afd7464, but not every deployment is updated).
//
// The live agent is not touched, and the probe entry disappears on its own when
// the stream closes.
// NormalizeAddr accepts what an operator actually pastes ("http://host:4507/")
// and reduces it to the host:port the gRPC dialer needs. Validating the raw
// input instead made a perfectly good address fail to save with no visible
// reason beyond a toast.
func NormalizeAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	for _, p := range []string{"http://", "https://", "grpc://"} {
		if strings.HasPrefix(strings.ToLower(addr), p) {
			addr = addr[len(p):]
			break
		}
	}
	addr = strings.TrimRight(addr, "/")
	return addr
}

func (s *AgentConfigService) Probe(ctx context.Context, addr, token string) agent.ProbeResult {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()

	hostname, version, instanceID := s.mgr.Identity()
	// 4 hex chars are enough to keep back-to-back tests distinct; the value only
	// needs to be unique within the few seconds a probe lives.
	suffix := fmt.Sprintf("%04x", uint16(time.Now().UnixNano()))
	return agent.ProbeOnce(ctx, agent.Config{
		ServerAddr: addr,
		Token:      token,
		PanelPort:  s.panelPort,
	}, hostname+"-probe-"+suffix, version, instanceID+"-probe-"+suffix)
}
