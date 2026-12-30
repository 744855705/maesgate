package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/db"
)

// streamStatus 发起一次 SSE 请求，读取响应头后立即取消连接，仅用于断言鉴权状态码。
func streamStatus(t *testing.T, h *harness, path, token string) int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.http.URL+path, nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// requestWithAdminCookie 用 Admin Session Cookie 发请求，并返回响应 Cookies 供回写断言。
func requestWithAdminCookie(t *testing.T, h *harness, method, path, cookie string, body any) (int, map[string]any, []*http.Cookie) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Cookie", cookie)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	parsed := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("%s %s returned non-JSON %q: %v", method, path, string(raw), err)
		}
	}
	return resp.StatusCode, parsed, resp.Cookies()
}

// TestLauncherEventsExecutorIdentityBinding 覆盖 P1-2：执行器节点只能订阅自身 executor_id 的 launcher 通道。
func TestLauncherEventsExecutorIdentityBinding(t *testing.T) {
	h := newHarness(t)
	otherExec := makeTestNodeToken(t, h, "node-launcher-other", RoleExecutor, "other-exec")
	if code := streamStatus(t, h, "/api/v1/events/launcher?executor_id=dsh", h.execToken); code != http.StatusOK {
		t.Fatalf("own launcher stream = %d, want 200", code)
	}
	if code := streamStatus(t, h, "/api/v1/events/launcher?executor_id=other-exec", otherExec); code != http.StatusOK {
		t.Fatalf("own launcher stream (other executor) = %d, want 200", code)
	}
	code, body := clusterRequest(t, h, http.MethodGet, "/api/v1/events/launcher?executor_id=dsh",
		map[string]string{"Authorization": "Bearer " + otherExec}, nil)
	if code != http.StatusForbidden || body["error"] != "executor_mismatch" {
		t.Fatalf("cross-executor launcher subscription = %d %v, want 403 executor_mismatch", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodGet, "/api/v1/events/launcher",
		map[string]string{"Authorization": "Bearer " + otherExec}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("launcher subscription without executor_id = %d %v, want 403", code, body)
	}
}

// TestClaimAndSessionBoundEnforceExecutorBinding 覆盖 P1-3：claim/session-bound 身份绑定与已关闭 mt_* 拒绝。
func TestClaimAndSessionBoundEnforceExecutorBinding(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	taskID := h.createGroup("G-BIND-1")
	h.mustDo(http.MethodPost, "/api/v1/groups/G-BIND-1/start", h.archToken, nil, http.StatusOK)
	otherExec := makeTestNodeToken(t, h, "node-bind-other", RoleExecutor, "other-exec")

	code, body := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", otherExec, map[string]any{
		"executor": "other-exec", "session_id": "sess-cross",
	})
	if code != http.StatusForbidden || body["error"] != "executor_mismatch" {
		t.Fatalf("cross-executor claim = %d %v, want 403 executor_mismatch", code, body)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", h.execToken, map[string]any{
		"executor": "other-exec", "session_id": "sess-spoof",
	})
	if code != http.StatusForbidden || body["error"] != "executor_mismatch" {
		t.Fatalf("claim with spoofed executor name = %d %v, want 403 executor_mismatch", code, body)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", h.execToken, map[string]any{
		"executor": "dsh", "session_id": "sess-own",
	})
	if code != http.StatusOK {
		t.Fatalf("own executor claim = %d %v, want 200", code, body)
	}

	code, body = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-bound", otherExec, map[string]any{
		"session_id": "sess-cross",
	})
	if code != http.StatusForbidden {
		t.Fatalf("cross-executor session-bound = %d %v, want 403", code, body)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-bound", h.execToken, map[string]any{
		"session_id": "sess-bound",
	})
	if code != http.StatusOK {
		t.Fatalf("own executor session-bound = %d %v, want 200", code, body)
	}

	mtQueued := db.MergeTask{
		MergeTaskID:      "mt_bind_queued",
		SourceTaskID:     taskID,
		GroupID:          "G-BIND-1",
		SourceTaskBranch: "maesgate/G-BIND-1/task/" + taskID,
		TargetBaseBranch: "maesgate/G-BIND-1/base",
		TaskBaseCommit:   h.base,
		ExecutorID:       "dsh",
		Status:           "queued",
	}
	if err := h.server.store.CreateMergeTask(ctx, mtQueued); err != nil {
		t.Fatalf("seed queued merge task: %v", err)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/mt_bind_queued/session-bound", otherExec, map[string]any{
		"session_id": "sess-cross",
	})
	if code != http.StatusForbidden {
		t.Fatalf("cross-executor merge session-bound = %d %v, want 403", code, body)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/mt_bind_queued/session-bound", h.execToken, map[string]any{
		"session_id": "sess-mt",
	})
	if code != http.StatusOK {
		t.Fatalf("own executor merge session-bound = %d %v, want 200", code, body)
	}
	mtAfter, err := h.server.store.GetMergeTask(ctx, "mt_bind_queued")
	if err != nil || mtAfter.Status != "dispatched" {
		t.Fatalf("merge task after session-bound = %+v err=%v, want dispatched", mtAfter, err)
	}

	mtClosed := db.MergeTask{
		MergeTaskID:      "mt_bind_closed",
		SourceTaskID:     taskID,
		GroupID:          "G-BIND-1",
		SourceTaskBranch: "maesgate/G-BIND-1/task/" + taskID,
		TargetBaseBranch: "maesgate/G-BIND-1/base",
		TaskBaseCommit:   h.base,
		ExecutorID:       "dsh",
		Status:           "merged",
	}
	if err := h.server.store.CreateMergeTask(ctx, mtClosed); err != nil {
		t.Fatalf("seed closed merge task: %v", err)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/mt_bind_closed/session-bound", h.execToken, map[string]any{
		"session_id": "sess-closed",
	})
	if code != http.StatusConflict || helperErrCode(body) != "merge_task_closed" {
		t.Fatalf("closed merge session-bound = %d %v, want 409 merge_task_closed", code, body)
	}
}

