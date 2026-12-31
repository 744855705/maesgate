package db_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/model"
)

// TestReliabilitySchemaMigratesLegacyDB 验证缺少新列的存量旧库平滑补列、存量数据保留与重复打开幂等。
func TestReliabilitySchemaMigratesLegacyDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	legacyDDL := []string{
		`CREATE TABLE groups (group_id TEXT PRIMARY KEY, title TEXT, created_at TEXT, updated_at TEXT)`,
		`CREATE TABLE tasks (task_id TEXT PRIMARY KEY, group_id TEXT, status TEXT)`,
		`CREATE TABLE node_workspaces (workspace_id TEXT PRIMARY KEY, node_id TEXT, folder_name TEXT)`,
		`CREATE TABLE auth_sessions (session_id TEXT PRIMARY KEY, admin_id TEXT, expires_at TEXT)`,
		`INSERT INTO groups (group_id, title) VALUES ('g-old', 'legacy-group')`,
		`INSERT INTO tasks (task_id, group_id, status) VALUES ('t-old', 'g-old', 'ready')`,
		`INSERT INTO node_workspaces (workspace_id, node_id, folder_name) VALUES ('ws-1', 'n-1', 'agent-taskhub')`,
		`INSERT INTO auth_sessions (session_id, admin_id, expires_at) VALUES ('as-1', 'admin', '2099-01-01T00:00:00Z')`,
	}
	for _, stmt := range legacyDDL {
		if _, err := raw.Exec(stmt); err != nil {
			raw.Close()
			t.Fatalf("legacy exec %q: %v", stmt, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy raw db: %v", err)
	}

	for openRound := 0; openRound < 2; openRound++ {
		store, err := db.Open(path)
		if err != nil {
			t.Fatalf("db.Open round %d on legacy db: %v", openRound, err)
		}
		for _, tc := range []struct{ table, col string }{
			{"groups", "project_id"}, {"groups", "folder_name"}, {"groups", "normalized_remote_url"}, {"groups", "repo_fingerprint"},
			{"tasks", "stage_id"}, {"tasks", "wave_number"}, {"tasks", "assignee_role"}, {"tasks", "coding_profile"}, {"tasks", "blocked_reason"}, {"tasks", "verified_task_head_sha"}, {"tasks", "lease_epoch"},
			{"node_workspaces", "repo_top_level"}, {"node_workspaces", "normalized_remote_url"}, {"node_workspaces", "has_remote"}, {"node_workspaces", "is_shallow"}, {"node_workspaces", "is_empty_repo"}, {"node_workspaces", "root_commit_count"},
			{"auth_sessions", "ttl_seconds"},
		} {
			if err := store.DB().QueryRow("SELECT " + tc.col + " FROM " + tc.table + " LIMIT 1").Scan(new(any)); err != nil {
				t.Fatalf("expected column %s.%s present and queryable: %v", tc.table, tc.col, err)
			}
		}
		for _, tbl := range []string{"stages", "waves", "op_intents", "idempotency_keys", "group_events", "cleanup_jobs", "session_leases", "approval_credentials"} {
			var name string
			if err := store.DB().QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name); err != nil {
				t.Fatalf("expected table %s created: %v", tbl, err)
			}
		}
		var title, stageID string
		if err := store.DB().QueryRow(`SELECT title FROM groups WHERE group_id = 'g-old'`).Scan(&title); err != nil || title != "legacy-group" {
			t.Fatalf("legacy group row lost: title=%q err=%v", title, err)
		}
		if err := store.DB().QueryRow(`SELECT stage_id FROM tasks WHERE task_id = 't-old'`).Scan(&stageID); err != nil || stageID != "" {
			t.Fatalf("legacy task default stage_id unexpected: %q err=%v", stageID, err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close store round %d: %v", openRound, err)
		}
	}
}

func TestStageCRUDAndLockStageBaseSHAOnce(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	for _, st := range []model.Stage{
		{StageID: "st-2", GroupID: "g1", Seq: 2, Title: "second"},
		{StageID: "st-1", GroupID: "g1", Seq: 1, Title: "first", StageVerifyCommands: []string{"go test ./..."}, DocsOnly: false},
	} {
		if err := s.CreateStage(ctx, st); err != nil {
			t.Fatalf("CreateStage %s: %v", st.StageID, err)
		}
	}
	got, err := s.GetStage(ctx, "st-1")
	if err != nil || got.Status != model.StageStaged || len(got.StageVerifyCommands) != 1 {
		t.Fatalf("GetStage st-1 unexpected: %+v err=%v", got, err)
	}
	list, err := s.ListStagesByGroup(ctx, "g1")
	if err != nil || len(list) != 2 || list[0].StageID != "st-1" {
		t.Fatalf("ListStagesByGroup order wrong: %+v err=%v", list, err)
	}
	if _, err := s.GetStage(ctx, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("GetStage missing want ErrNotFound, got %v", err)
	}
	if err := s.UpdateStageStatus(ctx, "st-1", model.StageDone); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("illegal staged->done must fail with ErrInvalidTransition, got %v", err)
	}
	if err := s.UpdateStageStatus(ctx, "st-1", model.StageRunning); err != nil {
		t.Fatalf("staged->running: %v", err)
	}

	// 并发争抢首次写死：最终所有调用方拿到的返回值必须完全一致且只有一个真值。
	const workers = 16
	var wg sync.WaitGroup
	results := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = s.LockStageBaseSHAOnce(ctx, "st-1", fmt.Sprintf("sha-candidate-%d", i))
		}(i)
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent LockStageBaseSHAOnce #%d err: %v", i, errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("LockStageBaseSHAOnce returned divergent values: %q vs %q", results[0], results[i])
		}
	}
	again, err := s.LockStageBaseSHAOnce(ctx, "st-1", "sha-late-override")
	if err != nil || again != results[0] {
		t.Fatalf("stage_base_sha must never be overwritten: got %q want %q err=%v", again, results[0], err)
	}
	if _, err := s.LockStageBaseSHAOnce(ctx, "st-1", "   "); err == nil {
		t.Fatal("blank base sha must be rejected")
	}

	if err := s.UpdateStageStatus(ctx, "st-1", model.StageVerifying); err != nil {
		t.Fatalf("running->verifying: %v", err)
	}
	if err := s.UpdateStageStatus(ctx, "st-1", model.StageVerifyFailedFixing, model.StageFixArchitectFixing); err != nil {
		t.Fatalf("verifying->verify_failed_fixing: %v", err)
	}
	afterFix, _ := s.GetStage(ctx, "st-1")
	if afterFix.FixSubStatus != model.StageFixArchitectFixing {
		t.Fatalf("fix sub status not persisted: %+v", afterFix)
	}

	n := 2
	verified, reviewed := "group-sha-1", "group-sha-1"
	if err := s.UpdateStageVerification(ctx, "st-1", db.StageVerificationUpdate{AutoFixAttempts: &n, LastVerifiedGroupSHA: &verified, ReviewedCommitSHA: &reviewed}); err != nil {
		t.Fatalf("UpdateStageVerification: %v", err)
	}
	neg := -1
	if err := s.UpdateStageVerification(ctx, "st-1", db.StageVerificationUpdate{AutoFixAttempts: &neg}); err == nil {
		t.Fatal("negative auto_fix_attempts must be rejected")
	}
	got, _ = s.GetStage(ctx, "st-1")
	if got.AutoFixAttempts != 2 || got.LastVerifiedGroupSHA != verified || got.ReviewedCommitSHA != reviewed || got.StageBaseSHA != results[0] {
		t.Fatalf("stage verification fields mismatch: %+v", got)
	}
}

