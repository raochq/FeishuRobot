package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAndResolveGroup(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	yamlContent := `
feishu:
  app_id: "cli_test"
  app_secret: "sec_test"
ai:
  base_url: "https://api.example.com/v1"
  api_key: "sk-test"
  model: "deepseek-chat"
git:
  default_repo_url: "https://git.example.com/team/app.git"
  default_branch: "main"
default_group:
  allow_unconfigured: false
  trigger_mode: "auto"
  extra_prompt: "全局提示"
groups:
  "oc_prod":
    name: "生产群"
    environment: "prod"
    service: "order"
    git_branch: "main"
    extra_prompt: "生产专属提示"
  "oc_release":
    name: "发布群"
    environment: "staging"
    git_branch: "release/v2.3"
    trigger_mode: "mention_only"
  "oc_other_repo":
    name: "独立仓库群"
    git_local_path: "/srv/repos/payment"
    git_branch: "hotfix/pay"
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// 1. 生产群：继承默认 repo，使用 main，合并 extra_prompt
	prod, allowed := cfg.ResolveGroup("oc_prod", "group")
	if !allowed || !prod.Configured {
		t.Fatalf("expected oc_prod allowed and configured")
	}
	if prod.GitRepoURL != "https://git.example.com/team/app.git" || prod.GitBranch != "main" {
		t.Fatalf("unexpected prod git config: %+v", prod)
	}
	if !strings.Contains(prod.ExtraPrompt, "全局提示") || !strings.Contains(prod.ExtraPrompt, "生产专属提示") {
		t.Fatalf("expected merged extra_prompt, got %q", prod.ExtraPrompt)
	}

	// 2. 发布群：使用 release/v2.3，覆盖 trigger_mode
	rel, allowed := cfg.ResolveGroup("oc_release", "group")
	if !allowed {
		t.Fatalf("expected oc_release allowed")
	}
	if rel.GitBranch != "release/v2.3" || rel.TriggerMode != TriggerModeMentionOnly {
		t.Fatalf("unexpected release group: %+v", rel)
	}

	// 3. 独立仓库群：指定 git_local_path 后不应继承全局 default_repo_url
	other, allowed := cfg.ResolveGroup("oc_other_repo", "group")
	if !allowed {
		t.Fatalf("expected oc_other_repo allowed")
	}
	if other.GitLocalPath != "/srv/repos/payment" || other.GitRepoURL != "" || other.GitBranch != "hotfix/pay" {
		t.Fatalf("unexpected other repo group: %+v", other)
	}

	// 4. 未配置群：allow_unconfigured=false 应拒绝
	unconf, allowed := cfg.ResolveGroup("oc_unknown", "group")
	if allowed || unconf.Configured {
		t.Fatalf("expected unconfigured group rejected, got allowed=%v configured=%v", allowed, unconf.Configured)
	}

	// 5. 私聊会话：allow_p2p=true 默认允许
	p2p, allowed := cfg.ResolveGroup("oc_p2p_1", "p2p")
	if !allowed || p2p.GitBranch != "main" {
		t.Fatalf("expected p2p allowed with default branch, got allowed=%v %+v", allowed, p2p)
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("FEISHU_APP_ID", "cli_env")
	t.Setenv("FEISHU_APP_SECRET", "sec_env")
	t.Setenv("AI_BASE_URL", "https://env.example.com/v1")
	t.Setenv("AI_API_KEY", "sk-env")
	t.Setenv("AI_MODEL", "qwen-plus")
	t.Setenv("GIT_AUTH_TOKEN", "tok-env")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with env failed: %v", err)
	}
	if cfg.Feishu.AppID != "cli_env" || cfg.AI.Model != "qwen-plus" || cfg.Git.AuthToken != "tok-env" {
		t.Fatalf("env override mismatch: %+v", cfg)
	}
}

func TestValidateErrors(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected validation error for missing required fields")
	}

	cfg.Feishu.AppID = "cli_1"
	cfg.Feishu.AppSecret = "sec_1"
	cfg.AI.BaseURL = "https://api.example.com/v1"
	cfg.AI.APIKey = "sk-1"
	cfg.AI.Model = "gpt-4o-mini"
	cfg.Git.DefaultRepoURL = "https://git.example.com/a/b.git"
	cfg.Groups["oc_no_branch"] = GroupConfig{Name: "缺少分支"}

	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "git_branch") {
		t.Fatalf("expected missing git_branch error, got %v", err)
	}
}

func TestSetChatBranch(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Git.DefaultRepoURL = "https://git.example.com/team/app.git"
	cfg.Git.DefaultBranch = "main"
	cfg.Groups["oc_prod"] = GroupConfig{Name: "生产群", GitBranch: "main"}

	// 1. 已配置群动态切换分支，不影响其他字段
	cfg.SetChatBranch("oc_prod", "hotfix/urgent")
	prod, allowed := cfg.ResolveGroup("oc_prod", "group")
	if !allowed || !prod.Configured || prod.GitBranch != "hotfix/urgent" || prod.Name != "生产群" {
		t.Fatalf("unexpected prod after SetChatBranch: allowed=%v %+v", allowed, prod)
	}

	// 2. 私聊会话按 chat_id 独立切换分支，不影响其他私聊
	cfg.SetChatBranch("oc_p2p_alice", "feature/pay")
	alice, allowed := cfg.ResolveGroup("oc_p2p_alice", "p2p")
	if !allowed || alice.GitBranch != "feature/pay" {
		t.Fatalf("unexpected alice p2p after SetChatBranch: allowed=%v %+v", allowed, alice)
	}
	bob, allowed := cfg.ResolveGroup("oc_p2p_bob", "p2p")
	if !allowed || bob.GitBranch != "main" {
		t.Fatalf("expected bob p2p keep default main, got allowed=%v %+v", allowed, bob)
	}
}
