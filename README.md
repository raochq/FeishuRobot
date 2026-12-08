# 飞书告警 AI 智能诊断机器人（支持多群多分支代码定位）

基于 Golang 开发的飞书告警智能诊断机器人服务。将机器人加入多个飞书告警群后，当群内产生告警消息（第三方告警机器人推送或人工 `@机器人`）时，机器人会按**群 `chat_id`** 自动路由到该群绑定的 **Git 仓库与代码分支**，结合 AI Tool Calling 主动查阅对应分支源码与近期提交，最后以**飞书彩色交互式卡片**将根因定位、相关代码行、排查步骤与修复建议回复到群里。

---

## 核心特性

- **零公网依赖（飞书长连接模式）**：基于官方 SDK `oapi-sdk-go/v3` 的 WebSocket 长连接接收事件，内网/本地直接运行，无需公网域名与 HTTPS 证书。
- **多群多分支独立路由**：通过 `groups.<chat_id>` 为不同告警群绑定不同的 `git_branch`（及可选独立仓库、环境名、服务名、触发模式与专属提示词）。
- **无 `checkout` 并发安全代码检索**：直接通过只读 Git 对象命令（`git grep <ref>`、`git show <ref>:<path>`、`git ls-tree`、`git log`）读取指定分支，多个群同时并发分析不同分支零冲突。
- **AI Tool Calling 代码级定位 + 自动降级**：
  - 兼容所有 OpenAI 协议大模型（DeepSeek、通义千问、豆包、OpenAI、Ollama 等）。
  - 自动从告警堆栈预提取代码片段与分支最近提交，并赋予大模型 4 个只读代码工具（`search_code` / `read_file` / `list_files` / `recent_commits`）。
  - 若所用模型不支持 Tool Calling，自动降级为预提取代码上下文单轮分析。
- **多格式告警兼容与优雅交互**：支持解析飞书 `text`、`post`（富文本）、`interactive`（监控告警卡片）消息；回复采用「先发分析中占位卡片 → 诊断完成后原地 `Patch` 更新卡片」策略。
- **双层防刷屏与内置运维指令**：`MessageID` 幂等去重 + `(ChatID + GitBranch + 告警指纹)` 滑动窗口防风暴；内置 `@机器人 /info` 秒查当前群 `chat_id` 与绑定分支。

---

## 一、飞书开放平台配置指南

