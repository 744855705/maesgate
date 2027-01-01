package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

// installWatchCredential saves the Node Token plus optional node id for an
// already registered watch agent so node-bound commands can resolve it.
func installWatchCredential(t *testing.T, agentID, nodeID string) {
	t.Helper()
	store, err := newEnv(nil, nil).stateStore()
	if err != nil {
		t.Fatalf("stateStore: %v", err)
	}
	hub, err := store.GetHub("local")
	if err != nil {
		t.Fatalf("GetHub: %v", err)
	}
	identity, err := store.GetAgent(agentID)
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if err := newEnv(nil, nil).saveNodeToken(hub, identity, "tok-arch-mechanical"); err != nil {
		t.Fatalf("saveNodeToken: %v", err)
	}
	credential, err := store.LoadCredential(hub.HubID, agentID)
	if err != nil {
		t.Fatalf("LoadCredential: %v", err)
	}
	credential.NodeID = nodeID
	if _, err := store.SaveCredential(credential); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}
}

func TestWatchCoalesceBoundaries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"events":[]}`))
	}))
	defer srv.Close()
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-coalesce")

	// Out-of-range coalesce values are rejected with exit code 1 before any
	// network call.
	for _, bad := range []string{"31", "-1", "99"} {
		res := runCLI(t, "task", "watch", "--group", "G1", "--once", "--hub", "local", "--agent", archID, "--v3", "--coalesce", bad, "--timeout", "1")
		if res.code != 1 {
			t.Fatalf("--coalesce %s expected rc=1, got %d stdout=%s", bad, res.code, res.stdout)
		}
		if !strings.Contains(res.stderr, "coalesce") {
			t.Fatalf("--coalesce %s error must mention coalesce, got %s", bad, res.stderr)
		}
	}
	// Legal boundaries 0 and 30 pass argument validation; timeout (no events)
	// in v3 mode never wakes the architect.
	for _, good := range []string{"0", "30"} {
		res := runCLI(t, "task", "watch", "--group", "G1", "--once", "--hub", "local", "--agent", archID, "--v3", "--coalesce", good, "--timeout", "1")
		if strings.Contains(res.stderr, "coalesce") {
			t.Fatalf("--coalesce %s must be accepted, stderr=%s", good, res.stderr)
		}
		if res.code != 0 {
			t.Fatalf("v3 idle timeout must exit 0 with wakeup=false, got %d stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
		}
		payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
		if payload["wakeup"] != false {
			t.Fatalf("v3 idle timeout must not wake architect: %v", payload)
		}
	}
}

func TestWatchV3SemanticEventsWakeAndPreflightFiltered(t *testing.T) {
	const groupID = "G1"
	for _, eventType := range []string{
		"plan_batch_ready", "wave_ready_for_review", "architect_task_ready",
		"stage_verifying_ready", "stage_verify_escalated", "wave_exception",
		"wave_merge_escalated", "executor_question", "task_failed_escalated",
	} {
		t.Run(eventType, func(t *testing.T) {
			var mu sync.Mutex
			delivered := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/v3/groups/"+groupID+"/events" {
					http.NotFound(w, r)
					return
				}
				if strings.Contains(r.Header.Get("Accept"), "text/event-stream") || r.URL.Query().Get("stream") == "1" {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					mu.Lock()
					first := !delivered
					delivered = true
					mu.Unlock()
					if first {
						_, _ = fmt.Fprintf(w, "data: {\"group_seq\":7,\"group_id\":\"G1\",\"event_type\":%q,\"status\":\"x\"}\n\n", eventType)
					}
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"events":[]}`))
			}))
			defer srv.Close()
			archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
			res := runCLI(t, "task", "watch", "--group", groupID, "--once", "--hub", "local", "--agent", archID, "--v3", "--since-seq", "0", "--timeout", "3")
			if res.code != 0 {
				t.Fatalf("v3 watch event %s expected rc=0, got %d stdout=%s stderr=%s", eventType, res.code, res.stdout, res.stderr)
			}
			payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
			if payload["ok"] != true || payload["wakeup"] != true || payload["event_type"] != eventType {
				t.Fatalf("unexpected v3 wake payload for %s: %v", eventType, payload)
			}
			if payload["seq"] != float64(7) {
				t.Fatalf("v3 wake must carry group_seq: %v", payload)
			}
		})
	}
	t.Run("workspace_preflight_failed_filtered", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/v3/groups/G1/events" {
				http.NotFound(w, r)
				return
			}
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") || r.URL.Query().Get("stream") == "1" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, "data: {\"group_seq\":3,\"group_id\":\"G1\",\"event_type\":\"workspace_preflight_failed\"}\n\n")
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":true,"events":[{"group_seq":3,"group_id":"G1","event_type":"workspace_preflight_failed"}]}`)
		}))
		defer srv.Close()
		archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-filter")
		res := runCLI(t, "task", "watch", "--group", "G1", "--once", "--hub", "local", "--agent", archID, "--v3", "--since-seq", "0", "--timeout", "1")
		if res.code != 0 {
			t.Fatalf("filtered preflight event must not exit 125/1, got %d stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
		}
		payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
		if payload["wakeup"] != false {
			t.Fatalf("workspace_preflight_failed must NOT wake architect: %v", payload)
		}
	})
}

