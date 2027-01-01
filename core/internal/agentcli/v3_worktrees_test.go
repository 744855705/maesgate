package agentcli_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

func TestEnsureLocalInfoExcludeConcurrentWriters(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, _ := setupWorkspaceRepo(t, "exclude-concurrent")
	gitignoreBefore := readTestFile(t, filepath.Join(repo, ".gitignore"))
	excludePath, err := agentcli.ResolveInfoExcludePath(ctx, repo)
	if err != nil {
		t.Fatalf("ResolveInfoExcludePath: %v", err)
	}
	if !filepath.IsAbs(excludePath) || !strings.HasSuffix(excludePath, filepath.Join(".git", "info", "exclude")) {
		t.Fatalf("unexpected exclude path %q", excludePath)
	}

	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := agentcli.EnsureLocalInfoExclude(ctx, repo, fmt.Sprintf("extra-%02d.log", n)); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent EnsureLocalInfoExclude: %v", err)
	}

	content := readTestFile(t, excludePath)
	if strings.Count(content, ".worktrees/") != 1 || strings.Count(content, ".worktrace/") != 1 {
		t.Fatalf("default entries must appear exactly once: %q", content)
	}
	for i := 0; i < writers; i++ {
		entry := fmt.Sprintf("extra-%02d.log", i)
		if strings.Count(content, entry) != 1 {
			t.Fatalf("entry %s lost or duplicated: %q", entry, content)
		}
	}
	if !strings.Contains(content, "# exclude patterns") {
		t.Fatalf("existing comments must be preserved: %q", content)
	}
	if _, err := os.Stat(excludePath + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("lock file must be released after writes, stat err=%v", err)
	}
	if gitignoreAfter := readTestFile(t, filepath.Join(repo, ".gitignore")); gitignoreAfter != gitignoreBefore {
		t.Fatalf("tracked .gitignore changed:\nbefore: %q\nafter: %q", gitignoreBefore, gitignoreAfter)
	}
	if status := runGit(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("repository must stay clean, got %q", status)
	}

	// Calling again with the same entries is a no-op (idempotent).
	if err := agentcli.EnsureLocalInfoExclude(ctx, repo, "extra-00.log"); err != nil {
		t.Fatalf("idempotent EnsureLocalInfoExclude: %v", err)
	}
	if again := readTestFile(t, excludePath); again != content {
		t.Fatalf("idempotent call changed info/exclude:\nbefore: %q\nafter: %q", content, again)
	}

	// Invalid entries must be rejected before any write.
	for _, bad := range []string{"bad\nentry", "#comment", "   ", "bad\x00entry"} {
		if err := agentcli.EnsureLocalInfoExclude(ctx, repo, bad); !errors.Is(err, agentcli.ErrInvalidExcludeEntry) {
			t.Fatalf("entry %q = %v, want ErrInvalidExcludeEntry", bad, err)
		}
	}
	if afterBad := readTestFile(t, excludePath); afterBad != content {
		t.Fatal("rejected entry must not modify info/exclude")
	}

	// A non-repository folder cannot resolve an exclude path.
	if _, err := agentcli.ResolveInfoExcludePath(ctx, t.TempDir()); !errors.Is(err, agentcli.ErrNotGitRepository) {
		t.Fatalf("non-repo ResolveInfoExcludePath = %v, want ErrNotGitRepository", err)
	}
}

