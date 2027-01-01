package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"

	clusterauth "github.com/744855705/maesgate/core/internal/auth"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

const (
	// EnvGitRepoID 告诉 pre-receive hook 当前裸仓的 repo_id（服务端可信注入）。
	EnvGitRepoID = "MAESGATE_GIT_REPO_ID"
	// EnvGitAgentID 透传认证节点的 AgentID，供 hook 校验执行器/架构师绑定。
	EnvGitAgentID = "MAESGATE_GIT_AGENT_ID"
	// 一次性审批凭据与会话租约透传给 pre-receive hook 的环境变量。
	EnvGitCredentialID = "MAESGATE_GIT_CREDENTIAL_ID"
	EnvGitSessionID    = "MAESGATE_GIT_SESSION_ID"
	EnvGitLeaseEpoch   = "MAESGATE_GIT_LEASE_EPOCH"
	EnvGitV3Mode       = "MAESGATE_GIT_V3_MODE"

	groupIDHeader    = "X-Maesgate-Group-Id"
	taskIDHeader     = "X-Maesgate-Task-Id"
	credentialHeader = "X-Maesgate-Credential-Id"
	gitSessionHeader = "X-Maesgate-Session-Id"
	leaseEpochHeader = "X-Maesgate-Lease-Epoch"
	v3ModeHeader     = "X-Maesgate-V3-Mode"
)

// isMaesgateExecutable 判断当前进程是否以 maesgate 二进制身份运行。
func isMaesgateExecutable(path string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	return base == "maesgate" || base == "maesgate.exe"
}

// basicTokenFromHeader 从 HTTP Basic 凭证中提取 Node Token（兼容 git 客户端）。
func basicTokenFromHeader(header string) string {
	trimmed := strings.TrimSpace(header)
	const prefix = "Basic "
	if len(trimmed) <= len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(trimmed[len(prefix):]))
	if err != nil {
		return ""
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return ""
	}
	if strings.HasPrefix(strings.TrimSpace(parts[1]), "mgn_") {
		return strings.TrimSpace(parts[1])
	}
	if strings.HasPrefix(strings.TrimSpace(parts[0]), "mgn_") {
		return strings.TrimSpace(parts[0])
	}
	return ""
}

// authenticateNodeRequest 要求请求携带有效 Node Token。
func (s *Server) authenticateNodeRequest(r *http.Request) (db.NodeCredential, db.AgentNode, error) {
	token := askNodeToken(r)
	if token == "" {
		return db.NodeCredential{}, db.AgentNode{}, clusterauth.ErrTokenRevoked
	}
	return s.authSvc.AuthenticateNodeToken(r.Context(), token)
}

// gitHTTPHandler 返回挂载在 /git/ 下的 Managed Git Smart HTTP 处理器。
func (s *Server) gitHTTPHandler() http.Handler {
	return mgit.NewHTTPHandler(s.mgitStore, s.authenticateGitRequest)
}

