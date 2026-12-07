package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"feishu-alert-bot/internal/ai"
	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/dedup"
	"feishu-alert-bot/internal/filter"
	"feishu-alert-bot/internal/gitcode"
	"feishu-alert-bot/internal/model"
)

type sentCardRecord struct {
	idType   string
	id       string
	cardJSON string
}

type mockMessenger struct {
	mu           sync.Mutex
	replies      []recordedMsg
	patches      []recordedMsg
	sentCards    []sentCardRecord
	patchErr     error
	nextReplyID  int
	chatNames    map[string]string
	userNames    map[string]string
	messagesByID map[string]string
	latestByChat map[string]string
}

func (m *mockMessenger) SendCard(_ context.Context, receiveIDType, receiveID, cardJSON string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentCards = append(m.sentCards, sentCardRecord{idType: receiveIDType, id: receiveID, cardJSON: cardJSON})
	return "om_sent_" + receiveID, nil
}

func (m *mockMessenger) GetMessageText(_ context.Context, messageID string) (string, error) {
	if m.messagesByID != nil {
		if txt, ok := m.messagesByID[messageID]; ok {
			return txt, nil
		}
	}
	return "", errors.New("message not found")
}

func (m *mockMessenger) GetLatestGroupMessage(_ context.Context, chatID, _, _ string) (string, string, error) {
	if m.latestByChat != nil {
		if txt, ok := m.latestByChat[chatID]; ok {
			return "om_hist_latest", txt, nil
		}
	}
	return "", "", nil
}

func (m *mockMessenger) GetChatName(_ context.Context, chatID string) (string, error) {
	if m.chatNames != nil {
		if name, ok := m.chatNames[chatID]; ok {
			return name, nil
		}
	}
	return "", errors.New("chat not found")
}

func (m *mockMessenger) GetUserName(_ context.Context, openID string) (string, error) {
	if m.userNames != nil {
		if name, ok := m.userNames[openID]; ok {
			return name, nil
		}
	}
	return "", errors.New("user not found")
}

type recordedMsg struct {
	targetID string
	cardJSON string
}

func (m *mockMessenger) ReplyCard(_ context.Context, parentID, cardJSON string, _ bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextReplyID++
	m.replies = append(m.replies, recordedMsg{targetID: parentID, cardJSON: cardJSON})
	return "om_reply_" + string(rune('0'+m.nextReplyID)), nil
}

func (m *mockMessenger) PatchCard(_ context.Context, msgID, cardJSON string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.patchErr != nil {
		return m.patchErr
	}
	m.patches = append(m.patches, recordedMsg{targetID: msgID, cardJSON: cardJSON})
	return nil
}

type mockAnalyzer struct {
	mu       sync.Mutex
	branches []string
	inputs   []string
}

func (a *mockAnalyzer) Analyze(_ context.Context, req *ai.AnalyzeRequest) (*model.DiagnosisResult, error) {
	a.mu.Lock()
	a.branches = append(a.branches, req.Group.GitBranch)
	a.inputs = append(a.inputs, req.Message.PlainText)
	a.mu.Unlock()
	return &model.DiagnosisResult{
		Summary:   "定位完成（分支 " + req.Group.GitBranch + "）",
		Severity:  model.SeverityHigh,
		GroupName: req.Group.Name,
		GitBranch: req.Group.GitBranch,
		Model:     "mock-model",
		Duration:  200 * time.Millisecond,
	}, nil
}

type noopCodeProvider struct{}

func (noopCodeProvider) ForGroup(context.Context, model.GroupContext) (*gitcode.BranchReader, error) {
	return nil, errors.New("not used")
}

