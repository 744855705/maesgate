package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/model"
)

func doJSONRequest(client *http.Client, url, method string, headers map[string]string, body any) (int, map[string]any, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return 0, nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	parsed := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, nil
}

func makeTestNodeToken(t *testing.T, h *harness, nodeID, role, agentID string) string {
	t.Helper()
	ctx := context.Background()
	if _, _, err := h.server.authSvc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: nodeID, Role: role, AgentID: agentID, HostApp: "dsh", Hostname: "host-" + nodeID,
	}); err != nil {
		t.Fatalf("register node %s: %v", nodeID, err)
	}
	token, _, err := h.server.authSvc.ApproveNode(ctx, nodeID, "admin", time.Hour)
	if err != nil {
		t.Fatalf("approve node %s: %v", nodeID, err)
	}
	return token
}

func TestAuthSetupAtomicConcurrentAndRepeated(t *testing.T) {
	h := newHarness(t)
	client := h.http.Client()
	passwords := []string{"setup-password-alpha", "setup-password-beta"}

	type setupResult struct {
		idx  int
		code int
		body map[string]any
		err  error
	}
	results := make(chan setupResult, len(passwords))
	var wg sync.WaitGroup
	for i, pw := range passwords {
		wg.Add(1)
		go func(idx int, password string) {
			defer wg.Done()
			code, body, err := doJSONRequest(client, h.http.URL+"/api/v1/auth/setup", http.MethodPost, nil, map[string]any{
				"username": "admin", "password": password, "confirm_password": password,
			})
			results <- setupResult{idx: idx, code: code, body: body, err: err}
		}(i, pw)
	}
	wg.Wait()
	close(results)

	winner := -1
	okCount, conflictCount := 0, 0
	for res := range results {
		if res.err != nil {
			t.Fatalf("setup request %d failed: %v", res.idx, res.err)
		}
		switch res.code {
		case http.StatusOK:
			okCount++
			winner = res.idx
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("setup request %d got unexpected status %d (%v)", res.idx, res.code, res.body)
		}
	}
	if okCount != 1 || conflictCount != 1 || winner < 0 {
		t.Fatalf("concurrent setup want exactly one 200 and one 409, got ok=%d conflict=%d", okCount, conflictCount)
	}

	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/setup", nil, map[string]any{
		"username": "admin", "password": "setup-password-gamma", "confirm_password": "setup-password-gamma",
	})
	if code != http.StatusConflict {
		t.Fatalf("repeated setup = %d %v, want 409", code, body)
	}

	winnerPassword := passwords[winner]
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/login", nil, map[string]any{
		"username": "admin", "password": winnerPassword,
	})
	if code != http.StatusOK {
		t.Fatalf("login with winning password = %d %v, want 200", code, body)
	}
	for i, pw := range passwords {
		if i == winner {
			continue
		}
		code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/login", nil, map[string]any{
			"username": "admin", "password": pw,
		})
		if code != http.StatusUnauthorized {
			t.Fatalf("login with losing password must fail 401, got %d", code)
		}
	}
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/login", nil, map[string]any{
		"username": "admin", "password": "setup-password-gamma",
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("login with rejected setup password must fail 401, got %d", code)
	}
}

