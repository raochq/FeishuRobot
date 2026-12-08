package logwatcher

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
)

// RunOptions 配置多目标并发日志监控运行参数。
type RunOptions struct {
	Replay       bool
	DryRun       bool
	TargetFilter string
	Output       io.Writer // DryRun 时的输出目标，默认 os.Stdout
	Logger       *slog.Logger
}

// Runner 负责多目标并发调度、回放检查与优雅退出。
type Runner struct {
	cfg      *Config
	opts     RunOptions
	logger   *slog.Logger
	notifier *Notifier
}

// NewRunner 创建多目标日志监控运行器。
func NewRunner(cfg *Config, opts RunOptions) *Runner {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	out := opts.Output
	if out == nil {
		out = os.Stdout
	}
	return &Runner{
		cfg:      cfg,
		opts:     opts,
		logger:   logger,
		notifier: NewNotifier(opts.DryRun, out),
	}
}

// Run 启动所有已启用监控目标（回放模式下读完退出，实时模式下阻塞直到 ctx 取消）。
func (r *Runner) Run(ctx context.Context) error {
	targets, err := r.cfg.ResolveTargets(r.opts.TargetFilter)
	if err != nil {
		return err
	}

	if r.opts.Replay {
		return r.runReplay(ctx, targets)
	}

	r.logger.Info("启动 Go 多文件日志监控服务",
		"target_count", len(targets),
		"dry_run", r.opts.DryRun,
	)

	var wg sync.WaitGroup
	for _, target := range targets {
		t := target
		wg.Go(func() {
			r.runSingleTarget(ctx, t)
		})
	}
	wg.Wait()
	r.logger.Info("所有日志监控目标已安全停止")
	return nil
}

func (r *Runner) runReplay(ctx context.Context, targets []ResolvedTarget) error {
	for _, target := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		filePath := target.Path
		if target.UsePrefixMode() {
			latest, err := FindLatestByPrefix(target.Path)
			if err != nil {
				return fmt.Errorf("目标 %s 查找最新日志失败: %w", target.Name, err)
			}
			filePath = latest
		}

		r.logger.Info("开始历史日志回放",
			"target", target.Name,
			"file", filePath,
			"branch", target.GitBranch,
			"filter_mode", target.FilterMode,
			"webhook_mode", target.EffectiveWebhookMode(),
		)

		proc := NewProcessor(target)
		err := ReplayFile(ctx, filePath, func(line, file string) {
			r.handleLine(ctx, target, proc, line, file)
		})
		if err != nil {
			return fmt.Errorf("目标 %s 回放失败: %w", target.Name, err)
		}
		r.logger.Info("历史日志回放完成", "target", target.Name, "file", filePath)
	}
	return nil
}

func (r *Runner) runSingleTarget(ctx context.Context, target ResolvedTarget) {
	r.logger.Info("启动监控目标",
		"target", target.Name,
		"path", target.Path,
		"prefix_mode", target.UsePrefixMode(),
		"branch", target.GitBranch,
		"filter_mode", target.FilterMode,
		"webhook_mode", target.EffectiveWebhookMode(),
		"webhook_url", target.WebhookURL,
	)

	proc := NewProcessor(target)
	TailTarget(
		ctx,
		target,
		r.logger,
		func(_, _ string) {
			proc.ResetWindow()
		},
		func(line, file string) {
			r.handleLine(ctx, target, proc, line, file)
		},
	)
}

func (r *Runner) handleLine(ctx context.Context, target ResolvedTarget, proc *Processor, line, file string) {
	ev, skipped := proc.ProcessLine(line, file)
	if skipped {
		r.logger.Debug("命中冷却窗口，跳过重复告警推送", "target", target.Name, "file", file)
		return
	}
	if ev == nil {
		return
	}

	body, err := r.notifier.Send(ctx, target, ev)
	if err != nil {
		r.logger.Warn("推送日志告警失败",
			"target", target.Name,
			"err_code", ev.ErrCode,
			"account_id", ev.AccountID,
			"file", ev.LogFile,
			"err", err,
		)
		return
	}
	if !r.opts.DryRun {
		r.logger.Info("已推送日志告警",
			"target", target.Name,
			"mode", target.EffectiveWebhookMode(),
			"err_code", ev.ErrCode,
			"account_id", ev.AccountID,
			"req", ev.RequestName,
			"resp", body,
		)
	}
}
