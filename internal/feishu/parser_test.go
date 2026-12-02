package feishu

import (
	"strings"
	"testing"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

//go:fix inline
func strPtr(s string) *string { return new(s) }

func TestExtractPlainText_AllTypes(t *testing.T) {
	// 1. text + @占位符清理
	mentions := []*larkim.MentionEvent{
		{Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("ou_bot_1")}},
	}
	txt := ExtractPlainText("text", `{"text":"@_user_1 [CRITICAL] order-service OOMKilled"}`, mentions)
	if txt != "[CRITICAL] order-service OOMKilled" {
		t.Fatalf("unexpected text parse: %q", txt)
	}

	// 2. post 富文本
	postJSON := `{
		"zh_cn": {
			"title": "Prometheus 告警通知",
			"content": [
				[{"tag":"text","text":"服务: order-service"}],
				[{"tag":"text","text":"错误: context deadline exceeded at internal/order/service.go:42"}]
			]
		}
	}`
	postTxt := ExtractPlainText("post", postJSON, nil)
	if !strings.Contains(postTxt, "Prometheus 告警通知") || !strings.Contains(postTxt, "internal/order/service.go:42") {
		t.Fatalf("unexpected post parse: %q", postTxt)
	}

	// 3. interactive 告警卡片（模拟第三方监控机器人发出的卡片）
	cardJSON := `{
		"header": {"title": {"tag": "plain_text", "content": "🔥 [FIRING:1] PaymentTimeout"}},
		"elements": [
			{"tag": "div", "fields": [
				{"text": {"tag": "lark_md", "content": "**环境**: prod"}},
				{"text": {"tag": "lark_md", "content": "**实例**: pay-node-03"}}
			]},
			{"tag": "markdown", "content": "堆栈: internal/pay/gateway.go:88 ErrGatewayTimeout"}
		]
	}`
	cardTxt := ExtractPlainText("interactive", cardJSON, nil)
	for _, want := range []string{"PaymentTimeout", "**环境**: prod", "internal/pay/gateway.go:88"} {
		if !strings.Contains(cardTxt, want) {
			t.Fatalf("interactive card missing %q, got:\n%s", want, cardTxt)
		}
	}
}

func TestParseReceiveEvent_CommandAndMention(t *testing.T) {
	ev := &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderType: new("user"),
				SenderId:   &larkim.UserId{OpenId: new("ou_user_1")},
			},
			Message: &larkim.EventMessage{
				MessageId:   new("om_123"),
				ChatId:      new("oc_group_1"),
				ChatType:    new("group"),
				MessageType: new("text"),
				Content:     new(`{"text":"@_user_1 /info"}`),
				Mentions: []*larkim.MentionEvent{
					{Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("ou_bot_self")}},
				},
			},
		},
	}

	msg := ParseReceiveEvent(ev, "ou_bot_self")
	if msg == nil {
		t.Fatalf("expected parsed message")
	}
	if !msg.IsMentioned {
		t.Fatalf("expected IsMentioned=true")
	}
	if msg.Command != "/info" {
		t.Fatalf("expected command /info, got %q", msg.Command)
	}
}

func TestParseCommand_HelpAndBranch(t *testing.T) {
	cases := []struct {
		name        string
		text        string
		isMentioned bool
		chatType    string
		wantCmd     string
		wantArgs    string
	}{
		{"p2p help", "/help", false, "p2p", "/help", ""},
		{"group mention help", "  /HELP  ", true, "group", "/help", ""},
		{"group unmentioned help ignored", "/help", false, "group", "", ""},
		{"p2p branch with arg", "/branch release/v2.4", false, "p2p", "/branch", "release/v2.4"},
		{"group mention branch", "/branch   hotfix/pay-101  ", true, "group", "/branch", "hotfix/pay-101"},
		{"branch without arg", "/branch", false, "p2p", "/branch", ""},
		{"non command", "帮我看下 /branch 这个报错", true, "group", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, args := ParseCommand(tc.text, tc.isMentioned, tc.chatType)
			if cmd != tc.wantCmd || args != tc.wantArgs {
				t.Fatalf("ParseCommand(%q) = (%q, %q), want (%q, %q)", tc.text, cmd, args, tc.wantCmd, tc.wantArgs)
			}
		})
	}
}
