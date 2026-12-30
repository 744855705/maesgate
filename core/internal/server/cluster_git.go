package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	clusterauth "github.com/744855705/maesgate/core/internal/auth"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
	"github.com/744855705/maesgate/core/internal/notify"
)

const (
	// EnvGitRepoID 告诉 pre-receive hook 当前裸仓的 repo_id（服务端可信注入）。
	EnvGitRepoID = "MAESGATE_GIT_REPO_ID"
	// EnvGitAgentID 透传认证节点的 AgentID，供 hook 校验 merge task 执行器绑定。
	EnvGitAgentID = "MAESGATE_GIT_AGENT_ID"
	// EnvMergeGrant / EnvMergeTaskID 把一次性合并授权透传给 Go hook。
	EnvMergeGrant  = "MAESGATE_GIT_MERGE_GRANT"
	EnvMergeTaskID = "MAESGATE_GIT_MERGE_TASK_ID"

	// mergeGrantHeader / mergeTaskHeader 是执行器推送 base 时携带的授权头。
	mergeGrantHeader = "X-Maesgate-Merge-Grant"
	mergeTaskHeader  = "X-Maesgate-Merge-Task-Id"
	groupIDHeader    = "X-Maesgate-Group-Id"
	taskIDHeader     = "X-Maesgate-Task-Id"
)

// mergeTaskActiveStatuses 是同一任务组内不允许再次创建合并任务的活跃状态。
func mergeTaskActive(status string) bool {
	switch status {
	case "queued", "dispatched", "pushing", "in_progress", "merging":
		return true
	}
	return false
}

// mergeTaskClosed 表示合并任务已经收口，不能再拉取或重复回报。
func mergeTaskClosed(status string) bool {
	switch status {
	case "merged", "conflict", "failed", "cancelled":
		return true
	}
	return false
}

// taskMergeableStatus 判断任务是否处于允许创建合并任务的状态。
func taskMergeableStatus(status model.TaskStatus) bool {
	switch status {
	case model.StatusPendingVerify, model.StatusMerging, model.StatusDone:
		return true
	}
	return false
}

// revertMergingTask 在合并失败/冲突/血缘失败或超时后，把仍处 merging 的源任务安全回退 pending_verify。
func (s *Server) revertMergingTask(ctx context.Context, taskID, reason string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || s.engine == nil {
		return
	}
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil || task == nil || task.Status != model.StatusMerging {
		return
	}
	if _, _, err := s.engine.RevertMergeToPendingVerify(ctx, taskID, reason); err != nil && ctx.Err() == nil {
		s.logger.Printf("revert merging task %s after merge failure: %v", taskID, err)
	}
}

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

