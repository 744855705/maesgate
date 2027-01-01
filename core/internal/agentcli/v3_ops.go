package agentcli

// Local zero-token mechanical operations (docs/ARCHITECTURE.md §4.3, §5.3,
// §6.1.1, §6.1.2 #7/#8 and §7):
//   - RunStageChecksLocal: clean verify-<sid> worktree reset, zero-token
//     static gate scan and sequential execution of stage_verify_commands;
//   - WaveConflictBeginLocal / WaveConflictFinishLocal: prepare the wave
//     conflict resolution worktree and hard-gate the finished resolution;
//   - CheckoutVerifyWorktreeLocal: architect read-only verify checkout;
//   - ApplyMergedLocal: fetch/diff/merge the group merged ref with a runtime
//     dirty-worktree and branch recheck before merging.
// Every helper only touches the local repository: it never modifies origin,
// .git/config or the tracked .gitignore.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/procutil"
)

const (
	// opsLogTailBytes bounds the command log tail kept in StageChecksReport.
	opsLogTailBytes = 32 * 1024
	// opsTailMarker prefixes a truncated command log.
	opsTailMarker = "...[truncated]\n"
	// opsDefaultCommandTimeout is used when an option leaves CommandTimeout at 0.
	opsDefaultCommandTimeout = 10 * time.Minute
	// opsVerifyWorktreePrefix prefixes the stage verify worktree name.
	opsVerifyWorktreePrefix = "verify-"
	// opsWaveWorktreePrefix prefixes the wave conflict worktree name.
	opsWaveWorktreePrefix = "wave-"
	// opsMergedBranchPrefix prefixes the local independent merged branch.
	opsMergedBranchPrefix = "maesgate-merged/"
)

var (
	// ErrV3OpsRejected reports a local mechanical operation rejection (static
	// gate findings, unresolved conflict, failed verify command, ...).
	ErrV3OpsRejected = errors.New("agentcli: mechanical operation rejected")
	// ErrV3OpsScopeRejected reports changes outside the wave approved scope or
	// touching a test file / test-build config.
	ErrV3OpsScopeRejected = errors.New("agentcli: changed files violate the wave approved scope")
	// ErrDirtyWorktreeForMerge reports a dirty workspace during apply-merged
	// --mode merge; the caller must fall back to --mode fetch-only.
	ErrDirtyWorktreeForMerge = errors.New("agentcli: workspace is dirty; refusing to merge, use --mode fetch-only")
	// ErrBranchMismatchForMerge reports a current branch mismatch during
	// apply-merged --mode merge; the caller must fall back to --mode fetch-only.
	ErrBranchMismatchForMerge = errors.New("agentcli: current branch mismatch; refusing to merge, use --mode fetch-only")
)

// StageChecksOptions configures RunStageChecksLocal.
type StageChecksOptions struct {
	// RepoDir is the workspace repository root (never a worktree inside it).
	RepoDir string
	// GroupID / StageID / SessionID / WaveNumber identify the verify worktree
	// .worktrees/<gid>/verify-<sid>.
	GroupID   string
	StageID   string
	SessionID string
	// GroupHeadSHA is the exact group HEAD the verify worktree must reset to.
	GroupHeadSHA string
	// StageBaseSHA, when set, makes the static scan incremental: only files
	// changed between StageBaseSHA and GroupHeadSHA are scanned so existing
	// fixture files never false-positive.
	StageBaseSHA string
	// StageVerifyCommands are executed in order in the clean verify worktree.
	StageVerifyCommands []string
	// TestBaselineHashes maps repository-relative test file or test-build
	// config paths to their approved sha256 hex digest. The same map is checked
	// against the stage base content (StageBaseSHA) as well.
	TestBaselineHashes map[string]string
	// CommandTimeout bounds each verify command (default opsDefaultCommandTimeout).
	CommandTimeout time.Duration
}

// StageChecksReport is the structured receipt of RunStageChecksLocal.
type StageChecksReport struct {
	Passed            bool     `json:"passed"`
	VerifiedHeadSHA   string   `json:"verified_head_sha,omitempty"`
	CleanTreeVerified bool     `json:"clean_tree_verified"`
	StaticViolations  []string `json:"static_violations,omitempty"`
	FailedCommands    []string `json:"failed_commands,omitempty"`
	FailedPaths       []string `json:"failed_paths,omitempty"`
	TruncatedLog      string   `json:"truncated_log,omitempty"`
	TimedOut          bool     `json:"timed_out,omitempty"`
	WorktreePath      string   `json:"worktree_path,omitempty"`
}

// WaveConflictBeginOptions configures WaveConflictBeginLocal.
type WaveConflictBeginOptions struct {
	RepoDir    string
	GroupID    string
	StageID    string
	SessionID  string
	WaveNumber int
	// WaveBaseSHA is the wave base commit fetched from Hub Managed Git.
	WaveBaseSHA string
	// TaskCommits are the conflicting task commits (refs or SHAs) to merge.
	TaskCommits []string
	// HubGitURL / Token authenticate the explicit Managed Git fetch; origin is
	// never touched and no credential is stored in .git/config.
	HubGitURL string
	Token     string
}

// WaveConflictBeginResult reports the prepared conflict resolution worktree.
type WaveConflictBeginResult struct {
	WorktreePath  string   `json:"worktree_path"`
	WaveBaseSHA   string   `json:"wave_base_sha"`
	MergedCommits []string `json:"merged_commits,omitempty"`
	ConflictFiles []string `json:"conflict_files,omitempty"`
	Conflicted    bool     `json:"conflicted"`
	HeadSHA       string   `json:"head_sha,omitempty"`
}

// WaveConflictFinishOptions configures WaveConflictFinishLocal.
type WaveConflictFinishOptions struct {
	RepoDir    string
	GroupID    string
	StageID    string
	SessionID  string
	WaveNumber int
	// WaveBaseSHA is the diff base of the resolved wave commit.
	WaveBaseSHA string
	// ApprovedScope is the union of the wave tasks non-test approved scope.
	ApprovedScope []string
	// Commands are the approved test commands of both conflicting tasks.
	Commands []string
	// CommandTimeout bounds each verify command (default opsDefaultCommandTimeout).
	CommandTimeout time.Duration
	// ConflictApprovalID is the one-time conflict credential id.
	ConflictApprovalID string
	// Optional push to the wave staging ref (disabled when HubGitURL is empty).
	HubGitURL        string
	Token            string
	RemoteRef        string
	SessionIDForPush string
	LeaseEpoch       int64
}

// WaveConflictFinishResult reports the resolved wave commit and pushed ref.
type WaveConflictFinishResult struct {
	CommitSHA     string   `json:"commit_sha,omitempty"`
	ChangedFiles  []string `json:"changed_files,omitempty"`
	ScopeExceeded bool     `json:"scope_exceeded,omitempty"`
	OutOfScope    []string `json:"out_of_scope_files,omitempty"`
	PushedRef     string   `json:"pushed_ref,omitempty"`
	FailedCommand string   `json:"failed_command,omitempty"`
	TruncatedLog  string   `json:"truncated_log,omitempty"`
}

