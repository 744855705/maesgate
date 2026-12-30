package mgit

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestEvaluateRefUpdateChecksMergeLineageAnchors(t *testing.T) {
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
	c2 := commitFile(t, work, "lineage.txt", "lineage\n", "lineage commit")
	gitOK(t, work, "push", repoDir,
		"refs/heads/main:refs/heads/maesgate/G1/base",
		"refs/heads/main:refs/heads/maesgate/G1/task/T1")

	// 另一个不包含在 c2 历史里的分支提交，用于构造非祖先血缘锚点。
	gitOK(t, work, "checkout", "-b", "side", c1)
	side := commitFile(t, work, "side.txt", "side\n", "side commit")
	gitOK(t, work, "push", repoDir, "refs/heads/side:refs/heads/maesgate/G1/task/T2")

	baseRef := GroupBaseRef("G1")
	if err := store.EvaluateRefUpdate(ctx, "proj", RefUpdateInput{
		Ref:             baseRef,
		OldSHA:          c1,
		NewSHA:          c2,
		MergeGrantValid: true,
		ExpectedBaseTip: c1,
		HeadCommit:      c2,
	}); err != nil {
		t.Fatalf("valid lineage base update rejected: %v", err)
	}
	if err := store.EvaluateRefUpdate(ctx, "proj", RefUpdateInput{
		Ref:             baseRef,
		OldSHA:          c1,
		NewSHA:          c2,
		MergeGrantValid: true,
		ExpectedBaseTip: c1,
		HeadCommit:      side,
	}); !errors.Is(err, ErrMergeLineageInvalid) {
		t.Fatalf("non-descendant head error = %v, want ErrMergeLineageInvalid", err)
	}
	if err := store.EvaluateRefUpdate(ctx, "proj", RefUpdateInput{
		Ref:             baseRef,
		OldSHA:          c1,
		NewSHA:          c2,
		MergeGrantValid: true,
		ExpectedBaseTip: side,
		HeadCommit:      c2,
	}); !errors.Is(err, ErrMergeLineageInvalid) {
		t.Fatalf("non-descendant expected base error = %v, want ErrMergeLineageInvalid", err)
	}
}