// authenticateGitRequest 用 Node Token 鉴权 Smart HTTP，并把任务/合并授权身份透传给 hook。
func (s *Server) authenticateGitRequest(r *http.Request, repoID string) (*mgit.AuthIdentity, error) {
	token := askNodeToken(r)
	if token == "" {
		return nil, mgit.ErrUnauthorized
	}
	_, node, err := s.authSvc.AuthenticateNodeToken(r.Context(), token)
	if err != nil {
		return nil, mgit.ErrUnauthorized
	}
	groupID, taskID := s.resolveGitTaskBinding(r.Context(), node)
	claimedGroup := strings.TrimSpace(r.Header.Get(groupIDHeader))
	claimedTask := strings.TrimSpace(r.Header.Get(taskIDHeader))
	if claimedGroup != "" || claimedTask != "" {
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
	}
	grant := strings.TrimSpace(r.Header.Get(mergeGrantHeader))
	if grant == "" {
		grant = strings.TrimSpace(r.URL.Query().Get("merge_grant"))
	}
	mergeTaskID := strings.TrimSpace(r.Header.Get(mergeTaskHeader))
	if mergeTaskID == "" {
		mergeTaskID = strings.TrimSpace(r.URL.Query().Get("merge_task_id"))
	}
	if grant != "" && mergeTaskID != "" {
		env[EnvMergeGrant] = grant
		env[EnvMergeTaskID] = mergeTaskID
	}
	return &mgit.AuthIdentity{
		NodeID:  node.NodeID,
		Role:    node.Role,
		GroupID: groupID,
		TaskID:  taskID,
		Env:     env,
	}, nil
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
		  AND status IN ('approved','in_progress','pending_verify','merging','rework')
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

// groupMergeLock 返回同组互斥锁。
func (s *Server) groupMergeLock(groupID string) *sync.Mutex {
	s.mergeLocksMu.Lock()
	defer s.mergeLocksMu.Unlock()
	lock, ok := s.mergeLocks[groupID]
	if !ok {
		lock = &sync.Mutex{}
		s.mergeLocks[groupID] = lock
	}
	return lock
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

// appendClusterEvent 追加服务端合并/分支事件到全局事件流，供 SSE 与断线续传消费。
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

// updateMergeTaskStatus 仅更新状态与错误信息，不清空授权/结果字段。
func (s *Server) updateMergeTaskStatus(ctx context.Context, mergeTaskID, status, errMsg string) error {
	_, err := s.store.DB().ExecContext(ctx,
		`UPDATE merge_tasks SET status = ?, error = ?, updated_at = ? WHERE merge_task_id = ?`,
		status, errMsg, model.Now(), mergeTaskID)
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

// groupMergeRequest 是创建合并任务的请求体。
type groupMergeRequest struct {
	TaskID             string `json:"task_id"`
	SourceTaskID       string `json:"source_task_id"`
	ProjectID          string `json:"project_id"`
	FolderName         string `json:"folder_name"`
	WorkspaceID        string `json:"workspace_id"`
	BaseBranch         string `json:"base_branch"`
	RequirementSummary string `json:"requirement_summary"`
	ChangeSummary      string `json:"change_summary"`
	ExecutorID         string `json:"executor_id"`
	ExpectedBaseTip    string `json:"expected_base_tip"`
}

// handleGroupGitMerge 创建合并任务、签发一次性 merge_grant 并通知执行器（202）。
func (s *Server) handleGroupGitMerge(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	var req groupMergeRequest
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if group.Status == model.GroupFrozen {
		s.writeErr(w, groupFrozenErr(group))
		return
	}
	if group.Status == model.GroupFrozen {
		s.writeErr(w, groupFrozenErr(group))
		return
	}
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(req.SourceTaskID)
	}
	isGroupLevelMerge := taskID == ""
	if isGroupLevelMerge {
		if group.Status != model.GroupPendingMerge {
			writeError(w, http.StatusConflict, "group_not_pending_merge", "group-level merge requires status pending_merge, got "+string(group.Status))
			return
		}
	} else if group.Status == model.GroupDone || group.Status == model.GroupAbandoned {
		writeError(w, http.StatusConflict, "group_closed", "group is already "+string(group.Status))
		return
	}
	var task *model.Task
	var allTasks []model.Task
	if taskID == "" {
		// 任务组级合并：自动选取组内最后一个已完成的子任务（子任务渐进推进，其分支包含整组全部变更）。
		allTasks, err = s.engine.ListTasks(ctx, groupID, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var latest *model.Task
		for i := range allTasks {
			t := &allTasks[i]
			if t.Status != model.StatusDone {
				continue
			}
			if latest == nil || t.UpdatedAt >= latest.UpdatedAt {
				latest = t
			}
		}
		if latest == nil {
			writeError(w, http.StatusConflict, "group_not_ready_for_merge", "group has no completed tasks ready to merge")
			return
		}
		task = latest
		taskID = latest.TaskID
	} else {
		task, err = s.engine.GetTask(ctx, taskID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if task.GroupID != groupID {
			writeError(w, http.StatusNotFound, "not_found", "task does not belong to this group")
			return
		}
		if !taskMergeableStatus(task.Status) {
			writeError(w, http.StatusConflict, "task_not_mergeable", "task "+taskID+" is "+string(task.Status)+", not in a mergeable state")
			return
		}
	}
	lock := s.groupMergeLock(groupID)
	lock.Lock()
	defer lock.Unlock()
	existing, err := s.store.ListMergeTasksByGroup(ctx, groupID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	for i := range existing {
		if existing[i].Status == "queued" {
			// 若已等待超过 10s 仍未被执行器认领建会话，允许直接重投 launch_session 补偿；
			// 10s 内的连续双击仍返回 409 防抖。
			if createdAt, parseErr := time.Parse(model.TimeFormat, strings.TrimSpace(existing[i].CreatedAt)); parseErr == nil &&
				time.Since(createdAt) >= mergeQueuedRedispatchAfter {
				repoID := managedRepoID(existing[i].ProjectID, groupID)
				branches := s.collectGroupMergeBranches(ctx, groupID, repoID, task)
				if s.leases != nil {
					s.leases.release(existing[i].MergeTaskID)
				}
				s.launchMergeTask(ctx, group, task, existing[i], branches)
				writeJSON(w, http.StatusAccepted, map[string]any{
					"ok":             true,
					"accepted":       true,
					"retried":        true,
					"merge_task_id":  existing[i].MergeTaskID,
					"group_id":       groupID,
					"source_task_id": existing[i].SourceTaskID,
					"source_tasks":   branches,
					"status":         existing[i].Status,
					"merge_task":     existing[i],
				})
				return
			}
		}
		if mergeTaskActive(existing[i].Status) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":            false,
				"error":         map[string]string{"code": "merge_in_progress", "message": "group already has an active merge task"},
				"merge_task_id": existing[i].MergeTaskID,
				"status":        existing[i].Status,
			})
			return
		}
	}
	repoID := managedRepoID("", groupID)
	if projectID := strings.TrimSpace(req.ProjectID); projectID != "" && managedRepoID(projectID, groupID) != repoID {
		writeError(w, http.StatusBadRequest, "bad_request", "project_id does not match managed repository")
		return
	}
	taskBranchRef := normalizeBranchRef(mgit.TaskBranchRef(groupID, taskID))
	baseBranchRef := normalizeBranchRef(req.BaseBranch)
	if baseBranchRef == "" {
		if isGroupLevelMerge {
			baseBranchRef = "refs/heads/main"
		} else {
			baseBranchRef = normalizeBranchRef(mgit.GroupBaseRef(groupID))
		}
	}
	// Stage 2（组级最终合入目标分支）：若任务组集成分支 refs/heads/maesgate/<groupID>/base 已存在，
	// 则整组合并只需将这一条唯一集成分支合入目标分支（如 refs/heads/main），不再逐一合入零散子任务分支。
	groupIntegrationRef := normalizeBranchRef(mgit.GroupBaseRef(groupID))
	if isGroupLevelMerge && baseBranchRef != groupIntegrationRef {
		if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, groupIntegrationRef); tipErr == nil && strings.TrimSpace(tip) != "" {
			taskBranchRef = groupIntegrationRef
		}
	}
	taskBaseCommit := strings.TrimSpace(task.EffectiveBaseCommit)
	if taskBaseCommit == "" {
		taskBaseCommit = strings.TrimSpace(group.BaseCommit)
	}
	headCommit := ""
	if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, taskBranchRef); tipErr == nil {
		headCommit = tip
	}
	if headCommit == "" {
		headCommit = strings.TrimSpace(task.MergeCommit)
	}
	if headCommit == "" {
		headCommit = taskBaseCommit
	}
	expectedBaseTip := strings.TrimSpace(req.ExpectedBaseTip)
	if expectedBaseTip == "" {
		if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, baseBranchRef); tipErr == nil {
			expectedBaseTip = tip
		}
	}
	if expectedBaseTip == "" && isGroupLevelMerge && strings.TrimSpace(group.ParentGroupID) != "" {
		if chain, cErr := s.engine.GetGroupChain(ctx, groupID); cErr == nil && len(chain) > 1 {
			if rootBase := strings.TrimSpace(chain[0].BaseCommit); rootBase != "" {
				if ok, cExistsErr := s.mgitStore.CommitExists(ctx, repoID, rootBase); cExistsErr == nil && ok {
					expectedBaseTip = rootBase
				}
			}
		}
	}
	if expectedBaseTip == "" {
		expectedBaseTip = taskBaseCommit
	}
	requirementSummary := strings.TrimSpace(req.RequirementSummary)
	if requirementSummary == "" {
		parts := make([]string, 0, 6)
		for _, part := range []string{group.Title, group.Purpose, group.Goal, task.Title, task.Purpose, task.Goal, task.Notes} {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		requirementSummary = strings.Join(parts, "\n")
	}
	changeSummary := strings.TrimSpace(req.ChangeSummary)
	if changeSummary == "" {
		if stat, statErr := s.mgitStore.DiffStat(ctx, repoID, baseBranchRef, taskBranchRef); statErr == nil && strings.TrimSpace(stat) != "" {
			changeSummary = stat
		}
	}
	if changeSummary == "" {
		changeSummary = strings.TrimSpace(task.Notes)
	}
	executorID := strings.TrimSpace(req.ExecutorID)
	if executorID == "" {
		executorID = strings.TrimSpace(task.TargetExecutor)
	}
	if executorID == "" {
		executorID = strings.TrimSpace(task.Executor)
	}
	if executorID == "" {
		executorID = strings.TrimSpace(group.DefaultExecutor)
	}
	folderName := strings.TrimSpace(req.FolderName)
	if folderName == "" {
		folderName = filepath.Base(strings.TrimSpace(group.RepoPath))
	}
	mergeTaskID, err := randomID("mt_")
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	now := model.Now()
	mergeTask := db.MergeTask{
		MergeTaskID:        mergeTaskID,
		SourceTaskID:       taskID,
		GroupID:            groupID,
		ProjectID:          repoID,
		FolderName:         folderName,
		WorkspaceID:        strings.TrimSpace(req.WorkspaceID),
		SourceTaskBranch:   taskBranchRef,
		TargetBaseBranch:   baseBranchRef,
		TaskBaseCommit:     taskBaseCommit,
		ExpectedBaseTip:    expectedBaseTip,
		HeadCommit:         headCommit,
		RequirementSummary: requirementSummary,
		ChangeSummary:      changeSummary,
		ExecutorID:         executorID,
		Status:             "queued",
		ConflictFilesJSON:  "[]",
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := s.store.CreateMergeTask(ctx, mergeTask); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	grant, err := s.authSvc.IssueMergeGrant(ctx, mergeTaskID)
	if err != nil {
		_ = s.updateMergeTaskStatus(ctx, mergeTaskID, "failed", "issue merge grant: "+err.Error())
		s.writeClusterErr(w, err)
		return
	}
	sourceBranches := s.collectGroupMergeBranches(ctx, groupID, repoID, task)
	_ = s.appendClusterEvent(ctx, groupID, taskID, "merge_task_created", map[string]any{
		"merge_task_id":      mergeTaskID,
		"source_task_id":     taskID,
		"source_task_branch": taskBranchRef,
		"target_base_branch": baseBranchRef,
		"executor_id":        executorID,
		"branch_count":       len(sourceBranches),
	}, "architect")
	s.publishNewEvents(ctx)
	s.launchMergeTask(ctx, group, task, mergeTask, sourceBranches)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":             true,
		"accepted":       true,
		"merge_task_id":  mergeTaskID,
		"group_id":       groupID,
		"source_task_id": taskID,
		"source_tasks":   sourceBranches,
		"status":         "queued",
		"merge_task":     mergeTask,
		"merge_grant":    grant,
		"expires_hint":   "merge_grant is one-time scoped; re-fetch context to refresh before pushing",
	})
}

