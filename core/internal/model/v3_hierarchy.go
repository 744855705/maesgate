// v3_hierarchy.go 定义 Group→Stage→Wave→Task 四层领域契约与跨存储可靠性类型。
// 本文件仅包含纯领域类型与纯函数状态迁移判定，严禁引入任何 IO 或外部依赖。
package model

// ---------------------------------------------------------------------------
// 状态与角色枚举（取值与 docs/ARCHITECTURE.md §5.1、§6.1.0、§6.2 一致）
// ---------------------------------------------------------------------------

// StageStatus 是阶段（Stage）状态。
type StageStatus string

const (
	StageStaged             StageStatus = "staged"
	StageRunning            StageStatus = "running"
	StageVerifying          StageStatus = "verifying"
	StageVerifyFailedFixing StageStatus = "verify_failed_fixing"
	StageDone               StageStatus = "done"
)

func (s StageStatus) String() string { return string(s) }

// StageFixSubStatus 是 verify_failed_fixing 下的互斥子态。
type StageFixSubStatus string

const (
	StageFixNone            StageFixSubStatus = ""
	StageFixAutoFixing      StageFixSubStatus = "auto_fixing"
	StageFixArchitectFixing StageFixSubStatus = "architect_fixing"
)

func (s StageFixSubStatus) String() string { return string(s) }

// WaveStatus 是批次（Wave）状态。
type WaveStatus string

const (
	WaveStaged            WaveStatus = "staged"
	WaveBlockedWorkspace  WaveStatus = "blocked_workspace"
	WaveActive            WaveStatus = "active"
	WaveMerging           WaveStatus = "merging"
	WaveConflictResolving WaveStatus = "conflict_resolving"
	WavePendingReview     WaveStatus = "pending_review"
	WaveBlockedException  WaveStatus = "blocked_exception"
	WaveDone              WaveStatus = "done"
)

func (s WaveStatus) String() string { return string(s) }

// WaveRole 是 Wave 的角色类型；同一 Wave 内严禁混排架构师与执行器任务。
type WaveRole string

const (
	WaveRoleArchitect WaveRole = "architect"
	WaveRoleExecutor  WaveRole = "executor"
)

func (r WaveRole) String() string { return string(r) }

// AssigneeRole 是任务执行主体角色。
type AssigneeRole string

const (
	AssigneeRoleArchitect AssigneeRole = "architect"
	AssigneeRoleExecutor  AssigneeRole = "executor"
)

func (r AssigneeRole) String() string { return string(r) }

// ErrorClass 区分基础设施异常与真实执行/代码失败（决定重试次数是否消耗）。
type ErrorClass string

const (
	ErrorClassInfraTransient   ErrorClass = "infra_transient"
	ErrorClassExecutionFailure ErrorClass = "execution_failure"
)

func (c ErrorClass) String() string { return string(c) }

// CredentialKind 是统一一次性审批凭据类型。
type CredentialKind string

const (
	CredentialKindPlanApproval CredentialKind = "plan_approval"
	CredentialKindWaveConflict CredentialKind = "wave_conflict"
	CredentialKindStageRepair  CredentialKind = "stage_repair"
)

func (k CredentialKind) String() string { return string(k) }

// OpIntentStatus 是持久操作意图日志状态。
type OpIntentStatus string

const (
	OpIntentPending   OpIntentStatus = "pending"
	OpIntentCommitted OpIntentStatus = "committed"
	OpIntentAborted   OpIntentStatus = "aborted"
)

func (s OpIntentStatus) String() string { return string(s) }

// CleanupJobStatus 是离线清理队列作业状态。
type CleanupJobStatus string

const (
	CleanupJobPending CleanupJobStatus = "pending"
	CleanupJobAcked   CleanupJobStatus = "acked"
	CleanupJobFailed  CleanupJobStatus = "failed"
)

func (s CleanupJobStatus) String() string { return string(s) }

// ArchitectPresenceStatus 是架构师实时在线状态（§6.2）。
type ArchitectPresenceStatus string

const (
	ArchitectPresenceConnectedWatching ArchitectPresenceStatus = "connected_watching"
	ArchitectPresenceActive            ArchitectPresenceStatus = "active"
	ArchitectPresenceOffline           ArchitectPresenceStatus = "offline"
)

func (s ArchitectPresenceStatus) String() string { return string(s) }

// ExecutorRuntimeStatus 是执行器实时运行状态（§6.2）。
type ExecutorRuntimeStatus string

