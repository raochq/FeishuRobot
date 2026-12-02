package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/model"
)

// OpenAICompatibleAnalyzer 实现 OpenAI 兼容协议的告警诊断引擎（支持 DeepSeek/通义/豆包/OpenAI/Ollama 等）。
type OpenAICompatibleAnalyzer struct {
	cfg        config.AIConfig
	httpClient *http.Client
	logger     *slog.Logger
}

// NewOpenAICompatibleAnalyzer 创建 OpenAI 兼容诊断引擎实例。
func NewOpenAICompatibleAnalyzer(cfg config.AIConfig, logger *slog.Logger) *OpenAICompatibleAnalyzer {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.MaxInputChars <= 0 {
		cfg.MaxInputChars = 12000
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 2048
	}
	return &OpenAICompatibleAnalyzer{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: cfg.Timeout,
		},
		logger: logger,
	}
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolDef struct {
	Type     string          `json:"type"`
	Function toolFunctionDef `json:"function"`
}

type toolFunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type chatCompletionReq struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Tools       []toolDef     `json:"tools,omitempty"`
	ToolChoice  string        `json:"tool_choice,omitempty"`
}

type chatCompletionResp struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string     `json:"role"`
			Content   string     `json:"content"`
			ToolCalls []toolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

type httpStatusError struct {
	statusCode int
	body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("LLM API 返回 HTTP %d: %s", e.statusCode, truncateString(e.body, 400))
}

// Analyze 执行告警分析（支持多轮 Git 代码工具调用及自动降级）。
func (a *OpenAICompatibleAnalyzer) Analyze(ctx context.Context, req *AnalyzeRequest) (*model.DiagnosisResult, error) {
	if req == nil || req.Message == nil {
		return nil, errors.New("analyze request is empty")
	}
	start := time.Now()

	sysPrompt := strings.TrimSpace(a.cfg.SystemPrompt)
	if sysPrompt == "" {
		sysPrompt = DefaultSystemPrompt
	}

	messages := []chatMessage{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: a.buildUserPrompt(req)},
	}

	useTools := a.cfg.EnableTools && req.Tools != nil && a.cfg.MaxToolRounds > 0
	var tools []toolDef
	if useTools {
		tools = buildCodeToolDefs(req.Group.GitBranch)
	}

	toolCallsTotal := 0
	actualModel := a.cfg.Model
	var finalContent string

	maxRounds := 1
	if useTools {
		maxRounds = a.cfg.MaxToolRounds + 1
	}

	for round := 0; round < maxRounds; round++ {
		// 最后一轮收敛，不再提供 tools 强制模型输出最终诊断 JSON
		roundTools := tools
		if useTools && round == maxRounds-1 {
			roundTools = nil
			messages = append(messages, chatMessage{
				Role:    "user",
				Content: "你已达到最大代码检索次数，请基于目前收集到的所有告警与代码线索，立即输出最终的 JSON 格式诊断报告。",
			})
		}

		resp, err := a.callCompletionWithRetry(ctx, messages, roundTools)
		if err != nil {
			// 若首次带 tools 调用被上游以 400 拒绝（模型不支持 Tool Calling），自动降级为无工具单轮调用
			if round == 0 && len(roundTools) > 0 && isToolsUnsupportedErr(err) {
				a.logger.Warn("上游模型不支持 Tool Calling，已自动降级为预提取上下文单轮分析", "model", a.cfg.Model, "err", err)
				useTools = false
				tools = nil
				resp, err = a.callCompletionWithRetry(ctx, messages, nil)
				if err != nil {
					return nil, err
				}
			} else {
				return nil, err
			}
		}

		if resp.Model != "" {
			actualModel = resp.Model
		}
		if len(resp.Choices) == 0 {
			return nil, errors.New("LLM 返回空 choices")
		}

		choiceMsg := resp.Choices[0].Message
		if len(choiceMsg.ToolCalls) == 0 || !useTools || req.Tools == nil {
			finalContent = strings.TrimSpace(choiceMsg.Content)
			break
		}

		// 将 assistant 的 tool_calls 消息回填到对话历史
		messages = append(messages, chatMessage{
			Role:      "assistant",
			Content:   choiceMsg.Content,
			ToolCalls: choiceMsg.ToolCalls,
		})

		// 依次执行当前群绑定分支的只读代码查询工具
		for _, tc := range choiceMsg.ToolCalls {
			toolCallsTotal++
			a.logger.Debug("AI 调用代码工具",
				"chat_id", req.Group.ChatID,
				"branch", req.Group.GitBranch,
				"tool", tc.Function.Name,
				"args", truncateString(tc.Function.Arguments, 200),
			)
			toolOutput := executeCodeTool(ctx, req.Tools, tc.Function.Name, tc.Function.Arguments)
			messages = append(messages, chatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    toolOutput,
			})
		}
	}

	if finalContent == "" {
		return nil, errors.New("LLM 未返回有效诊断内容")
	}

	result := parseDiagnosisContent(finalContent)
	result.GroupName = req.Group.Name
	result.Environment = req.Group.Environment
	result.Service = req.Group.Service
	result.GitBranch = req.Group.GitBranch
	result.CommitShortSHA = req.CommitShortSHA
	result.Model = actualModel
	result.ToolCallsCount = toolCallsTotal
	result.Duration = time.Since(start)
	return result, nil
}