func TestPipeline_MultiGroupBranchRoutingAndInfoCommand(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Feishu.AppID = "cli_1"
	cfg.Feishu.AppSecret = "sec_1"
	cfg.AI.BaseURL = "https://api.example.com/v1"
	cfg.AI.APIKey = "sk-1"
	cfg.AI.Model = "mock"
	cfg.Groups["oc_prod"] = config.GroupConfig{Name: "生产群", GitBranch: "main"}
	cfg.Groups["oc_rel"] = config.GroupConfig{Name: "发布群", GitBranch: "release/v2.3"}

	flt, err := filter.NewEngine(cfg.Filter, "ou_bot_self")
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	dd := dedup.NewDeduplicator(cfg.Dedup)
	defer dd.Close()

	msgr := &mockMessenger{}
	analyzer := &mockAnalyzer{}

	p := New(Options{
		PipelineCfg:  config.PipelineConfig{WorkerCount: 2, QueueSize: 16, TaskTimeout: 5 * time.Second},
		FeishuCfg:    cfg.Feishu,
		BotOpenID:    "ou_bot_self",
		Resolver:     cfg,
		Filter:       flt,
		Dedup:        dd,
		CodeProvider: noopCodeProvider{},
		Analyzer:     analyzer,
		Messenger:    msgr,
	})

	ctx := t.Context()
	p.Start(ctx)

	// 1. 两个群同时收到告警，分别路由到 main 与 release/v2.3
	p.Submit(&model.IncomingMessage{
		MessageID: "om_1",
		ChatID:    "oc_prod",
		ChatType:  "group",
		SenderID:  "ou_alert_bot",
		PlainText: "[CRITICAL] 生产数据库连接池耗尽异常",
	})
	p.Submit(&model.IncomingMessage{
		MessageID: "om_2",
		ChatID:    "oc_rel",
		ChatType:  "group",
		SenderID:  "ou_alert_bot",
		PlainText: "[CRITICAL] 灰度支付网关请求超时异常",
	})
	// 2. 未配置群发送 /info 指令 -> 回复群 chat_id 引导卡片
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_3",
		ChatID:      "oc_new_group",
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "/info",
		Command:     "/info",
	})

	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if len(analyzer.branches) != 2 {
		t.Fatalf("expected 2 AI analyses, got %v", analyzer.branches)
	}
	joinedBranches := strings.Join(analyzer.branches, ",")
	if !strings.Contains(joinedBranches, "main") || !strings.Contains(joinedBranches, "release/v2.3") {
		t.Fatalf("expected both main and release/v2.3 analyzed, got %v", analyzer.branches)
	}
	if len(msgr.patches) != 2 {
		t.Fatalf("expected 2 patched diagnosis cards, got %d", len(msgr.patches))
	}

	// 验证 /info 回复了 oc_new_group
	foundInfo := false
	for _, r := range msgr.replies {
		if r.targetID == "om_3" && strings.Contains(r.cardJSON, "oc_new_group") {
			foundInfo = true
		}
	}
	if !foundInfo {
		t.Fatalf("expected /info card containing oc_new_group")
	}
}

func TestPipeline_PatchFallbackToReply(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Groups["oc_prod"] = config.GroupConfig{Name: "生产群", GitBranch: "main"}
	flt, _ := filter.NewEngine(cfg.Filter, "ou_bot_self")
	dd := dedup.NewDeduplicator(cfg.Dedup)
	defer dd.Close()

	msgr := &mockMessenger{patchErr: errors.New("patch failed")}
	p := New(Options{
		PipelineCfg: config.PipelineConfig{WorkerCount: 1, QueueSize: 4, TaskTimeout: 5 * time.Second},
		FeishuCfg:   cfg.Feishu,
		BotOpenID:   "ou_bot_self",
		Resolver:    cfg,
		Filter:      flt,
		Dedup:       dd,
		Analyzer:    &mockAnalyzer{},
		Messenger:   msgr,
	})
	p.Start(context.Background())
	p.Submit(&model.IncomingMessage{
		MessageID: "om_fallback",
		ChatID:    "oc_prod",
		ChatType:  "group",
		SenderID:  "ou_alert",
		PlainText: "[ERROR] 服务响应超时故障需要立即排查",
	})
	_ = p.Shutdown(context.Background())

	// 1 次占位卡片 + 1 次 Patch 失败降级后的结果回复卡片
	if len(msgr.replies) != 2 {
		t.Fatalf("expected 2 replies (placeholder + fallback result), got %d", len(msgr.replies))
	}
	if !strings.Contains(msgr.replies[1].cardJSON, "定位完成（分支 main）") {
		t.Fatalf("expected fallback reply with diagnosis result, got %s", msgr.replies[1].cardJSON)
	}
}

