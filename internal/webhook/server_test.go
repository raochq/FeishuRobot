package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"feishu-alert-bot/internal/ai"
	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/gitcode"
	"feishu-alert-bot/internal/model"
)

type mockWebhookAnalyzer struct {
	mu       sync.Mutex
	requests []*ai.AnalyzeRequest
	err      error
}

func (a *mockWebhookAnalyzer) Analyze(_ context.Context, req *ai.AnalyzeRequest) (*model.DiagnosisResult, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()
	if a.err != nil {
		return nil, a.err
	}
	return &model.DiagnosisResult{
		Summary:  "分支 " + req.Group.GitBranch + " 支付网关超时",
		Severity: model.SeverityCritical,
		RootCauses: []string{
			"gateway.go 超时阈值设置过短",
		},
		CodeReferences: []model.CodeReference{
			{File: "internal/pay/gateway.go", Line: "42", Reason: "未设置重试与合理超时"},
		},
		CheckSteps:     []string{"检查下游支付延迟"},
		Suggestions:    []string{"将超时调整至 3s"},
		GitBranch:      req.Group.GitBranch,
		CommitShortSHA: "abc1234",
		Model:          "mock-llm",
		ToolCallsCount: 1,
		Duration:       150 * time.Millisecond,
	}, nil
}

type sentRecord struct {
	idType   string
	id       string
	cardJSON string
}

type mockCardSender struct {
	mu      sync.Mutex
	sent    []sentRecord
	failIDs map[string]error
}

func (s *mockCardSender) SendCard(_ context.Context, receiveIDType, receiveID, cardJSON string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err, bad := s.failIDs[receiveID]; bad {
		return "", err
	}
	s.sent = append(s.sent, sentRecord{idType: receiveIDType, id: receiveID, cardJSON: cardJSON})
	return "om_sent_" + receiveID, nil
}

type stubCodeProvider struct {
	err        error
	branches   []string
	headBranch string
}

func (p stubCodeProvider) ForGroup(context.Context, model.GroupContext) (*gitcode.BranchReader, error) {
	if p.err != nil {
		return nil, p.err
	}
	return nil, errors.New("no git repo in test")
}

func (p stubCodeProvider) ListBranches(context.Context, model.GroupContext) ([]string, string, error) {
	if len(p.branches) == 0 {
		return nil, "", errors.New("no branches")
	}
	return p.branches, p.headBranch, nil
}

func TestWebhook_WebUIHealthMetaAndSyncDiagnoseWithNotifications(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.AI.Model = "deepseek-chat"
	cfg.Git.DefaultBranch = "main"
	cfg.Groups["oc_prod_group"] = config.GroupConfig{
		Name:        "生产告警群",
		Environment: "prod",
		Service:     "order-service",
		GitBranch:   "main",
	}

	analyzer := &mockWebhookAnalyzer{}
	sender := &mockCardSender{
		failIDs: map[string]error{"ou_bad_user": errors.New("user not found")},
	}
	srv := NewServer(Options{
		Config:       cfg,
		CodeProvider: stubCodeProvider{},
		Analyzer:     analyzer,
		Sender:       sender,
	})

	// 1. GET / 返回内置诊断网页
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "飞书告警 AI 智能诊断控制台") {
		t.Fatalf("unexpected index page: status=%d", rec.Code)
	}

	// 2. GET /healthz 返回 ok
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("unexpected healthz: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. GET /api/v1/meta 返回非敏感元数据（含已配置群列表）
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "oc_prod_group") || !strings.Contains(rec.Body.String(), "deepseek-chat") {
		t.Fatalf("unexpected meta: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. POST /api/v1/webhook/diagnose：指定分支、问题消息、多个通知目标（群 + 用户 + 邮箱，含重复去重与单目标失败容错）
	reqBody := `{
		"branch": "release/v2.3",
		"message": "[CRITICAL] 支付网关超时 at internal/pay/gateway.go:42",
		"source": "prometheus",
		"notify_targets": [
			{"id": "oc_prod_group"},
			{"id": "ou_alice"}
		],
		"notify_chats": ["oc_prod_group"],
		"notify_users": ["bob@company.com", "ou_bad_user"]
	}`
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/webhook/diagnose", bytes.NewBufferString(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp DiagnoseResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Status != "completed" || resp.Diagnosis == nil {
		t.Fatalf("unexpected diagnose response: %+v", resp)
	}
	if resp.Diagnosis.GitBranch != "release/v2.3" || resp.Diagnosis.Severity != model.SeverityCritical {
		t.Fatalf("unexpected diagnosis payload: %+v", resp.Diagnosis)
	}
	// 4 个去重后的通知目标：oc_prod_group(chat_id), ou_alice(open_id), bob@company.com(email), ou_bad_user(open_id 失败)
	if len(resp.Notifications) != 4 {
		t.Fatalf("expected 4 notification receipts, got %+v", resp.Notifications)
	}
	if len(sender.sent) != 3 {
		t.Fatalf("expected 3 successful Feishu sends, got %d", len(sender.sent))
	}
	if sender.sent[0].idType != "chat_id" || sender.sent[1].idType != "open_id" || sender.sent[2].idType != "email" {
		t.Fatalf("unexpected inferred id types: %+v", sender.sent)
	}
	if !strings.Contains(sender.sent[0].cardJSON, "prometheus") || !strings.Contains(sender.sent[0].cardJSON, "支付网关超时") {
		t.Fatalf("expected webhook card to include source and original alert snippet: %s", sender.sent[0].cardJSON)
	}
}

