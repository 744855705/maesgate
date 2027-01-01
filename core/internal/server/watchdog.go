package server

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/config"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/model"
	"github.com/744855705/maesgate/core/internal/notify"
)

// 看门狗默认参数（Options 为 0 时按环境变量 / 默认值回退）。
const (
	defaultWatchdogTick         = 5 * time.Second
	defaultIdleGrace            = 25 * time.Second
	defaultNudgeCooldown        = 60 * time.Second
	defaultMaxAutoNudges        = 2
	defaultBridgeSilenceTimeout = 10 * time.Minute
	defaultRunningStallTimeout  = 15 * time.Minute
)

// watchdogConfig 是一次看门狗循环解析后的实际参数。
type watchdogConfig struct {
	tick                 time.Duration
	idleGrace            time.Duration
	nudgeCooldown        time.Duration
	maxAutoNudges        int
	bridgeSilenceTimeout time.Duration
	runningStallTimeout  time.Duration
}

// resolveWatchdogConfig 把 Options 的 0 值按统一配置（已叠加环境变量与默认值）回退。
//
// 优先级固定为 Options 显式覆盖 > config.Load（Env > config.json > Default），
// 这样既有测试用 Options 传入毫秒级阈值时仍可生效。
func resolveWatchdogConfig(opts Options, cfg config.Config) watchdogConfig {
	return watchdogConfig{
		tick: firstPositiveDuration(opts.WatchdogTick,
			msDuration(cfg.Watchdog.TickMS), defaultWatchdogTick),
		idleGrace: firstPositiveDuration(opts.IdleGrace,
			msDuration(cfg.Watchdog.IdleGraceMS), defaultIdleGrace),
		nudgeCooldown: firstPositiveDuration(opts.NudgeCooldown,
			msDuration(cfg.Watchdog.NudgeCooldownMS), defaultNudgeCooldown),
		maxAutoNudges: firstPositiveInt(opts.MaxAutoNudges,
			cfg.Watchdog.MaxAutoNudges, defaultMaxAutoNudges),
		bridgeSilenceTimeout: firstPositiveDuration(opts.BridgeSilenceTimeout,
			msDuration(cfg.Watchdog.BridgeSilenceMS), defaultBridgeSilenceTimeout),
		runningStallTimeout: firstPositiveDuration(opts.RunningStallTimeout,
			msDuration(cfg.Watchdog.RunningStallMS), defaultRunningStallTimeout),
	}
}

// msDuration 把配置里的毫秒值转成 Duration；0 或负数返回 0 交给上层回退默认值。
func msDuration(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// envMilliseconds 解析毫秒级环境变量；未设置或非法时返回 0（交由上层回退默认值）。
func envMilliseconds(name string) time.Duration {
	ms := envPositiveInt(name)
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// envPositiveInt 解析正整数环境变量；非法值返回 0。
func envPositiveInt(name string) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0
	}
	return value
}

