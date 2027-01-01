package agentcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrCleanupSignatureInvalid rejects a cleanup request whose one-time group
// signature is missing or does not verify, before any worktree is touched.
var ErrCleanupSignatureInvalid = errors.New("agentcli: cleanup group signature invalid")

// CleanupGroupOptions carries the two guards required before a terminal group
// cleanup deletes anything: signature ownership and local process quiescence.
type CleanupGroupOptions struct {
	// VerifySignature checks that signature belongs to groupID on this node.
	VerifySignature func(groupID, signature string) bool
	// ConfirmProcessesExited verifies no old local process still works inside
	// the group worktrees. A non-nil error aborts cleanup without deleting.
	ConfirmProcessesExited func(groupID string) error
}

// CleanupGroupResult reports what a verified cleanup removed and whether the
// node may send its durable ACK back to the Hub.
type CleanupGroupResult struct {
	GroupID      string   `json:"group_id"`
	CleanedPaths []string `json:"cleaned_paths"`
	CanACK       bool     `json:"can_ack"`
}

// GroupWorktreeRoot returns <repo>/.worktrees/<gid>, the per-group isolation
// root that is retained until the group reaches a terminal state.
func GroupWorktreeRoot(repoDir, gid string) (string, error) {
	return groupWorktreePath(repoDir, gid)
}

// GroupTaskWorktreePath returns <repo>/.worktrees/<gid>/<tid>.
func GroupTaskWorktreePath(repoDir, gid, tid string) (string, error) {
	return groupWorktreePath(repoDir, gid, tid)
}

// GroupWaveConflictWorktreePath returns
// <repo>/.worktrees/<gid>/wave-<sid>-<wave>.
func GroupWaveConflictWorktreePath(repoDir, gid, sid string, waveNum int) (string, error) {
	if waveNum <= 0 {
		return "", fmt.Errorf("%w: wave number %d must be positive", ErrInvalidWorktree, waveNum)
	}
	name, err := stageWorktreeName("wave-", sid, waveNum)
	if err != nil {
		return "", err
	}
	return groupWorktreePath(repoDir, gid, name)
}

// GroupVerifyWorktreePath returns <repo>/.worktrees/<gid>/verify-<sid>.
func GroupVerifyWorktreePath(repoDir, gid, sid string) (string, error) {
	name, err := stageWorktreeName("verify-", sid, 0)
	if err != nil {
		return "", err
	}
	return groupWorktreePath(repoDir, gid, name)
}

// GroupFixWorktreePath returns <repo>/.worktrees/<gid>/fix-<sid>-<attempt>.
func GroupFixWorktreePath(repoDir, gid, sid string, attempt int) (string, error) {
	if attempt <= 0 {
		return "", fmt.Errorf("%w: fix attempt %d must be positive", ErrInvalidWorktree, attempt)
	}
	name, err := stageWorktreeName("fix-", sid, attempt)
	if err != nil {
		return "", err
	}
	return groupWorktreePath(repoDir, gid, name)
}

// groupWorktreePath joins validated segments under <repo>/.worktrees and
// rejects any traversal outside the repository.
func groupWorktreePath(repoDir string, segments ...string) (string, error) {
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	parts := append([]string{WorktreesDirName}, segments...)
	joined, err := secureJoin(abs, parts...)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	return joined, nil
}

// stageWorktreeName builds a stage-scoped worktree directory segment and
// validates the stage id so no path separator or traversal can slip in.
func stageWorktreeName(prefix, sid string, suffix int) (string, error) {
	sid = strings.TrimSpace(sid)
	if err := validateID("stage id", sid); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	if suffix > 0 {
		return fmt.Sprintf("%s%s-%d", prefix, sid, suffix), nil
	}
	return prefix + sid, nil
}

