package logwatcher

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxPartialLineBytes = 4 * 1024 * 1024 // 单行保护上限 4MB，防止异常二进制日志撑爆内存
	headerFingerprintN  = 4096            // 文件头指纹采样长度（用于识别 rsync 原子替换同一份增量日志）
	maxCheckpoints      = 32              // 最多记住最近 32 个已读文件的续读检查点
)

type fileCheckpoint struct {
	committedOffset int64
	headerSample    []byte
}

func readFileHeader(f *os.File, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, nil
	}
	buf := make([]byte, maxBytes)
	n, err := f.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	return buf[:n], nil
}

func matchesCheckpointHeader(f *os.File, cp fileCheckpoint) bool {
	if len(cp.headerSample) == 0 {
		return false
	}
	got, err := readFileHeader(f, len(cp.headerSample))
	if err != nil || len(got) != len(cp.headerSample) {
		return false
	}
	return bytes.Equal(got, cp.headerSample)
}

// matchesTruncatedPrefix 用于同 inode 截断期间判断：当前已写入的前缀字节是否与原文件头一致（如 scp/cp 原地覆写同步）。
func matchesTruncatedPrefix(f *os.File, headerSample []byte, currentSize int64) bool {
	if len(headerSample) == 0 || currentSize <= 0 {
		return false
	}
	cmpLen := len(headerSample)
	if currentSize < int64(cmpLen) {
		cmpLen = int(currentSize)
	}
	got, err := readFileHeader(f, cmpLen)
	if err != nil || len(got) == 0 {
		return false
	}
	return bytes.Equal(got, headerSample[:len(got)])
}

var ignoredFileSuffixes = []string{
	".gz", ".tgz", ".zip", ".tar", ".bz2", ".xz", ".zst", ".tmp", ".part", ".swp",
}

// FindLatestByPrefix 在指定前缀目录中查找最新的普通日志文件：
// 1. 仅匹配以 filepath.Base(prefix) 开头的普通文件，跳过压缩归档与临时后缀。
// 2. 按 ModTime 倒序排列；同一时间戳时按文件名字典序倒序（确保 -20 排在 -19 之前）。
func FindLatestByPrefix(prefix string) (string, error) {
	dir := filepath.Dir(prefix)
	base := filepath.Base(prefix)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("读取日志目录 %q 失败: %w", dir, err)
	}

	type candidate struct {
		path    string
		name    string
		modTime int64
	}
	var list []candidate
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base) || hasIgnoredSuffix(name) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() || !info.Mode().IsRegular() {
			continue
		}
		list = append(list, candidate{
			path:    fullPath,
			name:    name,
			modTime: info.ModTime().UnixNano(),
		})
	}

	if len(list) == 0 {
		return "", fmt.Errorf("目录 %q 下未找到匹配前缀 %q 的普通日志文件", dir, base)
	}

	sort.Slice(list, func(i, j int) bool {
		if list[i].modTime != list[j].modTime {
			return list[i].modTime > list[j].modTime
		}
		return list[i].name > list[j].name
	})
	return list[0].path, nil
}

func hasIgnoredSuffix(name string) bool {
	lower := strings.ToLower(name)
	for _, suffix := range ignoredFileSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// ReplayFile 从头到尾一次性读取完整文件并逐行回调（支持超长行）。
func ReplayFile(ctx context.Context, filePath string, onLine func(line, file string)) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("打开日志文件 %q 失败: %w", filePath, err)
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		chunk, err := reader.ReadBytes('\n')
		if len(chunk) > 0 {
			onLine(string(bytes.TrimRight(chunk, "\r\n")), filePath)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("读取日志文件 %q 失败: %w", filePath, err)
		}
	}
}

