package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/web"
)

func newThemeTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, err := New(Options{
		HomeDir: t.TempDir(),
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
	return srv, ts
}

func mustWriteThemeTestFile(t *testing.T, fullPath, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(fullPath), err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", fullPath, err)
	}
}

func httpGetThemeBody(t *testing.T, client *http.Client, url string) (int, http.Header, []byte) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp.StatusCode, resp.Header.Clone(), body
}

func fetchThemeList(t *testing.T, client *http.Client, baseURL string) []themeInfo {
	t.Helper()
	status, headers, body := httpGetThemeBody(t, client, baseURL+"/api/v1/themes")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/themes status = %d want 200 (body=%s)", status, string(body))
	}
	if !strings.Contains(headers.Get("Content-Type"), "application/json") {
		t.Fatalf("GET /api/v1/themes content-type = %q want JSON", headers.Get("Content-Type"))
	}
	var payload struct {
		OK     bool        `json:"ok"`
		Themes []themeInfo `json:"themes"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode themes response: %v (body=%s)", err, string(body))
	}
	if !payload.OK {
		t.Fatalf("themes response ok = false: %s", string(body))
	}
	return payload.Themes
}

func findTheme(themes []themeInfo, id string) (themeInfo, bool) {
	for _, theme := range themes {
		if theme.ID == id {
			return theme, true
		}
	}
	return themeInfo{}, false
}

// TestThemesListBuiltinAndPublic 验证 /api/v1/themes 免鉴权即可发现内置主题，
// 且内置主题资源可由 /themes/{id}/{path...} 直接读取。
func TestThemesListBuiltinAndPublic(t *testing.T) {
	_, ts := newThemeTestServer(t)
	themes := fetchThemeList(t, ts.Client(), ts.URL)
	studio, ok := findTheme(themes, "maesgate-studio")
	if !ok {
		t.Fatalf("built-in theme maesgate-studio not discovered: %+v", themes)
	}
	if studio.Source != "builtin" {
		t.Fatalf("studio source = %q want builtin", studio.Source)
	}
	if studio.Name == "" || studio.Description == "" {
		t.Fatalf("studio metadata missing: %+v", studio)
	}
	if studio.Level != 1 {
		t.Fatalf("studio level = %d want 1", studio.Level)
	}
	if strings.Join(studio.SupportsModes, ",") != "light,dark,system" {
		t.Fatalf("studio supports_modes = %v want [light dark system]", studio.SupportsModes)
	}
	if studio.EntryCSS != "tokens.css" {
		t.Fatalf("studio entry_css = %q want tokens.css", studio.EntryCSS)
	}

	status, headers, body := httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/maesgate-studio/theme.json")
	if status != http.StatusOK {
		t.Fatalf("GET built-in theme.json status = %d want 200 (body=%s)", status, string(body))
	}
	if !strings.Contains(headers.Get("Content-Type"), "application/json") {
		t.Fatalf("theme.json content-type = %q want JSON", headers.Get("Content-Type"))
	}
	if headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("theme.json cache-control = %q want no-store", headers.Get("Cache-Control"))
	}
	embedded, err := web.FS.ReadFile("themes/maesgate-studio/theme.json")
	if err != nil {
		t.Fatalf("read embedded theme.json: %v", err)
	}
	if !bytes.Equal(body, embedded) {
		t.Fatalf("served theme.json does not match embedded manifest")
	}

	status, headers, body = httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/maesgate-studio/tokens.css")
	if status != http.StatusOK {
		t.Fatalf("GET built-in tokens.css status = %d want 200 (body=%s)", status, string(body))
	}
	if !strings.Contains(headers.Get("Content-Type"), "text/css") {
		t.Fatalf("tokens.css content-type = %q want text/css", headers.Get("Content-Type"))
	}
	if headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("tokens.css cache-control = %q want no-store", headers.Get("Cache-Control"))
	}
	if len(bytes.TrimSpace(body)) == 0 {
		t.Fatalf("built-in tokens.css returned empty body")
	}
	status, _, body = httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/missing-theme/theme.json")
	if status != http.StatusNotFound || !strings.Contains(string(body), `"not_found"`) {
		t.Fatalf("missing theme status = %d body=%s want 404 JSON not_found", status, string(body))
	}
}

// TestThemesExternalOverrideAndHotReload 验证外部 ~/.maesgate/themes 覆盖内置主题、
// 同名主题整包优先、文件级回退内置，以及修改/删除后无需重启即可热加载。
func TestThemesExternalOverrideAndHotReload(t *testing.T) {
	srv, ts := newThemeTestServer(t)
	home := srv.opts.HomeDir
	client := ts.Client()

	demoDir := filepath.Join(home, "themes", "demo")
	mustWriteThemeTestFile(t, filepath.Join(demoDir, "theme.json"), `{"id":"demo","name":"Demo","description":"external demo","level":1,"supports_modes":["dark","light"],"entry_css":"tokens.css"}`)
	mustWriteThemeTestFile(t, filepath.Join(demoDir, "tokens.css"), "body{--mg-bg:#111;}\n")

	themes := fetchThemeList(t, client, ts.URL)
	demo, ok := findTheme(themes, "demo")
	if !ok {
		t.Fatalf("external theme demo not discovered: %+v", themes)
	}
	if demo.Source != "external" || demo.Name != "Demo" || demo.EntryCSS != "tokens.css" {
		t.Fatalf("unexpected external demo manifest: %+v", demo)
	}
	if strings.Join(demo.SupportsModes, ",") != "light,dark" {
		t.Fatalf("demo supports_modes = %v want normalized [light dark]", demo.SupportsModes)
	}

	status, headers, body := httpGetThemeBody(t, client, ts.URL+"/themes/demo/tokens.css")
	if status != http.StatusOK || string(body) != "body{--mg-bg:#111;}\n" {
		t.Fatalf("GET external demo tokens.css status=%d body=%q", status, string(body))
	}
	if !strings.Contains(headers.Get("Content-Type"), "text/css") || headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("demo tokens.css headers = %v", headers)
	}

	// 热加载：不重启服务，覆盖文件后下一次请求立刻读到新内容。
	mustWriteThemeTestFile(t, filepath.Join(demoDir, "tokens.css"), "body{--mg-bg:#222;}\n")
	status, _, body = httpGetThemeBody(t, client, ts.URL+"/themes/demo/tokens.css")
	if status != http.StatusOK || string(body) != "body{--mg-bg:#222;}\n" {
		t.Fatalf("hot-reloaded demo tokens.css status=%d body=%q", status, string(body))
	}

	// 外部同名主题覆盖内置主题：发现结果与资源都切换到外部版本。
	studioDir := filepath.Join(home, "themes", "maesgate-studio")
	externalStudioManifest := `{"id":"maesgate-studio","name":"Studio External","description":"override","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`
	mustWriteThemeTestFile(t, filepath.Join(studioDir, "theme.json"), externalStudioManifest)
	mustWriteThemeTestFile(t, filepath.Join(studioDir, "tokens.css"), "/* external studio */\n")

	themes = fetchThemeList(t, client, ts.URL)
	studio, ok := findTheme(themes, "maesgate-studio")
	if !ok || studio.Source != "external" || studio.Name != "Studio External" {
		t.Fatalf("external studio override not applied: %+v", studio)
	}
	status, _, body = httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-studio/theme.json")
	if status != http.StatusOK || string(body) != externalStudioManifest {
		t.Fatalf("served external studio theme.json status=%d body=%q", status, string(body))
	}
	status, _, body = httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-studio/tokens.css")
	if status != http.StatusOK || string(body) != "/* external studio */\n" {
		t.Fatalf("served external studio tokens.css status=%d body=%q", status, string(body))
	}

	// 删除外部覆盖后回退内置主题。
	if err := os.RemoveAll(studioDir); err != nil {
		t.Fatalf("remove external studio: %v", err)
	}
	themes = fetchThemeList(t, client, ts.URL)
	studio, ok = findTheme(themes, "maesgate-studio")
	if !ok || studio.Source != "builtin" || studio.Name != "MaesGate Studio" {
		t.Fatalf("builtin studio not restored after external removal: %+v", studio)
	}
	status, _, body = httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-studio/theme.json")
	embedded, err := web.FS.ReadFile("themes/maesgate-studio/theme.json")
	if err != nil {
		t.Fatalf("read embedded theme.json: %v", err)
	}
	if status != http.StatusOK || !bytes.Equal(body, embedded) {
		t.Fatalf("served theme.json did not fall back to builtin: status=%d", status)
	}

	// 文件级回退：外部目录只提供覆盖文件、没有 manifest 时，自定义文件走外部，其余回退内置。
	mustWriteThemeTestFile(t, filepath.Join(studioDir, "custom.css"), "/* custom overlay */\n")
	themes = fetchThemeList(t, client, ts.URL)
	studio, ok = findTheme(themes, "maesgate-studio")
	if !ok || studio.Source != "builtin" {
		t.Fatalf("partial external overlay must not replace builtin manifest: %+v", studio)
	}
	status, _, body = httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-studio/custom.css")
	if status != http.StatusOK || string(body) != "/* custom overlay */\n" {
		t.Fatalf("external partial overlay not served: status=%d body=%q", status, string(body))
	}
	status, _, body = httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-studio/theme.json")
	if status != http.StatusOK || !bytes.Equal(body, embedded) {
		t.Fatalf("theme.json must fall back to builtin when missing externally: status=%d", status)
	}
}

// TestThemesMalformedManifestTolerated 验证畸形/非法 theme.json 只跳过该主题，不影响其他主题。
func TestThemesMalformedManifestTolerated(t *testing.T) {
	srv, ts := newThemeTestServer(t)
	root := filepath.Join(srv.opts.HomeDir, "themes")
	cases := map[string]string{
		"badjson":     "{not json",
		"missingname": `{"id":"missingname","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`,
		"badlevel":    `{"id":"badlevel","name":"Bad","level":3,"supports_modes":["light"],"entry_css":"tokens.css"}`,
		"badmode":     `{"id":"badmode","name":"Bad","level":1,"supports_modes":["neon"],"entry_css":"tokens.css"}`,
		"badcss":      `{"id":"badcss","name":"Bad","level":1,"supports_modes":["light"],"entry_css":"../escape.css"}`,
		"badid":       `{"id":"other","name":"Bad","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`,
		"level2nojs":  `{"id":"level2nojs","name":"Bad","level":2,"supports_modes":["light"],"entry_css":"tokens.css"}`,
	}
	for id, manifest := range cases {
		mustWriteThemeTestFile(t, filepath.Join(root, id, "theme.json"), manifest)
	}
	mustWriteThemeTestFile(t, filepath.Join(root, "good", "theme.json"), `{"id":"good","name":"Good","description":"valid","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`)
	mustWriteThemeTestFile(t, filepath.Join(root, "good", "tokens.css"), "/* good */\n")

	themes := fetchThemeList(t, ts.Client(), ts.URL)
	if _, ok := findTheme(themes, "good"); !ok {
		t.Fatalf("valid external theme good should be discovered: %+v", themes)
	}
	if _, ok := findTheme(themes, "maesgate-studio"); !ok {
		t.Fatalf("builtin theme should survive malformed external manifests: %+v", themes)
	}
	for id := range cases {
		if _, ok := findTheme(themes, id); ok {
			t.Fatalf("malformed theme %q must be skipped", id)
		}
	}
}

// TestThemesAssetRequiresDiscoveredTheme 验证未通过发现校验的主题目录不服务任何静态资源，
// 而合法外部主题与内置主题仍可正常读取资源。
func TestThemesAssetRequiresDiscoveredTheme(t *testing.T) {
	srv, ts := newThemeTestServer(t)
	root := filepath.Join(srv.opts.HomeDir, "themes")

	mustWriteThemeTestFile(t, filepath.Join(root, "rogue", "theme.json"), "{not json")
	mustWriteThemeTestFile(t, filepath.Join(root, "rogue", "secret.css"), "ROGUE\n")
	mustWriteThemeTestFile(t, filepath.Join(root, "nomanifest", "secret.css"), "NOMANIFEST\n")
	mustWriteThemeTestFile(t, filepath.Join(root, "mismatch", "theme.json"), `{"id":"other","name":"Mismatch","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`)
	mustWriteThemeTestFile(t, filepath.Join(root, "mismatch", "secret.css"), "MISMATCH\n")
	mustWriteThemeTestFile(t, filepath.Join(root, "good", "theme.json"), `{"id":"good","name":"Good","description":"valid","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`)
	mustWriteThemeTestFile(t, filepath.Join(root, "good", "tokens.css"), "/* good */\n")

	for _, path := range []string{
		"/themes/rogue/secret.css",
		"/themes/nomanifest/secret.css",
		"/themes/mismatch/secret.css",
	} {
		status, _, body := httpGetThemeBody(t, ts.Client(), ts.URL+path)
		if status != http.StatusNotFound {
			t.Fatalf("GET %s = %d want 404 (body=%q)", path, status, string(body))
		}
	}

	status, _, body := httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/good/tokens.css")
	if status != http.StatusOK || string(body) != "/* good */\n" {
		t.Fatalf("valid external theme asset = %d %q, want 200 /* good */", status, string(body))
	}
	status, _, body = httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/maesgate-paper/tokens.css")
	embedded, err := web.FS.ReadFile("themes/maesgate-paper/tokens.css")
	if err != nil {
		t.Fatalf("read embedded maesgate-paper tokens.css: %v", err)
	}
	if status != http.StatusOK || !bytes.Equal(body, embedded) {
		t.Fatalf("builtin maesgate-paper tokens = %d %q, want embedded content", status, string(body))
	}
}

// TestThemesPathTraversalAndSymlinkEscape 验证编码穿越、绝对路径、反斜杠、非法 id 与
// 文件/主题目录符号链接逃逸都被拦截，且绝不泄露主题根之外的文件内容。
func TestThemesPathTraversalAndSymlinkEscape(t *testing.T) {
	srv, ts := newThemeTestServer(t)
	home := srv.opts.HomeDir
	secretPath := filepath.Join(home, "secret.css")
	mustWriteThemeTestFile(t, secretPath, "TOP-SECRET-OUTSIDE\n")

	themeDir := filepath.Join(home, "themes", "demo")
	mustWriteThemeTestFile(t, filepath.Join(themeDir, "theme.json"), `{"id":"demo","name":"Demo","description":"demo","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`)
	mustWriteThemeTestFile(t, filepath.Join(themeDir, "tokens.css"), "/* demo tokens */\n")
	if err := os.Symlink(secretPath, filepath.Join(themeDir, "leak.css")); err != nil {
		t.Fatalf("create file symlink: %v", err)
	}

	outsideTheme := filepath.Join(home, "outside-theme")
	mustWriteThemeTestFile(t, filepath.Join(outsideTheme, "theme.json"), `{"id":"link","name":"Outside","description":"outside","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`)
	mustWriteThemeTestFile(t, filepath.Join(outsideTheme, "passwd.txt"), "OUTSIDE-THEME\n")
	if err := os.Symlink(outsideTheme, filepath.Join(home, "themes", "link")); err != nil {
		t.Fatalf("create theme dir symlink: %v", err)
	}

	symManifestDir := filepath.Join(home, "themes", "symman")
	if err := os.MkdirAll(symManifestDir, 0o755); err != nil {
		t.Fatalf("mkdir symman: %v", err)
	}
	if err := os.Symlink(secretPath, filepath.Join(symManifestDir, "theme.json")); err != nil {
		t.Fatalf("create manifest symlink: %v", err)
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	badPaths := []string{
		"/themes/demo/..%2F..%2Fsecret.css",
		"/themes/demo/%2E%2E%2Fsecret.css",
		"/themes/demo/%2E%2E/%2E%2E/secret.css",
		"/themes/demo/..%5Csecret.css",
		"/themes/demo/%2Fetc%2Fpasswd",
		"/themes/demo/leak.css",
		"/themes/demo/theme.json%00.css",
		"/themes/link/theme.json",
		"/themes/link/passwd.txt",
		"/themes/symman/theme.json",
		"/themes/a..b/theme.json",
		"/themes/.hidden/theme.json",
	}
	for _, path := range badPaths {
		resp, err := client.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("GET %s unexpectedly succeeded (body=%q)", path, string(body))
		}
		if strings.Contains(string(body), "TOP-SECRET-OUTSIDE") || strings.Contains(string(body), "OUTSIDE-THEME") {
			t.Fatalf("GET %s leaked outside file content: %q", path, string(body))
		}
	}

	status, _, body := httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/demo/tokens.css")
	if status != http.StatusOK || string(body) != "/* demo tokens */\n" {
		t.Fatalf("control demo tokens.css status=%d body=%q", status, string(body))
	}
	themes := fetchThemeList(t, ts.Client(), ts.URL)
	if _, ok := findTheme(themes, "link"); ok {
		t.Fatalf("symlinked theme directory must not be discovered")
	}
	if _, ok := findTheme(themes, "symman"); ok {
		t.Fatalf("theme with symlinked manifest must not be discovered")
	}
	if _, ok := findTheme(themes, "demo"); !ok {
		t.Fatalf("legitimate external theme demo should still be discovered")
	}
}

// TestThemesContentTypes 验证 Level 2 manifest 字段与各扩展名的 Content-Type 映射。
func TestThemesContentTypes(t *testing.T) {
	srv, ts := newThemeTestServer(t)
	dir := filepath.Join(srv.opts.HomeDir, "themes", "mime")
	manifest := `{"id":"mime","name":"Mime","description":"content types","level":2,"supports_modes":["light","dark"],"entry_css":"tokens.css","entry_js":"template.js"}`
	mustWriteThemeTestFile(t, filepath.Join(dir, "theme.json"), manifest)
	mustWriteThemeTestFile(t, filepath.Join(dir, "tokens.css"), "/* tokens */\n")
	mustWriteThemeTestFile(t, filepath.Join(dir, "template.js"), "export function mount() {}\nexport function onColorModeChange() {}\nexport function unmount() {}\n")
	mustWriteThemeTestFile(t, filepath.Join(dir, "logo.svg"), "<svg></svg>\n")
	mustWriteThemeTestFile(t, filepath.Join(dir, "icon.png"), "PNGDATA")
	mustWriteThemeTestFile(t, filepath.Join(dir, "font.woff2"), "WOFF2DATA")
	mustWriteThemeTestFile(t, filepath.Join(dir, "data.bin"), "BINDATA")

	themes := fetchThemeList(t, ts.Client(), ts.URL)
	mime, ok := findTheme(themes, "mime")
	if !ok {
		t.Fatalf("mime theme not discovered: %+v", themes)
	}
	if mime.Level != 2 || mime.EntryCSS != "tokens.css" || mime.EntryJS != "template.js" {
		t.Fatalf("unexpected level 2 manifest info: %+v", mime)
	}
	if strings.Join(mime.SupportsModes, ",") != "light,dark" {
		t.Fatalf("mime supports_modes = %v want [light dark]", mime.SupportsModes)
	}

	expected := map[string]string{
		"theme.json":  "application/json; charset=utf-8",
		"tokens.css":  "text/css; charset=utf-8",
		"template.js": "text/javascript; charset=utf-8",
		"logo.svg":    "image/svg+xml",
		"icon.png":    "image/png",
		"font.woff2":  "font/woff2",
		"data.bin":    "application/octet-stream",
	}
	for name, wantType := range expected {
		status, headers, body := httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/mime/"+name)
		if status != http.StatusOK {
			t.Fatalf("GET %s status = %d want 200", name, status)
		}
		if got := headers.Get("Content-Type"); got != wantType {
			t.Fatalf("GET %s content-type = %q want %q", name, got, wantType)
		}
		if headers.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s cache-control = %q want no-store", name, headers.Get("Cache-Control"))
		}
		if len(bytes.TrimSpace(body)) == 0 {
			t.Fatalf("GET %s returned empty body", name)
		}
	}
}

