package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/model"
)

// 阶段耗时重放使用的内部阶段标识。
const (
	stageNone = iota
	stagePlanning
	stageWaitApproval
	stageExecution
	stageWaitVerify
	stageRework
)

// GroupMetrics 基于 events 时间戳与任务/运行态记录，聚合某任务组的成本、阶段耗时与质量指标。
func (s *Store) GroupMetrics(ctx context.Context, groupID string) (*model.GroupMetrics, error) {
	var (
		metrics     model.GroupMetrics
		status      string
		maxTokens   int64
		maxDuration int64
	)
	row := s.db.QueryRowContext(ctx,
		`SELECT group_id, title, status, max_tokens, max_duration_sec FROM groups WHERE group_id = ?`, groupID)
	if err := row.Scan(&metrics.GroupID, &metrics.Title, &status, &maxTokens, &maxDuration); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: group %s", model.ErrNotFound, groupID)
		}
		return nil, fmt.Errorf("db: read group metrics %s: %w", groupID, err)
	}
	metrics.Status = model.GroupStatus(status)
	metrics.Tasks = []model.TaskMetrics{}

	tasks, err := s.listTaskMetrics(ctx, groupID)
	if err != nil {
		return nil, err
	}
	nudges, err := s.taskNudgeCounts(ctx, groupID)
	if err != nil {
		return nil, err
	}
	var taskSecTotal int64
	for i := range tasks {
		task := &tasks[i]
		stages, err := s.taskStageDurations(ctx, task.TaskID)
		if err != nil {
			return nil, err
		}
		task.Stages = stages
		task.NudgeCount = nudges[task.TaskID]
		task.FirstPass = task.Status == model.StatusDone && task.RejectCount == 0 && task.ReworkCount == 0

		metrics.TotalTasks++
		if task.Status == model.StatusDone {
			metrics.DoneTasks++
		}
		if task.FirstPass {
			metrics.FirstPassTasks++
		}
		metrics.TotalRejects += task.RejectCount
		metrics.TotalReworks += task.ReworkCount
		metrics.TotalNudges += task.NudgeCount
		metrics.Usage.InputTokens += task.Usage.InputTokens
		metrics.Usage.OutputTokens += task.Usage.OutputTokens
		metrics.Usage.CachedInputTokens += task.Usage.CachedInputTokens
		taskSecTotal += stages.TotalSec
	}
	metrics.Tasks = tasks
	if metrics.DoneTasks > 0 {
		metrics.FirstPassRate = float64(metrics.FirstPassTasks) / float64(metrics.DoneTasks)
	}
	if metrics.TotalTasks > 0 {
		metrics.AvgTaskSec = taskSecTotal / int64(metrics.TotalTasks)
	}
	totalDuration, err := s.groupDurationSec(ctx, groupID)
	if err != nil {
		return nil, err
	}
	metrics.TotalDurationSec = totalDuration

	// 预算校验：Token 预算按 input+output 计，耗时预算按组墙钟总历时计。
	totalTokens := metrics.Usage.InputTokens + metrics.Usage.OutputTokens
	reasons := []string{}
	if maxTokens > 0 && totalTokens > maxTokens {
		reasons = append(reasons, fmt.Sprintf("token budget exceeded: %d > %d", totalTokens, maxTokens))
	}
	if maxDuration > 0 && metrics.TotalDurationSec > maxDuration {
		reasons = append(reasons, fmt.Sprintf("duration budget exceeded: %ds > %ds", metrics.TotalDurationSec, maxDuration))
	}
	if len(reasons) > 0 {
		metrics.BudgetExceeded = true
		metrics.BudgetReason = strings.Join(reasons, "; ")
	}
	return &metrics, nil
}

// V3GroupMetricsSnapshot 是四层大组省额度指标与既有 GroupMetrics 的综合视图。
// 嵌入 *model.GroupMetrics 保持原有字段平铺兼容，不修改 model 包既有结构。
type V3GroupMetricsSnapshot struct {
	*model.GroupMetrics
	ArchitectWakeups     int64 `json:"architect_wakeups"`
	ApprovalRounds       int64 `json:"approval_rounds"`
	EstimatedInputTokens int64 `json:"estimated_input_tokens"`
	Gate1Rounds          int64 `json:"gate1_rounds"`
	Gate2Rounds          int64 `json:"gate2_rounds"`
	LastGroupSeq         int64 `json:"last_group_seq"`
}