// dispatchTaskIntegrationMerge 是两段式合并的 Stage 1：子任务终验通过后，自动派发执行器智能体
// 将子任务分支渐进合入任务组集成分支 refs/heads/maesgate/<groupID>/base 并推送到 Managed Git。
func (s *Server) dispatchTaskIntegrationMerge(
	ctx context.Context,
	group *model.Group,
	task *model.Task,
	repoID, taskBranchRef, headCommit, executorID, summary string,
) (db.MergeTask, error) {
	lock := s.groupMergeLock(group.GroupID)
	lock.Lock()
	defer lock.Unlock()

	existing, err := s.store.ListMergeTasksByGroup(ctx, group.GroupID)
	if err != nil {
		return db.MergeTask{}, err
	}
	for i := range existing {
		if mergeTaskActive(existing[i].Status) {
			reason := fmt.Sprintf("group %s already has an active merge task %s in status %s", group.GroupID, existing[i].MergeTaskID, existing[i].Status)
			// 若活跃任务正是本任务自身的上游合并，保留其 merging 状态等待既有合并收口；
			// 其他任务的重复派发被拒后才回退，避免永久卡在 merging。
			if existing[i].SourceTaskID != task.TaskID {
				s.revertMergingTask(ctx, task.TaskID, reason)
			}
			return db.MergeTask{}, errors.New(reason)
		}
	}

	targetBaseRef := normalizeBranchRef(mgit.GroupBaseRef(group.GroupID))
	taskBaseCommit := strings.TrimSpace(task.EffectiveBaseCommit)
	if taskBaseCommit == "" {
		taskBaseCommit = strings.TrimSpace(group.BaseCommit)
	}
	expectedBaseTip := taskBaseCommit
	if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, targetBaseRef); tipErr == nil && strings.TrimSpace(tip) != "" {
		expectedBaseTip = strings.TrimSpace(tip)
	}
	mergeTaskID, err := randomID("mt_")
	if err != nil {
		s.revertMergingTask(ctx, task.TaskID, "create merge task id: "+err.Error())
		return db.MergeTask{}, err
	}
	requirementParts := make([]string, 0, 5)
	for _, part := range []string{group.Title, task.Title, task.Purpose, task.Goal, summary} {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			requirementParts = append(requirementParts, trimmed)
		}
	}
	changeSummary := strings.TrimSpace(task.Notes)
	if stat, statErr := s.mgitStore.DiffStat(ctx, repoID, targetBaseRef, taskBranchRef); statErr == nil && strings.TrimSpace(stat) != "" {
		changeSummary = stat
	}
	now := model.Now()
	mergeTask := db.MergeTask{
		MergeTaskID:        mergeTaskID,
		SourceTaskID:       task.TaskID,
		GroupID:            group.GroupID,
		ProjectID:          repoID,
		FolderName:         filepath.Base(strings.TrimSpace(group.RepoPath)),
		SourceTaskBranch:   taskBranchRef,
		TargetBaseBranch:   targetBaseRef,
		TaskBaseCommit:     taskBaseCommit,
		ExpectedBaseTip:    expectedBaseTip,
		HeadCommit:         headCommit,
		RequirementSummary: strings.Join(requirementParts, "\n"),
		ChangeSummary:      changeSummary,
		ExecutorID:         executorID,
		Status:             "queued",
		ConflictFilesJSON:  "[]",
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := s.store.CreateMergeTask(ctx, mergeTask); err != nil {
		s.revertMergingTask(ctx, task.TaskID, "create merge task: "+err.Error())
		return db.MergeTask{}, err
	}
	if _, err := s.authSvc.IssueMergeGrant(ctx, mergeTaskID); err != nil {
		_ = s.updateMergeTaskStatus(ctx, mergeTaskID, "failed", "issue merge grant: "+err.Error())
		s.revertMergingTask(ctx, task.TaskID, "issue merge grant: "+err.Error())
		return db.MergeTask{}, err
	}
	branches := []mergeSourceBranch{{
		TaskID:     task.TaskID,
		Title:      task.Title,
		BranchRef:  taskBranchRef,
		HeadCommit: headCommit,
	}}
	_ = s.appendClusterEvent(ctx, group.GroupID, task.TaskID, "merge_task_created", map[string]any{
		"merge_task_id":      mergeTaskID,
		"merge_stage":        "task_to_group",
		"source_task_id":     task.TaskID,
		"source_task_branch": taskBranchRef,
		"target_base_branch": targetBaseRef,
		"executor_id":        executorID,
	}, "architect")
	s.publishNewEvents(ctx)
	s.launchMergeTask(ctx, group, task, mergeTask, branches)
	return mergeTask, nil
}

// mergeSourceBranch 描述组级合并中单个已完成子任务的分支信息。
type mergeSourceBranch struct {
	TaskID     string `json:"task_id"`
	Title      string `json:"title"`
	BranchRef  string `json:"branch_ref"`
	HeadCommit string `json:"head_commit"`
}