func TestWaveCRUDAndPureRoleTransitions(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	if err := s.CreateWave(ctx, model.Wave{WaveID: "w-exec", GroupID: "g1", StageID: "st1", WaveNumber: 1, WaveRole: model.WaveRoleExecutor, WaveExecutor: "node-1"}); err != nil {
		t.Fatalf("CreateWave exec: %v", err)
	}
	if err := s.CreateWave(ctx, model.Wave{WaveID: "w-arch", GroupID: "g1", StageID: "st1", WaveNumber: 2, WaveRole: model.WaveRoleArchitect}); err != nil {
		t.Fatalf("CreateWave arch: %v", err)
	}
	if err := s.UpdateWaveStatus(ctx, "w-exec", model.WaveActive); err != nil {
		t.Fatalf("executor wave staged->active: %v", err)
	}
	if err := s.UpdateWaveStatus(ctx, "w-exec", model.WaveDone); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("executor wave must not bypass merge to done: %v", err)
	}
	for _, to := range []model.WaveStatus{model.WaveMerging, model.WavePendingReview, model.WaveDone} {
		if err := s.UpdateWaveStatus(ctx, "w-exec", to); err != nil {
			t.Fatalf("executor wave transition to %s: %v", to, err)
		}
	}
	if err := s.UpdateWaveStatus(ctx, "w-exec", model.WaveActive); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("done wave is terminal, transition back must fail: %v", err)
	}
	if err := s.UpdateWaveStatus(ctx, "w-arch", model.WaveActive); err != nil {
		t.Fatalf("arch wave staged->active: %v", err)
	}
	if err := s.UpdateWaveStatus(ctx, "w-arch", model.WaveDone); err != nil {
		t.Fatalf("arch wave active->done allowed: %v", err)
	}
	if got, err := s.IncrementWaveConflictAttempts(ctx, "w-exec"); err != nil || got != 1 {
		t.Fatalf("IncrementWaveConflictAttempts got=%d err=%v", got, err)
	}
	if err := s.UpdateWaveConflictAttempts(ctx, "w-exec", 0); err != nil {
		t.Fatalf("UpdateWaveConflictAttempts reset: %v", err)
	}
	if err := s.UpdateWaveConflictAttempts(ctx, "w-exec", -1); err == nil {
		t.Fatal("negative conflict_attempts must fail")
	}
	byStage, err := s.ListWavesByStage(ctx, "st1")
	if err != nil || len(byStage) != 2 || byStage[0].WaveNumber != 1 {
		t.Fatalf("ListWavesByStage: %+v err=%v", byStage, err)
	}
	byGroup, err := s.ListWavesByGroup(ctx, "g1")
	if err != nil || len(byGroup) != 2 {
		t.Fatalf("ListWavesByGroup: %+v err=%v", byGroup, err)
	}
}

