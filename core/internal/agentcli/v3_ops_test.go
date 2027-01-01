package agentcli_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/mgit"
)

// opsTestRepo builds a small tracked repository with an app.go file, a
// test file and a Makefile so the v3_ops tests can start from a stable base.
func opsTestRepo(t *testing.T, name string) (repo, base string) {
	t.Helper()
	repo, _ = setupWorkspaceRepo(t, name)
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nfunc Version() string { return \"v1\" }\n", 0o644)
	writeTestFile(t, filepath.Join(repo, "app_test.go"), "package app\n\nimport \"testing\"\n\nfunc TestVersion(t *testing.T) { if Version() == \"\" { t.Fatal(\"empty\") } }\n", 0o644)
	writeTestFile(t, filepath.Join(repo, "Makefile"), "test:\n\tgo test ./...\n", 0o644)
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "feat: add app files")
	return repo, runGit(t, repo, "rev-parse", "HEAD")
}

func opsFileSHA256(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func opsCommitAll(t *testing.T, repo, message string) string {
	t.Helper()
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", message)
	return runGit(t, repo, "rev-parse", "HEAD")
}

func TestV3OpsStageChecksHappyPath(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, base := opsTestRepo(t, "ops-stage-happy")

	// A stage commit with a clean business change and an approved verify command.
	writeTestFile(t, filepath.Join(repo, "feature.txt"), "feature\n", 0o644)
	head := opsCommitAll(t, repo, "feat: stage change")

	// Pre-create a stale verify worktree with a dirty file to prove the reset
	// force-cleans it and asserts HEAD == GroupHeadSHA.
	verifyPath := filepath.Join(repo, ".worktrees", "G1", "verify-S1")
	writeTestFile(t, filepath.Join(repo, ".worktrees", "G1", "README"), "placeholder\n", 0o644)
	_ = os.Remove(filepath.Join(repo, ".worktrees", "G1", "README"))
	runGit(t, repo, "worktree", "add", "--detach", verifyPath, base)
	writeTestFile(t, filepath.Join(verifyPath, "stale.txt"), "stale\n", 0o644)

	baseline := map[string]string{
		"app_test.go": opsFileSHA256(t, filepath.Join(repo, "app_test.go")),
		"Makefile":    opsFileSHA256(t, filepath.Join(repo, "Makefile")),
	}
	report, err := agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:             repo,
		GroupID:             "G1",
		StageID:             "S1",
		GroupHeadSHA:        head,
		StageVerifyCommands: []string{"git --version"},
		TestBaselineHashes:  baseline,
	})
	if err != nil {
		t.Fatalf("RunStageChecksLocal: %v", err)
	}
	if !report.Passed || !report.CleanTreeVerified || report.VerifiedHeadSHA != head {
		t.Fatalf("report = %+v", report)
	}
	if report.WorktreePath != verifyPath {
		t.Fatalf("worktree path = %q, want %q", report.WorktreePath, verifyPath)
	}
	if _, err := os.Stat(filepath.Join(verifyPath, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale untracked file survived the clean reset, err=%v", err)
	}
	if got := runGit(t, verifyPath, "rev-parse", "HEAD"); got != head {
		t.Fatalf("verify worktree HEAD = %q, want %q", got, head)
	}
	if status := runGit(t, verifyPath, "status", "--porcelain"); status != "" {
		t.Fatalf("verify worktree not clean: %q", status)
	}
	// The tracked .gitignore and origin must stay untouched.
	if got := readTestFile(t, filepath.Join(repo, ".gitignore")); got != "*.log\n" {
		t.Fatalf(".gitignore modified: %q", got)
	}
	if got := runGit(t, repo, "remote", "get-url", "origin"); got != "https://example.com/original/repo.git" {
		t.Fatalf("origin modified: %q", got)
	}
	// Untracked verify worktree artifacts never mark the main workspace dirty.
	if info, err := agentcli.InspectWorkspace(repo); err != nil || info.IsDirty {
		t.Fatalf("workspace should stay clean, err=%v info=%+v", err, info)
	}
}

