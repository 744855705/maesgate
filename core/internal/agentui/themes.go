package agentui

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/744855705/maesgate/core/web"
)

const (
	themeSourceBuiltin = "builtin"
	themeDirName       = "themes"
	themeManifestFile  = "theme.json"
	themeBaseCSSFile   = "themes/base.css"
	themeManagerFile   = "sdk/theme-manager.js"
)

type themeManifest struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Level         int      `json:"level"`
	SupportsModes []string `json:"supports_modes"`
	EntryCSS      string   `json:"entry_css"`
	EntryJS       string   `json:"entry_js"`
}

type themeInfoView struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Level         int      `json:"level"`
	SupportsModes []string `json:"supports_modes"`
	Source        string   `json:"source"`
	EntryCSS      string   `json:"entry_css"`
	EntryJS       string   `json:"entry_js"`
}

func (m themeManifest) info(source string) themeInfoView {
	return themeInfoView{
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

func parseThemeManifest(raw []byte, dirID string) (themeManifest, error) {
	var manifest themeManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, err
	}
	manifest.ID = strings.TrimSpace(manifest.ID)
	manifest.Name = strings.TrimSpace(manifest.Name)
	manifest.EntryCSS = strings.TrimSpace(manifest.EntryCSS)
	manifest.EntryJS = strings.TrimSpace(manifest.EntryJS)
	if !validThemeID(manifest.ID) || manifest.ID != dirID {
		return manifest, errors.New("theme id must match its directory")
	}
	if manifest.Name == "" {
		return manifest, errors.New("theme name is required")
	}
	if manifest.Level != 1 && manifest.Level != 2 {
		return manifest, errors.New("theme level must be 1 or 2")
	}
	modes, err := normalizeThemeModes(manifest.SupportsModes)
	if err != nil {
		return manifest, err
	}
	manifest.SupportsModes = modes
	if !validThemeAssetPath(manifest.EntryCSS) {
		return manifest, errors.New("invalid entry_css")
	}
	if manifest.EntryJS != "" && !validThemeAssetPath(manifest.EntryJS) {
		return manifest, errors.New("invalid entry_js")
	}
	if manifest.Level == 2 && manifest.EntryJS == "" {
		return manifest, errors.New("level 2 theme requires entry_js")
	}
	return manifest, nil
}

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
			return nil, errors.New("unsupported mode")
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

func discoverEmbeddedThemes() []themeInfoView {
	byID := make(map[string]themeInfoView)
	if entries, err := fs.ReadDir(web.FS, themeDirName); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			id := entry.Name()
			if !validThemeID(id) {
				continue
			}
			raw, readErr := fs.ReadFile(web.FS, path.Join(themeDirName, id, themeManifestFile))
			if readErr != nil {
				continue
			}
			manifest, parseErr := parseThemeManifest(raw, id)
			if parseErr != nil {
				continue
			}
			byID[id] = manifest.info(themeSourceBuiltin)
		}
	}
	themes := make([]themeInfoView, 0, len(byID))
	for _, info := range byID {
		themes = append(themes, info)
	}
	sort.Slice(themes, func(i, j int) bool { return themes[i].ID < themes[j].ID })
	return themes
}

func (s *Server) handleThemesList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "themes": discoverEmbeddedThemes()})
}

func (s *Server) handleThemeBaseCSS(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(web.FS, themeBaseCSSFile)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	writeEmbeddedAsset(w, themeBaseCSSFile, data)
}

func (s *Server) handleThemeAsset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rel := r.PathValue("path")
	if !validThemeID(id) || !validThemeAssetPath(rel) {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	found := false
	for _, theme := range discoverEmbeddedThemes() {
		if theme.ID == id {
			found = true
			break
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	name := path.Join(themeDirName, id, rel)
	if !fs.ValidPath(name) {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	data, err := fs.ReadFile(web.FS, name)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	writeEmbeddedAsset(w, rel, data)
}

func (s *Server) handleThemeManagerJS(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(web.FS, themeManagerFile)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "theme asset not found")
		return
	}
	writeEmbeddedAsset(w, themeManagerFile, data)
}

func (s *Server) handleStaticAsset(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("path")
	if !validThemeAssetPath(rel) {
		writeError(w, http.StatusNotFound, "not_found", "static asset not found")
		return
	}
	name := path.Join("static", rel)
	if !fs.ValidPath(name) {
		writeError(w, http.StatusNotFound, "not_found", "static asset not found")
		return
	}
	data, err := staticFS.ReadFile(name)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "static asset not found")
		return
	}
	writeEmbeddedAsset(w, rel, data)
}

func writeEmbeddedAsset(w http.ResponseWriter, name string, data []byte) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", themeContentType(name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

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

func validThemeAssetPath(rel string) bool {
	if rel == "" || len(rel) > 512 || strings.ContainsRune(rel, '\x00') || strings.Contains(rel, "\\") {
		return false
	}
	if strings.HasPrefix(rel, "/") || path.IsAbs(rel) {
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
