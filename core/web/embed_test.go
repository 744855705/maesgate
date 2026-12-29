package web

import (
	"bytes"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestEmbeddedStaticAssets 验证 //go:embed 的核心静态文件齐全、非空且不含外链。
func TestEmbeddedStaticAssets(t *testing.T) {
	required := []string{"index.html", "app.css", "app.js", "sdk/maesgate-core.js", "sdk/theme-manager.js"}
	for _, name := range required {
		data, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("embedded %s missing: %v", name, err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
	}
	externalRef := regexp.MustCompile(`(?i)(?:src|href)\s*=\s*["']\s*(?:https?:)?//`)
	err := fs.WalkDir(FS, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, readErr := FS.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Errorf("embedded %s is empty", path)
		}
		lower := bytes.ToLower(data)
		if bytes.Contains(lower, []byte("http://")) || bytes.Contains(lower, []byte("https://")) {
			t.Errorf("embedded %s contains external HTTP reference", path)
		}
		if externalRef.Match(data) {
			t.Errorf("embedded %s references an external src/href", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded assets: %v", err)
	}
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	lowerHTML := strings.ToLower(string(html))
	for _, keyword := range []string{"wecom", "escalated"} {
		if !strings.Contains(lowerHTML, keyword) {
			t.Fatalf("index.html missing keyword %q", keyword)
		}
	}
	page := string(html)
	for _, ref := range []string{`href="/app.css"`, `src="/app.js"`} {
		if !strings.Contains(page, ref) {
			t.Fatalf("index.html missing local asset reference %s", ref)
		}
	}
}

// TestBinaryServesEmbeddedConsoleFromOutsideRepo 从临时目录启动真实二进制，验证资源不依赖工作目录。
func TestBinaryServesEmbeddedConsoleFromOutsideRepo(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	coreDir := filepath.Dir(filepath.Dir(sourceFile))
	workDir := t.TempDir()
	binary := filepath.Join(workDir, "maesgate-test")
	build := exec.Command("go", "build", "-o", binary, "./cmd/maesgate")
	build.Dir = coreDir
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build maesgate binary: %v\n%s", err, output)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release reserved port: %v", err)
	}
	runDir := t.TempDir()
	homeDir := t.TempDir()
	serverCmd := exec.Command(binary, "serve", "--addr", addr)
	serverCmd.Dir = runDir
	serverCmd.Env = append(os.Environ(), "MAESGATE_HOME="+homeDir)
	var output bytes.Buffer
	serverCmd.Stdout = &output
	serverCmd.Stderr = &output
	if err := serverCmd.Start(); err != nil {
		t.Fatalf("start maesgate binary: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- serverCmd.Wait() }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		if serverCmd.Process != nil {
			_ = serverCmd.Process.Kill()
		}
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
		}
	}
	defer stop()

	baseURL := "http://" + addr
	client := &http.Client{Timeout: 2 * time.Second}
	ready := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, reqErr := client.Get(baseURL + "/api/v1/health")
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		stop()
		t.Fatalf("server did not become healthy from non-repo cwd; output=%s", output.String())
	}

	indexResp, err := client.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET / from built binary: %v", err)
	}
	indexBody, err := io.ReadAll(indexResp.Body)
	_ = indexResp.Body.Close()
	if err != nil {
		t.Fatalf("read index response: %v", err)
	}
	if indexResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d want 200", indexResp.StatusCode)
	}
	if !strings.Contains(indexResp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / content-type = %q want text/html", indexResp.Header.Get("Content-Type"))
	}
	var uiCookie *http.Cookie
	for _, cookie := range indexResp.Cookies() {
		if cookie.Name == "maesgate_ui" {
			uiCookie = cookie
		}
	}
	if uiCookie == nil || !uiCookie.HttpOnly || uiCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("GET / must issue HttpOnly SameSite=Strict maesgate_ui cookie, got %#v", uiCookie)
	}
	html := string(indexBody)
	for _, marker := range []string{"MaesGate 控制台", "/app.css", "/app.js"} {
		if !strings.Contains(html, marker) {
			t.Fatalf("index response missing %q", marker)
		}
	}

	assetPattern := regexp.MustCompile(`(?:src|href)\s*=\s*["'](/[^"']+)["']`)
	seen := map[string]bool{}
	for _, match := range assetPattern.FindAllStringSubmatch(html, -1) {
		asset := match[1]
		if seen[asset] {
			continue
		}
		seen[asset] = true
		assetResp, reqErr := client.Get(baseURL + asset)
		if reqErr != nil {
			t.Fatalf("GET %s: %v", asset, reqErr)
		}
		assetBody, readErr := io.ReadAll(assetResp.Body)
		_ = assetResp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", asset, readErr)
		}
		if assetResp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d want 200", asset, assetResp.StatusCode)
		}
		if len(bytes.TrimSpace(assetBody)) == 0 {
			t.Fatalf("GET %s returned empty body", asset)
		}
		contentType := assetResp.Header.Get("Content-Type")
		if strings.HasSuffix(asset, ".css") && !strings.Contains(contentType, "text/css") {
			t.Fatalf("GET %s content-type = %q want text/css", asset, contentType)
		}
		if strings.HasSuffix(asset, ".js") && !strings.Contains(contentType, "javascript") {
			t.Fatalf("GET %s content-type = %q want javascript", asset, contentType)
		}
	}
	for _, asset := range []string{"/app.css", "/app.js", "/sdk/maesgate-core.js", "/sdk/theme-manager.js"} {
		if !seen[asset] {
			t.Fatalf("index page did not reference local asset %s", asset)
		}
	}

	for _, badAsset := range []string{"/sdk/not-a-module.css", "/sdk/..%2Fapp.js"} {
		badResp, badErr := client.Get(baseURL + badAsset)
		if badErr != nil {
			t.Fatalf("GET %s: %v", badAsset, badErr)
		}
		_, _ = io.Copy(io.Discard, badResp.Body)
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d want 404", badAsset, badResp.StatusCode)
		}
	}

	apiResp, err := client.Get(baseURL + "/api/v1/does-not-exist")
	if err != nil {
		t.Fatalf("GET unknown API: %v", err)
	}
	apiBody, err := io.ReadAll(apiResp.Body)
	_ = apiResp.Body.Close()
	if err != nil {
		t.Fatalf("read unknown API response: %v", err)
	}
	if apiResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown API status = %d want 404", apiResp.StatusCode)
	}
	if !strings.Contains(apiResp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("unknown API content-type = %q want JSON", apiResp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(apiBody), `"code":"not_found"`) {
		t.Fatalf("unknown API body missing not_found code: %s", apiBody)
	}
	stop()
}

