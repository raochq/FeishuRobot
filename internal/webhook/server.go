package webhook

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"feishu-alert-bot/internal/ai"
	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/feishu"
	"feishu-alert-bot/internal/gitcode"
	"feishu-alert-bot/internal/model"
)

//go:embed static/index.html
var indexHTML []byte

const maxWebhookBodyBytes = 2 * 1024 * 1024

// CodeProvider 按群/分支上下文返回只读 Git 代码查询器。
type CodeProvider interface {
	ForGroup(ctx context.Context, group model.GroupContext) (*gitcode.BranchReader, error)
}

// BranchLister 定义从 Git 仓库列举真实分支列表的可选接口（由 *gitcode.Manager 实现）。
type BranchLister interface {
	ListBranches(ctx context.Context, group model.GroupContext) (branches []string, headBranch string, err error)
}

// Options 定义 Webhook 与内置诊断网页服务器所需的依赖。
type Options struct {
	Config       *config.Config
	CodeProvider CodeProvider
	Analyzer     ai.Analyzer
	Sender       feishu.CardSender
	Logger       *slog.Logger
}

// NotifyTarget 表示需要推送诊断结果的单个飞书群或用户目标。
type NotifyTarget struct {
	ID     string `json:"id"`
	IDType string `json:"id_type,omitempty"` // 可选：chat_id / open_id / user_id / union_id / email；留空自动推断
}

// DiagnoseRequest 为 Webhook 接口与内置网页提交的诊断请求载荷。
type DiagnoseRequest struct {
	Branch        string         `json:"branch"`
	Message       string         `json:"message"`
	RepoURL       string         `json:"repo_url,omitempty"`
	LocalPath     string         `json:"local_path,omitempty"`
	Environment   string         `json:"environment,omitempty"`
	Service       string         `json:"service,omitempty"`
	ExtraPrompt   string         `json:"extra_prompt,omitempty"`
	Source        string         `json:"source,omitempty"`
	NotifyTargets []NotifyTarget `json:"notify_targets,omitempty"`
	NotifyChats   []string       `json:"notify_chats,omitempty"`
	NotifyUsers   []string       `json:"notify_users,omitempty"`
	Async         bool           `json:"async,omitempty"`
}

// DiagnosisPayload 为返回给调用方和网页的结构化 AI 诊断结果。
type DiagnosisPayload struct {
	Summary        string                `json:"summary"`
	Severity       model.Severity        `json:"severity"`
	RootCauses     []string              `json:"root_causes"`
	CodeReferences []model.CodeReference `json:"code_references"`
	CheckSteps     []string              `json:"check_steps"`
	Suggestions    []string              `json:"suggestions"`
	RawMarkdown    string                `json:"raw_markdown,omitempty"`
	GitBranch      string                `json:"git_branch,omitempty"`
	CommitShortSHA string                `json:"commit_short_sha,omitempty"`
	Model          string                `json:"model,omitempty"`
	ToolCallsCount int                   `json:"tool_calls_count"`
	DurationMs     int64                 `json:"duration_ms"`
}