func TestPipeline_HelpAndSetConfigCommands(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Groups["oc_prod"] = config.GroupConfig{Name: "生产群", GitBranch: "main"}
	flt, _ := filter.NewEngine(cfg.Filter, "ou_bot_self")
	dd := dedup.NewDeduplicator(cfg.Dedup)
	defer dd.Close()

	msgr := &mockMessenger{}
	analyzer := &mockAnalyzer{}

	// 使用 1 个 worker 保证指令与后续告警顺序执行
	p := New(Options{
		PipelineCfg: config.PipelineConfig{WorkerCount: 1, QueueSize: 16, TaskTimeout: 5 * time.Second},
		FeishuCfg:   cfg.Feishu,
		BotOpenID:   "ou_bot_self",
		Resolver:    cfg,
		Filter:      flt,
		Dedup:       dd,
		Analyzer:    analyzer,
		Messenger:   msgr,
	})
	p.Start(context.Background())

	// 1. /help 命令
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_help",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "/help",
		Command:     "/help",
	})
	// 2. /set 缺少参数 -> 返回用法提示，不修改原配置
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_set_empty",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "/set",
		Command:     "/set",
		CommandArgs: "",
	})
	// 3. /set 未知 key -> 返回错误提示
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_set_invalid_key",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "/set foo=bar",
		Command:     "/set",
		CommandArgs: "foo=bar",
	})
	// 4. /set git_branch=release/v3.0 environment=staging service=pay-svc -> 动态批量更新配置
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_set_ok",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "/set git_branch=release/v3.0 environment=staging service=pay-svc",
		Command:     "/set",
		CommandArgs: "git_branch=release/v3.0 environment=staging service=pay-svc",
	})
	// 5. 修改后发送告警 -> AI 应使用新分支 release/v3.0 分析
	p.Submit(&model.IncomingMessage{
		MessageID: "om_alert_after_set",
		ChatID:    "oc_prod",
		ChatType:  "group",
		SenderID:  "ou_alert",
		PlainText: "[CRITICAL] 支付接口超时故障需要排查",
	})

	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	var gotHelp, gotEmptyHint, gotInvalidKey, gotSetOK bool
	for _, r := range msgr.replies {
		switch r.targetID {
		case "om_help":
			gotHelp = strings.Contains(r.cardJSON, "/help") && strings.Contains(r.cardJSON, "/set")
		case "om_set_empty":
			gotEmptyHint = strings.Contains(r.cardJSON, "key=value")
		case "om_set_invalid_key":
			gotInvalidKey = strings.Contains(r.cardJSON, "不支持的配置项")
		case "om_set_ok":
			gotSetOK = strings.Contains(r.cardJSON, "release/v3.0") && strings.Contains(r.cardJSON, "staging") && strings.Contains(r.cardJSON, "green")
		}
	}
	if !gotHelp || !gotEmptyHint || !gotInvalidKey || !gotSetOK {
		t.Fatalf("command replies mismatch: help=%v empty=%v invalidKey=%v setOK=%v", gotHelp, gotEmptyHint, gotInvalidKey, gotSetOK)
	}
	if len(analyzer.branches) != 1 || analyzer.branches[0] != "release/v3.0" {
		t.Fatalf("expected alert analyzed on switched branch release/v3.0, got %v", analyzer.branches)
	}
}

func TestPipeline_SaveCommandPersistsToYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	rawYAML := `
feishu:
  app_id: "cli_1"
  app_secret: "sec_1"
ai:
  base_url: "https://api.example.com/v1"
  api_key: "sk-1"
  model: "mock"
git:
  default_branch: "main"
groups:
  "oc_prod":
    name: "生产群"
    git_branch: "main"
`
	if err := os.WriteFile(cfgPath, []byte(rawYAML), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	flt, _ := filter.NewEngine(cfg.Filter, "ou_bot_self")
	dd := dedup.NewDeduplicator(cfg.Dedup)
	defer dd.Close()

	msgr := &mockMessenger{
		chatNames: map[string]string{"oc_new_alert_group": "核心交易告警群"},
		userNames: map[string]string{"ou_player_1": "阿尧"},
	}
	p := New(Options{
		PipelineCfg: config.PipelineConfig{WorkerCount: 1, QueueSize: 8, TaskTimeout: 5 * time.Second},
		FeishuCfg:   cfg.Feishu,
		BotOpenID:   "ou_bot_self",
		Resolver:    cfg,
		Filter:      flt,
		Dedup:       dd,
		Analyzer:    &mockAnalyzer{},
		Messenger:   msgr,
	})
	p.Start(context.Background())

	// 1. 已有群先通过 /set 修改分支与服务名，再执行 /save 持久化
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_switch",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_player_1",
		IsMentioned: true,
		PlainText:   `/set git_branch=release/v4.0 service=order-v4 extra_prompt="排查 V4 支付"`,
		Command:     "/set",
		CommandArgs: `git_branch=release/v4.0 service=order-v4 extra_prompt="排查 V4 支付"`,
	})
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_save",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_player_1",
		IsMentioned: true,
		PlainText:   "/save",
		Command:     "/save",
	})
	// 2. 新群执行 /save -> 自动填充真实群名称“核心交易告警群”
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_save_new_group",
		ChatID:      "oc_new_alert_group",
		ChatType:    "group",
		SenderID:    "ou_player_1",
		IsMentioned: true,
		PlainText:   "/save",
		Command:     "/save",
	})
	// 3. 新单聊执行 /save -> 自动填充用户昵称“阿尧”
	p.Submit(&model.IncomingMessage{
		MessageID: "om_save_p2p",
		ChatID:    "oc_p2p_player_1",
		ChatType:  "p2p",
		SenderID:  "ou_player_1",
		PlainText: "/save",
		Command:   "/save",
	})

	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	foundSaveOK := false
	for _, r := range msgr.replies {
		if r.targetID == "om_save" && strings.Contains(r.cardJSON, "release/v4.0") && strings.Contains(r.cardJSON, "green") {
			foundSaveOK = true
		}
	}
	if !foundSaveOK {
		t.Fatalf("expected /save success card, got %+v", msgr.replies)
	}

	// 重新加载配置文件验证三个会话均正确落盘（含真实群名与用户昵称）
	reloaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	prod, ok := reloaded.ResolveGroup("oc_prod", "group")
	if !ok || prod.GitBranch != "release/v4.0" || prod.Service != "order-v4" || prod.ExtraPrompt != "排查 V4 支付" || prod.Name != "生产群" {
		t.Fatalf("expected persisted release/v4.0 + service + extra_prompt with name 生产群, got ok=%v %+v", ok, prod)
	}
	newGrp, ok := reloaded.ResolveGroup("oc_new_alert_group", "group")
	if !ok || newGrp.Name != "核心交易告警群" {
		t.Fatalf("expected new group auto-named 核心交易告警群, got ok=%v %+v", ok, newGrp)
	}
	p2p, ok := reloaded.ResolveGroup("oc_p2p_player_1", "p2p")
	if !ok || p2p.Name != "阿尧" {
		t.Fatalf("expected p2p auto-named 阿尧, got ok=%v %+v", ok, p2p)
	}
}