func TestOpIntentIdempotencyAndExternalTxRollback(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	// 外部事务内跨表写入统一提交/回滚。
	forceErr := errors.New("simulated downstream CAS failure")
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.CreateOpIntent(ctx, tx, model.OpIntent{OpID: "op-tx-1", GroupID: "g1", Kind: "push_group", TargetRef: "refs/heads/maesgate/g1/group"}); err != nil {
			return err
		}
		if _, err := s.AppendGroupEventTx(ctx, tx, model.GroupEvent{GroupID: "g1", EventType: "group_advancing"}); err != nil {
			return err
		}
		if err := s.EnqueueCleanupJobsTx(ctx, tx, []model.CleanupJob{{GroupID: "g1", NodeID: "n1", Signature: "sig"}}); err != nil {
			return err
		}
		return forceErr
	})
	if !errors.Is(err, forceErr) {
		t.Fatalf("expected forced tx error, got %v", err)
	}
	pending, err := s.ListPendingOpIntents(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("rolled-back op_intents leaked: %+v err=%v", pending, err)
	}
	evs, err := s.ListGroupEventsSince(ctx, "g1", 0, 10)
	if err != nil || len(evs) != 0 {
		t.Fatalf("rolled-back group_events leaked: %+v err=%v", evs, err)
	}
	jobs, err := s.ListPendingCleanupJobsByNode(ctx, "n1")
	if err != nil || len(jobs) != 0 {
		t.Fatalf("rolled-back cleanup_jobs leaked: %+v err=%v", jobs, err)
	}

	// 独立事务写入与状态机：committed 不可再 abort，aborted 不可再 commit。
	if err := s.CreateOpIntent(ctx, nil, model.OpIntent{OpID: "op-1", RequestID: "req-1", GroupID: "g1"}); err != nil {
		t.Fatalf("CreateOpIntent standalone: %v", err)
	}
	if err := s.CreateOpIntent(ctx, nil, model.OpIntent{OpID: "op-1"}); err == nil {
		t.Fatal("duplicate op_id must be rejected")
	}
	if err := s.MarkOpIntentCommitted(ctx, "op-1"); err != nil {
		t.Fatalf("MarkOpIntentCommitted: %v", err)
	}
	if err := s.MarkOpIntentCommitted(ctx, "op-1"); err != nil {
		t.Fatalf("repeat MarkOpIntentCommitted must be idempotent: %v", err)
	}
	if err := s.MarkOpIntentAborted(ctx, "op-1", "late"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("committed->aborted must fail, got %v", err)
	}
	if err := s.CreateOpIntent(ctx, nil, model.OpIntent{OpID: "op-2"}); err != nil {
		t.Fatalf("CreateOpIntent op-2: %v", err)
	}
	if err := s.MarkOpIntentAborted(ctx, "op-2", "ref busy"); err != nil {
		t.Fatalf("MarkOpIntentAborted: %v", err)
	}
	if err := s.MarkOpIntentCommitted(ctx, "op-2"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("aborted->committed must fail, got %v", err)
	}
	pending, _ = s.ListPendingOpIntents(ctx)
	if len(pending) != 0 {
		t.Fatalf("no pending intents expected, got %+v", pending)
	}

	// 幂等键：重复 request_id 返回原快照且不覆盖。
	first, created, err := s.PutIdempotencyRecordIfAbsent(ctx, model.IdempotencyRecord{RequestID: "req-dup", GroupID: "g1", Operation: "create-group", ResponseJSON: `{"gid":"g1"}`})
	if err != nil || !created || first.ResponseJSON != `{"gid":"g1"}` {
		t.Fatalf("first PutIdempotencyRecordIfAbsent: %+v created=%v err=%v", first, created, err)
	}
	second, created2, err := s.PutIdempotencyRecordIfAbsent(ctx, model.IdempotencyRecord{RequestID: "req-dup", GroupID: "g2", Operation: "other", ResponseJSON: `{"gid":"other"}`})
	if err != nil || created2 || second.GroupID != "g1" || second.ResponseJSON != `{"gid":"g1"}` {
		t.Fatalf("duplicate request_id overwrote snapshot: %+v created=%v err=%v", second, created2, err)
	}
	if _, err := s.GetIdempotencyRecord(ctx, "nope"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing idempotency key want ErrNotFound, got %v", err)
	}
}

