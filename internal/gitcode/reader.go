package gitcode

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"feishu-alert-bot/internal/model"
)

const (
	maxSearchOutputBytes = 10 * 1024
	maxReadFileLines     = 180
	maxReadFileBytes     = 12 * 1024
	defaultListFilesMax  = 150
	hardListFilesMax     = 300
)

// BranchReader 提供绑定到特定 Git 分支 ref 的无 checkout 并发安全只读代码查询能力。
type BranchReader struct {
	repoDir    string
	branch     string
	ref        string
	isBare     bool
	cmdTimeout time.Duration
}

// Branch 返回配置的分支名。
func (r *BranchReader) Branch() string {
	return r.branch
}

// Ref 返回实际解析后的 Git 引用名。
func (r *BranchReader) Ref() string {
	return r.ref
}

// LatestCommit 返回当前分支最新一条提交信息。
func (r *BranchReader) LatestCommit(ctx context.Context) (*model.CommitInfo, error) {
	out, err := runGit(ctx, r.repoDir, r.cmdTimeout,
		"log", "-n", "1", "--date=short", "--pretty=format:%h%x09%ad%x09%an%x09%s", r.ref)
	if err != nil {
		return nil, fmt.Errorf("获取分支最新提交失败: %w", err)
	}
	parts := strings.SplitN(strings.TrimSpace(out), "\t", 4)
	if len(parts) < 4 {
		return nil, fmt.Errorf("解析提交信息失败: %q", out)
	}
	return &model.CommitInfo{
		ShortSHA: parts[0],
		Date:     parts[1],
		Author:   parts[2],
		Subject:  parts[3],
	}, nil
}

// SearchCode 在当前分支中按固定关键字全文检索代码（并发安全，防正则 DoS 与选项注入）。
func (r *BranchReader) SearchCode(ctx context.Context, query, pathGlob string, maxResults int) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("query 不能为空")
	}
	if maxResults <= 0 {
		maxResults = 20
	}
	if maxResults > 50 {
		maxResults = 50
	}

	args := []string{
		"grep", "-n", "-I", "-F",
		"--max-count", strconv.Itoa(maxResults),
		"-e", query,
		r.ref,
	}
	if cleanGlob, err := sanitizeOptionalRelPath(pathGlob); err != nil {
		return "", err
	} else if cleanGlob != "" {
		args = append(args, "--", cleanGlob)
	}

	out, err := runGit(ctx, r.repoDir, r.cmdTimeout, args...)
	if err != nil {
		var ge *gitExecError
		if errors.As(err, &ge) && ge.exitCode == 1 {
			return fmt.Sprintf("在分支 %s 中未搜索到包含 %q 的代码。", r.branch, query), nil
		}
		return "", fmt.Errorf("搜索代码失败: %w", err)
	}

	// 去掉每行开头的 "<ref>:" 前缀，节省 Token 并便于阅读
	prefix := r.ref + ":"
	rawLines := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	var b strings.Builder
	count := 0
	for _, line := range rawLines {
		if count >= maxResults {
			b.WriteString(fmt.Sprintf("\n...（已达最大返回条数 %d，可缩小 path_glob 进一步检索）", maxResults))
			break
		}
		trimmed := strings.TrimPrefix(line, prefix)
		if b.Len()+len(trimmed)+1 > maxSearchOutputBytes {
			b.WriteString("\n...（输出超出大小限制已截断）")
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(trimmed)
		count++
	}
	if b.Len() == 0 {
		return fmt.Sprintf("在分支 %s 中未搜索到包含 %q 的代码。", r.branch, query), nil
	}
	return b.String(), nil
}

