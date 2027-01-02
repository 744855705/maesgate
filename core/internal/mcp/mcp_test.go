package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// execute 跑一个完整的 stdio 会话，返回所有响应行。
func execute(t *testing.T, role Role, requests ...map[string]any) []map[string]any {
	t.Helper()
	var input bytes.Buffer
	for _, request := range requests {
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatalf("encode request: %v", err)
		}
		input.Write(raw)
		input.WriteString("\n")
	}
	var output bytes.Buffer
	server, err := New(role, "http://127.0.0.1:1", "token", &input, &output)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if err := server.Serve(context.Background()); err != nil {
		t.Fatalf("serve: %v", err)
	}
	responses := []map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			t.Fatalf("decode response %q: %v", line, err)
		}
		responses = append(responses, parsed)
	}
	return responses
}

// toolsOf 取出 tools/list 的工具名集合。
func toolsOf(t *testing.T, responses []map[string]any) map[string]bool {
	t.Helper()
	for _, response := range responses {
		result, ok := response["result"].(map[string]any)
		if !ok {
			continue
		}
		rawTools, ok := result["tools"].([]any)
		if !ok {
			continue
		}
		names := make(map[string]bool, len(rawTools))
		for _, item := range rawTools {
			tool, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name, ok := tool["name"].(string); ok {
				names[name] = true
			}
		}
		return names
	}
	t.Fatal("no tools/list result in responses")
	return nil
}

// TestExecutorRoleNeverExposesPrivilegedTools 是反作弊红线：执行器不得看到任何审批工具或旧版 v2 工具。
func TestExecutorRoleNeverExposesPrivilegedTools(t *testing.T) {
	responses := execute(t, RoleExecutor,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	for _, forbidden := range []string{
		"approve_plan", "reject_plan", "approve_delivery", "request_rework", "resolve_escalation",
		"create_group", "start_group", "recover",
		"v3_approve_plan", "v3_reject_plan", "v3_request_rework", "v3_approve_wave",
		"v3_create_group", "v3_workspace_continue",
	} {
		if names[forbidden] {
			t.Fatalf("executor role leaked privileged/legacy tool %q: %v", forbidden, names)
		}
	}
	for _, expected := range []string{
		"list_tasks", "get_task", "v3_claim_task", "v3_submit_plan",
		"v3_start_execution", "v3_submit_verify", "v3_ask",
	} {
		if !names[expected] {
			t.Fatalf("executor role missing tool %q: %v", expected, names)
		}
	}
}

// TestArchitectRoleExposesApprovalTools 保证 Architect 侧纯 v3 工具齐全且零旧版 v2 残留。
func TestArchitectRoleExposesApprovalTools(t *testing.T) {
	responses := execute(t, RoleArchitect,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	expected := []string{
		"v3_create_group", "v3_start_stage", "list_groups", "list_tasks", "get_task",
		"v3_approve_plan", "v3_reject_plan", "v3_request_rework", "v3_approve_wave",
		"v3_resolve_escalation", "recover",
	}
	for _, name := range expected {
		if !names[name] {
			t.Fatalf("architect role missing tool %q: %v", name, names)
		}
	}
	for _, removed := range []string{"create_group", "start_group", "approve_delivery", "dispatch_tasks", "get_task_report"} {
		if names[removed] {
			t.Fatalf("legacy v2 tool %q must be removed from MCP surface", removed)
		}
	}
}

// TestInitializeAndNotificationHandling 覆盖初始化握手。
func TestInitializeAndNotificationHandling(t *testing.T) {
	responses := execute(t, RoleArchitect,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
	)
	if len(responses) != 1 {
		t.Fatalf("expected exactly one response, got %d: %v", len(responses), responses)
	}
	result, ok := responses[0]["result"].(map[string]any)
	if !ok {
		t.Fatalf("initialize returned no result: %v", responses[0])
	}
	if result["protocolVersion"] != protocolVersion {
		t.Fatalf("unexpected protocol version: %v", result["protocolVersion"])
	}
}

// TestUnknownToolReportsError 覆盖未知工具与未知方法的错误码（绝不静默成功）。
func TestUnknownToolReportsError(t *testing.T) {
	responses := execute(t, RoleExecutor,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "approve_plan", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "does/not/exist", "params": map[string]any{}},
	)
	if len(responses) != 2 {
		t.Fatalf("expected two responses, got %d", len(responses))
	}
	for _, response := range responses {
		if response["error"] == nil {
			t.Fatalf("expected a JSON-RPC error, got %v", response)
		}
	}
}

// TestDynamicTargetResolverStaysAliveAndHotActivates 验证 MCP 在未绑定 Hub 时不崩溃，绑定后免重启热生效。
func TestDynamicTargetResolverStaysAliveAndHotActivates(t *testing.T) {
	var seenAuth string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tasks":[]}`))
	}))
	defer hub.Close()

	calls := 0
	resolver := func(context.Context) (Target, error) {
		calls++
		if calls == 1 {
			return Target{}, errors.New("hub not bound yet")
		}
		return Target{BaseURL: hub.URL, Token: "live-token-123"}, nil
	}

	var input bytes.Buffer
	for _, req := range []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "list_tasks", "arguments": map[string]any{}}},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "list_tasks", "arguments": map[string]any{}}},
	} {
		raw, _ := json.Marshal(req)
		input.Write(raw)
		input.WriteString("\n")
	}
	var output bytes.Buffer
	server, err := NewWithResolver(RoleExecutor, "", resolver, &input, &output)
	if err != nil {
		t.Fatalf("NewWithResolver: %v", err)
	}
	if err := server.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d: %s", len(lines), output.String())
	}
	var second, third map[string]any
	_ = json.Unmarshal([]byte(lines[1]), &second)
	_ = json.Unmarshal([]byte(lines[2]), &third)
	secondRes, _ := second["result"].(map[string]any)
	if isErr, _ := secondRes["isError"].(bool); !isErr {
		t.Fatalf("expected first tool call while unbound to return isError=true, got %+v", second)
	}
	thirdRes, _ := third["result"].(map[string]any)
	if isErr, _ := thirdRes["isError"].(bool); isErr {
		t.Fatalf("expected second tool call after binding to succeed, got %+v", third)
	}
	if seenAuth != "Bearer live-token-123" {
		t.Fatalf("expected resolved bearer token on Hub call, got %q", seenAuth)
	}
}
