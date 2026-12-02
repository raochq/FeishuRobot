package pipeline

import (
	"context"
	"errors"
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

type mockMessenger struct {
	mu          sync.Mutex
	replies     []recordedMsg
	patches     []recordedMsg
	patchErr    error
	nextReplyID int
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
}

func (a *mockAnalyzer) Analyze(_ context.Context, req *ai.AnalyzeRequest) (*model.DiagnosisResult, error) {
	a.mu.Lock()
	a.branches = append(a.branches, req.Group.GitBranch)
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

func TestPipeline_HelpAndBranchSwitchCommands(t *testing.T) {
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
	// 2. /branch 缺少参数 -> 返回用法提示，不修改原分支
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_branch_empty",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "/branch",
		Command:     "/branch",
		CommandArgs: "",
	})
	// 3. /branch release/v3.0 -> 动态切换分支
	p.Submit(&model.IncomingMessage{
		MessageID:   "om_branch_ok",
		ChatID:      "oc_prod",
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "/branch release/v3.0",
		Command:     "/branch",
		CommandArgs: "release/v3.0",
	})
	// 4. 切换后发送告警 -> AI 应使用新分支 release/v3.0 分析
	p.Submit(&model.IncomingMessage{
		MessageID: "om_alert_after_switch",
		ChatID:    "oc_prod",
		ChatType:  "group",
		SenderID:  "ou_alert",
		PlainText: "[CRITICAL] 支付接口超时故障需要排查",
	})

	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	var gotHelp, gotEmptyHint, gotSwitched bool
	for _, r := range msgr.replies {
		switch r.targetID {
		case "om_help":
			gotHelp = strings.Contains(r.cardJSON, "/help") && strings.Contains(r.cardJSON, "/branch")
		case "om_branch_empty":
			gotEmptyHint = strings.Contains(r.cardJSON, "请提供要切换的目标分支名称")
		case "om_branch_ok":
			gotSwitched = strings.Contains(r.cardJSON, "release/v3.0") && strings.Contains(r.cardJSON, "green")
		}
	}
	if !gotHelp || !gotEmptyHint || !gotSwitched {
		t.Fatalf("command replies mismatch: help=%v empty=%v switched=%v", gotHelp, gotEmptyHint, gotSwitched)
	}
	if len(analyzer.branches) != 1 || analyzer.branches[0] != "release/v3.0" {
		t.Fatalf("expected alert analyzed on switched branch release/v3.0, got %v", analyzer.branches)
	}
}
