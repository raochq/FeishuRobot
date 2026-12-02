package ai

import (
	"context"

	"feishu-alert-bot/internal/model"
)

// CodeToolset 定义绑定到当前群指定 Git 分支的只读代码查询工具接口。
type CodeToolset interface {
	Branch() string
	SearchCode(ctx context.Context, query, pathGlob string, maxResults int) (string, error)
	ReadFile(ctx context.Context, filePath string, startLine, endLine int) (string, error)
	ListFiles(ctx context.Context, dirPath string, maxFiles int) (string, error)
	RecentCommits(ctx context.Context, filePath string, limit int) (string, error)
}

// AnalyzeRequest 封装单次 AI 诊断所需的完整输入上下文。
type AnalyzeRequest struct {
	Message          *model.IncomingMessage
	Group            model.GroupContext
	CommitShortSHA   string
	PreloadedContext string
	Tools            CodeToolset
}

// Analyzer 定义 AI 诊断抽象接口，方便单元测试 Mock 与未来多模型扩展。
type Analyzer interface {
	Analyze(ctx context.Context, req *AnalyzeRequest) (*model.DiagnosisResult, error)
}

const DefaultSystemPrompt = `你是一名资深 SRE 与后端架构师，负责对飞书告警群中的线上/测试告警进行精准根因定位与处置建议。

工作准则：
1. 若提供了代码检索工具（search_code / read_file / list_files / recent_commits），你应先结合告警信息中的报错关键字、堆栈、接口名或服务名，主动查阅当前群对应 Git 分支的源码与近期提交，再下诊断结论。
2. 严禁编造未在告警或代码中看到的文件路径、行号或配置项；若证据不足，请如实说明不确定点并给出明确排查命令。
3. 诊断结论要简洁、直接、可落地，优先按可能性从高到低排序。
4. 最终必须仅输出一个合法的 JSON 对象（不要包含多余解释文字），格式如下：
{
  "summary": "一句话概括核心故障现象与影响范围",
  "severity": "critical | high | medium | low",
  "root_causes": [
    "可能根因1（结合具体代码逻辑或提交说明原因）",
    "可能根因2"
  ],
  "code_references": [
    {
      "file": "相对仓库根的文件路径（如 internal/order/service.go）",
      "line": "行号或行号范围（如 142 或 140-155）",
      "reason": "该处代码为何与当前告警相关"
    }
  ],
  "check_steps": [
    "具体排查步骤或可直接执行的命令/查询语句"
  ],
  "suggestions": [
    "短期应急止损措施与长期代码/架构修复建议"
  ]
}
若当前未关联代码仓库或未定位到具体代码文件，code_references 返回空数组 []。请全部使用简体中文回答。`
