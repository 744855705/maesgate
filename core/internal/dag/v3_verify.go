package dag

// Stage verifying 三阶全量验收流水线（docs/ARCHITECTURE.md §5.1、§6.1.0、§6.1.1、§6.3、§7）。
// 本文件严格自包含：仅依赖 db/model/mgit 既有能力，不引用 v3_engine.go / v3_wave.go 的符号。
// 事务铁律：所有状态迁移、凭据签发/吊销与持久事件在同一 Store.InTx 内通过 *sql.Tx 直接执行 SQL，
// 绝不调用内部自建事务的 Store 方法（SQLite 单连接下嵌套开事务会死锁）。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// 三阶验收持久事件类型（group_events.event_type）。语义唤醒清单仅含 stage_verifying_ready 与 stage_verify_escalated。
const (
	V3EventStageVerifyInfraWait   = "stage_verify_infra_wait"
	V3EventStageChecksPassed      = "stage_checks_passed"
	V3EventStageAutoFixDispatched = "stage_auto_fix_dispatched"
	V3EventStageAutoFixCompleted  = "stage_auto_fix_completed"
	V3EventStageVerifyEscalated   = "stage_verify_escalated"
	V3EventStageVerifyingReady    = "stage_verifying_ready"
	V3EventStageSealed            = "stage_sealed"
	V3EventStageRejected          = "stage_rejected"
	V3EventGroupReadyToMerge      = "group_ready_to_merge"
)

// V3StageCheckResult.Outcome 与 V3StageAutoFixResult.Outcome 取值。
const (
	V3VerifyOutcomeInfraWaiting    = "infra_waiting"
	V3VerifyOutcomeChecksPassed    = "checks_passed"
	V3VerifyOutcomeAutoFixing      = "auto_fixing"
	V3VerifyOutcomeArchitectFixing = "architect_fixing"
	V3VerifyOutcomeAutoFixVerified = "auto_fix_verified"
	V3VerifyOutcomeReviewReady     = "review_ready"
)

// 验收护栏哨兵错误。
var (
	// ErrV3StageVerifyingPurity 表示 Stage 处于 verifying 纯洁验收态，拒绝追加 Wave/建任务/改代码。
	ErrV3StageVerifyingPurity = errors.New("dag: stage in verifying purity state forbids wave/task/code mutation")
	// ErrV3StageSealCAS 表示 seal-stage 三方 SHA（reviewed == last_verified == group HEAD）CAS 失配。
	ErrV3StageSealCAS = errors.New("dag: stage seal three-way SHA CAS mismatch")
	// ErrV3StageReviewInvalid 表示第二阶 helper_review 结构化报告不合法。
	ErrV3StageReviewInvalid = errors.New("dag: invalid stage helper review report")
)

const (
	v3VerifyMaxAutoFixAttempts = 2
	v3VerifyMaxSummaryLines    = 30
	v3VerifyMaxSummaryBytes    = 32 * 1024
	v3VerifyDefaultRepairTTL   = 30 * time.Minute
)

// ---------------------------------------------------------------------------
// 纯函数守卫与公共契约（供 T01/T03 在 add-wave / add-task / Gate 1 / 推送前调用）
// ---------------------------------------------------------------------------

// IsV3StageDocFile 判断路径是否属于纯文档文件（Markdown/文本/文档目录与根级说明文件）。
func IsV3StageDocFile(p string) bool {
	norm := v3VerifyNormalizePath(p)
	if norm == "" {
		return false
	}
	if strings.HasPrefix(norm, "docs/") || strings.HasPrefix(norm, "doc/") {
		return true
	}
	base := strings.ToLower(path.Base(norm))
	switch path.Ext(base) {
	case ".md", ".markdown", ".mdx", ".txt", ".rst", ".adoc":
		return true
	}
	switch base {
	case "readme", "license", "licence", "changelog", "contributing", "code_of_conduct":
		return true
	}
	return false
}

// IsV3StageDocsOnlyDiff 判断给定改动文件集合是否全部为文档文件（空集合视为 true）。
func IsV3StageDocsOnlyDiff(files []string) bool {
	for _, f := range files {
		if strings.TrimSpace(f) == "" {
			continue
		}
		if !IsV3StageDocFile(f) {
			return false
		}
	}
	return true
}

// ValidateV3StageVerifyCommands 校验非 docs_only Stage 必须声明非空 stage_verify_commands。
func ValidateV3StageVerifyCommands(docsOnly bool, commands []string) error {
	if !docsOnly && len(v3VerifyNonBlankStrings(commands)) == 0 {
		return fmt.Errorf("%w: non-docs_only stage requires non-empty stage_verify_commands", model.ErrInvalidTransition)
	}
	return nil
}

// EnsureV3StageNotVerifying 校验 Stage 不在 verifying 纯洁态且未终态；供改代码/禁建任务入口调用。
func EnsureV3StageNotVerifying(stage *model.Stage) error {
	if stage == nil {
		return fmt.Errorf("%w: stage is nil", model.ErrInvalidTransition)
	}
	if stage.Status == model.StageVerifying {
		return fmt.Errorf("%w: stage %s is verifying (pure acceptance phase)", ErrV3StageVerifyingPurity, stage.StageID)
	}
	if stage.Status.IsTerminal() {
		return fmt.Errorf("%w: stage %s is terminal (%s)", model.ErrInvalidTransition, stage.StageID, stage.Status)
	}
	return nil
}

// EnsureV3StageCodeChangeAllowed 禁止在 verifying 纯洁态或 done 终态直接改代码。
func EnsureV3StageCodeChangeAllowed(stage *model.Stage) error {
	return EnsureV3StageNotVerifying(stage)
}

// EnsureV3StageCanAddWave 校验是否允许追加 Wave：仅 staged 或 verify_failed_fixing(architect_fixing)；
// verifying 一律以 ErrV3StageVerifyingPurity 拒绝。
func EnsureV3StageCanAddWave(stage *model.Stage) error {
	if err := EnsureV3StageNotVerifying(stage); err != nil {
		return err
	}
	switch stage.Status {
	case model.StageStaged:
		return nil
	case model.StageVerifyFailedFixing:
		if stage.FixSubStatus == model.StageFixArchitectFixing {
			return nil
		}
		return fmt.Errorf("%w: stage %s in auto_fixing cannot append Wave manually", model.ErrInvalidTransition, stage.StageID)
	default:
		return fmt.Errorf("%w: stage %s status %s cannot append Wave", model.ErrInvalidTransition, stage.StageID, stage.Status)
	}
}

// EnsureV3StageCanAddTask 是 EnsureV3StageCanAddWave 的同义守卫，供 add-task 入口调用。
func EnsureV3StageCanAddTask(stage *model.Stage) error {
	return EnsureV3StageCanAddWave(stage)
}

// V3StageSealCASOK 纯函数校验 seal-stage 三方 SHA 一致且非空。
func V3StageSealCASOK(reviewedSHA, lastVerifiedSHA, currentGroupHeadSHA string) bool {
	r := strings.TrimSpace(reviewedSHA)
	l := strings.TrimSpace(lastVerifiedSHA)
	c := strings.TrimSpace(currentGroupHeadSHA)
	return r != "" && r == l && r == c
}

// AssertV3StageNotVerifying 读取持久化 Stage 并执行纯洁态守卫（供 add-task / 改代码控制接口前置调用）。
func (e *Engine) AssertV3StageNotVerifying(ctx context.Context, stageID string) error {
	st, err := e.v3VerifyGetStage(ctx, stageID)
	if err != nil {
		return err
	}
	return EnsureV3StageNotVerifying(st)
}

