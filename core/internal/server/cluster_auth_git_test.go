package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/mgit"
)

const testClusterAdminKey = "cluster-test-admin-key"

// clusterRequest 发起一次可自定义请求头的 HTTP 请求，返回状态码与解析后的 JSON。
func clusterRequest(t *testing.T, h *harness, method, path string, headers map[string]string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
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
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed
}

// clusterLoginAdmin 初始化 Admin Key 并登录，返回 Cookie 与 CSRF Token。
func clusterLoginAdmin(t *testing.T, h *harness, adminKey string) (string, string) {
	t.Helper()
	if _, err := h.server.authSvc.InitAdminKey(context.Background(), adminKey); err != nil {
		t.Fatalf("init admin key: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"admin_key": adminKey})
	if err != nil {
		t.Fatalf("encode login: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, h.http.URL+"/api/v1/auth/login", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build login request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin login: got %d (%v)", resp.StatusCode, payload)
	}
	cookie := ""
	for _, c := range resp.Cookies() {
		if c.Name == adminSessionCookie {
			cookie = c.Name + "=" + c.Value
		}
	}
	if cookie == "" {
		t.Fatalf("admin login did not set %s cookie", adminSessionCookie)
	}
	csrf, _ := payload["csrf_token"].(string)
	if csrf == "" {
		t.Fatalf("admin login returned no csrf_token: %v", payload)
	}
	return cookie, csrf
}

type clusterSSEEvent struct {
	name string
	data string
}

// openClusterSSE 订阅一条 SSE 流并把事件交给通道。
func openClusterSSE(t *testing.T, h *harness, path string) (<-chan clusterSSEEvent, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.http.URL+path, nil)
	if err != nil {
		cancel()
		t.Fatalf("build SSE request: %v", err)
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open SSE %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("SSE %s returned %d", path, resp.StatusCode)
	}
	events := make(chan clusterSSEEvent, 16)
	go func() {
		defer close(events)
		defer func() { _ = resp.Body.Close() }()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		eventName := ""
		for scanner.Scan() {
			line := strings.TrimRight(scanner.Text(), "\r")
			switch {
			case strings.HasPrefix(line, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				select {
				case events <- clusterSSEEvent{name: eventName, data: data}:
				default:
				}
				eventName = ""
			}
		}
	}()
	t.Cleanup(cancel)
	return events, cancel
}

func waitClusterSSE(t *testing.T, events <-chan clusterSSEEvent, want string) clusterSSEEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("SSE stream closed before event %q", want)
			}
			if ev.name == want {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE event %q", want)
		}
	}
}

// setupClusterHookHelper 让 Managed Git 裸仓的 pre-receive shim 调用本测试二进制的
// Go hook 子进程（生产环境由 maesgate git hook pre-receive 承担同一逻辑）。
func setupClusterHookHelper(t *testing.T, h *harness) {
	t.Helper()
	binary := os.Args[0]
	quoted := "'" + strings.ReplaceAll(binary, "'", `'\''`) + "'"
	script := filepath.Join(t.TempDir(), "pre-receive-helper.sh")
	content := "#!/bin/sh\nMAESGATE_TEST_PRE_RECEIVE_HELPER=1 exec " + quoted + " -test.run='^TestPreReceiveHookSubprocess$'\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write hook helper script: %v", err)
	}
	if err := h.server.mgitStore.SetHookCommand(script); err != nil {
		t.Fatalf("set hook command: %v", err)
	}
}

// TestPreReceiveHookSubprocess 是测试用 hook 子进程入口；正常测试轮直接返回。
func TestPreReceiveHookSubprocess(t *testing.T) {
	if os.Getenv("MAESGATE_TEST_PRE_RECEIVE_HELPER") != "1" {
		return
	}
	if err := RunPreReceiveHook(context.Background(), PreReceiveHookOptions{Stdin: os.Stdin}); err != nil {
		fmt.Fprintf(os.Stderr, "pre-receive: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// createExecutorNode 注册并授权一个 executor 节点，返回明文 Node Token。
func createExecutorNode(t *testing.T, h *harness, nodeID, agentID string) string {
	t.Helper()
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id":           nodeID,
		"role":              "executor",
		"agent_id":          agentID,
		"host_app":          "dsh",
		"hostname":          "host-" + nodeID,
		"agent_cli_version": "1.0.0",
		"git_version":       "2.40.0",
		"capabilities":      []string{"git", "preflight"},
	})
	if code != http.StatusOK {
		t.Fatalf("node hello: got %d (%v)", code, body)
	}
	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/"+nodeID+"/approve",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("node approve: got %d (%v)", code, approved)
	}
	token, _ := approved["node_token"].(string)
	if !strings.HasPrefix(token, "mgn_") {
		t.Fatalf("approve returned invalid node token: %v", approved)
	}
	return token
}