func TestEnsureLocalInfoExcludeLinkedWorktreeAndSubmodule(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, _ := setupWorkspaceRepo(t, "exclude-linked")

	linkedDir := filepath.Join(t.TempDir(), "linked")
	runGit(t, repo, "worktree", "add", "--detach", linkedDir)
	linkedExclude, err := agentcli.ResolveInfoExcludePath(ctx, linkedDir)
	if err != nil {
		t.Fatalf("ResolveInfoExcludePath(linked): %v", err)
	}
	rootExclude, err := agentcli.ResolveInfoExcludePath(ctx, repo)
	if err != nil {
		t.Fatalf("ResolveInfoExcludePath(root): %v", err)
	}
	if linkedExclude != rootExclude {
		t.Fatalf("linked worktree exclude = %q, want shared %q", linkedExclude, rootExclude)
	}
	if err := agentcli.EnsureLocalInfoExclude(ctx, linkedDir); err != nil {
		t.Fatalf("EnsureLocalInfoExclude(linked): %v", err)
	}
	content := readTestFile(t, rootExclude)
	if !strings.Contains(content, ".worktrees/") || !strings.Contains(content, ".worktrace/") {
		t.Fatalf("linked worktree must write shared info/exclude: %q", content)
	}
	if status := runGit(t, linkedDir, "status", "--porcelain"); status != "" {
		t.Fatalf("linked worktree must stay clean, got %q", status)
	}

	// Submodule: git rev-parse resolves its own git dir; it must also receive
	// the defaults and stay clean.
	subRemote, subBase := setupWorkspaceRepo(t, "exclude-submodule-source")
	runGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subRemote, "sub")
	runGit(t, repo, "commit", "-m", "add submodule")
	subDir := filepath.Join(repo, "sub")
	subExclude, err := agentcli.ResolveInfoExcludePath(ctx, subDir)
	if err != nil {
		t.Fatalf("ResolveInfoExcludePath(submodule): %v", err)
	}
	if !filepath.IsAbs(subExclude) || !strings.HasSuffix(subExclude, filepath.Join("info", "exclude")) {
		t.Fatalf("unexpected submodule exclude path %q", subExclude)
	}
	if err := agentcli.EnsureLocalInfoExclude(ctx, subDir); err != nil {
		t.Fatalf("EnsureLocalInfoExclude(submodule): %v", err)
	}
	subContent := readTestFile(t, subExclude)
	if !strings.Contains(subContent, ".worktrees/") || !strings.Contains(subContent, ".worktrace/") {
		t.Fatalf("submodule exclude missing defaults: %q", subContent)
	}
	if status := runGit(t, subDir, "status", "--porcelain"); status != "" {
		t.Fatalf("submodule must stay clean, got %q", status)
	}
	_ = subBase
}

func TestEnsureLocalInfoExcludeLockHandling(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, _ := setupWorkspaceRepo(t, "exclude-lock")
	excludePath, err := agentcli.ResolveInfoExcludePath(ctx, repo)
	if err != nil {
		t.Fatalf("ResolveInfoExcludePath: %v", err)
	}
	lockPath := excludePath + ".lock"
	original := readTestFile(t, excludePath)

	// A fresh lock held by another writer must make a short-deadline call fail
	// without touching info/exclude or stealing the lock.
	if err := os.WriteFile(lockPath, []byte("other-writer"), 0o600); err != nil {
		t.Fatalf("create lock: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	err = agentcli.EnsureLocalInfoExclude(shortCtx, repo)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("locked EnsureLocalInfoExclude = %v, want context deadline", err)
	}
	if got := readTestFile(t, excludePath); got != original {
		t.Fatalf("info/exclude changed while lock held:\nbefore: %q\nafter: %q", original, got)
	}
	if data, readErr := os.ReadFile(lockPath); readErr != nil || string(data) != "other-writer" {
		t.Fatalf("foreign lock must not be removed, err=%v data=%q", readErr, string(data))
	}

	// A stale lock (untouched for over a minute) is broken and the write works.
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatalf("age lock: %v", err)
	}
	if err := agentcli.EnsureLocalInfoExclude(ctx, repo); err != nil {
		t.Fatalf("stale-lock EnsureLocalInfoExclude: %v", err)
	}
	if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
		t.Fatalf("stale lock must be removed after successful write, stat err=%v", statErr)
	}
	if content := readTestFile(t, excludePath); !strings.Contains(content, ".worktrees/") || !strings.Contains(content, ".worktrace/") {
		t.Fatalf("defaults missing after stale-lock recovery: %q", content)
	}
}

