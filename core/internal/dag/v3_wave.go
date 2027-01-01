package dag

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/model"
)

// v3_wave.go 实现纯角色 Wave（纯架构师单任务 Wave 与纯执行器单执行器 Wave）的编排与任务状态机。
// 所有方法遵循与 v3_engine.go 相同的事务与终态铁律：
//   - 单事务提交状态迁移 + AppendGroupEventTx，绝不嵌套 Store 事务；
//   - Group merged/abandoned/done、Stage/Wave done、Task done/cancelled 拒绝任何回写。

// V3PlanOverlap 描述同 Wave 待审任务之间 proposed_files 的重叠预警。
type V3PlanOverlap struct {
	File    string   `json:"file"`
	TaskIDs []string `json:"task_ids"`
}

// V3PlanResult 是 SubmitV3Plan 的结果（含交叉重叠预警与整 Wave 是否全部进入待审态）。
type V3PlanResult struct {
	Task      *model.Task     `json:"task"`
	Overlaps  []V3PlanOverlap `json:"overlaps,omitempty"`
	WaveReady bool            `json:"wave_ready"`
}

// V3BatchApprovalResult 是 Gate 1 批量审批结果。
type V3BatchApprovalResult struct {
	Wave          *model.Wave       `json:"wave"`
	ApprovedTasks []*model.Task     `json:"approved_tasks"`
	Credentials   map[string]string `json:"credentials"`
}

// V3TaskStartResult 是进入 in_progress（含纯架构师 begin / 执行器 start-execution）后的任务、租约与凭据快照。
type V3TaskStartResult struct {
	Task       *model.Task               `json:"task"`
	Lease      *model.SessionLease       `json:"lease"`
	Credential *model.ApprovalCredential `json:"credential"`
}

// V3WaveConflictResult 是 MarkV3WaveConflict 的结果；连败 2 次时 Escalated=true 且不发新凭据。
type V3WaveConflictResult struct {
	Wave               *model.Wave               `json:"wave"`
	ConflictAttempts   int                       `json:"conflict_attempts"`
	Escalated          bool                      `json:"escalated"`
	ConflictApprovalID string                    `json:"conflict_approval_id,omitempty"`
	Credential         *model.ApprovalCredential `json:"credential,omitempty"`
}

// V3ReworkInput 描述 request-rework 入参。ProposedFiles 为 nil 表示范围不变；非 nil 且与原范围不同（或 ExpandScope=true）视为扩范围。
type V3ReworkInput struct {
	Reason        string   `json:"reason"`
	ProposedFiles []string `json:"proposed_files,omitempty"`
	Commands      []string `json:"commands,omitempty"`
	ExpandScope   bool     `json:"expand_scope,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
}

// V3ReworkResult 是 request-rework 的结果；InvalidatedWaveRef 供 server 层触发 Git InvalidateWaveRef。
type V3ReworkResult struct {
	Task               *model.Task               `json:"task"`
	Wave               *model.Wave               `json:"wave"`
	Escalated          bool                      `json:"escalated"`
	ScopeExpanded      bool                      `json:"scope_expanded"`
	NewApprovalID      string                    `json:"new_approval_id,omitempty"`
	Credential         *model.ApprovalCredential `json:"credential,omitempty"`
	InvalidatedWaveRef string                    `json:"invalidated_wave_ref"`
}

// V3ResolveEscalationInput 是 resolve-escalation 入参，Action 支持 retry / takeover / skip。
type V3ResolveEscalationInput struct {
	Action         string `json:"action"`
	TaskID         string `json:"task_id,omitempty"`
	Reason         string `json:"reason,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	OwnerArchitect string `json:"owner_architect,omitempty"`
}

// V3WaveCommit 是剩余待重合任务的已验证提交 SHA。
type V3WaveCommit struct {
	TaskID          string `json:"task_id"`
	VerifiedHeadSHA string `json:"verified_task_head_sha"`
}

// V3EscalationResult 是 resolve-escalation 的结构化裁决结果。
type V3EscalationResult struct {
	Wave                   *model.Wave    `json:"wave"`
	Action                 string         `json:"action"`
	ConflictApprovalID     string         `json:"conflict_approval_id,omitempty"`
	TakeoverWaveID         string         `json:"takeover_wave_id,omitempty"`
	TakeoverTaskID         string         `json:"takeover_task_id,omitempty"`
	CancelledTaskIDs       []string       `json:"cancelled_task_ids,omitempty"`
	DownstreamCancelledIDs []string       `json:"downstream_cancelled_ids,omitempty"`
	RemainingCommits       []V3WaveCommit `json:"remaining_commits,omitempty"`
	WaveBaseSHA            string         `json:"wave_base_sha,omitempty"`
}

func v3eFutureTime(seconds int) string {
	return time.Now().UTC().Add(time.Duration(seconds) * time.Second).Format(time.RFC3339Nano)
}

func (e *Engine) v3eReadTaskRO(ctx context.Context, taskID string) (*model.Task, error) {
	var out *model.Task
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		t, err := v3eGetTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out = t
		return nil
	})
	return out, err
}

func (e *Engine) v3eReadWaveRO(ctx context.Context, waveID string) (*model.Wave, error) {
	if waveID == "" {
		return nil, fmt.Errorf("%w: empty wave_id", model.ErrInvalidTransition)
	}
	var out *model.Wave
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		w, err := v3eGetWaveTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		out = w
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------------------
// 纯架构师单任务 Wave
// ---------------------------------------------------------------------------

// ArchitectBeginTask 纯架构师任务 ready→in_progress，同时轮换签发单活租约与绑定 (session_id, lease_epoch) 的 plan_approval 凭据，
// 使架构师本人推 task/<tid> 具备与执行器同等的一次性凭据防重放保护。
func (e *Engine) ArchitectBeginTask(ctx context.Context, taskID, sessionID string, leaseTTLSec ...int64) (*V3TaskStartResult, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("%w: architect-begin requires non-empty session_id", model.ErrInvalidTransition)
	}
	var out *V3TaskStartResult
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.AssigneeRole != model.AssigneeRoleArchitect || w.WaveRole != model.WaveRoleArchitect {
			return fmt.Errorf("%w: task %s is not in a pure architect wave", model.ErrInvalidTransition, taskID)
		}
		if st.Status != model.StageRunning {
			return fmt.Errorf("%w: architect-begin requires stage running, got %s", model.ErrInvalidTransition, st.Status)
		}
		if t.Status != model.StatusReady {
			return fmt.Errorf("%w: architect-begin requires task status ready, got %s", model.ErrInvalidTransition, t.Status)
		}
		if w.Status == model.WaveStaged {
			if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveActive, ""); err != nil {
				return err
			}
		}
		var ttl int64 = v3DefaultLeaseTTLSeconds
		if len(leaseTTLSec) > 0 && leaseTTLSec[0] > 0 {
			ttl = leaseTTLSec[0]
		}
		lease, err := v3eRotateLeaseTx(ctx, tx, taskID, taskID, g.GroupID, "", sessionID, firstNonEmptyV3(t.TargetExecutor, g.OwnerArchitect, "architect"), int64(ttl))
		if err != nil {
			return err
		}
		cred, err := v3eInsertCredentialTx(ctx, tx, model.ApprovalCredential{
			Kind: model.CredentialKindPlanApproval, GroupID: g.GroupID, StageID: st.StageID, WaveID: w.WaveID,
			TaskID: taskID, SessionID: sessionID, LeaseEpoch: lease.LeaseEpoch,
			ExpectedBaseSHA: firstNonEmptyV3(w.WaveBaseSHA, st.StageBaseSHA, g.BaseCommit), ApprovedScopeJSON: "[]",
		})
		if err != nil {
			return err
		}
		t.SessionID = sessionID
		t.LeaseEpoch = lease.LeaseEpoch
		t.ApprovalID = cred.CredentialID
		if t.TargetExecutor == "" {
			t.TargetExecutor = firstNonEmptyV3(g.OwnerArchitect, "architect")
		}
		t.BlockedReason = ""
		if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusInProgress); err != nil {
			return err
		}
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, taskID, v3EventArchitectTaskBegin, map[string]any{
			"wave_id": w.WaveID, "session_id": sessionID, "lease_epoch": lease.LeaseEpoch, "approval_id": cred.CredentialID,
		}, "architect"); err != nil {
			return err
		}
		out = &V3TaskStartResult{Task: t, Lease: lease, Credential: cred}
		return nil
	})
	return out, err
}

