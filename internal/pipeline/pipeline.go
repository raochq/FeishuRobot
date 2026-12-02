package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"feishu-alert-bot/internal/ai"
	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/dedup"
	"feishu-alert-bot/internal/feishu"
	"feishu-alert-bot/internal/filter"
	"feishu-alert-bot/internal/gitcode"
	"feishu-alert-bot/internal/model"
)

// GroupResolver 根据 chatID 解析及动态更新该群/会话的路由配置（含 Git 分支等参数）。
type GroupResolver interface {
	ResolveGroup(chatID, chatType string) (model.GroupContext, bool)
	SetChatBranch(chatID, branch string)
}

// CodeProvider 按群配置返回对应 Git 分支的并发安全只读 BranchReader。
type CodeProvider interface {
	ForGroup(ctx context.Context, group model.GroupContext) (*gitcode.BranchReader, error)
}

// Options 配置异步处理管线。
type Options struct {
	PipelineCfg  config.PipelineConfig
	FeishuCfg    config.FeishuConfig
	BotOpenID    string
	Resolver     GroupResolver
	Filter       *filter.Engine
	Dedup        *dedup.Deduplicator
	CodeProvider CodeProvider
	Analyzer     ai.Analyzer
	Messenger    feishu.Messenger
	Logger       *slog.Logger
}

// Pipeline 负责有界异步队列调度、多群多分支路由、Git 代码上下文加载、AI 诊断及飞书卡片回传。
type Pipeline struct {
	opts      Options
	logger    *slog.Logger
	queue     chan *model.IncomingMessage
	wg        sync.WaitGroup
	closeOnce sync.Once
	closed    bool
	mu        sync.RWMutex
}

// New 创建并初始化异步处理管线。
func New(opts Options) *Pipeline {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if opts.PipelineCfg.WorkerCount <= 0 {
		opts.PipelineCfg.WorkerCount = 4
	}
	if opts.PipelineCfg.QueueSize <= 0 {
		opts.PipelineCfg.QueueSize = 100
	}
	if opts.PipelineCfg.TaskTimeout <= 0 {
		opts.PipelineCfg.TaskTimeout = 120 * time.Second
	}
	return &Pipeline{
		opts:   opts,
		logger: logger,
		queue:  make(chan *model.IncomingMessage, opts.PipelineCfg.QueueSize),
	}
}

// Start 启动 Worker 协程池。
func (p *Pipeline) Start(ctx context.Context) {
	for i := 0; i < p.opts.PipelineCfg.WorkerCount; i++ {
		workerID := i + 1
		p.wg.Go(func() {
			p.workerLoop(ctx, workerID)
		})
	}
	p.logger.Info("异步诊断管线已启动", "workers", p.opts.PipelineCfg.WorkerCount, "queue_size", p.opts.PipelineCfg.QueueSize)
}

// Submit 非阻塞投递一条飞书消息到异步处理队列。
func (p *Pipeline) Submit(msg *model.IncomingMessage) bool {
	if msg == nil {
		return false
	}
	// 快速过滤本机器人自身发出的消息
	if p.opts.BotOpenID != "" && msg.SenderID == p.opts.BotOpenID {
		return false
	}
	// MessageID 幂等去重，防止飞书断线重推
	if p.opts.Dedup != nil && !p.opts.Dedup.MarkMessage(msg.MessageID) {
		p.logger.Debug("跳过重复 message_id", "message_id", msg.MessageID, "chat_id", msg.ChatID)
		return false
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return false
	}

	select {
	case p.queue <- msg:
		return true
	default:
		p.logger.Warn("诊断任务队列已满，丢弃消息", "message_id", msg.MessageID, "chat_id", msg.ChatID)
		return false
	}
}

// Shutdown 关闭入队并等待所有在途任务完成（或达到 ctx 超时）。
func (p *Pipeline) Shutdown(ctx context.Context) error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		close(p.queue)
		p.mu.Unlock()
	})

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Pipeline) workerLoop(rootCtx context.Context, workerID int) {
	for msg := range p.queue {
		p.handleMessage(rootCtx, workerID, msg)
	}
}