// authenticateGitRequest 用 Node Token 鉴权 Smart HTTP，以 node_credentials.role 为权威角色，
// 将节点身份与一次性审批凭据透传给服务端 pre-receive hook。
func (s *Server) authenticateGitRequest(r *http.Request, repoID string) (*mgit.AuthIdentity, error) {
	token := askNodeToken(r)
	if token == "" {
		return nil, mgit.ErrUnauthorized
	}
	cred, node, err := s.authSvc.AuthenticateNodeToken(r.Context(), token)
	if err != nil {
		return nil, mgit.ErrUnauthorized
	}
	role := strings.TrimSpace(cred.Role)
	if role != RoleArchitect && role != RoleExecutor {
		return nil, mgit.ErrForbidden
	}
	groupID, taskID := s.resolveGitTaskBinding(r.Context(), node)
	claimedGroup := strings.TrimSpace(r.Header.Get(groupIDHeader))
	claimedTask := strings.TrimSpace(r.Header.Get(taskIDHeader))
	if role == RoleArchitect {
		if claimedGroup != "" {
			groupID = claimedGroup
		}
		if claimedTask != "" {
			taskID = claimedTask
		}
	} else if claimedGroup != "" || claimedTask != "" {
		resolvedGroup, resolvedTask, claimErr := s.validateGitTaskClaim(r.Context(), node, claimedGroup, claimedTask)
		if claimErr != nil {
			return nil, claimErr
		}
		groupID, taskID = resolvedGroup, resolvedTask
	}
	env := map[string]string{
		"MAESGATE_HOME": s.opts.HomeDir,
		EnvGitRepoID:    repoID,
		EnvGitAgentID:   strings.TrimSpace(node.AgentID),
		EnvGitV3Mode:    "1",
	}
	if credID := gitRequestParam(r, []string{credentialHeader, "X-Maesgate-Git-Credential-Id", "X-Maesgate-Approval-Credential-Id"}, "credential_id"); credID != "" {
		env[EnvGitCredentialID] = credID
	}
	if sid := gitRequestParam(r, []string{gitSessionHeader, "X-Maesgate-Git-Session-Id"}, "session_id"); sid != "" {
		env[EnvGitSessionID] = sid
	}
	if epoch := gitRequestParam(r, []string{leaseEpochHeader, "X-Maesgate-Git-Lease-Epoch"}, "lease_epoch"); epoch != "" {
		env[EnvGitLeaseEpoch] = epoch
	}
	return &mgit.AuthIdentity{
		NodeID:  node.NodeID,
		Role:    role,
		GroupID: groupID,
		TaskID:  taskID,
		Env:     env,
	}, nil
}

// gitRequestParam 依次从 HTTP 请求头与 URL 查询参数读取非空值。
func gitRequestParam(r *http.Request, headerKeys []string, queryKeys ...string) string {
	if r == nil {
		return ""
	}
	for _, k := range headerKeys {
		if v := strings.TrimSpace(r.Header.Get(k)); v != "" {
			return v
		}
	}
	q := r.URL.Query()
	for _, k := range queryKeys {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

// resolveGitTaskBinding 按节点身份推断当前活跃任务绑定（任务分支推送归属校验用）。
func (s *Server) resolveGitTaskBinding(ctx context.Context, node db.AgentNode) (string, string) {
	identifiers := nodeTaskIdentifiers(node)
	if len(identifiers) == 0 {
		return "", ""
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(identifiers)), ",")
	query := `SELECT group_id, task_id FROM tasks
		WHERE (executor IN (` + placeholders + `) OR target_executor IN (` + placeholders + `))
		  AND status IN ('approved','in_progress','awaiting_wave_merge','rework')
		ORDER BY updated_at DESC LIMIT 1`
	args := make([]any, 0, len(identifiers)*2)
	for _, id := range identifiers {
		args = append(args, id)
	}
	for _, id := range identifiers {
		args = append(args, id)
	}
	var groupID, taskID string
	if err := s.store.DB().QueryRowContext(ctx, query, args...).Scan(&groupID, &taskID); err != nil {
		return "", ""
	}
	return groupID, taskID
}

// nodeExecutorIDMatches 判断给定执行器 ID 是否归属当前认证节点（AgentID 或 NodeID）。
func nodeExecutorIDMatches(node db.AgentNode, executorID string) bool {
	target := strings.TrimSpace(executorID)
	if target == "" {
		return false
	}
	if agentID := strings.TrimSpace(node.AgentID); agentID != "" && agentID == target {
		return true
	}
	if nodeID := strings.TrimSpace(node.NodeID); nodeID != "" && nodeID == target {
		return true
	}
	return false
}

// nodeTaskIdentifiers 返回当前节点可用于匹配 tasks 归属的标识（去重）。
func nodeTaskIdentifiers(node db.AgentNode) []string {
	identifiers := make([]string, 0, 2)
	agentID := strings.TrimSpace(node.AgentID)
	if agentID != "" {
		identifiers = append(identifiers, agentID)
	}
	nodeID := strings.TrimSpace(node.NodeID)
	if nodeID != "" && nodeID != agentID {
		identifiers = append(identifiers, nodeID)
	}
	return identifiers
}

// validateGitTaskClaim 把请求头中的 group/task 声明当作不可信输入，查询数据库
// 核验其存在且归属当前认证执行器节点；不匹配统一返回 403（mgit.ErrForbidden）。
func (s *Server) validateGitTaskClaim(ctx context.Context, node db.AgentNode, groupID, taskID string) (string, string, error) {
	groupID = strings.TrimSpace(groupID)
	taskID = strings.TrimSpace(taskID)
	if taskID != "" {
		var taskGroup, executor, targetExecutor string
		err := s.store.DB().QueryRowContext(ctx,
			`SELECT group_id, executor, target_executor FROM tasks WHERE task_id = ?`, taskID).
			Scan(&taskGroup, &executor, &targetExecutor)
		if err != nil {
			return "", "", mgit.ErrForbidden
		}
		if groupID != "" && groupID != taskGroup {
			return "", "", mgit.ErrForbidden
		}
		if !nodeExecutorIDMatches(node, executor) && !nodeExecutorIDMatches(node, targetExecutor) {
			return "", "", mgit.ErrForbidden
		}
		return taskGroup, taskID, nil
	}
	if groupID == "" {
		return "", "", mgit.ErrForbidden
	}
	identifiers := nodeTaskIdentifiers(node)
	if len(identifiers) == 0 {
		return "", "", mgit.ErrForbidden
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(identifiers)), ",")
	query := `SELECT 1 FROM tasks WHERE group_id = ?
		AND (executor IN (` + placeholders + `) OR target_executor IN (` + placeholders + `)) LIMIT 1`
	args := make([]any, 0, 1+len(identifiers)*2)
	args = append(args, groupID)
	for _, id := range identifiers {
		args = append(args, id)
	}
	for _, id := range identifiers {
		args = append(args, id)
	}
	var exists int
	if err := s.store.DB().QueryRowContext(ctx, query, args...).Scan(&exists); err != nil {
		return "", "", mgit.ErrForbidden
	}
	return groupID, "", nil
}

