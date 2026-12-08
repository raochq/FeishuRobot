package logwatcher

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Notifier 负责将命中的日志告警事件推送至本应用 Webhook（bot 模式）或飞书自定义机器人（feishu 模式）。
type Notifier struct {
	dryRun     bool
	out        io.Writer
	httpClient *http.Client
	nowFn      func() time.Time
}

// NewNotifier 创建 Webhook 推送器。
func NewNotifier(dryRun bool, out io.Writer) *Notifier {
	return &Notifier{
		dryRun: dryRun,
		out:    out,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		nowFn: time.Now,
	}
}

type botWebhookPayload struct {
	Branch      string   `json:"branch,omitempty"`
	Message     string   `json:"message"`
	Environment string   `json:"environment,omitempty"`
	Service     string   `json:"service,omitempty"`
	Source      string   `json:"source,omitempty"`
	NotifyUsers []string `json:"notify_users"`
	NotifyChats []string `json:"notify_chats"`
	Async       bool     `json:"async"`
}

type feishuWebhookPayload struct {
	Timestamp string            `json:"timestamp,omitempty"`
	Sign      string            `json:"sign,omitempty"`
	MsgType   string            `json:"msg_type"`
	Content   feishuTextContent `json:"content"`
}

type feishuTextContent struct {
	Text string `json:"text"`
}

// GenFeishuSign 按飞书自定义机器人官方规范生成 HMAC-SHA256 + Base64 签名：
// 使用 "${timestamp}\n${secret}" 作为 HMAC 密钥，对空消息体计算摘要后 Base64 编码。
func GenFeishuSign(timestamp int64, secret string) string {
	stringToSign := fmt.Sprintf("%d\n%s", timestamp, secret)
	h := hmac.New(sha256.New, []byte(stringToSign))
	_, _ = h.Write(nil)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// BuildPayload 根据目标配置构造 bot 或 feishu 模式的 JSON 请求载荷。
func (n *Notifier) BuildPayload(target ResolvedTarget, ev *AlertEvent) (mode string, payload []byte, err error) {
	mode = target.EffectiveWebhookMode()

	if mode == WebhookTypeFeishu {
		tags := "[告警]"
		if target.GitBranch != "" {
			tags += " [branch=" + target.GitBranch + "]"
		}
		if merged := mergeNotifyTargets(target.NotifyUsers, target.NotifyChats); len(merged) > 0 {
			tags += " [notify=" + strings.Join(merged, ",") + "]"
		}

		var b strings.Builder
		fmt.Fprintf(&b, "%s pb.MessageErrorNoti ErrCode=%d", tags, ev.ErrCode)
		if ev.AccountID != "" {
			fmt.Fprintf(&b, " AccountID=%s", ev.AccountID)
		}
		fmt.Fprintf(&b, "\n日志来源: %s", ev.LogFile)
		if target.Environment != "" || target.Service != "" {
			fmt.Fprintf(&b, " (env=%s, service=%s)", fallbackStr(target.Environment, "default"), fallbackStr(target.Service, "default"))
		}
		b.WriteByte('\n')
		b.WriteString(ev.Snippet)

		fp := feishuWebhookPayload{
			MsgType: "text",
			Content: feishuTextContent{Text: b.String()},
		}
		if target.FeishuWebhookSecret != "" {
			ts := n.nowFn().Unix()
			fp.Timestamp = strconv.FormatInt(ts, 10)
			fp.Sign = GenFeishuSign(ts, target.FeishuWebhookSecret)
		}
		raw, err := json.Marshal(fp)
		return mode, raw, err
	}

	// bot 模式（直连本应用 POST /api/v1/webhook/diagnose）
	var msgBuilder strings.Builder
	fmt.Fprintf(&msgBuilder, "检测到服务端错误响应 pb.MessageErrorNoti (ErrCode=%d", ev.ErrCode)
	if ev.AccountID != "" {
		fmt.Fprintf(&msgBuilder, ", AccountID=%s", ev.AccountID)
	}
	fmt.Fprintf(&msgBuilder, ", Target=%s, LogFile=%s)：\n%s", target.Name, ev.LogFile, ev.Snippet)

	users := target.NotifyUsers
	if users == nil {
		users = []string{}
	}
	chats := target.NotifyChats
	if chats == nil {
		chats = []string{}
	}

	bp := botWebhookPayload{
		Branch:      target.GitBranch,
		Message:     msgBuilder.String(),
		Environment: target.Environment,
		Service:     target.Service,
		Source:      target.Source,
		NotifyUsers: users,
		NotifyChats: chats,
		Async:       target.Async,
	}
	raw, err := json.Marshal(bp)
	return mode, raw, err
}

// Send 执行告警事件推送（dryRun 时仅格式化输出，不发起网络请求）。
func (n *Notifier) Send(ctx context.Context, target ResolvedTarget, ev *AlertEvent) (string, error) {
	mode, payload, err := n.BuildPayload(target, ev)
	if err != nil {
		return "", fmt.Errorf("构造 Webhook 载荷失败: %w", err)
	}

	if n.dryRun {
		if n.out != nil {
			fmt.Fprintf(n.out, "================ DRY RUN 命中告警 ================\n")
			fmt.Fprintf(n.out, "Target: %s | Mode: %s | ErrCode: %d | AccountID: %s | Branch: %s\n",
				target.Name, mode, ev.ErrCode, fallbackStr(ev.AccountID, "unknown"), target.GitBranch)
			fmt.Fprintf(n.out, "LogFile: %s\n", ev.LogFile)
			fmt.Fprintf(n.out, "--- 抓取日志片段 ---\n%s\n", ev.Snippet)
			fmt.Fprintf(n.out, "--- Webhook Payload ---\n%s\n", string(payload))
			fmt.Fprintf(n.out, "==================================================\n")
		}
		return "dry-run", nil
	}

	reqCtx, cancel := context.WithTimeout(ctx, target.HTTPTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, target.WebhookURL, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("创建 HTTP 请求失败: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if mode == WebhookTypeBot && target.WebhookToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+target.WebhookToken)
	}

	resp, err := n.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("请求 Webhook 失败: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	bodyStr := strings.TrimSpace(string(bodyBytes))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return bodyStr, fmt.Errorf("HTTP %d: %s", resp.StatusCode, bodyStr)
	}

	// 飞书自定义机器人返回 HTTP 200 但业务 code != 0 时明确报错（如签名错误 19021 / 关键词不匹配 19024）
	if mode == WebhookTypeFeishu && bodyStr != "" {
		var feishuResp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(bodyBytes, &feishuResp); err == nil && feishuResp.Code != 0 {
			return bodyStr, fmt.Errorf("飞书自定义机器人返回业务错误 code=%d msg=%s", feishuResp.Code, feishuResp.Msg)
		}
	}

	return bodyStr, nil
}

func mergeNotifyTargets(users, chats []string) []string {
	seen := make(map[string]struct{}, len(users)+len(chats))
	var out []string
	for _, list := range [][]string{users, chats} {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

func fallbackStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
