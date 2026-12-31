package mgit

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	// MaesGateRefPrefix is the namespace that may be written through Managed Git.
	MaesGateRefPrefix = "refs/heads/maesgate/"
)

var (
	// ErrTaskBindingMismatch is returned when a push to a task branch does not
	// come from the executor bound to that task.
	ErrTaskBindingMismatch = errors.New("mgit: task binding mismatch")
	// ErrBaseRefProtected is returned when a base ref is pushed without a valid
	// one-time merge grant.
	ErrBaseRefProtected = errors.New("mgit: base ref is protected")
	// ErrMergeGrantInvalid is returned when a merge grant does not authorize
	// the exact ref/group being updated.
	ErrMergeGrantInvalid = errors.New("mgit: merge grant does not authorize this update")
	// ErrForcePushRejected is returned for non-fast-forward history rewrites.
	ErrForcePushRejected = errors.New("mgit: non-fast-forward update rejected")
	// ErrRefDeletionRejected is returned when a push tries to delete a managed
	// ref. Branch archival deletion goes through Store.DeleteBranchRef instead.
	ErrRefDeletionRejected = errors.New("mgit: ref deletion via push is not allowed")
	// ErrRoleNotAllowed is returned when a non-executor identity pushes.
	ErrRoleNotAllowed = errors.New("mgit: role is not allowed to update refs")
	// ErrMergeLineageInvalid is returned when a granted base/target push does
	// not descend from the merge task's expected base tip or head commit.
	ErrMergeLineageInvalid = errors.New("mgit: merge lineage mismatch")
)

// v3 Ref 权限矩阵哨兵错误（errors.Is 判定）。Hub 内部进程直接调用 Store 内部方法
// 写 group/merged，不经过 pre-receive 客户端推送矩阵。
var (
	// ErrBaseImmutable is returned when a client updates or deletes an existing
	// base ref, or a non-architect tries to create it.
	ErrBaseImmutable = errors.New("mgit: base ref is immutable after creation")
	// ErrHubInternalRefOnly is returned when any client pushes to group or merged.
	ErrHubInternalRefOnly = errors.New("mgit: ref is writable only by Hub internal process")
	// ErrScopeViolation is returned when changed files fall outside approved_scope.
	ErrScopeViolation = errors.New("mgit: changed files exceed approved scope")
	// ErrTestModificationForbidden is returned when wave conflict or stage repair
	// pushes touch test files or test runner/build test configs.
	ErrTestModificationForbidden = errors.New("mgit: test or test configuration modification is forbidden")
	// ErrCredentialInvalid is returned when a required one-time approval
	// credential is missing, invalid, of wrong kind or bound to other facts.
	ErrCredentialInvalid = errors.New("mgit: approval credential is invalid")
	// ErrSensitiveFileForbidden is returned when the diff touches blacklisted
	// sensitive paths, embedded secrets or escaping symlinks.
	ErrSensitiveFileForbidden = errors.New("mgit: sensitive file is forbidden")
)

// v3 凭据类型字符串（与 model.CredentialKind 取值保持一致，避免 mgit 反向耦合）。
const (
	V3CredentialKindPlanApproval = "plan_approval"
	V3CredentialKindWaveConflict = "wave_conflict"
	V3CredentialKindStageRepair  = "stage_repair"
)

// RefUpdateInput is one pre-receive ref update together with the identity and
// authorization facts the Go hook collected for it.
type RefUpdateInput struct {
	// Ref is the full ref name, e.g. refs/heads/maesgate/<group>/task/<task>.
	Ref string
	// OldSHA is the current tip (all zeros for a new ref).
	OldSHA string
	// NewSHA is the proposed tip (all zeros for a delete). An empty NewSHA
	// means "not specified" and is not treated as a deletion.
	NewSHA string

	// Identity of the pushing executor propagated from the Node Token.
	GroupID string
	TaskID  string
	// Role is optional; when set it must be "executor".
	Role string

	// MergeGrantValid must be true to update refs/heads/maesgate/<g>/base.
	MergeGrantValid bool
	// MergeGrantGroup and MergeGrantRef, when non-empty, further scope the
	// grant and must match the ref being updated.
	MergeGrantGroup string
	MergeGrantRef   string

	// ExpectedBaseTip and HeadCommit are the merge task lineage anchors. When
	// non-empty on a granted base/target update, both must be ancestors of
	// NewSHA so a one-time grant cannot fast-forward unreviewed commits.
	ExpectedBaseTip string
	HeadCommit      string

	// NonFastForward is true when OldSHA is not an ancestor of NewSHA. The
	// hook computes it with Store.EvaluateRefUpdate; base updates must stay
	// fast-forward.
	NonFastForward bool
}

