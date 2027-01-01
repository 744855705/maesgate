package agentui_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/agentui"
)

func newTestUI(t *testing.T) (*agentcli.Store, string) {
	t.Helper()
	store, err := agentcli.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "dsh", Role: agentcli.RoleExecutor}); err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	ui, err := agentui.New(store)
	if err != nil {
		t.Fatalf("agentui.New: %v", err)
	}
	ui.SetVersion("0.2.0-test")
	testServer := httptest.NewServer(ui.Handler())
	t.Cleanup(testServer.Close)
	return store, testServer.URL
}

func apiCall(t *testing.T, method, endpoint string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, endpoint, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	return resp.StatusCode, payload
}

func rawCall(t *testing.T, method, endpoint string, body any) (int, http.Header, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, endpoint, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, resp.Header, raw
}

func findObjectBy(t *testing.T, list []any, key, want string) map[string]any {
	t.Helper()
	for _, item := range list {
		object, ok := item.(map[string]any)
		if ok && object[key] == want {
			return object
		}
	}
	t.Fatalf("object with %s=%q not found in %#v", key, want, list)
	return nil
}

func writeBridgeCredential(t *testing.T, store *agentcli.Store, agentID, nodeID, role, serverURL, token string) string {
	t.Helper()
	dir := filepath.Join(store.StateDir(), "credentials")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir credentials: %v", err)
	}
	path := filepath.Join(dir, "bridge-"+agentID+".json")
	payload := map[string]any{
		"node_id":    nodeID,
		"agent_id":   agentID,
		"role":       role,
		"server_url": serverURL,
		"node_token": token,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal bridge credential: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write bridge credential: %v", err)
	}
	return path
}

func configureTestGit(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	config := filepath.Join(home, "gitconfig")
	content := "[user]\n\tname = MaesGate Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n[commit]\n\tgpgsign = false\n[protocol \"file\"]\n\tallow = always\n"
	if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_AUTHOR_NAME", "MaesGate Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "MaesGate Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("MAESGATE_AGENT_STATE_DIR", "")
}

func runGitForTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func unusedLocalURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close ephemeral listener: %v", err)
	}
	return "http://" + addr
}

type fakeHubState struct {
	mu                sync.Mutex
	token             string
	executors         []map[string]any
	helloCalls        int
	helloPayloads     []map[string]any
	preflightCalls    int
	preflightPayloads []map[string]any
	branchDeletes     []string
}

func startFakeHub(t *testing.T, state *fakeHubState) *httptest.Server {
	t.Helper()
	handle := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		authorized := strings.TrimSpace(r.Header.Get("Authorization")) == "Bearer "+state.token
		switch {
		case r.URL.Path == "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"2.0.0","protocol_version":"v1"}`))
		case r.URL.Path == "/api/v1/executors":
			if !authorized {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
				return
			}
			state.mu.Lock()
			executors := state.executors
			state.mu.Unlock()
			if executors == nil {
				executors = []map[string]any{{
					"executor_id": "dsh-web", "display_name": "DeepSeek Harness (web)",
					"kind": "dsh", "profile": "web", "status": "online",
					"auth_status": "authorized", "node_id": "node-dsh-web",
					"hostname": "local-host", "active_tasks": 1,
					"models":       []map[string]any{{"id": "model-a"}},
					"last_seen_at": "2026-12-30T08:10:24Z",
				}}
			}
			raw, _ := json.Marshal(map[string]any{"ok": true, "executors": executors})
			_, _ = w.Write(raw)
		case r.URL.Path == "/api/v1/nodes/hello":
			raw, _ := io.ReadAll(r.Body)
			payload := map[string]any{}
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &payload)
			}
			state.mu.Lock()
			state.helloCalls++
			state.helloPayloads = append(state.helloPayloads, payload)
			state.mu.Unlock()
			nodeID, _ := payload["node_id"].(string)
			if strings.TrimSpace(nodeID) == "" {
				nodeID = "node-created"
			}
			rawOut, _ := json.Marshal(map[string]any{"ok": true, "node_id": nodeID, "status": "authorized"})
			_, _ = w.Write(rawOut)
		case r.URL.Path == "/api/v1/workspaces/preflight":
			if !authorized {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
				return
			}
			raw, _ := io.ReadAll(r.Body)
			payload := map[string]any{}
			_ = json.Unmarshal(raw, &payload)
			state.mu.Lock()
			state.preflightCalls++
			state.preflightPayloads = append(state.preflightPayloads, payload)
			state.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"preflight":{"code":"preflight_ok"},"workspace":{"folder_name":"demo"}}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/groups/") && strings.Contains(r.URL.Path, "/git/branches/"):
			if !authorized {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
				return
			}
			state.mu.Lock()
			state.branchDeletes = append(state.branchDeletes, r.URL.Path)
			state.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"deleted":true,"branch":"deleted"}`))
		default:
			http.NotFound(w, r)
		}
	}
	return httptest.NewServer(http.HandlerFunc(handle))
}

func TestSettingsPageHasNoExternalReferences(t *testing.T) {
	_, baseURL := newTestUI(t)
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	html := string(raw)
	for _, forbidden := range []string{"http://", "https://", "//cdn", "@import"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("settings page must not reference external assets, found %q", forbidden)
		}
	}
	refs := extractLocalAssetRefs(html)
	if len(refs) == 0 {
		t.Fatal("settings page must reference local static assets")
	}
	for _, ref := range refs {
		if !strings.HasPrefix(ref, "/") && !strings.HasPrefix(ref, "data:") {
			t.Fatalf("settings page must only reference local assets, found %q", ref)
		}
	}
	for _, required := range []string{"Hub 绑定", "本机身份", "等待一键授权", "粘贴配对码", "测试连接", "解绑"} {
		if !strings.Contains(html, required) {
			t.Fatalf("settings page missing required control text %q", required)
		}
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("CSP header missing loopback-only default-src: %q", csp)
	}
}

func extractLocalAssetRefs(html string) []string {
	re := regexp.MustCompile(`(?:src|href)="([^"]+)"`)
	seen := map[string]bool{}
	refs := []string{}
	for _, match := range re.FindAllStringSubmatch(html, -1) {
		ref := match[1]
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs
}

