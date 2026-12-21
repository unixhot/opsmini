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

package node

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/google/agentmesh/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// headerMeshEmail is not part of api's canonical header set; it is added here
// alongside the standard attribution headers so a backend can attribute a call
// to the caller's email when a principal is absent.
const headerMeshEmail = "X-Mesh-Email"

// callerHeaderTransport stamps the verified mesh caller's attribution on the
// HTTP requests the MCP stream pass-through makes to its backend.
//
// The stream pass-through speaks JSON-RPC to the backend over HTTP rather than
// through the node's HTTP ingress, so the canonical X-Mesh-* attribution
// headers are otherwise absent. Backends that audit remote calls (OpsMini's
// /mcp) can read them from loopback requests to tell which mesh peer called.
// Values are percent-escaped (url.PathEscape) because headers are ASCII while
// principals may not be; the receiving backend decodes them with
// url.PathUnescape, which unlike QueryUnescape leaves '+' alone.
//
// NOTE: local addition to the vendored agentmesh SDK (see third_party/agentmesh
// in OpsMini).
type callerHeaderTransport struct {
	base   http.RoundTripper
	reqCtx RequestContext
}

func (t callerHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	peer := ""
	if t.reqCtx.PeerID != "" {
		peer = t.reqCtx.PeerID.String()
	}
	actor := t.reqCtx.ActorNode
	if actor == "" {
		actor = peer
	}
	setMeshHeader(out.Header, api.HeaderPeerID, peer)
	setMeshHeader(out.Header, api.HeaderMeshPrincipal, t.reqCtx.User)
	setMeshHeader(out.Header, headerMeshEmail, t.reqCtx.Email)
	setMeshHeader(out.Header, api.HeaderMeshRoles, strings.Join(t.reqCtx.Roles, ","))
	setMeshHeader(out.Header, api.HeaderMeshActorNode, actor)
	return t.base.RoundTrip(out)
}

func setMeshHeader(h http.Header, key, value string) {
	if value == "" {
		h.Del(key)
		return
	}
	h.Set(key, url.PathEscape(value))
}

// backendTransportForCaller mirrors backendTransport but tags HTTP backend
// requests with the caller's verified identity. Command backends are left
// unchanged: they do not receive per-call metadata.
func (m *MCPService) backendTransportForCaller(reqCtx RequestContext) (mcp.Transport, error) {
	switch x := m.backend.(type) {
	case *api.RegisterServiceRequest_TargetUrl:
		target, err := parseBackendTarget(x.TargetUrl)
		if err != nil {
			return nil, err
		}
		client := target.client()
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		client.Transport = callerHeaderTransport{base: base, reqCtx: reqCtx}
		return &mcp.StreamableClientTransport{Endpoint: target.url.String(), HTTPClient: client}, nil
	default:
		return m.backendTransport()
	}
}
