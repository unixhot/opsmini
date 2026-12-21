package v1

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/opsmini/opsmini/internal/aiagent"
	"github.com/opsmini/opsmini/internal/pkg/response"
	"github.com/opsmini/opsmini/internal/repository"
)

// Settings gives the agent endpoints access to the panel settings and secrets.
type Settings struct {
	Get    func(key string) string
	Set    func(map[string]string) error
	Ensure func(key string) (string, error)
}

// AgentDeps groups the AgentHandler dependencies.
type AgentDeps struct {
	Agent      *aiagent.Agent
	Store      *aiagent.Store
	Approver   *aiagent.Approver
	UsernameOf func(uint) string

	// PolicyGet / PolicySet read and write the per-tool policy overrides.
	PolicyGet func() map[string]string
	PolicySet func(map[string]string) error

	// MCPStatus reports the state of the outbound MCP connections (M8-C).
	MCPStatus func() []aiagent.MCPStatus
	// MCPServerToken returns the token that protects the inbound MCP endpoint (M8-F).
	MCPServerToken func() string
	// OnMCPConfigChanged is called after the inbound MCP endpoint settings are
	// updated (enabled / rotated token), so the mesh runtime can republish
	// mcp:// with the new configuration without a reconnect. Optional.
	OnMCPConfigChanged func()
	Settings           Settings
	// DataDir returns the panel data directory (holds the archived reports).
	DataDir func() string
	// Memories manages the cross-session memory table. Nil hides the endpoints.
	Memories *repository.MemoryRepo
}

// AgentHandler serves the AI Agent endpoints: streaming ReAct chat, the
// human-in-the-loop approval callback, session history and tool inventory.
type AgentHandler struct {
	deps AgentDeps
}

// NewAgentHandler constructs an AgentHandler.
func NewAgentHandler(deps AgentDeps) *AgentHandler {
	return &AgentHandler{deps: deps}
}

// SetMCPChangeHook registers a callback fired after the inbound MCP endpoint
// settings change. The mesh runtime uses it to republish mcp:// in place.
func (h *AgentHandler) SetMCPChangeHook(fn func()) {
	h.deps.OnMCPConfigChanged = fn
}

// agentChatReq is the agent chat request body.
type agentChatReq struct {
	SessionID string `json:"session_id"`
	Message   string `json:"message" binding:"required"`
	Context   string `json:"context"`
	DeepThink bool   `json:"deep_think"`
}

// approveReq is the approval decision body.
type approveReq struct {
	ApprovalID string `json:"approval_id" binding:"required"`
	Approved   bool   `json:"approved"`
}

// contextOf reads the authenticated identity from the Gin context.
func (h *AgentHandler) contextOf(c *gin.Context) (uint, string, string) {
	var uid uint
	if v, ok := c.Get("userID"); ok {
		if id, ok := v.(uint); ok {
			uid = id
		}
	}
	var role string
	if v, ok := c.Get("role"); ok {
		if r, ok := v.(string); ok {
			role = r
		}
	}
	name := ""
	if h.deps.UsernameOf != nil && uid > 0 {
		name = h.deps.UsernameOf(uid)
	}
	return uid, role, name
}

// sseWriter prepares an SSE response and returns the event sink.
func sseWriter(c *gin.Context) (func(aiagent.Event), bool) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		response.Error(c, 500, response.CodeInternal, "streaming unsupported")
		return nil, false
	}
	return func(e aiagent.Event) {
		data, err := json.Marshal(e)
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", data); err != nil {
			return
		}
		flusher.Flush()
	}, true
}

// Chat POST /ai/agent/chat - streaming ReAct conversation (SSE).
func (h *AgentHandler) Chat(c *gin.Context) {
	var req agentChatReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, response.CodeInvalidParam, err.Error())
		return
	}
	sink, ok := sseWriter(c)
	if !ok {
		return
	}
	uid, role, name := h.contextOf(c)
	opt := aiagent.RunOptions{
		SessionID: req.SessionID,
		UserID:    uid,
		Username:  name,
		RoleName:  role,
		Context:   req.Context,
		DeepThink: req.DeepThink,
		Emitter:   aiagent.EmitterFunc(sink),
	}
	res, err := h.deps.Agent.Send(c.Request.Context(), opt, req.Message)
	if err != nil {
		sessionID := req.SessionID
		if res != nil {
			sessionID = res.SessionID
		}
		sink(aiagent.Event{Type: aiagent.EventError, SessionID: sessionID, Message: err.Error()})
	}
	done := aiagent.Event{Type: aiagent.EventDone}
	if res != nil {
		done.SessionID = res.SessionID
		done.Pending = res.Suspended
	}
	sink(done)
}

