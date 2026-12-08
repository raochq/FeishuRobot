package logwatcher

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	FilterModeBlacklist = "blacklist"
	FilterModeWhitelist = "whitelist"

	WebhookTypeAuto   = "auto"
	WebhookTypeBot    = "bot"
	WebhookTypeFeishu = "feishu"

	PrefixModeAuto  = "auto"
	PrefixModeTrue  = "true"
	PrefixModeFalse = "false"
)

// Config 为多文件日志监控器顶层配置。
type Config struct {
	Defaults DefaultsConfig `yaml:"defaults"`
	Targets  []TargetConfig `yaml:"targets"`
	Log      LogConfig      `yaml:"log"`
}

// DefaultsConfig 定义全局默认参数，每个监控目标未单独配置时自动继承。
type DefaultsConfig struct {
	WebhookURL          string        `yaml:"webhook_url"`
	WebhookType         string        `yaml:"webhook_type"` // auto / bot / feishu
	WebhookToken        string        `yaml:"webhook_token"`
	FeishuWebhookSecret string        `yaml:"feishu_webhook_secret"`
	LookbackLines       int           `yaml:"lookback_lines"`
	RotateCheckInterval time.Duration `yaml:"rotate_check_interval"`
	PollInterval        time.Duration `yaml:"poll_interval"`
	CooldownSeconds     int           `yaml:"cooldown_seconds"`
	Async               bool          `yaml:"async"`
	HTTPTimeout         time.Duration `yaml:"http_timeout"`
	Source              string        `yaml:"source"`
	FilterMode          string        `yaml:"filter_mode"` // blacklist / whitelist
	Blacklist           []int         `yaml:"blacklist"`
	Whitelist           []int         `yaml:"whitelist"`
	NotifyUsers         []string      `yaml:"notify_users"`
	NotifyChats         []string      `yaml:"notify_chats"`
}

// TargetConfig 定义单个被监控的日志文件或前缀目标（指针字段为 nil 时继承 defaults）。
type TargetConfig struct {
	Name                string         `yaml:"name"`
	Enabled             *bool          `yaml:"enabled"`
	Path                string         `yaml:"path"`        // 文件路径或前缀（如 /data/twstable/gamesvr.log.）
	PrefixMode          string         `yaml:"prefix_mode"` // auto(默认) / true / false
	GitBranch           string         `yaml:"git_branch"`
	Environment         string         `yaml:"environment"`
	Service             string         `yaml:"service"`
	WebhookURL          string         `yaml:"webhook_url"`
	WebhookType         string         `yaml:"webhook_type"`
	WebhookToken        string         `yaml:"webhook_token"`
	FeishuWebhookSecret string         `yaml:"feishu_webhook_secret"`
	LookbackLines       *int           `yaml:"lookback_lines"`
	RotateCheckInterval *time.Duration `yaml:"rotate_check_interval"`
	PollInterval        *time.Duration `yaml:"poll_interval"`
	CooldownSeconds     *int           `yaml:"cooldown_seconds"`
	Async               *bool          `yaml:"async"`
	HTTPTimeout         *time.Duration `yaml:"http_timeout"`
	Source              string         `yaml:"source"`
	FilterMode          string         `yaml:"filter_mode"`
	Blacklist           *[]int         `yaml:"blacklist"`
	Whitelist           *[]int         `yaml:"whitelist"`
	NotifyUsers         *[]string      `yaml:"notify_users"`
	NotifyChats         *[]string      `yaml:"notify_chats"`
}

type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"` // text / json
}

// ResolvedTarget 为合并全局 defaults 后的单个可执行监控目标配置。
type ResolvedTarget struct {
	Name                string
	Path                string
	PrefixMode          string
	GitBranch           string
	Environment         string
	Service             string
	WebhookURL          string
	WebhookType         string
	WebhookToken        string
	FeishuWebhookSecret string
	LookbackLines       int
	RotateCheckInterval time.Duration
	PollInterval        time.Duration
	CooldownSeconds     int
	Async               bool
	HTTPTimeout         time.Duration
	Source              string
	FilterMode          string
	Blacklist           []int
	Whitelist           []int
	NotifyUsers         []string
	NotifyChats         []string
}

// DefaultConfig 返回带合理默认值的监控配置。
func DefaultConfig() *Config {
	return &Config{
		Defaults: DefaultsConfig{
			WebhookURL:          "http://127.0.0.1:8088/api/v1/webhook/diagnose",
			WebhookType:         WebhookTypeAuto,
			LookbackLines:       10,
			RotateCheckInterval: 5 * time.Second,
			PollInterval:        200 * time.Millisecond,
			CooldownSeconds:     60,
			Async:               true,
			HTTPTimeout:         15 * time.Second,
			Source:              "log-watcher",
			FilterMode:          FilterModeBlacklist,
			Blacklist:           []int{-214, -1018},
			Whitelist:           []int{-2, -3},
		},
		Log: LogConfig{
			Level:  "info",
			Format: "text",
		},
	}
}