const (
	ExecutorRuntimeRunning     ExecutorRuntimeStatus = "running"
	ExecutorRuntimeWaitingGate ExecutorRuntimeStatus = "waiting_gate"
	ExecutorRuntimeSucceeded   ExecutorRuntimeStatus = "succeeded"
	ExecutorRuntimeFailed      ExecutorRuntimeStatus = "failed"
	ExecutorRuntimeStalled     ExecutorRuntimeStatus = "stalled"
	ExecutorRuntimeOffline     ExecutorRuntimeStatus = "offline"
)

func (s ExecutorRuntimeStatus) String() string { return string(s) }

// ---------------------------------------------------------------------------
// 领域结构体（时间字段与既有 model 一致使用 RFC3339 UTC 字符串）
// ---------------------------------------------------------------------------

// Stage 是阶段元数据与三阶验收状态快照。StageBaseSHA 首次从 staged→running 时写死后永不覆写。
type Stage struct {
	StageID              string            `json:"stage_id"`
	GroupID              string            `json:"group_id"`
	Seq                  int               `json:"seq"`
	Title                string            `json:"title"`
	Status               StageStatus       `json:"status"`
	FixSubStatus         StageFixSubStatus `json:"fix_sub_status"`
	StageBaseSHA         string            `json:"stage_base_sha"`
	DocsOnly             bool              `json:"docs_only"`
	StageVerifyCommands  []string          `json:"stage_verify_commands"`
	AutoFixAttempts      int               `json:"auto_fix_attempts"`
	LastVerifiedGroupSHA string            `json:"last_verified_group_sha"`
	ReviewedCommitSHA    string            `json:"reviewed_commit_sha"`
	CreatedAt            string            `json:"created_at"`
	UpdatedAt            string            `json:"updated_at"`
}

// Wave 是纯角色批次栅栏（WaveRole=architect 或 executor，绝不混排）。
type Wave struct {
	WaveID           string     `json:"wave_id"`
	GroupID          string     `json:"group_id"`
	StageID          string     `json:"stage_id"`
	WaveNumber       int        `json:"wave_number"`
	WaveRole         WaveRole   `json:"wave_role"`
	WaveExecutor     string     `json:"wave_executor"`
	Status           WaveStatus `json:"status"`
	BlockedReason    string     `json:"blocked_reason"`
	WaveBaseSHA      string     `json:"wave_base_sha"`
	WaveCommitSHA    string     `json:"wave_commit_sha"`
	ConflictAttempts int        `json:"conflict_attempts"`
	CreatedAt        string     `json:"created_at"`
	UpdatedAt        string     `json:"updated_at"`
}

// OpIntent 是跨 SQLite/Git ref 多步变更的持久操作意图日志（Git CAS 前同事务写入）。
type OpIntent struct {
	OpID           string         `json:"op_id"`
	RequestID      string         `json:"request_id"`
	GroupID        string         `json:"group_id"`
	TaskID         string         `json:"task_id"`
	Kind           string         `json:"kind"`
	TargetRef      string         `json:"target_ref"`
	ExpectedOldSHA string         `json:"expected_old_sha"`
	ExpectedNewSHA string         `json:"expected_new_sha"`
	TargetState    string         `json:"target_state"`
	EventType      string         `json:"event_type"`
	PayloadJSON    string         `json:"payload_json"`
	Nonce          string         `json:"nonce"`
	Status         OpIntentStatus `json:"status"`
	LastError      string         `json:"last_error"`
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
}

// IdempotencyRecord 是写命令幂等键快照；重复 request_id 返回原快照而不覆盖。
type IdempotencyRecord struct {
	RequestID    string `json:"request_id"`
	GroupID      string `json:"group_id"`
	Operation    string `json:"operation"`
	ResponseJSON string `json:"response_json"`
	CreatedAt    string `json:"created_at"`
	ExpiresAt    string `json:"expires_at"`
}

// GroupEvent 是按大组单调递增 group_seq 的持久化事件，与状态迁移同一事务提交。
type GroupEvent struct {
	Seq         int64  `json:"seq"`
	GroupSeq    int64  `json:"group_seq"`
	GroupID     string `json:"group_id"`
	TaskID      string `json:"task_id"`
	EventType   string `json:"event_type"`
	PayloadJSON string `json:"payload_json"`
	ActorRole   string `json:"actor_role"`
	CreatedAt   string `json:"created_at"`
}

