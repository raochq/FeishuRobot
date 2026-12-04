package gitcode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/model"
)

func initMultiBranchTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// Windows 下 .git/objects 为只读文件，清理前解除只读权限确保 TempDir 正常删除
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
	})

	run := func(args ...string) {
		t.Helper()
		if _, err := runGit(context.Background(), dir, 10*time.Second, args...); err != nil {
			t.Fatalf("git %v failed: %v", args, err)
		}
	}

	run("init", "-b", "main")
	run("config", "user.name", "TestBot")
	run("config", "user.email", "bot@example.com")

	// main 分支源码
	writeRepoFile(t, dir, "internal/order/service.go", `package order

func CreateOrder(amount int) error {
	if amount <= 0 {
		return ErrInvalidAmountMain
	}
	return callLegacyDB(amount)
}
`)
	run("add", ".")
	run("commit", "-m", "feat: init main order service")

	// release/v2.3 分支源码（与 main 存在显著差异）
	run("checkout", "-b", "release/v2.3")
	writeRepoFile(t, dir, "internal/order/service.go", `package order

func CreateOrder(amount int) error {
	if amount <= 0 {
		return ErrInvalidAmountReleaseV23
	}
	return callNewPaymentGatewayV23(amount)
}
`)
	writeRepoFile(t, dir, "internal/pay/gateway.go", `package pay

func ChargeV23() error {
	return ErrGatewayTimeoutV23
}
`)
	run("add", ".")
	run("commit", "-m", "feat(pay): add new payment gateway in release v2.3")

	// 切回 main，验证无需 checkout 也能读 release/v2.3
	run("checkout", "main")
	return dir
}

func writeRepoFile(t *testing.T, repoDir, relPath, content string) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
}

func TestConcurrentMultiBranchIsolation(t *testing.T) {
	repoDir := initMultiBranchTestRepo(t)
	mgr := NewManager(config.GitConfig{
		AutoFetch:      false,
		CommandTimeout: 10 * time.Second,
	}, nil)

	ctx := context.Background()
	groupMain := model.GroupContext{ChatID: "oc_prod", GitLocalPath: repoDir, GitBranch: "main"}
	groupRel := model.GroupContext{ChatID: "oc_rel", GitLocalPath: repoDir, GitBranch: "release/v2.3"}

	var wg sync.WaitGroup
	errs := make(chan error, 16)

	for range 6 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			reader, err := mgr.ForGroup(ctx, groupMain)
			if err != nil {
				errs <- err
				return
			}
			content, err := reader.ReadFile(ctx, "internal/order/service.go", 1, 20)
			if err != nil {
				errs <- err
				return
			}
			if !strings.Contains(content, "callLegacyDB") || strings.Contains(content, "callNewPaymentGatewayV23") {
				t.Errorf("main branch content leaked: %s", content)
			}
			searchOut, err := reader.SearchCode(ctx, "ChargeV23", "", 10)
			if err != nil {
				errs <- err
				return
			}
			if !strings.Contains(searchOut, "未搜索到") {
				t.Errorf("expected ChargeV23 absent on main, got: %s", searchOut)
			}
		}()

		go func() {
			defer wg.Done()
			reader, err := mgr.ForGroup(ctx, groupRel)
			if err != nil {
				errs <- err
				return
			}
			content, err := reader.ReadFile(ctx, "internal/order/service.go", 1, 20)
			if err != nil {
				errs <- err
				return
			}
			if !strings.Contains(content, "callNewPaymentGatewayV23") || strings.Contains(content, "callLegacyDB") {
				t.Errorf("release/v2.3 branch content leaked: %s", content)
			}
			searchOut, err := reader.SearchCode(ctx, "ErrGatewayTimeoutV23", "internal/pay", 10)
			if err != nil {
				errs <- err
				return
			}
			if !strings.Contains(searchOut, "internal/pay/gateway.go") {
				t.Errorf("expected ErrGatewayTimeoutV23 found on release/v2.3, got: %s", searchOut)
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent branch read error: %v", err)
	}
}

func TestSecurityAndPreloadedHints(t *testing.T) {
	repoDir := initMultiBranchTestRepo(t)
	mgr := NewManager(config.GitConfig{AutoFetch: false}, nil)
	ctx := context.Background()

	reader, err := mgr.ForGroup(ctx, model.GroupContext{GitLocalPath: repoDir, GitBranch: "release/v2.3"})
	if err != nil {
		t.Fatalf("ForGroup: %v", err)
	}

	// 路径穿越防护
	if _, err := reader.ReadFile(ctx, "../../etc/passwd", 1, 10); err == nil {
		t.Fatalf("expected error for path traversal")
	}
	// Git 参数注入防护
	if _, err := reader.ReadFile(ctx, "--version", 1, 10); err == nil {
		t.Fatalf("expected error for dash-prefixed path")
	}

	// 堆栈预提取测试（模拟容器内绝对路径 /app/internal/pay/gateway.go:4）
	alertText := "[CRITICAL] panic at /app/internal/pay/gateway.go:4 ErrGatewayTimeoutV23"
	preloaded := BuildPreloadedContext(ctx, reader, alertText)
	if !strings.Contains(preloaded, "ErrGatewayTimeoutV23") || !strings.Contains(preloaded, "add new payment gateway") {
		t.Fatalf("expected preloaded snippet and recent commit, got:\n%s", preloaded)
	}

	// LatestCommit 测试
	commit, err := reader.LatestCommit(ctx)
	if err != nil || commit.ShortSHA == "" || !strings.Contains(commit.Subject, "release v2.3") {
		t.Fatalf("unexpected latest commit: %+v, err=%v", commit, err)
	}

	// ListBranches 测试：应返回 main 与 release/v2.3，并识别当前 HEAD 分支为 main
	branches, head, err := mgr.ListBranches(ctx, model.GroupContext{GitLocalPath: repoDir})
	if err != nil {
		t.Fatalf("ListBranches failed: %v", err)
	}
	if head != "main" {
		t.Fatalf("expected head branch main, got %q", head)
	}
	joined := strings.Join(branches, ",")
	if len(branches) < 2 || !strings.Contains(joined, "main") || !strings.Contains(joined, "release/v2.3") {
		t.Fatalf("expected main and release/v2.3 in branches, got %v", branches)
	}
}