// AssertV3StageCanAddWave 读取持久化 Stage 并校验可追加 Wave/任务。
func (e *Engine) AssertV3StageCanAddWave(ctx context.Context, stageID string) error {
	st, err := e.v3VerifyGetStage(ctx, stageID)
	if err != nil {
		return err
	}
	return EnsureV3StageCanAddWave(st)
}

// LockV3StageBaseSHAOnce 首次写死 stage_base_sha（委托给底座幂等写死接口，后续调用绝不覆写）。
func (e *Engine) LockV3StageBaseSHAOnce(ctx context.Context, stageID, baseSHA string) (string, error) {
	if e == nil || e.store == nil {
		return "", errors.New("dag: engine store is nil")
	}
	return e.store.LockStageBaseSHAOnce(ctx, stageID, baseSHA)
}

// ---------------------------------------------------------------------------
// 输入/输出类型
// ---------------------------------------------------------------------------

// V3StageCheckInput 描述第一阶 run-stage-checks 回执。
// DiffFiles 为 stage_base_sha..group 实际改动文件；未显式给出且提供 MGit+RepoID 时由裸仓 InspectCommitDiff 计算。
type V3StageCheckInput struct {
	StageID       string              `json:"stage_id"`
	GroupID       string              `json:"group_id,omitempty"`
	GroupHeadSHA  string              `json:"group_head_sha,omitempty"`
	ErrorClass    model.ErrorClass    `json:"error_class,omitempty"`
	Passed        bool                `json:"passed"`
	ChecksPassed  bool                `json:"checks_passed,omitempty"`
	DiffFiles     []string            `json:"diff_files,omitempty"`
	ChangedFiles  []string            `json:"changed_files,omitempty"`
	FailedFiles   []string            `json:"failed_files,omitempty"`
	FailureOutput string              `json:"failure_output,omitempty"`
	Output        string              `json:"output,omitempty"`
	Message       string              `json:"message,omitempty"`
	Reason        string              `json:"reason,omitempty"`
	TaskID        string              `json:"task_id,omitempty"`
	SessionID     string              `json:"session_id,omitempty"`
	LeaseEpoch    int64               `json:"lease_epoch,omitempty"`
	ExecutorID    string              `json:"executor_id,omitempty"`
	TaskFiles     map[string][]string `json:"task_files,omitempty"`
	CredentialTTL time.Duration       `json:"-"`
	ActorRole     string              `json:"actor_role,omitempty"`
	MGit          *mgit.Store         `json:"-"`
	RepoID        string              `json:"repo_id,omitempty"`
	WaveID        string              `json:"wave_id,omitempty"`
}

// V3StageCheckResult 返回第一阶裁决后的 Stage 快照、结果类别与受限自动修复凭据。
type V3StageCheckResult struct {
	Stage                *model.Stage              `json:"stage"`
	Outcome              string                    `json:"outcome"`
	SuspectedTasks       []string                  `json:"suspected_tasks"`
	RepairCredential     *model.ApprovalCredential `json:"repair_credential,omitempty"`
	RepairApprovalID     string                    `json:"repair_approval_id,omitempty"`
	RepairRef            string                    `json:"repair_ref,omitempty"`
	LastVerifiedGroupSHA string                    `json:"last_verified_group_sha,omitempty"`
	Event                *model.GroupEvent         `json:"event,omitempty"`
}

// V3StageAutoFixCompleteInput 描述自动修复干净 verify-<sid> 树复测回执。
type V3StageAutoFixCompleteInput struct {
	StageID           string           `json:"stage_id"`
	GroupID           string           `json:"group_id,omitempty"`
	FixCommitSHA      string           `json:"fix_commit_sha"`
	CleanTreeVerified bool             `json:"clean_tree_verified"`
	VerifiedHeadSHA   string           `json:"verified_head_sha"`
	ErrorClass        model.ErrorClass `json:"error_class,omitempty"`
	DiffFiles         []string         `json:"diff_files,omitempty"`
	ChangedFiles      []string         `json:"changed_files,omitempty"`
	FailedFiles       []string         `json:"failed_files,omitempty"`
	FailureOutput     string           `json:"failure_output,omitempty"`
	Output            string           `json:"output,omitempty"`
	Message           string           `json:"message,omitempty"`
	Reason            string           `json:"reason,omitempty"`
	TaskID            string           `json:"task_id,omitempty"`
	SessionID         string           `json:"session_id,omitempty"`
	LeaseEpoch        int64            `json:"lease_epoch,omitempty"`
	ExecutorID        string           `json:"executor_id,omitempty"`
	CredentialTTL     time.Duration    `json:"-"`
	ActorRole         string           `json:"actor_role,omitempty"`
	MGit              *mgit.Store      `json:"-"`
	RepoID            string           `json:"repo_id,omitempty"`
}

// V3StageAutoFixResult 返回干净树复测后的裁决结果。
type V3StageAutoFixResult struct {
	Stage            *model.Stage              `json:"stage"`
	Outcome          string                    `json:"outcome"`
	RepairCredential *model.ApprovalCredential `json:"repair_credential,omitempty"`
	RepairApprovalID string                    `json:"repair_approval_id,omitempty"`
	RepairRef        string                    `json:"repair_ref,omitempty"`
	SuspectedTasks   []string                  `json:"suspected_tasks"`
	Event            *model.GroupEvent         `json:"event,omitempty"`
}

// V3StageReviewFinding 描述一条带 path:line 指针的语义验收发现。
type V3StageReviewFinding struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Severity string `json:"severity,omitempty"`
	Title    string `json:"title,omitempty"`
	Message  string `json:"message,omitempty"`
}

// Pointer 返回规范 path:line 指针。
func (f V3StageReviewFinding) Pointer() string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(f.Path), f.Line)
}

// V3StageHelperReviewInput 描述第二阶只读 helper_review 报告摘要。
type V3StageHelperReviewInput struct {
	StageID           string                 `json:"stage_id"`
	GroupID           string                 `json:"group_id,omitempty"`
	ReviewedCommitSHA string                 `json:"reviewed_commit_sha"`
	Summary           string                 `json:"summary"`
	Findings          []V3StageReviewFinding `json:"findings,omitempty"`
	FindingsPointer   string                 `json:"findings_pointer,omitempty"`
	ReportRef         string                 `json:"report_ref,omitempty"`
	ActorRole         string                 `json:"actor_role,omitempty"`
}

// V3StageHelperReviewResult 返回二阶报告落库结果（Stage 仍保持 verifying，等待第三阶架构师裁决）。
type V3StageHelperReviewResult struct {
	Stage        *model.Stage      `json:"stage"`
	Event        *model.GroupEvent `json:"event"`
	SummaryLines int               `json:"summary_lines"`
}

// ---------------------------------------------------------------------------
// 第一阶：机械全量检查 + 0 Token 归因 + 受限 2 轮自动修复凭据
// ---------------------------------------------------------------------------

