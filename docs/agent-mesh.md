# Agent Mesh 接入（OpsMini 内嵌成员节点）

> 代码：`internal/mesh/`（SDK 封装 + A2A 门面）、`internal/agent/mesh.go`（注册应答解析）、
> `internal/service/agent_config.go`（生命周期与状态）、`internal/router/router.go`（执行器接线）
>
> 依赖：`github.com/google/agentmesh/sdk/meshnet`、`github.com/a2aproject/a2a-go/v2`

## 1. 它是什么

OpsMini 内嵌 [Agent Mesh](https://github.com/google/agentmesh) 的 Go SDK，在接入 OpsAnt 后
自动成为网格成员，并以 **A2A 运维 Agent** 的身份对外发布：

```
a2a://opsmini.<主机名>         例如 a2a://opsmini.web-01      运维 A2A Agent（任务委托，走本机 AI Agent）
mcp://opsmini.<主机名>-mcp     例如 mcp://opsmini.web-01-mcp   MCP 工具集（面板 /mcp 的网格映射，默认随 MCP Server 开关发布）
```

对用户来说只有一件事：**照常填「接入 OpsAnt」**（安装参数 `--server-addr` / `--server-token`，
或面板上的那张卡片）。Mesh 的控制面地址、加入令牌、服务名、标签、CA 证书全部由 OpsAnt 在
gRPC `RegisterAck.mesh` 里下发，面板里没有任何单独的 Mesh 配置项，`config.yaml` 也没有新增字段。

不接入 OpsAnt（或对端是不支持 Mesh 的旧版 OpsAnt）时，`internal/mesh` 根本不会被构造：
不建目录、不建连接、不监听端口，功能与加入 Mesh 之前完全一致。

## 2. 整体拓扑

| 角色 | 位置 | 说明 |
|---|---|---|
| 控制面 + 路由器 | OpsAnt 主机 `:8012`（`agentmesh-one`，自带 TLS） | 签发/校验 Biscuit 凭证、策略、节点目录、NAT 中继。**不在数据面**，任务流量不经过它 |
| 签发与调用方 | OpsAnt 主机 `opsmini-server`（内嵌 `meshnet`，身份在 `agentmesh-volume/caller`） | 注册时签发一次性加入令牌；读节点表；把 OpsAnt AI 的任务委托给目标主机 |
| 成员节点 / 提供方 | 每台 OpsMini（内嵌 `sdk/meshnet`） | 发布 `a2a://opsmini.<host>`（任务交本机 AI Agent 执行）与 `mcp://opsmini.<host>-mcp`（MCP 工具集，见 §5.1） |
| 成员节点 / 调用方 | 同上 | 每个节点也能作为调用方发现并委托其它节点（`srv.Discover` / `srv.HTTPClient`） |

节点之间的数据面走 libp2p：能直连就直连，不能就经控制面路由器中继（端到端加密，路由器读不到内容）。
**OpsMini 不需要开放任何入站端口**——只需出站能访问 OpsAnt 的 `4507`（gRPC）与 `8012`（HTTPS/WSS）。

## 3. 一次接入的流程

1. OpsMini 启动 gRPC 连接，`Register` 带上 `mesh_capable=true` 与 `mesh_enrolled`（本地是否已有
   `<DataDir>/mesh/credential.json`）。
2. OpsAnt 的 `opsmini-server` 在 `RegisterAck.mesh` 中下发：
   `control_plane_url`、`bootstrap_token`（仅当 `mesh_enrolled=false` 时现签，一次性、24h）、
   `service_name`（`opsmini.<主机名>`，由 OpsAnt 规整）、`labels`（含 `agent_id` = 本机实例 ID，
   另加 `role=opsmini`、`site=...` 等）、`ca_cert_pem`。
3. `internal/mesh` 在 `<DataDir>/mesh` 落盘 `ca.pem`（若有），然后 `meshnet.Server.Up()` 入网
   （已有 `credential.json` 时忽略令牌，直接复用身份续期）。
4. `ListenA2A` 发布 `a2a://opsmini.<host>`；A2A 门面挂在内网 listener 上：
   - `/.well-known/agent-card.json`：AgentCard（名称、描述、接口）。
   - `/invoke`：JSON-RPC（`message/send` 等），进入前用 `serv.WhoIs(req.RemoteAddr)` 取出
     已验签的调用方身份（peerID / principal / roles / labels / task）。
5. 面板 MCP Server 启用时，`ListenMCP` 把本机 `/mcp` 发布为 `mcp://<服务名>-mcp`（见 §5.1）；
   失败只在状态的 `mcp_error` 里留原因，不影响 A2A。
6. 状态通过 `GET /api/v1/agent-config` 的 `overall` + `mesh` 字段暴露，前端「接入 OpsAnt」
   卡片显示单一状态，节点 ID / 服务名 / 路由器数 / 凭证到期在折叠的「高级信息」里；
   `mesh` 里的 `mcp_service_name` / `mcp_url` 表明 MCP 端点已发布。

## 4. 本盘文件

`<DataDir>/mesh/`（目录权限 `0700`）：

| 文件 | 说明 |
|---|---|
| `identity.key` | 节点 Ed25519 私钥。**丢失 = 身份丢失**，重新入网会变成新 peer |
| `credential.json` | 控制面签发的 Biscuit 凭证（含角色、标签、到期时间），`meshnet` 自动续期 |
| `ca.pem` | OpsAnt 下发的私有 CA（公开内容），用于校验控制面 HTTPS 与路由器 `/tls/ws` |
| `agent.db` | `meshnet` 内部状态（bbolt） |

在面板上**断开接入**（保存空地址）时，会停止 `meshnet` 并清空整个 `<DataDir>/mesh`（彻底解绑，
下次接入是新节点）。升级/重装需要保留身份时，请把该目录纳入备份。

## 5. 入站任务的执行边界（安全）

A2A 收到的任务交给本机 AI Agent 执行链（`agent.Send`），与定时任务同等口径：

- `Unattended=true`、`SuspendOnConfirm=false`：**需人工确认（confirm 级）的工具会被直接拒绝**，
  拒绝理由作为工具结果回给模型，由模型在结论里说明「该操作需要人工介入」；只放行只读/自动级工具。
  因此远程委托**不能**绕过审批去执行高危写操作。
- `RoleName` 使用 `admin`（与定时任务一致），保证带权限点的只读工具（`docker_ps`、日志、文件、安全视图等）
  不被误隐藏；真正的边界是上面的 Unattended 策略。早先版本写成自定义角色名会导致这些工具被静默过滤。
- 调用方身份（`peer=… principal=… roles=… task=…`）写入会话的 `Username` 与标题 `Agent Mesh · …`，
  便于在会话/审计里追溯来源。
- 服务端自带 **5 分钟**单任务时长上限（`remoteTaskTimeout`），调用方取消/超时也会通过 ctx 传入；
  实际调用方（`opsmini-server`）默认超时 120s，更短者先生效。
- 目标机 OpsMini 自己未配置 AI 模型时，回给调用方的是 `任务执行失败：AI API Key 未配置` 之类的
  明确文本，而不是空结果。

### 5.1 MCP 工具集发布（`mcp://opsmini.<host>-mcp`）

除 A2A 运维 Agent 外，OpsMini 还把面板已有的 `/mcp` 端点发布到网格，供其它成员用 Agent Mesh
原生 MCP 工具（`discover_remote_services` / `find_remote_tools` / `call_remote_tool`）或
`http://agentmesh.local/mesh/<peer>/mcp/<name>` 直接调用：

- **实现**：上游 `sdk/meshnet` v0.4.0 没有 `ListenMCP`，OpsMini 在 `third_party/agentmesh`（`replace`
  指向本地副本）里新增了 `ListenMCP`，内部复用上游 `node.MCPService`（`target_url` 指向本机
  `/mcp`），因此网格原生 MCP 流与 HTTP 路由两条路径都可用，服务发现/目录/策略校验与
  `agentmesh-node` 发布的 MCP 服务完全同构。
- **开关与鉴权**：与面板「MCP Server」共用同一套设置——`mcp_server_enabled` 关闭时不发布；
  网格调用方不持有 `/mcp` 的 Bearer token，令牌由本进程在内存中注入给本机回环 `/mcp`
  （不落盘、日志/目录里不出现）。**高危工具仍按 `mcp_server_allow_high_risk`（默认关）
  不发布**，`Guard` 规则照常生效；实测默认只暴露 31 个只读/自动级工具，`exec_command`、
  `write_file`、`firewall_rule` 等不在其中。
- **策略**：控制面必须允许节点发布/调用 `mcp://opsmini.*`。OpsAnt 模板 `install/conf/agentmesh/policy.json`
  已同时包含 `a2a://opsmini.*` 与 `mcp://opsmini.*`；旧策略只有 a2a 时，发布 MCP 会被控制面拒绝
  （`mcp_error` 会给出原因，A2A 不受影响）。
- **命名**：网格上一个服务名只能对应一种类型，所以 MCP 服务名是 A2A 服务名加 `-mcp` 后缀
  （`opsmini.<host>` → `opsmini.<host>-mcp`），策略模式 `mcp://opsmini.*` 同时覆盖两者。
- **即时生效**：切换 `mcp_server_enabled` 或重置 MCP token 后，运行中的 Mesh 会立即重新发布
  MCP 服务（无需重连或重启）；MCP 禁用时 `mcp://` 服务随之撤销，A2A 不受影响。

## 6. 状态与错误排查

`GET /api/v1/agent-config` 的 `overall` 取值：`stopped`（未接入）/ `connecting` / `failed` /
`degraded`（gRPC 正常、Mesh 未就绪）/ `ok`；`mesh` 字段含 `peer_id`、`service_name`、`a2a_url`、
`mcp_service_name`、`mcp_url`、`mcp_error`、`routers`、`credential_expiry`、`enrolled`、`error`。

| 现象 | 常见原因与处理 |
|---|---|
| `error` 含 `Label not permitted` | OpsAnt 控制面策略的 `allowed_labels` 不含当前标签（默认只允许 `role` / `site` / `agent_id`）。改 `policy.json` 或去掉额外标签 |
| `error` 含 `证书` / `x509` | 控制面证书 SAN 不含节点访问用的 IP。在 OpsAnt 主机改 `AGENTMESH_EXTERNAL_URL` 后重跑安装/升级脚本会自动重签 |
| `degraded` 且 `routers=0` | 节点连不上控制面 `8012`：检查出站防火墙、安全组、控制面是否在跑 |
| `overall=ok` 但 `routers=0` | 已注册但没连上路由器：多为 8012 的 `/tls/ws` 被代理拦截（不应经过 nginx，由 `agentmesh-one` 直接 TLS） |
| 委托返回 `目标主机不在 Mesh 上在线` | 对方 OpsMini 未启动、未接入 OpsAnt，或控制面节点表里被标为离线/封禁 |
| 委托返回 `任务执行失败：…` | 任务已到达对方执行器，对方本机 AI 配置或执行出错；看对方面板的 AI 配置/日志 |
| `mcp_error` 含 `permission denied` / `not allowed to publish` | 控制面策略不允许发布 `mcp://opsmini.*`：更新 `policy.json`（需对已有控制面走 `POST /policies` 或控制台），或先只用 A2A |
| `mcp_error` 含 `connect to backend` / `401` | 面板 `/mcp` 不可达或被拒：确认 MCP Server 已启用、服务监听在 `LocalPanelMCPURL` 推导的地址上（容器/反代场景注意 loopback 端口一致） |
| Mesh 里看不到 `mcp://…-mcp` | `mcp_server_enabled` 为关；或用旧策略只放行 `a2a://`；改设置后需重连「接入 OpsAnt」或重启面板 |

日志关键字：`mesh: joined control plane … as peer …`、`mesh: 加入 Agent Mesh 失败：…`。

## 7. 已知限制

- 上游 `sdk/meshnet` v0.4.0 只能发布 `a2a://` 与 `acp://`，**没有 `ListenMCP`**。OpsMini 在
  `third_party/agentmesh/` 内维护了一份 agentmesh 模块副本（`go.mod` 里 `replace
  github.com/google/agentmesh => ./third_party/agentmesh`），只新增了 `sdk/meshnet/mcp.go`
  的 `ListenMCP`（复用上游 `node.MCPService`，支持网格原生 MCP 流与 HTTP 路由两条路径）。
  升级 agentmesh 时需要把上游变更合回该副本；同一服务名不能同时承载两种类型，所以 MCP 服务名
  是 `<A2A 服务名>-mcp`（如 `opsmini.web-01-mcp`）。
- MCP 远程调用的审计记录调用方身份（`mesh:<principal|email>@<peer 短码>`，归属头仅信任回环地址）；
  直接访问 `/mcp` 的客户端仍记为 `mcp-client`。
- Agent Mesh 本身仍是 pre-1.0；控制面多副本 HA、多 mesh 舰队管理不在当前范围。
- 没有把 OIDC 用户身份带进 Mesh 凭据的场景下，审计只能追到 **peerID**（哪个 OpsAnt 调用方 / 哪个节点）；
  AI 助手委托时 OpsAnt 侧记录了对话用户，但 Mesh 侧凭证不含个人信息。

## 8. 本地联调（不依赖 OpsAnt 部署）

```bash
# 1) 控制面 + 路由器（开发模式，http 仅限 loopback）
go run github.com/google/agentmesh/cmd/agentmesh-one --data-dir ./meshdata --bind-address 127.0.0.1 --port 18080

# 2) opsmini-server 指向它（会编译进镜像的同一二进制）
opsmini-server -listen 127.0.0.1:14507 -http 127.0.0.1:14508 -token test-token \
  -mesh-url http://127.0.0.1:18080 -mesh-admin-token "$(cat meshdata/admin-token)" \
  -mesh-labels "role=opsmini,site=lab" -mesh-caller-state ./caller

# 3) OpsMini 的 config.yaml 按原来的方式填 agent.server_addr / server_token 即可
opsmini -config config.yaml

# 4) 验证
curl -s http://127.0.0.1:14508/mesh/agents          # services 含 a2a://opsmini.<host> 与 mcp://opsmini.<host>-mcp
curl -s -X POST http://127.0.0.1:14508/mesh/call -H 'Content-Type: application/json' \
  -d '{"service":"opsmini.<host>","message":"你好，请回复当前主机状态"}'
```

验证 `mcp://` 发布与远程调用（需要任意一个网格成员身份来暴露 `discover_remote_services` /
`call_remote_tool`；`agentmesh-node` 的 `/mcp` 或 `meshnet.Server.MCPHandler()` 均可）：

```bash
# 控制面向 admin API 申请一次性节点令牌（role=mesh:role:node），以它入网一个调用方，
# 把 srv.MCPHandler() 挂在 http://127.0.0.1:18095/mcp，然后用 agentmesh 的 mcp-client：
mcp-client -url http://127.0.0.1:18095/mcp -tool discover_remote_services -args '{"type":"mcp"}'
mcp-client -url http://127.0.0.1:18095/mcp -tool find_remote_tools \
  -args '{"service_name":"opsmini.<host>-mcp"}'
mcp-client -url http://127.0.0.1:18095/mcp -tool call_remote_tool \
  -args '{"peer_id":"<目标 peer_id>","tool_name":"mcp://opsmini.<host>-mcp/sys_overview","arguments":{}}'
```

单元测试：`go test ./internal/mesh/ ./internal/agent/ ./internal/service/`。