// ArchitectFinishTask 记录简明摘要与已验证提交 SHA，推进 Task/Wave done 并解锁下一 Wave；全部 Wave 完成则 Stage→verifying。
// groupHeadSHA 为可选的 Hub CAS 推进 group 后的最新 HEAD（缺省使用 verifiedCommitSHA 作为下一 Wave 的基线）。
func (e *Engine) ArchitectFinishTask(ctx context.Context, taskID, summary, verifiedCommitSHA string, groupHeadSHA ...string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	verifiedCommitSHA = strings.TrimSpace(verifiedCommitSHA)
	if verifiedCommitSHA == "" {
		return nil, fmt.Errorf("%w: architect-finish requires non-empty verified commit sha", model.ErrInvalidTransition)
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.AssigneeRole != model.AssigneeRoleArchitect || w.WaveRole != model.WaveRoleArchitect {
			return fmt.Errorf("%w: task %s is not a pure architect task", model.ErrInvalidTransition, taskID)
		}
		if t.Status != model.StatusInProgress {
			return fmt.Errorf("%w: architect-finish requires task in_progress, got %s", model.ErrInvalidTransition, t.Status)
		}
		t.Notes = summary
		t.VerifiedTaskHeadSHA = verifiedCommitSHA
		t.MergeCommit = verifiedCommitSHA
		if err := v3eRevokeTaskLeaseTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusDone); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_commit_sha = ?, updated_at = ? WHERE wave_id = ?`, verifiedCommitSHA, v3eNow(), w.WaveID); err != nil {
			return err
		}
		w.WaveCommitSHA = verifiedCommitSHA
		if w.Status == model.WaveActive {
			if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveDone, ""); err != nil {
				return err
			}
		} else if w.Status != model.WaveDone {
			return fmt.Errorf("%w: architect wave %s cannot finish from %s", model.ErrInvalidTransition, w.WaveID, w.Status)
		}
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, taskID, v3EventArchitectTaskFinish, map[string]any{
			"wave_id": w.WaveID, "summary": summary, "verified_task_head_sha": verifiedCommitSHA, "wave_commit_sha": verifiedCommitSHA,
		}, "architect"); err != nil {
			return err
		}
		nextBase := verifiedCommitSHA
		if len(groupHeadSHA) > 0 && strings.TrimSpace(groupHeadSHA[0]) != "" {
			nextBase = strings.TrimSpace(groupHeadSHA[0])
		}
		return e.v3eAdvanceAfterWaveDoneTx(ctx, tx, g, st, nextBase)
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadTaskRO(ctx, taskID)
}

// ArchitectAbortAndReassign 吊销架构师租约与凭据，重置任务为 assignee_role=executor 未审批态并绑定 wave_executor，
// 整 Wave 转为纯执行器 Wave 回 staged，强制重走完整 Gate 1。
func (e *Engine) ArchitectAbortAndReassign(ctx context.Context, taskID, waveExecutor string) (*model.Wave, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	waveExecutor = strings.TrimSpace(waveExecutor)
	if waveExecutor == "" {
		return nil, fmt.Errorf("%w: architect-abort --reassign requires target wave_executor", model.ErrInvalidTransition)
	}
	var waveID string
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, _, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.AssigneeRole != model.AssigneeRoleArchitect || w.WaveRole != model.WaveRoleArchitect {
			return fmt.Errorf("%w: architect-abort only allowed on pure architect task", model.ErrInvalidTransition)
		}
		waveID = w.WaveID
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		for j := range wt {
			tt := &wt[j]
			if tt.Status.IsTerminal() {
				continue
			}
			if err := v3eRevokeTaskLeaseTx(ctx, tx, tt.TaskID); err != nil {
				return err
			}
			tt.AssigneeRole = model.AssigneeRoleExecutor
			tt.TargetExecutor = waveExecutor
			tt.Executor = ""
			tt.SessionID = ""
			tt.ApprovalID = ""
			tt.ApprovedScopeJSON = ""
			tt.VerifiedTaskHeadSHA = ""
			tt.PlanRev = 0
			tt.ReworkCount = 0
			tt.RejectCount = 0
			tt.LeaseEpoch = 0
			tt.BlockedReason = "reassigned_from_architect"
			if err := v3eSaveTaskTx(ctx, tx, tt, model.StatusStaged); err != nil {
				return err
			}
		}
		// 先按原 architect 角色走合法 active->staged 边，再切换 wave_role 为 executor。
		if w.Status == model.WaveActive {
			if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveStaged, "architect_abort_reassign"); err != nil {
				return err
			}
		} else if w.Status != model.WaveStaged {
			return fmt.Errorf("%w: architect-abort wave status %s cannot reset to staged", model.ErrInvalidTransition, w.Status)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE waves SET wave_role = ?, wave_executor = ?, wave_commit_sha = '', blocked_reason = ?, conflict_attempts = 0, updated_at = ? WHERE wave_id = ?`,
			string(model.WaveRoleExecutor), waveExecutor, "reassigned_requires_gate1", v3eNow(), w.WaveID); err != nil {
			return err
		}
		return e.v3eEmitEvent(ctx, tx, g.GroupID, taskID, v3EventArchitectAbort, map[string]any{
			"wave_id": w.WaveID, "wave_executor": waveExecutor, "status": string(model.WaveStaged), "requires_gate1": true,
		}, "architect")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadWaveRO(ctx, waveID)
}

// ---------------------------------------------------------------------------
// 纯执行器 Wave：Gate 1 计划与批审
// ---------------------------------------------------------------------------

