package config

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"feishu-alert-bot/internal/model"
)

const (
	TriggerModeAuto        = "auto"
	TriggerModeMentionOnly = "mention_only"
)

// Config 为服务顶层配置。
type Config struct {
	Feishu       FeishuConfig           `yaml:"feishu"`
	AI           AIConfig               `yaml:"ai"`
	Git          GitConfig              `yaml:"git"`
	DefaultGroup DefaultGroupConfig     `yaml:"default_group"`
	Groups       map[string]GroupConfig `yaml:"groups"`
	Filter       FilterConfig           `yaml:"filter"`
	Dedup        DedupConfig            `yaml:"dedup"`
	Pipeline     PipelineConfig         `yaml:"pipeline"`
	Web          WebConfig              `yaml:"web"`
	Health       HealthConfig           `yaml:"health"`
	Log          LogConfig              `yaml:"log"`

	mu             sync.RWMutex
	configPath     string
	groupOverrides map[string]map[string]string
}

type FeishuConfig struct {
	AppID         string `yaml:"app_id"`
	AppSecret     string `yaml:"app_secret"`
	BotOpenID     string `yaml:"bot_open_id"`
	ReplyInThread bool   `yaml:"reply_in_thread"`
	SendAnalyzing bool   `yaml:"send_analyzing_card"`
}

type AIConfig struct {
	BaseURL       string        `yaml:"base_url"`
	APIKey        string        `yaml:"api_key"`
	Model         string        `yaml:"model"`
	Timeout       time.Duration `yaml:"timeout"`
	MaxRetries    int           `yaml:"max_retries"`
	Temperature   float64       `yaml:"temperature"`
	MaxTokens     int           `yaml:"max_tokens"`
	MaxInputChars int           `yaml:"max_input_chars"`
	EnableTools   bool          `yaml:"enable_tools"`
	MaxToolRounds int           `yaml:"max_tool_rounds"`
	SystemPrompt  string        `yaml:"system_prompt"`
}

type GitConfig struct {
	WorkDir          string        `yaml:"work_dir"`
	DefaultRepoURL   string        `yaml:"default_repo_url"`
	DefaultLocalPath string        `yaml:"default_local_path"`
	DefaultBranch    string        `yaml:"default_branch"`
	AuthToken        string        `yaml:"auth_token"`
	AuthUsername     string        `yaml:"auth_username"`
	FetchInterval    time.Duration `yaml:"fetch_interval"`
	CommandTimeout   time.Duration `yaml:"command_timeout"`
	AutoFetch        bool          `yaml:"auto_fetch"`
}

type DefaultGroupConfig struct {
	AllowUnconfigured bool   `yaml:"allow_unconfigured"`
	TriggerMode       string `yaml:"trigger_mode"`
	Name              string `yaml:"name"`
	Environment       string `yaml:"environment"`
	Service           string `yaml:"service"`
	ExtraPrompt       string `yaml:"extra_prompt"`
}

// GroupConfig 定义单个飞书告警群的专属参数（核心差异为 Git 分支/仓库）。
type GroupConfig struct {
	Name         string `yaml:"name"`
	Environment  string `yaml:"environment"`
	Service      string `yaml:"service"`
	GitRepoURL   string `yaml:"git_repo_url"`
	GitLocalPath string `yaml:"git_local_path"`
	GitBranch    string `yaml:"git_branch"`
	TriggerMode  string `yaml:"trigger_mode"`
	ExtraPrompt  string `yaml:"extra_prompt"`
}

type FilterConfig struct {
	AllowP2P          bool     `yaml:"allow_p2p"`
	MinAutoTextLength int      `yaml:"min_auto_text_length"`
	AlertKeywords     []string `yaml:"alert_keywords"`
	AlertRegexes      []string `yaml:"alert_regexes"`
}

type DedupConfig struct {
	MessageTTL      time.Duration `yaml:"message_ttl"`
	AlertWindow     time.Duration `yaml:"alert_window"`
	BypassOnMention bool          `yaml:"bypass_on_mention"`
	CleanupInterval time.Duration `yaml:"cleanup_interval"`
}

