package gitcode

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// FileLineHint 表示从告警文本/堆栈中提取出的候选代码文件与行号。
type FileLineHint struct {
	Path string
	Line int
}

var (
	// 常见 Go/JS/TS/Java/C++/Rust/PHP/Ruby 堆栈格式，例如 internal/order/service.go:142
	reGenericFileLine = regexp.MustCompile(`([A-Za-z0-9_./\\-]+\.(?:go|java|py|js|ts|tsx|jsx|rs|cpp|cc|c|h|hpp|rb|php|cs|kt|scala)):(\d+)`)
	// Python 堆栈格式：File "/app/service/pay.py", line 88
	rePythonFileLine = regexp.MustCompile(`File\s+"([^"]+\.py)",\s+line\s+(\d+)`)
)

// ExtractFileLineHints 从告警内容中提取去重后的候选文件与行号线索。
func ExtractFileLineHints(text string, limit int) []FileLineHint {
	if limit <= 0 {
		limit = 3
	}
	var hints []FileLineHint
	seen := make(map[string]struct{})

	add := func(rawPath, lineStr string) {
		if len(hints) >= limit {
			return
		}
		line, err := strconv.Atoi(lineStr)
		if err != nil || line <= 0 {
			return
		}
		norm := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/"), "/")
		if norm == "" {
			return
		}
		key := fmt.Sprintf("%s:%d", norm, line)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		hints = append(hints, FileLineHint{Path: norm, Line: line})
	}

	for _, m := range rePythonFileLine.FindAllStringSubmatch(text, -1) {
		add(m[1], m[2])
	}
	for _, m := range reGenericFileLine.FindAllStringSubmatch(text, -1) {
		add(m[1], m[2])
	}
	return hints
}

// BuildPreloadedContext 根据告警堆栈自动预读取该分支对应的代码片段与最近提交记录，作为初始上下文。
func BuildPreloadedContext(ctx context.Context, reader *BranchReader, alertText string) string {
	if reader == nil {
		return ""
	}

	var sections []string

	// 1. 预加载当前分支最近 5 次提交
	if commits, err := reader.RecentCommits(ctx, "", 5); err == nil && strings.TrimSpace(commits) != "" {
		sections = append(sections, "### 当前分支最近提交记录\n```\n"+commits+"\n```")
	}

	// 2. 尝试按告警堆栈线索预读取代码片段
	hints := ExtractFileLineHints(alertText, 3)
	if len(hints) > 0 {
		allFiles, _ := reader.AllFilePaths(ctx)
		var snippets []string
		for _, h := range hints {
			resolved := matchRepoPath(h.Path, allFiles)
			if resolved == "" {
				continue
			}
			start := max(h.Line-15, 1)
			end := h.Line + 15
			if code, err := reader.ReadFile(ctx, resolved, start, end); err == nil {
				snippets = append(snippets, "```\n"+code+"\n```")
			}
		}
		if len(snippets) > 0 {
			sections = append(sections, "### 根据告警堆栈自动预提取的代码片段\n"+strings.Join(snippets, "\n\n"))
		}
	}

	return strings.Join(sections, "\n\n")
}

// matchRepoPath 支持精确路径或后缀路径匹配（例如容器内绝对路径 /app/internal/order/service.go -> internal/order/service.go）。
func matchRepoPath(candidate string, repoFiles []string) string {
	candidate = strings.TrimLeft(strings.ReplaceAll(candidate, "\\", "/"), "/")
	if candidate == "" {
		return ""
	}
	// 1. 精确匹配
	for _, f := range repoFiles {
		if f == candidate {
			return f
		}
	}
	// 2. 候选路径是长绝对路径，仓库文件是其后缀（如 candidate="app/internal/a.go", f="internal/a.go"）
	best := ""
	for _, f := range repoFiles {
		if strings.HasSuffix(candidate, "/"+f) && len(f) > len(best) {
			best = f
		}
	}
	if best != "" {
		return best
	}
	// 3. 候选路径是短文件名/局部路径，匹配仓库中某个文件的后缀（唯一匹配才采用，避免歧义）
	var suffixMatches []string
	for _, f := range repoFiles {
		if f == candidate || strings.HasSuffix(f, "/"+candidate) {
			suffixMatches = append(suffixMatches, f)
		}
	}
	if len(suffixMatches) == 1 {
		return suffixMatches[0]
	}
	return ""
}
