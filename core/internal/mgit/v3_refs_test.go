package mgit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestV3ProjectRepoID(t *testing.T) {
	id1 := ProjectRepoID("agent-taskhub", "github.com/acme/agent-taskhub", "fp-1")
	id2 := ProjectRepoID("agent-taskhub", "github.com/acme/agent-taskhub", "fp-2")
	if err := ValidateRepoID(id1); err != nil {
		t.Fatalf("ProjectRepoID failed ValidateRepoID: %q -> %v", id1, err)
	}
	if id1 != id2 {
		t.Fatalf("same project remote produced different repo IDs: %q vs %q", id1, id2)
	}
	// Credentials in raw URL must not change project identity or leak into the ID.
	idCred := ProjectRepoID("agent-taskhub", "https://user:secret-token@github.com/acme/agent-taskhub", "fp-9")
	if strings.Contains(idCred, "secret-token") || idCred != ProjectRepoID("agent-taskhub", "https://github.com/acme/agent-taskhub", "") {
		t.Fatalf("credential stripping mismatch: %q", idCred)
	}
	if ProjectRepoID("agent-taskhub", "github.com/acme/other", "fp-1") == id1 {
		t.Fatalf("different remotes produced identical repo ID")
	}
	if ProjectRepoID("agent-taskhub", "", "fp-1") != ProjectRepoID("agent-taskhub", "", "fp-1") {
		t.Fatalf("fingerprint-based repo ID is not deterministic")
	}
	if ProjectRepoID("agent-taskhub", "", "fp-1") == ProjectRepoID("agent-taskhub", "", "fp-2") {
		t.Fatalf("different fingerprints without remote must not collide")
	}
	for _, f := range []string{"", "!!!", "中文目录名", strings.Repeat("a", 300), "../../evil"} {
		if id := ProjectRepoID(f, "", "fp"); ValidateRepoID(id) != nil {
			t.Fatalf("ProjectRepoID(%q) = %q failed ValidateRepoID", f, id)
		}
	}
}