// SubmitV3Plan Gate 1 提交计划：校验相对路径/敏感黑名单/非空命令；docs_only Stage 拒绝非文档文件；
// 交叉计算同 Wave 其余待审任务的 proposed_files 重叠预警；全部待审任务就绪时发 plan_batch_ready 语义唤醒事件。
func (e *Engine) SubmitV3Plan(ctx context.Context, taskID string, plan model.PlanSubmission) (*V3PlanResult, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	cmds := v3eCleanCommands(plan.Commands)
	if len(cmds) == 0 {
		return nil, fmt.Errorf("%w: submit-plan requires non-empty commands", model.ErrInvalidTransition)
	}
	files, err := V3ValidateProposedFiles(plan.Files)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: submit-plan requires non-empty proposed_files", model.ErrInvalidTransition)
	}
	plan.Files = files
	plan.Commands = cmds
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	var out *V3PlanResult
	err = e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, st, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.AssigneeRole != model.AssigneeRoleExecutor || w.WaveRole != model.WaveRoleExecutor {
			return fmt.Errorf("%w: SubmitV3Plan only applies to executor tasks in executor waves", model.ErrInvalidTransition)
		}
		if st.Status != model.StageRunning {
			return fmt.Errorf("%w: submit-plan requires stage running, got %s", model.ErrInvalidTransition, st.Status)
		}
		if st.DocsOnly {
			for _, f := range files {
				if !V3IsDocPath(f) {
					return fmt.Errorf("%w: docs_only stage rejects non-document proposed_files %q", model.ErrInvalidTransition, f)
				}
			}
		}
		switch t.Status {
		case model.StatusReady:
			if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusPlanning); err != nil {
				return err
			}
		case model.StatusPlanRejected, model.StatusRework:
			if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusPlanning); err != nil {
				return err
			}
		case model.StatusPlanning:
		default:
			return fmt.Errorf("%w: submit-plan not allowed from task status %s", model.ErrInvalidTransition, t.Status)
		}
		t.PlanRev++
		t.ApprovedScopeJSON = string(planJSON)
		t.BlockedReason = ""
		if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusPendingApproval); err != nil {
			return err
		}
		if err := insertApprovalTx(ctx, tx, model.Approval{
			ApprovalID: "", TaskID: t.TaskID, PlanRev: t.PlanRev, PlanJSON: string(planJSON),
			Decision: model.DecisionPending, CreatedAt: model.Now(),
		}); err != nil {
			return err
		}

		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		pendingFiles := map[string][]string{}
		for _, other := range wt {
			if other.TaskID == t.TaskID || other.Status != model.StatusPendingApproval {
				continue
			}
			for _, of := range v3eScopeFilesFromJSON(other.ApprovedScopeJSON) {
				pendingFiles[of] = append(pendingFiles[of], other.TaskID)
			}
		}
		overlaps := []V3PlanOverlap{}
		for _, f := range files {
			if others := pendingFiles[f]; len(others) > 0 {
				sort.Strings(others)
				overlaps = append(overlaps, V3PlanOverlap{File: f, TaskIDs: others})
			}
		}
		sort.Slice(overlaps, func(i, j int) bool { return overlaps[i].File < overlaps[j].File })

		activeCount := 0
		allPending := true
		taskIDs := []string{}
		for _, other := range wt {
			if other.Status == model.StatusCancelled || other.Status == model.StatusDone {
				continue
			}
			activeCount++
			taskIDs = append(taskIDs, other.TaskID)
			if other.TaskID != t.TaskID && other.Status != model.StatusPendingApproval {
				allPending = false
			}
		}
		waveReady := activeCount > 0 && allPending
		evType := "plan_submitted"
		if waveReady {
			evType = "plan_batch_ready"
		}
		if err := e.v3eEmitEvent(ctx, tx, w.GroupID, t.TaskID, evType, map[string]any{
			"wave_id": w.WaveID, "plan_rev": t.PlanRev, "files": files, "overlaps": overlaps, "task_ids": taskIDs,
		}, "executor"); err != nil {
			return err
		}
		out = &V3PlanResult{Task: t, Overlaps: overlaps, WaveReady: waveReady}
		return nil
	})
	return out, err
}

// ApproveV3PlanBatch Gate 1 批量审批（按 Wave 聚合）：对目标 pending_approval 任务签发绑定当前 (session_id, lease_epoch)
// 的一次性 plan_approval 凭据并置 approved。taskIDs 为空表示审批 Wave 内全部 pending_approval 任务。
func (e *Engine) ApproveV3PlanBatch(ctx context.Context, waveID string, taskIDs []string, sessionID ...string) (*V3BatchApprovalResult, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out *V3BatchApprovalResult
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		if w.WaveRole != model.WaveRoleExecutor {
			return fmt.Errorf("%w: ApproveV3PlanBatch only applies to pure executor waves", model.ErrInvalidTransition)
		}
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		want := map[string]bool{}
		for _, id := range taskIDs {
			if strings.TrimSpace(id) != "" {
				want[strings.TrimSpace(id)] = true
			}
		}
		inWave := map[string]bool{}
		for _, t := range wt {
			inWave[t.TaskID] = true
		}
		for id := range want {
			if !inWave[id] {
				return fmt.Errorf("%w: task %s does not belong to wave %s", model.ErrInvalidTransition, id, waveID)
			}
		}
		sessArg := ""
		if len(sessionID) > 0 {
			sessArg = strings.TrimSpace(sessionID[0])
		}
		res := &V3BatchApprovalResult{Wave: w, ApprovedTasks: []*model.Task{}, Credentials: map[string]string{}}
		approvedIDs := []string{}
		for i := range wt {
			t := &wt[i]
			if t.Status != model.StatusPendingApproval {
				if want[t.TaskID] {
					return fmt.Errorf("%w: task %s is %s, not pending_approval", model.ErrInvalidTransition, t.TaskID, t.Status)
				}
				continue
			}
			if len(want) > 0 && !want[t.TaskID] {
				continue
			}
			files := v3eScopeFilesFromJSON(t.ApprovedScopeJSON)
			scopeArr, err := json.Marshal(files)
			if err != nil {
				return err
			}
			sess := firstNonEmptyV3(sessArg, t.SessionID, "sess-"+t.TaskID)
			lease, err := v3eRotateLeaseTx(ctx, tx, t.TaskID, t.TaskID, g.GroupID, "", sess, w.WaveExecutor, v3DefaultLeaseTTLSeconds)
			if err != nil {
				return err
			}
			cred, err := v3eInsertCredentialTx(ctx, tx, model.ApprovalCredential{
				Kind: model.CredentialKindPlanApproval, GroupID: g.GroupID, StageID: st.StageID, WaveID: w.WaveID,
				TaskID: t.TaskID, SessionID: sess, LeaseEpoch: lease.LeaseEpoch,
				ExpectedBaseSHA:   firstNonEmptyV3(w.WaveBaseSHA, st.StageBaseSHA, g.BaseCommit),
				ApprovedScopeJSON: string(scopeArr), Attempt: t.PlanRev,
			})
			if err != nil {
				return err
			}
			t.TargetExecutor = w.WaveExecutor
			t.ApprovalID = cred.CredentialID
			t.LeaseEpoch = lease.LeaseEpoch
			t.SessionID = sess
			t.BlockedReason = ""
			if _, err := tx.ExecContext(ctx,
				`UPDATE approvals SET approval_id = ?, decision = ?, decided_at = ? WHERE task_id = ? AND plan_rev = ?`,
				cred.CredentialID, model.DecisionApproved, model.Now(), t.TaskID, t.PlanRev); err != nil {
				return err
			}
			if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusApproved); err != nil {
				return err
			}
			res.ApprovedTasks = append(res.ApprovedTasks, t)
			res.Credentials[t.TaskID] = cred.CredentialID
			approvedIDs = append(approvedIDs, t.TaskID)
		}
		if len(approvedIDs) == 0 {
			return fmt.Errorf("%w: no pending_approval tasks to approve in wave %s", model.ErrInvalidTransition, waveID)
		}
		// Gate 1 按 Wave 聚合只发一条批审事件，供 metrics 精确统计审批轮次。
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", "plan_batch_approved", map[string]any{
			"wave_id": w.WaveID, "task_ids": approvedIDs, "count": len(approvedIDs),
		}, "architect"); err != nil {
			return err
		}
		out = res
		return nil
	})
	return out, err
}