// CheckoutVerifyOptions configures CheckoutVerifyWorktreeLocal.
type CheckoutVerifyOptions struct {
	RepoDir   string
	GroupID   string
	StageID   string
	SessionID string
	// GroupHeadSHA is the exact commit fetched from Hub and checked out detached.
	GroupHeadSHA string
	// WaveBaseSHA / TaskCommits are optionally merged into the verify tree when
	// WaveBaseSHA is set (mirrors the run-stage-checks verify tree state).
	WaveBaseSHA string
	TaskCommits []string
	HubGitURL   string
	Token       string
}

// CheckoutVerifyResult reports the read-only verify worktree checkout.
type CheckoutVerifyResult struct {
	WorktreePath string `json:"worktree_path"`
	HeadSHA      string `json:"head_sha"`
	Detached     bool   `json:"detached"`
	CleanTree    bool   `json:"clean_tree"`
}

// ApplyMergedOptions configures ApplyMergedLocal.
type ApplyMergedOptions struct {
	RepoDir string
	GroupID string
	// Mode is merge | fetch-only | diff (empty defaults to fetch-only).
	Mode string
	// ExpectedBranch is the branch that must be checked out for --mode merge.
	ExpectedBranch string
	HubGitURL      string
	Token          string
	// BaseSHA optionally overrides the diff base for --mode diff (default base ref).
	BaseSHA string
}

// ApplyMergedResult reports the fetched merged ref, diff or merge outcome.
type ApplyMergedResult struct {
	Mode            string `json:"mode"`
	MergedRef       string `json:"merged_ref"`
	LocalBranch     string `json:"local_branch"`
	MergedSHA       string `json:"merged_sha"`
	PreviousHeadSHA string `json:"previous_head_sha,omitempty"`
	MergedHeadSHA   string `json:"merged_head_sha,omitempty"`
	DiffStat        string `json:"diff_stat,omitempty"`
	Diff            string `json:"diff,omitempty"`
}

// RunStageChecksLocal executes the stage verifying first-stage mechanical
// check on the local repository: ensure .worktrees/ is excluded in the private
// info/exclude, force-reset .worktrees/<gid>/verify-<sid> to the exact
// GroupHeadSHA (asserting HEAD == GroupHeadSHA and a clean tree), run the
// zero-token static gate scan (conflict markers, >5MiB files, high-confidence
// credentials and TestBaselineHashes) and then execute StageVerifyCommands in
// order with a per-command timeout and a bounded tail log.
func RunStageChecksLocal(ctx context.Context, opts StageChecksOptions) (StageChecksReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var report StageChecksReport
	repoAbs, err := opsRepoRoot(ctx, opts.RepoDir)
	if err != nil {
		return report, err
	}
	headSpec := strings.TrimSpace(opts.GroupHeadSHA)
	if headSpec == "" {
		return report, fmt.Errorf("%w: GroupHeadSHA is required", ErrV3OpsRejected)
	}
	headSHA, err := resolveBaseCommit(ctx, repoAbs, "", headSpec)
	if err != nil {
		return report, err
	}
	wtPath, err := opsVerifyWorktreePath(repoAbs, opts.GroupID, opts.StageID)
	if err != nil {
		return report, err
	}
	report.WorktreePath = wtPath
	if err := opsEnsureWorktree(ctx, repoAbs, wtPath, "", headSHA); err != nil {
		return report, err
	}
	actualHead, clean, err := opsWorktreeHeadAndClean(ctx, wtPath)
	if err != nil {
		return report, err
	}
	report.VerifiedHeadSHA = actualHead
	if actualHead != headSHA {
		return report, fmt.Errorf("%w: verify worktree HEAD %q does not match group head %q", ErrV3OpsRejected, actualHead, headSHA)
	}
	if !clean {
		return report, fmt.Errorf("%w: verify worktree %q is not clean after reset", ErrV3OpsRejected, wtPath)
	}
	report.CleanTreeVerified = true

	scanPaths, err := opsStaticScanPaths(ctx, repoAbs, opts.StageBaseSHA, headSHA)
	if err != nil {
		return report, err
	}
	findings, err := opsScanWorktreeFiles(wtPath, scanPaths, opts.TestBaselineHashes)
	if err != nil {
		return report, err
	}
	report.StaticViolations = findings.violations
	report.FailedPaths = findings.failedPaths
	if len(findings.violations) > 0 {
		return report, fmt.Errorf("%w: static gate violations: %s", ErrV3OpsRejected, strings.Join(findings.violations, "; "))
	}

	commands := opsNonBlank(opts.StageVerifyCommands)
	if len(commands) == 0 {
		return report, fmt.Errorf("%w: stage verify commands are empty", ErrV3OpsRejected)
	}
	timeout := opts.CommandTimeout
	if timeout <= 0 {
		timeout = opsDefaultCommandTimeout
	}
	failed, tail, timedOut, runErr := opsRunCommands(ctx, wtPath, commands, timeout)
	report.TruncatedLog = tail
	report.TimedOut = timedOut
	if runErr != nil {
		if failed != "" {
			report.FailedCommands = append(report.FailedCommands, failed)
		}
		return report, runErr
	}
	report.Passed = true
	return report, nil
}

// ---------------------------------------------------------------------------
// shared local helpers (all private symbols carry the ops prefix)
// ---------------------------------------------------------------------------

// opsRepoRoot validates that repoDir is the root of a git work tree.
func opsRepoRoot(ctx context.Context, repoDir string) (string, error) {
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	if !isGitRepoRoot(ctx, abs) {
		return "", fmt.Errorf("%w: %q", ErrNotGitRepository, abs)
	}
	return abs, nil
}

// opsEnsureInfoExclude idempotently appends the given entries to the private
// info/exclude resolved through `git rev-parse --git-path info/exclude`. It
// never modifies the tracked .gitignore and writes atomically.
func opsEnsureInfoExclude(ctx context.Context, repoAbs string, entries ...string) error {
	resolved := runGit(ctx, repoAbs, "rev-parse", "--git-path", "info/exclude")
	if !resolved.ok() || resolved.out() == "" {
		return fmt.Errorf("%w: resolve info/exclude path in %q (%s)", ErrNotGitRepository, repoAbs, resolved.detail())
	}
	excludePath := resolved.out()
	if !filepath.IsAbs(excludePath) {
		excludePath = filepath.Join(repoAbs, excludePath)
	}
	excludePath = filepath.Clean(excludePath)
	existing, err := os.ReadFile(excludePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("agentcli: read %q: %v", excludePath, err)
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(existing), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			have[strings.TrimSuffix(trimmed, "/")] = true
		}
	}
	content := string(existing)
	changed := false
	for _, entry := range entries {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		key := strings.TrimSuffix(strings.TrimPrefix(trimmed, "/"), "/")
		if key == "" || have[key] {
			continue
		}
		have[key] = true
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		content += key + "/\n"
		changed = true
	}
	if !changed {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return fmt.Errorf("agentcli: create git info dir for %q: %v", excludePath, err)
	}
	perm := os.FileMode(0o644)
	if stat, statErr := os.Stat(excludePath); statErr == nil {
		perm = stat.Mode().Perm()
	}
	return writeFileAtomic(excludePath, []byte(content), perm)
}

