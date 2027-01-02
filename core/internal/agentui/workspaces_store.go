package agentui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

const workspacesFileName = "workspaces.json"

type workspacesFile struct {
	Version    int      `json:"version"`
	Workspaces []string `json:"workspaces"`
}

type workspaceCardView struct {
	Path            string                   `json:"path"`
	FolderName      string                   `json:"folder_name"`
	Exists          bool                     `json:"exists"`
	IsGitRepo       bool                     `json:"is_git_repo"`
	CurrentBranch   string                   `json:"current_branch,omitempty"`
	HeadCommit      string                   `json:"head_commit,omitempty"`
	ShortHead       string                   `json:"short_head,omitempty"`
	IsDirty         bool                     `json:"is_dirty"`
	RemoteURL       string                   `json:"remote_url,omitempty"`
	RepoFingerprint string                   `json:"repo_fingerprint,omitempty"`
	GitIdentity     agentcli.GitIdentity `json:"git_identity"`
	GitVersion      string               `json:"git_version,omitempty"`
	Worktrees       []worktreeEntry      `json:"worktrees"`
	TaskBranches    []string                 `json:"task_branches"`
	ManagedCount    int                      `json:"managed_worktree_count"`
	InspectError    string                   `json:"inspect_error,omitempty"`
}

var workspacesFileMu sync.Mutex

func (s *Server) workspacesFilePath() string {
	return filepath.Join(s.store.StateDir(), workspacesFileName)
}

func (s *Server) readSavedWorkspacePaths() ([]string, error) {
	workspacesFileMu.Lock()
	defer workspacesFileMu.Unlock()
	raw, err := os.ReadFile(s.workspacesFilePath())
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return []string{}, nil
	}
	var doc workspacesFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return normalizeWorkspaceList(doc.Workspaces), nil
}

func (s *Server) writeSavedWorkspacePaths(paths []string) error {
	workspacesFileMu.Lock()
	defer workspacesFileMu.Unlock()
	doc := workspacesFile{
		Version:    1,
		Workspaces: normalizeWorkspaceList(paths),
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(s.store.StateDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(s.workspacesFilePath(), raw, 0o600)
}

func normalizeWorkspaceList(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		cleaned := filepath.Clean(trimmed)
		if abs, err := filepath.Abs(cleaned); err == nil {
			cleaned = abs
		}
		if seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		out = append(out, cleaned)
	}
	sort.Strings(out)
	return out
}

func (s *Server) mergedWorkspacePaths() ([]string, error) {
	saved, err := s.readSavedWorkspacePaths()
	if err != nil {
		return nil, err
	}
	all := append([]string(nil), saved...)
	if agents, aErr := s.store.ListAgents(); aErr == nil {
		for _, ag := range agents {
			all = append(all, ag.Workspaces...)
		}
	}
	return normalizeWorkspaceList(all), nil
}

func inspectWorkspaceCard(ctx context.Context, dir string) workspaceCardView {
	card := workspaceCardView{
		Path:         dir,
		FolderName:   filepath.Base(dir),
		Worktrees:    []worktreeEntry{},
		TaskBranches: []string{},
	}
	info, err := agentcli.InspectWorkspace(dir)
	if err != nil {
		card.InspectError = err.Error()
		return card
	}
	card.Path = info.Path
	card.FolderName = info.FolderName
	card.Exists = info.Exists
	card.IsGitRepo = info.IsGitRepo
	card.CurrentBranch = info.CurrentBranch
	card.HeadCommit = info.HeadCommit
	if len(info.HeadCommit) >= 8 {
		card.ShortHead = info.HeadCommit[:8]
	} else {
		card.ShortHead = info.HeadCommit
	}
	card.IsDirty = info.IsDirty
	card.RepoFingerprint = info.RepoFingerprint
	card.GitIdentity = info.GitIdentity
	card.GitVersion = info.GitVersion
	if !info.IsGitRepo {
		return card
	}
	card.RemoteURL = readGitRemoteReadOnly(ctx, info.Path)
	if out, wtErr := runGitCommand(ctx, info.Path, "worktree", "list", "--porcelain"); wtErr == nil {
		wtRoot := filepath.Join(info.Path, ".worktrees")
		entries := parseWorktreePorcelain(out, wtRoot)
		if entries != nil {
			card.Worktrees = entries
		}
		for _, wt := range card.Worktrees {
			if isPathUnderDir(wtRoot, wt.Path) {
				card.ManagedCount++
			}
		}
	}
	card.TaskBranches = listLocalMaesGateBranches(ctx, info.Path)
	return card
}

func readGitRemoteReadOnly(ctx context.Context, repoDir string) string {
	cmd := exec.CommandContext(ctx, "git", "remote")
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	names := strings.Fields(string(out))
	if len(names) == 0 {
		return ""
	}
	selected := names[0]
	for _, name := range names {
		if name == "origin" {
			selected = name
			break
		}
	}
	urlCmd := exec.CommandContext(ctx, "git", "remote", "get-url", selected)
	urlCmd.Dir = repoDir
	urlCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	urlOut, err := urlCmd.Output()
	if err != nil {
		return ""
	}
	return agentcli.NormalizeRemoteURL(strings.TrimSpace(string(urlOut)))
}

func listLocalMaesGateBranches(ctx context.Context, repoDir string) []string {
	cmd := exec.CommandContext(ctx, "git", "for-each-ref", "--format=%(refname:short)", "refs/heads/maesgate", "refs/heads/merge")
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return []string{}
	}
	branches := []string{}
	for _, line := range strings.Split(string(out), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			branches = append(branches, trimmed)
		}
	}
	sort.Strings(branches)
	return branches
}