// collectGroupMergeBranches 按依赖拓扑顺序收集任务组内所有已完成子任务的 Managed Git 分支。
func (s *Server) collectGroupMergeBranches(ctx context.Context, groupID, repoID string, fallback *model.Task) []mergeSourceBranch {
	tasks, err := s.engine.ListTasks(ctx, groupID, "")
	if err != nil || len(tasks) == 0 {
		if fallback == nil {
			return nil
		}
		ref := normalizeBranchRef(mgit.TaskBranchRef(groupID, fallback.TaskID))
		head := strings.TrimSpace(fallback.MergeCommit)
		if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, ref); tipErr == nil && strings.TrimSpace(tip) != "" {
			head = tip
		}
		return []mergeSourceBranch{{
			TaskID:     fallback.TaskID,
			Title:      fallback.Title,
			BranchRef:  ref,
			HeadCommit: head,
		}}
	}
	doneByID := make(map[string]*model.Task, len(tasks))
	for i := range tasks {
		t := &tasks[i]
		if t.Status == model.StatusDone {
			doneByID[t.TaskID] = t
		}
	}
	if len(doneByID) == 0 && fallback != nil {
		doneByID[fallback.TaskID] = fallback
	}
	// 简单依赖拓扑排序：依赖先合、同层按 task_id 升序，保证合并顺序稳定。
	visited := make(map[string]bool, len(doneByID))
	ordered := make([]*model.Task, 0, len(doneByID))
	var visit func(id string)
	visit = func(id string) {
		if visited[id] {
			return
		}
		visited[id] = true
		t, ok := doneByID[id]
		if !ok {
			return
		}
		for _, dep := range t.DependsOn {
			if _, exists := doneByID[dep]; exists {
				visit(dep)
			}
		}
		ordered = append(ordered, t)
	}
	ids := make([]string, 0, len(doneByID))
	for id := range doneByID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		visit(id)
	}
	out := make([]mergeSourceBranch, 0, len(ordered))
	for _, t := range ordered {
		ref := normalizeBranchRef(mgit.TaskBranchRef(groupID, t.TaskID))
		head := strings.TrimSpace(t.MergeCommit)
		if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, ref); tipErr == nil && strings.TrimSpace(tip) != "" {
			head = tip
		}
		out = append(out, mergeSourceBranch{
			TaskID:     t.TaskID,
			Title:      t.Title,
			BranchRef:  ref,
			HeadCommit: head,
		})
	}
	return out
}

