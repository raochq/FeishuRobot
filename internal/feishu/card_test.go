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

func TestBuildHelpAndBranchSwitchCard(t *testing.T) {
	group := model.GroupContext{ChatID: "oc_prod", Name: "生产群", GitBranch: "main", Configured: true}

	helpRaw, err := BuildHelpCard("group", group)
	if err != nil {
		t.Fatalf("BuildHelpCard failed: %v", err)
	}
	for _, want := range []string{"/help", "/info", "/branch", "main"} {
		if !strings.Contains(helpRaw, want) {
			t.Fatalf("help card missing %q", want)
		}
	}

	commit := &model.CommitInfo{ShortSHA: "1a2b3c", Subject: "fix timeout", Author: "bob", Date: "2026-12-02"}
	okRaw, err := BuildBranchSwitchCard("oc_prod", group, "main", "release/v2.4", commit, "")
	if err != nil {
		t.Fatalf("BuildBranchSwitchCard(ok) failed: %v", err)
	}
	for _, want := range []string{"main", "release/v2.4", "1a2b3c", "green"} {
		if !strings.Contains(okRaw, want) {
			t.Fatalf("branch switch ok card missing %q", want)
		}
	}

	errRaw, err := BuildBranchSwitchCard("oc_prod", group, "main", "", nil, "分支不存在")
	if err != nil {
		t.Fatalf("BuildBranchSwitchCard(err) failed: %v", err)
	}
	for _, want := range []string{"分支不存在", "orange", "/branch release/v2.3"} {
		if !strings.Contains(errRaw, want) {
			t.Fatalf("branch switch err card missing %q", want)
		}
	}
}