1. 登录 [飞书开放平台](https://open.feishu.cn/app)，点击 **创建企业自建应用**。
2. 在左侧菜单 **添加应用能力** 中启用 **机器人**。
3. 在 **凭证与基础信息** 中记录 `App ID` 和 `App Secret`。
4. 在 **权限管理** 中搜索并开通以下权限：
   - `im:message`（获取与发送单聊、群组消息）
   - `im:message.p2p_msg:readonly`（**单聊必需**：读取用户发给机器人的单聊消息）
   - `im:message.group_msg`（**群自动监听必需**：获取群组中所有消息，用于自动监听第三方告警机器人发出的告警）
   - `im:message.group_at_msg:readonly`（接收群聊中 `@机器人` 消息事件）
   - `im:message:send_as_bot`（以应用身份发消息）
   - `im:message:update`（更新已发送的交互式卡片）
   - `im:chat:readonly`（可选推荐：`/save` 保存群配置时自动填充真实群名称）
   - `contact:user.base:readonly`（可选推荐：`/save` 保存单聊配置时自动填充用户昵称/姓名）
5. 在 **事件与回调 → 事件配置** 中：
   - 订阅方式选择 **使用长连接接收事件**（需先启动本服务保持长连接在线，或在保存时先用最小配置启动一次服务）。
   - 添加事件：**接收消息 v2.0**（`im.message.receive_v1`）。
6. 在 **版本管理与发布** 中创建版本并发布上线。
7. 打开各个需要监控的飞书告警群 → 群设置 → 群机器人 → 添加机器人 → 搜索并添加你刚创建的自建应用机器人。

---

## 二、快速获取各群 `chat_id` 并配置不同 Git 分支

1. 复制示例配置文件：
   ```powershell
   copy configs\config.example.yaml config.yaml
   ```
2. 在 `config.yaml` 中先填入 `feishu.app_id`、`feishu.app_secret` 以及 `ai` 和 `git` 的默认参数，启动服务：
   ```powershell
   go run ./cmd/bot -config config.yaml
   ```
3. 分别在你的每个飞书告警群里发送：
   ```text
   @你的机器人 /info
   ```
   机器人会立即回复该群的 **`chat_id`**（形如 `oc_xxxxxxxxxxxxxxxx`）以及当前路由状态。
4. 将拿到的各个群 `chat_id` 写入 `config.yaml` 的 `groups` 节点，为每个群指定各自用于定位问题的 `git_branch`：
   ```yaml
   groups:
     "oc_prod_group_id":
       name: "生产核心告警群"
       environment: "prod"
       service: "order-service"
       git_branch: "main"

     "oc_release_group_id":
       name: "V2.3 灰度发布群"
       environment: "staging"
       service: "order-service"
       git_branch: "release/v2.3"
   ```
5. 重启服务后，再次在各群发送 `@你的机器人 /info`，确认卡片上显示的分支与最新 Commit 短哈希正确无误即可投入使用！

### 内置斜杠命令（群聊需 `@机器人`，单聊直接发送）

| 命令 | 说明 |
| --- | --- |
| `/help` | 显示当前可用的全部命令与使用方式 |
| `/info`（或 `/chatid`） | 查看当前会话的 `chat_id`、路由状态、绑定的 Git 仓库、分支及最新提交 |
| `/set key1=value1 key2=value2` | 运行时动态修改当前群/当前单聊的 `GroupConfig` 配置（支持 `name`、`environment`、`service`、`git_repo_url`、`git_local_path`、`git_branch`、`trigger_mode`、`extra_prompt`；值含空格请用引号包裹，修改 Git 分支/仓库时自动校验有效性） |
| `/save [自定义名称]` | 若当前配置文件有写权限，将当前会话配置持久化写入 `config.yaml` 的 `groups`（未指定名称时自动获取群名或用户昵称，保留原文件注释） |

### `mention_only` 群快捷触发方式
- **引用回复 + `@机器人`**：对群内任意一条告警消息（文本 / 富文本 / 告警卡片）点「回复」并 `@机器人`（可选附带追问说明），机器人会自动读取被引用告警原文进行诊断。
- **直接发送纯 `@机器人`**：机器人会自动获取该群最近一条非本机器人的有效消息（优先内存缓存，服务重启后自动通过飞书历史消息 API 兜底）交给 AI 分析。

---

## 三、Webhook 接口与内置诊断网页

服务默认在 `http://127.0.0.1:8088` 同时提供：
- **内置诊断网页**：`GET /`（浏览器打开即可手动选择/输入 Git 分支、粘贴报错内容、勾选或填写需要通知的飞书群/用户，并实时查看 AI 诊断结果与推送回执）
- **Webhook 诊断接口**：`POST /api/v1/webhook/diagnose`（别名 `POST /webhook/diagnose`）

### Webhook 调用示例
```bash
curl -X POST "http://127.0.0.1:8088/api/v1/webhook/diagnose" \
  -H "Content-Type: application/json" \
  -d '{
    "branch": "release/v2.3",
    "message": "[CRITICAL] 支付接口超时 at internal/pay/gateway.go:42 context deadline exceeded",
    "environment": "prod",
    "service": "order-service",
    "source": "monitor-system",
    "notify_targets": [
      { "id": "oc_xxxxxxxxxxxxxxxx", "id_type": "chat_id" },
      { "id": "ou_xxxxxxxxxxxxxxxx", "id_type": "open_id" }
    ]
  }'
```

- `branch`：出问题的 Git 分支名（留空时若 `notify_targets`/`notify_chats` 包含已配置群则自动继承该群分支，否则回退 `git.default_branch`）。
- `message`：必填，告警或报错消息内容。
- 通知目标支持 `notify_targets`、`notify_chats`（群 `chat_id` 列表）、`notify_users`（用户 `open_id`/`user_id`/`email`/`union_id` 列表）任意混用并自动去重；`id_type` 可省略自动推断（`oc_`→`chat_id`、`ou_`→`open_id`、`on_`→`union_id`、含 `@`→`email`）。不填则仅向请求方返回诊断结果，不推送飞书。
- `async`：默认 `false`（同步等待 AI 诊断与飞书推送完成后返回完整结果与回执）；设为 `true` 则立即返回 `202 Accepted` 并在后台异步诊断与推送。
- 若配置了 `web.auth_token`（或环境变量 `WEB_AUTH_TOKEN`），请求时携带 `Authorization: Bearer <token>` 或 `X-Webhook-Token: <token>` 即可。

### 云主机经「飞书自定义机器人」中转到内网（零内网打洞推荐方案）
当业务机在公有云、本服务在内网（需要访问内网 Git 仓库）时，无需暴露内网端口：
1. 在飞书告警群中添加一个「自定义机器人」，拿到 `https://open.feishu.cn/open-apis/bot/v2/hook/xxxx`（可配置安全关键词 `告警` 或启用签名校验），并将本自建应用机器人也拉入该群，在 `config.yaml` 中为该群配置 `trigger_mode: "auto"`。
2. 在云主机上直接运行 [watch_error_log.sh](file:///e:/arao/feishuRobt/scripts/watch_error_log.sh)，将 `WEBHOOK_URL` 指向该飞书自定义机器人地址（脚本会自动识别走 `feishu` 模式并带上 `[branch=xxx]` 与可选 `[notify=...]` 标签）：
   ```bash
   WEBHOOK_URL="https://open.feishu.cn/open-apis/bot/v2/hook/xxxx" \
   FEISHU_WEBHOOK_SECRET="若开启签名校验则填密钥" \
   GIT_BRANCH="dev/tw_dev" \
   NOTIFY_USERS="alice@company.com" \
   ./scripts/watch_error_log.sh /path/to/gamesvr.log
   ```
3. 内网机器人通过飞书 WebSocket 长连接实时收到该消息，自动按 `[branch=dev/tw_dev]` 查阅内网 Git 分支源码并回复诊断卡片到群里，同时把诊断结果额外推送给 `[notify=...]` 指定的负责人。

---

## 四、环境变量覆盖（推荐生产使用）

为避免密钥写入配置文件，以下环境变量会自动覆盖 `config.yaml` 中对应字段：

| 环境变量 | 对应配置项 | 说明 |
| --- | --- | --- |
| `FEISHU_APP_ID` | `feishu.app_id` | 飞书应用 App ID |
| `FEISHU_APP_SECRET` | `feishu.app_secret` | 飞书应用 App Secret |
| `FEISHU_BOT_OPEN_ID` | `feishu.bot_open_id` | 可选，留空自动获取 |
| `AI_BASE_URL` | `ai.base_url` | OpenAI 兼容接口地址 |
| `AI_API_KEY` | `ai.api_key` | 大模型 API Key |
| `AI_MODEL` | `ai.model` | 模型名称 |
| `GIT_AUTH_TOKEN` | `git.auth_token` | 私有 Git 仓库 HTTPS Token |
| `GIT_AUTH_USERNAME` | `git.auth_username` | 默认 `oauth2`（GitHub 可设 `x-access-token`） |
| `GIT_DEFAULT_REPO_URL` | `git.default_repo_url` | 默认 Git 仓库 URL |
| `GIT_DEFAULT_LOCAL_PATH` | `git.default_local_path` | 默认本地 Git 仓库路径 |
| `GIT_DEFAULT_BRANCH` | `git.default_branch` | 默认 Git 分支 |
| `WEB_ADDR` | `web.addr` | Webhook 与诊断网页监听地址（默认 `:8088`） |
| `WEB_AUTH_TOKEN` | `web.auth_token` | 可选，Webhook 与网页 API 访问令牌 |
| `LOG_LEVEL` | `log.level` | `debug` / `info` / `warn` / `error` |

---

## 五、Go 多文件日志监控器与 Systemd / Makefile 部署

### 1. Go 多文件日志监控器（替代旧 Bash 脚本）
项目内置独立可执行程序 `cmd/logwatcher`（编译产物 `feishu-log-watcher`），支持单进程并发监控多个日志目录/前缀：
- **按前缀自动追踪最新日志**：例如配置 `path: "/data/logs/twstable/gamesvr.log."`，自动按修改时间+文件名锁定 `gamesvr.log.20261207-19`（跳过 `.gz`/`.tmp`），整点切出 `-20` 后自动从第 1 行无缝接管不漏行，且兼容 `rsync` 替换与超长日志行。
- **错误码过滤**：直接在 `logwatcher.yaml` 中配置 `blacklist` 或 `whitelist`；无论哪种模式，**`0`、`-32768`、`-65535` 永久忽略不处理**。
- **双模式推送**：支持内网直连 `:8088/api/v1/webhook/diagnose`（`bot` 模式）与飞书自定义机器人中转（`feishu` 模式，内置官方 HMAC-SHA256 加签）。

本地试运行回放测试：
```bash
cp configs/logwatcher.example.yaml logwatcher.yaml
go run ./cmd/logwatcher -config logwatcher.yaml -replay -dry-run
```

### 2. Makefile 构建与 Linux Systemd 一键部署
项目根目录提供 [Makefile](file:///e:/arao/feishuRobt/Makefile) 与 [deploy/systemd/](file:///e:/arao/feishuRobt/deploy/systemd/feishu-log-watcher.service) 服务模板：

```bash
# 查看所有 Makefile 命令
make help

# 在开发机交叉编译 Linux amd64 双二进制并打包（产出 dist/feishu-alert-bot-linux-amd64.tar.gz）
make package

# 上传压缩包到内网 Linux 服务器解压后一键安装（默认安装到 /opt/feishu-alert-bot，可自定义 INSTALL_DIR / SERVICE_USER）
sudo make install INSTALL_DIR=/opt/feishu-alert-bot SERVICE_USER=root

# 编辑填入真实密钥与日志前缀配置后，启用并启动两个 systemd 服务
sudo make enable-all

# 查看服务状态与实时日志
make status
make logs-bot
make logs-watcher
```

### 3. 本地开发测试与 Docker 部署

### 运行单元测试与编译
```powershell
go test -v -race ./...
go vet ./...
go build -o bin/feishu-alert-bot.exe ./cmd/bot
```

### Docker 部署
```bash
docker build -t feishu-alert-bot:latest .

docker run -d --name feishu-alert-bot \
  -p 8088:8088 \
  -v $(pwd)/config.yaml:/app/config.yaml:ro \
  -v $(pwd)/data/repos:/app/data/repos \
  -e FEISHU_APP_SECRET="your_secret" \
  -e AI_API_KEY="your_api_key" \
  -e GIT_AUTH_TOKEN="your_git_token" \
  feishu-alert-bot:latest
```

健康检查接口：`GET http://127.0.0.1:8088/healthz`
