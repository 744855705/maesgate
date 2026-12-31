package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/model"
)

// dbNow 返回带纳秒精度的 UTC RFC3339 时间字符串，供租约与凭据 TTL 精确比较。
func dbNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// parseDBTime 解析 RFC3339/RFC3339Nano 时间字符串。
func parseDBTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
}

// runInTx 在传入的 tx 非空时直接复用该事务，否则通过 Store.InTx 开启独立事务。
// 所有跨表写操作借此支持「调用方大事务」与「单点原子操作」两种模式。
func (s *Store) runInTx(ctx context.Context, tx *sql.Tx, fn func(*sql.Tx) error) error {
	if tx != nil {
		return fn(tx)
	}
	return s.InTx(ctx, fn)
}

const stageColumns = `stage_id, group_id, seq, title, status, fix_sub_status, stage_base_sha, docs_only, stage_verify_commands, auto_fix_attempts, last_verified_group_sha, reviewed_commit_sha, created_at, updated_at`

type stageScanner interface {
	Scan(dest ...any) error
}

func scanStage(sc stageScanner) (*model.Stage, error) {
	var (
		st       model.Stage
		docsOnly int
		cmdsJSON string
	)
	if err := sc.Scan(&st.StageID, &st.GroupID, &st.Seq, &st.Title, &st.Status, &st.FixSubStatus,
		&st.StageBaseSHA, &docsOnly, &cmdsJSON, &st.AutoFixAttempts, &st.LastVerifiedGroupSHA,
		&st.ReviewedCommitSHA, &st.CreatedAt, &st.UpdatedAt); err != nil {
		return nil, err
	}
	st.DocsOnly = docsOnly != 0
	if strings.TrimSpace(cmdsJSON) == "" {
		st.StageVerifyCommands = []string{}
	} else if err := json.Unmarshal([]byte(cmdsJSON), &st.StageVerifyCommands); err != nil {
		return nil, fmt.Errorf("db: decode stage_verify_commands of %s: %w", st.StageID, err)
	}
	if st.StageVerifyCommands == nil {
		st.StageVerifyCommands = []string{}
	}
	return &st, nil
}

func validStageStatus(st model.StageStatus) bool {
	switch st {
	case model.StageStaged, model.StageRunning, model.StageVerifying, model.StageVerifyFailedFixing, model.StageDone:
		return true
	default:
		return false
	}
}

