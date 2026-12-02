package filter

import (
	"testing"

	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/model"
)

func TestEngine_ShouldProcess(t *testing.T) {
	cfg := config.DefaultConfig().Filter
	cfg.AlertRegexes = []string{`(?i)\[firing:\d+\]`}

	eng, err := NewEngine(cfg, "ou_bot_self")
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	autoGroup := model.GroupContext{ChatID: "oc_1", TriggerMode: config.TriggerModeAuto}
	mentionGroup := model.GroupContext{ChatID: "oc_2", TriggerMode: config.TriggerModeMentionOnly}

	// 1. 自身消息必须忽略
	ok, reason := eng.ShouldProcess(&model.IncomingMessage{
		ChatType:  "group",
		SenderID:  "ou_bot_self",
		PlainText: "[CRITICAL] 机器人自己回复的告警卡片",
	}, autoGroup)
	if ok || reason != "self_message" {
		t.Fatalf("expected self_message skipped, got ok=%v reason=%s", ok, reason)
	}

	// 2. 第三方告警机器人发出命中关键词的长消息 -> 自动触发
	ok, _ = eng.ShouldProcess(&model.IncomingMessage{
		ChatType:   "group",
		SenderType: "app",
		SenderID:   "ou_other_alert_bot",
		PlainText:  "[FIRING:1] order-service 数据库连接超时超过 5 秒",
	}, autoGroup)
	if !ok {
		t.Fatalf("expected alert from third-party bot accepted")
	}

	// 3. 普通群闲聊 -> 忽略
	ok, reason = eng.ShouldProcess(&model.IncomingMessage{
		ChatType:  "group",
		SenderID:  "ou_user_1",
		PlainText: "大家中午一起去吃什么呀，今天天气不错",
	}, autoGroup)
	if ok || reason != "not_alert" {
		t.Fatalf("expected normal chat ignored, got ok=%v reason=%s", ok, reason)
	}

	// 4. 短词（即便包含“异常”）-> 忽略防误触
	ok, reason = eng.ShouldProcess(&model.IncomingMessage{
		ChatType:  "group",
		SenderID:  "ou_user_1",
		PlainText: "有异常吗",
	}, autoGroup)
	if ok || reason != "text_too_short" {
		t.Fatalf("expected short text ignored, got ok=%v reason=%s", ok, reason)
	}

	// 5. mention_only 群：未 @ 忽略，@ 则通过
	ok, reason = eng.ShouldProcess(&model.IncomingMessage{
		ChatType:  "group",
		SenderID:  "ou_other_bot",
		PlainText: "[CRITICAL] 严重告警：服务崩溃了请立即查看",
	}, mentionGroup)
	if ok || reason != "mention_only" {
		t.Fatalf("expected mention_only skip, got ok=%v reason=%s", ok, reason)
	}

	ok, _ = eng.ShouldProcess(&model.IncomingMessage{
		ChatType:    "group",
		SenderID:    "ou_user_1",
		IsMentioned: true,
		PlainText:   "帮我看看这段日志",
	}, mentionGroup)
	if !ok {
		t.Fatalf("expected mentioned message accepted in mention_only group")
	}
}
