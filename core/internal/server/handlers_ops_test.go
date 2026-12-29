package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestOpsBackupRestrictsDestinationToBackupsDir(t *testing.T) {
	h := newHarness(t)
	home := h.server.opts.HomeDir
	backups := filepath.Join(home, "backups")

	// 默认目标落在 <home>/backups 且备份文件真实存在。
	payload := h.mustDo(http.MethodPost, "/api/v1/ops/backup", h.archToken, map[string]any{}, http.StatusOK)
	dest, _ := payload["dest_path"].(string)
	if dest == "" || !pathWithin(backups, dest) {
		t.Fatalf("default backup dest = %q, want path inside %s", dest, backups)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("stat default backup %q: %v", dest, err)
	}

	// 显式目标位于 backups 子目录时允许并返回规范化绝对路径。
	validDest := filepath.Join(backups, "nested", "manual.db")
	payload = h.mustDo(http.MethodPost, "/api/v1/ops/backup", h.archToken, map[string]any{"dest_path": validDest}, http.StatusOK)
	got, _ := payload["dest_path"].(string)
	if got != validDest {
		t.Fatalf("explicit backup dest = %q, want %q", got, validDest)
	}
	if _, err := os.Stat(validDest); err != nil {
		t.Fatalf("stat explicit backup %q: %v", validDest, err)
	}

	// 目录外路径、路径穿越与其他绝对路径一律 400，且不得写盘。
	outsideDir := t.TempDir()
	sep := string(filepath.Separator)
	badDests := []string{
		filepath.Join(home, "outside.db"),
		filepath.Join(home, "escape.db"),
		filepath.Join(home, "escape2.db"),
		filepath.Join(outsideDir, "escape.db"),
		backups + sep + ".." + sep + "escape.db",
		backups + sep + ".." + sep + ".." + sep + "escape2.db",
		backups,
	}
	for _, target := range badDests {
		code, body := h.do(http.MethodPost, "/api/v1/ops/backup", h.archToken, map[string]any{"dest_path": target})
		if code != http.StatusBadRequest {
			t.Fatalf("backup dest %q = %d %v, want 400", target, code, body)
		}
	}
	for _, target := range badDests[:6] {
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("rejected backup dest %q must not be created (err=%v)", target, err)
		}
	}

	// 通过 backups 内的符号链接逃逸同样拒绝。
	link := filepath.Join(backups, "link")
	if err := os.Symlink(outsideDir, link); err != nil {
		t.Fatalf("create backup symlink: %v", err)
	}
	linkDest := filepath.Join(link, "escape.db")
	code, body := h.do(http.MethodPost, "/api/v1/ops/backup", h.archToken, map[string]any{"dest_path": linkDest})
	if code != http.StatusBadRequest {
		t.Fatalf("symlink backup dest = %d %v, want 400", code, body)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "escape.db")); !os.IsNotExist(err) {
		t.Fatalf("symlink escape wrote outside backups (err=%v)", err)
	}
}