// TestConsoleV20ExecutorPanelMarkers 验证 v2.0 执行器在线面板、归属筛选与归属展示入口已内嵌。
func TestConsoleV20ExecutorPanelMarkers(t *testing.T) {
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	page := string(html)
	for _, marker := range []string{`id="executor-strip"`, `id="filter-architect"`, `id="filter-executor"`, `id="filters-reset"`} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
	script := string(js)
	for _, marker := range []string{"/api/v1/executors", "owner_architect", "target_executor", "default_executor", "已轻推", "detail-message-interrupt", "/interrupt"} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing %s", marker)
		}
	}
	lower := strings.ToLower(script)
	if strings.Contains(lower, "takeover") || strings.Contains(script, "转移归属") || strings.Contains(script, "接盘") {
		t.Fatalf("app.js must not expose ownership transfer UI")
	}
}

// TestConsoleAbandonedTerminalMarkers 验证 v3 终态「已终止」标签、计数与筛选入口已内嵌。
func TestConsoleAbandonedTerminalMarkers(t *testing.T) {
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	page := string(html)
	for _, marker := range []string{`data-group-status="abandoned"`, `id="gcount-abandoned"`, `已终止`} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
	script := string(js)
	for _, marker := range []string{"group_abandoned", "abandoned: \"⛔ 已终止\"", "isTerminalGroupStatus", "groupStatusBadgeClass"} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing %s", marker)
		}
	}
}

// TestConsoleHelperTabMarkers 验证 v2.2 Helper 助手独立页签、helper 能力徽标与全量留痕复核入口已内嵌。
func TestConsoleHelperTabMarkers(t *testing.T) {
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	page := string(html)
	for _, marker := range []string{
		`data-tab="helper"`,
		`id="tab-helper"`,
		`id="helper-kind-filter"`,
		`id="helper-status-filter"`,
		`id="helper-runs-list"`,
		`id="helper-run-detail"`,
		`data-helper-detail-tab="result"`,
		`data-helper-detail-tab="files"`,
		`data-helper-detail-tab="commands"`,
		`data-helper-detail-tab="transcript"`,
	} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
	if strings.Contains(page, `id="helper-route-card"`) || strings.Contains(page, `id="helper-route-save"`) {
		t.Fatalf("index.html must not contain default helper route config form")
	}
	script := string(js)
	for _, marker := range []string{
		`{ key: "helper", label: "Helper" }`,
		"/api/v1/helper/runs",
		"/api/v1/executors",
		"/artifact",
		"result.md",
		"accessed_files.json",
		"commands.json",
		"transcript.jsonl",
		"workspace_mutated",
		"data-helper-detail-tab",
	} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing %s", marker)
		}
	}
	if strings.Contains(script, "/api/v1/helper/route") {
		t.Fatalf("app.js must not call removed /api/v1/helper/route endpoint")
	}
	if strings.Contains(script, "console.") {
		t.Fatalf("app.js must not contain console.*")
	}
	for name, content := range map[string]string{"index.html": page, "app.js": script} {
		lower := strings.ToLower(content)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s must not contain external HTTP reference", name)
		}
	}
}