func TestV3OpsStageChecksStaticGateRejections(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()

	// Bad sample 1: unresolved conflict markers are a hard rejection.
	repo, _ := opsTestRepo(t, "ops-stage-conflict")
	writeTestFile(t, filepath.Join(repo, "conflict.txt"), "line\n<<<<<<< HEAD\nmine\n=======\ntheirs\n>>>>>>> branch\n", 0o644)
	head := opsCommitAll(t, repo, "feat: conflict marker")
	report, err := agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:             repo,
		GroupID:             "G1",
		StageID:             "S1",
		GroupHeadSHA:        head,
		StageVerifyCommands: []string{"git --version"},
	})
	if !errors.Is(err, agentcli.ErrV3OpsRejected) {
		t.Fatalf("conflict marker err = %v, want ErrV3OpsRejected", err)
	}
	if report.Passed || len(report.StaticViolations) == 0 {
		t.Fatalf("conflict marker report = %+v", report)
	}
	if len(report.FailedPaths) != 1 || report.FailedPaths[0] != "conflict.txt" {
		t.Fatalf("failed paths = %v", report.FailedPaths)
	}
	if strings.Contains(err.Error(), "git --version") || strings.Contains(report.TruncatedLog, "git version") {
		t.Fatalf("verify commands must not run after static violations: %v / %q", err, report.TruncatedLog)
	}

	// Bad sample 2: high-confidence credentials are a hard rejection.
	repo2, _ := opsTestRepo(t, "ops-stage-credential")
	writeTestFile(t, filepath.Join(repo2, "config.yaml"), "aws_access_key: AKIAIOSFODNN7EXAMPLE\n", 0o644)
	head2 := opsCommitAll(t, repo2, "feat: credential fixture")
	_, err = agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:             repo2,
		GroupID:             "G1",
		StageID:             "S1",
		GroupHeadSHA:        head2,
		StageVerifyCommands: []string{"git --version"},
	})
	if !errors.Is(err, agentcli.ErrV3OpsRejected) {
		t.Fatalf("credential err = %v, want ErrV3OpsRejected", err)
	}

	// Bad sample 3: a tampered test file no longer matches the approved baseline.
	repo3, _ := opsTestRepo(t, "ops-stage-baseline")
	head3 := runGit(t, repo3, "rev-parse", "HEAD")
	baseline := map[string]string{"app_test.go": opsFileSHA256(t, filepath.Join(repo3, "app_test.go"))}
	writeTestFile(t, filepath.Join(repo3, "app_test.go"), "package app\n\n// tampered test file\n", 0o644)
	writeTestFile(t, filepath.Join(repo3, "feature.txt"), "feature\n", 0o644)
	tampered := opsCommitAll(t, repo3, "feat: tamper test")
	_, err = agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:             repo3,
		GroupID:             "G1",
		StageID:             "S1",
		GroupHeadSHA:        tampered,
		StageBaseSHA:        head3,
		StageVerifyCommands: []string{"git --version"},
		TestBaselineHashes:  baseline,
	})
	if !errors.Is(err, agentcli.ErrV3OpsRejected) {
		t.Fatalf("baseline tamper err = %v, want ErrV3OpsRejected", err)
	}
	if !strings.Contains(err.Error(), "test baseline hash mismatch") {
		t.Fatalf("baseline tamper err = %v", err)
	}
}

func TestV3OpsStageChecksTimeoutAndTruncatedLog(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, head := opsTestRepo(t, "ops-stage-timeout")

	// Bad sample: a verify command that exceeds CommandTimeout is rejected with
	// TimedOut=true and the failed command reported.
	report, err := agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:             repo,
		GroupID:             "G1",
		StageID:             "S1",
		GroupHeadSHA:        head,
		StageVerifyCommands: []string{"sleep 5"},
		CommandTimeout:      100 * time.Millisecond,
	})
	if !errors.Is(err, agentcli.ErrV3OpsRejected) {
		t.Fatalf("timeout err = %v, want ErrV3OpsRejected", err)
	}
	if !report.TimedOut || report.Passed {
		t.Fatalf("timeout report = %+v", report)
	}
	if len(report.FailedCommands) != 1 || report.FailedCommands[0] != "sleep 5" {
		t.Fatalf("failed commands = %v", report.FailedCommands)
	}

	// The bounded tail keeps only the last bytes of a runaway log and marks it
	// truncated.
	report, err = agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:      repo,
		GroupID:      "G1",
		StageID:      "S1",
		GroupHeadSHA: head,
		StageVerifyCommands: []string{
			"i=0; while [ $i -lt 4000 ]; do echo line-$i; i=$((i+1)); done",
		},
		CommandTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("truncated log run: %v", err)
	}
	if !report.Passed {
		t.Fatalf("report = %+v", report)
	}
	if len(report.TruncatedLog) > 33*1024 {
		t.Fatalf("truncated log not bounded: %d bytes", len(report.TruncatedLog))
	}
	if !strings.HasPrefix(report.TruncatedLog, "...[truncated]\n") {
		t.Fatalf("truncated log missing marker: %q", report.TruncatedLog[:40])
	}
	if !strings.Contains(report.TruncatedLog, "line-3999") {
		t.Fatalf("truncated log lost the tail output")
	}
}