// GroupBaseRef returns the group integration base ref name.
func GroupBaseRef(groupID string) string {
	return MaesGateRefPrefix + groupID + "/base"
}

// TaskBranchRef returns the per-task development branch ref name.
func TaskBranchRef(groupID, taskID string) string {
	return MaesGateRefPrefix + groupID + "/task/" + taskID
}

// ParseTaskRef parses refs/heads/maesgate/<group>/task/<task>.
func ParseTaskRef(ref string) (groupID, taskID string, ok bool) {
	if !strings.HasPrefix(ref, MaesGateRefPrefix) {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(ref, MaesGateRefPrefix), "/")
	if len(parts) != 3 || parts[1] != "task" {
		return "", "", false
	}
	if !validRefComponent(parts[0]) || !validRefComponent(parts[2]) {
		return "", "", false
	}
	return parts[0], parts[2], true
}

// ParseBaseRef parses refs/heads/maesgate/<group>/base.
func ParseBaseRef(ref string) (groupID string, ok bool) {
	if !strings.HasPrefix(ref, MaesGateRefPrefix) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(ref, MaesGateRefPrefix), "/")
	if len(parts) != 2 || parts[1] != "base" || !validRefComponent(parts[0]) {
		return "", false
	}
	return parts[0], true
}

// IsTaskRef reports whether ref is a well-formed task branch ref.
func IsTaskRef(ref string) bool {
	_, _, ok := ParseTaskRef(ref)
	return ok
}

// IsBaseRef reports whether ref is a well-formed group base ref.
func IsBaseRef(ref string) bool {
	_, ok := ParseBaseRef(ref)
	return ok
}

// AllowedTaskRef reports whether ref is exactly the task branch of the given
// group and task.
func AllowedTaskRef(ref, groupID, taskID string) bool {
	if !validRefComponent(groupID) || !validRefComponent(taskID) {
		return false
	}
	g, t, ok := ParseTaskRef(ref)
	return ok && g == groupID && t == taskID
}

// IsZeroSHA reports whether sha is the all-zero object id git uses to denote a
// missing ref. The empty string is not considered a zero SHA.
func IsZeroSHA(sha string) bool {
	if sha == "" {
		return false
	}
	for _, c := range sha {
		if c != '0' {
			return false
		}
	}
	return true
}

// ValidateRefUpdate enforces the Managed Git ref ACL:
//   - executors may only update refs/heads/maesgate/<g>/task/<t> for the task
//     they are bound to;
//   - refs/heads/maesgate/<g>/base may only be updated (fast-forward) with a
//     valid one-time merge grant;
//   - other namespaces, ref deletions and non-executor roles are rejected.
//
// Deletions are only recognized when NewSHA is an explicit all-zero object id.
func ValidateRefUpdate(in RefUpdateInput) error {
	if err := validateRefName(in.Ref); err != nil {
		return err
	}
	if in.Role != "" && in.Role != "executor" {
		return fmt.Errorf("%w: %q", ErrRoleNotAllowed, in.Role)
	}
	if IsZeroSHA(in.NewSHA) {
		return fmt.Errorf("%w: %s", ErrRefDeletionRejected, in.Ref)
	}

	if groupID, ok := ParseBaseRef(in.Ref); ok {
		if !in.MergeGrantValid {
			return fmt.Errorf("%w: %s requires a valid one-time merge grant", ErrBaseRefProtected, in.Ref)
		}
		if in.MergeGrantRef != "" && in.MergeGrantRef != in.Ref {
			return fmt.Errorf("%w: grant for %q cannot update %q", ErrMergeGrantInvalid, in.MergeGrantRef, in.Ref)
		}
		if in.MergeGrantGroup != "" && in.MergeGrantGroup != groupID {
			return fmt.Errorf("%w: grant for group %q cannot update group %q", ErrMergeGrantInvalid, in.MergeGrantGroup, groupID)
		}
		if in.NonFastForward {
			return fmt.Errorf("%w: %s", ErrForcePushRejected, in.Ref)
		}
		return nil
	}

	if groupID, taskID, ok := ParseTaskRef(in.Ref); ok {
		if in.GroupID != groupID || in.TaskID != taskID {
			return fmt.Errorf("%w: executor bound to %s/%s cannot write %s", ErrTaskBindingMismatch, in.GroupID, in.TaskID, in.Ref)
		}
		// A task's own branch may be rewritten during rework; ownership was
		// already enforced above, so NonFastForward is intentionally allowed.
		return nil
	}

	// Stage 2 组级最终合入：携带有效一次性 merge_grant 且推送 ref 严格等于授权目标分支（如 refs/heads/main）时放行，
	// 仍强制 fast-forward、禁止强推与删分支。
	if in.MergeGrantValid && in.MergeGrantRef != "" && in.Ref == in.MergeGrantRef && strings.HasPrefix(in.Ref, "refs/heads/") {
		if in.NonFastForward {
			return fmt.Errorf("%w: %s", ErrForcePushRejected, in.Ref)
		}
		return nil
	}

	return fmt.Errorf("%w: only refs/heads/maesgate/<group>/task/<task> (or target base branch with a merge grant) may be written: %q", ErrRefNotAllowed, in.Ref)
}