// TestNodeHelloCannotSetAgentIDOnAuthorizedNode 覆盖 P1-10/P2-9：已授权节点的空 agent_id 不得被 hello 写入。
func TestNodeHelloCannotSetAgentIDOnAuthorizedNode(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	nodeID := "node-hello-empty-agent"
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id": nodeID, "role": RoleExecutor, "agent_id": "", "host_app": "dsh", "hostname": "host-a",
	})
	if code != http.StatusOK {
		t.Fatalf("initial hello = %d %v, want 200", code, body)
	}
	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/"+nodeID+"/approve",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("approve node = %d %v, want 200", code, approved)
	}
	stored, err := h.server.store.GetAgentNode(ctx, nodeID)
	if err != nil || stored.Status != "authorized" || stored.AgentID != "" {
		t.Fatalf("authorized node before spoof = %+v err=%v", stored, err)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id": nodeID, "role": RoleExecutor, "agent_id": "injected-agent", "host_app": "dsh", "hostname": "host-b",
	})
	if code != http.StatusConflict {
		t.Fatalf("authorized empty agent_id hello = %d %v, want 409", code, body)
	}
	stored, err = h.server.store.GetAgentNode(ctx, nodeID)
	if err != nil || stored.AgentID != "" {
		t.Fatalf("authorized node agent_id mutated: %+v err=%v", stored, err)
	}
}

// TestSlidingRenewalWritesBackSessionCookie 覆盖 P1-9：任一受保护路由触发续期时都要回写持久化 Cookie。
func TestSlidingRenewalWritesBackSessionCookie(t *testing.T) {
	h := newHarness(t)
	cookie, _ := clusterLoginAdmin(t, h, testClusterAdminKey)
	sid := strings.TrimPrefix(cookie, adminSessionCookie+"=")
	if sid == "" || sid == cookie {
		t.Fatalf("unexpected admin session cookie %q", cookie)
	}
	for _, path := range []string{"/api/v1/groups", "/api/v1/auth/nodes"} {
		shortExp := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339Nano)
		if _, err := h.server.store.DB().Exec(`UPDATE auth_sessions SET expires_at = ? WHERE session_id = ?`, shortExp, sid); err != nil {
			t.Fatalf("shorten session expiry: %v", err)
		}
		code, body, cookies := requestWithAdminCookie(t, h, http.MethodGet, path, cookie, nil)
		if code != http.StatusOK {
			t.Fatalf("%s = %d %v, want 200", path, code, body)
		}
		var renewed *http.Cookie
		for _, c := range cookies {
			if c.Name == adminSessionCookie {
				renewed = c
			}
		}
		if renewed == nil {
			t.Fatalf("%s did not write back renewed session cookie", path)
		}
		if renewed.Value != sid {
			t.Fatalf("%s rewrote cookie with session %q, want %q", path, renewed.Value, sid)
		}
		if renewed.MaxAge < int((29 * 24 * time.Hour).Seconds()) {
			t.Fatalf("%s renewed MaxAge = %d, want about 30d", path, renewed.MaxAge)
		}
		if expiresIn := time.Until(renewed.Expires); expiresIn < 29*24*time.Hour {
			t.Fatalf("%s renewed cookie expires in %s, want about 30d", path, expiresIn)
		}
	}
}

// TestSetAdminSessionCookieKeepsShortMaxAgeConsistent 覆盖 P2-10：剩余不足 60s 时 MaxAge 与 Expires 必须一致。
func TestSetAdminSessionCookieKeepsShortMaxAgeConsistent(t *testing.T) {
	exp := time.Now().UTC().Add(30 * time.Second)
	rr := httptest.NewRecorder()
	setAdminSessionCookie(rr, db.AuthSession{SessionID: "sid-short", ExpiresAt: exp.Format(time.RFC3339Nano)})
	resp := rr.Result()
	defer func() { _ = resp.Body.Close() }()
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("setAdminSessionCookie wrote %d cookies, want 1", len(cookies))
	}
	c := cookies[0]
	if c.MaxAge < 20 || c.MaxAge > 35 {
		t.Fatalf("short MaxAge = %d, want consistent with ~30s expiry", c.MaxAge)
	}
	if diff := math.Abs(float64(c.MaxAge) - time.Until(c.Expires).Seconds()); diff > 3 {
		t.Fatalf("MaxAge=%d inconsistent with Expires (%s), diff=%.2fs", c.MaxAge, c.Expires, diff)
	}
}

