#!/usr/bin/env bash
# 注意：本脚本已提供更稳定、支持多文件并发监控的 Go 实现（cmd/logwatcher / feishu-log-watcher），
#       生产环境推荐使用 configs/logwatcher.example.yaml + systemd 服务运行，本脚本保留作轻量参考。
# 实时监控游戏服日志中的 pb.MessageErrorNoti 异常错误码，
# 向前最多查找 10 行定位最近一条 Dump Recv 并截取到当前行，推送至飞书 AI 诊断 Webhook 接口。
#
# 用法示例：
#   1. 实时按前缀监控最新日志（适用于无软链、按小时切分如 gamesvr.log.20261207-19 的场景，整点自动无缝切换）：
#      ./scripts/watch_error_log.sh /path/to/twstable/gamesvr.log.
#      # 或显式指定 --prefix（等价）：
#      ./scripts/watch_error_log.sh --prefix /path/to/twstable/gamesvr.log.
#
#   2. 云主机经「飞书自定义机器人 Webhook」中转到内网 AI 机器人（零内网打洞）：
#      WEBHOOK_URL="https://open.feishu.cn/open-apis/bot/v2/hook/你的自定义机器人ID" \
#      FEISHU_WEBHOOK_SECRET="" \
#      GIT_BRANCH="dev/tw_dev" \
#      NOTIFY_USERS="example@papegames.net" \
#      ./scripts/watch_error_log.sh /path/to/twstable/gamesvr.log.
#
#   3. 内网直连本应用 Webhook 接口：
#      WEBHOOK_URL="http://127.0.0.1:8088/api/v1/webhook/diagnose" \
#      GIT_BRANCH="dev/tw_dev" \
#      NOTIFY_USERS="example@papegames.net" \
#      COOLDOWN_SECONDS=60 \
#      ./scripts/watch_error_log.sh /path/to/twstable/gamesvr.log.
#
#   4. 离线回放测试（不真正发请求，仅打印抓取内容与请求 JSON）：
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
WEBHOOK_TYPE="${WEBHOOK_TYPE:-auto}"                       # auto(按URL自动识别) / feishu(飞书自定义机器人) / bot(直连本应用)
FEISHU_WEBHOOK_SECRET="${FEISHU_WEBHOOK_SECRET:-}"         # 可选：飞书自定义机器人启用“签名校验”时的密钥
WEBHOOK_TOKEN="${WEBHOOK_TOKEN:-}"                         # 可选：直连本应用且启用 web.auth_token 时的令牌
GIT_BRANCH="${GIT_BRANCH:-dev/tw_dev}"
NOTIFY_USERS="${NOTIFY_USERS:-}"                           # 多个用逗号分隔，支持邮箱 / open_id / user_id
NOTIFY_CHATS="${NOTIFY_CHATS:-}"                           # 可选：同时通知的飞书群 chat_id，多个用逗号分隔
LOOKBACK_LINES="${LOOKBACK_LINES:-10}"                     # 最多往前查找的行数
ROTATE_CHECK_INTERVAL="${ROTATE_CHECK_INTERVAL:-5}"        # 前缀模式下每隔多少秒检查是否有更新的日志文件
COOLDOWN_SECONDS="${COOLDOWN_SECONDS:-60}"                 # 同 ErrCode 冷却时间（秒），设为 0 关闭限流
ASYNC_MODE="${ASYNC_MODE:-true}"                           # true=异步(202立即返回不阻塞监控)；false=同步等待AI结果
CURL_TIMEOUT="${CURL_TIMEOUT:-15}"                         # curl 超时秒数
SOURCE_NAME="${SOURCE_NAME:-log-watcher}"                  # 推送来源标识
ENVIRONMENT="${ENVIRONMENT:-}"                             # 可选：环境名（如 dev / prod）
SERVICE_NAME="${SERVICE_NAME:-}"                           # 可选：服务名

REPLAY_MODE="false"
DRY_RUN="false"
PREFIX_MODE="false"
LOG_TARGET=""
CURRENT_LOG_FILE=""