// firstPositiveDuration 返回第一个正数时长。
func firstPositiveDuration(values ...time.Duration) time.Duration {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

// firstPositiveInt 返回第一个正整数。
func firstPositiveInt(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

// startWatchdog 启动后台防停摆巡检 goroutine；必须由 Server.Close 取消并等待退出。
func (s *Server) startWatchdog() {
	s.watchdogMu.Lock()
	defer s.watchdogMu.Unlock()
	s.startWatchdogLocked()
}

// startWatchdogLocked 在已持有 watchdogMu 的前提下启动巡检 goroutine。
func (s *Server) startWatchdogLocked() {
	cfg := resolveWatchdogConfig(s.opts, s.configSnapshot())
	s.setWatchdogConfig(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	s.watchdogCancel = cancel
	s.watchdogDone = make(chan struct{})
	go func() {
		defer close(s.watchdogDone)
		ticker := time.NewTicker(cfg.tick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runWatchdogSweep(ctx)
			}
		}
	}()
}

// restartWatchdog 在配置热更新后按新参数重启巡检 goroutine（tick 变更即时生效）。
func (s *Server) restartWatchdog() {
	s.watchdogMu.Lock()
	defer s.watchdogMu.Unlock()
	if s.watchdogCancel != nil {
		s.watchdogCancel()
		s.watchdogCancel = nil
	}
	if s.watchdogDone != nil {
		<-s.watchdogDone
		s.watchdogDone = nil
	}
	s.startWatchdogLocked()
}

// runWatchdogSweep 巡检一轮活跃任务运行态与待派发合并任务。
func (s *Server) runWatchdogSweep(ctx context.Context) {
	now := time.Now().UTC()
	s.reconcileQueuedMergeTasks(ctx, now)
	states, err := s.store.ListActiveRuntimeStates(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("watchdog list runtime states: %v", err)
		}
		return
	}
	for i := range states {
		if ctx.Err() != nil {
			return
		}
		s.checkWatchdogState(ctx, &states[i], now)
	}
}

const (
	mergeQueuedRedispatchAfter = 10 * time.Second
	mergeQueuedTimeout         = 2 * time.Minute
	mergeActiveTimeout         = 15 * time.Minute
)

// parseMergeTaskTime 解析合并任务时间戳（兼容 TimeFormat 与 RFC3339）。
func parseMergeTaskTime(stamp string) (time.Time, bool) {
	trimmed := strings.TrimSpace(stamp)
	if trimmed == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(model.TimeFormat, trimmed); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// reconcileQueuedMergeTasks 巡检合并任务中间态：
//   - queued 超过 10s 按 UpdatedAt 节流重投（不每 5s tick 盲清租约），超过 2m 置 failed 并回退源任务；
//   - dispatched/pushing 超过 15m 卡死则置 failed 并回退源任务。
func (s *Server) reconcileQueuedMergeTasks(ctx context.Context, now time.Time) {
	if s.store == nil || s.engine == nil {
		return
	}
	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		return
	}
	for i := range groups {
		if ctx.Err() != nil {
			return
		}
		group := groups[i]
		mergeTasks, err := s.store.ListMergeTasksByGroup(ctx, group.GroupID)
		if err != nil {
			continue
		}
		for _, mt := range mergeTasks {
			switch mt.Status {
			case "queued":
				s.reconcileQueuedMergeTask(ctx, &group, mt, now)
			case "dispatched", "pushing":
				s.reconcileActiveMergeTaskTimeout(ctx, mt, now)
			}
		}
	}
}

// reconcileQueuedMergeTask 处理单个 queued 合并任务的节流重投与 2m 超时。
func (s *Server) reconcileQueuedMergeTask(ctx context.Context, group *model.Group, mt db.MergeTask, now time.Time) {
	createdAt, ok := parseMergeTaskTime(mt.CreatedAt)
	if !ok {
		return
	}
	age := now.Sub(createdAt)
	if age < mergeQueuedRedispatchAfter {
		return
	}
	if age >= mergeQueuedTimeout {
		reason := fmt.Sprintf("合并任务 %s 超过 %s 未被执行器 %s 认领，已自动退出等待（可重新点击合并）",
			mt.MergeTaskID, mergeQueuedTimeout, firstNonEmpty(mt.ExecutorID, "(未指定)"))
		if s.failStaleMergeTask(ctx, mt, "queued", reason, now) {
			s.revertMergingTask(ctx, mt.SourceTaskID, reason)
		}
		return
	}
	// 仅对处于 pending_merge 等待人工合入的任务组重投；已完成/冻结/放弃/进行中的组不再重投合并会话。
	if group == nil || group.Status != model.GroupPendingMerge {
		return
	}
	lastAction, ok := parseMergeTaskTime(mt.UpdatedAt)
	if !ok {
		lastAction = createdAt
	}
	if now.Sub(lastAction) < mergeQueuedRedispatchAfter {
		return
	}
	// 10s 节流：仅在实际重投时刷新 updated_at 与租约，避免每个 tick 盲清租约重复开窗。
	res, err := s.store.DB().ExecContext(ctx,
		`UPDATE merge_tasks SET updated_at = ? WHERE merge_task_id = ? AND status = 'queued'`,
		model.FormatTime(now), mt.MergeTaskID)
	if err != nil {
		return
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return
	}
	if s.leases != nil {
		s.leases.release(mt.MergeTaskID)
	}
	repoID := managedRepoID(mt.ProjectID, mt.GroupID)
	branches := s.collectGroupMergeBranches(ctx, group.GroupID, repoID, nil)
	s.launchMergeTask(ctx, group, nil, mt, branches)
}

// reconcileActiveMergeTaskTimeout 处理 dispatched/pushing 卡死超限的合并任务并回退源任务。
func (s *Server) reconcileActiveMergeTaskTimeout(ctx context.Context, mt db.MergeTask, now time.Time) {
	updatedAt, ok := parseMergeTaskTime(mt.UpdatedAt)
	if !ok {
		updatedAt, ok = parseMergeTaskTime(mt.CreatedAt)
	}
	if !ok || now.Sub(updatedAt) < mergeActiveTimeout {
		return
	}
	reason := fmt.Sprintf("合并任务 %s 停留在 %s 超过 %s 未完成，已自动失败并回退源任务", mt.MergeTaskID, mt.Status, mergeActiveTimeout)
	if s.failStaleMergeTask(ctx, mt, mt.Status, reason, now) {
		s.revertMergingTask(ctx, mt.SourceTaskID, reason)
	}
}

// failStaleMergeTask 以状态条件更新原子收口过期合并任务，避免覆盖并发完成的回报。
func (s *Server) failStaleMergeTask(ctx context.Context, mt db.MergeTask, expectedStatus, reason string, now time.Time) bool {
	res, err := s.store.DB().ExecContext(ctx,
		`UPDATE merge_tasks SET status = 'failed', merge_commit = '', conflict_files_json = '[]', error = ?, merge_grant_hash = '', updated_at = ?
		 WHERE merge_task_id = ? AND status = ?`,
		reason, model.FormatTime(now), mt.MergeTaskID, expectedStatus)
	if err != nil {
		return false
	}
	if rows, _ := res.RowsAffected(); rows != 1 {
		return false
	}
	if s.leases != nil {
		s.leases.release(mt.MergeTaskID)
	}
	_ = s.appendClusterEvent(ctx, mt.GroupID, mt.SourceTaskID, "merge_task_failed", map[string]any{
		"merge_task_id": mt.MergeTaskID,
		"executor_id":   mt.ExecutorID,
		"status":        expectedStatus,
		"error":         reason,
	}, "system")
	s.publishNewEvents(ctx)
	return true
}

// watchdogTaskStatusEligible 判断任务是否处于执行端负责推进的状态。
func watchdogTaskStatusEligible(status model.TaskStatus) bool {
	switch status {
	case model.StatusReady, model.StatusPlanning, model.StatusApproved,
		model.StatusInProgress, model.StatusPlanRejected, model.StatusRework:
		return true
	}
	return false
}

// checkWatchdogState 按契约 5 条准入条件检查单个任务并执行自动抽动或停摆熔断。
func (s *Server) checkWatchdogState(ctx context.Context, state *model.TaskRuntimeState, now time.Time) {
	if state == nil {
		return
	}
	task, err := s.engine.GetTask(ctx, state.TaskID)
	if err != nil {
		return
	}
	if !watchdogTaskStatusEligible(task.Status) {
		return
	}
	// 未绑定会话或 gated 模式下尚未派发开树的 ready 任务不做自动抽动，避免发出空 session_id 的 wake_session。
	if strings.TrimSpace(task.SessionID) == "" ||
		(task.Status == model.StatusReady && strings.TrimSpace(task.WorktreePath) == "") {
		return
	}
	if s.hub.watcherCount(task.TaskID) > 0 || s.hasActiveObserver(ctx, task.TaskID) {
		return
	}
	cfg := s.watchdogSnapshot()

	// 额度/配额耗尽：架构师与系统绝不擅自换模型，立即暂停当前任务、阻塞本组后续派发并推送人工。
	if (state.RuntimeStatus == model.RuntimeError || state.RuntimeStatus == model.RuntimeIdle) &&
		classifyQuotaError(state.LastError) {
		if _, err := s.pauseGroupForQuota(ctx, task, state.LastError); err != nil && ctx.Err() == nil {
			s.logger.Printf("pause group %s for quota: %v", task.GroupID, err)
		}
		return
	}

	// 极端失联保底：已绑会话且心跳超时、尚未熔断 → 标 disconnected 并推一次 session_stalled。
	// 若守护进程刚重启（last_heartbeat_at 早于 s.started），从 s.started 起算宽限期，
	// 避免服务重上线 5 秒后就在桥接还没来得及重连时把所有旧任务误打成停摆/失联。
	if strings.TrimSpace(task.SessionID) != "" && strings.TrimSpace(state.LastHeartbeatAt) != "" && !state.StalledEmitted {
		if heartbeat, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(state.LastHeartbeatAt)); parseErr == nil {
			since := laterTime(heartbeat, s.started)
			if now.Sub(since) >= cfg.bridgeSilenceTimeout {
				reason := fmt.Sprintf("桥接心跳超过 %s 未更新（last_heartbeat_at=%s），标记会话失联", cfg.bridgeSilenceTimeout, state.LastHeartbeatAt)
				// 暂态掉线：仅更新实时 presence 并发布 UI 侧 presence_updated 帧，
				// 绝不写入架构师语义唤醒事件（session_stalled 也不是语义唤醒清单成员）。
				s.publishPresenceUpdated(task.GroupID, "transient_offline")
				s.stallSession(ctx, task, reason, true)
				return
			}
		}
	}

	// 运行中长耗时会话：只要桥接心跳仍存活且 runtime_status == running，即说明执行器进程/工具调用仍在进行中
	// （如全量竞态测试、长编译或长推理），绝不误判为 session_stalled（停摆需介入）；
	// 若桥接真实失联会由上方 bridgeSilenceTimeout 捕获，若回合结束停在 idle/error 会由下方 2 次自动轻推后熔断。
	if state.RuntimeStatus == model.RuntimeRunning {
		return
	}

	if state.RuntimeStatus != model.RuntimeIdle && state.RuntimeStatus != model.RuntimeError {
		return
	}
	if strings.TrimSpace(state.PendingInput) != "" {
		return
	}
	if !elapsedAtLeast(now, state.IdleSince, cfg.idleGrace) {
		return
	}
	if strings.TrimSpace(state.LastNudgedAt) != "" && !elapsedAtLeast(now, state.LastNudgedAt, cfg.nudgeCooldown) {
		return
	}
	if state.NudgeCount < cfg.maxAutoNudges {
		message := autoNudgeMessage(task)
		if strings.TrimSpace(message) == "" {
			return
		}
		_, seq, applied, nudgeErr := s.engine.RecordAutoNudgeIfEligible(ctx, task.TaskID, message, cfg.maxAutoNudges)
		if nudgeErr != nil {
			if ctx.Err() == nil {
				s.logger.Printf("watchdog auto nudge %s: %v", task.TaskID, nudgeErr)
			}
			return
		}
		if applied {
			s.publishNewEvents(ctx)
			fresh := task
			if latest, getErr := s.engine.GetTask(ctx, task.TaskID); getErr == nil && latest != nil {
				fresh = latest
			}
			s.publishWakeWithMessage(fresh, string(fresh.Status), seq, message)
		}
		return
	}
	// 网络不可达/Provider 不可用且 2 次自动推动仍失败：触发任务组唯一梯度恢复器。
	// 不触发普通停摆熔断；仅暂停故障任务并阻塞本组尚未开启的后续任务。
	if errText := firstNonEmptyText(state.LastError, task.EscalationReason); classifyNetworkOrProviderError(errText) {
		if _, err := s.startGroupBackoff(ctx, task, errText); err != nil {
			if ctx.Err() == nil {
				s.logger.Printf("start group backoff %s: %v", task.TaskID, err)
			}
		} else {
			return
		}
	}
	if !state.StalledEmitted {
		reason := fmt.Sprintf("自动轻推已达上限 %d 次仍处于 %s（末条摘要：%s）",
			state.NudgeCount, state.RuntimeStatus, firstNonEmptyText(state.LastAssistantExcerpt, "-"))
		s.stallSession(ctx, task, reason, false)
	}
}

