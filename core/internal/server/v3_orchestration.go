package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
	"github.com/744855705/maesgate/core/internal/notify"
)

// ============================================================================
// v3 严格权限守卫、并发幂等锁与实时编排接线（launcher / UI SSE / v3 SSE / notifier）
// ============================================================================

// v3IdempLock 返回 (actor, requestID) 维度的进程内互斥锁，防止同 X-Request-Id 并发穿透双执行。
func (s *Server) v3IdempLock(key string) *sync.Mutex {
	s.idempFlightsMu.Lock()
	defer s.idempFlightsMu.Unlock()
	if s.idempFlights == nil {
		s.idempFlights = make(map[string]*sync.Mutex)
	}
	mu, ok := s.idempFlights[key]
	if !ok {
		mu = &sync.Mutex{}
		s.idempFlights[key] = mu
	}
	return mu
}

// v3ActorScopeKey 生成调用方隔离前缀，避免不同节点/架构师共用同一 request_id 造成响应泄露。
func v3ActorScopeKey(r *http.Request) string {
	p, ok := principalOf(r)
	if !ok {
		return "anon"
	}
	if p.admin {
		return "admin"
	}
	id := strings.TrimSpace(p.nodeID)
	if id == "" {
		id = strings.TrimSpace(p.agentID)
	}
	return p.role + ":" + id
}

// v3RequireGroupParticipant 校验读组权限：Admin 与归属架构师放行；执行器仅当参与该大组
// （为 default_executor 或绑定到该大组任意 Wave/Task）才放行，否则 403。
func (s *Server) v3RequireGroupParticipant(w http.ResponseWriter, r *http.Request, gid string) (*model.Group, bool) {
	g, ok := s.v3CheckGroup(w, r, gid)
	if !ok || g == nil {
		return nil, false
	}
	p, hasP := principalOf(r)
	if !hasP || !p.isExecutorNode() {
		return g, true
	}
	if p.matchesExecutor(g.DefaultExecutor) {
		return g, true
	}
	snap, err := s.engine.GetV3GroupSnapshot(r.Context(), gid)
	if err == nil && snap != nil {
		for _, wv := range snap.Waves {
			if p.matchesExecutor(wv.WaveExecutor) {
				return g, true
			}
		}
		for _, t := range snap.Tasks {
			if p.matchesExecutor(t.Executor) || p.matchesExecutor(t.TargetExecutor) {
				return g, true
			}
		}
	}
	writeError(w, http.StatusForbidden, "forbidden", "executor is not assigned to group "+gid)
	return nil, false
}

// v3RequireTaskExecutor 校验执行器调用任务端点时必须匹配该任务/Wave 绑定执行器。
func (s *Server) v3RequireTaskExecutor(w http.ResponseWriter, r *http.Request, t *model.Task) bool {
	p, ok := principalOf(r)
	if !ok || !p.isExecutorNode() {
		return true
	}
	if t == nil {
		writeError(w, http.StatusNotFound, "not_found", "task not found")
		return false
	}
	if p.matchesExecutor(t.Executor) || p.matchesExecutor(t.TargetExecutor) {
		return true
	}
	if t.StageID != "" {
		if waves, err := s.store.ListWavesByStage(r.Context(), t.StageID); err == nil {
			for _, wv := range waves {
				if wv.WaveNumber == t.WaveNumber && p.matchesExecutor(wv.WaveExecutor) {
					return true
				}
			}
		}
	}
	writeExecutorMismatch(w, t.TaskID)
	return false
}

// v3RequireWaveExecutor 校验执行器调用 Wave 端点时必须匹配 wave_executor。
func (s *Server) v3RequireWaveExecutor(w http.ResponseWriter, r *http.Request, wv *model.Wave) bool {
	p, ok := principalOf(r)
	if !ok || !p.isExecutorNode() {
		return true
	}
	if wv == nil {
		writeError(w, http.StatusNotFound, "not_found", "wave not found")
		return false
	}
	if p.matchesExecutor(wv.WaveExecutor) {
		return true
	}
	writeError(w, http.StatusForbidden, "executor_mismatch", "executor does not match wave_executor "+wv.WaveExecutor)
	return false
}