usage() {
  cat <<'EOF'
用法: watch_error_log.sh [选项] <日志文件路径或文件前缀>

示例:
  watch_error_log.sh /data/twstable/gamesvr.log.          # 自动按前缀追踪最新文件并在整点切换
  watch_error_log.sh --prefix /data/twstable/gamesvr.log  # 显式启用前缀模式
  watch_error_log.sh --replay --dry-run /tmp/sample.log   # 离线回放测试

选项:
  --prefix      强制按文件前缀匹配最新普通日志（当传入路径本身不存在时也会自动启用）
  --replay      从头读取一次日志文件并退出（用于测试/回放历史日志，默认实时监控）
  --dry-run     仅在终端打印命中的日志片段与将要发送的 JSON，不实际调用 Webhook
  -h, --help    显示帮助信息

错误码过滤配置（在脚本顶部直接修改）:
  ERR_CODE_FILTER_MODE  "blacklist"（黑名单）或 "whitelist"（白名单）
  ERR_CODE_BLACKLIST    黑名单模式忽略的错误码列表
  ERR_CODE_WHITELIST    白名单模式仅处理的错误码列表
  强制不处理错误码      0, -32768, -65535（两种模式下均永久忽略）

常用环境变量:
  WEBHOOK_URL            Webhook 地址（填飞书自定义机器人地址即自动走飞书中转模式）
  WEBHOOK_TYPE           推送格式: auto（默认）/ feishu / bot
  FEISHU_WEBHOOK_SECRET  可选，飞书自定义机器人“签名校验”密钥
  WEBHOOK_TOKEN          可选，直连本应用时的 web.auth_token 鉴权令牌
  GIT_BRANCH             问题对应分支名（默认: dev/tw_dev）
  NOTIFY_USERS           额外通知的飞书用户，逗号分隔（支持邮箱 / open_id / user_id）
  NOTIFY_CHATS           可选，额外通知的飞书群 chat_id，逗号分隔
  LOOKBACK_LINES         向前最多查找行数（默认: 10）
  ROTATE_CHECK_INTERVAL  前缀模式检查新文件的间隔秒数（默认: 5）
  COOLDOWN_SECONDS       相同 ErrCode 冷却秒数，防刷屏（默认: 60，0=不限流）
  ASYNC_MODE             仅 bot 模式有效：是否异步推送 true/false（默认: true）
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --prefix)
      PREFIX_MODE="true"
      shift
      ;;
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
      LOG_TARGET="$1"
      shift
      ;;
  esac
done

if [[ -z "$LOG_TARGET" ]]; then
  echo "[ERROR] 请指定要监控的日志文件路径或前缀" >&2
  usage >&2
  exit 1
fi

if [[ "$ERR_CODE_FILTER_MODE" != "blacklist" && "$ERR_CODE_FILTER_MODE" != "whitelist" ]]; then
  echo "[ERROR] ERR_CODE_FILTER_MODE 必须为 \"blacklist\" 或 \"whitelist\"，当前为: ${ERR_CODE_FILTER_MODE}" >&2
  exit 1
fi

# 当未显式传 --prefix 时：如果目标路径本身不是已存在的普通文件，自动视为前缀模式（如 gamesvr.log. 或无软链的 gamesvr.log）
if [[ "$PREFIX_MODE" != "true" && ! -f "$LOG_TARGET" ]]; then
  PREFIX_MODE="true"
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
  if [[ -z "$csv" ]]; then
    printf '[]'
    return
  fi

  local IFS=','
  local items=()
  local item trimmed first=1
  local out="["

  read -r -a items <<< "$csv" || true
  if (( ${#items[@]} > 0 )); then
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
  fi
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

# 识别实际推送模式：feishu（飞书自定义机器人中转）或 bot（直连本应用 Webhook）
resolve_webhook_mode() {
  case "$WEBHOOK_TYPE" in
    feishu|bot)
      printf '%s' "$WEBHOOK_TYPE"
      return
      ;;
    auto|"")
      if [[ "$WEBHOOK_URL" == *"/open-apis/bot/v2/hook/"* ]]; then
        printf 'feishu'
      else
        printf 'bot'
      fi
      return
      ;;
    *)
      printf 'bot'
      return
      ;;
  esac
}

# 生成飞书自定义机器人 HMAC-SHA256 签名（官方规范：以 "timestamp\nsecret" 为密钥对空字符串签名后 Base64）
feishu_gen_sign() {
  local ts="$1"
  local secret="$2"
  printf '' | openssl dgst -sha256 -hmac "${ts}"$'\n'"${secret}" -binary | base64 | tr -d '\r\n'
}