// RecordV3StageCheckResult 处理第一阶回执：
//
//	a. infra_transient：保持 verifying、不递增 auto_fix_attempts、写基础设施等待事件；
//	b. docs_only / 空验证命令门禁 fail-closed → verify_failed_fixing(architect_fixing) + stage_verify_escalated；
//	c. 全绿 → 锚定 last_verified_group_sha = GroupHeadSHA，清空旧 reviewed_commit_sha 并写 stage_checks_passed；
//	d. 真实失败/超时 → 0 Token 归因 suspected_tasks，未达 2 轮转 auto_fixing 并签发排除测试与测试配置的 stage_repair 凭据，
//	   已达 2 轮转 architect_fixing 并写 stage_verify_escalated。
func (e *Engine) RecordV3StageCheckResult(ctx context.Context, input V3StageCheckInput) (*V3StageCheckResult, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("dag: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stageID := strings.TrimSpace(input.StageID)
	if stageID == "" {
		return nil, fmt.Errorf("%w: stage_id is required", model.ErrInvalidTransition)
	}
	pre, err := e.store.GetStage(ctx, stageID)
	if err != nil {
		return nil, err
	}
	groupID := strings.TrimSpace(input.GroupID)
	if groupID != "" && groupID != pre.GroupID {
		return nil, fmt.Errorf("%w: stage %s belongs to group %s, not %s", model.ErrInvalidTransition, stageID, pre.GroupID, groupID)
	}
	diffFiles, err := v3VerifyResolveDiffFiles(ctx, input.DiffFiles, input.ChangedFiles, input.MGit, input.RepoID, pre.StageBaseSHA, strings.TrimSpace(input.GroupHeadSHA))
	if err != nil {
		return nil, err
	}
	actor := v3VerifyActor(input.ActorRole)
	head := strings.TrimSpace(input.GroupHeadSHA)
	detail := v3VerifyFirstNonEmpty(input.Message, input.Reason)
	if detail == "" && strings.TrimSpace(input.FailureOutput+input.Output) != "" {
		detail = v3VerifyTail(strings.TrimSpace(input.FailureOutput+input.Output), 2048)
	}

	var out *V3StageCheckResult
	err = e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3VerifyLoadStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		gi, err := v3VerifyLoadGroupInfoTx(ctx, tx, st.GroupID)
		if err != nil {
			return err
		}
		if model.GroupStatus(gi.status).IsTerminal() {
			return fmt.Errorf("%w: group %s is terminal (%s)", model.ErrInvalidTransition, st.GroupID, gi.status)
		}
		if st.Status != model.StageVerifying {
			return fmt.Errorf("%w: RecordV3StageCheckResult requires verifying stage, got %s (%s)", model.ErrInvalidTransition, st.Status, st.FixSubStatus)
		}

		// a. 基础设施异常优先判定：绝不消耗自动修复次数。
		if input.ErrorClass == model.ErrorClassInfraTransient {
			msg := detail
			if msg == "" {
				msg = "infrastructure transient failure (node offline / network unreachable); waiting for reconnect"
			}
			ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageVerifyInfraWait, actor, map[string]any{
				"stage_id":          st.StageID,
				"group_id":          st.GroupID,
				"error_class":       string(model.ErrorClassInfraTransient),
				"auto_fix_attempts": st.AutoFixAttempts,
				"group_head_sha":    head,
				"message":           msg,
			})
			if evErr != nil {
				return evErr
			}
			out = &V3StageCheckResult{Stage: st, Outcome: V3VerifyOutcomeInfraWaiting, SuspectedTasks: []string{}, Event: ev}
			return nil
		}

		// b. 显式 docs_only 与 stage_verify_commands 门禁（fail-closed，不依赖 Passed 标志）。
		var gateReason string
		if !st.DocsOnly && len(v3VerifyNonBlankStrings(st.StageVerifyCommands)) == 0 {
			gateReason = "missing_stage_verify_commands"
		} else if st.DocsOnly && !IsV3StageDocsOnlyDiff(diffFiles) {
			gateReason = "docs_only_non_doc_diff"
		}
		if gateReason != "" {
			if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
				return err
			}
			updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
				Status:            ptrV3(model.StageVerifyFailedFixing),
				FixSubStatus:      ptrV3(model.StageFixArchitectFixing),
				ReviewedCommitSHA: ptrV3(""),
			})
			if uErr != nil {
				return uErr
			}
			gateMsg := detail
			if gateMsg == "" {
				gateMsg = gateReason
			}
			ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageVerifyEscalated, actor, map[string]any{
				"stage_id":          st.StageID,
				"group_id":          st.GroupID,
				"reason":            gateReason,
				"message":           gateMsg,
				"fix_sub_status":    string(model.StageFixArchitectFixing),
				"auto_fix_attempts": st.AutoFixAttempts,
				"diff_files":        diffFiles,
				"group_head_sha":    head,
			})
			if evErr != nil {
				return evErr
			}
			out = &V3StageCheckResult{Stage: updated, Outcome: V3VerifyOutcomeArchitectFixing, SuspectedTasks: []string{}, Event: ev}
			return nil
		}

		// c. 全量测试与静态门禁通过 → 锚定 last_verified_group_sha，清空旧 reviewed_commit_sha。
		if (input.Passed || input.ChecksPassed) && input.ErrorClass != model.ErrorClassExecutionFailure {
			if head == "" {
				return fmt.Errorf("%w: group_head_sha is required to anchor last_verified_group_sha", model.ErrInvalidTransition)
			}
			if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
				return err
			}
			updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
				LastVerifiedGroupSHA: ptrV3(head),
				ReviewedCommitSHA:    ptrV3(""),
				FixSubStatus:         ptrV3(model.StageFixNone),
			})
			if uErr != nil {
				return uErr
			}
			ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageChecksPassed, actor, map[string]any{
				"stage_id":                st.StageID,
				"group_id":                st.GroupID,
				"last_verified_group_sha": head,
				"group_head_sha":          head,
				"auto_fix_attempts":       st.AutoFixAttempts,
			})
			if evErr != nil {
				return evErr
			}
			out = &V3StageCheckResult{
				Stage: updated, Outcome: V3VerifyOutcomeChecksPassed, SuspectedTasks: []string{},
				LastVerifiedGroupSHA: head, Event: ev,
			}
			return nil
		}

		// d. 真实测试失败或超时：0 Token 确定性归因。
		logText := strings.TrimSpace(input.FailureOutput + "\n" + input.Output)
		suspected, sErr := v3VerifyAttributeTasks(ctx, tx, st.GroupID, st.StageID, input.TaskFiles, input.FailedFiles, logText)
		if sErr != nil {
			return sErr
		}
		if st.AutoFixAttempts < v3VerifyMaxAutoFixAttempts {
			attempt := st.AutoFixAttempts + 1
			whitelist := v3VerifyRepairWhitelist(diffFiles)
			scopeJSON, mErr := json.Marshal(whitelist)
			if mErr != nil {
				return mErr
			}
			expectedBase := head
			if expectedBase == "" {
				expectedBase = st.StageBaseSHA
			}
			taskID, sessionID, leaseEpoch, bErr := v3VerifyResolveRepairBindingTx(ctx, tx, input.TaskID, suspected, input.SessionID, input.LeaseEpoch)
			if bErr != nil {
				return bErr
			}
			cred, cErr := v3VerifyIssueCredentialTx(ctx, tx, model.ApprovalCredential{
				Kind:              model.CredentialKindStageRepair,
				GroupID:           st.GroupID,
				StageID:           st.StageID,
				WaveID:            strings.TrimSpace(input.WaveID),
				TaskID:            taskID,
				SessionID:         sessionID,
				LeaseEpoch:        leaseEpoch,
				ExpectedBaseSHA:   expectedBase,
				ApprovedScopeJSON: string(scopeJSON),
				Attempt:           attempt,
				ExpiresAt:         v3VerifyExpiry(input.CredentialTTL),
			})
			if cErr != nil {
				return cErr
			}
			updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
				Status:            ptrV3(model.StageVerifyFailedFixing),
				FixSubStatus:      ptrV3(model.StageFixAutoFixing),
				AutoFixAttempts:   &attempt,
				ReviewedCommitSHA: ptrV3(""),
			})
			if uErr != nil {
				return uErr
			}
			repairRef := mgit.RepairBranchRef(st.GroupID, st.StageID, attempt)
			ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, taskID, V3EventStageAutoFixDispatched, actor, map[string]any{
				"stage_id":           st.StageID,
				"group_id":           st.GroupID,
				"attempt":            attempt,
				"auto_fix_attempts":  attempt,
				"sub_status":         string(model.StageFixAutoFixing),
				"suspected_tasks":    suspected,
				"repair_approval_id": cred.CredentialID,
				"credential_id":      cred.CredentialID,
				"approved_scope":     whitelist,
				"repair_ref":         repairRef,
				"group_head_sha":     expectedBase,
				"detail":             detail,
			})
			if evErr != nil {
				return evErr
			}
			out = &V3StageCheckResult{
				Stage: updated, Outcome: V3VerifyOutcomeAutoFixing, SuspectedTasks: suspected,
				RepairCredential: cred, RepairApprovalID: cred.CredentialID, RepairRef: repairRef, Event: ev,
			}
			return nil
		}

		// 已达 2 次上限：直接转 architect_fixing 并唤醒架构师。
		if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
			return err
		}
		updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
			Status:            ptrV3(model.StageVerifyFailedFixing),
			FixSubStatus:      ptrV3(model.StageFixArchitectFixing),
			ReviewedCommitSHA: ptrV3(""),
		})
		if uErr != nil {
			return uErr
		}
		reasonMsg := detail
		if reasonMsg == "" {
			reasonMsg = "auto_fix_attempts reached limit (2)"
		}
		ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageVerifyEscalated, actor, map[string]any{
			"stage_id":          st.StageID,
			"group_id":          st.GroupID,
			"reason":            "auto_fix_attempts_exhausted",
			"message":           reasonMsg,
			"fix_sub_status":    string(model.StageFixArchitectFixing),
			"auto_fix_attempts": st.AutoFixAttempts,
			"suspected_tasks":   suspected,
		})
		if evErr != nil {
			return evErr
		}
		out = &V3StageCheckResult{Stage: updated, Outcome: V3VerifyOutcomeArchitectFixing, SuspectedTasks: suspected, Event: ev}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReportV3StageAutoFixScopeExceeded 在自动修复需要改清单外文件或测试/配置脚本时，跳过剩余重试立即转 architect_fixing。
