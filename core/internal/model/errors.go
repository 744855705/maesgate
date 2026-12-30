package model

import (
	"errors"
	"time"
)

// 哨兵错误：调用方一律用 errors.Is 判定，禁止比较错误字符串。
var (
	// ErrCycleDetected 表示任务依赖图存在环（含自环），建组被拒绝。
	ErrCycleDetected = errors.New("maesgate: dependency cycle detected")

	// ErrUnknownDependency 表示 DependsOn 引用了本组之外或不存在的 TaskID。
	ErrUnknownDependency = errors.New("maesgate: unknown task dependency")

	// ErrInvalidTransition 表示当前状态不允许该动作（含 approval_id 不匹配）。
	ErrInvalidTransition = errors.New("maesgate: invalid state transition")

	// ErrDepsNotSatisfied 表示前置任务尚未全部完成，任务仍处于 blocked。
	ErrDepsNotSatisfied = errors.New("maesgate: dependencies not satisfied")

	// ErrAlreadyClaimed 表示任务已被另一个会话占用。
	ErrAlreadyClaimed = errors.New("maesgate: task already claimed by another session")

	// ErrNotFound 表示按 ID 查询不到任务/任务组/审批单。
	ErrNotFound = errors.New("maesgate: not found")

	// ErrDuplicateID 表示 TaskID 或 GroupID 已存在。
	ErrDuplicateID = errors.New("maesgate: duplicate id")

	// ErrGroupFrozen 表示任务组已被子任务组接管并完全冻结，禁止任何写或合并操作。
	ErrGroupFrozen = errors.New("maesgate: group is frozen")
)

// 审批单裁决取值（Approval.Decision）。
const (
	DecisionPending  = "pending"
	DecisionApproved = "approved"
	DecisionRejected = "rejected"
)

// 观察者状态取值（Observer.Status）。
const (
	ObserverActive   = "active"
	ObserverDetached = "detached"
)

// 升级单人工处置动作（dag.Engine.ResolveEscalation 的 action 参数）。
const (
	EscalationRetry  = "retry"
	EscalationCancel = "cancel"
)

// TimeFormat 是全项目统一的时间序列化格式：RFC3339，UTC 零时区。
//
// 固定 UTC 而非本地时区，保证 SQLite 文本列可直接按字符串字典序排序与比较。
const TimeFormat = "2006-01-02T15:04:05Z07:00"

// FormatTime 按 TimeFormat 输出 UTC 时间字符串。
func FormatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(TimeFormat)
}

// Now 返回按 TimeFormat 格式化的当前 UTC 时间，供各层写入 CreatedAt/UpdatedAt。
func Now() string { return FormatTime(time.Now()) }
