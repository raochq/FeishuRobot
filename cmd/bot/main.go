package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"feishu-alert-bot/internal/ai"
	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/dedup"
	"feishu-alert-bot/internal/feishu"
	"feishu-alert-bot/internal/filter"
	"feishu-alert-bot/internal/gitcode"
	"feishu-alert-bot/internal/health"
	"feishu-alert-bot/internal/model"
	"feishu-alert-bot/internal/pipeline"
	"feishu-alert-bot/internal/webhook"
)

func main() {
	configPath := flag.String("config", "config.yaml", "YAML 配置文件路径（也可全部通过环境变量配置，传空字符串跳过文件）")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("加载配置失败", "path", *configPath, "err", err)
		os.Exit(1)
	}

	logger := initLogger(cfg.Log)
	slog.SetDefault(logger)

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 1. 初始化飞书 OpenAPI 客户端并自动获取本机器人 open_id
	feishuClient := feishu.NewClient(cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	botOpenID := strings.TrimSpace(cfg.Feishu.BotOpenID)
	if botOpenID == "" {
		idCtx, cancel := context.WithTimeout(rootCtx, 10*time.Second)
		id, err := feishuClient.GetBotOpenID(idCtx)
		cancel()
		if err != nil {
			logger.Warn("未能自动获取机器人 open_id（建议检查应用凭据或手动配置 feishu.bot_open_id）", "err", err)
		} else {
			botOpenID = id
			logger.Info("已自动获取机器人 open_id", "bot_open_id", botOpenID)
		}
	}

	// 2. 初始化过滤规则引擎、双层去重器、Git 多分支管理器与 AI 诊断引擎
	filterEngine, err := filter.NewEngine(cfg.Filter, botOpenID)
	if err != nil {
		logger.Error("初始化过滤规则引擎失败", "err", err)
		os.Exit(1)
	}
	deduplicator := dedup.NewDeduplicator(cfg.Dedup)
	defer deduplicator.Close()

	gitMgr := gitcode.NewManager(cfg.Git, logger)
	// 异步预热所有已配置的 Git 仓库与分支，避免首次告警拉取耗时过长（不阻塞服务启动）
	go warmupGitTargets(rootCtx, cfg, gitMgr, logger)

	analyzer := ai.NewOpenAICompatibleAnalyzer(cfg.AI, logger)

	// 3. 启动异步诊断任务管线
	pipe := pipeline.New(pipeline.Options{
		PipelineCfg:  cfg.Pipeline,
		FeishuCfg:    cfg.Feishu,
		BotOpenID:    botOpenID,
		Resolver:     cfg,
		Filter:       filterEngine,
		Dedup:        deduplicator,
		CodeProvider: gitMgr,
		Analyzer:     analyzer,
		Messenger:    feishuClient,
		Logger:       logger,
	})
	pipe.Start(rootCtx)

	// 4. 启动 Webhook 与内置诊断网页服务（若与 health.addr 相同则复用同一 HTTP 端口同时提供 /healthz）
	var webSrv *webhook.Server
	if cfg.Web.Enabled {
		webSrv = webhook.NewServer(webhook.Options{
			Config:       cfg,
			CodeProvider: gitMgr,
			Analyzer:     analyzer,
			Sender:       feishuClient,
			Logger:       logger,
		})
		webSrv.Start()
	}

	var healthSrv *health.Server
	if cfg.Health.Enabled && (!cfg.Web.Enabled || strings.TrimSpace(cfg.Health.Addr) != strings.TrimSpace(cfg.Web.Addr)) {
		healthSrv = health.NewServer(cfg.Health.Addr, logger)
		healthSrv.Start()
	}

	logger.Info("飞书告警 AI 诊断机器人启动中",
		"configured_groups", len(cfg.Groups),
		"ai_model", cfg.AI.Model,
		"enable_tools", cfg.AI.EnableTools,
	)

	// 5. 启动飞书 WebSocket 长连接监听（阻塞直到退出信号）
	listener := feishu.NewListener(
		cfg.Feishu.AppID,
		cfg.Feishu.AppSecret,
		botOpenID,
		cfg.Log.Level,
		logger,
		func(msg *model.IncomingMessage) {
			pipe.Submit(msg)
		},
	)
	if err := listener.Start(rootCtx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("飞书长连接异常退出", "err", err)
	}

	// 6. 优雅停机：等待正在执行的诊断任务完成卡片回传
	logger.Info("收到退出信号，正在优雅停机...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer shutdownCancel()

	if err := pipe.Shutdown(shutdownCtx); err != nil {
		logger.Warn("等待诊断管线退出超时", "err", err)
	}
	if webSrv != nil {
		if err := webSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("关闭 Webhook 与网页服务失败", "err", err)
		}
	}
	if healthSrv != nil {
		if err := healthSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("关闭健康检查服务失败", "err", err)
		}
	}
	logger.Info("服务已安全退出")
}

func warmupGitTargets(ctx context.Context, cfg *config.Config, gitMgr *gitcode.Manager, logger *slog.Logger) {
	targets := cfg.AllGitTargets()
	if len(targets) == 0 {
		return
	}
	logger.Info("开始后台预热 Git 仓库与分支引用", "target_count", len(targets))
	for _, g := range targets {
		if ctx.Err() != nil {
			return
		}
		reader, err := gitMgr.ForGroup(ctx, g)
		if err != nil {
			logger.Warn("Git 分支预热失败（将在实际告警时重试）",
				"group", g.Name,
				"branch", g.GitBranch,
				"err", err,
			)
			continue
		}
		if commit, err := reader.LatestCommit(ctx); err == nil && commit != nil {
			logger.Info("Git 分支预热完成",
				"group", g.Name,
				"branch", g.GitBranch,
				"commit", commit.ShortSHA,
				"subject", commit.Subject,
			)
		}
	}
}

func initLogger(cfg config.LogConfig) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(cfg.Level)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(strings.TrimSpace(cfg.Format), "json") {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}