// ---------------------------------------------------------------------------
// Managed Git test hub (real mgit Smart HTTP with a permissive pre-receive
// hook so the client-side mechanics are exercised end to end).
// ---------------------------------------------------------------------------

type opsTestHub struct {
	store  *mgit.Store
	url    string
	repoID string
	token  string
}

func newOpsTestHub(t *testing.T) *opsTestHub {
	t.Helper()
	store, err := mgit.NewStore(filepath.Join(t.TempDir(), "repos"))
	if err != nil {
		t.Fatalf("mgit.NewStore: %v", err)
	}
	if err := store.SetHookCommand("true"); err != nil {
		t.Fatalf("SetHookCommand: %v", err)
	}
	const repoID = "proj-ops"
	const token = "tok-ops-test"
	handler := mgit.NewHTTPHandler(store, func(r *http.Request, rid string) (*mgit.AuthIdentity, error) {
		if rid != repoID {
			return nil, mgit.ErrForbidden
		}
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
			return nil, mgit.ErrUnauthorized
		}
		return &mgit.AuthIdentity{NodeID: "node-ops", Role: "executor", GroupID: "G1"}, nil
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	return &opsTestHub{store: store, url: server.URL + "/git/" + repoID + ".git", repoID: repoID, token: token}
}

// opsProducerRepo builds the source repository holding the wave base and the
// conflicting task commits.
func opsProducerRepo(t *testing.T, name string) (dir, base string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir producer: %v", err)
	}
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "Repo User")
	runGit(t, dir, "config", "user.email", "repo@example.org")
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "*.log\n", 0o644)
	writeTestFile(t, filepath.Join(dir, "README.md"), "# demo\n", 0o644)
	writeTestFile(t, filepath.Join(dir, "app.go"), "package app\n\nfunc F() int { return 1 }\n", 0o644)
	writeTestFile(t, filepath.Join(dir, "app_test.go"), "package app\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { if F() == 0 { t.Fatal(\"zero\") } }\n", 0o644)
	writeTestFile(t, filepath.Join(dir, "Makefile"), "test:\n\tgo test ./...\n", 0o644)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "initial")
	runGit(t, dir, "remote", "add", "origin", "https://example.com/original/repo.git")
	return dir, runGit(t, dir, "rev-parse", "HEAD")
}

func opsTargetRepo(t *testing.T, name, baseSHA string, hub *opsTestHub) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "Target User")
	runGit(t, dir, "config", "user.email", "target@example.org")
	runGit(t, dir, "remote", "add", "origin", "https://example.com/original/repo.git")
	runGit(t, dir, "-c", "http.extraHeader=Authorization: Bearer "+hub.token, "fetch", "--no-tags", hub.url, baseSHA)
	runGit(t, dir, "checkout", "-B", "main", baseSHA)
	return dir
}

