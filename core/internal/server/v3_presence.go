package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// ============================================================================
// Phase 3 双端实时状态中心、0 Token 确定性恢复提示词、架构师本地收口面板与
// 离线清理队列查询/重试端点（docs/ARCHITECTURE.md §5.3、§6.2、§9 Phase 3）。
//
// 纪律：只做对既有 v3 控制面的最小增量扩展，绝不触碰 core/web/*；
// 暂态掉线只发布 UI 侧 presence_updated SSE 帧，绝不写入语义唤醒事件，也不触发
// wake_session，避免噪声误唤醒架构师。
// ============================================================================

const (
	v3PresenceArchitectActiveWindow     = 90 * time.Second
	v3PresenceExecutorHeartbeatFreshFor = 2 * time.Minute
	v3PresenceArchitectProbeFreshFor    = 5 * time.Minute
)

// architectProbeSnapshot 是架构师本机 workspace status-probe 的缓存快照。
type architectProbeSnapshot struct {
	Branch           string    `json:"branch"`
	HeadSHA          string    `json:"head_sha"`
	Dirty            bool      `json:"dirty"`
	DivergedFromBase bool      `json:"diverged_from_base"`
	ProbedAt         string    `json:"probed_at"`
	StoredAt         time.Time `json:"-"`
}

// architectPresenceView 是架构师实时状态视图（与 T02/T03 已锁定契约字段一致）。
type architectPresenceView struct {
	ArchitectID       string `json:"architect_id"`
	Status            string `json:"status"`
	ConnectedWatchers int    `json:"connected_watchers"`
	LastSeenAt        string `json:"last_seen_at"`
	RecoveryPrompt    string `json:"recovery_prompt"`
	PendingSummary    string `json:"pending_summary"`
}

// executorPresenceView 是执行器实时状态视图。
type executorPresenceView struct {
	ExecutorID       string   `json:"executor_id"`
	Status           string   `json:"status"`
	TransientOffline bool     `json:"transient_offline"`
	ActiveTaskIDs    []string `json:"active_task_ids"`
	LastHeartbeatAt  string   `json:"last_heartbeat_at"`
	RecoveryPrompt   string   `json:"recovery_prompt"`
}

// taskPresenceView 是任务级实时状态视图。
type taskPresenceView struct {
	TaskID             string `json:"task_id"`
	ExecutorID         string `json:"executor_id"`
	Status             string `json:"status"`
	CanNudge           bool   `json:"can_nudge"`
	CanTriggerContinue bool   `json:"can_trigger_continue"`
	RecoveryPrompt     string `json:"recovery_prompt"`
}

// groupPresenceResponse 是 GET /api/v1/v3/groups/{gid}/presence 的完整响应体。
type groupPresenceResponse struct {
	OK           bool                   `json:"ok"`
	GroupID      string                 `json:"group_id"`
	LastGroupSeq int64                  `json:"last_group_seq"`
	Architect    architectPresenceView  `json:"architect"`
	Executors    []executorPresenceView `json:"executors"`
	Tasks        []taskPresenceView     `json:"tasks"`
}

// globalPresenceResponse 是 GET /api/v1/v3/presence 的聚合响应体。
type globalPresenceResponse struct {
	OK          bool                    `json:"ok"`
	GeneratedAt string                  `json:"generated_at"`
	Architect   architectPresenceView   `json:"architect"`
	Executors   []executorPresenceView  `json:"executors"`
	Groups      []groupPresenceResponse `json:"groups"`
}

