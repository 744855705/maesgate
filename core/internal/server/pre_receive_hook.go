package server

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	clusterauth "github.com/744855705/maesgate/core/internal/auth"
	"github.com/744855705/maesgate/core/internal/daemon"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// PreReceiveHookOptions 是 Go pre-receive hook 的运行参数。
type PreReceiveHookOptions struct {
	HomeDir string
	Stdin   io.Reader
	Getenv  func(string) string
}

type pendingHookCredential struct {
	credentialID string
	ref          string
	newSHA       string
}

// RunPreReceiveHook 实现 `maesgate git hook pre-receive` 的全部 ACL 逻辑：
//   - 默认无 v3 标记时走 v2 规则（任务分支归属 + merge_grant 保护 base），保持旧行为 100% 兼容；
//   - 检测到 v3 Ref（group/merged/wave/repair）或 MAESGATE_GIT_CREDENTIAL_ID / MAESGATE_GIT_V3_MODE=1 /
//     architect 角色节点时，走 v3 全 Ref 权限矩阵 + 一次性审批凭据校验/幂等消费 + 服务端 diff 重算硬校验。
func RunPreReceiveHook(ctx context.Context, opts PreReceiveHookOptions) error {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		home = strings.TrimSpace(getenv("MAESGATE_HOME"))
	}
	if home == "" {
		home = daemon.HomeDir()
	}
	dbStore, err := db.Open(filepath.Join(home, "maesgate.db"))
	if err != nil {
		return fmt.Errorf("open maesgate database: %w", err)
	}
	defer func() { _ = dbStore.Close() }()
	gitStore, err := mgit.NewStore(filepath.Join(home, "git", "repos"))
	if err != nil {
		return err
	}
	authSvc := clusterauth.NewService(dbStore)
	repoID := hookRepoID(getenv)
	role := strings.TrimSpace(getenv(mgit.EnvRole))
	groupID := strings.TrimSpace(getenv(mgit.EnvGroupID))
	taskID := strings.TrimSpace(getenv(mgit.EnvTaskID))
	nodeID := strings.TrimSpace(getenv(mgit.EnvNodeID))
	agentID := strings.TrimSpace(getenv(EnvGitAgentID))
	grant := strings.TrimSpace(getenv(EnvMergeGrant))
	mergeTaskID := strings.TrimSpace(getenv(EnvMergeTaskID))

	credentialID := strings.TrimSpace(getenv(EnvGitCredentialID))
	v3SessionID := strings.TrimSpace(getenv(EnvGitSessionID))
	leaseEpochRaw := strings.TrimSpace(getenv(EnvGitLeaseEpoch))
	v3Mode := strings.TrimSpace(getenv(EnvGitV3Mode))
	leaseEpochExplicit := leaseEpochRaw != ""
	var leaseEpoch int64
	if leaseEpochExplicit {
		leaseEpoch, err = strconv.ParseInt(leaseEpochRaw, 10, 64)
		if err != nil || leaseEpoch < 0 {
			return fmt.Errorf("%w: invalid MAESGATE_GIT_LEASE_EPOCH %q", mgit.ErrCredentialInvalid, leaseEpochRaw)
		}
	}
	v3EnvEnabled := credentialID != "" || v3Mode == "1" || strings.EqualFold(v3Mode, "true") || role == "architect"

	v3Evaluator := &v3PreReceiveEvaluator{
		ctx:                ctx,
		dbStore:            dbStore,
		gitStore:           gitStore,
		repoID:             repoID,
		role:               role,
		nodeID:             nodeID,
		agentID:            agentID,
		credentialID:       credentialID,
		sessionID:          v3SessionID,
		leaseEpoch:         leaseEpoch,
		leaseEpochExplicit: leaseEpochExplicit,
	}

	type pendingGrant struct {
		mergeTaskID string
		grant       string
	}
	grantsToConsume := make([]pendingGrant, 0, 1)
	seenTasks := make(map[string]struct{})
	credsToConsume := make([]pendingHookCredential, 0, 1)
	seenCreds := make(map[string]struct{})

	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lines := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return fmt.Errorf("malformed pre-receive line %q", line)
		}
		lines++
		oldSHA, newSHA, ref := fields[0], fields[1], fields[2]

		kind := mgit.ClassifyManagedRef(ref)
		lineIsV3 := v3EnvEnabled || kind == mgit.RefKindGroup || kind == mgit.RefKindMerged ||
			kind == mgit.RefKindWave || kind == mgit.RefKindRepair
		if lineIsV3 {
			pending, err := v3Evaluator.evaluateLine(ref, oldSHA, newSHA)
			if err != nil {
				return err
			}
			if pending.credentialID != "" {
				key := pending.credentialID + "\x00" + pending.ref + "\x00" + pending.newSHA
				if _, dup := seenCreds[key]; !dup {
					seenCreds[key] = struct{}{}
					credsToConsume = append(credsToConsume, pending)
				}
			}
			continue
		}

		input := mgit.RefUpdateInput{
			Ref:     ref,
			OldSHA:  oldSHA,
			NewSHA:  newSHA,
			GroupID: groupID,
			TaskID:  taskID,
			Role:    role,
		}
		if refGroup, _, isTask := mgit.ParseTaskRef(ref); isTask {
			expectedRepoID := managedRepoID("", refGroup)
			if repoID == "" || repoID != expectedRepoID {
				return fmt.Errorf("task ref %s belongs to repository %s, not push repository %s", ref, expectedRepoID, repoID)
			}
		} else {
			if _, isBase := mgit.ParseBaseRef(ref); isBase && repoID == "" {
				return fmt.Errorf("missing repository id for protected base ref %s", ref)
			}
			if grant != "" && mergeTaskID != "" {
				if repoID == "" {
					return fmt.Errorf("missing repository id for merge grant ref %s", ref)
				}
				mergeTask, err := dbStore.GetMergeTask(ctx, mergeTaskID)
				if err != nil {
					return fmt.Errorf("merge grant task %s: %w", mergeTaskID, err)
				}
				if mergeTaskClosed(mergeTask.Status) {
					return fmt.Errorf("merge task %s is already %s", mergeTaskID, mergeTask.Status)
				}
				mergeRepoID := managedRepoID(mergeTask.ProjectID, mergeTask.GroupID)
				if mergeRepoID != repoID {
					return fmt.Errorf("merge task %s repository %s does not match push repository %s", mergeTaskID, mergeRepoID, repoID)
				}
				if !nodeExecutorIDMatches(db.AgentNode{NodeID: nodeID, AgentID: agentID}, mergeTask.ExecutorID) {
					return fmt.Errorf("merge task %s is bound to executor %s, not pushing node %s", mergeTaskID, mergeTask.ExecutorID, firstNonEmpty(agentID, nodeID))
				}
				targetRef := normalizeBranchRef(mergeTask.TargetBaseBranch)
				if targetRef == "" {
					targetRef = normalizeBranchRef(mgit.GroupBaseRef(mergeTask.GroupID))
				}
				if targetRef != ref {
					return fmt.Errorf("merge task %s target branch %s does not match pushed ref %s", mergeTaskID, targetRef, ref)
				}
				input.MergeGrantValid = true
				input.MergeGrantGroup = mergeTask.GroupID
				input.MergeGrantRef = targetRef
				expectedBaseTip := firstNonEmpty(strings.TrimSpace(mergeTask.ExpectedBaseTip), strings.TrimSpace(mergeTask.TaskBaseCommit))
				headCommit := strings.TrimSpace(mergeTask.HeadCommit)
				if expectedBaseTip == "" || headCommit == "" {
					return fmt.Errorf("merge task %s is missing expected base tip or head commit lineage", mergeTaskID)
				}
				input.ExpectedBaseTip = expectedBaseTip
				input.HeadCommit = headCommit
				if _, seen := seenTasks[mergeTaskID]; !seen {
					seenTasks[mergeTaskID] = struct{}{}
					grantsToConsume = append(grantsToConsume, pendingGrant{mergeTaskID: mergeTaskID, grant: grant})
				}
			}
		}
		if err := gitStore.EvaluateRefUpdate(ctx, repoID, input); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read pre-receive input: %w", err)
	}
	if lines == 0 {
		return nil
	}
	for _, pending := range credsToConsume {
		if _, err := dbStore.ConsumeApprovalCredential(ctx, pending.credentialID, pending.ref, pending.newSHA); err != nil {
			return fmt.Errorf("%w: consume credential for %s: %v", mgit.ErrCredentialInvalid, pending.ref, err)
		}
	}
	for _, pending := range grantsToConsume {
		ok, err := authSvc.ConsumeMergeGrant(ctx, pending.mergeTaskID, pending.grant)
		if err != nil {
			return fmt.Errorf("consume merge grant for %s: %w", pending.mergeTaskID, err)
		}
		if !ok {
			return fmt.Errorf("merge grant for %s is invalid or already consumed", pending.mergeTaskID)
		}
		if _, err := dbStore.DB().ExecContext(ctx,
			`UPDATE merge_tasks SET status = 'pushing', updated_at = ?
			 WHERE merge_task_id = ? AND status NOT IN ('merged','conflict','failed','cancelled')`,
			model.Now(), pending.mergeTaskID); err != nil {
			return fmt.Errorf("mark merge task %s pushing: %w", pending.mergeTaskID, err)
		}
	}
	return nil
}