func (e *Engine) ReportV3StageAutoFixScopeExceeded(ctx context.Context, stageID string, requestedFiles []string, reason string) (*model.Stage, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("dag: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stageID = strings.TrimSpace(stageID)
	if stageID == "" {
		return nil, fmt.Errorf("%w: stage_id is required", model.ErrInvalidTransition)
	}
	cleanReq := make([]string, 0, len(requestedFiles))
	seen := map[string]bool{}
	for _, f := range requestedFiles {
		p := v3VerifyNormalizePath(f)
		if p != "" && !seen[p] {
			seen[p] = true
			cleanReq = append(cleanReq, p)
		}
	}
	sort.Strings(cleanReq)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "scope_exceeded"
	}

	var out *model.Stage
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3VerifyLoadStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		if _, err := v3VerifyLoadGroupInfoTx(ctx, tx, st.GroupID); err != nil {
			return err
		}
		if st.Status != model.StageVerifyFailedFixing || st.FixSubStatus != model.StageFixAutoFixing {
			return fmt.Errorf("%w: scope_exceeded requires verify_failed_fixing(auto_fixing), got %s(%s)", model.ErrInvalidTransition, st.Status, st.FixSubStatus)
		}
		if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
			return err
		}
		updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
			FixSubStatus: ptrV3(model.StageFixArchitectFixing),
		})
		if uErr != nil {
			return uErr
		}
		if _, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageVerifyEscalated, "hub", map[string]any{
			"stage_id":          st.StageID,
			"group_id":          st.GroupID,
			"reason":            "scope_exceeded",
			"message":           reason,
			"requested_files":   cleanReq,
			"fix_sub_status":    string(model.StageFixArchitectFixing),
			"auto_fix_attempts": st.AutoFixAttempts,
		}); evErr != nil {
			return evErr
		}
		out = updated
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CompleteV3StageAutoFix 处理自动修复推送 C_fix 后的干净 verify-<sid> 树复测回执：
//   - 必须 CleanTreeVerified=true 且 VerifiedHeadSHA == FixCommitSHA，才更新 last_verified_group_sha = FixCommitSHA
//     并自动转回 verifying（二阶待只读 helper_review）；
//   - 复测失败：若剩余轮次未用尽则自动签发下一轮受限 stage_repair 凭据续修，否则转 architect_fixing 并唤醒架构师；
//   - infra_transient：保持 auto_fixing 且不计次。
func (e *Engine) CompleteV3StageAutoFix(ctx context.Context, input V3StageAutoFixCompleteInput) (*V3StageAutoFixResult, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("dag: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stageID := strings.TrimSpace(input.StageID)
	if stageID == "" {
		return nil, fmt.Errorf("%w: stage_id is required", model.ErrInvalidTransition)
	}
	pre, err := e.store.GetStage(ctx, stageID)
	if err != nil {
		return nil, err
	}
	diffFiles, err := v3VerifyResolveDiffFiles(ctx, input.DiffFiles, input.ChangedFiles, input.MGit, input.RepoID, pre.StageBaseSHA, strings.TrimSpace(input.FixCommitSHA))
	if err != nil {
		return nil, err
	}
	actor := v3VerifyActor(input.ActorRole)
	fixSHA := strings.TrimSpace(input.FixCommitSHA)
	if fixSHA == "" && input.ErrorClass != model.ErrorClassInfraTransient {
		return nil, fmt.Errorf("%w: fix_commit_sha is required", model.ErrInvalidTransition)
	}

	var out *V3StageAutoFixResult
	err = e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3VerifyLoadStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		if _, err := v3VerifyLoadGroupInfoTx(ctx, tx, st.GroupID); err != nil {
			return err
		}
		if st.Status != model.StageVerifyFailedFixing || st.FixSubStatus != model.StageFixAutoFixing {
			return fmt.Errorf("%w: CompleteV3StageAutoFix requires verify_failed_fixing(auto_fixing), got %s(%s)", model.ErrInvalidTransition, st.Status, st.FixSubStatus)
		}

		if input.ErrorClass == model.ErrorClassInfraTransient {
			ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageVerifyInfraWait, actor, map[string]any{
				"stage_id":          st.StageID,
				"group_id":          st.GroupID,
				"error_class":       string(model.ErrorClassInfraTransient),
				"phase":             "auto_fix_verify",
				"auto_fix_attempts": st.AutoFixAttempts,
				"message":           v3VerifyFirstNonEmpty(input.Message, input.Reason, "infrastructure transient failure during clean-tree retest"),
			})
			if evErr != nil {
				return evErr
			}
			out = &V3StageAutoFixResult{Stage: st, Outcome: V3VerifyOutcomeInfraWaiting, SuspectedTasks: []string{}, Event: ev}
			return nil
		}

		cleanOK := input.CleanTreeVerified && strings.TrimSpace(input.VerifiedHeadSHA) != "" && strings.TrimSpace(input.VerifiedHeadSHA) == fixSHA
		if cleanOK {
			if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
				return err
			}
			updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
				Status:               ptrV3(model.StageVerifying),
				FixSubStatus:         ptrV3(model.StageFixNone),
				LastVerifiedGroupSHA: ptrV3(fixSHA),
				ReviewedCommitSHA:    ptrV3(""),
			})
			if uErr != nil {
				return uErr
			}
			ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageAutoFixCompleted, actor, map[string]any{
				"stage_id":                st.StageID,
				"group_id":                st.GroupID,
				"fix_commit_sha":          fixSHA,
				"verified_head_sha":       strings.TrimSpace(input.VerifiedHeadSHA),
				"clean_tree_verified":     true,
				"last_verified_group_sha": fixSHA,
				"auto_fix_attempts":       st.AutoFixAttempts,
				"next_phase":              "helper_review",
			})
			if evErr != nil {
				return evErr
			}
			out = &V3StageAutoFixResult{Stage: updated, Outcome: V3VerifyOutcomeAutoFixVerified, SuspectedTasks: []string{}, Event: ev}
			return nil
		}

		// 复测未通过（含未满足干净树回执断言）。
		logText := strings.TrimSpace(input.FailureOutput + "\n" + input.Output)
		suspected, sErr := v3VerifyAttributeTasks(ctx, tx, st.GroupID, st.StageID, nil, input.FailedFiles, logText)
		if sErr != nil {
			return sErr
		}
		if st.AutoFixAttempts < v3VerifyMaxAutoFixAttempts {
			attempt := st.AutoFixAttempts + 1
			whitelist := v3VerifyRepairWhitelist(diffFiles)
			if len(whitelist) == 0 {
				// 未重复传 DiffFiles 时沿用上一轮已限定的业务白名单（绝不放宽范围）。
				var prevScope string
				if qErr := tx.QueryRowContext(ctx,
					`SELECT approved_scope_json FROM approval_credentials WHERE stage_id = ? AND kind = ? ORDER BY attempt DESC, created_at DESC LIMIT 1`,
					st.StageID, string(model.CredentialKindStageRepair)).Scan(&prevScope); qErr == nil {
					var arr []string
					if json.Unmarshal([]byte(prevScope), &arr) == nil {
						whitelist = v3VerifyRepairWhitelist(arr)
					}
				}
			}
			scopeJSON, mErr := json.Marshal(whitelist)
			if mErr != nil {
				return mErr
			}
			expectedBase := fixSHA
			if expectedBase == "" {
				expectedBase = st.StageBaseSHA
			}
			if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
				return err
			}
			taskID, sessionID, leaseEpoch, bErr := v3VerifyResolveRepairBindingTx(ctx, tx, input.TaskID, suspected, input.SessionID, input.LeaseEpoch)
			if bErr != nil {
				return bErr
			}
			cred, cErr := v3VerifyIssueCredentialTx(ctx, tx, model.ApprovalCredential{
				Kind:              model.CredentialKindStageRepair,
				GroupID:           st.GroupID,
				StageID:           st.StageID,
				TaskID:            taskID,
				SessionID:         sessionID,
				LeaseEpoch:        leaseEpoch,
				ExpectedBaseSHA:   expectedBase,
				ApprovedScopeJSON: string(scopeJSON),
				Attempt:           attempt,
				ExpiresAt:         v3VerifyExpiry(input.CredentialTTL),
			})
			if cErr != nil {
				return cErr
			}
			updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
				AutoFixAttempts:   &attempt,
				ReviewedCommitSHA: ptrV3(""),
			})
			if uErr != nil {
				return uErr
			}
			repairRef := mgit.RepairBranchRef(st.GroupID, st.StageID, attempt)
			ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, taskID, V3EventStageAutoFixDispatched, actor, map[string]any{
				"stage_id":           st.StageID,
				"group_id":           st.GroupID,
				"attempt":            attempt,
				"auto_fix_attempts":  attempt,
				"sub_status":         string(model.StageFixAutoFixing),
				"suspected_tasks":    suspected,
				"repair_approval_id": cred.CredentialID,
				"credential_id":      cred.CredentialID,
				"approved_scope":     whitelist,
				"repair_ref":         repairRef,
				"detail":             v3VerifyFirstNonEmpty(input.Message, input.Reason, "clean-tree retest failed"),
			})
			if evErr != nil {
				return evErr
			}
			out = &V3StageAutoFixResult{
				Stage: updated, Outcome: V3VerifyOutcomeAutoFixing, SuspectedTasks: suspected,
				RepairCredential: cred, RepairApprovalID: cred.CredentialID, RepairRef: repairRef, Event: ev,
			}
			return nil
		}

		if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
			return err
		}
		updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
			FixSubStatus:      ptrV3(model.StageFixArchitectFixing),
			ReviewedCommitSHA: ptrV3(""),
		})
		if uErr != nil {
			return uErr
		}
		ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageVerifyEscalated, actor, map[string]any{
			"stage_id":            st.StageID,
			"group_id":            st.GroupID,
			"reason":              "auto_fix_attempts_exhausted",
			"fix_sub_status":      string(model.StageFixArchitectFixing),
			"auto_fix_attempts":   st.AutoFixAttempts,
			"fix_commit_sha":      fixSHA,
			"verified_head_sha":   strings.TrimSpace(input.VerifiedHeadSHA),
			"clean_tree_verified": input.CleanTreeVerified,
			"message":             v3VerifyFirstNonEmpty(input.Message, input.Reason, "clean-tree retest failed after 2 attempts"),
			"suspected_tasks":     suspected,
		})
		if evErr != nil {
			return evErr
		}
		out = &V3StageAutoFixResult{Stage: updated, Outcome: V3VerifyOutcomeArchitectFixing, SuspectedTasks: suspected, Event: ev}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 第二阶：强制只读 helper_review 报告落库（绝不越权直接打回 Stage）
