package model

import "time"

// Severity 表示告警或诊断结果的严重程度。
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
	SeverityUnknown  Severity = "unknown"
)

// NormalizeSeverity 将模型输出的严重等级归一化为标准枚举值。
func NormalizeSeverity(raw string) Severity {
	switch raw {
	case "critical", "CRITICAL", "P0", "p0", "严重", "致命":
		return SeverityCritical
	case "high", "HIGH", "P1", "p1", "高", "紧急":
		return SeverityHigh
	case "medium", "MEDIUM", "P2", "p2", "中", "警告", "warning", "WARNING":
		return SeverityMedium
	case "low", "LOW", "P3", "p3", "低", "提示", "info", "INFO":
		return SeverityLow
	default:
		return SeverityUnknown
	}
}

// IncomingMessage 表示从飞书事件解析后的标准化消息。
type IncomingMessage struct {
	EventID     string
	MessageID   string
	ParentID    string // 被引用回复的父消息 ID（仅回复消息场景有值）
	ChatID      string
	ChatType    string // "group" 或 "p2p"
	SenderID    string // 发送者 open_id（若是用户或应用机器人）
	SenderType  string // "user" / "app" 等
	MsgType     string // "text" / "post" / "interactive"
	RawContent  string
	PlainText   string // 抽取后的纯文本内容
	IsMentioned bool   // 是否 @了本机器人
	Command     string // 内置命令（如 "/help"、"/info"、"/set"、"/save"），非命令时为空
	CommandArgs string // 内置命令参数（如 "/set git_branch=release/v2.3" 中的参数部分）
	ReceivedAt  time.Time
}

// GroupContext 表示根据 chat_id 路由匹配后的群专属上下文（含 Git 仓库与分支参数）。
type GroupContext struct {
	ChatID       string
	Name         string
	Environment  string
	Service      string
	GitRepoURL   string
	GitLocalPath string
	GitBranch    string
	TriggerMode  string
	ExtraPrompt  string
	Configured   bool
}

// HasGitSource 判断该群配置是否关联了可用的 Git 仓库来源与分支。
func (g GroupContext) HasGitSource() bool {
	return (g.GitLocalPath != "" || g.GitRepoURL != "") && g.GitBranch != ""
}

// CodeReference 表示 AI 定位到的相关代码位置。
type CodeReference struct {
	File   string `json:"file"`
	Line   string `json:"line"`
	Reason string `json:"reason"`
}

// CommitInfo 表示 Git 分支最新提交的简要信息。
type CommitInfo struct {
	ShortSHA string
	Subject  string
	Author   string
	Date     string
}

// DiagnosisResult 表示 AI 对告警的最终诊断结果。
type DiagnosisResult struct {
	Summary        string          `json:"summary"`
	Severity       Severity        `json:"severity"`
	RootCauses     []string        `json:"root_causes"`
	CodeReferences []CodeReference `json:"code_references"`
	CheckSteps     []string        `json:"check_steps"`
	Suggestions    []string        `json:"suggestions"`

	// 运行时元数据（不要求模型直接输出）
	RawMarkdown    string        `json:"-"`
	GroupName      string        `json:"-"`
	Environment    string        `json:"-"`
	Service        string        `json:"-"`
	GitBranch      string        `json:"-"`
	CommitShortSHA string        `json:"-"`
	Model          string        `json:"-"`
	ToolCallsCount int           `json:"-"`
	Duration       time.Duration `json:"-"`
}
