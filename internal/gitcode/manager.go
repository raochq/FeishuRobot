package gitcode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/model"
)

// Manager 负责管理多个 Git 仓库的缓存、防抖同步以及按分支构建并发安全的只读 BranchReader。
type Manager struct {
	cfg    config.GitConfig
	logger *slog.Logger

	mu     sync.Mutex
	states map[string]*repoState
}

type repoState struct {
	mu          sync.Mutex
	lastFetched time.Time
}

// NewManager 创建 Git 仓库管理器。
func NewManager(cfg config.GitConfig, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 15 * time.Second
	}
	if cfg.FetchInterval < 0 {
		cfg.FetchInterval = 0
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = "./data/repos"
	}
	return &Manager{
		cfg:    cfg,
		logger: logger,
		states: make(map[string]*repoState),
	}
}

// ForGroup 根据群配置准备仓库并返回一个绑定到该群指定 Git 分支的并发安全只读 BranchReader。
func (m *Manager) ForGroup(ctx context.Context, group model.GroupContext) (*BranchReader, error) {
	if !group.HasGitSource() {
		return nil, errors.New("当前群未配置 Git 仓库或分支")
	}

	repoDir, isBare, err := m.ensureRepo(ctx, group)
	if err != nil {
		return nil, err
	}

	ref, err := m.resolveBranchRef(ctx, repoDir, group.GitBranch)
	if err != nil && m.cfg.AutoFetch {
		// 若刚切换到一个远端新推的分支且之前命中了 fetch_interval 防抖，强制刷新一次远端分支后再重试
		st := m.getState(repoDir)
		st.mu.Lock()
		st.lastFetched = time.Time{}
		st.mu.Unlock()
		if syncedDir, syncedBare, syncErr := m.ensureRepo(ctx, group); syncErr == nil {
			repoDir, isBare = syncedDir, syncedBare
			ref, err = m.resolveBranchRef(ctx, repoDir, group.GitBranch)
		}
	}
	if err != nil {
		return nil, err
	}

	return &BranchReader{
		repoDir:    repoDir,
		branch:     group.GitBranch,
		ref:        ref,
		isBare:     isBare,
		cmdTimeout: m.cfg.CommandTimeout,
	}, nil
}

// ListBranches 列出指定 Git 仓库（默认或群覆盖仓库）的真实分支列表（按最近提交时间倒序）以及当前 HEAD 分支名。
func (m *Manager) ListBranches(ctx context.Context, group model.GroupContext) ([]string, string, error) {
	if strings.TrimSpace(group.GitLocalPath) == "" && strings.TrimSpace(group.GitRepoURL) == "" {
		return nil, "", errors.New("未配置 Git 仓库地址或本地路径")
	}

	repoDir, _, err := m.ensureRepo(ctx, group)
	if err != nil {
		return nil, "", err
	}

	// 读取仓库当前 HEAD 分支名（detached HEAD 时为空，忽略错误）
	var headBranch string
	if out, err := runGit(ctx, repoDir, m.cfg.CommandTimeout, "symbolic-ref", "--short", "HEAD"); err == nil {
		headBranch = strings.TrimSpace(out)
	}

	out, err := runGit(ctx, repoDir, m.cfg.CommandTimeout,
		"for-each-ref", "--sort=-committerdate", "--format=%(refname)", "refs/heads", "refs/remotes/origin")
	if err != nil {
		return nil, headBranch, fmt.Errorf("列举 Git 分支失败: %w", err)
	}

	seen := make(map[string]struct{})
	var branches []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || name == "HEAD" || strings.HasSuffix(name, "/HEAD") {
			return
		}
		if _, exists := seen[name]; exists {
			return
		}
		seen[name] = struct{}{}
		branches = append(branches, name)
	}

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		ref := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(ref, "refs/heads/"):
			add(strings.TrimPrefix(ref, "refs/heads/"))
		case strings.HasPrefix(ref, "refs/remotes/origin/"):
			add(strings.TrimPrefix(ref, "refs/remotes/origin/"))
		}
	}

	// 若仓库当前 HEAD 分支有效，确保它存在且优先展示
	if headBranch != "" {
		if _, ok := seen[headBranch]; ok {
			reordered := make([]string, 0, len(branches))
			reordered = append(reordered, headBranch)
			for _, b := range branches {
				if b != headBranch {
					reordered = append(reordered, b)
				}
			}
			branches = reordered
		}
	}

	return branches, headBranch, nil
}

func (m *Manager) getState(key string) *repoState {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[key]
	if !ok {
		st = &repoState{}
		m.states[key] = st
	}
	return st
}

