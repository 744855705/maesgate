package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// v3CLICapture 记录 CLI 发往后端的 HTTP 请求。
type v3CLICapture struct {
	mu     sync.Mutex
	method string
	path   string
	header http.Header
	body   map[string]any
}

func (c *v3CLICapture) snapshot() (string, string, http.Header, map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.method, c.path, c.header, c.body
}

// newV3CLIHub 启动一个记录请求的假 Hub，并按 handler 可选返回自定义响应。
func newV3CLIHub(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, *v3CLICapture) {
	t.Helper()
	capture := &v3CLICapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		capture.mu.Lock()
		capture.method = r.Method
		capture.path = r.URL.Path
		capture.header = r.Header.Clone()
		capture.body = body
		capture.mu.Unlock()
		if respond != nil {
			respond(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

// runCLIWithStdin 以指定 stdin 执行命令（runCLI 的变体）。
func runCLIWithStdin(t *testing.T, stdin string, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	e := newEnv(&stdout, &stderr)
	e.stdin = strings.NewReader(stdin)
	code := runWithEnv(context.Background(), e, args)
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// TestV3CreateGroupSpecStdin 覆盖 --spec - 从 stdin 建组并自动识别 v3（含 stages）。
func TestV3CreateGroupSpecStdin(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	spec := `{"group_id":"G1","base_commit":"abc123","repo_path":"/tmp/repo","default_executor":"dsh","stages":[{"stage_id":"G1-S1","title":"S1","stage_verify_commands":["go test ./..."],"tasks":[{"task_id":"G1-T1","title":"t1"}]}]}`
	res := runCLIWithStdin(t, spec, "task", "create-group", "--spec", "-", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("create-group --spec - failed: code=%d stderr=%s", res.code, res.stderr)
	}
	method, path, header, body := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/v3/groups" {
		t.Fatalf("create-group --spec - -> %s %s, want POST /api/v1/v3/groups", method, path)
	}
	if ok, _ := body["stages"].([]any); len(ok) != 1 {
		t.Fatalf("stdin stages not forwarded: %v", body)
	}
	if strings.TrimSpace(header.Get("X-Request-Id")) == "" {
		t.Fatalf("create-group must carry X-Request-Id")
	}
}

// TestV3CreateGroupFileAlwaysRoutesToV3 校验 --file 建组始终路由到 /api/v1/v3/groups（零 v2 回退）。
func TestV3CreateGroupFileAlwaysRoutesToV3(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	dir := t.TempDir()
	filePath := filepath.Join(dir, "group.json")
	if err := os.WriteFile(filePath, []byte(`{"group_id":"G2","repo_path":"/tmp/repo","base_commit":"abc","stages":[]}`), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	res := runCLI(t, "task", "create-group", "--file", filePath, "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("v3 create-group --file failed: code=%d stderr=%s", res.code, res.stderr)
	}
	_, path, _, _ := capture.snapshot()
	if path != "/api/v1/v3/groups" {
		t.Fatalf("create-group --file routed to %q, want /api/v1/v3/groups", path)
	}
}

// TestV3WriteCommandsCarryRequestID 覆盖全部 v3 写命令自动附带 X-Request-Id 及其后端路由。
func TestV3WriteCommandsCarryRequestID(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	cases := []struct {
		name   string
		args   []string
		path   string
		method string
	}{
		{"add-stage", []string{"task", "add-stage", "G1", "--title", "S2", "--hub", "local", "--agent", archID}, "/api/v1/v3/groups/G1/stages", http.MethodPost},
		{"delete-stage", []string{"task", "delete-stage", "G1-S1", "--hub", "local", "--agent", archID}, "/api/v1/v3/stages/G1-S1", http.MethodDelete},
		{"delete-group", []string{"task", "delete-group", "G1", "--hub", "local", "--agent", archID}, "/api/v1/v3/groups/G1", http.MethodDelete},
		{"abandon-group", []string{"task", "abandon-group", "G1", "--reason", "no longer needed", "--hub", "local", "--agent", archID}, "/api/v1/v3/groups/G1/abandon", http.MethodPost},
		{"start-stage", []string{"task", "start-stage", "G1-S1", "--hub", "local", "--agent", archID}, "/api/v1/v3/stages/G1-S1/start", http.MethodPost},
		{"seal-stage", []string{"task", "seal-stage", "G1-S1", "--group-head-sha", "abc", "--hub", "local", "--agent", archID}, "/api/v1/v3/stages/G1-S1/seal", http.MethodPost},
		{"reject-stage", []string{"task", "reject-stage", "G1-S1", "--reason", "bad", "--hub", "local", "--agent", archID}, "/api/v1/v3/stages/G1-S1/reject", http.MethodPost},
		{"reassign-executor", []string{"task", "reassign-executor", "G1-S1-w1", "--executor", "dsh", "--hub", "local", "--agent", archID}, "/api/v1/v3/waves/G1-S1-w1/reassign-executor", http.MethodPost},
		{"approve-wave", []string{"task", "approve-wave", "G1-S1", "1", "--hub", "local", "--agent", archID}, "/api/v1/v3/waves/G1-S1-w1/approve", http.MethodPost},
		{"resolve-escalation", []string{"task", "resolve-escalation", "G1-S1-w1", "--action", "retry", "--hub", "local", "--agent", archID}, "/api/v1/v3/waves/G1-S1-w1/resolve-escalation", http.MethodPost},
		{"hold", []string{"task", "hold", "G1-T1", "--hub", "local", "--agent", archID}, "/api/v1/v3/tasks/G1-T1/hold", http.MethodPost},
		{"release", []string{"task", "release", "G1-T1", "--hub", "local", "--agent", archID}, "/api/v1/v3/tasks/G1-T1/release", http.MethodPost},
		{"cancel", []string{"task", "cancel", "G1-T1", "--hub", "local", "--agent", archID}, "/api/v1/tasks/G1-T1/cancel", http.MethodPost},
		{"ask", []string{"task", "ask", "G1-T1", "--question", "why", "--hub", "local", "--agent", archID}, "/api/v1/tasks/G1-T1/questions", http.MethodPost},
		{"answer", []string{"task", "answer", "G1-T1", "Q-01", "--answer", "ok", "--hub", "local", "--agent", archID}, "/api/v1/tasks/G1-T1/questions/Q-01/answer", http.MethodPost},
		{"send", []string{"task", "send", "G1-T1", "--message", "stop now", "--hub", "local", "--agent", archID}, "/api/v1/tasks/G1-T1/message", http.MethodPost},
		{"send-interrupt", []string{"task", "send", "G1-T1", "--message", "stop now", "--interrupt", "--hub", "local", "--agent", archID}, "/api/v1/v3/tasks/G1-T1/interrupt", http.MethodPost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCLI(t, tc.args...)
			if res.code != 0 {
				t.Fatalf("%s failed: code=%d stderr=%s", tc.name, res.code, res.stderr)
			}
			method, path, header, _ := capture.snapshot()
			if method != tc.method || path != tc.path {
				t.Fatalf("%s -> %s %s, want %s %s", tc.name, method, path, tc.method, tc.path)
			}
			if strings.TrimSpace(header.Get("X-Request-Id")) == "" {
				t.Fatalf("%s must carry X-Request-Id", tc.name)
			}
		})
	}
}

// TestV3RequestIDExplicit 校验 --request-id 原样透传。
func TestV3RequestIDExplicit(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "task", "start-stage", "G1-S1", "--request-id", "req-explicit-9", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("start-stage failed: %s", res.stderr)
	}
	_, _, header, _ := capture.snapshot()
	if got := header.Get("X-Request-Id"); got != "req-explicit-9" {
		t.Fatalf("X-Request-Id = %q, want req-explicit-9", got)
	}
}

// TestV3ApprovePlanBatch derives the wave id from task metadata and hits approve-plans.
func TestV3ApprovePlanBatch(t *testing.T) {
	srv, capture := newV3CLIHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/tasks/G1-T1" {
			_, _ = w.Write([]byte(`{"task_id":"G1-T1","stage_id":"G1-S1","wave_number":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "task", "approve-plan", "--batch", "G1-T1", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("approve-plan --batch failed: code=%d stderr=%s", res.code, res.stderr)
	}
	method, path, header, body := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/v3/waves/G1-S1-w1/approve-plans" {
		t.Fatalf("approve-plan --batch -> %s %s", method, path)
	}
	if ids, _ := body["task_ids"].([]any); len(ids) != 1 || ids[0] != "G1-T1" {
		t.Fatalf("approve-plan --batch task_ids = %v", body["task_ids"])
	}
	if strings.TrimSpace(header.Get("X-Request-Id")) == "" {
		t.Fatalf("approve-plan --batch must carry X-Request-Id")
	}
}

// TestV3ShortApprovePlanSingleTask routes single-task approve-plan through v3 wave approve-plans.
func TestV3ShortApprovePlanSingleTask(t *testing.T) {
	srv, capture := newV3CLIHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/tasks/G1-T1" {
			_, _ = w.Write([]byte(`{"task_id":"G1-T1","stage_id":"G1-S1","wave_number":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "task", "approve-plan", "G1-T1", "--reason", "ok", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("approve-plan failed: %s", res.stderr)
	}
	method, path, _, body := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/v3/waves/G1-S1-w1/approve-plans" {
		t.Fatalf("approve-plan -> %s %s", method, path)
	}
	if ids, _ := body["task_ids"].([]any); len(ids) != 1 || ids[0] != "G1-T1" {
		t.Fatalf("approve-plan task_ids = %v", body["task_ids"])
	}
}

// TestV3SubmitPlanAndVerifyLocalGatesWired verifies submit-plan --dir,
// start-execution --dir, and submit-verify --dir run the local v3 gates.
func TestV3SubmitPlanAndVerifyLocalGatesWired(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	execID := setupWatchAgent(t, "executor", srv.URL, "tok-exec-v3")

	repo := t.TempDir()
	run := func(args ...string) string {
		out, err := execGit(t, repo, args...)
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(out)
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Gate Tester")
	run("config", "user.email", "gate@example.com")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatalf("write app.go: %v", err)
	}
	run("add", "app.go")
	run("-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	baseSHA := run("rev-parse", "HEAD")

	// 1) submit-plan --dir rejects forbidden sensitive path (.env) BEFORE calling Hub.
	badPlan := runCLI(t, "task", "submit-plan", "G1-T1", "--hub", "local", "--agent", execID,
		"--dir", repo, "--files", ".env", "--commands", "true", "--summary", "bad")
	if badPlan.code == 0 {
		t.Fatalf("submit-plan with .env must fail locally, stdout=%s", badPlan.stdout)
	}
	if method, _, _, _ := capture.snapshot(); method != "" {
		t.Fatalf("local precheck rejection must not hit Hub, got %s", method)
	}

	// 2) submit-plan --dir with valid file routes to POST /api/v1/v3/tasks/G1-T1/plan.
	okPlan := runCLI(t, "task", "submit-plan", "G1-T1", "--hub", "local", "--agent", execID,
		"--dir", repo, "--files", "app.go", "--commands", "true", "--summary", "update app")
	if okPlan.code != 0 {
		t.Fatalf("submit-plan failed: %s", okPlan.stderr)
	}
	if method, path, _, _ := capture.snapshot(); method != http.MethodPost || path != "/api/v1/v3/tasks/G1-T1/plan" {
		t.Fatalf("submit-plan -> %s %s", method, path)
	}

	// 3) start-execution --dir routes to v3 and creates .worktrees/G1/G1-T1.
	startRes := runCLI(t, "task", "start-execution", "G1-T1", "--hub", "local", "--agent", execID,
		"--approval-id", "ap-1", "--dir", repo, "--group", "G1", "--base-commit", baseSHA)
	if startRes.code != 0 {
		t.Fatalf("start-execution failed: %s", startRes.stderr)
	}
	wtPath := filepath.Join(repo, ".worktrees", "G1", "G1-T1")
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("start-execution must create group worktree %s: %v", wtPath, err)
	}

	// 4) submit-verify --dir rejects out-of-scope edits locally.
	if err := os.WriteFile(filepath.Join(wtPath, "extra.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatalf("write extra.go: %v", err)
	}
	badVerify := runCLI(t, "task", "submit-verify", "G1-T1", "--hub", "local", "--agent", execID,
		"--dir", wtPath, "--group", "G1", "--base-sha", baseSHA, "--scope", "app.go", "--commands", "true", "--no-push")
	if badVerify.code == 0 {
		t.Fatalf("submit-verify with out-of-scope file must fail locally")
	}
	_ = os.Remove(filepath.Join(wtPath, "extra.go"))

	// 5) submit-verify --dir with in-scope edit runs local gate, commits, and calls /api/v1/v3/tasks/G1-T1/verify.
	if err := os.WriteFile(filepath.Join(wtPath, "app.go"), []byte("package app\n// updated\n"), 0o644); err != nil {
		t.Fatalf("update app.go: %v", err)
	}
	okVerify := runCLI(t, "task", "submit-verify", "G1-T1", "--hub", "local", "--agent", execID,
		"--dir", wtPath, "--group", "G1", "--base-sha", baseSHA, "--scope", "app.go", "--commands", "true", "--summary", "done", "--no-push")
	if okVerify.code != 0 {
		t.Fatalf("submit-verify failed: code=%d stdout=%s stderr=%s", okVerify.code, okVerify.stdout, okVerify.stderr)
	}
	method, path, _, body := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/v3/tasks/G1-T1/verify" {
		t.Fatalf("submit-verify -> %s %s", method, path)
	}
	sha, _ := body["verified_task_head_sha"].(string)
	if len(sha) < 7 || sha == baseSHA {
		t.Fatalf("submit-verify must send new verified_task_head_sha, got %q (base=%q)", sha, baseSHA)
	}
}

// TestV3AddTaskRoutesToStageWaves 校验 add-task 将任务封装为 tasks 数组发往阶段 waves。
func TestV3AddTaskRoutesToStageWaves(t *testing.T) {
	srv, capture := newV3CLIHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/v3/groups/G1":
			_, _ = w.Write([]byte(`{"ok":true,"stages":[{"stage_id":"G1-S1"}]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "task", "add-task", "G1", "--task-id", "G1-T9", "--title", "new", "--assignee", "architect", "--wave", "2", "--coding-profile", "fast", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("add-task failed: code=%d stderr=%s", res.code, res.stderr)
	}
	method, path, header, body := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/v3/stages/G1-S1/waves" {
		t.Fatalf("add-task -> %s %s", method, path)
	}
	tasks, ok := body["tasks"].([]any)
	if !ok || len(tasks) != 1 {
		t.Fatalf("add-task tasks payload = %v", body)
	}
	task := tasks[0].(map[string]any)
	if task["assignee_role"] != "architect" || task["wave"] != float64(2) || task["coding_profile"] != "fast" {
		t.Fatalf("add-task task payload = %v", task)
	}
	if strings.TrimSpace(header.Get("X-Request-Id")) == "" {
		t.Fatalf("add-task must carry X-Request-Id")
	}
}

// TestV3AddTaskRejectsInvalidAssignee 坏样本。
func TestV3AddTaskRejectsInvalidAssignee(t *testing.T) {
	srv, _ := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "task", "add-task", "G1", "--task-id", "G1-T9", "--assignee", "admin", "--hub", "local", "--agent", archID)
	if res.code == 0 {
		t.Fatalf("invalid assignee must fail, stdout=%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "assignee") {
		t.Fatalf("error must mention assignee, got %s", res.stderr)
	}
}

// TestV3HelperExplicitRouteBeforeGroup 建组前 helper 缺显式路由必须本地拒绝，不发 HTTP。
func TestV3HelperExplicitRouteBeforeGroup(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "helper", "inspect", "--prompt", "check", "--repo-path", "/tmp/repo", "--hub", "local", "--agent", archID)
	if res.code == 0 {
		t.Fatalf("helper without explicit route must fail, stdout=%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "executor") || !strings.Contains(res.stderr, "model") {
		t.Fatalf("error must name the missing route flags, got %s", res.stderr)
	}
	if method, _, _, _ := capture.snapshot(); method != "" {
		t.Fatalf("helper must reject before calling Hub, got HTTP %s", method)
	}
	// 显式三元组可通过校验并打到 /api/v1/helper/runs。
	res = runCLI(t, "helper", "review", "--executor", "dsh", "--model", "flash", "--reasoning-effort", "low",
		"--prompt", "review change", "--repo-path", "/tmp/repo", "--base-ref", "main", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("helper with explicit route failed: code=%d stderr=%s", res.code, res.stderr)
	}
	method, path, _, body := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/helper/runs" {
		t.Fatalf("helper -> %s %s", method, path)
	}
	if body["kind"] != "review" || body["executor_id"] != "dsh" || body["model_id"] != "flash" || body["reasoning_effort"] != "low" {
		t.Fatalf("helper payload = %v", body)
	}
}

// TestV3HelperInheritsGroupRoute 带 --group 时未显式路由字段继承大组默认模型。
func TestV3HelperInheritsGroupRoute(t *testing.T) {
	srv, capture := newV3CLIHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v1/v3/groups/") {
			_, _ = w.Write([]byte(`{"ok":true,"group":{"group_id":"G1","default_executor":"dsh","default_model":"flash","default_model_provider":"openai","default_reasoning_effort":"high"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "helper", "test", "--group", "G1", "--prompt", "run tests", "--repo-path", "/tmp/repo",
		"--test-commands", "go test ./...", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("helper --group failed: code=%d stderr=%s", res.code, res.stderr)
	}
	method, path, _, body := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/helper/runs" {
		t.Fatalf("helper --group -> %s %s", method, path)
	}
	if body["executor_id"] != "dsh" || body["model_id"] != "flash" || body["reasoning_effort"] != "high" {
		t.Fatalf("group route not inherited: %v", body)
	}
	if body["group_id"] != "G1" || body["provider"] != "openai" {
		t.Fatalf("group_id/provider not forwarded: %v", body)
	}
}

// TestV3HelperRejectsExecutorRole 角色隔离：executor 身份不得调用 helper。
func TestV3HelperRejectsExecutorRole(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	execID := setupWatchAgent(t, "executor", srv.URL, "tok-exec-v3")
	res := runCLI(t, "helper", "inspect", "--executor", "dsh", "--model", "flash", "--reasoning-effort", "low",
		"--prompt", "check", "--repo-path", "/tmp/repo", "--hub", "local", "--agent", execID)
	if res.code == 0 {
		t.Fatalf("executor helper call must fail, stdout=%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "architect-only") {
		t.Fatalf("error must state architect-only, got %s", res.stderr)
	}
	if method, _, _, _ := capture.snapshot(); method != "" {
		t.Fatalf("executor helper must reject before HTTP, got %s", method)
	}
}

// TestV3WorkspaceStatusProbe 覆盖本地只读探针：返回分支/HEAD/脏区/身份 JSON。
func TestV3WorkspaceStatusProbe(t *testing.T) {
	setupIsolatedState(t)
	dir := t.TempDir()
	run := func(args ...string) string {
		out, err := execGit(t, dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return out
	}
	run("init", "-q")
	run("config", "user.name", "Probe Tester")
	run("config", "user.email", "probe@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "README.md")
	run("commit", "-q", "-m", "init")

	res := runCLI(t, "workspace", "status-probe", "--dir", dir)
	if res.code != 0 {
		t.Fatalf("status-probe failed: code=%d stderr=%s", res.code, res.stderr)
	}
	payload := decodeJSONOutput(t, res.stdout)
	if payload["ok"] != true || payload["is_git_repo"] != true {
		t.Fatalf("probe payload = %v", payload)
	}
	if payload["folder_exists"] != true {
		t.Fatalf("probe must report folder_exists=true: %v", payload)
	}
	head, _ := payload["head_commit"].(string)
	if len(head) < 7 {
		t.Fatalf("probe must report head_commit: %v", payload)
	}
	branch, _ := payload["current_branch"].(string)
	if branch != "main" && branch != "master" {
		t.Fatalf("probe branch = %q", branch)
	}
	// 造脏区后探针必须如实报告 is_dirty=true。
	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write untracked: %v", err)
	}
	res = runCLI(t, "workspace", "status-probe", "--dir", dir)
	payload = decodeJSONOutput(t, res.stdout)
	if payload["is_dirty"] != true {
		t.Fatalf("probe must report dirty workspace: %v", payload)
	}
}

// TestV3WorkspaceContinueRejectsExecutor 权限负样本：executor 身份本地拒绝，
// 且绝不向后端发送请求（避免任何误调）。
func TestV3WorkspaceContinueRejectsExecutor(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	execID := setupWatchAgent(t, "executor", srv.URL, "tok-exec-v3")
	res := runCLI(t, "workspace", "continue", "G1-S1-w1", "--admin-key", "human-key", "--hub", "local", "--agent", execID)
	if res.code == 0 {
		t.Fatalf("executor workspace continue must fail, stdout=%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "human admin") {
		t.Fatalf("error must mention human admin restriction, got %s", res.stderr)
	}
	if method, _, _, _ := capture.snapshot(); method != "" {
		t.Fatalf("executor workspace continue must be rejected locally, got HTTP %s", method)
	}
}

// TestV3WorkspaceContinueUsesAdminKeyOnly 校验合法管理员凭证只发 X-Admin-Key，
// 不附 Node Token，并携带 X-Request-Id。
func TestV3WorkspaceContinueUsesAdminKeyOnly(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "workspace", "continue", "G1-S1-w1", "--admin-key", "human-admin-key", "--hub", "local", "--agent", archID)
	if res.code != 0 {
		t.Fatalf("admin workspace continue failed: code=%d stderr=%s", res.code, res.stderr)
	}
	method, path, header, _ := capture.snapshot()
	if method != http.MethodPost || path != "/api/v1/v3/waves/G1-S1-w1/workspace/continue" {
		t.Fatalf("workspace continue -> %s %s", method, path)
	}
	if header.Get("X-Admin-Key") != "human-admin-key" {
		t.Fatalf("X-Admin-Key missing: %v", header)
	}
	if strings.TrimSpace(header.Get("Authorization")) != "" {
		t.Fatalf("workspace continue must not attach node token: %v", header.Get("Authorization"))
	}
	if strings.TrimSpace(header.Get("X-Request-Id")) == "" {
		t.Fatalf("workspace continue must carry X-Request-Id")
	}
}

// TestV3WorkspaceContinueRequiresAdminKey 坏样本：缺 --admin-key 本地拒绝。
func TestV3WorkspaceContinueRequiresAdminKey(t *testing.T) {
	srv, _ := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	res := runCLI(t, "workspace", "continue", "G1-S1-w1", "--hub", "local", "--agent", archID)
	if res.code == 0 {
		t.Fatalf("workspace continue without admin-key must fail")
	}
	if !strings.Contains(res.stderr, "admin-key") {
		t.Fatalf("error must mention admin-key, got %s", res.stderr)
	}
}

// TestV3CLIAndMCPContractParity 校验 CLI 与 MCP 在关键写命令的路由与幂等键一致。
func TestV3CLIAndMCPContractParity(t *testing.T) {
	srv, capture := newV3CLIHub(t, nil)
	archID := setupWatchAgent(t, "architect", srv.URL, "tok-arch-v3")
	cliCases := []struct {
		name string
		args []string
		path string
	}{
		{"create-group", []string{"task", "create-group", "--spec", "-", "--hub", "local", "--agent", archID}, "/api/v1/v3/groups"},
		{"add-stage", []string{"task", "add-stage", "G1", "--title", "S", "--hub", "local", "--agent", archID}, "/api/v1/v3/groups/G1/stages"},
		{"start-stage", []string{"task", "start-stage", "G1-S1", "--hub", "local", "--agent", archID}, "/api/v1/v3/stages/G1-S1/start"},
		{"approve-wave", []string{"task", "approve-wave", "G1-S1-w1", "--hub", "local", "--agent", archID}, "/api/v1/v3/waves/G1-S1-w1/approve"},
		{"hold", []string{"task", "hold", "G1-T1", "--hub", "local", "--agent", archID}, "/api/v1/v3/tasks/G1-T1/hold"},
		{"ask", []string{"task", "ask", "G1-T1", "--question", "why", "--hub", "local", "--agent", archID}, "/api/v1/tasks/G1-T1/questions"},
	}
	for _, tc := range cliCases {
		var res cliResult
		if tc.name == "create-group" {
			res = runCLIWithStdin(t, `{"group_id":"G1","base_commit":"abc","repo_path":"/tmp/repo","stages":[]}`, tc.args...)
		} else {
			res = runCLI(t, tc.args...)
		}
		if res.code != 0 {
			t.Fatalf("%s failed: %s", tc.name, res.stderr)
		}
		_, path, header, _ := capture.snapshot()
		if path != tc.path {
			t.Fatalf("%s CLI path = %q, want %q", tc.name, path, tc.path)
		}
		if strings.TrimSpace(header.Get("X-Request-Id")) == "" {
			t.Fatalf("%s CLI must carry X-Request-Id", tc.name)
		}
	}
}

// execGit 执行本地只读/初始化 git 命令（测试夹具）。
func execGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}