// opsGroupWorktreePath joins validated segments under <repo>/.worktrees/<gid>.
func opsGroupWorktreePath(repoAbs, gid string, names ...string) (string, error) {
	gid = strings.TrimSpace(gid)
	if err := validateID("group id", gid); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	parts := append([]string{WorktreesDirName, gid}, names...)
	joined, err := secureJoin(repoAbs, parts...)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	return joined, nil
}

// opsVerifyWorktreePath returns <repo>/.worktrees/<gid>/verify-<sid>.
func opsVerifyWorktreePath(repoAbs, gid, sid string) (string, error) {
	sid = strings.TrimSpace(sid)
	if err := validateID("stage id", sid); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	return opsGroupWorktreePath(repoAbs, gid, opsVerifyWorktreePrefix+sid)
}

// opsWaveWorktreePath returns <repo>/.worktrees/<gid>/wave-<sid>-<wave>.
func opsWaveWorktreePath(repoAbs, gid, sid string, waveNum int) (string, error) {
	sid = strings.TrimSpace(sid)
	if err := validateID("stage id", sid); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	if waveNum <= 0 {
		return "", fmt.Errorf("%w: wave number %d must be positive", ErrInvalidWorktree, waveNum)
	}
	return opsGroupWorktreePath(repoAbs, gid, fmt.Sprintf("%s%s-%d", opsWaveWorktreePrefix, sid, waveNum))
}

// opsWaveLocalBranch returns the local branch used by the wave conflict tree.
func opsWaveLocalBranch(gid, sid string, waveNum int) (string, error) {
	branch := "maesgate-wave/" + strings.TrimSpace(gid) + "/" + strings.TrimSpace(sid) + "-" + fmt.Sprintf("%d", waveNum)
	if err := validateBranchName(branch); err != nil {
		return "", err
	}
	return branch, nil
}

// opsEnsureWorktree creates (or force-resets) a registered worktree at path,
// checked out detached at commit when branch is empty or on the local branch
// when branch is non-empty. The tree is cleaned (git clean -fdx) so untracked
// leftovers never influence the checks.
func opsEnsureWorktree(ctx context.Context, repoAbs, wtPath, branch, commit string) error {
	resolved, err := resolveBaseCommit(ctx, repoAbs, "", commit)
	if err != nil {
		return err
	}
	if branch != "" {
		if err := validateBranchName(branch); err != nil {
			return err
		}
	}
	if err := opsEnsureInfoExclude(ctx, repoAbs, ".worktrees/", ".worktrace/"); err != nil {
		return err
	}
	root := filepath.Join(repoAbs, WorktreesDirName)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("agentcli: create worktrees dir %q: %v", root, err)
	}
	_, statErr := os.Lstat(wtPath)
	if statErr == nil {
		if !worktreeRegistered(ctx, repoAbs, wtPath) {
			return fmt.Errorf("%w: %q exists but is not a registered git worktree", ErrWorktreeExists, wtPath)
		}
		return opsResetWorktree(ctx, wtPath, branch, resolved)
	}
	if !os.IsNotExist(statErr) {
		return fmt.Errorf("agentcli: stat %q: %v", wtPath, statErr)
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return fmt.Errorf("agentcli: create worktree parent of %q: %v", wtPath, err)
	}
	var args []string
	if branch != "" {
		args = []string{"worktree", "add", "-B", branch, wtPath, resolved}
	} else {
		args = []string{"worktree", "add", "--detach", wtPath, resolved}
	}
	if res := runGit(ctx, repoAbs, args...); !res.ok() {
		return res.failure("create worktree", repoAbs)
	}
	return nil
}

// opsResetWorktree force-resets an existing worktree to commit and cleans it.
func opsResetWorktree(ctx context.Context, wtPath, branch, commit string) error {
	if branch != "" {
		if res := runGit(ctx, wtPath, "checkout", "--force", "-B", branch, commit); !res.ok() {
			return res.failure("reset worktree branch", wtPath)
		}
	} else {
		if res := runGit(ctx, wtPath, "checkout", "--detach", "--force", commit); !res.ok() {
			return res.failure("reset worktree", wtPath)
		}
	}
	if res := runGit(ctx, wtPath, "clean", "-fdx"); !res.ok() {
		return res.failure("clean worktree", wtPath)
	}
	return nil
}

// opsWorktreeHeadAndClean returns the worktree HEAD SHA and whether the
// worktree is clean (git status --porcelain empty).
func opsWorktreeHeadAndClean(ctx context.Context, wtPath string) (string, bool, error) {
	head := runGit(ctx, wtPath, "rev-parse", "--verify", "HEAD")
	if !head.ok() || head.out() == "" {
		return "", false, head.failure("rev-parse", wtPath)
	}
	status := runGit(ctx, wtPath, "status", "--porcelain", "--untracked-files=normal")
	if !status.ok() {
		return "", false, status.failure("status", wtPath)
	}
	clean := strings.TrimSpace(status.stdout) == ""
	return head.out(), clean, nil
}

// opsCleanRepoPath validates a repository-relative path and returns its
// normalized slash-separated form.
func opsCleanRepoPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: file path is empty", ErrV3OpsRejected)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%w: file path contains NUL", ErrV3OpsRejected)
	}
	norm := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "~") || (len(norm) >= 2 && norm[1] == 0x3a) {
		return "", fmt.Errorf("%w: file path %q must be repository-relative", ErrV3OpsRejected, trimmed)
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: file path %q must not traverse upwards", ErrV3OpsRejected, trimmed)
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: file path %q is not a file inside the repository", ErrV3OpsRejected, trimmed)
	}
	return cleaned, nil
}

// opsStaticScanPaths returns the files scanned by the static gate: the
// incremental stage_base..head change set when StageBaseSHA is given, or the
// full head tree otherwise.
func opsStaticScanPaths(ctx context.Context, repoAbs, stageBase, headSHA string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, 16)
	add := func(raw string) {
		norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, norm)
	}
	if base := strings.TrimSpace(stageBase); base != "" {
		baseSHA, err := resolveBaseCommit(ctx, repoAbs, "", base)
		if err != nil {
			return nil, err
		}
		diff := runGit(ctx, repoAbs, "diff", "--name-only", "--no-renames", "-z", baseSHA, headSHA)
		if !diff.ok() {
			return nil, diff.failure("diff", repoAbs)
		}
		for _, item := range strings.Split(diff.stdout, "\x00") {
			add(item)
		}
	} else {
		tree := runGit(ctx, repoAbs, "ls-tree", "-r", "-z", "--name-only", headSHA)
		if !tree.ok() {
			return nil, tree.failure("ls-tree", repoAbs)
		}
		for _, item := range strings.Split(tree.stdout, "\x00") {
			add(item)
		}
	}
	sort.Strings(out)
	return out, nil
}