// stallSession 记录停摆熔断并推 session_stalled；绝不回滚任何代码或 worktree。
func (s *Server) stallSession(ctx context.Context, task *model.Task, reason string, markDisconnected bool) {
	if task == nil {
		return
	}
	if _, _, err := s.engine.RecordSessionStalled(ctx, task.TaskID, reason, markDisconnected); err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("watchdog stall %s: %v", task.TaskID, err)
		}
		return
	}
	s.publishNewEvents(ctx)
	if !markDisconnected {
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, task.TaskID, "会话停摆，需架构师介入", reason)
	}
}

// elapsedAtLeast 判断 RFC3339 时间戳距今是否已达到阈值；空值/非法值返回 false。
func elapsedAtLeast(now time.Time, stamp string, threshold time.Duration) bool {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(stamp))
	if err != nil {
		return false
	}
	return now.Sub(parsed) >= threshold
}

// elapsedAtLeastSince 在 elapsedAtLeast 基础上以 floor（如守护进程启动时间）兜底，
// 防止服务停机/重启期间的时间差被算进在线超时。
func elapsedAtLeastSince(now time.Time, stamp string, floor time.Time, threshold time.Duration) bool {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(stamp))
	if err != nil {
		return false
	}
	return now.Sub(laterTime(parsed, floor)) >= threshold
}

