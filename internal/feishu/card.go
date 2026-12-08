package feishu

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"feishu-alert-bot/internal/model"
)

type cardPayload struct {
	Config   cardConfig `json:"config"`
	Header   cardHeader `json:"header"`
	Elements []any      `json:"elements"`
}

type cardConfig struct {
	WideScreenMode bool `json:"wide_screen_mode"`
	UpdateMulti    bool `json:"update_multi"`
}

type cardHeader struct {
	Title    cardText `json:"title"`
	Template string   `json:"template"`
}

type cardText struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

// BuildAnalyzingCard 构建「正在分析中」占位卡片（支持后续 Patch 原地更新）。
func BuildAnalyzingCard(group model.GroupContext) (string, error) {
	scope := formatGroupScope(group)
	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: "⏳ AI 正在分析告警..."},
			Template: "wathet",
		},
		Elements: []any{
			markdownElem(fmt.Sprintf("已收到告警消息，正在结合配置上下文进行智能诊断，请稍候。\n\n**当前定位上下文**：%s", scope)),
		},
	}
	return marshalCard(card)
}

// BuildDiagnosisCard 构建彩色分级 AI 诊断结果卡片（包含代码分支与定位引用）。
func BuildDiagnosisCard(res *model.DiagnosisResult) (string, error) {
	return buildDiagnosisCardWithOrigin(res, "", "")
}

// BuildWebhookDiagnosisCard 构建由 Webhook 或网页触发并主动推送到飞书群/用户的诊断卡片（附带触发来源与告警摘要）。
func BuildWebhookDiagnosisCard(res *model.DiagnosisResult, source, alertMessage string) (string, error) {
	return buildDiagnosisCardWithOrigin(res, source, alertMessage)
}

func buildDiagnosisCardWithOrigin(res *model.DiagnosisResult, source, alertMessage string) (string, error) {
	if res == nil {
		return BuildErrorCard(model.GroupContext{}, "诊断结果为空")
	}

	sev := model.NormalizeSeverity(string(res.Severity))
	template, sevLabel := severityStyle(sev)

	title := fmt.Sprintf("🤖 AI 告警诊断结果 [%s]", sevLabel)
	var elements []any

	// 顶部环境与分支标签
	var metaParts []string
	if source != "" {
		metaParts = append(metaParts, "**触发来源**："+source)
	}
	if res.GroupName != "" {
		metaParts = append(metaParts, "**群配置**："+res.GroupName)
	}
	if res.Environment != "" {
		metaParts = append(metaParts, "**环境**："+res.Environment)
	}
	if res.Service != "" {
		metaParts = append(metaParts, "**服务**："+res.Service)
	}
	if res.GitBranch != "" {
		branchInfo := "`" + res.GitBranch + "`"
		if res.CommitShortSHA != "" {
			branchInfo += " (`" + res.CommitShortSHA + "`)"
		}
		metaParts = append(metaParts, "**分析分支**："+branchInfo)
	}
	if len(metaParts) > 0 {
		elements = append(elements, markdownElem(strings.Join(metaParts, "  |  ")), hrElem())
	}

	// 主动推送场景下没有被引用的原消息，在顶部附带一段精简的告警原文摘要便于收件人理解背景
	if alertPreview := strings.TrimSpace(alertMessage); alertPreview != "" {
		elements = append(elements, markdownElem("**📨 原始问题消息**\n```\n"+truncateForCard(alertPreview, 2000)+"\n```"), hrElem())
	}

	// 若为非 JSON 降级内容，直接渲染 Markdown
	if res.RawMarkdown != "" && res.Summary == "" && len(res.RootCauses) == 0 {
		elements = append(elements, markdownElem(truncateForCard(res.RawMarkdown, 18000)))
	} else {
		if res.Summary != "" {
			elements = append(elements, markdownElem("**📋 告警摘要**\n"+res.Summary))
		}
		if len(res.RootCauses) > 0 {
			elements = append(elements, hrElem(), markdownElem("**🔍 可能根因**\n"+formatNumberedList(res.RootCauses)))
		}
		if len(res.CodeReferences) > 0 {
			elements = append(elements, hrElem(), markdownElem("**📂 相关代码定位**\n"+formatCodeRefs(res.CodeReferences)))
		}
		if len(res.CheckSteps) > 0 {
			elements = append(elements, hrElem(), markdownElem("**🛠️ 建议排查步骤**\n"+formatNumberedList(res.CheckSteps)))
		}
		if len(res.Suggestions) > 0 {
			elements = append(elements, hrElem(), markdownElem("**✅ 处置与修复建议**\n"+formatNumberedList(res.Suggestions)))
		}
	}

	// 底部统计 Note
	var footParts []string
	if res.Model != "" {
		footParts = append(footParts, "模型: "+res.Model)
	}
	if res.ToolCallsCount > 0 {
		footParts = append(footParts, fmt.Sprintf("代码检索: %d 次", res.ToolCallsCount))
	}
	if res.Duration > 0 {
		footParts = append(footParts, fmt.Sprintf("耗时: %s", res.Duration.Round(100*time.Millisecond)))
	}
	if len(footParts) > 0 {
		elements = append(elements, hrElem(), noteElem(strings.Join(footParts, " · ")))
	}

	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: title},
			Template: template,
		},
		Elements: elements,
	}
	return marshalCard(card)
}