// EvaluateRefUpdate validates one ref update and, for protected base/target refs with both tips
// present, verifies fast-forward ancestry against the bare repository before
// running ValidateRefUpdate. Use it from the pre-receive hook so force-pushes
// to base/target branches are rejected even with a merge grant.
func (s *Store) EvaluateRefUpdate(ctx context.Context, repoID string, in RefUpdateInput) error {
	if err := ValidateRefUpdate(in); err != nil {
		return err
	}
	_, isBase := ParseBaseRef(in.Ref)
	isGrantedTarget := in.MergeGrantValid && in.MergeGrantRef != "" && in.Ref == in.MergeGrantRef
	if !isBase && !isGrantedTarget {
		return nil
	}
	// 血缘校验：受保护 base/target 的新 tip 必须同时包含合并任务的期望基线与待合入头提交，
	// 防止执行器持一次性 grant 将未审核提交快进写入目标分支。
	if in.NewSHA != "" && !IsZeroSHA(in.NewSHA) {
		for _, anchor := range []struct {
			name string
			sha  string
		}{
			{name: "expected base tip", sha: strings.TrimSpace(in.ExpectedBaseTip)},
			{name: "task head", sha: strings.TrimSpace(in.HeadCommit)},
		} {
			if anchor.sha == "" {
				continue
			}
			ok, err := s.IsAncestor(ctx, repoID, anchor.sha, in.NewSHA)
			if err != nil {
				return fmt.Errorf("%w: check %s ancestry for %s: %v", ErrMergeLineageInvalid, anchor.name, in.Ref, err)
			}
			if !ok {
				return fmt.Errorf("%w: %s %s is not an ancestor of %s in %s", ErrMergeLineageInvalid, anchor.name, anchor.sha, in.NewSHA, in.Ref)
			}
		}
	}
	if in.OldSHA == "" || IsZeroSHA(in.OldSHA) || in.NewSHA == "" || IsZeroSHA(in.NewSHA) {
		return nil
	}
	ancestor, err := s.IsAncestor(ctx, repoID, in.OldSHA, in.NewSHA)
	if err != nil {
		return err
	}
	if !ancestor {
		in.NonFastForward = true
		return ValidateRefUpdate(in)
	}
	return nil
}

func validateRefName(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: empty ref", ErrInvalidRef)
	}
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	if strings.ContainsAny(ref, " \t\r\n\x00~^:?*[\\") ||
		strings.Contains(ref, "..") ||
		strings.Contains(ref, "//") ||
		strings.Contains(ref, "@{") ||
		strings.HasSuffix(ref, "/") ||
		strings.HasSuffix(ref, ".") ||
		strings.HasSuffix(ref, ".lock") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	return nil
}

func validRefComponent(component string) bool {
	if !refSegmentRegex.MatchString(component) {
		return false
	}
	if strings.Contains(component, "..") || strings.HasSuffix(component, ".lock") || strings.HasSuffix(component, ".") {
		return false
	}
	return true
}