func (m *Manager) ensureRepo(ctx context.Context, group model.GroupContext) (string, bool, error) {
	// 1. 优先使用显式本地仓库路径
	if group.GitLocalPath != "" {
		absPath, err := filepath.Abs(group.GitLocalPath)
		if err != nil {
			return "", false, fmt.Errorf("resolve local git path: %w", err)
		}
		if _, err := os.Stat(absPath); err != nil {
			return "", false, fmt.Errorf("本地 Git 仓库不可访问 %q: %w", absPath, err)
		}
		isBare := m.isBareRepo(ctx, absPath)
		if m.cfg.AutoFetch {
			m.fetchIfNeeded(ctx, absPath, isBare, false)
		}
		return absPath, isBare, nil
	}

	// 2. 远端 URL 自动管理 bare 克隆
	repoDir := m.bareRepoDir(group.GitRepoURL)
	st := m.getState(repoDir)
	st.mu.Lock()
	defer st.mu.Unlock()

	if _, err := os.Stat(filepath.Join(repoDir, "HEAD")); err != nil {
		if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
			return "", true, fmt.Errorf("create git work_dir: %w", err)
		}
		m.logger.Info("正在初始化克隆远端 Git 仓库（bare 模式）", "dir", repoDir)
		args := m.withAuthArgs(group.GitRepoURL, "clone", "--bare", "--", group.GitRepoURL, repoDir)
		// clone 可能耗时较长，给予至少 2 分钟超时
		cloneTimeout := maxDuration(m.cfg.CommandTimeout*6, 2*time.Minute)
		if _, err := runGit(ctx, "", cloneTimeout, args...); err != nil {
			return "", true, fmt.Errorf("git clone 失败: %w", err)
		}
		st.lastFetched = time.Now()
		return repoDir, true, nil
	}

	if m.cfg.AutoFetch && (m.cfg.FetchInterval == 0 || time.Since(st.lastFetched) >= m.cfg.FetchInterval) {
		args := m.withAuthArgs(group.GitRepoURL, "-C", repoDir, "fetch", "--prune", "origin", "+refs/heads/*:refs/heads/*")
		fetchTimeout := maxDuration(m.cfg.CommandTimeout*2, 30*time.Second)
		if _, err := runGit(ctx, "", fetchTimeout, args...); err != nil {
			m.logger.Warn("git fetch 失败，将使用本地已有缓存继续分析", "dir", repoDir, "err", err)
		} else {
			st.lastFetched = time.Now()
		}
	}
	return repoDir, true, nil
}

func (m *Manager) fetchIfNeeded(ctx context.Context, repoDir string, isBare bool, strict bool) {
	st := m.getState(repoDir)
	st.mu.Lock()
	defer st.mu.Unlock()

	if m.cfg.FetchInterval > 0 && time.Since(st.lastFetched) < m.cfg.FetchInterval {
		return
	}
	// 检查是否存在 origin remote，纯本地无远端仓库直接跳过
	remoteOut, err := runGit(ctx, repoDir, m.cfg.CommandTimeout, "remote", "get-url", "origin")
	if err != nil || strings.TrimSpace(remoteOut) == "" {
		st.lastFetched = time.Now()
		return
	}
	remoteURL := strings.TrimSpace(remoteOut)

	var fetchArgs []string
	if isBare {
		fetchArgs = m.withAuthArgs(remoteURL, "-C", repoDir, "fetch", "--prune", "origin", "+refs/heads/*:refs/heads/*")
	} else {
		fetchArgs = m.withAuthArgs(remoteURL, "-C", repoDir, "fetch", "--prune", "origin")
	}
	fetchTimeout := maxDuration(m.cfg.CommandTimeout*2, 30*time.Second)
	if _, err := runGit(ctx, "", fetchTimeout, fetchArgs...); err != nil {
		if strict {
			m.logger.Error("本地仓库 fetch origin 失败", "dir", repoDir, "err", err)
		} else {
			m.logger.Warn("本地仓库 fetch origin 失败，将使用现有本地分支引用", "dir", repoDir, "err", err)
		}
		return
	}
	st.lastFetched = time.Now()
}

func (m *Manager) bareRepoDir(repoURL string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(repoURL)))
	return filepath.Join(m.cfg.WorkDir, hex.EncodeToString(sum[:8])+".git")
}

func (m *Manager) isBareRepo(ctx context.Context, repoDir string) bool {
	out, err := runGit(ctx, repoDir, m.cfg.CommandTimeout, "rev-parse", "--is-bare-repository")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "true"
}

// resolveBranchRef 按优先级解析分支引用，兼容普通仓库（origin/<branch> / 本地分支）与 bare 仓库。
func (m *Manager) resolveBranchRef(ctx context.Context, repoDir, branch string) (string, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("非法分支名: %q", branch)
	}

	candidates := []string{
		"refs/remotes/origin/" + branch,
		"refs/heads/" + branch,
		branch,
	}
	for _, ref := range candidates {
		if _, err := runGit(ctx, repoDir, m.cfg.CommandTimeout, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			return ref, nil
		}
	}
	return "", fmt.Errorf("仓库中未找到分支 %q（请确认分支名正确且已拉取远端引用）", branch)
}

// withAuthArgs 为 HTTP/HTTPS Git 命令注入内存态 Basic Auth Header，避免 Token 落盘或泄露到日志。
func (m *Manager) withAuthArgs(repoURL string, args ...string) []string {
	if m.cfg.AuthToken == "" {
		return args
	}
	lower := strings.ToLower(strings.TrimSpace(repoURL))
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return args
	}
	user := m.cfg.AuthUsername
	if user == "" {
		user = "oauth2"
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(user + ":" + m.cfg.AuthToken))
	header := "http.extraHeader=AUTHORIZATION: Basic " + encoded
	return append([]string{"-c", header}, args...)
}

func runGit(ctx context.Context, workDir string, timeout time.Duration, args ...string) (string, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, "git", args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	// 禁止交互式密码弹窗，避免后台服务卡死
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return stdout.String(), &gitExecError{
			exitCode: exitCodeOf(err),
			message:  sanitizeError(errMsg),
			cause:    err,
		}
	}
	return stdout.String(), nil
}

type gitExecError struct {
	exitCode int
	message  string
	cause    error
}

func (e *gitExecError) Error() string {
	return e.message
}

func (e *gitExecError) Unwrap() error {
	return e.cause
}

func exitCodeOf(err error) int {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return -1
}

func sanitizeError(msg string) string {
	// 防止极端情况下 stderr 含 Authorization Header
	lines := strings.Split(msg, "\n")
	for i, line := range lines {
		if strings.Contains(strings.ToLower(line), "authorization:") {
			lines[i] = "[redacted authorization header]"
		}
	}
	return strings.Join(lines, "\n")
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
