package filter

import (
	"fmt"
	"regexp"
	"strings"

	"feishu-alert-bot/internal/config"
	"feishu-alert-bot/internal/model"
)

// Engine 负责判断接收到的飞书消息是否应触发 AI 告警分析。
type Engine struct {
	cfg           config.FilterConfig
	botOpenID     string
	lowerKeywords []string
	regexes       []*regexp.Regexp
}

// NewEngine 构建过滤规则引擎并预编译正则表达式。
func NewEngine(cfg config.FilterConfig, botOpenID string) (*Engine, error) {
	lowerKW := make([]string, 0, len(cfg.AlertKeywords))
	for _, kw := range cfg.AlertKeywords {
		if t := strings.TrimSpace(kw); t != "" {
			lowerKW = append(lowerKW, strings.ToLower(t))
		}
	}

	regexes := make([]*regexp.Regexp, 0, len(cfg.AlertRegexes))
	for _, expr := range cfg.AlertRegexes {
		expr = strings.TrimSpace(expr)
		if expr == "" {
			continue
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("编译告警正则 %q 失败: %w", expr, err)
		}
		regexes = append(regexes, re)
	}

	return &Engine{
		cfg:           cfg,
		botOpenID:     botOpenID,
		lowerKeywords: lowerKW,
		regexes:       regexes,
	}, nil
}

// ShouldProcess 返回该消息是否满足告警分析条件，以及不满足时的跳过原因。
func (e *Engine) ShouldProcess(msg *model.IncomingMessage, group model.GroupContext) (bool, string) {
	if msg == nil {
		return false, "nil_message"
	}
	// 严格过滤本机器人自身发送的消息，防止自触发无限循环
	if e.botOpenID != "" && msg.SenderID == e.botOpenID {
		return false, "self_message"
	}
	text := strings.TrimSpace(msg.PlainText)
	if text == "" {
		return false, "empty_text"
	}

	if msg.ChatType == "p2p" {
		if !e.cfg.AllowP2P {
			return false, "p2p_disabled"
		}
		return true, "p2p"
	}

	// 群内明确 @机器人 时直接触发
	if msg.IsMentioned {
		return true, "mentioned"
	}

	// 仅 @触发模式
	if group.TriggerMode == config.TriggerModeMentionOnly {
		return false, "mention_only"
	}

	// auto 模式：非 @消息需满足最小长度并命中关键词或正则
	if len([]rune(text)) < e.cfg.MinAutoTextLength {
		return false, "text_too_short"
	}

	if ok, reason := e.matchAlertContent(text); ok {
		return true, reason
	}
	return false, "not_alert"
}

// IsAlertText 判断一段文本是否符合告警内容特征（满足最小长度且命中关键词或正则）。
func (e *Engine) IsAlertText(text string) bool {
	text = strings.TrimSpace(text)
	if len([]rune(text)) < e.cfg.MinAutoTextLength {
		return false
	}
	ok, _ := e.matchAlertContent(text)
	return ok
}

func (e *Engine) matchAlertContent(text string) (bool, string) {
	lowerText := strings.ToLower(text)
	for _, kw := range e.lowerKeywords {
		if strings.Contains(lowerText, kw) {
			return true, "keyword_matched"
		}
	}
	for _, re := range e.regexes {
		if re.MatchString(text) {
			return true, "regex_matched"
		}
	}
	return false, ""
}
