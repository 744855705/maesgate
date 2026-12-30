package agentui

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/mgit"
)

const workspacePreflightTimeout = 25 * time.Second

func (s *Server) handleWorkspaceInspect(w http.ResponseWriter, r *http.Request) {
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
		writeError(w, statusForStoreError(err), "inspect_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "workspace": info})
}

func (s *Server) handleWorkspaceInit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir            string `json:"dir"`
		Remote         string `json:"remote"`
		UseMaesgateGit bool   `json:"use_maesgate_git"`
		Hub            string `json:"hub"`
		AgentID        string `json:"agent_id"`
		RepoID         string `json:"repo_id"`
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
	absDir, err := filepath.Abs(dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_dir", err.Error())
		return
	}
	remote := strings.TrimSpace(body.Remote)
	if body.UseMaesgateGit {
		if remote != "" {
			writeError(w, http.StatusBadRequest, "invalid_body", "remote and use_maesgate_git are mutually exclusive")
			return
		}
		hub, err := s.resolveHubForManagedGit(strings.TrimSpace(body.Hub))
		if err != nil {
			writeError(w, statusForStoreError(err), "init_failed", err.Error())
			return
		}
		_, token, err := s.resolveManagedGitToken(hub, strings.TrimSpace(body.AgentID))
		if err != nil {
			writeError(w, statusForStoreError(err), "init_failed", err.Error())
			return
		}
		repoID := strings.TrimSpace(body.RepoID)
		if repoID == "" {
			repoID = filepath.Base(absDir)
		}
		if err := mgit.ValidateRepoID(repoID); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_repo_id", err.Error())
			return
		}
		managedURL := strings.TrimRight(hub.URL, "/") + "/git/" + url.PathEscape(repoID) + ".git"
		if err := agentcli.InitWorkspace(r.Context(), dir, "", true, managedURL, token); err != nil {
			writeError(w, statusForStoreError(err), "init_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dir": absDir, "managed_git": true, "remote": managedURL,
			"hub": hub.Alias, "repo_id": repoID,
		})
		return
	}
	if remote == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "either remote or use_maesgate_git is required")
		return
	}
	if err := agentcli.InitWorkspace(r.Context(), dir, remote, false, "", ""); err != nil {
		writeError(w, statusForStoreError(err), "init_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dir": absDir, "managed_git": false, "remote": remote})
}