// v3pParseTime 兼容解析 RFC3339Nano / RFC3339 / model.TimeFormat 时间戳。
func v3pParseTime(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, model.TimeFormat} {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// v3pFormatTime 以 RFC3339Nano 输出 UTC 时间戳。
func v3pFormatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// v3pLatestTimestamp 返回候选中可解析且最新的一项时间戳；都不可解析返回空串。
func v3pLatestTimestamp(values ...string) string {
	var latest time.Time
	for _, v := range values {
		if t, ok := v3pParseTime(v); ok && (latest.IsZero() || t.After(latest)) {
			latest = t
		}
	}
	return v3pFormatTime(latest)
}

// v3pLeaseHealthy 判断租约是否仍处于健康活跃态（未吊销且未过期）。
func v3pLeaseHealthy(lease *model.SessionLease, now time.Time) bool {
	if lease == nil || strings.TrimSpace(lease.RevokedAt) != "" {
		return false
	}
	exp, ok := v3pParseTime(lease.ExpiresAt)
	if !ok {
		return false
	}
	return exp.After(now)
}

// v3pTaskTerminal 判断任务是否已进入终态。
func v3pTaskTerminal(status model.TaskStatus) bool {
	return status == model.StatusDone || status == model.StatusCancelled
}

// v3pTaskActiveForPresence 判断任务是否属于「活跃待续」任务（用于 active_task_ids）。
func v3pTaskActiveForPresence(status model.TaskStatus) bool {
	switch status {
	case model.StatusPlanning, model.StatusPendingApproval, model.StatusApproved,
		model.StatusInProgress, model.StatusAwaitingWaveMerge, model.StatusRework,
		model.StatusEscalated:
		return true
	}
	return false
}

// v3pTaskWaitingGate 判断任务是否在等待审批/答复/Wave 审核。
func v3pTaskWaitingGate(status model.TaskStatus) bool {
	switch status {
	case model.StatusPendingApproval, model.StatusApproved, model.StatusAwaitingWaveMerge,
		model.StatusRework, model.StatusReady, model.StatusBlocked, model.StatusStaged,
		model.StatusManualHold:
		return true
	}
	return false
}

// v3pTaskCanNudge 判断任务是否允许发起「推它一下 / 故障重试」。
func v3pTaskCanNudge(task model.Task) bool {
	if strings.TrimSpace(task.SessionID) == "" {
		return false
	}
	switch task.Status {
	case model.StatusDone, model.StatusCancelled, model.StatusStaged, model.StatusBlocked, model.StatusManualHold:
		return false
	}
	return true
}

// v3pArchitectRecoveryPrompt 生成 0 Token 确定性架构师离线召回提示词。
func v3pArchitectRecoveryPrompt(gid, stageID, pendingSummary string, sinceSeq int64) string {
	if strings.TrimSpace(stageID) == "" {
		stageID = "-"
	}
	return fmt.Sprintf("[MaesGate 架构师离线召回] 任务组 %s，当前阶段 %s。\n待办摘要：%s\n持久游标 since_seq=%d。\n请执行：maesgate-agent task watch --group %s --since-seq %d --coalesce 10 --reconnect-grace 300 --once", gid, stageID, pendingSummary, sinceSeq, gid, sinceSeq)
}

// v3pExecutorRecoveryPrompt 生成 0 Token 确定性执行器上线/续跑提示词。
func v3pExecutorRecoveryPrompt(gid, taskID, executorID, status string) string {
	trace := "当前状态 " + status
	if strings.TrimSpace(taskID) == "" {
		return fmt.Sprintf("[MaesGate 执行器续跑] 任务组 %s，节点 %s，%s。\n请执行：maesgate-agent task watch --group %s --since-seq 0 --once 并续接未完成任务。", gid, executorID, trace, gid)
	}
	return fmt.Sprintf("[MaesGate 执行器续跑] 任务组 %s，任务 %s，节点 %s，%s。\n请执行：maesgate-agent task task-info %s --hub <hub-alias> --agent <agent-id> 后按契约续接。", gid, taskID, executorID, trace, taskID)
}

func v3pStageIDOrDash(stageID string) string {
	if strings.TrimSpace(stageID) == "" {
		return "-"
	}
	return stageID
}

// v3pPendingSummary 按持久快照确定性汇总待办摘要与当前 stage_id。
func v3pPendingSummary(snap *dag.V3GroupSnapshot) (string, string) {
	if snap == nil {
		return "", "stage_id=-; no snapshot"
	}
	stageID := ""
	for _, st := range snap.Stages {
		if st.Status != model.StageDone {
			stageID = st.StageID
			break
		}
	}
	if stageID == "" && len(snap.Stages) > 0 {
		stageID = snap.Stages[len(snap.Stages)-1].StageID
	}
	var pendingApproval, escalated, verifying, fixing, pendingReview, blockedWorkspace, blockedException int
	for _, t := range snap.Tasks {
		switch t.Status {
		case model.StatusPendingApproval:
			pendingApproval++
		case model.StatusEscalated:
			escalated++
		}
	}
	for _, st := range snap.Stages {
		switch st.Status {
		case model.StageVerifying:
			verifying++
		case model.StageVerifyFailedFixing:
			fixing++
		}
	}
	for _, w := range snap.Waves {
		switch w.Status {
		case model.WavePendingReview:
			pendingReview++
		case model.WaveBlockedWorkspace:
			blockedWorkspace++
		case model.WaveBlockedException:
			blockedException++
		}
	}
	readyToMerge := snap.Group.Status == model.GroupReadyToMerge
	summary := fmt.Sprintf("stage_id=%s; pending_approval=%d; pending_review_waves=%d; escalated_tasks=%d; verifying_stages=%d; fixing_stages=%d; blocked_workspace_waves=%d; blocked_exception_waves=%d; ready_to_merge=%t", v3pStageIDOrDash(stageID), pendingApproval, pendingReview, escalated, verifying, fixing, blockedWorkspace, blockedException, readyToMerge)
	return stageID, summary
}

// v3pFirstNonEmpty 返回第一个非空字符串（去空白后）。
func v3pFirstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// v3pArchitectSeenAt 返回架构师最近一次 API / watch 活动时间（数据库事件与内存记录取较新者）。
func (s *Server) v3pArchitectSeenAt(ctx context.Context, gid string) string {
	var dbSeen string
	if s.store != nil {
		_ = s.store.DB().QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at), '') FROM group_events WHERE group_id = ? AND actor_role = 'architect'`, gid).Scan(&dbSeen)
	}
	mem := s.hub.lastArchitectSeen(gid)
	return v3pLatestTimestamp(dbSeen, mem)
}

// v3pTaskExecutorID 按 Wave 绑定/任务字段推导任务归属执行器。
func v3pTaskExecutorID(task model.Task, waves []model.Wave, groupDefault string) string {
	for _, w := range waves {
		if w.StageID == task.StageID && w.WaveNumber == task.WaveNumber && strings.TrimSpace(w.WaveExecutor) != "" {
			return strings.TrimSpace(w.WaveExecutor)
		}
	}
	return strings.TrimSpace(v3pFirstNonEmpty(task.Executor, task.TargetExecutor, groupDefault))
}

// buildGroupPresence 组装指定大组的双端实时状态快照。
func (s *Server) buildGroupPresence(ctx context.Context, gid string) (*groupPresenceResponse, error) {
	now := time.Now().UTC()
	g, err := s.engine.GetGroup(ctx, gid)
	if err != nil {
		return nil, err
	}
	snap, err := s.engine.GetV3GroupSnapshot(ctx, gid)
	if err != nil {
		return nil, err
	}
	maxSeq, err := s.v3MaxGroupSeq(ctx, gid)
	if err != nil {
		return nil, err
	}
	stageID, pendingSummary := v3pPendingSummary(snap)
	archSeen := s.v3pArchitectSeenAt(ctx, gid)
	watchers := s.hub.groupWatcherCount(gid)
	archStatus := string(model.ArchitectPresenceOffline)
	if watchers > 0 {
		archStatus = string(model.ArchitectPresenceConnectedWatching)
	} else if seen, ok := v3pParseTime(archSeen); ok && now.Sub(seen) <= v3PresenceArchitectActiveWindow {
		archStatus = string(model.ArchitectPresenceActive)
	}
	archID := strings.TrimSpace(g.OwnerArchitect)
	if archID == "" {
		archID = "admin"
	}
	arch := architectPresenceView{
		ArchitectID:       archID,
		Status:            archStatus,
		ConnectedWatchers: watchers,
		LastSeenAt:        archSeen,
		RecoveryPrompt:    v3pArchitectRecoveryPrompt(gid, stageID, pendingSummary, maxSeq),
		PendingSummary:    pendingSummary,
	}

	// 执行器状态：先按任务归属聚合，再叠加 runtime state / 租约 / 在线注册表。
	execTasks := map[string][]model.Task{}
	execRuntime := map[string][]model.TaskRuntimeState{}
	execLeaseHealthy := map[string]bool{}
	tasksView := make([]taskPresenceView, 0, len(snap.Tasks))
	for _, task := range snap.Tasks {
		execID := v3pTaskExecutorID(task, snap.Waves, g.DefaultExecutor)
		if strings.TrimSpace(execID) != "" {
			execTasks[execID] = append(execTasks[execID], task)
		}
		var state *model.TaskRuntimeState
		if st, rErr := s.engine.GetRuntimeState(ctx, task.TaskID); rErr == nil && st != nil {
			state = st
		}
		if state != nil && strings.TrimSpace(execID) != "" {
			execRuntime[execID] = append(execRuntime[execID], *state)
		}
		leaseHealthy := false
		if strings.TrimSpace(task.SessionID) != "" {
			if lease, lErr := s.store.GetSessionLease(ctx, task.TaskID); lErr == nil && v3pLeaseHealthy(lease, now) {
				leaseHealthy = true
			}
		}
		if leaseHealthy && strings.TrimSpace(execID) != "" {
			execLeaseHealthy[execID] = true
		}
		execOnline := true
		if strings.TrimSpace(execID) != "" {
			execOnline = s.v3ExecutorOnline(ctx, execID)
		}
		taskExecStatus := v3pDeriveTaskExecStatus(task, state, execOnline)
		canContinue := (task.Status == model.StatusApproved || task.Status == model.StatusInProgress || task.Status == model.StatusRework) || (taskExecStatus == string(model.ExecutorRuntimeOffline) && v3pTaskActiveForPresence(task.Status))
		tasksView = append(tasksView, taskPresenceView{
			TaskID:             task.TaskID,
			ExecutorID:         execID,
			Status:             taskExecStatus,
			CanNudge:           v3pTaskCanNudge(task),
			CanTriggerContinue: canContinue,
			RecoveryPrompt:     v3pExecutorRecoveryPrompt(gid, task.TaskID, execID, taskExecStatus),
		})
	}

	execIDs := make([]string, 0, len(execTasks))
	for id := range execTasks {
		execIDs = append(execIDs, id)
	}
	// 大组默认执行器即使暂无任务也纳入状态展示。
	if def := strings.TrimSpace(g.DefaultExecutor); def != "" {
		if _, exists := execTasks[def]; !exists {
			execIDs = append(execIDs, def)
		}
	}
	sort.Strings(execIDs)
	executorsView := make([]executorPresenceView, 0, len(execIDs))
	for _, execID := range execIDs {
		tasksForExec := execTasks[execID]
		rts := execRuntime[execID]
		activeIDs := []string{}
		waitingCount, runningCount, failedCount, succeededCount, stalledCount := 0, 0, 0, 0, 0
		for _, task := range tasksForExec {
			switch task.Status {
			case model.StatusPlanning, model.StatusInProgress, model.StatusMerging:
				runningCount++
			case model.StatusDone:
				succeededCount++
			case model.StatusEscalated, model.StatusPlanRejected, model.StatusCancelled:
				failedCount++
			default:
				if v3pTaskWaitingGate(task.Status) {
					waitingCount++
				}
			}
			if v3pTaskActiveForPresence(task.Status) {
				activeIDs = append(activeIDs, task.TaskID)
			}
		}
		sort.Strings(activeIDs)
		lastHeartbeat := ""
		disconnectedCount := 0
		for _, rt := range rts {
			lastHeartbeat = v3pLatestTimestamp(lastHeartbeat, rt.LastHeartbeatAt)
			if rt.RuntimeStatus == model.RuntimeDisconnected {
				disconnectedCount++
			} else if rt.StalledEmitted {
				stalledCount++
			}
		}
		online := s.v3ExecutorOnline(ctx, execID)
		if rec, rErr := s.executors.Get(ctx, execID); rErr == nil && rec != nil {
			lastHeartbeat = v3pLatestTimestamp(lastHeartbeat, rec.LastSeenAt)
		}
		freshHeartbeat := false
		if hb, ok := v3pParseTime(lastHeartbeat); ok && now.Sub(hb) <= v3PresenceExecutorHeartbeatFreshFor {
			freshHeartbeat = true
		}
		status := string(model.ExecutorRuntimeWaitingGate)
		transient := false
		switch {
		case disconnectedCount > 0:
			status = string(model.ExecutorRuntimeOffline)
			transient = true
		case !online:
			status = string(model.ExecutorRuntimeOffline)
			transient = len(activeIDs) > 0 || freshHeartbeat
		case stalledCount > 0:
			status = string(model.ExecutorRuntimeStalled)
			if len(activeIDs) > 0 && !execLeaseHealthy[execID] {
				transient = true
			}
		case runningCount > 0:
			status = string(model.ExecutorRuntimeRunning)
		case len(activeIDs) > 0 && waitingCount > 0:
			status = string(model.ExecutorRuntimeWaitingGate)
		case len(activeIDs) > 0:
			status = string(model.ExecutorRuntimeWaitingGate)
		case succeededCount > 0:
			status = string(model.ExecutorRuntimeSucceeded)
		case failedCount > 0:
			status = string(model.ExecutorRuntimeFailed)
		}
		firstActive := ""
		if len(activeIDs) > 0 {
			firstActive = activeIDs[0]
		}
		executorsView = append(executorsView, executorPresenceView{
			ExecutorID:       execID,
			Status:           status,
			TransientOffline: transient,
			ActiveTaskIDs:    activeIDs,
			LastHeartbeatAt:  lastHeartbeat,
			RecoveryPrompt:   v3pExecutorRecoveryPrompt(gid, firstActive, execID, status),
		})
	}
	sort.Slice(tasksView, func(i, j int) bool { return tasksView[i].TaskID < tasksView[j].TaskID })
	return &groupPresenceResponse{
		OK:           true,
		GroupID:      gid,
		LastGroupSeq: maxSeq,
		Architect:    arch,
		Executors:    executorsView,
		Tasks:        tasksView,
	}, nil
}

// v3pDeriveTaskExecStatus 推导单个任务所对应的执行器实时状态。
func v3pDeriveTaskExecStatus(task model.Task, state *model.TaskRuntimeState, execOnline bool) string {
	if state != nil && state.RuntimeStatus == model.RuntimeDisconnected {
		return string(model.ExecutorRuntimeOffline)
	}
	if state != nil && state.StalledEmitted {
		return string(model.ExecutorRuntimeStalled)
	}
	switch task.Status {
	case model.StatusDone:
		return string(model.ExecutorRuntimeSucceeded)
	case model.StatusEscalated, model.StatusPlanRejected, model.StatusCancelled:
		return string(model.ExecutorRuntimeFailed)
	}
	if !execOnline && v3pTaskActiveForPresence(task.Status) {
		return string(model.ExecutorRuntimeOffline)
	}
	switch task.Status {
	case model.StatusPlanning, model.StatusInProgress, model.StatusMerging:
		return string(model.ExecutorRuntimeRunning)
	}
	if v3pTaskWaitingGate(task.Status) {
		return string(model.ExecutorRuntimeWaitingGate)
	}
	if v3pTaskActiveForPresence(task.Status) {
		return string(model.ExecutorRuntimeRunning)
	}
	return string(model.ExecutorRuntimeWaitingGate)
}

// publishPresenceUpdated 只向 UI/group 主题发布 presence_updated SSE 帧，
// 不写 group_events / events 持久表，也不触发 wake_session 语义唤醒。
func (s *Server) publishPresenceUpdated(gid, reason string) {
	gid = strings.TrimSpace(gid)
	if gid == "" || s.hub == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	presence, err := s.buildGroupPresence(ctx, gid)
	if err != nil {
		return
	}
	payload := struct {
		*groupPresenceResponse
		Reason string `json:"reason"`
		Event  string `json:"event"`
	}{presence, reason, "presence_updated"}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.hub.publishChannels([]string{eventChannelUI, "group:" + gid}, frame{name: "presence_updated", data: raw})
}

// v3pProbeCache 以 (server 实例 + group_id) 为键缓存架构师本机探针快照，
// 避免修改 Server 结构体引入额外字段。
var v3pProbeCache sync.Map

func v3pProbeCacheKey(s *Server, gid string) string {
	return fmt.Sprintf("%p:%s", s, gid)
}

func v3pProbeFresh(snap *architectProbeSnapshot, now time.Time) bool {
	if snap == nil {
		return false
	}
	if snap.StoredAt.IsZero() || now.Sub(snap.StoredAt) > v3PresenceArchitectProbeFreshFor {
		return false
	}
	return true
}

// handleV3GroupPresence 服务 GET /api/v1/v3/groups/{gid}/presence。
func (s *Server) handleV3GroupPresence(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	presence, err := s.buildGroupPresence(ctx, gid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, presence)
}

// handleV3GlobalPresence 服务 GET /api/v1/v3/presence，聚合全部大组的双端实时状态。
func (s *Server) handleV3GlobalPresence(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	out := globalPresenceResponse{
		OK:          true,
		GeneratedAt: model.Now(),
		Architect:   architectPresenceView{Status: string(model.ArchitectPresenceOffline), RecoveryPrompt: "", PendingSummary: ""},
		Executors:   []executorPresenceView{},
		Groups:      []groupPresenceResponse{},
	}
	execSeen := map[string]executorPresenceView{}
	for _, g := range groups {
		p, pErr := s.buildGroupPresence(ctx, g.GroupID)
		if pErr != nil {
			continue
		}
		out.Groups = append(out.Groups, *p)
		if out.Architect.ConnectedWatchers == 0 && p.Architect.ConnectedWatchers > 0 {
			out.Architect = p.Architect
		}
		for _, ev := range p.Executors {
			if prev, exists := execSeen[ev.ExecutorID]; !exists || ev.LastHeartbeatAt > prev.LastHeartbeatAt {
				execSeen[ev.ExecutorID] = ev
			}
		}
	}
	if out.Architect.ArchitectID == "" && len(out.Groups) > 0 {
		out.Architect.ArchitectID = out.Groups[0].Architect.ArchitectID
	}
	ids := make([]string, 0, len(execSeen))
	for id := range execSeen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out.Executors = append(out.Executors, execSeen[id])
	}
	writeJSON(w, http.StatusOK, out)
}

// architectProbeRequest 是 POST /api/v1/v3/groups/{gid}/architect-probe 的请求体。
type architectProbeRequest struct {
	Branch           string `json:"branch"`
	HeadSHA          string `json:"head_sha"`
	Dirty            bool   `json:"dirty"`
	DivergedFromBase bool   `json:"diverged_from_base"`
	ProbedAt         string `json:"probed_at"`
}

// handleV3ArchitectProbe 接收架构师本机 workspace status-probe 回报并缓存。
func (s *Server) handleV3ArchitectProbe(w http.ResponseWriter, r *http.Request) {
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	var in architectProbeRequest
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	branch := strings.TrimSpace(in.Branch)
	head := strings.TrimSpace(in.HeadSHA)
	if head != "" && !regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`).MatchString(head) {
		writeError(w, http.StatusBadRequest, "bad_request", "head_sha must be a valid hex commit sha")
		return
	}
	if len(branch) > 256 || len(head) > 128 {
		writeError(w, http.StatusBadRequest, "bad_request", "branch or head_sha too long")
		return
	}
	probedAt := strings.TrimSpace(in.ProbedAt)
	if probedAt == "" {
		probedAt = model.Now()
	} else if _, ok := v3pParseTime(probedAt); !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "probed_at must be RFC3339 timestamp")
		return
	}
	snap := &architectProbeSnapshot{
		Branch:           branch,
		HeadSHA:          strings.ToLower(head),
		Dirty:            in.Dirty,
		DivergedFromBase: in.DivergedFromBase,
		ProbedAt:         probedAt,
		StoredAt:         time.Now().UTC(),
	}
	v3pProbeCache.Store(v3pProbeCacheKey(s, gid), snap)
	s.publishPresenceUpdated(gid, "architect_probe")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"group_id":        gid,
		"probe_status":    "online",
		"architect_probe": snap,
	})
}

