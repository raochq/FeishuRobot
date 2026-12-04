#!/usr/bin/env bash
# 实时监控游戏服日志中的 pb.MessageErrorNoti 异常错误码，
# 向前最多查找 10 行定位最近一条 Dump Recv 并截取到当前行，推送至飞书 AI 诊断 Webhook 接口。
#
# 用法示例：
#   1. 实时监控（默认后台跟随日志轮转）：
#      ./scripts/watch_error_log.sh /path/to/server.log
#
#   2. 通过环境变量自定义参数（错误码黑白名单请在脚本顶部直接编辑）：
#      WEBHOOK_URL="http://127.0.0.1:8088/api/v1/webhook/diagnose" \
#      GIT_BRANCH="dev/tw_dev" \
#      NOTIFY_USERS="example@papegames.net" \
#      COOLDOWN_SECONDS=60 \
#      ./scripts/watch_error_log.sh /path/to/server.log
#
#   3. 离线回放测试（不真正发请求，仅打印抓取内容与请求 JSON）：
#      ./scripts/watch_error_log.sh --replay --dry-run /path/to/sample.log

set -uo pipefail

# ======================== 错误码过滤配置（直接在脚本内配置，不从环境变量读取） ========================
# 强制忽略错误码：不论白名单还是黑名单模式，以下错误码一律不处理
readonly ALWAYS_IGNORE_ERR_CODES=(0 -32768 -65535)

# 过滤模式：
#   blacklist = 黑名单模式（ERR_CODE_BLACKLIST 中的错误码不处理，其余均触发告警）
#   whitelist = 白名单模式（仅 ERR_CODE_WHITELIST 中的错误码触发告警，其余均忽略）
ERR_CODE_FILTER_MODE="blacklist"

# 黑名单（ERR_CODE_FILTER_MODE="blacklist" 时生效，可直接按行追加并写注释）
ERR_CODE_BLACKLIST=(
  -214
  -215
)

# 白名单（ERR_CODE_FILTER_MODE="whitelist" 时生效，可直接按行追加并写注释）
ERR_CODE_WHITELIST=(
  -2
  -3
)

# ======================== 其他可配置参数（支持环境变量覆盖） ========================
WEBHOOK_URL="${WEBHOOK_URL:-http://127.0.0.1:8088/api/v1/webhook/diagnose}"
WEBHOOK_TOKEN="${WEBHOOK_TOKEN:-}"
GIT_BRANCH="${GIT_BRANCH:-dev/tw_dev}"
NOTIFY_USERS="${NOTIFY_USERS:-}"                           # 多个用逗号分隔，支持邮箱 / open_id / user_id
NOTIFY_CHATS="${NOTIFY_CHATS:-}"                           # 可选：同时通知的飞书群 chat_id，多个用逗号分隔
LOOKBACK_LINES="${LOOKBACK_LINES:-10}"                     # 最多往前查找的行数
COOLDOWN_SECONDS="${COOLDOWN_SECONDS:-60}"                 # 同 ErrCode 冷却时间（秒），设为 0 关闭限流
ASYNC_MODE="${ASYNC_MODE:-true}"                           # true=异步(202立即返回不阻塞监控)；false=同步等待AI结果
CURL_TIMEOUT="${CURL_TIMEOUT:-15}"                         # curl 超时秒数
SOURCE_NAME="${SOURCE_NAME:-log-watcher}"                  # 推送来源标识
ENVIRONMENT="${ENVIRONMENT:-}"                             # 可选：环境名（如 dev / prod）
SERVICE_NAME="${SERVICE_NAME:-}"                           # 可选：服务名

REPLAY_MODE="false"
DRY_RUN="false"
LOG_FILE=""

usage() {
  cat <<'EOF'
用法: watch_error_log.sh [选项] <日志文件路径>

选项:
  --replay      从头读取一次日志文件并退出（用于测试/回放历史日志，默认实时 tail -F）
  --dry-run     仅在终端打印命中的日志片段与将要发送的 JSON，不实际调用 Webhook
  -h, --help    显示帮助信息

错误码过滤配置（在脚本顶部直接修改）:
  ERR_CODE_FILTER_MODE  "blacklist"（黑名单）或 "whitelist"（白名单）
  ERR_CODE_BLACKLIST    黑名单模式忽略的错误码列表
  ERR_CODE_WHITELIST    白名单模式仅处理的错误码列表
  强制不处理错误码      0, -32768, -65535（两种模式下均永久忽略）

常用环境变量:
  WEBHOOK_URL       Webhook 地址（默认: http://127.0.0.1:8088/api/v1/webhook/diagnose）
  WEBHOOK_TOKEN     可选，web.auth_token 鉴权令牌
  GIT_BRANCH        问题对应分支名（默认: dev/tw_dev）
  NOTIFY_USERS      通知飞书用户，逗号分隔（支持邮箱 / open_id / user_id）
  NOTIFY_CHATS      可选，通知飞书群 chat_id，逗号分隔
  LOOKBACK_LINES    向前最多查找行数（默认: 10）
  COOLDOWN_SECONDS  相同 ErrCode 冷却秒数，防刷屏（默认: 60，0=不限流）
  ASYNC_MODE        是否异步推送 true/false（默认: true）
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --replay)
      REPLAY_MODE="true"
      shift
      ;;
    --dry-run)
      DRY_RUN="true"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      echo "[ERROR] 未知参数: $1" >&2
      usage >&2
      exit 1
      ;;
    *)
      LOG_FILE="$1"
      shift
      ;;
  esac
