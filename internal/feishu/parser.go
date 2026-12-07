package feishu

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"feishu-alert-bot/internal/model"
)

var (
	reMentionPlaceholder = regexp.MustCompile(`@_user_\d+`)
	reInlineBranchTag    = regexp.MustCompile(`(?i)\[branch=([^\[\]\s]+)\]`)
	reInlineNotifyTag    = regexp.MustCompile(`(?i)\[notify=([^\[\]]+)\]`)
)

// InlineAlertMeta 表示从告警消息文本中提取的内嵌元信息标签（如 [branch=dev/tw_dev] [notify=a@b.com]）。
type InlineAlertMeta struct {
	Branch        string
	NotifyTargets []string
}

// ExtractInlineMeta 从消息文本中提取可选的 [branch=xxx] 与 [notify=id1,id2] 内嵌标签，
// 便于通过飞书自定义机器人中转时按消息动态指定分析分支与额外通知对象。
func ExtractInlineMeta(text string) InlineAlertMeta {
	var meta InlineAlertMeta
	if m := reInlineBranchTag.FindStringSubmatch(text); len(m) == 2 {
		branch := strings.TrimSpace(m[1])
		if branch != "" && !strings.HasPrefix(branch, "-") && !strings.Contains(branch, "..") {
			meta.Branch = branch
		}
	}

	seen := make(map[string]struct{})
	for _, m := range reInlineNotifyTag.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		for _, part := range strings.FieldsFunc(m[1], func(r rune) bool {
			return r == ',' || r == '，' || r == ';' || r == '；' || unicode.IsSpace(r)
		}) {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			meta.NotifyTargets = append(meta.NotifyTargets, id)
		}
	}
	return meta
}

// ParseReceiveEvent 将飞书 im.message.receive_v1 事件解析为标准化 IncomingMessage。
func ParseReceiveEvent(event *larkim.P2MessageReceiveV1, botOpenID string) *model.IncomingMessage {
	if event == nil || event.Event == nil || event.Event.Message == nil {
		return nil
	}

	msg := event.Event.Message
	incoming := &model.IncomingMessage{
		MessageID:  derefStr(msg.MessageId),
		ParentID:   derefStr(msg.ParentId),
		ChatID:     derefStr(msg.ChatId),
		ChatType:   derefStr(msg.ChatType),
		MsgType:    derefStr(msg.MessageType),
		RawContent: derefStr(msg.Content),
		ReceivedAt: time.Now(),
	}

	if event.EventV2Base != nil && event.EventV2Base.Header != nil {
		incoming.EventID = event.EventV2Base.Header.EventID
	}
	if event.Event.Sender != nil {
		incoming.SenderType = derefStr(event.Event.Sender.SenderType)
		if event.Event.Sender.SenderId != nil {
			incoming.SenderID = derefStr(event.Event.Sender.SenderId.OpenId)
		}
	}

	incoming.IsMentioned = isBotMentioned(msg.Mentions, botOpenID)
	incoming.PlainText = ExtractPlainText(incoming.MsgType, incoming.RawContent, msg.Mentions)
	incoming.Command, incoming.CommandArgs = ParseCommand(incoming.PlainText, incoming.IsMentioned, incoming.ChatType)
	return incoming
}

func isBotMentioned(mentions []*larkim.MentionEvent, botOpenID string) bool {
	if len(mentions) == 0 {
		return false
	}
	for _, m := range mentions {
		if m == nil || m.Id == nil {
			continue
		}
		if botOpenID != "" && derefStr(m.Id.OpenId) == botOpenID {
			return true
		}
	}
	return false
}