// opsWaveConflictFixture pushes base + two conflicting task commits to the hub
// and builds a target workspace that does not contain their objects.
func opsWaveConflictFixture(t *testing.T, name string) (hub *opsTestHub, target, baseSHA, t1SHA, t2SHA string) {
	t.Helper()
	ctx := context.Background()
	hub = newOpsTestHub(t)
	producer, base := opsProducerRepo(t, name+"-producer")
	baseSHA = base

	runGit(t, producer, "checkout", "-q", "-b", "t1")
	writeTestFile(t, filepath.Join(producer, "app.go"), "package app\n\nfunc F() int { return 2 }\n", 0o644)
	runGit(t, producer, "commit", "-am", "task one")
	t1SHA = runGit(t, producer, "rev-parse", "HEAD")

	runGit(t, producer, "checkout", "-q", "-b", "t2", base)
	writeTestFile(t, filepath.Join(producer, "app.go"), "package app\n\nfunc F() int { return 3 }\n", 0o644)
	runGit(t, producer, "commit", "-am", "task two")
	t2SHA = runGit(t, producer, "rev-parse", "HEAD")

	for ref, sha := range map[string]string{
		"refs/heads/maesgate/G1/base":    base,
		"refs/heads/maesgate/G1/task/T1": t1SHA,
		"refs/heads/maesgate/G1/task/T2": t2SHA,
	} {
		if err := agentcli.PushExplicitRef(ctx, producer, hub.url, hub.token, sha, ref); err != nil {
			t.Fatalf("seed hub %s: %v", ref, err)
		}
	}

	target = opsTargetRepo(t, name+"-workspace", base, hub)
	return hub, target, baseSHA, t1SHA, t2SHA
}

func opsWaveBegin(t *testing.T, hub *opsTestHub, target, baseSHA string, t1SHA, t2SHA string) agentcli.WaveConflictBeginResult {
	t.Helper()
	ctx := context.Background()
	res, err := agentcli.WaveConflictBeginLocal(ctx, agentcli.WaveConflictBeginOptions{
		RepoDir:     target,
		GroupID:     "G1",
		StageID:     "S1",
		SessionID:   "sess-1",
		WaveNumber:  1,
		WaveBaseSHA: baseSHA,
		TaskCommits: []string{t1SHA, t2SHA},
		HubGitURL:   hub.url,
		Token:       hub.token,
	})
	if err != nil {
		t.Fatalf("WaveConflictBeginLocal: %v", err)
	}
	return res
}