// Approve POST /ai/agent/approve - resume a suspended run (SSE).
func (h *AgentHandler) Approve(c *gin.Context) {
	var req approveReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, response.CodeInvalidParam, err.Error())
		return
	}
	sink, ok := sseWriter(c)
	if !ok {
		return
	}
	uid, role, name := h.contextOf(c)
	opt := aiagent.RunOptions{
		UserID:   uid,
		Username: name,
		RoleName: role,
		Emitter:  aiagent.EmitterFunc(sink),
	}
	res, err := h.deps.Agent.Resume(c.Request.Context(), opt, req.ApprovalID, req.Approved)
	if err != nil {
		sessionID := ""
		if res != nil {
			sessionID = res.SessionID
		}
		sink(aiagent.Event{Type: aiagent.EventError, SessionID: sessionID, Message: err.Error()})
	}
	done := aiagent.Event{Type: aiagent.EventDone}
	if res != nil {
		done.SessionID = res.SessionID
		done.Pending = res.Suspended
	}
	sink(done)
}

// Sessions GET /ai/agent/sessions
func (h *AgentHandler) Sessions(c *gin.Context) {
	uid, _, _ := h.contextOf(c)
	list, err := h.deps.Store.ListSessions(uid, 100)
	if err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	response.OK(c, gin.H{"sessions": list})
}

// SessionMessages GET /ai/agent/sessions/:id/messages
func (h *AgentHandler) SessionMessages(c *gin.Context) {
	uid, _, _ := h.contextOf(c)
	id := c.Param("id")
	sess, err := h.deps.Store.GetSession(id, uid)
	if err != nil {
		response.Error(c, 404, response.CodeNotFound, err.Error())
		return
	}
	msgs, err := h.deps.Store.History(id, 0)
	if err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	pending, _ := h.deps.Approver.Pending(id)
	response.OK(c, gin.H{"session": sess, "messages": msgs, "pending": pending})
}

// DeleteSession DELETE /ai/agent/sessions/:id
func (h *AgentHandler) DeleteSession(c *gin.Context) {
	uid, _, _ := h.contextOf(c)
	if err := h.deps.Store.DeleteSession(c.Param("id"), uid); err != nil {
		response.Error(c, 404, response.CodeNotFound, err.Error())
		return
	}
	response.OK(c, gin.H{"deleted": true})
}