func TestWatchV3ReconnectGrace(t *testing.T) {
	t.Run("within_grace_reconnects_and_wakes", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"temporary"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"events":[{"group_seq":9,"group_id":"G1","event_type":"plan_batch_ready"}]}`))
		}))
		defer srv.Close()
		archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-grace")
		res := runCLI(t, "task", "watch", "--group", "G1", "--once", "--hub", "local", "--agent", archID, "--v3", "--reconnect-grace", "5", "--timeout", "5")
		if res.code != 0 {
			t.Fatalf("transient disconnect within grace must reconnect and wake, got rc=%d stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
		}
		payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
		if payload["wakeup"] != true || payload["event_type"] != "plan_batch_ready" {
			t.Fatalf("expected plan_batch_ready wake after reconnect, got %v", payload)
		}
	})
	t.Run("beyond_grace_exits_125", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"down"}`))
		}))
		defer srv.Close()
		archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-down")
		res := runCLI(t, "task", "watch", "--group", "G1", "--once", "--hub", "local", "--agent", archID, "--v3", "--reconnect-grace", "1", "--timeout", "10")
		if res.code != watchExitUnreachable {
			t.Fatalf("persistent disconnect beyond grace must exit %d, got %d stdout=%s stderr=%s", watchExitUnreachable, res.code, res.stdout, res.stderr)
		}
		payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
		if payload["status"] != "server_unreachable" {
			t.Fatalf("unexpected unreachable payload: %v", payload)
		}
	})
}

func TestWatchV3CoalesceAggregatesAndBoundsBundle(t *testing.T) {
	huge := strings.Repeat("core/internal/very/long/path/file.go:123 mismatch\n", 2000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/v3/groups/G1/events" {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") || r.URL.Query().Get("stream") == "1" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "events": []map[string]any{
			{"group_seq": 1, "group_id": "G1", "task_id": "G1-T01", "event_type": "plan_batch_ready", "payload_json": huge},
			{"group_seq": 2, "group_id": "G1", "task_id": "G1-T02", "event_type": "executor_question", "payload_json": huge},
		}})
	}))
	defer srv.Close()
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-coal")
	res := runCLI(t, "task", "watch", "--group", "G1", "--once", "--hub", "local", "--agent", archID, "--v3", "--coalesce", "1", "--timeout", "5")
	if res.code != 0 {
		t.Fatalf("coalesced watch expected rc=0, got %d stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
	}
	if len(strings.TrimSpace(res.stdout)) > watchCoalesceMaxBytes {
		// The printed wrapper adds a small fixed envelope on top of the 32KB bundle.
		payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
		bundle, _ := payload["review_bundle"].(map[string]any)
		if bundle == nil {
			t.Fatalf("coalesced output missing review_bundle: %s", res.stdout)
		}
		if bytes, _ := bundle["bytes"].(float64); int(bytes) > watchCoalesceMaxBytes {
			t.Fatalf("review_bundle bytes %v exceeds hard limit %d", bytes, watchCoalesceMaxBytes)
		}
	}
	payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
	if payload["wakeup"] != true || payload["count"] != float64(2) {
		t.Fatalf("coalesce must aggregate both events: %v", payload)
	}
	bundle, _ := payload["review_bundle"].(map[string]any)
	if bundle == nil {
		t.Fatalf("missing review_bundle: %v", payload)
	}
	if truncated, _ := bundle["truncated"].(bool); !truncated {
		t.Fatalf("oversized coalesce payload must truncate: %v", bundle)
	}
	if bytes, _ := bundle["bytes"].(float64); int(bytes) > watchCoalesceMaxBytes {
		t.Fatalf("review_bundle bytes %v exceeds hard limit", bytes)
	}
	pointers, _ := bundle["pointers"].([]any)
	if len(pointers) == 0 {
		t.Fatalf("truncated bundle must keep path:line pointers: %v", bundle)
	}
}

