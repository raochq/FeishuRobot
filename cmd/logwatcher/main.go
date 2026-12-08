package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"feishu-alert-bot/internal/logwatcher"
)

func main() {
	configPath := flag.String("config", "logwatcher.yaml", "日志监控 YAML 配置文件路径")
	replay := flag.Bool("replay", false, "从头回放各监控目标的最新日志文件一次后退出（用于离线测试）")
	dryRun := flag.Bool("dry-run", false, "试运行模式：仅打印命中的日志片段与 Webhook JSON，不实际发请求")
	targetName := flag.String("target", "", "可选：仅运行/回放配置中指定名称的单个监控目标")
	flag.Parse()

	cfg, err := logwatcher.LoadConfig(*configPath)
	if err != nil {
		slog.Error("加载日志监控配置失败", "path", *configPath, "err", err)
		os.Exit(1)
	}

	logger := initLogger(cfg.Log)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	runner := logwatcher.NewRunner(cfg, logwatcher.RunOptions{
		Replay:       *replay,
		DryRun:       *dryRun,
		TargetFilter: *targetName,
		Logger:       logger,
	})

	if err := runner.Run(ctx); err != nil {
		logger.Error("日志监控服务异常退出", "err", err)
		os.Exit(1)
	}
}

func initLogger(cfg logwatcher.LogConfig) *slog.Logger {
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