// LoadConfig 从 YAML 文件加载配置并执行环境变量覆盖与校验（错误码黑白名单仅从 YAML 读取，不读环境变量）。
func LoadConfig(path string) (*Config, error) {
	cfg := DefaultConfig()

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件 %q 失败: %w", path, err)
	}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("解析 YAML 配置失败: %w", err)
	}

	applyEnvOverrides(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnvOverrides(cfg *Config) {
	if v := strings.TrimSpace(os.Getenv("WEB_AUTH_TOKEN")); v != "" && cfg.Defaults.WebhookToken == "" {
		cfg.Defaults.WebhookToken = v
	}
	if v := strings.TrimSpace(os.Getenv("WEBHOOK_TOKEN")); v != "" {
		cfg.Defaults.WebhookToken = v
	}
	if v := strings.TrimSpace(os.Getenv("FEISHU_WEBHOOK_SECRET")); v != "" {
		cfg.Defaults.FeishuWebhookSecret = v
	}
	if v := strings.TrimSpace(os.Getenv("LOG_LEVEL")); v != "" {
		cfg.Log.Level = v
	}
}

// Validate 校验全局与所有启用的监控目标配置合法性。
func (c *Config) Validate() error {
	var errs []string
	if err := validateFilterMode("defaults.filter_mode", c.Defaults.FilterMode); err != nil {
		errs = append(errs, err.Error())
	}
	if err := validateWebhookType("defaults.webhook_type", c.Defaults.WebhookType); err != nil {
		errs = append(errs, err.Error())
	}
	if len(c.Targets) == 0 {
		errs = append(errs, "targets 至少需要配置一个监控目标")
	}

	seenNames := make(map[string]struct{})
	enabledCount := 0
	for i, t := range c.Targets {
		if t.Enabled != nil && !*t.Enabled {
			continue
		}
		enabledCount++
		label := fmt.Sprintf("targets[%d]", i)
		if name := strings.TrimSpace(t.Name); name != "" {
			label = fmt.Sprintf("targets[%s]", name)
			if _, dup := seenNames[name]; dup {
				errs = append(errs, fmt.Sprintf("%s 名称重复", label))
			}
			seenNames[name] = struct{}{}
		}
		if strings.TrimSpace(t.Path) == "" {
			errs = append(errs, fmt.Sprintf("%s.path 不能为空", label))
		}
		if t.FilterMode != "" {
			if err := validateFilterMode(label+".filter_mode", t.FilterMode); err != nil {
				errs = append(errs, err.Error())
			}
		}
		if t.WebhookType != "" {
			if err := validateWebhookType(label+".webhook_type", t.WebhookType); err != nil {
				errs = append(errs, err.Error())
			}
		}
		if t.PrefixMode != "" {
			if err := validatePrefixMode(label+".prefix_mode", t.PrefixMode); err != nil {
				errs = append(errs, err.Error())
			}
		}
		url := firstNonEmpty(t.WebhookURL, c.Defaults.WebhookURL)
		if url == "" {
			errs = append(errs, fmt.Sprintf("%s.webhook_url 不能为空（且 defaults.webhook_url 为空）", label))
		}
	}
	if len(c.Targets) > 0 && enabledCount == 0 {
		errs = append(errs, "targets 中没有已启用的监控目标")
	}

	if len(errs) > 0 {
		return errors.New("日志监控配置校验失败: " + strings.Join(errs, "; "))
	}
	return nil
}

// ResolveTargets 返回合并全局 defaults 后的所有已启用监控目标（支持按 targetFilter 筛选单个目标名）。
func (c *Config) ResolveTargets(targetFilter string) ([]ResolvedTarget, error) {
	targetFilter = strings.TrimSpace(targetFilter)
	var out []ResolvedTarget

	for i, t := range c.Targets {
		if t.Enabled != nil && !*t.Enabled {
			continue
		}
		name := strings.TrimSpace(t.Name)
		if name == "" {
			name = fmt.Sprintf("target-%d", i+1)
		}
		if targetFilter != "" && name != targetFilter {
			continue
		}

		r := ResolvedTarget{
			Name:                name,
			Path:                strings.TrimSpace(t.Path),
			PrefixMode:          strings.ToLower(firstNonEmpty(t.PrefixMode, PrefixModeAuto)),
			GitBranch:           strings.TrimSpace(t.GitBranch),
			Environment:         strings.TrimSpace(t.Environment),
			Service:             strings.TrimSpace(t.Service),
			WebhookURL:          firstNonEmpty(t.WebhookURL, c.Defaults.WebhookURL),
			WebhookType:         strings.ToLower(firstNonEmpty(t.WebhookType, c.Defaults.WebhookType, WebhookTypeAuto)),
			WebhookToken:        firstNonEmpty(t.WebhookToken, c.Defaults.WebhookToken),
			FeishuWebhookSecret: firstNonEmpty(t.FeishuWebhookSecret, c.Defaults.FeishuWebhookSecret),
			LookbackLines:       c.Defaults.LookbackLines,
			RotateCheckInterval: c.Defaults.RotateCheckInterval,
			PollInterval:        c.Defaults.PollInterval,
			CooldownSeconds:     c.Defaults.CooldownSeconds,
			Async:               c.Defaults.Async,
			HTTPTimeout:         c.Defaults.HTTPTimeout,
			Source:              firstNonEmpty(t.Source, c.Defaults.Source, "log-watcher"),
			FilterMode:          strings.ToLower(firstNonEmpty(t.FilterMode, c.Defaults.FilterMode, FilterModeBlacklist)),
			Blacklist:           cloneInts(c.Defaults.Blacklist),
			Whitelist:           cloneInts(c.Defaults.Whitelist),
			NotifyUsers:         cleanStrings(c.Defaults.NotifyUsers),
			NotifyChats:         cleanStrings(c.Defaults.NotifyChats),
		}

		if t.LookbackLines != nil {
			r.LookbackLines = *t.LookbackLines
		}
		if r.LookbackLines < 0 {
			r.LookbackLines = 0
		}
		if t.RotateCheckInterval != nil {
			r.RotateCheckInterval = *t.RotateCheckInterval
		}
		if r.RotateCheckInterval <= 0 {
			r.RotateCheckInterval = 5 * time.Second
		}
		if t.PollInterval != nil {
			r.PollInterval = *t.PollInterval
		}
		if r.PollInterval <= 0 {
			r.PollInterval = 200 * time.Millisecond
		}
		if t.CooldownSeconds != nil {
			r.CooldownSeconds = *t.CooldownSeconds
		}
		if t.Async != nil {
			r.Async = *t.Async
		}
		if t.HTTPTimeout != nil {
			r.HTTPTimeout = *t.HTTPTimeout
		}
		if r.HTTPTimeout <= 0 {
			r.HTTPTimeout = 15 * time.Second
		}
		if t.Blacklist != nil {
			r.Blacklist = cloneInts(*t.Blacklist)
		}
		if t.Whitelist != nil {
			r.Whitelist = cloneInts(*t.Whitelist)
		}
		if t.NotifyUsers != nil {
			r.NotifyUsers = cleanStrings(*t.NotifyUsers)
		}
		if t.NotifyChats != nil {
			r.NotifyChats = cleanStrings(*t.NotifyChats)
		}

		out = append(out, r)
	}

	if targetFilter != "" && len(out) == 0 {
		return nil, fmt.Errorf("未找到名为 %q 的已启用监控目标", targetFilter)
	}
	return out, nil
}

// EffectiveWebhookMode 返回该目标最终采用的推送格式：bot 或 feishu。
func (r ResolvedTarget) EffectiveWebhookMode() string {
	switch r.WebhookType {
	case WebhookTypeFeishu, WebhookTypeBot:
		return r.WebhookType
	default:
		if strings.Contains(r.WebhookURL, "/open-apis/bot/v2/hook/") {
			return WebhookTypeFeishu
		}
		return WebhookTypeBot
	}
}

// UsePrefixMode 判断该目标是否应启用前缀最新文件追踪模式。
func (r ResolvedTarget) UsePrefixMode() bool {
	switch r.PrefixMode {
	case PrefixModeTrue:
		return true
	case PrefixModeFalse:
		return false
	default:
		// auto 模式：若精确路径不是一个已存在的普通文件，自动按前缀模式追踪（适配无软链按小时切分日志）
		info, err := os.Stat(r.Path)
		if err != nil || info.IsDir() {
			return true
		}
		return false
	}
}

func validateFilterMode(field, mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", FilterModeBlacklist, FilterModeWhitelist:
		return nil
	default:
		return fmt.Errorf("%s 必须为 %q 或 %q，当前为 %q", field, FilterModeBlacklist, FilterModeWhitelist, mode)
	}
}

func validateWebhookType(field, typ string) error {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "", WebhookTypeAuto, WebhookTypeBot, WebhookTypeFeishu:
		return nil
	default:
		return fmt.Errorf("%s 必须为 auto / bot / feishu，当前为 %q", field, typ)
	}
}

func validatePrefixMode(field, mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", PrefixModeAuto, PrefixModeTrue, PrefixModeFalse:
		return nil
	default:
		return fmt.Errorf("%s 必须为 auto / true / false，当前为 %q", field, mode)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func cloneInts(src []int) []int {
	if len(src) == 0 {
		return nil
	}
	dst := make([]int, len(src))
	copy(dst, src)
	return dst
}

func cleanStrings(src []string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, s := range src {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