type PipelineConfig struct {
	WorkerCount int           `yaml:"worker_count"`
	QueueSize   int           `yaml:"queue_size"`
	TaskTimeout time.Duration `yaml:"task_timeout"`
}

type WebConfig struct {
	Enabled   bool          `yaml:"enabled"`
	Addr      string        `yaml:"addr"`
	AuthToken string        `yaml:"auth_token"`
	Timeout   time.Duration `yaml:"timeout"`
}

type HealthConfig struct {
	Enabled bool   `yaml:"enabled"`
	Addr    string `yaml:"addr"`
}

type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"` // "text" 或 "json"
}

// DefaultConfig 返回带合理默认值的配置对象。
func DefaultConfig() *Config {
	return &Config{
		Feishu: FeishuConfig{
			SendAnalyzing: true,
		},
		AI: AIConfig{
			Timeout:       60 * time.Second,
			MaxRetries:    2,
			Temperature:   0.2,
			MaxTokens:     2048,
			MaxInputChars: 12000,
			EnableTools:   true,
			MaxToolRounds: 5,
		},
		Git: GitConfig{
			WorkDir:        "./data/repos",
			AuthUsername:   "oauth2",
			FetchInterval:  60 * time.Second,
			CommandTimeout: 15 * time.Second,
			AutoFetch:      true,
		},
		DefaultGroup: DefaultGroupConfig{
			AllowUnconfigured: false,
			TriggerMode:       TriggerModeAuto,
			Name:              "默认告警群",
		},
		Groups: map[string]GroupConfig{},
		Filter: FilterConfig{
			AllowP2P:          true,
			MinAutoTextLength: 10,
			AlertKeywords: []string{
				"告警", "报警", "异常", "故障", "超时", "宕机", "失败", "报错",
				"Alert", "ALERT", "FIRING", "CRITICAL", "ERROR", "FATAL", "PANIC", "Exception", "P0", "P1",
			},
		},
		Dedup: DedupConfig{
			MessageTTL:      10 * time.Minute,
			AlertWindow:     5 * time.Minute,
			BypassOnMention: true,
			CleanupInterval: 1 * time.Minute,
		},
		Pipeline: PipelineConfig{
			WorkerCount: 4,
			QueueSize:   100,
			TaskTimeout: 120 * time.Second,
		},
		Web: WebConfig{
			Enabled: true,
			Addr:    ":8088",
			Timeout: 120 * time.Second,
		},
		Health: HealthConfig{
			Enabled: true,
			Addr:    ":8088",
		},
		Log: LogConfig{
			Level:  "info",
			Format: "text",
		},
	}
}