// V3RefUpdateInput 是 v3 全 Ref 级 pre-receive 权限矩阵的单次更新输入。
// 纯函数 ValidateV3RefUpdate 仅消费其中的事实字段；Store.EvaluateV3RefUpdate
// 会先通过 InspectCommitDiff 在裸仓（含 pre-receive quarantine）重算真实 diff。
type V3RefUpdateInput struct {
	Ref    string
	OldSHA string
	NewSHA string

	// Role 为 Node Token 角色："architect" 或 "executor"（空视为 executor 兼容 v2）。
	Role       string
	NodeID     string
	AgentID    string
	ExecutorID string
	GroupID    string
	TaskID     string
	SessionID  string
	LeaseEpoch int64

	// ExpectedBaseSHA / BaseSHA 在 OldSHA 为全零（新建分支）时作为 diff 起点。
	ExpectedBaseSHA string
	BaseSHA         string
	NonFastForward  bool

	// CredentialID / CredentialKind / CredentialValid 由 server 层完成 DB 校验后填入。
	CredentialID         string
	CredentialKind       string
	CredentialValid      bool
	CredentialGroupID    string
	CredentialTaskID     string
	CredentialStageID    string
	CredentialWaveID     string
	CredentialSessionID  string
	CredentialLeaseEpoch int64
	CredentialAttempt    int

	// ApprovedScope 为任务或凭据生效的 approved_scope 文件白名单。
	ApprovedScope []string

	// 任务归属事实（server 查询 tasks/groups 后填入）。
	TaskFound            bool
	TaskAssigneeRole     string
	TaskExecutorID       string
	TaskTargetExecutorID string
	TaskOwnerArchitect   string

	// Wave / Stage / Repair 绑定事实。
	StageID            string
	WaveID             string
	WaveNumber         int
	Attempt            int
	WaveExecutor       string
	AllowedExecutorID  string
	WaveApprovedScope  []string
	StageBaseSHA       string
	RepairAllowedFiles []string

	// 预计算 diff 结果（可选；EvaluateV3RefUpdate 会自动填充）。
	Diff           *DiffInspection
	ChangedFiles   []string
	TestFiles      []string
	SensitiveFiles []string
	LargeFiles     []string
}

// EvaluateV3RefUpdate 先基于裸仓对象库（自动继承 pre-receive quarantine 环境）重算
// OldSHA（或新建分支时的 ExpectedBaseSHA/BaseSHA）到 NewSHA 的真实 diff，再执行
// ValidateV3RefUpdate 全 Ref 权限矩阵与服务端 diff 硬校验。
func (s *Store) EvaluateV3RefUpdate(ctx context.Context, repoID string, in V3RefUpdateInput) error {
	kind := ClassifyManagedRef(in.Ref)
	if in.NewSHA == "" || IsZeroSHA(in.NewSHA) || kind == RefKindBase || kind == RefKindGroup || kind == RefKindMerged || kind == RefKindUnknown {
		return ValidateV3RefUpdate(in)
	}
	if in.Diff == nil {
		baseSHA := strings.TrimSpace(in.OldSHA)
		if baseSHA == "" || IsZeroSHA(baseSHA) {
			baseSHA = firstNonEmptyV3(in.ExpectedBaseSHA, in.BaseSHA)
		}
		if baseSHA == "" || IsZeroSHA(baseSHA) {
			gid := strings.TrimSpace(in.GroupID)
			if gid == "" {
				gid = firstV3Group(in)
			}
			if gid != "" {
				if tip, err := s.ResolveRef(ctx, repoID, GroupBaseRef(gid)); err == nil {
					baseSHA = tip
				} else if tip, err := s.ResolveRef(ctx, repoID, GroupMainRef(gid)); err == nil {
					baseSHA = tip
				}
			}
		}
		if baseSHA == "" || IsZeroSHA(baseSHA) {
			return fmt.Errorf("%w: cannot determine diff base for %s", ErrScopeViolation, in.Ref)
		}
		diff, err := s.InspectCommitDiff(ctx, repoID, baseSHA, in.NewSHA)
		if err != nil {
			return fmt.Errorf("mgit: inspect diff for %s: %w", in.Ref, err)
		}
		in.Diff = &diff
		in.ChangedFiles = diff.ChangedFiles
		if in.ExpectedBaseSHA == "" {
			in.ExpectedBaseSHA = diff.BaseSHA
		}
	}
	if kind == RefKindRepair && len(in.RepairAllowedFiles) == 0 && strings.TrimSpace(in.StageBaseSHA) != "" {
		if groupTip, err := s.ResolveRef(ctx, repoID, GroupMainRef(firstV3Group(in))); err == nil && groupTip != "" {
			if allowed, err := s.InspectCommitDiff(ctx, repoID, in.StageBaseSHA, groupTip); err == nil {
				in.RepairAllowedFiles = nonTestBusinessFiles(allowed.NonTestFiles)
			}
		}
	}
	return ValidateV3RefUpdate(in)
}