// v3PreReceiveEvaluator 承担 v3 路径的 DB 凭据校验与 diff 矩阵评估，
// 凭据实际消费延迟到全部 ref 行校验通过之后统一执行。
type v3PreReceiveEvaluator struct {
	ctx                context.Context
	dbStore            *db.Store
	gitStore           *mgit.Store
	repoID             string
	role               string
	nodeID             string
	agentID            string
	credentialID       string
	sessionID          string
	leaseEpoch         int64
	leaseEpochExplicit bool
}

func (e *v3PreReceiveEvaluator) evaluateLine(ref, oldSHA, newSHA string) (pendingHookCredential, error) {
	if e.repoID == "" {
		return pendingHookCredential{}, fmt.Errorf("missing repository id for v3 ref %s", ref)
	}
	kind := mgit.ClassifyManagedRef(ref)
	v3in := mgit.V3RefUpdateInput{
		Ref:        ref,
		OldSHA:     oldSHA,
		NewSHA:     newSHA,
		Role:       e.role,
		NodeID:     e.nodeID,
		AgentID:    e.agentID,
		ExecutorID: e.agentID,
		SessionID:  e.sessionID,
		LeaseEpoch: e.leaseEpoch,
	}

	var refGroup, refTask, refSID, waveID, waveBase string
	var refWaveNum, refAttempt int
	switch kind {
	case mgit.RefKindBase:
		refGroup, _ = mgit.ParseBaseRef(ref)
	case mgit.RefKindGroup:
		refGroup, _ = mgit.ParseGroupMainRef(ref)
	case mgit.RefKindMerged:
		refGroup, _ = mgit.ParseMergedRef(ref)
	case mgit.RefKindTask:
		refGroup, refTask, _ = mgit.ParseTaskRef(ref)
	case mgit.RefKindWave:
		refGroup, refSID, refWaveNum, _ = mgit.ParseWaveRef(ref)
	case mgit.RefKindRepair:
		refGroup, refSID, refAttempt, _ = mgit.ParseRepairRef(ref)
	}
	v3in.GroupID = refGroup
	if refGroup != "" {
		if tip, err := e.gitStore.ResolveRef(e.ctx, e.repoID, mgit.GroupBaseRef(refGroup)); err == nil {
			v3in.ExpectedBaseSHA = tip
		}
	}

	switch kind {
	case mgit.RefKindTask:
		taskScope, taskBase := e.loadV3TaskFacts(refGroup, refTask, &v3in)
		v3in.ApprovedScope = taskScope
		if taskBase != "" {
			v3in.ExpectedBaseSHA = taskBase
		}
	case mgit.RefKindWave:
		v3in.StageID = refSID
		v3in.WaveNumber = refWaveNum
		var waveExecutor string
		err := e.dbStore.DB().QueryRowContext(e.ctx,
			`SELECT wave_id, wave_executor, wave_base_sha FROM waves WHERE group_id = ? AND stage_id = ? AND wave_number = ?`,
			refGroup, refSID, refWaveNum).Scan(&waveID, &waveExecutor, &waveBase)
		if err == nil {
			v3in.WaveID = waveID
			v3in.WaveExecutor = waveExecutor
			if waveBase != "" {
				v3in.ExpectedBaseSHA = waveBase
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return pendingHookCredential{}, fmt.Errorf("query wave metadata for %s: %w", ref, err)
		}
		v3in.WaveApprovedScope = e.loadWaveApprovedScope(refGroup, refSID, refWaveNum)
	case mgit.RefKindRepair:
		v3in.StageID = refSID
		v3in.Attempt = refAttempt
		if st, err := e.dbStore.GetStage(e.ctx, refSID); err == nil && st != nil {
			v3in.StageBaseSHA = st.StageBaseSHA
			if v3in.ExpectedBaseSHA == "" {
				v3in.ExpectedBaseSHA = st.StageBaseSHA
			}
		}
	}

	var consumeCred pendingHookCredential
	if (kind == mgit.RefKindTask || kind == mgit.RefKindWave || kind == mgit.RefKindRepair) && e.credentialID != "" {
		cred, err := lookupHookCredential(e.ctx, e.dbStore, e.credentialID)
		if err != nil {
			return pendingHookCredential{}, fmt.Errorf("%w: %v", mgit.ErrCredentialInvalid, err)
		}
		checkEpoch := e.leaseEpoch
		if !e.leaseEpochExplicit {
			checkEpoch = cred.LeaseEpoch
		}
		if cred.ConsumedAt == "" {
			if _, err := e.dbStore.ValidateApprovalCredential(e.ctx, e.credentialID, e.sessionID, checkEpoch); err != nil {
				return pendingHookCredential{}, fmt.Errorf("%w: %v", mgit.ErrCredentialInvalid, err)
			}
		} else {
			// 已消费凭据：仅允许 (ref, new_sha) 完全一致的幂等重推，拒绝篡改与跨会话/跨 epoch 重放。
			if cred.ConsumedRef != ref || cred.ConsumedSHA != newSHA {
				return pendingHookCredential{}, fmt.Errorf("%w: %w: credential consumed for ref=%s sha=%s, got ref=%s sha=%s",
					mgit.ErrCredentialInvalid, db.ErrCredentialReplayMismatch, cred.ConsumedRef, cred.ConsumedSHA, ref, newSHA)
			}
			if e.sessionID != "" && cred.SessionID != e.sessionID {
				return pendingHookCredential{}, fmt.Errorf("%w: %w: consumed credential session mismatch", mgit.ErrCredentialInvalid, db.ErrCredentialSessionMismatch)
			}
			if e.leaseEpochExplicit && cred.LeaseEpoch != e.leaseEpoch {
				return pendingHookCredential{}, fmt.Errorf("%w: %w: consumed credential lease_epoch mismatch", mgit.ErrCredentialInvalid, db.ErrCredentialEpochMismatch)
			}
		}

		v3in.CredentialValid = true
		v3in.CredentialID = cred.CredentialID
		v3in.CredentialKind = string(cred.Kind)
		v3in.CredentialGroupID = cred.GroupID
		v3in.CredentialTaskID = cred.TaskID
		v3in.CredentialStageID = cred.StageID
		v3in.CredentialWaveID = cred.WaveID
		v3in.CredentialAttempt = cred.Attempt
		v3in.CredentialSessionID = cred.SessionID
		v3in.CredentialLeaseEpoch = cred.LeaseEpoch
		v3in.LeaseEpoch = checkEpoch
		if cred.ExpectedBaseSHA != "" {
			v3in.ExpectedBaseSHA = cred.ExpectedBaseSHA
		}

		switch kind {
		case mgit.RefKindTask:
			if len(v3in.ApprovedScope) == 0 {
				v3in.ApprovedScope = parseApprovedScopeFiles(cred.ApprovedScopeJSON)
			}
		case mgit.RefKindWave:
			if len(v3in.WaveApprovedScope) == 0 {
				v3in.WaveApprovedScope = parseApprovedScopeFiles(cred.ApprovedScopeJSON)
			}
		case mgit.RefKindRepair:
			if cred.Attempt != refAttempt {
				return pendingHookCredential{}, fmt.Errorf("%w: credential attempt %d does not match repair ref attempt %d", mgit.ErrCredentialInvalid, cred.Attempt, refAttempt)
			}
			v3in.ApprovedScope = parseApprovedScopeFiles(cred.ApprovedScopeJSON)
			if cred.TaskID != "" {
				if lease, err := e.dbStore.GetSessionLease(e.ctx, cred.TaskID); err == nil && lease != nil {
					v3in.AllowedExecutorID = lease.ExecutorID
				}
			}
		}
		consumeCred = pendingHookCredential{credentialID: e.credentialID, ref: ref, newSHA: newSHA}
	}

	if err := e.gitStore.EvaluateV3RefUpdate(e.ctx, e.repoID, v3in); err != nil {
		return pendingHookCredential{}, err
	}
	return consumeCred, nil
}

func (e *v3PreReceiveEvaluator) loadV3TaskFacts(refGroup, refTask string, v3in *mgit.V3RefUpdateInput) ([]string, string) {
	var taskGroup, executor, targetExecutor, assigneeRole, scopeJSON, baseSHA string
	err := e.dbStore.DB().QueryRowContext(e.ctx,
		`SELECT group_id, executor, target_executor, assignee_role, approved_scope_json, effective_base_commit FROM tasks WHERE task_id = ?`,
		refTask).Scan(&taskGroup, &executor, &targetExecutor, &assigneeRole, &scopeJSON, &baseSHA)
	if err == nil {
		v3in.TaskFound = true
		v3in.TaskExecutorID = executor
		v3in.TaskTargetExecutorID = targetExecutor
		if strings.TrimSpace(assigneeRole) == "" {
			assigneeRole = "executor"
		}
		v3in.TaskAssigneeRole = assigneeRole
		if taskGroup != "" {
			v3in.GroupID = taskGroup
		}
		var ownerArchitect string
		_ = e.dbStore.DB().QueryRowContext(e.ctx, `SELECT owner_architect FROM groups WHERE group_id = ?`, taskGroup).Scan(&ownerArchitect)
		v3in.TaskOwnerArchitect = ownerArchitect
		return parseApprovedScopeFiles(scopeJSON), strings.TrimSpace(baseSHA)
	}
	_ = refGroup
	return nil, ""
}

func (e *v3PreReceiveEvaluator) loadWaveApprovedScope(groupID, stageID string, waveNum int) []string {
	rows, err := e.dbStore.DB().QueryContext(e.ctx,
		`SELECT approved_scope_json FROM tasks WHERE group_id = ? AND stage_id = ? AND wave_number = ?`,
		groupID, stageID, waveNum)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	out := make([]string, 0, 16)
	seen := map[string]struct{}{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return out
		}
		for _, f := range parseApprovedScopeFiles(raw) {
			if _, ok := seen[f]; !ok {
				seen[f] = struct{}{}
				out = append(out, f)
			}
		}
	}
	return out
}