func isPathUnderDir(root, candidate string) bool {
	absRoot, err1 := filepath.Abs(root)
	absCand, err2 := filepath.Abs(candidate)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absCand)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s *Server) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	paths, err := s.mergedWorkspacePaths()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_workspaces_failed", err.Error())
		return
	}
	cards := make([]workspaceCardView, 0, len(paths))
	for _, p := range paths {
		cards = append(cards, inspectWorkspaceCard(r.Context(), p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "workspaces": cards})
}

func (s *Server) handleAddWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Dir  string `json:"dir"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	rawPath := strings.TrimSpace(body.Path)
	if rawPath == "" {
		rawPath = strings.TrimSpace(body.Dir)
	}
	if rawPath == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "path is required")
		return
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	info, err := os.Stat(absPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "workspace_not_found", fmt.Sprintf("directory does not exist: %s", absPath))
		return
	}
	if !info.IsDir() {
		writeError(w, http.StatusBadRequest, "invalid_path", fmt.Sprintf("path is not a directory: %s", absPath))
		return
	}
	saved, err := s.readSavedWorkspacePaths()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "add_workspace_failed", err.Error())
		return
	}
	saved = append(saved, absPath)
	if err := s.writeSavedWorkspacePaths(saved); err != nil {
		writeError(w, http.StatusInternalServerError, "add_workspace_failed", err.Error())
		return
	}
	card := inspectWorkspaceCard(r.Context(), absPath)
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "workspace": card})
}

func (s *Server) handleRemoveWorkspace(w http.ResponseWriter, r *http.Request) {
	targetPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if targetPath == "" {
		var body struct {
			Path string `json:"path"`
			Dir  string `json:"dir"`
		}
		if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}
		targetPath = strings.TrimSpace(body.Path)
		if targetPath == "" {
			targetPath = strings.TrimSpace(body.Dir)
		}
	}
	if targetPath == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "path is required")
		return
	}
	absTarget, err := filepath.Abs(targetPath)
	if err == nil {
		targetPath = absTarget
	}
	saved, err := s.readSavedWorkspacePaths()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "remove_workspace_failed", err.Error())
		return
	}
	filtered := make([]string, 0, len(saved))
	for _, p := range saved {
		if p != targetPath {
			filtered = append(filtered, p)
		}
	}
	if err := s.writeSavedWorkspacePaths(filtered); err != nil {
		writeError(w, http.StatusInternalServerError, "remove_workspace_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": targetPath})
}

func (s *Server) handleRemoveWorkspaceWorktree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir          string `json:"dir"`
		WorktreePath string `json:"worktree_path"`
		Branch       string `json:"branch"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	repoDir := strings.TrimSpace(body.Dir)
	wtPath := strings.TrimSpace(body.WorktreePath)
	branch := strings.TrimSpace(body.Branch)
	if repoDir == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "dir is required")
		return
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_dir", err.Error())
		return
	}
	if wtPath != "" {
		wtRoot := filepath.Join(absRepo, ".worktrees")
		if !isPathUnderDir(wtRoot, wtPath) {
			writeError(w, http.StatusForbidden, "worktree_protected", "only worktrees under .worktrees/ can be removed here")
			return
		}
		rmCmd := exec.CommandContext(r.Context(), "git", "worktree", "remove", "--force", wtPath)
		rmCmd.Dir = absRepo
		rmCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		if out, err := rmCmd.CombinedOutput(); err != nil {
			// Fall back to removing directory + prune if git metadata was already detached.
			if removeErr := os.RemoveAll(wtPath); removeErr != nil {
				writeError(w, http.StatusBadRequest, "remove_worktree_failed", fmt.Sprintf("git worktree remove: %s (%v)", strings.TrimSpace(string(out)), err))
				return
			}
		}
		pruneCmd := exec.CommandContext(r.Context(), "git", "worktree", "prune")
		pruneCmd.Dir = absRepo
		pruneCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		_, _ = pruneCmd.CombinedOutput()
	}
	if branch != "" {
		if !strings.HasPrefix(branch, "maesgate/") && !strings.HasPrefix(branch, "merge/") {
			writeError(w, http.StatusForbidden, "branch_protected", "only maesgate/* or merge/* task branches can be deleted here")
			return
		}
		delCmd := exec.CommandContext(r.Context(), "git", "branch", "-D", branch)
		delCmd.Dir = absRepo
		delCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		if out, err := delCmd.CombinedOutput(); err != nil {
			writeError(w, http.StatusBadRequest, "delete_branch_failed", fmt.Sprintf("git branch -D %s: %s", branch, strings.TrimSpace(string(out))))
			return
		}
	}
	card := inspectWorkspaceCard(r.Context(), absRepo)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "workspace": card})
}
