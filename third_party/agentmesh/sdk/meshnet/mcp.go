// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package meshnet

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/agentmesh/api"
	"github.com/google/agentmesh/internal/node"
)

// MCPOptions configures an in-process MCP service registered on a Server and
// published to the mesh as mcp://<Name>.
//
// The service forwards calls to the MCP server at TargetURL (Streamable HTTP),
// exactly as an agentmesh-node config entry with type "mcp" and target_url
// would. Callers reach it over the mesh's native MCP stream transport (the one
// discover_remote_services / call_remote_tool use) and over the HTTP route
// http://agentmesh.local/mesh/<peer_id>/mcp/<name>.
//
// NOTE: this file is a local addition to the vendored agentmesh SDK (see
// third_party/agentmesh in OpsMini). Upstream sdk/meshnet at v0.4.0 can only
// publish a2a:// and acp:// services.
type MCPOptions struct {
	// Name is the service name published under mcp://<Name>. Required.
	Name string
	// Description is advertised in system://mesh.catalog discovery responses.
	Description string
	// TargetURL is the HTTP endpoint of the MCP server (Streamable HTTP). Required.
	TargetURL string
	// BearerToken, when non-empty, is presented to TargetURL as
	// "Authorization: Bearer <token>". It stays in memory only: never written to
	// the directory and never logged. Mesh callers never see it.
	BearerToken string
}

// MCPEndpoint identifies a service registered via Server.ListenMCP.
type MCPEndpoint struct {
	// Name is the service name under mcp://.
	Name string
	// PrivateURL is http://agentmesh.local/mesh/<peer_id>/mcp/<name>.
	PrivateURL *url.URL
	// Close unregisters the service and withdraws its directory keys.
	Close func() error
}

// ListenMCP registers an in-process MCP service on a running Server, announces
// it to the mesh directory and returns its endpoint.
//
// It is the MCP counterpart of ListenA2A: the caller keeps serving its own MCP
// endpoint; this only makes it reachable to other mesh members under
// mcp://<Name>, with the backend credential (if any) injected on the way out.
func (s *Server) ListenMCP(ctx context.Context, opts MCPOptions) (*MCPEndpoint, error) {
	n := s.runningNode()
	if n == nil || n.Services() == nil {
		return nil, errors.New("meshnet: Server is not running (call Up first)")
	}
	_, _, peerID, _ := s.stateSnapshot()
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		return nil, errors.New("meshnet: MCPOptions.Name is required")
	}
	if err := api.ValidateServiceFormat(api.MCPServicePrefix + name); err != nil {
		return nil, fmt.Errorf("meshnet: invalid MCP service name %q: %w", name, err)
	}
	if n.IsServiceRegistered(name) {
		return nil, fmt.Errorf("meshnet: MCP service %q is already registered", name)
	}
	target := strings.TrimSpace(opts.TargetURL)
	if target == "" {
		return nil, errors.New("meshnet: MCPOptions.TargetURL is required")
	}
	// Encode the bearer token into the in-memory target URL as userinfo (empty
	// user + password => "Bearer <password>" in parseBackendTarget). The MCPService
	// strips it before dialling and applies it as the backend Authorization
	// header, so the credential never reaches the directory or a caller.
	if tok := strings.TrimSpace(opts.BearerToken); tok != "" {
		u, err := url.Parse(target)
		if err != nil {
			return nil, errors.New("meshnet: invalid MCPOptions.TargetURL")
		}
		u.User = url.UserPassword("", tok)
		target = u.String()
	}

	svc, err := node.NewServiceFromRequest(&api.RegisterServiceRequest{
		Service: &api.ServiceInfo{
			Type:        api.ServiceType_SERVICE_TYPE_MCP,
			Name:        name,
			Description: opts.Description,
		},
		Backend: &api.RegisterServiceRequest_TargetUrl{TargetUrl: target},
	})
	if err != nil {
		return nil, fmt.Errorf("meshnet: build MCP service %q: %w", name, err)
	}
	if err := n.Services().Register(ctx, svc); err != nil {
		_ = svc.Teardown()
		return nil, fmt.Errorf("meshnet: register MCP service %q: %w", name, err)
	}

	// Announce this member's peer record immediately alongside its service keys
	// so peers discovering the new service can resolve its addresses without
	// waiting for the initial reprovide delay.
	if n.Directory != nil {
		peerCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := n.Directory.Provide(peerCtx, api.PeerKey(peerID), ""); err != nil && ctx.Err() == nil {
			s.log().Debug("peer directory announcement skipped or failed during ListenMCP",
				"peer_id", peerID.String(),
				"service", name,
				"error", err,
			)
		}
		cancel()
	}

	privURL, err := url.Parse(fmt.Sprintf("http://agentmesh.local/mesh/%s/%s/%s", peerID.String(), api.ServiceTypeStringMCP, name))
	if err != nil {
		return nil, err
	}

	var closeOnce sync.Once
	closeFn := func() error {
		closeOnce.Do(func() {
			uCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if uErr := n.UnregisterService(uCtx, name); uErr != nil {
				s.log().Warn("failed unregistering MCP service", "service", name, "error", uErr)
			}
			_ = svc.Teardown()
		})
		return nil
	}
	return &MCPEndpoint{Name: name, PrivateURL: privURL, Close: closeFn}, nil
}