// TestEmbeddedSDKAndThemeManagerContract 验证 Headless SDK 与主题管理器的嵌入契约、无 console 禁令与本地资产引用顺序。
func TestEmbeddedSDKAndThemeManagerContract(t *testing.T) {
	coreMarkers := []string{
		"window.MaesGateCore",
		"X-CSRF-Token",
		"/api/v1/auth/status",
		"/api/v1/auth/setup",
		"/api/v1/auth/login",
		"/api/v1/auth/logout",
		"EventSource",
		"scheduleSSEReconnect",
		"subscribe",
		"getState",
		"loading",
		"getTheme",
		"setTheme",
		"getColorMode",
		"setColorMode",
		"loadBoard",
		"loadGroupDetail",
		"loadTaskDetail",
		"loadExecutors",
		"loadNodes",
		"loadHelperRuns",
		"approvePlan",
		"rejectPlan",
		"dispatch",
		"approveDelivery",
		"requestRework",
		"intervene",
		"approveNode",
	}
	themeMarkers := []string{
		"window.MaesGateThemeManager",
		"/api/v1/themes",
		"localStorage",
		"prefers-color-scheme",
		"mg-theme",
		"mg-color-mode",
		"supports_modes",
		"data-color-mode",
		"data-theme",
		"tokens.css",
		"template.js",
		"import(",
		"unmount",
		"mount",
		"onColorModeChange",
		"light",
		"dark",
		"system",
	}
	for name, markers := range map[string][]string{
		"sdk/maesgate-core.js": coreMarkers,
		"sdk/theme-manager.js": themeMarkers,
	} {
		data, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("embedded %s missing: %v", name, err)
		}
		script := string(data)
		for _, marker := range markers {
			if !strings.Contains(script, marker) {
				t.Fatalf("%s missing marker %q", name, marker)
			}
		}
		if strings.Contains(script, "console.") {
			t.Fatalf("%s must not contain console.*", name)
		}
		lower := strings.ToLower(script)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s must not contain external HTTP reference", name)
		}
	}
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := string(html)
	for _, ref := range []string{`src="/sdk/maesgate-core.js"`, `src="/sdk/theme-manager.js"`} {
		if !strings.Contains(page, ref) {
			t.Fatalf("index.html missing local SDK asset reference %s", ref)
		}
	}
	coreIndex := strings.Index(page, `src="/sdk/maesgate-core.js"`)
	themeIndex := strings.Index(page, `src="/sdk/theme-manager.js"`)
	appIndex := strings.Index(page, `src="/app.js"`)
	if coreIndex < 0 || themeIndex < 0 || appIndex < 0 || coreIndex > appIndex || themeIndex > appIndex {
		t.Fatalf("SDK scripts must load before app.js (core=%d theme=%d app=%d)", coreIndex, themeIndex, appIndex)
	}
}

// requiredSemanticColorTokens 是 THEME_SPEC 第 5.2 节规定所有主题必须提供的颜色类语义 Token。
var requiredSemanticColorTokens = []string{
	"--mg-bg:", "--mg-bg-subtle:", "--mg-surface:", "--mg-surface-elevated:",
	"--mg-border:", "--mg-border-subtle:",
	"--mg-text:", "--mg-text-secondary:", "--mg-text-muted:",
	"--mg-accent:", "--mg-accent-soft:",
	"--mg-ok:", "--mg-ok-soft:",
	"--mg-warn:", "--mg-warn-soft:",
	"--mg-danger:", "--mg-danger-soft:",
}

// requiredSemanticBaseTokens 是几何、阴影与字体类语义 Token。
var requiredSemanticBaseTokens = []string{
	"--mg-radius-sm:", "--mg-radius-md:", "--mg-radius-lg:",
	"--mg-shadow-sm:", "--mg-shadow-md:",
	"--mg-font-sans:", "--mg-font-mono:",
}

// extractColorModeBlock 从主题 CSS 中提取指定颜色模式的声明块内容。
func extractColorModeBlock(t *testing.T, css, mode string) string {
	t.Helper()
	marker := `[data-color-mode="` + mode + `"]`
	start := strings.Index(css, marker)
	if start < 0 {
		t.Fatalf("missing color mode selector %s", marker)
	}
	open := strings.Index(css[start:], "{")
	if open < 0 {
		t.Fatalf("missing opening brace after selector %s", marker)
	}
	open += start
	end := strings.Index(css[open:], "}")
	if end < 0 {
		t.Fatalf("missing closing brace for selector %s", marker)
	}
	return css[open : open+end]
}