const hookCredentialColumns = `credential_id, kind, group_id, stage_id, wave_id, task_id, session_id, lease_epoch, expected_base_sha, approved_scope_json, attempt, nonce, expires_at, consumed_at, consumed_ref, consumed_sha, revoked_at, created_at`

func lookupHookCredential(ctx context.Context, dbStore *db.Store, idOrNonce string) (*model.ApprovalCredential, error) {
	var c model.ApprovalCredential
	err := dbStore.DB().QueryRowContext(ctx,
		`SELECT `+hookCredentialColumns+` FROM approval_credentials WHERE credential_id = ? OR nonce = ? ORDER BY CASE WHEN credential_id = ? THEN 0 ELSE 1 END LIMIT 1`,
		idOrNonce, idOrNonce, idOrNonce).Scan(&c.CredentialID, &c.Kind, &c.GroupID, &c.StageID, &c.WaveID, &c.TaskID, &c.SessionID,
		&c.LeaseEpoch, &c.ExpectedBaseSHA, &c.ApprovedScopeJSON, &c.Attempt, &c.Nonce, &c.ExpiresAt,
		&c.ConsumedAt, &c.ConsumedRef, &c.ConsumedSHA, &c.RevokedAt, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("approval credential %s not found", idOrNonce)
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// parseApprovedScopeFiles 同时兼容 ["a.go"] 字符串数组与 PlanSubmission
// 快照 {"files":[...], ...}（以及带 paths/allowed_files 字段的对象）。
func parseApprovedScopeFiles(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "[]" || s == "{}" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(s), &list); err == nil {
		return nonEmptyStrings(list)
	}
	var obj struct {
		Files        []string `json:"files"`
		Paths        []string `json:"paths"`
		AllowedFiles []string `json:"allowed_files"`
	}
	if err := json.Unmarshal([]byte(s), &obj); err == nil {
		out := nonEmptyStrings(obj.Files)
		out = append(out, nonEmptyStrings(obj.Paths)...)
		out = append(out, nonEmptyStrings(obj.AllowedFiles)...)
		return out
	}
	return nil
}

func nonEmptyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// hookRepoID 取服务端可信注入的 repo_id；手工调用时回退到 GIT_DIR 目录名。
func hookRepoID(getenv func(string) string) string {
	if value := strings.TrimSpace(getenv(EnvGitRepoID)); value != "" {
		return value
	}
	gitDir := strings.TrimSpace(getenv("GIT_DIR"))
	if gitDir == "" {
		return ""
	}
	abs, err := filepath.Abs(gitDir)
	if err != nil {
		return ""
	}
	base := filepath.Base(abs)
	if strings.HasSuffix(base, ".git") {
		return strings.TrimSuffix(base, ".git")
	}
	return ""
}
