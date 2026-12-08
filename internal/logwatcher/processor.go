package logwatcher

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxSeenErrorLines = 10000 // 有界已处理错误行指纹容量，防止极端重放导致同一条错误被重复诊断

// AlwaysIgnoredErrCodes 定义永久忽略的错误码：不论白名单还是黑名单模式，一律绝不处理。
var AlwaysIgnoredErrCodes = map[int]struct{}{
	0:      {},
	-32768: {},
	-65535: {},
}

var (
	reANSI       = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	reErrCode    = regexp.MustCompile(`"ErrCode"\s*:\s*(-?\d+)`)
	reAccountID  = regexp.MustCompile(`to\s+(\d+)\s+\*?pb\.MessageErrorNoti`)
	reProtoName  = regexp.MustCompile(`\*?(pb\.[A-Za-z0-9_]+)`)
)

// AlertEvent 表示单次命中的异常错误码告警事件。
type AlertEvent struct {
	TargetName  string
	LogFile     string
	ErrCode     int
	AccountID   string
	RequestName string
	Snippet     string
	Timestamp   time.Time
}

// Processor 负责单目标的 ANSI 清理、滑动窗口缓存、错误码过滤、Dump Recv 抓取、精确行去重与冷却去重。
type Processor struct {
	target     ResolvedTarget
	blacklist  map[int]struct{}
	whitelist  map[int]struct{}
	buffer     []string
	lastSentAt map[string]time.Time
	seenLines  map[[32]byte]struct{}
	seenOrder  [][32]byte
	nowFn      func() time.Time
}

// NewProcessor 为单个监控目标创建独立行处理器（无跨目标共享状态，天然并发安全）。
func NewProcessor(target ResolvedTarget) *Processor {
	bl := make(map[int]struct{}, len(target.Blacklist))
	for _, c := range target.Blacklist {
		bl[c] = struct{}{}
	}
	wl := make(map[int]struct{}, len(target.Whitelist))
	for _, c := range target.Whitelist {
		wl[c] = struct{}{}
	}
	return &Processor{
		target:     target,
		blacklist:  bl,
		whitelist:  wl,
		buffer:     make([]string, 0, target.LookbackLines+1),
		lastSentAt: make(map[string]time.Time),
		seenLines:  make(map[[32]byte]struct{}),
		nowFn:      time.Now,
	}
}

// ResetWindow 在切换到新的整点日志文件时清空上下文滑动窗口（保留冷却去重表防跨小时重复刷屏）。
func (p *Processor) ResetWindow() {
	p.buffer = p.buffer[:0]
}

// StripANSI 清理日志中的 ANSI 终端颜色转义序列、残余 ESC 控制符与 Windows CR。
func StripANSI(line string) string {
	line = strings.TrimRight(line, "\r\n")
	if strings.ContainsRune(line, '\x1b') {
		line = reANSI.ReplaceAllString(line, "")
		line = strings.ReplaceAll(line, "\x1b", "")
	}
	return stripControlChars(line)
}