// landingPanelCommand 是收口面板的标准可复制命令项。
type landingPanelCommand struct {
	Mode        string `json:"mode"`
	Label       string `json:"label"`
	Command     string `json:"command"`
	Recommended bool   `json:"recommended"`
	Safe        bool   `json:"safe"`
	Reason      string `json:"reason"`
}

// diffStatsView 是相对只读 base 的变更统计。
type diffStatsView struct {
	FilesChanged int    `json:"files_changed"`
	Insertions   int    `json:"insertions"`
	Deletions    int    `json:"deletions"`
	DiffURL      string `json:"diff_url"`
}

// unlandedMergedGroupView 是同一项目下尚未落盘的 merged 大组摘要。
type unlandedMergedGroupView struct {
	GroupID          string `json:"group_id"`
	Title            string `json:"title"`
	MergedAt         string `json:"merged_at"`
	MergedCommitSHA  string `json:"merged_commit_sha"`
	RecommendedOrder int    `json:"recommended_order"`
}

// landingPanelResponse 是 GET /api/v1/v3/groups/{gid}/landing-panel 的响应体。
type landingPanelResponse struct {
	OK                   bool                      `json:"ok"`
	GroupID              string                    `json:"group_id"`
	GroupStatus          string                    `json:"group_status"`
	MergedRef            string                    `json:"merged_ref"`
	MergedCommitSHA      string                    `json:"merged_commit_sha"`
	BaseRef              string                    `json:"base_ref"`
	BaseCommitSHA        string                    `json:"base_commit_sha"`
	DiffStats            diffStatsView             `json:"diff_stats"`
	UnlandedMergedGroups []unlandedMergedGroupView `json:"unlanded_merged_groups"`
	ProbeStatus          string                    `json:"probe_status"`
	ArchitectProbe       architectProbeSnapshot    `json:"architect_probe"`
	Commands             []landingPanelCommand     `json:"commands"`
}

