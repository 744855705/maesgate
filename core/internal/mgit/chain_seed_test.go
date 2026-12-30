package mgit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv(map[string]string{
		"GIT_AUTHOR_NAME":     "MaesGate Test",
		"GIT_AUTHOR_EMAIL":    "test@maesgate.local",
		"GIT_COMMITTER_NAME":  "MaesGate Test",
		"GIT_COMMITTER_EMAIL": "test@maesgate.local",
	})
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestSeedBranchFromRepoCopiesHistoryAndTip(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(filepath.Join(t.TempDir(), "repos"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	srcDir, err := store.EnsureRepo(ctx, "G1")
	if err != nil {
		t.Fatalf("EnsureRepo G1: %v", err)
	}

	// Build a local working repo with 2 commits and push directly into G1 bare repo (bypassing hook by removing it for test setup).
	workDir := t.TempDir()
	runTestGit(t, workDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, workDir, "add", "a.txt")
	runTestGit(t, workDir, "commit", "-m", "root commit")
	rootSHA := runTestGit(t, workDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(workDir, "g1.txt"), []byte("from G1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, workDir, "add", "g1.txt")
	runTestGit(t, workDir, "commit", "-m", "G1 feature")
	g1Tip := runTestGit(t, workDir, "rev-parse", "HEAD")

	// Seed G1 bare repo's GroupBaseRef directly via local fetch from workDir.
	runTestGit(t, srcDir, "fetch", "--no-tags", workDir, "+HEAD:"+GroupBaseRef("G1"))

	seededTip, err := store.SeedBranchFromRepo(ctx, "G1", GroupBaseRef("G1"), "G2", GroupBaseRef("G2"))
	if err != nil {
		t.Fatalf("SeedBranchFromRepo: %v", err)
	}
	if seededTip != g1Tip {
		t.Fatalf("seededTip=%s want %s", seededTip, g1Tip)
	}
	gotTip, err := store.BranchTip(ctx, "G2", GroupBaseRef("G2"))
	if err != nil || gotTip != g1Tip {
		t.Fatalf("BranchTip G2=%s err=%v want %s", gotTip, err, g1Tip)
	}
	ok, err := store.IsAncestor(ctx, "G2", rootSHA, g1Tip)
	if err != nil || !ok {
		t.Fatalf("expected root %s to be ancestor of %s in G2: ok=%v err=%v", rootSHA, g1Tip, ok, err)
	}

	if _, err := store.SeedBranchFromRepo(ctx, "MISSING", GroupBaseRef("MISSING"), "G3", GroupBaseRef("G3")); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("expected ErrRepoNotFound, got %v", err)
	}
	if _, err := store.SeedBranchFromRepo(ctx, "G1", "refs/heads/maesgate/G1/nope", "G3", GroupBaseRef("G3")); !errors.Is(err, ErrRefNotFound) {
		t.Fatalf("expected ErrRefNotFound, got %v", err)
	}
}