func stripControlChars(s string) string {
	// 快速检查是否包含除 \t 外的 ASCII 控制字符 (0x00-0x1F)
	hasCtrl := false
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 && s[i] != '\t' {
			hasCtrl = true
			break
		}
	}
	if !hasCtrl {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 && s[i] != '\t' {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ShouldHandleErrCode 判断错误码是否应当触发告警：
// 1. 0 / -32768 / -65535 永久忽略（优先级最高，无论黑白名单均不处理）
// 2. whitelist 模式：仅在白名单内触发
// 3. blacklist 模式：不在黑名单内触发
func (p *Processor) ShouldHandleErrCode(code int) bool {
	if _, ignored := AlwaysIgnoredErrCodes[code]; ignored {
		return false
	}
	if p.target.FilterMode == FilterModeWhitelist {
		_, ok := p.whitelist[code]
		return ok
	}
	_, blocked := p.blacklist[code]
	return !blocked
}

// ProcessLine 处理单行日志。若命中异常错误码且未处于冷却期，返回 AlertEvent 与 true；
// 第二个返回值 skippedByCooldown 表示是否因冷却窗口被抑制。
func (p *Processor) ProcessLine(rawLine, currentFile string) (event *AlertEvent, skippedByCooldown bool) {
	line := StripANSI(rawLine)
	defer p.pushBuffer(line)

	if !strings.Contains(line, "Dump Send") || !strings.Contains(line, "pb.MessageErrorNoti") {
		return nil, false
	}

	errCode := 0
	if m := reErrCode.FindStringSubmatch(line); len(m) == 2 {
		if parsed, err := strconv.Atoi(m[1]); err == nil {
			errCode = parsed
		}
	}

	if !p.ShouldHandleErrCode(errCode) {
		return nil, false
	}

	// 第二道防线：精确错误行指纹去重（同一条含时间戳/PacketNo 的历史错误行永不重复诊断）
	lineHash := sha256.Sum256([]byte(line))
	if _, alreadySeen := p.seenLines[lineHash]; alreadySeen {
		return nil, true
	}
	p.markLineSeen(lineHash)

	accountID := ""
	if m := reAccountID.FindStringSubmatch(line); len(m) == 2 {
		accountID = m[1]
	}

	// 在当前行之前最多 LookbackLines 行中，从后往前优先查找同账号的 Dump Recv，其次任意最近 Dump Recv
	bufLen := len(p.buffer)
	startIdx := 0
	sameAccIdx := -1
	anyRecvIdx := -1
	sameAccPattern := ""
	if accountID != "" {
		sameAccPattern = "from " + accountID
	}

	for i := bufLen - 1; i >= 0; i-- {
		if strings.Contains(p.buffer[i], "Dump Recv") {
			if anyRecvIdx == -1 {
				anyRecvIdx = i
			}
			if sameAccPattern != "" && strings.Contains(p.buffer[i], sameAccPattern) {
				sameAccIdx = i
				break
			}
		}
	}

	switch {
	case sameAccIdx >= 0:
		startIdx = sameAccIdx
	case anyRecvIdx >= 0:
		startIdx = anyRecvIdx
	default:
		startIdx = 0
	}

	var b strings.Builder
	for i := startIdx; i < bufLen; i++ {
		b.WriteString(p.buffer[i])
		b.WriteByte('\n')
	}
	b.WriteString(line)

	reqName := "unknown"
	if startIdx < bufLen {
		if m := reProtoName.FindStringSubmatch(p.buffer[startIdx]); len(m) == 2 {
			reqName = m[1]
		}
	}

	now := p.nowFn()
	if p.target.CooldownSeconds > 0 {
		cooldownKey := fmt.Sprintf("%d:%s", errCode, reqName)
		if last, ok := p.lastSentAt[cooldownKey]; ok && now.Sub(last) < time.Duration(p.target.CooldownSeconds)*time.Second {
			return nil, true
		}
		p.lastSentAt[cooldownKey] = now
	}

	return &AlertEvent{
		TargetName:  p.target.Name,
		LogFile:     currentFile,
		ErrCode:     errCode,
		AccountID:   accountID,
		RequestName: reqName,
		Snippet:     b.String(),
		Timestamp:   now,
	}, false
}

func (p *Processor) markLineSeen(h [32]byte) {
	if _, exists := p.seenLines[h]; exists {
		return
	}
	p.seenLines[h] = struct{}{}
	p.seenOrder = append(p.seenOrder, h)
	if len(p.seenOrder) > maxSeenErrorLines {
		oldest := p.seenOrder[0]
		p.seenOrder = p.seenOrder[1:]
		delete(p.seenLines, oldest)
	}
}

func (p *Processor) pushBuffer(line string) {
	if p.target.LookbackLines <= 0 {
		p.buffer = p.buffer[:0]
		return
	}
	if len(p.buffer) >= p.target.LookbackLines {
		copy(p.buffer, p.buffer[1:])
		p.buffer[len(p.buffer)-1] = line
		return
	}
	p.buffer = append(p.buffer, line)
}
