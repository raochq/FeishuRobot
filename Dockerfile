# 构建阶段（与 go.mod 的 Go 版本保持一致）
FROM golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/feishu-alert-bot ./cmd/bot

# 运行阶段（保留 git 与 CA 证书以支持 HTTPS 拉取 Git 仓库及调用飞书/大模型 API）
FROM alpine:3.21

RUN apk add --no-cache ca-certificates git tzdata \
    && adduser -D -u 10001 botuser

WORKDIR /app
COPY --from=builder /out/feishu-alert-bot /app/feishu-alert-bot
COPY configs/config.example.yaml /app/configs/config.example.yaml

RUN mkdir -p /app/data/repos && chown -R botuser:botuser /app
USER botuser

EXPOSE 8080
ENTRYPOINT ["/app/feishu-alert-bot"]
CMD ["-config", "/app/config.yaml"]