// TestThemesOfficialBuiltinPackages 验证三套官方内置主题通过 /api/v1/themes 稳定发现，
// 每套主题的 theme.json、tokens.css 以及 Level 2 的 template.js 都能经静态资源路由加载。
func TestThemesOfficialBuiltinPackages(t *testing.T) {
	_, ts := newThemeTestServer(t)
	themes := fetchThemeList(t, ts.Client(), ts.URL)
	official := []struct {
		id       string
		level    int
		entryCSS string
		entryJS  string
	}{
		{id: "maesgate-paper", level: 1, entryCSS: "tokens.css"},
		{id: "maesgate-studio", level: 1, entryCSS: "tokens.css"},
		{id: "maesgate-terminal", level: 2, entryCSS: "tokens.css", entryJS: "template.js"},
	}
	previous := ""
	for _, want := range official {
		got, ok := findTheme(themes, want.id)
		if !ok {
			t.Fatalf("official built-in theme %q not discovered: %+v", want.id, themes)
		}
		if got.Source != "builtin" {
			t.Fatalf("%s source = %q want builtin", want.id, got.Source)
		}
		if got.Name == "" || got.Description == "" {
			t.Fatalf("%s metadata missing: %+v", want.id, got)
		}
		if got.Level != want.level {
			t.Fatalf("%s level = %d want %d", want.id, got.Level, want.level)
		}
		if strings.Join(got.SupportsModes, ",") != "light,dark,system" {
			t.Fatalf("%s supports_modes = %v want [light dark system]", want.id, got.SupportsModes)
		}
		if got.EntryCSS != want.entryCSS || got.EntryJS != want.entryJS {
			t.Fatalf("%s entries = (%q,%q) want (%q,%q)", want.id, got.EntryCSS, got.EntryJS, want.entryCSS, want.entryJS)
		}
		if got.ID < previous {
			t.Fatalf("themes must be sorted by id: %q appeared after %q", got.ID, previous)
		}
		previous = got.ID

		assets := []struct {
			file        string
			contentType string
		}{
			{file: "theme.json", contentType: "application/json"},
			{file: want.entryCSS, contentType: "text/css"},
		}
		if want.entryJS != "" {
			assets = append(assets, struct {
				file        string
				contentType string
			}{file: want.entryJS, contentType: "javascript"})
		}
		for _, asset := range assets {
			status, headers, body := httpGetThemeBody(t, ts.Client(), ts.URL+"/themes/"+want.id+"/"+asset.file)
			if status != http.StatusOK {
				t.Fatalf("GET /themes/%s/%s status = %d want 200 (body=%s)", want.id, asset.file, status, string(body))
			}
			if !strings.Contains(headers.Get("Content-Type"), asset.contentType) {
				t.Fatalf("GET /themes/%s/%s content-type = %q want %q", want.id, asset.file, headers.Get("Content-Type"), asset.contentType)
			}
			if headers.Get("Cache-Control") != "no-store" {
				t.Fatalf("GET /themes/%s/%s cache-control = %q want no-store", want.id, asset.file, headers.Get("Cache-Control"))
			}
			if len(bytes.TrimSpace(body)) == 0 {
				t.Fatalf("GET /themes/%s/%s returned empty body", want.id, asset.file)
			}
			embedded, err := web.FS.ReadFile("themes/" + want.id + "/" + asset.file)
			if err != nil {
				t.Fatalf("read embedded themes/%s/%s: %v", want.id, asset.file, err)
			}
			if !bytes.Equal(body, embedded) {
				t.Fatalf("GET /themes/%s/%s does not match embedded asset", want.id, asset.file)
			}
		}
	}
}