func TestV3OpsWaveConflictBeginAndFinish(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	hub, target, baseSHA, t1SHA, t2SHA := opsWaveConflictFixture(t, "ops-wave")

	begin := opsWaveBegin(t, hub, target, baseSHA, t1SHA, t2SHA)
	if !begin.Conflicted {
		t.Fatalf("begin result = %+v, want a real conflict", begin)
	}
	if len(begin.ConflictFiles) != 1 || begin.ConflictFiles[0] != "app.go" {
		t.Fatalf("conflict files = %v", begin.ConflictFiles)
	}
	wantPath := filepath.Join(target, ".worktrees", "G1", "wave-S1-1")
	if begin.WorktreePath != wantPath {
		t.Fatalf("wave worktree = %q, want %q", begin.WorktreePath, wantPath)
	}

	// Bad sample: finishing with the unresolved conflict is a hard rejection.
	_, err := agentcli.WaveConflictFinishLocal(ctx, agentcli.WaveConflictFinishOptions{
		RepoDir:            target,
		GroupID:            "G1",
		StageID:            "S1",
		WaveNumber:         1,
		WaveBaseSHA:        baseSHA,
		ApprovedScope:      []string{"app.go"},
		Commands:           []string{"git --version"},
		ConflictApprovalID: "cred-wave-1",
	})
	if !errors.Is(err, agentcli.ErrV3OpsRejected) {
		t.Fatalf("unresolved finish err = %v, want ErrV3OpsRejected", err)
	}

	// Resolve the conflict first (write the merged content and stage it) so the
	// scope checks run on a clean conflict tree.
	writeTestFile(t, filepath.Join(wantPath, "app.go"), "package app\n\nfunc F() int { return 2 + 3 }\n", 0o644)
	runGit(t, wantPath, "add", "app.go")

	// Bad sample: touching a test file or Makefile is a scope rejection even
	// when it is listed in the wave approved scope.
	for _, forbidden := range []string{"app_test.go", "Makefile"} {
		writeTestFile(t, filepath.Join(wantPath, forbidden), "# forbidden in wave conflict\n", 0o644)
		res, scopeErr := agentcli.WaveConflictFinishLocal(ctx, agentcli.WaveConflictFinishOptions{
			RepoDir:            target,
			GroupID:            "G1",
			StageID:            "S1",
			WaveNumber:         1,
			WaveBaseSHA:        baseSHA,
			ApprovedScope:      []string{"app.go", "app_test.go", "Makefile"},
			Commands:           []string{"git --version"},
			ConflictApprovalID: "cred-wave-1",
		})
		if !errors.Is(scopeErr, agentcli.ErrV3OpsScopeRejected) || !errors.Is(scopeErr, agentcli.ErrV3OpsRejected) {
			t.Fatalf("forbidden %s err = %v, want ErrV3OpsScopeRejected", forbidden, scopeErr)
		}
		if !res.ScopeExceeded {
			t.Fatalf("forbidden %s res = %+v", forbidden, res)
		}
		// Restore the file from HEAD so it no longer differs from the wave base.
		runGit(t, wantPath, "checkout", "HEAD", "--", forbidden)
	}

	// Finish successfully on the resolved business-only change.
	res, err := agentcli.WaveConflictFinishLocal(ctx, agentcli.WaveConflictFinishOptions{
		RepoDir:            target,
		GroupID:            "G1",
		StageID:            "S1",
		WaveNumber:         1,
		WaveBaseSHA:        baseSHA,
		ApprovedScope:      []string{"app.go"},
		Commands:           []string{"git --version"},
		ConflictApprovalID: "cred-wave-1",
		HubGitURL:          hub.url,
		Token:              hub.token,
		SessionID:          "sess-1",
		LeaseEpoch:         2,
	})
	if err != nil {
		t.Fatalf("WaveConflictFinishLocal: %v", err)
	}
	if res.CommitSHA == "" || res.PushedRef != "refs/heads/maesgate/G1/wave/S1/1" {
		t.Fatalf("finish result = %+v", res)
	}
	if len(res.ChangedFiles) != 1 || res.ChangedFiles[0] != "app.go" {
		t.Fatalf("changed files = %v", res.ChangedFiles)
	}
	message := runGit(t, wantPath, "log", "-1", "--pretty=%B")
	for _, want := range []string{"MaesGate-Group: G1", "MaesGate-Stage: S1", "MaesGate-Wave: 1", "MaesGate-Approval: cred-wave-1"} {
		if !strings.Contains(message, want) {
			t.Fatalf("wave commit message missing %q:\n%s", want, message)
		}
	}
	if pushed := runGitAllowFail(t, target, "rev-parse", "--verify", "--quiet", "refs/heads/maesgate/G1/wave/S1/1"); strings.TrimSpace(pushed) != "" {
		t.Fatalf("push must target the wave ref only, local wave branch present: %q", pushed)
	}
	bareDir := filepath.Join(hub.store.Root(), hub.repoID+".git")
	cmd := exec.Command("git", "--git-dir", bareDir, "rev-parse", "refs/heads/maesgate/G1/wave/S1/1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hub wave ref lookup: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != res.CommitSHA {
		t.Fatalf("hub wave ref = %q, want %q", got, res.CommitSHA)
	}
	if got := runGit(t, target, "remote", "get-url", "origin"); got != "https://example.com/original/repo.git" {
		t.Fatalf("origin modified: %q", got)
	}
	if got := readTestFile(t, filepath.Join(target, ".gitignore")); got != "*.log\n" {
		t.Fatalf(".gitignore modified: %q", got)
	}
}

