package logwatcher

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConfigLoadAndInheritance(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "logwatcher.yaml")
	yamlContent := `
defaults:
  webhook_url: "http://127.0.0.1:8088/api/v1/webhook/diagnose"
  filter_mode: "blacklist"
  blacklist: [-214, -215]
  notify_users: ["default@example.com"]
  cooldown_seconds: 60
targets:
  - name: "twstable"
    path: "/data/twstable/gamesvr.log."
    git_branch: "release/tw_stable"
  - name: "twdev"
    path: "/data/twdev/gamesvr.log."
    git_branch: "dev/tw_dev"
    filter_mode: "whitelist"
    whitelist: [-2, -3]
    notify_users: ["dev@example.com"]
    cooldown_seconds: 0
  - name: "disabled-target"
    enabled: false
    path: "/data/disabled/gamesvr.log."
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	targets, err := cfg.ResolveTargets("")
	if err != nil {
		t.Fatalf("ResolveTargets failed: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("expected 2 enabled targets, got %d", len(targets))
	}

	if targets[0].Name != "twstable" || targets[0].FilterMode != FilterModeBlacklist || len(targets[0].NotifyUsers) != 1 || targets[0].NotifyUsers[0] != "default@example.com" {
		t.Fatalf("unexpected twstable target: %+v", targets[0])
	}
	if targets[1].Name != "twdev" || targets[1].FilterMode != FilterModeWhitelist || targets[1].CooldownSeconds != 0 || targets[1].NotifyUsers[0] != "dev@example.com" {
		t.Fatalf("unexpected twdev target: %+v", targets[1])
	}

	onlyDev, err := cfg.ResolveTargets("twdev")
	if err != nil || len(onlyDev) != 1 || onlyDev[0].Name != "twdev" {
		t.Fatalf("expected single filtered target twdev, got %+v err=%v", onlyDev, err)
	}
}

func TestProcessor_FilterModesAndAlwaysIgnored(t *testing.T) {
	// 1. 黑名单模式：0 / -32768 / -65535 / -214 / -215 全部忽略；-1088 / -9999 触发
	pBlack := NewProcessor(ResolvedTarget{
		Name:       "black",
		FilterMode: FilterModeBlacklist,
		Blacklist:  []int{-214, -215},
	})
	for _, code := range []int{0, -32768, -65535, -214, -215} {
		if pBlack.ShouldHandleErrCode(code) {
			t.Fatalf("blacklist mode should ignore %d", code)
		}
	}
	for _, code := range []int{-1088, -9999, -2} {
		if !pBlack.ShouldHandleErrCode(code) {
			t.Fatalf("blacklist mode should handle %d", code)
		}
	}

	// 2. 白名单模式：即使将 0 / -32768 / -65535 写进白名单，依然永久不处理
	pWhite := NewProcessor(ResolvedTarget{
		Name:       "white",
		FilterMode: FilterModeWhitelist,
		Whitelist:  []int{0, -32768, -65535, -2},
	})
	for _, code := range []int{0, -32768, -65535, -1088, -214} {
		if pWhite.ShouldHandleErrCode(code) {
			t.Fatalf("whitelist mode must ignore %d", code)
		}
	}
	if !pWhite.ShouldHandleErrCode(-2) {
		t.Fatalf("whitelist mode should handle -2")
	}
}

func TestProcessor_ANSIAndSameAccountLookbackAndCooldown(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	proc := NewProcessor(ResolvedTarget{
		Name:            "twdev",
		LookbackLines:   10,
		CooldownSeconds: 60,
		FilterMode:      FilterModeBlacklist,
		Blacklist:       []int{-214, -215},
	})
	proc.nowFn = func() time.Time { return now }

	lines := []string{
		"\x1b[32m2026/12/01 21:58:43 DEBUG\x1b[0m protocol.go:402: Dump Recv [0x1100,0x11E2] from 3000002912 *pb.MessageHistoryMessageReq {\"Name\":\"测试\x07\"}",
		"2026/12/01 21:58:43 DEBUG protocol.go:402: Dump Recv [0x9999,0x9999] from 9999999999 *pb.MessageOtherPlayerReq {}",
		"2026/12/01 21:58:43 DEBUG char_controller.go:203: HandleCharMessage(3000002912, 0x11e2) proc message ret:-1088",
		"\x1b[31m2026/12/01 21:58:43 ERROR\x1b[0m protocol.go:400: Dump Send [0x1000,0x1002] to  3000002912 *pb.MessageErrorNoti {\"ErrCode\":-1088,\"Base\":{\"PacketNo\":192}}",
	}

	var got *AlertEvent
	for _, l := range lines {
		ev, _ := proc.ProcessLine(l, "gamesvr.log.20261208-09")
		if ev != nil {
			got = ev
		}
	}
	if got == nil {
		t.Fatalf("expected AlertEvent for ErrCode=-1088")
	}
	if got.ErrCode != -1088 || got.AccountID != "3000002912" || got.RequestName != "pb.MessageHistoryMessageReq" {
		t.Fatalf("unexpected alert meta: %+v", got)
	}
	if strings.Contains(got.Snippet, "\x1b") || strings.Contains(got.Snippet, "\x07") {
		t.Fatalf("expected ANSI and control chars stripped, got: %q", got.Snippet)
	}
	if !strings.HasPrefix(got.Snippet, "2026/12/01 21:58:43 DEBUG protocol.go:402: Dump Recv [0x1100,0x11E2] from 3000002912") {
		t.Fatalf("expected snippet starting from same-account Dump Recv, got:\n%s", got.Snippet)
	}

	// 冷却期内再次出现相同 ErrCode + 请求名应被抑制
	proc.ProcessLine(lines[0], "gamesvr.log.20261208-09")
	ev2, skipped := proc.ProcessLine(lines[3], "gamesvr.log.20261208-09")
	if ev2 != nil || !skipped {
		t.Fatalf("expected second alert suppressed by cooldown, got ev=%v skipped=%v", ev2, skipped)
	}

	// 超过冷却期后：重放完全相同的历史错误行仍会被精确指纹去重拦截（防止日志同步重放）
	now = now.Add(61 * time.Second)
	proc.ProcessLine(lines[0], "gamesvr.log.20261208-09")
	evDup, skippedDup := proc.ProcessLine(lines[3], "gamesvr.log.20261208-09")
	if evDup != nil || !skippedDup {
		t.Fatalf("expected identical historical error line to remain deduplicated after cooldown, got ev=%v skipped=%v", evDup, skippedDup)
	}

	// 超过冷却期后：新的同类错误（不同时间戳/PacketNo）应正常恢复触发
	newRecvLine := "2026/12/01 21:59:44 DEBUG protocol.go:402: Dump Recv [0x1100,0x11E2] from 3000002912 *pb.MessageHistoryMessageReq {}"
	newErrLine := "\x1b[31m2026/12/01 21:59:44 ERROR\x1b[0m protocol.go:400: Dump Send [0x1000,0x1002] to  3000002912 *pb.MessageErrorNoti {\"ErrCode\":-1088,\"Base\":{\"PacketNo\":193}}"
	proc.ProcessLine(newRecvLine, "gamesvr.log.20261208-09")
	ev3, skipped := proc.ProcessLine(newErrLine, "gamesvr.log.20261208-09")
	if ev3 == nil || skipped {
		t.Fatalf("expected new alert after cooldown expired, got ev=%v skipped=%v", ev3, skipped)
	}
}

func TestFindLatestByPrefix_OrderAndIgnoreSuffixes(t *testing.T) {
	dir := t.TempDir()
	baseTime := time.Date(2026, 12, 7, 16, 59, 0, 0, time.UTC)

	files := []struct {
		name string
		mod  time.Time
	}{
		{"gamesvr.log.20261207-16", baseTime},
		{"gamesvr.log.20261207-17", baseTime.Add(time.Hour)},
		{"gamesvr.log.20261207-18", baseTime.Add(2 * time.Hour)},
		{"gamesvr.log.20261207-19", baseTime.Add(2 * time.Hour)}, // 与 -18 同秒，应按文件名倒序选 -19
		{"gamesvr.log.20261207-19.gz", baseTime.Add(3 * time.Hour)},
		{"gamesvr.log.20261207-20.tmp", baseTime.Add(4 * time.Hour)},
	}
	for _, f := range files {
		p := filepath.Join(dir, f.name)
		if err := os.WriteFile(p, []byte("log\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", f.name, err)
		}
		if err := os.Chtimes(p, f.mod, f.mod); err != nil {
			t.Fatalf("chtimes %s: %v", f.name, err)
		}
	}

	latest, err := FindLatestByPrefix(filepath.Join(dir, "gamesvr.log."))
	if err != nil {
		t.Fatalf("FindLatestByPrefix: %v", err)
	}
	if filepath.Base(latest) != "gamesvr.log.20261207-19" {
		t.Fatalf("expected gamesvr.log.20261207-19, got %s", latest)
	}
}

func TestTailTarget_HourlyRotationAndLongLine(t *testing.T) {
	dir := t.TempDir()
	file19 := filepath.Join(dir, "gamesvr.log.20261207-19")
	file20 := filepath.Join(dir, "gamesvr.log.20261207-20")

	// 初始旧内容（不应在启动时重放）
	oldLine := "2026/12/07 19:00:00 DEBUG protocol.go:400: Dump Send to 1001 *pb.MessageErrorNoti {\"ErrCode\":-1900}\n"
	if err := os.WriteFile(file19, []byte(oldLine), 0o600); err != nil {
		t.Fatalf("write file19: %v", err)
	}
	t19 := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(file19, t19, t19)

	target := ResolvedTarget{
		Name:                "twstable",
		Path:                filepath.Join(dir, "gamesvr.log."),
		PrefixMode:          PrefixModeTrue,
		LookbackLines:       10,
		PollInterval:        30 * time.Millisecond,
		RotateCheckInterval: 80 * time.Millisecond,
		FilterMode:          FilterModeBlacklist,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu       sync.Mutex
		events   []*AlertEvent
		switched bool
	)
	proc := NewProcessor(target)

	done := make(chan struct{})
	go func() {
		defer close(done)
		TailTarget(ctx, target, nil,
			func(_, _ string) {
				mu.Lock()
				switched = true
				mu.Unlock()
				proc.ResetWindow()
			},
			func(line, file string) {
				if ev, _ := proc.ProcessLine(line, file); ev != nil {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				}
			},
		)
	}()

	// 等待首次打开并 SeekEnd
	time.Sleep(120 * time.Millisecond)

	// 1. 向 -19 追加一条超长（>80KB）Dump Recv 行 + 一条错误行
	f, err := os.OpenFile(file19, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open file19 append: %v", err)
	}
	bigPayload := strings.Repeat("A", 80*1024)
	_, _ = f.WriteString("2026/12/07 19:15:00 DEBUG protocol.go:402: Dump Recv from 3000002912 *pb.MessageBigReq {\"Data\":\"" + bigPayload + "\"}\n")
	_, _ = f.WriteString("2026/12/07 19:15:00 DEBUG protocol.go:400: Dump Send to  3000002912 *pb.MessageErrorNoti {\"ErrCode\":-1088}\n")
	_ = f.Close()

	// 2. 等待捕获第一条，再模拟整点切出 -20 文件并立即写入首行错误
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 1
	})

	content20 := "2026/12/07 20:00:00 DEBUG protocol.go:402: Dump Recv from 3000008888 *pb.MessagePayReq {}\n" +
		"2026/12/07 20:00:00 DEBUG protocol.go:400: Dump Send to  3000008888 *pb.MessageErrorNoti {\"ErrCode\":-2026}\n"
	if err := os.WriteFile(file20, []byte(content20), 0o600); err != nil {
		t.Fatalf("write file20: %v", err)
	}
	t20 := time.Now().Add(time.Second)
	_ = os.Chtimes(file20, t20, t20)

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 2 && switched
	})

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("expected exactly 2 events (ignoring historical -1900), got %d", len(events))
	}
	if events[0].ErrCode != -1088 || filepath.Base(events[0].LogFile) != "gamesvr.log.20261207-19" || events[0].RequestName != "pb.MessageBigReq" {
		t.Fatalf("unexpected first event: %+v", events[0])
	}
	if events[1].ErrCode != -2026 || filepath.Base(events[1].LogFile) != "gamesvr.log.20261207-20" || events[1].RequestName != "pb.MessagePayReq" {
		t.Fatalf("unexpected second event after hourly rotation: %+v", events[1])
	}
}

func TestTailTarget_InPlaceOverwriteSyncAndTrueTruncate(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gamesvr.log.20261208-11")

	// 启动前已存在的历史日志（含历史错误 -1900，启动 SeekEnd 时不应被诊断）
	initialContent := strings.Repeat("2026/12/08 11:00:00 DEBUG boot.go:10: init padding line for header fingerprint\n", 10) +
		"2026/12/08 11:01:00 DEBUG protocol.go:402: Dump Recv from 1001 *pb.MessageOldReq {}\n" +
		"2026/12/08 11:01:00 ERROR protocol.go:400: Dump Send to 1001 *pb.MessageErrorNoti {\"ErrCode\":-1900,\"Base\":{\"PacketNo\":1}}\n"
	if err := os.WriteFile(logFile, []byte(initialContent), 0o600); err != nil {
		t.Fatalf("write initial log: %v", err)
	}

	target := ResolvedTarget{
		Name:                "twstable",
		Path:                logFile,
		PrefixMode:          PrefixModeFalse,
		LookbackLines:       10,
		CooldownSeconds:     0,
		PollInterval:        25 * time.Millisecond,
		RotateCheckInterval: 500 * time.Millisecond,
		FilterMode:          FilterModeBlacklist,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu     sync.Mutex
		events []*AlertEvent
		lines  []string
	)
	proc := NewProcessor(target)

	done := make(chan struct{})
	go func() {
		defer close(done)
		TailTarget(ctx, target, nil, nil, func(line, file string) {
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
			if ev, _ := proc.ProcessLine(line, file); ev != nil {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			}
		})
	}()

	// 等待首次打开并 SeekEnd
	time.Sleep(100 * time.Millisecond)

	// 1. 第一次增量追加（含错误 -1088）
	delta1 := "2026/12/08 11:02:00 DEBUG protocol.go:402: Dump Recv from 2002 *pb.MessageStep1Req {}\n" +
		"2026/12/08 11:02:00 ERROR protocol.go:400: Dump Send to 2002 *pb.MessageErrorNoti {\"ErrCode\":-1088,\"Base\":{\"PacketNo\":2}}\n"
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("append delta1: %v", err)
	}
	_, _ = f.WriteString(delta1)
	_ = f.Close()

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 1
	})

	// 2. 模拟运维每分钟 scp/cp 原地覆写同步：先清空 -> 写入部分相同头部 -> 写完完整旧内容 + 新增增量 -2026
	syncedContent := initialContent + delta1 +
		"2026/12/08 11:03:00 DEBUG protocol.go:402: Dump Recv from 3003 *pb.MessageStep2Req {}\n" +
		"2026/12/08 11:03:00 ERROR protocol.go:400: Dump Send to 3003 *pb.MessageErrorNoti {\"ErrCode\":-2026,\"Base\":{\"PacketNo\":3}}\n"

	// 2a: 截断为 0 字节，模拟 O_TRUNC 瞬间
	if err := os.Truncate(logFile, 0); err != nil {
		t.Fatalf("truncate to 0: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	// 2b: 先写入前半段相同前缀，模拟慢速同步进行中
	f, err = os.OpenFile(logFile, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open for partial rewrite: %v", err)
	}
	half := len(initialContent) / 2
	_, _ = f.WriteString(syncedContent[:half])
	_ = f.Sync()
	time.Sleep(80 * time.Millisecond)

	// 2c: 写完剩余旧内容 + 新增量
	_, _ = f.WriteString(syncedContent[half:])
	_ = f.Close()

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 2
	})

	// 3. 模拟真正的日志截断（头部内容完全不同），验证仍能从头读取新日志 -3033
	freshContent := "2026/12/08 12:00:00 INFO server restarted fresh log header\n" +
		"2026/12/08 12:00:01 DEBUG protocol.go:402: Dump Recv from 4004 *pb.MessageFreshReq {}\n" +
		"2026/12/08 12:00:01 ERROR protocol.go:400: Dump Send to 4004 *pb.MessageErrorNoti {\"ErrCode\":-3033,\"Base\":{\"PacketNo\":4}}\n"
	if err := os.WriteFile(logFile, []byte(freshContent), 0o600); err != nil {
		t.Fatalf("write fresh content: %v", err)
	}

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 3
	})

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("expected exactly 3 events (-1088, -2026, -3033), got %d: %+v", len(events), events)
	}
	if events[0].ErrCode != -1088 || events[1].ErrCode != -2026 || events[2].ErrCode != -3033 {
		t.Fatalf("unexpected event sequence: %d, %d, %d", events[0].ErrCode, events[1].ErrCode, events[2].ErrCode)
	}
	for _, l := range lines {
		if strings.Contains(l, "\"ErrCode\":-1900") {
			t.Fatalf("historical line -1900 should never have been replayed during in-place sync")
		}
	}
}

func TestTailTarget_RsyncAtomicReplaceAndCheckpointResume(t *testing.T) {
	dir := t.TempDir()
	file11 := filepath.Join(dir, "gamesvr.log.20261208-11")
	file12 := filepath.Join(dir, "gamesvr.log.20261208-12")

	baseContent := "2026/12/08 11:00:00 INFO server boot header line\n" +
		"2026/12/08 11:01:00 DEBUG protocol.go:402: Dump Recv from 1001 *pb.MessageOldReq {}\n" +
		"2026/12/08 11:01:00 ERROR protocol.go:400: Dump Send to 1001 *pb.MessageErrorNoti {\"ErrCode\":-1900,\"Base\":{\"PacketNo\":10}}\n"
	if err := os.WriteFile(file11, []byte(baseContent), 0o600); err != nil {
		t.Fatalf("write file11: %v", err)
	}
	t11 := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(file11, t11, t11)

	target := ResolvedTarget{
		Name:                "twstable",
		Path:                filepath.Join(dir, "gamesvr.log."),
		PrefixMode:          PrefixModeTrue,
		LookbackLines:       10,
		CooldownSeconds:     0,
		PollInterval:        25 * time.Millisecond,
		RotateCheckInterval: 60 * time.Millisecond,
		FilterMode:          FilterModeBlacklist,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu     sync.Mutex
		events []*AlertEvent
		lines  []string
	)
	proc := NewProcessor(target)

	done := make(chan struct{})
	go func() {
		defer close(done)
		TailTarget(ctx, target, nil, func(_, _ string) {
			proc.ResetWindow()
		}, func(line, file string) {
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
			if ev, _ := proc.ProcessLine(line, file); ev != nil {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			}
		})
	}()

	time.Sleep(100 * time.Millisecond)

	// 在 Linux/Unix 上直接测试 rsync 原子 rename 覆盖正在被打开的文件（Windows 下打开句柄不允许覆盖 rename）
	if runtime.GOOS != "windows" {
		tmpFile := filepath.Join(dir, ".gamesvr.log.20261208-11.rsync.tmp")
		synced := baseContent +
			"2026/12/08 11:02:00 DEBUG protocol.go:402: Dump Recv from 2002 *pb.MessageRsyncReq {}\n" +
			"2026/12/08 11:02:00 ERROR protocol.go:400: Dump Send to 2002 *pb.MessageErrorNoti {\"ErrCode\":-1111,\"Base\":{\"PacketNo\":11}}\n"
		if err := os.WriteFile(tmpFile, []byte(synced), 0o600); err != nil {
			t.Fatalf("write tmpFile: %v", err)
		}
		if err := os.Rename(tmpFile, file11); err != nil {
			t.Fatalf("atomic rename over open file11: %v", err)
		}
		baseContent = synced

		waitFor(t, 2*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(events) >= 1
		})
	}

	// 全平台通用：切到 -12 后，对已关闭句柄的 -11 做原子 rename 同步（同头部 + 尾部新增 -2222），再切回 -11 验证检查点续读
	content12 := "2026/12/08 12:00:00 DEBUG protocol.go:402: Dump Recv from 3003 *pb.MessageHour12Req {}\n" +
		"2026/12/08 12:00:00 ERROR protocol.go:400: Dump Send to 3003 *pb.MessageErrorNoti {\"ErrCode\":-1212,\"Base\":{\"PacketNo\":12}}\n"
	if err := os.WriteFile(file12, []byte(content12), 0o600); err != nil {
		t.Fatalf("write file12: %v", err)
	}
	t12 := time.Now().Add(time.Second)
	_ = os.Chtimes(file12, t12, t12)

	wantAfter12 := 1
	if runtime.GOOS != "windows" {
		wantAfter12 = 2
	}
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= wantAfter12
	})

	// 此时 file11 句柄已关闭，执行原子替换并把 mtime 设为更新以触发切回 file11
	tmpFile11 := filepath.Join(dir, ".gamesvr.log.20261208-11.tmp")
	syncedAgain := baseContent +
		"2026/12/08 11:59:59 DEBUG protocol.go:402: Dump Recv from 4004 *pb.MessageLateSyncReq {}\n" +
		"2026/12/08 11:59:59 ERROR protocol.go:400: Dump Send to 4004 *pb.MessageErrorNoti {\"ErrCode\":-2222,\"Base\":{\"PacketNo\":13}}\n"
	if err := os.WriteFile(tmpFile11, []byte(syncedAgain), 0o600); err != nil {
		t.Fatalf("write tmpFile11: %v", err)
	}
	if err := os.Rename(tmpFile11, file11); err != nil {
		t.Fatalf("rename tmpFile11 -> file11: %v", err)
	}
	t11New := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(file11, t11New, t11New)

	wantFinal := wantAfter12 + 1
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= wantFinal
	})

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(events) != wantFinal {
		t.Fatalf("expected %d events without duplicates, got %d: %+v", wantFinal, len(events), events)
	}
	for _, l := range lines {
		if strings.Contains(l, "\"ErrCode\":-1900") {
			t.Fatalf("historical line -1900 should never have been replayed across atomic replace")
		}
	}
	if events[len(events)-1].ErrCode != -2222 {
		t.Fatalf("expected last event -2222, got %+v", events[len(events)-1])
	}
}

func TestRunner_MultiTargetConcurrentAndFeishuSign(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "svcA")
	dirB := filepath.Join(t.TempDir(), "svcB")
	_ = os.MkdirAll(dirA, 0o755)
	_ = os.MkdirAll(dirB, 0o755)

	logA := filepath.Join(dirA, "gamesvr.log.20261208-08")
	logB := filepath.Join(dirB, "gamesvr.log.20261208-08")

	sampleA := "2026/12/08 08:00:00 DEBUG protocol.go:402: Dump Recv from 111 *pb.MessageAReq {}\n" +
		"2026/12/08 08:00:00 DEBUG protocol.go:400: Dump Send to 111 *pb.MessageErrorNoti {\"ErrCode\":-1001}\n"
	sampleB := "2026/12/08 08:00:00 DEBUG protocol.go:402: Dump Recv from 222 *pb.MessageBReq {}\n" +
		"2026/12/08 08:00:00 DEBUG protocol.go:400: Dump Send to 222 *pb.MessageErrorNoti {\"ErrCode\":-2002}\n"
	_ = os.WriteFile(logA, []byte(sampleA), 0o600)
	_ = os.WriteFile(logB, []byte(sampleB), 0o600)

	var (
		mu         sync.Mutex
		botReqs    []botWebhookPayload
		feishuReqs []feishuWebhookPayload
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/open-apis/bot/v2/hook/") {
			var p feishuWebhookPayload
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			feishuReqs = append(feishuReqs, p)
			_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
			return
		}
		var p botWebhookPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		botReqs = append(botReqs, p)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Defaults.CooldownSeconds = 0
	cfg.Targets = []TargetConfig{
		{
			Name:        "twstable",
			Path:        filepath.Join(dirA, "gamesvr.log."),
			GitBranch:   "release/tw_stable",
			WebhookURL:  srv.URL + "/api/v1/webhook/diagnose",
			NotifyUsers: &[]string{"ops@example.com"},
		},
		{
			Name:                "twdev",
			Path:                filepath.Join(dirB, "gamesvr.log."),
			GitBranch:           "dev/tw_dev",
			WebhookURL:          srv.URL + "/open-apis/bot/v2/hook/demo-id",
			FeishuWebhookSecret: "secret-key-xyz",
			NotifyUsers:         &[]string{"dev@example.com"},
		},
	}

	runner := NewRunner(cfg, RunOptions{Replay: true})
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Runner.Run(replay) failed: %v", err)
	}

	if len(botReqs) != 1 || botReqs[0].Branch != "release/tw_stable" || len(botReqs[0].NotifyUsers) != 1 || botReqs[0].NotifyUsers[0] != "ops@example.com" {
		t.Fatalf("unexpected bot webhook requests: %+v", botReqs)
	}
	if len(feishuReqs) != 1 || feishuReqs[0].MsgType != "text" || !strings.Contains(feishuReqs[0].Content.Text, "[branch=dev/tw_dev]") || !strings.Contains(feishuReqs[0].Content.Text, "[notify=dev@example.com]") {
		t.Fatalf("unexpected feishu webhook requests: %+v", feishuReqs)
	}
	// 校验飞书签名严格符合官方规范
	var ts int64
	if _, err := json.Number(feishuReqs[0].Timestamp).Int64(); err != nil {
		t.Fatalf("invalid timestamp: %q", feishuReqs[0].Timestamp)
	} else {
		ts, _ = json.Number(feishuReqs[0].Timestamp).Int64()
	}
	if expected := GenFeishuSign(ts, "secret-key-xyz"); feishuReqs[0].Sign != expected {
		t.Fatalf("feishu sign mismatch: got %q want %q", feishuReqs[0].Sign, expected)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}