func (a *OpenAICompatibleAnalyzer) buildUserPrompt(req *AnalyzeRequest) string {
	var b strings.Builder
	b.WriteString("## 告警上下文元信息\n")
	if req.Group.Name != "" {
		b.WriteString(fmt.Sprintf("- 告警群：%s\n", req.Group.Name))
	}
	if req.Group.Environment != "" {
		b.WriteString(fmt.Sprintf("- 所属环境：%s\n", req.Group.Environment))
	}
	if req.Group.Service != "" {
		b.WriteString(fmt.Sprintf("- 关联服务：%s\n", req.Group.Service))
	}
	if req.Group.GitBranch != "" {
		b.WriteString(fmt.Sprintf("- 代码定位 Git 分支：%s", req.Group.GitBranch))
		if req.CommitShortSHA != "" {
			b.WriteString(fmt.Sprintf(" (commit: %s)", req.CommitShortSHA))
		}
		b.WriteByte('\n')
	}
	if req.Group.ExtraPrompt != "" {
		b.WriteString(fmt.Sprintf("- 群专属背景说明：%s\n", req.Group.ExtraPrompt))
	}

	alertText := truncateString(req.Message.PlainText, a.cfg.MaxInputChars)
	b.WriteString("\n## 原始告警消息\n```\n")
	b.WriteString(alertText)
	b.WriteString("\n```\n")

	if strings.TrimSpace(req.PreloadedContext) != "" {
		b.WriteString("\n## 分支代码预加载上下文\n")
		b.WriteString(req.PreloadedContext)
		b.WriteByte('\n')
	}

	return b.String()
}

func (a *OpenAICompatibleAnalyzer) callCompletionWithRetry(ctx context.Context, messages []chatMessage, tools []toolDef) (*chatCompletionResp, error) {
	maxAttempts := max(a.cfg.MaxRetries+1, 1)

	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			backoff := time.Duration(1<<(attempt-1)) * time.Second
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}

		resp, err := a.callCompletionOnce(ctx, messages, tools)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !isRetryableErr(err) {
			return nil, err
		}
		a.logger.Warn("调用大模型接口失败，准备重试", "attempt", attempt+1, "max_attempts", maxAttempts, "err", err)
	}
	return nil, lastErr
}

func (a *OpenAICompatibleAnalyzer) callCompletionOnce(ctx context.Context, messages []chatMessage, tools []toolDef) (*chatCompletionResp, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(a.cfg.BaseURL), "/") + "/chat/completions"

	payload := chatCompletionReq{
		Model:       a.cfg.Model,
		Messages:    messages,
		Temperature: a.cfg.Temperature,
		MaxTokens:   a.cfg.MaxTokens,
	}
	if len(tools) > 0 {
		payload.Tools = tools
		payload.ToolChoice = "auto"
	}

	rawReq, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal llm request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return nil, fmt.Errorf("build llm http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)

	httpResp, err := a.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request llm endpoint: %w", err)
	}
	defer httpResp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, 4*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read llm response: %w", err)
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, &httpStatusError{
			statusCode: httpResp.StatusCode,
			body:       strings.TrimSpace(string(bodyBytes)),
		}
	}

	var parsed chatCompletionResp
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		return nil, fmt.Errorf("unmarshal llm response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, fmt.Errorf("LLM 错误: %s", parsed.Error.Message)
	}
	return &parsed, nil
}

