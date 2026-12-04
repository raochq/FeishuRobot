package feishu

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"feishu-alert-bot/internal/model"
)

func TestBuildDiagnosisCard_JSONAndUpdateMulti(t *testing.T) {
	res := &model.DiagnosisResult{
		Summary:  "支付网关调用超时导致下单接口 500",
		Severity: model.SeverityCritical,
		RootCauses: []string{
			"ChargeV23 超时时间配置过短且缺少重试退避",
		},
		CodeReferences: []model.CodeReference{
			{File: "internal/pay/gateway.go", Line: "4", Reason: "直接返回 ErrGatewayTimeoutV23"},
		},
		CheckSteps:     []string{"检查 pay-gateway 延迟监控"},
		Suggestions:    []string{"调整超时至 3s 并增加熔断"},
		GroupName:      "V2.3 灰度告警群",
		GitBranch:      "release/v2.3",
		CommitShortSHA: "abc1234",
		Model:          "deepseek-chat",
		ToolCallsCount: 2,
		Duration:       3200 * time.Millisecond,
	}

	raw, err := BuildDiagnosisCard(res)
	if err != nil {
		t.Fatalf("BuildDiagnosisCard failed: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("invalid json card: %v", err)
	}

	cfg := parsed["config"].(map[string]any)
	if cfg["update_multi"] != true || cfg["wide_screen_mode"] != true {
		t.Fatalf("expected update_multi and wide_screen_mode true, got %+v", cfg)
	}
	header := parsed["header"].(map[string]any)
	if header["template"] != "red" {
		t.Fatalf("expected red template for critical severity, got %v", header["template"])
	}
	for _, want := range []string{"release/v2.3", "abc1234", "internal/pay/gateway.go:4", "代码检索: 2 次"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("card missing %q", want)
		}
	}
}

func TestBuildGroupInfoCard(t *testing.T) {
	group := model.GroupContext{
		ChatID:     "oc_test_1",
		Name:       "生产群",
		GitBranch:  "main",
		GitRepoURL: "https://git.example.com/a/b.git",
		Configured: true,
	}
	commit := &model.CommitInfo{ShortSHA: "9f8e7d", Subject: "fix pool leak", Author: "alice", Date: "2026-12-01"}
	raw, err := BuildGroupInfoCard("oc_test_1", group, true, commit, nil)
	if err != nil {
		t.Fatalf("BuildGroupInfoCard failed: %v", err)
	}
	for _, want := range []string{"oc_test_1", "main", "9f8e7d", "fix pool leak"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("info card missing %q", want)
		}
	}
}

func TestBuildHelpSetAndSaveCards(t *testing.T) {
	group := model.GroupContext{ChatID: "oc_prod", Name: "生产群", GitBranch: "main", Configured: true}

	helpRaw, err := BuildHelpCard("group", group)
	if err != nil {
		t.Fatalf("BuildHelpCard failed: %v", err)
	}
	for _, want := range []string{"/help", "/info", "/set", "/save", "git_branch", "main"} {
		if !strings.Contains(helpRaw, want) {
			t.Fatalf("help card missing %q", want)
		}
	}

	commit := &model.CommitInfo{ShortSHA: "1a2b3c", Subject: "fix timeout", Author: "bob", Date: "2026-12-02"}
	changes := []ConfigChange{
		{Key: "git_branch", OldValue: "main", NewValue: "release/v2.4"},
		{Key: "environment", OldValue: "prod", NewValue: "staging"},
	}
	okRaw, err := BuildSetConfigCard("oc_prod", group, changes, commit, "")
	if err != nil {
		t.Fatalf("BuildSetConfigCard(ok) failed: %v", err)
	}
	for _, want := range []string{"git_branch", "release/v2.4", "environment", "staging", "1a2b3c", "green"} {
		if !strings.Contains(okRaw, want) {
			t.Fatalf("set config ok card missing %q", want)
		}
	}

	errRaw, err := BuildSetConfigCard("oc_prod", group, nil, nil, "不支持的配置项")
	if err != nil {
		t.Fatalf("BuildSetConfigCard(err) failed: %v", err)
	}
	for _, want := range []string{"不支持的配置项", "orange", "/set git_branch=release/v2.3"} {
		if !strings.Contains(errRaw, want) {
			t.Fatalf("set config err card missing %q", want)
		}
	}

	saveOK, err := BuildSaveConfigCard("oc_prod", group, "config.yaml", "")
	if err != nil {
		t.Fatalf("BuildSaveConfigCard(ok) failed: %v", err)
	}
	for _, want := range []string{"oc_prod", "config.yaml", "main", "green"} {
		if !strings.Contains(saveOK, want) {
			t.Fatalf("save ok card missing %q", want)
		}
	}

	saveErr, err := BuildSaveConfigCard("oc_prod", group, "config.yaml", "当前配置文件无写权限")
	if err != nil {
		t.Fatalf("BuildSaveConfigCard(err) failed: %v", err)
	}
	if !strings.Contains(saveErr, "无写权限") || !strings.Contains(saveErr, "orange") {
		t.Fatalf("unexpected save err card: %s", saveErr)
	}
}

func TestInferReceiveIDTypeAndWebhookCard(t *testing.T) {
	if got := InferReceiveIDType("oc_123", ""); got != "chat_id" {
		t.Fatalf("expected chat_id, got %s", got)
	}
	if got := InferReceiveIDType("ou_123", ""); got != "open_id" {
		t.Fatalf("expected open_id, got %s", got)
	}
	if got := InferReceiveIDType("on_123", ""); got != "union_id" {
		t.Fatalf("expected union_id, got %s", got)
	}
	if got := InferReceiveIDType("alice@example.com", ""); got != "email" {
		t.Fatalf("expected email, got %s", got)
	}
	if got := InferReceiveIDType("emp_001", ""); got != "user_id" {
		t.Fatalf("expected user_id, got %s", got)
	}
	if got := InferReceiveIDType("custom", "chat_id"); got != "chat_id" {
		t.Fatalf("expected explicit chat_id, got %s", got)
	}

	card, err := BuildWebhookDiagnosisCard(&model.DiagnosisResult{
		Summary:   "订单超时",
		Severity:  model.SeverityHigh,
		GitBranch: "release/v2.3",
	}, "Web控制台", "[CRITICAL] timeout error")
	if err != nil {
		t.Fatalf("BuildWebhookDiagnosisCard: %v", err)
	}
	for _, want := range []string{"Web控制台", "[CRITICAL] timeout error", "release/v2.3", "订单超时"} {
		if !strings.Contains(card, want) {
			t.Fatalf("webhook card missing %q", want)
		}
	}
}