// ---------------------------------------------------------------------------

// RecordV3StageHelperReview 校验 reviewed_commit_sha 与 ≤30 行结论 + findings 指针，
// 持久化 reviewed_commit_sha 并写 stage_verifying_ready 唤醒架构师 1 次；Stage 始终保持 verifying。
func (e *Engine) RecordV3StageHelperReview(ctx context.Context, input V3StageHelperReviewInput) (*V3StageHelperReviewResult, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("dag: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stageID := strings.TrimSpace(input.StageID)
	revSHA := strings.TrimSpace(input.ReviewedCommitSHA)
	if stageID == "" {
		return nil, fmt.Errorf("%w: stage_id is required", model.ErrInvalidTransition)
	}
	if revSHA == "" {
		return nil, fmt.Errorf("%w: reviewed_commit_sha is required", ErrV3StageReviewInvalid)
	}
	summary := strings.TrimSpace(input.Summary)
	if summary == "" || len(summary) > v3VerifyMaxSummaryBytes {
		return nil, fmt.Errorf("%w: summary must be non-empty and <= %d bytes", ErrV3StageReviewInvalid, v3VerifyMaxSummaryBytes)
	}
	nonBlankLines := 0
	for _, ln := range strings.Split(strings.ReplaceAll(summary, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(ln) != "" {
			nonBlankLines++
		}
	}
	if nonBlankLines == 0 || nonBlankLines > v3VerifyMaxSummaryLines {
		return nil, fmt.Errorf("%w: summary conclusion must have 1..%d non-empty lines, got %d", ErrV3StageReviewInvalid, v3VerifyMaxSummaryLines, nonBlankLines)
	}
	findingsPtr := strings.TrimSpace(input.FindingsPointer)
	if findingsPtr == "" {
		findingsPtr = strings.TrimSpace(input.ReportRef)
	}
	if findingsPtr == "" && len(input.Findings) == 0 {
		return nil, fmt.Errorf("%w: findings_pointer or structured findings required", ErrV3StageReviewInvalid)
	}
	pointers := make([]string, 0, len(input.Findings))
	for i, f := range input.Findings {
		fp := v3VerifyNormalizePath(f.Path)
		if fp == "" || f.Line <= 0 {
			return nil, fmt.Errorf("%w: findings[%d] requires path and positive line", ErrV3StageReviewInvalid, i)
		}
		if len(pointers) < 50 {
			pointers = append(pointers, f.Pointer())
		}
	}

	var out *V3StageHelperReviewResult
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3VerifyLoadStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		if _, err := v3VerifyLoadGroupInfoTx(ctx, tx, st.GroupID); err != nil {
			return err
		}
		if st.Status != model.StageVerifying {
			return fmt.Errorf("%w: helper review only accepted in verifying stage, got %s(%s)", model.ErrInvalidTransition, st.Status, st.FixSubStatus)
		}
		lastVerified := strings.TrimSpace(st.LastVerifiedGroupSHA)
		if lastVerified == "" || lastVerified != revSHA {
			return fmt.Errorf("%w: reviewed_commit_sha %q must equal last_verified_group_sha %q (run stage 1 on current group HEAD first)", model.ErrInvalidTransition, revSHA, lastVerified)
		}
		updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
			ReviewedCommitSHA: ptrV3(revSHA),
		})
		if uErr != nil {
			return uErr
		}
		ev, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageVerifyingReady, v3VerifyActor(input.ActorRole), map[string]any{
			"stage_id":                st.StageID,
			"group_id":                st.GroupID,
			"reviewed_commit_sha":     revSHA,
			"last_verified_group_sha": lastVerified,
			"summary":                 summary,
			"summary_lines":           nonBlankLines,
			"findings_pointer":        findingsPtr,
			"findings_count":          len(input.Findings),
			"finding_pointers":        pointers,
		})
		if evErr != nil {
			return evErr
		}
		out = &V3StageHelperReviewResult{Stage: updated, Event: ev, SummaryLines: nonBlankLines}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 第三阶：架构师精验封口与打回