// ValidateV3RefUpdate 执行 docs/ARCHITECTURE.md §5.2 全 7 类 Ref 的服务端权限矩阵：
//   - base：仅架构师从全零 SHA 创建一次，禁止任何更新与删除；
//   - group / merged：禁止任何客户端推送与删除（仅 Hub 内部写）；
//   - task/<tid>：执行器凭绑定当前会话/epoch 的一次性 plan_approval 凭据写绑定任务且 diff 100% 在 approved_scope 内；
//     架构师凭凭据仅写本人 assignee_role=architect 任务（不做 approved_scope 自缚）；
//   - wave/<sid>/<w>：同 Wave 执行器持一次性 wave_conflict 凭据，diff 落在 Wave approved_scope 并集且不碰测试/测试配置；
//   - repair/<sid>/<attempt>：执行器持一次性 stage_repair 凭据，diff 落在非测试业务白名单且不碰测试/测试配置；
//   - 其他任意 Ref 与任何删 Ref 一律拒绝。
func ValidateV3RefUpdate(in V3RefUpdateInput) error {
	if err := validateRefName(in.Ref); err != nil {
		return err
	}
	if strings.TrimSpace(in.NewSHA) == "" {
		return fmt.Errorf("%w: empty new SHA for %s", ErrInvalidRef, in.Ref)
	}
	kind := ClassifyManagedRef(in.Ref)
	if kind == RefKindUnknown {
		if IsZeroSHA(in.NewSHA) {
			return fmt.Errorf("%w: %w: unknown ref deletion %s", ErrRefNotAllowed, ErrRefDeletionRejected, in.Ref)
		}
		return fmt.Errorf("%w: unsupported v3 ref %q", ErrRefNotAllowed, in.Ref)
	}
	role := strings.ToLower(strings.TrimSpace(in.Role))
	if role == "" {
		role = "executor"
	}
	if role != "architect" && role != "executor" {
		return fmt.Errorf("%w: %q", ErrRoleNotAllowed, in.Role)
	}

	// group / merged 永远禁止任何客户端写入或删除。
	if kind == RefKindGroup || kind == RefKindMerged {
		return fmt.Errorf("%w: %s", ErrHubInternalRefOnly, in.Ref)
	}

	if kind == RefKindBase {
		gid, _ := ParseBaseRef(in.Ref)
		if IsZeroSHA(in.NewSHA) {
			return fmt.Errorf("%w: %w: deleting base %s is forbidden", ErrBaseImmutable, ErrRefDeletionRejected, in.Ref)
		}
		if strings.TrimSpace(in.OldSHA) != "" && !IsZeroSHA(in.OldSHA) {
			return fmt.Errorf("%w: updating %s (%s -> %s) is forbidden", ErrBaseImmutable, in.Ref, in.OldSHA, in.NewSHA)
		}
		if role != "architect" {
			return fmt.Errorf("%w: %w: only architect may create base %s for group %s", ErrBaseImmutable, ErrRoleNotAllowed, in.Ref, gid)
		}
		if in.GroupID != "" && gid != "" && in.GroupID != gid {
			return fmt.Errorf("%w: base ref group %s does not match bound group %s", ErrBaseImmutable, gid, in.GroupID)
		}
		return nil
	}

	// 其余分支（task/wave/repair）一律禁止删除。
	if IsZeroSHA(in.NewSHA) {
		return fmt.Errorf("%w: deleting managed ref %s is forbidden", ErrRefDeletionRejected, in.Ref)
	}

	switch kind {
	case RefKindTask:
		gid, tid, _ := ParseTaskRef(in.Ref)
		if in.CredentialGroupID != "" && in.CredentialGroupID != gid {
			return fmt.Errorf("%w: credential group %s does not match task group %s", ErrCredentialInvalid, in.CredentialGroupID, gid)
		}
		if role == "executor" {
			if in.TaskAssigneeRole == "architect" {
				return fmt.Errorf("%w: %w: executor cannot push architect-owned task %s", ErrTaskBindingMismatch, ErrRoleNotAllowed, tid)
			}
			if err := v3CheckCredential(in, V3CredentialKindPlanApproval); err != nil {
				return err
			}
			if in.CredentialTaskID != "" && in.CredentialTaskID != tid {
				return fmt.Errorf("%w: credential bound to task %s, not %s", ErrCredentialInvalid, in.CredentialTaskID, tid)
			}
			if err := v3CheckTaskExecutorBinding(in, tid); err != nil {
				return err
			}
		} else {
			if in.TaskAssigneeRole != "architect" {
				return fmt.Errorf("%w: %w: architect %s may not write non-architect task %s", ErrRoleNotAllowed, ErrTaskBindingMismatch, firstNonEmptyV3(in.AgentID, in.NodeID), tid)
			}
			if err := v3CheckArchitectOwner(in); err != nil {
				return err
			}
			if err := v3CheckCredential(in, V3CredentialKindPlanApproval); err != nil {
				return err
			}
			if in.CredentialTaskID != "" && in.CredentialTaskID != tid {
				return fmt.Errorf("%w: credential bound to task %s, not %s", ErrCredentialInvalid, in.CredentialTaskID, tid)
			}
		}
		changed := v3ChangedFiles(in)
		if err := v3CheckDiffSafety(in, changed); err != nil {
			return err
		}
		if role == "executor" {
			return v3CheckScope(changed, in.ApprovedScope, "task "+tid)
		}
		return nil

	case RefKindWave:
		gid, sid, waveNum, _ := ParseWaveRef(in.Ref)
		if role != "executor" {
			return fmt.Errorf("%w: %w: only same-wave executor with wave_conflict credential may push %s", ErrHubInternalRefOnly, ErrRoleNotAllowed, in.Ref)
		}
		if err := v3CheckCredential(in, V3CredentialKindWaveConflict); err != nil {
			return err
		}
		if in.CredentialGroupID != "" && in.CredentialGroupID != gid {
			return fmt.Errorf("%w: credential group %s mismatch %s", ErrCredentialInvalid, in.CredentialGroupID, gid)
		}
		if in.CredentialStageID != "" && in.CredentialStageID != sid {
			return fmt.Errorf("%w: credential stage %s mismatch %s", ErrCredentialInvalid, in.CredentialStageID, sid)
		}
		if in.CredentialWaveID != "" && in.WaveID != "" && in.CredentialWaveID != in.WaveID {
			return fmt.Errorf("%w: credential wave %s mismatch %s", ErrCredentialInvalid, in.CredentialWaveID, in.WaveID)
		}
		if strings.TrimSpace(in.WaveExecutor) != "" && !v3MatchesIdentity(in, in.WaveExecutor) {
			return fmt.Errorf("%w: wave executor %s does not match pushing node", ErrTaskBindingMismatch, in.WaveExecutor)
		}
		changed := v3ChangedFiles(in)
		if err := v3CheckNoTestFiles(in, changed); err != nil {
			return err
		}
		if err := v3CheckDiffSafety(in, changed); err != nil {
			return err
		}
		scope := in.WaveApprovedScope
		if len(scope) == 0 {
			scope = in.ApprovedScope
		}
		return v3CheckScope(changed, scope, fmt.Sprintf("wave %s/%d", sid, waveNum))

	case RefKindRepair:
		gid, sid, attempt, _ := ParseRepairRef(in.Ref)
		if role != "executor" {
			return fmt.Errorf("%w: %w: only target executor with stage_repair credential may push %s", ErrRoleNotAllowed, ErrCredentialInvalid, in.Ref)
		}
		if err := v3CheckCredential(in, V3CredentialKindStageRepair); err != nil {
			return err
		}
		if in.CredentialGroupID != "" && in.CredentialGroupID != gid {
			return fmt.Errorf("%w: credential group %s mismatch %s", ErrCredentialInvalid, in.CredentialGroupID, gid)
		}
		if in.CredentialStageID != "" && in.CredentialStageID != sid {
			return fmt.Errorf("%w: credential stage %s mismatch %s", ErrCredentialInvalid, in.CredentialStageID, sid)
		}
		if in.CredentialAttempt != 0 && in.CredentialAttempt != attempt {
			return fmt.Errorf("%w: credential attempt %d mismatch %d", ErrCredentialInvalid, in.CredentialAttempt, attempt)
		}
		allowedExec := firstNonEmptyV3(in.AllowedExecutorID, in.WaveExecutor)
		if allowedExec != "" && !v3MatchesIdentity(in, allowedExec) {
			return fmt.Errorf("%w: repair executor %s does not match pushing node", ErrTaskBindingMismatch, allowedExec)
		}
		changed := v3ChangedFiles(in)
		if err := v3CheckNoTestFiles(in, changed); err != nil {
			return err
		}
		if err := v3CheckDiffSafety(in, changed); err != nil {
			return err
		}
		whitelist := in.RepairAllowedFiles
		if len(whitelist) == 0 {
			whitelist = in.ApprovedScope
		}
		return v3CheckScope(changed, whitelist, "repair whitelist "+sid)
	}
	return fmt.Errorf("%w: %s", ErrRefNotAllowed, in.Ref)
}