var (
	v3pInsertionsRe = regexp.MustCompile(`([0-9]+) insertion`)
	v3pDeletionsRe  = regexp.MustCompile(`([0-9]+) deletion`)
)

// parseDiffStatTotals 从 git diff --stat 汇总行解析插入与删除行数。
func parseDiffStatTotals(stat string) (int, int) {
	ins, del := 0, 0
	if m := v3pInsertionsRe.FindStringSubmatch(stat); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			ins = n
		}
	}
	if m := v3pDeletionsRe.FindStringSubmatch(stat); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			del = n
		}
	}
	return ins, del
}

// v3pGroupProjectID 读取大组的项目归属 ID（缺失时回退 group_id）。
func (s *Server) v3pGroupProjectID(ctx context.Context, gid string) string {
	projectID := ""
	if s.store != nil {
		_ = s.store.DB().QueryRowContext(ctx, `SELECT COALESCE(project_id, '') FROM groups WHERE group_id = ?`, gid).Scan(&projectID)
	}
	return managedRepoID(projectID, gid)
}

// v3pGroupMergedAt 返回大组进入 merged 状态的事件时间（缺失时回退 updated_at）。
func (s *Server) v3pGroupMergedAt(ctx context.Context, g model.Group) string {
	stamp := ""
	if s.store != nil {
		_ = s.store.DB().QueryRowContext(ctx,
			`SELECT COALESCE(MAX(created_at), '') FROM group_events WHERE group_id = ? AND event_type = 'group_merged'`,
			g.GroupID).Scan(&stamp)
	}
	return v3pFirstNonEmpty(stamp, g.UpdatedAt)
}