// opsScanFindings collects static gate violations and their file paths.
type opsScanFindings struct {
	violations  []string
	failedPaths []string
}

func (f *opsScanFindings) add(p, reason string) {
	if p != "" {
		f.violations = append(f.violations, reason+": "+p)
		f.failedPaths = append(f.failedPaths, p)
		return
	}
	f.violations = append(f.violations, reason)
}

func (f *opsScanFindings) sorted() {
	sort.Strings(f.violations)
	sort.Strings(f.failedPaths)
	f.failedPaths = opsUniqueStrings(f.failedPaths)
}

// opsScanWorktreeFiles scans files in the clean verify worktree: >5MiB files,
// binary detection, conflict markers, high-confidence credentials and the
// TestBaselineHashes sha256 baseline.
func opsScanWorktreeFiles(wtPath string, files []string, baseline map[string]string) (opsScanFindings, error) {
	var findings opsScanFindings
	for _, raw := range files {
		norm, err := opsCleanRepoPath(raw)
		if err != nil {
			return findings, err
		}
		full := filepath.Join(wtPath, filepath.FromSlash(norm))
		if !opsPathInside(wtPath, full) {
			return findings, fmt.Errorf("agentcli: scanned path %q escapes %q", norm, wtPath)
		}
		info, statErr := os.Lstat(full)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue // deleted file: nothing to scan
			}
			return findings, fmt.Errorf("agentcli: stat %q: %v", full, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, linkErr := os.Readlink(full)
			if linkErr != nil {
				return findings, fmt.Errorf("agentcli: readlink %q: %v", full, linkErr)
			}
			if opsSymlinkEscapes(target) {
				findings.add(norm, "escaping symlink")
			}
			continue
		}
		if info.IsDir() {
			continue
		}
		if info.Size() > mgit.MaxDiffFileSize {
			findings.add(norm, "file exceeds 5MiB")
			continue
		}
		data, readErr := os.ReadFile(full)
		if readErr != nil {
			return findings, fmt.Errorf("agentcli: read %q: %v", full, readErr)
		}
		if opsBinaryContent(data) {
			continue
		}
		if opsHasConflictMarkers(data) {
			findings.add(norm, "conflict markers")
		}
		if opsHasCredential(data) {
			findings.add(norm, "high-confidence credential")
		}
	}
	if len(baseline) > 0 {
		keys := make([]string, 0, len(baseline))
		for key := range baseline {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, rawPath := range keys {
			norm, err := opsCleanRepoPath(rawPath)
			if err != nil {
				return findings, err
			}
			if mgit.IsForbiddenSensitivePath(norm) {
				return findings, fmt.Errorf("%w: baseline path %q is a forbidden sensitive path", ErrV3OpsRejected, norm)
			}
			expected := strings.ToLower(strings.TrimSpace(baseline[rawPath]))
			expected = strings.TrimPrefix(expected, "sha256:")
			full := filepath.Join(wtPath, filepath.FromSlash(norm))
			if !opsPathInside(wtPath, full) {
				return findings, fmt.Errorf("agentcli: baseline path %q escapes %q", norm, wtPath)
			}
			info, statErr := os.Lstat(full)
			if statErr != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				findings.add(norm, "test baseline file missing or not a regular file")
				continue
			}
			data, readErr := os.ReadFile(full)
			if readErr != nil {
				return findings, fmt.Errorf("agentcli: read %q: %v", full, readErr)
			}
			sum := sha256.Sum256(data)
			got := strings.ToLower(hex.EncodeToString(sum[:]))
			if expected == "" || got != expected {
				findings.add(norm, "test baseline hash mismatch")
			}
		}
	}
	findings.sorted()
	return findings, nil
}

func opsPathInside(root, target string) bool {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	if samePath(cleanRoot, cleanTarget) {
		return true
	}
	return strings.HasPrefix(cleanTarget, cleanRoot+string(os.PathSeparator))
}

func opsSymlinkEscapes(target string) bool {
	t := strings.TrimSpace(target)
	if t == "" {
		return false
	}
	norm := strings.ReplaceAll(t, "\\", "/")
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(t, "~") {
		return true
	}
	if len(t) >= 2 && t[1] == 0x3a {
		return true
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func opsBinaryContent(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return strings.IndexByte(string(data[:n]), 0) >= 0
}

var (
	opsConflictOpenRe  = regexp.MustCompile(`^<{7,}(?: |$)`)
	opsConflictMidRe   = regexp.MustCompile(`^={7}$`)
	opsConflictCloseRe = regexp.MustCompile(`^>{7,}(?: |$)`)
)

// opsHasConflictMarkers reports unresolved merge conflict markers: an open
// (<<<<<<<) or close (>>>>>>>) marker line, or the middle marker line (=======).
func opsHasConflictMarkers(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if opsConflictOpenRe.MatchString(line) || opsConflictMidRe.MatchString(line) || opsConflictCloseRe.MatchString(line) {
			return true
		}
	}
	return false
}

// High-confidence credential patterns aligned with mgit.credentialPatterns.
var opsCredentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY-----`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9]{24,}\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{20,}\b`),
}

func opsHasCredential(data []byte) bool {
	for _, re := range opsCredentialPatterns {
		if re.Match(data) {
			return true
		}
	}
	return false
}

// opsTailBuffer keeps only the last max bytes of a command output.
type opsTailBuffer struct {
	max int
	buf []byte
}

func (b *opsTailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max*2 {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *opsTailBuffer) tail() string {
	data := b.buf
	truncated := false
	if len(data) > b.max {
		data = data[len(data)-b.max:]
		truncated = true
	}
	for len(data) > 0 && !utf8.RuneStart(data[0]) {
		data = data[1:]
	}
	text := string(data)
	if truncated {
		text = opsTailMarker + text
	}
	return text
}

// opsRunCommands executes commands sequentially in dir with a per-command
// timeout and returns the failed command, its bounded tail log and whether the
// timeout fired.
func opsRunCommands(ctx context.Context, dir string, commands []string, timeout time.Duration) (string, string, bool, error) {
	aggregate := &opsTailBuffer{max: opsLogTailBytes}
	for _, command := range commands {
		runCtx := ctx
		var cancel context.CancelFunc
		if timeout > 0 {
			runCtx, cancel = context.WithTimeout(ctx, timeout)
		} else {
			runCtx, cancel = context.WithCancel(ctx)
		}
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(runCtx, "cmd", "/C", command)
		} else {
			cmd = exec.CommandContext(runCtx, "sh", "-c", command)
		}
		procutil.HideWindow(cmd)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		tail := &opsTailBuffer{max: opsLogTailBytes}
		cmd.Stdout = tail
		cmd.Stderr = tail
		runErr := cmd.Run()
		timedOut := runCtx.Err() == context.DeadlineExceeded
		cancel()
		if runErr == nil && !timedOut {
			_, _ = aggregate.Write([]byte(tail.tail()))
			continue
		}
		if timedOut {
			text := tail.tail()
			return command, text, true, fmt.Errorf("%w: verify command %q timed out after %s: %s", ErrV3OpsRejected, command, timeout, text)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			text := tail.tail()
			return command, text, false, fmt.Errorf("%w: verify command %q aborted: %v", ErrV3OpsRejected, command, ctxErr)
		}
		if runErr != nil {
			text := tail.tail()
			return command, text, false, fmt.Errorf("%w: verify command %q failed in %q: %v: %s", ErrV3OpsRejected, command, dir, runErr, text)
		}
	}
	return "", aggregate.tail(), false, nil
}