func TestPipeline_MentionOnlyPureAtAndQuotedReply(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Groups["oc_mention_only"] = config.GroupConfig{
		Name:        "按需诊断群",
		GitBranch:   "release/v5.0",
		TriggerMode: config.TriggerModeMentionOnly,
	}
	cfg.Groups["oc_restarted"] = config.GroupConfig{
		Name:        "刚重启的群",
		GitBranch:   "main",
		TriggerMode: config.TriggerModeMentionOnly,
	}
	cfg.Groups["oc_empty"] = config.GroupConfig{
		Name:        "空消息群",
		GitBranch:   "main",
		TriggerMode: config.TriggerModeMentionOnly,
	}

	flt, _ := filter.NewEngine(cfg.Filter, "ou_bot_self")
	dd := dedup.NewDeduplicator(cfg.Dedup)
	defer dd.Close()

	msgr := &mockMessenger{
		messagesByID: map[string]string{
			"om_quoted_alert": "[CRITICAL] 支付服务 Redis 连接池耗尽",
		},
		latestByChat: map[string]string{
			"oc_restarted": "[ERROR] 重启前的历史告警：数据库连接超时",
		},
	}
	analyzer := &mockAnalyzer{}

	p := New(Options{
		PipelineCfg: config.PipelineConfig{WorkerCount: 1, QueueSize: 16, TaskTimeout: 5 * time.Second},
		FeishuCfg:   cfg.Feishu,
		BotOpenID:   "ou_bot_self",
		Resolver:    cfg,
		Filter:      flt,
		Dedup:       dd,
		Analyzer:    analyzer,
		Messenger:   msgr,
	})
	p.Start(context.Background())

	// 场景 1：mention_only 群先收到告警（不自动分析），中间夹杂一句短回复“看一下”，再发纯 @机器人 -> 应分析刚才的告警
	p.Submit(&model.IncomingMessage{
		MessageID: "om_alert_1",
		ChatID:    "oc_mention_only",
		ChatType:  "group",
		SenderID:  "ou_alert_bot",
		PlainText: "[CRITICAL] 订单服务 OOMKilled 内存溢出告警",
	})
	p.Submit(&model.IncomingMessage{
		MessageID: "om_short_chat",
		ChatID:    "oc_mention_only",
		ChatType:  "group",
		SenderID:  "ou_user_1",
		PlainText: "看一下",
	})
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_pure_at",
		ChatID:      "oc_mention_only",
		ChatType:    "group",
		SenderID:    "ou_user_2",
		IsMentioned: true,
		PlainText:   "",
	})

	// 场景 2：引用回复某条告警并 @机器人 附带追问
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_reply_at",
		ParentID:    "om_quoted_alert",
		ChatID:      "oc_mention_only",
		ChatType:    "group",
		SenderID:    "ou_user_2",
		IsMentioned: true,
		PlainText:   "帮我查下是否配置了最大连接数",
	})

	// 场景 3：内存无缓存（模拟重启后），发纯 @机器人 -> 自动通过飞书历史 API 兜底拉取最近消息
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_pure_at_restarted",
		ChatID:      "oc_restarted",
		ChatType:    "group",
		SenderID:    "ou_user_3",
		IsMentioned: true,
		PlainText:   "",
	})

	// 场景 4：既无缓存又无历史消息，发纯 @机器人 -> 返回友好提示卡片而不调用 AI
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_pure_at_empty",
		ChatID:      "oc_empty",
		ChatType:    "group",
		SenderID:    "ou_user_4",
		IsMentioned: true,
		PlainText:   "",
	})

	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if len(analyzer.inputs) != 3 {
		t.Fatalf("expected 3 AI analyses, got %d: %+v", len(analyzer.inputs), analyzer.inputs)
	}
	if !strings.Contains(analyzer.inputs[0], "订单服务 OOMKilled") {
		t.Fatalf("scene 1 expected recent alert analyzed, got %q", analyzer.inputs[0])
	}
	if !strings.Contains(analyzer.inputs[1], "Redis 连接池耗尽") || !strings.Contains(analyzer.inputs[1], "最大连接数") {
		t.Fatalf("scene 2 expected quoted alert + user question, got %q", analyzer.inputs[1])
	}
	if !strings.Contains(analyzer.inputs[2], "重启前的历史告警") {
		t.Fatalf("scene 3 expected history fallback alert, got %q", analyzer.inputs[2])
	}

	foundNotice := false
	for _, r := range msgr.replies {
		if r.targetID == "om_pure_at_empty" && strings.Contains(r.cardJSON, "未找到可分析的消息内容") {
			foundNotice = true
		}
	}
	if !foundNotice {
		t.Fatalf("scene 4 expected friendly notice card when no recent message exists")
	}
}

