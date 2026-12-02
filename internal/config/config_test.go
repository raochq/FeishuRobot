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

func TestUpdateChatConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Git.DefaultRepoURL = "https://git.example.com/team/app.git"
	cfg.Git.DefaultBranch = "main"
	cfg.Groups["oc_prod"] = GroupConfig{Name: "生产群", GitBranch: "main"}

	// 1. 已配置群批量动态更新多个 GroupConfig 字段
	err := cfg.UpdateChatConfig("oc_prod", map[string]string{
		"git_branch":   "hotfix/urgent",
		"environment":  "prod-canary",
		"service":      "pay-service",
		"trigger_mode": TriggerModeMentionOnly,
		"extra_prompt": "重点排查支付超时",
	})
	if err != nil {
		t.Fatalf("UpdateChatConfig(oc_prod): %v", err)
	}
	prod, allowed := cfg.ResolveGroup("oc_prod", "group")
	if !allowed || !prod.Configured || prod.GitBranch != "hotfix/urgent" || prod.Environment != "prod-canary" || prod.Service != "pay-service" || prod.TriggerMode != TriggerModeMentionOnly || prod.ExtraPrompt != "重点排查支付超时" {
		t.Fatalf("unexpected prod after UpdateChatConfig: allowed=%v %+v", allowed, prod)
	}

	// 2. 私聊会话按 chat_id 独立更新，不影响其他私聊
	if err := cfg.UpdateChatConfig("oc_p2p_alice", map[string]string{"git_branch": "feature/pay", "git_local_path": "/srv/pay"}); err != nil {
		t.Fatalf("UpdateChatConfig(alice): %v", err)
	}
	alice, allowed := cfg.ResolveGroup("oc_p2p_alice", "p2p")
	if !allowed || alice.GitBranch != "feature/pay" || alice.GitLocalPath != "/srv/pay" || alice.GitRepoURL != "" {
		t.Fatalf("unexpected alice p2p after UpdateChatConfig: allowed=%v %+v", allowed, alice)
	}
	bob, allowed := cfg.ResolveGroup("oc_p2p_bob", "p2p")
	if !allowed || bob.GitBranch != "main" {
		t.Fatalf("expected bob p2p keep default main, got allowed=%v %+v", allowed, bob)
	}

	// 3. 未知 key 或非法 trigger_mode 必须报错
	if err := cfg.UpdateChatConfig("oc_prod", map[string]string{"unknown_key": "abc"}); err == nil {
		t.Fatalf("expected error for unknown key")
	}
	if err := cfg.UpdateChatConfig("oc_prod", map[string]string{"trigger_mode": "invalid"}); err == nil {
		t.Fatalf("expected error for invalid trigger_mode")
	}
}

