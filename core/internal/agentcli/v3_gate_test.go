package agentcli_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

// gateTestRepo extends setupWorkspaceRepo with two tracked files so the plan
// and verify gate tests start from a stable base commit.
func gateTestRepo(t *testing.T, name string) (repo, base string) {
	t.Helper()
	repo, _ = setupWorkspaceRepo(t, name)
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n", 0o644)
	writeTestFile(t, filepath.Join(repo, "docs", "guide.md"), "# guide\n", 0o644)
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "feat: add tracked files")
	return repo, runGit(t, repo, "rev-parse", "HEAD")
}

func TestV3GateValidatePlanSubmissionLocal(t *testing.T) {
	isolateGitEnv(t)
	repo, _ := gateTestRepo(t, "plan-gate")

	// Positive samples: clean repository-relative paths with verify commands,
	// and a docs_only plan that only proposes documentation files.
	if err := agentcli.ValidatePlanSubmissionLocal(repo, []string{"app.go", "./docs/guide.md"}, []string{"go test ./..."}, false); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
	if err := agentcli.ValidatePlanSubmissionLocal(repo, []string{"docs/guide.md", "README.md"}, nil, true); err != nil {
		t.Fatalf("valid docs_only plan rejected: %v", err)
	}

	// Symlink escaping the repository root: docs/escape.md -> outside file.
	outside := filepath.Join(t.TempDir(), "outside.md")
	writeTestFile(t, outside, "secret\n", 0o600)
	if err := os.Symlink(outside, filepath.Join(repo, "docs", "escape.md")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	badCases := []struct {
		name     string
		files    []string
		commands []string
		docsOnly bool
	}{
		{"empty path", []string{""}, []string{"go test ./..."}, false},
		{"absolute path", []string{"/etc/passwd"}, []string{"go test ./..."}, false},
		{"traversal", []string{"../outside.go"}, []string{"go test ./..."}, false},
		{"nested traversal", []string{"docs/../../outside.go"}, []string{"go test ./..."}, false},
		{"sensitive env", []string{".env.local"}, []string{"go test ./..."}, false},
		{"sensitive key", []string{"certs/server.pem"}, []string{"go test ./..."}, false},
		{"sensitive worktree dir", []string{".worktrees/G1/x.go"}, []string{"go test ./..."}, false},
		{"symlink escape", []string{"docs/escape.md"}, []string{"go test ./..."}, false},
		{"docs only with code", []string{"app.go"}, nil, true},
		{"non docs without commands", []string{"app.go"}, []string{"  "}, false},
		{"directory path", []string{"docs/"}, []string{"go test ./..."}, false},
	}
	for _, tc := range badCases {
		err := agentcli.ValidatePlanSubmissionLocal(repo, tc.files, tc.commands, tc.docsOnly)
		if err == nil {
			t.Fatalf("%s: expected rejection for %v", tc.name, tc.files)
		}
		if !errors.Is(err, agentcli.ErrV3PlanRejected) {
			t.Fatalf("%s: err = %v, want ErrV3PlanRejected", tc.name, err)
		}
	}
}

func TestV3GateLocalVerifyScopeAndCommit(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, base := gateTestRepo(t, "verify-scope")
	headBefore := runGit(t, repo, "rev-parse", "HEAD")

	// Bad sample: a tracked change outside approved_scope is rejected locally
	// without creating any commit.
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nfunc Hello() string { return \"hi\" }\n", 0o644)
	res, err := agentcli.RunLocalVerifyGate(ctx, agentcli.VerifyGateOptions{
		RepoDir:       repo,
		BaseSHA:       base,
		ApprovedScope: []string{"docs/guide.md"},
		Commands:      []string{"git --version"},
		GroupID:       "G1",
		TaskID:        "G1-T1",
		ApprovalID:    "apr-1",
	})
	if !errors.Is(err, agentcli.ErrV3GateScopeExceeded) || !errors.Is(err, agentcli.ErrV3GateRejected) {
		t.Fatalf("out-of-scope change err = %v, want ErrV3GateScopeExceeded/ErrV3GateRejected", err)
	}
	if !res.ScopeExceeded || len(res.OutOfScopeFiles) != 1 || res.OutOfScopeFiles[0] != "app.go" {
		t.Fatalf("scope result = %+v", res)
	}
	if got := runGit(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("rejected submission created a commit: %s", got)
	}

	// Bad sample: an untracked file outside approved_scope is caught too.
	writeTestFile(t, filepath.Join(repo, "stray.txt"), "stray\n", 0o644)
	res, err = agentcli.RunLocalVerifyGate(ctx, agentcli.VerifyGateOptions{
		RepoDir:       repo,
		BaseSHA:       base,
		ApprovedScope: []string{"app.go"},
		Commands:      []string{"git --version"},
	})
	if !errors.Is(err, agentcli.ErrV3GateScopeExceeded) || !res.ScopeExceeded {
		t.Fatalf("untracked out-of-scope err = %v res = %+v", err, res)
	}
	if len(res.OutOfScopeFiles) != 1 || res.OutOfScopeFiles[0] != "stray.txt" {
		t.Fatalf("untracked out-of-scope files = %v", res.OutOfScopeFiles)
	}
	if err := os.Remove(filepath.Join(repo, "stray.txt")); err != nil {
		t.Fatalf("remove stray: %v", err)
	}

	// Positive sample: an in-scope change passes and produces a canonical commit
	// with the MaesGate trailers.
	res, err = agentcli.RunLocalVerifyGate(ctx, agentcli.VerifyGateOptions{
		RepoDir:       repo,
		BaseSHA:       base,
		ApprovedScope: []string{"app.go"},
		Commands:      []string{"git --version"},
		GroupID:       "G1",
		TaskID:        "G1-T1",
		ApprovalID:    "apr-1",
	})
	if err != nil {
		t.Fatalf("in-scope verify gate: %v", err)
	}
	if res.ScopeExceeded || res.CommitSHA == "" || res.CommitSHA == headBefore {
		t.Fatalf("verify result = %+v", res)
	}
	if got := runGit(t, repo, "rev-parse", "HEAD"); got != res.CommitSHA {
		t.Fatalf("CommitSHA = %q, HEAD = %q", res.CommitSHA, got)
	}
	if len(res.ChangedFiles) != 1 || res.ChangedFiles[0] != "app.go" {
		t.Fatalf("changed files = %v", res.ChangedFiles)
	}
	message := runGit(t, repo, "log", "-1", "--pretty=%B")
	for _, want := range []string{"feat(G1-T1): submit verified changes", "MaesGate-Group: G1", "MaesGate-Task: G1-T1", "MaesGate-Approval: apr-1"} {
		if !strings.Contains(message, want) {
			t.Fatalf("commit message missing %q:\n%s", want, message)
		}
	}
}

func TestV3GateRepairForbidsTestFiles(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, base := gateTestRepo(t, "verify-repair")
	headBefore := runGit(t, repo, "rev-parse", "HEAD")

	// Bad samples: --repair must never touch test files or test/build config,
	// even when they appear inside approved_scope.
	for _, target := range []string{"app_test.go", "Makefile"} {
		writeTestFile(t, filepath.Join(repo, target), "# forbidden in repair mode\n", 0o644)
		res, err := agentcli.RunLocalVerifyGate(ctx, agentcli.VerifyGateOptions{
			RepoDir:             repo,
			BaseSHA:             base,
			ApprovedScope:       []string{"app.go", "app_test.go", "Makefile"},
			StageVerifyCommands: []string{"git --version"},
			RepairMode:          true,
			GroupID:             "G1",
			TaskID:              "G1-T1",
			StageID:             "S1",
			Attempt:             1,
		})
		if !errors.Is(err, agentcli.ErrV3GateScopeExceeded) || !res.ScopeExceeded {
			t.Fatalf("repair touching %s err = %v res = %+v", target, err, res)
		}
		if len(res.OutOfScopeFiles) != 1 || res.OutOfScopeFiles[0] != target {
			t.Fatalf("repair out-of-scope for %s = %v", target, res.OutOfScopeFiles)
		}
		if err := os.Remove(filepath.Join(repo, target)); err != nil {
			t.Fatalf("remove %s: %v", target, err)
		}
	}
	if got := runGit(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("rejected repair created a commit: %s", got)
	}

	// Positive sample: a non-test business file passes with the repair template.
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nfunc Fixed() {}\n", 0o644)
	res, err := agentcli.RunLocalVerifyGate(ctx, agentcli.VerifyGateOptions{
		RepoDir:             repo,
		BaseSHA:             base,
		ApprovedScope:       []string{"app.go"},
		StageVerifyCommands: []string{"git --version"},
		RepairMode:          true,
		GroupID:             "G1",
		TaskID:              "G1-T1",
		StageID:             "S1",
		Attempt:             2,
		ApprovalID:          "repair-2",
	})
	if err != nil {
		t.Fatalf("repair verify gate: %v", err)
	}
	if res.CommitSHA == "" || res.CommitSHA == headBefore {
		t.Fatalf("repair commit = %+v", res)
	}
	message := runGit(t, repo, "log", "-1", "--pretty=%B")
	for _, want := range []string{"fix(S1): repair attempt 2", "MaesGate-Approval: repair-2"} {
		if !strings.Contains(message, want) {
			t.Fatalf("repair commit message missing %q:\n%s", want, message)
		}
	}
}

func TestV3GateCommandFailureTail(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, base := gateTestRepo(t, "verify-commands")
	headBefore := runGit(t, repo, "rev-parse", "HEAD")
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nvar Ready = true\n", 0o644)

	noisy := `for i in $(seq 1 2000); do echo "noise-line-$i"; done; echo tail-marker; exit 9`
	res, err := agentcli.RunLocalVerifyGate(ctx, agentcli.VerifyGateOptions{
		RepoDir:       repo,
		BaseSHA:       base,
		ApprovedScope: []string{"app.go"},
		Commands:      []string{"git --version", noisy, "git --version"},
	})
	if !errors.Is(err, agentcli.ErrV3GateRejected) {
		t.Fatalf("failing command err = %v, want ErrV3GateRejected", err)
	}
	if res.FailedCommand != noisy {
		t.Fatalf("FailedCommand = %q, want %q", res.FailedCommand, noisy)
	}
	if !strings.Contains(res.CommandLogTail, "tail-marker") {
		t.Fatalf("tail log missing marker: %q", res.CommandLogTail)
	}
	if strings.Contains(res.CommandLogTail, "noise-line-1\n") {
		t.Fatalf("tail log was not truncated: %d bytes", len(res.CommandLogTail))
	}
	if len(res.CommandLogTail) > 8*1024+len("...[truncated]\n") {
		t.Fatalf("tail log too large: %d bytes", len(res.CommandLogTail))
	}
	if res.CommitSHA != "" {
		t.Fatalf("rejected submission reported a commit: %q", res.CommitSHA)
	}
	if got := runGit(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("failed verify created a commit: %s", got)
	}
}

func TestV3GateArchitectFinishSafety(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, base := gateTestRepo(t, "architect-finish")
	headBefore := runGit(t, repo, "rev-parse", "HEAD")

	badSamples := []struct {
		name  string
		file  string
		write func() error
		check func(agentcli.ArchitectFinishResult) bool
	}{
		{
			name: "credential",
			file: "config.yaml",
			write: func() error {
				writeTestFile(t, filepath.Join(repo, "config.yaml"), "aws_access_key: AKIAIOSFODNN7EXAMPLE\n", 0o644)
				return nil
			},
			check: func(r agentcli.ArchitectFinishResult) bool {
				return len(r.CredentialFiles) == 1 && r.CredentialFiles[0] == "config.yaml"
			},
		},
		{
			name: "large file",
			file: "big.bin",
			write: func() error {
				return os.WriteFile(filepath.Join(repo, "big.bin"), make([]byte, 5*1024*1024+1), 0o644)
			},
			check: func(r agentcli.ArchitectFinishResult) bool {
				return len(r.LargeFiles) == 1 && r.LargeFiles[0] == "big.bin"
			},
		},
		{
			name: "conflict markers",
			file: "merge.txt",
			write: func() error {
				writeTestFile(t, filepath.Join(repo, "merge.txt"), "left\n<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> feature\n", 0o644)
				return nil
			},
			check: func(r agentcli.ArchitectFinishResult) bool {
				return len(r.ConflictMarkerFiles) == 1 && r.ConflictMarkerFiles[0] == "merge.txt"
			},
		},
		{
			name: "sensitive path",
			file: ".env",
			write: func() error {
				writeTestFile(t, filepath.Join(repo, ".env"), "TOKEN=1\n", 0o644)
				return nil
			},
			check: func(r agentcli.ArchitectFinishResult) bool {
				return len(r.SensitiveFiles) == 1 && r.SensitiveFiles[0] == ".env"
			},
		},
	}
	for _, tc := range badSamples {
		if err := tc.write(); err != nil {
			t.Fatalf("%s prepare: %v", tc.name, err)
		}
		res, err := agentcli.RunArchitectFinishLocal(ctx, agentcli.ArchitectFinishOptions{
			RepoDir: repo,
			BaseSHA: base,
			Summary: "add docs",
			GroupID: "G1",
			TaskID:  "G1-T2",
		})
		if !errors.Is(err, agentcli.ErrV3GateRejected) {
			t.Fatalf("%s: err = %v, want ErrV3GateRejected", tc.name, err)
		}
		if !tc.check(res) {
			t.Fatalf("%s: findings = %+v", tc.name, res)
		}
		if got := runGit(t, repo, "rev-parse", "HEAD"); got != headBefore {
			t.Fatalf("%s: rejected finish created a commit: %s", tc.name, got)
		}
		if err := os.Remove(filepath.Join(repo, tc.file)); err != nil {
			t.Fatalf("%s cleanup: %v", tc.name, err)
		}
	}

	// A Markdown setext heading (bare ======= line) must not be mistaken for a
	// conflict marker.
	writeTestFile(t, filepath.Join(repo, "docs", "guide.md"), "# guide\n\n=======\n", 0o644)
	res, err := agentcli.RunArchitectFinishLocal(ctx, agentcli.ArchitectFinishOptions{
		RepoDir: repo,
		BaseSHA: base,
		Summary: "update guide",
		GroupID: "G1",
		TaskID:  "G1-T2",
	})
	if err != nil {
		t.Fatalf("setext heading false positive: %v", err)
	}
	if len(res.ConflictMarkerFiles) != 0 {
		t.Fatalf("setext heading flagged as conflict marker: %v", res.ConflictMarkerFiles)
	}
	if res.CommitSHA == "" || res.CommitSHA == headBefore {
		t.Fatalf("architect commit = %+v", res)
	}
	if len(res.ChangedFiles) != 1 || res.ChangedFiles[0] != "docs/guide.md" {
		t.Fatalf("architect changed files = %v", res.ChangedFiles)
	}
	message := runGit(t, repo, "log", "-1", "--pretty=%B")
	for _, want := range []string{"chore(G1-T2): update guide", "MaesGate-Group: G1", "MaesGate-Task: G1-T2"} {
		if !strings.Contains(message, want) {
			t.Fatalf("architect commit message missing %q:\n%s", want, message)
		}
	}
}

func TestV3GatePushHeadersV3(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, base := gateTestRepo(t, "verify-push")

	var mu sync.Mutex
	var seen []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer server.Close()
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	secretToken := "mgn_gate-secret-token"
	secretCredential := "cred_gate-secret"
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nvar Pushed = true\n", 0o644)

	res, err := agentcli.RunLocalVerifyGate(ctx, agentcli.VerifyGateOptions{
		RepoDir:       repo,
		BaseSHA:       base,
		ApprovedScope: []string{"app.go"},
		Commands:      []string{"git --version"},
		GroupID:       "G1",
		TaskID:        "G1-T1",
		ApprovalID:    "apr-push",
		CredentialID:  secretCredential,
		SessionID:     "session-1",
		LeaseEpoch:    7,
		HubGitURL:     server.URL + "/git/G1.git",
		Token:         secretToken,
	})
	if err == nil {
		t.Fatal("push to rejecting server must fail")
	}
	if res.CommitSHA == "" {
		t.Fatalf("local commit should still be reported: %+v", res)
	}
	if res.PushedRef != "" {
		t.Fatalf("PushedRef should stay empty on failure: %q", res.PushedRef)
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), secretCredential) {
		t.Fatalf("push error leaked a secret: %v", err)
	}
	mu.Lock()
	var headers http.Header
	if len(seen) > 0 {
		headers = seen[0]
	}
	requests := len(seen)
	mu.Unlock()
	if requests == 0 {
		t.Fatal("git push did not contact the HTTP server")
	}
	checks := map[string]string{
		"Authorization":            "Bearer " + secretToken,
		"X-Maesgate-Group-Id":      "G1",
		"X-Maesgate-Task-Id":       "G1-T1",
		"X-Maesgate-Credential-Id": secretCredential,
		"X-Maesgate-Session-Id":    "session-1",
		"X-Maesgate-Lease-Epoch":   "7",
		"X-Maesgate-V3-Mode":       "task",
	}
	for name, want := range checks {
		if got := headers.Get(name); got != want {
			t.Fatalf("request header %s = %q, want %q", name, got, want)
		}
	}
	if treeContains(t, filepath.Join(repo, ".git"), secretToken) || treeContains(t, filepath.Join(repo, ".git"), secretCredential) {
		t.Fatal("push secrets must never be persisted inside .git")
	}
	if got := runGit(t, repo, "remote", "get-url", "origin"); got != "https://example.com/original/repo.git" {
		t.Fatalf("origin changed after push: %q", got)
	}

	// Bad samples: invalid v3 headers are rejected before any git process runs.
	badHeaders := []agentcli.PushHeaders{
		{CredentialID: "cred\r\nX-Injected: 1"},
		{SessionID: "session\x00"},
		{LeaseEpoch: -1},
		{V3Mode: "ta\nsk"},
	}
	mu.Lock()
	before := len(seen)
	mu.Unlock()
	for _, bad := range badHeaders {
		err := agentcli.PushExplicitRefWithHeaders(ctx, repo, server.URL+"/git/G1.git", secretToken, "HEAD", "refs/heads/maesgate/G1/task/G1-T1", bad)
		if !errors.Is(err, agentcli.ErrInvalidPushHeader) {
			t.Fatalf("bad headers %+v = %v, want ErrInvalidPushHeader", bad, err)
		}
	}
	mu.Lock()
	after := len(seen)
	mu.Unlock()
	if after != before {
		t.Fatalf("invalid headers reached the remote: %d -> %d requests", before, after)
	}
}
