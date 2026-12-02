package feishu

import (
	"context"
	"log/slog"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"feishu-alert-bot/internal/model"
)

// MessageHandler 为接收到标准化飞书消息后的回调（必须快速返回，由内部异步管线处理耗时任务）。
type MessageHandler func(msg *model.IncomingMessage)

// Listener 封装飞书开放平台 WebSocket 长连接客户端。
type Listener struct {
	wsClient *larkws.Client
	logger   *slog.Logger
}

// NewListener 创建基于长连接模式的飞书事件监听器。
func NewListener(appID, appSecret, botOpenID, logLevel string, logger *slog.Logger, handler MessageHandler) *Listener {
	if logger == nil {
		logger = slog.Default()
	}

	eventDispatcher := dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(_ context.Context, event *larkim.P2MessageReceiveV1) error {
			msg := ParseReceiveEvent(event, botOpenID)
			if msg == nil {
				return nil
			}
			if handler != nil {
				handler(msg)
			}
			// 始终快速 ACK，避免飞书服务端触发超时重推
			return nil
		})

	wsClient := larkws.NewClient(
		appID,
		appSecret,
		larkws.WithEventHandler(eventDispatcher),
		larkws.WithLogLevel(mapLarkLogLevel(logLevel)),
	)

	return &Listener{
		wsClient: wsClient,
		logger:   logger,
	}
}

// Start 启动 WebSocket 长连接监听（阻塞直到 ctx 取消或出现不可恢复错误）。
func (l *Listener) Start(ctx context.Context) error {
	l.logger.Info("正在建立飞书长连接（WebSocket）...")
	return l.wsClient.Start(ctx)
}

func mapLarkLogLevel(level string) larkcore.LogLevel {
	switch level {
	case "debug":
		return larkcore.LogLevelDebug
	case "warn", "warning":
		return larkcore.LogLevelWarn
	case "error":
		return larkcore.LogLevelError
	default:
		return larkcore.LogLevelInfo
	}
}
