// Package router assembles routes and dependency injection.
package router

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/opsmini/opsmini/internal/agent"
	"github.com/opsmini/opsmini/internal/aiagent"
	v1 "github.com/opsmini/opsmini/internal/api/v1"
	"github.com/opsmini/opsmini/internal/backup"
	"github.com/opsmini/opsmini/internal/config"
	"github.com/opsmini/opsmini/internal/drill"
	"github.com/opsmini/opsmini/internal/mesh"
	"github.com/opsmini/opsmini/internal/middleware"
	"github.com/opsmini/opsmini/internal/model"
	"github.com/opsmini/opsmini/internal/pkg/jwt"
	"github.com/opsmini/opsmini/internal/plugin"
	"github.com/opsmini/opsmini/internal/repository"
	"github.com/opsmini/opsmini/internal/safety"
	"github.com/opsmini/opsmini/internal/service"
	"github.com/opsmini/opsmini/web"
)

// New constructs the Gin engine and registers routes. version is the build version, exposed via healthz for silent version detection by the frontend.
// agentMgr manages the Agent gRPC client lifecycle, allowing runtime reconfiguration of the OpsAnt link.
func New(cfg *config.Config, db *gorm.DB, metrics *service.MetricCollector, version string, agentMgr *agent.Manager) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	// 默认不信任任何转发头，避免客户端伪造 X-Forwarded-For / X-Real-IP 绕过登录限流；
	// 部署在反向代理后时，用 OPSMINI_TRUSTED_PROXIES 显式配置可信代理 IP/CIDR（逗号分隔）。
	var trustedProxies []string
	if raw := strings.TrimSpace(os.Getenv("OPSMINI_TRUSTED_PROXIES")); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			if one := strings.TrimSpace(item); one != "" {
				trustedProxies = append(trustedProxies, one)
			}
		}
	}
	if err := r.SetTrustedProxies(trustedProxies); err != nil {
		log.Printf("invalid OPSMINI_TRUSTED_PROXIES, fallback to no trusted proxy: %v", err)
		_ = r.SetTrustedProxies(nil)
	}

	// Modules with no working implementation on this platform answer 501 with a
	// reason instead of returning empty data or shelling out to missing commands.
	if blocked := unsupportedPrefixes(); len(blocked) > 0 {
		r.Use(func(c *gin.Context) {
			p := c.Request.URL.Path
			for _, prefix := range blocked {
				if p == prefix || strings.HasPrefix(p, prefix+"/") {
					c.JSON(http.StatusNotImplemented, gin.H{
						"code":    50101,
						"message": "该功能在当前操作系统上不支持",
					})
					c.Abort()
					return
				}
			}
			c.Next()
		})
	}

	// Custom error pages (404 / 500) read the embedded error.html template and replace placeholders.
	errorHTML, _ := web.FS.ReadFile("error.html")
	serveErrorPage := func(c *gin.Context, status int, code, title, msg string) {
		html := string(errorHTML)
		if html == "" {
			html = "<!DOCTYPE html><html><head><meta charset='utf-8'><title>" + code + "</title></head><body style='font-family:sans-serif;text-align:center;padding:60px'><h1 style='font-size:64px;color:#4f6ef7'>" + code + "</h1><h2>" + title + "</h2><p style='color:#667'>" + msg + "</p><a href='/' style='color:#4f6ef7'>返回首页</a></body></html>"
		} else {
			html = strings.ReplaceAll(html, "__CODE__", code)
			html = strings.ReplaceAll(html, "__TITLE__", title)
			html = strings.ReplaceAll(html, "__MSG__", msg)
		}
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		c.Data(status, "text/html; charset=utf-8", []byte(html))
	}
	r.Use(gin.CustomRecovery(func(c *gin.Context, err any) {
		log.Printf("panic recovered: %v", err)
		serveErrorPage(c, http.StatusInternalServerError, "500", "服务器内部错误", "服务器处理请求时发生异常，请稍后重试。")
	}), middleware.CORS())

	// Dependency injection
	userRepo := repository.NewUserRepo(db)
	settingSvc := service.NewSettingService(repository.NewSettingRepo(db))

	// JWT signing key is generated on first start and persisted in the database (not in the config file).
	jwtSecret, err := settingSvc.EnsureSecret("jwt_secret")
	if err != nil {
		log.Printf("warning: ensure jwt secret: %v", err)
	}
	jwtMgr := jwt.NewManager(
		jwtSecret,
		time.Duration(cfg.JWT.AccessTTL)*time.Second,
		time.Duration(cfg.JWT.RefreshTTL)*time.Second,
	)

	// OpsAnt link configuration: panel settings override config.yaml, applied at runtime
	// (Agent reconnect). Constructed here because SSO token verification needs the
	// effective token: config.yaml's agent.server_token is empty on every installation
	// that was connected through the panel instead.
	agentConfigSvc := service.NewAgentConfigService(settingSvc, agentMgr, cfg.Agent, int32(cfg.Server.Port))

	// Host identities accepted in an OpsAnt SSO token. OpsAnt signs with the identity it
	// stores for the host, which is the panel instance ID for OpsMini-managed hosts —
	// os.Hostname() alone therefore never matches. Load-or-create so a data directory
	// that predates the instance ID still yields one.
	instanceID, _ := settingSvc.Get(agent.InstanceIDKey)
	if strings.TrimSpace(instanceID) == "" {
		if id, _ := agent.LoadOrCreateInstanceID(settingSvc, cfg.DataDir()); id != "" {
			instanceID = id
		}
	}

	authSvc := service.NewAuthService(userRepo, jwtMgr, func() bool {
		v, err := settingSvc.Get("mfa_enabled")
		return err == nil && v == "true"
	}, func() bool {
		v, err := settingSvc.Get("allow_opsant_sso")
		// 默认打开：只有显式 "false" 才禁用（未设置/空/"true" 均为开启）
		return err != nil || v == "" || v == "true"
	}, func() string {
		// Resolved per request so a token saved in the panel takes effect immediately.
		_, token, _, _, _ := agentConfigSvc.Current()
		return token
	}, func() []string {
		return []string{instanceID}
	})
	userSvc := service.NewUserService(userRepo)
	// 传角色仓库：创建/编辑用户时校验角色是否存在，避免「角色名写错 → 用户零权限」
	// 这种悄无声息的失败。
	userSvc.SetRoleRepo(repository.NewRoleRepo(db))
	auditSvc := service.NewAuditService(repository.NewAuditLogRepo(db))
	authHandler := v1.NewAuthHandler(authSvc, auditSvc)
	userHandler := v1.NewUserHandler(userSvc)
	roleSvc := service.NewRoleService(repository.NewRoleRepo(db))
	roleHandler := v1.NewRoleHandler(roleSvc)
	auditHandler := v1.NewAuditHandler(auditSvc)
	accessLogRepo := repository.NewAccessLogRepo(db)
	accessLogHandler := v1.NewAccessLogHandler(accessLogRepo)

	sysSvc := service.NewSystemService()
	// 实例 ID 注入到概览接口，仪表盘直接展示，方便从 OpsAnt 反查这台主机。
	if v, err := settingSvc.Get(agent.InstanceIDKey); err == nil {
		sysSvc.InstanceID = v
	}
	dashboardHandler := v1.NewDashboardHandler(sysSvc, metrics)
	systemHandler := v1.NewSystemHandler(sysSvc)
	alertSvc := service.NewAlertService(repository.NewAlertRuleRepo(db))
	alertHandler := v1.NewAlertHandler(alertSvc)
	alertEventRepo := repository.NewAlertEventRepo(db)
	alertEventHandler := v1.NewAlertEventHandler(alertEventRepo)
	notificationRepo := repository.NewNotificationRepo(db)
	notificationSvc := service.NewNotificationService(notificationRepo)
	notificationHandler := v1.NewNotificationHandler(notificationSvc)
	mcpSvc := service.NewMcpService(repository.NewMcpRepo(db))
	mcpHandler := v1.NewMcpHandler(mcpSvc)

	websiteSvc := service.NewWebsiteService(repository.NewWebsiteRepo(db))
	websiteHandler := v1.NewWebsiteHandler(websiteSvc)
	databaseSvc := service.NewDatabaseService(repository.NewDatabaseRepo(db))
	databaseHandler := v1.NewDatabaseHandler(databaseSvc)
	cronSvc := service.NewCronService(repository.NewCronJobRepo(db))
	cronHandler := v1.NewCronHandler(cronSvc)
	crontabSvc := service.NewCrontabService()
	crontabHandler := v1.NewCrontabHandler(crontabSvc)
	fileSvc := service.NewFileService("/")
	// 归档临时文件放在数据目录，别留在 /tmp：用户下载 /tmp 时归档就在被遍历
	// 的目录里，跳过逻辑兜一层，但能从源头上避开更稳。
	fileSvc.SetTmpDir(filepath.Join(cfg.DataDir(), "tmp"))
	fileHandler := v1.NewFileHandler(fileSvc)
	logSvc := service.NewLogService()
	logHandler := v1.NewLogHandler(logSvc)
	terminalHandler := v1.NewTerminalHandler(jwtMgr, roleSvc.HasPerm)
	graphicHandler := v1.NewGraphicHandler(jwtMgr, roleSvc.HasPerm)

	// Host security module
	baselineSvc := service.NewBaselineService(repository.NewBaselineResultRepo(db), sysSvc)
	baselineHandler := v1.NewBaselineHandler(baselineSvc)
	loginSecSvc := service.NewLoginSecurityService()
	loginSecHandler := v1.NewLoginSecurityHandler(loginSecSvc)
	threatSvc := service.NewThreatService(repository.NewThreatFindingRepo(db))
	threatHandler := v1.NewThreatHandler(threatSvc)
	fimSvc := service.NewFimService(repository.NewFimBaselineRepo(db), repository.NewFimChangeRepo(db))
	// 监控路径可由界面上改；未配置时沿用内置的默认文件清单。
	fimSvc.SetSettings(func(key string) string {
		v, _ := settingSvc.Get(key)
		return v
	})
	fimSvc.SetSaver(func(kv map[string]string) error { return settingSvc.Set(kv) })
	fimHandler := v1.NewFimHandler(fimSvc)
	// 容灾演练：往本机注入可恢复的故障，用来回答「auto 模式敢不敢开」。
	// 构造在这里是因为它要拿到 FIM 的监控名单和计划任务服务。
	// FIM 名单的临时增删：木马演练要保证「有人看着」，否则演练结论会从
	// 「Agent 没发现」变成「根本没人看」，那是两个完全不同的结论。
	fimSetPaths := func(patterns, critical []string) error {
		if err := settingSvc.Set(map[string]string{
			"fim_paths":          strings.Join(patterns, ","),
			"fim_critical_paths": strings.Join(critical, ","),
		}); err != nil {
			return err
		}
		return fimSvc.Rebuild()
	}
	drillMgr := drill.New(filepath.Join(cfg.DataDir(), "drill"), drill.Ops(drill.Deps{
		FimWatches: fimSvc.Watches,
		FimWatch: func(path string) error {
			patterns, critical := fimSvc.MonitoredPaths()
			for _, p := range patterns {
				if p == path {
					return nil
				}
			}
			return fimSetPaths(append(patterns, path), append(critical, path))
		},
		FimUnwatch: func(path string) error {
			patterns, critical := fimSvc.MonitoredPaths()
			keepP := make([]string, 0, len(patterns))
			for _, p := range patterns {
				if p != path {
					keepP = append(keepP, p)
				}
			}
			keepC := make([]string, 0, len(critical))
			for _, p := range critical {
				if p != path {
					keepC = append(keepC, p)
				}
			}
			if len(keepP) == len(patterns) && len(keepC) == len(critical) {
				return nil
			}
			return fimSetPaths(keepP, keepC)
		},
		CronCreate: func(name, schedule, command string) (uint, error) {
			j, err := cronSvc.Create(service.CronReq{Name: name, Schedule: schedule, Command: command})
			if err != nil {
				return 0, err
			}
			return j.ID, nil
		},
		CronDelete: cronSvc.Delete,
		CronRunNow: func(id uint) error {
			_, err := cronSvc.RunNow(id)
			return err
		},
	})...)
	drillMgr.SetLogger(log.Printf)
	// 上次进程没能恢复的故障，在服务起来时先清掉——留着就是真故障。
	go drillMgr.Reconcile(context.Background())
	drillHandler := v1.NewDrillHandler(drillMgr, db)

	firewallSvc := service.NewFirewallService(sysSvc, cfg.Server.Port)
	firewallHandler := v1.NewFirewallHandler(firewallSvc)
	securitySvc := service.NewSecurityService(
		repository.NewBaselineResultRepo(db),
		repository.NewFimChangeRepo(db),
		repository.NewThreatFindingRepo(db),
		firewallSvc,
		loginSecSvc,
	)
	securityHandler := v1.NewSecurityHandler(securitySvc)
	// 合规报告：需要的上下文在这里才齐（主机名、版本、FIM/威胁计数）。
	securityHandler.Baseline = baselineSvc
	securityHandler.Hostname = func() string {
		if h, err := os.Hostname(); err == nil && h != "" {
			return h
		}
		return "unknown"
	}
	securityHandler.Version = version
	securityHandler.FimChangeCount = func() int {
		// 近 30 天而不是全量：报告要回答"这台机器最近被改了多少次"，
		// 累计值会随着运行时间单调增长，失去参考意义。
		n, _ := repository.NewFimChangeRepo(db).CountRecent(time.Now().AddDate(0, 0, -30))
		return int(n)
	}
	securityHandler.ThreatCount = func() int {
		list, err := repository.NewThreatFindingRepo(db).List(1000)
		if err != nil {
			return 0
		}
		n := 0
		for _, f := range list {
			if f.Status == "active" {
				n++
			}
		}
		return n
	}
	securityMonitor := service.NewSecurityMonitor(fimSvc, threatSvc)

	// 安全发现进事件总线：FIM 变更与主机威胁都会变成 family=security 的信号，
	// 由 security-response 策略消费。回调先挂在函数变量上、sentinel 构建后再
	// 赋值，因为总线在这里还不存在；未赋值时保持沉默而不是丢掉记录——记录本身
	// 已经落库，只是没人消费。
	var publishSecuritySignal func(model.Signal)
	fimSvc.SetOnChange(func(c model.FimChange) {
		if publishSecuritySignal == nil {
			return
		}
		sev := model.SeverityMedium
		if c.Level == "critical" {
			sev = model.SeverityHigh
		}
		now := time.Now()
		publishSecuritySignal(model.Signal{
			ID:          fmt.Sprintf("f%d%d", now.UnixNano(), c.ID),
			Kind:        "fim_change",
			Source:      "fim",
			Subject:     c.Path,
			Family:      model.FamilySecurity,
			Severity:    sev,
			Fingerprint: "security.fim." + c.Path,
			// Hour bucket: one file rewritten five times in a deploy window is one
			// incident, not five.
			DedupKey:   fmt.Sprintf("security.fim.%s|%s", c.Path, now.Format("2006010215")),
			Message:    "文件完整性变更：" + c.Path + " " + c.Message,
			Tags:       "fim",
			ObservedAt: now,
			CreatedAt:  now,
		})
	})
	threatSvc.SetOnFinding(func(f model.ThreatFinding) {
		if publishSecuritySignal == nil {
			return
		}
		now := time.Now()
		publishSecuritySignal(model.Signal{
			ID:          fmt.Sprintf("t%d%d", now.UnixNano(), f.ID),
			Kind:        "threat",
			Source:      "threat",
			Subject:     f.Name,
			Family:      model.FamilySecurity,
			Severity:    model.SeverityHigh,
			Fingerprint: "security.threat." + f.Kind + "." + f.Name,
			DedupKey:    fmt.Sprintf("security.threat.%s.%s|%s", f.Kind, f.Name, now.Format("20060102")),
			Message:     "发现主机威胁：" + f.Kind + " " + f.Name,
			Evidence:    f.Detail,
			Tags:        "threat",
			ObservedAt:  now,
			CreatedAt:   now,
		})
	})

	// Docker service: if creation fails (e.g. misconfigured DOCKER_HOST), skip container routes and degrade gracefully.
	var (
		dockerHandler *v1.DockerHandler
		dockerSvc     *service.DockerService
	)
	if svc, err := service.NewDockerService(); err == nil {
		dockerSvc = svc
		dockerHandler = v1.NewDockerHandler(svc, jwtMgr, roleSvc.HasPerm)
	} else {
		log.Printf("docker client init failed, skipping container routes: %v", err)
	}

	settingHandler := v1.NewSettingHandler(settingSvc)

	// OpsAnt link configuration: panel settings override config.yaml, applied at runtime (Agent reconnect).
	// agentConfigSvc.Init() 延后到 Agent Mesh 接线之后执行：注册应答会带回 Mesh 入网配置，
	// 必须保证 Agent 首次注册前回调已经挂好。
	agentConfigHandler := v1.NewAgentConfigHandler(agentConfigSvc)

	// Alert monitor: periodically evaluates rules, records events, and cleans up by retention time.
	alertMonitor := service.NewAlertMonitor(
		repository.NewAlertRuleRepo(db),
		alertEventRepo,
		notificationRepo,
		sysSvc,
		func() int {
			if v, err := settingSvc.Get("alert_retention_days"); err == nil && v != "" {
				if d, e := strconv.Atoi(v); e == nil && d > 0 {
					return d
				}
			}
			return 30
		},
		func() map[string]string {
			kv, _ := settingSvc.List()
			return kv
		},
	)
	// 通知抑制窗口：同一规则在窗口内只响一次，避免反复越线/恢复把人的手机打爆。
	// 空值取默认 30 分钟；显式设 0 表示不抑制（每次越线都通知）。
	alertMonitor.SetNotifyWindow(func() time.Duration {
		if v, err := settingSvc.Get("alert_notify_window_minutes"); err == nil && v != "" {
			if n, e := strconv.Atoi(v); e == nil && n >= 0 {
				return time.Duration(n) * time.Minute
			}
		}
		return 30 * time.Minute
	})
	// Metric alerts are fed into the perception bus instead of being polled twice.
	metricSigCh := make(chan model.Signal, 64)
	alertMonitor.SetOnFire(func(rule model.AlertRule, val, threshold float64, op string) {
		sev := model.SeverityMedium
		if threshold >= 90 {
			sev = model.SeverityHigh
		}
		now := time.Now()
		sig := model.Signal{
			ID:          fmt.Sprintf("m%d%d", now.UnixNano(), rule.ID),
			Kind:        model.SignalKindMetric,
			Source:      "alertmonitor",
			Subject:     rule.Metric,
			Family:      "metric",
			Fingerprint: "metric." + rule.Metric,
			DedupKey:    fmt.Sprintf("metric.%s|%d|%s", rule.Metric, rule.ID, now.Format("2006010215")),
			Severity:    sev,
			Message:     fmt.Sprintf("%s 当前 %s %s 阈值 %s（规则 %s）", rule.Metric, trimNum(val), op, trimNum(threshold), rule.Name),
			ObservedAt:  now,
			CreatedAt:   now,
		}
		select {
		case metricSigCh <- sig:
		default:
		}
	})
	alertMonitor.Start()
	securityMonitor.Start()

	// Log retention cleanup: hourly cleanup of expired audit logs and panel access logs (default 7 days).
	go func() {
		retention := func(key string, def int) int {
			if v, err := settingSvc.Get(key); err == nil && v != "" {
				if d, e := strconv.Atoi(v); e == nil && d > 0 {
					return d
				}
			}
			return def
		}
		ticker := time.NewTicker(time.Hour)
		for range ticker.C {
			if n, err := repository.NewAuditLogRepo(db).DeleteOlderThan(time.Now().AddDate(0, 0, -retention("audit_retention_days", 7))); err == nil && n > 0 {
				log.Printf("audit cleanup: removed %d logs", n)
			}
			if n, err := accessLogRepo.DeleteOlderThan(time.Now().AddDate(0, 0, -retention("access_retention_days", 7))); err == nil && n > 0 {
				log.Printf("access cleanup: removed %d logs", n)
			}
		}
	}()

	// AI skills: skill directory storage, integrating with SkillHub.
	skillSvc := service.NewSkillService(func() string {
		d, _ := settingSvc.Get("appstore_data_dir")
		return d
	})
	skillHandler := v1.NewSkillHandler(skillSvc)

	// AI assistant: runtime config is read from settings (overridable via the panel's AI tab); the OPSMINI_AI_KEY environment variable has the highest priority.
	// Built-in OpsMini MCP tools (system info / MCP list / Skill list / SkillHub search & install).
	aiSvc := service.NewAIService(&cfg.AI, func(key string) string {
		v, _ := settingSvc.Get(key)
		return v
	}, sysSvc, firewallSvc, mcpSvc, skillSvc)
	aiHandler := v1.NewAIHandler(aiSvc)

	// Software store: app list + one-click install/uninstall via Docker Shell scripts.
	appStoreSvc := service.NewAppStoreService(
		repository.NewAppRepo(db),
		dockerSvc,
		func() string {
			d, _ := settingSvc.Get("appstore_data_dir")
			return d
		},
	)
	appStoreHandler := v1.NewAppStoreHandler(appStoreSvc)
	appCategorySvc := service.NewAppCategoryService(repository.NewAppCategoryRepo(db))
	appCategoryHandler := v1.NewAppCategoryHandler(appCategorySvc)

	// ----- AI Agent (M8): self-built lightweight ReAct kernel + tool set -----
	// Data directory shared by the agent, the safety store and report archiving.
	panelDataDir := func() string {
		if v, _ := settingSvc.Get("appstore_data_dir"); v != "" {
			return v
		}
		// Never fall back to an absolute path outside the install directory:
		// everything OpsMini writes must stay under one root so that uninstall is
		// a single rm -rf and no stray files are left in /var/lib.
		return cfg.DataDir()
	}
	safetyMgr := safety.New(db, panelDataDir, cfg.Server.Port)

	// 跨会话记忆：Agent 自己写、自己读，供下次会话复用已确认的事实。
	memoryRepo := repository.NewMemoryRepo(db)
	agentBundle := buildAIAgent(cfg, db, settingSvc, auditSvc, roleSvc, userSvc, agentMgr, version, toolDeps{
		sys: sysSvc, firewall: firewallSvc, file: fileSvc, log: logSvc,
		cron: cronSvc, crontab: crontabSvc, website: websiteSvc, database: databaseSvc,
		appStore: appStoreSvc, docker: dockerSvc, security: securitySvc,
		skill: skillSvc, mcp: mcpSvc, metrics: metrics, agentConfig: agentConfigSvc,
		safety: safetyMgr, memories: memoryRepo,
	})

	// MCP: the configuration page must show whether each server really connected,
	// and a saved change must reconnect immediately instead of waiting for the
	// 2-minute reconcile tick.
	mcpHandler.Status = agentBundle.mcpStatus
	mcpSvc.OnChange = agentBundle.reloadMCP

	// Agent Mesh（内嵌 sdk/meshnet）：入网配置由 OpsAnt 在 RegisterAck 中下发，
	// 这里只接执行器 —— A2A 收到的任务交给本机 AI Agent 执行链（工具策略、审批、
	// 审计全部复用）。Model 未配置时 Agent.Send 会返回明确错误，由 A2A 回给调用方。
	//
	// RoleName 必须是真实存在的角色：availableTools 用 roleSvc.HasPerm(role, tool.Perm)
	// 过滤工具，早先写的自定义名 "mesh" 不在角色表里 → 所有声明了权限点的工具（约一半，
	// 含 docker_ps / 日志 / 文件 / 安全视图）被静默隐藏。这里按定时任务同等口径用
	// admin 角色；真正的边界由下面 Unattended=true 承担：需人工确认（confirm 级）的
	// 工具会被直接拒绝并把理由回给模型，只放行只读/自动级工具。调用方身份（caller）
	// 仍写进 Username 与标题，用于审计。
	meshRT := mesh.New(panelDataDir(), func(ctx context.Context, caller, prompt string) (string, error) {
		res, err := agentBundle.agent.Send(ctx, aiagent.RunOptions{
			UserID:     aiagent.SystemUserID,
			Username:   caller,
			RoleName:   model.RoleAdmin,
			Title:      "Agent Mesh · " + caller,
			Unattended: true,
		}, prompt)
		if err != nil {
			return "", err
		}
		if res == nil {
			return "", errors.New("AI Agent 未返回结果")
		}
		return res.Content, nil
	})
	// 把面板自己的 MCP 端点（/mcp）也发布到 Mesh：mcp://<service>-mcp。
	// 与面板 MCP Server 共用同一套开关与令牌（mcp_server_enabled / mcp_server_token），
	// 高危工具仍按 mcp_server_allow_high_risk（默认关）不暴露；令牌只在本进程内存里
	// 注入给本机 /mcp，网格调用方看不到。发布失败不影响 A2A，原因进 mesh.MCPError。
	//
	// 面板里切换 MCP 开关 / 重置令牌后通过 SetMCPChangeHook 立即按新配置重发布，
	// 不需要重连「接入 OpsAnt」或重启面板。
	syncMeshMCP := func() {
		meshRT.SetMCP(mesh.MCPPublisher{
			TargetURL: mesh.LocalPanelMCPURL(cfg.Server.Host, cfg.Server.Port),
			Token:     agentBundle.mcpServer.Token,
			Enabled:   agentBundle.mcpServer.Allowed,
		})
	}
	agentBundle.handler.SetMCPChangeHook(syncMeshMCP)
	syncMeshMCP()
	agentConfigSvc.SetMesh(meshRT)
	agentConfigSvc.Init()

	// v1.3.0 perception + trigger: collectors -> incidents -> agent runs.
	sharedNotifier := service.NewNotifier(repository.NewNotificationRepo(db), func() map[string]string {
		kv, _ := settingSvc.List()
		return kv
	})
	sentinelBundle := buildSentinel(cfg, db, settingSvc, sharedNotifier, agentBundle, panelDataDir, metricSigCh)
	if sentinelBundle.manager != nil && sentinelBundle.manager.Bus != nil {
		publishSecuritySignal = sentinelBundle.manager.Bus.Publish
	}
	sentinelHandler := sentinelBundle.handler
	sentinelBundle.manager.Start(context.Background())
	sentinelBundle.startBackground(context.Background())
	// v1.4 变更感知：与感知层同生命周期启动。任一采集源失败都只降级它自己，
	// 不影响事件链路。
	if sentinelBundle.changes != nil {
		sentinelBundle.changes.Start(context.Background())
		go func() {
			t := time.NewTicker(6 * time.Hour)
			defer t.Stop()
			for range t.C {
				if sentinelBundle.changeDB != nil {
					if n, err := sentinelBundle.changeDB.Purge(180, 30); err == nil && n > 0 {
						log.Printf("change: purged %d expired rows", n)
					}
				}
				if sentinelBundle.snapshots != nil {
					_, _ = sentinelBundle.snapshots.Prune(30)
				}
			}
		}()
	}
	// Release expired IP bans even if nobody clicks anything.
	go func() {
		t := time.NewTicker(2 * time.Minute)
		defer t.Stop()
		for range t.C {
			if n := sentinelBundle.safety.SweepBlocks(); n > 0 {
				log.Printf("sentinel: released %d expired IP bans", n)
			}
		}
	}()

	authMw := middleware.Auth(jwtMgr)
	// permMw performs fine-grained checks based on permission points.
	permMw := func(perm string) gin.HandlerFunc {
		return middleware.RequirePerm(roleSvc.HasPerm, perm)
	}
	loginLimiter := middleware.NewRateLimiter(10, time.Minute)

	// Secure entrypoint (optional prefix)
	root := r.Group("/")
	if cfg.Server.SecretEntry != "" {
		root = r.Group(cfg.Server.SecretEntry)
	}

	// Prometheus metrics (node_exporter compatible, for monitoring systems to scrape).

	// 插件运行时：包校验（sha256 + ed25519）+ 独立进程 + unix socket 上报。
	// 公钥从设置读取；未配置且未开启 unsigned 时拒绝安装。
	pluginPub, _ := settingSvc.Get("plugin_public_key")
	unsigned := false
	if v, _ := settingSvc.Get("plugin_allow_unsigned"); v == "true" || v == "1" {
		unsigned = true
	}
	pluginMgr := plugin.NewManager(plugin.Options{
		Root:          filepath.Join(cfg.DataDir(), "plugins"),
		PublicKey:     pluginPub,
		AllowUnsigned: unsigned,
		AgentVersion:  version,
	})
	pluginMgr.Start(context.Background())
	pluginHandler := v1.NewPluginHandler(pluginMgr)

	// 备份恢复：快照落在 <data>/backups；恢复带预检与自动回滚。
	backupMgr := backup.NewManager(filepath.Join(cfg.DataDir(), "backups"), version)
	// Off-host targets from config.yaml. A target that fails to build is logged and
	// skipped instead of aborting startup: one bad bucket credential must not take
	// the whole panel down.
	backupStores := map[string]backup.RemoteStore{}
	for _, t := range cfg.Backup.Targets {
		if t.Name == "" {
			log.Printf("backup: 忽略未命名的备份目标（type=%s）", t.Type)
			continue
		}
		st, err := backup.NewRemote(backup.TargetSpec{
			Name: t.Name,
			Type: t.Type,
			S3: &backup.S3Config{
				Name: t.Name, Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket,
				Prefix: t.Prefix, AccessKey: t.AccessKey, SecretKey: t.SecretKey, PathStyle: t.PathStyle,
			},
			SFTP: &backup.SFTPConfig{
				Name: t.Name, Host: t.Host, User: t.User, Password: t.Password,
				PrivateKey: t.PrivateKey, BaseDir: t.BaseDir, KnownHostsFile: t.KnownHostsFile,
			},
		})
		if err != nil {
			log.Printf("backup: 备份目标 %s 配置无效：%v", t.Name, err)
			continue
		}
		backupStores[t.Name] = st
		log.Printf("backup: 已加载远端目标 %s (%s)", t.Name, st.Describe())
	}
	backupMgr.SetStores(backupStores)
	backupHandler := v1.NewBackupHandler(backupMgr)
	// Scheduled backup tasks reuse the same engine as the manual button.
	cronSvc.SetBackupRunner(backupMgr)

	// Wire the data sources that event-type alert rules need. Each one is
	// nil-safe: on a host without docker those rules stay "unknown" instead of
	// firing, which is the difference between "no OOM happened" and "I cannot tell".
	cronRepo := repository.NewCronJobRepo(db)
	failedCronJobs := func() (int, string, bool) {
		jobs, err := cronRepo.List()
		if err != nil {
			return 0, "", false
		}
		n := 0
		first := ""
		for _, j := range jobs {
			if !j.Enabled || j.LastStatus != "failed" {
				continue
			}
			n++
			if first == "" {
				first = j.Name
				if j.LastError != "" {
					first += ": " + j.LastError
				}
			}
		}
		return n, first, true
	}
	// Platform tasks act on this subsystem; wiring it here (instead of in main)
	// keeps the Agent unaware of how the panel is assembled.
	agentMgr.SetControls(&agentPluginAdapter{mgr: pluginMgr})

	sources := service.AlertSources{
		FailedCronJobs: failedCronJobs,
		FailedBackups:  backupMgr.Failures,
	}
	if dockerSvc != nil {
		sources.DockerDaemon = dockerSvc.Healthy
		sources.CrashedContainers = dockerSvc.CrashedContainers
	}
	alertMonitor.SetSources(sources)

	// Basic-auth credentials priority: panel setting metrics_user/metrics_pass > config.yaml metrics.user/password; empty username means no authentication.
	metricsCreds := func() (string, string) {
		if u, err := settingSvc.Get("metrics_user"); err == nil && u != "" {
			p, _ := settingSvc.Get("metrics_pass")
			return u, p
		}
		return cfg.Metrics.User, cfg.Metrics.Password
	}
	if cfg.Metrics.Enabled {
		// Deliberately registered on the engine rather than on `root`: a secure
		// entry prefix must not move /metrics, or a Prometheus scrape config
		// written for windows_exporter/node_exporter stops working.
		metricsCIDRs := func() string {
			v, _ := settingSvc.Get("metrics_allowed_cidrs")
			return v
		}
		r.GET("/metrics", middleware.MetricsAuth(metricsCreds, metricsCIDRs), func(c *gin.Context) {
			// windows_exporter compatibility first (Windows only), then the
			// panel's own node_exporter-style families and plugin metrics. All
			// three share the endpoint so a single scrape collects everything.
			wxBody, ok := windowsMetrics(c.QueryArray("collect[]"))
			if !ok {
				c.String(http.StatusBadRequest, "unknown collector in collect[]")
				return
			}
			own := []byte(sysSvc.PrometheusMetrics() + pluginMgr.MetricsText())
			body := make([]byte, 0, len(wxBody)+len(own))
			body = append(body, wxBody...)
			body = append(body, own...)
			c.Data(200, "text/plain; version=0.0.4; charset=utf-8", body)
		})
	}

	api := root.Group("/api/v1")
	{
		// Public endpoints
		api.GET("/healthz", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"code": 0, "message": "ok", "data": gin.H{"status": "ok", "version": version}})
		})
		api.POST("/auth/login", loginLimiter.Limit(), authHandler.Login)
		api.POST("/auth/sso", authHandler.SSOLogin)
		api.POST("/auth/refresh", authHandler.Refresh)
		api.POST("/auth/mfa/verify", loginLimiter.Limit(), authHandler.VerifyMFA)
		api.POST("/auth/logout", authMw, authHandler.Logout)

		// Requires login
		authed := api.Group("")
		authed.Use(authMw, middleware.Audit(auditSvc), middleware.AccessLog(accessLogRepo))
		{
			// MFA binding management (requires login; audit is skipped for simplicity)
			authed.GET("/auth/mfa/status", authHandler.MFAStatus)
			authed.POST("/auth/mfa/setup", authHandler.MFASetup)
			authed.POST("/auth/mfa/enable", authHandler.MFAEnable)
			authed.POST("/auth/mfa/disable", authHandler.MFADisable)

			authed.GET("/users", userHandler.List)
			authed.POST("/users", permMw("user.create"), userHandler.Create)
			authed.PUT("/users/:id", permMw("user.edit"), userHandler.Update)
			authed.DELETE("/users/:id", permMw("user.delete"), userHandler.Delete)

			// Personal profile (current user)
			authed.GET("/profile", userHandler.Profile)
			authed.PUT("/profile", userHandler.UpdateProfile)
			authed.POST("/profile/password", userHandler.ChangePassword)

			// Roles & permissions (role CRUD is admin-only; permission groups / current permissions are readable by all logged-in users)
			authed.GET("/roles", roleHandler.List)
			authed.GET("/roles/groups", roleHandler.Groups)
			authed.GET("/permissions", roleHandler.MyPerms)
			authed.POST("/roles", permMw("user.create"), roleHandler.Create)
			authed.PUT("/roles/:id", permMw("user.edit"), roleHandler.Update)
			authed.DELETE("/roles/:id", permMw("user.delete"), roleHandler.Delete)

			// Audit logs / access logs (read-only info, open to all logged-in users)
			authed.GET("/audit-logs", auditHandler.List)
			authed.GET("/access-logs", accessLogHandler.List)

			// Host security
			authed.GET("/security/overview", securityHandler.Overview)
			authed.GET("/security/report", permMw("security.view"), securityHandler.Report)
			authed.GET("/security/baseline/latest", baselineHandler.Latest)
			authed.POST("/security/baseline/scan", permMw("security.scan"), baselineHandler.Scan)
			authed.GET("/security/login", loginSecHandler.Analyze)
			authed.GET("/security/login/ssh", loginSecHandler.SSH)
			authed.GET("/security/firewall", firewallHandler.Status)
			authed.POST("/security/firewall/port", permMw("security.firewall"), firewallHandler.AllowPort)
			authed.DELETE("/security/firewall/port", permMw("security.firewall"), firewallHandler.DenyPort)
			authed.POST("/security/firewall/enable", permMw("security.firewall"), firewallHandler.Enable)
			authed.POST("/security/firewall/disable", permMw("security.firewall"), firewallHandler.Disable)
			authed.DELETE("/security/firewall/rule/:ref", permMw("security.firewall"), firewallHandler.DeleteRule)
			authed.GET("/security/fim/baselines", fimHandler.ListBaselines)
			authed.POST("/security/fim/rebuild", permMw("security.fim"), fimHandler.Rebuild)
			authed.DELETE("/security/fim/baselines/:id", permMw("security.fim"), fimHandler.RemoveBaseline)
			authed.GET("/security/fim/events", fimHandler.ListChanges)
			authed.GET("/security/fim/paths", fimHandler.Paths)
			authed.PUT("/security/fim/paths", permMw("security.fim"), fimHandler.UpdatePaths)
			authed.GET("/security/threats", threatHandler.List)
			authed.POST("/security/threats/scan", permMw("security.threat"), threatHandler.Scan)
			authed.POST("/security/threats/:id/resolve", permMw("security.threat"), threatHandler.Resolve)

			// 容灾演练：注入 → 观察 → 恢复。注入故障所以要单独一个权限点。
			authed.GET("/drills", permMw("security.view"), drillHandler.List)
			authed.POST("/drills/:kind/start", permMw("security.drill"), drillHandler.Start)
			authed.POST("/drills/:kind/stop", permMw("security.drill"), drillHandler.Stop)

			// Panel settings (runtime configuration persisted)
			authed.GET("/settings", permMw("settings.view"), settingHandler.List)
			authed.PUT("/settings", permMw("settings.edit"), settingHandler.Update)

			// OpsAnt link configuration (panel visualization)
			authed.GET("/agent-config", permMw("settings.view"), agentConfigHandler.Get)
			authed.PUT("/agent-config", permMw("settings.edit"), agentConfigHandler.Update)
			authed.POST("/agent-config/test", permMw("settings.edit"), agentConfigHandler.Test)

			// Dashboard / monitoring
			authed.GET("/dashboard/overview", dashboardHandler.Overview)
			authed.GET("/dashboard/metrics", dashboardHandler.Metrics)

			// System management
			authed.GET("/system/info", systemHandler.Info)
			authed.GET("/system/monitor", systemHandler.MonitorSummary)
			authed.GET("/system/processes", systemHandler.Processes)
			authed.POST("/system/process/kill", permMw("system.process"), systemHandler.Kill)
			authed.GET("/system/ports", systemHandler.Ports)
			authed.GET("/system/disks", systemHandler.Disks)
			authed.GET("/system/network", systemHandler.Networks)
			authed.GET("/system/routes", systemHandler.Routes)
			authed.GET("/system/users", systemHandler.Users)
			authed.GET("/system/groups", systemHandler.Groups)
			authed.GET("/system/firewall", systemHandler.Firewall)

			// AI assistant + MCP
			authed.POST("/ai/models", permMw("settings.edit"), aiHandler.Models)
			authed.POST("/ai/chat", permMw("ai.use"), aiHandler.Chat)
			authed.POST("/ai/chat/stream", permMw("ai.use"), aiHandler.ChatStream)

			// AI Agent (tool calling, guardrails, human-in-the-loop)
			authed.POST("/ai/agent/chat", permMw("ai.agent"), agentBundle.handler.Chat)
			authed.POST("/ai/agent/approve", permMw("ai.agent"), agentBundle.handler.Approve)
			authed.GET("/ai/agent/tools", permMw("ai.agent"), agentBundle.handler.Tools)
			authed.PUT("/ai/agent/tools/policy", permMw("ai.agent"), agentBundle.handler.SetToolPolicy)
			authed.GET("/ai/agent/sessions", permMw("ai.agent"), agentBundle.handler.Sessions)
			authed.GET("/ai/agent/sessions/:id/messages", permMw("ai.agent"), agentBundle.handler.SessionMessages)
			authed.DELETE("/ai/agent/sessions/:id", permMw("ai.agent"), agentBundle.handler.DeleteSession)
			authed.GET("/ai/agent/config", permMw("ai.agent"), agentBundle.handler.ConfigInfo)
			authed.GET("/ai/memories", permMw("ai.agent"), agentBundle.handler.Memories)
			authed.DELETE("/ai/memories/:id", permMw("ai.agent"), agentBundle.handler.DeleteMemory)
			authed.DELETE("/ai/memories", permMw("ai.agent"), agentBundle.handler.ClearMemories)
			authed.GET("/ai/agent/sessions/:id/report", permMw("ai.agent"), agentBundle.handler.SessionReport)
			authed.GET("/ai/agent/reports", permMw("ai.agent"), agentBundle.handler.Reports)
			authed.GET("/ai/agent/mcp-server", permMw("ai.agent"), agentBundle.handler.MCPServerInfo)
			authed.PUT("/ai/agent/mcp-server", permMw("settings.edit"), agentBundle.handler.UpdateMCPServer)

			// Autonomous agent (v1.3.0): perception, incidents, policies, safety.
			authed.GET("/sentinel/stats", permMw("sentinel.view"), sentinelHandler.Stats)
			authed.GET("/sentinel/capabilities", permMw("sentinel.view"), sentinelHandler.Capabilities)
			authed.GET("/sentinel/signals", permMw("sentinel.view"), sentinelHandler.Signals)
			authed.GET("/sentinel/incidents", permMw("sentinel.view"), sentinelHandler.Incidents)
			authed.GET("/sentinel/incidents/:id", permMw("sentinel.view"), sentinelHandler.Incident)
			authed.GET("/sentinel/incidents/:id/members", permMw("sentinel.view"), sentinelHandler.Members)
			authed.POST("/sentinel/incidents/:id/rollback", permMw("sentinel.act"), sentinelHandler.Rollback)
			authed.POST("/sentinel/incidents/:id/shadow-review", permMw("sentinel.act"), sentinelHandler.ShadowReview)
			authed.GET("/sentinel/campaigns", permMw("sentinel.view"), sentinelHandler.Campaigns)
			authed.GET("/sentinel/campaigns/:id", permMw("sentinel.view"), sentinelHandler.Campaign)
			authed.POST("/sentinel/incidents/:id/ignore", permMw("sentinel.act"), sentinelHandler.Ignore)
			authed.POST("/sentinel/incidents/:id/approve", permMw("sentinel.act"), sentinelHandler.Approve)
			authed.GET("/sentinel/token-budget", permMw("sentinel.view"), sentinelHandler.TokenBudget)
			authed.PUT("/sentinel/token-budget", permMw("settings.edit"), sentinelHandler.UpdateTokenBudget)
			authed.GET("/sentinel/noise-settings", permMw("sentinel.view"), sentinelHandler.NoiseSettings)
			authed.PUT("/sentinel/noise-settings", permMw("settings.edit"), sentinelHandler.UpdateNoiseSettings)
			authed.GET("/sentinel/agent-home", permMw("sentinel.view"), sentinelHandler.AgentHome)
			authed.GET("/sentinel/shadow-report", permMw("sentinel.view"), sentinelHandler.ShadowReport)
			authed.POST("/sentinel/incidents/:id/takeover", permMw("sentinel.act"), sentinelHandler.Takeover)
			authed.POST("/sentinel/incidents/:id/feedback", permMw("sentinel.act"), sentinelHandler.Feedback)
			authed.GET("/sentinel/facets", permMw("sentinel.view"), sentinelHandler.Facets)
			authed.GET("/sentinel/policies", permMw("sentinel.view"), sentinelHandler.Policies)
			authed.POST("/sentinel/policies", permMw("settings.edit"), sentinelHandler.CreatePolicy)
			authed.PUT("/sentinel/policies/:id", permMw("settings.edit"), sentinelHandler.UpdatePolicy)
			authed.DELETE("/sentinel/policies/:id", permMw("settings.edit"), sentinelHandler.DeletePolicy)
			authed.GET("/sentinel/retention", permMw("sentinel.view"), sentinelHandler.Retention)
			authed.PUT("/sentinel/retention", permMw("settings.edit"), sentinelHandler.UpdateRetention)
			authed.POST("/sentinel/retention/purge", permMw("settings.edit"), sentinelHandler.PurgeRetention)
			authed.POST("/sentinel/reset", permMw("settings.edit"), sentinelHandler.Reset)
			authed.POST("/sentinel/pause", permMw("settings.edit"), sentinelHandler.Pause)
			authed.GET("/sentinel/actions", permMw("sentinel.view"), sentinelHandler.Actions)
			authed.GET("/sentinel/quarantine", permMw("sentinel.view"), sentinelHandler.Quarantine)
			authed.POST("/sentinel/quarantine/:id/restore", permMw("sentinel.act"), sentinelHandler.RestoreQuarantine)
			authed.DELETE("/sentinel/quarantine/:id", permMw("sentinel.act"), sentinelHandler.DeleteQuarantine)
			authed.GET("/sentinel/blocks", permMw("sentinel.view"), sentinelHandler.BlockedIPs)
			authed.DELETE("/sentinel/blocks/:ip", permMw("sentinel.act"), sentinelHandler.UnblockIP)

			// v1.4 变更感知
			if sentinelBundle.changeAPI != nil {
				ch := sentinelBundle.changeAPI
				authed.GET("/changes", permMw("sentinel.view"), ch.List)
				authed.GET("/changes/stats", permMw("sentinel.view"), ch.Stats)
				authed.GET("/changes/timeline", permMw("sentinel.view"), ch.Timeline)
				authed.GET("/changes/settings", permMw("sentinel.view"), ch.ChangeSettings)
				authed.PUT("/changes/settings", permMw("settings.edit"), ch.UpdateChangeSettings)
				authed.GET("/changes/related", permMw("sentinel.view"), ch.Related)
				authed.GET("/changes/ignore", permMw("sentinel.view"), ch.ListIgnore)
				authed.POST("/changes/verify", permMw("settings.edit"), ch.Verify)
				authed.POST("/changes/ignore", permMw("settings.edit"), ch.AddIgnore)
				authed.DELETE("/changes/ignore/:id", permMw("settings.edit"), ch.DeleteIgnore)
				authed.GET("/changes/:id", permMw("sentinel.view"), ch.Detail)
				// 变更前后指标对比：详情页的「影响」区块用它，Agent 复核也会引用
				authed.GET("/changes/:id/window", permMw("sentinel.view"), ch.Window)
				authed.POST("/changes/:id/restore", permMw("settings.edit"), ch.Restore)
			}

			// 备份恢复
			authed.GET("/backup/snapshots", permMw("ai.agent"), backupHandler.Snapshots)
			authed.GET("/backup/remote/:name/snapshots", permMw("ai.agent"), backupHandler.RemoteSnapshots)
			authed.POST("/backup/run", permMw("settings.edit"), backupHandler.Run)
			authed.POST("/backup/restore", permMw("settings.edit"), backupHandler.Restore)

			// 插件：安装/卸载/启停（本地执行端；下发在 B5 接 OpsAnt）
			authed.GET("/plugins", permMw("ai.agent"), pluginHandler.List)
			authed.POST("/plugins/install", permMw("settings.edit"), pluginHandler.Install)
			authed.POST("/plugins/:id/enable", permMw("settings.edit"), pluginHandler.Enable)
			authed.POST("/plugins/:id/restart", permMw("settings.edit"), pluginHandler.Restart)
			authed.DELETE("/plugins/:id", permMw("settings.edit"), pluginHandler.Delete)

			authed.GET("/mcp", mcpHandler.List)
			authed.GET("/mcp/status", permMw("ai.agent"), mcpHandler.StatusList)
			authed.POST("/mcp", permMw("mcp.manage"), mcpHandler.Create)
			authed.PUT("/mcp/:id", permMw("mcp.manage"), mcpHandler.Update)
			authed.DELETE("/mcp/:id", permMw("mcp.manage"), mcpHandler.Delete)

			// AI skills
			authed.GET("/skills", permMw("skill.view"), skillHandler.List)
			authed.GET("/skills/catalog", permMw("skill.view"), skillHandler.Catalog)
			authed.GET("/skills/search", permMw("skill.view"), skillHandler.Search)
			authed.POST("/skills", permMw("skill.manage"), skillHandler.Create)
			authed.POST("/skills/install", permMw("skill.manage"), skillHandler.Install)
			authed.POST("/skills/upload", permMw("skill.manage"), skillHandler.Upload)
			authed.DELETE("/skills/:name", permMw("skill.manage"), skillHandler.Delete)
			authed.POST("/skills/:name/toggle", permMw("skill.manage"), skillHandler.Toggle)

			// Alert rules
			authed.GET("/alert-rules", alertHandler.List)
			authed.POST("/alert-rules", permMw("alert.manage"), alertHandler.Create)
			authed.PUT("/alert-rules/:id", permMw("alert.manage"), alertHandler.Update)
			authed.DELETE("/alert-rules/:id", permMw("alert.manage"), alertHandler.Delete)

			// Alert events
			authed.GET("/alert-events", alertEventHandler.List)
			authed.GET("/alert-events/active", alertEventHandler.Active)
			authed.DELETE("/alert-events/:id", permMw("alert.manage"), alertEventHandler.Delete)

			// Notifications
			authed.GET("/notifications", notificationHandler.List)
			authed.GET("/notifications/unread-count", notificationHandler.UnreadCount)
			authed.PUT("/notifications/read-all", notificationHandler.MarkAllRead)
			authed.PUT("/notifications/:id/read", notificationHandler.MarkRead)
			authed.DELETE("/notifications", notificationHandler.ClearAll)
			authed.DELETE("/notifications/:id", notificationHandler.Delete)

			// Website management
			authed.GET("/websites", websiteHandler.List)
			authed.POST("/websites", permMw("website.create"), websiteHandler.Create)
			authed.PUT("/websites/:id", permMw("website.edit"), websiteHandler.Update)
			authed.DELETE("/websites/:id", permMw("website.delete"), websiteHandler.Delete)

			// App categories
			authed.GET("/app-categories", appCategoryHandler.List)
			authed.POST("/app-categories", permMw("apps.install"), appCategoryHandler.Create)
			authed.PUT("/app-categories/:id", permMw("apps.install"), appCategoryHandler.Update)
			authed.DELETE("/app-categories/:id", permMw("apps.install"), appCategoryHandler.Delete)

			// App templates (software store)
			authed.GET("/apps", appStoreHandler.List)
			authed.GET("/apps/:slug", appStoreHandler.Get)
			authed.POST("/apps", permMw("apps.install"), appStoreHandler.Create)
			authed.POST("/apps/import", permMw("apps.install"), appStoreHandler.Import)
			authed.POST("/apps/sync-official", permMw("apps.install"), appStoreHandler.SyncOfficial)
			authed.PUT("/apps/:slug", permMw("apps.install"), appStoreHandler.Update)
			authed.DELETE("/apps/:slug", permMw("apps.install"), appStoreHandler.Delete)
			authed.GET("/apps/:slug/export", permMw("apps.install"), appStoreHandler.Export)
			authed.GET("/apps/:slug/logo", appStoreHandler.Logo)
			authed.POST("/apps/:slug/install", permMw("apps.install"), appStoreHandler.Install)
			authed.POST("/apps/:slug/uninstall", permMw("apps.install"), appStoreHandler.Uninstall)
			authed.POST("/apps/:slug/start", permMw("apps.install"), appStoreHandler.Start)
			authed.POST("/apps/:slug/stop", permMw("apps.install"), appStoreHandler.Stop)
			authed.POST("/apps/:slug/restart", permMw("apps.install"), appStoreHandler.Restart)

			// Database management
			authed.GET("/databases", databaseHandler.List)
			authed.POST("/databases", permMw("database.create"), databaseHandler.Create)
			authed.PUT("/databases/:id", permMw("database.edit"), databaseHandler.Update)
			authed.DELETE("/databases/:id", permMw("database.delete"), databaseHandler.Delete)

			// Scheduled tasks
			authed.GET("/cron-jobs", cronHandler.List)
			authed.POST("/cron-jobs", permMw("cron.create"), cronHandler.Create)
			authed.PUT("/cron-jobs/:id", permMw("cron.edit"), cronHandler.Update)
			authed.DELETE("/cron-jobs/:id", permMw("cron.delete"), cronHandler.Delete)
			authed.POST("/cron-jobs/:id/run", permMw("cron.edit"), cronHandler.RunNow)
			authed.GET("/cron-jobs/system", crontabHandler.SystemJobs)
			authed.GET("/cron-jobs/user", crontabHandler.UserJobs)

			// File management
			authed.GET("/files", fileHandler.List)
			authed.GET("/files/roots", fileHandler.Roots)
			authed.GET("/files/download", permMw("file.view"), fileHandler.Download)
			authed.GET("/files/download-dir", permMw("file.view"), fileHandler.DownloadDir)
			authed.GET("/files/du", permMw("file.view"), fileHandler.Du)
			authed.POST("/files/mkdir", permMw("file.write"), fileHandler.MakeDir)
			authed.POST("/files/rename", permMw("file.write"), fileHandler.Rename)
			authed.POST("/files/delete", permMw("file.delete"), fileHandler.Delete)
			authed.POST("/files/upload", permMw("file.write"), fileHandler.Upload)

			// Logs
			authed.GET("/logs", logHandler.List)
			authed.GET("/logs/tail", logHandler.Tail)

			// Container management (Docker)
			if dockerHandler != nil {
				authed.GET("/containers", dockerHandler.Containers)
				authed.GET("/containers/:id", dockerHandler.Inspect)
				authed.GET("/containers/:id/logs", dockerHandler.Logs)
				authed.POST("/containers/:id/start", permMw("container.edit"), dockerHandler.StartContainer)
				authed.POST("/containers/:id/stop", permMw("container.edit"), dockerHandler.StopContainer)
				authed.POST("/containers/:id/restart", permMw("container.edit"), dockerHandler.RestartContainer)
				authed.DELETE("/containers/:id", permMw("container.delete"), dockerHandler.RemoveContainer)
				authed.GET("/images", dockerHandler.Images)
				authed.POST("/images/pull", permMw("container.edit"), dockerHandler.PullImage)
				authed.DELETE("/images/:id", permMw("container.delete"), dockerHandler.RemoveImage)
				authed.GET("/volumes", dockerHandler.Volumes)
				authed.POST("/volumes", permMw("container.edit"), dockerHandler.CreateVolume)
				authed.DELETE("/volumes/:id", permMw("container.delete"), dockerHandler.RemoveVolume)
				authed.GET("/networks", dockerHandler.Networks)
				authed.POST("/networks", permMw("container.edit"), dockerHandler.CreateNetwork)
				authed.DELETE("/networks/:id", permMw("container.delete"), dockerHandler.RemoveNetwork)
			}
		}

		// Report access (M10): viewing an archived report must work from a plain
		// link or a new browser tab, where no Authorization header can be sent, so
		// these two routes also accept ?token=. Everything else keeps header-only
		// auth. Content-Disposition decides inline (view) vs attachment (download).
		reports := api.Group("/ai/agent/reports", middleware.AuthQuery(jwtMgr, "token"), permMw("ai.agent"))
		reports.GET("/view", agentBundle.handler.ReportView)
		reports.GET("/download", agentBundle.handler.DownloadReport)

		// Web terminal (WebSocket, query token authentication, bypassing the HTTP header auth middleware)
		api.GET("/terminal", terminalHandler.Serve)
		// 图形终端：JPEG 帧推流，只读预览（首版不接受输入注入）。
		api.GET("/terminal/graphic", graphicHandler.Serve)

		// Container exec terminal (WebSocket, query token authentication, same protocol as the host terminal)
		if dockerHandler != nil {
			api.GET("/containers/:id/exec", dockerHandler.ContainerExec)
		}
	}

	// Inbound MCP server (M8-F): external MCP clients (Claude Desktop, Cursor,
	// OpsAnt, another OpsMini) connect to this endpoint. It is authenticated by a
	// bearer token instead of the panel JWT, because MCP clients cannot log in.
	root.Any("/mcp", gin.WrapH(agentBundle.mcpServer.Handler()))

	// Frontend static assets (embedded in the single binary). Static library content is stable, so add a one-year strong cache to avoid re-downloading large libraries on every login.
	staticFS, err := fs.Sub(web.FS, "static")
	if err != nil {
		log.Printf("embed static sub: %v", err)
	} else {
		fileServer := http.FileServer(http.FS(staticFS))
		r.GET("/static/*filepath", func(c *gin.Context) {
			// HTML under /static is an entry point (the panel's own pages), not a
			// library: a year-long immutable header pins the browser to whichever
			// version it happened to fetch first, so a rebuilt page looks like it
			// never changed. Only real assets keep the strong cache.
			if strings.HasSuffix(strings.ToLower(c.Request.URL.Path), ".html") {
				c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
				c.Header("Pragma", "no-cache")
				c.Header("Expires", "0")
			} else {
				c.Header("Cache-Control", "public, max-age=31536000, immutable")
			}
			http.StripPrefix("/static", fileServer).ServeHTTP(c.Writer, c.Request)
		})
	}
	indexHTML, err := web.FS.ReadFile("index.html")
	if err != nil {
		log.Fatalf("embed index.html: %v", err)
	}
	serveIndex := func(c *gin.Context) {
		// Disable caching of index.html to avoid the browser still using the old frontend after a version upgrade (requires a manual refresh).
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		c.Header("Pragma", "no-cache")
		c.Header("Expires", "0")
		c.Data(http.StatusOK, "text/html; charset=utf-8", indexHTML)
	}
	r.GET("/", serveIndex)
	// SPA fallback: the root path returns index.html; API paths return a JSON 404; other unknown paths return the custom 404 page.
	r.NoRoute(func(c *gin.Context) {
		p := c.Request.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/agent/") {
			c.JSON(http.StatusNotFound, gin.H{"code": 40401, "message": "not found"})
			return
		}
		if strings.HasPrefix(p, "/static/") {
			serveErrorPage(c, http.StatusNotFound, "404", "资源不存在", "您访问的静态资源不存在或已被移除。")
			return
		}
		if p != "/" {
			serveErrorPage(c, http.StatusNotFound, "404", "页面不存在", "您访问的页面不存在或已被移除。")
			return
		}
		serveIndex(c)
	})
	return r
}

// trimNum formats a metric value with at most one decimal place, so an alert
// message reads "92.1 > 90" instead of "92.08852334160152 > 90".
func trimNum(v float64) string {
	if v == math.Trunc(v) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}