// mergeLaunchPayload 构造合并任务的 launch_session 载荷与虚拟任务路由信息。
func (s *Server) mergeLaunchPayload(ctx context.Context, group *model.Group, sourceTask *model.Task, mergeTask db.MergeTask, branches []mergeSourceBranch) (*model.Task, []byte, error) {
	shortBase := strings.TrimPrefix(strings.TrimSpace(mergeTask.TargetBaseBranch), "refs/heads/")
	if shortBase == "" {
		shortBase = "main"
	}
	repoName := filepath.Base(strings.TrimRight(strings.TrimSpace(group.RepoPath), "/\\"))
	if repoName == "" || repoName == "." {
		repoName = group.GroupID
	}
	if sourceTask == nil && strings.TrimSpace(mergeTask.SourceTaskID) != "" {
		if t, err := s.engine.GetTask(ctx, mergeTask.SourceTaskID); err == nil {
			sourceTask = t
		}
	}
	targetModel := ""
	targetProvider := ""
	targetReasoning := ""
	if sourceTask != nil {
		targetModel = strings.TrimSpace(sourceTask.TargetModel)
		targetProvider = strings.TrimSpace(sourceTask.TargetModelProvider)
		targetReasoning = strings.TrimSpace(sourceTask.TargetReasoningEffort)
	}
	synthTask := &model.Task{
		TaskID:                mergeTask.MergeTaskID,
		GroupID:               group.GroupID,
		Title:                 fmt.Sprintf("合并任务组 %s → %s", group.GroupID, shortBase),
		WorktreePath:          group.RepoPath,
		BranchName:            shortBase,
		TargetExecutor:        mergeTask.ExecutorID,
		TargetModel:           targetModel,
		TargetModelProvider:   targetProvider,
		TargetReasoningEffort: targetReasoning,
	}
	payload := map[string]any{
		"task_id":                 mergeTask.MergeTaskID,
		"merge_task_id":           mergeTask.MergeTaskID,
		"is_merge_task":           true,
		"group_id":                group.GroupID,
		"title":                   synthTask.Title,
		"repo_name":               repoName,
		"repo_path":               group.RepoPath,
		"worktree_path":           group.RepoPath,
		"branch_name":             shortBase,
		"owner_architect":         group.OwnerArchitect,
		"target_executor":         mergeTask.ExecutorID,
		"target_model":            targetModel,
		"target_model_provider":   targetProvider,
		"target_reasoning_effort": targetReasoning,
		"effective_base_commit":   mergeTask.TaskBaseCommit,
		"prompt":                  s.mergeLaunchPrompt(group, mergeTask, branches, shortBase),
	}
	if ov := s.groupGitOverride(group.GroupID); ov.Valid() {
		payload["git_user_name"] = ov.Name
		payload["git_user_email"] = ov.Email
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	return synthTask, raw, nil
}

// launchMergeTask 通过既有 launcher 通道向目标执行器派发 launch_session，拉起合并智能体会话。
func (s *Server) launchMergeTask(ctx context.Context, group *model.Group, sourceTask *model.Task, mergeTask db.MergeTask, branches []mergeSourceBranch) {
	if s.launcher == nil || strings.TrimSpace(mergeTask.ExecutorID) == "" {
		return
	}
	synthTask, raw, err := s.mergeLaunchPayload(ctx, group, sourceTask, mergeTask, branches)
	if err != nil {
		s.logger.Printf("encode merge launch_session for %s: %v", mergeTask.MergeTaskID, err)
		return
	}
	s.launcher.RouteLaunch(ctx, synthTask, raw)
}

// mergeLaunchPrompt 构造发给合并执行器智能体的自包含合并指令（自动区分 Stage 1 子任务合入组集成分支 / Stage 2 组集成分支合入目标分支）。
func (s *Server) mergeLaunchPrompt(group *model.Group, mergeTask db.MergeTask, branches []mergeSourceBranch, shortBase string) string {
	repoID := managedRepoID(mergeTask.ProjectID, mergeTask.GroupID)
	groupBaseRef := normalizeBranchRef(mgit.GroupBaseRef(group.GroupID))
	targetRef := normalizeBranchRef(mergeTask.TargetBaseBranch)

	// Stage 1：子任务分支 → 任务组集成分支（refs/heads/maesgate/<groupID>/base）
	if targetRef == groupBaseRef {
		return fmt.Sprintf(
			"你是 MaesGate 2.0 托管的合并执行器会话（Stage 1 渐进集成），负责将已终验子任务 `%s` 合入任务组 `%s` 的集成分支 `%s`。\n\n"+
				"【合并上下文】\n"+
				"- Merge Task ID: `%s`\n"+
				"- 工作区路径: `%s`\n"+
				"- 源子任务分支: `%s` @ `%s`\n"+
				"- 目标任务组集成分支: `%s`（当前期望基线: `%s`）\n"+
				"- Managed Git 仓库: `/git/%s.git`\n\n"+
				"【执行步骤】\n"+
				"1. 获取合并上下文与一次性 `merge_grant`：\n"+
				"   运行 `maesgate-agent git merge-context --hub local --merge-task %s`。\n"+
				"2. 从 Managed Git `/git/%s.git` 拉取源分支 `%s`，并尝试拉取目标集成分支 `%s`（若集成分支尚未创建，则基于 `%s` 创建）；在工作区内新建临时隔离 worktree（`.worktrees/%s`），将源子任务分支合入集成分支（`git merge --no-ff`；如遇冲突请结合任务意图智能消解，绝不丢失前置子任务改动）。\n"+
				"3. 运行相关测试确认合入后编译与测试通过。\n"+
				"4. 使用 `merge_grant` 请求头（`X-Maesgate-Merge-Grant` 与 `X-Maesgate-Merge-Task-Id: %s`）将合入结果推送到 Managed Git `/git/%s.git` 的 `%s`；推送后清理 `.worktrees/%s` 及子任务残留 `.worktrees/%s`（严禁修改工作区主分支）。\n"+
				"5. 上报合并结果：\n"+
				"   运行 `maesgate-agent git merge-report --hub local --merge-task %s --status merged --commit <MERGE_COMMIT_SHA>`（冲突报 `--status conflict`，失败报 `--status failed`）。\n",
			mergeTask.SourceTaskID, group.GroupID, groupBaseRef,
			mergeTask.MergeTaskID,
			group.RepoPath,
			mergeTask.SourceTaskBranch, mergeTask.HeadCommit,
			groupBaseRef, mergeTask.ExpectedBaseTip,
			repoID,
			mergeTask.MergeTaskID,
			repoID, mergeTask.SourceTaskBranch, groupBaseRef, mergeTask.ExpectedBaseTip, mergeTask.MergeTaskID,
			mergeTask.MergeTaskID, repoID, groupBaseRef, mergeTask.MergeTaskID, mergeTask.SourceTaskID,
			mergeTask.MergeTaskID,
		)
	}

	// Stage 2：唯一任务组集成分支（refs/heads/maesgate/<groupID>/base）→ 最终目标分支（如 main）
	if normalizeBranchRef(mergeTask.SourceTaskBranch) == groupBaseRef {
		chainNote := ""
		if strings.TrimSpace(group.ParentGroupID) != "" && s.engine != nil {
			if chain, cErr := s.engine.GetGroupChain(context.Background(), group.GroupID); cErr == nil && len(chain) > 1 {
				ids := make([]string, 0, len(chain))
				for _, item := range chain {
					ids = append(ids, item.GroupID)
				}
				chainNote = fmt.Sprintf("- 串行任务组链条: `%s`（本次合入将一次性把链条中全部前置任务组的提交一并合入目标分支，合并回报后上游已冻结任务组会自动级联转为 done）\n", strings.Join(ids, " -> "))
			}
		}
		return fmt.Sprintf(
			"你是 MaesGate 2.0 托管的合并执行器会话（Stage 2 整组合入），负责将任务组 `%s`（%s）的唯一集成分支 `%s` 一次性合入目标分支 `%s`。\n\n"+
				"【合并上下文】\n"+
				"- Merge Task ID: `%s`\n"+
				"- 工作区路径: `%s`\n"+
				"- 源任务组集成分支: `%s` @ `%s`（已包含组内全部已完成子任务的渐进合入成果）\n"+
				"%s"+
				"- 目标分支: `%s`（ref: `%s`，目标分支当前基线: `%s`）\n"+
				"- Managed Git 仓库: `/git/%s.git`\n\n"+
				"【执行步骤】\n"+
				"1. 获取合并上下文与一次性 `merge_grant`：\n"+
				"   运行 `maesgate-agent git merge-context --hub local --merge-task %s`。\n"+
				"2. 从 Managed Git `/git/%s.git` 拉取唯一集成分支 `%s`，在工作区基于最新 `%s` 创建临时 worktree（`.worktrees/%s`），执行 `git merge --no-ff` 合入集成分支（若基线有前进导致冲突，请智能消解并保留全部改动）。\n"+
				"3. 运行完整项目测试（如 `cd core && go vet ./... && go test -race -count=1 ./...`）确认合并后零回归。\n"+
				"4. 推送与清理：\n"+
				"   - 使用 `merge_grant` 请求头（`X-Maesgate-Merge-Grant` 与 `X-Maesgate-Merge-Task-Id: %s`）将合并后的 `%s` 推送至 Managed Git `/git/%s.git` 的 `%s`；\n"+
				"   - 将工作区本地 `%s` 分支快进至该合并提交，并彻底清理临时 worktree（`.worktrees/%s`）。\n"+
				"5. 上报合并结果：\n"+
				"   运行 `maesgate-agent git merge-report --hub local --merge-task %s --status merged --commit <MERGE_COMMIT_SHA>`（冲突报 `--status conflict`，失败报 `--status failed`）。\n",
			group.GroupID, firstNonEmpty(group.Title, group.GroupID), groupBaseRef, shortBase,
			mergeTask.MergeTaskID,
			group.RepoPath,
			groupBaseRef, mergeTask.HeadCommit,
			chainNote,
			shortBase, mergeTask.TargetBaseBranch, firstNonEmpty(mergeTask.ExpectedBaseTip, mergeTask.TaskBaseCommit),
			repoID,
			mergeTask.MergeTaskID,
			repoID, groupBaseRef, shortBase, mergeTask.MergeTaskID,
			mergeTask.MergeTaskID, shortBase, repoID, mergeTask.TargetBaseBranch,
			shortBase, mergeTask.MergeTaskID,
			mergeTask.MergeTaskID,
		)
	}

	// 兜底兼容：历史未建立集成分支的任务组按多分支顺序合入
	var branchLines []string
	for i, b := range branches {
		line := fmt.Sprintf("  %d. %s（%s）— 分支 `%s`", i+1, b.TaskID, firstNonEmpty(b.Title, b.TaskID), b.BranchRef)
		if b.HeadCommit != "" {
			line += fmt.Sprintf(" @ `%s`", b.HeadCommit)
		}
		branchLines = append(branchLines, line)
	}
	if len(branchLines) == 0 {
		branchLines = append(branchLines, fmt.Sprintf("  1. %s — 分支 `%s`", mergeTask.SourceTaskID, mergeTask.SourceTaskBranch))
	}
	return fmt.Sprintf(
		"你是 MaesGate 2.0 托管的合并执行器会话，负责将任务组 %s（%s）的全部已完成子任务合入目标分支 `%s`。\n\n"+
			"【合并上下文】\n"+
			"- Merge Task ID: `%s`\n"+
			"- 工作区路径: `%s`\n"+
			"- 目标分支: `%s`（ref: `%s`，任务组起始基线: `%s`）\n"+
			"- Managed Git 仓库: `/git/%s.git`\n"+
			"- 待合入子任务分支（按依赖顺序，共 %d 条）：\n%s\n\n"+
			"【执行步骤】\n"+
			"1. 获取合并上下文与一次性 `merge_grant`：\n"+
			"   运行 `maesgate-agent git merge-context --hub local --merge-task %s`（读取返回的 `merge_grant`、`git_url_path`、`push_headers` 与 `source_tasks`）。\n"+
			"2. 从 Managed Git 拉取上述全部任务分支，在工作区内新建临时隔离 worktree（例如 `.worktrees/%s` 基于 `%s`），按顺序逐一 `git merge --no-ff` 合入全部子任务分支；如遇冲突请结合各任务意图智能消解，确保不丢失任何子任务改动。\n"+
			"3. 合入完成后运行项目测试（如 `cd core && go test -race -count=1 ./...`）验证合并后整体编译与测试全部通过。\n"+
			"4. 推送合并结果：\n"+
			"   - 使用 `merge_grant` 请求头（`X-Maesgate-Merge-Grant` 与 `X-Maesgate-Merge-Task-Id: %s`）将合并后的 `%s` 推送至 Managed Git `/git/%s.git` 的 `%s`；\n"+
			"   - 将工作区本地 `%s` 分支快进到该合并提交，并清理临时 worktree（`git worktree remove` + 清理 `.worktrees/%s`）。\n"+
			"5. 上报合并结果：\n"+
			"   运行 `maesgate-agent git merge-report --hub local --merge-task %s --status merged --commit <MERGE_COMMIT_SHA>`（若无法消解冲突上报 `--status conflict`，失败上报 `--status failed`）。\n",
		group.GroupID, firstNonEmpty(group.Title, group.GroupID), shortBase,
		mergeTask.MergeTaskID,
		group.RepoPath,
		shortBase, mergeTask.TargetBaseBranch, mergeTask.TaskBaseCommit,
		repoID,
		len(branchLines), strings.Join(branchLines, "\n"),
		mergeTask.MergeTaskID,
		mergeTask.MergeTaskID, shortBase,
		mergeTask.MergeTaskID, shortBase, repoID, mergeTask.TargetBaseBranch,
		shortBase, mergeTask.MergeTaskID,
		mergeTask.MergeTaskID,
	)
}

// handleMergeTaskContext 返回执行器智能体所需的完整合并上下文与一次性 merge_grant。
func (s *Server) handleMergeTaskContext(w http.ResponseWriter, r *http.Request) {
	_, node, err := s.authenticateNodeRequest(r)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if node.Role != RoleExecutor {
		writeError(w, http.StatusForbidden, "forbidden", "merge context is only available to executor identities")
		return
	}
	mergeTaskID := strings.TrimSpace(r.PathValue("mergeTaskID"))
	ctx := r.Context()
	mergeTask, err := s.store.GetMergeTask(ctx, mergeTaskID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if !nodeExecutorIDMatches(node, mergeTask.ExecutorID) {
		writeError(w, http.StatusForbidden, "forbidden", "merge task is bound to a different executor")
		return
	}
	if mergeTaskClosed(mergeTask.Status) {
		writeError(w, http.StatusConflict, "merge_task_closed", "merge task is already "+mergeTask.Status)
		return
	}
	if mergeTask.Status == "pushing" {
		writeError(w, http.StatusConflict, "merge_task_pushing", "merge task is already pushing; merge_grant cannot be refreshed")
		return
	}
	repoID := managedRepoID(mergeTask.ProjectID, mergeTask.GroupID)
	currentBaseTip := strings.TrimSpace(mergeTask.ExpectedBaseTip)
	if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, mergeTask.TargetBaseBranch); tipErr == nil {
		currentBaseTip = tip
	}
	currentHeadTip := strings.TrimSpace(mergeTask.HeadCommit)
	if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, mergeTask.SourceTaskBranch); tipErr == nil {
		currentHeadTip = tip
	}
	grant, err := s.authSvc.IssueMergeGrant(ctx, mergeTaskID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	previousStatus := mergeTask.Status
	if previousStatus == "queued" {
		_ = s.updateMergeTaskStatus(ctx, mergeTaskID, "dispatched", "")
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_dispatched", map[string]any{
			"merge_task_id": mergeTaskID,
			"status":        "dispatched",
		}, "executor")
		s.publishNewEvents(ctx)
	}
	gitURLPath := "/git/" + repoID + ".git"
	sourceTasks := s.collectGroupMergeBranches(ctx, mergeTask.GroupID, repoID, nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"merge_task":          mergeTask,
		"merge_task_id":       mergeTaskID,
		"group_id":            mergeTask.GroupID,
		"source_task_id":      mergeTask.SourceTaskID,
		"source_tasks":        sourceTasks,
		"repo_id":             repoID,
		"folder_name":         mergeTask.FolderName,
		"workspace_id":        mergeTask.WorkspaceID,
		"project_id":          mergeTask.ProjectID,
		"source_task_branch":  mergeTask.SourceTaskBranch,
		"target_base_branch":  mergeTask.TargetBaseBranch,
		"task_base_commit":    mergeTask.TaskBaseCommit,
		"expected_base_tip":   mergeTask.ExpectedBaseTip,
		"current_base_tip":    currentBaseTip,
		"head_commit":         mergeTask.HeadCommit,
		"current_head_tip":    currentHeadTip,
		"requirement_summary": mergeTask.RequirementSummary,
		"change_summary":      mergeTask.ChangeSummary,
		"executor_id":         mergeTask.ExecutorID,
		"merge_grant":         grant,
		"git_url_path":        gitURLPath,
		"push_headers": map[string]string{
			mergeGrantHeader: grant,
			mergeTaskHeader:  mergeTaskID,
		},
		"status": "dispatched",
	})
}