// runGitRaw 执行 git 并返回联合输出与错误，供预期失败的断言使用。
func runGitRaw(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func gitPushHTTP(dir, url, refspec string, configs ...string) (string, error) {
	args := make([]string, 0, len(configs)*2+3)
	for _, cfg := range configs {
		args = append(args, "-c", cfg)
	}
	args = append(args, "push", url, refspec)
	return runGitRaw(dir, args...)
}

// TestClusterAdminLoginSessionAndCSRF 覆盖管理员登录/CSRF/登出与角色隔离。
func TestClusterAdminLoginSessionAndCSRF(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.authSvc.InitAdminKey(context.Background(), testClusterAdminKey); err != nil {
		t.Fatalf("init admin key: %v", err)
	}
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/login", nil, map[string]any{"admin_key": "wrong-key"})
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong admin key: got %d want 401 (%v)", code, body)
	}
	cookie, csrf := clusterLoginAdmin(t, h, testClusterAdminKey)
	code, me := clusterRequest(t, h, http.MethodGet, "/api/v1/auth/me", map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusOK || me["admin_id"] != "admin" || me["csrf_token"] != csrf {
		t.Fatalf("auth/me: got %d (%v)", code, me)
	}
	// 写接口缺少 CSRF 必须 403。
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-missing/revoke",
		map[string]string{"Cookie": cookie}, map[string]any{})
	if code != http.StatusForbidden || helperErrCode(body) != "csrf_invalid" {
		t.Fatalf("missing csrf: got %d (%v)", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-missing/revoke",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusNotFound {
		t.Fatalf("revoke missing node with csrf: got %d (%v)", code, body)
	}
	// 执行器静态 Token 不得进入管理员端点。
	code, _ = clusterRequest(t, h, http.MethodGet, "/api/v1/auth/nodes",
		map[string]string{"Authorization": "Bearer " + h.execToken}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("executor token on admin endpoint: got %d want 403", code)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/logout",
		map[string]string{"Cookie": cookie}, map[string]any{})
	if code != http.StatusForbidden || helperErrCode(body) != "csrf_invalid" {
		t.Fatalf("logout without csrf: got %d (%v)", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/logout",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("logout: got %d (%v)", code, body)
	}
	code, _ = clusterRequest(t, h, http.MethodGet, "/api/v1/auth/me", map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("auth/me after logout: got %d want 401", code)
	}
}

// TestClusterNodeChannelAChannelBPairingAndRevoke 覆盖通道 A 一键授权推送、通道 B
// 配对码兑换、轮换/吊销后旧 Token 立即 401 与节点筛选。
func TestClusterNodeChannelAChannelBPairingAndRevoke(t *testing.T) {
	h := newHarness(t)
	code, hello := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id":           "node-a",
		"role":              "executor",
		"agent_id":          "agent-a",
		"host_app":          "dsh",
		"hostname":          "host-a",
		"agent_cli_version": "1.0.0",
		"git_version":       "2.40.0",
		"capabilities":      []string{"git", "preflight"},
	})
	if code != http.StatusOK {
		t.Fatalf("node hello: got %d (%v)", code, hello)
	}
	pendingToken, _ := hello["pending_token"].(string)
	if !strings.HasPrefix(pendingToken, "mgw_") {
		t.Fatalf("hello returned invalid pending_token: %v", hello)
	}
	if hello["status"] != "pending" {
		t.Fatalf("new node status = %v, want pending", hello["status"])
	}

	events, cancel := openClusterSSE(t, h, "/api/v1/nodes/pending/stream?pending_token="+pendingToken)
	waitClusterSSE(t, events, "pending")

	cookie, csrf := clusterLoginAdmin(t, h, testClusterAdminKey)
	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/approve",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("approve node: got %d (%v)", code, approved)
	}
	token1, _ := approved["node_token"].(string)
	if !strings.HasPrefix(token1, "mgn_") {
		t.Fatalf("approve returned invalid token: %v", approved)
	}
	if pushed, _ := approved["pushed"].(bool); !pushed {
		t.Fatalf("approve did not report channel-A push delivery: %v", approved)
	}
	authorized := waitClusterSSE(t, events, "node_authorized")
	pushedPayload := map[string]any{}
	if err := json.Unmarshal([]byte(authorized.data), &pushedPayload); err != nil {
		t.Fatalf("decode node_authorized payload: %v (%q)", err, authorized.data)
	}
	if pushedPayload["node_token"] != token1 || pushedPayload["node_id"] != "node-a" {
		t.Fatalf("channel-A payload mismatch: %v", pushedPayload)
	}
	cancel()

	code, confirmed := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token1}, map[string]any{})
	if code != http.StatusOK || confirmed["confirmed"] != true {
		t.Fatalf("confirm with node token: got %d (%v)", code, confirmed)
	}

	code, pairing := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/pairing-code",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{"role": "executor"})
	if code != http.StatusOK {
		t.Fatalf("pairing-code: got %d (%v)", code, pairing)
	}
	pairingCode, _ := pairing["pairing_code"].(string)
	if !strings.HasPrefix(pairingCode, "mgp_") {
		t.Fatalf("invalid pairing code: %v", pairing)
	}
	code, exchanged := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/exchange", nil, map[string]any{
		"pairing_code": pairingCode,
		"node_id":      "node-a",
	})
	if code != http.StatusOK {
		t.Fatalf("pairing-code exchange: got %d (%v)", code, exchanged)
	}
	token2, _ := exchanged["node_token"].(string)
	if !strings.HasPrefix(token2, "mgn_") {
		t.Fatalf("exchange returned invalid token: %v", exchanged)
	}
	// 配对码只能消费一次。
	code, replay := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/exchange", nil, map[string]any{
		"pairing_code": pairingCode,
		"node_id":      "node-a",
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("pairing code replay: got %d want 401 (%v)", code, replay)
	}
	// 通道 B 兑换会吊销旧凭证。
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token1}, map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("old node token after exchange: got %d want 401", code)
	}

	// 节点筛选。
	code, list := clusterRequest(t, h, http.MethodGet, "/api/v1/auth/nodes?status=authorized&role=executor&online=true&q=host-a",
		map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusOK {
		t.Fatalf("list nodes: got %d (%v)", code, list)
	}
	if count, _ := list["count"].(float64); count < 1 {
		t.Fatalf("filtered node list should contain node-a: %v", list)
	}

	// 轮换后旧 Token 立即失效。
	code, rotated := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/rotate",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("rotate node: got %d (%v)", code, rotated)
	}
	token3, _ := rotated["node_token"].(string)
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token2}, map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("old token after rotate: got %d want 401", code)
	}
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token3}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("rotated token confirm: got %d want 200", code)
	}

	// 吊销后 Node Token 立即 401。
	code, revoked := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/revoke",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("revoke node: got %d (%v)", code, revoked)
	}
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token3}, map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("revoked token confirm: got %d want 401", code)
	}
}

