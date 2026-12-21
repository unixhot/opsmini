package agent

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"

	agentpb "github.com/opsmini/opsmini/internal/agent/pb"
)

type meshCaptureServer struct {
	agentpb.UnimplementedAgentServiceServer
	meshCapable  bool
	meshEnrolled bool
	done         chan struct{}
}

func (s *meshCaptureServer) Stream(stream agentpb.AgentService_StreamServer) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	reg := msg.GetRegister()
	s.meshCapable = reg.GetMeshCapable()
	s.meshEnrolled = reg.GetMeshEnrolled()
	if err := stream.Send(&agentpb.ServerMessage{Payload: &agentpb.ServerMessage_RegisterAck{
		RegisterAck: &agentpb.RegisterAck{
			Ok:      true,
			AgentId: "agent-1",
			Mesh: &agentpb.MeshEnrollment{
				Enabled:         true,
				ControlPlaneUrl: "https://10.0.0.3:8012",
				BootstrapToken:  "tok-1",
				ServiceName:     "opsmini.testhost",
				Labels:          map[string]string{"role": "opsmini"},
				CaCertPem:       "-----BEGIN CERTIFICATE-----\n",
			},
		},
	}}); err != nil {
		return err
	}
	close(s.done)
	<-stream.Context().Done()
	return nil
}

// A RegisterAck carrying a mesh enrollment must reach the registered hook and
// the Register message must advertise mesh capability.
func TestClientDeliversMeshEnrollment(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	ms := &meshCaptureServer{done: make(chan struct{})}
	agentpb.RegisterAgentServiceServer(srv, ms)
	go srv.Serve(lis)
	defer srv.Stop()

	got := make(chan *MeshConfig, 1)
	c := New(Config{ServerAddr: lis.Addr().String(), Token: "secret", Heartbeat: time.Hour}, "testhost", "test", "opsmini-abcdef123456")
	c.SetMeshWiring(func() bool { return false }, func(mc *MeshConfig) { got <- mc })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	select {
	case mc := <-got:
		if !mc.Enabled || mc.ControlPlaneURL != "https://10.0.0.3:8012" || mc.BootstrapToken != "tok-1" ||
			mc.ServiceName != "opsmini.testhost" || mc.Labels["role"] != "opsmini" || mc.CACertPEM == "" {
			t.Fatalf("unexpected mesh config: %+v", mc)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mesh enrollment")
	}
	if !ms.meshCapable {
		t.Error("Register.mesh_capable should be true")
	}
	if ms.meshEnrolled {
		t.Error("Register.mesh_enrolled should be false when no credential exists")
	}
}
