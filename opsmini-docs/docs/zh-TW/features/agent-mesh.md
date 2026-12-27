# Agent Mesh

OpsMini 內嵌 [Agent Mesh](https://github.com/google/agentmesh) 的 Go SDK：接入 OpsAnt 後自動成為網格成員，對外發布一個 A2A 運維 Agent 和一個 MCP 工具集，供網格內其它成員發現、委託與呼叫。

接入過程不需要額外設定——照常填「接入 OpsAnt」即可。不接入 OpsAnt（或對端不支援 Mesh）時，Mesh 完全不啟用：不建目錄、不建連線、不監聽埠，其餘功能不受影響。

## 接入後得到什麼

| 服務名 | 類型 | 說明 |
|---|---|---|
| `a2a://opsmini.<主機名>` | A2A Agent | 接受網格內其它成員委託的運維任務，交給本機 AI Agent 執行 |
| `mcp://opsmini.<主機名>-mcp` | MCP 工具集 | 面板 `/mcp` 的網格映射，隨面板「MCP Server」開關發布 |

接入方式三選一：

- 安裝腳本參數：`--server-addr <opsant-ip>:4507 --server-token <token>`（Windows：`-ServerAddr` / `-ServerToken`）
- 面板「設定 → 接入 OpsAnt」填寫位址與 Token 並儲存
- 已經接入 OpsAnt 的主機，控制面支援 Mesh 時會自動升級加入，無需重新填寫

Mesh 的控制面位址、加入權杖、服務名、標籤與 CA 憑證全部由 OpsAnt 在註冊回應中下發，面板裡沒有單獨的 Mesh 設定項，`config.yaml` 也沒有新增欄位。

## 網路要求

- 只需要**出站**存取 OpsAnt：
  - `4507`：gRPC（註冊 / 心跳）
  - `8012`：HTTPS / WSS（Agent Mesh 控制面與路由器）
- **不需要開放任何入站埠**
- 節點間資料走 libp2p：能直連就直連，否則經控制面路由器中繼（端到端加密，路由器讀不到內容）

## 執行邊界與安全

- A2A 入站任務按無人值守口徑執行：需人工確認（confirm 級）的工具**直接拒絕**，只放行唯讀 / 自動級工具——遠端委託不能繞過審批執行高危寫操作
- MCP 工具集與面板共用同一套設定：「MCP Server」關閉時不發布；高危工具仍受「允許 MCP 高危操作」（預設關）限制
- 切換 MCP 開關或重設 MCP Token 後即時重新發布，無需重連或重啟
- 遠端 MCP 呼叫的稽核記錄呼叫方身分（`mesh:<principal>@<peer>`）；A2A 會話標題帶呼叫方資訊，便於追溯來源
- 目標機 OpsMini 未設定 AI 模型時，回傳明確的「AI API Key 未設定」錯誤，而不是空結果

## 狀態與排查

面板「設定 → 接入 OpsAnt」卡片顯示綜合狀態：

| 狀態 | 含義 |
|---|---|
| 未接入（`stopped`） | 未設定位址，或已斷開 |
| 連線中（`connecting`） | gRPC 連線建立中 |
| 部分可用（`degraded`） | gRPC 正常，Mesh 未就緒（看 `mesh.error`） |
| 已連線（`ok`） | gRPC 與 Mesh 均正常 |
| 失敗（`failed`） | 連線失敗（看 `link_error`） |

「進階資訊」摺疊區展示 Mesh 服務名、節點 ID、已連路由器數、憑證到期時間與錯誤資訊。

常見問題：

| 現象 | 原因與處理 |
|---|---|
| `degraded` 且路由器數為 0 | 節點連不上控制面 `8012`：檢查出站防火牆 / 安全群組 / 控制面是否在執行 |
| `憑證` / `x509` 錯誤 | 控制面憑證 SAN 不含節點存取用的 IP，在 OpsAnt 主機確認 `AGENTMESH_EXTERNAL_URL` |
| `mcp_error` 含 `permission denied` | 控制面策略未放行 `mcp://opsmini.*`，更新 `policy.json` |
| 目標主機不在 Mesh 上線 | 對方未啟動、未接入 OpsAnt，或在控制面被標為離線 / 封禁 |
| 委託回傳「AI API Key 未設定」 | 任務已到對方執行器，對方面板未設定 AI 模型 |

日誌關鍵字：`mesh: joined control plane … as peer …`、`mesh: 加入 Agent Mesh 失敗：…`

## 資料目錄

Mesh 狀態儲存在 `<資料目錄>/mesh/`（目錄權限 `0700`）：

| 檔案 | 說明 |
|---|---|
| `identity.key` | 節點 Ed25519 私鑰，**遺失等於身分遺失** |
| `credential.json` | 控制面簽發的憑證，自動續期 |
| `ca.pem` | OpsAnt 下發的私有 CA |
| `agent.db` | meshnet 內部狀態 |

在面板上**斷開接入**（儲存空位址）會停止 Mesh 並清空整個 `mesh/` 目錄，下次接入視為新節點。重裝或遷移需要保留身分時請一併備份該目錄。