func opsNonBlank(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func opsUniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// ---------------------------------------------------------------------------
// Wave conflict resolution: begin / finish (docs/ARCHITECTURE.md §5.2, §6.1.2 #8)
// ---------------------------------------------------------------------------

// WaveConflictBeginLocal prepares .worktrees/<gid>/wave-<sid>-<w> on a local
// branch starting at WaveBaseSHA, fetches WaveBaseSHA and every conflicting
// task commit from Hub Managed Git (explicit URL, never origin) and merges the
// task commits sequentially so a real conflict stops the merge with the
// conflicted files reported.
func WaveConflictBeginLocal(ctx context.Context, opts WaveConflictBeginOptions) (WaveConflictBeginResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var result WaveConflictBeginResult
	repoAbs, err := opsRepoRoot(ctx, opts.RepoDir)
	if err != nil {
		return result, err
	}
	baseSpec := strings.TrimSpace(opts.WaveBaseSHA)
	if baseSpec == "" {
		return result, fmt.Errorf("%w: WaveBaseSHA is required", ErrV3OpsRejected)
	}
	taskCommits, err := opsValidateFetchSpecs(opts.TaskCommits)
	if err != nil {
		return result, err
	}
	if strings.TrimSpace(opts.HubGitURL) != "" {
		fetchSpecs := append([]string{baseSpec}, taskCommits...)
		if err := opsFetchExplicit(ctx, repoAbs, opts.HubGitURL, opts.Token, fetchSpecs...); err != nil {
			return result, err
		}
	}
	baseSHA, err := resolveBaseCommit(ctx, repoAbs, "", baseSpec)
	if err != nil {
		return result, err
	}
	result.WaveBaseSHA = baseSHA
	resolvedCommits := make([]string, 0, len(taskCommits))
	for _, spec := range taskCommits {
		sha, resolveErr := resolveBaseCommit(ctx, repoAbs, "", spec)
		if resolveErr != nil {
			return result, resolveErr
		}
		resolvedCommits = append(resolvedCommits, sha)
	}
	wtPath, err := opsWaveWorktreePath(repoAbs, opts.GroupID, opts.StageID, opts.WaveNumber)
	if err != nil {
		return result, err
	}
	result.WorktreePath = wtPath
	branch, err := opsWaveLocalBranch(opts.GroupID, opts.StageID, opts.WaveNumber)
	if err != nil {
		return result, err
	}
	// A session that already entered a previous conflict resolution tree is
	// force-reset back to the wave base before merging again.
	if err := opsEnsureWorktree(ctx, repoAbs, wtPath, branch, baseSHA); err != nil {
		return result, err
	}
	result.MergedCommits = resolvedCommits
	for _, commit := range resolvedCommits {
		merge := runGit(ctx, wtPath, "merge", "--no-ff", "--no-edit", commit)
		if merge.ok() {
			continue
		}
		conflicts := opsUnmergedFiles(ctx, wtPath)
		if len(conflicts) == 0 {
			return result, merge.failure("merge wave task commit", wtPath)
		}
		result.Conflicted = true
		result.ConflictFiles = conflicts
		head := runGit(ctx, wtPath, "rev-parse", "--verify", "HEAD")
		if head.ok() {
			result.HeadSHA = head.out()
		}
		return result, nil
	}
	head := runGit(ctx, wtPath, "rev-parse", "--verify", "HEAD")
	if !head.ok() {
		return result, head.failure("rev-parse", wtPath)
	}
	result.HeadSHA = head.out()
	return result, nil
}

// WaveConflictFinishLocal hard-gates a resolved wave conflict: no unresolved
// conflicts, every change stays inside the non-test/non-test-config wave
// approved scope union, both tasks approved test commands pass, then a
// canonical commit is created and optionally pushed to the wave staging ref
// carrying the one-time conflict_approval_id headers.
func WaveConflictFinishLocal(ctx context.Context, opts WaveConflictFinishOptions) (WaveConflictFinishResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var result WaveConflictFinishResult
	repoAbs, err := opsRepoRoot(ctx, opts.RepoDir)
	if err != nil {
		return result, err
	}
	baseSpec := strings.TrimSpace(opts.WaveBaseSHA)
	if baseSpec == "" {
		return result, fmt.Errorf("%w: WaveBaseSHA is required", ErrV3OpsRejected)
	}
	baseSHA, err := resolveBaseCommit(ctx, repoAbs, "", baseSpec)
	if err != nil {
		return result, err
	}
	wtPath, err := opsWaveWorktreePath(repoAbs, opts.GroupID, opts.StageID, opts.WaveNumber)
	if err != nil {
		return result, err
	}
	if _, statErr := os.Lstat(wtPath); statErr != nil {
		if os.IsNotExist(statErr) {
			return result, fmt.Errorf("%w: wave conflict worktree %q does not exist; run wave-conflict-begin first", ErrV3OpsRejected, wtPath)
		}
		return result, fmt.Errorf("agentcli: stat %q: %v", wtPath, statErr)
	}
	if !worktreeRegistered(ctx, repoAbs, wtPath) {
		return result, fmt.Errorf("%w: %q is not a registered git worktree", ErrV3OpsRejected, wtPath)
	}
	// 1. Unresolved conflicts are a hard rejection.
	if conflicts := opsUnmergedFiles(ctx, wtPath); len(conflicts) > 0 {
		return result, fmt.Errorf("%w: unresolved conflict in %s", ErrV3OpsRejected, strings.Join(conflicts, ", "))
	}
	// 2. Every change must stay inside the wave non-test approved scope union and
	// never touch a test file, test/build config, sensitive path or >5MiB blob.
	changed, err := opsChangedFiles(ctx, wtPath, baseSHA)
	if err != nil {
		return result, err
	}
	result.ChangedFiles = changed
	var outOfScope, forbiddenTest, sensitive []string
	for _, raw := range changed {
		norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
		if norm == "" {
			continue
		}
		if mgit.IsTestOrTestConfigFile(norm) {
			forbiddenTest = append(forbiddenTest, norm)
		}
		if mgit.IsForbiddenSensitivePath(norm) {
			sensitive = append(sensitive, norm)
		}
		if !opsScopeContains(opts.ApprovedScope, norm) {
			outOfScope = append(outOfScope, norm)
		}
	}
	sort.Strings(forbiddenTest)
	sort.Strings(sensitive)
	sort.Strings(outOfScope)
	if len(forbiddenTest) > 0 || len(sensitive) > 0 || len(outOfScope) > 0 {
		result.ScopeExceeded = true
		result.OutOfScope = outOfScope
		parts := make([]string, 0, 3)
		if len(forbiddenTest) > 0 {
			parts = append(parts, "test/test-config files are forbidden: "+strings.Join(forbiddenTest, ", "))
		}
		if len(sensitive) > 0 {
			parts = append(parts, "sensitive paths are forbidden: "+strings.Join(sensitive, ", "))
		}
		if len(outOfScope) > 0 {
			parts = append(parts, "outside wave approved_scope: "+strings.Join(outOfScope, ", "))
		}
		return result, fmt.Errorf("%w: %w: %s", ErrV3OpsRejected, ErrV3OpsScopeRejected, strings.Join(parts, "; "))
	}
	if len(changed) == 0 {
		return result, fmt.Errorf("%w: wave conflict resolution has no changes relative to %s", ErrV3OpsRejected, baseSHA)
	}
	findings, err := opsScanWorktreeFiles(wtPath, changed, nil)
	if err != nil {
		return result, err
	}
	if len(findings.violations) > 0 {
		return result, fmt.Errorf("%w: static gate violations: %s", ErrV3OpsRejected, strings.Join(findings.violations, "; "))
	}
	// 3. Re-run both tasks approved test commands; any failure rejects locally.
	commands := opsNonBlank(opts.Commands)
	if len(commands) == 0 {
		return result, fmt.Errorf("%w: wave conflict resolution requires non-empty approved test commands", ErrV3OpsRejected)
	}
	timeout := opts.CommandTimeout
	if timeout <= 0 {
		timeout = opsDefaultCommandTimeout
	}
	failed, tail, _, runErr := opsRunCommands(ctx, wtPath, commands, timeout)
	result.TruncatedLog = tail
	if runErr != nil {
		result.FailedCommand = failed
		return result, runErr
	}
	// 4. Canonical commit with MaesGate trailers.
	message := opsWaveConflictCommitMessage(opts)
	sha, err := opsCommit(ctx, wtPath, message)
	if err != nil {
		return result, err
	}
	result.CommitSHA = sha
	// 5. Optional push to the wave staging ref with the conflict credential headers.
	if strings.TrimSpace(opts.HubGitURL) != "" {
		remoteRef := strings.TrimSpace(opts.RemoteRef)
		if remoteRef == "" {
			if strings.TrimSpace(opts.GroupID) == "" || strings.TrimSpace(opts.StageID) == "" || opts.WaveNumber <= 0 {
				return result, fmt.Errorf("agentcli: wave push requires GroupID, StageID and WaveNumber")
			}
			remoteRef = mgit.WaveBranchRef(opts.GroupID, opts.StageID, opts.WaveNumber)
		}
		if err := validateRemoteRef(remoteRef); err != nil {
			return result, err
		}
		sessionID := strings.TrimSpace(opts.SessionIDForPush)
		if sessionID == "" {
			sessionID = strings.TrimSpace(opts.SessionID)
		}
		if err := PushExplicitRefWithHeaders(ctx, wtPath, opts.HubGitURL, opts.Token, "HEAD", remoteRef, PushHeaders{
			GroupID:      opts.GroupID,
			CredentialID: opts.ConflictApprovalID,
			SessionID:    sessionID,
			LeaseEpoch:   opts.LeaseEpoch,
			V3Mode:       v3OpsModeWaveConflict,
		}); err != nil {
			return result, err
		}
		result.PushedRef = remoteRef
	}
	return result, nil
}

const v3OpsModeWaveConflict = "wave_conflict"

// opsValidateFetchSpecs trims and validates explicit fetch specs (SHA or full ref).
func opsValidateFetchSpecs(specs []string) ([]string, error) {
	out := make([]string, 0, len(specs))
	for _, raw := range specs {
		spec := strings.TrimSpace(raw)
		if spec == "" {
			continue
		}
		if strings.HasPrefix(spec, "-") || strings.ContainsAny(spec, " \t\r\n:") {
			return nil, fmt.Errorf("%w: invalid fetch spec %q", ErrInvalidRef, spec)
		}
		if !isHexObjectID(spec) && !strings.HasPrefix(spec, "refs/") {
			return nil, fmt.Errorf("%w: fetch spec %q must be a full ref or object id", ErrInvalidRef, spec)
		}
		out = append(out, spec)
	}
	return out, nil
}

// opsFetchExplicit fetches explicit specs from an explicit Hub Managed Git URL
// with the Node Token passed only through -c http.extraHeader; origin and
// .git/config are never touched and the token is redacted from failures.
func opsFetchExplicit(ctx context.Context, repoAbs, hubGitURL, token string, specs ...string) error {
	cleaned, err := opsValidateFetchSpecs(specs)
	if err != nil {
		return err
	}
	if len(cleaned) == 0 {
		return fmt.Errorf("%w: at least one fetch spec is required", ErrV3OpsRejected)
	}
	url, err := validateRemoteURL(hubGitURL)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return ErrMissingToken
	}
	args := []string{"-c", authConfigValue(token), "fetch", "--no-tags", url}
	args = append(args, cleaned...)
	result := runGit(ctx, repoAbs, args...)
	if !result.ok() {
		return redactedGitFailure(result, "fetch managed git", repoAbs, token)
	}
	return nil
}