// ---------------------------------------------------------------------------

// SealV3Stage 在单事务内 CAS 硬校验 Stage 处于 verifying 且 reviewed == last_verified == currentGroupHeadSHA，
// 通过后 Stage 置 done；若同大组全部 Stage 均 done 自动将大组 active → ready_to_merge 并写持久事件。
func (e *Engine) SealV3Stage(ctx context.Context, stageID string, currentGroupHeadSHA string) (*model.Stage, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("dag: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stageID = strings.TrimSpace(stageID)
	if stageID == "" {
		return nil, fmt.Errorf("%w: stage_id is required", model.ErrInvalidTransition)
	}
	curHead := strings.TrimSpace(currentGroupHeadSHA)
	var out *model.Stage
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3VerifyLoadStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		if _, err := v3VerifyLoadGroupInfoTx(ctx, tx, st.GroupID); err != nil {
			return err
		}
		if st.Status != model.StageVerifying || !model.CanTransitionStage(st.Status, model.StageDone) {
			return fmt.Errorf("%w: seal-stage requires verifying stage, got %s", model.ErrInvalidTransition, st.Status)
		}
		if !V3StageSealCASOK(st.ReviewedCommitSHA, st.LastVerifiedGroupSHA, curHead) {
			return fmt.Errorf("%w: stage %s reviewed=%q last_verified=%q group_head=%q",
				ErrV3StageSealCAS, st.StageID, st.ReviewedCommitSHA, st.LastVerifiedGroupSHA, curHead)
		}
		now := v3VerifyNow()
		res, exErr := tx.ExecContext(ctx,
			`UPDATE stages SET status = ?, fix_sub_status = ?, updated_at = ? WHERE stage_id = ? AND status = ? AND reviewed_commit_sha = ?`,
			string(model.StageDone), string(model.StageFixNone), now, stageID, string(model.StageVerifying), st.ReviewedCommitSHA)
		if exErr != nil {
			return fmt.Errorf("dag: seal stage %s CAS update: %w", stageID, exErr)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: concurrent stage update on %s", ErrV3StageSealCAS, stageID)
		}
		if _, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageSealed, "architect", map[string]any{
			"stage_id":            st.StageID,
			"group_id":            st.GroupID,
			"reviewed_commit_sha": st.ReviewedCommitSHA,
			"sealed_commit_sha":   st.ReviewedCommitSHA,
		}); evErr != nil {
			return evErr
		}
		var remaining int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM stages WHERE group_id = ? AND status <> ?`,
			st.GroupID, string(model.StageDone)).Scan(&remaining); err != nil {
			return fmt.Errorf("dag: count remaining stages of %s: %w", st.GroupID, err)
		}
		if remaining == 0 {
			var gs model.GroupStatus
			if err := tx.QueryRowContext(ctx, `SELECT status FROM groups WHERE group_id = ?`, st.GroupID).Scan(&gs); err != nil {
				return fmt.Errorf("dag: load group status %s: %w", st.GroupID, err)
			}
			if model.CanTransitionGroup(gs, model.GroupReadyToMerge) {
				if _, err := tx.ExecContext(ctx, `UPDATE groups SET status = ?, updated_at = ? WHERE group_id = ? AND status = ?`,
					string(model.GroupReadyToMerge), now, st.GroupID, string(gs)); err != nil {
					return fmt.Errorf("dag: mark group %s ready_to_merge: %w", st.GroupID, err)
				}
				if _, err := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventGroupReadyToMerge, "hub", map[string]any{
					"group_id":         st.GroupID,
					"trigger_stage_id": st.StageID,
					"status":           string(model.GroupReadyToMerge),
				}); err != nil {
					return err
				}
			}
		}
		out, err = v3VerifyLoadStageTx(ctx, tx, stageID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RejectV3Stage 将 verifying Stage 转入 verify_failed_fixing(architect_fixing) 并持久记录原因与 stage_rejected 事件。
func (e *Engine) RejectV3Stage(ctx context.Context, stageID string, reason string) (*model.Stage, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("dag: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stageID = strings.TrimSpace(stageID)
	reason = strings.TrimSpace(reason)
	if stageID == "" {
		return nil, fmt.Errorf("%w: stage_id is required", model.ErrInvalidTransition)
	}
	if reason == "" {
		return nil, fmt.Errorf("%w: reject reason is required", model.ErrInvalidTransition)
	}
	var out *model.Stage
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3VerifyLoadStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		if _, err := v3VerifyLoadGroupInfoTx(ctx, tx, st.GroupID); err != nil {
			return err
		}
		if st.Status != model.StageVerifying || !model.CanTransitionStage(st.Status, model.StageVerifyFailedFixing) {
			return fmt.Errorf("%w: reject-stage requires verifying stage, got %s", model.ErrInvalidTransition, st.Status)
		}
		if err := v3VerifyRevokeStageRepairCredsTx(ctx, tx, st.StageID); err != nil {
			return err
		}
		updated, uErr := v3VerifyPatchStageTx(ctx, tx, st.StageID, v3VerifyStagePatch{
			Status:            ptrV3(model.StageVerifyFailedFixing),
			FixSubStatus:      ptrV3(model.StageFixArchitectFixing),
			ReviewedCommitSHA: ptrV3(""),
		})
		if uErr != nil {
			return uErr
		}
		if _, evErr := v3VerifyAppendEventTx(ctx, tx, e.store, st.GroupID, "", V3EventStageRejected, "architect", map[string]any{
			"stage_id":       st.StageID,
			"group_id":       st.GroupID,
			"reason":         reason,
			"fix_sub_status": string(model.StageFixArchitectFixing),
		}); evErr != nil {
			return evErr
		}
		out = updated
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 私有事务内辅助函数（全部以 v3Verify 前缀避免与同包并行文件重名）
// ---------------------------------------------------------------------------

const v3VerifyStageColumns = `stage_id, group_id, seq, title, status, fix_sub_status, stage_base_sha, docs_only, stage_verify_commands, auto_fix_attempts, last_verified_group_sha, reviewed_commit_sha, created_at, updated_at`

type v3VerifyQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func v3VerifyNow() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func ptrV3[T any](v T) *T {
	return &v
}

func (e *Engine) v3VerifyGetStage(ctx context.Context, stageID string) (*model.Stage, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("dag: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return v3VerifyScanStage(ctx, e.store.DB(), strings.TrimSpace(stageID))
}

func v3VerifyScanStage(ctx context.Context, q v3VerifyQuerier, stageID string) (*model.Stage, error) {
	var (
		st       model.Stage
		docsOnly int
		cmdsJSON string
	)
	err := q.QueryRowContext(ctx, `SELECT `+v3VerifyStageColumns+` FROM stages WHERE stage_id = ?`, stageID).
		Scan(&st.StageID, &st.GroupID, &st.Seq, &st.Title, &st.Status, &st.FixSubStatus,
			&st.StageBaseSHA, &docsOnly, &cmdsJSON, &st.AutoFixAttempts, &st.LastVerifiedGroupSHA,
			&st.ReviewedCommitSHA, &st.CreatedAt, &st.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: stage %s", model.ErrNotFound, stageID)
		}
		return nil, fmt.Errorf("dag: load stage %s: %w", stageID, err)
	}
	st.DocsOnly = docsOnly != 0
	st.StageVerifyCommands = []string{}
	if strings.TrimSpace(cmdsJSON) != "" {
		if err := json.Unmarshal([]byte(cmdsJSON), &st.StageVerifyCommands); err != nil {
			return nil, fmt.Errorf("dag: decode stage_verify_commands of %s: %w", stageID, err)
		}
	}
	if st.StageVerifyCommands == nil {
		st.StageVerifyCommands = []string{}
	}
	return &st, nil
}

func v3VerifyLoadStageTx(ctx context.Context, tx *sql.Tx, stageID string) (*model.Stage, error) {
	return v3VerifyScanStage(ctx, tx, stageID)
}

type v3VerifyGroupInfo struct {
	status                 string
	projectID              string
	defaultExecutor        string
	defaultModel           string
	defaultModelProvider   string
	defaultReasoningEffort string
}

func v3VerifyLoadGroupInfoTx(ctx context.Context, tx *sql.Tx, groupID string) (*v3VerifyGroupInfo, error) {
	var gi v3VerifyGroupInfo
	err := tx.QueryRowContext(ctx,
		`SELECT status, project_id, default_executor, default_model, default_model_provider, default_reasoning_effort FROM groups WHERE group_id = ?`,
		groupID).Scan(&gi.status, &gi.projectID, &gi.defaultExecutor, &gi.defaultModel, &gi.defaultModelProvider, &gi.defaultReasoningEffort)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: group %s", model.ErrNotFound, groupID)
		}
		return nil, fmt.Errorf("dag: load group info %s: %w", groupID, err)
	}
	if model.GroupStatus(gi.status).IsTerminal() {
		return nil, fmt.Errorf("%w: group %s status %s is terminal", model.ErrInvalidTransition, groupID, gi.status)
	}
	return &gi, nil
}

type v3VerifyStagePatch struct {
	Status               *model.StageStatus
	FixSubStatus         *model.StageFixSubStatus
	AutoFixAttempts      *int
	LastVerifiedGroupSHA *string
	ReviewedCommitSHA    *string
}

func v3VerifyPatchStageTx(ctx context.Context, tx *sql.Tx, stageID string, p v3VerifyStagePatch) (*model.Stage, error) {
	sets := []string{"updated_at = ?"}
	args := []any{v3VerifyNow()}
	if p.Status != nil {
		sets = append(sets, "status = ?")
		args = append(args, string(*p.Status))
	}
	if p.FixSubStatus != nil {
		sets = append(sets, "fix_sub_status = ?")
		args = append(args, string(*p.FixSubStatus))
	}
	if p.AutoFixAttempts != nil {
		if *p.AutoFixAttempts < 0 {
			return nil, fmt.Errorf("%w: auto_fix_attempts must be >= 0", model.ErrInvalidTransition)
		}
		sets = append(sets, "auto_fix_attempts = ?")
		args = append(args, *p.AutoFixAttempts)
	}
	if p.LastVerifiedGroupSHA != nil {
		sets = append(sets, "last_verified_group_sha = ?")
		args = append(args, *p.LastVerifiedGroupSHA)
	}
	if p.ReviewedCommitSHA != nil {
		sets = append(sets, "reviewed_commit_sha = ?")
		args = append(args, *p.ReviewedCommitSHA)
	}
	args = append(args, stageID)
	res, err := tx.ExecContext(ctx, `UPDATE stages SET `+strings.Join(sets, ", ")+` WHERE stage_id = ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("dag: update stage %s: %w", stageID, err)
	}
	if n, rErr := res.RowsAffected(); rErr != nil || n != 1 {
		return nil, fmt.Errorf("dag: stage %s update affected %d rows: %v", stageID, n, rErr)
	}
	return v3VerifyLoadStageTx(ctx, tx, stageID)
}

