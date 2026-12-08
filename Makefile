.PHONY: help build build-bot build-watcher build-linux test test-race vet fmt clean \
	package install install-systemd uninstall-systemd enable-all restart status logs-bot logs-watcher

BOT_BIN := feishu-alert-bot
WATCHER_BIN := feishu-log-watcher
BIN_DIR := bin
DIST_DIR := dist
LINUX_DIST_DIR := $(DIST_DIR)/linux-amd64
PACKAGE_NAME := feishu-alert-bot-linux-amd64.tar.gz

INSTALL_DIR ?= /opt/feishu-alert-bot
SYSTEMD_DIR ?= /etc/systemd/system
SERVICE_USER ?= root

GO ?= go
LDFLAGS := -s -w
BUILD_FLAGS := -trimpath -buildvcs=false -ldflags="$(LDFLAGS)"

EXE_EXT := $(if $(filter windows,$(shell $(GO) env GOOS)),.exe,)

help:
	@echo "飞书告警 AI 诊断机器人 & 多文件日志监控器 Makefile"
	@echo ""
	@echo "常用开发与构建命令:"
	@echo "  make build              构建当前平台双二进制到 $(BIN_DIR)/"
	@echo "  make build-bot          仅构建主机器人 $(BOT_BIN)"
	@echo "  make build-watcher      仅构建多文件日志监控器 $(WATCHER_BIN)"
	@echo "  make build-linux        交叉编译 Linux amd64 静态二进制到 $(LINUX_DIST_DIR)/"
	@echo "  make package            打包 Linux 部署压缩包 $(DIST_DIR)/$(PACKAGE_NAME)"
	@echo "  make test               运行全部单元测试"
	@echo "  make test-race          运行全部单元测试（含 -race 竞态检测）"
	@echo "  make vet                运行 go vet 静态检查"
	@echo "  make fmt                格式化全部 Go 源码"
	@echo "  make clean              清理 $(BIN_DIR)/ 与 $(DIST_DIR)/"
	@echo ""
	@echo "Linux systemd 部署与运维命令（默认 INSTALL_DIR=$(INSTALL_DIR), SERVICE_USER=$(SERVICE_USER)）:"
	@echo "  sudo make install             安装二进制、示例配置并注册 systemd 服务（不覆盖已有 yaml）"
	@echo "  sudo make install-systemd     仅渲染并更新 systemd service 文件 + daemon-reload"
	@echo "  sudo make enable-all          设置开机自启并立即启动两个服务"
	@echo "  sudo make restart             重启两个服务"
	@echo "  make status                   查看两个 systemd 服务状态"
	@echo "  make logs-bot                 实时查看主机器人日志"
	@echo "  make logs-watcher             实时查看多文件日志监控器日志"
	@echo "  sudo make uninstall-systemd   停止并卸载两个 systemd 服务"

build: build-bot build-watcher

build-bot:
	@mkdir -p $(BIN_DIR)
	$(GO) build $(BUILD_FLAGS) -o $(BIN_DIR)/$(BOT_BIN)$(EXE_EXT) ./cmd/bot

build-watcher:
	@mkdir -p $(BIN_DIR)
	$(GO) build $(BUILD_FLAGS) -o $(BIN_DIR)/$(WATCHER_BIN)$(EXE_EXT) ./cmd/logwatcher

