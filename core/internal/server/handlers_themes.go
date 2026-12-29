package server

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/744855705/maesgate/core/web"
)

const (
	themeSourceBuiltin  = "builtin"
	themeSourceExternal = "external"

	themeDirName      = "themes"
	themeManifestFile = "theme.json"
)

// errThemeAssetOutside 表示请求或符号链接解析后逃逸出主题根目录。
var errThemeAssetOutside = errors.New("theme asset outside theme root")

// themeManifest 是 theme.json 的落盘结构。未知字段会被忽略以保留向前兼容性。
type themeManifest struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Level         int      `json:"level"`
	SupportsModes []string `json:"supports_modes"`
	EntryCSS      string   `json:"entry_css"`
	EntryJS       string   `json:"entry_js"`
}

// themeInfo 是 GET /api/v1/themes 返回的公开主题摘要。
type themeInfo struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Level         int      `json:"level"`
	SupportsModes []string `json:"supports_modes"`
	Source        string   `json:"source"`
	EntryCSS      string   `json:"entry_css"`
	EntryJS       string   `json:"entry_js"`
}

func (m themeManifest) info(source string) themeInfo {
	return themeInfo{
		ID:            m.ID,
		Name:          m.Name,
		Description:   m.Description,
		Level:         m.Level,
		SupportsModes: append([]string{}, m.SupportsModes...),
		Source:        source,
		EntryCSS:      m.EntryCSS,
		EntryJS:       m.EntryJS,
	}
}

// parseThemeManifest 校验并规范化 theme.json；任何错误都应让调用方跳过该主题而不影响其他主题。
func parseThemeManifest(raw []byte, dirID string) (themeManifest, error) {
	var m themeManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	m.ID = strings.TrimSpace(m.ID)
	m.Name = strings.TrimSpace(m.Name)
	m.EntryCSS = strings.TrimSpace(m.EntryCSS)
	m.EntryJS = strings.TrimSpace(m.EntryJS)
	if !validThemeID(m.ID) || m.ID != dirID {
		return m, errors.New("theme id must match its directory")
	}
	if m.Name == "" {
		return m, errors.New("theme name is required")
	}
	if m.Level != 1 && m.Level != 2 {
		return m, errors.New("theme level must be 1 or 2")
	}
	modes, err := normalizeThemeModes(m.SupportsModes)
	if err != nil {
		return m, err
	}
	m.SupportsModes = modes
	if !validThemeAssetPath(m.EntryCSS) {
		return m, errors.New("invalid entry_css")
	}
	if m.EntryJS != "" && !validThemeAssetPath(m.EntryJS) {
		return m, errors.New("invalid entry_js")
	}
	if m.Level == 2 && m.EntryJS == "" {
		return m, errors.New("level 2 theme requires entry_js")
	}
	return m, nil
}

// normalizeThemeModes 去重并按 light、dark、system 的固定顺序输出，保证发现响应稳定。
func normalizeThemeModes(input []string) ([]string, error) {
	if len(input) == 0 {
		return nil, errors.New("supports_modes is required")
	}
	seen := make(map[string]struct{}, len(input))
	for _, raw := range input {
		mode := strings.ToLower(strings.TrimSpace(raw))
		switch mode {
		case "light", "dark", "system":
		default:
			return nil, errors.New("unsupported color mode")
		}
		seen[mode] = struct{}{}
	}
	ordered := make([]string, 0, len(seen))
	for _, mode := range []string{"light", "dark", "system"} {
		if _, ok := seen[mode]; ok {
			ordered = append(ordered, mode)
		}
	}
	return ordered, nil
}

// listThemes 每次请求实时扫描内置与外部主题：内置来自 //go:embed，外部来自
// <MAESGATE_HOME>/themes。外部合法 manifest 覆盖同 id 内置主题；畸形 manifest 被跳过。
func (s *Server) listThemes() []themeInfo {
	byID := make(map[string]themeInfo)

	if entries, err := fs.ReadDir(web.FS, themeDirName); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			id := entry.Name()
			if !validThemeID(id) {
				continue
			}
			raw, err := fs.ReadFile(web.FS, path.Join(themeDirName, id, themeManifestFile))
			if err != nil {
				continue
			}
			manifest, err := parseThemeManifest(raw, id)
			if err != nil {
				continue
			}
			byID[id] = manifest.info(themeSourceBuiltin)
		}
	}

	if root, ok := s.externalThemesRoot(); ok {
		if entries, err := os.ReadDir(root); err == nil {
			for _, entry := range entries {
				if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
					continue
				}
				id := entry.Name()
				if !validThemeID(id) {
					continue
				}
				manifestPath := filepath.Join(root, id, themeManifestFile)
				info, err := os.Lstat(manifestPath)
				if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
					continue
				}
				raw, err := os.ReadFile(manifestPath)
				if err != nil {
					continue
				}
				manifest, err := parseThemeManifest(raw, id)
				if err != nil {
					continue
				}
				byID[id] = manifest.info(themeSourceExternal)
			}
		}
	}

	themes := make([]themeInfo, 0, len(byID))
	for _, info := range byID {
		themes = append(themes, info)
	}
	sort.Slice(themes, func(i, j int) bool { return themes[i].ID < themes[j].ID })
	return themes
}

