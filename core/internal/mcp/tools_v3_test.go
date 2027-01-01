package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// v3ForbiddenExecutorTools 是执行器 MCP 的绝对红线工具名：workspace_continue /
// workspace_init / 架构师审批、裁决、封口、放弃与 Helper 工具一律不得出现。
var v3ForbiddenExecutorTools = []string{
	"v3_workspace_continue",
	"workspace_continue",
	"workspace_init",
	"v3_create_group", "v3_add_stage", "v3_delete_stage", "v3_delete_group", "v3_abandon_group",
	"v3_start_stage", "v3_seal_stage", "v3_reject_stage",
	"v3_approve_plan", "v3_approve_wave", "v3_resolve_escalation",
	"v3_hold", "v3_release", "v3_cancel",
	"v3_reassign_executor", "v3_add_task", "v3_answer", "v3_send",
	"v3_stage_helper_review", "helper_inspect", "helper_review", "helper_test", "helper_triage",
	"v3_metrics", "v3_pending_actions",
	"approve_plan", "reject_plan", "approve_delivery", "request_rework", "resolve_escalation",
}

// TestV3ExecutorToolsHaveNoPrivilegedSurface 是角色隔离负样本：executor 的
// tools/list 必须零越权工具，且协议层拒绝未知/特权工具调用。
func TestV3ExecutorToolsHaveNoPrivilegedSurface(t *testing.T) {
	responses := execute(t, RoleExecutor,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	for _, forbidden := range v3ForbiddenExecutorTools {
		if names[forbidden] {
			t.Fatalf("executor MCP leaked forbidden tool %q: %v", forbidden, names)
		}
	}
	// 受控工具必须存在。
	for _, expected := range []string{
		"v3_claim_task", "v3_submit_plan", "v3_start_execution", "v3_progress",
		"v3_submit_verify", "v3_ask", "v3_questions", "v3_report_stage_checks",
		"v3_autofix_complete", "v3_autofix_scope_exceeded", "v3_get_group",
		"v3_workspace_status_probe",
	} {
		if !names[expected] {
			t.Fatalf("executor MCP missing controlled tool %q: %v", expected, names)
		}
	}
}

// TestV3ExecutorCannotCallPrivilegedTools 校验协议层双保险：executor 调用未注册
// 或架构师专属工具必须得到 JSON-RPC error / isError。
func TestV3ExecutorCannotCallPrivilegedTools(t *testing.T) {
	for _, toolName := range []string{
		"v3_workspace_continue", "v3_create_group", "v3_approve_plan", "v3_approve_wave",
		"v3_seal_stage", "v3_abandon_group", "helper_review", "v3_reassign_executor",
	} {
		responses := execute(t, RoleExecutor,
			map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": toolName, "arguments": map[string]any{}},
			},
		)
		if len(responses) != 1 {
			t.Fatalf("executor call %q: expected 1 response, got %v", toolName, responses)
		}
		if responses[0]["error"] == nil {
			result, _ := responses[0]["result"].(map[string]any)
			if result == nil || result["isError"] != true {
				t.Fatalf("executor call %q must be rejected, got %v", toolName, responses[0])
			}
		}
	}
}