build-linux:
	@mkdir -p $(LINUX_DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(BUILD_FLAGS) -o $(LINUX_DIST_DIR)/$(BOT_BIN) ./cmd/bot
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(BUILD_FLAGS) -o $(LINUX_DIST_DIR)/$(WATCHER_BIN) ./cmd/logwatcher

package: build-linux
	@rm -rf $(DIST_DIR)/stage
	@mkdir -p $(DIST_DIR)/stage/bin $(DIST_DIR)/stage/configs $(DIST_DIR)/stage/deploy/systemd
	@cp $(LINUX_DIST_DIR)/$(BOT_BIN) $(DIST_DIR)/stage/bin/
	@cp $(LINUX_DIST_DIR)/$(WATCHER_BIN) $(DIST_DIR)/stage/bin/
	@cp configs/config.example.yaml configs/logwatcher.example.yaml $(DIST_DIR)/stage/configs/
	@cp deploy/systemd/feishu-alert-bot.service deploy/systemd/feishu-log-watcher.service $(DIST_DIR)/stage/deploy/systemd/
	@cp Makefile README.md $(DIST_DIR)/stage/
	@tar -czf $(DIST_DIR)/$(PACKAGE_NAME) -C $(DIST_DIR)/stage .
	@rm -rf $(DIST_DIR)/stage
	@echo "打包完成: $(DIST_DIR)/$(PACKAGE_NAME)"

test:
	$(GO) test -count=1 ./...

test-race:
	$(GO) test -count=1 -v -race ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -s -w cmd internal

install:
	@install -d -m 755 $(INSTALL_DIR)/bin $(INSTALL_DIR)/configs $(INSTALL_DIR)/data/repos
	@if [ -f $(LINUX_DIST_DIR)/$(BOT_BIN) ]; then \
		install -m 755 $(LINUX_DIST_DIR)/$(BOT_BIN) $(INSTALL_DIR)/bin/$(BOT_BIN); \
	elif [ -f $(BIN_DIR)/$(BOT_BIN) ]; then \
		install -m 755 $(BIN_DIR)/$(BOT_BIN) $(INSTALL_DIR)/bin/$(BOT_BIN); \
	else \
		echo "未找到 $(BOT_BIN) 二进制，正在编译..."; \
		CGO_ENABLED=0 $(GO) build $(BUILD_FLAGS) -o $(INSTALL_DIR)/bin/$(BOT_BIN) ./cmd/bot; \
	fi
	@if [ -f $(LINUX_DIST_DIR)/$(WATCHER_BIN) ]; then \
		install -m 755 $(LINUX_DIST_DIR)/$(WATCHER_BIN) $(INSTALL_DIR)/bin/$(WATCHER_BIN); \
	elif [ -f $(BIN_DIR)/$(WATCHER_BIN) ]; then \
		install -m 755 $(BIN_DIR)/$(WATCHER_BIN) $(INSTALL_DIR)/bin/$(WATCHER_BIN); \
	else \
		echo "未找到 $(WATCHER_BIN) 二进制，正在编译..."; \
		CGO_ENABLED=0 $(GO) build $(BUILD_FLAGS) -o $(INSTALL_DIR)/bin/$(WATCHER_BIN) ./cmd/logwatcher; \
	fi
	@install -m 644 configs/config.example.yaml $(INSTALL_DIR)/configs/config.example.yaml
	@install -m 644 configs/logwatcher.example.yaml $(INSTALL_DIR)/configs/logwatcher.example.yaml
	@if [ ! -f $(INSTALL_DIR)/config.yaml ]; then \
		install -m 600 configs/config.example.yaml $(INSTALL_DIR)/config.yaml; \
		echo "已初始化 $(INSTALL_DIR)/config.yaml（请编辑填入真实飞书与大模型密钥）"; \
	fi
	@if [ ! -f $(INSTALL_DIR)/logwatcher.yaml ]; then \
		install -m 644 configs/logwatcher.example.yaml $(INSTALL_DIR)/logwatcher.yaml; \
		echo "已初始化 $(INSTALL_DIR)/logwatcher.yaml（请编辑配置监控日志前缀与目标）"; \
	fi
	@$(MAKE) install-systemd INSTALL_DIR=$(INSTALL_DIR) SYSTEMD_DIR=$(SYSTEMD_DIR) SERVICE_USER=$(SERVICE_USER)
	@echo "安装完成！目录: $(INSTALL_DIR)"

install-systemd:
	@sed -e "s|/opt/feishu-alert-bot|$(INSTALL_DIR)|g" -e "s|^User=.*|User=$(SERVICE_USER)|" \
		deploy/systemd/feishu-alert-bot.service > $(SYSTEMD_DIR)/feishu-alert-bot.service
	@sed -e "s|/opt/feishu-alert-bot|$(INSTALL_DIR)|g" -e "s|^User=.*|User=$(SERVICE_USER)|" \
		deploy/systemd/feishu-log-watcher.service > $(SYSTEMD_DIR)/feishu-log-watcher.service
	@chmod 644 $(SYSTEMD_DIR)/feishu-alert-bot.service $(SYSTEMD_DIR)/feishu-log-watcher.service
	systemctl daemon-reload
	@echo "已安装并重载 systemd 单元: feishu-alert-bot.service, feishu-log-watcher.service"

enable-all:
	systemctl enable --now feishu-alert-bot.service
	systemctl enable --now feishu-log-watcher.service

restart:
	systemctl restart feishu-alert-bot.service
	systemctl restart feishu-log-watcher.service

status:
	systemctl status --no-pager feishu-alert-bot.service feishu-log-watcher.service

logs-bot:
	journalctl -u feishu-alert-bot.service -f

logs-watcher:
	journalctl -u feishu-log-watcher.service -f

uninstall-systemd:
	-systemctl disable --now feishu-log-watcher.service
	-systemctl disable --now feishu-alert-bot.service
	rm -f $(SYSTEMD_DIR)/feishu-log-watcher.service $(SYSTEMD_DIR)/feishu-alert-bot.service
	systemctl daemon-reload
	@echo "已卸载 systemd 服务"

clean:
	rm -rf $(BIN_DIR) $(DIST_DIR)