// findDiscoveredTheme 返回通过发现校验（含有效 theme.json）的主题摘要；
// 未通过发现校验的目录不得服务任何静态资源。
func (s *Server) findDiscoveredTheme(id string) (themeInfo, bool) {
	for _, theme := range s.listThemes() {
		if theme.ID == id {
			return theme, true
		}
	}
	return themeInfo{}, false
}

// externalThemesRoot 返回解析后的外部主题根目录。主题根本身必须是真实目录（不接受软链），
// 其下任何文件/主题目录逃逸出该根都会被 readExternalThemeAsset 拦截。
func (s *Server) externalThemesRoot() (string, bool) {
	root := filepath.Join(s.opts.HomeDir, themeDirName)
	rootInfo, err := os.Lstat(root)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	resolvedInfo, err := os.Stat(resolved)
	if err != nil || !resolvedInfo.IsDir() {
		return "", false
	}
	return resolved, true
}

// handleThemesList 公开只读的主题发现接口，与静态资源同级免鉴权。
func (s *Server) handleThemesList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "themes": s.listThemes()})
}

// handleThemeAsset 服务主题静态资源：先校验 id 在已发现的合法主题列表内；
// 外部 ~/.maesgate/themes/<id>/ 优先，该文件不存在时回退内嵌 core/web/themes/<id>/。
// 未通过发现校验的 id、路径穿越或软链逃逸统一 404。
func (s *Server) handleThemeAsset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rel := r.PathValue("path")
	if !validThemeID(id) || !validThemeAssetPath(rel) {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	if _, found := s.findDiscoveredTheme(id); !found {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	data, ok, err := s.readExternalThemeAsset(id, rel)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	if !ok {
		data, ok = readBuiltinThemeAsset(id, rel)
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", themeContentType(rel))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// readExternalThemeAsset 从外部主题根安全读取文件。返回值语义：
//   - found=true：读取成功；
//   - found=false, err=nil：文件不存在或不是普通文件，调用方可回退内置主题；
//   - err!=nil：检测到路径/软链逃逸或读取错误，调用方必须直接拒绝。
func (s *Server) readExternalThemeAsset(id, rel string) ([]byte, bool, error) {
	root, ok := s.externalThemesRoot()
	if !ok {
		return nil, false, nil
	}
	themeDir := filepath.Join(root, id)
	themeInfo, err := os.Lstat(themeDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if themeInfo.Mode()&os.ModeSymlink != 0 {
		return nil, false, errThemeAssetOutside
	}
	if !themeInfo.IsDir() {
		return nil, false, nil
	}
	realThemeDir, err := filepath.EvalSymlinks(themeDir)
	if err != nil {
		return nil, false, err
	}
	if !pathWithin(root, realThemeDir) {
		return nil, false, errThemeAssetOutside
	}
	target := filepath.Join(realThemeDir, filepath.FromSlash(rel))
	if !pathWithin(realThemeDir, target) {
		return nil, false, errThemeAssetOutside
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !pathWithin(realThemeDir, realTarget) {
		return nil, false, errThemeAssetOutside
	}
	fileInfo, err := os.Stat(realTarget)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !fileInfo.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := os.ReadFile(realTarget)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// readBuiltinThemeAsset 从 //go:embed 的 themes/<id>/<rel> 读取内置资源。
func readBuiltinThemeAsset(id, rel string) ([]byte, bool) {
	full := path.Join(themeDirName, id, rel)
	if !fs.ValidPath(full) {
		return nil, false
	}
	data, err := fs.ReadFile(web.FS, full)
	if err != nil {
		return nil, false
	}
	return data, true
}

// pathWithin 判断 target 是否位于 base 目录内部（不包含 base 自身）。
func pathWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// validThemeID 校验主题目录名/URL 中的 id：字母数字开头，仅含字母数字 . _ -，且不得包含 ..。
func validThemeID(id string) bool {
	if id == "" || len(id) > 64 || strings.Contains(id, "..") {
		return false
	}
	for i, r := range id {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if !isAlnum && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// validThemeAssetPath 校验主题内相对路径：禁止绝对路径、..、空段、反斜杠、NUL 与多余格式。
func validThemeAssetPath(rel string) bool {
	if rel == "" || len(rel) > 512 || strings.ContainsRune(rel, '\x00') || strings.Contains(rel, "\\") {
		return false
	}
	if strings.HasPrefix(rel, "/") || path.IsAbs(rel) || filepath.IsAbs(rel) {
		return false
	}
	if path.Clean(rel) != rel || !fs.ValidPath(rel) {
		return false
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// themeContentType 返回稳定的主题静态资源 Content-Type，不依赖宿主系统的 mime.types。
func themeContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".txt", ".md":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}