// V3 省额度统计口径常量：
//   - ArchitectWakeups 仅统计架构设计 §6.3 定义的九类语义唤醒事件，
//     纯人工工作区预检失败（workspace_preflight_failed）与内部过程事件绝不计入；
//   - ApprovalRounds = Gate 1 批审轮次（plan_batch_approved）+ Gate 2 Wave 审批轮次（wave_approved）。
var (
	v3ArchitectWakeupEvents = map[string]bool{
		"plan_batch_ready":       true,
		"wave_ready_for_review":  true,
		"architect_task_ready":   true,
		"stage_verifying_ready":  true,
		"stage_verify_escalated": true,
		"wave_exception":         true,
		"wave_merge_escalated":   true,
		"executor_question":      true,
		"task_failed_escalated":  true,
	}
)

// GroupV3Metrics 返回大组省额度指标（架构师唤醒次数、审批轮次、估算输入 Token）与既有指标。
// EstimatedInputTokens 采用确定性无模型口径：组内任务规格字段与 group_events payload 总字节数
// 向上取整按 4 字节折算 Token，再叠加任务已上报记录的 input_tokens。
func (s *Store) GroupV3Metrics(ctx context.Context, groupID string) (*V3GroupMetricsSnapshot, error) {
	base, err := s.GroupMetrics(ctx, groupID)
	if err != nil {
		return nil, err
	}
	out := &V3GroupMetricsSnapshot{GroupMetrics: base}

	rows, err := s.db.QueryContext(ctx,
		`SELECT event_type, COUNT(*), COALESCE(SUM(LENGTH(payload_json)), 0) FROM group_events WHERE group_id = ? GROUP BY event_type`, groupID)
	if err != nil {
		return nil, fmt.Errorf("db: v3 group event metrics of %s: %w", groupID, err)
	}
	var eventBytes int64
	for rows.Next() {
		var (
			evType string
			count  int64
			bytesN int64
		)
		if err := rows.Scan(&evType, &count, &bytesN); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("db: scan v3 group event metrics of %s: %w", groupID, err)
		}
		eventBytes += bytesN
		if v3ArchitectWakeupEvents[evType] {
			out.ArchitectWakeups += count
		}
		switch evType {
		case "plan_batch_approved":
			out.Gate1Rounds += count
		case "wave_approved":
			out.Gate2Rounds += count
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("db: iterate v3 group event metrics of %s: %w", groupID, err)
	}
	_ = rows.Close()
	out.ApprovalRounds = out.Gate1Rounds + out.Gate2Rounds

	var maxSeq sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(group_seq) FROM group_events WHERE group_id = ?`, groupID).Scan(&maxSeq); err != nil {
		return nil, fmt.Errorf("db: max group_seq of %s: %w", groupID, err)
	}
	if maxSeq.Valid {
		out.LastGroupSeq = maxSeq.Int64
	}

	var specBytes, recordedInputTokens int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(LENGTH(title) + LENGTH(purpose) + LENGTH(goal) + LENGTH(notes) + LENGTH(impact_scope) + LENGTH(approved_scope_json) + LENGTH(coding_profile)), 0),
		        COALESCE(SUM(input_tokens), 0)
		   FROM tasks WHERE group_id = ?`, groupID).Scan(&specBytes, &recordedInputTokens); err != nil {
		return nil, fmt.Errorf("db: task input estimate of %s: %w", groupID, err)
	}
	out.EstimatedInputTokens = (eventBytes+specBytes+3)/4 + recordedInputTokens
	return out, nil
}

// listTaskMetrics 读取组内任务的基础度量列（不在此处计算阶段耗时，避免占用单连接）。
func (s *Store) listTaskMetrics(ctx context.Context, groupID string) ([]model.TaskMetrics, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, group_id, title, status, input_tokens, output_tokens, cached_input_tokens,
		        reject_count, rework_count
		   FROM tasks WHERE group_id = ? ORDER BY task_id`, groupID)
	if err != nil {
		return nil, fmt.Errorf("db: list task metrics of %s: %w", groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.TaskMetrics{}
	for rows.Next() {
		var (
			t     model.TaskMetrics
			state string
		)
		if err := rows.Scan(&t.TaskID, &t.GroupID, &t.Title, &state,
			&t.Usage.InputTokens, &t.Usage.OutputTokens, &t.Usage.CachedInputTokens,
			&t.RejectCount, &t.ReworkCount); err != nil {
			return nil, fmt.Errorf("db: scan task metrics of %s: %w", groupID, err)
		}
		t.Status = model.TaskStatus(state)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate task metrics of %s: %w", groupID, err)
	}
	return out, nil
}

// taskNudgeCounts 返回组内各任务的看门狗抽动次数（无运行态记录的任务不出现在 map 中）。
func (s *Store) taskNudgeCounts(ctx context.Context, groupID string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.task_id, s.nudge_count FROM task_runtime_state s
		   JOIN tasks t ON t.task_id = s.task_id
		  WHERE t.group_id = ?`, groupID)
	if err != nil {
		return nil, fmt.Errorf("db: nudge counts of %s: %w", groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var (
			taskID string
			count  int
		)
		if err := rows.Scan(&taskID, &count); err != nil {
			return nil, fmt.Errorf("db: scan nudge count of %s: %w", groupID, err)
		}
		out[taskID] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate nudge counts of %s: %w", groupID, err)
	}
	return out, nil
}