func TestV3OpsCheckoutVerifyWorktreeLocal(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	hub := newOpsTestHub(t)
	producer, base := opsProducerRepo(t, "ops-checkout-producer")
	runGit(t, producer, "checkout", "-q", "-b", "task")
	writeTestFile(t, filepath.Join(producer, "feature.txt"), "feature\n", 0o644)
	runGit(t, producer, "add", "-A")
	runGit(t, producer, "commit", "-m", "feat: feature")
	taskSHA := runGit(t, producer, "rev-parse", "HEAD")
	if err := agentcli.PushExplicitRef(ctx, producer, hub.url, hub.token, taskSHA, "refs/heads/maesgate/G1/group"); err != nil {
		t.Fatalf("seed hub group ref: %v", err)
	}
	// A failure to seed the protected base ref is not expected with the permissive hook.
	if err := agentcli.PushExplicitRef(ctx, producer, hub.url, hub.token, base, "refs/heads/maesgate/G1/base"); err != nil {
		t.Fatalf("seed hub base ref: %v", err)
	}

	architect := opsTargetRepo(t, "ops-checkout-architect", base, hub)
	// The architect workspace must stay on its current branch and clean, and
	// must not have fetched the task commit into its object database yet.
	beforeBranch := runGit(t, architect, "branch", "--show-current")
	beforeHead := runGit(t, architect, "rev-parse", "HEAD")
	beforeSnapshot := takeRepoSnapshot(t, architect)
	if probe := exec.Command("git", "cat-file", "-e", taskSHA+"^{commit}"); func() bool {
		probe.Dir = architect
		return probe.Run() == nil
	}() {
		t.Fatalf("task commit unexpectedly present before checkout-verify: %q", taskSHA)
	}

	res, err := agentcli.CheckoutVerifyWorktreeLocal(ctx, agentcli.CheckoutVerifyOptions{
		RepoDir:      architect,
		GroupID:      "G1",
		StageID:      "S1",
		GroupHeadSHA: taskSHA,
		HubGitURL:    hub.url,
		Token:        hub.token,
	})
	if err != nil {
		t.Fatalf("CheckoutVerifyWorktreeLocal: %v", err)
	}
	wantPath := filepath.Join(architect, ".worktrees", "G1", "verify-S1")
	if res.WorktreePath != wantPath || res.HeadSHA != taskSHA || !res.Detached || !res.CleanTree {
		t.Fatalf("checkout result = %+v, want path %q sha %q", res, wantPath, taskSHA)
	}
	if got := runGit(t, wantPath, "rev-parse", "HEAD"); got != taskSHA {
		t.Fatalf("verify worktree HEAD = %q, want %q", got, taskSHA)
	}
	if branch := runGitAllowFail(t, wantPath, "symbolic-ref", "--quiet", "--short", "HEAD"); strings.TrimSpace(branch) != "" {
		t.Fatalf("verify worktree must be detached, got branch %q", branch)
	}
	if status := runGit(t, wantPath, "status", "--porcelain"); status != "" {
		t.Fatalf("verify worktree not clean: %q", status)
	}
	if got := readTestFile(t, filepath.Join(wantPath, "feature.txt")); got != "feature\n" {
		t.Fatalf("verify worktree content = %q", got)
	}

	// Zero intrusion on the architect main workspace: same branch, same HEAD,
	// same remotes/config/hooks/tracked .gitignore, still clean.
	if got := runGit(t, architect, "branch", "--show-current"); got != beforeBranch {
		t.Fatalf("architect branch changed: %q -> %q", beforeBranch, got)
	}
	if got := runGit(t, architect, "rev-parse", "HEAD"); got != beforeHead {
		t.Fatalf("architect HEAD changed: %q -> %q", beforeHead, got)
	}
	assertRepoUnchanged(t, "CheckoutVerifyWorktreeLocal", beforeSnapshot, takeRepoSnapshot(t, architect))
	if info, err := agentcli.InspectWorkspace(architect); err != nil || info.IsDirty {
		t.Fatalf("architect workspace dirty after checkout-verify: err=%v info=%+v", err, info)
	}

	// Bad sample: a missing requested commit fails without touching the workspace.
	if _, err := agentcli.CheckoutVerifyWorktreeLocal(ctx, agentcli.CheckoutVerifyOptions{
		RepoDir:      architect,
		GroupID:      "G1",
		StageID:      "S1",
		GroupHeadSHA: "0000000000000000000000000000000000000001",
		HubGitURL:    hub.url,
		Token:        hub.token,
	}); err == nil {
		t.Fatal("checkout-verify of a missing commit unexpectedly succeeded")
	}
	if got := runGit(t, architect, "rev-parse", "HEAD"); got != beforeHead {
		t.Fatalf("architect HEAD changed after failed checkout: %q", got)
	}
}