func (s *Server) handleWorkspaceSync(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir     string `json:"dir"`
		Hub     string `json:"hub"`
		GroupID string `json:"group_id"`
		AgentID string `json:"agent_id"`
		RepoID  string `json:"repo_id"`
		BaseRef string `json:"base_ref"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	dir := strings.TrimSpace(body.Dir)
	hubAlias := strings.TrimSpace(body.Hub)
	groupID := strings.TrimSpace(body.GroupID)
	if dir == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "dir is required")
		return
	}
	if hubAlias == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "hub is required")
		return
	}
	if groupID == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "group_id is required")
		return
	}
	agentID := strings.TrimSpace(body.AgentID)
	if agentID == "" {
		var err error
		agentID, err = s.defaultAgentID()
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_agent_id", err.Error())
			return
		}
	}
	hub, err := s.store.GetHub(hubAlias)
	if err != nil {
		writeError(w, statusForStoreError(err), "sync_failed", err.Error())
		return
	}
	target, token, err := s.resolveManagedGitToken(hub, agentID)
	if err != nil {
		writeError(w, statusForStoreError(err), "sync_failed", err.Error())
		return
	}
	repoID := strings.TrimSpace(body.RepoID)
	if repoID == "" {
		repoID = groupID
	}
	if err := mgit.ValidateRepoID(repoID); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_repo_id", err.Error())
		return
	}
	baseRef := strings.TrimSpace(body.BaseRef)
	if baseRef == "" {
		baseRef = "maesgate/" + groupID + "/base"
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_dir", err.Error())
		return
	}
	managedURL := strings.TrimRight(hub.URL, "/") + "/git/" + url.PathEscape(repoID) + ".git"
	if err := agentcli.SyncWorkspaceBaseline(r.Context(), dir, managedURL, token, baseRef); err != nil {
		writeError(w, statusForStoreError(err), "sync_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "hub": hub.Alias, "group_id": groupID, "dir": absDir,
		"base_ref": baseRef, "agent_id": target.AgentID, "source": target.Source,
	})
}

func (s *Server) handleWorkspacePreflight(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir     string `json:"dir"`
		Hub     string `json:"hub"`
		GroupID string `json:"group_id"`
		TaskID  string `json:"task_id"`
		AgentID string `json:"agent_id"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	dir := strings.TrimSpace(body.Dir)
	if dir == "" {
		dir = "."
	}
	hubAlias := strings.TrimSpace(body.Hub)
	groupID := strings.TrimSpace(body.GroupID)
	taskID := strings.TrimSpace(body.TaskID)
	if hubAlias == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "hub is required")
		return
	}
	if groupID == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "group_id is required")
		return
	}
	agentID := strings.TrimSpace(body.AgentID)
	if agentID == "" {
		var err error
		agentID, err = s.defaultAgentID()
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_agent_id", err.Error())
			return
		}
	}
	hub, err := s.store.GetHub(hubAlias)
	if err != nil {
		writeError(w, statusForStoreError(err), "preflight_failed", err.Error())
		return
	}
	target, token, err := s.resolveManagedGitToken(hub, agentID)
	if err != nil {
		writeError(w, statusForStoreError(err), "preflight_failed", err.Error())
		return
	}
	info, err := agentcli.InspectWorkspace(dir)
	if err != nil {
		writeError(w, statusForStoreError(err), "preflight_failed", err.Error())
		return
	}
	gitIdentity := ""
	if info.GitIdentity.Valid() {
		gitIdentity = fmt.Sprintf("%s <%s>", info.GitIdentity.Name, info.GitIdentity.Email)
	}
	payload := map[string]any{
		"group_id":          groupID,
		"task_id":           taskID,
		"agent_id":          target.AgentID,
		"role":              target.Role,
		"folder_exists":     info.Exists,
		"folder_name":       info.FolderName,
		"workspace_path":    info.Path,
		"is_git_repo":       info.IsGitRepo,
		"repo_fingerprint":  info.RepoFingerprint,
		"current_branch":    info.CurrentBranch,
		"head_commit":       info.HeadCommit,
		"is_dirty":          info.IsDirty,
		"git_identity":      gitIdentity,
		"git_version":       info.GitVersion,
		"agent_cli_version": s.version,
		"protocol_version":  AgentProtocolVersion,
		"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
	}
	requestCtx, cancel := context.WithTimeout(r.Context(), workspacePreflightTimeout)
	defer cancel()
	result, err := s.requestHubJSON(requestCtx, hub, token, http.MethodPost, "/api/v1/workspaces/preflight", payload)
	if err != nil {
		writeError(w, http.StatusBadGateway, "preflight_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) resolveHubForManagedGit(alias string) (*agentcli.HubProfile, error) {
	if alias == "" {
		return s.store.DefaultHub()
	}
	return s.store.GetHub(alias)
}

func (s *Server) resolveManagedGitToken(hub *agentcli.HubProfile, agentID string) (*identityTarget, string, error) {
	if strings.TrimSpace(agentID) != "" {
		target, err := s.resolveIdentityTarget(hub, agentID)
		if err != nil {
			return nil, "", err
		}
		if !target.HasToken || strings.TrimSpace(target.Token) == "" {
			message := "agent has no authorized node token for this hub"
			if target.CredentialError != "" {
				message = target.CredentialError
			}
			return nil, "", fmt.Errorf("credential_required: %s", message)
		}
		return target, target.Token, nil
	}
	credential, err := s.pickHubCredential(hub)
	if err != nil {
		return nil, "", err
	}
	target := &identityTarget{
		AgentID:  credential.AgentID,
		Role:     credential.Role,
		Host:     credential.Host,
		Source:   credential.Source,
		Token:    credential.Token,
		HasToken: true,
		NodeID:   credential.NodeID,
	}
	return target, credential.Token, nil
}