// TestThemesExternalOverrideOfficialPackages 验证外部目录可覆盖官方内置主题包（含 Level 2 模板脚本），
// 删除外部覆盖后立即回退内置版本，且不需要重启服务。
func TestThemesExternalOverrideOfficialPackages(t *testing.T) {
	srv, ts := newThemeTestServer(t)
	home := srv.opts.HomeDir
	client := ts.Client()

	paperDir := filepath.Join(home, "themes", "maesgate-paper")
	paperManifest := `{"id":"maesgate-paper","name":"Paper External","description":"override paper","level":1,"supports_modes":["light"],"entry_css":"tokens.css"}`
	mustWriteThemeTestFile(t, filepath.Join(paperDir, "theme.json"), paperManifest)
	mustWriteThemeTestFile(t, filepath.Join(paperDir, "tokens.css"), "/* external paper */\n")

	themes := fetchThemeList(t, client, ts.URL)
	paper, ok := findTheme(themes, "maesgate-paper")
	if !ok || paper.Source != "external" || paper.Name != "Paper External" {
		t.Fatalf("external maesgate-paper override not applied: %+v", paper)
	}
	if strings.Join(paper.SupportsModes, ",") != "light" {
		t.Fatalf("external maesgate-paper supports_modes = %v want [light]", paper.SupportsModes)
	}
	status, headers, body := httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-paper/tokens.css")
	if status != http.StatusOK || string(body) != "/* external paper */\n" {
		t.Fatalf("GET external maesgate-paper tokens.css status=%d body=%q", status, string(body))
	}
	if !strings.Contains(headers.Get("Content-Type"), "text/css") {
		t.Fatalf("external paper tokens.css content-type = %q want text/css", headers.Get("Content-Type"))
	}

	terminalDir := filepath.Join(home, "themes", "maesgate-terminal")
	terminalManifest := `{"id":"maesgate-terminal","name":"Terminal External","description":"override terminal","level":2,"supports_modes":["light","dark","system"],"entry_css":"tokens.css","entry_js":"template.js"}`
	mustWriteThemeTestFile(t, filepath.Join(terminalDir, "theme.json"), terminalManifest)
	mustWriteThemeTestFile(t, filepath.Join(terminalDir, "tokens.css"), "/* external terminal */\n")
	mustWriteThemeTestFile(t, filepath.Join(terminalDir, "template.js"), "export function mount() {}\nexport function onColorModeChange() {}\nexport function unmount() {}\n")

	themes = fetchThemeList(t, client, ts.URL)
	terminal, ok := findTheme(themes, "maesgate-terminal")
	if !ok || terminal.Source != "external" || terminal.Name != "Terminal External" || terminal.Level != 2 || terminal.EntryJS != "template.js" {
		t.Fatalf("external maesgate-terminal override not applied: %+v", terminal)
	}
	status, headers, body = httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-terminal/template.js")
	if status != http.StatusOK || !strings.Contains(string(body), "export function mount") {
		t.Fatalf("GET external maesgate-terminal template.js status=%d body=%q", status, string(body))
	}
	if !strings.Contains(headers.Get("Content-Type"), "javascript") {
		t.Fatalf("external terminal template.js content-type = %q want javascript", headers.Get("Content-Type"))
	}

	// 删除外部覆盖后，三套官方主题都回退到内嵌版本。
	if err := os.RemoveAll(paperDir); err != nil {
		t.Fatalf("remove external paper: %v", err)
	}
	if err := os.RemoveAll(terminalDir); err != nil {
		t.Fatalf("remove external terminal: %v", err)
	}
	themes = fetchThemeList(t, client, ts.URL)
	for _, id := range []string{"maesgate-paper", "maesgate-terminal"} {
		restored, found := findTheme(themes, id)
		if !found || restored.Source != "builtin" {
			t.Fatalf("builtin %s not restored after external removal: %+v", id, restored)
		}
	}
	for _, file := range []string{"tokens.css", "template.js"} {
		status, _, body = httpGetThemeBody(t, client, ts.URL+"/themes/maesgate-terminal/"+file)
		if status != http.StatusOK {
			t.Fatalf("GET restored built-in terminal %s status = %d want 200", file, status)
		}
		embedded, err := web.FS.ReadFile("themes/maesgate-terminal/" + file)
		if err != nil {
			t.Fatalf("read embedded terminal %s: %v", file, err)
		}
		if !bytes.Equal(body, embedded) {
			t.Fatalf("restored built-in terminal %s does not match embedded asset", file)
		}
	}
}

