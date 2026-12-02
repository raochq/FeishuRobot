package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/model"
)

type fakeCodeTools struct {
	branch       string
	searchCalled bool
	readCalled   bool
}

func (f *fakeCodeTools) Branch() string { return f.branch }
func (f *fakeCodeTools) SearchCode(_ context.Context, query, _ string, _ int) (string, error) {
	f.searchCalled = true
	return "internal/pay/gateway.go:4: return ErrGatewayTimeoutV23", nil
}
func (f *fakeCodeTools) ReadFile(_ context.Context, path string, _, _ int) (string, error) {
	f.readCalled = true
	return "File: " + path + "\n4: return ErrGatewayTimeoutV23", nil
}
func (f *fakeCodeTools) ListFiles(_ context.Context, _ string, _ int) (string, error) {
	return "internal/pay/gateway.go", nil
}
func (f *fakeCodeTools) RecentCommits(_ context.Context, _ string, _ int) (string, error) {
	return "abc1234 | 2026-12-01 | alice | add gateway v2.3", nil
}

func TestOpenAICompatibleAnalyzer_ToolCallingFlow(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := round.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch cur {
		case 1:
			// 第一轮：模型请求调用 search_code
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-llm",
				"choices": []any{
					map[string]any{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{
								map[string]any{
									"id":   "call_1",
									"type": "function",
									"function": map[string]any{
										"name":      "search_code",
										"arguments": `{"query":"ErrGatewayTimeoutV23"}`,
									},
								},
							},
						},
					},
				},
			})
		case 2:
			// 第二轮：模型请求调用 read_file
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-llm",
				"choices": []any{
					map[string]any{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{
								map[string]any{
									"id":   "call_2",
									"type": "function",
									"function": map[string]any{
										"name":      "read_file",
										"arguments": `{"path":"internal/pay/gateway.go","start_line":1,"end_line":20}`,
									},
								},
							},
						},
					},
				},
			})
		default:
			// 第三轮：输出带 ```json 包裹的最终诊断结果
			finalJSON := "```json\n{\"summary\":\"支付网关超时\",\"severity\":\"critical\",\"root_causes\":[\"V2.3 网关超时配置异常\"],\"code_references\":[{\"file\":\"internal/pay/gateway.go\",\"line\":\"4\",\"reason\":\"返回 ErrGatewayTimeoutV23\"}],\"check_steps\":[\"查看网关延迟\"],\"suggestions\":[\"放宽超时时间\"]}\n```"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-llm",
				"choices": []any{
					map[string]any{
						"finish_reason": "stop",
						"message": map[string]any{
							"role":    "assistant",
							"content": finalJSON,
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	analyzer := NewOpenAICompatibleAnalyzer(config.AIConfig{
		BaseURL:       srv.URL,
		APIKey:        "sk-test",
		Model:         "mock-llm",
		Timeout:       5 * time.Second,
		EnableTools:   true,
		MaxToolRounds: 5,
	}, nil)

	tools := &fakeCodeTools{branch: "release/v2.3"}
	res, err := analyzer.Analyze(context.Background(), &AnalyzeRequest{
		Message:        &model.IncomingMessage{PlainText: "[CRITICAL] ErrGatewayTimeoutV23"},
		Group:          model.GroupContext{ChatID: "oc_rel", Name: "灰度群", GitBranch: "release/v2.3"},
		CommitShortSHA: "abc1234",
		Tools:          tools,
	})
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}
	if !tools.searchCalled || !tools.readCalled {
		t.Fatalf("expected both search_code and read_file called, got search=%v read=%v", tools.searchCalled, tools.readCalled)
	}
	if res.ToolCallsCount != 2 || res.Severity != model.SeverityCritical || res.GitBranch != "release/v2.3" {
		t.Fatalf("unexpected diagnosis result: %+v", res)
	}
	if len(res.CodeReferences) != 1 || res.CodeReferences[0].File != "internal/pay/gateway.go" {
		t.Fatalf("unexpected code_references: %+v", res.CodeReferences)
	}
}

func TestOpenAICompatibleAnalyzer_FallbackWhenToolsUnsupportedAndMarkdown(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"tools parameter is not supported by this model"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "legacy-llm",
			"choices": []any{
				map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "### 诊断结果\n- 根因：数据库连接池耗尽",
					},
				},
			},
		})
	}))
	defer srv.Close()

	analyzer := NewOpenAICompatibleAnalyzer(config.AIConfig{
		BaseURL:       srv.URL,
		APIKey:        "sk-test",
		Model:         "legacy-llm",
		Timeout:       5 * time.Second,
		EnableTools:   true,
		MaxToolRounds: 3,
	}, nil)

	res, err := analyzer.Analyze(context.Background(), &AnalyzeRequest{
		Message: &model.IncomingMessage{PlainText: "[ERROR] db pool exhausted"},
		Group:   model.GroupContext{ChatID: "oc_1", GitBranch: "main"},
		Tools:   &fakeCodeTools{branch: "main"},
	})
	if err != nil {
		t.Fatalf("expected automatic fallback, got err: %v", err)
	}
	if !strings.Contains(res.RawMarkdown, "数据库连接池耗尽") {
		t.Fatalf("expected markdown fallback, got %+v", res)
	}
}