func v3CheckCredential(in V3RefUpdateInput, wantKind string) error {
	if !in.CredentialValid {
		return fmt.Errorf("%w: missing or invalid one-time credential for %s", ErrCredentialInvalid, in.Ref)
	}
	if in.CredentialKind != wantKind {
		return fmt.Errorf("%w: credential kind %q, expected %q", ErrCredentialInvalid, in.CredentialKind, wantKind)
	}
	if in.SessionID != "" && in.CredentialSessionID != "" && in.SessionID != in.CredentialSessionID {
		return fmt.Errorf("%w: session %s does not match credential session %s", ErrCredentialInvalid, in.SessionID, in.CredentialSessionID)
	}
	if in.LeaseEpoch > 0 && in.CredentialLeaseEpoch > 0 && in.LeaseEpoch != in.CredentialLeaseEpoch {
		return fmt.Errorf("%w: lease_epoch %d does not match credential epoch %d", ErrCredentialInvalid, in.LeaseEpoch, in.CredentialLeaseEpoch)
	}
	return nil
}

func v3CheckTaskExecutorBinding(in V3RefUpdateInput, tid string) error {
	if strings.TrimSpace(in.TaskExecutorID) != "" || strings.TrimSpace(in.TaskTargetExecutorID) != "" {
		if v3MatchesIdentity(in, in.TaskExecutorID) || v3MatchesIdentity(in, in.TaskTargetExecutorID) {
			return nil
		}
		return fmt.Errorf("%w: task %s is bound to executor %s/%s, not pushing node", ErrTaskBindingMismatch, tid, in.TaskExecutorID, in.TaskTargetExecutorID)
	}
	if in.TaskID != "" && in.TaskID != tid {
		return fmt.Errorf("%w: task binding %s does not match ref task %s", ErrTaskBindingMismatch, in.TaskID, tid)
	}
	return nil
}