func TestSettingsStaticModulesAndThemeControls(t *testing.T) {
	_, baseURL := newTestUI(t)
	code, headers, raw := rawCall(t, http.MethodGet, baseURL+"/", nil)
	if code != http.StatusOK {
		t.Fatalf("index status = %d", code)
	}
	if csp := headers.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("index CSP missing loopback-only default-src: %q", csp)
	}
	index := string(raw)

	for _, marker := range []string{
		`id="agentui-shell"`,
		`id="theme-select"`,
		`id="color-mode-switch"`,
		`data-color-mode-option="light"`,
		`data-color-mode-option="dark"`,
		`data-color-mode-option="system"`,
		`src="/sdk/theme-manager.js"`,
		`href="/themes/base.css"`,
		`src="/static/app.js"`,
		`href="/static/app.css"`,
	} {
		if !strings.Contains(index, marker) {
			t.Fatalf("index missing theme marker %q", marker)
		}
	}

	for _, marker := range []string{
		`data-section="executors"`,
		`data-section="hubs"`,
		`data-section="workspace"`,
		`data-section="git"`,
		`data-section="hosts"`,
		`data-section-panel="executors"`,
		`data-section-panel="hubs"`,
		`data-section-panel="workspace"`,
		`data-section-panel="git"`,
		`data-section-panel="hosts"`,
		`id="identity-list"`,
		`id="hub-executors"`,
		`id="register-agent-form"`,
		`id="add-hub-form"`,
		`data-workspace-action="inspect"`,
		`data-workspace-action="init"`,
		`data-workspace-action="sync"`,
		`data-workspace-action="preflight"`,
		`data-git-action="list"`,
		`data-git-action="clean"`,
		`data-git-action="branch-delete"`,
		`id="hosts-refresh"`,
		`id="hosts-result"`,
	} {
		if !strings.Contains(index, marker) {
			t.Fatalf("index missing operation mount point %q", marker)
		}
	}

	assets := map[string]string{}
	for _, ref := range extractLocalAssetRefs(index) {
		if !strings.HasPrefix(ref, "/") {
			continue
		}
		status, assetHeaders, body := rawCall(t, http.MethodGet, baseURL+ref, nil)
		if status != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", ref, status, body)
		}
		if assetHeaders.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s cache-control = %q", ref, assetHeaders.Get("Cache-Control"))
		}
		if len(body) == 0 {
			t.Fatalf("GET %s body is empty", ref)
		}
		switch {
		case strings.HasSuffix(ref, ".css"):
			if !strings.Contains(assetHeaders.Get("Content-Type"), "text/css") {
				t.Fatalf("GET %s content-type = %q, want text/css", ref, assetHeaders.Get("Content-Type"))
			}
		case strings.HasSuffix(ref, ".js"):
			if !strings.Contains(assetHeaders.Get("Content-Type"), "text/javascript") {
				t.Fatalf("GET %s content-type = %q, want text/javascript", ref, assetHeaders.Get("Content-Type"))
			}
		}
		assets[ref] = string(body)
	}
	for _, want := range []string{
		"/static/app.js", "/static/app.css",
		"/static/modules/api.js", "/static/modules/dom.js", "/static/modules/theme.js",
		"/static/modules/overview.js", "/static/modules/hubs.js", "/static/modules/workspace.js",
		"/static/modules/gitops.js", "/static/modules/hosts.js",
	} {
		if _, ok := assets[want]; !ok {
			t.Fatalf("index does not reference split asset %s", want)
		}
	}

	all := index
	for _, content := range assets {
		all += "\n" + content
	}
	for _, forbidden := range []string{"http://", "https://", "//cdn", "@import", "eval(", "new Function", "console.", "innerHTML"} {
		if strings.Contains(all, forbidden) {
			t.Fatalf("static assets must be offline and safe, found %q", forbidden)
		}
	}
	for _, marker := range []string{"MaesGateThemeManager", "mg-theme", "mg-color-mode", "data-theme", "data-color-mode"} {
		if !strings.Contains(all, marker) {
			t.Fatalf("static assets missing theme marker %q", marker)
		}
	}
	for _, endpoint := range []string{
		"/api/v1/overview", "/api/v1/connections", "/api/v1/agents", "/api/v1/hubs",
		"/api/v1/workspace/inspect", "/api/v1/workspace/init", "/api/v1/workspace/sync", "/api/v1/workspace/preflight",
		"/api/v1/git/worktrees", "/api/v1/git/worktrees/clean", "/api/v1/git/branches/delete", "/api/v1/hosts",
	} {
		if !strings.Contains(all, endpoint) {
			t.Fatalf("static assets missing API endpoint %q", endpoint)
		}
	}

	css := assets["/static/app.css"]
	if css == "" {
		t.Fatal("app.css is empty")
	}
	colorLiteral := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if colorLiteral.MatchString(css) {
		t.Fatalf("app.css must use semantic CSS variables only, found hardcoded color %q", colorLiteral.FindString(css))
	}
	for _, forbidden := range []string{"rgb(", "rgba(", "hsl(", "hsla("} {
		if strings.Contains(css, forbidden) {
			t.Fatalf("app.css must not hardcode colors, found %q", forbidden)
		}
	}
}

func TestSettingsListenerBindsLoopbackOnly(t *testing.T) {
	store, err := agentcli.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ui, err := agentui.New(store)
	if err != nil {
		t.Fatalf("agentui.New: %v", err)
	}
	listener, baseURL, err := ui.Listen(0)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer listener.Close()
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.Equal(net.ParseIP(agentui.LoopbackHost)) {
		t.Fatalf("listener bound to %v, want %s", listener.Addr(), agentui.LoopbackHost)
	}
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
		t.Fatalf("baseURL = %q, want loopback address", baseURL)
	}
}