// StartV3Execution 执行器开工硬门禁：前置要求 status==approved（或范围不变返工重签后的 rework），
// 确保存在绑定当前 (session_id, lease_epoch) 的有效一次性 plan_approval 凭据并自此刻起算 TTL，随后进入 in_progress。
func (e *Engine) StartV3Execution(ctx context.Context, taskID string, sessionID ...string) (*V3TaskStartResult, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out *V3TaskStartResult
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusApproved && t.Status != model.StatusRework {
			return fmt.Errorf("%w: start-execution hard precondition requires status approved, got %s", model.ErrInvalidTransition, t.Status)
		}
		sessArg := ""
		if len(sessionID) > 0 {
			sessArg = strings.TrimSpace(sessionID[0])
		}
		sess := firstNonEmptyV3(sessArg, t.SessionID, w.WaveExecutor)

		var lease *model.SessionLease
		needNewCred := true
		var cred model.ApprovalCredential
		credValid := false
		if t.ApprovalID != "" {
			var expiresAt, consumedAt, revokedAt string
			row := tx.QueryRowContext(ctx, `SELECT credential_id, session_id, lease_epoch, expires_at, consumed_at, revoked_at, kind, approved_scope_json FROM approval_credentials WHERE credential_id = ?`, t.ApprovalID)
			if scanErr := row.Scan(&cred.CredentialID, &cred.SessionID, &cred.LeaseEpoch, &expiresAt, &consumedAt, &revokedAt, &cred.Kind, &cred.ApprovedScopeJSON); scanErr == nil {
				credValid = consumedAt == "" && revokedAt == "" && cred.SessionID == sess
				cred.ExpiresAt = expiresAt
			}
		}
		if credValid {
			var curSess string
			var curEpoch int64
			var revAt string
			err := tx.QueryRowContext(ctx, `SELECT session_id, lease_epoch, revoked_at FROM session_leases WHERE scope_key = ?`, t.TaskID).Scan(&curSess, &curEpoch, &revAt)
			if err == nil && revAt == "" && curSess == sess && curEpoch == cred.LeaseEpoch {
				// 复用当前有效租约与凭据，仅续期 TTL（TTL 从 start-execution 起算）。
				exp := v3eFutureTime(v3DefaultCredTTLSeconds)
				nowT := v3eNow()
				if _, err := tx.ExecContext(ctx, `UPDATE session_leases SET heartbeat_at = ?, expires_at = ?, lease_ttl_sec = ? WHERE scope_key = ?`, nowT, exp, v3DefaultLeaseTTLSeconds, t.TaskID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE approval_credentials SET expires_at = ? WHERE credential_id = ? AND consumed_at = '' AND revoked_at = ''`, exp, cred.CredentialID); err != nil {
					return err
				}
				lease = &model.SessionLease{TaskID: taskID, GroupID: g.GroupID, SessionID: sess, LeaseEpoch: curEpoch, ExecutorID: w.WaveExecutor, LeaseTTLSec: v3DefaultLeaseTTLSeconds, HeartbeatAt: nowT, ExpiresAt: exp}
				cred.ExpiresAt = exp
				cred.GroupID = g.GroupID
				cred.StageID = st.StageID
				cred.WaveID = w.WaveID
				cred.TaskID = taskID
				needNewCred = false
			}
		}
		if needNewCred {
			l, err := v3eRotateLeaseTx(ctx, tx, taskID, taskID, g.GroupID, "", sess, w.WaveExecutor, v3DefaultLeaseTTLSeconds)
			if err != nil {
				return err
			}
			scopeArr, err := json.Marshal(v3eScopeFilesFromJSON(t.ApprovedScopeJSON))
			if err != nil {
				return err
			}
			c, err := v3eInsertCredentialTx(ctx, tx, model.ApprovalCredential{
				Kind: model.CredentialKindPlanApproval, GroupID: g.GroupID, StageID: st.StageID, WaveID: w.WaveID,
				TaskID: taskID, SessionID: sess, LeaseEpoch: l.LeaseEpoch,
				ExpectedBaseSHA:   firstNonEmptyV3(w.WaveBaseSHA, st.StageBaseSHA, g.BaseCommit),
				ApprovedScopeJSON: string(scopeArr), Attempt: t.PlanRev,
				ExpiresAt: v3eFutureTime(v3DefaultCredTTLSeconds),
			})
			if err != nil {
				return err
			}
			lease = l
			cred = *c
			t.ApprovalID = cred.CredentialID
		}
		t.SessionID = sess
		t.LeaseEpoch = lease.LeaseEpoch
		t.Executor = w.WaveExecutor
		t.TargetExecutor = w.WaveExecutor
		t.BlockedReason = ""
		if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusInProgress); err != nil {
			return err
		}
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, taskID, eventExecutionStart, map[string]any{
			"wave_id": w.WaveID, "session_id": sess, "lease_epoch": lease.LeaseEpoch, "approval_id": t.ApprovalID,
		}, "executor"); err != nil {
			return err
		}
		out = &V3TaskStartResult{Task: t, Lease: lease, Credential: &cred}
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------------------
// 纯执行器 Wave：submit-verify / 机械合并 / 冲突 / Gate 2 审批
// ---------------------------------------------------------------------------

// SubmitV3Verify 落库 verified_task_head_sha 并将任务置 awaiting_wave_merge；同 Wave 未取消任务全部到达即推进 Wave→merging。
func (e *Engine) SubmitV3Verify(ctx context.Context, taskID, verifiedHeadSHA string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	verifiedHeadSHA = strings.TrimSpace(verifiedHeadSHA)
	if verifiedHeadSHA == "" {
		return nil, fmt.Errorf("%w: submit-verify requires non-empty verified_task_head_sha", model.ErrInvalidTransition)
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, _, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.AssigneeRole != model.AssigneeRoleExecutor || w.WaveRole != model.WaveRoleExecutor {
			return fmt.Errorf("%w: SubmitV3Verify only applies to executor wave tasks", model.ErrInvalidTransition)
		}
		if t.Status != model.StatusInProgress {
			return fmt.Errorf("%w: submit-verify requires task in_progress, got %s", model.ErrInvalidTransition, t.Status)
		}
		t.VerifiedTaskHeadSHA = verifiedHeadSHA
		t.ReportRev++
		t.BlockedReason = ""
		if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusAwaitingWaveMerge); err != nil {
			return err
		}
		if err := e.v3eEmitEvent(ctx, tx, t.GroupID, taskID, eventVerifySubmitted, map[string]any{
			"wave_id": w.WaveID, "verified_task_head_sha": verifiedHeadSHA, "report_rev": t.ReportRev,
		}, "executor"); err != nil {
			return err
		}
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		active := 0
		allReady := true
		for _, other := range wt {
			if other.Status == model.StatusCancelled {
				continue
			}
			active++
			if other.Status != model.StatusAwaitingWaveMerge && other.Status != model.StatusDone {
				allReady = false
			}
		}
		if active > 0 && allReady && w.Status == model.WaveActive {
			if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveMerging, ""); err != nil {
				return err
			}
			if err := e.v3eEmitEvent(ctx, tx, w.GroupID, "", v3EventWaveMerging, map[string]any{
				"wave_id": w.WaveID, "stage_id": w.StageID, "wave_number": w.WaveNumber,
			}, "hub"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadTaskRO(ctx, taskID)
}

// MarkV3WaveMergedForReview Wave 暂存分支机械合并完成后进入 pending_review（Gate 2 待审），写 wave_ready_for_review 唤醒事件。
func (e *Engine) MarkV3WaveMergedForReview(ctx context.Context, waveID string, waveCommitSHA ...string) (*model.Wave, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, _, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		if w.WaveRole != model.WaveRoleExecutor {
			return fmt.Errorf("%w: MarkV3WaveMergedForReview only applies to executor waves", model.ErrInvalidTransition)
		}
		switch w.Status {
		case model.WaveMerging, model.WaveConflictResolving, model.WaveActive:
		default:
			return fmt.Errorf("%w: wave %s cannot enter pending_review from %s", model.ErrInvalidTransition, waveID, w.Status)
		}
		if len(waveCommitSHA) > 0 && strings.TrimSpace(waveCommitSHA[0]) != "" {
			w.WaveCommitSHA = strings.TrimSpace(waveCommitSHA[0])
		}
		if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_commit_sha = ?, conflict_attempts = 0, updated_at = ? WHERE wave_id = ?`, w.WaveCommitSHA, v3eNow(), w.WaveID); err != nil {
			return err
		}
		w.ConflictAttempts = 0
		if w.Status == model.WaveActive {
			if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveMerging, ""); err != nil {
				return err
			}
		}
		if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WavePendingReview, ""); err != nil {
			return err
		}
		return e.v3eEmitEvent(ctx, tx, w.GroupID, "", "wave_ready_for_review", map[string]any{
			"wave_id": w.WaveID, "stage_id": w.StageID, "wave_commit_sha": w.WaveCommitSHA, "wave_base_sha": w.WaveBaseSHA,
		}, "hub")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadWaveRO(ctx, waveID)
}