func TestGroupEventConcurrentMonotonicNoGaps(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	const goroutines, perG = 12, 15
	const total = goroutines * perG
	seqsA := make(chan int64, total)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			gid := "g-conc-A"
			if id%4 == 0 {
				gid = "g-conc-B"
			}
			for j := 0; j < perG; j++ {
				ev, err := s.AppendGroupEventTx(ctx, nil, model.GroupEvent{GroupID: gid, TaskID: "t", EventType: "tick", PayloadJSON: `{"ok":true}`})
				if err != nil {
					t.Errorf("AppendGroupEventTx concurrent: %v", err)
					return
				}
				if gid == "g-conc-A" {
					seqsA <- ev.GroupSeq
				}
			}
		}(g)
	}
	wg.Wait()
	close(seqsA)

	gotSeqs := []int{}
	for v := range seqsA {
		gotSeqs = append(gotSeqs, int(v))
	}
	sort.Ints(gotSeqs)
	wantA := (goroutines - 3) * perG
	if len(gotSeqs) != wantA {
		t.Fatalf("unexpected g-conc-A event count: got %d want %d", len(gotSeqs), wantA)
	}
	for i, v := range gotSeqs {
		if v != i+1 {
			t.Fatalf("group_seq not strictly 1..N without gaps/dups at index %d: got %d", i, v)
		}
	}
	allA, err := s.ListGroupEventsSince(ctx, "g-conc-A", 0, 1000)
	if err != nil || len(allA) != len(gotSeqs) {
		t.Fatalf("ListGroupEventsSince all: len=%d want=%d err=%v", len(allA), len(gotSeqs), err)
	}
	page, err := s.ListGroupEventsSince(ctx, "g-conc-A", 10, 5)
	if err != nil || len(page) != 5 || page[0].GroupSeq != 11 || page[4].GroupSeq != 15 {
		t.Fatalf("ListGroupEventsSince cursor page wrong: %+v err=%v", page, err)
	}
}

