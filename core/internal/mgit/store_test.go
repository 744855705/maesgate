package mgit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureRepoIdempotentAndPathTraversal(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	store := newTestStore(t)
	ctx := context.Background()

	for _, bad := range []string{"", ".", "..", "../evil", "a/b", `a\b`, "repo..x", ".hidden", "-leading", "a\x00b"} {
		if _, err := store.EnsureRepo(ctx, bad); !errors.Is(err, ErrInvalidRepoID) {
			t.Errorf("EnsureRepo(%q) error = %v, want ErrInvalidRepoID", bad, err)
		}
		if _, err := store.RepoDir(bad); !errors.Is(err, ErrInvalidRepoID) {
			t.Errorf("RepoDir(%q) error = %v, want ErrInvalidRepoID", bad, err)
		}
	}

	dir1, err := store.EnsureRepo(ctx, "proj_1")
	if err != nil {
		t.Fatalf("EnsureRepo(proj_1): %v", err)
	}
	if !strings.HasPrefix(dir1, store.Root()+string(filepath.Separator)) || !strings.HasSuffix(dir1, "proj_1.git") {
		t.Fatalf("unexpected repo dir %q under %q", dir1, store.Root())
	}
	dir2, err := store.EnsureRepo(ctx, "proj_1")
	if err != nil {
		t.Fatalf("second EnsureRepo(proj_1): %v", err)
	}
	if dir1 != dir2 {
		t.Fatalf("EnsureRepo is not deterministic: %q vs %q", dir1, dir2)
	}

	// Smart HTTP receive-pack must be enabled and the Go pre-receive hook
	// installed as an executable shim.
	if got := gitOK(t, dir1, "config", "--get", "http.receivepack"); got != "true" {
		t.Fatalf("http.receivepack = %q, want true", got)
	}
	hookPath := filepath.Join(dir1, "hooks", "pre-receive")
	info, err := os.Stat(hookPath)
	if err != nil {
		t.Fatalf("pre-receive hook missing: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("pre-receive hook is not executable: mode %v", info.Mode())
	}
	content, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("read pre-receive hook: %v", err)
	}
	if !strings.Contains(string(content), "pre-receive") || !strings.Contains(string(content), "TestPreReceiveHelper") {
		t.Fatalf("pre-receive hook does not delegate to the configured command:\n%s", content)
	}
}