// laterTime 返回两个时间点中较晚的一个（零值不参与比较）。
func laterTime(a, b time.Time) time.Time {
	if !b.IsZero() && b.After(a) {
		return b
	}
	return a
}

// autoNudgeMessage 按任务当前状态生成精准催动语（手动 nudge 留空时复用同一模板）。
func autoNudgeMessage(task *model.Task) string {
	if task == nil {
		return ""
	}
	switch task.Status {
	case model.StatusReady:
		return fmt.Sprintf("检测到会话已停止但尚未认领任务。请立即执行 `maesgate claim %s`，完成只读规划后调用 `maesgate submit-plan` 送审。", task.TaskID)
	case model.StatusPlanning, model.StatusPlanRejected:
		return fmt.Sprintf("检测到会话已停止且尚未提交施工计划。常规范围内决策请按稳妥默认写入方案，立即调用 `maesgate submit-plan %s ...` 并后台挂 `maesgate watch`。", task.TaskID)
	case model.StatusApproved:
		return fmt.Sprintf("已获一次性授权 `approval_id=%s` 但会话未继续。请立即执行 `maesgate start-execution %s --approval-id %s` 开始施工。", task.ApprovalID, task.TaskID, task.ApprovalID)
	case model.StatusInProgress, model.StatusRework:
		return fmt.Sprintf("检测到会话已停止但尚未交验。若在授权范围内已完成，请更新主仓 `delivery_report.md` 并调用 `maesgate submit-verify %s`；若遇到真实规格阻塞，请调用 `maesgate ask` 向架构师提问。", task.TaskID)
	}
	return fmt.Sprintf("检测到任务 %s（状态 %s）会话已停止，请执行 `maesgate watch %s` 查看裁决并继续推进。", task.TaskID, task.Status, task.TaskID)
}

// firstNonEmptyText 返回第一个非空字符串（本文件内部辅助）。
func firstNonEmptyText(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