func TestTaskReviewBundleHardByteLimit(t *testing.T) {
	hugeDiff := strings.Repeat("pkg/very/long/module/file.go:12 broken reference in review log\n", 4000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tasks/G1-T01/detail":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":        true,
				"task":      map[string]any{"task_id": "G1-T01", "group_id": "G1", "title": "t", "purpose": "p", "goal": "g"},
				"group":     map[string]any{"group_id": "G1"},
				"git_diff":  map[string]any{"diff_stat": hugeDiff, "files_changed": 12},
				"events":    []map[string]any{{"seq": 1, "task_id": "G1-T01", "event_type": "task_claimed", "status": "planning"}},
				"approvals": []map[string]any{{"plan_json": `{"files":["core/a.go","core/b.go"]}`}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-bundle")
	res := runCLI(t, "task", "review-bundle", "G1-T01", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("review-bundle expected rc=0, got %d stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
	}
	payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
	if payload["ok"] != true || payload["truncated"] != true {
		t.Fatalf("oversized review bundle must truncate: %v", payload)
	}
	if bytes, _ := payload["bytes"].(float64); int(bytes) > mechanicalReviewBundleMaxBytes {
		t.Fatalf("review_bundle bytes %v exceeds hard limit %d", bytes, mechanicalReviewBundleMaxBytes)
	}
	bundle, _ := payload["review_bundle"].(map[string]any)
	if bundle == nil {
		t.Fatalf("missing review_bundle: %v", payload)
	}
	if bytes, _ := bundle["bytes"].(float64); int(bytes) > mechanicalReviewBundleMaxBytes {
		t.Fatalf("bundle bytes %v exceeds limit", bytes)
	}
	pointers, _ := bundle["pointers"].([]any)
	if len(pointers) == 0 {
		t.Fatalf("truncated bundle must keep path:line pointers")
	}
	files, _ := bundle["files"].([]any)
	if len(files) == 0 {
		t.Fatalf("review bundle must include proposed files: %v", bundle)
	}
	// --max-bytes above the hard ceiling is rejected with rc=1.
	bad := runCLI(t, "task", "review-bundle", "G1-T01", "--hub", "local", "--agent", archID, "--max-bytes", "40000")
	if bad.code != 1 || !strings.Contains(bad.stderr, "max-bytes") {
		t.Fatalf("--max-bytes above hard limit must be rejected, rc=%d stderr=%s", bad.code, bad.stderr)
	}
}

func TestApplyMergedRejectsDirtyWorktree(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "dirty-workspace")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Repo Test", "GIT_AUTHOR_EMAIL=repo@example.com",
			"GIT_COMMITTER_NAME=Repo Test", "GIT_COMMITTER_EMAIL=repo@example.com",
			"GIT_TERMINAL_PROMPT=0",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := agentcli.ApplyMergedLocal(context.Background(), agentcli.ApplyMergedOptions{
		RepoDir: repo, GroupID: "G1", Mode: "merge", ExpectedBranch: "main",
	})
	if !errors.Is(err, agentcli.ErrDirtyWorktreeForMerge) {
		t.Fatalf("apply-merged --mode merge on dirty worktree = %v, want ErrDirtyWorktreeForMerge", err)
	}
	if !strings.Contains(err.Error(), "fetch-only") {
		t.Fatalf("dirty merge rejection must suggest --mode fetch-only: %v", err)
	}
}

func TestGitCleanupGroupAcksPendingJob(t *testing.T) {
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	var mu sync.Mutex
	var ackBody map[string]any
	acked := false
	jobSig := "sig-clean-mechanical"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/v3/cleanup-jobs":
			_, _ = fmt.Fprintf(w, `{"ok":true,"jobs":[{"group_id":"G1","node_id":"node-1","signature":%q,"status":"pending"}]}`, jobSig)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/v3/cleanup-jobs/G1/ack":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			ackBody = body
			acked = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"group_id":"G1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-cleanup")
	repo := filepath.Join(t.TempDir(), "cleanup-ws")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Repo Test", "GIT_AUTHOR_EMAIL=repo@example.com",
			"GIT_COMMITTER_NAME=Repo Test", "GIT_COMMITTER_EMAIL=repo@example.com",
			"GIT_TERMINAL_PROMPT=0",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	base := strings.TrimSpace(runGitOutput(t, repo, "rev-parse", "HEAD"))
	wtPath, err := agentcli.GroupTaskWorktreePath(repo, "G1", "T1")
	if err != nil {
		t.Fatal(err)
	}
	if err := agentcli.CreateGroupWorktree(context.Background(), repo, "maesgate/G1/task/T1", wtPath, base); err != nil {
		t.Fatalf("CreateGroupWorktree: %v", err)
	}
	res := runCLI(t, "git", "cleanup-group", "G1", "--hub", "local", "--agent", archID, "--dir", repo)
	if res.code != 0 {
		t.Fatalf("cleanup-group expected rc=0, got %d stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
	}
	payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
	if payload["acked"] != true {
		t.Fatalf("cleanup must ACK the pending job: %v", payload)
	}
	if _, statErr := os.Stat(filepath.Join(repo, ".worktrees", "G1")); !os.IsNotExist(statErr) {
		t.Fatalf("group worktree root must be removed after cleanup: stat err=%v", statErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if !acked || ackBody["node_id"] != "node-1" {
		t.Fatalf("cleanup ACK missing or wrong node binding: acked=%v body=%v", acked, ackBody)
	}
}

// runGitOutput runs a git command inside dir and returns its stdout.
func runGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

func TestProcessPendingCleanupJobsOfflineQueue(t *testing.T) {
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	const nodeID = "node-offline-1"
	jobSig := "sig-offline-cleanup"
	var mu sync.Mutex
	pending := true
	acks := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/v3/cleanup-jobs":
			if r.URL.Query().Get("node_id") != nodeID || r.URL.Query().Get("status") != "pending" {
				t.Errorf("cleanup list must filter node_id=%s status=pending, got %s", nodeID, r.URL.RawQuery)
			}
			mu.Lock()
			still := pending
			mu.Unlock()
			if !still {
				_, _ = w.Write([]byte(`{"ok":true,"jobs":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"ok":true,"jobs":[{"group_id":"G1","node_id":%q,"signature":%q,"status":"pending"}]}`, nodeID, jobSig)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/v3/cleanup-jobs/G1/ack":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			pending = false
			acks++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"group_id":"G1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-offline")
	installWatchCredential(t, archID, nodeID)
	target, err := newEnv(nil, nil).resolveTarget("local", archID, true)
	if err != nil {
		t.Fatalf("resolveTarget: %v", err)
	}
	repo := filepath.Join(t.TempDir(), "offline-ws")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Repo Test", "GIT_AUTHOR_EMAIL=repo@example.com",
			"GIT_COMMITTER_NAME=Repo Test", "GIT_COMMITTER_EMAIL=repo@example.com",
			"GIT_TERMINAL_PROMPT=0",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	base := strings.TrimSpace(runGitOutput(t, repo, "rev-parse", "HEAD"))
	wtPath, err := agentcli.GroupTaskWorktreePath(repo, "G1", "T1")
	if err != nil {
		t.Fatal(err)
	}
	if err := agentcli.CreateGroupWorktree(context.Background(), repo, "maesgate/G1/task/T1", wtPath, base); err != nil {
		t.Fatalf("CreateGroupWorktree: %v", err)
	}
	ackedCount, err := ProcessPendingCleanupJobs(context.Background(), target, []string{repo})
	if err != nil {
		t.Fatalf("ProcessPendingCleanupJobs: %v", err)
	}
	if ackedCount != 1 {
		t.Fatalf("acked cleanup jobs = %d, want 1", ackedCount)
	}
	if _, statErr := os.Stat(filepath.Join(repo, ".worktrees", "G1")); !os.IsNotExist(statErr) {
		t.Fatalf("offline group worktree root must be removed: stat err=%v", statErr)
	}
	mu.Lock()
	if acks != 1 {
		mu.Unlock()
		t.Fatalf("cleanup ACK count = %d, want 1", acks)
	}
	mu.Unlock()
	// A second sweep on an already-clean node must be a no-op.
	again, err := ProcessPendingCleanupJobs(context.Background(), target, []string{repo})
	if err != nil || again != 0 {
		t.Fatalf("second cleanup sweep = (%d, %v), want (0, nil)", again, err)
	}
}