// v3RequireStageExecutor 校验执行器调用 Stage 验收/自动修复端点时必须匹配 default_executor 或修复租约执行器。
func (s *Server) v3RequireStageExecutor(w http.ResponseWriter, r *http.Request, g *model.Group, st *model.Stage) bool {
	p, ok := principalOf(r)
	if !ok || !p.isExecutorNode() {
		return true
	}
	if g != nil && p.matchesExecutor(g.DefaultExecutor) {
		return true
	}
	if st != nil {
		if waves, err := s.store.ListWavesByStage(r.Context(), st.StageID); err == nil {
			for _, wv := range waves {
				if p.matchesExecutor(wv.WaveExecutor) {
					return true
				}
			}
		}
	}
	writeError(w, http.StatusForbidden, "executor_mismatch", "executor is not authorized for stage checks/autofix on this group")
	return false
}

// v3AfterMutation 在 v3 写事务提交后即时唤醒该大组 SSE 订阅者、推送 UI 刷新帧并广播 presence。
func (s *Server) v3AfterMutation(gid, reason string) {
	gid = strings.TrimSpace(gid)
	if gid == "" || s.hub == nil {
		return
	}
	s.hub.notifyV3Group(gid)
	raw, _ := json.Marshal(map[string]any{
		"group_id": gid,
		"reason":   reason,
	})
	s.hub.publishChannels([]string{eventChannelUI, "group:" + gid}, frame{name: "v3_group_updated", data: raw})
}

// v3DispatchActiveWaveTasks 将指定大组/阶段中处于 active 执行器 Wave 且已 ready、尚未绑定会话的任务
// 通过 launcher SSE 派发给目标执行器桥接（DSH / Codex）。
func (s *Server) v3DispatchActiveWaveTasks(ctx context.Context, gid, stageID string) {
	if s.launcher == nil || s.engine == nil {
		return
	}
	snap, err := s.engine.GetV3GroupSnapshot(ctx, gid)
	if err != nil || snap == nil || snap.Group.Status.IsTerminal() {
		return
	}
	activeExecWaves := map[string]model.Wave{}
	for _, wv := range snap.Waves {
		if stageID != "" && wv.StageID != stageID {
			continue
		}
		if wv.WaveRole == model.WaveRoleExecutor && wv.Status == model.WaveActive {
			activeExecWaves[fmt.Sprintf("%s:%d", wv.StageID, wv.WaveNumber)] = wv
		}
	}
	if len(activeExecWaves) == 0 {
		return
	}
	g := snap.Group
	for i := range snap.Tasks {
		t := snap.Tasks[i]
		if t.AssigneeRole == model.AssigneeRoleArchitect || t.Status != model.StatusReady || strings.TrimSpace(t.SessionID) != "" {
			continue
		}
		wv, ok := activeExecWaves[fmt.Sprintf("%s:%d", t.StageID, t.WaveNumber)]
		if !ok {
			continue
		}
		if strings.TrimSpace(t.TargetExecutor) == "" {
			t.TargetExecutor = firstNonEmpty(wv.WaveExecutor, g.DefaultExecutor)
		}
		if strings.TrimSpace(t.EffectiveBaseCommit) == "" {
			t.EffectiveBaseCommit = firstNonEmpty(wv.WaveBaseSHA, g.BaseCommit)
		}
		if strings.TrimSpace(t.BranchName) == "" {
			t.BranchName = mgit.TaskBranchRef(g.GroupID, t.TaskID)
		}
		s.launchTask(ctx, &g, &t)
	}
}

// v3WakeTaskSession 向已绑定会话的执行器发送 wake_session 帧（批准计划、返工重签、急停插话）。
func (s *Server) v3WakeTaskSession(ctx context.Context, tid, reason, message string, interrupt bool) {
	if s.launcher == nil || s.engine == nil {
		return
	}
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil || t == nil || strings.TrimSpace(t.SessionID) == "" {
		return
	}
	s.publishWakeWithOptions(t, reason, t.LastSeq, message, interrupt)
}

