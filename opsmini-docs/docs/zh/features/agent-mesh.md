# Agent Mesh

OpsMini 内嵌 [Agent Mesh](https://github.com/google/agentmesh) 的 Go SDK：接入 OpsAnt 后自动成为网格成员，对外发布一个 A2A 运维 Agent 和一个 MCP 工具集，供网格内其它成员发现、委托与调用。

接入过程不需要额外配置——照常填「接入 OpsAnt」即可。不接入 OpsAnt（或对端不支持 Mesh）时，Mesh 完全不启用：不建目录、不建连接、不监听端口，其余功能不受影响。

## 接入后得到什么

| 服务名 | 类型 | 说明 |
|---|---|---|
| `a2a://opsmini.<主机名>` | A2A Agent | 接受网格内其它成员委托的运维任务，交给本机 AI Agent 执行 |
| `mcp://opsmini.<主机名>-mcp` | MCP 工具集 | 面板 `/mcp` 的网格映射，随面板「MCP Server」开关发布 |

接入方式三选一：

- 安装脚本参数：`--server-addr <opsant-ip>:4507 --server-token <token>`（Windows：`-ServerAddr` / `-ServerToken`）
- 面板「设置 → 接入 OpsAnt」填写地址与 Token 并保存
- 已经接入 OpsAnt 的主机，控制面支持 Mesh 时会自动升级加入，无需重新填写

Mesh 的控制面地址、加入令牌、服务名、标签与 CA 证书全部由 OpsAnt 在注册应答中下发，面板里没有单独的 Mesh 配置项，`config.yaml` 也没有新增字段。

## 网络要求

- 只需要**出站**访问 OpsAnt：
  - `4507`：gRPC（注册 / 心跳）
  - `8012`：HTTPS / WSS（Agent Mesh 控制面与路由器）
- **不需要开放任何入站端口**
- 节点间数据走 libp2p：能直连就直连，否则经控制面路由器中继（端到端加密，路由器读不到内容）

## 执行边界与安全

- A2A 入站任务按无人值守口径执行：需人工确认（confirm 级）的工具**直接拒绝**，只放行只读 / 自动级工具——远程委托不能绕过审批执行高危写操作
- MCP 工具集与面板共用同一套设置：「MCP Server」关闭时不发布；高危工具仍受「允许 MCP 高危操作」（默认关）限制
- 切换 MCP 开关或重置 MCP Token 后即时重新发布，无需重连或重启
- 远端 MCP 调用的审计记录调用方身份（`mesh:<principal>@<peer>`）；A2A 会话标题带调用方信息，便于追溯来源
- 目标机 OpsMini 未配置 AI 模型时，返回明确的「AI API Key 未配置」错误，而不是空结果

## 状态与排查

面板「设置 → 接入 OpsAnt」卡片显示综合状态：

| 状态 | 含义 |
|---|---|
| 未接入（`stopped`） | 未配置地址，或已断开 |
| 连接中（`connecting`） | gRPC 连接建立中 |
| 部分可用（`degraded`） | gRPC 正常，Mesh 未就绪（看 `mesh.error`） |
| 已连接（`ok`） | gRPC 与 Mesh 均正常 |
| 失败（`failed`） | 连接失败（看 `link_error`） |

「高级信息」折叠区展示 Mesh 服务名、节点 ID、已连路由器数、凭证到期时间与错误信息。

常见问题：

| 现象 | 原因与处理 |
|---|---|
| `degraded` 且路由器数为 0 | 节点连不上控制面 `8012`：检查出站防火墙 / 安全组 / 控制面是否在运行 |
| `证书` / `x509` 错误 | 控制面证书 SAN 不含节点访问用的 IP，在 OpsAnt 主机确认 `AGENTMESH_EXTERNAL_URL` |
| `mcp_error` 含 `permission denied` | 控制面策略未放行 `mcp://opsmini.*`，更新 `policy.json` |
| 目标主机不在 Mesh 上在线 | 对方未启动、未接入 OpsAnt，或在控制面被标为离线 / 封禁 |
| 委托返回「AI API Key 未配置」 | 任务已到对方执行器，对方面板未配置 AI 模型 |

日志关键字：`mesh: joined control plane … as peer …`、`mesh: 加入 Agent Mesh 失败：…`

## 数据目录

Mesh 状态保存在 `<数据目录>/mesh/`（目录权限 `0700`）：

| 文件 | 说明 |
|---|---|
| `identity.key` | 节点 Ed25519 私钥，**丢失等于身份丢失** |
| `credential.json` | 控制面签发的凭证，自动续期 |
| `ca.pem` | OpsAnt 下发的私有 CA |
| `agent.db` | meshnet 内部状态 |

在面板上**断开接入**（保存空地址）会停止 Mesh 并清空整个 `mesh/` 目录，下次接入视为新节点。重装或迁移需要保留身份时请一并备份该目录。