// handleV3LandingPanel 服务 GET /api/v1/v3/groups/{gid}/landing-panel。
func (s *Server) handleV3LandingPanel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	g, ok := s.v3CheckGroup(w, r, gid)
	if !ok || g == nil {
		return
	}
	now := time.Now().UTC()
	repoID := s.v3pGroupProjectID(ctx, gid)
	mergedRef := mgit.GroupMergedRef(gid)
	baseRef := mgit.GroupBaseRef(gid)
	mergedSHA := ""
	if sha, err := s.mgitStore.ResolveRef(ctx, repoID, mergedRef); err == nil {
		mergedSHA = strings.ToLower(strings.TrimSpace(sha))
	} else if !errors.Is(err, mgit.ErrRefNotFound) {
		s.v3WriteErr(w, err)
		return
	}
	baseSHA := strings.ToLower(strings.TrimSpace(g.BaseCommit))
	if baseSHA == "" {
		if sha, err := s.mgitStore.ResolveRef(ctx, repoID, baseRef); err == nil {
			baseSHA = strings.ToLower(strings.TrimSpace(sha))
		}
	}
	diffStats := diffStatsView{FilesChanged: 0, Insertions: 0, Deletions: 0, DiffURL: "/api/v1/groups/" + gid + "/diff"}
	if baseSHA != "" && mergedSHA != "" {
		if stat, err := s.mgitStore.DiffStat(ctx, repoID, baseSHA, mergedSHA); err == nil {
			stat = strings.TrimSpace(stat)
			diffStats.FilesChanged = countDiffStatFiles(stat)
			diffStats.Insertions, diffStats.Deletions = parseDiffStatTotals(stat)
		}
	}
	unlanded := s.v3pUnlandedMergedGroups(ctx, gid, repoID)
	probe := architectProbeSnapshot{}
	probeStatus := "offline"
	if raw, exists := v3pProbeCache.Load(v3pProbeCacheKey(s, gid)); exists {
		if snap, okCast := raw.(*architectProbeSnapshot); okCast && v3pProbeFresh(snap, now) {
			probe = *snap
			probeStatus = "online"
		}
	}
	commands := v3pLandingCommands(gid, probeStatus, probe)
	writeJSON(w, http.StatusOK, landingPanelResponse{
		OK:                   true,
		GroupID:              gid,
		GroupStatus:          string(g.Status),
		MergedRef:            mergedRef,
		MergedCommitSHA:      mergedSHA,
		BaseRef:              baseRef,
		BaseCommitSHA:        baseSHA,
		DiffStats:            diffStats,
		UnlandedMergedGroups: unlanded,
		ProbeStatus:          probeStatus,
		ArchitectProbe:       probe,
		Commands:             commands,
	})
}