// v3DispatchWaveConflict 向同 Wave 执行器发送 wave_conflict 开窗指令，携带一次性 conflict_approval_id。
func (s *Server) v3DispatchWaveConflict(ctx context.Context, g *model.Group, wv *model.Wave, cr *dag.V3WaveConflictResult, conflictFiles []string) {
	if s.launcher == nil || g == nil || wv == nil || cr == nil || cr.Escalated {
		return
	}
	execID := firstNonEmpty(wv.WaveExecutor, g.DefaultExecutor)
	if execID == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"session_mode":         "wave_conflict",
		"group_id":             g.GroupID,
		"stage_id":             wv.StageID,
		"wave_id":              wv.WaveID,
		"wave_number":          wv.WaveNumber,
		"task_id":              wv.WaveID,
		"target_executor":      execID,
		"target_model":         g.DefaultModel,
		"target_model_provider": g.DefaultModelProvider,
		"target_reasoning_effort": g.DefaultReasoningEffort,
		"folder_name":          g.FolderName,
		"wave_base_sha":        wv.WaveBaseSHA,
		"conflict_files":       conflictFiles,
		"conflict_approval_id": cr.ConflictApprovalID,
		"lease_epoch":          func() int64 { if cr.Credential != nil { return cr.Credential.LeaseEpoch }; return 0 }(),
	})
	if err != nil {
		return
	}
	s.launcher.RouteLaunch(ctx, &model.Task{TaskID: wv.WaveID, GroupID: g.GroupID, TargetExecutor: execID}, payload)
}

// v3DispatchStageRepair 向默认执行器发送 stage_repair 自动修复开窗指令。
func (s *Server) v3DispatchStageRepair(ctx context.Context, g *model.Group, st *model.Stage, res *dag.V3StageCheckResult) {
	if s.launcher == nil || g == nil || st == nil || res == nil || res.RepairApprovalID == "" {
		return
	}
	execID := strings.TrimSpace(g.DefaultExecutor)
	if execID == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"session_mode":         "stage_repair",
		"group_id":             g.GroupID,
		"stage_id":             st.StageID,
		"task_id":              st.StageID + "-repair-" + fmt.Sprint(st.AutoFixAttempts),
		"target_executor":      execID,
		"target_model":         g.DefaultModel,
		"target_model_provider": g.DefaultModelProvider,
		"target_reasoning_effort": g.DefaultReasoningEffort,
		"folder_name":          g.FolderName,
		"repair_approval_id":   res.RepairApprovalID,
		"repair_ref":           res.RepairRef,
		"suspected_tasks":      res.SuspectedTasks,
		"lease_epoch":          func() int64 { if res.RepairCredential != nil { return res.RepairCredential.LeaseEpoch }; return 0 }(),
	})
	if err != nil {
		return
	}
	s.launcher.RouteLaunch(ctx, &model.Task{TaskID: st.StageID, GroupID: g.GroupID, TargetExecutor: execID}, payload)
}

// v3DispatchStageChecks 当 Stage 进入 verifying 且非 docs_only 时，向默认执行器发送 run_stage_checks 调度帧。
func (s *Server) v3DispatchStageChecks(ctx context.Context, g *model.Group, st *model.Stage) {
	if s.hub == nil || g == nil || st == nil || st.Status != model.StageVerifying || st.DocsOnly {
		return
	}
	execID := strings.TrimSpace(g.DefaultExecutor)
	if execID == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"group_id":              g.GroupID,
		"stage_id":              st.StageID,
		"executor_id":           execID,
		"folder_name":           g.FolderName,
		"stage_verify_commands": st.StageVerifyCommands,
	})
	if err != nil {
		return
	}
	s.hub.publish("launcher:"+execID, frame{name: "run_stage_checks", data: payload})
}

// v3NotifyOnStageStatus 在关键 Stage/Group 里程碑发送单向通知。
func (s *Server) v3NotifyMilestone(ctx context.Context, eventType, gid, tid, title, body string) {
	if s.notifier == nil {
		return
	}
	s.notifyEvent(ctx, eventType, gid, tid, title, body)
}

// v3NotifyStageVerifyingIfNeeded 检查目标 Stage 是否刚进入 verifying，若是则调度 run-stage-checks。
func (s *Server) v3NotifyStageVerifyingIfNeeded(ctx context.Context, gid, sid string) {
	st, err := s.store.GetStage(ctx, sid)
	if err != nil || st == nil || st.Status != model.StageVerifying {
		return
	}
	g, err := s.engine.GetGroup(ctx, gid)
	if err != nil || g == nil {
		return
	}
	s.v3DispatchStageChecks(ctx, g, st)
}