// CleanupJob 是离线清理队列记录（PK(group_id, node_id)），ACK 前持久保留。
type CleanupJob struct {
	GroupID     string           `json:"group_id"`
	NodeID      string           `json:"node_id"`
	Signature   string           `json:"signature"`
	Status      CleanupJobStatus `json:"status"`
	Attempts    int              `json:"attempts"`
	NextRetryAt string           `json:"next_retry_at"`
	LastError   string           `json:"last_error"`
	AckedAt     string           `json:"acked_at"`
	CreatedAt   string           `json:"created_at"`
	UpdatedAt   string           `json:"updated_at"`
}

// SessionLease 是执行会话单活租约；租约移交、过期、释放或吊销时递增 LeaseEpoch。
type SessionLease struct {
	TaskID      string `json:"task_id"`
	GroupID     string `json:"group_id"`
	SessionID   string `json:"session_id"`
	LeaseEpoch  int64  `json:"lease_epoch"`
	ExecutorID  string `json:"executor_id"`
	LeaseTTLSec int64  `json:"lease_ttl_sec"`
	HeartbeatAt string `json:"heartbeat_at"`
	ExpiresAt   string `json:"expires_at"`
	RevokedAt   string `json:"revoked_at"`
}

// ApprovalCredential 是统一一次性审批凭据，绑定会话、租约代数、预期基线与范围。
type ApprovalCredential struct {
	CredentialID      string         `json:"credential_id"`
	Kind              CredentialKind `json:"kind"`
	GroupID           string         `json:"group_id"`
	StageID           string         `json:"stage_id"`
	WaveID            string         `json:"wave_id"`
	TaskID            string         `json:"task_id"`
	SessionID         string         `json:"session_id"`
	LeaseEpoch        int64          `json:"lease_epoch"`
	ExpectedBaseSHA   string         `json:"expected_base_sha"`
	ApprovedScopeJSON string         `json:"approved_scope_json"`
	Attempt           int            `json:"attempt"`
	Nonce             string         `json:"nonce"`
	ExpiresAt         string         `json:"expires_at"`
	ConsumedAt        string         `json:"consumed_at"`
	ConsumedRef       string         `json:"consumed_ref"`
	ConsumedSHA       string         `json:"consumed_sha"`
	RevokedAt         string         `json:"revoked_at"`
	CreatedAt         string         `json:"created_at"`
}

// ---------------------------------------------------------------------------
// 终态判定与合法状态迁移纯函数（docs/ARCHITECTURE.md §6.1.0）
// ---------------------------------------------------------------------------

// IsTerminal 判断大组是否处于不可逆终态（merged / abandoned）。
func (s GroupStatus) IsTerminal() bool {
	return s == GroupMerged || s == GroupAbandoned
}

// IsTerminal 判断阶段是否处于不可逆终态（done）。
func (s StageStatus) IsTerminal() bool { return s == StageDone }

// IsTerminal 判断批次是否处于不可逆终态（done）。
func (s WaveStatus) IsTerminal() bool { return s == WaveDone }

// IsTerminal 判断任务是否处于不可逆终态（done / cancelled）。
func (s TaskStatus) IsTerminal() bool { return s == StatusDone || s == StatusCancelled }

// CanTransitionGroup 校验大组合法状态迁移。终态（merged/abandoned）禁止任何回写，包括原地自迁移。
func CanTransitionGroup(from, to GroupStatus) bool {
	if from.IsTerminal() || from == to {
		return false
	}
	switch from {
	case GroupStaged:
		return to == GroupActive || to == GroupAbandoned
	case GroupActive:
		return to == GroupReadyToMerge || to == GroupAbandoned
	case GroupReadyToMerge:
		return to == GroupMerged || to == GroupActive || to == GroupAbandoned
	}
	return false
}

// CanTransitionStage 校验阶段合法状态迁移。
func CanTransitionStage(from, to StageStatus) bool {
	if from.IsTerminal() || from == to {
		return false
	}
	switch from {
	case StageStaged:
		return to == StageRunning
	case StageRunning:
		return to == StageVerifying
	case StageVerifying:
		return to == StageDone || to == StageVerifyFailedFixing
	case StageVerifyFailedFixing:
		// auto_fixing 干净树复测通过回 verifying；architect_fixing 补 Wave 后 start-stage 回 running。
		return to == StageVerifying || to == StageRunning
	}
	return false
}

