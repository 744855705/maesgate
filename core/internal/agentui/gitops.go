package agentui

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

const gitCommandTimeout = 15 * time.Second

type worktreeEntry struct {
	Path           string `json:"path"`
	Head           string `json:"head,omitempty"`
	Branch         string `json:"branch,omitempty"`
	Detached       bool   `json:"detached"`
	Bare           bool   `json:"bare"`
	Locked         bool   `json:"locked"`
	Prunable       bool   `json:"prunable"`
	Exists         bool   `json:"exists"`
	IsTaskWorktree bool   `json:"is_task_worktree"`
	TaskID         string `json:"task_id,omitempty"`
}

type localWorktreeEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Registered bool   `json:"registered"`
	Branch     string `json:"branch,omitempty"`
	Head       string `json:"head,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
}

func (s *Server) handleListWorktrees(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir string `json:"dir"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	dir := strings.TrimSpace(body.Dir)
	if dir == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "dir is required")
		return
	}
	info, err := agentcli.InspectWorkspace(dir)
	if err != nil {
		writeError(w, statusForStoreError(err), "list_worktrees_failed", err.Error())
		return
	}
	if !info.IsGitRepo {
		writeError(w, http.StatusBadRequest, "not_git_repository", "dir is not a git repository root")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gitCommandTimeout)
	defer cancel()
	out, err := runGitCommand(ctx, info.Path, "worktree", "list", "--porcelain")
	if err != nil {
		writeError(w, http.StatusBadRequest, "list_worktrees_failed", err.Error())
		return
	}
	worktreesDir := filepath.Join(info.Path, ".worktrees")
	entries := parseWorktreePorcelain(out, worktreesDir)
	byPath := make(map[string]worktreeEntry, len(entries))
	for _, entry := range entries {
		byPath[filepath.Clean(entry.Path)] = entry
	}
	locals := []localWorktreeEntry{}
	if dirEntries, readErr := os.ReadDir(worktreesDir); readErr == nil {
		for _, dirEntry := range dirEntries {
			if !dirEntry.IsDir() {
				continue
			}
			name := dirEntry.Name()
			entryPath := filepath.Join(worktreesDir, name)
			local := localWorktreeEntry{Name: name, Path: entryPath, TaskID: name}
			if registered, ok := byPath[filepath.Clean(entryPath)]; ok {
				local.Registered = true
				local.Branch = registered.Branch
				local.Head = registered.Head
			}
			locals = append(locals, local)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"dir":             info.Path,
		"workspace":       info,
		"worktrees":       entries,
		"worktrees_dir":   worktreesDir,
		"local_worktrees": locals,
	})
}

func parseWorktreePorcelain(output, worktreesDir string) []worktreeEntry {
	entries := make([]worktreeEntry, 0)
	var current *worktreeEntry
	flush := func() {
		if current == nil || strings.TrimSpace(current.Path) == "" {
			current = nil
			return
		}
		path := current.Path
		current.Exists = pathExists(path)
		if rel, err := filepath.Rel(worktreesDir, path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			current.IsTaskWorktree = true
			current.TaskID = filepath.Base(path)
		}
		entries = append(entries, *current)
		current = nil
	}
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "worktree ") {
			flush()
			current = &worktreeEntry{Path: strings.TrimSpace(strings.TrimPrefix(line, "worktree "))}
			continue
		}
		if current == nil {
			continue
		}
		switch {
		case strings.HasPrefix(line, "HEAD "):
			current.Head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
			current.Branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "detached" || strings.HasPrefix(line, "detached "):
			current.Detached = true
		case line == "bare" || strings.HasPrefix(line, "bare "):
			current.Bare = true
		case line == "locked" || strings.HasPrefix(line, "locked "):
			current.Locked = true
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			current.Prunable = true
		}
	}
	flush()
	return entries
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func runGitCommand(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func (s *Server) handleCleanWorktree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir    string `json:"dir"`
		TaskID string `json:"task_id"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	dir := strings.TrimSpace(body.Dir)
	taskID := strings.TrimSpace(body.TaskID)
	if dir == "" || taskID == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "dir and task_id are required")
		return
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_dir", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gitCommandTimeout)
	defer cancel()
	if err := agentcli.CleanWorktree(ctx, dir, taskID); err != nil {
		writeError(w, statusForStoreError(err), "clean_worktree_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dir": absDir, "task_id": taskID, "cleaned": true})
}

func (s *Server) handleDeleteBranch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir        string `json:"dir"`
		TaskID     string `json:"task_id"`
		Local      bool   `json:"local"`
		Hub        string `json:"hub"`
		AgentID    string `json:"agent_id"`
		Group      string `json:"group"`
		BaseBranch string `json:"base_branch"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	dir := strings.TrimSpace(body.Dir)
	taskID := strings.TrimSpace(body.TaskID)
	if dir == "" || taskID == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "dir and task_id are required")
		return
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_dir", err.Error())
		return
	}
	baseBranch := strings.TrimSpace(body.BaseBranch)
	if baseBranch == "" && strings.TrimSpace(body.Group) != "" {
		baseBranch = "maesgate/" + strings.TrimSpace(body.Group) + "/base"
	}
	if body.Local {
		branch, err := agentcli.TaskBranchName(baseBranch, taskID)
		if err != nil {
			writeError(w, statusForStoreError(err), "delete_branch_failed", err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), gitCommandTimeout)
		defer cancel()
		if _, err := runGitCommand(ctx, dir, "branch", "-D", branch); err != nil {
			writeError(w, http.StatusBadRequest, "delete_branch_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dir": absDir, "task_id": taskID, "branch": branch, "deleted": true, "local": true,
		})
		return
	}
	group := strings.TrimSpace(body.Group)
	if group == "" {
		group = groupFromTaskID(taskID)
	}
	if group == "" {
		writeError(w, http.StatusBadRequest, "invalid_group", "unable to derive group from task_id; pass group")
		return
	}
	hub, err := s.resolveHubForManagedGit(strings.TrimSpace(body.Hub))
	if err != nil {
		writeError(w, statusForStoreError(err), "delete_branch_failed", err.Error())
		return
	}
	target, token, err := s.resolveManagedGitToken(hub, strings.TrimSpace(body.AgentID))
	if err != nil {
		writeError(w, statusForStoreError(err), "delete_branch_failed", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	result, err := s.requestHubJSON(ctx, hub, token, http.MethodDelete, "/api/v1/groups/"+url.PathEscape(group)+"/git/branches/"+url.PathEscape(taskID), nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "delete_branch_failed", err.Error())
		return
	}
	result["ok"] = true
	result["deleted"] = true
	result["local"] = false
	result["task_id"] = taskID
	result["group_id"] = group
	result["hub"] = hub.Alias
	result["agent_id"] = target.AgentID
	writeJSON(w, http.StatusOK, result)
}

func groupFromTaskID(taskID string) string {
	idx := strings.LastIndex(taskID, "-T")
	if idx <= 0 {
		return ""
	}
	for _, char := range taskID[idx+2:] {
		if char < '0' || char > '9' {
			return ""
		}
	}
	if idx+2 >= len(taskID) {
		return ""
	}
	return taskID[:idx]
}