func TestWebhook_AuthAndAsyncAndNoNotify(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Web.AuthToken = "secret-token-123"
	cfg.Git.DefaultBranch = "main"

	analyzer := &mockWebhookAnalyzer{}
	sender := &mockCardSender{}
	srv := NewServer(Options{
		Config:   cfg,
		Analyzer: analyzer,
		Sender:   sender,
	})

	// 1. 未带 Token 访问 Webhook -> 401
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/webhook/diagnose", bytes.NewBufferString(`{"message":"err"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// 2. 未带 Token 访问 /api/v1/meta -> 不暴露模型/群列表
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"authenticated":false`) {
		t.Fatalf("expected unauthenticated meta response, got %s", rec.Body.String())
	}

	// 3. 带正确 Token 且不指定通知目标 -> 仅返回诊断结果，不触发飞书推送
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/diagnose", bytes.NewBufferString(`{"branch":"dev","message":"[ERROR] cache miss"}`))
	req.Header.Set("Authorization", "Bearer secret-token-123")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with bearer token, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(sender.sent) != 0 {
		t.Fatalf("expected 0 feishu sends when no notify targets specified, got %d", len(sender.sent))
	}

	// 4. 异步模式 async:true -> 立即 202，后台完成后推送到飞书
	asyncReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/diagnose", bytes.NewBufferString(`{"branch":"hotfix/1","message":"[ERROR] async alert","notify_chats":["oc_async_1"],"async":true}`))
	asyncReq.Header.Set("X-Webhook-Token", "secret-token-123")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, asyncReq)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for async request, got %d: %s", rec.Code, rec.Body.String())
	}

	// 等待异步任务在 Shutdown 中排空
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if len(sender.sent) != 1 || sender.sent[0].id != "oc_async_1" {
		t.Fatalf("expected 1 async notification to oc_async_1, got %+v", sender.sent)
	}
}

func TestWebhook_MetaPrefersDefaultGitRepoBranches(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.AI.Model = "deepseek-chat"
	cfg.Git.DefaultLocalPath = "/srv/default-repo"
	cfg.Git.DefaultBranch = "" // 未显式配 default_branch 时自动采用仓库 HEAD 分支
	cfg.Groups["oc_prod"] = config.GroupConfig{Name: "生产群", GitBranch: "release/legacy"}

	srv := NewServer(Options{
		Config: cfg,
		CodeProvider: stubCodeProvider{
			branches:   []string{"dev/tw_dev", "main", "release/v2.4"},
			headBranch: "dev/tw_dev",
		},
		Analyzer: &mockWebhookAnalyzer{},
		Sender:   &mockCardSender{},
	})

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var meta metaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta.BranchSource != "default_git_repo" || meta.DefaultBranch != "dev/tw_dev" {
		t.Fatalf("expected default_git_repo with default_branch=dev/tw_dev, got %+v", meta)
	}
	if len(meta.Branches) != 4 || meta.Branches[0] != "dev/tw_dev" || meta.Branches[1] != "main" || meta.Branches[2] != "release/v2.4" || meta.Branches[3] != "release/legacy" {
		t.Fatalf("expected default repo branches prioritized before group branch, got %v", meta.Branches)
	}
}
