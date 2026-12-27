# Agent Mesh

OpsMini embeds the Go SDK of [Agent Mesh](https://github.com/google/agentmesh): once connected to OpsAnt it automatically joins the mesh as a member and publishes an A2A ops agent plus an MCP toolset for other members to discover, delegate to and call.

There is nothing extra to configure — connect to OpsAnt as usual. Without OpsAnt (or with a peer that does not support Mesh) the mesh is never started: no directory, no connection, no listening port, and every other feature is unchanged.

## What you get after connecting

| Service name | Type | Description |
|---|---|---|
| `a2a://opsmini.<hostname>` | A2A Agent | Accepts ops tasks delegated by other members and runs them through the local AI agent |
| `mcp://opsmini.<hostname>-mcp` | MCP toolset | Mesh mapping of the panel's `/mcp`, published according to the panel's "MCP Server" switch |

Three ways to connect:

- Installer flags: `--server-addr <opsant-ip>:4507 --server-token <token>` (Windows: `-ServerAddr` / `-ServerToken`)
- Panel "Settings → Connect to OpsAnt": fill in the address and token, then save
- Hosts already connected to OpsAnt join automatically when the control plane supports Mesh — no need to re-enter anything

The control-plane URL, join token, service name, labels and CA certificate are all delivered by OpsAnt in the registration ack. There is no separate Mesh setting in the panel, and `config.yaml` gains no new fields.

## Network requirements

- Only **outbound** access to OpsAnt is needed:
  - `4507`: gRPC (registration / heartbeat)
  - `8012`: HTTPS / WSS (Agent Mesh control plane and routers)
- **No inbound port needs to be opened**
- Node-to-node traffic goes over libp2p: direct when possible, otherwise relayed via the control-plane router (end-to-end encrypted; routers cannot read it)

## Execution boundary and security

- Inbound A2A tasks run under the unattended policy: tools that need human confirmation (confirm level) are **rejected outright**, only read-only / automatic tools are allowed — remote delegation cannot bypass approval to perform high-risk writes
- The MCP toolset shares the panel's settings: not published when "MCP Server" is off; high-risk tools are still gated by "Allow MCP high-risk actions" (off by default)
- Toggling MCP or rotating the MCP token republishes immediately — no reconnect or restart
- Remote MCP call audits record the caller identity (`mesh:<principal>@<peer>`); A2A session titles carry caller information, so the source of a task can be traced
- If the target OpsMini has no AI model configured, it returns a clear "AI API Key not configured" error rather than an empty result

## Status and troubleshooting

The panel's "Settings → Connect to OpsAnt" card shows one combined state:

| State | Meaning |
|---|---|
| Not connected (`stopped`) | No address configured, or disconnected |
| Connecting (`connecting`) | gRPC connection being established |
| Partially available (`degraded`) | gRPC is up, mesh is not ready (see `mesh.error`) |
| Connected (`ok`) | Both gRPC and mesh are healthy |
| Failed (`failed`) | Connection failed (see `link_error`) |

The collapsed "Advanced" section shows the mesh service name, node ID, routers attached, credential expiry and any error.

Common issues:

| Symptom | Cause and fix |
|---|---|
| `degraded` with 0 routers | Node cannot reach the control plane on `8012`: check outbound firewall / security group / whether the control plane is running |
| `certificate` / `x509` error | The control-plane certificate SAN does not cover the IP the node uses; verify `AGENTMESH_EXTERNAL_URL` on the OpsAnt host |
| `mcp_error` contains `permission denied` | Control-plane policy does not allow `mcp://opsmini.*`; update `policy.json` |
| Delegation says the target host is not online | The peer is not running, not connected to OpsAnt, or marked offline / banned on the control plane |
| Delegation returns "AI API Key not configured" | The task reached the peer's executor, but its panel has no AI model configured |

Log keywords: `mesh: joined control plane … as peer …`, `mesh: 加入 Agent Mesh 失败：…`

## Data directory

Mesh state lives in `<DataDir>/mesh/` (mode `0700`):

| File | Description |
|---|---|
| `identity.key` | Node Ed25519 private key — **losing it means losing the identity** |
| `credential.json` | Credential issued by the control plane, auto-renewed |
| `ca.pem` | Private CA delivered by OpsAnt |
| `agent.db` | meshnet internal state |

**Disconnecting** in the panel (saving an empty address) stops the mesh and wipes the whole `mesh/` directory; the next connection is a brand-new node. Include this directory in your backups if a reinstall or migration must keep the identity.