func TestCleanupJobQueueLifecycle(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	// 单批内存在非法空 node_id 时整批回滚。
	err := s.EnqueueCleanupJobsTx(ctx, nil, []model.CleanupJob{
		{GroupID: "gc", NodeID: "node-a", Signature: "sig-a"},
		{GroupID: "gc", NodeID: "  ", Signature: "bad"},
	})
	if err == nil {
		t.Fatal("batch with blank node_id must fail")
	}
	if list, _ := s.ListPendingCleanupJobsByNode(ctx, "node-a"); len(list) != 0 {
		t.Fatalf("partial batch must roll back atomically, got %+v", list)
	}

	for _, node := range []string{"node-a", "node-b"} {
		if err := s.EnqueueCleanupJobsTx(ctx, nil, []model.CleanupJob{{GroupID: "gc", NodeID: node, Signature: "sig-v1"}}); err != nil {
			t.Fatalf("EnqueueCleanupJobsTx %s: %v", node, err)
		}
	}
	// 幂等重复入队不覆盖已有进度。
	if err := s.EnqueueCleanupJobsTx(ctx, nil, []model.CleanupJob{{GroupID: "gc", NodeID: "node-a", Signature: "sig-other", Attempts: 99}}); err != nil {
		t.Fatalf("re-enqueue: %v", err)
	}

	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	if err := s.MarkCleanupJobRetry(ctx, "gc", "node-a", "node offline", future); err != nil {
		t.Fatalf("MarkCleanupJobRetry future backoff: %v", err)
	}
	if list, _ := s.ListPendingCleanupJobsByNode(ctx, "node-a"); len(list) != 0 {
		t.Fatalf("job in backoff window must not be due yet: %+v", list)
	}
	if err := s.MarkCleanupJobRetry(ctx, "gc", "node-a", "node still offline", ""); err != nil {
		t.Fatalf("MarkCleanupJobRetry immediate due: %v", err)
	}
	due, err := s.ListPendingCleanupJobsByNode(ctx, "node-a")
	if err != nil || len(due) != 1 || due[0].Attempts != 2 || due[0].Signature != "sig-v1" || due[0].LastError != "node still offline" {
		t.Fatalf("due cleanup job state unexpected: %+v err=%v", due, err)
	}

	if err := s.AckCleanupJob(ctx, "gc", "node-a"); err != nil {
		t.Fatalf("AckCleanupJob: %v", err)
	}
	if err := s.AckCleanupJob(ctx, "gc", "node-a"); err != nil {
		t.Fatalf("repeat AckCleanupJob must be idempotent: %v", err)
	}
	if list, _ := s.ListPendingCleanupJobsByNode(ctx, "node-a"); len(list) != 0 {
		t.Fatalf("acked job must leave pending queue: %+v", list)
	}
	if err := s.MarkCleanupJobRetry(ctx, "gc", "node-a", "too late", ""); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("retry after ACK must fail: %v", err)
	}
	if other, _ := s.ListPendingCleanupJobsByNode(ctx, "node-b"); len(other) != 1 {
		t.Fatalf("other nodes jobs must be isolated, got %+v", other)
	}
}

