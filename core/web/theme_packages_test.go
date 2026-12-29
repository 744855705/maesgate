package web

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func readEmbeddedOfficialThemeFile(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := FS.ReadFile(rel)
	if err != nil {
		t.Fatalf("embedded theme file %s missing: %v", rel, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		t.Fatalf("embedded theme file %s is empty", rel)
	}
	return data
}

// TestOfficialBuiltinThemeManifests 验证三套官方内置主题的 theme.json 均合法且与目录 id 一致。
func TestOfficialBuiltinThemeManifests(t *testing.T) {
	want := map[string]struct {
		level   int
		entryJS string
	}{
		"maesgate-studio":   {level: 1, entryJS: ""},
		"maesgate-paper":    {level: 1, entryJS: ""},
		"maesgate-terminal": {level: 2, entryJS: "template.js"},
	}
	for id, expected := range want {
		raw := readEmbeddedOfficialThemeFile(t, "themes/"+id+"/theme.json")
		var manifest struct {
			ID            string   `json:"id"`
			Name          string   `json:"name"`
			Description   string   `json:"description"`
			Level         int      `json:"level"`
			SupportsModes []string `json:"supports_modes"`
			EntryCSS      string   `json:"entry_css"`
			EntryJS       string   `json:"entry_js"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatalf("decode %s theme.json: %v", id, err)
		}
		if manifest.ID != id {
			t.Fatalf("%s theme.json id = %q want %q", id, manifest.ID, id)
		}
		if strings.TrimSpace(manifest.Name) == "" || strings.TrimSpace(manifest.Description) == "" {
			t.Fatalf("%s theme.json metadata missing: %+v", id, manifest)
		}
		if manifest.Level != expected.level {
			t.Fatalf("%s level = %d want %d", id, manifest.Level, expected.level)
		}
		if strings.Join(manifest.SupportsModes, ",") != "light,dark,system" {
			t.Fatalf("%s supports_modes = %v want [light dark system]", id, manifest.SupportsModes)
		}
		if manifest.EntryCSS != "tokens.css" || manifest.EntryJS != expected.entryJS {
			t.Fatalf("%s entries = (%q,%q) want (tokens.css,%q)", id, manifest.EntryCSS, manifest.EntryJS, expected.entryJS)
		}
		readEmbeddedOfficialThemeFile(t, "themes/"+id+"/"+manifest.EntryCSS)
		if manifest.EntryJS != "" {
			readEmbeddedOfficialThemeFile(t, "themes/"+id+"/"+manifest.EntryJS)
		}
	}
}

// TestOfficialThemeTokensComplete 验证三套官方内置主题的 tokens.css 都提供完整的亮/暗语义变量，
// 且不包含外链与 console 调用。
func TestOfficialThemeTokensComplete(t *testing.T) {
	for _, id := range []string{"maesgate-studio", "maesgate-paper", "maesgate-terminal"} {
		raw := readEmbeddedOfficialThemeFile(t, "themes/"+id+"/tokens.css")
		css := string(raw)
		lower := strings.ToLower(css)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s tokens.css must not contain external HTTP reference", id)
		}
		if strings.Contains(css, "console.") {
			t.Fatalf("%s tokens.css must not contain console.*", id)
		}
		for _, token := range requiredSemanticBaseTokens {
			if !strings.Contains(css, token) {
				t.Fatalf("%s tokens.css missing base token %s", id, token)
			}
		}
		for _, mode := range []string{"light", "dark"} {
			block := extractColorModeBlock(t, css, mode)
			for _, token := range requiredSemanticColorTokens {
				if !strings.Contains(block, token) {
					t.Fatalf("%s tokens.css %s mode block missing token %s", id, mode, token)
				}
			}
		}
	}
}

// TestTerminalLevel2TemplateContract 验证 maesgate-terminal 的 Level 2 模板导出完整生命周期，
// 遵守离线、无 console、无 eval/不安全 innerHTML 的主题模板约束。
func TestTerminalLevel2TemplateContract(t *testing.T) {
	raw := readEmbeddedOfficialThemeFile(t, "themes/maesgate-terminal/template.js")
	script := string(raw)
	for _, marker := range []string{
		"export function mount(container, core)",
		"export function onColorModeChange(mode)",
		"export function unmount()",
		"classList.add",
		"classList.remove",
		"removeAttribute",
		"data-color-mode",
	} {
		if !strings.Contains(script, marker) {
			t.Fatalf("maesgate-terminal template.js missing marker %q", marker)
		}
	}
	lower := strings.ToLower(script)
	for _, forbidden := range []string{"console.", "http://", "https://", "eval(", "new function", "innerhtml"} {
		if strings.Contains(lower, forbidden) || strings.Contains(script, forbidden) {
			t.Fatalf("maesgate-terminal template.js must not contain %q", forbidden)
		}
	}
}