func TestV3RefConstructorsParsersAndClassification(t *testing.T) {
	gid, sid := "G270101-002", "S1"
	cases := []struct {
		ref  string
		kind string
	}{
		{GroupBaseRef(gid), RefKindBase},
		{GroupMainRef(gid), RefKindGroup},
		{GroupMergedRef(gid), RefKindMerged},
		{TaskBranchRef(gid, "G270101-002-T01"), RefKindTask},
		{WaveBranchRef(gid, sid, 1), RefKindWave},
		{RepairBranchRef(gid, sid, 2), RefKindRepair},
		{"refs/heads/maesgate/" + gid + "/other", RefKindUnknown},
		{"refs/heads/main", RefKindUnknown},
		{"refs/tags/v1", RefKindUnknown},
		{"", RefKindUnknown},
	}
	for _, tc := range cases {
		if got := ClassifyManagedRef(tc.ref); got != tc.kind {
			t.Errorf("ClassifyManagedRef(%q) = %q, want %q", tc.ref, got, tc.kind)
		}
	}
	if r := GroupMainRef("G1"); r != "refs/heads/maesgate/G1/group" {
		t.Fatalf("GroupMainRef = %q", r)
	}
	if r := GroupMergedRef("G1"); r != "refs/heads/maesgate/G1/merged" {
		t.Fatalf("GroupMergedRef = %q", r)
	}
	if r := WaveBranchRef("G1", "S2", 3); r != "refs/heads/maesgate/G1/wave/S2/3" {
		t.Fatalf("WaveBranchRef = %q", r)
	}
	if r := RepairBranchRef("G1", "S2", 4); r != "refs/heads/maesgate/G1/repair/S2/4" {
		t.Fatalf("RepairBranchRef = %q", r)
	}

	if g, ok := ParseGroupMainRef(GroupMainRef("G1")); !ok || g != "G1" {
		t.Fatalf("ParseGroupMainRef round-trip failed: %q %v", g, ok)
	}
	if _, ok := ParseGroupMainRef(GroupBaseRef("G1")); ok {
		t.Fatalf("ParseGroupMainRef accepted base ref")
	}
	if g, ok := ParseMergedRef(GroupMergedRef("G1")); !ok || g != "G1" {
		t.Fatalf("ParseMergedRef round-trip failed: %q %v", g, ok)
	}
	if _, ok := ParseMergedRef(GroupMainRef("G1")); ok {
		t.Fatalf("ParseMergedRef accepted group ref")
	}
	if g, s, n, ok := ParseWaveRef(WaveBranchRef("G1", "S2", 3)); !ok || g != "G1" || s != "S2" || n != 3 {
		t.Fatalf("ParseWaveRef round-trip failed: %q %q %d %v", g, s, n, ok)
	}
	if g, s, n, ok := ParseRepairRef(RepairBranchRef("G1", "S2", 4)); !ok || g != "G1" || s != "S2" || n != 4 {
		t.Fatalf("ParseRepairRef round-trip failed: %q %q %d %v", g, s, n, ok)
	}
	for _, bad := range []string{
		MaesGateRefPrefix + "G1/wave/S2/01",
		MaesGateRefPrefix + "G1/wave/S2/-1",
		MaesGateRefPrefix + "G1/wave/S2/abc",
		MaesGateRefPrefix + "G1/wave/S2",
		MaesGateRefPrefix + "G1/wave/S2/1/extra",
		MaesGateRefPrefix + "../base/wave/S2/1",
	} {
		if _, _, _, ok := ParseWaveRef(bad); ok {
			t.Errorf("ParseWaveRef accepted malformed ref %q", bad)
		}
		if ClassifyManagedRef(bad) != RefKindUnknown {
			t.Errorf("ClassifyManagedRef(%q) should be unknown", bad)
		}
	}
	for _, bad := range []string{MaesGateRefPrefix + "G1/repair/S1/01", MaesGateRefPrefix + "G1/repair/S1/1/x", MaesGateRefPrefix + "G1/repair//1"} {
		if _, _, _, ok := ParseRepairRef(bad); ok {
			t.Errorf("ParseRepairRef accepted malformed ref %q", bad)
		}
	}
}