// v3pUnlandedMergedGroups 列出同项目下所有尚未落盘的 merged 大组并给出建议合并顺序（按 merged_at 升序）。
func (s *Server) v3pUnlandedMergedGroups(ctx context.Context, gid, repoID string) []unlandedMergedGroupView {
	out := []unlandedMergedGroupView{}
	rows, err := s.store.DB().QueryContext(ctx,
		`SELECT group_id, title, updated_at FROM groups WHERE status = ? AND CASE WHEN project_id <> '' THEN project_id ELSE group_id END = ? ORDER BY updated_at ASC, group_id ASC`,
		string(model.GroupMerged), repoID)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	type candidate struct {
		groupID string
		title   string
		updated string
	}
	cands := []candidate{}
	for rows.Next() {
		var c candidate
		if scanErr := rows.Scan(&c.groupID, &c.title, &c.updated); scanErr != nil {
			continue
		}
		cands = append(cands, c)
	}
	if rows.Err() != nil {
		return out
	}
	order := 1
	for _, c := range cands {
		g, gErr := s.engine.GetGroup(ctx, c.groupID)
		mergedAt := c.updated
		if gErr == nil && g != nil {
			mergedAt = s.v3pGroupMergedAt(ctx, *g)
		}
		sha := ""
		if resolved, rErr := s.mgitStore.ResolveRef(ctx, repoID, mgit.GroupMergedRef(c.groupID)); rErr == nil {
			sha = strings.ToLower(strings.TrimSpace(resolved))
		}
		out = append(out, unlandedMergedGroupView{
			GroupID:          c.groupID,
			Title:            c.title,
			MergedAt:         mergedAt,
			MergedCommitSHA:  sha,
			RecommendedOrder: order,
		})
		order++
	}
	_ = gid
	return out
}