// TestClusterWorkspacePreflight 覆盖工作区预检落库、K1 驳回与 K3 通过。
func TestClusterWorkspacePreflight(t *testing.T) {
	h := newHarness(t)
	nodeToken := createExecutorNode(t, h, "node-preflight", "agent-preflight")
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/workspaces/preflight",
		map[string]string{"Authorization": "Bearer " + nodeToken}, map[string]any{
			"folder_name":       "demo",
			"folder_exists":     false,
			"expected_folder":   "demo",
			"is_git_repo":       true,
			"agent_cli_version": "1.0.0",
			"git_version":       "2.40.0",
		})
	if code != http.StatusOK {
		t.Fatalf("preflight: got %d (%v)", code, body)
	}
	if ok, _ := body["ok"].(bool); ok {
		t.Fatalf("missing folder must fail K1: %v", body)
	}
	preflight, _ := body["preflight"].(map[string]any)
	if preflight["code"] != mgit.CodeWorkspaceFolderMissing {
		t.Fatalf("preflight code = %v, want %s", preflight["code"], mgit.CodeWorkspaceFolderMissing)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/workspaces/preflight",
		map[string]string{"Authorization": "Bearer " + nodeToken}, map[string]any{
			"workspace_id":                        "ws-1",
			"folder_name":                         "demo",
			"folder_exists":                       true,
			"expected_folder":                     "demo",
			"is_git_repo":                         true,
			"repo_fingerprint":                    "fp-1",
			"expected_fingerprint":                "fp-1",
			"agent_cli_version":                   "1.0.0",
			"git_version":                         "2.40.0",
			"phase":                               "k3",
			"task_id":                             "G1-T01",
			"group_id":                            "G1",
			"task_base_commit":                    "aaa",
			"head_commit":                         "bbb",
			"current_group_base_tip":              "ccc",
			"task_base_is_ancestor_of_head":       true,
			"task_base_is_ancestor_of_group_base": true,
			"expected_task_id":                    "G1-T01",
		})
	if code != http.StatusOK {
		t.Fatalf("preflight k3: got %d (%v)", code, body)
	}
	if ok, _ := body["ok"].(bool); !ok {
		t.Fatalf("K3 with valid lineage must pass: %v", body)
	}
	workspace, _ := body["workspace"].(map[string]any)
	if workspace["node_id"] != "node-preflight" || workspace["workspace_id"] != "ws-1" {
		t.Fatalf("workspace snapshot not persisted as expected: %v", workspace)
	}
}