func TestV3ProjectBareRepoMultiGroupAndInitGroupRefs(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	ctx := context.Background()
	store := newTestStore(t)
	repoID := ProjectRepoID("agent-taskhub", "github.com/acme/agent-taskhub", "fp")
	if _, err := store.EnsureRepo(ctx, repoID); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	repoDir, err := store.RepoDir(repoID)
	if err != nil {
		t.Fatal(err)
	}
	baseA := v3Commit(t, ctx, store, repoID, "", map[string]string{"README.md": "base a\n"})
	baseB := v3Commit(t, ctx, store, repoID, baseA, map[string]string{"README.md": "base b\n"})

	if err := store.InitGroupRefs(ctx, repoID, "G1", baseA); err != nil {
		t.Fatalf("InitGroupRefs G1: %v", err)
	}
	if err := store.InitGroupRefs(ctx, repoID, "G2", baseA); err != nil {
		t.Fatalf("InitGroupRefs G2: %v", err)
	}
	if err := store.InitGroupRefs(ctx, repoID, "G2", baseB); !errors.Is(err, ErrBaseRefProtected) {
		t.Fatalf("InitGroupRefs overwrote base with different SHA, err = %v", err)
	}
	// Advance G1 group and verify idempotent InitGroupRefs does not regress group.
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", baseA, baseB); err != nil {
		t.Fatalf("AdvanceGroupRefCAS G1: %v", err)
	}
	if err := store.InitGroupRefs(ctx, repoID, "G1", baseA); err != nil {
		t.Fatalf("idempotent InitGroupRefs: %v", err)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupMainRef("G1")); tip != baseB {
		t.Fatalf("idempotent InitGroupRefs regressed group tip to %s", tip)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupBaseRef("G1")); tip != baseA {
		t.Fatalf("G1 base changed to %s", tip)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupMainRef("G2")); tip != baseA {
		t.Fatalf("G2 group affected by G1 advance: %s", tip)
	}

	// Concurrent racing InitGroupRefs with different base SHAs: at most one base wins.
	const racers = 8
	shas := make([]string, racers)
	for i := range shas {
		shas[i] = v3Commit(t, ctx, store, repoID, "", map[string]string{"race.txt": fmt.Sprint(i)})
	}
	if _, err := store.EnsureRepo(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errsCh := make([]error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errsCh[idx] = store.InitGroupRefs(ctx, repoID, "G_RACE", shas[idx])
		}(i)
	}
	wg.Wait()
	winners := 0
	for _, e := range errsCh {
		if e == nil {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent InitGroupRefs winners = %d, want 1 (errs=%v)", winners, errsCh)
	}
	finalBase, err := store.ResolveRef(ctx, repoID, GroupBaseRef("G_RACE"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range shas {
		if s == finalBase {
			found = true
		}
	}
	if !found {
		t.Fatalf("final base %s is none of candidate SHAs", finalBase)
	}
	_ = repoDir
}

func TestV3AdvanceGroupRefCAS(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	ctx := context.Background()
	store := newTestStore(t)
	repoID := "proj-cas"
	if _, err := store.EnsureRepo(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	c1 := v3Commit(t, ctx, store, repoID, "", map[string]string{"a.txt": "1"})
	c2 := v3Commit(t, ctx, store, repoID, c1, map[string]string{"a.txt": "2"})
	c3 := v3Commit(t, ctx, store, repoID, c2, map[string]string{"a.txt": "3"})
	sibling := v3Commit(t, ctx, store, repoID, c1, map[string]string{"b.txt": "x"})

	if err := store.InitGroupRefs(ctx, repoID, "G1", c1); err != nil {
		t.Fatal(err)
	}
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", c1, c2); err != nil {
		t.Fatalf("valid CAS advance failed: %v", err)
	}
	// c3 descends from c2, but expectedOldSHA c1 is stale -> CAS conflict.
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", c1, c3); !errors.Is(err, ErrCASConflict) {
		t.Fatalf("stale expectedOldSHA err = %v, want ErrCASConflict", err)
	}
	// newSHA sibling does not descend from current group tip c2 -> non-FF reject.
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", c2, sibling); err == nil {
		t.Fatalf("non-ancestor newSHA was accepted")
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupMainRef("G1")); tip != c2 {
		t.Fatalf("group ref moved after rejected advances: %s", tip)
	}

	// N-way concurrent CAS race off c3: exactly one child wins.
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", c2, c3); err != nil {
		t.Fatal(err)
	}
	const n = 12
	children := make([]string, n)
	for i := range children {
		children[i] = v3Commit(t, ctx, store, repoID, c3, map[string]string{"f.txt": fmt.Sprint(i)})
	}
	var wg sync.WaitGroup
	res := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res[idx] = store.AdvanceGroupRefCAS(ctx, repoID, "G1", c3, children[idx])
		}(i)
	}
	wg.Wait()
	okCount := 0
	for _, e := range res {
		if e == nil {
			okCount++
		} else if !errors.Is(e, ErrCASConflict) {
			t.Errorf("unexpected error kind from CAS race: %v", e)
		}
	}
	if okCount != 1 {
		t.Fatalf("CAS race successes = %d, want 1", okCount)
	}
	finalTip, _ := store.ResolveRef(ctx, repoID, GroupMainRef("G1"))
	winnerFound := false
	for i := 0; i < n; i++ {
		if res[i] == nil && children[i] == finalTip {
			winnerFound = true
		}
	}
	if !winnerFound {
		t.Fatalf("final tip %s does not match sole CAS winner", finalTip)
	}
}