// managedRepoID 统一项目仓库标识：优先 project_id，缺省回退 group_id。
func managedRepoID(projectID, groupID string) string {
	if trimmed := strings.TrimSpace(projectID); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(groupID)
}

// normalizeBranchRef 把短分支名规范化为完整 refs/heads/... ref。
func normalizeBranchRef(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "refs/") {
		return trimmed
	}
	return "refs/heads/" + strings.TrimLeft(trimmed, "/")
}

// appendClusterEvent 追加服务端事件到全局事件流，供 SSE 消费。
func (s *Server) appendClusterEvent(ctx context.Context, groupID, taskID, eventType string, payload map[string]any, actor string) error {
	raw := "{}"
	if len(payload) > 0 {
		if encoded, err := json.Marshal(payload); err == nil {
			raw = string(encoded)
		}
	}
	_, err := s.store.DB().ExecContext(ctx,
		`INSERT INTO events (group_id, task_id, event_type, payload_json, actor_role, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		groupID, taskID, eventType, raw, actor, model.Now())
	return err
}

// workspacePreflightRequest 是跨机工作区预检的请求体（K1 事实 + 可选 K3 血缘/范围事实）。
type workspacePreflightRequest struct {
	WorkspaceID     string `json:"workspace_id"`
	FolderName      string `json:"folder_name"`
	WorkspacePath   string `json:"workspace_path"`
	ProjectID       string `json:"project_id"`
	RepoFingerprint string `json:"repo_fingerprint"`
	IsGitRepo       bool   `json:"is_git_repo"`
	CurrentBranch   string `json:"current_branch"`
	HeadCommit      string `json:"head_commit"`
	IsDirty         bool   `json:"is_dirty"`
	GitIdentity     string `json:"git_identity"`
	FolderExists    *bool  `json:"folder_exists"`

	AgentCLIVersion string   `json:"agent_cli_version"`
	GitVersion      string   `json:"git_version"`
	Capabilities    []string `json:"capabilities"`

	ExpectedFolder       string   `json:"expected_folder"`
	ExpectedFingerprint  string   `json:"expected_fingerprint"`
	MinAgentCLIVersion   string   `json:"min_agent_cli_version"`
	MinGitVersion        string   `json:"min_git_version"`
	RequiredCapabilities []string `json:"required_capabilities"`

	Phase                         string   `json:"phase"`
	RepoID                        string   `json:"repo_id"`
	GroupID                       string   `json:"group_id"`
	TaskID                        string   `json:"task_id"`
	TaskBaseCommit                string   `json:"task_base_commit"`
	CurrentGroupBaseTip           string   `json:"current_group_base_tip"`
	TaskBaseIsAncestorOfHead      *bool    `json:"task_base_is_ancestor_of_head"`
	TaskBaseIsAncestorOfGroupBase *bool    `json:"task_base_is_ancestor_of_group_base"`
	ChangedFiles                  []string `json:"changed_files"`
	AllowedPaths                  []string `json:"allowed_paths"`
	ForbiddenPaths                []string `json:"forbidden_paths"`
	ExpectedNodeID                string   `json:"expected_node_id"`
	ExpectedWorkspaceID           string   `json:"expected_workspace_id"`
	ExpectedTaskID                string   `json:"expected_task_id"`
	ExpectedGroupID               string   `json:"expected_group_id"`
}

// handleWorkspacePreflight 记录工作区快照并返回 K1（及按需 K3）预检结果。
func (s *Server) handleWorkspacePreflight(w http.ResponseWriter, r *http.Request) {
	_, node, err := s.authenticateNodeRequest(r)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	var req workspacePreflightRequest
	if !s.readBody(w, r, &req) {
		return
	}
	folderName := strings.TrimSpace(req.FolderName)
	if folderName == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "folder_name is required")
		return
	}
	ctx := r.Context()
	workspaceID := strings.TrimSpace(req.WorkspaceID)
	if workspaceID == "" {
		workspaceID = "ws_" + node.NodeID + "_" + folderName
	}
	workspace := db.NodeWorkspace{
		WorkspaceID:     workspaceID,
		NodeID:          node.NodeID,
		FolderName:      folderName,
		WorkspacePath:   strings.TrimSpace(req.WorkspacePath),
		ProjectID:       strings.TrimSpace(req.ProjectID),
		RepoFingerprint: strings.TrimSpace(req.RepoFingerprint),
		IsGitRepo:       req.IsGitRepo,
		CurrentBranch:   strings.TrimSpace(req.CurrentBranch),
		HeadCommit:      strings.TrimSpace(req.HeadCommit),
		IsDirty:         req.IsDirty,
		GitIdentity:     strings.TrimSpace(req.GitIdentity),
		UpdatedAt:       model.Now(),
	}
	if err := s.store.UpsertNodeWorkspace(ctx, workspace); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	folderExists := true
	if req.FolderExists != nil {
		folderExists = *req.FolderExists
	}
	agentVersion := strings.TrimSpace(req.AgentCLIVersion)
	if agentVersion == "" {
		agentVersion = node.AgentCLIVersion
	}
	gitVersion := strings.TrimSpace(req.GitVersion)
	if gitVersion == "" {
		gitVersion = node.GitVersion
	}
	capabilities := req.Capabilities
	if len(capabilities) == 0 {
		capabilities = decodeCapabilities(node.CapabilitiesJSON)
	}
	k1Result := mgit.EvaluateK1(mgit.K1Request{
		FolderExists:         folderExists,
		FolderName:           folderName,
		IsGitRepo:            req.IsGitRepo,
		RepoFingerprint:      workspace.RepoFingerprint,
		ExpectedFolder:       strings.TrimSpace(req.ExpectedFolder),
		ExpectedFingerprint:  strings.TrimSpace(req.ExpectedFingerprint),
		AgentCLIVersion:      agentVersion,
		MinAgentCLIVersion:   strings.TrimSpace(req.MinAgentCLIVersion),
		GitVersion:           gitVersion,
		MinGitVersion:        strings.TrimSpace(req.MinGitVersion),
		Capabilities:         capabilities,
		RequiredCapabilities: req.RequiredCapabilities,
	})

	phase := strings.ToLower(strings.TrimSpace(req.Phase))
	evaluateK3 := false
	switch phase {
	case "k1":
		evaluateK3 = false
	case "k3":
		evaluateK3 = true
	default:
		evaluateK3 = strings.TrimSpace(req.GroupID) != "" || strings.TrimSpace(req.TaskID) != "" ||
			strings.TrimSpace(req.TaskBaseCommit) != "" || req.TaskBaseIsAncestorOfHead != nil ||
			req.TaskBaseIsAncestorOfGroupBase != nil || len(req.ChangedFiles) > 0
	}

	response := map[string]any{
		"ok":           k1Result.OK,
		"preflight":    k1Result,
		"k1":           k1Result,
		"workspace":    workspace,
		"workspace_id": workspace.WorkspaceID,
		"node_id":      node.NodeID,
	}
	if evaluateK3 {
		baseIsAncestorOfHead := false
		if req.TaskBaseIsAncestorOfHead != nil {
			baseIsAncestorOfHead = *req.TaskBaseIsAncestorOfHead
		} else if repoID := managedRepoID(req.RepoID, req.GroupID); repoID != "" && req.TaskBaseCommit != "" && req.HeadCommit != "" {
			if ok, err := s.mgitStore.IsAncestor(ctx, repoID, strings.TrimSpace(req.TaskBaseCommit), strings.TrimSpace(req.HeadCommit)); err == nil {
				baseIsAncestorOfHead = ok
			}
		}
		baseIsAncestorOfGroupBase := false
		if req.TaskBaseIsAncestorOfGroupBase != nil {
			baseIsAncestorOfGroupBase = *req.TaskBaseIsAncestorOfGroupBase
		} else if repoID := managedRepoID(req.RepoID, req.GroupID); repoID != "" && req.TaskBaseCommit != "" && req.CurrentGroupBaseTip != "" {
			if ok, err := s.mgitStore.IsAncestor(ctx, repoID, strings.TrimSpace(req.TaskBaseCommit), strings.TrimSpace(req.CurrentGroupBaseTip)); err == nil {
				baseIsAncestorOfGroupBase = ok
			}
		}
		k3Result := mgit.EvaluateK3(mgit.K3Request{
			NodeID:                        node.NodeID,
			WorkspaceID:                   workspace.WorkspaceID,
			TaskID:                        strings.TrimSpace(req.TaskID),
			GroupID:                       strings.TrimSpace(req.GroupID),
			ExpectedNodeID:                strings.TrimSpace(req.ExpectedNodeID),
			ExpectedWorkspaceID:           strings.TrimSpace(req.ExpectedWorkspaceID),
			ExpectedTaskID:                strings.TrimSpace(req.ExpectedTaskID),
			ExpectedGroupID:               strings.TrimSpace(req.ExpectedGroupID),
			TaskBaseCommit:                strings.TrimSpace(req.TaskBaseCommit),
			HeadCommit:                    strings.TrimSpace(req.HeadCommit),
			CurrentGroupBaseTip:           strings.TrimSpace(req.CurrentGroupBaseTip),
			TaskBaseIsAncestorOfHead:      baseIsAncestorOfHead,
			TaskBaseIsAncestorOfGroupBase: baseIsAncestorOfGroupBase,
			ChangedFiles:                  req.ChangedFiles,
			AllowedPaths:                  req.AllowedPaths,
			ForbiddenPaths:                req.ForbiddenPaths,
		})
		response["k3"] = k3Result
		response["ok"] = k1Result.OK && k3Result.OK
	}
	writeJSON(w, http.StatusOK, response)
}

// decodeCapabilities 解析节点登记时保存的 JSON capabilities 数组。
func decodeCapabilities(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}