// CreateStage 创建阶段记录；Status 为空时默认为 staged。
func (s *Store) CreateStage(ctx context.Context, stage model.Stage) error {
	stage.StageID = strings.TrimSpace(stage.StageID)
	stage.GroupID = strings.TrimSpace(stage.GroupID)
	if stage.StageID == "" || stage.GroupID == "" {
		return fmt.Errorf("%w: stage_id and group_id are required", model.ErrInvalidTransition)
	}
	if stage.Status == "" {
		stage.Status = model.StageStaged
	}
	if !validStageStatus(stage.Status) {
		return fmt.Errorf("%w: invalid stage status %q", model.ErrInvalidTransition, stage.Status)
	}
	cmds := stage.StageVerifyCommands
	if cmds == nil {
		cmds = []string{}
	}
	cmdsJSON, err := json.Marshal(cmds)
	if err != nil {
		return fmt.Errorf("db: encode stage_verify_commands of %s: %w", stage.StageID, err)
	}
	docsOnly := 0
	if stage.DocsOnly {
		docsOnly = 1
	}
	now := dbNow()
	if stage.CreatedAt == "" {
		stage.CreatedAt = now
	}
	stage.UpdatedAt = now
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO stages (`+stageColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		stage.StageID, stage.GroupID, stage.Seq, stage.Title, string(stage.Status), string(stage.FixSubStatus),
		stage.StageBaseSHA, docsOnly, string(cmdsJSON), stage.AutoFixAttempts, stage.LastVerifiedGroupSHA,
		stage.ReviewedCommitSHA, stage.CreatedAt, stage.UpdatedAt); err != nil {
		return fmt.Errorf("db: insert stage %s: %w", stage.StageID, err)
	}
	return nil
}

// GetStage 按 stage_id 查询阶段；不存在时返回包装后的 model.ErrNotFound。
func (s *Store) GetStage(ctx context.Context, stageID string) (*model.Stage, error) {
	st, err := scanStage(s.db.QueryRowContext(ctx, `SELECT `+stageColumns+` FROM stages WHERE stage_id = ?`, stageID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: stage %s", model.ErrNotFound, stageID)
		}
		return nil, fmt.Errorf("db: get stage %s: %w", stageID, err)
	}
	return st, nil
}

// ListStagesByGroup 按 seq 升序列出大组内全部阶段。
func (s *Store) ListStagesByGroup(ctx context.Context, groupID string) ([]model.Stage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+stageColumns+` FROM stages WHERE group_id = ? ORDER BY seq ASC, rowid ASC`, groupID)
	if err != nil {
		return nil, fmt.Errorf("db: list stages of group %s: %w", groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.Stage{}
	for rows.Next() {
		st, err := scanStage(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan stage of group %s: %w", groupID, err)
		}
		out = append(out, *st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate stages of group %s: %w", groupID, err)
	}
	return out, nil
}

// ListStages 是 ListStagesByGroup 的等价别名。
func (s *Store) ListStages(ctx context.Context, groupID string) ([]model.Stage, error) {
	return s.ListStagesByGroup(ctx, groupID)
}

// UpdateStageStatus 在事务内校验四层状态机合法迁移后更新阶段状态（终态不可逆）。
func (s *Store) UpdateStageStatus(ctx context.Context, stageID string, to model.StageStatus, fixSub ...model.StageFixSubStatus) error {
	if !validStageStatus(to) {
		return fmt.Errorf("%w: invalid target stage status %q", model.ErrInvalidTransition, to)
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		cur, err := scanStage(tx.QueryRowContext(ctx, `SELECT `+stageColumns+` FROM stages WHERE stage_id = ?`, stageID))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: stage %s", model.ErrNotFound, stageID)
			}
			return fmt.Errorf("db: read stage %s for transition: %w", stageID, err)
		}
		if !model.CanTransitionStage(cur.Status, to) {
			return fmt.Errorf("%w: stage %s %s -> %s", model.ErrInvalidTransition, stageID, cur.Status, to)
		}
		sub := model.StageFixNone
		if to == model.StageVerifyFailedFixing {
			if len(fixSub) > 0 {
				sub = fixSub[0]
			} else {
				sub = cur.FixSubStatus
			}
			if sub != model.StageFixAutoFixing && sub != model.StageFixArchitectFixing {
				return fmt.Errorf("%w: stage %s requires explicit fix_sub_status", model.ErrInvalidTransition, stageID)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stages SET status = ?, fix_sub_status = ?, updated_at = ? WHERE stage_id = ?`,
			string(to), string(sub), dbNow(), stageID); err != nil {
			return fmt.Errorf("db: update stage %s status: %w", stageID, err)
		}
		return nil
	})
}

// LockStageBaseSHAOnce 仅在 stage_base_sha 为空时首次写死；后续任何调用均返回已锁定值且绝不覆写。
func (s *Store) LockStageBaseSHAOnce(ctx context.Context, stageID, baseSHA string) (string, error) {
	baseSHA = strings.TrimSpace(baseSHA)
	if baseSHA == "" {
		return "", fmt.Errorf("%w: stage_base_sha must not be empty", model.ErrInvalidTransition)
	}
	var locked string
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT stage_base_sha FROM stages WHERE stage_id = ?`, stageID).Scan(&cur); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: stage %s", model.ErrNotFound, stageID)
			}
			return fmt.Errorf("db: read stage_base_sha of %s: %w", stageID, err)
		}
		if cur != "" {
			locked = cur
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stages SET stage_base_sha = ?, updated_at = ? WHERE stage_id = ? AND stage_base_sha = ''`,
			baseSHA, dbNow(), stageID); err != nil {
			return fmt.Errorf("db: lock stage_base_sha of %s: %w", stageID, err)
		}
		locked = baseSHA
		return nil
	})
	if err != nil {
		return "", err
	}
	return locked, nil
}

// StageVerificationUpdate 描述 Stage 三阶验收可变字段的局部更新；nil 字段保持不变。
type StageVerificationUpdate struct {
	AutoFixAttempts      *int
	LastVerifiedGroupSHA *string
	ReviewedCommitSHA    *string
}