// NotificationReceipt 记录单条飞书主动推送的执行回执。
type NotificationReceipt struct {
	ID        string `json:"id"`
	IDType    string `json:"id_type"`
	Success   bool   `json:"success"`
	MessageID string `json:"message_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

// DiagnoseResponse 为 Webhook / 网页诊断接口的统一响应体。
type DiagnoseResponse struct {
	RequestID     string                `json:"request_id"`
	Status        string                `json:"status"` // "completed" / "accepted" / "error"
	Diagnosis     *DiagnosisPayload     `json:"diagnosis,omitempty"`
	GitWarning    string                `json:"git_warning,omitempty"`
	Notifications []NotificationReceipt `json:"notifications,omitempty"`
	Error         string                `json:"error,omitempty"`
}

type metaGroupItem struct {
	ChatID      string `json:"chat_id"`
	Name        string `json:"name"`
	GitBranch   string `json:"git_branch"`
	Environment string `json:"environment,omitempty"`
	Service     string `json:"service,omitempty"`
}

type metaResponse struct {
	AuthRequired  bool            `json:"auth_required"`
	Authenticated bool            `json:"authenticated"`
	AIModel       string          `json:"ai_model,omitempty"`
	DefaultBranch string          `json:"default_branch,omitempty"`
	Branches      []string        `json:"branches,omitempty"`
	BranchSource  string          `json:"branch_source,omitempty"` // "default_git_repo" / "config"
	Groups        []metaGroupItem `json:"groups,omitempty"`
}

// Server 提供 Webhook 诊断接口、内置诊断网页与 /healthz 探活端点。
type Server struct {
	opts       Options
	logger     *slog.Logger
	httpServer *http.Server
	mux        *http.ServeMux
	startedAt  time.Time
	bgWg       sync.WaitGroup
}

// NewServer 创建 Webhook 与内置网页服务器。
func NewServer(opts Options) *Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	addr := ":8088"
	if opts.Config != nil && strings.TrimSpace(opts.Config.Web.Addr) != "" {
		addr = opts.Config.Web.Addr
	}

	s := &Server{
		opts:      opts,
		logger:    logger,
		startedAt: time.Now(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/api/v1/meta", s.handleMeta)
	mux.HandleFunc("/api/v1/webhook/diagnose", s.handleDiagnose)
	mux.HandleFunc("/webhook/diagnose", s.handleDiagnose)
	s.mux = mux

	s.httpServer = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// Handler 返回内部 HTTP Handler，便于单元测试通过 httptest 调用。
func (s *Server) Handler() http.Handler {
	return s.mux
}

// Start 在后台启动 HTTP 服务。
func (s *Server) Start() {
	go func() {
		s.logger.Info("Webhook 与诊断网页服务已启动",
			"addr", s.httpServer.Addr,
			"web_ui", "/",
			"webhook", "/api/v1/webhook/diagnose",
			"healthz", "/healthz",
		)
		if err := s.httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("Webhook HTTP 服务异常退出", "err", err)
		}
	}()
}

// Shutdown 优雅关闭 HTTP 服务并等待异步 Webhook 任务完成。
func (s *Server) Shutdown(ctx context.Context) error {
	httpErr := s.httpServer.Shutdown(ctx)
	done := make(chan struct{})
	go func() {
		s.bgWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return httpErr
	case <-ctx.Done():
		if httpErr != nil {
			return httpErr
		}
		return ctx.Err()
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(indexHTML)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
	})
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET 请求"})
		return
	}

	authRequired := s.configuredAuthToken() != ""
	authed := s.isAuthorized(r)
	if authRequired && !authed {
		writeJSON(w, http.StatusOK, metaResponse{
			AuthRequired:  true,
			Authenticated: false,
		})
		return
	}

	resp := metaResponse{
		AuthRequired:  authRequired,
		Authenticated: true,
	}
	if s.opts.Config != nil {
		resp.AIModel = s.opts.Config.AI.Model
		resp.DefaultBranch = strings.TrimSpace(s.opts.Config.Git.DefaultBranch)

		groups := s.opts.Config.ListConfiguredGroups()
		resp.Groups = make([]metaGroupItem, 0, len(groups))
		for _, g := range groups {
			resp.Groups = append(resp.Groups, metaGroupItem{
				ChatID:      g.ChatID,
				Name:        g.Name,
				GitBranch:   g.GitBranch,
				Environment: g.Environment,
				Service:     g.Service,
			})
		}

		// 优先尝试从默认 Git 仓库读取真实分支列表（按最近提交时间倒序）
		var repoBranches []string
		var repoHead string
		defaultRepoCtx := model.GroupContext{
			GitLocalPath: strings.TrimSpace(s.opts.Config.Git.DefaultLocalPath),
			GitRepoURL:   strings.TrimSpace(s.opts.Config.Git.DefaultRepoURL),
		}
		if (defaultRepoCtx.GitLocalPath != "" || defaultRepoCtx.GitRepoURL != "") && s.opts.CodeProvider != nil {
			if lister, ok := s.opts.CodeProvider.(BranchLister); ok && lister != nil {
				listCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				bs, head, err := lister.ListBranches(listCtx, defaultRepoCtx)
				cancel()
				if err != nil {
					s.logger.Warn("读取默认 Git 仓库分支列表失败，已降级使用配置文件中的分支", "err", err)
				} else if len(bs) > 0 {
					repoBranches = bs
					repoHead = strings.TrimSpace(head)
					resp.BranchSource = "default_git_repo"
				}
			}
		}

		if resp.DefaultBranch == "" {
			if repoHead != "" {
				resp.DefaultBranch = repoHead
			} else if len(repoBranches) > 0 {
				resp.DefaultBranch = repoBranches[0]
			}
		}

		// 合并去重：优先默认 Git 仓库分支，再补充配置中的 default_branch 与各群分支
		seen := make(map[string]struct{})
		addBranch := func(b string) {
			b = strings.TrimSpace(b)
			if b == "" {
				return
			}
			if _, ok := seen[b]; ok {
				return
			}
			seen[b] = struct{}{}
			resp.Branches = append(resp.Branches, b)
		}
		for _, b := range repoBranches {
			addBranch(b)
		}
		addBranch(resp.DefaultBranch)
		for _, g := range resp.Groups {
			addBranch(g.GitBranch)
		}
		if resp.BranchSource == "" && len(resp.Branches) > 0 {
			resp.BranchSource = "config"
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, DiagnoseResponse{
			Status: "error",
			Error:  "仅支持 POST 请求",
		})
		return
	}

	if !s.isAuthorized(r) {
		writeJSON(w, http.StatusUnauthorized, DiagnoseResponse{
			Status: "error",
			Error:  "未通过鉴权：请在 Authorization: Bearer <token> 或 X-Webhook-Token 请求头中提供正确令牌",
		})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, DiagnoseResponse{Status: "error", Error: "读取请求体失败: " + err.Error()})
		return
	}
	if len(body) > maxWebhookBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, DiagnoseResponse{Status: "error", Error: "请求体过大（上限 2MB）"})
		return
	}

	var req DiagnoseRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, DiagnoseResponse{Status: "error", Error: "JSON 格式错误: " + err.Error()})
		return
	}

	req.Message = strings.TrimSpace(req.Message)
	req.Branch = strings.TrimSpace(req.Branch)
	if req.Message == "" {
		writeJSON(w, http.StatusBadRequest, DiagnoseResponse{Status: "error", Error: "message 不能为空"})
		return
	}
	if req.Branch != "" && (strings.ContainsAny(req.Branch, " \t\r\n") || strings.HasPrefix(req.Branch, "-") || strings.Contains(req.Branch, "..")) {
		writeJSON(w, http.StatusBadRequest, DiagnoseResponse{Status: "error", Error: fmt.Sprintf("branch 格式不合法: %q", req.Branch)})
		return
	}

	reqID := newRequestID()
	targets := collectNotifyTargets(&req)

	// 异步模式：立即返回 202，后台执行诊断并推送飞书通知
	if req.Async {
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			timeout := s.diagnoseTimeout()
			bgCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			resp := s.executeDiagnosis(bgCtx, reqID, &req, targets)
			if resp.Error != "" {
				s.logger.Error("异步 Webhook 诊断失败", "request_id", reqID, "branch", req.Branch, "err", resp.Error)
			}
		}()
		writeJSON(w, http.StatusAccepted, DiagnoseResponse{
			RequestID: reqID,
			Status:    "accepted",
		})
		return
	}

	// 同步模式：诊断并推送后，将完整 AI 诊断结果与推送回执返回给请求方/网页
	taskCtx, cancel := context.WithTimeout(r.Context(), s.diagnoseTimeout())
	defer cancel()

	resp := s.executeDiagnosis(taskCtx, reqID, &req, targets)
	if resp.Status == "error" {
		writeJSON(w, http.StatusBadGateway, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) executeDiagnosis(ctx context.Context, reqID string, req *DiagnoseRequest, targets []NotifyTarget) DiagnoseResponse {
	group := s.buildGroupContext(req, targets)
	sourceLabel := strings.TrimSpace(req.Source)
	if sourceLabel == "" {
		sourceLabel = "Webhook"
	}

	s.logger.Info("收到 Webhook/网页诊断请求",
		"request_id", reqID,
		"source", sourceLabel,
		"branch", group.GitBranch,
		"notify_count", len(targets),
	)

	var (
		codeTools        ai.CodeToolset
		commitShortSHA   string
		preloadedContext string
		gitWarning       string
	)
	if group.HasGitSource() && s.opts.CodeProvider != nil {
		reader, err := s.opts.CodeProvider.ForGroup(ctx, group)
		if err != nil {
			gitWarning = fmt.Sprintf("未能加载 Git 分支 %q（%s），已降级为纯文本告警分析", group.GitBranch, err.Error())
			s.logger.Warn("Webhook 诊断加载 Git 分支失败，已降级分析",
				"request_id", reqID,
				"branch", group.GitBranch,
				"err", err,
			)
			preloadedContext = "注意：" + gitWarning
		} else {
			codeTools = reader
			if commit, err := reader.LatestCommit(ctx); err == nil && commit != nil {
				commitShortSHA = commit.ShortSHA
			}
			preloadedContext = gitcode.BuildPreloadedContext(ctx, reader, req.Message)
		}
	}

	if s.opts.Analyzer == nil {
		return DiagnoseResponse{
			RequestID: reqID,
			Status:    "error",
			Error:     "AI 诊断引擎未初始化",
		}
	}

	incoming := &model.IncomingMessage{
		EventID:    reqID,
		MessageID:  reqID,
		ChatID:     group.ChatID,
		ChatType:   "webhook",
		SenderType: sourceLabel,
		MsgType:    "text",
		PlainText:  req.Message,
		ReceivedAt: time.Now(),
	}

	result, err := s.opts.Analyzer.Analyze(ctx, &ai.AnalyzeRequest{
		Message:          incoming,
		Group:            group,
		CommitShortSHA:   commitShortSHA,
		PreloadedContext: preloadedContext,
		Tools:            codeTools,
	})
	if err != nil {
		s.logger.Error("Webhook AI 诊断失败", "request_id", reqID, "branch", group.GitBranch, "err", err)
		return DiagnoseResponse{
			RequestID:  reqID,
			Status:     "error",
			GitWarning: gitWarning,
			Error:      "AI 诊断失败: " + err.Error(),
		}
	}

	// 若指定了需要通知的飞书群或用户，推送诊断卡片
	var receipts []NotificationReceipt
	if len(targets) > 0 {
		receipts = s.pushNotifications(ctx, reqID, result, sourceLabel, req.Message, targets)
	}

	s.logger.Info("Webhook AI 诊断完成",
		"request_id", reqID,
		"branch", result.GitBranch,
		"severity", result.Severity,
		"tool_calls", result.ToolCallsCount,
		"duration", result.Duration,
		"notified", len(receipts),
	)

	return DiagnoseResponse{
		RequestID:  reqID,
		Status:     "completed",
		GitWarning: gitWarning,
		Diagnosis: &DiagnosisPayload{
			Summary:        result.Summary,
			Severity:       result.Severity,
			RootCauses:     nonNilSlice(result.RootCauses),
			CodeReferences: nonNilCodeRefs(result.CodeReferences),
			CheckSteps:     nonNilSlice(result.CheckSteps),
			Suggestions:    nonNilSlice(result.Suggestions),
			RawMarkdown:    result.RawMarkdown,
			GitBranch:      result.GitBranch,
			CommitShortSHA: result.CommitShortSHA,
			Model:          result.Model,
			ToolCallsCount: result.ToolCallsCount,
			DurationMs:     result.Duration.Milliseconds(),
		},
		Notifications: receipts,
	}
}

func (s *Server) pushNotifications(ctx context.Context, reqID string, result *model.DiagnosisResult, sourceLabel, alertMessage string, targets []NotifyTarget) []NotificationReceipt {
	receipts := make([]NotificationReceipt, 0, len(targets))
	if s.opts.Sender == nil {
		for _, t := range targets {
			receipts = append(receipts, NotificationReceipt{
				ID:      t.ID,
				IDType:  feishu.InferReceiveIDType(t.ID, t.IDType),
				Success: false,
				Error:   "飞书推送客户端未初始化",
			})
		}
		return receipts
	}

	cardJSON, err := feishu.BuildWebhookDiagnosisCard(result, sourceLabel, alertMessage)
	if err != nil {
		for _, t := range targets {
			receipts = append(receipts, NotificationReceipt{
				ID:      t.ID,
				IDType:  feishu.InferReceiveIDType(t.ID, t.IDType),
				Success: false,
				Error:   "构建飞书卡片失败: " + err.Error(),
			})
		}
		return receipts
	}

	for _, t := range targets {
		idType := feishu.InferReceiveIDType(t.ID, t.IDType)
		msgID, sendErr := s.opts.Sender.SendCard(ctx, idType, t.ID, cardJSON)
		if sendErr != nil {
			s.logger.Warn("Webhook 诊断结果推送飞书失败",
				"request_id", reqID,
				"receive_id_type", idType,
				"receive_id", t.ID,
				"err", sendErr,
			)
			receipts = append(receipts, NotificationReceipt{
				ID:      t.ID,
				IDType:  idType,
				Success: false,
				Error:   sendErr.Error(),
			})
			continue
		}
		receipts = append(receipts, NotificationReceipt{
			ID:        t.ID,
			IDType:    idType,
			Success:   true,
			MessageID: msgID,
		})
	}
	return receipts
}

func (s *Server) buildGroupContext(req *DiagnoseRequest, targets []NotifyTarget) model.GroupContext {
	var base model.GroupContext
	// 若通知目标中包含已配置在 config.yaml 的群，继承该群的默认仓库/环境/服务上下文
	if s.opts.Config != nil {
		for _, t := range targets {
			if feishu.InferReceiveIDType(t.ID, t.IDType) == "chat_id" {
				if g, ok := s.opts.Config.ResolveGroup(t.ID, "group"); ok && g.Configured {
					base = g
					break
				}
			}
		}
		if base.ChatID == "" {
			base = model.GroupContext{
				Name:         "Webhook 诊断",
				Environment:  s.opts.Config.DefaultGroup.Environment,
				Service:      s.opts.Config.DefaultGroup.Service,
				GitRepoURL:   s.opts.Config.Git.DefaultRepoURL,
				GitLocalPath: s.opts.Config.Git.DefaultLocalPath,
				GitBranch:    s.opts.Config.Git.DefaultBranch,
				ExtraPrompt:  s.opts.Config.DefaultGroup.ExtraPrompt,
			}
		}
	} else {
		base.Name = "Webhook 诊断"
	}

	if req.Branch != "" {
		base.GitBranch = req.Branch
	}
	if strings.TrimSpace(req.Environment) != "" {
		base.Environment = strings.TrimSpace(req.Environment)
	}
	if strings.TrimSpace(req.Service) != "" {
		base.Service = strings.TrimSpace(req.Service)
	}
	if strings.TrimSpace(req.ExtraPrompt) != "" {
		if base.ExtraPrompt == "" {
			base.ExtraPrompt = strings.TrimSpace(req.ExtraPrompt)
		} else {
			base.ExtraPrompt = base.ExtraPrompt + "\n" + strings.TrimSpace(req.ExtraPrompt)
		}
	}
	if strings.TrimSpace(req.LocalPath) != "" {
		base.GitLocalPath = strings.TrimSpace(req.LocalPath)
		if strings.TrimSpace(req.RepoURL) == "" {
			base.GitRepoURL = ""
		}
	}
	if strings.TrimSpace(req.RepoURL) != "" {
		base.GitRepoURL = strings.TrimSpace(req.RepoURL)
		if strings.TrimSpace(req.LocalPath) == "" {
			base.GitLocalPath = ""
		}
	}
	return base
}

func collectNotifyTargets(req *DiagnoseRequest) []NotifyTarget {
	seen := make(map[string]struct{})
	var targets []NotifyTarget
	add := func(id, idType string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		resolvedType := feishu.InferReceiveIDType(id, idType)
		key := resolvedType + ":" + id
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		targets = append(targets, NotifyTarget{ID: id, IDType: resolvedType})
	}

	for _, t := range req.NotifyTargets {
		add(t.ID, t.IDType)
	}
	for _, chatID := range req.NotifyChats {
		add(chatID, "chat_id")
	}
	for _, userID := range req.NotifyUsers {
		add(userID, "")
	}
	return targets
}

func (s *Server) configuredAuthToken() string {
	if s.opts.Config == nil {
		return ""
	}
	return strings.TrimSpace(s.opts.Config.Web.AuthToken)
}

func (s *Server) isAuthorized(r *http.Request) bool {
	expected := s.configuredAuthToken()
	if expected == "" {
		return true
	}
	token := strings.TrimSpace(r.Header.Get("X-Webhook-Token"))
	if token == "" {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			token = strings.TrimSpace(authHeader[7:])
		}
	}
	return len(token) == len(expected) && subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

func (s *Server) diagnoseTimeout() time.Duration {
	if s.opts.Config != nil && s.opts.Config.Web.Timeout > 0 {
		return s.opts.Config.Web.Timeout
	}
	return 120 * time.Second
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("wh_%d", time.Now().UnixNano())
	}
	return "wh_" + hex.EncodeToString(b[:])
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilCodeRefs(s []model.CodeReference) []model.CodeReference {
	if s == nil {
		return []model.CodeReference{}
	}
	return s
}
