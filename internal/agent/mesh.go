package agent

import agentpb "github.com/opsmini/opsmini/internal/agent/pb"

// MeshConfig is the Agent Mesh enrollment OpsAnt delivers in RegisterAck.mesh.
//
// It is intentionally a plain struct: the agent package only transports it, the
// mesh runtime decides what to do with it.
type MeshConfig struct {
	Enabled         bool
	ControlPlaneURL string
	BootstrapToken  string
	ServiceName     string
	Labels          map[string]string
	CACertPEM       string
}

// meshFromPB converts the wire message into a MeshConfig. A nil message (old
// OpsAnt that does not know about mesh) yields nil, which means "no mesh".
func meshFromPB(m *agentpb.MeshEnrollment) *MeshConfig {
	if m == nil {
		return nil
	}
	labels := make(map[string]string, len(m.GetLabels()))
	for k, v := range m.GetLabels() {
		labels[k] = v
	}
	return &MeshConfig{
		Enabled:         m.GetEnabled(),
		ControlPlaneURL: m.GetControlPlaneUrl(),
		BootstrapToken:  m.GetBootstrapToken(),
		ServiceName:     m.GetServiceName(),
		Labels:          labels,
		CACertPEM:       m.GetCaCertPem(),
	}
}