// UpdateStageVerification 更新 Stage 验收字段（auto_fix_attempts / last_verified_group_sha / reviewed_commit_sha）。
func (s *Store) UpdateStageVerification(ctx context.Context, stageID string, u StageVerificationUpdate) error {
	sets := []string{"updated_at = ?"}
	args := []any{dbNow()}
	if u.AutoFixAttempts != nil {
		if *u.AutoFixAttempts < 0 {
			return fmt.Errorf("%w: auto_fix_attempts must be >= 0", model.ErrInvalidTransition)
		}
		sets = append(sets, "auto_fix_attempts = ?")
		args = append(args, *u.AutoFixAttempts)
	}
	if u.LastVerifiedGroupSHA != nil {
		sets = append(sets, "last_verified_group_sha = ?")
		args = append(args, *u.LastVerifiedGroupSHA)
	}
	if u.ReviewedCommitSHA != nil {
		sets = append(sets, "reviewed_commit_sha = ?")
		args = append(args, *u.ReviewedCommitSHA)
	}
	args = append(args, stageID)
	res, err := s.db.ExecContext(ctx, `UPDATE stages SET `+strings.Join(sets, ", ")+` WHERE stage_id = ?`, args...)
	if err != nil {
		return fmt.Errorf("db: update stage verification %s: %w", stageID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: rows affected for stage %s: %w", stageID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: stage %s", model.ErrNotFound, stageID)
	}
	return nil
}

const waveColumns = `wave_id, group_id, stage_id, wave_number, wave_role, wave_executor, status, blocked_reason, wave_base_sha, wave_commit_sha, conflict_attempts, created_at, updated_at`

func scanWave(sc stageScanner) (*model.Wave, error) {
	var w model.Wave
	if err := sc.Scan(&w.WaveID, &w.GroupID, &w.StageID, &w.WaveNumber, &w.WaveRole, &w.WaveExecutor,
		&w.Status, &w.BlockedReason, &w.WaveBaseSHA, &w.WaveCommitSHA, &w.ConflictAttempts, &w.CreatedAt, &w.UpdatedAt); err != nil {
		return nil, err
	}
	return &w, nil
}

