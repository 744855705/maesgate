package dag

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// v3_engine.go 实现 Group→Stage→Wave→Task 四层严格状态机的大组/阶段层调度内核。
// 铁律：
//  1. 所有写操作在单个 e.store.InTx 内完成，状态迁移与 AppendGroupEventTx 同事务提交；
//  2. Store 为单连接池（MaxOpenConns=1），InTx 内严禁调用任何自建事务或直接访问 s.db 的 Store 方法，
//     一律使用 tx SQL 或显式接受 *sql.Tx 的 AppendGroupEventTx；
//  3. 终态不可逆：Group merged/abandoned/done、Stage done、Wave done、Task done/cancelled 禁止任何回写。

const (
	v3EventGroupCreated           = "group_created"
	v3EventStageAdded             = "stage_added"
	v3EventStageDeleted           = "stage_deleted"
	v3EventStageStarted           = "stage_started"
	v3EventStageVerifying         = "stage_verifying"
	v3EventStageWavesAdded        = "stage_waves_added"
	v3EventWaveStarted            = "wave_started"
	v3EventWaveApproved           = "wave_approved"
	v3EventWaveMerging            = "wave_merging"
	v3EventWaveMergedForReview    = "wave_merged_for_review"
	v3EventWaveConflict           = "wave_conflict"
	v3EventWaveMergeEscalated     = "wave_merge_escalated"
	v3EventWaveRework             = "wave_rework_requested"
	v3EventWaveEscalationResolved = "wave_escalation_resolved"
	v3EventWaveExecutorReassigned = "wave_executor_reassigned"
	v3EventArchitectTaskBegin     = "architect_task_began"
	v3EventArchitectTaskFinish    = "architect_task_finished"
	v3EventArchitectAbort         = "architect_abort_reassigned"
	v3EventTaskUnlocked           = "task_unlocked"
	v3EventWorkspaceBlocked       = "workspace_preflight_failed"
	v3EventWorkspaceContinued     = "workspace_preflight_continued"
)

const (
	v3DefaultMaxRejects      = 3
	v3DefaultMaxReworks      = 3
	v3DefaultLeaseTTLSeconds = 300
	v3DefaultCredTTLSeconds  = 1800
)

// V3TaskSpec 描述建组/追加阶段时的一个任务定义。
type V3TaskSpec struct {
	TaskID                string             `json:"task_id"`
	Title                 string             `json:"title"`
	Notes                 string             `json:"notes"`
	Purpose               string             `json:"purpose"`
	Goal                  string             `json:"goal"`
	ImpactScope           string             `json:"impact_scope"`
	AssigneeRole          model.AssigneeRole `json:"assignee_role"`
	Wave                  int                `json:"wave"`
	WaveNumber            int                `json:"wave_number"`
	WaveExecutor          string             `json:"wave_executor"`
	TargetExecutor        string             `json:"target_executor"`
	TargetModel           string             `json:"target_model"`
	TargetModelProvider   string             `json:"target_model_provider"`
	TargetReasoningEffort string             `json:"target_reasoning_effort"`
	CodingProfile         string             `json:"coding_profile"`
	DependsOn             []string           `json:"depends_on"`
	MaxRejects            int                `json:"max_rejects"`
	MaxReworks            int                `json:"max_reworks"`
}

// V3StageSpec 描述一个阶段的元数据与初始任务集合。
type V3StageSpec struct {
	StageID             string       `json:"stage_id"`
	Seq                 int          `json:"seq"`
	Title               string       `json:"title"`
	DocsOnly            bool         `json:"docs_only"`
	StageVerifyCommands []string     `json:"stage_verify_commands"`
	Tasks               []V3TaskSpec `json:"tasks"`
}

// CreateV3GroupInput 描述一次四层大组建包请求。支持 Stages 多阶段或顶层 Tasks/DocsOnly/StageVerifyCommands 单阶段快捷字段。
type CreateV3GroupInput struct {
	GroupID                string        `json:"group_id"`
	RepoPath               string        `json:"repo_path"`
	BaseCommit             string        `json:"base_commit"`
	IntegrationBranch      string        `json:"integration_branch"`
	Title                  string        `json:"title"`
	Notes                  string        `json:"notes"`
	Purpose                string        `json:"purpose"`
	Goal                   string        `json:"goal"`
	ImpactScope            string        `json:"impact_scope"`
	DesignDocPath          string        `json:"design_doc_path"`
	ManifestPath           string        `json:"manifest_path"`
	OwnerArchitect         string        `json:"owner_architect"`
	ProjectID              string        `json:"project_id"`
	FolderName             string        `json:"folder_name"`
	NormalizedRemoteURL    string        `json:"normalized_remote_url"`
	RepoFingerprint        string        `json:"repo_fingerprint"`
	DefaultExecutor        string        `json:"default_executor"`
	DefaultModel           string        `json:"default_model"`
	DefaultModelProvider   string        `json:"default_model_provider"`
	DefaultReasoningEffort string        `json:"default_reasoning_effort"`
	ParentGroupID          string        `json:"parent_group_id"`
	DispatchMode           string        `json:"dispatch_mode"`
	Stages                 []V3StageSpec `json:"stages"`
	DocsOnly               bool          `json:"docs_only"`
	StageVerifyCommands    []string      `json:"stage_verify_commands"`
	Tasks                  []V3TaskSpec  `json:"tasks"`
}

// V3GroupSnapshot 是四层大组的聚合快照，便于 HTTP 层直接序列化返回。
type V3GroupSnapshot struct {
	Group  model.Group   `json:"group"`
	Stages []model.Stage `json:"stages"`
	Waves  []model.Wave  `json:"waves"`
	Tasks  []model.Task  `json:"tasks"`
}

// V3StageSnapshot 是单个阶段及其 Wave/Task 的聚合快照。
type V3StageSnapshot struct {
	Stage model.Stage  `json:"stage"`
	Waves []model.Wave `json:"waves"`
	Tasks []model.Task `json:"tasks"`
}

// ---------------------------------------------------------------------------
// 纯函数校验辅助
// ---------------------------------------------------------------------------

func v3eNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func v3eRandHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("dag: crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func v3eIsTerminalGroup(st model.GroupStatus) bool {
	return st.IsTerminal() || st == model.GroupDone
}

func v3eCleanCommands(cmds []string) []string {
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		if s := strings.TrimSpace(c); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// V3IsDocPath 判断 proposed_files 中的路径是否为文档文件（供 docs_only Stage 的 Gate 1 门禁使用）。
func V3IsDocPath(p string) bool {
	norm := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	if norm == "" {
		return false
	}
	for _, ext := range []string{".md", ".markdown", ".mdx", ".txt", ".rst", ".adoc", ".asciidoc"} {
		if strings.HasSuffix(norm, ext) {
			return true
		}
	}
	return false
}

// V3ValidateProposedFiles 校验 Gate 1 提交的文件路径：非空、相对路径、无 .. 逃逸且不在敏感黑名单内。
func V3ValidateProposedFiles(files []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(files))
	for _, raw := range files {
		f := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		if f == "" {
			return nil, fmt.Errorf("%w: proposed_files contains blank path", model.ErrInvalidTransition)
		}
		if strings.HasPrefix(f, "/") || strings.Contains(f, "\x00") || strings.Contains(f, ":") || mgit.IsForbiddenSensitivePath(f) {
			return nil, fmt.Errorf("%w: proposed_files path %q is forbidden or non-relative", model.ErrInvalidTransition, f)
		}
		cleaned := strings.TrimPrefix(f, "./")
		for _, seg := range strings.Split(cleaned, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return nil, fmt.Errorf("%w: proposed_files path %q has invalid segment", model.ErrInvalidTransition, f)
			}
		}
		if !seen[cleaned] {
			seen[cleaned] = true
			out = append(out, cleaned)
		}
	}
	sort.Strings(out)
	return out, nil
}

func v3eSameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ma := make(map[string]int, len(a))
	for _, s := range a {
		ma[s]++
	}
	for _, s := range b {
		ma[s]--
		if ma[s] < 0 {
			return false
		}
	}
	return true
}

// v3eScopeFilesFromJSON 兼容解析 ["a.go"] 或 {"files":["a.go"]} 两种 approved_scope_json 格式。
func v3eScopeFilesFromJSON(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "[]" || s == "{}" {
		return nil
	}
	var arr []string
	if err := json.Unmarshal([]byte(s), &arr); err == nil {
		out := []string{}
		for _, x := range arr {
			if strings.TrimSpace(x) != "" {
				out = append(out, strings.TrimSpace(x))
			}
		}
		return out
	}
	var obj struct {
		Files []string `json:"files"`
	}
	if err := json.Unmarshal([]byte(s), &obj); err == nil {
		out := []string{}
		for _, x := range obj.Files {
			if strings.TrimSpace(x) != "" {
				out = append(out, strings.TrimSpace(x))
			}
		}
		return out
	}
	return nil
}