func TestV3CreateMergedRefDeterministic(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	ctx := context.Background()
	store := newTestStore(t)
	repoID := "proj-merged"
	if _, err := store.EnsureRepo(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	base := v3Commit(t, ctx, store, repoID, "", map[string]string{"a.txt": "1"})
	work := v3Commit(t, ctx, store, repoID, base, map[string]string{"b.txt": "2"})
	if err := store.InitGroupRefs(ctx, repoID, "G1", base); err != nil {
		t.Fatal(err)
	}
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", base, work); err != nil {
		t.Fatal(err)
	}
	merged, err := store.CreateMergedRefDeterministic(ctx, repoID, "G1")
	if err != nil || merged != work {
		t.Fatalf("CreateMergedRefDeterministic = (%q, %v), want (%q, nil)", merged, err, work)
	}
	// Advance group further; second call must refuse to overwrite merged.
	work2 := v3Commit(t, ctx, store, repoID, work, map[string]string{"c.txt": "3"})
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", work, work2); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateMergedRefDeterministic(ctx, repoID, "G1"); !errors.Is(err, ErrMergedRefExists) {
		t.Fatalf("second CreateMergedRefDeterministic err = %v, want ErrMergedRefExists", err)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupMergedRef("G1")); tip != work {
		t.Fatalf("merged ref was overwritten to %s", tip)
	}

	// Non-descendant group ref must fail ancestry check.
	orphan := v3Commit(t, ctx, store, repoID, "", map[string]string{"other.txt": "x"})
	if err := store.InitGroupRefs(ctx, repoID, "G_BAD", base); err != nil {
		t.Fatal(err)
	}
	repoDir, _ := store.RepoDir(repoID)
	if _, stderr, err := runGitBare(ctx, repoDir, nil, nil, "update-ref", GroupMainRef("G_BAD"), orphan, base); err != nil {
		t.Fatalf("test setup force group: %v %s", err, stderr)
	}
	if _, err := store.CreateMergedRefDeterministic(ctx, repoID, "G_BAD"); err == nil {
		t.Fatalf("expected ancestry rejection when base is not ancestor of group")
	}
}