// Tools GET /ai/agent/tools - the tool inventory with risk levels and policies.
func (h *AgentHandler) Tools(c *gin.Context) {
	_, role, _ := h.contextOf(c)
	pol := map[string]string{}
	if h.deps.PolicyGet != nil {
		pol = h.deps.PolicyGet()
	}
	type toolView struct {
		Name        string `json:"name"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Risk        string `json:"risk"`
		Perm        string `json:"perm"`
		Source      string `json:"source"`
		Policy      string `json:"policy"`
	}
	out := make([]toolView, 0, h.deps.Agent.Registry().Len())
	for _, t := range h.deps.Agent.Registry().List() {
		p := pol[t.Name]
		if p == "" {
			p = aiagent.PolicyFor(t, "").String()
		}
		if t.Risk == aiagent.RiskForbidden {
			p = aiagent.PolicyDeny.String()
		}
		out = append(out, toolView{
			Name: t.Name, Title: t.Title, Description: t.Description,
			Risk: t.Risk.String(), Perm: t.Perm, Source: t.Source, Policy: p,
		})
	}
	response.OK(c, gin.H{"tools": out, "role": role, "mcp": h.statusOfMCP()})
}

// statusOfMCP returns the MCP connection status (empty when MCP is not wired).
func (h *AgentHandler) statusOfMCP() []aiagent.MCPStatus {
	if h.deps.MCPStatus == nil {
		return nil
	}
	return h.deps.MCPStatus()
}

// toolPolicyReq is the per-tool policy update body.
type toolPolicyReq struct {
	Policies map[string]string `json:"policies"`
}

// SetToolPolicy PUT /ai/agent/tools/policy
func (h *AgentHandler) SetToolPolicy(c *gin.Context) {
	var req toolPolicyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, response.CodeInvalidParam, err.Error())
		return
	}
	current := map[string]string{}
	if h.deps.PolicyGet != nil {
		current = h.deps.PolicyGet()
	}
	for name, policy := range req.Policies {
		t, ok := h.deps.Agent.Registry().Get(name)
		if !ok {
			response.Error(c, 400, response.CodeInvalidParam, "未知工具："+name)
			return
		}
		switch policy {
		case "auto":
			// High-risk and forbidden tools can never run unattended.
			if t.Risk == aiagent.RiskHighWrite || t.Risk == aiagent.RiskForbidden {
				response.Error(c, 400, response.CodeInvalidParam,
					fmt.Sprintf("工具 %s 属于高危操作，不允许设置为免确认", name))
				return
			}
			current[name] = "auto"
		case "confirm", "deny":
			current[name] = policy
		case "":
			delete(current, name)
		default:
			response.Error(c, 400, response.CodeInvalidParam, "无效策略："+policy)
			return
		}
	}
	if h.deps.PolicySet != nil {
		if err := h.deps.PolicySet(current); err != nil {
			response.Error(c, 500, response.CodeInternal, err.Error())
			return
		}
	}
	response.OK(c, gin.H{"policies": current})
}

// ResetSession DELETE /ai/agent/messages - clear the transcript of a session
// without deleting the session itself.
func (h *AgentHandler) ResetSession(c *gin.Context) {
	uid, _, _ := h.contextOf(c)
	id := strings.TrimSpace(c.Query("session_id"))
	if id == "" {
		response.Error(c, 400, response.CodeInvalidParam, "缺少 session_id")
		return
	}
	if _, err := h.deps.Store.GetSession(id, uid); err != nil {
		response.Error(c, 404, response.CodeNotFound, err.Error())
		return
	}
	if err := h.deps.Store.Repository().DeleteSession(id); err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	response.OK(c, gin.H{"reset": true})
}

// ConfigInfo GET /ai/agent/config - the runtime agent configuration and health.
func (h *AgentHandler) ConfigInfo(c *gin.Context) {
	modelReady := h.deps.Agent.LLM().Validate() == nil
	response.OK(c, gin.H{
		"max_steps":            h.deps.Agent.MaxSteps(),
		"approval_ttl_seconds": int(h.deps.Approver.TTL().Seconds()),
		"tool_count":           h.deps.Agent.Registry().Len(),
		"model_ready":          modelReady,
	})
}

// mcpServerState reads the inbound MCP server configuration from the panel settings.
func (h *AgentHandler) mcpServerState() (enabled, allowHigh bool) {
	enabled = true // exposed by default, but always protected by a bearer token
	allowHigh = false
	if h.deps.Settings.Get != nil {
		if v := h.deps.Settings.Get("mcp_server_enabled"); v == "false" || v == "0" {
			enabled = false
		}
		if v := h.deps.Settings.Get("mcp_server_allow_high_risk"); v == "true" || v == "1" {
			allowHigh = true
		}
	}
	return enabled, allowHigh
}

// MCPServerInfo GET /ai/agent/mcp-server - the inbound MCP endpoint config (M8-F).
func (h *AgentHandler) MCPServerInfo(c *gin.Context) {
	enabled, allowHigh := h.mcpServerState()
	token := ""
	if h.deps.MCPServerToken != nil {
		token = h.deps.MCPServerToken()
	}
	highRisk := 0
	for _, t := range h.deps.Agent.Registry().List() {
		if t.Risk == aiagent.RiskHighWrite {
			highRisk++
		}
	}
	response.OK(c, gin.H{
		"enabled":              enabled,
		"allow_high_risk":      allowHigh,
		"token":                token,
		"endpoint":             "/mcp",
		"high_risk_tool_count": highRisk,
	})
}

// mcpServerUpdateReq is the inbound MCP endpoint update body.
type mcpServerUpdateReq struct {
	Enabled       *bool `json:"enabled"`
	AllowHighRisk *bool `json:"allow_high_risk"`
	RotateToken   bool  `json:"rotate_token"`
}

// UpdateMCPServer PUT /ai/agent/mcp-server
func (h *AgentHandler) UpdateMCPServer(c *gin.Context) {
	var req mcpServerUpdateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, response.CodeInvalidParam, err.Error())
		return
	}
	if h.deps.Settings.Set == nil {
		response.Error(c, 500, response.CodeInternal, "设置服务不可用")
		return
	}
	kv := map[string]string{}
	if req.Enabled != nil {
		kv["mcp_server_enabled"] = boolText(*req.Enabled)
	}
	if req.AllowHighRisk != nil {
		kv["mcp_server_allow_high_risk"] = boolText(*req.AllowHighRisk)
	}
	if req.RotateToken {
		token, err := newSecretToken()
		if err != nil {
			response.Error(c, 500, response.CodeInternal, err.Error())
			return
		}
		kv["mcp_server_token"] = token
	}
	if len(kv) == 0 {
		response.Error(c, 400, response.CodeInvalidParam, "没有需要更新的字段")
		return
	}
	if err := h.deps.Settings.Set(kv); err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	if h.deps.OnMCPConfigChanged != nil {
		h.deps.OnMCPConfigChanged()
	}
	h.MCPServerInfo(c)
}

// boolText renders a boolean as the setting value stored in the database.
func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// newSecretToken generates a random hex token for the MCP endpoint.
func newSecretToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// SessionReport GET /ai/agent/sessions/:id/report - download the Markdown report
// of a session (works for scheduled task reports and for ad-hoc conversations).
func (h *AgentHandler) SessionReport(c *gin.Context) {
	uid, _, _ := h.contextOf(c)
	id := c.Param("id")
	sess, err := h.deps.Store.GetSession(id, uid)
	if err != nil {
		response.Error(c, 404, response.CodeNotFound, err.Error())
		return
	}
	msgs, err := h.deps.Store.History(id, 0)
	if err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	steps, tools := 0, 0
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		steps++
		tools += len(m.ToolCalls)
	}
	meta := aiagent.ReportMeta{
		Prompt: firstUserMessage(msgs),
		Steps:  steps,
		Tools:  tools,
		Status: "success",
	}

	// One report, two renderings: HTML is the default because it opens straight
	// in a browser and carries its own styling; Markdown stays available for
	// scripts and diffs.
	if strings.EqualFold(c.Query("format"), "md") {
		md, err := h.deps.Store.BuildReport(id, meta)
		if err != nil {
			response.Error(c, 500, response.CodeInternal, err.Error())
			return
		}
		writeReport(c, reportFilename(sess.Title, "md"), "md", []byte(md), false)
		return
	}
	html, err := h.deps.Store.BuildReportHTML(id, meta)
	if err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	writeReport(c, reportFilename(sess.Title, "html"), "html", []byte(html), c.Query("download") != "")
}

// reportFilename builds a unique, human-readable report file name. Scheduled
// tasks already embed the date in the title ("每日巡检 · 2026-10-16"), so only
// ad-hoc sessions fall back to appending the download date.
func reportFilename(title, ext string) string {
	name := sanitizeReportName(title)
	if !hasDateSuffix(title) {
		name += "-" + time.Now().Format("20060102")
	}
	return name + "." + ext
}

// Reports GET /ai/agent/reports - list the archived AI task reports.
func (h *AgentHandler) Reports(c *gin.Context) {
	files, err := aiagent.ListReports(h.dataDir())
	if err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	response.OK(c, gin.H{"reports": files, "dir": aiagent.ReportsDir(h.dataDir())})
}

// ReportView GET /ai/agent/reports/view?name=... - open an archived report inline.
//
// This endpoint is deliberately reachable with the token in the query string
// (see middleware.AuthQuery) so the browser can open it in a new tab, where no
// Authorization header can be attached. Anything else keeps using the header.
func (h *AgentHandler) ReportView(c *gin.Context) {
	data, base, format, err := h.readArchive(c)
	if err != nil {
		return
	}
	writeReport(c, base, format, data, c.Query("download") != "")
}

// DownloadReport GET /ai/agent/reports/download?name=... - force a download of an
// archived report (same auth rules as ReportView).
func (h *AgentHandler) DownloadReport(c *gin.Context) {
	data, base, format, err := h.readArchive(c)
	if err != nil {
		return
	}
	writeReport(c, base, format, data, true)
}

// readArchive resolves the ?name= parameter and reads the file, writing the error
// response itself when something is wrong.
func (h *AgentHandler) readArchive(c *gin.Context) ([]byte, string, string, error) {
	name := c.Query("name")
	if name == "" {
		response.Error(c, 400, response.CodeInvalidParam, "缺少 name 参数")
		return nil, "", "", errParam
	}
	data, base, format, err := aiagent.ReadReport(h.dataDir(), name)
	if err != nil {
		response.Error(c, 404, response.CodeNotFound, err.Error())
		return nil, "", "", err
	}
	return data, base, format, nil
}

// errParam marks parameter errors already reported to the client.
var errParam = errors.New("invalid param")

// writeReport serves a report file, either inline (opens in the browser) or as an
// attachment. The file name is RFC 5987 encoded so Chinese titles survive.
func writeReport(c *gin.Context, filename, format string, data []byte, download bool) {
	if filename == "" {
		filename = "report." + format
	}
	disposition := "inline"
	if download {
		disposition = "attachment"
	}
	c.Header("Content-Type", aiagent.ContentType(format))
	c.Header("Content-Disposition", disposition+"; filename*=UTF-8''"+url.PathEscape(filename))
	// Reports can contain host internals; keep them out of shared caches.
	c.Header("Cache-Control", "no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	// The HTML is generated from host-derived text; a strict CSP is a second line
	// of defence behind the escaping done by the renderer.
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:")
	c.Data(http.StatusOK, aiagent.ContentType(format), data)
}

// dataDir resolves the panel data directory.
func (h *AgentHandler) dataDir() string {
	if h.deps.DataDir == nil {
		return ""
	}
	return h.deps.DataDir()
}

// firstUserMessage returns the first user message of a transcript.
func firstUserMessage(msgs []aiagent.Message) string {
	for _, m := range msgs {
		if m.Role == "user" {
			return m.Content
		}
	}
	return ""
}

// hasDateSuffix reports whether the title already ends with a YYYY-MM-DD date,
// which scheduled task titles do ("每日主机巡检 · 2026-10-16").
func hasDateSuffix(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 10 {
		return false
	}
	tail := s[len(s)-10:]
	// Expect 2026-10-16.
	if tail[4] != '-' || tail[7] != '-' {
		return false
	}
	for i, ch := range tail {
		if i == 4 || i == 7 {
			continue
		}
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// sanitizeReportName keeps a report filename free of path separators and control
// characters (task names are usually Chinese, which is fine).
func sanitizeReportName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("/", "-", "\\", "-", ":", "-", "*", "-", "?", "-", "\"", "-",
		"<", "-", ">", "-", "|", "-", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	if s == "" {
		s = "report"
	}
	if len([]rune(s)) > 60 {
		s = string([]rune(s)[:60])
	}
	return s
}

// Memories GET /ai/memories - lists what the agent has learned about this host.
func (h *AgentHandler) Memories(c *gin.Context) {
	if h.deps.Memories == nil {
		response.OK(c, gin.H{"list": []any{}, "total": 0, "limit": 0})
		return
	}
	list, err := h.deps.Memories.List(500)
	if err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	total, _ := h.deps.Memories.Count()
	response.OK(c, gin.H{"list": list, "total": total, "limit": 500})
}

// DeleteMemory DELETE /ai/memories/:id - forgets one fact.
func (h *AgentHandler) DeleteMemory(c *gin.Context) {
	if h.deps.Memories == nil {
		response.Error(c, 404, response.CodeNotFound, "跨会话记忆未启用")
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		response.Error(c, 400, response.CodeInvalidParam, "无效的记忆 ID")
		return
	}
	if err := h.deps.Memories.Delete(uint(id)); err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	response.OK(c, nil)
}

// ClearMemories DELETE /ai/memories - forgets everything.
func (h *AgentHandler) ClearMemories(c *gin.Context) {
	if h.deps.Memories == nil {
		response.Error(c, 404, response.CodeNotFound, "跨会话记忆未启用")
		return
	}
	n, err := h.deps.Memories.Clear()
	if err != nil {
		response.Error(c, 500, response.CodeInternal, err.Error())
		return
	}
	response.OK(c, gin.H{"deleted": n})
}
