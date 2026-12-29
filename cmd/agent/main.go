// OpsMini Agent main entrypoint.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"gorm.io/gorm"

	"github.com/opsmini/opsmini/internal/agent"
	"github.com/opsmini/opsmini/internal/config"
	"github.com/opsmini/opsmini/internal/pkg/store"
	"github.com/opsmini/opsmini/internal/platform/daemon"
	"github.com/opsmini/opsmini/internal/repository"
	"github.com/opsmini/opsmini/internal/router"
	"github.com/opsmini/opsmini/internal/service"
)

// Build info, injected via -ldflags "-X main.version=..." (see Makefile).
var (
	version   = "dev"
	buildTime = "unknown"
	gitCommit = "unknown"
)

func main() {
	cfgPath := flag.String("config", "configs/config.yaml", "配置文件路径")
	showVersion := flag.Bool("version", false, "打印版本信息并退出")
	resetMFA := flag.String("reset-mfa", "", "重置指定用户的 MFA 绑定（丢失验证码时使用）")
	resetPass := flag.String("reset-pass", "", "重置指定用户密码为随机强密码并打印")
	flag.Parse()

	if *showVersion {
		fmt.Printf("opsmini %s (commit %s, built %s)\n", version, gitCommit, buildTime)
		return
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	// Note: the JWT signing key and Agent API token are generated on first start and persisted
	// in the database (see router.New -> SettingService.EnsureSecret), not in the config file.

	// Configure logging: writes to the configured log file (or stdout) and sets the log level.
	logWriter, err := initLogging(cfg)
	if err != nil {
		log.Printf("warning: init logging: %v (falling back to stdout)", err)
		logWriter = os.Stdout
	}

	// Account recovery subcommand: operates on the database directly and exits without starting the server.
	if *resetMFA != "" {
		recoverAccount(cfg, *resetMFA, false)
		return
	}
	if *resetPass != "" {
		recoverAccount(cfg, *resetPass, true)
		return
	}

	db, err := store.Init(cfg.Database.Path, cfg.Log.Level, logWriter, cfg.DataDir())
	if err != nil {
		log.Fatalf("init store: %v", err)
	}
	// v1.4.2 移除了内置日志采集，清掉它留在数据目录里的位点与任务文件。
	// 只在正常启动路径执行：recoverAccount 也调 store.Init，但重置密码不该删数据。
	if err := store.PurgeRemovedLogPipe(db, cfg.DataDir()); err != nil {
		log.Printf("purge removed logpipe data: %v", err)
	}

	// gRPC Agent lifecycle: managed by the router so the panel can reconnect it at
	// runtime (empty server_addr means disconnected; config.yaml is the fallback).
	hostname, _ := os.Hostname()

	// 实例 ID：面板启动时读取或生成（settings 表为准，数据目录 agent_id 为副本）。
	// 它与主机名、IP 解耦，用于主机名重复时唯一标识一台主机。
	settingSvc := service.NewSettingService(repository.NewSettingRepo(db))
	instanceID, persisted := agent.LoadOrCreateInstanceID(settingSvc, cfg.DataDir())
	if !persisted {
		log.Printf("warning: 实例 ID %s 未能持久化（settings 表与 %s 均不可写），进程重启后会变化",
			instanceID, cfg.DataDir())
	}
	log.Printf("OpsMini instance id: %s", instanceID)

	agentMgr := agent.NewManager(hostname, version, instanceID)
	// v1.6.1: the Agent persists AI config pushed by OpsAnt into panel settings.
	agentMgr.SetSettings(settingSvc)
	// v1.6.3: if this process was started by a self-upgrade, watch for a
	// successful registration; roll back to the backup binary on timeout.
	// The manager is started later by router.New -> agentConfigSvc.Init(), and
	// the watchdog only reads its state, so wiring it here is safe.
	agent.StartUpgradeWatchdog(version, agentMgr.Connected)

	// 服务托管：systemd 下等价于监听 SIGTERM，Windows 下由 SCM 控制停启。
	if err := daemon.Run(serviceName, func(ctx context.Context) error {
		return serve(ctx, cfg, db, settingSvc, agentMgr)
	}); err != nil {
		log.Fatalf("server: %v", err)
	}
}

// serviceName is the SCM name of the installed service; it must match install.ps1.
const serviceName = "OpsMini"

// serve runs the HTTP panel until ctx is cancelled, then drains in-flight requests.
func serve(ctx context.Context, cfg *config.Config, db *gorm.DB, settingSvc *service.SettingService, agentMgr *agent.Manager) error {
	// Metrics collection: samples every 10s, keeps 24 hours in memory (8640 points), and persists to SQLite (retained for 30 days).
	metrics := service.NewMetricCollector(10*time.Second, 8640, db)
	metrics.Start()
	defer metrics.Stop()

	r := router.New(cfg, db, metrics, version, agentMgr)

	srv := &http.Server{Addr: cfg.Server.Addr(), Handler: r}
	// A failed bind must surface immediately instead of hanging until a signal.
	errc := make(chan error, 1)
	go func() {
		log.Printf("OpsMini agent listening on %s", cfg.Server.Addr())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		log.Printf("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = settingSvc // keeps the wiring signature honest for callers that pass it
		return srv.Shutdown(shutdownCtx)
	}
}

// initLogging configures the standard logger output and returns the writer used for logs.
// When cfg.Log.Path is set, logs are written to that file (and stdout); otherwise they go to stdout only.
func initLogging(cfg *config.Config) (io.Writer, error) {
	if cfg.Log.Path == "" {
		return os.Stdout, nil
	}
	f, err := os.OpenFile(cfg.Log.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return os.Stdout, err
	}
	// Write to both the file and stdout so systemd journal keeps a copy while a file exists for easy reading.
	w := io.MultiWriter(os.Stdout, f)
	log.SetOutput(w)
	return w, nil
}

// recoverAccount performs account recovery: resets MFA or password.
func recoverAccount(cfg *config.Config, username string, resetPassword bool) {
	db, err := store.Init(cfg.Database.Path, cfg.Log.Level, os.Stdout, cfg.DataDir())
	if err != nil {
		log.Fatalf("init store: %v", err)
	}
	if resetPassword {
		pwd, err := store.ResetUserPassword(db, username)
		if err != nil {
			log.Fatalf("重置密码失败: %v", err)
		}
		fmt.Printf("已重置用户 %s 的密码为：%s\n", username, pwd)
		fmt.Println("请立即使用新密码登录，并在面板中修改密码。")
	} else {
		if err := store.ResetUserMFA(db, username); err != nil {
			log.Fatalf("重置 MFA 失败: %v", err)
		}
		fmt.Printf("已重置用户 %s 的双因素验证（MFA），可重新登录并在面板中重新绑定。\n", username)
	}
}