// opsMergedFixture pushes a merged ref to the hub and returns a clean target.
func opsMergedFixture(t *testing.T, name string) (hub *opsTestHub, target, baseSHA, mergedSHA string) {
	t.Helper()
	ctx := context.Background()
	hub = newOpsTestHub(t)
	producer, base := opsProducerRepo(t, name+"-producer")
	runGit(t, producer, "checkout", "-q", "-b", "merged")
	writeTestFile(t, filepath.Join(producer, "merged.txt"), "merged\n", 0o644)
	runGit(t, producer, "add", "-A")
	runGit(t, producer, "commit", "-m", "feat: merged")
	mergedSHA = runGit(t, producer, "rev-parse", "HEAD")
	if err := agentcli.PushExplicitRef(ctx, producer, hub.url, hub.token, mergedSHA, "refs/heads/maesgate/G1/merged"); err != nil {
		t.Fatalf("seed merged ref: %v", err)
	}
	if err := agentcli.PushExplicitRef(ctx, producer, hub.url, hub.token, base, "refs/heads/maesgate/G1/base"); err != nil {
		t.Fatalf("seed base ref: %v", err)
	}
	target = opsTargetRepo(t, name+"-workspace", base, hub)
	return hub, target, base, mergedSHA
}

func TestV3OpsApplyMergedFetchOnlyAndDiffZeroTouch(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	hub, target, base, mergedSHA := opsMergedFixture(t, "ops-merged-zero")

	beforeBranch := runGit(t, target, "branch", "--show-current")
	beforeHead := runGit(t, target, "rev-parse", "HEAD")
	beforeSnapshot := takeRepoSnapshot(t, target)

	// fetch-only pulls an independent local branch and leaves the workspace alone.
	res, err := agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir:   target,
		GroupID:   "G1",
		Mode:      "fetch-only",
		HubGitURL: hub.url,
		Token:     hub.token,
	})
	if err != nil {
		t.Fatalf("fetch-only: %v", err)
	}
	if res.Mode != "fetch-only" || res.MergedRef != "refs/heads/maesgate/G1/merged" || res.LocalBranch != "maesgate-merged/G1" || res.MergedSHA != mergedSHA {
		t.Fatalf("fetch-only result = %+v", res)
	}
	if got := runGit(t, target, "branch", "--show-current"); got != beforeBranch {
		t.Fatalf("fetch-only changed branch: %q -> %q", beforeBranch, got)
	}
	if got := runGit(t, target, "rev-parse", "HEAD"); got != beforeHead {
		t.Fatalf("fetch-only changed HEAD: %q -> %q", beforeHead, got)
	}
	if status := runGit(t, target, "status", "--porcelain"); status != "" {
		t.Fatalf("fetch-only dirtied the workspace: %q", status)
	}
	assertRepoUnchanged(t, "fetch-only", beforeSnapshot, takeRepoSnapshot(t, target))
	if got := runGit(t, target, "rev-parse", "--verify", "refs/heads/maesgate-merged/G1"); got != mergedSHA {
		t.Fatalf("independent merged branch = %q, want %q", got, mergedSHA)
	}
	if got := runGit(t, target, "remote", "get-url", "origin"); got != "https://example.com/original/repo.git" {
		t.Fatalf("origin modified: %q", got)
	}

	// The default mode (empty) is the safe fetch-only mode.
	res, err = agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{RepoDir: target, GroupID: "G1", HubGitURL: hub.url, Token: hub.token})
	if err != nil {
		t.Fatalf("default mode: %v", err)
	}
	if res.Mode != "fetch-only" {
		t.Fatalf("default mode = %q, want fetch-only", res.Mode)
	}

	// diff returns the --stat and the full diff without touching the workspace.
	res, err = agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir:   target,
		GroupID:   "G1",
		Mode:      "diff",
		BaseSHA:   base,
		HubGitURL: hub.url,
		Token:     hub.token,
	})
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	if res.Mode != "diff" || !strings.Contains(res.DiffStat, "merged.txt") || !strings.Contains(res.Diff, "+merged") {
		t.Fatalf("diff result = %+v", res)
	}
	if got := runGit(t, target, "rev-parse", "HEAD"); got != beforeHead {
		t.Fatalf("diff mode changed HEAD: %q -> %q", beforeHead, got)
	}
	if status := runGit(t, target, "status", "--porcelain"); status != "" {
		t.Fatalf("diff mode dirtied the workspace: %q", status)
	}

	// A missing group merged ref is an error, not a silent no-op.
	_, err = agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{RepoDir: target, GroupID: "G9", Mode: "fetch-only", HubGitURL: hub.url, Token: hub.token})
	if err == nil {
		t.Fatal("fetch-only for a missing merged ref unexpectedly succeeded")
	}
}