// MarkV3WaveConflict Wave 合并真冲突：首次 merging→conflict_resolving 并签发绑定 wave_executor 与范围并集的 wave_conflict 凭据；
// 连败 2 次转 blocked_exception 并写 wave_merge_escalated 语义唤醒事件。
func (e *Engine) MarkV3WaveConflict(ctx context.Context, waveID string, sessionID ...string) (*V3WaveConflictResult, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out *V3WaveConflictResult
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		if w.WaveRole != model.WaveRoleExecutor {
			return fmt.Errorf("%w: MarkV3WaveConflict only applies to executor waves", model.ErrInvalidTransition)
		}
		if w.Status != model.WaveMerging && w.Status != model.WaveConflictResolving {
			return fmt.Errorf("%w: MarkV3WaveConflict requires wave merging or conflict_resolving, got %s", model.ErrInvalidTransition, w.Status)
		}
		attempts := w.ConflictAttempts + 1
		if _, err := tx.ExecContext(ctx, `UPDATE waves SET conflict_attempts = ?, updated_at = ? WHERE wave_id = ?`, attempts, v3eNow(), w.WaveID); err != nil {
			return err
		}
		w.ConflictAttempts = attempts
		if attempts >= 2 {
			if w.Status == model.WaveMerging {
				if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveConflictResolving, ""); err != nil {
					return err
				}
			}
			if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveBlockedException, "wave_merge_escalated"); err != nil {
				return err
			}
			if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventWaveMergeEscalated, map[string]any{
				"wave_id": w.WaveID, "stage_id": st.StageID, "conflict_attempts": attempts, "wave_number": w.WaveNumber,
			}, "hub"); err != nil {
				return err
			}
			out = &V3WaveConflictResult{Wave: w, ConflictAttempts: attempts, Escalated: true}
			return nil
		}
		if w.Status == model.WaveMerging {
			if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveConflictResolving, ""); err != nil {
				return err
			}
		}
		sessArg := ""
		if len(sessionID) > 0 {
			sessArg = strings.TrimSpace(sessionID[0])
		}
		sess := firstNonEmptyV3(sessArg, "conflict-sess-"+w.WaveID)
		lease, err := v3eRotateLeaseTx(ctx, tx, w.WaveID+":conflict", "", g.GroupID, w.WaveID, sess, w.WaveExecutor, v3DefaultLeaseTTLSeconds)
		if err != nil {
			return err
		}
		scopeUnion, err := e.v3eWaveApprovedScopeUnionJSON(ctx, tx, w)
		if err != nil {
			return err
		}
		cred, err := v3eInsertCredentialTx(ctx, tx, model.ApprovalCredential{
			Kind: model.CredentialKindWaveConflict, GroupID: g.GroupID, StageID: st.StageID, WaveID: w.WaveID,
			TaskID: "", SessionID: sess, LeaseEpoch: lease.LeaseEpoch,
			ExpectedBaseSHA: w.WaveBaseSHA, ApprovedScopeJSON: scopeUnion, Attempt: attempts,
		})
		if err != nil {
			return err
		}
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventWaveConflict, map[string]any{
			"wave_id": w.WaveID, "conflict_attempts": attempts, "conflict_approval_id": cred.CredentialID,
		}, "hub"); err != nil {
			return err
		}
		out = &V3WaveConflictResult{Wave: w, ConflictAttempts: attempts, Escalated: false, ConflictApprovalID: cred.CredentialID, Credential: cred}
		return nil
	})
	return out, err
}

func (e *Engine) v3eWaveApprovedScopeUnionJSON(ctx context.Context, tx *sql.Tx, w *model.Wave) (string, error) {
	wt, err := v3eListWaveTasksTx(ctx, tx, w)
	if err != nil {
		return "", err
	}
	set := map[string]bool{}
	for _, t := range wt {
		if t.Status == model.StatusCancelled {
			continue
		}
		for _, f := range v3eScopeFilesFromJSON(t.ApprovedScopeJSON) {
			if strings.TrimSpace(f) != "" {
				set[f] = true
			}
		}
	}
	files := make([]string, 0, len(set))
	for f := range set {
		files = append(files, f)
	}
	sort.Strings(files)
	b, err := json.Marshal(files)
	return string(b), err
}

