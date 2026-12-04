package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkcontact "github.com/larksuite/oapi-sdk-go/v3/service/contact/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// Messenger 定义飞书消息发送与更新接口，便于单元测试中 Mock。
type Messenger interface {
	ReplyCard(ctx context.Context, parentMessageID, cardJSON string, replyInThread bool) (string, error)
	PatchCard(ctx context.Context, messageID, cardJSON string) error
}

// CardSender 定义主动向飞书群或用户推送交互式卡片的接口（用于 Webhook 与网页触发的通知推送）。
type CardSender interface {
	SendCard(ctx context.Context, receiveIDType, receiveID, cardJSON string) (string, error)
}

// NameResolver 定义获取飞书群名称与单聊用户昵称的可选接口。
type NameResolver interface {
	GetChatName(ctx context.Context, chatID string) (string, error)
	GetUserName(ctx context.Context, openID string) (string, error)
}

// MessageFetcher 定义拉取单条被引用消息或群最近一条有效消息的可选接口。
type MessageFetcher interface {
	GetMessageText(ctx context.Context, messageID string) (string, error)
	GetLatestGroupMessage(ctx context.Context, chatID, excludeMessageID, botOpenID string) (messageID string, text string, err error)
}

// Client 封装飞书 OpenAPI 客户端。
type Client struct {
	appID string
	sdk   *lark.Client
}

// NewClient 初始化飞书 OpenAPI 客户端。
func NewClient(appID, appSecret string) *Client {
	return &Client{
		appID: strings.TrimSpace(appID),
		sdk:   lark.NewClient(appID, appSecret),
	}
}

// GetBotOpenID 调用 /open-apis/bot/v3/info 获取当前机器人的 open_id，用于识别 @机器人 与过滤自身消息。
func (c *Client) GetBotOpenID(ctx context.Context) (string, error) {
	req := &larkcore.ApiReq{
		HttpMethod:                http.MethodGet,
		ApiPath:                   "/open-apis/bot/v3/info",
		SupportedAccessTokenTypes: []larkcore.AccessTokenType{larkcore.AccessTokenTypeTenant},
	}
	resp, err := c.sdk.Do(ctx, req)
	if err != nil {
		return "", fmt.Errorf("request bot/v3/info: %w", err)
	}
	if resp == nil {
		return "", fmt.Errorf("empty response from bot/v3/info")
	}

	var parsed struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			OpenID  string `json:"open_id"`
			AppName string `json:"app_name"`
		} `json:"bot"`
	}
	if err := json.Unmarshal(resp.RawBody, &parsed); err != nil {
		return "", fmt.Errorf("unmarshal bot/v3/info: %w", err)
	}
	if parsed.Code != 0 {
		return "", fmt.Errorf("bot/v3/info failed: code=%d msg=%s", parsed.Code, parsed.Msg)
	}
	if parsed.Bot.OpenID == "" {
		return "", fmt.Errorf("bot/v3/info returned empty open_id")
	}
	return parsed.Bot.OpenID, nil
}

// ReplyCard 引用原消息回复一张交互式卡片，并返回回复消息的 message_id。
func (c *Client) ReplyCard(ctx context.Context, parentMessageID, cardJSON string, replyInThread bool) (string, error) {
	bodyBuilder := larkim.NewReplyMessageReqBodyBuilder().
		MsgType(larkim.MsgTypeInteractive).
		Content(cardJSON)
	if replyInThread {
		bodyBuilder.ReplyInThread(true)
	}

	req := larkim.NewReplyMessageReqBuilder().
		MessageId(parentMessageID).
		Body(bodyBuilder.Build()).
		Build()

	resp, err := c.sdk.Im.Message.Reply(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu reply card: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu reply card api error: code=%d msg=%s req_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	if resp.Data != nil && resp.Data.MessageId != nil {
		return *resp.Data.MessageId, nil
	}
	return "", nil
}

// PatchCard 原地更新已发送的交互式卡片内容。
func (c *Client) PatchCard(ctx context.Context, messageID, cardJSON string) error {
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(cardJSON).
			Build()).
		Build()

	resp, err := c.sdk.Im.Message.Patch(ctx, req)
	if err != nil {
		return fmt.Errorf("feishu patch card: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("feishu patch card api error: code=%d msg=%s req_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	return nil
}

// InferReceiveIDType 根据 ID 前缀/格式自动推断飞书 receive_id_type（chat_id / open_id / union_id / email / user_id）。
func InferReceiveIDType(receiveID, explicitType string) string {
	switch strings.ToLower(strings.TrimSpace(explicitType)) {
	case "chat_id", "group", "chat":
		return "chat_id"
	case "open_id":
		return "open_id"
	case "union_id":
		return "union_id"
	case "email":
		return "email"
	case "user_id":
		return "user_id"
	}

	id := strings.TrimSpace(receiveID)
	switch {
	case strings.HasPrefix(id, "oc_"):
		return "chat_id"
	case strings.HasPrefix(id, "ou_"):
		return "open_id"
	case strings.HasPrefix(id, "on_"):
		return "union_id"
	case strings.Contains(id, "@"):
		return "email"
	default:
		return "user_id"
	}
}

// SendCard 主动向指定飞书群或用户发送交互式卡片，返回消息 ID。
func (c *Client) SendCard(ctx context.Context, receiveIDType, receiveID, cardJSON string) (string, error) {
	receiveID = strings.TrimSpace(receiveID)
	if receiveID == "" {
		return "", fmt.Errorf("receive_id 不能为空")
	}
	idType := InferReceiveIDType(receiveID, receiveIDType)

	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(idType).
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(receiveID).
			MsgType(larkim.MsgTypeInteractive).
			Content(cardJSON).
			Build()).
		Build()

	resp, err := c.sdk.Im.Message.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu send card (%s=%s): %w", idType, receiveID, err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu send card api error (%s=%s): code=%d msg=%s req_id=%s", idType, receiveID, resp.Code, resp.Msg, resp.RequestId())
	}
	if resp.Data != nil && resp.Data.MessageId != nil {
		return *resp.Data.MessageId, nil
	}
	return "", nil
}