func v3CheckArchitectOwner(in V3RefUpdateInput) error {
	hasOwner := false
	for _, owner := range []string{in.TaskExecutorID, in.TaskTargetExecutorID, in.TaskOwnerArchitect} {
		if strings.TrimSpace(owner) == "" {
			continue
		}
		hasOwner = true
		if v3MatchesIdentity(in, owner) {
			return nil
		}
	}
	if hasOwner {
		return fmt.Errorf("%w: task does not belong to pushing architect %s", ErrTaskBindingMismatch, firstNonEmptyV3(in.AgentID, in.NodeID))
	}
	if in.CredentialTaskID != "" {
		return nil
	}
	return fmt.Errorf("%w: cannot establish architect ownership of task %s", ErrTaskBindingMismatch, in.TaskID)
}

func v3CheckScope(changed, scope []string, label string) error {
	if len(changed) == 0 {
		return nil
	}
	if len(scope) == 0 {
		return fmt.Errorf("%w: approved scope for %s is empty", ErrScopeViolation, label)
	}
	for _, f := range changed {
		if !v3ScopeContains(scope, f) {
			return fmt.Errorf("%w: file %q is outside approved_scope of %s", ErrScopeViolation, f, label)
		}
	}
	return nil
}

func v3ScopeContains(scope []string, filePath string) bool {
	normFile := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/"), "./")
	for _, raw := range scope {
		norm := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "./")
		for strings.HasSuffix(norm, "/") && norm != "/" {
			norm = strings.TrimSuffix(norm, "/")
		}
		if norm == "" || norm == "." {
			continue
		}
		if norm == normFile || strings.HasPrefix(normFile, norm+"/") {
			return true
		}
	}
	return false
}