func buildCodeToolDefs(branch string) []toolDef {
	branchNote := fmt.Sprintf("（严格限定在当前群绑定的 Git 分支 %q 上只读查询）", branch)
	return []toolDef{
		{
			Type: "function",
			Function: toolFunctionDef{
				Name:        "search_code",
				Description: "按固定关键字全文检索代码行" + branchNote + "。适合根据报错信息、错误码、函数名或配置项定位文件。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query":       map[string]any{"type": "string", "description": "要搜索的精确关键字或报错字符串"},
						"path_glob":   map[string]any{"type": "string", "description": "可选，限定搜索子目录或路径前缀（如 internal/order）"},
						"max_results": map[string]any{"type": "integer", "description": "可选，最大返回条数（默认 20，最大 50）"},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			Type: "function",
			Function: toolFunctionDef{
				Name:        "read_file",
				Description: "读取指定源文件的行号范围内容" + branchNote + "。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":       map[string]any{"type": "string", "description": "相对仓库根目录的文件路径"},
						"start_line": map[string]any{"type": "integer", "description": "起始行号（从 1 开始）"},
						"end_line":   map[string]any{"type": "integer", "description": "结束行号（单次最多返回 180 行）"},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			Type: "function",
			Function: toolFunctionDef{
				Name:        "list_files",
				Description: "列出目录中的文件路径" + branchNote + "，用于了解项目模块结构或确认真实文件路径。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"dir_path":  map[string]any{"type": "string", "description": "可选，子目录路径，留空表示仓库根目录"},
						"max_files": map[string]any{"type": "integer", "description": "可选，最大返回文件数（默认 150）"},
					},
				},
			},
		},
		{
			Type: "function",
			Function: toolFunctionDef{
				Name:        "recent_commits",
				Description: "查看当前分支或特定文件最近的提交记录" + branchNote + "，用于排查是否为近期变更引入的故障。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":  map[string]any{"type": "string", "description": "可选，限定某个文件或目录的提交历史"},
						"limit": map[string]any{"type": "integer", "description": "可选，查看提交条数（默认 5，最大 20）"},
					},
				},
			},
		},
	}
}

func executeCodeTool(ctx context.Context, tools CodeToolset, name, rawArgs string) string {
	var out string
	var err error

	switch name {
	case "search_code":
		var args struct {
			Query      string `json:"query"`
			PathGlob   string `json:"path_glob"`
			MaxResults int    `json:"max_results"`
		}
		if err = json.Unmarshal([]byte(rawArgs), &args); err == nil {
			out, err = tools.SearchCode(ctx, args.Query, args.PathGlob, args.MaxResults)
		}
	case "read_file":
		var args struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		}
		if err = json.Unmarshal([]byte(rawArgs), &args); err == nil {
			out, err = tools.ReadFile(ctx, args.Path, args.StartLine, args.EndLine)
		}
	case "list_files":
		var args struct {
			DirPath  string `json:"dir_path"`
			MaxFiles int    `json:"max_files"`
		}
		if strings.TrimSpace(rawArgs) != "" {
			err = json.Unmarshal([]byte(rawArgs), &args)
		}
		if err == nil {
			out, err = tools.ListFiles(ctx, args.DirPath, args.MaxFiles)
		}
	case "recent_commits":
		var args struct {
			Path  string `json:"path"`
			Limit int    `json:"limit"`
		}
		if strings.TrimSpace(rawArgs) != "" {
			err = json.Unmarshal([]byte(rawArgs), &args)
		}
		if err == nil {
			out, err = tools.RecentCommits(ctx, args.Path, args.Limit)
		}
	default:
		return fmt.Sprintf("未知工具 %q，仅支持 search_code / read_file / list_files / recent_commits。", name)
	}

	if err != nil {
		return "工具执行失败: " + err.Error()
	}
	return out
}

func parseDiagnosisContent(raw string) *model.DiagnosisResult {
	cleaned := strings.TrimSpace(raw)
	jsonStr := extractJSONObject(cleaned)
	if jsonStr != "" {
		var parsed model.DiagnosisResult
		if err := json.Unmarshal([]byte(jsonStr), &parsed); err == nil {
			if parsed.Summary != "" || len(parsed.RootCauses) > 0 || len(parsed.Suggestions) > 0 {
				parsed.Severity = model.NormalizeSeverity(string(parsed.Severity))
				return &parsed
			}
		}
	}
	// 非 JSON 或字段为空时，无缝降级为 Markdown 原样呈现
	return &model.DiagnosisResult{
		Severity:    model.SeverityUnknown,
		RawMarkdown: cleaned,
	}
}

func extractJSONObject(s string) string {
	// 剥离 ```json ... ``` 或 ``` ... ``` 包裹
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}

	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return ""
}

func isRetryableErr(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if statusErr, ok := errors.AsType[*httpStatusError](err); ok {
		return statusErr.statusCode == http.StatusTooManyRequests || statusErr.statusCode >= 500
	}
	return true
}

func isToolsUnsupportedErr(err error) bool {
	var statusErr *httpStatusError
	if !errors.As(err, &statusErr) || statusErr.statusCode != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(statusErr.body)
	return strings.Contains(lower, "tool") || strings.Contains(lower, "function") || strings.Contains(lower, "unsupported")
}

func truncateString(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "\n...(已截断)"
}