func v3VerifyAppendEventTx(ctx context.Context, tx *sql.Tx, store interface {
	AppendGroupEventTx(context.Context, *sql.Tx, model.GroupEvent) (*model.GroupEvent, error)
}, groupID, taskID, eventType, actorRole string, payload map[string]any) (*model.GroupEvent, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("dag: marshal event %s payload: %w", eventType, err)
	}
	if strings.TrimSpace(actorRole) == "" {
		actorRole = "hub"
	}
	return store.AppendGroupEventTx(ctx, tx, model.GroupEvent{
		GroupID:     groupID,
		TaskID:      taskID,
		EventType:   eventType,
		PayloadJSON: string(raw),
		ActorRole:   actorRole,
	})
}

func v3VerifyRevokeStageRepairCredsTx(ctx context.Context, tx *sql.Tx, stageID string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE approval_credentials SET revoked_at = ? WHERE stage_id = ? AND kind = ? AND consumed_at = ? AND revoked_at = ?`,
		v3VerifyNow(), stageID, string(model.CredentialKindStageRepair), "", ""); err != nil {
		return fmt.Errorf("dag: revoke stage %s repair credentials: %w", stageID, err)
	}
	return nil
}

func v3VerifyIssueCredentialTx(ctx context.Context, tx *sql.Tx, cred model.ApprovalCredential) (*model.ApprovalCredential, error) {
	if cred.Kind != model.CredentialKindStageRepair {
		return nil, fmt.Errorf("%w: unexpected credential kind %s in v3 verify", model.ErrInvalidTransition, cred.Kind)
	}
	if strings.TrimSpace(cred.Nonce) == "" {
		n, err := v3VerifyRandomHex(16)
		if err != nil {
			return nil, err
		}
		cred.Nonce = n
	}
	if strings.TrimSpace(cred.CredentialID) == "" {
		id, err := v3VerifyRandomHex(12)
		if err != nil {
			return nil, err
		}
		cred.CredentialID = "cred-" + id
	}
	if cred.ApprovedScopeJSON == "" {
		cred.ApprovedScopeJSON = "[]"
	}
	if !json.Valid([]byte(cred.ApprovedScopeJSON)) {
		return nil, fmt.Errorf("%w: approved_scope_json invalid", model.ErrInvalidTransition)
	}
	if cred.ExpiresAt == "" {
		cred.ExpiresAt = v3VerifyExpiry(0)
	}
	now := v3VerifyNow()
	cred.CreatedAt = now
	cred.ConsumedAt, cred.ConsumedRef, cred.ConsumedSHA, cred.RevokedAt = "", "", "", ""
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO approval_credentials (`+v3VerifyCredColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cred.CredentialID, string(cred.Kind), cred.GroupID, cred.StageID, cred.WaveID, cred.TaskID, cred.SessionID,
		cred.LeaseEpoch, cred.ExpectedBaseSHA, cred.ApprovedScopeJSON, cred.Attempt, cred.Nonce, cred.ExpiresAt,
		"", "", "", "", cred.CreatedAt); err != nil {
		return nil, fmt.Errorf("dag: insert repair credential %s: %w", cred.CredentialID, err)
	}
	return &cred, nil
}

const v3VerifyCredColumns = `credential_id, kind, group_id, stage_id, wave_id, task_id, session_id, lease_epoch, expected_base_sha, approved_scope_json, attempt, nonce, expires_at, consumed_at, consumed_ref, consumed_sha, revoked_at, created_at`