// Load 从 YAML 文件加载配置，并应用环境变量覆盖与合法性校验。
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config file %q: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config yaml: %w", err)
		}
		cfg.configPath = path
	}

	applyEnvOverrides(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnvOverrides(cfg *Config) {
	if v := strings.TrimSpace(os.Getenv("FEISHU_APP_ID")); v != "" {
		cfg.Feishu.AppID = v
	}
	if v := strings.TrimSpace(os.Getenv("FEISHU_APP_SECRET")); v != "" {
		cfg.Feishu.AppSecret = v
	}
	if v := strings.TrimSpace(os.Getenv("FEISHU_BOT_OPEN_ID")); v != "" {
		cfg.Feishu.BotOpenID = v
	}
	if v := strings.TrimSpace(os.Getenv("AI_BASE_URL")); v != "" {
		cfg.AI.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("AI_API_KEY")); v != "" {
		cfg.AI.APIKey = v
	}
	if v := strings.TrimSpace(os.Getenv("AI_MODEL")); v != "" {
		cfg.AI.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("GIT_AUTH_TOKEN")); v != "" {
		cfg.Git.AuthToken = v
	}
	if v := strings.TrimSpace(os.Getenv("GIT_AUTH_USERNAME")); v != "" {
		cfg.Git.AuthUsername = v
	}
	if v := strings.TrimSpace(os.Getenv("GIT_DEFAULT_REPO_URL")); v != "" {
		cfg.Git.DefaultRepoURL = v
	}
	if v := strings.TrimSpace(os.Getenv("GIT_DEFAULT_LOCAL_PATH")); v != "" {
		cfg.Git.DefaultLocalPath = v
	}
	if v := strings.TrimSpace(os.Getenv("GIT_DEFAULT_BRANCH")); v != "" {
		cfg.Git.DefaultBranch = v
	}
	if v := strings.TrimSpace(os.Getenv("HEALTH_ADDR")); v != "" {
		cfg.Health.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_ADDR")); v != "" {
		cfg.Web.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_AUTH_TOKEN")); v != "" {
		cfg.Web.AuthToken = v
	}
	if v := strings.TrimSpace(os.Getenv("LOG_LEVEL")); v != "" {
		cfg.Log.Level = v
	}
}

// Validate 校验必填参数及各群路由配置的合法性。
func (c *Config) Validate() error {
	var errs []string
	if strings.TrimSpace(c.Feishu.AppID) == "" {
		errs = append(errs, "feishu.app_id 不能为空")
	}
	if strings.TrimSpace(c.Feishu.AppSecret) == "" {
		errs = append(errs, "feishu.app_secret 不能为空")
	}
	if strings.TrimSpace(c.AI.BaseURL) == "" {
		errs = append(errs, "ai.base_url 不能为空")
	}
	if strings.TrimSpace(c.AI.APIKey) == "" {
		errs = append(errs, "ai.api_key 不能为空")
	}
	if strings.TrimSpace(c.AI.Model) == "" {
		errs = append(errs, "ai.model 不能为空")
	}
	if err := validateTriggerMode("default_group.trigger_mode", c.DefaultGroup.TriggerMode); err != nil {
		errs = append(errs, err.Error())
	}
	for chatID, g := range c.Groups {
		if strings.TrimSpace(chatID) == "" {
			errs = append(errs, "groups 中存在空的 chat_id")
		}
		if g.TriggerMode != "" {
			if err := validateTriggerMode("groups."+chatID+".trigger_mode", g.TriggerMode); err != nil {
				errs = append(errs, err.Error())
			}
		}
		// 若该群未继承默认分支且自身也未填分支，但配置了仓库，提示缺失分支
		hasRepo := firstNonEmpty(g.GitLocalPath, g.GitRepoURL, c.Git.DefaultLocalPath, c.Git.DefaultRepoURL) != ""
		branch := firstNonEmpty(g.GitBranch, c.Git.DefaultBranch)
		if hasRepo && branch == "" {
			errs = append(errs, fmt.Sprintf("groups.%s 已关联 Git 仓库但未指定 git_branch（且无 git.default_branch）", chatID))
		}
	}
	if c.Pipeline.WorkerCount <= 0 {
		errs = append(errs, "pipeline.worker_count 必须大于 0")
	}
	if c.Pipeline.QueueSize <= 0 {
		errs = append(errs, "pipeline.queue_size 必须大于 0")
	}
	if c.AI.MaxToolRounds < 0 {
		errs = append(errs, "ai.max_tool_rounds 不能为负数")
	}
	if len(errs) > 0 {
		return errors.New("配置校验失败: " + strings.Join(errs, "; "))
	}
	return nil
}

func validateTriggerMode(field, mode string) error {
	switch mode {
	case TriggerModeAuto, TriggerModeMentionOnly:
		return nil
	default:
		return fmt.Errorf("%s 必须为 %q 或 %q，当前为 %q", field, TriggerModeAuto, TriggerModeMentionOnly, mode)
	}
}

// SupportedGroupConfigKeys 返回 /set 命令支持的全部 GroupConfig 字段键名。
func SupportedGroupConfigKeys() []string {
	return []string{
		"name",
		"environment",
		"service",
		"git_repo_url",
		"git_local_path",
		"git_branch",
		"trigger_mode",
		"extra_prompt",
	}
}

// ValidateGroupUpdates 校验 /set 传入的 GroupConfig 键值是否全部合法。
func ValidateGroupUpdates(updates map[string]string) error {
	if len(updates) == 0 {
		return errors.New("未提供任何需要修改的 key=value 参数")
	}
	for k, v := range updates {
		switch k {
		case "name", "environment", "service", "git_repo_url", "git_local_path", "extra_prompt":
			// 任意字符串值（允许空值以清空该字段）
		case "git_branch":
			if v != "" && (strings.ContainsAny(v, " \t\r\n") || strings.HasPrefix(v, "-") || strings.Contains(v, "..")) {
				return fmt.Errorf("git_branch 格式不合法: %q", v)
			}
		case "trigger_mode":
			if v != "" {
				if err := validateTriggerMode("trigger_mode", v); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("不支持的配置项 %q，支持的 key：%s", k, strings.Join(SupportedGroupConfigKeys(), ", "))
		}
	}
	return nil
}

// ResolveGroup 根据 chatID 解析出该群或单聊会话的完整上下文参数（群配置与运行时动态覆盖优先，空项继承全局默认）。
// 第二个返回值表示该会话是否允许进入告警诊断流程。
func (c *Config) ResolveGroup(chatID, chatType string) (model.GroupContext, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	overrides := c.groupOverrides[chatID]

	var ctx model.GroupContext
	var allowed bool

	if g, ok := c.Groups[chatID]; ok {
		ctx = model.GroupContext{
			ChatID:       chatID,
			Name:         firstNonEmpty(g.Name, chatID),
			Environment:  firstNonEmpty(g.Environment, c.DefaultGroup.Environment),
			Service:      firstNonEmpty(g.Service, c.DefaultGroup.Service),
			GitRepoURL:   firstNonEmpty(g.GitRepoURL, c.Git.DefaultRepoURL),
			GitLocalPath: firstNonEmpty(g.GitLocalPath, c.Git.DefaultLocalPath),
			GitBranch:    firstNonEmpty(g.GitBranch, c.Git.DefaultBranch),
			TriggerMode:  firstNonEmpty(g.TriggerMode, c.DefaultGroup.TriggerMode),
			ExtraPrompt:  joinPrompts(c.DefaultGroup.ExtraPrompt, g.ExtraPrompt),
			Configured:   true,
		}
		// 若群显式指定了 git_repo_url 且未指定 git_local_path，则不继承全局 default_local_path，避免被本地路径覆盖
		if g.GitRepoURL != "" && g.GitLocalPath == "" {
			ctx.GitLocalPath = ""
		}
		// 同理，若群显式指定了 git_local_path 且未指定 git_repo_url，则清空继承的 repo_url
		if g.GitLocalPath != "" && g.GitRepoURL == "" {
			ctx.GitRepoURL = ""
		}
		allowed = true
	} else {
		// 未显式配置的群或单聊
		ctx = model.GroupContext{
			ChatID:       chatID,
			Name:         firstNonEmpty(c.DefaultGroup.Name, "未配置群"),
			Environment:  c.DefaultGroup.Environment,
			Service:      c.DefaultGroup.Service,
			GitRepoURL:   c.Git.DefaultRepoURL,
			GitLocalPath: c.Git.DefaultLocalPath,
			GitBranch:    c.Git.DefaultBranch,
			TriggerMode:  c.DefaultGroup.TriggerMode,
			ExtraPrompt:  c.DefaultGroup.ExtraPrompt,
			Configured:   false,
		}
		if chatType == "p2p" && c.Filter.AllowP2P {
			ctx.Name = "私聊会话"
			allowed = true
		} else {
			allowed = c.DefaultGroup.AllowUnconfigured
		}
	}

	if len(overrides) > 0 {
		ctx = c.applyOverridesToContextLocked(ctx, overrides)
	}
	return ctx, allowed
}

func (c *Config) applyOverridesToContextLocked(ctx model.GroupContext, overrides map[string]string) model.GroupContext {
	if v, ok := overrides["name"]; ok {
		ctx.Name = firstNonEmpty(v, ctx.ChatID)
	}
	if v, ok := overrides["environment"]; ok {
		ctx.Environment = v
	}
	if v, ok := overrides["service"]; ok {
		ctx.Service = v
	}
	if v, ok := overrides["git_branch"]; ok {
		ctx.GitBranch = firstNonEmpty(v, c.Git.DefaultBranch)
	}
	if v, ok := overrides["trigger_mode"]; ok {
		ctx.TriggerMode = firstNonEmpty(v, c.DefaultGroup.TriggerMode)
	}
	if v, ok := overrides["extra_prompt"]; ok {
		ctx.ExtraPrompt = joinPrompts(c.DefaultGroup.ExtraPrompt, v)
	}

	repoVal, hasRepo := overrides["git_repo_url"]
	localVal, hasLocal := overrides["git_local_path"]
	if hasRepo {
		ctx.GitRepoURL = repoVal
		if repoVal != "" && !hasLocal {
			ctx.GitLocalPath = ""
		}
	}
	if hasLocal {
		ctx.GitLocalPath = localVal
		if localVal != "" && !hasRepo {
			ctx.GitRepoURL = ""
		}
	}
	return ctx
}

// UpdateChatConfig 在运行时并发安全地批量更新指定群或单聊会话（chatID）的 GroupConfig 字段。
func (c *Config) UpdateChatConfig(chatID string, updates map[string]string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return errors.New("chat_id 不能为空")
	}
	if err := ValidateGroupUpdates(updates); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.groupOverrides == nil {
		c.groupOverrides = make(map[string]map[string]string)
	}
	ov := c.groupOverrides[chatID]
	if ov == nil {
		ov = make(map[string]string)
		c.groupOverrides[chatID] = ov
	}

	_, hasRepo := updates["git_repo_url"]
	_, hasLocal := updates["git_local_path"]
	for k, v := range updates {
		ov[k] = v
	}
	// 单独切换远端仓库 URL 时自动清除旧本地路径覆盖，反之亦然
	if hasRepo && updates["git_repo_url"] != "" && !hasLocal {
		ov["git_local_path"] = ""
	}
	if hasLocal && updates["git_local_path"] != "" && !hasRepo {
		ov["git_repo_url"] = ""
	}
	return nil
}

// ListConfiguredGroups 返回当前所有已配置群的安全只读快照（按 chat_id 排序，供 Web UI 快速选择）。
func (c *Config) ListConfiguredGroups() []model.GroupContext {
	c.mu.RLock()
	chatIDs := make([]string, 0, len(c.Groups))
	for chatID := range c.Groups {
		chatIDs = append(chatIDs, chatID)
	}
	c.mu.RUnlock()

	sort.Strings(chatIDs)
	out := make([]model.GroupContext, 0, len(chatIDs))
	for _, chatID := range chatIDs {
		g, _ := c.ResolveGroup(chatID, "group")
		out = append(out, g)
	}
	return out
}

// AllGitTargets 返回所有已配置（含默认）且需要使用的仓库与分支组合，用于启动预热检查。
func (c *Config) AllGitTargets() []model.GroupContext {
	c.mu.RLock()
	chatIDs := make([]string, 0, len(c.Groups))
	for chatID := range c.Groups {
		chatIDs = append(chatIDs, chatID)
	}
	allowFallback := c.DefaultGroup.AllowUnconfigured || c.Filter.AllowP2P
	c.mu.RUnlock()

	var targets []model.GroupContext
	seen := make(map[string]struct{})
	add := func(g model.GroupContext) {
		if !g.HasGitSource() {
			return
		}
		key := g.GitLocalPath + "|" + g.GitRepoURL + "|" + g.GitBranch
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		targets = append(targets, g)
	}

	for _, chatID := range chatIDs {
		g, _ := c.ResolveGroup(chatID, "group")
		add(g)
	}
	if allowFallback {
		g, _ := c.ResolveGroup("", "p2p")
		add(g)
	}
	return targets
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func joinPrompts(base, extra string) string {
	base = strings.TrimSpace(base)
	extra = strings.TrimSpace(extra)
	switch {
	case base == "":
		return extra
	case extra == "":
		return base
	default:
		return base + "\n" + extra
	}
}
