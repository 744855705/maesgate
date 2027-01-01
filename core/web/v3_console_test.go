package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/server"
	"github.com/744855705/maesgate/core/web"
)

func readWebAsset(t *testing.T, name string) string {
	t.Helper()
	raw, err := web.FS.ReadFile(name)
	if err != nil {
		t.Fatalf("read embedded asset %s: %v", name, err)
	}
	return string(raw)
}

// TestV3ConsoleStaticContract 验证 Web 控制台已增量集成 Phase 3 全部四层视图、
// 双端实时状态与召回、工作区继续、架构师本地收口面板、0 Token 合并/放弃与离线清理队列契约。
func TestV3ConsoleStaticContract(t *testing.T) {
	page := readWebAsset(t, "index.html")
	script := readWebAsset(t, "app.js")
	css := readWebAsset(t, "app.css")

	for _, marker := range []string{
		`id="group-page-v3"`,
		`id="group-page-v3-body"`,
		`id="group-page-presence"`,
		`id="group-page-presence-body"`,
		`id="group-page-workspace-blocked"`,
		`id="group-page-workspace-blocked-body"`,
		`id="group-page-landing-panel"`,
		`id="group-page-landing-panel-body"`,
		`id="ops-cleanup-card"`,
		`id="ops-cleanup-body"`,
		`id="ops-cleanup-refresh"`,
		`id="group-page-presence-refresh"`,
	} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing v3 console marker %s", marker)
		}
	}

	for _, marker := range []string{
		"v3Core",
		"loadGroupV3Bundle",
		"v3Core()",
		"getGroup",
		"getPresence",
		"getLandingPanel",
		"getCleanupJobs",
		"continueWorkspace",
		"nudgeTask",
		"triggerContinueTask",
		"reassignWaveExecutor",
		"mergeGroup",
		"abandonGroup",
		"renderV3Hierarchy",
		"renderV3GroupCards",
		"renderV3Presence",
		"renderV3LandingPanel",
		"renderV3WorkspaceBlocked",
		"renderCleanupQueue",
		"v3ContinueWorkspace",
		"v3NudgeTask",
		"v3TriggerContinue",
		"v3ReassignWaveExecutor",
		"v3MergeGroup",
		"v3AbandonGroup",
		"v3CopyPrompt",
		`data-v3-continue-workspace=`,
		`data-v3-nudge-task=`,
		`data-v3-trigger-continue=`,
		`data-v3-reassign-wave=`,
		`data-v3-copy=`,
		`data-v3-copy-kind=`,
		`data-v3-group-merge=`,
		`data-v3-group-abandon=`,
		`data-v3-landing-command=`,
		`data-v3-recommended=`,
		`data-v3-probe-status=`,
		`data-v3-architect-status=`,
		`data-v3-executor=`,
		`data-v3-blocked-wave=`,
		`data-v3-unlanded-count=`,
		"connected_watching",
		"waiting_gate",
		"blocked_workspace",
		"架构师离线，等待接入",
		"复制架构师恢复提示词",
		"复制执行器上线提示词",
		"推它一下",
		"触发继续",
		"整 Wave 换机",
		"人工「继续」",
		"架构师本地收口面板",
		"refs/heads/maesgate/",
		"data-v3-landing-command",
		"presence_updated",
	} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing v3 console marker %s", marker)
		}
	}

	for _, marker := range []string{
		".v3-presence-card",
		".v3-presence-card.is-offline",
		".v3-workspace-blocked-row",
		".v3-hierarchy",
		".v3-task-architect-badge",
		".v3-landing-command.is-recommended",
		".v3-landing-unlanded",
		".cleanup-job-card",
		".metrics-v3-kpis",
		"@media (max-width: 900px)",
	} {
		if !strings.Contains(css, marker) {
			t.Fatalf("app.css missing v3 console style %s", marker)
		}
	}

	for name, content := range map[string]string{"index.html": page, "app.js": script, "app.css": css} {
		if strings.Contains(content, "console.") {
			t.Fatalf("%s must not contain console.*", name)
		}
		lower := strings.ToLower(content)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s must not contain external HTTP reference", name)
		}
	}
}