done

if [[ -z "$LOG_FILE" ]]; then
  echo "[ERROR] 请指定要监控的日志文件路径" >&2
  usage >&2
  exit 1
fi

if [[ "$ERR_CODE_FILTER_MODE" != "blacklist" && "$ERR_CODE_FILTER_MODE" != "whitelist" ]]; then
  echo "[ERROR] ERR_CODE_FILTER_MODE 必须为 \"blacklist\" 或 \"whitelist\"，当前为: ${ERR_CODE_FILTER_MODE}" >&2
  exit 1
fi

if [[ "$REPLAY_MODE" == "true" && ! -f "$LOG_FILE" ]]; then
  echo "[ERROR] 日志文件不存在: $LOG_FILE" >&2
  exit 1
fi

# ======================== 工具函数 ========================

log_info() {
  printf '[%s] [INFO] %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*" >&2
}

log_warn() {
  printf '[%s] [WARN] %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*" >&2
}

# 剥离 ANSI 终端颜色转义序列（纯 Bash 实现，无子进程开销）
strip_ansi() {
  local s="$1"
  if [[ "$s" != *$'\x1b'* ]]; then
    printf '%s' "$s"
    return
  fi
  local ansi_re=$'\x1b\[[0-9;?]*[A-Za-z]'
  while [[ "$s" =~ $ansi_re ]]; do
    s="${s//"${BASH_REMATCH[0]}"/}"
  done
  # 清理其他可能残余的 ESC 字符
  s="${s//$'\x1b'/}"
  printf '%s' "$s"
}

# 将字符串转义为合法 JSON 字符串（不带外层双引号），零外部依赖
json_escape() {
  local s
  s="$(strip_ansi "$1")"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\b'/\\b}"
  s="${s//$'\f'/\\f}"
  s="${s//$'\r'/\\r}"
  s="${s//$'\n'/\\n}"
  s="${s//$'\t'/\\t}"
  # 兜底清除剩余 ASCII 控制字符 (0x00-0x1F)，确保严格符合 JSON RFC 8259 且不影响 UTF-8 中文
  printf '%s' "$s" | LC_ALL=C tr -d '\000-\037'
}