func TestV3MergeTasksIntoWaveRefAndInvalidate(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	ctx := context.Background()
	store := newTestStore(t)
	repoID := "proj-wave"
	if _, err := store.EnsureRepo(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	base := v3Commit(t, ctx, store, repoID, "", map[string]string{"base.go": "package p\n", "shared.txt": "line1\ncommon\nline3\n"})
	if err := store.InitGroupRefs(ctx, repoID, "G1", base); err != nil {
		t.Fatal(err)
	}
	t1 := v3Commit(t, ctx, store, repoID, base, map[string]string{"base.go": "package p\n", "shared.txt": "line1\ncommon\nline3\n", "t1.go": "package p // t1\n"})
	t2 := v3Commit(t, ctx, store, repoID, base, map[string]string{"base.go": "package p\n", "shared.txt": "line1\ncommon\nline3\n", "sub/t2.go": "package sub // t2\n"})

	waveSHA, conflictFiles, err := store.MergeTasksIntoWaveRef(ctx, repoID, "G1", "S1", 1, base, []WaveTaskCommit{
		{TaskID: "T1", Commit: t1},
		{TaskID: "T2", Commit: t2},
	})
	if err != nil || len(conflictFiles) != 0 || waveSHA == "" {
		t.Fatalf("clean wave merge failed: sha=%q files=%v err=%v", waveSHA, conflictFiles, err)
	}
	if tip, err := store.ResolveRef(ctx, repoID, WaveBranchRef("G1", "S1", 1)); err != nil || tip != waveSHA {
		t.Fatalf("wave ref tip = %q err=%v, want %s", tip, err, waveSHA)
	}
	repoDir, _ := store.RepoDir(repoID)
	for _, path := range []string{"base.go", "t1.go", "sub/t2.go"} {
		if _, _, err := runGitBare(ctx, repoDir, nil, nil, "cat-file", "-e", waveSHA+":"+path); err != nil {
			t.Fatalf("merged wave tree missing %s: %v", path, err)
		}
	}

	// Conflicting parallel edits to shared.txt must not pollute existing wave ref.
	c1 := v3Commit(t, ctx, store, repoID, base, map[string]string{"shared.txt": "line1\nOURS_A\nline3\n"})
	c2 := v3Commit(t, ctx, store, repoID, base, map[string]string{"shared.txt": "line1\nOURS_B\nline3\n"})
	gotSHA, files, err := store.MergeTasksIntoWaveRef(ctx, repoID, "G1", "S1", 1, base, []WaveTaskCommit{
		{TaskID: "TA", Commit: c1},
		{TaskID: "TB", Commit: c2},
	})
	if !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("expected ErrMergeConflict, got sha=%q err=%v", gotSHA, err)
	}
	if len(files) != 1 || files[0] != "shared.txt" {
		t.Fatalf("conflict files = %v, want [shared.txt]", files)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, WaveBranchRef("G1", "S1", 1)); tip != waveSHA {
		t.Fatalf("conflicting merge polluted existing wave ref: got %s want %s", tip, waveSHA)
	}
	// Conflict on a brand-new wave ref must leave the ref non-existent.
	if _, _, err := store.MergeTasksIntoWaveRef(ctx, repoID, "G1", "S1", 2, base, []WaveTaskCommit{
		{TaskID: "TA", Commit: c1}, {TaskID: "TB", Commit: c2},
	}); !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("expected conflict on wave 2, got %v", err)
	}
	if _, err := store.ResolveRef(ctx, repoID, WaveBranchRef("G1", "S1", 2)); !errors.Is(err, ErrRefNotFound) {
		t.Fatalf("wave 2 ref should not exist after conflict: err=%v", err)
	}

	// Create merged ref so we can assert InvalidateWaveRef never touches it.
	if err := store.AdvanceGroupRefCAS(ctx, repoID, "G1", base, waveSHA); err != nil {
		t.Fatal(err)
	}
	groupTipBefore, _ := store.ResolveRef(ctx, repoID, GroupMainRef("G1"))
	mergedBefore, err := store.CreateMergedRefDeterministic(ctx, repoID, "G1")
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range [][3]any{
		{"G1", "..", 1},
		{"..", "S1", 1},
		{"G1", "../../base", 1},
		{"G1", "base", -1},
	} {
		if err := store.InvalidateWaveRef(ctx, repoID, bad[0].(string), bad[1].(string), bad[2].(int)); err == nil {
			t.Errorf("InvalidateWaveRef accepted invalid args %v", bad)
		}
	}
	if err := store.InvalidateWaveRef(ctx, repoID, "G1", "S1", 1); err != nil {
		t.Fatalf("InvalidateWaveRef valid wave failed: %v", err)
	}
	if _, err := store.ResolveRef(ctx, repoID, WaveBranchRef("G1", "S1", 1)); !errors.Is(err, ErrRefNotFound) {
		t.Fatalf("wave ref still exists after InvalidateWaveRef: %v", err)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupBaseRef("G1")); tip != base {
		t.Fatalf("base ref changed: %s", tip)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupMainRef("G1")); tip != groupTipBefore {
		t.Fatalf("group ref changed: %s", tip)
	}
	if tip, _ := store.ResolveRef(ctx, repoID, GroupMergedRef("G1")); tip != mergedBefore {
		t.Fatalf("merged ref changed: %s", tip)
	}
}

