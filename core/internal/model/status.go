// Package model 定义 MaesGate 核心层的领域类型、状态常量与哨兵错误。
//
// 该包不依赖任何存储或 IO 设施，db 与 dag 两层共用这里的类型定义，
// 避免状态字面量在多层之间重复出现而漂移。
package model

// TaskStatus 是任务状态机的状态取值。
//
// 状态跃迁的唯一合法入口是 dag.Engine 的各个方法，禁止在别处直接拼写字符串，
// 因此这里用自定义字符串类型而不是裸 string。
type TaskStatus string

// 任务状态常量，取值与 SQLite tasks.status 列一一对应。
const (
	StatusStaged          TaskStatus = "staged"
	StatusBlocked         TaskStatus = "blocked"
	StatusReady           TaskStatus = "ready"
	StatusPlanning        TaskStatus = "planning"
	StatusPendingApproval TaskStatus = "pending_approval"
	StatusPlanRejected    TaskStatus = "plan_rejected"
	StatusApproved        TaskStatus = "approved"
	StatusInProgress      TaskStatus = "in_progress"
	// StatusAwaitingWaveMerge 表示任务已提交验证（verified_task_head_sha 已落库），等待所在 Wave 统一合入。
	StatusAwaitingWaveMerge TaskStatus = "awaiting_wave_merge"
	// StatusManualHold 是人工挂起态：仅可由 staged/ready 进入，由 release 恢复原态。
	StatusManualHold TaskStatus = "manual_hold"
	// StatusRework 表示任务被 request-rework 打回返工。
	StatusRework TaskStatus = "rework"
	// Deprecated: 旧版 v2.0 任务级待终验状态；四层模型使用 StatusAwaitingWaveMerge，由 G2/G3 清理。
	StatusPendingVerify TaskStatus = "pending_verify"
	// Deprecated: 旧版 v2.0 任务级合并中状态；四层模型由 Wave.merging 派生，由 G2/G3 清理。
	StatusMerging   TaskStatus = "merging"
	StatusDone      TaskStatus = "done"
	StatusEscalated TaskStatus = "escalated"
	StatusCancelled TaskStatus = "cancelled"
)

// String 便于日志与事件负载直接打印状态。
func (s TaskStatus) String() string { return string(s) }

// IsActive 判断任务是否仍占用执行器（用于断言“同一任务不得被两个会话同时施工”）。
func (s TaskStatus) IsActive() bool {
	switch s {
	case StatusPlanning, StatusPendingApproval, StatusApproved, StatusInProgress, StatusPendingVerify, StatusMerging:
		return true
	}
	return false
}

// GroupStatus 是任务组的状态取值。
type GroupStatus string

// 任务组状态常量。
const (
	GroupStaged GroupStatus = "staged"
	// GroupActive 表示大组已进入四层执行态（至少一个 Stage 正在推进）。
	GroupActive GroupStatus = "active"
	// GroupReadyToMerge 表示大组全部 Stage 完成、等待人工最终合并，可追加渐进 Stage。
	GroupReadyToMerge GroupStatus = "ready_to_merge"
	// GroupMerged 是大组最终合并终态，不可逆。
	GroupMerged    GroupStatus = "merged"
	GroupAbandoned GroupStatus = "abandoned"
	// Deprecated: 旧版 v2.0 大组执行中状态，四层模型使用 GroupActive，由 G2/G3 清理。
	GroupRunning GroupStatus = "running"
	// Deprecated: 旧版 v2.0 待合并状态，四层模型使用 GroupReadyToMerge，由 G2/G3 清理。
	GroupPendingMerge GroupStatus = "pending_merge"
	// Deprecated: 旧版链式接管冻结状态，四层模型改用 Stage/Wave 与串行链条约束，由 G2/G3 清理。
	GroupFrozen GroupStatus = "frozen"
	// Deprecated: 旧版 v2.0 完成状态，四层模型使用 GroupMerged，由 G2/G3 清理。
	GroupDone GroupStatus = "done"
)

// String 便于日志输出。
func (s GroupStatus) String() string { return string(s) }