// mergeReportRequest 是执行器回报合并结果的请求体。
type mergeReportRequest struct {
	Status        string   `json:"status"`
	MergeCommit   string   `json:"merge_commit"`
	Commit        string   `json:"commit"`
	MergeGrant    string   `json:"merge_grant"`
	ConflictFiles []string `json:"conflict_files"`
	Error         string   `json:"error"`
	Message       string   `json:"message"`
}

// handleMergeTaskReport 消费 merge_grant、校验合并血缘并推进任务/合并任务状态。
func (s *Server) handleMergeTaskReport(w http.ResponseWriter, r *http.Request) {
	_, node, err := s.authenticateNodeRequest(r)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if node.Role != RoleExecutor {
		writeError(w, http.StatusForbidden, "forbidden", "merge report is only available to executor identities")
		return
	}
	mergeTaskID := strings.TrimSpace(r.PathValue("mergeTaskID"))
	var req mergeReportRequest
	if !s.readBody(w, r, &req) {
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	switch status {
	case "merged", "conflict", "failed":
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "status must be merged, conflict or failed")
		return
	}
	mergeCommit := strings.TrimSpace(req.MergeCommit)
	if mergeCommit == "" {
		mergeCommit = strings.TrimSpace(req.Commit)
	}
	if status == "merged" && mergeCommit == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "merge_commit is required when status=merged")
		return
	}
	ctx := r.Context()
	mergeTask, err := s.store.GetMergeTask(ctx, mergeTaskID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if !nodeExecutorIDMatches(node, mergeTask.ExecutorID) {
		writeError(w, http.StatusForbidden, "forbidden", "merge task is bound to a different executor")
		return
	}
	if mergeTaskClosed(mergeTask.Status) {
		writeError(w, http.StatusConflict, "merge_task_closed", "merge task is already "+mergeTask.Status)
		return
	}
	grant := strings.TrimSpace(req.MergeGrant)
	if grant == "" {
		grant = strings.TrimSpace(r.Header.Get(mergeGrantHeader))
	}
	if grant == "" {
		grant = strings.TrimSpace(r.URL.Query().Get("merge_grant"))
	}
	consumed, err := s.authSvc.ConsumeMergeGrant(ctx, mergeTaskID, grant)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if !consumed {
		// 合并推送路径上的 Go hook 已按任务契约消费过同一授权时，允许完成回报；
		// 其余情况一律视为无效或重放。
		hookConsumed := mergeTask.MergeGrantHash == "" && mergeTask.Status == "pushing"
		if !hookConsumed {
			writeError(w, http.StatusConflict, "invalid_merge_grant", "merge grant is missing, invalid or already consumed")
			return
		}
	}
	switch status {
	case "merged":
		repoID := managedRepoID(mergeTask.ProjectID, mergeTask.GroupID)
		reason := s.validateMergeLineage(ctx, repoID, mergeTask, mergeCommit)
		if reason != "" {
			_ = s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "failed", "", "[]", reason)
			_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_failed", map[string]any{
				"merge_task_id": mergeTaskID,
				"error":         reason,
			}, "executor")
			s.publishNewEvents(ctx)
			s.revertMergingTask(ctx, mergeTask.SourceTaskID, reason)
			writeError(w, http.StatusConflict, "merge_lineage_invalid", reason)
			return
		}
		task, taskErr := s.engine.GetTask(ctx, mergeTask.SourceTaskID)
		if taskErr != nil {
			s.writeErr(w, taskErr)
			return
		}
		taskStatus := string(task.Status)
		completedStage1 := false
		groupDoneAfterStage1 := false
		if task.Status == model.StatusDone {
			// 任务组级合并（pending_merge → done）会产生新的合入提交，放行已 done 源任务的合并回报。
			grp, grpErr := s.engine.GetGroup(ctx, mergeTask.GroupID)
			if grpErr == nil && grp != nil && grp.Status == model.GroupPendingMerge {
				// 允许继续完成组级合并。
			} else if strings.TrimSpace(task.MergeCommit) != mergeCommit {
				writeError(w, http.StatusConflict, "task_already_done", "source task is already done with a different merge commit")
				return
			}
		} else {
			completed, unlocked, groupDone, _, completeErr := s.engine.CompleteTask(ctx, task.TaskID, mergeCommit)
			if completeErr != nil {
				_ = s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "failed", "", "[]", completeErr.Error())
				_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_failed", map[string]any{
					"merge_task_id": mergeTaskID,
					"error":         completeErr.Error(),
				}, "executor")
				s.publishNewEvents(ctx)
				s.revertMergingTask(ctx, mergeTask.SourceTaskID, completeErr.Error())
				s.writeErr(w, completeErr)
				return
			}
			taskStatus = string(completed.Status)
			completedStage1 = true
			groupDoneAfterStage1 = groupDone
			// Stage 1 完成后：若任务组为 auto 派发模式，自动派发刚解锁的下游子任务（基于最新任务组集成分支）。
			if grp, grpErr := s.engine.GetGroup(ctx, mergeTask.GroupID); grpErr == nil && grp != nil && grp.DispatchMode == model.DispatchAuto {
				for _, downstream := range unlocked {
					if s.groupRecoveryBlocked(ctx, grp.GroupID) != nil {
						continue
					}
					if launched, _, dispErr := s.ensureDispatchedWorktree(ctx, grp, downstream.TaskID); dispErr == nil && launched != nil {
						s.launchTask(ctx, grp, launched)
					}
				}
			}
		}
		if completedStage1 {
			var stageGroup *model.Group
			if grp, grpErr := s.engine.GetGroup(ctx, mergeTask.GroupID); grpErr == nil {
				stageGroup = grp
			}
			if stageGroup != nil {
				s.notifyManualGateReadyAfterUpstream(ctx, stageGroup, mergeTask.SourceTaskID)
				if groupDoneAfterStage1 && stageGroup.Status == model.GroupPendingMerge {
					s.notifyEvent(ctx, notify.EventGroupDone, mergeTask.GroupID, "", "任务组待合并", "全部子任务已终验通过，任务组已进入「待合并」状态，请在控制台任务组卡片或详情页点击「合并任务组」下发执行器合入目标分支")
				}
			}
			s.notifyEvent(ctx, notify.EventTaskDone, mergeTask.GroupID, mergeTask.SourceTaskID, "任务终验通过", firstNonEmpty(task.Title, task.TaskID))
		}
		if err := s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "merged", mergeCommit, "[]", ""); err != nil {
			s.writeClusterErr(w, err)
			return
		}
		// 仅 Stage 2（组集成分支合入最终目标分支如 refs/heads/main）完成后才将任务组从 pending_merge 推进为 done；
		// Stage 1（子任务渐进合入 refs/heads/maesgate/<group>/base）完成后任务组必须停留在 pending_merge 等待显式整组合并。
		targetRef := normalizeBranchRef(mergeTask.TargetBaseBranch)
		groupIntegrationRef := normalizeBranchRef(mgit.GroupBaseRef(mergeTask.GroupID))
		if targetRef != "" && targetRef != groupIntegrationRef {
			if grp, grpErr := s.engine.GetGroup(ctx, mergeTask.GroupID); grpErr == nil && grp != nil && grp.Status == model.GroupPendingMerge {
				if _, _, cgErr := s.engine.CompleteGroupMerge(ctx, mergeTask.GroupID, mergeCommit); cgErr != nil {
					s.logger.Printf("complete group merge %s: %v", mergeTask.GroupID, cgErr)
				}
			}
		}
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_merged", map[string]any{
			"merge_task_id": mergeTaskID,
			"merge_commit":  mergeCommit,
			"status":        "merged",
		}, "executor")
		s.publishNewEvents(ctx)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"merge_task_id":  mergeTaskID,
			"source_task_id": mergeTask.SourceTaskID,
			"status":         "merged",
			"merge_commit":   mergeCommit,
			"task_status":    taskStatus,
		})
	case "conflict":
		files := req.ConflictFiles
		if files == nil {
			files = []string{}
		}
		raw, err := json.Marshal(files)
		if err != nil {
			s.writeClusterErr(w, err)
			return
		}
		message := strings.TrimSpace(req.Error)
		if message == "" {
			message = strings.TrimSpace(req.Message)
		}
		if message == "" {
			message = "merge conflict reported"
		}
		if err := s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "conflict", "", string(raw), message); err != nil {
			s.writeClusterErr(w, err)
			return
		}
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_conflict", map[string]any{
			"merge_task_id":  mergeTaskID,
			"conflict_files": files,
			"error":          message,
		}, "executor")
		s.publishNewEvents(ctx)
		s.revertMergingTask(ctx, mergeTask.SourceTaskID, message)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"merge_task_id":  mergeTaskID,
			"source_task_id": mergeTask.SourceTaskID,
			"status":         "conflict",
			"conflict_files": files,
		})
	case "failed":
		message := strings.TrimSpace(req.Error)
		if message == "" {
			message = strings.TrimSpace(req.Message)
		}
		if message == "" {
			message = "merge failed"
		}
		if err := s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "failed", "", "[]", message); err != nil {
			s.writeClusterErr(w, err)
			return
		}
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_failed", map[string]any{
			"merge_task_id": mergeTaskID,
			"error":         message,
		}, "executor")
		s.publishNewEvents(ctx)
		s.revertMergingTask(ctx, mergeTask.SourceTaskID, message)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"merge_task_id":  mergeTaskID,
			"source_task_id": mergeTask.SourceTaskID,
			"status":         "failed",
			"error":          message,
		})
	}
}