// v3pLandingCommands 按探针状态生成 3 场景标准可复制命令：仅当探针在线且干净未分叉时推荐 merge，
// 否则强制推荐 fetch-only。
func v3pLandingCommands(gid, probeStatus string, probe architectProbeSnapshot) []landingPanelCommand {
	mergeSafe := probeStatus == "online" && !probe.Dirty && !probe.DivergedFromBase
	mergeReason := "探针离线：请先用 fetch-only 安全拉取"
	if probeStatus == "online" {
		switch {
		case probe.Dirty:
			mergeReason = "工作区存在未提交改动，强制推荐 fetch-only 避免污染"
		case probe.DivergedFromBase:
			mergeReason = "当前分支相对 base 已分叉，强制推荐 fetch-only"
		default:
			mergeReason = "探针在线且工作区干净未分叉，可安全 merge"
		}
	}
	fetchReason := "默认安全：仅拉取为独立本地分支 maesgate-merged/" + gid + "，不触碰当前工作区"
	if !mergeSafe {
		fetchReason = "工作区存在变化/离线或分叉时强制推荐的安全方案"
	}
	diffReason := "审查优先：只读取相对 base 的完整 Diff，不改动工作区"
	return []landingPanelCommand{
		{
			Mode:        "merge",
			Label:       "选项 1：安全合入（merge）",
			Command:     "maesgate-agent git apply-merged " + gid + " --mode merge",
			Recommended: mergeSafe,
			Safe:        mergeSafe,
			Reason:      mergeReason,
		},
		{
			Mode:        "fetch-only",
			Label:       "选项 2：默认安全拉取（fetch-only）",
			Command:     "maesgate-agent git apply-merged " + gid + " --mode fetch-only",
			Recommended: !mergeSafe,
			Safe:        true,
			Reason:      fetchReason,
		},
		{
			Mode:        "diff",
			Label:       "选项 3：审查优先（diff）",
			Command:     "maesgate-agent git apply-merged " + gid + " --mode diff",
			Recommended: false,
			Safe:        true,
			Reason:      diffReason,
		},
	}
}

// cleanupJobView 是带复合 job_id 的清理作业视图（保留 model.CleanupJob 全部字段）。
type cleanupJobView struct {
	GroupID     string                 `json:"group_id"`
	NodeID      string                 `json:"node_id"`
	JobID       string                 `json:"job_id"`
	Signature   string                 `json:"signature"`
	Status      model.CleanupJobStatus `json:"status"`
	Attempts    int                    `json:"attempts"`
	NextRetryAt string                 `json:"next_retry_at"`
	LastError   string                 `json:"last_error"`
	AckedAt     string                 `json:"acked_at"`
	CreatedAt   string                 `json:"created_at"`
	UpdatedAt   string                 `json:"updated_at"`
}

func v3pCleanupJobID(gid, node string) string {
	return strings.TrimSpace(gid) + ":" + strings.TrimSpace(node)
}