// TestThemeSemanticTokensCompleteInLightAndDark 验证 base.css 与 maesgate-studio/tokens.css
// 都提供完整语义变量，且亮/暗两套模式各自完整定义颜色 Token。
func TestThemeSemanticTokensCompleteInLightAndDark(t *testing.T) {
	for _, name := range []string{"themes/base.css", "themes/maesgate-studio/tokens.css"} {
		data, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("embedded %s missing: %v", name, err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
		css := string(data)
		lower := strings.ToLower(css)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s must not contain external HTTP reference", name)
		}
		if strings.Contains(css, "console.") {
			t.Fatalf("%s must not contain console.*", name)
		}
		for _, token := range requiredSemanticBaseTokens {
			if !strings.Contains(css, token) {
				t.Fatalf("%s missing base token %s", name, token)
			}
		}
		for _, mode := range []string{"light", "dark"} {
			block := extractColorModeBlock(t, css, mode)
			for _, token := range requiredSemanticColorTokens {
				if !strings.Contains(block, token) {
					t.Fatalf("%s %s mode block missing token %s", name, mode, token)
				}
			}
		}
	}
}

// TestAppCSSUsesSemanticTokensOnly 验证 app.css 顶部引入默认主题 Token，且不再包含任何
// 硬编码色值或旧版 --bg/--panel 等非语义变量。
func TestAppCSSUsesSemanticTokensOnly(t *testing.T) {
	data, err := FS.ReadFile("app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	css := string(data)
	if !strings.Contains(css, `@import url("/themes/maesgate-studio/tokens.css");`) {
		t.Fatalf("app.css must import default theme tokens")
	}
	lower := strings.ToLower(css)
	if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
		t.Fatalf("app.css must not contain external HTTP reference")
	}
	hexColor := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if hexColor.MatchString(css) {
		t.Fatalf("app.css must not contain hardcoded hex colors: %v", hexColor.FindString(css))
	}
	funcColor := regexp.MustCompile(`\b(?:rgb|rgba|hsl|hsla)\(`)
	if funcColor.MatchString(css) {
		t.Fatalf("app.css must not contain hardcoded color functions: %v", funcColor.FindString(css))
	}
	if strings.Contains(css, "color-scheme: dark") {
		t.Fatalf("app.css must not pin color-scheme to dark")
	}
	varPattern := regexp.MustCompile(`var\(--([A-Za-z0-9-]+)`)
	matches := varPattern.FindAllStringSubmatch(css, -1)
	if len(matches) == 0 {
		t.Fatalf("app.css should reference semantic CSS variables")
	}
	for _, match := range matches {
		if !strings.HasPrefix(match[1], "mg-") {
			t.Fatalf("app.css uses non-semantic variable --%s", match[1])
		}
	}
}

// TestIndexAntiFlashColorModeScript 验证 index.html <head> 在样式表之前内联首帧防闪烁脚本，
// 按 localStorage 与 prefers-color-scheme 写入 data-theme 与 data-color-mode。
func TestIndexAntiFlashColorModeScript(t *testing.T) {
	data, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := string(data)
	headEnd := strings.Index(page, "</head>")
	if headEnd < 0 {
		t.Fatalf("index.html missing </head>")
	}
	if !strings.Contains(page, `<meta name="color-scheme" content="light dark">`) {
		t.Fatalf("index.html meta color-scheme must be light dark")
	}
	appCSSIndex := strings.Index(page, `href="/app.css"`)
	if appCSSIndex < 0 || appCSSIndex > headEnd {
		t.Fatalf("index.html app.css link missing in head (index=%d headEnd=%d)", appCSSIndex, headEnd)
	}
	for _, marker := range []string{"localStorage", "mg-theme", "mg-color-mode", "prefers-color-scheme", "data-theme", "data-color-mode", "matchMedia", "setAttribute"} {
		index := strings.Index(page, marker)
		if index < 0 {
			t.Fatalf("index.html missing anti-flash marker %q", marker)
		}
		if index > headEnd {
			t.Fatalf("anti-flash marker %q must live inside head", marker)
		}
	}
	flashIndex := strings.Index(page, "mg-color-mode")
	if flashIndex > appCSSIndex {
		t.Fatalf("anti-flash script must run before stylesheet link (script=%d css=%d)", flashIndex, appCSSIndex)
	}
	if strings.Contains(page, "console.") {
		t.Fatalf("index.html must not contain console.*")
	}
	lower := strings.ToLower(page)
	if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
		t.Fatalf("index.html must not contain external HTTP reference")
	}
}