// ApproveV3Wave Gate 2 审批通过：Wave pending_review→done，未取消任务全置 done，解锁下一 Wave 或推进 Stage→verifying。
func (e *Engine) ApproveV3Wave(ctx context.Context, waveID string, groupHeadSHA ...string) (*model.Wave, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		if w.WaveRole != model.WaveRoleExecutor || w.Status != model.WavePendingReview {
			return fmt.Errorf("%w: approve-wave requires pending_review executor wave, got %s (%s)", model.ErrInvalidTransition, w.WaveRole, w.Status)
		}
		if len(groupHeadSHA) > 0 && strings.TrimSpace(groupHeadSHA[0]) != "" {
			w.WaveCommitSHA = strings.TrimSpace(groupHeadSHA[0])
		}
		if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_commit_sha = ?, updated_at = ? WHERE wave_id = ?`, w.WaveCommitSHA, v3eNow(), w.WaveID); err != nil {
			return err
		}
		if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveDone, ""); err != nil {
			return err
		}
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		for i := range wt {
			t := &wt[i]
			if t.Status == model.StatusCancelled || t.Status == model.StatusDone {
				continue
			}
			if w.WaveCommitSHA != "" {
				t.MergeCommit = w.WaveCommitSHA
			}
			if t.Status == model.StatusAwaitingWaveMerge {
				if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusDone); err != nil {
					return err
				}
			} else {
				// 若仍有未完成交付的任务未到达 awaiting_wave_merge，Wave 不允许在任务未就绪时直接收口。
				return fmt.Errorf("%w: task %s is %s, cannot mark done via approve-wave", model.ErrInvalidTransition, t.TaskID, t.Status)
			}
		}
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventWaveApproved, map[string]any{
			"wave_id": w.WaveID, "stage_id": st.StageID, "wave_commit_sha": w.WaveCommitSHA,
		}, "architect"); err != nil {
			return err
		}
		return e.v3eAdvanceAfterWaveDoneTx(ctx, tx, g, st, w.WaveCommitSHA)
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadWaveRO(ctx, waveID)
}

// ---------------------------------------------------------------------------
// 返工（request-rework）与升级裁决（resolve-escalation）
// ---------------------------------------------------------------------------

// RequestV3Rework 仅允许对非终态任务发起返工：
//   - 范围不变：目标回 rework 并原子轮换租约、签发新的一次性 plan_approval 凭据（旧凭据立即失效）；
//   - 扩范围：目标回 planning 清空授权，强制重走完整 Gate 1；
//   - 同 Wave 其余未终态任务保持/回 awaiting_wave_merge，Wave 回 active 并作废 wave_commit_sha；
//   - 返工次数超过上限（默认 3，即第 4 次）→ 任务 escalated、Wave blocked_exception 并发 wave_exception。
func (e *Engine) RequestV3Rework(ctx context.Context, taskID string, input V3ReworkInput) (*V3ReworkResult, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	res := &V3ReworkResult{}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusAwaitingWaveMerge && t.Status != model.StatusRework {
			return fmt.Errorf("%w: request-rework not allowed for task %s in status %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		oldFiles := v3eScopeFilesFromJSON(t.ApprovedScopeJSON)
		newFiles := oldFiles
		if input.ProposedFiles != nil {
			nf, err := V3ValidateProposedFiles(input.ProposedFiles)
			if err != nil {
				return err
			}
			newFiles = nf
		}
		scopeExpanded := input.ExpandScope || (input.ProposedFiles != nil && !v3eSameStringSet(oldFiles, newFiles))
		t.ReworkCount++
		maxReworks := t.MaxReworks
		if maxReworks <= 0 {
			maxReworks = v3DefaultMaxReworks
		}
		waveRef := fmt.Sprintf("refs/heads/maesgate/%s/wave/%s/%d", g.GroupID, st.StageID, w.WaveNumber)
		res.InvalidatedWaveRef = waveRef
		res.ScopeExpanded = scopeExpanded

		t.VerifiedTaskHeadSHA = ""
		if t.ReworkCount > maxReworks {
			if t.Status != model.StatusRework {
				if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusRework); err != nil {
					return err
				}
			}
			if err := v3eRevokeTaskLeaseTx(ctx, tx, t.TaskID); err != nil {
				return err
			}
			t.ApprovalID = ""
			t.EscalationReason = fmt.Sprintf("rework requested %d times (max %d): %s", t.ReworkCount, maxReworks, input.Reason)
			if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusEscalated); err != nil {
				return err
			}
			if err := v3eSetWaveStatusTx(ctx, tx, w, model.WaveBlockedException, "task_escalated", false); err != nil {
				return err
			}
			if err := e.v3eEmitEvent(ctx, tx, g.GroupID, t.TaskID, eventReworkRequested, map[string]any{
				"wave_id": w.WaveID, "reason": input.Reason, "rework_count": t.ReworkCount, "escalated": true, "wave_ref": waveRef,
			}, "architect"); err != nil {
				return err
			}
			if err := e.v3eEmitEvent(ctx, tx, g.GroupID, t.TaskID, "wave_exception", map[string]any{
				"wave_id": w.WaveID, "task_id": t.TaskID, "escalation_kind": "task_escalated", "reason": t.EscalationReason,
			}, "hub"); err != nil {
				return err
			}
			res.Escalated = true
			res.Task, res.Wave = t, w
			return nil
		}

		// Wave 回 active 并作废旧 wave commit 指针（Git wave ref 由 server 层 InvalidateWaveRef 作废）。
		if err := v3eSetWaveStatusTx(ctx, tx, w, model.WaveActive, "", false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_commit_sha = '', updated_at = ? WHERE wave_id = ?`, v3eNow(), w.WaveID); err != nil {
			return err
		}
		w.WaveCommitSHA = ""

		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		for i := range wt {
			other := &wt[i]
			if other.TaskID == t.TaskID || other.Status.IsTerminal() {
				continue
			}
			if other.Status != model.StatusAwaitingWaveMerge && model.CanTransitionTask(other.Status, model.StatusAwaitingWaveMerge) {
				if err := v3eTransitionTaskTx(ctx, tx, other, model.StatusAwaitingWaveMerge); err != nil {
					return err
				}
			}
		}

		if scopeExpanded {
			if err := v3eRevokeTaskLeaseTx(ctx, tx, t.TaskID); err != nil {
				return err
			}
			t.ApprovalID = ""
			t.ApprovedScopeJSON = ""
			t.SessionID = ""
			if t.Status != model.StatusPlanning {
				if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusPlanning); err != nil {
					return err
				}
			} else if err := v3eSaveTaskTx(ctx, tx, t, t.Status); err != nil {
				return err
			}
		} else {
			if t.Status != model.StatusRework {
				if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusRework); err != nil {
					return err
				}
			}
			sess := firstNonEmptyV3(input.SessionID, t.SessionID, w.WaveExecutor)
			lease, err := v3eRotateLeaseTx(ctx, tx, t.TaskID, t.TaskID, g.GroupID, "", sess, w.WaveExecutor, v3DefaultLeaseTTLSeconds)
			if err != nil {
				return err
			}
			scopeArr, err := json.Marshal(newFiles)
			if err != nil {
				return err
			}
			cred, err := v3eInsertCredentialTx(ctx, tx, model.ApprovalCredential{
				Kind: model.CredentialKindPlanApproval, GroupID: g.GroupID, StageID: st.StageID, WaveID: w.WaveID,
				TaskID: t.TaskID, SessionID: sess, LeaseEpoch: lease.LeaseEpoch,
				ExpectedBaseSHA: w.WaveBaseSHA, ApprovedScopeJSON: string(scopeArr), Attempt: t.PlanRev,
			})
			if err != nil {
				return err
			}
			t.ApprovalID = cred.CredentialID
			t.LeaseEpoch = lease.LeaseEpoch
			t.SessionID = sess
			t.ApprovedScopeJSON = string(scopeArr)
			if err := v3eSaveTaskTx(ctx, tx, t, model.StatusRework); err != nil {
				return err
			}
			res.Credential = cred
			res.NewApprovalID = cred.CredentialID
		}
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, t.TaskID, eventReworkRequested, map[string]any{
			"wave_id": w.WaveID, "reason": input.Reason, "rework_count": t.ReworkCount,
			"scope_expanded": scopeExpanded, "new_approval_id": res.NewApprovalID, "wave_ref": waveRef,
		}, "architect"); err != nil {
			return err
		}
		res.Task, res.Wave = t, w
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ResolveV3Escalation 执行 blocked_exception 退出矩阵（retry / takeover / skip）：
//   - wave_merge_escalated：retry 重置冲突次数并重签 wave_conflict 凭据回 conflict_resolving；takeover 原 Wave 完结并插入纯架构师接管 Wave；
//   - task_escalated：retry 目标任务回 ready 且 Wave 回 active；takeover 取消故障任务并插入后续纯架构师 Wave，原 Wave 合并剩余任务（无剩余直接 done）；
//   - skip：取消故障任务，显式处置下游未启动依赖任务，以 wave_base 重合其余任务（无剩余直接 done）。
func (e *Engine) ResolveV3Escalation(ctx context.Context, waveID string, input V3ResolveEscalationInput) (*V3EscalationResult, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	action := strings.TrimSpace(input.Action)
	if action != "retry" && action != "takeover" && action != "skip" {
		return nil, fmt.Errorf("%w: invalid resolve-escalation action %q (want retry|takeover|skip)", model.ErrInvalidTransition, input.Action)
	}
	var out *V3EscalationResult
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, st, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		if w.WaveRole != model.WaveRoleExecutor {
			return fmt.Errorf("%w: resolve-escalation only applies to executor waves", model.ErrInvalidTransition)
		}
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		var target *model.Task
		if strings.TrimSpace(input.TaskID) != "" {
			for i := range wt {
				if wt[i].TaskID == strings.TrimSpace(input.TaskID) {
					target = &wt[i]
					break
				}
			}
			if target == nil {
				return fmt.Errorf("%w: task %s not in wave %s", model.ErrNotFound, input.TaskID, waveID)
			}
		} else {
			for i := range wt {
				if wt[i].Status == model.StatusEscalated {
					target = &wt[i]
					break
				}
			}
		}
		conflictEsc := w.BlockedReason == "wave_merge_escalated" || (target == nil && w.ConflictAttempts > 0)
		if w.Status != model.WaveBlockedException && (target == nil || target.Status != model.StatusEscalated) {
			return fmt.Errorf("%w: resolve-escalation requires blocked_exception wave or escalated task", model.ErrInvalidTransition)
		}
		res := &V3EscalationResult{Action: action, WaveBaseSHA: w.WaveBaseSHA}

		switch action {
		case "retry":
			if conflictEsc {
				if _, err := tx.ExecContext(ctx, `UPDATE waves SET conflict_attempts = 0, updated_at = ? WHERE wave_id = ?`, v3eNow(), w.WaveID); err != nil {
					return err
				}
				w.ConflictAttempts = 0
				if w.Status == model.WaveBlockedException {
					if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveConflictResolving, ""); err != nil {
						return err
					}
				}
				sess := firstNonEmptyV3(input.SessionID, "conflict-sess-"+w.WaveID)
				lease, err := v3eRotateLeaseTx(ctx, tx, w.WaveID+":conflict", "", g.GroupID, w.WaveID, sess, w.WaveExecutor, v3DefaultLeaseTTLSeconds)
				if err != nil {
					return err
				}
				scopeUnion, err := e.v3eWaveApprovedScopeUnionJSON(ctx, tx, w)
				if err != nil {
					return err
				}
				cred, err := v3eInsertCredentialTx(ctx, tx, model.ApprovalCredential{
					Kind: model.CredentialKindWaveConflict, GroupID: g.GroupID, StageID: st.StageID, WaveID: w.WaveID,
					TaskID: "", SessionID: sess, LeaseEpoch: lease.LeaseEpoch,
					ExpectedBaseSHA: w.WaveBaseSHA, ApprovedScopeJSON: scopeUnion, Attempt: 1,
				})
				if err != nil {
					return err
				}
				res.ConflictApprovalID = cred.CredentialID
			} else {
				if target == nil || target.Status != model.StatusEscalated {
					return fmt.Errorf("%w: task retry requires escalated target task", model.ErrInvalidTransition)
				}
				if err := v3eRevokeTaskLeaseTx(ctx, tx, target.TaskID); err != nil {
					return err
				}
				target.ApprovalID = ""
				target.EscalationReason = ""
				target.ReworkCount = 0
				target.VerifiedTaskHeadSHA = ""
				if err := v3eTransitionTaskTx(ctx, tx, target, model.StatusReady); err != nil {
					return err
				}
				if w.Status == model.WaveBlockedException {
					if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveActive, ""); err != nil {
						return err
					}
				}
			}
		case "takeover":
			owner := firstNonEmptyV3(input.OwnerArchitect, g.OwnerArchitect, "architect")
			rnd, err := v3eRandHex(4)
			if err != nil {
				return err
			}
			insertWaveNum := w.WaveNumber + 1
			if conflictEsc {
				// 冲突连败接管：原冲突 Wave 收口，紧随插入纯架构师接管 Wave 推进 group 合并。
				if w.Status == model.WaveBlockedException {
					if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveDone, "architect_takeover"); err != nil {
						return err
					}
				}
			} else {
				if target == nil {
					return fmt.Errorf("%w: takeover requires an escalated task in wave %s", model.ErrInvalidTransition, waveID)
				}
				if target.Status.IsTerminal() {
					return v3eCheckTaskWritableTx(target)
				}
				if err := v3eRevokeTaskLeaseTx(ctx, tx, target.TaskID); err != nil {
					return err
				}
				target.BlockedReason = "skipped_by_takeover"
				if err := v3eSaveTaskTx(ctx, tx, target, model.StatusCancelled); err != nil {
					return err
				}
				res.CancelledTaskIDs = append(res.CancelledTaskIDs, target.TaskID)
				remaining, err := v3eListWaveTasksTx(ctx, tx, w)
				if err != nil {
					return err
				}
				remainCnt := 0
				for _, r := range remaining {
					if r.Status != model.StatusCancelled && r.Status != model.StatusDone {
						remainCnt++
					}
				}
				if w.Status == model.WaveBlockedException {
					if remainCnt > 0 {
						if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveActive, ""); err != nil {
							return err
						}
					} else {
						if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveDone, ""); err != nil {
							return err
						}
					}
				}
			}
			// 将后续 Wave 编号顺移 +1，为新插入的纯架构师接管 Wave 让出紧邻位置（保持 Wave 栅栏顺序）。
			if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_number = wave_number + 1, updated_at = ? WHERE stage_id = ? AND wave_number >= ?`, v3eNow(), st.StageID, insertWaveNum); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET wave_number = wave_number + 1, updated_at = ? WHERE stage_id = ? AND wave_number >= ?`, v3eNow(), st.StageID, insertWaveNum); err != nil {
				return err
			}
			newWaveID := fmt.Sprintf("%s-tw-%s", st.StageID, rnd)
			newWave := model.Wave{
				WaveID: newWaveID, GroupID: g.GroupID, StageID: st.StageID, WaveNumber: insertWaveNum,
				WaveRole: model.WaveRoleArchitect, WaveExecutor: "", Status: model.WaveStaged,
				WaveBaseSHA: w.WaveBaseSHA, CreatedAt: v3eNow(), UpdatedAt: v3eNow(),
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO waves (`+v3eWaveCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				newWave.WaveID, newWave.GroupID, newWave.StageID, newWave.WaveNumber, string(newWave.WaveRole), newWave.WaveExecutor,
				string(newWave.Status), "", newWave.WaveBaseSHA, "", 0, newWave.CreatedAt, newWave.UpdatedAt); err != nil {
				return err
			}
			newTaskID := fmt.Sprintf("%s-takeover-%s", strings.TrimSuffix(st.StageID, ""), rnd)
			newTaskStatus := model.StatusStaged
			if st.Status == model.StageRunning {
				newTaskStatus = model.StatusReady
			}
			newTask := model.Task{
				TaskID: newTaskID, GroupID: g.GroupID, StageID: st.StageID, WaveNumber: insertWaveNum,
				Title: "架构师接管 Wave " + w.WaveID + " 异常处置", Goal: input.Reason, Notes: "resolve-escalation takeover",
				Status: newTaskStatus, AssigneeRole: model.AssigneeRoleArchitect, TargetExecutor: owner,
				BranchName: "maesgate/" + g.GroupID + "/" + newTaskID, MaxRejects: v3DefaultMaxRejects, MaxReworks: v3DefaultMaxReworks,
				EffectiveBaseCommit: firstNonEmptyV3(w.WaveBaseSHA, st.StageBaseSHA, g.BaseCommit),
				CreatedAt:           v3eNow(), UpdatedAt: v3eNow(), DependsOn: []string{},
			}
			if err := v3eInsertTaskTx(ctx, tx, newTask); err != nil {
				return err
			}
			res.TakeoverWaveID = newWaveID
			res.TakeoverTaskID = newTaskID
			res.Wave = w
			// 若原 Wave 已 done 且 Stage running，立即尝试解锁后续就绪 Wave（含刚插入的接管 Wave）。
			if w.Status == model.WaveDone {
				if err := e.v3eAdvanceAfterWaveDoneTx(ctx, tx, g, st, ""); err != nil {
					return err
				}
				// v3eAdvanceAfterWaveDoneTx 可能已将新 Wave 任务置 ready；同步内存态快照。
				updated, err := v3eGetTaskTx(ctx, tx, newTaskID)
				if err == nil {
					res.TakeoverTaskID = updated.TaskID
				}
			}
		case "skip":
			if target == nil {
				return fmt.Errorf("%w: skip requires target task_id or an escalated task in wave %s", model.ErrInvalidTransition, waveID)
			}
			if target.Status.IsTerminal() {
				return v3eCheckTaskWritableTx(target)
			}
			if err := v3eRevokeTaskLeaseTx(ctx, tx, target.TaskID); err != nil {
				return err
			}
			if target.BlockedReason == "" {
				target.BlockedReason = "skipped_by_escalation"
			}
			if err := v3eSaveTaskTx(ctx, tx, target, model.StatusCancelled); err != nil {
				return err
			}
			res.CancelledTaskIDs = append(res.CancelledTaskIDs, target.TaskID)

			// 显式处置下游依赖：未启动的传递依赖任务显式取消；已开工下游任务记录到事件中显式告警。
			allGroupTasks, err := v3eListTasksByGroupTx(ctx, tx, g.GroupID)
			if err != nil {
				return err
			}
			skipSet := map[string]bool{target.TaskID: true}
			changed := true
			for changed {
				changed = false
				for _, t := range allGroupTasks {
					if skipSet[t.TaskID] {
						continue
					}
					for _, d := range t.DependsOn {
						if skipSet[d] {
							skipSet[t.TaskID] = true
							changed = true
							break
						}
					}
				}
			}
			for _, t := range allGroupTasks {
				if t.TaskID == target.TaskID || !skipSet[t.TaskID] || t.Status.IsTerminal() {
					continue
				}
				switch t.Status {
				case model.StatusStaged, model.StatusBlocked, model.StatusReady, model.StatusPlanning, model.StatusPlanRejected, model.StatusPendingApproval, model.StatusApproved:
					if err := v3eRevokeTaskLeaseTx(ctx, tx, t.TaskID); err != nil {
						return err
					}
					cp := t
					cp.ApprovalID = ""
					cp.BlockedReason = "dependency_skipped:" + target.TaskID
					if err := v3eSaveTaskTx(ctx, tx, &cp, model.StatusCancelled); err != nil {
						return err
					}
					res.DownstreamCancelledIDs = append(res.DownstreamCancelledIDs, t.TaskID)
				}
			}
			sort.Strings(res.DownstreamCancelledIDs)

			remTasks, err := v3eListWaveTasksTx(ctx, tx, w)
			if err != nil {
				return err
			}
			for _, rt := range remTasks {
				if rt.Status == model.StatusCancelled {
					continue
				}
				if rt.VerifiedTaskHeadSHA != "" {
					res.RemainingCommits = append(res.RemainingCommits, V3WaveCommit{TaskID: rt.TaskID, VerifiedHeadSHA: rt.VerifiedTaskHeadSHA})
				}
			}
			sort.Slice(res.RemainingCommits, func(i, j int) bool { return res.RemainingCommits[i].TaskID < res.RemainingCommits[j].TaskID })
			hasActiveRemaining := false
			for _, rt := range remTasks {
				if rt.Status != model.StatusCancelled && rt.Status != model.StatusDone {
					hasActiveRemaining = true
				}
			}
			if !hasActiveRemaining {
				if w.Status == model.WaveBlockedException {
					if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveDone, "skipped_empty"); err != nil {
						return err
					}
				}
				if err := e.v3eAdvanceAfterWaveDoneTx(ctx, tx, g, st, ""); err != nil {
					return err
				}
			} else if w.Status == model.WaveBlockedException {
				if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveActive, ""); err != nil {
					return err
				}
			}
		}
		if err := e.v3eEmitEvent(ctx, tx, g.GroupID, input.TaskID, v3EventWaveEscalationResolved, map[string]any{
			"wave_id": w.WaveID, "action": action, "task_id": input.TaskID,
			"cancelled_task_ids": res.CancelledTaskIDs, "downstream_cancelled_ids": res.DownstreamCancelledIDs,
			"takeover_wave_id": res.TakeoverWaveID, "reason": input.Reason,
		}, "architect"); err != nil {
			return err
		}
		updatedW, err := v3eGetWaveTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		res.Wave = updatedW
		out = res
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------------------
// 整 Wave 换机、紧急插话与人工挂起/放行
// ---------------------------------------------------------------------------

// ReassignV3WaveExecutor 换机目标不同于当前 wave_executor 时，原子迁移同 Wave 全部未完成任务至新执行器并吊销旧凭据；
// 已完成（done/cancelled）任务及其已验证提交完整保留。可选第三参 updateGroupDefault=true 同时更新大组 default_executor。
func (e *Engine) ReassignV3WaveExecutor(ctx context.Context, waveID, newExecutor string, updateGroupDefault ...bool) (*model.Wave, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	newExecutor = strings.TrimSpace(newExecutor)
	if newExecutor == "" {
		return nil, fmt.Errorf("%w: reassign-executor requires non-empty target executor", model.ErrInvalidTransition)
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, _, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		oldExec := w.WaveExecutor
		migrated := []string{}
		if oldExec != newExecutor {
			if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_executor = ?, updated_at = ? WHERE wave_id = ?`, newExecutor, v3eNow(), w.WaveID); err != nil {
				return err
			}
			w.WaveExecutor = newExecutor
			wt, err := v3eListWaveTasksTx(ctx, tx, w)
			if err != nil {
				return err
			}
			for i := range wt {
				t := &wt[i]
				if t.Status.IsTerminal() { // done / cancelled 绝不回写
					continue
				}
				if err := v3eRevokeTaskLeaseTx(ctx, tx, t.TaskID); err != nil {
					return err
				}
				t.TargetExecutor = newExecutor
				t.ApprovalID = ""
				if t.Status == model.StatusAwaitingWaveMerge {
					// 已交验但未合并：保留已验证提交，保持 awaiting_wave_merge 待合并。
					if err := v3eSaveTaskTx(ctx, tx, t, t.Status); err != nil {
						return err
					}
				} else {
					t.SessionID = ""
					t.ApprovedScopeJSON = ""
					t.VerifiedTaskHeadSHA = ""
					t.EscalationReason = ""
					if err := v3eSaveTaskTx(ctx, tx, t, model.StatusReady); err != nil {
						return err
					}
				}
				migrated = append(migrated, t.TaskID)
			}
		}
		if len(updateGroupDefault) > 0 && updateGroupDefault[0] && g.DefaultExecutor != newExecutor {
			if _, err := tx.ExecContext(ctx, `UPDATE groups SET default_executor = ?, updated_at = ? WHERE group_id = ?`, newExecutor, v3eNow(), g.GroupID); err != nil {
				return err
			}
		}
		return e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventWaveExecutorReassigned, map[string]any{
			"wave_id": w.WaveID, "old_executor": oldExec, "new_executor": newExecutor, "migrated_task_ids": migrated,
		}, "architect")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadWaveRO(ctx, waveID)
}