// BuildGroupInfoCard 构建响应 @机器人 /info 的群配置与分支状态卡片。
func BuildGroupInfoCard(chatID string, group model.GroupContext, allowed bool, commit *model.CommitInfo, gitErr error) (string, error) {
	status := "✅ 已配置专属路由"
	template := "green"
	if !group.Configured {
		if allowed {
			status = "ℹ️ 未单独配置（使用默认兜底配置）"
			template = "blue"
		} else {
			status = "⚠️ 未配置该群路由（当前不会自动分析告警）"
			template = "orange"
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**当前群 Chat ID**：`%s`\n", chatID)
	fmt.Fprintf(&b, "**路由状态**：%s\n", status)
	fmt.Fprintf(&b, "**群名称**：%s\n", fallbackText(group.Name, "未命名"))
	if group.Environment != "" {
		fmt.Fprintf(&b, "**环境**：%s\n", group.Environment)
	}
	if group.Service != "" {
		fmt.Fprintf(&b, "**服务**：%s\n", group.Service)
	}
	fmt.Fprintf(&b, "**触发模式**：`%s`\n", fallbackText(group.TriggerMode, "auto"))
	fmt.Fprintf(&b, "**Git 分支**：`%s`\n", fallbackText(group.GitBranch, "未配置"))

	repoDisplay := group.GitLocalPath
	if repoDisplay == "" {
		repoDisplay = group.GitRepoURL
	}
	fmt.Fprintf(&b, "**Git 仓库**：`%s`\n", fallbackText(repoDisplay, "未配置（仅纯文本分析）"))

	if commit != nil {
		fmt.Fprintf(&b, "**分支最新提交**：`%s` %s（%s · %s）\n", commit.ShortSHA, commit.Subject, commit.Author, commit.Date)
	} else if gitErr != nil {
		fmt.Fprintf(&b, "**仓库状态**：⚠️ %s\n", gitErr.Error())
	}

	if !group.Configured {
		b.WriteString("\n可将上方 `chat_id` 添加至 `config.yaml` 的 `groups` 节点下，为该群绑定专属的 `git_branch` 参数。")
	}

	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: "ℹ️ 当前群告警路由配置"},
			Template: template,
		},
		Elements: []any{
			markdownElem(strings.TrimSpace(b.String())),
		},
	}
	return marshalCard(card)
}

// ConfigChange 表示通过 /set 命令变更的单个配置项明细。
type ConfigChange struct {
	Key      string
	OldValue string
	NewValue string
}