func TestGroupWorktreePathFunctions(t *testing.T) {
	repoAbs, err := filepath.Abs(setupTempRepoDir(t))
	if err != nil {
		t.Fatalf("abs repo: %v", err)
	}
	root, err := agentcli.GroupWorktreeRoot(repoAbs, "G1")
	if err != nil {
		t.Fatalf("GroupWorktreeRoot: %v", err)
	}
	if root != filepath.Join(repoAbs, ".worktrees", "G1") {
		t.Fatalf("root = %q", root)
	}
	task, err := agentcli.GroupTaskWorktreePath(repoAbs, "G1", "T1")
	if err != nil || task != filepath.Join(repoAbs, ".worktrees", "G1", "T1") {
		t.Fatalf("task path = %q, %v", task, err)
	}
	wave, err := agentcli.GroupWaveConflictWorktreePath(repoAbs, "G1", "S1", 2)
	if err != nil || wave != filepath.Join(repoAbs, ".worktrees", "G1", "wave-S1-2") {
		t.Fatalf("wave path = %q, %v", wave, err)
	}
	verify, err := agentcli.GroupVerifyWorktreePath(repoAbs, "G1", "S1")
	if err != nil || verify != filepath.Join(repoAbs, ".worktrees", "G1", "verify-S1") {
		t.Fatalf("verify path = %q, %v", verify, err)
	}
	fix, err := agentcli.GroupFixWorktreePath(repoAbs, "G1", "S1", 3)
	if err != nil || fix != filepath.Join(repoAbs, ".worktrees", "G1", "fix-S1-3") {
		t.Fatalf("fix path = %q, %v", fix, err)
	}

	for _, check := range []struct {
		name string
		run  func() (string, error)
	}{
		{"traversal gid", func() (string, error) { return agentcli.GroupTaskWorktreePath(repoAbs, "../evil", "T1") }},
		{"slash gid", func() (string, error) { return agentcli.GroupTaskWorktreePath(repoAbs, "G1/x", "T1") }},
		{"empty gid", func() (string, error) { return agentcli.GroupWorktreeRoot(repoAbs, " ") }},
		{"slash tid", func() (string, error) { return agentcli.GroupTaskWorktreePath(repoAbs, "G1", "../T1") }},
		{"empty sid", func() (string, error) { return agentcli.GroupVerifyWorktreePath(repoAbs, "G1", "") }},
		{"wave zero", func() (string, error) { return agentcli.GroupWaveConflictWorktreePath(repoAbs, "G1", "S1", 0) }},
		{"attempt negative", func() (string, error) { return agentcli.GroupFixWorktreePath(repoAbs, "G1", "S1", -1) }},
	} {
		if _, err := check.run(); !errors.Is(err, agentcli.ErrInvalidWorktree) {
			t.Fatalf("%s = %v, want ErrInvalidWorktree", check.name, err)
		}
	}
	if _, err := agentcli.GroupWorktreeRoot(filepath.Join(repoAbs, "missing"), "G1"); !errors.Is(err, agentcli.ErrWorkspaceNotFound) {
		t.Fatalf("missing repo = %v, want ErrWorkspaceNotFound", err)
	}
}

// setupTempRepoDir returns an existing empty directory used only for pure path
// computations.
func setupTempRepoDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	return dir
}