// TestClusterSmartHTTPPushAndHookPolicy 覆盖 Smart HTTP 推送成功、base 无授权被
// Go hook 拒绝、越界任务分支被拒绝与匿名访问 401。
func TestClusterSmartHTTPPushAndHookPolicy(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	nodeToken := createExecutorNode(t, h, "node-push", "dsh")
	spoofToken := createExecutorNode(t, h, "node-spoof", "dsh-spoof")

	taskID := h.createGroup("G080")
	h.startGroup("G080")
	h.finishTask("G080", taskID, "sess-push")

	work := t.TempDir()
	runGit(t, work, "init", "-b", "main")
	runGit(t, work, "config", "user.name", "MaesGate Test")
	runGit(t, work, "config", "user.email", "test@maesgate.local")
	if err := os.WriteFile(filepath.Join(work, "push.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write push file: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "push commit")
	headSHA := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	gitURL := h.http.URL + "/git/G080.git"
	authConfig := "http.extraHeader=Authorization: Bearer " + nodeToken

	// 坏样本：伪造他人任务的 Group/Task 请求头必须 403，不能改写认证身份。
	code, body := clusterRequest(t, h, http.MethodGet, "/git/G080.git/info/refs?service=git-receive-pack",
		map[string]string{
			"Authorization": "Bearer " + spoofToken,
			groupIDHeader:   "G080",
			taskIDHeader:    taskID,
		}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("spoofed group/task headers: got %d want 403 (%v)", code, body)
	}
	// 坏样本：声明不存在的 task 同样 403。
	code, body = clusterRequest(t, h, http.MethodGet, "/git/G080.git/info/refs?service=git-receive-pack",
		map[string]string{
			"Authorization": "Bearer " + nodeToken,
			groupIDHeader:   "G080",
			taskIDHeader:    "G080-T99",
		}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("nonexistent task claim: got %d want 403 (%v)", code, body)
	}

	// 注释：匿名访问必须 401。
	anonResp, err := http.Get(gitURL + "/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("anonymous git request: %v", err)
	}
	_ = anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous smart http: got %d want 401", anonResp.StatusCode)
	}

	// 未携带一次性 approval_id 推任务分支必须被服务端 pre-receive 无条件拒绝（零 v2 旁路）。
	out, err := gitPushHTTP(work, gitURL, "HEAD:refs/heads/maesgate/G080/task/G080-T01", authConfig,
		"http.extraHeader="+groupIDHeader+": G080",
		"http.extraHeader="+taskIDHeader+": G080-T01")
	if err == nil {
		t.Fatalf("task push without approval credential unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "credential") {
		t.Fatalf("expected credential rejection, got:\n%s", out)
	}

	// 执行器推送 base 必须被 hook 拒绝（base 仅允许架构师建组创建一次且不可变）。
	out, err = gitPushHTTP(work, gitURL, "HEAD:refs/heads/maesgate/G080/base", authConfig)
	if err == nil {
		t.Fatalf("executor base push unexpectedly succeeded:\n%s", out)
	}

	// 写入他人任务分支必须被拒绝。
	out, err = gitPushHTTP(work, gitURL, "HEAD:refs/heads/maesgate/G080/task/G080-T02", authConfig)
	if err == nil {
		t.Fatalf("cross-task push unexpectedly succeeded:\n%s", out)
	}
	_ = headSHA
}