func TestSessionLeaseRotationAndApprovalCredentialSecurity(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	l1, err := s.AcquireOrRotateSessionLease(ctx, model.SessionLease{TaskID: "task-sec", GroupID: "gsec", SessionID: "sess-1", ExecutorID: "node-1", LeaseTTLSec: 60})
	if err != nil || l1.LeaseEpoch != 1 {
		t.Fatalf("initial lease: %+v err=%v", l1, err)
	}
	c1, err := s.IssueApprovalCredential(ctx, model.ApprovalCredential{
		CredentialID: "cred-c1", Kind: model.CredentialKindPlanApproval, GroupID: "gsec", TaskID: "task-sec",
		SessionID: "sess-1", LeaseEpoch: l1.LeaseEpoch, Nonce: "nonce-c1", ApprovedScopeJSON: `["core/a.go"]`,
		ExpiresAt: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("IssueApprovalCredential c1: %v", err)
	}
	if _, err := s.ValidateApprovalCredential(ctx, c1.Nonce, "sess-1", 1); err != nil {
		t.Fatalf("ValidateApprovalCredential by nonce should pass: %v", err)
	}
	if _, err := s.ValidateApprovalCredential(ctx, "cred-c1", "sess-evil", 1); !errors.Is(err, db.ErrCredentialSessionMismatch) {
		t.Fatalf("wrong session must return ErrCredentialSessionMismatch, got %v", err)
	}
	if _, err := s.ValidateApprovalCredential(ctx, "cred-c1", "sess-1", 99); !errors.Is(err, db.ErrCredentialEpochMismatch) {
		t.Fatalf("wrong epoch must return ErrCredentialEpochMismatch, got %v", err)
	}

	oldCredExp := c1.ExpiresAt
	hb, err := s.HeartbeatSessionLease(ctx, "task-sec", "sess-1", 180)
	if err != nil {
		t.Fatalf("HeartbeatSessionLease: %v", err)
	}
	c1After, err := s.ValidateApprovalCredential(ctx, "cred-c1", "sess-1", 1)
	if err != nil {
		t.Fatalf("validate c1 after heartbeat: %v", err)
	}
	oldT, _ := time.Parse(time.RFC3339Nano, oldCredExp)
	newT, _ := time.Parse(time.RFC3339Nano, c1After.ExpiresAt)
	newLeaseExp, _ := time.Parse(time.RFC3339Nano, hb.ExpiresAt)
	if !newT.Equal(newLeaseExp) || !newT.After(oldT) {
		t.Fatalf("heartbeat must extend bound credential TTL: old=%v new=%v lease=%v", oldT, newT, newLeaseExp)
	}
	if _, err := s.HeartbeatSessionLease(ctx, "task-sec", "wrong-session"); !errors.Is(err, db.ErrLeaseSessionMismatch) {
		t.Fatalf("heartbeat with wrong session must fail: %v", err)
	}

	// 租约轮换：epoch 1 -> 2，旧未消费凭据 C1 立即吊销。
	l2, err := s.AcquireOrRotateSessionLease(ctx, model.SessionLease{TaskID: "task-sec", GroupID: "gsec", SessionID: "sess-2", ExecutorID: "node-1", LeaseTTLSec: 60})
	if err != nil || l2.LeaseEpoch != 2 {
		t.Fatalf("rotated lease must increment epoch to 2: %+v err=%v", l2, err)
	}
	if _, err := s.ValidateApprovalCredential(ctx, "cred-c1", "sess-1", 1); !errors.Is(err, db.ErrCredentialRevoked) {
		t.Fatalf("old credential must be revoked after lease rotation, got %v", err)
	}

	if _, err := s.IssueApprovalCredential(ctx, model.ApprovalCredential{CredentialID: "cred-dup-nonce", Kind: model.CredentialKindWaveConflict, Nonce: "nonce-c1"}); err == nil {
		t.Fatal("duplicate nonce unique index must reject insert")
	}

	// 单次消费：同 (nonce, ref, new_sha) 幂等放行；篡改 ref 或 sha 拒绝重放。
	c2, err := s.IssueApprovalCredential(ctx, model.ApprovalCredential{
		CredentialID: "cred-c2", Kind: model.CredentialKindStageRepair, GroupID: "gsec", TaskID: "task-sec",
		SessionID: "sess-2", LeaseEpoch: 2, Nonce: "nonce-c2",
	})
	if err != nil {
		t.Fatalf("Issue c2: %v", err)
	}
	ref, sha := "refs/heads/maesgate/gsec/repair/st/1", "deadbeef1234"
	idem, err := s.ConsumeApprovalCredential(ctx, c2.CredentialID, ref, sha)
	if err != nil || idem {
		t.Fatalf("first consume should be fresh (idempotent=false): idem=%v err=%v", idem, err)
	}
	idem, err = s.ConsumeApprovalCredential(ctx, c2.Nonce, ref, sha)
	if err != nil || !idem {
		t.Fatalf("identical replay must be idempotent=true: idem=%v err=%v", idem, err)
	}
	if _, err := s.ConsumeApprovalCredential(ctx, c2.CredentialID, ref, "other-sha"); !errors.Is(err, db.ErrCredentialReplayMismatch) {
		t.Fatalf("tampered new_sha replay must fail with ErrCredentialReplayMismatch, got %v", err)
	}
	if _, err := s.ConsumeApprovalCredential(ctx, c2.CredentialID, "refs/heads/other", sha); !errors.Is(err, db.ErrCredentialReplayMismatch) {
		t.Fatalf("tampered ref replay must fail with ErrCredentialReplayMismatch, got %v", err)
	}
	if _, err := s.ValidateApprovalCredential(ctx, c2.CredentialID, "sess-2", 2); !errors.Is(err, db.ErrCredentialConsumed) {
		t.Fatalf("consumed credential must not validate as fresh: %v", err)
	}

	// 并发同一凭据消费：恰好一个首次消费、其余幂等放行，无重复副作用。
	cConc, _ := s.IssueApprovalCredential(ctx, model.ApprovalCredential{GroupID: "gsec", TaskID: "task-sec", SessionID: "sess-2", LeaseEpoch: 2, Nonce: "nonce-conc"})
	const consumers = 12
	var wg sync.WaitGroup
	flags := make([]bool, consumers)
	cerrs := make([]error, consumers)
	for i := 0; i < consumers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			flags[i], cerrs[i] = s.ConsumeApprovalCredential(ctx, cConc.CredentialID, ref, sha)
		}(i)
	}
	wg.Wait()
	freshCount := 0
	for i := 0; i < consumers; i++ {
		if cerrs[i] != nil {
			t.Fatalf("concurrent consume err: %v", cerrs[i])
		}
		if !flags[i] {
			freshCount++
		}
	}
	if freshCount != 1 {
		t.Fatalf("expected exactly 1 fresh consume, got %d", freshCount)
	}

	// 过期凭据拒绝校验与消费。
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	if _, err := s.IssueApprovalCredential(ctx, model.ApprovalCredential{CredentialID: "cred-exp", Nonce: "nonce-exp", GroupID: "gsec", TaskID: "task-sec", SessionID: "sess-2", LeaseEpoch: 2, ExpiresAt: past}); err != nil {
		t.Fatalf("Issue expired fixture: %v", err)
	}
	if _, err := s.ValidateApprovalCredential(ctx, "cred-exp", "sess-2", 2); !errors.Is(err, db.ErrCredentialExpired) {
		t.Fatalf("expired credential Validate must fail with ErrCredentialExpired: %v", err)
	}
	if _, err := s.ConsumeApprovalCredential(ctx, "cred-exp", ref, sha); !errors.Is(err, db.ErrCredentialExpired) {
		t.Fatalf("expired credential Consume must fail with ErrCredentialExpired: %v", err)
	}

	// 租约吊销：epoch 继续递增、心跳拒绝、新会话签发后 epoch 单调延续；组级吊销覆盖其余租约与凭据。
	if err := s.RevokeSessionLease(ctx, "task-sec", "wrong-sess"); !errors.Is(err, db.ErrLeaseSessionMismatch) {
		t.Fatalf("revoke with wrong session must fail: %v", err)
	}
	if err := s.RevokeSessionLease(ctx, "task-sec", "sess-2"); err != nil {
		t.Fatalf("RevokeSessionLease: %v", err)
	}
	revokedLease, err := s.GetSessionLease(ctx, "task-sec")
	if err != nil || revokedLease.RevokedAt == "" || revokedLease.LeaseEpoch != 3 {
		t.Fatalf("revoked lease must have revoked_at and epoch=3: %+v err=%v", revokedLease, err)
	}
	if _, err := s.HeartbeatSessionLease(ctx, "task-sec", "sess-2"); !errors.Is(err, db.ErrLeaseRevoked) {
		t.Fatalf("heartbeat on revoked lease must fail: %v", err)
	}
	l3, err := s.AcquireOrRotateSessionLease(ctx, model.SessionLease{TaskID: "task-sec", GroupID: "gsec", SessionID: "sess-3"})
	if err != nil || l3.LeaseEpoch != 4 {
		t.Fatalf("lease after revoke must resume from epoch 4: %+v err=%v", l3, err)
	}
	cGroup, err := s.IssueApprovalCredential(ctx, model.ApprovalCredential{CredentialID: "cred-grp", Kind: model.CredentialKindPlanApproval, GroupID: "gsec", TaskID: "task-sec", SessionID: "sess-3", LeaseEpoch: 4, Nonce: "nonce-grp"})
	if err != nil {
		t.Fatalf("Issue group cred: %v", err)
	}
	if err := s.RevokeGroupSessionLeases(ctx, "gsec"); err != nil {
		t.Fatalf("RevokeGroupSessionLeases: %v", err)
	}
	if _, err := s.ValidateApprovalCredential(ctx, cGroup.CredentialID, "sess-3", 4); !errors.Is(err, db.ErrCredentialRevoked) {
		t.Fatalf("group revoke must revoke unconsumed credentials, got %v", err)
	}

	// 字符串包含空白的非法凭据 ID 与空 ref/sha 消费负样本。
	if _, err := s.ConsumeApprovalCredential(ctx, strings.TrimSpace(c1.CredentialID), "", sha); err == nil {
		t.Fatal("empty ref must be rejected on consume")
	}
}