// ExtractPlainText 支持从飞书 text / post / interactive 卡片消息中抽取可读纯文本。
func ExtractPlainText(msgType, rawContent string, mentions []*larkim.MentionEvent) string {
	rawContent = strings.TrimSpace(rawContent)
	if rawContent == "" {
		return ""
	}

	var text string
	switch msgType {
	case "text":
		text = extractTextMessage(rawContent)
	case "post":
		text = extractPostMessage(rawContent)
	case "interactive", "card":
		text = extractInteractiveCard(rawContent)
	default:
		return ""
	}

	// 清理飞书 @ 占位符（如 @_user_1）
	for _, m := range mentions {
		if m != nil && m.Key != nil && *m.Key != "" {
			text = strings.ReplaceAll(text, *m.Key, "")
		}
	}
	text = reMentionPlaceholder.ReplaceAllString(text, "")
	return normalizeBlankLines(text)
}

func extractTextMessage(raw string) string {
	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return raw
	}
	return payload.Text
}

func extractPostMessage(raw string) string {
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return ""
	}

	// 兼容直接扁平结构 {"title": "...", "content": [...]} 与多语言包装 {"zh_cn": {...}}
	body := data
	if _, hasContent := data["content"]; !hasContent {
		for _, langKey := range []string{"zh_cn", "en_us", "ja_jp"} {
			if sub, ok := data[langKey].(map[string]any); ok {
				body = sub
				break
			}
		}
	}

	var lines []string
	if title, ok := body["title"].(string); ok && strings.TrimSpace(title) != "" {
		lines = append(lines, strings.TrimSpace(title))
	}

	if paragraphs, ok := body["content"].([]any); ok {
		for _, p := range paragraphs {
			elems, ok := p.([]any)
			if !ok {
				continue
			}
			var lineParts []string
			for _, elem := range elems {
				m, ok := elem.(map[string]any)
				if !ok {
					continue
				}
				tag, _ := m["tag"].(string)
				switch tag {
				case "text", "a", "code_block":
					if t, ok := m["text"].(string); ok && t != "" {
						lineParts = append(lineParts, t)
					} else if c, ok := m["content"].(string); ok && c != "" {
						lineParts = append(lineParts, c)
					}
				case "md":
					if t, ok := m["text"].(string); ok && t != "" {
						lineParts = append(lineParts, t)
					}
				}
			}
			if line := strings.TrimSpace(strings.Join(lineParts, "")); line != "" {
				lines = append(lines, line)
			}
		}
	}
	return strings.Join(lines, "\n")
}

// extractInteractiveCard 递归提取飞书交互式告警卡片中的标题、正文、Markdown 与字段文本（兼容 Schema 1.0 & 2.0）。
func extractInteractiveCard(raw string) string {
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return ""
	}
	var lines []string
	walkCardJSON(root, &lines)
	return strings.Join(lines, "\n")
}

func walkCardJSON(node any, out *[]string) {
	switch v := node.(type) {
	case map[string]any:
		// 优先提取 header / title，再提取正文内容，保证输出符合阅读顺序
		if header, ok := v["header"]; ok {
			walkCardJSON(header, out)
		}
		if title, ok := v["title"]; ok {
			switch tv := title.(type) {
			case string:
				appendNonEmpty(out, tv)
			default:
				walkCardJSON(tv, out)
			}
		}
		if text, ok := v["text"]; ok {
			switch tv := text.(type) {
			case string:
				appendNonEmpty(out, tv)
			default:
				walkCardJSON(tv, out)
			}
		}
		if content, ok := v["content"]; ok {
			switch cv := content.(type) {
			case string:
				appendNonEmpty(out, cv)
			default:
				walkCardJSON(cv, out)
			}
		}
		if md, ok := v["markdown"].(string); ok {
			appendNonEmpty(out, md)
		}
		// 遍历常见嵌套容器字段
		for _, key := range []string{"body", "elements", "fields", "columns", "extra", "i18n_elements"} {
			if child, ok := v[key]; ok {
				walkCardJSON(child, out)
			}
		}
	case []any:
		for _, item := range v {
			walkCardJSON(item, out)
		}
	}
}

func appendNonEmpty(out *[]string, s string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	// 避免相邻重复文本
	if len(*out) > 0 && (*out)[len(*out)-1] == s {
		return
	}
	*out = append(*out, s)
}