func TestCreateGroupWorktreeAndResetVerifyWorktree(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, baseCommit := setupWorkspaceRepo(t, "group-worktrees")
	repoAbs, err := filepath.Abs(repo)
	if err != nil {
		t.Fatalf("abs repo: %v", err)
	}

	taskPath, err := agentcli.GroupTaskWorktreePath(repoAbs, "G1", "T1")
	if err != nil {
		t.Fatalf("GroupTaskWorktreePath: %v", err)
	}
	branch := "maesgate/G1/task/T1"
	if err := agentcli.CreateGroupWorktree(ctx, repoAbs, branch, taskPath, baseCommit); err != nil {
		t.Fatalf("CreateGroupWorktree: %v", err)
	}
	if head := runGit(t, taskPath, "rev-parse", "HEAD"); head != baseCommit {
		t.Fatalf("task worktree HEAD = %q, want %q", head, baseCommit)
	}
	if current := runGit(t, taskPath, "rev-parse", "--abbrev-ref", "HEAD"); current != branch {
		t.Fatalf("task worktree branch = %q, want %q", current, branch)
	}
	exclude := readTestFile(t, filepath.Join(repoAbs, ".git", "info", "exclude"))
	if !strings.Contains(exclude, ".worktrees/") || !strings.Contains(exclude, ".worktrace/") {
		t.Fatalf("CreateGroupWorktree must write info/exclude first: %q", exclude)
	}
	if status := runGit(t, repoAbs, "status", "--porcelain"); status != "" {
		t.Fatalf("main repository must stay clean, got %q", status)
	}

	// Negative samples: duplicate path, outside .worktrees/, invalid branch and
	// unknown base commit.
	if err := agentcli.CreateGroupWorktree(ctx, repoAbs, "maesgate/G1/task/T1b", taskPath, baseCommit); !errors.Is(err, agentcli.ErrWorktreeExists) {
		t.Fatalf("duplicate CreateGroupWorktree = %v, want ErrWorktreeExists", err)
	}
	outside := filepath.Join(repoAbs, "escaped")
	if err := agentcli.CreateGroupWorktree(ctx, repoAbs, "maesgate/G1/task/T2", outside, baseCommit); !errors.Is(err, agentcli.ErrInvalidWorktree) {
		t.Fatalf("outside CreateGroupWorktree = %v, want ErrInvalidWorktree", err)
	}
	if err := agentcli.CreateGroupWorktree(ctx, repoAbs, "-evil", taskPath, baseCommit); !errors.Is(err, agentcli.ErrInvalidRef) {
		t.Fatalf("flag-like branch = %v, want ErrInvalidRef", err)
	}
	if err := agentcli.CreateGroupWorktree(ctx, repoAbs, "maesgate/G1/task/T3", filepath.Join(repoAbs, ".worktrees", "G1", "T3"), "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"); !errors.Is(err, agentcli.ErrBaseCommitNotFound) {
		t.Fatalf("unknown base commit = %v, want ErrBaseCommitNotFound", err)
	}

	// Verify worktree: created on demand, detached at base.
	if err := agentcli.ResetCleanVerifyWorktree(ctx, repoAbs, "G1", "S1", baseCommit[:12]); err != nil {
		t.Fatalf("ResetCleanVerifyWorktree create: %v", err)
	}
	verifyPath, err := agentcli.GroupVerifyWorktreePath(repoAbs, "G1", "S1")
	if err != nil {
		t.Fatalf("GroupVerifyWorktreePath: %v", err)
	}
	if head := runGit(t, verifyPath, "rev-parse", "HEAD"); head != baseCommit {
		t.Fatalf("verify HEAD = %q, want %q", head, baseCommit)
	}
	if status := runGit(t, verifyPath, "status", "--porcelain"); status != "" {
		t.Fatalf("verify worktree must be clean, got %q", status)
	}

	// Dirty tracked file, untracked file, ignored *.log file and an advanced
	// HEAD must all be reset/removed back to the target commit.
	writeTestFile(t, filepath.Join(verifyPath, "README.md"), "tampered\n", 0o644)
	writeTestFile(t, filepath.Join(verifyPath, "untracked.txt"), "junk\n", 0o644)
	writeTestFile(t, filepath.Join(verifyPath, "ignored.log"), "log\n", 0o644)
	runGit(t, verifyPath, "add", "-A")
	runGit(t, verifyPath, "commit", "-m", "advance verify head")
	if head := runGit(t, verifyPath, "rev-parse", "HEAD"); head == baseCommit {
		t.Fatal("verify worktree HEAD should have advanced before reset")
	}
	if err := agentcli.ResetCleanVerifyWorktree(ctx, repoAbs, "G1", "S1", baseCommit); err != nil {
		t.Fatalf("ResetCleanVerifyWorktree reset: %v", err)
	}
	if head := runGit(t, verifyPath, "rev-parse", "HEAD"); head != baseCommit {
		t.Fatalf("verify HEAD after reset = %q, want %q", head, baseCommit)
	}
	if status := runGit(t, verifyPath, "status", "--porcelain"); status != "" {
		t.Fatalf("verify worktree dirty after reset: %q", status)
	}
	if got := readTestFile(t, filepath.Join(verifyPath, "README.md")); got != "# demo\n" {
		t.Fatalf("tracked file not restored: %q", got)
	}
	for _, gone := range []string{"untracked.txt", "ignored.log"} {
		if _, statErr := os.Stat(filepath.Join(verifyPath, gone)); !os.IsNotExist(statErr) {
			t.Fatalf("%s must be removed by clean -fdx, stat err=%v", gone, statErr)
		}
	}

	// Wrong target SHA must fail without moving the verify worktree.
	badSHA := strings.Repeat("a", 40)
	if err := agentcli.ResetCleanVerifyWorktree(ctx, repoAbs, "G1", "S1", badSHA); !errors.Is(err, agentcli.ErrBaseCommitNotFound) {
		t.Fatalf("unknown target SHA = %v, want ErrBaseCommitNotFound", err)
	}
	if head := runGit(t, verifyPath, "rev-parse", "HEAD"); head != baseCommit {
		t.Fatalf("verify HEAD moved after failed reset: %q", head)
	}
}

