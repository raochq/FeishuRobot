package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// Messenger 定义飞书消息发送与更新接口，便于单元测试中 Mock。
type Messenger interface {
	ReplyCard(ctx context.Context, parentMessageID, cardJSON string, replyInThread bool) (string, error)
	PatchCard(ctx context.Context, messageID, cardJSON string) error
}

// Client 封装飞书 OpenAPI 客户端。
type Client struct {
	sdk *lark.Client
}

// NewClient 初始化飞书 OpenAPI 客户端。
func NewClient(appID, appSecret string) *Client {
	return &Client{
		sdk: lark.NewClient(appID, appSecret),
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