func TestPipeline_InlineBranchAndNotifyTags(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Groups["oc_relay_group"] = config.GroupConfig{
		Name:        "云端日志中转告警群",
		GitBranch:   "main",
		TriggerMode: config.TriggerModeAuto,
	}

	flt, _ := filter.NewEngine(cfg.Filter, "ou_bot_self")
	dd := dedup.NewDeduplicator(cfg.Dedup)
	defer dd.Close()

	msgr := &mockMessenger{}
	analyzer := &mockAnalyzer{}

	p := New(Options{
		PipelineCfg: config.PipelineConfig{WorkerCount: 1, QueueSize: 8, TaskTimeout: 5 * time.Second},
		FeishuCfg:   cfg.Feishu,
		BotOpenID:   "ou_bot_self",
		Resolver:    cfg,
		Filter:      flt,
		Dedup:       dd,
		Analyzer:    analyzer,
		Messenger:   msgr,
	})
	p.Start(context.Background())

	// 模拟云主机经飞书自定义机器人发进群的告警（携带 [branch=dev/tw_dev] 与 [notify=...]）
	p.Submit(&model.IncomingMessage{
		MessageID:  "om_relay_1",
		ChatID:     "oc_relay_group",
		ChatType:   "group",
		SenderType: "app",
		SenderID:   "ou_custom_webhook_bot",
		PlainText:  "[告警] [branch=dev/tw_dev] [notify=oc_relay_group,alice@example.com] pb.MessageErrorNoti ErrCode=-1088",
	})

	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// 1. 本次分析应临时使用 dev/tw_dev，但群长期默认配置仍为 main
	if len(analyzer.branches) != 1 || analyzer.branches[0] != "dev/tw_dev" {
		t.Fatalf("expected inline branch dev/tw_dev used, got %v", analyzer.branches)
	}
	resolved, _ := cfg.ResolveGroup("oc_relay_group", "group")
	if resolved.GitBranch != "main" {
		t.Fatalf("expected group default branch main unchanged, got %q", resolved.GitBranch)
	}

	// 2. 应跳过当前群 oc_relay_group 避免重复，并向 alice@example.com 额外推送诊断卡片
	if len(msgr.sentCards) != 1 || msgr.sentCards[0].idType != "email" || msgr.sentCards[0].id != "alice@example.com" {
		t.Fatalf("expected 1 extra notification to alice@example.com, got %+v", msgr.sentCards)
	}
}