func TestV3PathClassifiers(t *testing.T) {
	for _, p := range []string{
		".git/config", "sub/.git/hooks/pre-receive", ".env", ".env.local", "deploy/.env.prod",
		"cert.pem", "keys/server.key", ".worktrees/G1/T1/main.go", "x/.worktrace/log.txt",
		"../outside.go",
	} {
		if !IsForbiddenSensitivePath(p) {
			t.Errorf("IsForbiddenSensitivePath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"main.go", "README.md", ".gitignore", "core/keys.go", "src/env.go", "docs/env.md"} {
		if IsForbiddenSensitivePath(p) {
			t.Errorf("IsForbiddenSensitivePath(%q) = true, want false", p)
		}
	}

	for _, p := range []string{
		"core/internal/mgit/v3_refs_test.go", "foo_test.py", "app.test.ts", "app.spec.tsx",
		"test/a.go", "tests/e2e.py", "pkg/tests/helper.go", "__tests__/a.js",
		"Makefile", "scripts/Makefile", "package.json", "go.mod", "pyproject.toml",
		"pytest.ini", "vitest.config.ts", "jest.config.js",
	} {
		if !IsTestOrTestConfigFile(p) {
			t.Errorf("IsTestOrTestConfigFile(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"main.go", "core/store.go", "README.md", "contest.go", "latest.go", "testimony.go", "frontend/src/index.ts"} {
		if IsTestOrTestConfigFile(p) {
			t.Errorf("IsTestOrTestConfigFile(%q) = true, want false", p)
		}
	}
}

func TestV3InspectCommitDiff(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	ctx := context.Background()
	store := newTestStore(t)
	repoID := "proj-diff"
	if _, err := store.EnsureRepo(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	baseFiles := map[string]string{
		"README.md":   "hello\n",
		"core/app.go": "package core\n",
		"config/.env": "TOKEN=old\n",
	}
	base := v3Commit(t, ctx, store, repoID, "", baseFiles)

	// Clean business-only change.
	cleanFiles := map[string]string{
		"README.md":   "hello updated\n",
		"config/.env": "TOKEN=old\n",
		"core/app.go": "package core\n\nfunc Add(a, b int) int { return a + b }\n",
	}
	clean := v3Commit(t, ctx, store, repoID, base, cleanFiles)
	ci, err := store.InspectCommitDiff(ctx, repoID, base, clean)
	if err != nil {
		t.Fatalf("InspectCommitDiff clean: %v", err)
	}
	if !ci.Safe || ci.HasSensitive || ci.HasLargeFiles || ci.HasCredentials || ci.HasTestFiles {
		t.Fatalf("clean diff flagged unsafe: %+v", ci)
	}
	if len(ci.Files) != 2 || len(ci.NonTestFiles) != 2 || len(ci.TestFiles) != 0 {
		t.Fatalf("unexpected clean diff file buckets: files=%v nonTest=%v test=%v", ci.Files, ci.NonTestFiles, ci.TestFiles)
	}

	// Dirty diff: sensitive paths (incl. deleted .env), tests/configs, >5MB file,
	// credential content, and symlink escape.
	big := strings.Repeat("A", int(MaxDiffFileSize)+1)
	dirtyFiles := map[string]string{
		"README.md":         "hello\n",
		"core/app.go":       "package core\nvar K = \"AKIAIOSFODNN7EXAMPLE\"\n",
		"core/app_test.go":  "package core\n",
		"tests/smoke.sh":    "true\n",
		"package.json":      "{\"name\":\"x\"}\n",
		"vitest.config.ts":  "export default {}\n",
		"config/.env.local": "SECRET=x\n",
		"certs/server.pem":  "-----BEGIN RSA PRIVATE KEY-----\nMIItest\n-----END RSA PRIVATE KEY-----\n",
		"notes/key.txt":     "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n",
		"assets/large.bin":  big,
	}
	dirtyFiles[".worktrees/cache/x"] = "x"
	// Delete base .env file by omitting it from tree; add escaping symlink.
	all := map[string]v3TreeItem{}
	for k, v := range dirtyFiles {
		all[k] = v3TreeItem{mode: "100644", content: v}
	}
	all["escape-link"] = v3TreeItem{mode: "120000", content: "../../etc/passwd"}
	treeSHA := v3BuildTree(t, ctx, store, repoID, all)
	dirty := v3CommitTree(t, ctx, store, repoID, treeSHA, base, "dirty")

	di, err := store.InspectCommitDiff(ctx, repoID, base, dirty)
	if err != nil {
		t.Fatalf("InspectCommitDiff dirty: %v", err)
	}
	if di.Safe || !di.HasSensitive || !di.HasLargeFiles || !di.HasCredentials || !di.HasTestFiles {
		t.Fatalf("expected all flags raised, got: %+v", di)
	}
	if !containsString(di.SensitiveFiles, "config/.env.local") || !containsString(di.SensitiveFiles, "certs/server.pem") || !containsString(di.SensitiveFiles, "config/.env") {
		t.Fatalf("sensitive files missing expected entries: %v", di.SensitiveFiles)
	}
	if !containsString(di.LargeFiles, "assets/large.bin") || di.FileSizes["assets/large.bin"] != MaxDiffFileSize+1 {
		t.Fatalf("large file detection failed: files=%v size=%d", di.LargeFiles, di.FileSizes["assets/large.bin"])
	}
	if !containsString(di.CredentialFiles, "core/app.go") || !containsString(di.CredentialFiles, "certs/server.pem") {
		t.Fatalf("credential regex missed expected files: %v", di.CredentialFiles)
	}
	if !containsString(di.TestFiles, "core/app_test.go") || !containsString(di.TestFiles, "package.json") || !containsString(di.NonTestFiles, "core/app.go") {
		t.Fatalf("test classification wrong: test=%v nonTest=%v", di.TestFiles, di.NonTestFiles)
	}
	if !containsString(di.SymlinkEscapes, "escape-link") {
		t.Fatalf("escaping symlink not detected: %+v", di)
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

type v3TreeItem struct {
	mode    string
	content string
}

func v3Commit(t *testing.T, ctx context.Context, store *Store, repoID, parent string, files map[string]string) string {
	t.Helper()
	items := make(map[string]v3TreeItem, len(files))
	for k, v := range files {
		items[k] = v3TreeItem{mode: "100644", content: v}
	}
	tree := v3BuildTree(t, ctx, store, repoID, items)
	return v3CommitTree(t, ctx, store, repoID, tree, parent, "test commit")
}

func v3CommitTree(t *testing.T, ctx context.Context, store *Store, repoID, treeSHA, parent, msg string) string {
	t.Helper()
	repoDir, err := store.RepoDir(repoID)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"commit-tree", treeSHA, "-m", msg}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	out, stderr, err := runGitBare(ctx, repoDir, nil, nil, args...)
	if err != nil {
		t.Fatalf("commit-tree failed: %v %s", err, stderr)
	}
	return strings.TrimSpace(out)
}

type v3TreeDir struct {
	files map[string]v3TreeItem
	dirs  map[string]*v3TreeDir
}

func v3BuildTree(t *testing.T, ctx context.Context, store *Store, repoID string, items map[string]v3TreeItem) string {
	t.Helper()
	root := &v3TreeDir{files: map[string]v3TreeItem{}, dirs: map[string]*v3TreeDir{}}
	for p, item := range items {
		parts := strings.Split(p, "/")
		cur := root
		for _, seg := range parts[:len(parts)-1] {
			if cur.dirs[seg] == nil {
				cur.dirs[seg] = &v3TreeDir{files: map[string]v3TreeItem{}, dirs: map[string]*v3TreeDir{}}
			}
			cur = cur.dirs[seg]
		}
		cur.files[parts[len(parts)-1]] = item
	}
	return v3EmitTree(t, ctx, store, repoID, root)
}

func v3EmitTree(t *testing.T, ctx context.Context, store *Store, repoID string, dir *v3TreeDir) string {
	t.Helper()
	repoDir, err := store.RepoDir(repoID)
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	for name, item := range dir.files {
		oid, stderr, err := runGitBare(ctx, repoDir, []byte(item.content), nil, "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatalf("hash-object %s: %v %s", name, err, stderr)
		}
		fmt.Fprintf(&buf, "%s blob %s\t%s\n", item.mode, strings.TrimSpace(oid), name)
	}
	for name, sub := range dir.dirs {
		subSHA := v3EmitTree(t, ctx, store, repoID, sub)
		fmt.Fprintf(&buf, "040000 tree %s\t%s\n", subSHA, name)
	}
	out, stderr, err := runGitBare(ctx, repoDir, []byte(buf.String()), nil, "mktree")
	if err != nil {
		t.Fatalf("mktree: %v %s", err, stderr)
	}
	return strings.TrimSpace(out)
}