// BuildHelpCard 构建响应 /help 的可用命令帮助卡片。
func BuildHelpCard(chatType string, group model.GroupContext) (string, error) {
	prefix := "@机器人 "
	if chatType == "p2p" {
		prefix = ""
	}

	var b strings.Builder
	b.WriteString("支持以下内置命令与交互方式：\n\n")
	fmt.Fprintf(&b, "1. **`%s/help`** — 显示当前可用的命令与使用说明\n", prefix)
	fmt.Fprintf(&b, "2. **`%s/info`**（或 `/chatid`）— 查看当前会话的 `chat_id`、绑定的 Git 仓库、分支与最新提交\n", prefix)
	fmt.Fprintf(&b, "3. **`%s/set key1=value1 key2=value2`** — 动态修改当前会话的群配置参数（含空格请用引号包裹）\n", prefix)
	b.WriteString("   - 支持的 key：`name`、`environment`、`service`、`git_repo_url`、`git_local_path`、`git_branch`、`trigger_mode`、`extra_prompt`\n")
	fmt.Fprintf(&b, "   - 示例：`%s/set git_branch=release/v2.3 environment=staging trigger_mode=mention_only`\n", prefix)
	fmt.Fprintf(&b, "4. **`%s/save [自定义名称]`** — 若配置文件有写权限，将当前会话配置保存到 `config.yaml` 的 `groups`（未指定名称时自动获取群名或用户昵称）\n", prefix)
	if chatType == "p2p" {
		b.WriteString("5. **告警诊断** — 直接发送报错日志/堆栈，或引用某条消息追问，AI 将结合对应分支源码自动分析根因\n")
	} else {
		b.WriteString("5. **告警诊断** — 发送告警消息、引用某条告警并 `@机器人`、或直接发送纯 `@机器人`（自动分析群最近一条消息），AI 将结合对应分支源码自动分析根因\n")
	}

	if group.GitBranch != "" {
		fmt.Fprintf(&b, "\n当前分析分支：`%s`", group.GitBranch)
	} else {
		b.WriteString("\n当前分析分支：`未配置`")
	}

	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: "📖 机器人可用命令帮助"},
			Template: "blue",
		},
		Elements: []any{
			markdownElem(b.String()),
		},
	}
	return marshalCard(card)
}

// BuildSetConfigCard 构建响应 /set key=value 修改会话配置的结果或错误提示卡片。
func BuildSetConfigCard(chatID string, group model.GroupContext, changes []ConfigChange, commit *model.CommitInfo, errMsg string) (string, error) {
	if errMsg != "" {
		var b strings.Builder
		fmt.Fprintf(&b, "**设置失败**：%s\n\n", errMsg)
		fmt.Fprintf(&b, "**当前生效分支**：`%s`\n", fallbackText(group.GitBranch, "未配置"))
		fmt.Fprintf(&b, "**当前会话 Chat ID**：`%s`\n", chatID)
		b.WriteString("\n**支持的 key**：`name`、`environment`、`service`、`git_repo_url`、`git_local_path`、`git_branch`、`trigger_mode`、`extra_prompt`")
		b.WriteString("\n**用法示例**：`/set git_branch=release/v2.3 service=order-service`")

		card := cardPayload{
			Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
			Header: cardHeader{
				Title:    cardText{Tag: "plain_text", Content: "⚠️ 会话配置修改未生效"},
				Template: "orange",
			},
			Elements: []any{
				markdownElem(b.String()),
			},
		}
		return marshalCard(card)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**会话名称**：%s\n", fallbackText(group.Name, chatID))
	if len(changes) > 0 {
		b.WriteString("**变更明细**：\n")
		for _, ch := range changes {
			fmt.Fprintf(&b, "- `%s`: `%s` → **`%s`**\n", ch.Key, fallbackText(ch.OldValue, "空"), fallbackText(ch.NewValue, "空"))
		}
	}
	if commit != nil {
		fmt.Fprintf(&b, "\n**最新提交**：`%s` %s（%s · %s）\n", commit.ShortSHA, commit.Subject, commit.Author, commit.Date)
	}

	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: "✅ 已更新当前会话配置"},
			Template: "green",
		},
		Elements: []any{
			markdownElem(strings.TrimSpace(b.String())),
			hrElem(),
			noteElem("说明：修改在当前服务运行期间立即生效；发送 /save 可持久化写入 config.yaml 的 groups 配置。"),
		},
	}
	return marshalCard(card)
}

