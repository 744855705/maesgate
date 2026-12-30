package web

import (
	"strings"
	"testing"
)

// TestTasksFirstSidebarLayoutMarkers 验证侧边栏 + Tasks-First 主工作区布局已嵌入：
// 可折叠侧边导航、底部主题/配色/管理员登出、单行紧凑工具条与首屏任务优先顺序。
func TestTasksFirstSidebarLayoutMarkers(t *testing.T) {
	pageRaw, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	jsRaw, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	cssRaw, err := FS.ReadFile("app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	page := string(pageRaw)
	script := string(jsRaw)
	css := string(cssRaw)

	for _, marker := range []string{
		`id="sidebar"`,
		`id="sidebar-toggle"`,
		`data-sidebar-toggle`,
		`id="sidebar-mobile-toggle"`,
		`data-tab="board"`,
		`data-tab="nodes"`,
		`data-tab="helper"`,
		`data-tab="notify"`,
		`data-tab="disaster"`,
		`任务总览`,
		`执行器与节点`,
		`Helper 留痕`,
		`消息推送`,
		`系统与容灾`,
		`id="color-mode-switch"`,
		`data-color-mode-option="light"`,
		`data-color-mode-option="dark"`,
		`data-color-mode-option="system"`,
		`id="theme-select"`,
		`id="admin-auth-pill"`,
		`id="admin-logout-btn"`,
		`id="admin-login-btn"`,
	} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing sidebar/theme marker %s", marker)
		}
	}
	// 主题选择器、配色切换与管理员登出必须位于侧边栏区域内。
	sidebarStart := strings.Index(page, `id="sidebar"`)
	sidebarEnd := strings.Index(page, `</aside>`)
	if sidebarStart < 0 || sidebarEnd <= sidebarStart {
		t.Fatalf("index.html missing sidebar container")
	}
	sidebarHTML := page[sidebarStart:sidebarEnd]
	for _, marker := range []string{`id="theme-select"`, `id="color-mode-switch"`, `id="admin-logout-btn"`, `id="admin-auth-pill"`} {
		if !strings.Contains(sidebarHTML, marker) {
			t.Fatalf("sidebar missing bottom control marker %s", marker)
		}
	}

	for _, marker := range []string{
		`class="board-toolbar"`,
		`id="group-status-filter"`,
		`id="repo-filter"`,
		`id="group-search"`,
		`id="executor-status-dots"`,
		`id="filters-toggle"`,
		`id="board-advanced-filters"`,
	} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing tasks-first toolbar marker %s", marker)
		}
	}
	// 首屏任务优先：任务组容器存在，且主看板不包含全局汇总统计 #stats 或全局 ERP 效能总览 #board-insights / #metrics-overview-card。
	if !strings.Contains(page, `id="groups"`) {
		t.Fatalf("index.html missing groups container")
	}
	for _, forbidden := range []string{`id="stats"`, `id="board-insights"`, `id="metrics-overview-card"`} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("index.html must not contain global summary %s (metrics and subtask stats belong inside each task group)", forbidden)
		}
	}
	if !strings.Contains(page, `data-group-status="pending_merge"`) {
		t.Fatalf("index.html missing pending_merge group status filter pill")
	}
	if !strings.Contains(page, `data-group-status="frozen"`) {
		t.Fatalf("index.html missing frozen group status filter pill")
	}
	boardStart := strings.Index(page, `id="tab-board"`)
	boardEnd := strings.Index(page, `id="tab-notify"`)
	if boardStart < 0 || boardEnd <= boardStart {
		t.Fatalf("index.html missing board section bounds")
	}
	if strings.Contains(page[boardStart:boardEnd], `id="executor-strip"`) {
		t.Fatalf("executor cards must not sit above tasks in tab-board")
	}
	// 执行器卡片列表必须整合到「执行器与节点」视图中。
	executorIndex := strings.Index(page, `id="executor-strip"`)
	nodesIndex := strings.Index(page, `id="tab-nodes"`)
	groupDetailIndex := strings.Index(page, `id="page-group-detail"`)
	if executorIndex < 0 || nodesIndex < 0 || groupDetailIndex < 0 {
		t.Fatalf("index.html missing executor-strip/tab-nodes/page-group-detail markers")
	}
	if executorIndex < nodesIndex || executorIndex > groupDetailIndex {
		t.Fatalf("executor-strip must live inside tab-nodes view (executor=%d nodes=%d groupDetail=%d)", executorIndex, nodesIndex, groupDetailIndex)
	}

	for _, marker := range []string{
		`renderExecutorStatusDots`,
		`executor-status-dots`,
		`data-color-mode-option`,
		`MaesGateThemeManager`,
		`setColorMode`,
		`setTheme`,
		`mg-sidebar-collapsed`,
		`setSidebarCollapsed`,
		`setSidebarOpen`,
		`board-advanced-filters`,
		`filters-toggle`,
		`PAGE_TITLES`,
	} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing tasks-first/sidebar marker %s", marker)
		}
	}
	for _, marker := range []string{
		`.sidebar {`,
		`.side-nav .tab-btn`,
		`.board-toolbar {`,
		`.executor-status-dots {`,
		`body.sidebar-collapsed .sidebar`,
		`@media (max-width: 900px)`,
	} {
		if !strings.Contains(css, marker) {
			t.Fatalf("app.css missing sidebar/tasks-first style %s", marker)
		}
	}
	for name, content := range map[string]string{"index.html": page, "app.js": script, "app.css": css} {
		lower := strings.ToLower(content)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s must not contain external HTTP reference", name)
		}
		if strings.Contains(content, "console.") {
			t.Fatalf("%s must not contain console.*", name)
		}
	}

	renderGroupStart := strings.Index(script, "function renderGroup(")
	renderGroupEnd := strings.Index(script, "async function saveGroupNotes(")
	if renderGroupStart < 0 || renderGroupEnd <= renderGroupStart {
		t.Fatalf("app.js missing renderGroup bounds")
	}
	renderGroupBody := script[renderGroupStart:renderGroupEnd]
	if strings.Contains(renderGroupBody, "${chainBarHtml}") && !strings.Contains(renderGroupBody, "var chainBarHtml") {
		t.Fatalf("renderGroup references undefined chainBarHtml")
	}
}
