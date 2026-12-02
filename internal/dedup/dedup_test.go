package dedup

import (
	"testing"
	"time"

	"feishu-alert-bot/internal/config"
)

func TestDeduplicator_MessageAndCrossBranchAlert(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	d := NewDeduplicator(config.DedupConfig{
		MessageTTL:      10 * time.Minute,
		AlertWindow:     5 * time.Minute,
		BypassOnMention: true,
		CleanupInterval: time.Hour,
	})
	defer d.Close()
	d.nowFn = func() time.Time { return now }

	// 1. MessageID 幂等去重
	if !d.MarkMessage("om_1") {
		t.Fatalf("first om_1 should pass")
	}
	if d.MarkMessage("om_1") {
		t.Fatalf("duplicate om_1 should be rejected")
	}

	// 2. 同群同分支、仅时间戳/traceID 不同的告警应被抑制
	alert1 := "[CRITICAL] 2026-12-01T12:00:01Z trace=550e8400-e29b-41d4-a716-446655440000 latency=512ms db timeout"
	alert2 := "[CRITICAL] 2026-12-01T12:01:15Z trace=123e4567-e89b-12d3-a456-426614174000 latency=688ms db timeout"
	if !d.AllowAlert("oc_prod", "main", alert1, false) {
		t.Fatalf("first alert should pass")
	}
	if d.AllowAlert("oc_prod", "main", alert2, false) {
		t.Fatalf("similar alert within window should be suppressed")
	}

	// 3. 不同群或不同分支的相同告警不应互相抑制
	if !d.AllowAlert("oc_release", "release/v2.3", alert2, false) {
		t.Fatalf("different group/branch should not be suppressed")
	}

	// 4. 人工 @机器人 允许绕过告警指纹去重
	if !d.AllowAlert("oc_prod", "main", alert2, true) {
		t.Fatalf("mentioned alert should bypass alert window")
	}

	// 5. 超过时间窗口后允许再次分析
	now = now.Add(6 * time.Minute)
	if !d.AllowAlert("oc_prod", "main", alert2, false) {
		t.Fatalf("alert after window expiry should pass")
	}
}