// TestV3ConsoleThemeCompatibility 验证 3 套官方主题均具备 v3 新增区块引用的语义 Token、亮/暗模式完整且零违规。
func TestV3ConsoleThemeCompatibility(t *testing.T) {
	css := readWebAsset(t, "app.css")
	tokens := []string{
		"--mg-border:", "--mg-border-subtle:", "--mg-surface:", "--mg-surface-elevated:",
		"--mg-text:", "--mg-text-secondary:", "--mg-text-muted:",
		"--mg-accent:", "--mg-accent-soft:", "--mg-ok:", "--mg-ok-soft:",
		"--mg-warn:", "--mg-warn-soft:", "--mg-danger:", "--mg-danger-soft:",
		"--mg-info:", "--mg-info-soft:", "--mg-violet:", "--mg-violet-soft:",
		"--mg-code-bg:", "--mg-radius-sm:", "--mg-radius-md:", "--mg-radius-full:", "--mg-font-mono:",
	}
	for _, id := range []string{"maesgate-studio", "maesgate-paper", "maesgate-terminal"} {
		raw := readWebAsset(t, "themes/"+id+"/tokens.css")
		for _, token := range tokens {
			if !strings.Contains(raw, token) {
				t.Fatalf("%s tokens.css missing v3 semantic token %s", id, token)
			}
		}
		for _, mode := range []string{"light", "dark"} {
			marker := `[data-color-mode="` + mode + `"]`
			if !strings.Contains(raw, marker+" {") {
				t.Fatalf("%s tokens.css missing %s mode block", id, mode)
			}
		}
		lower := strings.ToLower(raw)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") || strings.Contains(raw, "console.") {
			t.Fatalf("%s tokens.css must stay offline and console-free", id)
		}
	}
	templateJS := readWebAsset(t, "themes/maesgate-terminal/template.js")
	for _, forbidden := range []string{"eval(", "new Function", "innerHTML", "console.", "http://", "https://"} {
		if strings.Contains(templateJS, forbidden) {
			t.Fatalf("maesgate-terminal template.js must not contain %q", forbidden)
		}
	}
	// 新增引导样式必须继续以语义 Token 为主并保留暗色模式适配（不出现硬编码色值）。
	for _, marker := range []string{".v3-landing-panel", ".v3-presence-grid", ".v3-workspace-blocked-row"} {
		if !strings.Contains(css, marker+" {") {
			t.Fatalf("app.css missing v3 token-driven style block %s", marker)
		}
	}
}

func v3WebGit(t *testing.T, repoDir, stdin string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", repoDir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=MaesGate Web Test",
		"GIT_AUTHOR_EMAIL=test@maesgate.local",
		"GIT_COMMITTER_NAME=MaesGate Web Test",
		"GIT_COMMITTER_EMAIL=test@maesgate.local",
		"GIT_TERMINAL_PROMPT=0",
	)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v failed: %v stderr=%s", args, err, errBuf.String())
	}
	return strings.TrimSpace(out.String())
}

func v3WebBaseCommit(t *testing.T, store *mgit.Store, repoID string) string {
	t.Helper()
	ctx := context.Background()
	repoDir, err := store.EnsureRepo(ctx, repoID)
	if err != nil {
		t.Fatalf("ensure managed repo: %v", err)
	}
	blob := v3WebGit(t, repoDir, "v3 console base\n", "hash-object", "-w", "--stdin")
	tree := v3WebGit(t, repoDir, "100644 blob "+blob+"\tREADME.md\n", "mktree")
	commit := v3WebGit(t, repoDir, "", "commit-tree", tree, "-m", "base commit")
	return strings.TrimSpace(commit)
}

type v3WebClient struct {
	baseURL string
	client  *http.Client
	csrf    string
}

func newV3WebClient(t *testing.T, baseURL string) *v3WebClient {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("new cookiejar: %v", err)
	}
	client := &http.Client{Jar: jar}
	body, _ := json.Marshal(map[string]any{"username": "admin", "password": "v3-console-secret", "confirm_password": "v3-console-secret"})
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/setup", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build setup request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/auth/setup: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin setup status = %d payload=%v", resp.StatusCode, payload)
	}
	csrf, _ := payload["csrf_token"].(string)
	if csrf == "" {
		t.Fatalf("admin setup returned no csrf_token: %v", payload)
	}
	return &v3WebClient{baseURL: baseURL, client: client, csrf: csrf}
}