func v3ePlaceholdersFor(cols string) string {
	n := strings.Count(cols, ",") + 1
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// ---------------------------------------------------------------------------
// 事务内只读 helper（全部只走 *sql.Tx，绝不触碰 Store.db）
// ---------------------------------------------------------------------------

const v3eStageCols = `stage_id, group_id, seq, title, status, fix_sub_status, stage_base_sha, docs_only, stage_verify_commands, auto_fix_attempts, last_verified_group_sha, reviewed_commit_sha, created_at, updated_at`

func v3eScanStage(sc interface{ Scan(dest ...any) error }) (*model.Stage, error) {
	var st model.Stage
	var docsOnly int
	var cmds string
	err := sc.Scan(&st.StageID, &st.GroupID, &st.Seq, &st.Title, &st.Status, &st.FixSubStatus,
		&st.StageBaseSHA, &docsOnly, &cmds, &st.AutoFixAttempts, &st.LastVerifiedGroupSHA,
		&st.ReviewedCommitSHA, &st.CreatedAt, &st.UpdatedAt)
	if err != nil {
		return nil, err
	}
	st.DocsOnly = docsOnly != 0
	st.StageVerifyCommands = []string{}
	if strings.TrimSpace(cmds) != "" {
		if err := json.Unmarshal([]byte(cmds), &st.StageVerifyCommands); err != nil {
			return nil, fmt.Errorf("dag: decode stage_verify_commands of %s: %w", st.StageID, err)
		}
	}
	if st.StageVerifyCommands == nil {
		st.StageVerifyCommands = []string{}
	}
	return &st, nil
}

func v3eGetStageTx(ctx context.Context, tx *sql.Tx, stageID string) (*model.Stage, error) {
	st, err := v3eScanStage(tx.QueryRowContext(ctx, `SELECT `+v3eStageCols+` FROM stages WHERE stage_id = ?`, stageID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: stage %s", model.ErrNotFound, stageID)
	}
	if err != nil {
		return nil, fmt.Errorf("dag: read stage %s: %w", stageID, err)
	}
	return st, nil
}

func v3eListStagesTx(ctx context.Context, tx *sql.Tx, groupID string) ([]model.Stage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+v3eStageCols+` FROM stages WHERE group_id = ? ORDER BY seq ASC, rowid ASC`, groupID)
	if err != nil {
		return nil, fmt.Errorf("dag: list stages of %s: %w", groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.Stage{}
	for rows.Next() {
		st, err := v3eScanStage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

const v3eWaveCols = `wave_id, group_id, stage_id, wave_number, wave_role, wave_executor, status, blocked_reason, wave_base_sha, wave_commit_sha, conflict_attempts, created_at, updated_at`

func v3eScanWave(sc interface{ Scan(dest ...any) error }) (*model.Wave, error) {
	var w model.Wave
	if err := sc.Scan(&w.WaveID, &w.GroupID, &w.StageID, &w.WaveNumber, &w.WaveRole, &w.WaveExecutor,
		&w.Status, &w.BlockedReason, &w.WaveBaseSHA, &w.WaveCommitSHA, &w.ConflictAttempts, &w.CreatedAt, &w.UpdatedAt); err != nil {
		return nil, err
	}
	return &w, nil
}

func v3eGetWaveTx(ctx context.Context, tx *sql.Tx, waveID string) (*model.Wave, error) {
	w, err := v3eScanWave(tx.QueryRowContext(ctx, `SELECT `+v3eWaveCols+` FROM waves WHERE wave_id = ?`, waveID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: wave %s", model.ErrNotFound, waveID)
	}
	if err != nil {
		return nil, fmt.Errorf("dag: read wave %s: %w", waveID, err)
	}
	return w, nil
}

func v3eListWavesByStageTx(ctx context.Context, tx *sql.Tx, stageID string) ([]model.Wave, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+v3eWaveCols+` FROM waves WHERE stage_id = ? ORDER BY wave_number ASC, rowid ASC`, stageID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []model.Wave{}
	for rows.Next() {
		w, err := v3eScanWave(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

func v3eListWavesByGroupTx(ctx context.Context, tx *sql.Tx, groupID string) ([]model.Wave, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+v3eWaveCols+` FROM waves WHERE group_id = ? ORDER BY rowid ASC`, groupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []model.Wave{}
	for rows.Next() {
		w, err := v3eScanWave(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

const v3eTaskCols = `task_id, group_id, title, notes, purpose, goal, impact_scope, task_dir, status,
	manual_hold, manual_hold_reason, manual_released_at, worktree_path, branch_name,
	executor, target_executor, target_model, target_model_provider, target_reasoning_effort,
	session_id, plan_rev, approval_id, approved_scope_json, patch_path,
	delivery_report_path, reject_count, rework_count, max_rejects, max_reworks,
	last_seq, escalation_reason, effective_base_commit, merge_commit, report_rev,
	input_tokens, output_tokens, cached_input_tokens, last_failure_fingerprint,
	same_failure_streak, scope_check_json, stage_id, wave_number, assignee_role,
	coding_profile, blocked_reason, verified_task_head_sha, lease_epoch, created_at, updated_at`

func v3eScanTask(sc interface{ Scan(dest ...any) error }) (*model.Task, error) {
	var t model.Task
	var hold int
	err := sc.Scan(&t.TaskID, &t.GroupID, &t.Title, &t.Notes, &t.Purpose, &t.Goal, &t.ImpactScope, &t.TaskDir, &t.Status,
		&hold, &t.ManualHoldReason, &t.ManualReleasedAt, &t.WorktreePath, &t.BranchName,
		&t.Executor, &t.TargetExecutor, &t.TargetModel, &t.TargetModelProvider, &t.TargetReasoningEffort,
		&t.SessionID, &t.PlanRev, &t.ApprovalID, &t.ApprovedScopeJSON, &t.PatchPath,
		&t.DeliveryReportPath, &t.RejectCount, &t.ReworkCount, &t.MaxRejects, &t.MaxReworks,
		&t.LastSeq, &t.EscalationReason, &t.EffectiveBaseCommit, &t.MergeCommit, &t.ReportRev,
		&t.InputTokens, &t.OutputTokens, &t.CachedInputTokens, &t.LastFailureFingerprint,
		&t.SameFailureStreak, &t.ScopeCheckJSON, &t.StageID, &t.WaveNumber, &t.AssigneeRole,
		&t.CodingProfile, &t.BlockedReason, &t.VerifiedTaskHeadSHA, &t.LeaseEpoch, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	t.ManualHold = hold != 0
	t.DependsOn = []string{}
	return &t, nil
}

func v3eGetTaskTx(ctx context.Context, tx *sql.Tx, taskID string) (*model.Task, error) {
	t, err := v3eScanTask(tx.QueryRowContext(ctx, `SELECT `+v3eTaskCols+` FROM tasks WHERE task_id = ?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: task %s", model.ErrNotFound, taskID)
	}
	if err != nil {
		return nil, fmt.Errorf("dag: read task %s: %w", taskID, err)
	}
	deps, err := loadDepsTx(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	t.DependsOn = deps
	return t, nil
}

func v3eQueryStringsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, s)
	}
	err = rows.Err()
	_ = rows.Close()
	return out, err
}

// 先收集 ID 再逐个读取快照，避免同一单连接上嵌套 rows 游标与查询。
func v3eListTasksByStageTx(ctx context.Context, tx *sql.Tx, stageID string) ([]model.Task, error) {
	ids, err := v3eQueryStringsTx(ctx, tx, `SELECT task_id FROM tasks WHERE stage_id = ? ORDER BY wave_number ASC, task_id ASC`, stageID)
	if err != nil {
		return nil, err
	}
	out := make([]model.Task, 0, len(ids))
	for _, id := range ids {
		t, err := v3eGetTaskTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

func v3eListTasksByGroupTx(ctx context.Context, tx *sql.Tx, groupID string) ([]model.Task, error) {
	ids, err := v3eQueryStringsTx(ctx, tx, `SELECT task_id FROM tasks WHERE group_id = ? ORDER BY stage_id ASC, wave_number ASC, task_id ASC`, groupID)
	if err != nil {
		return nil, err
	}
	out := make([]model.Task, 0, len(ids))
	for _, id := range ids {
		t, err := v3eGetTaskTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

func v3eListWaveTasksTx(ctx context.Context, tx *sql.Tx, w *model.Wave) ([]model.Task, error) {
	ids, err := v3eQueryStringsTx(ctx, tx, `SELECT task_id FROM tasks WHERE stage_id = ? AND wave_number = ? ORDER BY task_id ASC`, w.StageID, w.WaveNumber)
	if err != nil {
		return nil, err
	}
	out := make([]model.Task, 0, len(ids))
	for _, id := range ids {
		t, err := v3eGetTaskTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 终态与状态迁移守卫（全部事务内执行）
// ---------------------------------------------------------------------------

func v3eCheckGroupWritableTx(ctx context.Context, tx *sql.Tx, groupID string) (*model.Group, error) {
	g, err := getGroupTx(ctx, tx, groupID)
	if err != nil {
		return nil, err
	}
	if v3eIsTerminalGroup(g.Status) {
		return nil, fmt.Errorf("%w: group %s in terminal status %s rejects writes", model.ErrInvalidTransition, groupID, g.Status)
	}
	return g, nil
}

func v3eCheckStageWritableTx(ctx context.Context, tx *sql.Tx, st *model.Stage) error {
	if st.Status == model.StageDone || st.Status.IsTerminal() {
		return fmt.Errorf("%w: stage %s in terminal status done rejects writes", model.ErrInvalidTransition, st.StageID)
	}
	return nil
}

func v3eCheckWaveWritableTx(w *model.Wave) error {
	if w.Status == model.WaveDone || w.Status.IsTerminal() {
		return fmt.Errorf("%w: wave %s in terminal status done rejects writes", model.ErrInvalidTransition, w.WaveID)
	}
	return nil
}

func v3eCheckTaskWritableTx(t *model.Task) error {
	if t.Status.IsTerminal() {
		return fmt.Errorf("%w: task %s in terminal status %s rejects writes", model.ErrInvalidTransition, t.TaskID, t.Status)
	}
	return nil
}

// v3eGuardTaskScopeTx 校验任务所属 Group/Stage/Wave 与 Task 自身均非终态，返回各层快照。
func v3eGuardTaskScopeTx(ctx context.Context, tx *sql.Tx, taskID string) (*model.Group, *model.Stage, *model.Wave, *model.Task, error) {
	t, err := v3eGetTaskTx(ctx, tx, taskID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	g, err := v3eCheckGroupWritableTx(ctx, tx, t.GroupID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	st, err := v3eGetStageTx(ctx, tx, t.StageID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := v3eCheckStageWritableTx(ctx, tx, st); err != nil {
		return nil, nil, nil, nil, err
	}
	w, err := v3eFindTaskWaveTx(ctx, tx, t)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := v3eCheckWaveWritableTx(w); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := v3eCheckTaskWritableTx(t); err != nil {
		return nil, nil, nil, nil, err
	}
	return g, st, w, t, nil
}

func v3eFindTaskWaveTx(ctx context.Context, tx *sql.Tx, t *model.Task) (*model.Wave, error) {
	waves, err := v3eListWavesByStageTx(ctx, tx, t.StageID)
	if err != nil {
		return nil, err
	}
	for i := range waves {
		if waves[i].WaveNumber == t.WaveNumber {
			return &waves[i], nil
		}
	}
	return nil, fmt.Errorf("%w: wave number %d of task %s", model.ErrNotFound, t.WaveNumber, t.TaskID)
}

func v3eGuardWaveScopeTx(ctx context.Context, tx *sql.Tx, waveID string) (*model.Group, *model.Stage, *model.Wave, error) {
	w, err := v3eGetWaveTx(ctx, tx, waveID)
	if err != nil {
		return nil, nil, nil, err
	}
	g, err := v3eCheckGroupWritableTx(ctx, tx, w.GroupID)
	if err != nil {
		return nil, nil, nil, err
	}
	st, err := v3eGetStageTx(ctx, tx, w.StageID)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := v3eCheckStageWritableTx(ctx, tx, st); err != nil {
		return nil, nil, nil, err
	}
	if err := v3eCheckWaveWritableTx(w); err != nil {
		return nil, nil, nil, err
	}
	return g, st, w, nil
}

func v3eTransitionGroupTx(ctx context.Context, tx *sql.Tx, g *model.Group, to model.GroupStatus) error {
	if !model.CanTransitionGroup(g.Status, to) {
		return fmt.Errorf("%w: group %s %s -> %s", model.ErrInvalidTransition, g.GroupID, g.Status, to)
	}
	now := v3eNow()
	if _, err := tx.ExecContext(ctx, `UPDATE groups SET status = ?, updated_at = ? WHERE group_id = ?`, string(to), now, g.GroupID); err != nil {
		return fmt.Errorf("dag: update group %s status: %w", g.GroupID, err)
	}
	g.Status = to
	g.UpdatedAt = now
	return nil
}

func v3eTransitionStageTx(ctx context.Context, tx *sql.Tx, st *model.Stage, to model.StageStatus, fixSub model.StageFixSubStatus) error {
	if !model.CanTransitionStage(st.Status, to) {
		return fmt.Errorf("%w: stage %s %s -> %s", model.ErrInvalidTransition, st.StageID, st.Status, to)
	}
	sub := model.StageFixNone
	if to == model.StageVerifyFailedFixing {
		sub = fixSub
	}
	now := v3eNow()
	if _, err := tx.ExecContext(ctx, `UPDATE stages SET status = ?, fix_sub_status = ?, updated_at = ? WHERE stage_id = ?`,
		string(to), string(sub), now, st.StageID); err != nil {
		return fmt.Errorf("dag: update stage %s status: %w", st.StageID, err)
	}
	st.Status = to
	st.FixSubStatus = sub
	st.UpdatedAt = now
	return nil
}

func v3eSetWaveStatusTx(ctx context.Context, tx *sql.Tx, w *model.Wave, to model.WaveStatus, blockedReason string, strictRole bool) error {
	if w.Status.IsTerminal() {
		return fmt.Errorf("%w: wave %s terminal status %s rejects write", model.ErrInvalidTransition, w.WaveID, w.Status)
	}
	if strictRole {
		if !model.CanTransitionWaveForRole(w.WaveRole, w.Status, to) {
			return fmt.Errorf("%w: wave %s (%s) %s -> %s", model.ErrInvalidTransition, w.WaveID, w.WaveRole, w.Status, to)
		}
	} else if w.Status != to && !model.CanTransitionWave(w.Status, to) {
		// 规格明确指定的受控回退边（如 pending_review/merging → active、merging/conflict → active、active → blocked_workspace）
		allowedOverride := false
		switch to {
		case model.WaveActive:
			allowedOverride = w.Status == model.WavePendingReview || w.Status == model.WaveMerging || w.Status == model.WaveConflictResolving || w.Status == model.WaveBlockedException
		case model.WaveBlockedException:
			allowedOverride = w.Status == model.WaveMerging || w.Status == model.WavePendingReview || w.Status == model.WaveActive
		case model.WaveBlockedWorkspace:
			allowedOverride = w.Status == model.WaveStaged || w.Status == model.WaveActive
		case model.WaveMerging:
			allowedOverride = w.Status == model.WaveActive || w.Status == model.WaveBlockedException
		case model.WaveConflictResolving:
			allowedOverride = w.Status == model.WaveMerging || w.Status == model.WaveBlockedException
		}
		if !allowedOverride {
			return fmt.Errorf("%w: wave %s %s -> %s", model.ErrInvalidTransition, w.WaveID, w.Status, to)
		}
	}
	now := v3eNow()
	if _, err := tx.ExecContext(ctx, `UPDATE waves SET status = ?, blocked_reason = ?, updated_at = ? WHERE wave_id = ?`,
		string(to), blockedReason, now, w.WaveID); err != nil {
		return fmt.Errorf("dag: update wave %s status: %w", w.WaveID, err)
	}
	w.Status = to
	w.BlockedReason = blockedReason
	w.UpdatedAt = now
	return nil
}

func v3eTransitionWaveRoleTx(ctx context.Context, tx *sql.Tx, w *model.Wave, to model.WaveStatus, blockedReason string) error {
	return v3eSetWaveStatusTx(ctx, tx, w, to, blockedReason, true)
}

func v3eSaveTaskTx(ctx context.Context, tx *sql.Tx, t *model.Task, status model.TaskStatus) error {
	now := v3eNow()
	t.Status = status
	t.UpdatedAt = now
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET
		status = ?, notes = ?, manual_hold = ?, manual_hold_reason = ?, manual_released_at = ?,
		executor = ?, target_executor = ?, target_model = ?, target_model_provider = ?, target_reasoning_effort = ?,
		session_id = ?, plan_rev = ?, approval_id = ?, approved_scope_json = ?, report_rev = ?,
		reject_count = ?, rework_count = ?, max_rejects = ?, max_reworks = ?, escalation_reason = ?,
		effective_base_commit = ?, merge_commit = ?, wave_number = ?, assignee_role = ?, coding_profile = ?,
		blocked_reason = ?, verified_task_head_sha = ?, lease_epoch = ?, updated_at = ?
		WHERE task_id = ?`,
		string(status), t.Notes, boolToInt(t.ManualHold), t.ManualHoldReason, t.ManualReleasedAt,
		t.Executor, t.TargetExecutor, t.TargetModel, t.TargetModelProvider, t.TargetReasoningEffort,
		t.SessionID, t.PlanRev, t.ApprovalID, t.ApprovedScopeJSON, t.ReportRev,
		t.RejectCount, t.ReworkCount, t.MaxRejects, t.MaxReworks, t.EscalationReason,
		t.EffectiveBaseCommit, t.MergeCommit, t.WaveNumber, string(t.AssigneeRole), t.CodingProfile,
		t.BlockedReason, t.VerifiedTaskHeadSHA, t.LeaseEpoch, now, t.TaskID)
	if err != nil {
		return fmt.Errorf("dag: save task %s: %w", t.TaskID, err)
	}
	return nil
}

func v3eTransitionTaskTx(ctx context.Context, tx *sql.Tx, t *model.Task, to model.TaskStatus) error {
	if !model.CanTransitionTask(t.Status, to) {
		return fmt.Errorf("%w: task %s %s -> %s", model.ErrInvalidTransition, t.TaskID, t.Status, to)
	}
	return v3eSaveTaskTx(ctx, tx, t, to)
}

func v3eInsertTaskTx(ctx context.Context, tx *sql.Tx, t model.Task) error {
	now := v3eNow()
	if t.CreatedAt == "" {
		t.CreatedAt = now
	}
	if t.UpdatedAt == "" {
		t.UpdatedAt = now
	}
	if t.AssigneeRole == "" {
		t.AssigneeRole = model.AssigneeRoleExecutor
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO tasks (`+v3eTaskCols+`) VALUES (`+v3ePlaceholdersFor(v3eTaskCols)+`)`,
		t.TaskID, t.GroupID, t.Title, t.Notes, t.Purpose, t.Goal, t.ImpactScope, t.TaskDir, string(t.Status),
		boolToInt(t.ManualHold), t.ManualHoldReason, t.ManualReleasedAt, t.WorktreePath, t.BranchName,
		t.Executor, t.TargetExecutor, t.TargetModel, t.TargetModelProvider, t.TargetReasoningEffort,
		t.SessionID, t.PlanRev, t.ApprovalID, t.ApprovedScopeJSON, t.PatchPath,
		t.DeliveryReportPath, t.RejectCount, t.ReworkCount, t.MaxRejects, t.MaxReworks,
		t.LastSeq, t.EscalationReason, t.EffectiveBaseCommit, t.MergeCommit, t.ReportRev,
		t.InputTokens, t.OutputTokens, t.CachedInputTokens, t.LastFailureFingerprint,
		t.SameFailureStreak, t.ScopeCheckJSON, t.StageID, t.WaveNumber, string(t.AssigneeRole),
		t.CodingProfile, t.BlockedReason, t.VerifiedTaskHeadSHA, t.LeaseEpoch, t.CreatedAt, t.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dag: insert task %s: %w", t.TaskID, err)
	}
	if err := insertDepsTx(ctx, tx, t.TaskID, t.DependsOn); err != nil {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// 事务内租约与凭据 helper（纯 tx SQL，对应 db/reliability.go 的表结构）
// ---------------------------------------------------------------------------

func v3eInsertCredentialTx(ctx context.Context, tx *sql.Tx, cred model.ApprovalCredential) (*model.ApprovalCredential, error) {
	if cred.Kind == "" {
		cred.Kind = model.CredentialKindPlanApproval
	}
	if strings.TrimSpace(cred.CredentialID) == "" {
		h, err := v3eRandHex(12)
		if err != nil {
			return nil, err
		}
		cred.CredentialID = "cred-" + h
	}
	if strings.TrimSpace(cred.Nonce) == "" {
		n, err := v3eRandHex(16)
		if err != nil {
			return nil, err
		}
		cred.Nonce = n
	}
	if strings.TrimSpace(cred.ApprovedScopeJSON) == "" {
		cred.ApprovedScopeJSON = "[]"
	}
	if !json.Valid([]byte(cred.ApprovedScopeJSON)) {
		return nil, fmt.Errorf("%w: approved_scope_json is not valid JSON", model.ErrInvalidTransition)
	}
	now := time.Now().UTC()
	if strings.TrimSpace(cred.ExpiresAt) == "" {
		cred.ExpiresAt = now.Add(time.Duration(v3DefaultCredTTLSeconds) * time.Second).Format(time.RFC3339Nano)
	}
	cred.CreatedAt = now.Format(time.RFC3339Nano)
	cred.ConsumedAt, cred.ConsumedRef, cred.ConsumedSHA, cred.RevokedAt = "", "", "", ""
	_, err := tx.ExecContext(ctx,
		`INSERT INTO approval_credentials (credential_id, kind, group_id, stage_id, wave_id, task_id, session_id, lease_epoch, expected_base_sha, approved_scope_json, attempt, nonce, expires_at, consumed_at, consumed_ref, consumed_sha, revoked_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cred.CredentialID, string(cred.Kind), cred.GroupID, cred.StageID, cred.WaveID, cred.TaskID, cred.SessionID,
		cred.LeaseEpoch, cred.ExpectedBaseSHA, cred.ApprovedScopeJSON, cred.Attempt, cred.Nonce, cred.ExpiresAt,
		"", "", "", "", cred.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("dag: insert approval credential: %w", err)
	}
	return &cred, nil
}

// v3eRotateLeaseTx 轮换 scopeKey 的单活租约（lease_epoch 单调递增、清除 revoked_at）并吊销旧未消费凭据。
func v3eRotateLeaseTx(ctx context.Context, tx *sql.Tx, scopeKey, taskID, groupID, waveID, sessionID, executorID string, ttlSec int64) (*model.SessionLease, error) {
	if scopeKey == "" || sessionID == "" {
		return nil, fmt.Errorf("%w: session lease requires scope_key and session_id", model.ErrInvalidTransition)
	}
	if ttlSec <= 0 {
		ttlSec = v3DefaultLeaseTTLSeconds
	}
	var epoch int64 = 1
	var cur int64
	err := tx.QueryRowContext(ctx, `SELECT lease_epoch FROM session_leases WHERE scope_key = ?`, scopeKey).Scan(&cur)
	if err == nil {
		epoch = cur + 1
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	now := time.Now().UTC()
	lease := &model.SessionLease{
		TaskID: taskID, GroupID: groupID, SessionID: sessionID, LeaseEpoch: epoch,
		ExecutorID: executorID, LeaseTTLSec: ttlSec,
		HeartbeatAt: now.Format(time.RFC3339Nano), ExpiresAt: now.Add(time.Duration(ttlSec) * time.Second).Format(time.RFC3339Nano),
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO session_leases (scope_key, task_id, group_id, session_id, lease_epoch, executor_id, lease_ttl_sec, heartbeat_at, expires_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(scope_key) DO UPDATE SET task_id = excluded.task_id, group_id = excluded.group_id, session_id = excluded.session_id, lease_epoch = excluded.lease_epoch, executor_id = excluded.executor_id, lease_ttl_sec = excluded.lease_ttl_sec, heartbeat_at = excluded.heartbeat_at, expires_at = excluded.expires_at, revoked_at = excluded.revoked_at`,
		scopeKey, taskID, groupID, sessionID, epoch, executorID, ttlSec, lease.HeartbeatAt, lease.ExpiresAt, "")
	if err != nil {
		return nil, fmt.Errorf("dag: upsert session lease: %w", err)
	}
	nowStr := now.Format(time.RFC3339Nano)
	switch {
	case taskID != "":
		_, err = tx.ExecContext(ctx, `UPDATE approval_credentials SET revoked_at = ? WHERE task_id = ? AND consumed_at = '' AND revoked_at = ''`, nowStr, taskID)
	case waveID != "":
		_, err = tx.ExecContext(ctx, `UPDATE approval_credentials SET revoked_at = ? WHERE wave_id = ? AND kind = ? AND consumed_at = '' AND revoked_at = ''`, nowStr, waveID, string(model.CredentialKindWaveConflict))
	}
	if err != nil {
		return nil, fmt.Errorf("dag: revoke old credentials on lease rotate: %w", err)
	}
	return lease, nil
}

// v3eRevokeTaskLeaseTx 递增 lease_epoch 并吊销租约与全部未消费凭据（不依赖存在既有租约）。
func v3eRevokeTaskLeaseTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	now := v3eNow()
	if _, err := tx.ExecContext(ctx,
		`UPDATE session_leases SET lease_epoch = lease_epoch + 1, revoked_at = ? WHERE scope_key = ? OR task_id = ?`,
		now, taskID, taskID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE approval_credentials SET revoked_at = ? WHERE task_id = ? AND consumed_at = '' AND revoked_at = ''`,
		now, taskID); err != nil {
		return err
	}
	return nil
}

func (e *Engine) v3eEmitEvent(ctx context.Context, tx *sql.Tx, groupID, taskID, eventType string, payload map[string]any, actorRole string) error {
	if payload == nil {
		payload = map[string]any{}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("dag: marshal group event %s payload: %w", eventType, err)
	}
	if actorRole == "" {
		actorRole = "hub"
	}
	if _, err := e.store.AppendGroupEventTx(ctx, tx, model.GroupEvent{
		GroupID: groupID, TaskID: taskID, EventType: eventType, PayloadJSON: string(b), ActorRole: actorRole,
	}); err != nil {
		return err
	}
	// 同步写入 legacy events 表，保持既有 v2.0 SSE 与 ListEventsSince 可观测性。
	_, err = appendEventTx(ctx, tx, groupID, taskID, eventType, string(b), actorRole)
	return err
}

// ---------------------------------------------------------------------------
// 拓扑分层与 Stage/Wave/Task 构建
// ---------------------------------------------------------------------------

type v3eWavePlan struct {
	WaveNumber   int
	Role         model.WaveRole
	WaveExecutor string
	Tasks        []model.Task
}

func v3eBuildWavePlans(g *model.Group, stage model.Stage, specs []V3TaskSpec, priorTaskIDs map[string]bool) ([]v3eWavePlan, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("%w: stage %s must contain at least one task", model.ErrInvalidTransition, stage.StageID)
	}
	ids := make([]string, len(specs))
	roleOf := make([]model.AssigneeRole, len(specs))
	waveOf := make([]int, len(specs))
	wexecOf := make([]string, len(specs))
	depsOf := make([][]string, len(specs))
	idSet := map[string]int{}
	for i, s := range specs {
		id := strings.TrimSpace(s.TaskID)
		if id == "" {
			id = fmt.Sprintf("%s-t%d", stage.StageID, i+1)
		}
		if _, dup := idSet[id]; dup {
			return nil, fmt.Errorf("%w: task %s", model.ErrDuplicateID, id)
		}
		ids[i] = id
		idSet[id] = i
	}
	for i, s := range specs {
		role := s.AssigneeRole
		if role == "" {
			role = model.AssigneeRoleExecutor
		}
		if role != model.AssigneeRoleExecutor && role != model.AssigneeRoleArchitect {
			return nil, fmt.Errorf("%w: invalid assignee_role %q for task %s", model.ErrInvalidTransition, role, ids[i])
		}
		wn := s.Wave
		if wn == 0 {
			wn = s.WaveNumber
		} else if s.WaveNumber != 0 && s.WaveNumber != wn {
			return nil, fmt.Errorf("%w: task %s wave and wave_number conflict", model.ErrInvalidTransition, ids[i])
		}
		if wn < 0 {
			return nil, fmt.Errorf("%w: wave number must be positive for task %s", model.ErrInvalidTransition, ids[i])
		}
		roleOf[i] = role
		waveOf[i] = wn
		exec := strings.TrimSpace(s.WaveExecutor)
		if exec == "" {
			exec = strings.TrimSpace(s.TargetExecutor)
		}
		if role == model.AssigneeRoleExecutor {
			if exec == "" {
				exec = strings.TrimSpace(g.DefaultExecutor)
			}
			if exec == "" {
				return nil, fmt.Errorf("%w: executor task %s requires wave_executor or group default_executor", model.ErrInvalidTransition, ids[i])
			}
		} else {
			exec = ""
		}
		wexecOf[i] = exec
		seenDep := map[string]bool{}
		for _, d := range s.DependsOn {
			dep := strings.TrimSpace(d)
			if dep == "" {
				return nil, fmt.Errorf("%w: empty dependency for task %s", model.ErrInvalidTransition, ids[i])
			}
			if dep == ids[i] {
				return nil, fmt.Errorf("%w: task %s depends on itself", model.ErrCycleDetected, ids[i])
			}
			if !seenDep[dep] {
				seenDep[dep] = true
				depsOf[i] = append(depsOf[i], dep)
			}
		}
		for _, dep := range depsOf[i] {
			if _, inStage := idSet[dep]; !inStage && !priorTaskIDs[dep] {
				return nil, fmt.Errorf("%w: task %s depends on %s", model.ErrUnknownDependency, ids[i], dep)
			}
		}
	}
	indeg := make([]int, len(specs))
	adj := make([][]int, len(specs))
	for i := range specs {
		for _, dep := range depsOf[i] {
			if j, ok := idSet[dep]; ok {
				adj[j] = append(adj[j], i)
				indeg[i]++
			}
		}
	}
	queue := []int{}
	for i := 0; i < len(specs); i++ {
		if indeg[i] == 0 {
			queue = append(queue, i)
		}
	}
	sort.Slice(queue, func(a, b int) bool { return ids[queue[a]] < ids[queue[b]] })
	topo := make([]int, 0, len(specs))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		topo = append(topo, cur)
		for _, nx := range adj[cur] {
			indeg[nx]--
			if indeg[nx] == 0 {
				queue = append(queue, nx)
			}
		}
	}
	if len(topo) != len(specs) {
		return nil, fmt.Errorf("%w: dependency cycle detected in stage %s", model.ErrCycleDetected, stage.StageID)
	}

	type slotInfo struct {
		role model.WaveRole
		exec string
		cnt  int
	}
	slots := map[int]slotInfo{}
	for i := range specs {
		if waveOf[i] > 0 {
			wr := model.WaveRole(roleOf[i])
			info, exists := slots[waveOf[i]]
			if !exists {
				info = slotInfo{role: wr, exec: wexecOf[i]}
			} else {
				if info.role != wr {
					return nil, fmt.Errorf("%w: wave %d mixes architect and executor tasks", model.ErrInvalidTransition, waveOf[i])
				}
				if wr == model.WaveRoleExecutor && info.exec != wexecOf[i] {
					return nil, fmt.Errorf("%w: wave %d binds multiple wave_executor (%s vs %s)", model.ErrInvalidTransition, waveOf[i], info.exec, wexecOf[i])
				}
			}
			info.cnt++
			if wr == model.WaveRoleArchitect && info.cnt > 1 {
				return nil, fmt.Errorf("%w: pure architect wave %d may contain at most 1 task", model.ErrInvalidTransition, waveOf[i])
			}
			slots[waveOf[i]] = info
		}
	}

	for i := range specs {
		if waveOf[i] == 0 {
			continue
		}
		for _, dep := range depsOf[i] {
			if j, ok := idSet[dep]; ok && waveOf[j] > 0 && waveOf[j] >= waveOf[i] {
				return nil, fmt.Errorf("%w: task %s (wave %d) depends on %s in same or later wave %d",
					model.ErrInvalidTransition, ids[i], waveOf[i], ids[j], waveOf[j])
			}
		}
	}

	upper := make([]int, len(specs))
	const inf = int(^uint(0) >> 1)
	for i := range upper {
		upper[i] = inf
	}
	for k := len(topo) - 1; k >= 0; k-- {
		i := topo[k]
		if waveOf[i] > 0 {
			upper[i] = waveOf[i] - 1
		}
		for _, nx := range adj[i] {
			if upper[nx]-1 < upper[i] {
				upper[i] = upper[nx] - 1
			}
		}
	}

	assigned := make([]int, len(specs))
	copy(assigned, waveOf)
	for _, i := range topo {
		if assigned[i] > 0 {
			continue
		}
		minW := 1
		for _, dep := range depsOf[i] {
			if j, ok := idSet[dep]; ok && assigned[j] >= minW {
				minW = assigned[j] + 1
			}
		}
		w := minW
		role := model.WaveRole(roleOf[i])
		for {
			info, ok := slots[w]
			if !ok {
				break
			}
			compatible := info.role == role
			if role == model.WaveRoleArchitect {
				compatible = compatible && info.cnt < 1
			} else {
				compatible = compatible && info.exec == wexecOf[i]
			}
			if compatible {
				break
			}
			w++
		}
		if w > upper[i] {
			return nil, fmt.Errorf("%w: task %s cannot be auto-placed before explicit dependent wave", model.ErrInvalidTransition, ids[i])
		}
		info, ok := slots[w]
		if !ok {
			info = slotInfo{role: role, exec: wexecOf[i], cnt: 0}
		}
		info.cnt++
		slots[w] = info
		assigned[i] = w
	}

	for i := range specs {
		for _, dep := range depsOf[i] {
			if j, ok := idSet[dep]; ok && assigned[j] >= assigned[i] {
				return nil, fmt.Errorf("%w: dependency %s -> %s violates wave barrier (%d >= %d)",
					model.ErrInvalidTransition, ids[i], dep, assigned[i], assigned[j])
			}
		}
	}

	waveNums := make([]int, 0, len(slots))
	for wn := range slots {
		waveNums = append(waveNums, wn)
	}
	sort.Ints(waveNums)
	plans := make([]v3eWavePlan, 0, len(waveNums))
	idxByNum := map[int]int{}
	for _, wn := range waveNums {
		idxByNum[wn] = len(plans)
		plans = append(plans, v3eWavePlan{WaveNumber: wn, Role: slots[wn].role, WaveExecutor: slots[wn].exec, Tasks: []model.Task{}})
	}
	for i := range specs {
		pi := idxByNum[assigned[i]]
		s := specs[i]
		role := roleOf[i]
		exec := strings.TrimSpace(s.WaveExecutor)
		if exec == "" {
			exec = strings.TrimSpace(s.TargetExecutor)
		}
		if role == model.AssigneeRoleExecutor {
			if exec == "" {
				exec = strings.TrimSpace(g.DefaultExecutor)
			}
		} else if exec == "" {
			exec = strings.TrimSpace(g.OwnerArchitect)
		}
		targetModel := strings.TrimSpace(s.TargetModel)
		if targetModel == "" {
			targetModel = g.DefaultModel
		}
		provider := strings.TrimSpace(s.TargetModelProvider)
		if provider == "" {
			provider = g.DefaultModelProvider
		}
		effort := strings.TrimSpace(s.TargetReasoningEffort)
		if effort == "" {
			effort = g.DefaultReasoningEffort
		}
		mr := s.MaxRejects
		if mr <= 0 {
			mr = v3DefaultMaxRejects
		}
		mrw := s.MaxReworks
		if mrw <= 0 {
			mrw = v3DefaultMaxReworks
		}
		base := g.BaseCommit
		if stage.StageBaseSHA != "" {
			base = stage.StageBaseSHA
		}
		t := model.Task{
			TaskID: ids[i], GroupID: g.GroupID, Title: strings.TrimSpace(s.Title), Notes: s.Notes,
			Purpose: s.Purpose, Goal: s.Goal, ImpactScope: s.ImpactScope, Status: model.StatusStaged,
			BranchName: "maesgate/" + g.GroupID + "/" + ids[i], TargetExecutor: exec,
			TargetModel: targetModel, TargetModelProvider: provider, TargetReasoningEffort: effort,
			MaxRejects: mr, MaxReworks: mrw, EffectiveBaseCommit: base,
			StageID: stage.StageID, WaveNumber: assigned[i], AssigneeRole: role, CodingProfile: s.CodingProfile,
			DependsOn: append([]string(nil), s.DependsOn...),
		}
		plans[pi].Tasks = append(plans[pi].Tasks, t)
	}
	return plans, nil
}

func (e *Engine) v3eInsertPlannedStageTx(ctx context.Context, tx *sql.Tx, g *model.Group, st model.Stage, plans []v3eWavePlan) error {
	cmds := st.StageVerifyCommands
	if cmds == nil {
		cmds = []string{}
	}
	cmdsJSON, err := json.Marshal(cmds)
	if err != nil {
		return err
	}
	now := v3eNow()
	if st.CreatedAt == "" {
		st.CreatedAt = now
	}
	st.UpdatedAt = now
	docsOnly := 0
	if st.DocsOnly {
		docsOnly = 1
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO stages (`+v3eStageCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		st.StageID, st.GroupID, st.Seq, st.Title, string(st.Status), string(st.FixSubStatus), st.StageBaseSHA,
		docsOnly, string(cmdsJSON), st.AutoFixAttempts, st.LastVerifiedGroupSHA, st.ReviewedCommitSHA, st.CreatedAt, st.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dag: insert stage %s: %w", st.StageID, err)
	}
	for _, wp := range plans {
		waveID := fmt.Sprintf("%s-w%d", st.StageID, wp.WaveNumber)
		wbase := st.StageBaseSHA
		if wbase == "" {
			wbase = g.BaseCommit
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO waves (`+v3eWaveCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			waveID, g.GroupID, st.StageID, wp.WaveNumber, string(wp.Role), wp.WaveExecutor, string(model.WaveStaged),
			"", wbase, "", 0, now, now)
		if err != nil {
			return fmt.Errorf("dag: insert wave %s: %w", waveID, err)
		}
		for _, t := range wp.Tasks {
			if err := v3eInsertTaskTx(ctx, tx, t); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateV3StageSpecCommands(spec V3StageSpec) ([]string, error) {
	cmds := v3eCleanCommands(spec.StageVerifyCommands)
	if !spec.DocsOnly && len(cmds) == 0 {
		return nil, fmt.Errorf("%w: non docs_only stage requires non-empty stage_verify_commands", model.ErrInvalidTransition)
	}
	return cmds, nil
}

// ---------------------------------------------------------------------------
// 大组与阶段生命周期 API
// ---------------------------------------------------------------------------

// CreateV3Group 创建四层大组（默认 1 个 Stage，或按 input.Stages 多阶段），初始化 Group=staged、Stage=staged、Wave=staged。
// 支持显式 wave 编号或按 (depends_on, assignee_role, wave_executor) 自动拓扑分层；硬拦截混排角色与纯架构师多任务。
func (e *Engine) CreateV3Group(ctx context.Context, input CreateV3GroupInput) (*V3GroupSnapshot, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	input.GroupID = strings.TrimSpace(input.GroupID)
	input.BaseCommit = strings.TrimSpace(input.BaseCommit)
	if input.GroupID == "" || input.BaseCommit == "" {
		return nil, fmt.Errorf("%w: group_id and base_commit are required", model.ErrInvalidTransition)
	}
	stagesSpec := input.Stages
	if len(stagesSpec) == 0 {
		if len(input.Tasks) == 0 {
			return nil, fmt.Errorf("%w: CreateV3Group requires at least one stage with tasks", model.ErrInvalidTransition)
		}
		stagesSpec = []V3StageSpec{{Seq: 1, Title: input.Title, DocsOnly: input.DocsOnly, StageVerifyCommands: input.StageVerifyCommands, Tasks: input.Tasks}}
	}
	for i := range stagesSpec {
		cmds, err := validateV3StageSpecCommands(stagesSpec[i])
		if err != nil {
			return nil, err
		}
		stagesSpec[i].StageVerifyCommands = cmds
	}

	g := model.Group{
		GroupID: input.GroupID, RepoPath: input.RepoPath, BaseCommit: input.BaseCommit,
		IntegrationBranch: input.IntegrationBranch, Title: input.Title, Notes: input.Notes,
		Purpose: input.Purpose, Goal: input.Goal, ImpactScope: input.ImpactScope,
		DesignDocPath: input.DesignDocPath, ManifestPath: input.ManifestPath,
		OwnerArchitect: input.OwnerArchitect, DefaultExecutor: input.DefaultExecutor,
		DefaultModel: input.DefaultModel, DefaultModelProvider: input.DefaultModelProvider,
		DefaultReasoningEffort: input.DefaultReasoningEffort, Status: model.GroupStaged,
		DispatchMode: normalizeDispatchMode(input.DispatchMode), ParentGroupID: input.ParentGroupID,
		CreatedAt: model.Now(), UpdatedAt: model.Now(),
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		if err := insertGroupTx(ctx, tx, g); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return fmt.Errorf("%w: group %s", model.ErrDuplicateID, g.GroupID)
			}
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE groups SET project_id = ?, folder_name = ?, normalized_remote_url = ?, repo_fingerprint = ? WHERE group_id = ?`,
			input.ProjectID, input.FolderName, input.NormalizedRemoteURL, input.RepoFingerprint, g.GroupID); err != nil {
			return err
		}
		priorIDs := map[string]bool{}
		for idx, ss := range stagesSpec {
			seq := ss.Seq
			if seq <= 0 {
				seq = idx + 1
			}
			sid := strings.TrimSpace(ss.StageID)
			if sid == "" {
				sid = fmt.Sprintf("%s-S%d", g.GroupID, seq)
			}
			st := model.Stage{
				StageID: sid, GroupID: g.GroupID, Seq: seq, Title: ss.Title,
				Status: model.StageStaged, DocsOnly: ss.DocsOnly, StageVerifyCommands: ss.StageVerifyCommands,
			}
			plans, err := v3eBuildWavePlans(&g, st, ss.Tasks, priorIDs)
			if err != nil {
				return err
			}
			if err := e.v3eInsertPlannedStageTx(ctx, tx, &g, st, plans); err != nil {
				return err
			}
			for _, wp := range plans {
				for _, t := range wp.Tasks {
					priorIDs[t.TaskID] = true
				}
			}
		}
		return e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventGroupCreated, map[string]any{
			"status": string(g.Status), "base_commit": g.BaseCommit, "stages": len(stagesSpec), "version": "v3",
		}, "architect")
	})
	if err != nil {
		return nil, err
	}
	return e.GetV3GroupSnapshot(ctx, g.GroupID)
}

// GetV3GroupSnapshot 只读读取四层大组的完整快照。
func (e *Engine) GetV3GroupSnapshot(ctx context.Context, groupID string) (*V3GroupSnapshot, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out *V3GroupSnapshot
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, err := getGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		stages, err := v3eListStagesTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		waves, err := v3eListWavesByGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		tasks, err := v3eListTasksByGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		out = &V3GroupSnapshot{Group: *g, Stages: stages, Waves: waves, Tasks: tasks}
		return nil
	})
	return out, err
}

// AddV3Stage 追加渐进 Stage：仅 Group 处于 staged / active / ready_to_merge 可追加；追加后 ready_to_merge 自动回落 active。
func (e *Engine) AddV3Stage(ctx context.Context, groupID string, spec V3StageSpec) (*V3StageSnapshot, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	cmds, err := validateV3StageSpecCommands(spec)
	if err != nil {
		return nil, err
	}
	spec.StageVerifyCommands = cmds
	var stageID string
	err = e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, err := v3eCheckGroupWritableTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		switch g.Status {
		case model.GroupStaged, model.GroupActive, model.GroupReadyToMerge:
		default:
			return fmt.Errorf("%w: add-stage not allowed when group status is %s", model.ErrInvalidTransition, g.Status)
		}
		existingStages, err := v3eListStagesTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		maxSeq := 0
		for _, st := range existingStages {
			if st.Seq > maxSeq {
				maxSeq = st.Seq
			}
			if strings.TrimSpace(spec.StageID) != "" && st.StageID == strings.TrimSpace(spec.StageID) {
				return fmt.Errorf("%w: stage %s", model.ErrDuplicateID, spec.StageID)
			}
		}
		existingTasks, err := v3eListTasksByGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		priorIDs := map[string]bool{}
		for _, t := range existingTasks {
			priorIDs[t.TaskID] = true
		}
		seq := spec.Seq
		if seq <= 0 {
			seq = maxSeq + 1
		}
		sid := strings.TrimSpace(spec.StageID)
		if sid == "" {
			sid = fmt.Sprintf("%s-S%d", groupID, seq)
		}
		stageID = sid
		st := model.Stage{
			StageID: sid, GroupID: groupID, Seq: seq, Title: spec.Title,
			Status: model.StageStaged, DocsOnly: spec.DocsOnly, StageVerifyCommands: spec.StageVerifyCommands,
		}
		plans, err := v3eBuildWavePlans(g, st, spec.Tasks, priorIDs)
		if err != nil {
			return err
		}
		if err := e.v3eInsertPlannedStageTx(ctx, tx, g, st, plans); err != nil {
			return err
		}
		if g.Status == model.GroupReadyToMerge {
			if err := v3eTransitionGroupTx(ctx, tx, g, model.GroupActive); err != nil {
				return err
			}
		}
		return e.v3eEmitEvent(ctx, tx, groupID, "", v3EventStageAdded, map[string]any{
			"stage_id": sid, "seq": seq, "status": string(model.StageStaged), "docs_only": spec.DocsOnly,
		}, "architect")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eStageSnapshot(ctx, stageID)
}

func (e *Engine) v3eStageSnapshot(ctx context.Context, stageID string) (*V3StageSnapshot, error) {
	var out *V3StageSnapshot
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3eGetStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		waves, err := v3eListWavesByStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		tasks, err := v3eListTasksByStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		out = &V3StageSnapshot{Stage: *st, Waves: waves, Tasks: tasks}
		return nil
	})
	return out, err
}

// DeleteV3Stage 删除未启动（staged）阶段；删后若 Group 处于 active 且其余 Stage 均 done（非空）则自动回落 ready_to_merge。
func (e *Engine) DeleteV3Stage(ctx context.Context, stageID string) error {
	if err := e.ready(); err != nil {
		return err
	}
	return e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3eGetStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		g, err := v3eCheckGroupWritableTx(ctx, tx, st.GroupID)
		if err != nil {
			return err
		}
		if st.Status != model.StageStaged {
			return fmt.Errorf("%w: delete-stage only allowed on staged stage, got %s", model.ErrInvalidTransition, st.Status)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_deps WHERE task_id IN (SELECT task_id FROM tasks WHERE stage_id = ?) OR depends_on IN (SELECT task_id FROM tasks WHERE stage_id = ?)`, st.StageID, st.StageID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM approvals WHERE task_id IN (SELECT task_id FROM tasks WHERE stage_id = ?)`, st.StageID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_leases WHERE group_id = ? AND task_id IN (SELECT task_id FROM tasks WHERE stage_id = ?)`, st.GroupID, st.StageID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE stage_id = ?`, st.StageID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM waves WHERE stage_id = ?`, st.StageID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM stages WHERE stage_id = ?`, st.StageID); err != nil {
			return err
		}
		remaining, err := v3eListStagesTx(ctx, tx, g.GroupID)
		if err != nil {
			return err
		}
		allDone := len(remaining) > 0
		for _, r := range remaining {
			if r.Status != model.StageDone {
				allDone = false
				break
			}
		}
		if allDone && g.Status == model.GroupActive {
			if err := v3eTransitionGroupTx(ctx, tx, g, model.GroupReadyToMerge); err != nil {
				return err
			}
		}
		return e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventStageDeleted, map[string]any{
			"stage_id": st.StageID, "group_status": string(g.Status),
		}, "architect")
	})
}

// DeleteV3StagedGroup 删除仍处于 staged 的大组及其全部 Stage/Wave/Task 记录（同事务写 group_deleted 事件）。
func (e *Engine) DeleteV3StagedGroup(ctx context.Context, groupID string) error {
	if err := e.ready(); err != nil {
		return err
	}
	return e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, err := v3eCheckGroupWritableTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if g.Status != model.GroupStaged {
			return fmt.Errorf("%w: delete-group only allowed on staged group, got %s", model.ErrInvalidTransition, g.Status)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_deps WHERE task_id IN (SELECT task_id FROM tasks WHERE group_id = ?) OR depends_on IN (SELECT task_id FROM tasks WHERE group_id = ?)`, groupID, groupID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM approvals WHERE task_id IN (SELECT task_id FROM tasks WHERE group_id = ?)`, groupID); err != nil {
			return err
		}
		if err := e.v3eEmitEvent(ctx, tx, groupID, "", "group_deleted", map[string]any{"group_id": groupID}, "architect"); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM session_leases WHERE group_id = ?`,
			`DELETE FROM approval_credentials WHERE group_id = ?`,
			`DELETE FROM tasks WHERE group_id = ?`,
			`DELETE FROM waves WHERE group_id = ?`,
			`DELETE FROM stages WHERE group_id = ?`,
			`DELETE FROM groups WHERE group_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, groupID); err != nil {
				return err
			}
		}
		return nil
	})
}

// StartV3Stage 启动阶段：首次 staged→running 锁死 stage_base_sha 永不覆写，Group staged→active，并激活前置已完成的 Wave。
// 当 Stage 处于 verify_failed_fixing(architect_fixing) 时：仅启动新追加/尚未启动的修补 Wave 进入 running，绝不重算 stage_base_sha。
func (e *Engine) StartV3Stage(ctx context.Context, stageID string, baseSHA ...string) (*V3StageSnapshot, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3eGetStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		g, err := v3eCheckGroupWritableTx(ctx, tx, st.GroupID)
		if err != nil {
			return err
		}
		if err := v3eCheckStageWritableTx(ctx, tx, st); err != nil {
			return err
		}
		switch st.Status {
		case model.StageStaged:
			base := ""
			if len(baseSHA) > 0 {
				base = strings.TrimSpace(baseSHA[0])
			}
			if base == "" {
				base = st.StageBaseSHA
			}
			if base == "" {
				base = strings.TrimSpace(g.BaseCommit)
			}
			if base == "" {
				return fmt.Errorf("%w: stage_base_sha must not be empty", model.ErrInvalidTransition)
			}
			if err := v3eTransitionStageTx(ctx, tx, st, model.StageRunning, model.StageFixNone); err != nil {
				return err
			}
			// 仅当 stage_base_sha 仍为空时首次写死；此后任何调用均返回已锁定值且绝不覆写。
			if _, err := tx.ExecContext(ctx, `UPDATE stages SET stage_base_sha = ?, updated_at = ? WHERE stage_id = ? AND stage_base_sha = ''`, base, v3eNow(), st.StageID); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT stage_base_sha FROM stages WHERE stage_id = ?`, st.StageID).Scan(&st.StageBaseSHA); err != nil {
				return err
			}
			if g.Status == model.GroupStaged {
				if err := v3eTransitionGroupTx(ctx, tx, g, model.GroupActive); err != nil {
					return err
				}
				if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", "group_started", map[string]any{"status": string(g.Status)}, "architect"); err != nil {
					return err
				}
			}
			if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventStageStarted, map[string]any{
				"stage_id": st.StageID, "status": string(st.Status), "stage_base_sha": st.StageBaseSHA,
			}, "architect"); err != nil {
				return err
			}
		case model.StageVerifyFailedFixing:
			if st.FixSubStatus != model.StageFixArchitectFixing {
				return fmt.Errorf("%w: start-stage on verify_failed_fixing requires architect_fixing sub-status, got %s", model.ErrInvalidTransition, st.FixSubStatus)
			}
			lockedSHA := st.StageBaseSHA
			if err := v3eTransitionStageTx(ctx, tx, st, model.StageRunning, model.StageFixNone); err != nil {
				return err
			}
			st.StageBaseSHA = lockedSHA
			if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventStageStarted, map[string]any{
				"stage_id": st.StageID, "status": string(st.Status), "stage_base_sha": lockedSHA, "repair_restart": true,
			}, "architect"); err != nil {
				return err
			}
		case model.StageRunning:
			// 幂等重入（如 architect-abort 将 Wave 打回 staged 后重新启动）：不改 Stage 状态、不重算 stage_base_sha。
		default:
			return fmt.Errorf("%w: start-stage not allowed from stage status %s", model.ErrInvalidTransition, st.Status)
		}
		return e.v3eUnlockReadyWavesTx(ctx, tx, g, st)
	})
	if err != nil {
		return nil, err
	}
	return e.v3eStageSnapshot(ctx, stageID)
}

// AppendV3Wave 在 staged 或 verify_failed_fixing(architect_fixing) 的 Stage 末尾追加新 Wave（architect_fixing 补修补 Wave 专用入口）。
// 明确拒绝在 verifying（纯验收态）或 running/done 阶段追加 Wave。
func (e *Engine) AppendV3Wave(ctx context.Context, stageID string, tasks []V3TaskSpec) (*V3StageSnapshot, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		st, err := v3eGetStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		g, err := v3eCheckGroupWritableTx(ctx, tx, st.GroupID)
		if err != nil {
			return err
		}
		if err := v3eCheckStageWritableTx(ctx, tx, st); err != nil {
			return err
		}
		allowed := st.Status == model.StageStaged || (st.Status == model.StageVerifyFailedFixing && st.FixSubStatus == model.StageFixArchitectFixing)
		if !allowed {
			return fmt.Errorf("%w: cannot append wave to stage %s in status %s (%s)", model.ErrInvalidTransition, stageID, st.Status, st.FixSubStatus)
		}
		existingWaves, err := v3eListWavesByStageTx(ctx, tx, stageID)
		if err != nil {
			return err
		}
		maxWN := 0
		for _, w := range existingWaves {
			if w.WaveNumber > maxWN {
				maxWN = w.WaveNumber
			}
		}
		normTasks := append([]V3TaskSpec(nil), tasks...)
		for i := range normTasks {
			if normTasks[i].Wave == 0 && normTasks[i].WaveNumber == 0 {
				normTasks[i].Wave = maxWN + 1
			}
		}
		allPrior, err := v3eListTasksByGroupTx(ctx, tx, g.GroupID)
		if err != nil {
			return err
		}
		priorIDs := map[string]bool{}
		for _, t := range allPrior {
			priorIDs[t.TaskID] = true
		}
		plans, err := v3eBuildWavePlans(g, *st, normTasks, priorIDs)
		if err != nil {
			return err
		}
		now := v3eNow()
		wbase := st.StageBaseSHA
		if wbase == "" {
			wbase = g.BaseCommit
		}
		for _, wp := range plans {
			if wp.WaveNumber <= maxWN {
				return fmt.Errorf("%w: wave_number %d already exists in stage %s", model.ErrDuplicateID, wp.WaveNumber, stageID)
			}
			waveID := fmt.Sprintf("%s-w%d", stageID, wp.WaveNumber)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO waves (`+v3eWaveCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				waveID, g.GroupID, st.StageID, wp.WaveNumber, string(wp.Role), wp.WaveExecutor, string(model.WaveStaged),
				"", wbase, "", 0, now, now); err != nil {
				return err
			}
			for _, t := range wp.Tasks {
				if priorIDs[t.TaskID] {
					return fmt.Errorf("%w: task %s", model.ErrDuplicateID, t.TaskID)
				}
				if err := v3eInsertTaskTx(ctx, tx, t); err != nil {
					return err
				}
			}
		}
		return e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventStageWavesAdded, map[string]any{
			"stage_id": stageID, "wave_count": len(plans),
		}, "architect")
	})
	if err != nil {
		return nil, err
	}
	return e.v3eStageSnapshot(ctx, stageID)
}

// v3eUnlockReadyWavesTx 在 Stage running 态下，将“所有前置 Wave 均 done”的首个未启动 Wave 激活并解锁其任务。
func (e *Engine) v3eUnlockReadyWavesTx(ctx context.Context, tx *sql.Tx, g *model.Group, st *model.Stage) error {
	if st.Status != model.StageRunning {
		return nil
	}
	waves, err := v3eListWavesByStageTx(ctx, tx, st.StageID)
	if err != nil {
		return err
	}
	prevDone := true
	for i := range waves {
		w := &waves[i]
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		if prevDone && w.Status != model.WaveDone {
			if w.Status == model.WaveStaged {
				wbase := w.WaveBaseSHA
				if wbase == "" {
					wbase = st.StageBaseSHA
				}
				if wbase == "" {
					wbase = g.BaseCommit
				}
				if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_base_sha = ?, updated_at = ? WHERE wave_id = ?`, wbase, v3eNow(), w.WaveID); err != nil {
					return err
				}
				w.WaveBaseSHA = wbase
				if w.WaveRole == model.WaveRoleExecutor {
					if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveActive, ""); err != nil {
						return err
					}
				}
				for j := range wt {
					t := &wt[j]
					if t.Status.IsTerminal() || t.ManualHold || t.Status == model.StatusManualHold {
						continue
					}
					if t.Status == model.StatusStaged || t.Status == model.StatusBlocked {
						if w.WaveRole == model.WaveRoleExecutor {
							t.TargetExecutor = w.WaveExecutor
						} else {
							t.TargetExecutor = firstNonEmptyV3(strings.TrimSpace(g.OwnerArchitect), strings.TrimSpace(t.TargetExecutor))
						}
						t.EffectiveBaseCommit = wbase
						t.BlockedReason = ""
						if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusReady); err != nil {
							return err
						}
						if err := e.v3eEmitEvent(ctx, tx, g.GroupID, t.TaskID, v3EventTaskUnlocked, map[string]any{
							"wave_id": w.WaveID, "wave_number": w.WaveNumber, "assignee_role": string(t.AssigneeRole),
						}, "hub"); err != nil {
							return err
						}
						if w.WaveRole == model.WaveRoleArchitect {
							if err := e.v3eEmitEvent(ctx, tx, g.GroupID, t.TaskID, "architect_task_ready", map[string]any{
								"stage_id": st.StageID, "wave_id": w.WaveID,
							}, "hub"); err != nil {
								return err
							}
						}
					}
				}
				if w.WaveRole == model.WaveRoleExecutor {
					if err := e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventWaveStarted, map[string]any{
						"stage_id": st.StageID, "wave_id": w.WaveID, "wave_number": w.WaveNumber, "wave_executor": w.WaveExecutor,
					}, "hub"); err != nil {
						return err
					}
				}
			}
			prevDone = false
		} else if !prevDone {
			for j := range wt {
				t := &wt[j]
				if !t.Status.IsTerminal() && !t.ManualHold && t.Status == model.StatusStaged {
					t.BlockedReason = "waiting_predecessor_wave"
					if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusBlocked); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func firstNonEmptyV3(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// BlockV3WaveWorkspace 将预检失败的 Wave 置 blocked_workspace，并将其关联未完成任务置 blocked + workspace_preflight。
func (e *Engine) BlockV3WaveWorkspace(ctx context.Context, waveID, reason string) error {
	if err := e.ready(); err != nil {
		return err
	}
	return e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, st, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		if w.Status != model.WaveStaged && w.Status != model.WaveActive {
			return fmt.Errorf("%w: wave %s cannot enter blocked_workspace from %s", model.ErrInvalidTransition, waveID, w.Status)
		}
		if strings.TrimSpace(reason) == "" {
			reason = "workspace_preflight"
		}
		if err := v3eSetWaveStatusTx(ctx, tx, w, model.WaveBlockedWorkspace, "workspace_preflight", false); err != nil {
			return err
		}
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		for j := range wt {
			t := &wt[j]
			if t.Status.IsTerminal() {
				continue
			}
			// §4.2：预检失败时关联未完成任务统一置 blocked 并记 blocked_reason=workspace_preflight（done 任务不动）。
			if t.Status == model.StatusDone {
				continue
			}
			t.BlockedReason = "workspace_preflight"
			if err := v3eSaveTaskTx(ctx, tx, t, model.StatusBlocked); err != nil {
				return err
			}
		}
		_ = st
		return e.v3eEmitEvent(ctx, tx, w.GroupID, "", v3EventWorkspaceBlocked, map[string]any{
			"stage_id": w.StageID, "wave_id": w.WaveID, "reason": reason,
		}, "hub")
	})
}

// ContinueV3WaveWorkspace 人工复检通过后解锁 blocked_workspace Wave（同事务 Wave→active 且仅恢复 workspace_preflight 任务为 ready）。
func (e *Engine) ContinueV3WaveWorkspace(ctx context.Context, waveID string) error {
	if err := e.ready(); err != nil {
		return err
	}
	return e.store.InTx(ctx, func(tx *sql.Tx) error {
		_, _, w, err := v3eGuardWaveScopeTx(ctx, tx, waveID)
		if err != nil {
			return err
		}
		if w.Status != model.WaveBlockedWorkspace {
			return fmt.Errorf("%w: workspace continue only allowed on blocked_workspace wave, got %s", model.ErrInvalidTransition, w.Status)
		}
		if err := v3eTransitionWaveRoleTx(ctx, tx, w, model.WaveActive, ""); err != nil {
			return err
		}
		wt, err := v3eListWaveTasksTx(ctx, tx, w)
		if err != nil {
			return err
		}
		for j := range wt {
			t := &wt[j]
			if t.Status == model.StatusBlocked && t.BlockedReason == "workspace_preflight" && !t.ManualHold {
				t.BlockedReason = ""
				t.EffectiveBaseCommit = w.WaveBaseSHA
				if err := v3eTransitionTaskTx(ctx, tx, t, model.StatusReady); err != nil {
					return err
				}
			}
		}
		return e.v3eEmitEvent(ctx, tx, w.GroupID, "", v3EventWorkspaceContinued, map[string]any{
			"wave_id": w.WaveID,
		}, "admin")
	})
}

// v3eAdvanceAfterWaveDoneTx 当某 Wave 进入 done 后调用：若同 Stage 还有未完成 Wave 则解锁下一批就绪 Wave；否则 Stage running→verifying。
func (e *Engine) v3eAdvanceAfterWaveDoneTx(ctx context.Context, tx *sql.Tx, g *model.Group, st *model.Stage, nextBaseSHA string) error {
	waves, err := v3eListWavesByStageTx(ctx, tx, st.StageID)
	if err != nil {
		return err
	}
	hasPending := false
	for _, w := range waves {
		if w.Status != model.WaveDone {
			hasPending = true
			if nextBaseSHA != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE waves SET wave_base_sha = ? WHERE wave_id = ? AND status = ?`, nextBaseSHA, w.WaveID, string(model.WaveStaged)); err != nil {
					return err
				}
				wt, err := v3eListWaveTasksTx(ctx, tx, &w)
				if err != nil {
					return err
				}
				for j := range wt {
					if !wt[j].Status.IsTerminal() {
						if _, err := tx.ExecContext(ctx, `UPDATE tasks SET effective_base_commit = ?, updated_at = ? WHERE task_id = ?`, nextBaseSHA, v3eNow(), wt[j].TaskID); err != nil {
							return err
						}
					}
				}
			}
			break
		}
	}
	if hasPending {
		return e.v3eUnlockReadyWavesTx(ctx, tx, g, st)
	}
	if st.Status == model.StageRunning {
		if err := v3eTransitionStageTx(ctx, tx, st, model.StageVerifying, model.StageFixNone); err != nil {
			return err
		}
		return e.v3eEmitEvent(ctx, tx, g.GroupID, "", v3EventStageVerifying, map[string]any{
			"stage_id": st.StageID, "status": string(st.Status), "stage_base_sha": st.StageBaseSHA,
		}, "hub")
	}
	return nil
}