func v3VerifyResolveRepairBindingTx(ctx context.Context, tx *sql.Tx, taskID string, suspected []string, sessionID string, leaseEpoch int64) (string, string, int64, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" && len(suspected) > 0 {
		taskID = suspected[0]
	}
	sessionID = strings.TrimSpace(sessionID)
	if taskID != "" && (sessionID == "" || leaseEpoch <= 0) {
		var s string
		var ep int64
		if err := tx.QueryRowContext(ctx, `SELECT session_id, lease_epoch FROM tasks WHERE task_id = ?`, taskID).Scan(&s, &ep); err == nil {
			if sessionID == "" {
				sessionID = strings.TrimSpace(s)
			}
			if leaseEpoch <= 0 {
				leaseEpoch = ep
			}
		}
	}
	return taskID, sessionID, leaseEpoch, nil
}

func v3VerifyRandomHex(n int) (string, error) {
	if n <= 0 {
		n = 16
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func v3VerifyExpiry(ttl time.Duration) string {
	if ttl <= 0 {
		ttl = v3VerifyDefaultRepairTTL
	}
	return time.Now().UTC().Add(ttl).Format(time.RFC3339Nano)
}

func v3VerifyNormalizePath(p string) string {
	n := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	for strings.HasPrefix(n, "./") {
		n = strings.TrimPrefix(n, "./")
	}
	n = strings.TrimPrefix(n, "/")
	if n == "" || strings.Contains(n, "..") {
		return ""
	}
	return n
}

func v3VerifyNonBlankStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func v3VerifyFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func v3VerifyActor(role string) string {
	if s := strings.TrimSpace(role); s != "" {
		return s
	}
	return "hub"
}

func v3VerifyTail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return "..." + s[len(s)-maxBytes:]
}

func v3VerifyRepairWhitelist(diffFiles []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, f := range diffFiles {
		p := v3VerifyNormalizePath(f)
		if p == "" || seen[p] {
			continue
		}
		if mgit.IsTestOrTestConfigFile(p) || mgit.IsForbiddenSensitivePath(p) {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func v3VerifyResolveDiffFiles(ctx context.Context, diffFiles, changedFiles []string, gm *mgit.Store, repoID, baseSHA, headSHA string) ([]string, error) {
	if diffFiles != nil || changedFiles != nil {
		seen := map[string]bool{}
		out := []string{}
		for _, f := range append(append([]string{}, diffFiles...), changedFiles...) {
			p := v3VerifyNormalizePath(f)
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		sort.Strings(out)
		return out, nil
	}
	if gm != nil && strings.TrimSpace(repoID) != "" && strings.TrimSpace(baseSHA) != "" && strings.TrimSpace(headSHA) != "" {
		ins, err := gm.InspectCommitDiff(ctx, strings.TrimSpace(repoID), strings.TrimSpace(baseSHA), strings.TrimSpace(headSHA))
		if err != nil {
			return nil, fmt.Errorf("dag: inspect stage diff %s..%s: %w", baseSHA, headSHA, err)
		}
		return v3VerifyResolveDiffFiles(ctx, ins.ChangedFiles, nil, nil, "", "", "")
	}
	return []string{}, nil
}

var (
	v3VerifyLineColSuffix = regexp.MustCompile(`:\d+(:\d+)?$`)
	v3VerifyPathToken     = regexp.MustCompile(`[A-Za-z0-9_.\-]+(?:/[A-Za-z0-9_.\-]+)*\.(?:go|py|pyi|js|jsx|ts|tsx|mjs|cjs|rs|java|kt|kts|c|h|cc|cpp|cxx|hpp|cs|rb|php|swift|scala|vue|svelte|sh|bash|sql|json|toml|yaml|yml|mod|css|scss|html|xml)`)
)

func v3VerifyExtractFailurePaths(failedFiles []string, logText string) []string {
	seen := map[string]bool{}
	add := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		s = v3VerifyLineColSuffix.ReplaceAllString(s, "")
		s = strings.Trim(s, "\"`'()[]{}<>,")
		p := v3VerifyNormalizePath(s)
		if p != "" {
			seen[p] = true
		}
	}
	for _, f := range failedFiles {
		add(f)
	}
	if logText != "" {
		for _, m := range v3VerifyPathToken.FindAllString(logText, -1) {
			add(m)
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func v3VerifyParseScopeFiles(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	// 标准形态：PlanSubmission JSON 对象 {"files":[...]}。
	var obj struct {
		Files []string `json:"files"`
	}
	if strings.HasPrefix(s, "{") && json.Unmarshal([]byte(s), &obj) == nil && obj.Files != nil {
		return obj.Files
	}
	var arrStr []string
	if json.Unmarshal([]byte(s), &arrStr) == nil {
		return arrStr
	}
	var arrObj []struct {
		Path string `json:"path"`
	}
	if json.Unmarshal([]byte(s), &arrObj) == nil {
		out := make([]string, 0, len(arrObj))
		for _, o := range arrObj {
			if o.Path != "" {
				out = append(out, o.Path)
			}
		}
		return out
	}
	return nil
}

func v3VerifyPathScore(failPath, taskFile string) int {
	fp := strings.ToLower(v3VerifyNormalizePath(failPath))
	tf := strings.ToLower(v3VerifyNormalizePath(taskFile))
	if fp == "" || tf == "" {
		return 0
	}
	if fp == tf || strings.HasSuffix(fp, "/"+tf) || strings.HasSuffix(tf, "/"+fp) {
		return 100
	}
	fd, td := path.Dir(fp), path.Dir(tf)
	if fd != "." && fd == td {
		return 20
	}
	// 同包子目录或父目录下的失败路径给次级确定性分（不跨根目录误归因）。
	if fd != "." && td != "." && (strings.HasPrefix(fd, td+"/") || strings.HasPrefix(td, fd+"/")) {
		return 5
	}
	return 0
}

func v3VerifyAttributeTasks(ctx context.Context, tx *sql.Tx, groupID, stageID string, taskFiles map[string][]string, failedFiles []string, logText string) ([]string, error) {
	paths := v3VerifyExtractFailurePaths(failedFiles, logText)
	rows, err := tx.QueryContext(ctx,
		`SELECT task_id, approved_scope_json FROM tasks WHERE group_id = ? AND stage_id = ? ORDER BY task_id ASC`,
		groupID, stageID)
	if err != nil {
		return nil, fmt.Errorf("dag: query stage tasks for attribution: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type taskCand struct {
		id    string
		files []string
	}
	cands := []taskCand{}
	for rows.Next() {
		var tid, scope string
		if err := rows.Scan(&tid, &scope); err != nil {
			return nil, err
		}
		files := []string{}
		if taskFiles != nil {
			files = append(files, taskFiles[tid]...)
		}
		if len(files) == 0 {
			files = append(files, v3VerifyParseScopeFiles(scope)...)
		}
		cands = append(cands, taskCand{id: tid, files: files})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 && len(taskFiles) > 0 {
		// 兼容调用方以 TaskFiles 显式给出本 Stage 任务改动文件的测试/编排入口。
		keys := make([]string, 0, len(taskFiles))
		for k := range taskFiles {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			cands = append(cands, taskCand{id: k, files: taskFiles[k]})
		}
	}

	type scored struct {
		id    string
		score int
	}
	hits := []scored{}
	for _, c := range cands {
		best := 0
		for _, fp := range paths {
			for _, tf := range c.files {
				if sc := v3VerifyPathScore(fp, tf); sc > best {
					best = sc
				}
			}
		}
		if best > 0 {
			hits = append(hits, scored{id: c.id, score: best})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].id < hits[j].id
	})
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.id)
	}
	return out, nil
}