func (p *Pipeline) handleMessage(rootCtx context.Context, workerID int, msg *model.IncomingMessage) {
	taskCtx, cancel := context.WithTimeout(rootCtx, p.opts.PipelineCfg.TaskTimeout)
	defer cancel()

	group, allowed := p.opts.Resolver.ResolveGroup(msg.ChatID, msg.ChatType)

	// 1. 优先响应内置指令（/help、/info、/branch）
	switch msg.Command {
	case "/help":
		p.handleHelpCommand(taskCtx, msg, group)
		return
	case "/info":
		p.handleInfoCommand(taskCtx, msg, group, allowed)
		return
	case "/branch":
		p.handleBranchCommand(taskCtx, msg, group, allowed)
		return
	}

	// 2. 若当前群未配置且未开启默认兜底：人工 @ 时友好回复群 ID 引导配置，非 @ 静默忽略
	if !allowed {
		if msg.IsMentioned {
			p.handleInfoCommand(taskCtx, msg, group, false)
		} else {
			p.logger.Debug("忽略未配置群的非@消息", "chat_id", msg.ChatID, "message_id", msg.MessageID)
		}
		return
	}

	// 3. 告警规则过滤
	if ok, reason := p.opts.Filter.ShouldProcess(msg, group); !ok {
		p.logger.Debug("消息未触发告警分析",
			"chat_id", msg.ChatID,
			"group", group.Name,
			"message_id", msg.MessageID,
			"reason", reason,
		)
		return
	}

	// 4. 群+分支维度告警风暴抑制去重
	if p.opts.Dedup != nil && !p.opts.Dedup.AllowAlert(msg.ChatID, group.GitBranch, msg.PlainText, msg.IsMentioned) {
		p.logger.Info("告警命中时间窗口去重，跳过重复 AI 分析",
			"chat_id", msg.ChatID,
			"group", group.Name,
			"branch", group.GitBranch,
			"message_id", msg.MessageID,
		)
		return
	}

	p.logger.Info("开始执行 AI 告警诊断",
		"worker", workerID,
		"chat_id", msg.ChatID,
		"group", group.Name,
		"branch", group.GitBranch,
		"message_id", msg.MessageID,
	)

	// 5. 可选：先引用回复「正在分析中」占位卡片
	var replyMsgID string
	if p.opts.FeishuCfg.SendAnalyzing {
		if cardJSON, err := feishu.BuildAnalyzingCard(group); err == nil {
			if id, err := p.opts.Messenger.ReplyCard(taskCtx, msg.MessageID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
				p.logger.Warn("发送分析中占位卡片失败，将在分析完成后直接回复", "message_id", msg.MessageID, "err", err)
			} else {
				replyMsgID = id
			}
		}
	}

	// 6. 准备当前群对应 Git 分支的只读代码检索器与堆栈预提取上下文
	var (
		codeTools        ai.CodeToolset
		commitShortSHA   string
		preloadedContext string
	)
	if group.HasGitSource() && p.opts.CodeProvider != nil {
		reader, err := p.opts.CodeProvider.ForGroup(taskCtx, group)
		if err != nil {
			p.logger.Warn("加载群对应 Git 分支失败，将降级为纯文本告警分析",
				"chat_id", msg.ChatID,
				"branch", group.GitBranch,
				"err", err,
			)
			preloadedContext = fmt.Sprintf("注意：本次未能读取 Git 分支 %q（原因：%s），请仅基于告警原文进行分析。", group.GitBranch, err.Error())
		} else {
			codeTools = reader
			if commit, err := reader.LatestCommit(taskCtx); err == nil && commit != nil {
				commitShortSHA = commit.ShortSHA
			}
			preloadedContext = gitcode.BuildPreloadedContext(taskCtx, reader, msg.PlainText)
		}
	}

	// 7. 调用 AI 执行告警诊断（含 Tool Calling 代码定位）
	result, analyzeErr := p.opts.Analyzer.Analyze(taskCtx, &ai.AnalyzeRequest{
		Message:          msg,
		Group:            group,
		CommitShortSHA:   commitShortSHA,
		PreloadedContext: preloadedContext,
		Tools:            codeTools,
	})

	// 8. 渲染结果卡片并回传飞书（优先 Patch 原地更新，失败自动降级 Reply）
	var finalCard string
	var buildErr error
	if analyzeErr != nil {
		p.logger.Error("AI 告警诊断失败", "chat_id", msg.ChatID, "branch", group.GitBranch, "err", analyzeErr)
		finalCard, buildErr = feishu.BuildErrorCard(group, analyzeErr.Error())
	} else {
		p.logger.Info("AI 告警诊断完成",
			"chat_id", msg.ChatID,
			"group", group.Name,
			"branch", group.GitBranch,
			"severity", result.Severity,
			"tool_calls", result.ToolCallsCount,
			"duration", result.Duration,
		)
		finalCard, buildErr = feishu.BuildDiagnosisCard(result)
	}
	if buildErr != nil {
		p.logger.Error("构建飞书结果卡片失败", "err", buildErr)
		return
	}

	p.deliverCard(taskCtx, msg.MessageID, replyMsgID, finalCard)
}

