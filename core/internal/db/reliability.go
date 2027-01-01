package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/model"
)

// 可靠性层哨兵错误：调用方一律使用 errors.Is 判定。
var (
	ErrCredentialRevoked         = errors.New("db: approval credential revoked")
	ErrCredentialExpired         = errors.New("db: approval credential expired")
	ErrCredentialConsumed        = errors.New("db: approval credential already consumed")
	ErrCredentialReplayMismatch  = errors.New("db: approval credential replay ref/sha mismatch")
	ErrCredentialSessionMismatch = errors.New("db: approval credential session mismatch")
	ErrCredentialEpochMismatch   = errors.New("db: approval credential lease_epoch mismatch")
	ErrLeaseRevoked              = errors.New("db: session lease revoked")
	ErrLeaseExpired              = errors.New("db: session lease expired")
	ErrLeaseSessionMismatch      = errors.New("db: session lease session mismatch")
)

const (
	defaultLeaseTTLSeconds = 300
	defaultCredentialTTL   = 30 * time.Minute
	defaultEventPageLimit  = 100
)

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("db: crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// ---------------------------------------------------------------------------
// OpIntent：持久操作意图日志（Git CAS 前先落库，支持外部 *sql.Tx）
// ---------------------------------------------------------------------------

const opIntentColumns = `op_id, request_id, group_id, task_id, kind, target_ref, expected_old_sha, expected_new_sha, target_state, event_type, payload_json, nonce, status, last_error, created_at, updated_at`

func scanOpIntent(sc stageScanner) (*model.OpIntent, error) {
	var it model.OpIntent
	if err := sc.Scan(&it.OpID, &it.RequestID, &it.GroupID, &it.TaskID, &it.Kind, &it.TargetRef,
		&it.ExpectedOldSHA, &it.ExpectedNewSHA, &it.TargetState, &it.EventType, &it.PayloadJSON,
		&it.Nonce, &it.Status, &it.LastError, &it.CreatedAt, &it.UpdatedAt); err != nil {
		return nil, err
	}
	return &it, nil
}

// CreateOpIntent 写入持久操作意图；tx 非空时复用外部事务，nil 时开启独立原子事务。
func (s *Store) CreateOpIntent(ctx context.Context, tx *sql.Tx, intent model.OpIntent) error {
	intent.OpID = strings.TrimSpace(intent.OpID)
	if intent.OpID == "" {
		return fmt.Errorf("%w: op_intent op_id is required", model.ErrInvalidTransition)
	}
	if intent.Status == "" {
		intent.Status = model.OpIntentPending
	}
	if intent.Status != model.OpIntentPending {
		return fmt.Errorf("%w: new op_intent must start pending, got %s", model.ErrInvalidTransition, intent.Status)
	}
	if intent.PayloadJSON == "" {
		intent.PayloadJSON = "{}"
	}
	if !json.Valid([]byte(intent.PayloadJSON)) {
		return fmt.Errorf("%w: op_intent payload_json is not valid JSON", model.ErrInvalidTransition)
	}
	now := dbNow()
	if intent.CreatedAt == "" {
		intent.CreatedAt = now
	}
	intent.UpdatedAt = now
	return s.runInTx(ctx, tx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx,
			`INSERT INTO op_intents (`+opIntentColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			intent.OpID, intent.RequestID, intent.GroupID, intent.TaskID, intent.Kind, intent.TargetRef,
			intent.ExpectedOldSHA, intent.ExpectedNewSHA, intent.TargetState, intent.EventType, intent.PayloadJSON,
			intent.Nonce, string(intent.Status), intent.LastError, intent.CreatedAt, intent.UpdatedAt); err != nil {
			return fmt.Errorf("db: insert op_intent %s: %w", intent.OpID, err)
		}
		return nil
	})
}