func TestSaveChatConfig_PreservesCommentsAndEnvSecrets(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	initialYAML := `# 顶层自定义注释（保存后必须保留）
feishu:
  app_id: "cli_file"
  app_secret: "sec_file"
ai:
  base_url: "https://api.example.com/v1"
  api_key: "" # 密钥通过环境变量注入，严禁被 /save 回写
  model: "deepseek-chat"
git:
  default_repo_url: "https://git.example.com/team/app.git"
  default_branch: "main"
groups:
  "oc_prod":
    name: "生产群"
    git_branch: "main"
    extra_prompt: "原有生产提示"
`
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatalf("write initial yaml: %v", err)
	}

	// 环境变量注入敏感密钥，确认 /save 不会把明文写回磁盘
	t.Setenv("AI_API_KEY", "sk-secret-from-env-must-not-leak")

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// 1. 已有群更新多个字段后保存：已有手工名称“生产群”默认不被自动拉取名覆写
	if err := cfg.UpdateChatConfig("oc_prod", map[string]string{"git_branch": "release/v3.1", "environment": "staging"}); err != nil {
		t.Fatalf("UpdateChatConfig(oc_prod): %v", err)
	}
	savedPath, savedGroup, err := cfg.SaveChatConfig("oc_prod", "group", "飞书拉取群名", false)
	if err != nil {
		t.Fatalf("SaveChatConfig(oc_prod): %v", err)
	}
	if savedPath != cfgPath || savedGroup.GitBranch != "release/v3.1" || savedGroup.Environment != "staging" || savedGroup.Name != "生产群" {
		t.Fatalf("unexpected saved result: path=%q group=%+v", savedPath, savedGroup)
	}

	// 2. 新增单聊会话保存：自动采用传入的用户昵称
	if err := cfg.UpdateChatConfig("oc_p2p_new", map[string]string{"git_branch": "feature/save-cmd", "service": "order"}); err != nil {
		t.Fatalf("UpdateChatConfig(oc_p2p_new): %v", err)
	}
	if _, savedP2P, err := cfg.SaveChatConfig("oc_p2p_new", "p2p", "玩家阿尧", false); err != nil {
		t.Fatalf("SaveChatConfig(oc_p2p_new): %v", err)
	} else if savedP2P.Name != "玩家阿尧" || savedP2P.Service != "order" {
		t.Fatalf("expected nickname 玩家阿尧 and service order, got %+v", savedP2P)
	}

	// 3. 新增群聊会话保存：自动采用传入的群名称
	if _, savedNewGroup, err := cfg.SaveChatConfig("oc_group_new", "group", "支付网关告警群", false); err != nil {
		t.Fatalf("SaveChatConfig(oc_group_new): %v", err)
	} else if savedNewGroup.Name != "支付网关告警群" {
		t.Fatalf("expected group name 支付网关告警群, got %q", savedNewGroup.Name)
	}

	// 验证磁盘文件内容：保留注释、不泄露环境变量密钥、正确写入两个会话
	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read saved yaml: %v", err)
	}
	rawStr := string(rawBytes)
	if !strings.Contains(rawStr, "# 顶层自定义注释") {
		t.Fatalf("expected original top comment preserved, got:\n%s", rawStr)
	}
	if strings.Contains(rawStr, "sk-secret-from-env-must-not-leak") {
		t.Fatalf("env secret leaked into config.yaml:\n%s", rawStr)
	}

	// 重新从磁盘 Load 验证重启后生效
	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("reload saved config: %v", err)
	}
	prod, ok := reloaded.ResolveGroup("oc_prod", "group")
	if !ok || prod.GitBranch != "release/v3.1" || prod.ExtraPrompt != "原有生产提示" {
		t.Fatalf("reloaded oc_prod mismatch: ok=%v %+v", ok, prod)
	}
	p2p, ok := reloaded.ResolveGroup("oc_p2p_new", "p2p")
	if !ok || !p2p.Configured || p2p.GitBranch != "feature/save-cmd" || p2p.Name != "玩家阿尧" {
		t.Fatalf("reloaded oc_p2p_new mismatch: ok=%v %+v", ok, p2p)
	}
	newGrp, ok := reloaded.ResolveGroup("oc_group_new", "group")
	if !ok || !newGrp.Configured || newGrp.Name != "支付网关告警群" {
		t.Fatalf("reloaded oc_group_new mismatch: ok=%v %+v", ok, newGrp)
	}
}

func TestSaveChatConfig_ReadOnlyAndNoFileErrors(t *testing.T) {
	// 1. 未通过配置文件启动时返回清晰错误
	cfgNoFile := DefaultConfig()
	if _, _, err := cfgNoFile.SaveChatConfig("oc_1", "group", "", false); err == nil || !strings.Contains(err.Error(), "未通过配置文件启动") {
		t.Fatalf("expected no-file error, got %v", err)
	}

	// 2. 只读配置文件应检测无写权限并拒绝修改
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "readonly.yaml")
	content := `
feishu:
  app_id: "cli_1"
  app_secret: "sec_1"
ai:
  base_url: "https://api.example.com/v1"
  api_key: "sk-1"
  model: "mock"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o400); err != nil {
		t.Fatalf("write readonly yaml: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(cfgPath, 0o600)
	})

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load readonly config: %v", err)
	}
	if _, _, err := cfg.SaveChatConfig("oc_1", "group", "", false); err == nil || !strings.Contains(err.Error(), "无写权限") {
		t.Fatalf("expected read-only permission error, got %v", err)
	}
}