// TestV3ArchitectExposesSymmetricalTools 保证架构师侧 v3 工具对称齐全。
func TestV3ArchitectExposesSymmetricalTools(t *testing.T) {
	responses := execute(t, RoleArchitect,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	for _, expected := range []string{
		"v3_create_group", "v3_add_stage", "v3_delete_stage", "v3_delete_group",
		"v3_abandon_group", "v3_start_stage", "v3_seal_stage", "v3_reject_stage",
		"v3_diff", "v3_metrics", "v3_executors", "v3_pending_actions",
		"v3_reassign_executor", "v3_add_task", "v3_approve_plan", "v3_approve_wave",
		"v3_resolve_escalation", "v3_hold", "v3_release", "v3_cancel",
		"v3_ask", "v3_answer", "v3_issues", "v3_session_state", "v3_send",
		"v3_stage_helper_review", "v3_workspace_status_probe", "v3_workspace_continue",
		"helper_inspect", "helper_review", "helper_test", "helper_triage",
	} {
		if !names[expected] {
			t.Fatalf("architect MCP missing v3 tool %q: %v", expected, names)
		}
	}
}

// v3RequestCapture 记录 MCP 后端调用。
type v3RequestCapture struct {
	mu     sync.Mutex
	method string
	path   string
	header http.Header
	body   map[string]any
}

func (c *v3RequestCapture) snapshot() (string, string, http.Header, map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.method, c.path, c.header, c.body
}

func newV3ToolServer(t *testing.T, role Role) (*Server, *v3RequestCapture) {
	t.Helper()
	capture := &v3RequestCapture{}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(fake.Close)
	server, err := New(role, fake.URL, "token", strings.NewReader(""), io.Discard)
	if err != nil {
		t.Fatalf("new %s server: %v", role, err)
	}
	return server, capture
}

func callToolByName(t *testing.T, server *Server, name string, args any) (any, error) {
	t.Helper()
	var raw json.RawMessage
	if args != nil {
		encoded, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("encode args: %v", err)
		}
		raw = encoded
	}
	for _, tool := range server.tools {
		if tool.Name == name {
			return tool.handler(context.Background(), raw)
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil, nil
}

// TestV3WriteToolsCarryRequestID 覆盖所有 v3 写工具自动附带 X-Request-Id。
func TestV3WriteToolsCarryRequestID(t *testing.T) {
	server, capture := newV3ToolServer(t, RoleArchitect)
	cases := []struct {
		name   string
		args   map[string]any
		path   string
		method string
	}{
		{"v3_create_group", map[string]any{"group_id": "G1", "base_commit": "abc123", "repo_path": "/tmp/repo"}, "/api/v1/v3/groups", http.MethodPost},
		{"v3_add_stage", map[string]any{"group_id": "G1", "title": "stage"}, "/api/v1/v3/groups/G1/stages", http.MethodPost},
		{"v3_delete_stage", map[string]any{"stage_id": "G1-S1"}, "/api/v1/v3/stages/G1-S1", http.MethodDelete},
		{"v3_delete_group", map[string]any{"group_id": "G1"}, "/api/v1/v3/groups/G1", http.MethodDelete},
		{"v3_abandon_group", map[string]any{"group_id": "G1", "reason": "x"}, "/api/v1/v3/groups/G1/abandon", http.MethodPost},
		{"v3_start_stage", map[string]any{"stage_id": "G1-S1"}, "/api/v1/v3/stages/G1-S1/start", http.MethodPost},
		{"v3_seal_stage", map[string]any{"stage_id": "G1-S1"}, "/api/v1/v3/stages/G1-S1/seal", http.MethodPost},
		{"v3_reject_stage", map[string]any{"stage_id": "G1-S1", "reason": "bad"}, "/api/v1/v3/stages/G1-S1/reject", http.MethodPost},
		{"v3_reassign_executor", map[string]any{"wave_id": "G1-S1-w1", "executor": "dsh"}, "/api/v1/v3/waves/G1-S1-w1/reassign-executor", http.MethodPost},
		{"v3_approve_wave", map[string]any{"wave_id": "G1-S1-w1"}, "/api/v1/v3/waves/G1-S1-w1/approve", http.MethodPost},
		{"v3_resolve_escalation", map[string]any{"wave_id": "G1-S1-w1", "action": "retry"}, "/api/v1/v3/waves/G1-S1-w1/resolve-escalation", http.MethodPost},
		{"v3_hold", map[string]any{"task_id": "G1-T1", "reason": "x"}, "/api/v1/v3/tasks/G1-T1/hold", http.MethodPost},
		{"v3_release", map[string]any{"task_id": "G1-T1"}, "/api/v1/v3/tasks/G1-T1/release", http.MethodPost},
		{"v3_cancel", map[string]any{"task_id": "G1-T1"}, "/api/v1/tasks/G1-T1/cancel", http.MethodPost},
		{"v3_ask", map[string]any{"task_id": "G1-T1", "question": "why"}, "/api/v1/tasks/G1-T1/questions", http.MethodPost},
		{"v3_answer", map[string]any{"task_id": "G1-T1", "question_id": "Q-01", "answer": "ok"}, "/api/v1/tasks/G1-T1/questions/Q-01/answer", http.MethodPost},
		{"v3_send", map[string]any{"task_id": "G1-T1", "message": "stop"}, "/api/v1/tasks/G1-T1/message", http.MethodPost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := callToolByName(t, server, tc.name, tc.args); err != nil {
				t.Fatalf("%s call: %v", tc.name, err)
			}
			method, path, header, _ := capture.snapshot()
			if method != tc.method || path != tc.path {
				t.Fatalf("%s -> %s %s, want %s %s", tc.name, method, path, tc.method, tc.path)
			}
			if strings.TrimSpace(header.Get("X-Request-Id")) == "" {
				t.Fatalf("%s must carry X-Request-Id (headers=%v)", tc.name, header)
			}
		})
	}
}

// TestV3ExplicitRequestIDIsForwarded 校验显式 request_id 原样透传。
func TestV3ExplicitRequestIDIsForwarded(t *testing.T) {
	server, capture := newV3ToolServer(t, RoleArchitect)
	if _, err := callToolByName(t, server, "v3_start_stage", map[string]any{"stage_id": "G1-S1", "request_id": "req-explicit-1"}); err != nil {
		t.Fatalf("v3_start_stage call: %v", err)
	}
	_, _, header, _ := capture.snapshot()
	if got := header.Get("X-Request-Id"); got != "req-explicit-1" {
		t.Fatalf("X-Request-Id = %q, want req-explicit-1", got)
	}
}

// TestV3StructuredCreateGroupPayload 校验结构化 stages/tasks 原样传给后端。
func TestV3StructuredCreateGroupPayload(t *testing.T) {
	server, capture := newV3ToolServer(t, RoleArchitect)
	args := map[string]any{
		"group_id": "GS", "base_commit": "abc123", "repo_path": "/tmp/repo", "default_executor": "dsh",
		"stages": []any{map[string]any{
			"stage_id": "GS-S1", "title": "S1",
			"stage_verify_commands": []string{"go test ./..."},
			"tasks":                 []any{map[string]any{"task_id": "GS-T1", "title": "t1", "assignee_role": "executor", "wave": 1}},
		}},
	}
	if _, err := callToolByName(t, server, "v3_create_group", args); err != nil {
		t.Fatalf("v3_create_group call: %v", err)
	}
	_, _, _, body := capture.snapshot()
	stages, ok := body["stages"].([]any)
	if !ok || len(stages) != 1 {
		t.Fatalf("stages not forwarded: %v", body)
	}
	stage := stages[0].(map[string]any)
	if stage["stage_id"] != "GS-S1" {
		t.Fatalf("stage payload mutated: %v", stage)
	}
	tasks := stage["tasks"].([]any)
	if len(tasks) != 1 || tasks[0].(map[string]any)["task_id"] != "GS-T1" {
		t.Fatalf("tasks not forwarded: %v", tasks)
	}
}

// TestV3WorkspaceContinueRejectsExecutorToolAndUsesAdminKey 校验：
// 1) executor 工具集根本不含 v3_workspace_continue；
// 2) architect 的 v3_workspace_continue 只发 X-Admin-Key 且不附 Node Token。
func TestV3WorkspaceContinueRejectsExecutorToolAndUsesAdminKey(t *testing.T) {
	executor, _ := newV3ToolServer(t, RoleExecutor)
	for _, tool := range executor.tools {
		if tool.Name == "v3_workspace_continue" {
			t.Fatal("executor MCP must not register v3_workspace_continue")
		}
	}
	architect, capture := newV3ToolServer(t, RoleArchitect)
	if _, err := callToolByName(t, architect, "v3_workspace_continue", map[string]any{
		"wave_id": "G1-S1-w1", "admin_key": "human-admin-key",
		"workspace": map[string]any{"folder_exists": true, "is_git_repo": true},
	}); err != nil {
		t.Fatalf("v3_workspace_continue call: %v", err)
	}
	_, path, header, body := capture.snapshot()
	if path != "/api/v1/v3/waves/G1-S1-w1/workspace/continue" {
		t.Fatalf("path = %q", path)
	}
	if header.Get("X-Admin-Key") != "human-admin-key" {
		t.Fatalf("X-Admin-Key missing: %v", header)
	}
	if strings.TrimSpace(header.Get("Authorization")) != "" {
		t.Fatalf("workspace continue must not carry node bearer token: %v", header.Get("Authorization"))
	}
	if _, ok := body["workspace"]; !ok {
		t.Fatalf("workspace facts not forwarded: %v", body)
	}
}

// TestV3ToolArgumentValidation 坏样本：缺参在发 HTTP 前即被拒绝。
func TestV3ToolArgumentValidation(t *testing.T) {
	architect, _ := newV3ToolServer(t, RoleArchitect)
	executor, _ := newV3ToolServer(t, RoleExecutor)
	cases := []struct {
		server *Server
		name   string
		args   map[string]any
	}{
		{architect, "v3_create_group", map[string]any{"group_id": "G1"}},
		{architect, "v3_add_stage", map[string]any{}},
		{architect, "v3_delete_stage", map[string]any{}},
		{architect, "v3_abandon_group", map[string]any{}},
		{architect, "v3_start_stage", map[string]any{}},
		{architect, "v3_seal_stage", map[string]any{}},
		{architect, "v3_reject_stage", map[string]any{"stage_id": "G1-S1"}},
		{architect, "v3_reassign_executor", map[string]any{"wave_id": "G1-S1-w1"}},
		{architect, "v3_approve_wave", map[string]any{}},
		{architect, "v3_resolve_escalation", map[string]any{"wave_id": "G1-S1-w1", "action": "bogus"}},
		{architect, "v3_hold", map[string]any{}},
		{architect, "v3_ask", map[string]any{"task_id": "G1-T1"}},
		{architect, "v3_answer", map[string]any{"task_id": "G1-T1", "question_id": "Q-01"}},
		{architect, "v3_send", map[string]any{"task_id": "G1-T1"}},
		{architect, "v3_stage_helper_review", map[string]any{"stage_id": "G1-S1"}},
		{architect, "v3_workspace_continue", map[string]any{"wave_id": "G1-S1-w1"}},
		{executor, "v3_claim_task", map[string]any{}},
		{executor, "v3_submit_plan", map[string]any{}},
		{executor, "v3_start_execution", map[string]any{}},
		{executor, "v3_progress", map[string]any{"task_id": "G1-T1"}},
		{executor, "v3_submit_verify", map[string]any{"task_id": "G1-T1"}},
		{executor, "v3_ask", map[string]any{"task_id": "G1-T1"}},
		{executor, "v3_report_stage_checks", map[string]any{"stage_id": "G1-S1"}},
		{executor, "v3_autofix_complete", map[string]any{"stage_id": "G1-S1"}},
		{executor, "v3_autofix_scope_exceeded", map[string]any{}},
	}
	for _, tc := range cases {
		if _, err := callToolByName(t, tc.server, tc.name, tc.args); err == nil {
			t.Fatalf("%s with missing args must fail before HTTP", tc.name)
		}
	}
}

// TestV3ExecutorControlledWriteRoutes 覆盖执行器受控写工具到 v3 路由的映射与幂等键。
func TestV3ExecutorControlledWriteRoutes(t *testing.T) {
	executor, capture := newV3ToolServer(t, RoleExecutor)
	cases := []struct {
		name   string
		args   map[string]any
		path   string
		method string
	}{
		{"v3_claim_task", map[string]any{"task_id": "G1-T1", "executor": "dsh", "session_id": "s1"}, "/api/v1/tasks/G1-T1/claim", http.MethodPost},
		{"v3_submit_plan", map[string]any{"task_id": "G1-T1", "files": []string{"a.go"}, "commands": []string{"go test ./..."}}, "/api/v1/v3/tasks/G1-T1/plan", http.MethodPost},
		{"v3_start_execution", map[string]any{"task_id": "G1-T1", "session_id": "s1"}, "/api/v1/v3/tasks/G1-T1/start-execution", http.MethodPost},
		{"v3_progress", map[string]any{"task_id": "G1-T1", "message": "50%"}, "/api/v1/tasks/G1-T1/progress", http.MethodPost},
		{"v3_submit_verify", map[string]any{"task_id": "G1-T1", "verified_task_head_sha": "deadbeef"}, "/api/v1/v3/tasks/G1-T1/verify", http.MethodPost},
		{"v3_ask", map[string]any{"task_id": "G1-T1", "question": "why"}, "/api/v1/tasks/G1-T1/questions", http.MethodPost},
		{"v3_report_stage_checks", map[string]any{"stage_id": "G1-S1", "passed": true}, "/api/v1/v3/stages/G1-S1/checks/result", http.MethodPost},
		{"v3_autofix_complete", map[string]any{"stage_id": "G1-S1", "fix_commit_sha": "c1", "clean_tree_verified": true}, "/api/v1/v3/stages/G1-S1/autofix/complete", http.MethodPost},
		{"v3_autofix_scope_exceeded", map[string]any{"stage_id": "G1-S1", "requested_files": []string{"a.go"}}, "/api/v1/v3/stages/G1-S1/autofix/scope-exceeded", http.MethodPost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := callToolByName(t, executor, tc.name, tc.args); err != nil {
				t.Fatalf("%s call: %v", tc.name, err)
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

// TestV3ReadOnlyToolsDoNotMutate 校验只读工具走 GET 且无需幂等头。
func TestV3ReadOnlyToolsDoNotMutate(t *testing.T) {
	server, capture := newV3ToolServer(t, RoleArchitect)
	cases := []struct {
		name string
		args map[string]any
		path string
	}{
		{"v3_diff", map[string]any{"id": "G1"}, "/api/v1/groups/G1/diff"},
		{"v3_metrics", map[string]any{"group_id": "G1"}, "/api/v1/v3/groups/G1/metrics"},
		{"v3_executors", map[string]any{}, "/api/v1/executors"},
		{"v3_pending_actions", map[string]any{"group_id": "G1"}, "/api/v1/v3/groups/G1/pending-actions"},
		{"v3_issues", map[string]any{"task_id": "G1-T1"}, "/api/v1/tasks/G1-T1/issues"},
		{"v3_session_state", map[string]any{"task_id": "G1-T1"}, "/api/v1/tasks/G1-T1/session-state"},
	}
	for _, tc := range cases {
		if _, err := callToolByName(t, server, tc.name, tc.args); err != nil {
			t.Fatalf("%s call: %v", tc.name, err)
		}
		method, path, header, _ := capture.snapshot()
		if method != http.MethodGet || path != tc.path {
			t.Fatalf("%s -> %s %s, want GET %s", tc.name, method, path, tc.path)
		}
		if strings.TrimSpace(header.Get("X-Request-Id")) != "" {
			t.Fatalf("%s read must not attach X-Request-Id", tc.name)
		}
	}
}

// TestV3ExecutorWorkspaceProbeIsReadOnly 校验工作区探针是纯本地只读。
func TestV3ExecutorWorkspaceProbeIsReadOnly(t *testing.T) {
	server, capture := newV3ToolServer(t, RoleExecutor)
	out, err := callToolByName(t, server, "v3_workspace_status_probe", map[string]any{"dir": t.TempDir()})
	if err != nil {
		t.Fatalf("probe call: %v", err)
	}
	probe, ok := out.(map[string]any)
	if !ok || probe["ok"] != true {
		t.Fatalf("probe result = %v", out)
	}
	method, _, _, _ := capture.snapshot()
	if method != "" {
		t.Fatalf("probe must not touch Hub, got HTTP %s", method)
	}
}
