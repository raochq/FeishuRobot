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

// GroupResolver 根据 chatID 解析、动态更新及持久化该群/会话的路由配置（含 Git 分支等参数）。
type GroupResolver interface {
	ResolveGroup(chatID, chatType string) (model.GroupContext, bool)
	UpdateChatConfig(chatID string, updates map[string]string) error
	SaveChatConfig(chatID, chatType, suggestedName string, forceName bool) (string, model.GroupContext, error)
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

const (
	recentAnyTTL   = 30 * time.Minute
	recentAlertTTL = 10 * time.Minute
	shortChatRunes = 10
)

type cachedGroupMsg struct {
	messageID string
	text      string
	at        time.Time
}

type chatRecent struct {
	lastAny   *cachedGroupMsg
	lastAlert *cachedGroupMsg
}

type queuedTask struct {
	msg        *model.IncomingMessage
	recentSnap *cachedGroupMsg
}

// Pipeline 负责有界异步队列调度、多群多分支路由、Git 代码上下文加载、AI 诊断及飞书卡片回传。
type Pipeline struct {
	opts         Options
	logger       *slog.Logger
	queue        chan queuedTask
	wg           sync.WaitGroup
	closeOnce    sync.Once
	closed       bool
	mu           sync.RWMutex
	recentMu     sync.RWMutex
	recentByChat map[string]chatRecent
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
		opts:         opts,
		logger:       logger,
		queue:        make(chan queuedTask, opts.PipelineCfg.QueueSize),
		recentByChat: make(map[string]chatRecent),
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

	// 在入队瞬间按到达先后维护群最近消息缓存，并为纯 "@机器人" 捕获此刻之前的快照，避免排队期间被后续消息覆盖
	var snap *cachedGroupMsg
	if msg.ChatType == "group" && msg.IsMentioned && msg.Command == "" && msg.ParentID == "" && strings.TrimSpace(msg.PlainText) == "" {
		snap = p.lookupRecentGroupMessage(msg.ChatID, msg.MessageID)
	} else {
		p.recordRecentGroupMessage(msg)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return false
	}

	select {
	case p.queue <- queuedTask{msg: msg, recentSnap: snap}:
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
	for task := range p.queue {
		p.handleMessage(rootCtx, workerID, task.msg, task.recentSnap)
	}
}

func (p *Pipeline) handleMessage(rootCtx context.Context, workerID int, msg *model.IncomingMessage, recentSnap *cachedGroupMsg) {
	taskCtx, cancel := context.WithTimeout(rootCtx, p.opts.PipelineCfg.TaskTimeout)
	defer cancel()

	group, allowed := p.opts.Resolver.ResolveGroup(msg.ChatID, msg.ChatType)

	// 1. 优先响应内置指令（/help、/info、/set、/save）
	switch msg.Command {
	case "/help":
		p.handleHelpCommand(taskCtx, msg, group)
		return
	case "/info":
		p.handleInfoCommand(taskCtx, msg, group, allowed)
		return
	case "/set":
		p.handleSetCommand(taskCtx, msg, group, allowed)
		return
	case "/save":
		p.handleSaveCommand(taskCtx, msg, group)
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

	// 2.5 上下文补全：支持“引用回复 + @机器人”以及群内纯“@机器人”自动分析最近一条消息
	effectiveMsg, noticeBody, stop := p.enrichContextIfNeeded(taskCtx, msg, recentSnap)
	if stop {
		if noticeBody != "" {
			p.replyNotice(taskCtx, msg.MessageID, "💡 未找到可分析的消息内容", noticeBody)
		}
		return
	}

	// 3. 告警规则过滤
	if ok, reason := p.opts.Filter.ShouldProcess(effectiveMsg, group); !ok {
		p.logger.Debug("消息未触发告警分析",
			"chat_id", effectiveMsg.ChatID,
			"group", group.Name,
			"message_id", effectiveMsg.MessageID,
			"reason", reason,
		)
		return
	}

	// 3.5 解析消息内嵌标签 [branch=xxx] / [notify=id1,id2]（适用于飞书自定义机器人中转场景，仅作用于本次诊断）
	inlineMeta := feishu.ExtractInlineMeta(effectiveMsg.PlainText)
	effectiveGroup := group
	if inlineMeta.Branch != "" {
		effectiveGroup.GitBranch = inlineMeta.Branch
		p.logger.Info("检测到消息内嵌分支标签，本次诊断临时使用指定分支",
			"chat_id", effectiveMsg.ChatID,
			"default_branch", group.GitBranch,
			"inline_branch", inlineMeta.Branch,
		)
	}

	// 4. 群+分支维度告警风暴抑制去重
	if p.opts.Dedup != nil && !p.opts.Dedup.AllowAlert(effectiveMsg.ChatID, effectiveGroup.GitBranch, effectiveMsg.PlainText, effectiveMsg.IsMentioned) {
		p.logger.Info("告警命中时间窗口去重，跳过重复 AI 分析",
			"chat_id", effectiveMsg.ChatID,
			"group", effectiveGroup.Name,
			"branch", effectiveGroup.GitBranch,
			"message_id", effectiveMsg.MessageID,
		)
		return
	}

	p.logger.Info("开始执行 AI 告警诊断",
		"worker", workerID,
		"chat_id", effectiveMsg.ChatID,
		"group", effectiveGroup.Name,
		"branch", effectiveGroup.GitBranch,
		"message_id", effectiveMsg.MessageID,
	)

	// 5. 可选：先引用回复「正在分析中」占位卡片
	var replyMsgID string
	if p.opts.FeishuCfg.SendAnalyzing {
		if cardJSON, err := feishu.BuildAnalyzingCard(effectiveGroup); err == nil {
			if id, err := p.opts.Messenger.ReplyCard(taskCtx, effectiveMsg.MessageID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
				p.logger.Warn("发送分析中占位卡片失败，将在分析完成后直接回复", "message_id", effectiveMsg.MessageID, "err", err)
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
	if effectiveGroup.HasGitSource() && p.opts.CodeProvider != nil {
		reader, err := p.opts.CodeProvider.ForGroup(taskCtx, effectiveGroup)
		if err != nil {
			p.logger.Warn("加载群对应 Git 分支失败，将降级为纯文本告警分析",
				"chat_id", effectiveMsg.ChatID,
				"branch", effectiveGroup.GitBranch,
				"err", err,
			)
			preloadedContext = fmt.Sprintf("注意：本次未能读取 Git 分支 %q（原因：%s），请仅基于告警原文进行分析。", effectiveGroup.GitBranch, err.Error())
		} else {
			codeTools = reader
			if commit, err := reader.LatestCommit(taskCtx); err == nil && commit != nil {
				commitShortSHA = commit.ShortSHA
			}
			preloadedContext = gitcode.BuildPreloadedContext(taskCtx, reader, effectiveMsg.PlainText)
		}
	}

	// 7. 调用 AI 执行告警诊断（含 Tool Calling 代码定位）
	result, analyzeErr := p.opts.Analyzer.Analyze(taskCtx, &ai.AnalyzeRequest{
		Message:          effectiveMsg,
		Group:            effectiveGroup,
		CommitShortSHA:   commitShortSHA,
		PreloadedContext: preloadedContext,
		Tools:            codeTools,
	})

	// 8. 渲染结果卡片并回传飞书（优先 Patch 原地更新，失败自动降级 Reply）
	var finalCard string
	var buildErr error
	if analyzeErr != nil {
		p.logger.Error("AI 告警诊断失败", "chat_id", effectiveMsg.ChatID, "branch", effectiveGroup.GitBranch, "err", analyzeErr)
		finalCard, buildErr = feishu.BuildErrorCard(effectiveGroup, analyzeErr.Error())
	} else {
		p.logger.Info("AI 告警诊断完成",
			"chat_id", effectiveMsg.ChatID,
			"group", effectiveGroup.Name,
			"branch", effectiveGroup.GitBranch,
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

	// 9. 若消息携带 [notify=...] 标签且诊断成功，同步将带原文摘要的诊断卡片推送给指定负责人或群
	if analyzeErr == nil && len(inlineMeta.NotifyTargets) > 0 {
		p.pushInlineNotifications(taskCtx, msg.ChatID, effectiveMsg.PlainText, result, inlineMeta.NotifyTargets)
	}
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

func (p *Pipeline) handleSetCommand(ctx context.Context, msg *model.IncomingMessage, group model.GroupContext, allowed bool) {
	replySetCard := func(displayGroup model.GroupContext, changes []feishu.ConfigChange, commit *model.CommitInfo, errMsg string) {
		cardJSON, err := feishu.BuildSetConfigCard(msg.ChatID, displayGroup, changes, commit, errMsg)
		if err != nil {
			p.logger.Error("构建配置修改卡片失败", "err", err)
			return
		}
		if _, err := p.opts.Messenger.ReplyCard(ctx, msg.MessageID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
			p.logger.Error("回复配置修改卡片失败", "chat_id", msg.ChatID, "err", err)
		}
	}

	if !allowed {
		replySetCard(group, nil, nil, "当前群尚未配置路由（请先发送 /save 纳管或将 chat_id 加入 config.yaml）")
		return
	}

	pairs, err := feishu.ParseKeyValueArgs(msg.CommandArgs)
	if err != nil {
		replySetCard(group, nil, nil, err.Error())
		return
	}

	updates := make(map[string]string, len(pairs))
	orderedKeys := make([]string, 0, len(pairs))
	for _, kv := range pairs {
		if _, exists := updates[kv.Key]; !exists {
			orderedKeys = append(orderedKeys, kv.Key)
		}
		updates[kv.Key] = kv.Value
	}

	if err := config.ValidateGroupUpdates(updates); err != nil {
		replySetCard(group, nil, nil, err.Error())
		return
	}

	// 若本次修改涉及 Git 仓库或分支，先验证目标仓库与分支可正常访问后再应用
	var commit *model.CommitInfo
	_, touchBranch := updates["git_branch"]
	_, touchRepo := updates["git_repo_url"]
	_, touchLocal := updates["git_local_path"]
	if (touchBranch || touchRepo || touchLocal) && p.opts.CodeProvider != nil {
		candidate := applyPreviewUpdates(group, updates)
		if candidate.HasGitSource() {
			reader, err := p.opts.CodeProvider.ForGroup(ctx, candidate)
			if err != nil {
				p.logger.Warn("校验新 Git 配置失败，已保持原配置不变", "chat_id", msg.ChatID, "branch", candidate.GitBranch, "err", err)
				replySetCard(group, nil, nil, fmt.Sprintf("Git 配置校验失败（%s）", err.Error()))
				return
			}
			if c, err := reader.LatestCommit(ctx); err == nil {
				commit = c
			}
		}
	}

	if err := p.opts.Resolver.UpdateChatConfig(msg.ChatID, updates); err != nil {
		replySetCard(group, nil, nil, err.Error())
		return
	}

	updatedGroup, _ := p.opts.Resolver.ResolveGroup(msg.ChatID, msg.ChatType)
	changes := make([]feishu.ConfigChange, 0, len(orderedKeys))
	for _, k := range orderedKeys {
		changes = append(changes, feishu.ConfigChange{
			Key:      k,
			OldValue: groupContextFieldValue(group, k),
			NewValue: groupContextFieldValue(updatedGroup, k),
		})
	}

	p.logger.Info("已动态更新会话配置",
		"chat_id", msg.ChatID,
		"group", updatedGroup.Name,
		"updates", updates,
	)
	replySetCard(updatedGroup, changes, commit, "")
}

func applyPreviewUpdates(base model.GroupContext, updates map[string]string) model.GroupContext {
	preview := base
	if v, ok := updates["git_branch"]; ok && v != "" {
		preview.GitBranch = v
	}
	repoVal, hasRepo := updates["git_repo_url"]
	localVal, hasLocal := updates["git_local_path"]
	if hasRepo {
		preview.GitRepoURL = repoVal
		if repoVal != "" && !hasLocal {
			preview.GitLocalPath = ""
		}
	}
	if hasLocal {
		preview.GitLocalPath = localVal
		if localVal != "" && !hasRepo {
			preview.GitRepoURL = ""
		}
	}
	return preview
}

func groupContextFieldValue(g model.GroupContext, key string) string {
	switch key {
	case "name":
		return g.Name
	case "environment":
		return g.Environment
	case "service":
		return g.Service
	case "git_repo_url":
		return g.GitRepoURL
	case "git_local_path":
		return g.GitLocalPath
	case "git_branch":
		return g.GitBranch
	case "trigger_mode":
		return g.TriggerMode
	case "extra_prompt":
		return g.ExtraPrompt
	default:
		return ""
	}
}

func (p *Pipeline) handleSaveCommand(ctx context.Context, msg *model.IncomingMessage, currentGroup model.GroupContext) {
	suggestedName := strings.TrimSpace(msg.CommandArgs)
	forceName := suggestedName != ""

	// 未显式传入自定义名称时，自动通过飞书 API 获取群名称或单聊用户昵称
	if suggestedName == "" {
		suggestedName = p.resolveDisplayName(ctx, msg)
	}

	savedPath, savedGroup, err := p.opts.Resolver.SaveChatConfig(msg.ChatID, msg.ChatType, suggestedName, forceName)
	var errMsg string
	if err != nil {
		p.logger.Warn("保存当前会话配置到配置文件失败", "chat_id", msg.ChatID, "path", savedPath, "err", err)
		errMsg = err.Error()
		savedGroup = currentGroup
	} else {
		p.logger.Info("已将当前会话配置保存到配置文件",
			"chat_id", msg.ChatID,
			"group", savedGroup.Name,
			"branch", savedGroup.GitBranch,
			"path", savedPath,
		)
	}

	cardJSON, buildErr := feishu.BuildSaveConfigCard(msg.ChatID, savedGroup, savedPath, errMsg)
	if buildErr != nil {
		p.logger.Error("构建保存配置结果卡片失败", "err", buildErr)
		return
	}
	if _, sendErr := p.opts.Messenger.ReplyCard(ctx, msg.MessageID, cardJSON, p.opts.FeishuCfg.ReplyInThread); sendErr != nil {
		p.logger.Error("回复保存配置结果卡片失败", "chat_id", msg.ChatID, "err", sendErr)
	}
}

func (p *Pipeline) resolveDisplayName(ctx context.Context, msg *model.IncomingMessage) string {
	nr, ok := p.opts.Messenger.(feishu.NameResolver)
	if !ok || nr == nil {
		return ""
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	switch msg.ChatType {
	case "group":
		name, err := nr.GetChatName(lookupCtx, msg.ChatID)
		if err != nil {
			p.logger.Warn("获取飞书群名称失败（如需自动填充群名，请开通 im:chat:readonly 权限）", "chat_id", msg.ChatID, "err", err)
			return ""
		}
		return strings.TrimSpace(name)
	case "p2p":
		name, err := nr.GetUserName(lookupCtx, msg.SenderID)
		if err != nil {
			p.logger.Warn("获取飞书用户昵称失败（如需自动填充昵称，请开通 contact:user.base:readonly 权限）", "sender_id", msg.SenderID, "err", err)
			return ""
		}
		return strings.TrimSpace(name)
	default:
		return ""
	}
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

func (p *Pipeline) pushInlineNotifications(ctx context.Context, currentChatID, alertText string, res *model.DiagnosisResult, targets []string) {
	sender, ok := p.opts.Messenger.(feishu.CardSender)
	if !ok || sender == nil {
		return
	}
	cardJSON, err := feishu.BuildWebhookDiagnosisCard(res, "群告警中转", alertText)
	if err != nil {
		p.logger.Warn("构建中转通知卡片失败", "err", err)
		return
	}
	for _, targetID := range targets {
		if targetID == "" || targetID == currentChatID {
			continue
		}
		idType := feishu.InferReceiveIDType(targetID, "")
		if _, err := sender.SendCard(ctx, idType, targetID, cardJSON); err != nil {
			p.logger.Warn("中转通知推送飞书失败", "receive_id_type", idType, "receive_id", targetID, "err", err)
		} else {
			p.logger.Info("已按内嵌 [notify] 标签推送诊断卡片", "receive_id_type", idType, "receive_id", targetID)
		}
	}
}

func (p *Pipeline) replyNotice(ctx context.Context, parentMsgID, title, body string) {
	cardJSON, err := feishu.BuildNoticeCard(title, body)
	if err != nil {
		p.logger.Error("构建提示卡片失败", "err", err)
		return
	}
	if _, err := p.opts.Messenger.ReplyCard(ctx, parentMsgID, cardJSON, p.opts.FeishuCfg.ReplyInThread); err != nil {
		p.logger.Error("回复提示卡片失败", "parent_msg_id", parentMsgID, "err", err)
	}
}

func (p *Pipeline) recordRecentGroupMessage(msg *model.IncomingMessage) {
	if msg == nil || msg.ChatType != "group" || msg.ChatID == "" || msg.Command != "" || msg.IsMentioned {
		return
	}
	text := strings.TrimSpace(msg.PlainText)
	if text == "" {
		return
	}

	entry := &cachedGroupMsg{
		messageID: msg.MessageID,
		text:      text,
		at:        time.Now(),
	}
	isAlert := p.opts.Filter != nil && p.opts.Filter.IsAlertText(text)

	p.recentMu.Lock()
	defer p.recentMu.Unlock()
	rec := p.recentByChat[msg.ChatID]
	rec.lastAny = entry
	if isAlert {
		rec.lastAlert = entry
	}
	p.recentByChat[msg.ChatID] = rec
}

func (p *Pipeline) lookupRecentGroupMessage(chatID, excludeMsgID string) *cachedGroupMsg {
	now := time.Now()
	p.recentMu.RLock()
	rec := p.recentByChat[chatID]
	p.recentMu.RUnlock()

	var validAny, validAlert *cachedGroupMsg
	if rec.lastAny != nil && rec.lastAny.messageID != excludeMsgID && now.Sub(rec.lastAny.at) <= recentAnyTTL {
		validAny = rec.lastAny
	}
	if rec.lastAlert != nil && rec.lastAlert.messageID != excludeMsgID && now.Sub(rec.lastAlert.at) <= recentAlertTTL {
		validAlert = rec.lastAlert
	}

	if validAny == nil {
		return validAlert
	}
	// 如果最新消息是很短的群内随口回复（如“看一下”），而近 10 分钟内缓存过明确告警，则优先分析该告警
	if len([]rune(validAny.text)) < shortChatRunes && validAlert != nil {
		return validAlert
	}
	return validAny
}

// enrichContextIfNeeded 在以下两种场景自动补全待分析的告警原文：
// 1. 用户引用回复了某条消息（ParentID != ""）并 @机器人（或单聊引用）。
// 2. 用户在群内仅发送纯 "@机器人"（无正文），自动获取该群最近一条非本机器人的有效消息。
func (p *Pipeline) enrichContextIfNeeded(ctx context.Context, msg *model.IncomingMessage, recentSnap *cachedGroupMsg) (*model.IncomingMessage, string, bool) {
	if msg == nil {
		return nil, "", true
	}
	if !msg.IsMentioned && msg.ChatType != "p2p" {
		return msg, "", false
	}

	userText := strings.TrimSpace(msg.PlainText)
	effective := *msg

	// 场景 1：引用回复某条消息
	if msg.ParentID != "" {
		if fetcher, ok := p.opts.Messenger.(feishu.MessageFetcher); ok && fetcher != nil {
			lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			parentText, err := fetcher.GetMessageText(lookupCtx, msg.ParentID)
			cancel()
			if err != nil {
				p.logger.Warn("获取被引用消息内容失败", "chat_id", msg.ChatID, "parent_id", msg.ParentID, "err", err)
				if userText == "" {
					return nil, "未能读取你引用的原消息内容（请确认应用已开通 `im:message` 读取权限），或者直接将告警文本附在 `@机器人` 后发送。", true
				}
			} else if strings.TrimSpace(parentText) != "" {
				if userText == "" {
					effective.PlainText = parentText
				} else {
					effective.PlainText = fmt.Sprintf("[被引用消息内容]\n%s\n\n[用户补充问题]\n%s", parentText, userText)
				}
				p.logger.Info("已关联被引用消息进行 AI 分析", "chat_id", msg.ChatID, "parent_id", msg.ParentID)
				return &effective, "", false
			}
		}
		if userText == "" {
			return nil, "被引用的消息中未提取到可分析的文本内容，请直接将告警或报错日志附在 `@机器人` 后发送。", true
		}
		return &effective, "", false
	}

	// 场景 2：群内直接发送纯 "@机器人"（无正文且无引用） -> 自动分析群最近一条消息
	if msg.ChatType == "group" && msg.IsMentioned && userText == "" {
		cached := recentSnap
		if cached == nil {
			cached = p.lookupRecentGroupMessage(msg.ChatID, msg.MessageID)
		}
		if cached != nil {
			effective.PlainText = cached.text
			p.logger.Info("纯 @机器人 触发，已命中群最近消息内存缓存",
				"chat_id", msg.ChatID,
				"target_message_id", cached.messageID,
			)
			return &effective, "", false
		}

		// 内存无缓存时（如服务刚重启），尝试通过飞书历史消息 API 兜底拉取群最近一条有效消息
		if fetcher, ok := p.opts.Messenger.(feishu.MessageFetcher); ok && fetcher != nil {
			lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			targetID, latestText, err := fetcher.GetLatestGroupMessage(lookupCtx, msg.ChatID, msg.MessageID, p.opts.BotOpenID)
			cancel()
			if err != nil {
				p.logger.Warn("拉取群最近历史消息失败", "chat_id", msg.ChatID, "err", err)
			} else if strings.TrimSpace(latestText) != "" {
				effective.PlainText = latestText
				p.logger.Info("纯 @机器人 触发，已从飞书历史消息拉取群最近一条消息",
					"chat_id", msg.ChatID,
					"target_message_id", targetID,
				)
				return &effective, "", false
			}
		}

		return nil, "未在当前群找到最近可分析的告警消息。\n\n你可以：\n1. 对某条告警消息点「回复」并 `@机器人`\n2. 直接发送 `@机器人 <报错日志/堆栈>`\n3. 发送 `@机器人 /help` 查看所有命令", true
	}

	return &effective, "", false
}