// CreateWave 创建批次记录；WaveRole 为空时默认 executor，Status 为空时默认 staged。
func (s *Store) CreateWave(ctx context.Context, w model.Wave) error {
	w.WaveID = strings.TrimSpace(w.WaveID)
	if w.WaveID == "" || strings.TrimSpace(w.GroupID) == "" || strings.TrimSpace(w.StageID) == "" {
		return fmt.Errorf("%w: wave_id, group_id and stage_id are required", model.ErrInvalidTransition)
	}
	if w.WaveRole == "" {
		w.WaveRole = model.WaveRoleExecutor
	}
	if w.WaveRole != model.WaveRoleArchitect && w.WaveRole != model.WaveRoleExecutor {
		return fmt.Errorf("%w: invalid wave_role %q", model.ErrInvalidTransition, w.WaveRole)
	}
	if w.Status == "" {
		w.Status = model.WaveStaged
	}
	switch w.Status {
	case model.WaveStaged, model.WaveBlockedWorkspace, model.WaveActive, model.WaveMerging, model.WaveConflictResolving, model.WavePendingReview, model.WaveBlockedException, model.WaveDone:
	default:
		return fmt.Errorf("%w: invalid wave status %q", model.ErrInvalidTransition, w.Status)
	}
	now := dbNow()
	if w.CreatedAt == "" {
		w.CreatedAt = now
	}
	w.UpdatedAt = now
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO waves (`+waveColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.WaveID, w.GroupID, w.StageID, w.WaveNumber, string(w.WaveRole), w.WaveExecutor, string(w.Status),
		w.BlockedReason, w.WaveBaseSHA, w.WaveCommitSHA, w.ConflictAttempts, w.CreatedAt, w.UpdatedAt); err != nil {
		return fmt.Errorf("db: insert wave %s: %w", w.WaveID, err)
	}
	return nil
}

// GetWave 按 wave_id 查询批次。
func (s *Store) GetWave(ctx context.Context, waveID string) (*model.Wave, error) {
	w, err := scanWave(s.db.QueryRowContext(ctx, `SELECT `+waveColumns+` FROM waves WHERE wave_id = ?`, waveID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: wave %s", model.ErrNotFound, waveID)
		}
		return nil, fmt.Errorf("db: get wave %s: %w", waveID, err)
	}
	return w, nil
}

// ListWavesByStage 按 wave_number 升序列出阶段下全部批次。
func (s *Store) ListWavesByStage(ctx context.Context, stageID string) ([]model.Wave, error) {
	return s.queryWaves(ctx, `SELECT `+waveColumns+` FROM waves WHERE stage_id = ? ORDER BY wave_number ASC, rowid ASC`, stageID)
}

// ListWavesByGroup 按创建顺序列出大组下全部批次。
func (s *Store) ListWavesByGroup(ctx context.Context, groupID string) ([]model.Wave, error) {
	return s.queryWaves(ctx, `SELECT `+waveColumns+` FROM waves WHERE group_id = ? ORDER BY rowid ASC`, groupID)
}

func (s *Store) queryWaves(ctx context.Context, query, arg string) ([]model.Wave, error) {
	rows, err := s.db.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, fmt.Errorf("db: query waves: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.Wave{}
	for rows.Next() {
		w, err := scanWave(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan wave: %w", err)
		}
		out = append(out, *w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate waves: %w", err)
	}
	return out, nil
}

// UpdateWaveStatus 按 Wave 纯角色状态机约束更新状态（严禁纯执行器 Wave 绕过合并直达 done）。
func (s *Store) UpdateWaveStatus(ctx context.Context, waveID string, to model.WaveStatus, blockedReason ...string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		cur, err := scanWave(tx.QueryRowContext(ctx, `SELECT `+waveColumns+` FROM waves WHERE wave_id = ?`, waveID))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: wave %s", model.ErrNotFound, waveID)
			}
			return fmt.Errorf("db: read wave %s for transition: %w", waveID, err)
		}
		if !model.CanTransitionWaveForRole(cur.WaveRole, cur.Status, to) {
			return fmt.Errorf("%w: wave %s (%s) %s -> %s", model.ErrInvalidTransition, waveID, cur.WaveRole, cur.Status, to)
		}
		reason := cur.BlockedReason
		if len(blockedReason) > 0 {
			reason = blockedReason[0]
		}
		if _, err := tx.ExecContext(ctx, `UPDATE waves SET status = ?, blocked_reason = ?, updated_at = ? WHERE wave_id = ?`,
			string(to), reason, dbNow(), waveID); err != nil {
			return fmt.Errorf("db: update wave %s status: %w", waveID, err)
		}
		return nil
	})
}

// UpdateWaveConflictAttempts 设置 Wave 冲突计数（必须 >=0）。
func (s *Store) UpdateWaveConflictAttempts(ctx context.Context, waveID string, attempts int) error {
	if attempts < 0 {
		return fmt.Errorf("%w: conflict_attempts must be >= 0", model.ErrInvalidTransition)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE waves SET conflict_attempts = ?, updated_at = ? WHERE wave_id = ?`,
		attempts, dbNow(), waveID)
	if err != nil {
		return fmt.Errorf("db: update wave %s conflict_attempts: %w", waveID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("%w: wave %s", model.ErrNotFound, waveID)
	}
	return nil
}

// IncrementWaveConflictAttempts 在事务内将冲突计数加一并返回最新值。
func (s *Store) IncrementWaveConflictAttempts(ctx context.Context, waveID string) (int, error) {
	var attempts int
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT conflict_attempts FROM waves WHERE wave_id = ?`, waveID).Scan(&attempts); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: wave %s", model.ErrNotFound, waveID)
			}
			return fmt.Errorf("db: read conflict_attempts of %s: %w", waveID, err)
		}
		attempts++
		if _, err := tx.ExecContext(ctx, `UPDATE waves SET conflict_attempts = ?, updated_at = ? WHERE wave_id = ?`,
			attempts, dbNow(), waveID); err != nil {
			return fmt.Errorf("db: increment conflict_attempts of %s: %w", waveID, err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return attempts, nil
}