// TailTarget 持续追踪单个监控目标（支持前缀整点自动切换、rsync inode 替换与文件截断恢复）。
func TailTarget(
	ctx context.Context,
	target ResolvedTarget,
	logger *slog.Logger,
	onSwitch func(oldFile, newFile string),
	onLine func(line, file string),
) {
	if logger == nil {
		logger = slog.Default()
	}

	prefixMode := target.UsePrefixMode()
	resolveFile := func() (string, error) {
		if prefixMode {
			return FindLatestByPrefix(target.Path)
		}
		info, err := os.Stat(target.Path)
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			return "", fmt.Errorf("%q 是目录而非普通文件", target.Path)
		}
		return target.Path, nil
	}

	// 1. 等待并锁定初始文件（启动即存在则从末尾 SeekEnd 追增量；若启动时不存在，等待出现后从第 1 行读）
	startFromBeginning := false
	var currentPath string
	for {
		p, err := resolveFile()
		if err == nil {
			currentPath = p
			break
		}
		startFromBeginning = true
		logger.Info("等待目标日志文件出现", "target", target.Name, "path", target.Path, "prefix_mode", prefixMode)
		select {
		case <-ctx.Done():
			return
		case <-time.After(target.RotateCheckInterval):
		}
	}

	var (
		file            *os.File
		fileInfo        os.FileInfo
		reader          *bufio.Reader
		offset          int64
		committedOffset int64
		headerSample    []byte
		inPlaceSync     bool
		partial         []byte
		checkpoints     = make(map[string]fileCheckpoint)
		checkpointOrder []string
	)

	saveCheckpoint := func(path string, off int64, sample []byte) {
		if path == "" || off <= 0 {
			return
		}
		if _, exists := checkpoints[path]; !exists {
			checkpointOrder = append(checkpointOrder, path)
			if len(checkpointOrder) > maxCheckpoints {
				evict := checkpointOrder[0]
				checkpointOrder = checkpointOrder[1:]
				delete(checkpoints, evict)
			}
		}
		checkpoints[path] = fileCheckpoint{
			committedOffset: off,
			headerSample:    append([]byte(nil), sample...),
		}
	}

	refreshHeaderIfNeeded := func() {
		if file == nil || len(headerSample) >= headerFingerprintN {
			return
		}
		if sample, err := readFileHeader(file, headerFingerprintN); err == nil && len(sample) > len(headerSample) {
			headerSample = sample
		}
	}

	closeCurrent := func() {
		if file != nil {
			refreshHeaderIfNeeded()
			saveCheckpoint(currentPath, committedOffset, headerSample)
			_ = file.Close()
			file = nil
			fileInfo = nil
			reader = nil
			offset = 0
			committedOffset = 0
			headerSample = nil
			inPlaceSync = false
		}
		partial = partial[:0]
	}
	defer closeCurrent()

	// openFile 支持三种打开策略：
	// - fromStart=false：首次启动已有文件，直接 SeekEnd 追增量；
	// - fromStart=true 且存在匹配的同文件头检查点（如 rsync 每分钟原子覆盖同一小时日志）：直接 Seek(committedOffset) 续读增量；
	// - fromStart=true 且无匹配检查点（如整点全新文件或 logrotate 重建）：从第 1 行 (offset=0) 开始读。
	openFile := func(path string, fromStart bool) (resumedFrom int64, err error) {
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return 0, err
		}

		sample, _ := readFileHeader(f, headerFingerprintN)

		var pos int64
		if !fromStart {
			pos, err = f.Seek(0, io.SeekEnd)
			if err != nil {
				_ = f.Close()
				return 0, err
			}
		} else if cp, hasCP := checkpoints[path]; hasCP && cp.committedOffset > 0 && st.Size() >= cp.committedOffset && matchesCheckpointHeader(f, cp) {
			pos, err = f.Seek(cp.committedOffset, io.SeekStart)
			if err != nil {
				_ = f.Close()
				return 0, err
			}
			resumedFrom = pos
		} else {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				_ = f.Close()
				return 0, err
			}
		}

		file = f
		fileInfo = st
		offset = pos
		committedOffset = pos
		headerSample = sample
		inPlaceSync = false
		reader = bufio.NewReaderSize(f, 64*1024)
		partial = partial[:0]
		saveCheckpoint(path, committedOffset, headerSample)
		return resumedFrom, nil
	}

	// 排空当前句柄中已完整写入的日志行；flushPartial 为 true 时连同末尾未换行的残余一并刷出
	drainLines := func(flushPartial bool) {
		if reader == nil {
			return
		}
		for {
			if ctx.Err() != nil {
				return
			}
			chunk, err := reader.ReadBytes('\n')
			if len(chunk) > 0 {
				offset += int64(len(chunk))
				if chunk[len(chunk)-1] == '\n' {
					if len(partial) > 0 {
						partial = append(partial, chunk...)
						onLine(string(bytes.TrimRight(partial, "\r\n")), currentPath)
						partial = partial[:0]
					} else {
						onLine(string(bytes.TrimRight(chunk, "\r\n")), currentPath)
					}
					committedOffset = offset
				} else {
					partial = append(partial, chunk...)
					if len(partial) >= maxPartialLineBytes {
						onLine(string(bytes.TrimRight(partial, "\r\n")), currentPath)
						partial = partial[:0]
						committedOffset = offset
					}
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					logger.Warn("读取日志内容异常", "target", target.Name, "file", currentPath, "err", err)
				}
				break
			}
		}
		if flushPartial && len(partial) > 0 {
			onLine(string(bytes.TrimRight(partial, "\r\n")), currentPath)
			partial = partial[:0]
			committedOffset = offset
		}
		refreshHeaderIfNeeded()
		saveCheckpoint(currentPath, committedOffset, headerSample)
	}

	if _, err := openFile(currentPath, startFromBeginning); err != nil {
		logger.Warn("首次打开日志文件失败，将在后台重试", "target", target.Name, "file", currentPath, "err", err)
	} else {
		modeLabel := "tail_end"
		if startFromBeginning {
			modeLabel = "from_start"
		}
		logger.Info("已锁定监控日志文件", "target", target.Name, "file", currentPath, "mode", modeLabel)
	}

	pollTicker := time.NewTicker(target.PollInterval)
	defer pollTicker.Stop()

	rotateTicker := time.NewTicker(target.RotateCheckInterval)
	defer rotateTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			drainLines(false)
			return

		case <-pollTicker.C:
			if file == nil {
				if _, err := openFile(currentPath, true); err != nil {
					continue
				}
				logger.Info("已重新打开监控日志文件", "target", target.Name, "file", currentPath)
			}

			if !inPlaceSync {
				drainLines(false)
			}

			// 检测同一路径是否被 rsync 原子替换 inode、被 scp/cp 原地覆写同步，或被真正截断
			if pathInfo, err := os.Stat(currentPath); err == nil {
				if fileInfo != nil && !os.SameFile(fileInfo, pathInfo) {
					if !inPlaceSync {
						// 先读完旧句柄中已完整的行（不强制刷出不完整半行，由新文件续读补全）
						drainLines(false)
					}
					closeCurrent()
					resumedFrom, err := openFile(currentPath, true)
					if err != nil {
						logger.Warn("重新打开替换后的日志文件失败", "target", target.Name, "file", currentPath, "err", err)
					} else if resumedFrom > 0 {
						logger.Debug("检测到日志文件同步替换（头部指纹一致），按偏移量续读增量",
							"target", target.Name, "file", currentPath, "resume_offset", resumedFrom)
					} else {
						logger.Info("检测到日志文件被新内容替换，从第 1 行重新读取",
							"target", target.Name, "file", currentPath)
					}
				} else if pathInfo.Size() < committedOffset || (!inPlaceSync && pathInfo.Size() < offset) {
					if pathInfo.Size() == 0 && len(headerSample) > 0 {
						if !inPlaceSync {
							inPlaceSync = true
							logger.Debug("检测到日志文件暂被清空，等待确认是同步覆写还是日志截断",
								"target", target.Name, "file", currentPath, "committed_offset", committedOffset)
						}
					} else if len(headerSample) > 0 && matchesTruncatedPrefix(file, headerSample, pathInfo.Size()) {
						if !inPlaceSync {
							inPlaceSync = true
							logger.Debug("检测到日志文件原地同步覆写（头部一致），等待追平偏移量后续读增量",
								"target", target.Name, "file", currentPath, "committed_offset", committedOffset, "current_size", pathInfo.Size())
						}
					} else {
						logger.Info("检测到日志文件被截断且内容已更新，从头重新读取",
							"target", target.Name, "file", currentPath, "old_offset", offset, "new_size", pathInfo.Size())
						inPlaceSync = false
						if _, err := file.Seek(0, io.SeekStart); err == nil {
							offset = 0
							committedOffset = 0
							headerSample = nil
							partial = partial[:0]
							reader.Reset(file)
							delete(checkpoints, currentPath)
							drainLines(false)
						}
					}
				} else if inPlaceSync {
					inPlaceSync = false
					if len(headerSample) > 0 && matchesCheckpointHeader(file, fileCheckpoint{headerSample: headerSample}) {
						if _, err := file.Seek(committedOffset, io.SeekStart); err == nil {
							offset = committedOffset
							partial = partial[:0]
							reader.Reset(file)
							logger.Debug("日志文件原地同步覆写完成，按偏移量续读增量",
								"target", target.Name, "file", currentPath, "resume_offset", committedOffset, "new_size", pathInfo.Size())
							drainLines(false)
						}
					} else {
						logger.Info("日志文件原地覆写后头部变化，从第 1 行重新读取",
							"target", target.Name, "file", currentPath)
						if _, err := file.Seek(0, io.SeekStart); err == nil {
							offset = 0
							committedOffset = 0
							headerSample = nil
							partial = partial[:0]
							reader.Reset(file)
							delete(checkpoints, currentPath)
							drainLines(false)
						}
					}
				}
			}

		case <-rotateTicker.C:
			if !prefixMode {
				continue
			}
			latestPath, err := FindLatestByPrefix(target.Path)
			if err != nil || latestPath == "" || latestPath == currentPath {
				continue
			}

			// 整点出现新文件：先排空旧文件残余内容，再切换并打开新文件（新文件从第 1 行读，若此前读过则按检查点续读）
			drainLines(true)
			oldPath := currentPath
			closeCurrent()
			currentPath = latestPath
			if onSwitch != nil {
				onSwitch(oldPath, latestPath)
			}
			if resumedFrom, err := openFile(currentPath, true); err != nil {
				logger.Warn("切换打开新日志文件失败，稍后重试", "target", target.Name, "old_file", oldPath, "new_file", currentPath, "err", err)
			} else if resumedFrom > 0 {
				logger.Info("切换回已读过的日志文件，按检查点续读增量", "target", target.Name, "old_file", oldPath, "new_file", currentPath, "resume_offset", resumedFrom)
			} else {
				logger.Info("检测到更新的日志文件，无缝切换监控（从第 1 行读取）", "target", target.Name, "old_file", oldPath, "new_file", currentPath)
			}
		}
	}
}