func v3CheckNoTestFiles(in V3RefUpdateInput, changed []string) error {
	if len(in.TestFiles) > 0 || (in.Diff != nil && in.Diff.HasTestFiles) {
		return fmt.Errorf("%w: test files modified in %s (%s)", ErrTestModificationForbidden, in.Ref, strings.Join(in.TestFiles, ", "))
	}
	for _, f := range changed {
		if IsTestOrTestConfigFile(f) {
			return fmt.Errorf("%w: %q is a test file or test runner/build test config", ErrTestModificationForbidden, f)
		}
	}
	return nil
}

func v3CheckDiffSafety(in V3RefUpdateInput, changed []string) error {
	var sensitive []string
	sensitive = append(sensitive, in.SensitiveFiles...)
	if in.Diff != nil {
		sensitive = append(sensitive, in.Diff.SensitiveFiles...)
		sensitive = append(sensitive, in.Diff.CredentialFiles...)
		sensitive = append(sensitive, in.Diff.SymlinkEscapes...)
		if in.Diff.HasCredentials || len(in.Diff.SymlinkEscapes) > 0 {
			return fmt.Errorf("%w: embedded credential or escaping symlink detected in %s", ErrSensitiveFileForbidden, in.Ref)
		}
	}
	for _, f := range changed {
		if IsForbiddenSensitivePath(f) {
			sensitive = append(sensitive, f)
		}
	}
	if len(sensitive) > 0 || (in.Diff != nil && in.Diff.HasSensitive) {
		return fmt.Errorf("%w: sensitive paths in diff of %s", ErrSensitiveFileForbidden, in.Ref)
	}
	largeCount := len(in.LargeFiles)
	if in.Diff != nil && in.Diff.HasLargeFiles {
		largeCount += len(in.Diff.LargeFiles) + 1
	}
	if largeCount > 0 {
		// 同时包装 ErrScopeViolation 与 ErrSensitiveFileForbidden 便于审计分类。
		return fmt.Errorf("%w: %w: file exceeds 5MiB limit in %s", ErrScopeViolation, ErrSensitiveFileForbidden, in.Ref)
	}
	return nil
}

func v3ChangedFiles(in V3RefUpdateInput) []string {
	if len(in.ChangedFiles) > 0 {
		return in.ChangedFiles
	}
	if in.Diff != nil {
		return in.Diff.ChangedFiles
	}
	return nil
}

func v3MatchesIdentity(in V3RefUpdateInput, target string) bool {
	t := strings.TrimSpace(target)
	if t == "" {
		return false
	}
	for _, id := range []string{in.AgentID, in.NodeID, in.ExecutorID} {
		if strings.TrimSpace(id) != "" && strings.TrimSpace(id) == t {
			return true
		}
	}
	return false
}

func nonTestBusinessFiles(files []string) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		if !IsTestOrTestConfigFile(f) {
			out = append(out, f)
		}
	}
	return out
}

func parseV3RefGroupKind(ref string) (string, string, bool) {
	if gid, ok := ParseBaseRef(ref); ok {
		return gid, RefKindBase, true
	}
	if gid, ok := ParseGroupMainRef(ref); ok {
		return gid, RefKindGroup, true
	}
	if gid, ok := ParseMergedRef(ref); ok {
		return gid, RefKindMerged, true
	}
	return "", "", false
}

func firstV3Group(in V3RefUpdateInput) string {
	if strings.TrimSpace(in.GroupID) != "" {
		return strings.TrimSpace(in.GroupID)
	}
	gid, _, _ := parseV3RefGroupKind(in.Ref)
	if gid != "" {
		return gid
	}
	if g, _, _, _, _ := parseWaveOrRepairGroup(in.Ref); g != "" {
		return g
	}
	return ""
}

func parseWaveOrRepairGroup(ref string) (string, string, int, string, bool) {
	if g, s, n, ok := ParseWaveRef(ref); ok {
		return g, s, n, RefKindWave, true
	}
	if g, s, n, ok := ParseRepairRef(ref); ok {
		return g, s, n, RefKindRepair, true
	}
	return "", "", 0, "", false
}

func firstNonEmptyV3(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