// GetChatName 调用 im/v1/chats/:chat_id 获取飞书群名称（需权限 im:chat:readonly）。
func (c *Client) GetChatName(ctx context.Context, chatID string) (string, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "", fmt.Errorf("chat_id 为空")
	}
	req := larkim.NewGetChatReqBuilder().ChatId(chatID).Build()
	resp, err := c.sdk.Im.Chat.Get(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu get chat info: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu get chat info api error: code=%d msg=%s req_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	if resp.Data != nil && resp.Data.Name != nil {
		return strings.TrimSpace(*resp.Data.Name), nil
	}
	return "", nil
}

// GetUserName 调用 contact/v3/users/:open_id 获取飞书用户姓名/昵称（需权限 contact:user.base:readonly）。
func (c *Client) GetUserName(ctx context.Context, openID string) (string, error) {
	openID = strings.TrimSpace(openID)
	if openID == "" {
		return "", fmt.Errorf("open_id 为空")
	}
	req := larkcontact.NewGetUserReqBuilder().
		UserId(openID).
		UserIdType("open_id").
		Build()
	resp, err := c.sdk.Contact.User.Get(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu get user info: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu get user info api error: code=%d msg=%s req_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	if resp.Data != nil && resp.Data.User != nil {
		u := resp.Data.User
		for _, cand := range []*string{u.Name, u.Nickname, u.EnName} {
			if cand != nil {
				if v := strings.TrimSpace(*cand); v != "" {
					return v, nil
				}
			}
		}
	}
	return "", nil
}

// GetMessageText 调用 im/v1/messages/:message_id 获取指定消息的纯文本内容（支持 text/post/interactive 卡片）。
func (c *Client) GetMessageText(ctx context.Context, messageID string) (string, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return "", fmt.Errorf("message_id 为空")
	}

	req := larkim.NewGetMessageReqBuilder().
		MessageId(messageID).
		CardMsgContentType("raw_card_content").
		Build()
	resp, err := c.sdk.Im.Message.Get(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu get message: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu get message api error: code=%d msg=%s req_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	if resp.Data == nil || len(resp.Data.Items) == 0 {
		return "", fmt.Errorf("未找到消息 %s", messageID)
	}

	var parts []string
	for _, item := range resp.Data.Items {
		if item == nil || item.Body == nil || item.Body.Content == nil {
			continue
		}
		if item.Deleted != nil && *item.Deleted {
			continue
		}
		text := ExtractPlainText(derefStr(item.MsgType), *item.Body.Content, nil)
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n")), nil
}

// GetLatestGroupMessage 调用 im/v1/messages 拉取指定群最近一条非本机器人发送的有效文本消息（用于服务重启后内存无缓存兜底）。
func (c *Client) GetLatestGroupMessage(ctx context.Context, chatID, excludeMessageID, botOpenID string) (string, string, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "", "", fmt.Errorf("chat_id 为空")
	}

	req := larkim.NewListMessageReqBuilder().
		ContainerIdType("chat").
		ContainerId(chatID).
		SortType("ByCreateTimeDesc").
		PageSize(10).
		CardMsgContentType("raw_card_content").
		Build()
	resp, err := c.sdk.Im.Message.List(ctx, req)
	if err != nil {
		return "", "", fmt.Errorf("feishu list group messages: %w", err)
	}
	if !resp.Success() {
		return "", "", fmt.Errorf("feishu list group messages api error: code=%d msg=%s req_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	if resp.Data == nil || len(resp.Data.Items) == 0 {
		return "", "", nil
	}

	for _, item := range resp.Data.Items {
		if item == nil || item.Body == nil || item.Body.Content == nil {
			continue
		}
		if item.Deleted != nil && *item.Deleted {
			continue
		}
		msgID := derefStr(item.MessageId)
		if msgID == "" || msgID == excludeMessageID {
			continue
		}
		if c.isSelfSender(item.Sender, botOpenID) {
			continue
		}
		text := ExtractPlainText(derefStr(item.MsgType), *item.Body.Content, nil)
		if text == "" {
			continue
		}
		return msgID, text, nil
	}
	return "", "", nil
}

func (c *Client) isSelfSender(sender *larkim.Sender, botOpenID string) bool {
	if sender == nil {
		return false
	}
	id := derefStr(sender.Id)
	openBotID := derefStr(sender.OpenBotId)
	if botOpenID != "" && (id == botOpenID || openBotID == botOpenID) {
		return true
	}
	if c.appID != "" && derefStr(sender.SenderType) == "app" && id == c.appID {
		return true
	}
	return false
}