// validateMergeLineage 校验合并提交存在且同时包含任务启动基线与任务头提交。
func (s *Server) validateMergeLineage(ctx context.Context, repoID string, mergeTask db.MergeTask, mergeCommit string) string {
	if repoID == "" {
		return "merge task has no managed repository id"
	}
	exists, err := s.mgitStore.CommitExists(ctx, repoID, mergeCommit)
	if err != nil {
		return "check merge commit: " + err.Error()
	}
	if !exists {
		return "merge commit " + mergeCommit + " does not exist in managed repository " + repoID
	}
	targetRef := normalizeBranchRef(mergeTask.TargetBaseBranch)
	if targetRef == "" {
		targetRef = normalizeBranchRef(mgit.GroupBaseRef(mergeTask.GroupID))
	}
	currentTip, tipErr := s.mgitStore.BranchTip(ctx, repoID, targetRef)
	if tipErr != nil {
		return "resolve current base tip: " + tipErr.Error()
	}
	if !strings.EqualFold(strings.TrimSpace(currentTip), strings.TrimSpace(mergeCommit)) {
		return "merge commit " + mergeCommit + " does not match current base tip " + currentTip + " of " + targetRef
	}
	baseTip := strings.TrimSpace(mergeTask.ExpectedBaseTip)
	if baseTip == "" {
		baseTip = strings.TrimSpace(mergeTask.TaskBaseCommit)
	}
	// 优先使用源分支当前 tip，避免创建合并任务后源分支前进导致漏合新提交。
	headTip := ""
	if tip, err := s.mgitStore.BranchTip(ctx, repoID, mergeTask.SourceTaskBranch); err == nil {
		headTip = strings.TrimSpace(tip)
	}
	if headTip == "" {
		headTip = strings.TrimSpace(mergeTask.HeadCommit)
	}
	if baseTip == "" || headTip == "" {
		return "merge task is missing base or head lineage"
	}
	baseOK, err := s.mgitStore.IsAncestor(ctx, repoID, baseTip, mergeCommit)
	if err != nil {
		return "check base lineage: " + err.Error()
	}
	if !baseOK {
		return "merge commit " + mergeCommit + " does not descend from base tip " + baseTip
	}
	headOK, err := s.mgitStore.IsAncestor(ctx, repoID, headTip, mergeCommit)
	if err != nil {
		return "check head lineage: " + err.Error()
	}
	if !headOK {
		return "merge commit " + mergeCommit + " does not contain task head " + headTip
	}
	return ""
}