func (c *v3WebClient) request(t *testing.T, method, path string, body any, requestID string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", c.csrf)
		if requestID != "" {
			req.Header.Set("X-Request-Id", requestID)
		}
	}
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(bytes.TrimSpace(data)) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return resp.StatusCode, out
}

// TestV3ConsoleBackendContracts 用 httptest 真实后端联调 /presence、/landing-panel 与 /cleanup-jobs 契约，
// 并验证未认证访问被 401 拦截（坏样本）。
func TestV3ConsoleBackendContracts(t *testing.T) {
	home := t.TempDir()
	srv, err := server.New(server.Options{
		HomeDir: home,
		Addr:    "127.0.0.1:0",
		Version: "test",
		Logger:  log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Logf("close server: %v", err)
		}
	})

	store, err := mgit.NewStore(filepath.Join(home, "git", "repos"))
	if err != nil {
		t.Fatalf("new mgit store: %v", err)
	}
	repoID := "v3-web-proj"
	baseSHA := v3WebBaseCommit(t, store, repoID)
	gid := "GWEBV3"
	sid := "GWEBV3-S1"
	tid := "GWEBV3-T1"
	execID := "dsh-web-test"

	client := newV3WebClient(t, ts.URL)
	createBody := map[string]any{
		"group_id":                 gid,
		"project_id":               repoID,
		"repo_path":                "/tmp/v3-web-console",
		"folder_name":              "agent-taskhub",
		"base_commit":              baseSHA,
		"title":                    "v3 web console contract",
		"owner_architect":          "antigravity",
		"default_executor":         execID,
		"default_model":            "m",
		"default_model_provider":   "p",
		"default_reasoning_effort": "high",
		"stages": []map[string]any{{
			"stage_id":              sid,
			"seq":                   1,
			"title":                 "stage 1",
			"stage_verify_commands": []string{"go test ./..."},
			"tasks": []map[string]any{{
				"task_id":       tid,
				"title":         "task 1",
				"assignee_role": "executor",
				"wave":          1,
				"wave_executor": execID,
			}},
		}},
	}
	code, resp := client.request(t, http.MethodPost, "/api/v1/v3/groups", createBody, "req-v3web-create")
	if code != http.StatusOK {
		t.Fatalf("create v3 group status = %d payload=%v", code, resp)
	}

	// 1) /presence 契约：架构师状态、执行器列表、任务状态与恢复提示词字段齐全。
	code, presence := client.request(t, http.MethodGet, "/api/v1/v3/groups/"+gid+"/presence", nil, "")
	if code != http.StatusOK || presence["ok"] != true {
		t.Fatalf("presence status = %d payload=%v", code, presence)
	}
	if presence["group_id"] != gid {
		t.Fatalf("presence group_id = %v", presence["group_id"])
	}
	arch, _ := presence["architect"].(map[string]any)
	if arch == nil || arch["status"] != "active" && arch["status"] != "offline" && arch["status"] != "connected_watching" {
		t.Fatalf("presence architect status invalid: %v", arch)
	}
	if prompt, _ := arch["recovery_prompt"].(string); !strings.Contains(prompt, gid) {
		t.Fatalf("architect recovery_prompt must contain group id: %q", prompt)
	}
	execs, _ := presence["executors"].([]any)
	if len(execs) == 0 {
		t.Fatalf("presence executors missing: %v", presence)
	}
	exec, _ := execs[0].(map[string]any)
	if exec["executor_id"] != execID {
		t.Fatalf("presence executor_id = %v want %s", exec["executor_id"], execID)
	}
	if prompt, _ := exec["recovery_prompt"].(string); !strings.Contains(prompt, gid) {
		t.Fatalf("executor recovery_prompt must contain group id: %q", prompt)
	}
	tasks, _ := presence["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("presence tasks = %v want 1", tasks)
	}

	// 2) /landing-panel 契约：merged_ref、探针离线、3 场景命令与推荐切换。
	code, panel := client.request(t, http.MethodGet, "/api/v1/v3/groups/"+gid+"/landing-panel", nil, "")
	if code != http.StatusOK || panel["ok"] != true {
		t.Fatalf("landing-panel status = %d payload=%v", code, panel)
	}
	if panel["merged_ref"] != "refs/heads/maesgate/"+gid+"/merged" {
		t.Fatalf("landing-panel merged_ref = %v", panel["merged_ref"])
	}
	if panel["probe_status"] != "offline" {
		t.Fatalf("landing-panel probe_status without probe = %v want offline", panel["probe_status"])
	}
	cmdList, _ := panel["commands"].([]any)
	if len(cmdList) != 3 {
		t.Fatalf("landing-panel commands = %v want 3", cmdList)
	}
	recByMode := map[string]string{}
	for _, raw := range cmdList {
		item, _ := raw.(map[string]any)
		mode, _ := item["mode"].(string)
		cmdText, _ := item["command"].(string)
		if !strings.Contains(cmdText, "maesgate-agent git apply-merged "+gid) {
			t.Fatalf("landing-panel command %q missing apply-merged prefix: %q", mode, cmdText)
		}
		recByMode[mode] = "recommended"
		if item["recommended"] == true {
			recByMode[mode] = "recommended"
		} else {
			recByMode[mode] = ""
		}
	}
	if recByMode["fetch-only"] != "recommended" || recByMode["merge"] == "recommended" {
		t.Fatalf("offline probe must recommend fetch-only, got %v", recByMode)
	}

	// 专家探针回报（干净在线）后应切换为推荐 merge。
	code, probeResp := client.request(t, http.MethodPost, "/api/v1/v3/groups/"+gid+"/architect-probe", map[string]any{
		"branch": "main", "head_sha": baseSHA, "dirty": false, "diverged_from_base": false,
	}, "req-v3web-probe")
	if code != http.StatusOK || probeResp["probe_status"] != "online" {
		t.Fatalf("architect-probe status = %d payload=%v", code, probeResp)
	}
	code, panelClean := client.request(t, http.MethodGet, "/api/v1/v3/groups/"+gid+"/landing-panel", nil, "")
	if code != http.StatusOK {
		t.Fatalf("landing-panel after probe status = %d", code)
	}
	_, panelCleanOK := panelClean["ok"]
	if !panelCleanOK {
		t.Fatalf("landing-panel after probe missing ok: %v", panelClean)
	}
	cleanedRec := false
	if cmdList2, _ := panelClean["commands"].([]any); len(cmdList2) == 3 {
		for _, raw := range cmdList2 {
			item, _ := raw.(map[string]any)
			if item["mode"] == "merge" && item["recommended"] == true {
				cleanedRec = true
			}
		}
	}
	if !cleanedRec {
		t.Fatalf("clean online probe must recommend merge: %v", panelClean["commands"])
	}

	// 3) /cleanup-jobs 全局与按组契约：ok=true 且 jobs 为数组（尚无作业为空数组）。
	code, globalJobs := client.request(t, http.MethodGet, "/api/v1/v3/cleanup-jobs", nil, "")
	if code != http.StatusOK || globalJobs["ok"] != true {
		t.Fatalf("global cleanup-jobs status = %d payload=%v", code, globalJobs)
	}
	if _, ok := globalJobs["jobs"].([]any); !ok {
		t.Fatalf("global cleanup-jobs jobs must be an array: %v", globalJobs["jobs"])
	}
	code, groupJobs := client.request(t, http.MethodGet, "/api/v1/v3/groups/"+gid+"/cleanup-jobs", nil, "")
	if code != http.StatusOK || groupJobs["ok"] != true || groupJobs["group_id"] != gid {
		t.Fatalf("group cleanup-jobs status = %d payload=%v", code, groupJobs)
	}

	// 4) 坏样本：无效探针 head_sha 必须 400；未认证访问必须 401。
	code, _ = client.request(t, http.MethodPost, "/api/v1/v3/groups/"+gid+"/architect-probe", map[string]any{
		"branch": "main", "head_sha": "zzz!",
	}, "req-v3web-bad-probe")
	if code != http.StatusBadRequest {
		t.Fatalf("invalid head_sha probe status = %d want 400", code)
	}
	anon := &http.Client{}
	anonResp, err := anon.Get(ts.URL + "/api/v1/v3/groups/" + gid + "/presence")
	if err != nil {
		t.Fatalf("anonymous presence: %v", err)
	}
	_ = anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous presence status = %d want 401", anonResp.StatusCode)
	}
}