// ListPendingOpIntents 按写入顺序返回全部未完成（pending）意图，供启动前滚/释放恢复。
func (s *Store) ListPendingOpIntents(ctx context.Context) ([]model.OpIntent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+opIntentColumns+` FROM op_intents WHERE status = ? ORDER BY rowid ASC`, string(model.OpIntentPending))
	if err != nil {
		return nil, fmt.Errorf("db: list pending op_intents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.OpIntent{}
	for rows.Next() {
		it, err := scanOpIntent(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan op_intent: %w", err)
		}
		out = append(out, *it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate pending op_intents: %w", err)
	}
	return out, nil
}

// MarkOpIntentCommitted 将 pending 意图标记为 committed；重复标记 committed 幂等成功。
func (s *Store) MarkOpIntentCommitted(ctx context.Context, opID string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		var status model.OpIntentStatus
		if err := tx.QueryRowContext(ctx, `SELECT status FROM op_intents WHERE op_id = ?`, opID).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: op_intent %s", model.ErrNotFound, opID)
			}
			return fmt.Errorf("db: read op_intent %s: %w", opID, err)
		}
		if status == model.OpIntentCommitted {
			return nil
		}
		if status != model.OpIntentPending {
			return fmt.Errorf("%w: op_intent %s in status %s cannot commit", model.ErrInvalidTransition, opID, status)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE op_intents SET status = ?, last_error = '', updated_at = ? WHERE op_id = ?`,
			string(model.OpIntentCommitted), dbNow(), opID); err != nil {
			return fmt.Errorf("db: commit op_intent %s: %w", opID, err)
		}
		return nil
	})
}

// MarkOpIntentAborted 将 pending 意图标记为 aborted 并记录原因；已 committed 的意图禁止回退。
func (s *Store) MarkOpIntentAborted(ctx context.Context, opID string, reason ...string) error {
	msg := ""
	if len(reason) > 0 {
		msg = reason[0]
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		var status model.OpIntentStatus
		if err := tx.QueryRowContext(ctx, `SELECT status FROM op_intents WHERE op_id = ?`, opID).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: op_intent %s", model.ErrNotFound, opID)
			}
			return fmt.Errorf("db: read op_intent %s: %w", opID, err)
		}
		if status == model.OpIntentAborted {
			return nil
		}
		if status != model.OpIntentPending {
			return fmt.Errorf("%w: op_intent %s in status %s cannot abort", model.ErrInvalidTransition, opID, status)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE op_intents SET status = ?, last_error = ?, updated_at = ? WHERE op_id = ?`,
			string(model.OpIntentAborted), msg, dbNow(), opID); err != nil {
			return fmt.Errorf("db: abort op_intent %s: %w", opID, err)
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// IdempotencyRecord：幂等键快照（重复 request_id 返回原快照不覆盖）
// ---------------------------------------------------------------------------

const idempotencyColumns = `request_id, group_id, operation, response_json, created_at, expires_at`

func scanIdempotency(sc stageScanner) (*model.IdempotencyRecord, error) {
	var r model.IdempotencyRecord
	if err := sc.Scan(&r.RequestID, &r.GroupID, &r.Operation, &r.ResponseJSON, &r.CreatedAt, &r.ExpiresAt); err != nil {
		return nil, err
	}
	return &r, nil
}

// GetIdempotencyRecord 按 request_id 读取幂等快照。
func (s *Store) GetIdempotencyRecord(ctx context.Context, requestID string) (*model.IdempotencyRecord, error) {
	r, err := scanIdempotency(s.db.QueryRowContext(ctx, `SELECT `+idempotencyColumns+` FROM idempotency_keys WHERE request_id = ?`, requestID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: idempotency_key %s", model.ErrNotFound, requestID)
		}
		return nil, fmt.Errorf("db: get idempotency_key %s: %w", requestID, err)
	}
	return r, nil
}

// PutIdempotencyRecordIfAbsent 仅在该 request_id 不存在时写入，返回权威快照与是否本次新建。
func (s *Store) PutIdempotencyRecordIfAbsent(ctx context.Context, rec model.IdempotencyRecord) (*model.IdempotencyRecord, bool, error) {
	rec.RequestID = strings.TrimSpace(rec.RequestID)
	if rec.RequestID == "" {
		return nil, false, fmt.Errorf("%w: idempotency request_id is required", model.ErrInvalidTransition)
	}
	if rec.ResponseJSON == "" {
		rec.ResponseJSON = "{}"
	}
	if !json.Valid([]byte(rec.ResponseJSON)) {
		return nil, false, fmt.Errorf("%w: idempotency response_json is not valid JSON", model.ErrInvalidTransition)
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = dbNow()
	}
	var created bool
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO idempotency_keys (`+idempotencyColumns+`) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(request_id) DO NOTHING`,
			rec.RequestID, rec.GroupID, rec.Operation, rec.ResponseJSON, rec.CreatedAt, rec.ExpiresAt)
		if err != nil {
			return fmt.Errorf("db: insert idempotency_key %s: %w", rec.RequestID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("db: idempotency_key rows affected %s: %w", rec.RequestID, err)
		}
		created = n > 0
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	got, err := s.GetIdempotencyRecord(ctx, rec.RequestID)
	if err != nil {
		return nil, false, err
	}
	return got, created, nil
}

// PruneExpiredIdempotencyRecords 清理已过期的幂等键快照，避免 idempotency_keys 无限增长。
func (s *Store) PruneExpiredIdempotencyRecords(ctx context.Context, now string) (int64, error) {
	if strings.TrimSpace(now) == "" {
		now = dbNow()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE expires_at <> '' AND expires_at <= ?`, now)
	if err != nil {
		return 0, fmt.Errorf("db: prune expired idempotency_keys: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ---------------------------------------------------------------------------
// GroupEvent：按大组单调递增 group_seq 的持久事件游标
// ---------------------------------------------------------------------------

// AppendGroupEventTx 在事务内计算 MAX(group_seq)+1 并写入；tx 为 nil 时开启独立事务。
// Store 单连接串行化事务，保证并发调用下 group_seq 严格连续无跳号、无唯一索引冲突。
func (s *Store) AppendGroupEventTx(ctx context.Context, tx *sql.Tx, ev model.GroupEvent) (*model.GroupEvent, error) {
	ev.GroupID = strings.TrimSpace(ev.GroupID)
	if ev.GroupID == "" || strings.TrimSpace(ev.EventType) == "" {
		return nil, fmt.Errorf("%w: group_event group_id and event_type are required", model.ErrInvalidTransition)
	}
	if ev.PayloadJSON == "" {
		ev.PayloadJSON = "{}"
	}
	if !json.Valid([]byte(ev.PayloadJSON)) {
		return nil, fmt.Errorf("%w: group_event payload_json is not valid JSON", model.ErrInvalidTransition)
	}
	if ev.CreatedAt == "" {
		ev.CreatedAt = dbNow()
	}
	err := s.runInTx(ctx, tx, func(t *sql.Tx) error {
		if err := t.QueryRowContext(ctx, `SELECT COALESCE(MAX(group_seq), 0) + 1 FROM group_events WHERE group_id = ?`, ev.GroupID).Scan(&ev.GroupSeq); err != nil {
			return fmt.Errorf("db: next group_seq of %s: %w", ev.GroupID, err)
		}
		res, err := t.ExecContext(ctx,
			`INSERT INTO group_events (group_id, group_seq, task_id, event_type, payload_json, actor_role, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			ev.GroupID, ev.GroupSeq, ev.TaskID, ev.EventType, ev.PayloadJSON, ev.ActorRole, ev.CreatedAt)
		if err != nil {
			return fmt.Errorf("db: insert group_event group=%s seq=%d: %w", ev.GroupID, ev.GroupSeq, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("db: group_event last insert id: %w", err)
		}
		ev.Seq = id
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// ListGroupEventsSince 返回 group_seq > sinceSeq 的事件（按 group_seq 升序），供持久游标断点续读。
func (s *Store) ListGroupEventsSince(ctx context.Context, groupID string, sinceSeq int64, limit ...int) ([]model.GroupEvent, error) {
	l := defaultEventPageLimit
	if len(limit) > 0 && limit[0] > 0 {
		l = limit[0]
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, group_id, group_seq, task_id, event_type, payload_json, actor_role, created_at FROM group_events WHERE group_id = ? AND group_seq > ? ORDER BY group_seq ASC LIMIT ?`,
		groupID, sinceSeq, l)
	if err != nil {
		return nil, fmt.Errorf("db: list group_events since %d for %s: %w", sinceSeq, groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.GroupEvent{}
	for rows.Next() {
		var ev model.GroupEvent
		if err := rows.Scan(&ev.Seq, &ev.GroupID, &ev.GroupSeq, &ev.TaskID, &ev.EventType, &ev.PayloadJSON, &ev.ActorRole, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("db: scan group_event: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate group_events: %w", err)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// CleanupJob：终态异步全端清理离线队列（PK(group_id, node_id)）
// ---------------------------------------------------------------------------

const cleanupJobColumns = `group_id, node_id, signature, status, attempts, next_retry_at, last_error, acked_at, created_at, updated_at`

func scanCleanupJob(sc stageScanner) (*model.CleanupJob, error) {
	var j model.CleanupJob
	if err := sc.Scan(&j.GroupID, &j.NodeID, &j.Signature, &j.Status, &j.Attempts, &j.NextRetryAt,
		&j.LastError, &j.AckedAt, &j.CreatedAt, &j.UpdatedAt); err != nil {
		return nil, err
	}
	return &j, nil
}

// EnqueueCleanupJobsTx 在同事务批量为多个参与节点入队清理作业；已存在的 (group_id,node_id) 保持不变，保证重放安全。
func (s *Store) EnqueueCleanupJobsTx(ctx context.Context, tx *sql.Tx, jobs []model.CleanupJob) error {
	return s.runInTx(ctx, tx, func(t *sql.Tx) error {
		now := dbNow()
		for i := range jobs {
			j := jobs[i]
			if strings.TrimSpace(j.GroupID) == "" || strings.TrimSpace(j.NodeID) == "" {
				return fmt.Errorf("%w: cleanup_job group_id and node_id are required", model.ErrInvalidTransition)
			}
			if j.Status == "" {
				j.Status = model.CleanupJobPending
			}
			if j.CreatedAt == "" {
				j.CreatedAt = now
			}
			j.UpdatedAt = now
			if _, err := t.ExecContext(ctx,
				`INSERT INTO cleanup_jobs (`+cleanupJobColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(group_id, node_id) DO NOTHING`,
				j.GroupID, j.NodeID, j.Signature, string(j.Status), j.Attempts, j.NextRetryAt, j.LastError, j.AckedAt, j.CreatedAt, j.UpdatedAt); err != nil {
				return fmt.Errorf("db: enqueue cleanup_job group=%s node=%s: %w", j.GroupID, j.NodeID, err)
			}
		}
		return nil
	})
}

// ListPendingCleanupJobsByNode 返回该节点当前待处理（status=pending 且已到 next_retry_at）的清理作业。
func (s *Store) ListPendingCleanupJobsByNode(ctx context.Context, nodeID string) ([]model.CleanupJob, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+cleanupJobColumns+` FROM cleanup_jobs WHERE node_id = ? AND status = ? ORDER BY created_at ASC, group_id ASC`,
		nodeID, string(model.CleanupJobPending))
	if err != nil {
		return nil, fmt.Errorf("db: list cleanup_jobs for node %s: %w", nodeID, err)
	}
	defer func() { _ = rows.Close() }()
	now := time.Now().UTC()
	out := []model.CleanupJob{}
	for rows.Next() {
		j, err := scanCleanupJob(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan cleanup_job: %w", err)
		}
		if j.NextRetryAt != "" {
			next, err := parseDBTime(j.NextRetryAt)
			if err != nil {
				return nil, fmt.Errorf("db: parse cleanup_job next_retry_at %q: %w", j.NextRetryAt, err)
			}
			if next.After(now) {
				continue
			}
		}
		out = append(out, *j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate cleanup_jobs of %s: %w", nodeID, err)
	}
	return out, nil
}

// MarkCleanupJobRetry 记录一次失败重试：attempts+1、写入退避时间与原因；已 ACK 作业不可被重新置回 pending。
func (s *Store) MarkCleanupJobRetry(ctx context.Context, groupID, nodeID, lastErr, nextRetryAt string) error {
	if nextRetryAt != "" {
		if _, err := parseDBTime(nextRetryAt); err != nil {
			return fmt.Errorf("db: invalid next_retry_at %q: %w", nextRetryAt, err)
		}
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE cleanup_jobs SET attempts = attempts + 1, status = ?, last_error = ?, next_retry_at = ?, updated_at = ? WHERE group_id = ? AND node_id = ? AND status <> ?`,
		string(model.CleanupJobPending), lastErr, nextRetryAt, dbNow(), groupID, nodeID, string(model.CleanupJobAcked))
	if err != nil {
		return fmt.Errorf("db: retry cleanup_job group=%s node=%s: %w", groupID, nodeID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("%w: pending cleanup_job group=%s node=%s", model.ErrNotFound, groupID, nodeID)
	}
	return nil
}

// AckCleanupJob 标记节点清理作业已持久确认；重复 ACK 幂等刷新时间戳。
func (s *Store) AckCleanupJob(ctx context.Context, groupID, nodeID string) error {
	now := dbNow()
	res, err := s.db.ExecContext(ctx,
		`UPDATE cleanup_jobs SET status = ?, acked_at = ?, next_retry_at = '', last_error = '', updated_at = ? WHERE group_id = ? AND node_id = ?`,
		string(model.CleanupJobAcked), now, now, groupID, nodeID)
	if err != nil {
		return fmt.Errorf("db: ack cleanup_job group=%s node=%s: %w", groupID, nodeID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("%w: cleanup_job group=%s node=%s", model.ErrNotFound, groupID, nodeID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// SessionLease：执行会话单活租约与 lease_epoch 严格递增
// ---------------------------------------------------------------------------

const sessionLeaseColumns = `scope_key, task_id, group_id, session_id, lease_epoch, executor_id, lease_ttl_sec, heartbeat_at, expires_at, revoked_at`

func scanSessionLease(sc stageScanner) (*model.SessionLease, error) {
	var (
		l        model.SessionLease
		scopeKey string
	)
	if err := sc.Scan(&scopeKey, &l.TaskID, &l.GroupID, &l.SessionID, &l.LeaseEpoch, &l.ExecutorID,
		&l.LeaseTTLSec, &l.HeartbeatAt, &l.ExpiresAt, &l.RevokedAt); err != nil {
		return nil, err
	}
	return &l, nil
}

func getSessionLease(ctx context.Context, q querier, key string) (*model.SessionLease, error) {
	l, err := scanSessionLease(q.QueryRowContext(ctx, `SELECT `+sessionLeaseColumns+` FROM session_leases WHERE scope_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		l, err = scanSessionLease(q.QueryRowContext(ctx, `SELECT `+sessionLeaseColumns+` FROM session_leases WHERE task_id = ? LIMIT 1`, key))
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: session lease %s", model.ErrNotFound, key)
		}
		return nil, fmt.Errorf("db: get session lease %s: %w", key, err)
	}
	return l, nil
}

// GetSessionLease 读取指定任务（或 scope_key）当前租约快照。
func (s *Store) GetSessionLease(ctx context.Context, taskID string) (*model.SessionLease, error) {
	return getSessionLease(ctx, s.db, taskID)
}

// AcquireOrRotateSessionLease 签发/轮换单活租约：原子递增 lease_epoch，并在同一事务吊销该任务全部旧未消费凭据。
func (s *Store) AcquireOrRotateSessionLease(ctx context.Context, lease model.SessionLease, scopeKey ...string) (*model.SessionLease, error) {
	key := strings.TrimSpace(lease.TaskID)
	if len(scopeKey) > 0 && strings.TrimSpace(scopeKey[0]) != "" {
		key = strings.TrimSpace(scopeKey[0])
	}
	if key == "" || strings.TrimSpace(lease.SessionID) == "" {
		return nil, fmt.Errorf("%w: session lease requires scope/task_id and session_id", model.ErrInvalidTransition)
	}
	ttl := lease.LeaseTTLSec
	if ttl <= 0 {
		ttl = defaultLeaseTTLSeconds
	}
	now := time.Now().UTC()
	out := lease
	out.LeaseTTLSec = ttl
	out.HeartbeatAt = now.Format(time.RFC3339Nano)
	out.ExpiresAt = now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339Nano)
	out.RevokedAt = ""

	err := s.runInTx(ctx, nil, func(tx *sql.Tx) error {
		out.LeaseEpoch = 1
		var curEpoch int64
		scanErr := tx.QueryRowContext(ctx, `SELECT lease_epoch FROM session_leases WHERE scope_key = ?`, key).Scan(&curEpoch)
		if scanErr == nil {
			out.LeaseEpoch = curEpoch + 1
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("db: read current lease_epoch of %s: %w", key, scanErr)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_leases (`+sessionLeaseColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(scope_key) DO UPDATE SET task_id = excluded.task_id, group_id = excluded.group_id,
				session_id = excluded.session_id, lease_epoch = excluded.lease_epoch, executor_id = excluded.executor_id,
				lease_ttl_sec = excluded.lease_ttl_sec, heartbeat_at = excluded.heartbeat_at, expires_at = excluded.expires_at, revoked_at = ''`,
			key, out.TaskID, out.GroupID, out.SessionID, out.LeaseEpoch, out.ExecutorID, out.LeaseTTLSec, out.HeartbeatAt, out.ExpiresAt, ""); err != nil {
			return fmt.Errorf("db: upsert session lease %s: %w", key, err)
		}
		if out.TaskID != "" {
			if _, err := tx.ExecContext(ctx,
				`UPDATE approval_credentials SET revoked_at = ? WHERE task_id = ? AND consumed_at = '' AND revoked_at = ''`,
				now.Format(time.RFC3339Nano), out.TaskID); err != nil {
				return fmt.Errorf("db: revoke old credentials of task %s on lease rotation: %w", out.TaskID, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// HeartbeatSessionLease 续期当前活跃租约，并联动续期绑定同一 (session_id, lease_epoch) 的活跃未消费凭据 TTL。
func (s *Store) HeartbeatSessionLease(ctx context.Context, taskID, sessionID string, ttlSec ...int64) (*model.SessionLease, error) {
	var out *model.SessionLease
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		l, err := getSessionLease(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if l.RevokedAt != "" {
			return fmt.Errorf("%w: lease of %s", ErrLeaseRevoked, taskID)
		}
		if sessionID != "" && l.SessionID != sessionID {
			return fmt.Errorf("%w: lease bound to %s, got %s", ErrLeaseSessionMismatch, l.SessionID, sessionID)
		}
		exp, err := parseDBTime(l.ExpiresAt)
		if err != nil {
			return fmt.Errorf("db: parse lease expires_at %q: %w", l.ExpiresAt, err)
		}
		now := time.Now().UTC()
		if !now.Before(exp) {
			return fmt.Errorf("%w: lease of %s", ErrLeaseExpired, taskID)
		}
		ttl := l.LeaseTTLSec
		if len(ttlSec) > 0 && ttlSec[0] > 0 {
			ttl = ttlSec[0]
		}
		if ttl <= 0 {
			ttl = defaultLeaseTTLSeconds
		}
		l.LeaseTTLSec = ttl
		l.HeartbeatAt = now.Format(time.RFC3339Nano)
		l.ExpiresAt = now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx,
			`UPDATE session_leases SET heartbeat_at = ?, expires_at = ?, lease_ttl_sec = ? WHERE session_id = ? AND lease_epoch = ? AND scope_key = (SELECT scope_key FROM session_leases WHERE scope_key = ? OR task_id = ? LIMIT 1)`,
			l.HeartbeatAt, l.ExpiresAt, l.LeaseTTLSec, l.SessionID, l.LeaseEpoch, taskID, taskID); err != nil {
			return fmt.Errorf("db: update heartbeat of lease %s: %w", taskID, err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE approval_credentials SET expires_at = CASE WHEN julianday(expires_at) > julianday(?) THEN expires_at ELSE ? END WHERE task_id = ? AND session_id = ? AND lease_epoch = ? AND consumed_at = '' AND revoked_at = ''`,
			l.ExpiresAt, l.ExpiresAt, l.TaskID, l.SessionID, l.LeaseEpoch); err != nil {
			return fmt.Errorf("db: extend credential TTL on heartbeat for task %s: %w", l.TaskID, err)
		}
		out = l
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RevokeSessionLease 吊销当前会话租约：递增 lease_epoch 并置 revoked_at，同时吊销该任务旧未消费凭据。
func (s *Store) RevokeSessionLease(ctx context.Context, taskID string, sessionID ...string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		l, err := getSessionLease(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if len(sessionID) > 0 && sessionID[0] != "" && l.SessionID != sessionID[0] {
			return fmt.Errorf("%w: lease bound to %s, got %s", ErrLeaseSessionMismatch, l.SessionID, sessionID[0])
		}
		if l.RevokedAt != "" {
			return nil
		}
		now := dbNow()
		if _, err := tx.ExecContext(ctx,
			`UPDATE session_leases SET lease_epoch = lease_epoch + 1, revoked_at = ? WHERE scope_key = (SELECT scope_key FROM session_leases WHERE scope_key = ? OR task_id = ? LIMIT 1)`,
			now, taskID, taskID); err != nil {
			return fmt.Errorf("db: revoke session lease %s: %w", taskID, err)
		}
		if l.TaskID != "" {
			if _, err := tx.ExecContext(ctx,
				`UPDATE approval_credentials SET revoked_at = ? WHERE task_id = ? AND consumed_at = '' AND revoked_at = ''`,
				now, l.TaskID); err != nil {
				return fmt.Errorf("db: revoke credentials of revoked lease %s: %w", taskID, err)
			}
		}
		return nil
	})
}

// RevokeGroupSessionLeases 在大组终态（如 abandon/merged）吊销组内全部活跃租约并递增 lease_epoch，同时吊销未消费凭据。
func (s *Store) RevokeGroupSessionLeases(ctx context.Context, groupID string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		now := dbNow()
		if _, err := tx.ExecContext(ctx,
			`UPDATE session_leases SET lease_epoch = lease_epoch + 1, revoked_at = ? WHERE group_id = ? AND revoked_at = ''`,
			now, groupID); err != nil {
			return fmt.Errorf("db: revoke group session leases %s: %w", groupID, err)
		}
		if err := revokeGroupCredentialsInTx(ctx, tx, groupID, now); err != nil {
			return err
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// ApprovalCredential：统一一次性审批凭据与幂等重放协议
// ---------------------------------------------------------------------------

const approvalCredentialColumns = `credential_id, kind, group_id, stage_id, wave_id, task_id, session_id, lease_epoch, expected_base_sha, approved_scope_json, attempt, nonce, expires_at, consumed_at, consumed_ref, consumed_sha, revoked_at, created_at`

func scanApprovalCredential(sc stageScanner) (*model.ApprovalCredential, error) {
	var c model.ApprovalCredential
	if err := sc.Scan(&c.CredentialID, &c.Kind, &c.GroupID, &c.StageID, &c.WaveID, &c.TaskID, &c.SessionID,
		&c.LeaseEpoch, &c.ExpectedBaseSHA, &c.ApprovedScopeJSON, &c.Attempt, &c.Nonce, &c.ExpiresAt,
		&c.ConsumedAt, &c.ConsumedRef, &c.ConsumedSHA, &c.RevokedAt, &c.CreatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

func getCredential(ctx context.Context, q querier, idOrNonce string) (*model.ApprovalCredential, error) {
	c, err := scanApprovalCredential(q.QueryRowContext(ctx,
		`SELECT `+approvalCredentialColumns+` FROM approval_credentials WHERE credential_id = ? OR nonce = ? ORDER BY CASE WHEN credential_id = ? THEN 0 ELSE 1 END LIMIT 1`,
		idOrNonce, idOrNonce, idOrNonce))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: approval credential %s", model.ErrNotFound, idOrNonce)
		}
		return nil, fmt.Errorf("db: load approval credential %s: %w", idOrNonce, err)
	}
	return c, nil
}

// IssueApprovalCredential 签发一次性审批凭据；CredentialID / Nonce 为空时自动生成随机值。
func (s *Store) IssueApprovalCredential(ctx context.Context, cred model.ApprovalCredential) (*model.ApprovalCredential, error) {
	if cred.Kind == "" {
		cred.Kind = model.CredentialKindPlanApproval
	}
	switch cred.Kind {
	case model.CredentialKindPlanApproval, model.CredentialKindWaveConflict, model.CredentialKindStageRepair:
	default:
		return nil, fmt.Errorf("%w: invalid credential kind %q", model.ErrInvalidTransition, cred.Kind)
	}
	if strings.TrimSpace(cred.Nonce) == "" {
		n, err := randomHex(16)
		if err != nil {
			return nil, err
		}
		cred.Nonce = n
	}
	if strings.TrimSpace(cred.CredentialID) == "" {
		id, err := randomHex(12)
		if err != nil {
			return nil, err
		}
		cred.CredentialID = "cred-" + id
	}
	if cred.ApprovedScopeJSON == "" {
		cred.ApprovedScopeJSON = "[]"
	}
	if !json.Valid([]byte(cred.ApprovedScopeJSON)) {
		return nil, fmt.Errorf("%w: approved_scope_json is not valid JSON", model.ErrInvalidTransition)
	}
	now := time.Now().UTC()
	if cred.ExpiresAt == "" {
		cred.ExpiresAt = now.Add(defaultCredentialTTL).Format(time.RFC3339Nano)
	} else if _, err := parseDBTime(cred.ExpiresAt); err != nil {
		return nil, fmt.Errorf("%w: invalid credential expires_at %q", model.ErrInvalidTransition, cred.ExpiresAt)
	}
	if cred.CreatedAt == "" {
		cred.CreatedAt = now.Format(time.RFC3339Nano)
	}
	cred.ConsumedAt, cred.ConsumedRef, cred.ConsumedSHA, cred.RevokedAt = "", "", "", ""
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO approval_credentials (`+approvalCredentialColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cred.CredentialID, string(cred.Kind), cred.GroupID, cred.StageID, cred.WaveID, cred.TaskID, cred.SessionID,
		cred.LeaseEpoch, cred.ExpectedBaseSHA, cred.ApprovedScopeJSON, cred.Attempt, cred.Nonce, cred.ExpiresAt,
		"", "", "", "", cred.CreatedAt); err != nil {
		return nil, fmt.Errorf("db: insert approval credential %s: %w", cred.CredentialID, err)
	}
	return &cred, nil
}

// checkCredentialUnconsumedActive 校验未吊销、未消费且未过期（时间通过 time.Parse 比较，不受墙钟字符串格式影响）。
func checkCredentialUnconsumedActive(c *model.ApprovalCredential, now time.Time) error {
	if c.RevokedAt != "" {
		return fmt.Errorf("%w: %s", ErrCredentialRevoked, c.CredentialID)
	}
	if c.ConsumedAt != "" {
		return fmt.Errorf("%w: %s", ErrCredentialConsumed, c.CredentialID)
	}
	exp, err := parseDBTime(c.ExpiresAt)
	if err != nil {
		return fmt.Errorf("db: invalid credential expires_at %q: %w", c.ExpiresAt, err)
	}
	if !now.Before(exp) {
		return fmt.Errorf("%w: %s", ErrCredentialExpired, c.CredentialID)
	}
	return nil
}

// ValidateApprovalCredential 校验存在、未吊销、未消费、未过期，并匹配 session_id 与当前 lease_epoch（含单活租约一致性）。
func (s *Store) ValidateApprovalCredential(ctx context.Context, idOrNonce, sessionID string, leaseEpoch int64) (*model.ApprovalCredential, error) {
	var out *model.ApprovalCredential
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		c, err := getCredential(ctx, tx, idOrNonce)
		if err != nil {
			return err
		}
		if err := checkCredentialUnconsumedActive(c, time.Now().UTC()); err != nil {
			return err
		}
		if sessionID != "" && c.SessionID != sessionID {
			return fmt.Errorf("%w: credential session=%s expected=%s", ErrCredentialSessionMismatch, c.SessionID, sessionID)
		}
		if c.LeaseEpoch != leaseEpoch {
			return fmt.Errorf("%w: credential epoch=%d expected=%d", ErrCredentialEpochMismatch, c.LeaseEpoch, leaseEpoch)
		}
		if c.TaskID != "" {
			l, lerr := getSessionLease(ctx, tx, c.TaskID)
			if lerr != nil && !errors.Is(lerr, model.ErrNotFound) {
				return lerr
			}
			if lerr == nil {
				if l.RevokedAt != "" {
					return fmt.Errorf("%w: lease of task %s", ErrLeaseRevoked, c.TaskID)
				}
				if l.LeaseEpoch != c.LeaseEpoch {
					return fmt.Errorf("%w: current lease epoch=%d credential epoch=%d", ErrCredentialEpochMismatch, l.LeaseEpoch, c.LeaseEpoch)
				}
				if l.SessionID != c.SessionID {
					return fmt.Errorf("%w: current lease session=%s credential session=%s", ErrCredentialSessionMismatch, l.SessionID, c.SessionID)
				}
			}
		}
		out = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ConsumeApprovalCredential 单次消费凭据：
//   - 首次消费返回 (idempotent=false, nil)；
//   - 已消费且 (nonce, ref, new_sha) 完全一致时幂等放行返回 (idempotent=true, nil)；
//   - 已消费但 ref 或 new_sha 不同则拒绝重放并返回 ErrCredentialReplayMismatch。
func (s *Store) ConsumeApprovalCredential(ctx context.Context, idOrNonce, ref, newSHA string) (bool, error) {
	if strings.TrimSpace(ref) == "" || strings.TrimSpace(newSHA) == "" {
		return false, fmt.Errorf("%w: consume credential requires non-empty ref and new_sha", model.ErrInvalidTransition)
	}
	idempotent := false
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		c, err := getCredential(ctx, tx, idOrNonce)
		if err != nil {
			return err
		}
		if c.ConsumedAt != "" {
			if c.ConsumedRef == ref && c.ConsumedSHA == newSHA {
				idempotent = true
				return nil
			}
			return fmt.Errorf("%w: credential %s consumed with ref=%s sha=%s", ErrCredentialReplayMismatch, c.CredentialID, c.ConsumedRef, c.ConsumedSHA)
		}
		if err := checkCredentialUnconsumedActive(c, time.Now().UTC()); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE approval_credentials SET consumed_at = ?, consumed_ref = ?, consumed_sha = ? WHERE credential_id = ? AND consumed_at = '' AND revoked_at = ''`,
			dbNow(), ref, newSHA, c.CredentialID)
		if err != nil {
			return fmt.Errorf("db: consume credential %s: %w", c.CredentialID, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return fmt.Errorf("%w: concurrent consume on %s", ErrCredentialConsumed, c.CredentialID)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return idempotent, nil
}

func revokeGroupCredentialsInTx(ctx context.Context, tx *sql.Tx, groupID, now string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE approval_credentials SET revoked_at = ? WHERE group_id = ? AND consumed_at = '' AND revoked_at = ''`,
		now, groupID); err != nil {
		return fmt.Errorf("db: revoke group credentials of %s: %w", groupID, err)
	}
	return nil
}

// RevokeGroupCredentials 吊销大组内全部未消费凭据。
func (s *Store) RevokeGroupCredentials(ctx context.Context, groupID string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		return revokeGroupCredentialsInTx(ctx, tx, groupID, dbNow())
	})
}