// handleDeleteTaskBranch 删除 Managed Git 中已留档的任务分支 ref。
func (s *Server) handleDeleteTaskBranch(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	taskID := strings.TrimSpace(r.PathValue("taskID"))
	if groupID == "" || taskID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "group_id and task_id are required")
		return
	}
	ctx := r.Context()
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if group.Status == model.GroupFrozen {
		s.writeErr(w, groupFrozenErr(group))
		return
	}
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if task.GroupID != group.GroupID {
		writeError(w, http.StatusNotFound, "not_found", "task does not belong to this group")
		return
	}
	query := r.URL.Query()
	repoID := managedRepoID("", group.GroupID)
	if rawProject := strings.TrimSpace(query.Get("project_id")); rawProject != "" && managedRepoID(rawProject, group.GroupID) != repoID {
		writeError(w, http.StatusBadRequest, "bad_request", "project_id does not match managed repository")
		return
	}
	if rawRepo := strings.TrimSpace(query.Get("repo_id")); rawRepo != "" && rawRepo != repoID {
		writeError(w, http.StatusBadRequest, "bad_request", "repo_id does not match managed repository")
		return
	}
	ref := mgit.TaskBranchRef(groupID, taskID)
	if err := s.mgitStore.DeleteBranchRef(ctx, repoID, ref); err != nil {
		switch {
		case errors.Is(err, mgit.ErrRepoNotFound):
			writeError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, mgit.ErrRefNotAllowed), errors.Is(err, mgit.ErrInvalidRef), errors.Is(err, mgit.ErrInvalidRepoID):
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		default:
			s.logger.Printf("delete managed branch %s/%s: %v", repoID, ref, err)
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		}
		return
	}
	_ = s.appendClusterEvent(ctx, groupID, taskID, "task_branch_deleted", map[string]any{
		"repo_id":  repoID,
		"task_id":  taskID,
		"ref":      ref,
		"archived": true,
	}, "architect")
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"group_id": groupID,
		"task_id":  taskID,
		"repo_id":  repoID,
		"ref":      ref,
		"deleted":  true,
	})
}