// validateGroupWorktreePath enforces that creation targets a per-group
// worktree under <repo>/.worktrees/<group>/<name> and cannot escape the
// repository (including through a symlinked path).
func validateGroupWorktreePath(repoAbs, wtPath string) (string, error) {
	trimmed := strings.TrimSpace(wtPath)
	if trimmed == "" {
		return "", fmt.Errorf("%w: worktree path is empty", ErrInvalidWorktree)
	}
	candidate := trimmed
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(repoAbs, candidate)
	}
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("agentcli: resolve worktree path %q: %v", wtPath, err)
	}
	abs = filepath.Clean(abs)
	rel, err := filepath.Rel(repoAbs, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: worktree path %q escapes repository", ErrInvalidWorktree, wtPath)
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || parts[0] != WorktreesDirName {
		return "", fmt.Errorf("%w: worktree path %q must be .worktrees/<group>/<name>", ErrInvalidWorktree, wtPath)
	}
	if err := validateID("group id", parts[1]); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	if err := validateID("worktree name", parts[2]); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	if resolved := canonicalPath(abs); resolved != abs {
		resolvedRel, relErr := filepath.Rel(canonicalPath(repoAbs), resolved)
		if relErr != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("%w: worktree path %q resolves outside repository", ErrInvalidWorktree, wtPath)
		}
	}
	return abs, nil
}

// CreateGroupWorktree creates a per-group isolated worktree at wtPath on a new
// branch based on baseCommit. It always writes info/exclude first and refuses
// paths outside .worktrees/<group>/.
func CreateGroupWorktree(ctx context.Context, repoDir, branch, wtPath, baseCommit string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return err
	}
	if !isGitWorkTree(ctx, repoAbs) {
		return fmt.Errorf("%w: %q", ErrNotGitRepository, repoAbs)
	}
	branch = strings.TrimSpace(branch)
	if err := validateBranchName(branch); err != nil {
		return err
	}
	path, err := validateGroupWorktreePath(repoAbs, wtPath)
	if err != nil {
		return err
	}
	commit, err := resolveBaseCommit(ctx, repoAbs, "", baseCommit)
	if err != nil {
		return err
	}
	if _, statErr := os.Lstat(path); statErr == nil {
		return fmt.Errorf("%w: %q already exists", ErrWorktreeExists, path)
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("agentcli: stat %q: %v", path, statErr)
	}
	if err := EnsureLocalInfoExclude(ctx, repoAbs); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("agentcli: create group worktree dir %q: %v", filepath.Dir(path), err)
	}
	add := runGit(ctx, repoAbs, "worktree", "add", "-b", branch, path, commit)
	if !add.ok() {
		return add.failure("create group worktree", repoAbs)
	}
	return nil
}

// ResetCleanVerifyWorktree ensures .worktrees/<gid>/verify-<sid> exists and is
// a pristine detached checkout of targetSHA, then hard-asserts HEAD equals the
// resolved target and the tree has no pending changes.
func ResetCleanVerifyWorktree(ctx context.Context, repoDir, gid, sid, targetSHA string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return err
	}
	if !isGitWorkTree(ctx, repoAbs) {
		return fmt.Errorf("%w: %q", ErrNotGitRepository, repoAbs)
	}
	path, err := GroupVerifyWorktreePath(repoAbs, gid, sid)
	if err != nil {
		return err
	}
	commit, err := resolveBaseCommit(ctx, repoAbs, "", targetSHA)
	if err != nil {
		return err
	}
	if err := EnsureLocalInfoExclude(ctx, repoAbs); err != nil {
		return err
	}
	_, statErr := os.Lstat(path)
	exists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("agentcli: stat verify worktree %q: %v", path, statErr)
	}
	registered := worktreeRegistered(ctx, repoAbs, path)
	if exists && !registered {
		return fmt.Errorf("%w: verify worktree %q exists but is not registered", ErrInvalidWorktree, path)
	}
	if !registered {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("agentcli: create verify worktree dir %q: %v", filepath.Dir(path), err)
		}
		add := runGit(ctx, repoAbs, "worktree", "add", "--detach", path, commit)
		if !add.ok() {
			return add.failure("create verify worktree", repoAbs)
		}
	}
	checkout := runGit(ctx, path, "checkout", "--detach", "--force", commit)
	if !checkout.ok() {
		return checkout.failure("reset verify worktree", path)
	}
	clean := runGit(ctx, path, "clean", "-fdx")
	if !clean.ok() {
		return clean.failure("clean verify worktree", path)
	}
	head := runGit(ctx, path, "rev-parse", "HEAD")
	if !head.ok() || head.out() != commit {
		return fmt.Errorf("agentcli: verify worktree %q HEAD %q != expected %q (%s)", path, head.out(), commit, head.detail())
	}
	status := runGit(ctx, path, "status", "--porcelain")
	if !status.ok() {
		return status.failure("inspect verify worktree status", path)
	}
	if dirty := strings.TrimSpace(status.stdout); dirty != "" {
		return fmt.Errorf("agentcli: verify worktree %q is not clean after reset: %s", path, lastNonEmptyLine(dirty))
	}
	return nil
}