func TestHelloCannotEscalateExistingAuthorizedNode(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	nodeID := "node-hello-escalate"
	agentID := "exec-hello-escalate"

	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id": nodeID, "role": RoleExecutor, "agent_id": agentID, "host_app": "dsh", "hostname": "host-a",
	})
	if code != http.StatusOK {
		t.Fatalf("initial hello = %d %v, want 200", code, body)
	}
	token, _, err := h.server.authSvc.ApproveNode(ctx, nodeID, "admin", time.Hour)
	if err != nil {
		t.Fatalf("approve node: %v", err)
	}

	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id": nodeID, "role": RoleArchitect, "agent_id": agentID, "host_app": "dsh", "hostname": "host-b",
	})
	if code != http.StatusConflict {
		t.Fatalf("role-change hello = %d %v, want 409", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id": nodeID, "role": RoleExecutor, "agent_id": "other-exec", "host_app": "dsh", "hostname": "host-b",
	})
	if code != http.StatusConflict {
		t.Fatalf("agent-id-change hello = %d %v, want 409", code, body)
	}

	stored, err := h.server.store.GetAgentNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("get stored node: %v", err)
	}
	if stored.Role != RoleExecutor || stored.Status != "authorized" || stored.AgentID != agentID {
		t.Fatalf("stored node identity mutated: %+v", stored)
	}

	// 坏样本：直接篡改可变的 agent_nodes.role 也不能提升 Node Token 权限。
	if _, err := h.server.store.DB().ExecContext(ctx, "UPDATE agent_nodes SET role = ? WHERE node_id = ?", RoleArchitect, nodeID); err != nil {
		t.Fatalf("tamper agent_nodes.role: %v", err)
	}
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/auth/nodes", map[string]string{
		"Authorization": "Bearer " + token,
	}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("executor credential with tampered node role = %d %v, want 403", code, body)
	}
	cred, node, err := h.server.authSvc.AuthenticateNodeToken(ctx, token)
	if err != nil {
		t.Fatalf("authenticate node token: %v", err)
	}
	if cred.Role != RoleExecutor || node.Role != RoleExecutor {
		t.Fatalf("credential role must remain authoritative: cred=%q node=%q", cred.Role, node.Role)
	}
}

func TestArchitectScopeDerivedFromAuthenticatedNode(t *testing.T) {
	h := newHarness(t)
	// h.archToken 的节点身份为 agent_id=antigravity。
	createGroupWithTaskCount(t, h, "G-SCOPE-AUTH", 1)

	otherArch := makeTestNodeToken(t, h, "node-other-arch", RoleArchitect, "other-arch")
	authHeaders := map[string]string{
		"Authorization":        "Bearer " + otherArch,
		"X-Maesgate-Architect": "antigravity",
	}
	code, body := clusterRequest(t, h, http.MethodGet, "/api/v1/groups/G-SCOPE-AUTH", authHeaders, nil)
	if code != http.StatusForbidden || body["error"] != "architect_mismatch" {
		t.Fatalf("other architect spoofing header = %d %v, want 403 architect_mismatch", code, body)
	}

	ownSpoof := map[string]string{
		"Authorization":        "Bearer " + h.archToken,
		"X-Maesgate-Architect": "other-arch",
	}
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/groups/G-SCOPE-AUTH", ownSpoof, nil)
	if code != http.StatusOK {
		t.Fatalf("own architect ignoring spoofed header = %d %v, want 200", code, body)
	}

	// Admin Session Cookie 保持对全部任务组的管理视图。
	cookie, _ := clusterLoginAdmin(t, h, testClusterAdminKey)
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/groups/G-SCOPE-AUTH", map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusOK {
		t.Fatalf("admin session view = %d %v, want 200", code, body)
	}
}

func helperRunSeed(runID, architectID, executorID, repo string) model.HelperRunRecord {
	return model.HelperRunRecord{
		RunID:           runID,
		ArchitectID:     architectID,
		ExecutorID:      executorID,
		ModelID:         "helper-model",
		Provider:        "test-provider",
		ReasoningEffort: "low",
		Kind:            model.HelperKindInspect,
		ExecMode:        model.HelperExecModeReadonly,
		RepoPath:        repo,
		Status:          model.HelperStatusPendingClaim,
		StartedAt:       "2026-12-30T01:00:00Z",
	}
}