// handleV3GlobalPendingActions 服务 GET /api/v1/v3/pending-actions（跨归属大组汇总架构师待办）。
func (s *Server) handleV3GlobalPendingActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	groups = s.authorizer.FilterGroups(s.callerArchitect(r), groups)
	allActions := []map[string]any{}
	groupSummaries := []map[string]any{}
	for _, g := range groups {
		if g.Status.IsTerminal() {
			continue
		}
		snap, err := s.engine.GetV3GroupSnapshot(ctx, g.GroupID)
		if err != nil || snap == nil {
			continue
		}
		actions := v3CollectSnapshotActions(g.GroupID, snap)
		if len(actions) > 0 {
			allActions = append(allActions, actions...)
			groupSummaries = append(groupSummaries, map[string]any{
				"group_id":     g.GroupID,
				"group_status": g.Status,
				"action_count": len(actions),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"actions": allActions,
		"groups":  groupSummaries,
		"count":   len(allActions),
	})
}

func v3CollectSnapshotActions(gid string, snap *dag.V3GroupSnapshot) []map[string]any {
	actions := []map[string]any{}
	if snap == nil {
		return actions
	}
	for _, st := range snap.Stages {
		switch st.Status {
		case model.StageVerifying:
			if st.LastVerifiedGroupSHA != "" && st.ReviewedCommitSHA != "" && st.ReviewedCommitSHA == st.LastVerifiedGroupSHA {
				actions = append(actions, map[string]any{"action": "seal_or_reject_stage", "kind": "stage_verifying_ready", "group_id": gid, "stage_id": st.StageID, "reviewed_commit_sha": st.ReviewedCommitSHA})
			} else if st.LastVerifiedGroupSHA != "" {
				actions = append(actions, map[string]any{"action": "helper_review", "kind": "stage_helper_review", "group_id": gid, "stage_id": st.StageID, "reviewed_commit_sha": st.LastVerifiedGroupSHA})
			}
		case model.StageVerifyFailedFixing:
			if st.FixSubStatus == model.StageFixArchitectFixing {
				actions = append(actions, map[string]any{"action": "append_repair_wave_and_start", "kind": "stage_verify_escalated", "group_id": gid, "stage_id": st.StageID})
			}
		}
	}
	for _, wv := range snap.Waves {
		switch wv.Status {
		case model.WavePendingReview:
			actions = append(actions, map[string]any{"action": "approve_wave", "kind": "wave_ready_for_review", "group_id": gid, "stage_id": wv.StageID, "wave_id": wv.WaveID, "wave_number": wv.WaveNumber})
		case model.WaveBlockedWorkspace:
			actions = append(actions, map[string]any{"action": "workspace_continue", "kind": "workspace_preflight", "group_id": gid, "stage_id": wv.StageID, "wave_id": wv.WaveID, "reason": "workspace_preflight", "requires_human_admin": true})
		case model.WaveBlockedException:
			actions = append(actions, map[string]any{"action": "resolve_escalation", "kind": "wave_exception", "group_id": gid, "stage_id": wv.StageID, "wave_id": wv.WaveID, "reason": wv.BlockedReason})
		}
	}
	pendingByWave := map[string][]string{}
	for _, t := range snap.Tasks {
		if t.Status == model.StatusPendingApproval {
			for _, wv := range snap.Waves {
				if wv.StageID == t.StageID && wv.WaveNumber == t.WaveNumber {
					pendingByWave[wv.WaveID] = append(pendingByWave[wv.WaveID], t.TaskID)
				}
			}
		}
		if t.Status == model.StatusEscalated {
			actions = append(actions, map[string]any{"action": "resolve_escalation", "kind": "task_escalated", "group_id": gid, "stage_id": t.StageID, "task_id": t.TaskID, "reason": t.EscalationReason})
		}
	}
	for wid, ids := range pendingByWave {
		sort.Strings(ids)
		actions = append(actions, map[string]any{"action": "approve_plans", "kind": "plan_batch_ready", "group_id": gid, "wave_id": wid, "task_ids": ids})
	}
	if snap.Group.Status == model.GroupReadyToMerge {
		actions = append(actions, map[string]any{"action": "merge_group", "kind": "group_ready_to_merge", "group_id": gid})
	}
	sort.Slice(actions, func(i, j int) bool {
		bi, _ := json.Marshal(actions[i])
		bj, _ := json.Marshal(actions[j])
		return string(bi) < string(bj)
	})
	_ = notify.EventEscalated
	return actions
}