func (p *Pipeline) handleHelpCommand(ctx context.Context, msg *model.IncomingMessage, group model.GroupContext) {
	cardJSON, err := feishu.BuildHelpCard(msg.ChatType, group)
	if err != nil {
		p.logger.Error("构建帮助卡片失败", "err", err)
		return
	}
	if _, err := p.opts.Messenger.ReplyCard(ctx, msg.MessageID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
		p.logger.Error("回复帮助卡片失败", "chat_id", msg.ChatID, "err", err)
	}
}

func (p *Pipeline) handleBranchCommand(ctx context.Context, msg *model.IncomingMessage, group model.GroupContext, allowed bool) {
	replyBranchCard := func(newBranch string, commit *model.CommitInfo, errMsg string) {
		cardJSON, err := feishu.BuildBranchSwitchCard(msg.ChatID, group, group.GitBranch, newBranch, commit, errMsg)
		if err != nil {
			p.logger.Error("构建分支切换卡片失败", "err", err)
			return
		}
		if _, err := p.opts.Messenger.ReplyCard(ctx, msg.MessageID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
			p.logger.Error("回复分支切换卡片失败", "chat_id", msg.ChatID, "err", err)
		}
	}

	if !allowed {
		replyBranchCard("", nil, "当前群尚未配置路由（请先将上方 chat_id 加入 config.yaml 或开启 default_group.allow_unconfigured）")
		return
	}

	targetBranch := strings.TrimSpace(msg.CommandArgs)
	if targetBranch == "" {
		replyBranchCard("", nil, "请提供要切换的目标分支名称")
		return
	}
	if strings.ContainsAny(targetBranch, " \t\r\n") || strings.HasPrefix(targetBranch, "-") || strings.Contains(targetBranch, "..") {
		replyBranchCard("", nil, fmt.Sprintf("分支名称格式不合法：`%s`", targetBranch))
		return
	}

	candidate := group
	candidate.GitBranch = targetBranch

	var commit *model.CommitInfo
	if candidate.HasGitSource() && p.opts.CodeProvider != nil {
		reader, err := p.opts.CodeProvider.ForGroup(ctx, candidate)
		if err != nil {
			p.logger.Warn("切换 Git 分支校验失败", "chat_id", msg.ChatID, "target_branch", targetBranch, "err", err)
			replyBranchCard("", nil, fmt.Sprintf("未能切换到分支 `%s`（%s）", targetBranch, err.Error()))
			return
		}
		if c, err := reader.LatestCommit(ctx); err == nil {
			commit = c
		}
	}

	p.opts.Resolver.SetChatBranch(msg.ChatID, targetBranch)
	p.logger.Info("已动态切换会话 Git 分支",
		"chat_id", msg.ChatID,
		"group", group.Name,
		"old_branch", group.GitBranch,
		"new_branch", targetBranch,
	)
	replyBranchCard(targetBranch, commit, "")
}

func (p *Pipeline) handleInfoCommand(ctx context.Context, msg *model.IncomingMessage, group model.GroupContext, allowed bool) {
	var (
		commit *model.CommitInfo
		gitErr error
	)
	if group.HasGitSource() && p.opts.CodeProvider != nil {
		var reader *gitcode.BranchReader
		reader, gitErr = p.opts.CodeProvider.ForGroup(ctx, group)
		if gitErr == nil && reader != nil {
			commit, gitErr = reader.LatestCommit(ctx)
		}
	}

	cardJSON, err := feishu.BuildGroupInfoCard(msg.ChatID, group, allowed, commit, gitErr)
	if err != nil {
		p.logger.Error("构建群配置信息卡片失败", "err", err)
		return
	}
	if _, err := p.opts.Messenger.ReplyCard(ctx, msg.MessageID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
		p.logger.Error("回复群配置信息卡片失败", "chat_id", msg.ChatID, "err", err)
	}
}

func (p *Pipeline) deliverCard(ctx context.Context, parentMsgID, placeholderMsgID, cardJSON string) {
	if placeholderMsgID != "" {
		if err := p.opts.Messenger.PatchCard(ctx, placeholderMsgID, cardJSON); err == nil {
			return
		} else {
			p.logger.Warn("Patch 更新占位卡片失败，降级为新建回复卡片", "reply_msg_id", placeholderMsgID, "err", err)
		}
	}
	if _, err := p.opts.Messenger.ReplyCard(ctx, parentMsgID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
		p.logger.Error("回复飞书诊断卡片失败", "parent_msg_id", parentMsgID, "err", err)
	}
}