// groupDurationSec 以组内最早/最晚事件时间戳计算墙钟总历时（并发任务不重复计）。
func (s *Store) groupDurationSec(ctx context.Context, groupID string) (int64, error) {
	var first, last sql.NullString
	if err := s.db.QueryRowContext(ctx,
		`SELECT MIN(created_at), MAX(created_at) FROM events WHERE group_id = ?`, groupID).Scan(&first, &last); err != nil {
		return 0, fmt.Errorf("db: group duration of %s: %w", groupID, err)
	}
	if !first.Valid || !last.Valid {
		return 0, nil
	}
	start, okStart := parseEventTime(first.String)
	end, okEnd := parseEventTime(last.String)
	if !okStart || !okEnd {
		return 0, nil
	}
	return secondsBetween(start, end), nil
}

// taskStageDurations 按事件流重放单个任务的状态跃迁，确定性汇总各阶段耗时。
//
// 阶段映射：task_claimed→规划；plan_submitted→等审批；plan_rejected→回到规划；
// plan_approved/execution_started→施工；verify_submitted→等终验；rework_requested→返工；
// task_done/task_escalated/task_cancelled 结束当前阶段。人工重试后会从新的 task_claimed 重新累计。
func (s *Store) taskStageDurations(ctx context.Context, taskID string) (model.TaskStageDurations, error) {
	var stages model.TaskStageDurations
	rows, err := s.db.QueryContext(ctx,
		`SELECT event_type, created_at FROM events WHERE task_id = ? ORDER BY seq ASC`, taskID)
	if err != nil {
		return stages, fmt.Errorf("db: task events of %s: %w", taskID, err)
	}
	type taskEvent struct {
		eventType string
		createdAt string
	}
	events := []taskEvent{}
	for rows.Next() {
		var ev taskEvent
		if err := rows.Scan(&ev.eventType, &ev.createdAt); err != nil {
			_ = rows.Close()
			return stages, fmt.Errorf("db: scan task event of %s: %w", taskID, err)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return stages, fmt.Errorf("db: iterate task events of %s: %w", taskID, err)
	}
	_ = rows.Close()

	var (
		first, last time.Time
		hasTime     bool
		current     = stageNone
		stageStart  time.Time
	)
	addDuration := func(stage int, seconds int64) {
		if seconds <= 0 {
			return
		}
		switch stage {
		case stagePlanning:
			stages.PlanningSec += seconds
		case stageWaitApproval:
			stages.WaitApprovalSec += seconds
		case stageExecution:
			stages.ExecutionSec += seconds
		case stageWaitVerify:
			stages.WaitVerifySec += seconds
		case stageRework:
			stages.ReworkSec += seconds
		}
	}
	switchStage := func(next int, at time.Time) {
		if current != stageNone && current != next {
			addDuration(current, secondsBetween(stageStart, at))
		}
		if current != next {
			stageStart = at
		}
		current = next
	}
	for _, ev := range events {
		at, ok := parseEventTime(ev.createdAt)
		if !ok {
			continue
		}
		if !hasTime {
			first = at
			hasTime = true
		}
		last = at
		switch ev.eventType {
		case "task_claimed":
			switchStage(stagePlanning, at)
		case "plan_submitted":
			switchStage(stageWaitApproval, at)
		case "plan_rejected":
			switchStage(stagePlanning, at)
		case "plan_approved", "execution_started":
			switchStage(stageExecution, at)
		case "verify_submitted":
			switchStage(stageWaitVerify, at)
		case "rework_requested":
			switchStage(stageRework, at)
		case "task_done", "task_escalated", "task_cancelled":
			if current != stageNone {
				addDuration(current, secondsBetween(stageStart, at))
				current = stageNone
			}
		}
	}
	if current != stageNone {
		addDuration(current, secondsBetween(stageStart, last))
	}
	if hasTime {
		stages.TotalSec = secondsBetween(first, last)
	}
	return stages, nil
}

// parseEventTime 解析事件时间戳（兼容带小数的 RFC3339）。
func parseEventTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, true
	}
	if ts, err := time.Parse(model.TimeFormat, raw); err == nil {
		return ts, true
	}
	return time.Time{}, false
}

// secondsBetween 返回两时刻之间的整秒差，倒序或相等时返回 0。
func secondsBetween(start, end time.Time) int64 {
	if end.Before(start) {
		return 0
	}
	return int64(end.Sub(start) / time.Second)
}
