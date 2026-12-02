package dedup

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"sync"
	"time"

	"feishu-alert-bot/internal/config"
)

var (
	reISO8601   = regexp.MustCompile(`(?i)\d{4}-\d{2}-\d{2}[t ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:z|[+-]\d{2}:?\d{2})?`)
	reUUID      = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	reLongNum   = regexp.MustCompile(`\b\d{4,}\b`)
	reDuration  = regexp.MustCompile(`\b\d+(?:\.\d+)?\s*(?:ms|s|m|h|µs|us|ns)\b`)
	reMultiWS   = regexp.MustCompile(`\s+`)
)

// Deduplicator 提供双层去重：
// 1. MessageID 幂等去重（防止飞书事件重推）。
// 2. (ChatID + GitBranch + NormalizedAlert) 告警指纹时间窗口抑制（防止告警风暴，且不同群/分支彼此隔离）。
type Deduplicator struct {
	cfg   config.DedupConfig
	nowFn func() time.Time

	mu        sync.Mutex
	messages  map[string]time.Time
	alerts    map[string]time.Time
	stopCh    chan struct{}
	closeOnce sync.Once
}

// NewDeduplicator 创建去重器并启动后台定期过期清理协程。
func NewDeduplicator(cfg config.DedupConfig) *Deduplicator {
	if cfg.MessageTTL <= 0 {
		cfg.MessageTTL = 10 * time.Minute
	}
	if cfg.CleanupInterval <= 0 {
		cfg.CleanupInterval = 1 * time.Minute
	}
	d := &Deduplicator{
		cfg:      cfg,
		nowFn:    time.Now,
		messages: make(map[string]time.Time),
		alerts:   make(map[string]time.Time),
		stopCh:   make(chan struct{}),
	}
	go d.cleanupLoop()
	return d
}

// MarkMessage 对 messageID 执行幂等登记；首次返回 true，窗口内重复返回 false。
func (d *Deduplicator) MarkMessage(messageID string) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return true
	}

	now := d.nowFn()
	d.mu.Lock()
	defer d.mu.Unlock()

	if exp, ok := d.messages[messageID]; ok && now.Before(exp) {
		return false
	}
	d.messages[messageID] = now.Add(d.cfg.MessageTTL)
	return true
}

// AllowAlert 判断同群同分支的相似告警是否允许触发 AI 分析；若被窗口抑制则返回 false。
func (d *Deduplicator) AllowAlert(chatID, gitBranch, plainText string, isMentioned bool) bool {
	if d.cfg.AlertWindow <= 0 {
		return true
	}
	if d.cfg.BypassOnMention && isMentioned {
		return true
	}

	fp := alertFingerprint(chatID, gitBranch, plainText)
	now := d.nowFn()

	d.mu.Lock()
	defer d.mu.Unlock()

	if exp, ok := d.alerts[fp]; ok && now.Before(exp) {
		return false
	}
	d.alerts[fp] = now.Add(d.cfg.AlertWindow)
	return true
}

// Close 停止后台清理协程。
func (d *Deduplicator) Close() {
	d.closeOnce.Do(func() {
		close(d.stopCh)
	})
}

func (d *Deduplicator) cleanupLoop() {
	ticker := time.NewTicker(d.cfg.CleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.purgeExpired()
		}
	}
}

func (d *Deduplicator) purgeExpired() {
	now := d.nowFn()
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, exp := range d.messages {
		if !now.Before(exp) {
			delete(d.messages, k)
		}
	}
	for k, exp := range d.alerts {
		if !now.Before(exp) {
			delete(d.alerts, k)
		}
	}
}

func alertFingerprint(chatID, gitBranch, text string) string {
	norm := strings.ToLower(strings.TrimSpace(text))
	norm = reISO8601.ReplaceAllString(norm, "<ts>")
	norm = reUUID.ReplaceAllString(norm, "<uuid>")
	norm = reDuration.ReplaceAllString(norm, "<dur>")
	norm = reLongNum.ReplaceAllString(norm, "<num>")
	norm = reMultiWS.ReplaceAllString(norm, " ")

	sum := sha256.Sum256([]byte(chatID + "\x00" + gitBranch + "\x00" + norm))
	return hex.EncodeToString(sum[:])
}