// ParseCommand 识别内置命令及参数（如 /help、/info、/set key1=value1 key2=value2、/save）。
// 群聊中仅在 @机器人 时生效，单聊中直接生效。
func ParseCommand(plainText string, isMentioned bool, chatType string) (cmd string, args string) {
	if !isMentioned && chatType != "p2p" {
		return "", ""
	}
	trimmed := strings.TrimSpace(plainText)
	if trimmed == "" {
		return "", ""
	}

	// 取首个空白分隔的词作为命令，其余内容作为参数
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", ""
	}
	rawCmd := strings.ToLower(fields[0])
	rest := strings.TrimSpace(trimmed[len(fields[0]):])

	switch rawCmd {
	case "/help", "help", "/?":
		if rest == "" {
			return "/help", ""
		}
	case "/info", "/chatid", "info", "chatid":
		if rest == "" {
			return "/info", ""
		}
	case "/set", "set":
		return "/set", rest
	case "/save", "save":
		return "/save", rest
	}
	return "", ""
}

// KeyValue 表示 /set 命令解析出的单个键值对。
type KeyValue struct {
	Key   string
	Value string
}

// ParseKeyValueArgs 解析 "key1=value1 key2=\"value with space\"" 形式的参数列表。
func ParseKeyValueArgs(raw string) ([]KeyValue, error) {
	tokens, err := splitShellLikeTokens(raw)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, fmt.Errorf("请提供至少一个 key=value 参数")
	}

	pairs := make([]KeyValue, 0, len(tokens))
	for _, tok := range tokens {
		eqIdx := strings.IndexByte(tok, '=')
		if eqIdx <= 0 {
			return nil, fmt.Errorf("参数 %q 缺少 '=' 或键名为空，请使用 key=value 格式", tok)
		}
		key := strings.ToLower(strings.TrimSpace(tok[:eqIdx]))
		val := strings.TrimSpace(tok[eqIdx+1:])
		if key == "" {
			return nil, fmt.Errorf("参数 %q 的键名不能为空", tok)
		}
		pairs = append(pairs, KeyValue{Key: key, Value: val})
	}
	return pairs, nil
}

// splitShellLikeTokens 按空白切分参数，同时保留双引号或单引号包裹的含空格值（如 extra_prompt="foo bar"）。
func splitShellLikeTokens(input string) ([]string, error) {
	var (
		tokens  []string
		cur     strings.Builder
		inQuote rune
		escaped bool
		hasChar bool
	)

	flush := func() {
		if hasChar {
			tokens = append(tokens, cur.String())
			cur.Reset()
			hasChar = false
		}
	}

	for _, r := range input {
		if escaped {
			cur.WriteRune(r)
			hasChar = true
			escaped = false
			continue
		}

		if inQuote != 0 {
			if r == '\\' && inQuote == '"' {
				escaped = true
				continue
			}
			if r == inQuote {
				inQuote = 0
				hasChar = true
				continue
			}
			cur.WriteRune(r)
			hasChar = true
			continue
		}

		switch {
		case unicode.IsSpace(r):
			flush()
		case r == '"' || r == '\'':
			inQuote = r
			hasChar = true
		default:
			cur.WriteRune(r)
			hasChar = true
		}
	}

	if escaped {
		cur.WriteByte('\\')
		hasChar = true
	}
	if inQuote != 0 {
		return nil, fmt.Errorf("参数中存在未闭合的引号 %q", inQuote)
	}
	flush()
	return tokens, nil
}

func normalizeBlankLines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	rawLines := strings.Split(s, "\n")
	var out []string
	prevBlank := false
	for _, line := range rawLines {
		t := strings.TrimSpace(line)
		if t == "" {
			if !prevBlank && len(out) > 0 {
				out = append(out, "")
				prevBlank = true
			}
			continue
		}
		out = append(out, t)
		prevBlank = false
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