func TestCleanupGroupWorktreesSignatureAndRemoval(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, baseCommit := setupWorkspaceRepo(t, "cleanup-group")
	repoAbs, err := filepath.Abs(repo)
	if err != nil {
		t.Fatalf("abs repo: %v", err)
	}

	taskPath, err := agentcli.GroupTaskWorktreePath(repoAbs, "G1", "T1")
	if err != nil {
		t.Fatalf("GroupTaskWorktreePath: %v", err)
	}
	if err := agentcli.CreateGroupWorktree(ctx, repoAbs, "maesgate/G1/task/T1", taskPath, baseCommit); err != nil {
		t.Fatalf("CreateGroupWorktree: %v", err)
	}
	if err := agentcli.ResetCleanVerifyWorktree(ctx, repoAbs, "G1", "S1", baseCommit); err != nil {
		t.Fatalf("ResetCleanVerifyWorktree: %v", err)
	}
	verifyPath, err := agentcli.GroupVerifyWorktreePath(repoAbs, "G1", "S1")
	if err != nil {
		t.Fatalf("GroupVerifyWorktreePath: %v", err)
	}
	leftover := filepath.Join(repoAbs, ".worktrees", "G1", "leftover")
	writeTestFile(t, filepath.Join(leftover, "stale.txt"), "stale\n", 0o644)

	verified := false
	reject := func(groupID, signature string) bool { return false }
	accept := func(groupID, signature string) bool {
		verified = groupID == "G1" && signature == "sig-g1"
		return verified
	}

	// Empty signature, missing verifier and rejected signature must all refuse
	// before deleting anything.
	if _, err := agentcli.CleanupGroupWorktrees(ctx, repoAbs, "G1", "", agentcli.CleanupGroupOptions{VerifySignature: accept}); !errors.Is(err, agentcli.ErrCleanupSignatureInvalid) {
		t.Fatalf("empty signature = %v, want ErrCleanupSignatureInvalid", err)
	}
	if _, err := agentcli.CleanupGroupWorktrees(ctx, repoAbs, "G1", "sig-g1", agentcli.CleanupGroupOptions{}); !errors.Is(err, agentcli.ErrCleanupSignatureInvalid) {
		t.Fatalf("nil verifier = %v, want ErrCleanupSignatureInvalid", err)
	}
	if _, err := agentcli.CleanupGroupWorktrees(ctx, repoAbs, "G1", "sig-g1", agentcli.CleanupGroupOptions{VerifySignature: reject}); !errors.Is(err, agentcli.ErrCleanupSignatureInvalid) {
		t.Fatalf("rejected signature = %v, want ErrCleanupSignatureInvalid", err)
	}
	processErr := errors.New("old process still active")
	if _, err := agentcli.CleanupGroupWorktrees(ctx, repoAbs, "G1", "sig-g1", agentcli.CleanupGroupOptions{
		VerifySignature:        accept,
		ConfirmProcessesExited: func(groupID string) error { return processErr },
	}); !errors.Is(err, processErr) {
		t.Fatalf("process guard = %v, want %v", err, processErr)
	}
	for _, still := range []string{taskPath, verifyPath, leftover} {
		if _, statErr := os.Stat(still); statErr != nil {
			t.Fatalf("%s must remain when cleanup is refused, stat err=%v", still, statErr)
		}
	}

	// Verified cleanup removes registered worktrees and leftover content, then
	// reports CanACK.
	result, err := agentcli.CleanupGroupWorktrees(ctx, repoAbs, "G1", "sig-g1", agentcli.CleanupGroupOptions{
		VerifySignature: accept,
		ConfirmProcessesExited: func(groupID string) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("CleanupGroupWorktrees: %v", err)
	}
	if !verified {
		t.Fatal("signature verifier was not consulted with group/signature")
	}
	if !result.CanACK || result.GroupID != "G1" {
		t.Fatalf("unexpected cleanup result: %+v", result)
	}
	for _, gone := range []string{taskPath, verifyPath, leftover} {
		if _, statErr := os.Stat(gone); !os.IsNotExist(statErr) {
			t.Fatalf("%s must be removed, stat err=%v", gone, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(repoAbs, ".worktrees", "G1")); !os.IsNotExist(statErr) {
		t.Fatalf("empty group root must be removed, stat err=%v", statErr)
	}
	if list := runGit(t, repoAbs, "worktree", "list", "--porcelain"); strings.Contains(list, taskPath) || strings.Contains(list, verifyPath) {
		t.Fatalf("worktree metadata not pruned: %q", list)
	}
	if ref := runGitAllowFail(t, repoAbs, "rev-parse", "--verify", "--quiet", "refs/heads/maesgate/G1/task/T1"); ref == "" {
		t.Fatal("task branch ref must be kept as archive after cleanup")
	}
	if status := runGit(t, repoAbs, "status", "--porcelain"); status != "" {
		t.Fatalf("main repository must stay clean after cleanup, got %q", status)
	}

	// Re-running on an already-clean root is idempotent and still ACKable.
	again, err := agentcli.CleanupGroupWorktrees(ctx, repoAbs, "G1", "sig-g1", agentcli.CleanupGroupOptions{VerifySignature: accept})
	if err != nil {
		t.Fatalf("idempotent CleanupGroupWorktrees: %v", err)
	}
	if !again.CanACK || len(again.CleanedPaths) != 0 {
		t.Fatalf("unexpected idempotent result: %+v", again)
	}
	if _, err := agentcli.CleanupGroupWorktrees(ctx, repoAbs, "../evil", "sig-g1", agentcli.CleanupGroupOptions{VerifySignature: accept}); !errors.Is(err, agentcli.ErrInvalidWorktree) {
		t.Fatalf("traversal gid cleanup = %v, want ErrInvalidWorktree", err)
	}
}