// opsUnmergedFiles returns the conflict-marked paths (git diff --diff-filter=U).
func opsUnmergedFiles(ctx context.Context, dir string) []string {
	result := runGit(ctx, dir, "diff", "--name-only", "--diff-filter=U", "-z")
	if !result.ok() {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, 4)
	for _, item := range strings.Split(result.stdout, "\x00") {
		norm := strings.ReplaceAll(strings.TrimSpace(item), "\\", "/")
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	sort.Strings(out)
	return out
}

// opsChangedFiles lists the real changes in dir relative to baseSHA: tracked
// and staged changes plus untracked (non-ignored) files, renames disabled.
func opsChangedFiles(ctx context.Context, dir, baseSHA string) ([]string, error) {
	rev := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", baseSHA+"^{commit}")
	if !rev.ok() || rev.out() == "" {
		return nil, fmt.Errorf("%w: %q (%s)", ErrBaseCommitNotFound, baseSHA, rev.detail())
	}
	diff := runGit(ctx, dir, "diff", "--name-only", "--no-renames", "-z", rev.out())
	if !diff.ok() {
		return nil, diff.failure("diff", dir)
	}
	untracked := runGit(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if !untracked.ok() {
		return nil, untracked.failure("ls-files", dir)
	}
	seen := map[string]bool{}
	files := make([]string, 0, 8)
	add := func(raw string) {
		for _, item := range strings.Split(raw, "\x00") {
			norm := strings.ReplaceAll(strings.TrimSpace(item), "\\", "/")
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			files = append(files, norm)
		}
	}
	add(diff.stdout)
	add(untracked.stdout)
	sort.Strings(files)
	return files, nil
}

// opsScopeContains mirrors mgit.v3ScopeContains: exact file match or a
// directory prefix entry.
func opsScopeContains(scope []string, filePath string) bool {
	normFile := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/"), "./")
	for _, raw := range scope {
		norm := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "./")
		for strings.HasSuffix(norm, "/") && norm != "/" {
			norm = strings.TrimSuffix(norm, "/")
		}
		if norm == "" || norm == "." {
			continue
		}
		if norm == normFile || strings.HasPrefix(normFile, norm+"/") {
			return true
		}
	}
	return false
}

// opsCommit stages everything (git add -A) and creates a commit only when
// something is staged, returning the resulting HEAD SHA.
func opsCommit(ctx context.Context, dir, message string) (string, error) {
	if add := runGit(ctx, dir, "add", "-A"); !add.ok() {
		return "", add.failure("add", dir)
	}
	staged := runGit(ctx, dir, "diff", "--cached", "--name-only", "-z")
	if !staged.ok() {
		return "", staged.failure("diff --cached", dir)
	}
	if strings.TrimSpace(strings.ReplaceAll(staged.stdout, "\x00", "")) != "" {
		if commit := runGit(ctx, dir, "commit", "-m", message); !commit.ok() {
			return "", commit.failure("commit", dir)
		}
	}
	head := runGit(ctx, dir, "rev-parse", "--verify", "HEAD")
	if !head.ok() || head.out() == "" {
		return "", head.failure("rev-parse", dir)
	}
	return head.out(), nil
}

// opsWaveConflictCommitMessage renders the canonical wave conflict commit with
// MaesGate-Group / MaesGate-Stage / MaesGate-Wave / MaesGate-Approval trailers.
func opsWaveConflictCommitMessage(opts WaveConflictFinishOptions) string {
	subject := fmt.Sprintf("chore(%s/%d): resolve wave conflict", strings.TrimSpace(opts.StageID), opts.WaveNumber)
	trailers := make([]string, 0, 4)
	if v := strings.TrimSpace(opts.GroupID); v != "" {
		trailers = append(trailers, "MaesGate-Group: "+v)
	}
	if v := strings.TrimSpace(opts.StageID); v != "" {
		trailers = append(trailers, "MaesGate-Stage: "+v)
	}
	if opts.WaveNumber > 0 {
		trailers = append(trailers, fmt.Sprintf("MaesGate-Wave: %d", opts.WaveNumber))
	}
	if v := strings.TrimSpace(opts.ConflictApprovalID); v != "" {
		trailers = append(trailers, "MaesGate-Approval: "+v)
	}
	if len(trailers) == 0 {
		return subject
	}
	return subject + "\n\n" + strings.Join(trailers, "\n")
}

// ---------------------------------------------------------------------------
// Architect read-only verify checkout (docs/ARCHITECTURE.md §7)
// ---------------------------------------------------------------------------

// CheckoutVerifyWorktreeLocal fetches the target commit from Hub Managed Git
// (explicit URL, never origin) and checks it out detached into
// .worktrees/<gid>/verify-<sid>. It never touches the architect main workspace,
// its current branch or HEAD.
func CheckoutVerifyWorktreeLocal(ctx context.Context, opts CheckoutVerifyOptions) (CheckoutVerifyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var result CheckoutVerifyResult
	repoAbs, err := opsRepoRoot(ctx, opts.RepoDir)
	if err != nil {
		return result, err
	}
	heads := make([]string, 0, 2)
	if head := strings.TrimSpace(opts.GroupHeadSHA); head != "" {
		heads = append(heads, head)
	}
	if waveBase := strings.TrimSpace(opts.WaveBaseSHA); waveBase != "" {
		heads = append(heads, waveBase)
	}
	tasks, err := opsValidateFetchSpecs(opts.TaskCommits)
	if err != nil {
		return result, err
	}
	heads = append(heads, tasks...)
	specs, err := opsValidateFetchSpecs(heads)
	if err != nil {
		return result, err
	}
	if len(specs) == 0 {
		return result, fmt.Errorf("%w: GroupHeadSHA is required", ErrV3OpsRejected)
	}
	if strings.TrimSpace(opts.HubGitURL) != "" {
		if err := opsFetchExplicit(ctx, repoAbs, opts.HubGitURL, opts.Token, specs...); err != nil {
			return result, err
		}
	}
	commitSpec := strings.TrimSpace(opts.GroupHeadSHA)
	if commitSpec == "" {
		commitSpec = specs[0]
	}
	commitSHA, err := resolveBaseCommit(ctx, repoAbs, "", commitSpec)
	if err != nil {
		return result, err
	}
	wtPath, err := opsVerifyWorktreePath(repoAbs, opts.GroupID, opts.StageID)
	if err != nil {
		return result, err
	}
	if err := opsEnsureWorktree(ctx, repoAbs, wtPath, "", commitSHA); err != nil {
		return result, err
	}
	headSHA, clean, err := opsWorktreeHeadAndClean(ctx, wtPath)
	if err != nil {
		return result, err
	}
	if headSHA != commitSHA {
		return result, fmt.Errorf("%w: verify worktree HEAD %q does not match requested commit %q", ErrV3OpsRejected, headSHA, commitSHA)
	}
	if !clean {
		return result, fmt.Errorf("%w: verify worktree %q is not clean after checkout", ErrV3OpsRejected, wtPath)
	}
	// Detached HEAD is the read-only guarantee: no local branch can be advanced.
	sym := runGit(ctx, wtPath, "symbolic-ref", "--quiet", "--short", "HEAD")
	detached := !sym.ok() || strings.TrimSpace(sym.stdout) == ""
	if !detached {
		return result, fmt.Errorf("%w: verify worktree %q is not on a detached HEAD", ErrV3OpsRejected, wtPath)
	}
	result.WorktreePath = wtPath
	result.HeadSHA = headSHA
	result.Detached = true
	result.CleanTree = true
	return result, nil
}

// ---------------------------------------------------------------------------
// Architect local close-out: apply-merged (docs/ARCHITECTURE.md §5.3)
// ---------------------------------------------------------------------------

// ApplyMergedLocal fetches refs/heads/maesgate/<gid>/merged into the local
// independent branch maesgate-merged/<gid> (never origin) and then either
// stops (fetch-only), returns the diff (diff) or re-checks the workspace at
// runtime and merges it (merge). The merge mode re-runs the dirty-worktree and
// current-branch checks at execution time and rejects with
// ErrDirtyWorktreeForMerge / ErrBranchMismatchForMerge, telling the caller to
// fall back to --mode fetch-only.
func ApplyMergedLocal(ctx context.Context, opts ApplyMergedOptions) (ApplyMergedResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var result ApplyMergedResult
	repoAbs, err := opsRepoRoot(ctx, opts.RepoDir)
	if err != nil {
		return result, err
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "fetch-only"
	}
	switch mode {
	case "merge", "fetch-only", "diff":
	default:
		return result, fmt.Errorf("%w: unknown apply-merged mode %q (want merge|fetch-only|diff)", ErrV3OpsRejected, opts.Mode)
	}
	result.Mode = mode
	gid := strings.TrimSpace(opts.GroupID)
	if err := validateID("group id", gid); err != nil {
		return result, fmt.Errorf("%w: %v", ErrInvalidID, err)
	}
	mergedRef := mgit.GroupMergedRef(gid)
	localBranch := opsMergedBranchPrefix + gid
	if err := validateBranchName(localBranch); err != nil {
		return result, err
	}
	result.MergedRef = mergedRef
	result.LocalBranch = localBranch
	previousHead, _, headErr := opsWorktreeHeadAndClean(ctx, repoAbs)
	if headErr != nil {
		return result, headErr
	}
	result.PreviousHeadSHA = previousHead

	// Merge mode: runtime re-check of the local workspace BEFORE fetching so a
	// dirty workspace or a switched branch is rejected up front.
	if mode == "merge" {
		if err := opsCheckMergeWorkspace(ctx, repoAbs, opts.ExpectedBranch); err != nil {
			return result, err
		}
	}

	// Fetch the merged ref into the local independent branch without touching
	// the checked-out branch or the working tree.
	fetchRefSpec := "+" + mergedRef + ":refs/heads/" + localBranch
	if err := opsFetchToBranch(ctx, repoAbs, opts.HubGitURL, opts.Token, fetchRefSpec); err != nil {
		return result, err
	}
	mergedSHA, err := resolveBaseCommit(ctx, repoAbs, "", "refs/heads/"+localBranch)
	if err != nil {
		return result, err
	}
	result.MergedSHA = mergedSHA

	switch mode {
	case "fetch-only":
		return result, nil
	case "diff":
		baseRef, baseErr := opsMergedDiffBase(ctx, repoAbs, gid, opts.BaseSHA)
		if baseErr != nil {
			return result, baseErr
		}
		stat := runGit(ctx, repoAbs, "diff", "--stat", baseRef, "refs/heads/"+localBranch)
		if !stat.ok() {
			return result, stat.failure("diff --stat", repoAbs)
		}
		full := runGit(ctx, repoAbs, "diff", baseRef, "refs/heads/"+localBranch)
		if !full.ok() {
			return result, full.failure("diff", repoAbs)
		}
		result.DiffStat = stat.stdout
		result.Diff = full.stdout
		return result, nil
	}

	// mode == merge: re-check the workspace AGAIN at execution time (the user may
	// have changed files or switched branch after the command was copied).
	if err := opsCheckMergeWorkspace(ctx, repoAbs, opts.ExpectedBranch); err != nil {
		return result, err
	}
	if currentBranch := readCurrentBranch(ctx, repoAbs); currentBranch == "" {
		return result, fmt.Errorf("%w: workspace %q has a detached HEAD; refusing to merge", ErrBranchMismatchForMerge, repoAbs)
	}
	merge := runGit(ctx, repoAbs, "merge", "--no-ff", "--no-edit", localBranch)
	if !merge.ok() {
		// Never leave a conflicted or half-merged workspace behind.
		conflicts := opsUnmergedFiles(ctx, repoAbs)
		_ = runGit(ctx, repoAbs, "merge", "--abort")
		if len(conflicts) > 0 {
			return result, fmt.Errorf("%w: merge of %s conflicted in %s; aborted (use --mode diff to review)", ErrV3OpsRejected, localBranch, strings.Join(conflicts, ", "))
		}
		return result, merge.failure("merge merged branch", repoAbs)
	}
	mergedHead := runGit(ctx, repoAbs, "rev-parse", "--verify", "HEAD")
	if !mergedHead.ok() {
		return result, mergedHead.failure("rev-parse", repoAbs)
	}
	result.MergedHeadSHA = mergedHead.out()
	return result, nil
}

// opsCheckMergeWorkspace re-checks at runtime that the workspace is clean and
// on the expected branch. Any violation is a hard rejection that points the
// caller to --mode fetch-only.
func opsCheckMergeWorkspace(ctx context.Context, repoAbs, expectedBranch string) error {
	status := runGit(ctx, repoAbs, "status", "--porcelain", "--untracked-files=normal")
	if !status.ok() {
		return status.failure("status", repoAbs)
	}
	if strings.TrimSpace(status.stdout) != "" {
		return fmt.Errorf("%w: %q has uncommitted changes", ErrDirtyWorktreeForMerge, repoAbs)
	}
	expected := strings.TrimSpace(expectedBranch)
	if expected == "" {
		return nil
	}
	if err := validateBranchName(expected); err != nil {
		return err
	}
	current := readCurrentBranch(ctx, repoAbs)
	if current != expected {
		return fmt.Errorf("%w: current branch %q, expected %q", ErrBranchMismatchForMerge, current, expected)
	}
	return nil
}

// opsMergedBranchPrefix is already declared above; opsFetchToBranch fetches the
// given refspec from an explicit Hub Managed Git URL into a local branch with
// the Node Token passed only through -c http.extraHeader.
func opsFetchToBranch(ctx context.Context, repoAbs, hubGitURL, token, refspec string) error {
	url, err := validateRemoteURL(hubGitURL)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return ErrMissingToken
	}
	refspec = strings.TrimSpace(refspec)
	if refspec == "" {
		return fmt.Errorf("%w: fetch refspec is empty", ErrInvalidRef)
	}
	result := runGit(ctx, repoAbs, "-c", authConfigValue(token), "fetch", "--no-tags", url, refspec)
	if !result.ok() {
		return redactedGitFailure(result, "fetch merged branch", repoAbs, token)
	}
	return nil
}

// opsMergedDiffBase chooses the diff base for --mode diff: explicit BaseSHA,
// then the local group base branch, then HEAD.
func opsMergedDiffBase(ctx context.Context, repoAbs, gid, baseSHA string) (string, error) {
	if explicit := strings.TrimSpace(baseSHA); explicit != "" {
		sha, err := resolveBaseCommit(ctx, repoAbs, "", explicit)
		if err != nil {
			return "", err
		}
		return sha, nil
	}
	baseBranch := "refs/heads/maesgate/" + gid + "/base"
	if sha, err := resolveBaseCommit(ctx, repoAbs, "", baseBranch); err == nil {
		return sha, nil
	}
	sha, err := resolveBaseCommit(ctx, repoAbs, "", "HEAD")
	if err != nil {
		return "", err
	}
	return sha, nil
}