# 将逗号分隔列表转换为 JSON 字符串数组，如 "a,b" -> ["a","b"]
csv_to_json_array() {
  local csv="$1"
  local IFS=','
  local items=()
  local item trimmed first=1
  local out="["

  read -r -a items <<< "$csv"
  for item in "${items[@]}"; do
    # 去除首尾空白
    trimmed="${item#"${item%%[![:space:]]*}"}"
    trimmed="${trimmed%"${trimmed##*[![:space:]]}"}"
    [[ -z "$trimmed" ]] && continue
    if [[ $first -eq 0 ]]; then
      out+=","
    fi
    out+="\"$(json_escape "$trimmed")\""
    first=0
  done
  out+="]"
  printf '%s' "$out"
}

# 判断元素是否存在于数组中
in_array() {
  local needle="$1"
  shift
  local item
  for item in "$@"; do
    if [[ "$item" == "$needle" ]]; then
      return 0
    fi
  done
  return 1
}

# 判断 ErrCode 是否应该触发处理：
# 1. 0 / -32768 / -65535 无论白名单还是黑名单模式一律不处理
# 2. blacklist 模式：不在黑名单中则处理；whitelist 模式：仅在白名单中才处理
should_handle_err_code() {
  local code="$1"
  if in_array "$code" "${ALWAYS_IGNORE_ERR_CODES[@]}"; then
    return 1
  fi
  if [[ "$ERR_CODE_FILTER_MODE" == "whitelist" ]]; then
    if (( ${#ERR_CODE_WHITELIST[@]} > 0 )) && in_array "$code" "${ERR_CODE_WHITELIST[@]}"; then
      return 0
    fi
    return 1
  fi
  # 默认 blacklist 模式
  if (( ${#ERR_CODE_BLACKLIST[@]} > 0 )) && in_array "$code" "${ERR_CODE_BLACKLIST[@]}"; then
    return 1
  fi
  return 0
}

# 冷却去重（Bash 4+ 关联数组；若老版本 Bash 3 则自动跳过限流）
HAS_ASSOC_ARRAY="false"
if (( BASH_VERSINFO[0] >= 4 )); then
  declare -A LAST_SENT_AT=()
  HAS_ASSOC_ARRAY="true"
fi

should_suppress_cooldown() {
  local key="$1"
  if [[ "$COOLDOWN_SECONDS" -le 0 || "$HAS_ASSOC_ARRAY" != "true" ]]; then
    return 1
  fi
  local now last
  now="$(date +%s)"
  last="${LAST_SENT_AT[$key]:-0}"
  if (( now - last < COOLDOWN_SECONDS )); then
    return 0
  fi
  LAST_SENT_AT[$key]="$now"
  return 1
}

# 构建 Webhook JSON 并发送
send_webhook() {
  local err_code="$1"
  local account_id="$2"
  local snippet="$3"

  local header_msg="检测到服务端错误响应 pb.MessageErrorNoti (ErrCode=${err_code}"
  if [[ -n "$account_id" ]]; then
    header_msg+=", AccountID=${account_id}"
  fi
  header_msg+=", LogFile=${LOG_FILE})："$'\n'"${snippet}"

  local users_json chats_json async_bool
  users_json="$(csv_to_json_array "$NOTIFY_USERS")"
  chats_json="$(csv_to_json_array "$NOTIFY_CHATS")"
  if [[ "$ASYNC_MODE" == "true" ]]; then
    async_bool="true"
  else
    async_bool="false"
  fi

  local payload
  payload="{\"branch\":\"$(json_escape "$GIT_BRANCH")\",\"message\":\"$(json_escape "$header_msg")\",\"source\":\"$(json_escape "$SOURCE_NAME")\",\"notify_users\":${users_json},\"notify_chats\":${chats_json},\"async\":${async_bool}"
  if [[ -n "$ENVIRONMENT" ]]; then
    payload+=",\"environment\":\"$(json_escape "$ENVIRONMENT")\""
  fi
  if [[ -n "$SERVICE_NAME" ]]; then
    payload+=",\"service\":\"$(json_escape "$SERVICE_NAME")\""
  fi
  payload+="}"

  if [[ "$DRY_RUN" == "true" ]]; then
    echo "================ DRY RUN 命中告警 ================"
    echo "ErrCode: ${err_code} | AccountID: ${account_id:-unknown} | Branch: ${GIT_BRANCH}"
    echo "--- 抓取日志片段 ---"
    printf '%s\n' "$snippet"
    echo "--- Webhook Payload ---"
    printf '%s\n' "$payload"
    echo "=================================================="
    return 0
  fi

  local curl_args=(
    -sS
    -X POST "$WEBHOOK_URL"
    -H "Content-Type: application/json"
    --max-time "$CURL_TIMEOUT"
    -w $'\nHTTP_STATUS:%{http_code}'
    -d "$payload"
  )
  if [[ -n "$WEBHOOK_TOKEN" ]]; then
    curl_args+=(-H "Authorization: Bearer ${WEBHOOK_TOKEN}")
  fi

  local resp http_code body
  if resp="$(curl "${curl_args[@]}" 2>&1)"; then
    http_code="${resp##*HTTP_STATUS:}"
    body="${resp%$'\n'HTTP_STATUS:*}"
    if [[ "$http_code" =~ ^2[0-9][0-9]$ ]]; then
      log_info "已推送至 AI 诊断接口 (HTTP ${http_code}, ErrCode=${err_code}, Account=${account_id:-unknown}): ${body}"
    else
      log_warn "推送 Webhook 返回异常状态 (HTTP ${http_code}, ErrCode=${err_code}): ${body}"
    fi
  else
    log_warn "调用 Webhook 接口失败 (ErrCode=${err_code}): ${resp}"
  fi
}

# ======================== 核心滑动窗口与日志处理 ========================

# BUFFER 仅保留当前行之前最近的 LOOKBACK_LINES 行（不含当前行）
BUFFER=()

process_line() {
  local line="$1"
  # 清理可能存在的 Windows CR 回车符与 ANSI 终端颜色码（原地展开，零子进程/子shell开销）
  line="${line%$'\r'}"
  if [[ "$line" == *$'\x1b'* ]]; then
    local ansi_re=$'\x1b\[[0-9;?]*[A-Za-z]'
    while [[ "$line" =~ $ansi_re ]]; do
      line="${line//"${BASH_REMATCH[0]}"/}"
    done
    line="${line//$'\x1b'/}"
  fi

  # 检测目标行：同时包含 "Dump Send" 与 "pb.MessageErrorNoti"
  if [[ "$line" == *"Dump Send"* && "$line" == *"pb.MessageErrorNoti"* ]]; then
    local err_code="0"
    if [[ "$line" =~ \"ErrCode\"[[:space:]]*:[[:space:]]*(-?[0-9]+) ]]; then
      err_code="${BASH_REMATCH[1]}"
    fi

    if should_handle_err_code "$err_code"; then
      # 提取账号 ID（如 "to  3000002912 *pb.MessageErrorNoti"）
      local account_id=""
      if [[ "$line" =~ to[[:space:]]+([0-9]+)[[:space:]]+\*?pb\.MessageErrorNoti ]]; then
        account_id="${BASH_REMATCH[1]}"
      fi

      # 在最近最多 LOOKBACK_LINES 行中，从后往前找最近的 "Dump Recv"
      # 优先匹配同一账号的 "Dump Recv"，若 10 行内无同账号则回退为任意最近的 "Dump Recv"
      local buf_len="${#BUFFER[@]}"
      local start_idx=0
      local same_acc_idx=-1
      local any_recv_idx=-1
      local i

      for (( i = buf_len - 1; i >= 0; i-- )); do
        if [[ "${BUFFER[$i]}" == *"Dump Recv"* ]]; then
          if (( any_recv_idx == -1 )); then
            any_recv_idx=$i
          fi
          if [[ -n "$account_id" && "${BUFFER[$i]}" == *"from ${account_id}"* ]]; then
            same_acc_idx=$i
            break
          fi
        fi
      done

      if (( same_acc_idx >= 0 )); then
        start_idx=$same_acc_idx
      elif (( any_recv_idx >= 0 )); then
        start_idx=$any_recv_idx
      else
        # 若前 10 行中未出现 Dump Recv，则保留已有窗口全部内容作为上下文
        start_idx=0
      fi

      # 拼接从命中的 Dump Recv 到当前行的完整日志
      local snippet=""
      for (( i = start_idx; i < buf_len; i++ )); do
        snippet+="${BUFFER[$i]}"$'\n'
      done
      snippet+="$line"

      # 冷却键：优先 ErrCode + 请求消息名（如 -1088:MessageHistoryMessageReq），避免同一类错误刷屏
      local req_name="unknown"
      if (( start_idx < buf_len )) && [[ "${BUFFER[$start_idx]}" =~ \*?(pb\.[A-Za-z0-9_]+) ]]; then
        req_name="${BASH_REMATCH[1]}"
      fi
      local cooldown_key="${err_code}:${req_name}"

      if should_suppress_cooldown "$cooldown_key"; then
        log_info "ErrCode=${err_code} (${req_name}) 处于 ${COOLDOWN_SECONDS}s 冷却窗口内，跳过重复推送"
      else
        send_webhook "$err_code" "$account_id" "$snippet"
      fi
    fi
  fi

  # 将当前行加入滑动窗口，保持最多 LOOKBACK_LINES 行
  BUFFER+=("$line")
  if (( ${#BUFFER[@]} > LOOKBACK_LINES )); then
    BUFFER=("${BUFFER[@]:1}")
  fi
}

# ======================== 主循环 ========================

if [[ "$ERR_CODE_FILTER_MODE" == "whitelist" ]]; then
  active_err_list="${ERR_CODE_WHITELIST[*]:-<empty>}"
else
  active_err_list="${ERR_CODE_BLACKLIST[*]:-<empty>}"
fi
log_info "启动日志错误监控: file=${LOG_FILE}, branch=${GIT_BRANCH}, notify_users=${NOTIFY_USERS}, filter_mode=${ERR_CODE_FILTER_MODE}(${active_err_list}), always_ignore=(${ALWAYS_IGNORE_ERR_CODES[*]}), lookback=${LOOKBACK_LINES}, webhook=${WEBHOOK_URL}"

if [[ "$REPLAY_MODE" == "true" ]]; then
  log_info "开始历史日志回放检查"
  while IFS= read -r line || [[ -n "$line" ]]; do
    process_line "$line"
  done < "$LOG_FILE"
  log_info "历史日志回放检查完毕"
else
  # tail -n 0 -F：从文件末尾开始追踪，并自动兼容日志按天/大小轮转重建
  while IFS= read -r line; do
    process_line "$line"
  done < <(tail -n 0 -F "$LOG_FILE")
fi