func TestStoreQueriesWithRealGit(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	store := newTestStore(t)
	ctx := context.Background()

	repoDir, err := store.EnsureRepo(ctx, "proj")
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	work := t.TempDir()
	initWorkRepo(t, work)
	c1 := strings.TrimSpace(gitOK(t, work, "rev-parse", "HEAD"))
	gitOK(t, work, "push", repoDir, "refs/heads/main:refs/heads/maesgate/G1/task/T1")

	gitOK(t, work, "checkout", "-b", "feature")
	c2 := commitFile(t, work, "feature.txt", "feature\n", "feature commit")
	gitOK(t, work, "push", repoDir, "refs/heads/feature:refs/heads/maesgate/G1/task/T2")

	// EnsureRepo remains idempotent on a repository that already has objects.
	if _, err := store.EnsureRepo(ctx, "proj"); err != nil {
		t.Fatalf("EnsureRepo on populated repo: %v", err)
	}
	if tip := storeBranchTip(t, store, "proj", "refs/heads/maesgate/G1/task/T1"); tip != c1 {
		t.Fatalf("tip after re-EnsureRepo = %q, want %q", tip, c1)
	}

	ancestor, err := store.IsAncestor(ctx, "proj", c1, c2)
	if err != nil || !ancestor {
		t.Fatalf("IsAncestor(c1, c2) = %v, %v; want true, nil", ancestor, err)
	}
	ancestor, err = store.IsAncestor(ctx, "proj", c2, c1)
	if err != nil || ancestor {
		t.Fatalf("IsAncestor(c2, c1) = %v, %v; want false, nil", ancestor, err)
	}
	if _, err := store.IsAncestor(ctx, "proj", "not-a-sha", c2); !errors.Is(err, ErrInvalidSHA) {
		t.Fatalf("IsAncestor with bad sha error = %v, want ErrInvalidSHA", err)
	}

	stat, err := store.DiffStat(ctx, "proj", "refs/heads/maesgate/G1/task/T1", "refs/heads/maesgate/G1/task/T2")
	if err != nil {
		t.Fatalf("DiffStat: %v", err)
	}
	if !strings.Contains(stat, "feature.txt") {
		t.Fatalf("DiffStat output missing changed file:\n%s", stat)
	}
	if _, err := store.DiffStat(ctx, "proj", "--stat", "refs/heads/maesgate/G1/task/T2"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("DiffStat with option-like ref error = %v, want ErrInvalidRef", err)
	}

	if tip, err := store.ResolveRef(ctx, "proj", "refs/heads/maesgate/G1/task/T2"); err != nil || tip != c2 {
		t.Fatalf("ResolveRef(T2) = %q, %v; want %q", tip, err, c2)
	}
	if tip, err := store.BranchTip(ctx, "proj", "refs/heads/maesgate/G1/task/T1"); err != nil || tip != c1 {
		t.Fatalf("BranchTip(T1) = %q, %v; want %q", tip, err, c1)
	}
	if _, err := store.ResolveRef(ctx, "proj", "refs/heads/does-not-exist"); !errors.Is(err, ErrRefNotFound) {
		t.Fatalf("ResolveRef missing ref error = %v, want ErrRefNotFound", err)
	}
	if exists, err := store.CommitExists(ctx, "proj", c1); err != nil || !exists {
		t.Fatalf("CommitExists(c1) = %v, %v; want true", exists, err)
	}
	if exists, err := store.CommitExists(ctx, "proj", strings.Repeat("ab", 20)); err != nil || exists {
		t.Fatalf("CommitExists(missing) = %v, %v; want false", exists, err)
	}

	branches, err := store.ListBranches(ctx, "proj")
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	found := map[string]string{}
	for _, branch := range branches {
		found[branch.Ref] = branch.Commit
	}
	if found["refs/heads/maesgate/G1/task/T1"] != c1 || found["refs/heads/maesgate/G1/task/T2"] != c2 {
		t.Fatalf("ListBranches = %+v", branches)
	}

	if base, err := store.MergeBase(ctx, "proj", "refs/heads/maesgate/G1/task/T1", "refs/heads/maesgate/G1/task/T2"); err != nil || base != c1 {
		t.Fatalf("MergeBase(T1, T2) = %q, %v; want %q", base, err, c1)
	}
	if root, err := store.RootCommit(ctx, "proj", "refs/heads/maesgate/G1/task/T2"); err != nil || root != c1 {
		t.Fatalf("RootCommit(T2) = %q, %v; want %q", root, err, c1)
	}

	// Deleting an archived task branch works; protected refs are refused.
	if err := store.DeleteBranchRef(ctx, "proj", "refs/heads/maesgate/G1/task/T2"); err != nil {
		t.Fatalf("DeleteBranchRef(task/T2): %v", err)
	}
	if _, err := store.ResolveRef(ctx, "proj", "refs/heads/maesgate/G1/task/T2"); !errors.Is(err, ErrRefNotFound) {
		t.Fatalf("T2 still resolves after delete: %v", err)
	}
	for _, ref := range []string{
		"refs/heads/maesgate/G1/base",
		"refs/heads/main",
		"refs/tags/v1",
		"refs/heads/maesgate/G1/task/",
	} {
		if err := store.DeleteBranchRef(ctx, "proj", ref); !errors.Is(err, ErrRefNotAllowed) {
			t.Errorf("DeleteBranchRef(%q) error = %v, want ErrRefNotAllowed", ref, err)
		}
	}
	if err := store.DeleteBranchRef(ctx, "missing", "refs/heads/maesgate/G1/task/T1"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("DeleteBranchRef on missing repo error = %v, want ErrRepoNotFound", err)
	}
}

func TestEvaluateRefUpdateComputesBaseAncestry(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	store := newTestStore(t)
	ctx := context.Background()

	repoDir, err := store.EnsureRepo(ctx, "proj")
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	work := t.TempDir()
	initWorkRepo(t, work)
	c1 := strings.TrimSpace(gitOK(t, work, "rev-parse", "HEAD"))
	c2 := commitFile(t, work, "two.txt", "two\n", "second commit")
	gitOK(t, work, "push", repoDir,
		"refs/heads/main:refs/heads/maesgate/G1/base",
		"refs/heads/main:refs/heads/maesgate/G1/task/T1")

	baseRef := GroupBaseRef("G1")
	if err := store.EvaluateRefUpdate(ctx, "proj", RefUpdateInput{
		Ref: baseRef, OldSHA: c1, NewSHA: c2, MergeGrantValid: true,
	}); err != nil {
		t.Fatalf("fast-forward base update rejected: %v", err)
	}
	if err := store.EvaluateRefUpdate(ctx, "proj", RefUpdateInput{
		Ref: baseRef, OldSHA: c2, NewSHA: c1, MergeGrantValid: true,
	}); !errors.Is(err, ErrForcePushRejected) {
		t.Fatalf("non-fast-forward base update error = %v, want ErrForcePushRejected", err)
	}
	if err := store.EvaluateRefUpdate(ctx, "proj", RefUpdateInput{
		Ref: baseRef, OldSHA: c1, NewSHA: c2, MergeGrantValid: false,
	}); !errors.Is(err, ErrBaseRefProtected) {
		t.Fatalf("base update without grant error = %v, want ErrBaseRefProtected", err)
	}
	if err := store.EvaluateRefUpdate(ctx, "missing", RefUpdateInput{
		Ref: baseRef, OldSHA: c1, NewSHA: c2, MergeGrantValid: true,
	}); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("base update on missing repo error = %v, want ErrRepoNotFound", err)
	}
}