// CleanupGroupWorktrees removes every worktree and leftover under
// <repo>/.worktrees/<gid>/ after verifying the cleanup signature, optionally
// confirming old local processes have exited, and pruning git metadata. It is
// idempotent when the group root is already gone.
func CleanupGroupWorktrees(ctx context.Context, repoDir, gid, signature string, opts CleanupGroupOptions) (CleanupGroupResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := CleanupGroupResult{GroupID: strings.TrimSpace(gid)}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return result, err
	}
	if !isGitWorkTree(ctx, repoAbs) {
		return result, fmt.Errorf("%w: %q", ErrNotGitRepository, repoAbs)
	}
	root, err := GroupWorktreeRoot(repoAbs, gid)
	if err != nil {
		return result, err
	}
	if strings.TrimSpace(signature) == "" {
		return result, fmt.Errorf("%w: signature is required", ErrCleanupSignatureInvalid)
	}
	if opts.VerifySignature == nil {
		return result, fmt.Errorf("%w: no signature verifier configured", ErrCleanupSignatureInvalid)
	}
	if !opts.VerifySignature(result.GroupID, signature) {
		return result, fmt.Errorf("%w: group %q signature rejected", ErrCleanupSignatureInvalid, result.GroupID)
	}
	if opts.ConfirmProcessesExited != nil {
		if err := opts.ConfirmProcessesExited(result.GroupID); err != nil {
			return result, fmt.Errorf("agentcli: cleanup group %q: %w", result.GroupID, err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			result.CanACK = true
			return result, nil
		}
		return result, fmt.Errorf("agentcli: read group worktree root %q: %v", root, err)
	}
	var errs []error
	for _, entry := range entries {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		child := filepath.Join(root, entry.Name())
		if worktreeRegistered(ctx, repoAbs, child) {
			remove := runGit(ctx, repoAbs, "worktree", "remove", "--force", child)
			if !remove.ok() {
				errs = append(errs, remove.failure("remove group worktree", repoAbs))
				continue
			}
			result.CleanedPaths = append(result.CleanedPaths, child)
			continue
		}
		if err := os.RemoveAll(child); err != nil {
			errs = append(errs, fmt.Errorf("agentcli: remove leftover %q: %v", child, err))
			continue
		}
		result.CleanedPaths = append(result.CleanedPaths, child)
	}
	prune := runGit(ctx, repoAbs, "worktree", "prune")
	if !prune.ok() {
		errs = append(errs, prune.failure("prune worktrees", repoAbs))
	}
	if len(result.CleanedPaths) > 0 {
		removeEmptyDir(root)
		removeEmptyDir(filepath.Join(repoAbs, WorktreesDirName))
	}
	joinedErr := errors.Join(errs...)
	result.CanACK = joinedErr == nil
	if joinedErr != nil {
		return result, joinedErr
	}
	return result, nil
}