func TestHubCRUDAndTestConnectionAPI(t *testing.T) {
	store, baseURL := newTestUI(t)

	// The fake Hub serves health and pairing-code exchange.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"0.2.0","protocol_version":"v1"}`))
		case "/api/v1/nodes/exchange":
			_, _ = w.Write([]byte(`{"ok":true,"token":"node-token-pair-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	// Add two Hubs.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": hub.URL, "alias": "primary"}); code != http.StatusCreated {
		t.Fatalf("add hub status = %d payload=%v", code, payload)
	}
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": "http://127.0.0.1:65530", "alias": "backup"}); code != http.StatusCreated {
		t.Fatalf("add second hub status = %d payload=%v", code, payload)
	}
	code, payload := apiCall(t, http.MethodGet, baseURL+"/api/v1/hubs", nil)
	if code != http.StatusOK {
		t.Fatalf("list hubs status = %d payload=%v", code, payload)
	}
	hubs, _ := payload["hubs"].([]any)
	if len(hubs) != 2 {
		t.Fatalf("hubs = %#v, want 2 entries", payload["hubs"])
	}
	if payload["default_hub"] != "primary" {
		t.Fatalf("default_hub = %v, want primary", payload["default_hub"])
	}

	// Set default and verify persistence.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs/backup/default", nil); code != http.StatusOK || payload["default_hub"] != "backup" {
		t.Fatalf("set default status = %d payload=%v", code, payload)
	}
	if def, err := store.DefaultHub(); err != nil || def.Alias != "backup" {
		t.Fatalf("store default hub = %+v err=%v, want backup", def, err)
	}

	agents, err := store.ListAgents()
	if err != nil || len(agents) != 1 {
		t.Fatalf("ListAgents = %+v err=%v, want 1", agents, err)
	}
	agentID := agents[0].AgentID

	// Test connection succeeds against a healthy Hub even before authorization.
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/test", nil)
	if code != http.StatusOK {
		t.Fatalf("test connection status = %d payload=%v", code, payload)
	}
	if payload["reachable"] != true || payload["authorized"] != false || payload["hub_version"] != "0.2.0" {
		t.Fatalf("unexpected test result: %v", payload)
	}

	// Pairing code exchange saves an isolated credential, then test reports authorized.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/pair", map[string]any{"code": "pair-code-1"}); code != http.StatusOK {
		t.Fatalf("pair status = %d payload=%v", code, payload)
	}
	hubProfiles, err := store.ListHubs()
	if err != nil {
		t.Fatalf("ListHubs: %v", err)
	}
	var primaryID string
	for _, profile := range hubProfiles {
		if profile.Alias == "primary" {
			primaryID = profile.HubID
		}
	}
	if primaryID == "" {
		t.Fatal("primary hub id not found")
	}
	credential, err := store.LoadCredential(primaryID, agentID)
	if err != nil {
		t.Fatalf("LoadCredential: %v", err)
	}
	if credential.Token != "node-token-pair-1" || credential.Role != agentcli.RoleExecutor {
		t.Fatalf("unexpected credential %+v", credential)
	}
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/test", nil); code != http.StatusOK || payload["authorized"] != true {
		t.Fatalf("test connection after pair status = %d payload=%v", code, payload)
	}

	// Unbind only removes that credential.
	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/credential", nil); code != http.StatusOK || payload["unbound"] != true {
		t.Fatalf("unbind status = %d payload=%v", code, payload)
	}
	if _, err := store.LoadCredential(primaryID, agentID); err == nil {
		t.Fatal("credential should be deleted after unbind")
	}

	// Remove Hub and confirm it is gone; removing an unknown alias yields 404.
	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/hubs/primary", nil); code != http.StatusOK {
		t.Fatalf("remove hub status = %d payload=%v", code, payload)
	}
	if code, _ := apiCall(t, http.MethodDelete, baseURL+"/api/v1/hubs/primary", nil); code != http.StatusNotFound {
		t.Fatalf("remove missing hub status = %d, want 404", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": "not a url"}); code != http.StatusBadRequest {
		t.Fatalf("add invalid hub status = %d, want 400", code)
	}

	// Unreachable Hub reports ok=false without crashing the UI server.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/backup/test", nil); code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("test unreachable hub status = %d payload=%v", code, payload)
	}
}

func TestOverviewAggregatesBridgeAgentsAndHubExecutors(t *testing.T) {
	store, baseURL := newTestUI(t)
	localHost, err := os.Hostname()
	if err != nil {
		t.Fatalf("hostname: %v", err)
	}
	state := &fakeHubState{
		token: "bridge-token-web",
		executors: []map[string]any{
			{
				"executor_id": "dsh-web", "display_name": "DeepSeek Harness (web)",
				"kind": "dsh", "profile": "web", "status": "online",
				"auth_status": "authorized", "node_id": "node-dsh-web",
				"hostname": localHost, "active_tasks": 2,
				"models":       []map[string]any{{"id": "model-a"}, {"id": "model-b"}},
				"last_seen_at": "2026-12-30T08:10:24Z",
			},
			{
				"executor_id": "dsh-desktop", "display_name": "DeepSeek Harness (desktop)",
				"kind": "dsh", "profile": "desktop", "status": "offline",
				"auth_status": "authorized", "node_id": "node-dsh-desktop",
				"hostname": "remote-host-abc", "active_tasks": 0,
				"models":       []map[string]any{{"id": "model-c"}},
				"last_seen_at": "2026-12-30T08:08:08Z",
			},
		},
	}
	hub := startFakeHub(t, state)
	defer hub.Close()
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": hub.URL, "alias": "primary"}); code != http.StatusCreated {
		t.Fatalf("add primary hub status = %d payload=%v", code, payload)
	}
	writeBridgeCredential(t, store, "dsh-web", "node-dsh-web", agentcli.RoleExecutor, hub.URL, "bridge-token-web")
	writeBridgeCredential(t, store, "dsh-desktop", "node-dsh-desktop", agentcli.RoleExecutor, hub.URL+"/", "bridge-token-web")

	code, headers, raw := rawCall(t, http.MethodGet, baseURL+"/api/v1/overview", nil)
	if code != http.StatusOK {
		t.Fatalf("overview status = %d body=%s", code, raw)
	}
	if !strings.Contains(headers.Get("Content-Type"), "application/json") {
		t.Fatalf("overview content-type = %q", headers.Get("Content-Type"))
	}
	if strings.Contains(string(raw), "bridge-token-web") || strings.Contains(string(raw), "other-bridge-token") {
		t.Fatal("overview must never leak bridge tokens")
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	hostInfo, ok := payload["host_info"].(map[string]any)
	if !ok {
		t.Fatalf("host_info missing: %#v", payload["host_info"])
	}
	if hostInfo["hostname"] != localHost || hostInfo["version"] != "0.2.0-test" || hostInfo["state_dir"] != store.StateDir() {
		t.Fatalf("unexpected host_info: %#v", hostInfo)
	}
	if hostInfo["os"] == "" || hostInfo["arch"] == "" {
		t.Fatalf("host_info os/arch missing: %#v", hostInfo)
	}
	if payload["default_hub"] != "primary" {
		t.Fatalf("default_hub = %v, want primary", payload["default_hub"])
	}

	agents, ok := payload["agents"].([]any)
	if !ok || len(agents) != 3 {
		t.Fatalf("agents = %#v, want CLI identity + 2 bridge identities", payload["agents"])
	}
	bridgeAgent := findObjectBy(t, agents, "agent_id", "dsh-web")
	if bridgeAgent["source"] != "bridge" || bridgeAgent["authorized"] != true || bridgeAgent["online"] != true ||
		bridgeAgent["auth_status"] != "authorized" || bridgeAgent["hostname"] != localHost || bridgeAgent["is_local_host"] != true {
		t.Fatalf("unexpected bridge agent overlay: %#v", bridgeAgent)
	}
	if bridgeAgent["node_id"] != "node-dsh-web" || bridgeAgent["server_url"] != hub.URL || bridgeAgent["credential_path"] == "" {
		t.Fatalf("unexpected bridge agent identity fields: %#v", bridgeAgent)
	}
	if got, _ := bridgeAgent["models_count"].(float64); got != 2 {
		t.Fatalf("bridge models_count = %v, want 2", bridgeAgent["models_count"])
	}
	if got, _ := bridgeAgent["active_tasks"].(float64); got != 2 {
		t.Fatalf("bridge active_tasks = %v, want 2", bridgeAgent["active_tasks"])
	}
	if _, exists := bridgeAgent["token"]; exists {
		t.Fatal("agent view must not carry a token field")
	}

	hubs, _ := payload["hubs"].([]any)
	primaryHub := findObjectBy(t, hubs, "alias", "primary")
	hubAgents, _ := primaryHub["agents"].([]any)
	if len(hubAgents) != 3 {
		t.Fatalf("primary hub agents = %#v, want CLI + 2 bridge identities", hubAgents)
	}
	hubBridge := findObjectBy(t, hubAgents, "agent_id", "dsh-web")
	if hubBridge["source"] != "bridge" || hubBridge["authorized"] != true {
		t.Fatalf("unexpected hub bridge agent state: %#v", hubBridge)
	}

	groups, ok := payload["hub_executors"].([]any)
	if !ok || len(groups) != 1 {
		t.Fatalf("hub_executors = %#v, want one group", payload["hub_executors"])
	}
	primaryGroup := findObjectBy(t, groups, "alias", "primary")
	executors, _ := primaryGroup["executors"].([]any)
	if len(executors) != 2 {
		t.Fatalf("primary executors = %#v, want 2", executors)
	}
	webExecutor := findObjectBy(t, executors, "executor_id", "dsh-web")
	if webExecutor["status"] != "online" || webExecutor["auth_status"] != "authorized" || webExecutor["hostname"] != localHost || webExecutor["is_local_host"] != true {
		t.Fatalf("unexpected web executor: %#v", webExecutor)
	}
	if got, _ := webExecutor["models_count"].(float64); got != 2 {
		t.Fatalf("web executor models_count = %v, want 2", webExecutor["models_count"])
	}
	models, _ := webExecutor["models"].([]any)
	if len(models) != 2 {
		t.Fatalf("web executor models = %#v, want 2", webExecutor["models"])
	}
	desktopExecutor := findObjectBy(t, executors, "executor_id", "dsh-desktop")
	if desktopExecutor["is_local_host"] != false || desktopExecutor["hostname"] != "remote-host-abc" {
		t.Fatalf("unexpected desktop executor: %#v", desktopExecutor)
	}

	// A Hub with an authorized local credential but an unreachable endpoint must degrade gracefully.
	brokenURL := unusedLocalURL(t)
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": brokenURL, "alias": "backup"}); code != http.StatusCreated {
		t.Fatalf("add backup hub status = %d payload=%v", code, payload)
	}
	backupHub, err := store.GetHub("backup")
	if err != nil {
		t.Fatalf("GetHub backup: %v", err)
	}
	cliAgents, err := store.ListAgents()
	if err != nil || len(cliAgents) != 1 {
		t.Fatalf("ListAgents = %#v err=%v, want 1", cliAgents, err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{HubID: backupHub.HubID, AgentID: cliAgents[0].AgentID, Role: cliAgents[0].Role, Token: "cli-backup-token"}); err != nil {
		t.Fatalf("SaveCredential backup: %v", err)
	}
	code, payload = apiCall(t, http.MethodGet, baseURL+"/api/v1/overview", nil)
	if code != http.StatusOK {
		t.Fatalf("overview with broken hub status = %d payload=%v", code, payload)
	}
	groups, _ = payload["hub_executors"].([]any)
	backupGroup := findObjectBy(t, groups, "alias", "backup")
	if message, _ := backupGroup["hub_error"].(string); message == "" {
		t.Fatalf("backup hub_error missing: %#v", backupGroup)
	}
	primaryGroup = findObjectBy(t, groups, "alias", "primary")
	if message, _ := primaryGroup["hub_error"].(string); message != "" {
		t.Fatalf("primary hub_error = %q, want empty", message)
	}
	if executors, _ := primaryGroup["executors"].([]any); len(executors) != 2 {
		t.Fatalf("primary executors after hub failure = %#v, want 2", executors)
	}
}

func TestBridgeIdentityAPIsAndHosts(t *testing.T) {
	store, baseURL := newTestUI(t)
	state := &fakeHubState{token: "bridge-token-web"}
	hub := startFakeHub(t, state)
	defer hub.Close()
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": hub.URL, "alias": "primary"}); code != http.StatusCreated {
		t.Fatalf("add hub status = %d payload=%v", code, payload)
	}
	bridgePath := writeBridgeCredential(t, store, "dsh-web", "node-dsh-web", agentcli.RoleExecutor, hub.URL, "bridge-token-web")

	code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/dsh-web/hubs/primary/test", nil)
	if code != http.StatusOK {
		t.Fatalf("bridge test status = %d payload=%v", code, payload)
	}
	if payload["reachable"] != true || payload["authorized"] != true || payload["token_valid"] != true ||
		payload["source"] != "bridge" || payload["agent_id"] != "dsh-web" || payload["role"] != agentcli.RoleExecutor {
		t.Fatalf("unexpected bridge test result: %#v", payload)
	}

	writeBridgeCredential(t, store, "dsh-bad", "node-dsh-bad", agentcli.RoleExecutor, hub.URL, "bad-token")
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/dsh-bad/hubs/primary/test", nil)
	if code != http.StatusOK {
		t.Fatalf("bad-token bridge test status = %d payload=%v", code, payload)
	}
	if payload["authorized"] != true || payload["token_valid"] != false || payload["token_error"] == nil || payload["ok"] != true {
		t.Fatalf("unexpected bad-token result: %#v", payload)
	}

	code, headers, raw := rawCall(t, http.MethodGet, baseURL+"/api/v1/hosts", nil)
	if code != http.StatusOK || !strings.Contains(headers.Get("Content-Type"), "application/json") {
		t.Fatalf("hosts status = %d content-type=%q body=%s", code, headers.Get("Content-Type"), raw)
	}
	if strings.Contains(string(raw), "bridge-token-web") || strings.Contains(string(raw), "bad-token") {
		t.Fatal("hosts API must never leak tokens")
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal hosts: %v", err)
	}
	cliAgents, err := store.ListAgents()
	if err != nil || len(cliAgents) != 1 {
		t.Fatalf("ListAgents = %#v err=%v, want 1", cliAgents, err)
	}
	hostsList, _ := payload["hosts"].([]any)
	if len(hostsList) != 1 {
		t.Fatalf("hosts = %#v, want 1 CLI host", hostsList)
	}
	hostObject := findObjectBy(t, hostsList, "agent_id", cliAgents[0].AgentID)
	mcpCommand, _ := hostObject["mcp_command"].(string)
	connectCommand, _ := hostObject["connect_command"].(string)
	if !strings.Contains(mcpCommand, "maesgate-agent mcp --hub primary --agent "+cliAgents[0].AgentID) ||
		!strings.Contains(connectCommand, "maesgate-agent connect --hub primary --agent "+cliAgents[0].AgentID) {
		t.Fatalf("unexpected host command previews: mcp=%q connect=%q", mcpCommand, connectCommand)
	}
	mcpConfig, _ := hostObject["mcp_config"].(map[string]any)
	servers, _ := mcpConfig["mcpServers"].(map[string]any)
	if _, ok := servers["maesgate"].(map[string]any); !ok {
		t.Fatalf("host mcp_config missing maesgate server: %#v", hostObject["mcp_config"])
	}
	bridgeList, _ := payload["bridge_credentials"].([]any)
	if len(bridgeList) != 2 {
		t.Fatalf("bridge_credentials = %#v, want 2", bridgeList)
	}
	webBridge := findObjectBy(t, bridgeList, "agent_id", "dsh-web")
	if webBridge["has_token"] != true || webBridge["node_id"] != "node-dsh-web" {
		t.Fatalf("unexpected bridge credential summary: %#v", webBridge)
	}

	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/dsh-bad?source=bridge", nil); code != http.StatusOK || payload["source"] != "bridge" {
		t.Fatalf("unregister bridge status = %d payload=%v", code, payload)
	}
	if _, err := os.Stat(filepath.Join(store.StateDir(), "credentials", "bridge-dsh-bad.json")); !os.IsNotExist(err) {
		t.Fatalf("bridge credential should be deleted, stat err=%v", err)
	}
	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/dsh-web/hubs/primary/credential", nil); code != http.StatusOK || payload["source"] != "bridge" || payload["unbound"] != true {
		t.Fatalf("unbind bridge status = %d payload=%v", code, payload)
	}
	if _, err := os.Stat(bridgePath); !os.IsNotExist(err) {
		t.Fatalf("bridge credential file should be gone, stat err=%v", err)
	}
	writeBridgeCredential(t, store, "dsh-web-fallback", "node-fb", agentcli.RoleExecutor, hub.URL, "fb-token")
	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/dsh-web-fallback", nil); code != http.StatusOK || payload["source"] != "bridge" {
		t.Fatalf("fallback bridge unregister status = %d payload=%v", code, payload)
	}

	hostConfigDir := t.TempDir()
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/agents", map[string]any{
		"host": "codex", "role": "executor", "host_config_dir": hostConfigDir, "workspaces": []string{"/tmp/ws-a"},
	})
	if code != http.StatusCreated {
		t.Fatalf("register agent status = %d payload=%v", code, payload)
	}
	agentObject, _ := payload["agent"].(map[string]any)
	newAgentID, _ := agentObject["agent_id"].(string)
	if newAgentID == "" {
		t.Fatalf("registered agent id missing: %#v", payload)
	}
	if _, err := os.Stat(filepath.Join(hostConfigDir, "agent.json")); err != nil {
		t.Fatalf("host declaration missing: %v", err)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents", map[string]any{"host": "codex", "role": "admin"}); code != http.StatusBadRequest {
		t.Fatalf("invalid role register status = %d, want 400", code)
	}
	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/"+newAgentID, nil); code != http.StatusOK || payload["source"] != "cli" {
		t.Fatalf("unregister CLI status = %d payload=%v", code, payload)
	}
	if code, _ := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/ghost-agent", nil); code != http.StatusNotFound {
		t.Fatalf("unregister missing agent status = %d, want 404", code)
	}
	if code, _ := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/"+cliAgents[0].AgentID+"?source=bogus", nil); code != http.StatusBadRequest {
		t.Fatalf("invalid unregister source status = %d, want 400", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/ghost-agent/hubs/primary/test", nil); code != http.StatusNotFound {
		t.Fatalf("test missing identity status = %d, want 404", code)
	}
}

func TestConnectionsAPIHeartbeatAndIdempotency(t *testing.T) {
	store, baseURL := newTestUI(t)
	state := &fakeHubState{token: "conn-token"}
	hub := startFakeHub(t, state)
	defer hub.Close()
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": hub.URL, "alias": "primary"}); code != http.StatusCreated {
		t.Fatalf("add hub status = %d payload=%v", code, payload)
	}
	hubProfile, err := store.GetHub("primary")
	if err != nil {
		t.Fatalf("GetHub: %v", err)
	}
	agents, err := store.ListAgents()
	if err != nil || len(agents) != 1 {
		t.Fatalf("ListAgents = %#v err=%v, want 1", agents, err)
	}
	cliAgent := agents[0]
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubProfile.HubID, AgentID: cliAgent.AgentID, Role: cliAgent.Role, Token: "conn-token", NodeID: "node-cli",
	}); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}
	writeBridgeCredential(t, store, "dsh-web", "node-dsh-web", agentcli.RoleExecutor, hub.URL, "conn-token")

	code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/"+cliAgent.AgentID+"/start", map[string]any{"hub": "primary"})
	if code != http.StatusOK || payload["started"] != true {
		t.Fatalf("start CLI connection status = %d payload=%v", code, payload)
	}
	connection, _ := payload["connection"].(map[string]any)
	if connection["status"] != "running" || connection["hub"] != "primary" || connection["node_id"] != "node-cli" || connection["last_heartbeat_at"] == "" {
		t.Fatalf("unexpected CLI connection: %#v", connection)
	}
	state.mu.Lock()
	helloCalls := state.helloCalls
	if helloCalls != 1 {
		state.mu.Unlock()
		t.Fatalf("hello calls = %d, want 1", helloCalls)
	}
	lastHello := state.helloPayloads[len(state.helloPayloads)-1]
	state.mu.Unlock()
	if lastHello["node_id"] != "node-cli" || lastHello["agent_id"] != cliAgent.AgentID || lastHello["role"] != cliAgent.Role {
		t.Fatalf("unexpected hello payload: %#v", lastHello)
	}
	_, _, raw := rawCall(t, http.MethodGet, baseURL+"/api/v1/connections", nil)
	if strings.Contains(string(raw), "conn-token") {
		t.Fatal("connections API must never leak tokens")
	}
	code, payload = apiCall(t, http.MethodGet, baseURL+"/api/v1/connections", nil)
	connections, _ := payload["connections"].([]any)
	if code != http.StatusOK || len(connections) != 1 {
		t.Fatalf("list connections status = %d payload=%v", code, payload)
	}
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/"+cliAgent.AgentID+"/start", map[string]any{"hub": "primary"})
	if code != http.StatusOK || payload["started"] != false || payload["already_running"] != true {
		t.Fatalf("idempotent start status = %d payload=%v", code, payload)
	}
	state.mu.Lock()
	if state.helloCalls != 1 {
		state.mu.Unlock()
		t.Fatalf("idempotent start must not send another hello, got %d", state.helloCalls)
	}
	state.mu.Unlock()

	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/dsh-web/start", map[string]any{"hub": "primary"})
	if code != http.StatusOK || payload["started"] != true {
		t.Fatalf("start bridge connection status = %d payload=%v", code, payload)
	}
	bridgeConn, _ := payload["connection"].(map[string]any)
	if bridgeConn["status"] != "running" || bridgeConn["node_id"] != "node-dsh-web" || bridgeConn["agent_id"] != "dsh-web" {
		t.Fatalf("unexpected bridge connection: %#v", bridgeConn)
	}
	state.mu.Lock()
	if state.helloCalls != 2 || state.helloPayloads[1]["node_id"] != "node-dsh-web" {
		state.mu.Unlock()
		t.Fatalf("unexpected bridge hello state: calls=%d payloads=%#v", state.helloCalls, state.helloPayloads)
	}
	state.mu.Unlock()
	code, payload = apiCall(t, http.MethodGet, baseURL+"/api/v1/connections", nil)
	connections, _ = payload["connections"].([]any)
	if code != http.StatusOK || len(connections) != 2 {
		t.Fatalf("connections after bridge start = %d %#v, want 2", code, connections)
	}

	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/"+cliAgent.AgentID+"/stop", nil); code != http.StatusOK || payload["stopped"] != true {
		t.Fatalf("stop CLI connection status = %d payload=%v", code, payload)
	}
	code, payload = apiCall(t, http.MethodGet, baseURL+"/api/v1/connections", nil)
	connections, _ = payload["connections"].([]any)
	if code != http.StatusOK || len(connections) != 1 || findObjectBy(t, connections, "agent_id", "dsh-web")["status"] != "running" {
		t.Fatalf("connections after CLI stop = %d %#v", code, connections)
	}
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/"+cliAgent.AgentID+"/stop", nil); code != http.StatusOK || payload["stopped"] != false {
		t.Fatalf("second stop status = %d payload=%v", code, payload)
	}
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/dsh-web/stop", nil); code != http.StatusOK || payload["stopped"] != true {
		t.Fatalf("stop bridge connection status = %d payload=%v", code, payload)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/ghost-agent/start", map[string]any{"hub": "primary"}); code != http.StatusNotFound {
		t.Fatalf("start unknown agent status = %d, want 404", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/connections/"+cliAgent.AgentID+"/start", map[string]any{"hub": "missing"}); code != http.StatusNotFound {
		t.Fatalf("start missing hub status = %d, want 404", code)
	}
}

func TestWorkspaceAndGitWorktreeAPIs(t *testing.T) {
	configureTestGit(t)
	store, baseURL := newTestUI(t)
	state := &fakeHubState{token: "workspace-token"}
	hub := startFakeHub(t, state)
	defer hub.Close()
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": hub.URL, "alias": "primary"}); code != http.StatusCreated {
		t.Fatalf("add hub status = %d payload=%v", code, payload)
	}
	hubProfile, err := store.GetHub("primary")
	if err != nil {
		t.Fatalf("GetHub: %v", err)
	}
	agents, err := store.ListAgents()
	if err != nil || len(agents) != 1 {
		t.Fatalf("ListAgents = %#v err=%v, want 1", agents, err)
	}
	cliAgent := agents[0]
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubProfile.HubID, AgentID: cliAgent.AgentID, Role: cliAgent.Role, Token: "workspace-token",
	}); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}
	workDir := t.TempDir()
	code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/inspect", map[string]any{"dir": workDir})
	if code != http.StatusOK {
		t.Fatalf("workspace inspect status = %d payload=%v", code, payload)
	}
	workspace, _ := payload["workspace"].(map[string]any)
	if workspace["exists"] != true || workspace["is_git_repo"] != false || workspace["path"] != workDir {
		t.Fatalf("unexpected inspect workspace: %#v", workspace)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/inspect", map[string]any{"dir": filepath.Join(workDir, "missing")}); code != http.StatusNotFound {
		t.Fatalf("missing inspect dir status = %d, want 404", code)
	}

	remoteDir := t.TempDir()
	runGitForTest(t, remoteDir, "init", "--bare")
	initDir := t.TempDir()
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/init", map[string]any{"dir": initDir, "remote": remoteDir})
	if code != http.StatusOK || payload["managed_git"] != false || payload["remote"] != remoteDir {
		t.Fatalf("workspace init status = %d payload=%v", code, payload)
	}
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/inspect", map[string]any{"dir": initDir})
	if code != http.StatusOK {
		t.Fatalf("inspect after init status = %d payload=%v", code, payload)
	}
	workspace, _ = payload["workspace"].(map[string]any)
	if workspace["is_git_repo"] != true || workspace["head_commit"] == "" {
		t.Fatalf("workspace not initialized: %#v", workspace)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/init", map[string]any{"dir": initDir, "remote": remoteDir}); code != http.StatusBadRequest {
		t.Fatalf("second init status = %d, want 400", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/init", map[string]any{"dir": t.TempDir(), "remote": remoteDir, "use_maesgate_git": true}); code != http.StatusBadRequest {
		t.Fatalf("conflicting init status = %d, want 400", code)
	}
	noCredHub := startFakeHub(t, &fakeHubState{token: "unused"})
	defer noCredHub.Close()
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": noCredHub.URL, "alias": "nocred"}); code != http.StatusCreated {
		t.Fatalf("add no-cred hub status = %d payload=%v", code, payload)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/init", map[string]any{"dir": t.TempDir(), "use_maesgate_git": true, "hub": "nocred"}); code != http.StatusBadRequest {
		t.Fatalf("managed init without credential status = %d, want 400", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/sync", map[string]any{"dir": initDir}); code != http.StatusBadRequest {
		t.Fatalf("sync missing params status = %d, want 400", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/sync", map[string]any{"dir": initDir, "hub": "nocred", "group_id": "G9", "agent_id": cliAgent.AgentID}); code != http.StatusBadRequest {
		t.Fatalf("sync without credential status = %d, want 400", code)
	}
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/workspace/preflight", map[string]any{
		"dir": initDir, "hub": "primary", "group_id": "G9", "task_id": "G9-T01",
	})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("preflight status = %d payload=%v", code, payload)
	}
	state.mu.Lock()
	preflightCalls := state.preflightCalls
	var preflightPayload map[string]any
	if len(state.preflightPayloads) > 0 {
		preflightPayload = state.preflightPayloads[len(state.preflightPayloads)-1]
	}
	state.mu.Unlock()
	if preflightCalls != 1 {
		t.Fatalf("preflight calls = %d, want 1", preflightCalls)
	}
	if preflightPayload["folder_name"] != filepath.Base(initDir) || preflightPayload["workspace_path"] != initDir ||
		preflightPayload["agent_id"] != cliAgent.AgentID || preflightPayload["group_id"] != "G9" ||
		preflightPayload["task_id"] != "G9-T01" || preflightPayload["protocol_version"] != agentui.AgentProtocolVersion {
		t.Fatalf("unexpected preflight payload: %#v", preflightPayload)
	}
	if gitIdentity, ok := preflightPayload["git_identity"].(string); !ok || !strings.Contains(gitIdentity, "MaesGate Test") {
		t.Fatalf("preflight git_identity must be a formatted string, got %#v", preflightPayload["git_identity"])
	}

	info, err := agentcli.InspectWorkspace(initDir)
	if err != nil {
		t.Fatalf("InspectWorkspace repo: %v", err)
	}
	wtPath, err := agentcli.CreateTaskWorktree(context.Background(), initDir, "G9-T01", "maesgate/G9/base", info.HeadCommit)
	if err != nil {
		t.Fatalf("CreateTaskWorktree: %v", err)
	}
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/git/worktrees", map[string]any{"dir": initDir})
	if code != http.StatusOK {
		t.Fatalf("list worktrees status = %d payload=%v", code, payload)
	}
	worktrees, _ := payload["worktrees"].([]any)
	taskWorktree := findObjectBy(t, worktrees, "task_id", "G9-T01")
	if taskWorktree["path"] != wtPath || taskWorktree["is_task_worktree"] != true || taskWorktree["exists"] != true ||
		taskWorktree["branch"] != "maesgate/G9/task/G9-T01" {
		t.Fatalf("unexpected task worktree: %#v", taskWorktree)
	}
	locals, _ := payload["local_worktrees"].([]any)
	if len(locals) != 1 {
		t.Fatalf("local_worktrees = %#v, want 1", locals)
	}
	localWorktree, _ := locals[0].(map[string]any)
	if localWorktree["name"] != "G9-T01" || localWorktree["registered"] != true || localWorktree["branch"] != "maesgate/G9/task/G9-T01" {
		t.Fatalf("unexpected local worktree: %#v", localWorktree)
	}
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/git/worktrees/clean", map[string]any{"dir": initDir, "task_id": "G9-T01"})
	if code != http.StatusOK || payload["cleaned"] != true {
		t.Fatalf("clean worktree status = %d payload=%v", code, payload)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("worktree should be removed, stat err=%v", err)
	}
	branches := runGitForTest(t, initDir, "branch", "--list", "maesgate/G9/task/G9-T01")
	if strings.TrimSpace(branches) == "" {
		t.Fatal("task branch should remain archived after worktree clean")
	}
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/git/branches/delete", map[string]any{"dir": initDir, "task_id": "G9-T01", "local": true})
	if code != http.StatusOK || payload["deleted"] != true || payload["local"] != true || payload["branch"] != "maesgate/G9/task/G9-T01" {
		t.Fatalf("local branch delete status = %d payload=%v", code, payload)
	}
	branches = runGitForTest(t, initDir, "branch", "--list", "maesgate/G9/task/G9-T01")
	if strings.TrimSpace(branches) != "" {
		t.Fatalf("local task branch should be deleted, got %q", branches)
	}
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/git/branches/delete", map[string]any{"dir": initDir, "task_id": "G9-T02", "local": false})
	if code != http.StatusOK || payload["deleted"] != true || payload["local"] != false {
		t.Fatalf("remote branch delete status = %d payload=%v", code, payload)
	}
	state.mu.Lock()
	branchDeletes := append([]string(nil), state.branchDeletes...)
	state.mu.Unlock()
	if len(branchDeletes) != 1 || branchDeletes[0] != "/api/v1/groups/G9/git/branches/G9-T02" {
		t.Fatalf("remote branch delete calls = %#v", branchDeletes)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/git/worktrees/clean", map[string]any{"dir": initDir, "task_id": "../escape"}); code != http.StatusBadRequest {
		t.Fatalf("traversal worktree clean status = %d, want 400", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/git/branches/delete", map[string]any{"dir": initDir, "task_id": "../escape", "local": true}); code != http.StatusBadRequest {
		t.Fatalf("traversal branch delete status = %d, want 400", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/git/worktrees", map[string]any{"dir": workDir}); code != http.StatusBadRequest {
		t.Fatalf("worktrees on non-repo status = %d, want 400", code)
	}
}

func TestThemesAndStaticAssetsAPI(t *testing.T) {
	_, baseURL := newTestUI(t)
	code, headers, raw := rawCall(t, http.MethodGet, baseURL+"/api/v1/themes", nil)
	if code != http.StatusOK || !strings.Contains(headers.Get("Content-Type"), "application/json") {
		t.Fatalf("themes status = %d content-type=%q body=%s", code, headers.Get("Content-Type"), raw)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal themes: %v", err)
	}
	if payload["ok"] != true {
		t.Fatalf("themes ok = %v", payload["ok"])
	}
	themesList, _ := payload["themes"].([]any)
	if len(themesList) != 3 {
		t.Fatalf("themes = %#v, want 3 builtin themes", themesList)
	}
	expectedIDs := []string{"maesgate-paper", "maesgate-studio", "maesgate-terminal"}
	for i, id := range expectedIDs {
		theme, _ := themesList[i].(map[string]any)
		if theme["id"] != id || theme["source"] != "builtin" {
			t.Fatalf("theme[%d] = %#v, want id=%s source=builtin", i, theme, id)
		}
		modes, _ := theme["supports_modes"].([]any)
		if len(modes) != 3 {
			t.Fatalf("theme %s supports_modes = %#v, want 3", id, theme["supports_modes"])
		}
		if theme["entry_css"] != "tokens.css" {
			t.Fatalf("theme %s entry_css = %v", id, theme["entry_css"])
		}
	}
	terminal, _ := themesList[2].(map[string]any)
	if terminal["entry_js"] != "template.js" || terminal["level"] != float64(2) {
		t.Fatalf("unexpected terminal theme: %#v", terminal)
	}

	assertAsset := func(path, wantContentType, wantContains string) {
		t.Helper()
		status, responseHeaders, body := rawCall(t, http.MethodGet, baseURL+path, nil)
		if status != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", path, status, body)
		}
		if !strings.Contains(responseHeaders.Get("Content-Type"), wantContentType) {
			t.Fatalf("GET %s content-type = %q, want %q", path, responseHeaders.Get("Content-Type"), wantContentType)
		}
		if responseHeaders.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s cache-control = %q", path, responseHeaders.Get("Cache-Control"))
		}
		if wantContains != "" && !strings.Contains(string(body), wantContains) {
			t.Fatalf("GET %s body missing %q", path, wantContains)
		}
		if len(body) == 0 {
			t.Fatalf("GET %s body is empty", path)
		}
	}
	assertAsset("/themes/base.css", "text/css", "")
	assertAsset("/themes/maesgate-studio/theme.json", "application/json", "maesgate-studio")
	assertAsset("/themes/maesgate-studio/tokens.css", "text/css", "")
	assertAsset("/themes/maesgate-terminal/template.js", "text/javascript", "")
	assertAsset("/sdk/theme-manager.js", "text/javascript", "")
	assertAsset("/static/index.html", "text/html", "Hub 绑定")

	for _, path := range []string{
		"/themes/missing-theme/theme.json",
		"/themes/maesgate-studio/..%2Fsecret.css",
		"/themes/..%2Fmaesgate-paper/theme.json",
		"/sdk/missing.js",
		"/static/missing.css",
		"/static/..%2F..%2Fsecret",
	} {
		status, _, _ := rawCall(t, http.MethodGet, baseURL+path, nil)
		if status != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, status)
		}
	}
	code, headers, raw = rawCall(t, http.MethodGet, baseURL+"/", nil)
	if code != http.StatusOK || !strings.Contains(string(raw), "Hub 绑定") {
		t.Fatalf("index status = %d body length=%d", code, len(raw))
	}
	if csp := headers.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("index CSP missing loopback-only default-src: %q", csp)
	}
}

func TestServerCloseStopsConnections(t *testing.T) {
	store, err := agentcli.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	agent, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "dsh", Role: agentcli.RoleExecutor})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	ui, err := agentui.New(store)
	if err != nil {
		t.Fatalf("agentui.New: %v", err)
	}
	testServer := httptest.NewServer(ui.Handler())
	defer testServer.Close()
	state := &fakeHubState{token: "close-token"}
	hub := startFakeHub(t, state)
	defer hub.Close()
	if code, payload := apiCall(t, http.MethodPost, testServer.URL+"/api/v1/hubs", map[string]any{"url": hub.URL, "alias": "primary"}); code != http.StatusCreated {
		t.Fatalf("add hub status = %d payload=%v", code, payload)
	}
	hubProfile, err := store.GetHub("primary")
	if err != nil {
		t.Fatalf("GetHub: %v", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubProfile.HubID, AgentID: agent.AgentID, Role: agent.Role, Token: "close-token", NodeID: "node-close",
	}); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}
	code, payload := apiCall(t, http.MethodPost, testServer.URL+"/api/v1/connections/"+agent.AgentID+"/start", map[string]any{"hub": "primary"})
	if code != http.StatusOK || payload["started"] != true {
		t.Fatalf("start connection status = %d payload=%v", code, payload)
	}
	ui.Close()
	code, payload = apiCall(t, http.MethodGet, testServer.URL+"/api/v1/connections", nil)
	connections, _ := payload["connections"].([]any)
	if code != http.StatusOK || len(connections) != 0 {
		t.Fatalf("connections after Close = %d %#v, want empty", code, connections)
	}
}

func TestSameOriginCSRFGuard(t *testing.T) {
	_, baseURL := newTestUI(t)

	// 1. Cross-origin Origin header must be rejected with 403.
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/hubs", strings.NewReader(`{"url":"http://127.0.0.1:9999","alias":"evil"}`))
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do cross-origin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST status = %d, want 403", resp.StatusCode)
	}

	// 2. Cross-site Sec-Fetch-Site must be rejected with 403.
	req2, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/hubs", strings.NewReader(`{"url":"http://127.0.0.1:9999","alias":"evil2"}`))
	if err != nil {
		t.Fatalf("new req2: %v", err)
	}
	req2.Header.Set("Sec-Fetch-Site", "cross-site")
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("do cross-site: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site POST status = %d, want 403", resp2.StatusCode)
	}

	// 3. Non-JSON Content-Type on mutating request with body must be rejected with 415.
	req3, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/hubs", strings.NewReader(`url=http://127.0.0.1:9999`))
	if err != nil {
		t.Fatalf("new req3: %v", err)
	}
	req3.Header.Set("Origin", baseURL)
	req3.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("do form post: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form-encoded POST status = %d, want 415", resp3.StatusCode)
	}
}