func TestV3OpsApplyMergedMergeRuntimeChecks(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	hub, target, base, mergedSHA := opsMergedFixture(t, "ops-merged-merge")
	beforeHead := runGit(t, target, "rev-parse", "HEAD")

	// Bad sample: a dirty workspace is hard-rejected before any merge.
	writeTestFile(t, filepath.Join(target, "dirty.txt"), "dirty\n", 0o644)
	_, err := agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir:        target,
		GroupID:        "G1",
		Mode:           "merge",
		ExpectedBranch: "main",
		HubGitURL:      hub.url,
		Token:          hub.token,
	})
	if !errors.Is(err, agentcli.ErrDirtyWorktreeForMerge) {
		t.Fatalf("dirty merge err = %v, want ErrDirtyWorktreeForMerge", err)
	}
	if !strings.Contains(err.Error(), "fetch-only") {
		t.Fatalf("dirty merge error must point to fetch-only: %v", err)
	}
	if got := runGit(t, target, "rev-parse", "HEAD"); got != beforeHead {
		t.Fatalf("dirty merge created a merge commit: %q", got)
	}
	if status := runGit(t, target, "status", "--porcelain"); !strings.Contains(status, "dirty.txt") {
		t.Fatalf("dirty workspace was modified by the rejected merge: %q", status)
	}
	if rmErr := os.Remove(filepath.Join(target, "dirty.txt")); rmErr != nil {
		t.Fatalf("remove dirty sample: %v", rmErr)
	}

	// Bad sample: the branch switched after the command was copied is
	// re-checked at execution time and hard-rejected.
	runGit(t, target, "checkout", "-q", "-b", "switched")
	_, err = agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir:        target,
		GroupID:        "G1",
		Mode:           "merge",
		ExpectedBranch: "main",
		HubGitURL:      hub.url,
		Token:          hub.token,
	})
	if !errors.Is(err, agentcli.ErrBranchMismatchForMerge) {
		t.Fatalf("switched branch err = %v, want ErrBranchMismatchForMerge", err)
	}
	if !strings.Contains(err.Error(), "fetch-only") {
		t.Fatalf("branch mismatch error must point to fetch-only: %v", err)
	}
	if got := runGit(t, target, "rev-parse", "HEAD"); got != beforeHead {
		t.Fatalf("switched-branch merge created a commit: %q", got)
	}
	runGit(t, target, "checkout", "-q", "main")
	runGit(t, target, "branch", "-D", "switched")

	// Bad sample: a detached HEAD is never merged into.
	runGit(t, target, "checkout", "-q", "--detach", base)
	_, err = agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir:        target,
		GroupID:        "G1",
		Mode:           "merge",
		ExpectedBranch: "main",
		HubGitURL:      hub.url,
		Token:          hub.token,
	})
	if !errors.Is(err, agentcli.ErrBranchMismatchForMerge) {
		t.Fatalf("detached merge err = %v, want ErrBranchMismatchForMerge", err)
	}
	runGit(t, target, "checkout", "-q", "main")

	// Positive sample: clean workspace on the expected branch merges safely.
	res, err := agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir:        target,
		GroupID:        "G1",
		Mode:           "merge",
		ExpectedBranch: "main",
		HubGitURL:      hub.url,
		Token:          hub.token,
	})
	if err != nil {
		t.Fatalf("clean merge: %v", err)
	}
	if res.Mode != "merge" || res.MergedHeadSHA == "" || res.MergedHeadSHA == beforeHead || res.MergedSHA != mergedSHA {
		t.Fatalf("merge result = %+v", res)
	}
	if got := runGit(t, target, "rev-parse", "HEAD"); got != res.MergedHeadSHA {
		t.Fatalf("HEAD = %q, want %q", got, res.MergedHeadSHA)
	}
	if got := readTestFile(t, filepath.Join(target, "merged.txt")); got != "merged\n" {
		t.Fatalf("merged file content = %q", got)
	}
	if got := runGit(t, target, "remote", "get-url", "origin"); got != "https://example.com/original/repo.git" {
		t.Fatalf("origin modified: %q", got)
	}
}