// SendV3Interrupt 紧急插话：保持任务 in_progress 与 manual_hold 不变态，仅记录持久中断事件（无需审批弹窗）。
func (e *Engine) SendV3Interrupt(ctx context.Context, taskID, message string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, _, w, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusInProgress {
			return fmt.Errorf("%w: send --interrupt requires in_progress task, got %s", model.ErrInvalidTransition, t.Status)
		}
		return e.v3eEmitEvent(ctx, tx, t.GroupID, taskID, eventSessionInterrupted, map[string]any{
			"message": message, "interrupt": true, "status": string(t.Status), "manual_hold": false, "wave_id": w.WaveID,
		}, "architect")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadTaskRO(ctx, taskID)
}

// HoldV3Task 人工挂起：仅允许从 staged / ready 进入 manual_hold（并记录原态供 release 精确恢复）。
func (e *Engine) HoldV3Task(ctx context.Context, taskID, reason string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, _, _, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusStaged && t.Status != model.StatusReady {
			return fmt.Errorf("%w: manual_hold only allowed from staged/ready, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		prev := t.Status
		t.ManualHold = true
		t.ManualHoldReason = strings.TrimSpace(reason)
		t.ManualReleasedAt = ""
		if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusManualHold); err != nil {
			return err
		}
		return e.v3eEmitEvent(ctx, tx, t.GroupID, taskID, eventTaskManualHeld, map[string]any{
			"prev_status": string(prev), "reason": reason,
		}, "human")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadTaskRO(ctx, taskID)
}

// ReleaseV3Task 解除人工挂起：从 manual_hold 精确恢复至进入前的 staged 或 ready 原态。
func (e *Engine) ReleaseV3Task(ctx context.Context, taskID string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, _, _, t, err := v3eGuardTaskScopeTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusManualHold {
			return fmt.Errorf("%w: release requires task in manual_hold status, got %s", model.ErrInvalidTransition, t.Status)
		}
		prev := model.StatusReady
		var payloadJSON string
		rowErr := tx.QueryRowContext(ctx,
			`SELECT payload_json FROM group_events WHERE group_id = ? AND task_id = ? AND event_type = ? ORDER BY group_seq DESC LIMIT 1`,
			t.GroupID, taskID, eventTaskManualHeld).Scan(&payloadJSON)
		if rowErr != nil && !errors.Is(rowErr, sql.ErrNoRows) {
			return rowErr
		}
		if rowErr == nil {
			var p struct {
				PrevStatus model.TaskStatus `json:"prev_status"`
			}
			if json.Unmarshal([]byte(payloadJSON), &p) == nil && (p.PrevStatus == model.StatusStaged || p.PrevStatus == model.StatusReady) {
				prev = p.PrevStatus
			}
		}
		t.ManualHold = false
		t.ManualHoldReason = ""
		t.ManualReleasedAt = v3eNow()
		t.BlockedReason = ""
		if err := v3eTransitionTaskTx(ctx, tx, t, prev); err != nil {
			return err
		}
		return e.v3eEmitEvent(ctx, tx, t.GroupID, taskID, eventTaskManualReleased, map[string]any{
			"restored_status": string(prev),
		}, "human")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eReadTaskRO(ctx, taskID)
}