// BuildSaveConfigCard 构建响应 /save 持久化当前会话配置的结果卡片。
func BuildSaveConfigCard(chatID string, group model.GroupContext, savedPath string, errMsg string) (string, error) {
	if errMsg != "" {
		var b strings.Builder
		fmt.Fprintf(&b, "**保存失败**：%s\n\n", errMsg)
		if savedPath != "" {
			fmt.Fprintf(&b, "**目标配置文件**：`%s`\n", savedPath)
		}
		fmt.Fprintf(&b, "**当前会话 Chat ID**：`%s`\n", chatID)
		if group.GitBranch != "" {
			fmt.Fprintf(&b, "**当前生效分支**：`%s`\n", group.GitBranch)
		}

		card := cardPayload{
			Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
			Header: cardHeader{
				Title:    cardText{Tag: "plain_text", Content: "⚠️ 保存会话配置失败"},
				Template: "orange",
			},
			Elements: []any{
				markdownElem(strings.TrimSpace(b.String())),
			},
		}
		return marshalCard(card)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**会话 Chat ID**：`%s`\n", chatID)
	fmt.Fprintf(&b, "**会话名称**：%s\n", fallbackText(group.Name, chatID))
	fmt.Fprintf(&b, "**Git 分支**：`%s`\n", fallbackText(group.GitBranch, "未配置"))
	if group.TriggerMode != "" {
		fmt.Fprintf(&b, "**触发模式**：`%s`\n", group.TriggerMode)
	}
	if savedPath != "" {
		fmt.Fprintf(&b, "**已更新文件**：`%s`\n", savedPath)
	}

	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: "✅ 已保存当前会话配置到配置文件"},
			Template: "green",
		},
		Elements: []any{
			markdownElem(strings.TrimSpace(b.String())),
			hrElem(),
			noteElem("说明：已同步更新 config.yaml 的 groups 节点并即时生效，服务重启后配置仍将保留。"),
		},
	}
	return marshalCard(card)
}

// BuildNoticeCard 构建一般性的提示卡片（例如纯 @机器人 但找不到可分析的最近消息）。
func BuildNoticeCard(title, body string) (string, error) {
	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: title},
			Template: "blue",
		},
		Elements: []any{
			markdownElem(body),
		},
	}
	return marshalCard(card)
}

// BuildErrorCard 构建诊断失败提示卡片。
func BuildErrorCard(group model.GroupContext, errMsg string) (string, error) {
	scope := formatGroupScope(group)
	body := fmt.Sprintf("抱歉，本次 AI 告警分析未能完成。\n\n**上下文**：%s\n**错误详情**：`%s`\n\n请检查大模型配置、网络连通性或稍后重新 `@机器人` 重试。", scope, truncateForCard(errMsg, 1000))
	card := cardPayload{
		Config: cardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: "⚠️ AI 告警分析失败"},
			Template: "carmine",
		},
		Elements: []any{
			markdownElem(body),
		},
	}
	return marshalCard(card)
}

func severityStyle(s model.Severity) (template string, label string) {
	switch s {
	case model.SeverityCritical:
		return "red", "严重 CRITICAL"
	case model.SeverityHigh:
		return "orange", "高危 HIGH"
	case model.SeverityMedium:
		return "wathet", "中危 MEDIUM"
	case model.SeverityLow:
		return "turquoise", "低危 LOW"
	default:
		return "blue", "诊断完成"
	}
}

func formatGroupScope(group model.GroupContext) string {
	var parts []string
	if group.Name != "" {
		parts = append(parts, group.Name)
	}
	if group.GitBranch != "" {
		parts = append(parts, "分支 `"+group.GitBranch+"`")
	}
	if len(parts) == 0 {
		return "通用模式"
	}
	return strings.Join(parts, " · ")
}

func formatNumberedList(items []string) string {
	var lines []string
	for i, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, item))
	}
	return strings.Join(lines, "\n")
}

func formatCodeRefs(refs []model.CodeReference) string {
	var lines []string
	for _, ref := range refs {
		loc := ref.File
		if ref.Line != "" {
			loc += ":" + ref.Line
		}
		if ref.Reason != "" {
			lines = append(lines, fmt.Sprintf("- `%s` — %s", loc, ref.Reason))
		} else {
			lines = append(lines, fmt.Sprintf("- `%s`", loc))
		}
	}
	return strings.Join(lines, "\n")
}

func markdownElem(content string) map[string]any {
	return map[string]any{
		"tag":     "markdown",
		"content": content,
	}
}

func hrElem() map[string]any {
	return map[string]any{"tag": "hr"}
}

func noteElem(text string) map[string]any {
	return map[string]any{
		"tag": "note",
		"elements": []map[string]any{
			{"tag": "plain_text", "content": text},
		},
	}
}

func fallbackText(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func truncateForCard(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "\n...(内容过长已截断)"
}

func marshalCard(card cardPayload) (string, error) {
	b, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("marshal feishu card: %w", err)
	}
	return string(b), nil
}