// ReadFile 读取当前分支中指定文件的行号范围内容。
func (r *BranchReader) ReadFile(ctx context.Context, filePath string, startLine, endLine int) (string, error) {
	cleanPath, err := sanitizeRelPath(filePath)
	if err != nil {
		return "", err
	}

	out, err := runGit(ctx, r.repoDir, r.cmdTimeout, "show", r.ref+":"+cleanPath)
	if err != nil {
		return "", fmt.Errorf("读取分支 %s 的文件 %q 失败: %w", r.branch, cleanPath, err)
	}

	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	totalLines := len(lines)
	if startLine <= 0 {
		startLine = 1
	}
	if startLine > totalLines {
		return fmt.Sprintf("文件 %s 共 %d 行，请求的起始行 %d 超出范围。", cleanPath, totalLines, startLine), nil
	}
	if endLine <= 0 || endLine < startLine {
		endLine = startLine + maxReadFileLines - 1
	}
	if endLine-startLine+1 > maxReadFileLines {
		endLine = startLine + maxReadFileLines - 1
	}
	if endLine > totalLines {
		endLine = totalLines
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("File: %s (branch: %s, lines %d-%d of %d)\n", cleanPath, r.branch, startLine, endLine, totalLines))
	for i := startLine; i <= endLine; i++ {
		entry := fmt.Sprintf("%d: %s\n", i, lines[i-1])
		if b.Len()+len(entry) > maxReadFileBytes {
			b.WriteString("...（内容超出大小限制已截断）\n")
			break
		}
		b.WriteString(entry)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// ListFiles 列出当前分支指定目录下的文件路径列表。
func (r *BranchReader) ListFiles(ctx context.Context, dirPath string, maxFiles int) (string, error) {
	if maxFiles <= 0 {
		maxFiles = defaultListFilesMax
	}
	if maxFiles > hardListFilesMax {
		maxFiles = hardListFilesMax
	}

	cleanDir, err := sanitizeOptionalRelPath(dirPath)
	if err != nil {
		return "", err
	}

	args := []string{"ls-tree", "-r", "--name-only", r.ref}
	if cleanDir != "" {
		args = append(args, "--", cleanDir)
	}

	out, err := runGit(ctx, r.repoDir, r.cmdTimeout, args...)
	if err != nil {
		return "", fmt.Errorf("列出目录文件失败: %w", err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return fmt.Sprintf("分支 %s 的目录 %q 下未找到文件。", r.branch, cleanDir), nil
	}

	files := strings.Split(trimmed, "\n")
	if len(files) > maxFiles {
		shown := strings.Join(files[:maxFiles], "\n")
		return fmt.Sprintf("%s\n...（共 %d 个文件，仅显示前 %d 个，可指定子目录 dir_path 缩小范围）", shown, len(files), maxFiles), nil
	}
	return trimmed, nil
}

// AllFilePaths 返回当前分支全部文件路径（供内部堆栈路径后缀匹配使用）。
func (r *BranchReader) AllFilePaths(ctx context.Context) ([]string, error) {
	out, err := runGit(ctx, r.repoDir, r.cmdTimeout, "ls-tree", "-r", "--name-only", r.ref)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil, nil
	}
	return strings.Split(trimmed, "\n"), nil
}

// RecentCommits 查看当前分支（或特定路径）最近的提交记录。
func (r *BranchReader) RecentCommits(ctx context.Context, filePath string, limit int) (string, error) {
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}

	cleanPath, err := sanitizeOptionalRelPath(filePath)
	if err != nil {
		return "", err
	}

	args := []string{
		"log", "-n", strconv.Itoa(limit),
		"--date=short",
		"--stat",
		"--pretty=format:%h | %ad | %an | %s",
		r.ref,
	}
	if cleanPath != "" {
		args = append(args, "--", cleanPath)
	}

	out, err := runGit(ctx, r.repoDir, r.cmdTimeout, args...)
	if err != nil {
		return "", fmt.Errorf("查询最近提交失败: %w", err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return fmt.Sprintf("分支 %s 暂无提交记录。", r.branch), nil
	}
	if len(trimmed) > maxSearchOutputBytes {
		trimmed = trimmed[:maxSearchOutputBytes] + "\n...（提交日志已截断）"
	}
	return trimmed, nil
}

func sanitizeRelPath(p string) (string, error) {
	clean, err := sanitizeOptionalRelPath(p)
	if err != nil {
		return "", err
	}
	if clean == "" {
		return "", errors.New("文件路径不能为空")
	}
	return clean, nil
}

func sanitizeOptionalRelPath(p string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" || p == "." || p == "./" {
		return "", nil
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") {
		return "", fmt.Errorf("非法相对路径: %q", p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("禁止路径穿越: %q", p)
	}
	if strings.HasPrefix(cleaned, "-") {
		return "", fmt.Errorf("非法路径前缀: %q", p)
	}
	return cleaned, nil
}