func TestIntegrateTaskIntoGroupBaseLinearParallelAndConflict(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.SetHookCommand("true"); err != nil {
		t.Fatalf("SetHookCommand: %v", err)
	}
	repoDir, err := store.EnsureRepo(ctx, "GINT")
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}

	work := t.TempDir()
	initWorkRepo(t, work)
	base := strings.TrimSpace(gitOK(t, work, "rev-parse", "HEAD"))

	// T1: first task initializes maesgate/GINT/base via fast-forward.
	gitOK(t, work, "checkout", "-b", "t1", base)
	t1Commit := commitFile(t, work, "a.txt", "from t1\n", "t1 commit")
	gitOK(t, work, "push", repoDir, t1Commit+":"+TaskBranchRef("GINT", "GINT-T01"))

	res1, err := store.IntegrateTaskIntoGroupBase(ctx, "GINT", "GINT", "GINT-T01", TaskBranchRef("GINT", "GINT-T01"))
	if err != nil || !res1.FastForward || res1.Commit != t1Commit {
		t.Fatalf("T1 integrate = %+v err=%v, want ff %s", res1, err, t1Commit)
	}

	// T2: parallel task touching different file merges cleanly in bare repo without worktree.
	gitOK(t, work, "checkout", "-b", "t2", base)
	t2Commit := commitFile(t, work, "b.txt", "from t2\n", "t2 commit")
	gitOK(t, work, "push", repoDir, t2Commit+":"+TaskBranchRef("GINT", "GINT-T02"))

	res2, err := store.IntegrateTaskIntoGroupBase(ctx, "GINT", "GINT", "GINT-T02", TaskBranchRef("GINT", "GINT-T02"))
	if err != nil || res2.FastForward || res2.Commit == "" {
		t.Fatalf("T2 parallel integrate = %+v err=%v, want bare-repo merge commit", res2, err)
	}
	for _, anc := range []string{t1Commit, t2Commit} {
		ok, aErr := store.IsAncestor(ctx, "GINT", anc, res2.Commit)
		if aErr != nil || !ok {
			t.Fatalf("commit %s must be ancestor of %s: ok=%v err=%v", anc, res2.Commit, ok, aErr)
		}
	}

	// T3: linear task built on top of group base fast-forwards cleanly.
	gitOK(t, work, "fetch", repoDir, GroupBaseRef("GINT")+":refs/heads/gint-base")
	gitOK(t, work, "checkout", "-b", "t3", "gint-base")
	t3Commit := commitFile(t, work, "c.txt", "from t3\n", "t3 commit")
	gitOK(t, work, "push", repoDir, t3Commit+":"+TaskBranchRef("GINT", "GINT-T03"))

	res3, err := store.IntegrateTaskIntoGroupBase(ctx, "GINT", "GINT", "GINT-T03", TaskBranchRef("GINT", "GINT-T03"))
	if err != nil || !res3.FastForward || res3.Commit != t3Commit {
		t.Fatalf("T3 linear integrate = %+v err=%v, want ff %s", res3, err, t3Commit)
	}

	// T4: conflicting task against base must fail with ErrMergeConflict and leave group base untouched.
	gitOK(t, work, "checkout", "-b", "t4", base)
	t4Commit := commitFile(t, work, "a.txt", "conflicting t4\n", "t4 conflict commit")
	gitOK(t, work, "push", repoDir, t4Commit+":"+TaskBranchRef("GINT", "GINT-T04"))

	res4, err := store.IntegrateTaskIntoGroupBase(ctx, "GINT", "GINT", "GINT-T04", TaskBranchRef("GINT", "GINT-T04"))
	if !errors.Is(err, ErrMergeConflict) || !res4.Conflict || len(res4.ConflictFiles) != 1 || res4.ConflictFiles[0] != "a.txt" {
		t.Fatalf("T4 conflict integrate = %+v err=%v, want ErrMergeConflict on [a.txt]", res4, err)
	}
	tipAfterConflict, err := store.BranchTip(ctx, "GINT", GroupBaseRef("GINT"))
	if err != nil || tipAfterConflict != t3Commit {
		t.Fatalf("group base tip changed after conflict: got %q err=%v, want %q", tipAfterConflict, err, t3Commit)
	}
}