# 合并 NOTIFY_USERS 与 NOTIFY_CHATS 为逗号分隔字符串（去除空项）
merge_notify_csv() {
  local raw="${NOTIFY_USERS},${NOTIFY_CHATS}"
  local IFS=','
  local items=()
  local item trimmed out=""
  read -r -a items <<< "$raw" || true
  if (( ${#items[@]} > 0 )); then
    for item in "${items[@]}"; do
      trimmed="${item#"${item%%[![:space:]]*}"}"
      trimmed="${trimmed%"${trimmed##*[![:space:]]}"}"
      [[ -z "$trimmed" ]] && continue
      if [[ -n "$out" ]]; then
        out+=","
      fi
      out+="$trimmed"
    done
  fi
  printf '%s' "$out"
}

# 构建 Webhook JSON 并发送（同时支持 feishu 自定义机器人中转与 bot 直连）
send_webhook() {
  local err_code="$1"
  local account_id="$2"
  local snippet="$3"

  local mode
  mode="$(resolve_webhook_mode)"

  local payload=""
  if [[ "$mode" == "feishu" ]]; then
    local tags="[告警]"
    if [[ -n "$GIT_BRANCH" ]]; then
      tags+=" [branch=${GIT_BRANCH}]"
    fi
    local notify_csv
    notify_csv="$(merge_notify_csv)"
    if [[ -n "$notify_csv" ]]; then
      tags+=" [notify=${notify_csv}]"
    fi

    local feishu_text="${tags} pb.MessageErrorNoti ErrCode=${err_code}"
    if [[ -n "$account_id" ]]; then
      feishu_text+=" AccountID=${account_id}"
    fi
    feishu_text+=$'\n'"日志来源: ${CURRENT_LOG_FILE}"
    if [[ -n "$ENVIRONMENT" || -n "$SERVICE_NAME" ]]; then
      feishu_text+=" (env=${ENVIRONMENT:-default}, service=${SERVICE_NAME:-default})"
    fi
    feishu_text+=$'\n'"${snippet}"

    local sign_fields=""
    if [[ -n "$FEISHU_WEBHOOK_SECRET" ]]; then
      local ts sign
      ts="$(date +%s)"
      sign="$(feishu_gen_sign "$ts" "$FEISHU_WEBHOOK_SECRET")"
      sign_fields="\"timestamp\":\"${ts}\",\"sign\":\"$(json_escape "$sign")\","
    fi
    payload="{${sign_fields}\"msg_type\":\"text\",\"content\":{\"text\":\"$(json_escape "$feishu_text")\"}}"
  else
    local header_msg="检测到服务端错误响应 pb.MessageErrorNoti (ErrCode=${err_code}"
    if [[ -n "$account_id" ]]; then
      header_msg+=", AccountID=${account_id}"
    fi
    header_msg+=", LogFile=${CURRENT_LOG_FILE})："$'\n'"${snippet}"

    local users_json chats_json async_bool
    users_json="$(csv_to_json_array "$NOTIFY_USERS")"
    chats_json="$(csv_to_json_array "$NOTIFY_CHATS")"
    if [[ "$ASYNC_MODE" == "true" ]]; then
      async_bool="true"
    else
      async_bool="false"
    fi

    payload="{\"branch\":\"$(json_escape "$GIT_BRANCH")\",\"message\":\"$(json_escape "$header_msg")\",\"source\":\"$(json_escape "$SOURCE_NAME")\",\"notify_users\":${users_json},\"notify_chats\":${chats_json},\"async\":${async_bool}"
    if [[ -n "$ENVIRONMENT" ]]; then
      payload+=",\"environment\":\"$(json_escape "$ENVIRONMENT")\""
    fi
    if [[ -n "$SERVICE_NAME" ]]; then
      payload+=",\"service\":\"$(json_escape "$SERVICE_NAME")\""
    fi
    payload+="}"
  fi

  if [[ "$DRY_RUN" == "true" ]]; then
    echo "================ DRY RUN 命中告警 ================"
    echo "Mode: ${mode} | ErrCode: ${err_code} | AccountID: ${account_id:-unknown} | Branch: ${GIT_BRANCH}"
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
  if [[ "$mode" == "bot" && -n "$WEBHOOK_TOKEN" ]]; then
    curl_args+=(-H "Authorization: Bearer ${WEBHOOK_TOKEN}")
  fi

  local resp http_code body
  if resp="$(curl "${curl_args[@]}" 2>&1)"; then
    http_code="${resp##*HTTP_STATUS:}"
    body="${resp%$'\n'HTTP_STATUS:*}"
    if [[ "$http_code" =~ ^2[0-9][0-9]$ ]]; then
      if [[ "$mode" == "feishu" ]] && [[ "$body" =~ \"code\"[[:space:]]*:[[:space:]]*([1-9][0-9]*) ]]; then
        log_warn "飞书自定义机器人返回业务错误 (code=${BASH_REMATCH[1]}, ErrCode=${err_code}): ${body}"
      else
        log_info "已推送至 ${mode} Webhook (HTTP ${http_code}, ErrCode=${err_code}, Account=${account_id:-unknown}): ${body}"
      fi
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
  if (( LOOKBACK_LINES <= 0 )); then
    BUFFER=()
  else
    BUFFER+=("$line")
    if (( ${#BUFFER[@]} > LOOKBACK_LINES )); then
      BUFFER=("${BUFFER[@]:1}")
    fi
  fi
}

# ======================== 前缀最新文件查找与切换管理 ========================

# 查找匹配指定前缀的最新普通日志文件（mtime 倒序优先，同秒按文件名倒序；跳过压缩包和临时文件）
find_latest_by_prefix() {
  local prefix="$1"
  local dir base
  dir="$(dirname -- "$prefix")"
  base="$(basename -- "$prefix")"
  [[ -d "$dir" ]] || return 1

  local shopt_was_set="false"
  shopt -q nullglob && shopt_was_set="true"
  shopt -s nullglob

  local candidates=()
  local f
  for f in "${dir}/${base}"*; do
    [[ -f "$f" ]] || continue
    case "$f" in
      *.gz|*.tgz|*.zip|*.tar|*.bz2|*.xz|*.zst|*.tmp|*.part|*.swp)
        continue
        ;;
    esac
    candidates+=("$f")
  done

  if [[ "$shopt_was_set" != "true" ]]; then
    shopt -u nullglob
  fi

  (( ${#candidates[@]} > 0 )) || return 1

  # 优先使用 stat 获取精确 mtime 并按“mtime 倒序 + 文件名倒序”排序，兼容 GNU 与 BSD/macOS
  local latest=""
  if latest="$(stat -c '%Y %n' -- "${candidates[@]}" 2>/dev/null | sort -k1,1nr -k2,2r 2>/dev/null | head -n 1 | cut -d' ' -f2-)" && [[ -n "$latest" ]]; then
    printf '%s' "$latest"
    return 0
  fi
  if latest="$(stat -f '%m %N' -- "${candidates[@]}" 2>/dev/null | sort -k1,1nr -k2,2r 2>/dev/null | head -n 1 | cut -d' ' -f2-)" && [[ -n "$latest" ]]; then
    printf '%s' "$latest"
    return 0
  fi
  latest="$(ls -1t -- "${candidates[@]}" 2>/dev/null | head -n 1)"
  [[ -n "$latest" ]] || return 1
  printf '%s' "$latest"
}

TAIL_PID=""

stop_tail() {
  if [[ -n "${TAIL_PID:-}" ]]; then
    exec 3<&- 2>/dev/null || true
    kill "$TAIL_PID" 2>/dev/null || true
    wait "$TAIL_PID" 2>/dev/null || true
    TAIL_PID=""
  fi
}

# start_mode: "end" 表示从文件末尾开始追（-n 0）；"start" 表示从第 1 行开始读（-n +1，用于新切出的整点文件防漏行）
start_tail() {
  local file="$1"
  local start_mode="$2"
  stop_tail

  local n_arg="0"
  if [[ "$start_mode" == "start" ]]; then
    n_arg="+1"
  fi
  CURRENT_LOG_FILE="$file"
  # 使用 exec tail 让 $! 直接指向 tail 进程本身，且 -F 兼容 rsync 原子替换 inode
  exec 3< <(exec tail -n "$n_arg" -F "$file" 2>/dev/null)
  TAIL_PID=$!
}

cleanup() {
  stop_tail
}
trap cleanup EXIT INT TERM

# ======================== 主循环 ========================

if [[ "$ERR_CODE_FILTER_MODE" == "whitelist" ]]; then
  if (( ${#ERR_CODE_WHITELIST[@]} > 0 )); then
    active_err_list="${ERR_CODE_WHITELIST[*]}"
  else
    active_err_list="<empty>"
  fi
else
  if (( ${#ERR_CODE_BLACKLIST[@]} > 0 )); then
    active_err_list="${ERR_CODE_BLACKLIST[*]}"
  else
    active_err_list="<empty>"
  fi
fi

if [[ "$REPLAY_MODE" == "true" ]]; then
  if [[ "$PREFIX_MODE" == "true" ]]; then
    if ! CURRENT_LOG_FILE="$(find_latest_by_prefix "$LOG_TARGET")"; then
      echo "[ERROR] 未找到匹配前缀 ${LOG_TARGET}* 的日志文件" >&2
      exit 1
    fi
  else
    CURRENT_LOG_FILE="$LOG_TARGET"
  fi

  log_info "启动历史日志回放: mode=$(resolve_webhook_mode), file=${CURRENT_LOG_FILE}, branch=${GIT_BRANCH}, filter_mode=${ERR_CODE_FILTER_MODE}(${active_err_list}), always_ignore=(${ALWAYS_IGNORE_ERR_CODES[*]}), webhook=${WEBHOOK_URL}"
  while IFS= read -r line || [[ -n "$line" ]]; do
    process_line "$line"
  done < "$CURRENT_LOG_FILE"
  log_info "历史日志回放检查完毕"
  exit 0
fi

if [[ "$PREFIX_MODE" == "true" ]]; then
  log_info "启动前缀日志监控: mode=$(resolve_webhook_mode), prefix=${LOG_TARGET}*, check_interval=${ROTATE_CHECK_INTERVAL}s, branch=${GIT_BRANCH}, notify_users=${NOTIFY_USERS}, filter_mode=${ERR_CODE_FILTER_MODE}(${active_err_list}), always_ignore=(${ALWAYS_IGNORE_ERR_CODES[*]}), lookback=${LOOKBACK_LINES}, webhook=${WEBHOOK_URL}"

  # 若启动时目录尚无匹配文件，持续等待直至首个匹配文件出现（出现后从第 1 行读起）
  first_start_mode="end"
  while ! CURRENT_LOG_FILE="$(find_latest_by_prefix "$LOG_TARGET")"; do
    log_info "等待匹配前缀 ${LOG_TARGET}* 的日志文件出现..."
    first_start_mode="start"
    sleep "$ROTATE_CHECK_INTERVAL"
  done

  log_info "锁定当前最新日志文件: ${CURRENT_LOG_FILE} (mode=${first_start_mode})"
  start_tail "$CURRENT_LOG_FILE" "$first_start_mode"
  last_check_sec=$SECONDS

  while true; do
    if IFS= read -r -t 1 line <&3; then
      process_line "$line"
    else
      rc=$?
      # rc <= 128 通常表示 tail 进程意外退出 (EOF)，等待一小会儿并触发重新检查/重连
      if (( rc <= 128 )); then
        log_warn "日志读取流中断 (rc=${rc})，尝试重新挂载最新日志文件"
        sleep 1
        if latest_file="$(find_latest_by_prefix "$LOG_TARGET")"; then
          if [[ "$latest_file" != "$CURRENT_LOG_FILE" ]]; then
            BUFFER=()
            log_info "检测到新日志文件，切换监控: ${CURRENT_LOG_FILE} -> ${latest_file}"
            start_tail "$latest_file" "start"
          else
            start_tail "$CURRENT_LOG_FILE" "end"
          fi
        fi
        last_check_sec=$SECONDS
        continue
      fi
    fi

    # 定期检查是否产生了更新的前缀日志文件（如整点切分出 gamesvr.log.20261207-20）
    if (( SECONDS - last_check_sec >= ROTATE_CHECK_INTERVAL )); then
      last_check_sec=$SECONDS
      if latest_file="$(find_latest_by_prefix "$LOG_TARGET")"; then
        if [[ "$latest_file" != "$CURRENT_LOG_FILE" ]]; then
          log_info "检测到更新的日志文件，无缝切换监控: ${CURRENT_LOG_FILE} -> ${latest_file}"
          BUFFER=()
          start_tail "$latest_file" "start"
        fi
      fi
    fi
  done
else
  CURRENT_LOG_FILE="$LOG_TARGET"
  log_info "启动单文件日志监控: mode=$(resolve_webhook_mode), file=${CURRENT_LOG_FILE}, branch=${GIT_BRANCH}, notify_users=${NOTIFY_USERS}, filter_mode=${ERR_CODE_FILTER_MODE}(${active_err_list}), always_ignore=(${ALWAYS_IGNORE_ERR_CODES[*]}), lookback=${LOOKBACK_LINES}, webhook=${WEBHOOK_URL}"
  # tail -n 0 -F：从文件末尾开始追踪，并自动兼容日志轮转重建
  while IFS= read -r line; do
    process_line "$line"
  done < <(tail -n 0 -F "$CURRENT_LOG_FILE")
fi