// CanTransitionWave 校验与角色无关的 Wave 状态迁移并集。
// 需要强制纯架构师/纯执行器路径约束时调用 CanTransitionWaveForRole。
func CanTransitionWave(from, to WaveStatus) bool {
	if from.IsTerminal() || from == to {
		return false
	}
	switch from {
	case WaveStaged:
		return to == WaveActive || to == WaveBlockedWorkspace
	case WaveBlockedWorkspace:
		return to == WaveActive
	case WaveActive:
		return to == WaveDone || to == WaveMerging || to == WaveStaged
	case WaveMerging:
		return to == WavePendingReview || to == WaveConflictResolving || to == WaveActive
	case WaveConflictResolving:
		return to == WavePendingReview || to == WaveBlockedException
	case WavePendingReview:
		return to == WaveDone || to == WaveActive
	case WaveBlockedException:
		// resolve-escalation：retry 回 conflict_resolving/active，skip 或 takeover 后无剩余任务回 done。
		return to == WaveConflictResolving || to == WaveActive || to == WaveDone
	}
	return false
}

// CanTransitionWaveForRole 按 Wave 角色校验状态迁移：
//   - 纯架构师 Wave（固定 1 任务）：staged → active → done，或 architect-abort --reassign 后 active → staged（重走 Gate 1）；
//     严禁进入 merging / pending_review 等执行器批审路径。
//   - 纯执行器 Wave：预检、合并、冲突与 pending_review 路径，不允许绕过合并直接 active → done，也不允许 active → staged。
func CanTransitionWaveForRole(role WaveRole, from, to WaveStatus) bool {
	if from.IsTerminal() || from == to {
		return false
	}
	switch role {
	case WaveRoleArchitect:
		switch from {
		case WaveStaged:
			return to == WaveActive
		case WaveActive:
			return to == WaveDone || to == WaveStaged
		}
		return false
	case WaveRoleExecutor:
		switch from {
		case WaveStaged:
			return to == WaveActive || to == WaveBlockedWorkspace
		case WaveBlockedWorkspace:
			return to == WaveActive
		case WaveActive:
			return to == WaveMerging
		case WaveMerging:
			return to == WavePendingReview || to == WaveConflictResolving || to == WaveActive
		case WaveConflictResolving:
			return to == WavePendingReview || to == WaveBlockedException
		case WavePendingReview:
			return to == WaveDone || to == WaveActive
		case WaveBlockedException:
			return to == WaveConflictResolving || to == WaveActive || to == WaveDone
		}
		return false
	}
	return false
}

// CanTransitionTask 校验任务四层状态机合法迁移（§6.1.0）。
// done / cancelled 绝对不可逆；manual_hold 仅从 staged/ready 进入且 release 只能回 staged/ready；
// 已废弃的 StatusPendingVerify / StatusMerging 不属于四层任务状态集合，不在新状态机边中放行。
func CanTransitionTask(from, to TaskStatus) bool {
	if from.IsTerminal() || from == to {
		return false
	}
	switch from {
	case StatusStaged:
		return to == StatusBlocked || to == StatusReady || to == StatusManualHold || to == StatusCancelled
	case StatusBlocked:
		return to == StatusReady || to == StatusCancelled
	case StatusReady:
		// ready → planning 为执行器 claim；ready → in_progress 为纯架构师任务 architect-begin。
		return to == StatusPlanning || to == StatusInProgress || to == StatusManualHold || to == StatusCancelled
	case StatusPlanning:
		return to == StatusPendingApproval || to == StatusCancelled
	case StatusPendingApproval:
		return to == StatusApproved || to == StatusPlanRejected || to == StatusCancelled
	case StatusPlanRejected:
		return to == StatusPlanning || to == StatusEscalated || to == StatusCancelled
	case StatusApproved:
		return to == StatusInProgress || to == StatusCancelled
	case StatusInProgress:
		// in_progress → done 仅用于纯架构师任务 architect-finish；执行器须经 awaiting_wave_merge。
		return to == StatusAwaitingWaveMerge || to == StatusDone || to == StatusEscalated || to == StatusCancelled
	case StatusAwaitingWaveMerge:
		return to == StatusDone || to == StatusRework || to == StatusPlanning || to == StatusCancelled
	case StatusRework:
		return to == StatusInProgress || to == StatusPlanning || to == StatusEscalated || to == StatusCancelled
	case StatusEscalated:
		// resolve-escalation(retry) 将 escalated 任务回 ready 或 rework。
		return to == StatusReady || to == StatusRework || to == StatusCancelled
	case StatusManualHold:
		return to == StatusStaged || to == StatusReady
	}
	return false
}