func TestHelperIdentityBindingAndReadScope(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	otherExec := makeTestNodeToken(t, h, "node-other-exec", RoleExecutor, "other-exec")
	otherArch := makeTestNodeToken(t, h, "node-other-arch-scope", RoleArchitect, "other-arch")

	for _, rec := range []model.HelperRunRecord{
		helperRunSeed("hr_scope_antigravity", "antigravity", "dsh", h.repo),
		helperRunSeed("hr_scope_other", "other-arch", "other-exec", h.repo),
	} {
		if _, err := h.server.store.CreateHelperRun(ctx, rec); err != nil {
			t.Fatalf("create helper run %s: %v", rec.RunID, err)
		}
	}

	// claim：请求体伪造 executor_id 或认证执行器与目标不一致均 403。
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/helper/runs/hr_scope_antigravity/claim",
		map[string]string{"Authorization": "Bearer " + h.execToken},
		map[string]any{"instance_id": "inst-1", "executor_id": "other-exec"})
	if code != http.StatusForbidden {
		t.Fatalf("claim with mismatched body executor_id = %d %v, want 403", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/helper/runs/hr_scope_antigravity/claim",
		map[string]string{"Authorization": "Bearer " + otherExec},
		map[string]any{"instance_id": "inst-1", "executor_id": "other-exec"})
	if code != http.StatusForbidden {
		t.Fatalf("cross-executor claim = %d %v, want 403", code, body)
	}

	// result：非目标执行器回调必须 403。
	callback := map[string]any{
		"status": "ok", "answer": "x", "transcript": []any{},
		"accessed_files": []any{}, "commands": []any{}, "raw_artifacts": []any{},
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/helper/runs/hr_scope_antigravity/result",
		map[string]string{"Authorization": "Bearer " + otherExec}, callback)
	if code != http.StatusForbidden {
		t.Fatalf("cross-executor result = %d %v, want 403", code, body)
	}

	// 列表：架构师只看自己发起的运行；执行器只看目标为本执行器的运行。
	assertRunList := func(token, wantRun, forbiddenRun string) {
		t.Helper()
		code, payload := clusterRequest(t, h, http.MethodGet, "/api/v1/helper/runs",
			map[string]string{"Authorization": "Bearer " + token}, nil)
		if code != http.StatusOK {
			t.Fatalf("helper list = %d %v, want 200", code, payload)
		}
		runs, _ := payload["runs"].([]any)
		seenWant, seenForbidden := false, false
		for _, raw := range runs {
			rec, _ := raw.(map[string]any)
			id, _ := rec["run_id"].(string)
			if id == wantRun {
				seenWant = true
			}
			if id == forbiddenRun {
				seenForbidden = true
			}
		}
		if !seenWant || seenForbidden {
			t.Fatalf("helper list scope wrong: want %s, forbidden %s, got %v", wantRun, forbiddenRun, payload["runs"])
		}
	}
	assertRunList(h.archToken, "hr_scope_antigravity", "hr_scope_other")
	assertRunList(otherExec, "hr_scope_other", "hr_scope_antigravity")

	// 详情/留痕：跨架构师或跨执行器读取 403。
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/helper/runs/hr_scope_other",
		map[string]string{"Authorization": "Bearer " + h.archToken}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("architect reading other's run = %d %v, want 403", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/helper/runs/hr_scope_antigravity",
		map[string]string{"Authorization": "Bearer " + otherExec}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("executor reading other's run = %d %v, want 403", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/helper/runs/hr_scope_other/artifact?path=result.md",
		map[string]string{"Authorization": "Bearer " + h.archToken}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("architect reading other's artifact = %d %v, want 403", code, body)
	}

	// 所属架构师与 Admin Session 可读详情。
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/helper/runs/hr_scope_other",
		map[string]string{"Authorization": "Bearer " + otherArch}, nil)
	if code != http.StatusOK {
		t.Fatalf("owner architect reading own run = %d %v, want 200", code, body)
	}
	cookie, _ := clusterLoginAdmin(t, h, testClusterAdminKey)
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/helper/runs/hr_scope_other",
		map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusOK {
		t.Fatalf("admin session reading helper run = %d %v, want 200", code, body)
	}
}

func TestSecurityHardeningNoHeaderIdentityTrust(t *testing.T) {
	// 保留一个轻量断言：未认证请求携带 X-Maesgate-Architect 仍须 401。
	h := newHarness(t)
	code, body := clusterRequest(t, h, http.MethodGet, "/api/v1/groups", map[string]string{
		"X-Maesgate-Architect": "antigravity",
	}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated spoofed header = %d %v, want 401", code, body)
	}
	if strings.TrimSpace(helperErrCode(body)) == "" {
		t.Fatalf("unexpected error body: %v", body)
	}
}
