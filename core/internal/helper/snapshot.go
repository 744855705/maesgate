package helper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/744855705/maesgate/core/internal/model"
)

// GitSnapshotter 采集目录的 git 状态快照，并判定前后是否发生工作区污染。
type GitSnapshotter interface {
	Capture(ctx context.Context, dir string) (*model.HelperSnapshot, error)
	DiffStatus(before, after *model.HelperSnapshot) bool
}

// gitSnapshotter 是基于 git status --porcelain 的默认实现。
type gitSnapshotter struct{}

// NewGitSnapshotter 构造默认 Git 快照器。
func NewGitSnapshotter() GitSnapshotter { return gitSnapshotter{} }

// helperIgnoredPrefixes 是运行时局部留痕/工作树目录；这些目录内变化不视为工作区污染。
var helperIgnoredPrefixes = []string{".worktrace/", ".worktrees/"}

// Capture 采样 git HEAD 与除运行时留痕目录之外的工作区变更指纹。
//
// 纯多机模式下 dir 可能只存在于远端执行器机器，本地 Hub 上不存在或非 git 目录时
// 不视为错误：直接返回空快照，交由远端执行器回传 workspace_mutated 判定。
func (gitSnapshotter) Capture(ctx context.Context, dir string) (*model.HelperSnapshot, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("helper: snapshot dir must not be empty")
	}
	snap := &model.HelperSnapshot{Files: []string{}}
	info, statErr := os.Stat(dir)
	if statErr != nil || !info.IsDir() {
		return snap, nil
	}
	if out, err := gitOutput(ctx, dir, "rev-parse", "HEAD"); err == nil {
		snap.Head = strings.TrimSpace(string(out))
	}
	out, err := gitOutput(ctx, dir, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return snap, nil
	}
	files := filterMaesGatePaths(parsePorcelainZ(out))
	sort.Strings(files)
	snap.Files = files
	snap.Dirty = len(files) > 0
	snap.DirtyHash = snapshotFingerprint(ctx, dir, files)
	return snap, nil
}

// DiffStatus 对比前后快照：忽略 .worktrace/ 与 .worktrees/，其余文件集合或脏指纹变化即视为污染。
func (gitSnapshotter) DiffStatus(before, after *model.HelperSnapshot) bool {
	if before == nil || after == nil {
		return false
	}
	if before.DirtyHash != after.DirtyHash {
		return true
	}
	return !equalSortedStrings(filterMaesGatePaths(before.Files), filterMaesGatePaths(after.Files))
}

// gitOutput 在给定目录执行只读 git 子命令；调用方 ctx 负责超时与取消。
func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	return cmd.Output()
}

// parsePorcelainZ 解析 `git status --porcelain=v1 -z` 输出中的路径。
func parsePorcelainZ(raw []byte) []string {
	tokens := strings.Split(string(raw), "\x00")
	files := make([]string, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		entry := tokens[i]
		if len(entry) < 4 {
			continue
		}
		x, y := entry[0], entry[1]
		path := entry[3:]
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			// 重命名/复制在 -z 输出中紧跟一条原路径 token，跳过避免误算。
			i++
		}
		if path != "" {
			files = append(files, path)
		}
	}
	return files
}

// filterMaesGatePaths 排除 .worktrace/ 与 .worktrees/ 自身及其中文件，返回去重排序后的路径。
func filterMaesGatePaths(files []string) []string {
	seen := make(map[string]struct{}, len(files))
	out := make([]string, 0, len(files))
	for _, file := range files {
		path := strings.TrimSpace(file)
		if path == "" || isHelperIgnoredPath(path) {
			continue
		}
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func isHelperIgnoredPath(path string) bool {
	if path == ".worktrace" || path == ".worktrees" {
		return true
	}
	for _, prefix := range helperIgnoredPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// snapshotFingerprint 汇总文件列表与已跟踪文件 diff，识别同一脏文件内容再次被改动。
func snapshotFingerprint(ctx context.Context, dir string, files []string) string {
	h := sha256.New()
	for _, file := range files {
		_, _ = h.Write([]byte(file))
		_, _ = h.Write([]byte{0})
	}
	if diff, err := gitOutput(ctx, dir, "diff", "--no-ext-diff", "--binary", "--", ".", ":(exclude).worktrace", ":(exclude).worktrees"); err == nil {
		_, _ = h.Write(diff)
	}
	if len(files) == 0 {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func equalSortedStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