// TestThemeValidationHelpers 用正反样本直接校验自定义 id 与资源路径过滤规则。
func TestThemeValidationHelpers(t *testing.T) {
	validIDs := []string{"a", "maesgate-studio", "Theme_1.2", "A1-b_2.c"}
	for _, id := range validIDs {
		if !validThemeID(id) {
			t.Fatalf("validThemeID(%q) = false want true", id)
		}
	}
	invalidIDs := []string{"", ".", "..", "a..b", "-a", ".hidden", "a/b", "a\\b", "a b", "a\x00b", strings.Repeat("a", 65)}
	for _, id := range invalidIDs {
		if validThemeID(id) {
			t.Fatalf("validThemeID(%q) = true want false", id)
		}
	}

	validPaths := []string{"theme.json", "tokens.css", "assets/logo.svg", "a/b/c.css"}
	for _, rel := range validPaths {
		if !validThemeAssetPath(rel) {
			t.Fatalf("validThemeAssetPath(%q) = false want true", rel)
		}
	}
	invalidPaths := []string{"", ".", "..", "/abs.css", "a/../b.css", "a/./b.css", "a//b.css", "a\\b.css", "a\x00b.css", "a/", "../x", "./a"}
	for _, rel := range invalidPaths {
		if validThemeAssetPath(rel) {
			t.Fatalf("validThemeAssetPath(%q) = true want false", rel)
		}
	}
}