// TestExecutorRegisterAndHeartbeatEnforceIdentityBinding 确保执行器节点只能注册/续活自身 executor_id，
// 防止多 profile 误用同一凭据时将其他执行器标成假 online。
func TestExecutorRegisterAndHeartbeatEnforceIdentityBinding(t *testing.T) {
	h := newHarness(t)
	otherExec := makeTestNodeToken(t, h, "node-reg-other", RoleExecutor, "other-exec")

	// 1. 合法自注册与心跳
	code, body := h.do(http.MethodPost, "/api/v1/executors/register", h.execToken, map[string]any{
		"executor_id":  "dsh",
		"display_name": "DSH",
		"kind":         "dsh",
		"hostname":     "  dev-box-01  ",
	})
	if code != http.StatusOK {
		t.Fatalf("own executor register = %d %v, want 200", code, body)
	}
	registered, err := h.server.executors.Get(context.Background(), "dsh")
	if err != nil {
		t.Fatalf("get registered dsh executor: %v", err)
	}
	if registered.Hostname != "dev-box-01" {
		t.Fatalf("registered hostname = %q want trimmed dev-box-01", registered.Hostname)
	}
	code, body = h.do(http.MethodPost, "/api/v1/executors/dsh/heartbeat", h.execToken, nil)
	if code != http.StatusOK {
		t.Fatalf("own executor heartbeat = %d %v, want 200", code, body)
	}

	// 将 dsh 置回 offline，验证跨身份注册/心跳均被 403 拦截且不会篡改其在线状态
	if err := h.server.executors.MarkOffline(context.Background(), "dsh"); err != nil {
		t.Fatalf("mark dsh offline: %v", err)
	}
	code, body = h.do(http.MethodPost, "/api/v1/executors/register", otherExec, map[string]any{
		"executor_id":  "dsh",
		"display_name": "Spoofed DSH",
		"kind":         "dsh",
	})
	if code != http.StatusForbidden || body["error"] != "executor_mismatch" {
		t.Fatalf("cross-executor register = %d %v, want 403 executor_mismatch", code, body)
	}
	code, body = h.do(http.MethodPost, "/api/v1/executors/dsh/heartbeat", otherExec, nil)
	if code != http.StatusForbidden || body["error"] != "executor_mismatch" {
		t.Fatalf("cross-executor heartbeat = %d %v, want 403 executor_mismatch", code, body)
	}
	rec, err := h.server.executors.Get(context.Background(), "dsh")
	if err != nil {
		t.Fatalf("get dsh executor: %v", err)
	}
	if rec.Status != "offline" {
		t.Fatalf("dsh status after rejected spoof = %q, want offline", rec.Status)
	}
}

// TestExecutorHostnameListAndNodeFallback 覆盖 GET /api/v1/executors 返回注册 hostname 及 agent_nodes 回退来源设备。
func TestExecutorHostnameListAndNodeFallback(t *testing.T) {
	h := newHarness(t)
	code, body := h.do(http.MethodPost, "/api/v1/executors/register", h.execToken, map[string]any{
		"executor_id":  "dsh",
		"display_name": "DSH",
		"kind":         "dsh",
		"hostname":     "dev-box-01",
	})
	if code != http.StatusOK {
		t.Fatalf("register executor = %d %v, want 200", code, body)
	}
	code, hello := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id":  "node-host-fallback",
		"role":     RoleExecutor,
		"host_app": "dsh",
		"agent_id": "remote-exec",
		"hostname": "  worker-box  ",
	})
	if code != http.StatusOK {
		t.Fatalf("node hello = %d %v, want 200", code, hello)
	}
	code, list := h.do(http.MethodGet, "/api/v1/executors", h.archToken, nil)
	if code != http.StatusOK {
		t.Fatalf("list executors = %d %v, want 200", code, list)
	}
	raw, _ := list["executors"].([]any)
	foundRegistered := false
	foundFallback := false
	for _, item := range raw {
		m, _ := item.(map[string]any)
		if m["executor_id"] == "dsh" && m["hostname"] == "dev-box-01" {
			foundRegistered = true
		}
		if m["executor_id"] == "remote-exec" && m["hostname"] == "worker-box" && m["node_id"] == "node-host-fallback" {
			foundFallback = true
		}
	}
	if !foundRegistered {
		t.Fatalf("registered executor hostname missing from list: %+v", raw)
	}
	if !foundFallback {
		t.Fatalf("agent_nodes hostname fallback missing from list: %+v", raw)
	}
}