// handleV3GroupCleanupJobs 服务 GET /api/v1/v3/groups/{gid}/cleanup-jobs。
func (s *Server) handleV3GroupCleanupJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	query := `SELECT group_id, node_id, signature, status, attempts, next_retry_at, last_error, acked_at, created_at, updated_at FROM cleanup_jobs WHERE group_id = ?`
	args := []any{gid}
	if status != "" && status != "all" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY created_at ASC, node_id ASC`
	rows, err := s.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	defer func() { _ = rows.Close() }()
	jobs := []cleanupJobView{}
	for rows.Next() {
		var j cleanupJobView
		var st string
		if scanErr := rows.Scan(&j.GroupID, &j.NodeID, &j.Signature, &st, &j.Attempts, &j.NextRetryAt, &j.LastError, &j.AckedAt, &j.CreatedAt, &j.UpdatedAt); scanErr != nil {
			s.v3WriteErr(w, scanErr)
			return
		}
		j.Status = model.CleanupJobStatus(st)
		j.JobID = v3pCleanupJobID(j.GroupID, j.NodeID)
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group_id": gid, "jobs": jobs})
}

// handleV3RetryCleanupJob 服务 POST /api/v1/v3/cleanup-jobs/{job_id}/retry。
// job_id 为复合格式 "<group_id>:<node_id>"；将失败或挂起作业重新置为 pending 并立即到期派发。
func (s *Server) handleV3RetryCleanupJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	jobID := strings.TrimSpace(r.PathValue("job_id"))
	parts := strings.SplitN(jobID, ":", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "job_id must be formatted as <group_id>:<node_id>")
		return
	}
	gid, nodeID := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	res, err := s.store.DB().ExecContext(ctx,
		`UPDATE cleanup_jobs SET status = ?, next_retry_at = '', last_error = ?, updated_at = ? WHERE group_id = ? AND node_id = ? AND status <> ?`,
		string(model.CleanupJobPending), strings.TrimSpace(in.Reason), model.Now(), gid, nodeID, string(model.CleanupJobAcked))
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if affected == 0 {
		writeError(w, http.StatusConflict, "not_retryable", "cleanup job not found or already acked")
		return
	}
	s.publishPresenceUpdated(gid, "cleanup_retry")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"job_id":   jobID,
		"group_id": gid,
		"node_id":  nodeID,
		"status":   string(model.CleanupJobPending),
		"requeued": true,
	})
}

// v3pHealthLease 判断任务当前是否持有健康活跃租约。
func (s *Server) v3pHealthLease(ctx context.Context, taskID string, now time.Time) (*model.SessionLease, bool) {
	lease, err := s.store.GetSessionLease(ctx, taskID)
	if err != nil || lease == nil {
		return nil, false
	}
	if !v3pLeaseHealthy(lease, now) {
		return lease, false
	}
	return lease, true
}

// handleV3TaskNudge 服务 POST /api/v1/v3/tasks/{tid}/nudge：受单活租约去重保护。
func (s *Server) handleV3TaskNudge(w http.ResponseWriter, r *http.Request) {
	s.v3pTaskControl(w, r, "nudge")
}

// handleV3TaskTriggerContinue 服务 POST /api/v1/v3/tasks/{tid}/trigger-continue。
func (s *Server) handleV3TaskTriggerContinue(w http.ResponseWriter, r *http.Request) {
	s.v3pTaskControl(w, r, "trigger-continue")
}

// v3pTaskControl 统一处理 nudge / trigger-continue：终态拒绝、租约健康去重、
// 故障或卡死时下发恢复信号并发布 wake_session。
func (s *Server) v3pTaskControl(w http.ResponseWriter, r *http.Request, action string) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	task, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, task.GroupID); !ok {
		return
	}
	var in struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, err := s.v3EnsureGroupNonTerminal(ctx, task.GroupID); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if v3pTaskTerminal(task.Status) {
		writeError(w, http.StatusConflict, "task_terminal", "task "+tid+" is terminal and cannot be controlled")
		return
	}
	if strings.TrimSpace(task.SessionID) == "" {
		writeError(w, http.StatusConflict, "no_session", "task "+tid+" has no bound session")
		return
	}
	now := time.Now().UTC()
	lease, healthy := s.v3pHealthLease(ctx, tid, now)
	if healthy && lease != nil && v3pLeaseUsableForCancel(lease, now) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          true,
			"task_id":     tid,
			"action":      action,
			"deduped":     true,
			"cooldown":    true,
			"reason":      "task holds a healthy active lease; nudge deduplicated",
			"lease_epoch": lease.LeaseEpoch,
			"status":      string(task.Status),
		})
		return
	}
	message := strings.TrimSpace(in.Message)
	if message == "" {
		if action == "trigger-continue" {
			message = "[MaesGate 触发继续] 执行器已掉线重连，请从持久游标续接任务 " + tid + "。"
		} else {
			message = autoNudgeMessage(task)
		}
	}
	state, seq, err := s.engine.RecordNudgeWithOptions(ctx, tid, message, false, false)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	fresh := task
	if latest, gErr := s.engine.GetTask(ctx, tid); gErr == nil && latest != nil {
		fresh = latest
	}
	s.publishWakeWithOptions(fresh, string(fresh.Status), seq, message, false)
	s.publishPresenceUpdated(task.GroupID, action)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     tid,
		"action":      action,
		"deduped":     false,
		"cooldown":    false,
		"nudge_count": state.NudgeCount,
		"message":     message,
		"seq":         seq,
		"status":      string(fresh.Status),
	})
}

// v3pLeaseUsableForCancel 判断租约是否健康可用（占位命名避免与未来控制语义混淆）。
func v3pLeaseUsableForCancel(lease *model.SessionLease, now time.Time) bool {
	return v3pLeaseHealthy(lease, now)
}
