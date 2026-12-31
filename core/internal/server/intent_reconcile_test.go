package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

func setupIntentTestGitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty-gitconfig"))
	t.Setenv("GIT_AUTHOR_NAME", "MaesGate Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@maesgate.local")
	t.Setenv("GIT_COMMITTER_NAME", "MaesGate Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@maesgate.local")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

func newIntentServer(t *testing.T, homeDir string) *Server {
	t.Helper()
	srv, err := New(Options{HomeDir: homeDir, Addr: "127.0.0.1:0", Version: "test"})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	return srv
}

func irGit(t *testing.T, repoDir, stdin string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", repoDir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=MaesGate Test",
		"GIT_AUTHOR_EMAIL=test@maesgate.local",
		"GIT_COMMITTER_NAME=MaesGate Test",
		"GIT_COMMITTER_EMAIL=test@maesgate.local",
		"GIT_TERMINAL_PROMPT=0",
	)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v failed: %v stderr=%s", args, err, errBuf.String())
	}
	return strings.TrimSpace(out.String())
}

func irCommit(t *testing.T, ctx context.Context, srv *Server, repoID, parent, marker string) string {
	t.Helper()
	if _, err := srv.mgitStore.EnsureRepo(ctx, repoID); err != nil {
		t.Fatalf("EnsureRepo %s: %v", repoID, err)
	}
	repoDir, err := srv.mgitStore.RepoDir(repoID)
	if err != nil {
		t.Fatal(err)
	}
	blob := irGit(t, repoDir, marker, "hash-object", "-w", "--stdin")
	tree := irGit(t, repoDir, fmt.Sprintf("100644 blob %s\tpayload.txt\n", blob), "mktree")
	args := []string{"-c", "user.name=MaesGate Test", "-c", "user.email=test@maesgate.local", "commit-tree", tree, "-m", "commit " + marker}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return irGit(t, repoDir, "", args...)
}

func irRefSHA(t *testing.T, ctx context.Context, srv *Server, repoID, ref string) string {
	t.Helper()
	sha, err := srv.mgitStore.ResolveRef(ctx, repoID, ref)
	if errors.Is(err, mgit.ErrRefNotFound) || errors.Is(err, mgit.ErrRepoNotFound) {
		return ""
	}
	if err != nil {
		t.Fatalf("ResolveRef %s %s: %v", repoID, ref, err)
	}
	return sha
}

func irInsertGroup(t *testing.T, ctx context.Context, srv *Server, gid, status string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := srv.store.DB().ExecContext(ctx,
		"INSERT INTO groups (group_id, status, title, created_at, updated_at) VALUES (?, ?, ?, ?, ?) "+
			"ON CONFLICT(group_id) DO UPDATE SET status = excluded.status, updated_at = excluded.updated_at",
		gid, status, "intent test group", now, now)
	if err != nil {
		t.Fatalf("insert group %s: %v", gid, err)
	}
}

func irGroupStatus(t *testing.T, ctx context.Context, srv *Server, gid string) string {
	t.Helper()
	var st string
	if err := srv.store.DB().QueryRowContext(ctx, "SELECT status FROM groups WHERE group_id = ?", gid).Scan(&st); err != nil {
		t.Fatalf("read group %s status: %v", gid, err)
	}
	return st
}

func irEventCount(t *testing.T, ctx context.Context, srv *Server, gid, eventType string) int {
	t.Helper()
	var n int
	if err := srv.store.DB().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM group_events WHERE group_id = ? AND event_type = ?", gid, eventType).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

func irHasString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestGroupWriteLockMutualExclusionAndParallelGroups 验证同大组严格互斥、跨大组并行与解锁安全。
func TestGroupWriteLockMutualExclusionAndParallelGroups(t *testing.T) {
	locker := NewGroupWriteLocker()
	var inCrit int32
	var maxInCrit int32
	var counter int
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 50; k++ {
				unlock := locker.LockGroup("G-same")
				cur := atomic.AddInt32(&inCrit, 1)
				for {
					prev := atomic.LoadInt32(&maxInCrit)
					if cur <= prev || atomic.CompareAndSwapInt32(&maxInCrit, prev, cur) {
						break
					}
				}
				counter++
				atomic.AddInt32(&inCrit, -1)
				unlock()
				unlock() // sync.Once 保护：重复调用安全
			}
		}()
	}
	wg.Wait()
	if counter != 600 || atomic.LoadInt32(&maxInCrit) != 1 {
		t.Fatalf("expected counter=600 maxConcurrency=1, got counter=%d max=%d", counter, maxInCrit)
	}

	unlockA := locker.LockGroup("G-A")
	gotB := make(chan func(), 1)
	go func() { gotB <- locker.LockGroup("G-B") }()
	var unlockB func()
	select {
	case unlockB = <-gotB:
		defer unlockB()
	case <-time.After(1 * time.Second):
		unlockA()
		t.Fatal("LockGroup(G-B) blocked while LockGroup(G-A) was held")
	}
	gotA2 := make(chan func(), 1)
	go func() { gotA2 <- locker.LockGroup("G-A") }()
	select {
	case u := <-gotA2:
		u()
		t.Fatal("second LockGroup(G-A) acquired before first unlocked")
	case <-time.After(60 * time.Millisecond):
	}
	unlockA()
	select {
	case u := <-gotA2:
		u()
	case <-time.After(1 * time.Second):
		t.Fatal("LockGroup(G-A) did not acquire after release")
	}

	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()
	rel := srv.LockGroup("G-srv")
	rel()
}

// TestIntentExecuteGitIntentCASAndStateTransition 验证四类内置 CAS、幂等重放与 target_state/事件原子提交。
func TestIntentExecuteGitIntentCASAndStateTransition(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	gid := "G270101-T03-EX"
	repoID := "G270101T03EX"
	irInsertGroup(t, ctx, srv, gid, string(model.GroupStaged))
	c1 := irCommit(t, ctx, srv, repoID, "", "base-c1")
	c2 := irCommit(t, ctx, srv, repoID, c1, "wave-c2")

	it1, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-init-1", GroupID: gid, RepoID: repoID, Kind: IntentKindInitGroupRefs, BaseCommit: c1,
		TargetState: "active", EventType: "group_created", PayloadJSON: "{\"note\":\"init\"}",
	})
	if err != nil {
		t.Fatalf("ExecuteGitIntent init: %v", err)
	}
	if it1.Status != model.OpIntentCommitted || it1.ExpectedNewSHA != c1 {
		t.Fatalf("unexpected intent after init: %+v", it1)
	}
	if got := irRefSHA(t, ctx, srv, repoID, mgit.GroupBaseRef(gid)); got != c1 {
		t.Fatalf("base ref = %s, want %s", got, c1)
	}
	if got := irRefSHA(t, ctx, srv, repoID, mgit.GroupMainRef(gid)); got != c1 {
		t.Fatalf("group ref = %s, want %s", got, c1)
	}
	if st := irGroupStatus(t, ctx, srv, gid); st != string(model.GroupActive) {
		t.Fatalf("group status = %s, want active", st)
	}
	if n := irEventCount(t, ctx, srv, gid, "group_created"); n != 1 {
		t.Fatalf("group_created events = %d, want 1", n)
	}

	replay, err := srv.ExecuteGitIntent(ctx, GitIntentParams{OpID: "op-init-1", GroupID: gid, RepoID: repoID, Kind: IntentKindInitGroupRefs, BaseCommit: c1})
	if err != nil || replay.Status != model.OpIntentCommitted {
		t.Fatalf("idempotent replay failed: %+v err=%v", replay, err)
	}
	if n := irEventCount(t, ctx, srv, gid, "group_created"); n != 1 {
		t.Fatalf("idempotent replay duplicated event: count=%d", n)
	}

	it2, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID: gid, RepoID: repoID, Kind: IntentKindAdvanceGroupRef,
		ExpectedOldSHA: c1, ExpectedNewSHA: c2, TargetState: "{\"group_status\":\"ready_to_merge\"}", EventType: "wave_approved",
	})
	if err != nil {
		t.Fatalf("advance group intent: %v", err)
	}
	if it2.Status != model.OpIntentCommitted {
		t.Fatalf("expected committed advance intent, got %s", it2.Status)
	}
	if got := irRefSHA(t, ctx, srv, repoID, mgit.GroupMainRef(gid)); got != c2 {
		t.Fatalf("group ref after advance = %s, want %s", got, c2)
	}
	if st := irGroupStatus(t, ctx, srv, gid); st != string(model.GroupReadyToMerge) {
		t.Fatalf("group status = %s, want ready_to_merge", st)
	}

	it3, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID: gid, RepoID: repoID, Kind: IntentKindCreateMergedRef, EventType: "group_merged_ref_created",
	})
	if err != nil {
		t.Fatalf("create merged intent: %v", err)
	}
	if it3.Status != model.OpIntentCommitted || it3.ExpectedNewSHA != c2 {
		t.Fatalf("unexpected create_merged intent: %+v", it3)
	}
	if got := irRefSHA(t, ctx, srv, repoID, mgit.GroupMergedRef(gid)); got != c2 {
		t.Fatalf("merged ref = %s, want %s", got, c2)
	}

	waveRef := mgit.WaveBranchRef(gid, "S1", 1)
	repoDir, _ := srv.mgitStore.RepoDir(repoID)
	irGit(t, repoDir, "", "update-ref", waveRef, c2)
	it4, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID: gid, RepoID: repoID, Kind: IntentKindInvalidateWaveRef, TargetRef: waveRef, EventType: "wave_invalidated",
	})
	if err != nil || it4.Status != model.OpIntentCommitted {
		t.Fatalf("invalidate wave intent: %+v err=%v", it4, err)
	}
	if got := irRefSHA(t, ctx, srv, repoID, waveRef); got != "" {
		t.Fatalf("wave ref should be deleted, still at %s", got)
	}

	taskRef := mgit.TaskBranchRef(gid, "G270101-T03-EX-T01")
	if _, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID: gid, RepoID: repoID, Kind: IntentKindUpdateRef, TargetRef: taskRef, ExpectedNewSHA: c2,
	}); err != nil {
		t.Fatalf("generic update_ref create task ref: %v", err)
	}
	if got := irRefSHA(t, ctx, srv, repoID, taskRef); got != c2 {
		t.Fatalf("task ref = %s, want %s", got, c2)
	}
	badIntent, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID: gid, RepoID: repoID, Kind: IntentKindUpdateRef, TargetRef: mgit.GroupBaseRef(gid), ExpectedNewSHA: intentZeroSHA,
	})
	if err == nil || badIntent != nil {
		t.Fatalf("expected refusal deleting base via generic CAS, got %+v err=%v", badIntent, err)
	}
	if got := irRefSHA(t, ctx, srv, repoID, mgit.GroupBaseRef(gid)); got != c1 {
		t.Fatalf("protected base ref was modified: %s", got)
	}

	evs, err := srv.store.ListGroupEventsSince(ctx, gid, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for i, ev := range evs {
		if ev.GroupSeq != int64(i+1) {
			t.Fatalf("group_seq not contiguous at %d: %+v", i, ev)
		}
	}
}

// TestIntentCASFailureMarksAbortedWithoutStateWrite 验证 Git CAS 失败安全 aborted，不写目标状态或事件。
func TestIntentCASFailureMarksAbortedWithoutStateWrite(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	gid := "G270101-T03-CASFAIL"
	repoID := "G270101T03CF"
	irInsertGroup(t, ctx, srv, gid, string(model.GroupActive))
	c1 := irCommit(t, ctx, srv, repoID, "", "base-c1")
	c2 := irCommit(t, ctx, srv, repoID, c1, "other-c2")
	c3 := irCommit(t, ctx, srv, repoID, c1, "branch-c3")
	if err := srv.mgitStore.InitGroupRefs(ctx, repoID, gid, c1); err != nil {
		t.Fatal(err)
	}

	it, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-cas-bad-old", GroupID: gid, RepoID: repoID, Kind: IntentKindAdvanceGroupRef,
		ExpectedOldSHA: c2, ExpectedNewSHA: c3, TargetState: "ready_to_merge", EventType: "wave_approved",
	})
	if err == nil {
		t.Fatalf("expected CAS failure for wrong expectedOld, got %+v", it)
	}
	gotIntent, gerr := srv.GetOpIntent(ctx, "op-cas-bad-old")
	if gerr != nil || gotIntent.Status != model.OpIntentAborted || gotIntent.LastError == "" {
		t.Fatalf("expected aborted intent with last_error, got %+v err=%v", gotIntent, gerr)
	}
	if st := irGroupStatus(t, ctx, srv, gid); st != string(model.GroupActive) {
		t.Fatalf("group status mutated on failed CAS: %s", st)
	}
	if n := irEventCount(t, ctx, srv, gid, "wave_approved"); n != 0 {
		t.Fatalf("group_event written on aborted CAS: %d", n)
	}
	if tip := irRefSHA(t, ctx, srv, repoID, mgit.GroupMainRef(gid)); tip != c1 {
		t.Fatalf("group ref changed on failed CAS: %s", tip)
	}

	sentinel := errors.New("custom cas boom")
	if _, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-custom-cas-fail", GroupID: gid, RepoID: repoID, Kind: IntentKindUpdateRef,
		TargetRef: mgit.TaskBranchRef(gid, "T1"), ExpectedNewSHA: c3, TargetState: "ready_to_merge",
		CAS: func(context.Context) error { return sentinel },
	}); !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped sentinel error, got %v", err)
	}
	if ci, err := srv.GetOpIntent(ctx, "op-custom-cas-fail"); err != nil || ci.Status != model.OpIntentAborted {
		t.Fatalf("custom CAS failure not aborted: %+v err=%v", ci, err)
	}
}

// TestIntentReconcileRollForwardAfterCrash 故障注入①：Git CAS 后、SQLite 提交前崩溃，重启 Server 后 Reconcile 前滚零丢提交。
func TestIntentReconcileRollForwardAfterCrash(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	home := t.TempDir()
	srv1 := newIntentServer(t, home)
	curSrv := srv1
	defer func() { _ = curSrv.Close() }()

	gidA, gidB := "G270101-CRA-A", "G270101-CRA-B"
	repoID := "G270101CRAREPO"
	irInsertGroup(t, ctx, srv1, gidA, string(model.GroupStaged))
	irInsertGroup(t, ctx, srv1, gidB, string(model.GroupStaged))
	c1 := irCommit(t, ctx, srv1, repoID, "", "base-c1")
	c2 := irCommit(t, ctx, srv1, repoID, c1, "wave-c2")
	c3 := irCommit(t, ctx, srv1, repoID, c2, "wave-c3")

	crashErr := errors.New("simulated hub power loss after git cas")
	if _, err := srv1.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-crash-create-group", GroupID: gidA, RepoID: repoID, Kind: IntentKindInitGroupRefs, BaseCommit: c1,
		TargetState: string(model.GroupActive), EventType: "group_created",
		BeforeCommit: func(context.Context) error { return crashErr },
	}); !errors.Is(err, ErrIntentCommitInterrupted) {
		t.Fatalf("expected ErrIntentCommitInterrupted for group A, got %v", err)
	}
	if got := irRefSHA(t, ctx, srv1, repoID, mgit.GroupMainRef(gidA)); got != c1 {
		t.Fatalf("group A ref should have moved in git CAS before simulated crash, got %q", got)
	}
	if st := irGroupStatus(t, ctx, srv1, gidA); st != string(model.GroupStaged) {
		t.Fatalf("group A status must stay staged before reconcile, got %s", st)
	}

	if _, err := srv1.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID: gidB, RepoID: repoID, Kind: IntentKindInitGroupRefs, BaseCommit: c1,
		TargetState: string(model.GroupActive), EventType: "group_created",
	}); err != nil {
		t.Fatalf("group B init: %v", err)
	}
	if _, err := srv1.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-crash-approve-wave", GroupID: gidB, RepoID: repoID, Kind: IntentKindAdvanceGroupRef,
		ExpectedOldSHA: c1, ExpectedNewSHA: c2, TargetState: string(model.GroupReadyToMerge), EventType: "wave_approved",
		BeforeCommit: func(context.Context) error { return crashErr },
	}); !errors.Is(err, ErrIntentCommitInterrupted) {
		t.Fatalf("expected ErrIntentCommitInterrupted for group B wave, got %v", err)
	}
	if tip := irRefSHA(t, ctx, srv1, repoID, mgit.GroupMainRef(gidB)); tip != c2 {
		t.Fatalf("group B git ref should be c2 after CAS, got %s", tip)
	}
	if st := irGroupStatus(t, ctx, srv1, gidB); st != string(model.GroupActive) {
		t.Fatalf("group B sqlite status must still be active before reconcile, got %s", st)
	}

	waveRef := mgit.WaveBranchRef(gidB, "S1", 2)
	repoDir, _ := srv1.mgitStore.RepoDir(repoID)
	irGit(t, repoDir, "", "update-ref", waveRef, c3)
	if _, err := srv1.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-crash-wave-delete", GroupID: gidB, RepoID: repoID, Kind: IntentKindInvalidateWaveRef,
		TargetRef: waveRef, ExpectedOldSHA: c3, EventType: "wave_invalidated",
		BeforeCommit: func(context.Context) error { return crashErr },
	}); !errors.Is(err, ErrIntentCommitInterrupted) {
		t.Fatalf("expected wave delete crash, got %v", err)
	}
	if irRefSHA(t, ctx, srv1, repoID, waveRef) != "" {
		t.Fatal("wave ref should already be deleted by CAS")
	}

	if err := srv1.Close(); err != nil {
		t.Fatalf("close srv1: %v", err)
	}
	srv2 := newIntentServer(t, home)
	curSrv = srv2

	res, err := srv2.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile after restart: %v", err)
	}
	if !irHasString(res.RolledForwardIntents, "op-crash-create-group") ||
		!irHasString(res.RolledForwardIntents, "op-crash-approve-wave") ||
		!irHasString(res.RolledForwardIntents, "op-crash-wave-delete") {
		t.Fatalf("expected 3 rolled-forward intents, got %+v warnings=%v", res.RolledForwardIntents, res.Warnings)
	}
	if len(res.AbortedIntents) != 0 {
		t.Fatalf("unexpected aborted intents during crash roll-forward: %v", res.AbortedIntents)
	}

	if st := irGroupStatus(t, ctx, srv2, gidA); st != string(model.GroupActive) {
		t.Fatalf("group A status after roll-forward = %s, want active", st)
	}
	if tip := irRefSHA(t, ctx, srv2, repoID, mgit.GroupMainRef(gidA)); tip != c1 {
		t.Fatalf("group A tip lost commit: %s", tip)
	}
	if tip := irRefSHA(t, ctx, srv2, repoID, mgit.GroupBaseRef(gidA)); tip != c1 {
		t.Fatalf("group A base ref wrong: %s", tip)
	}
	if st := irGroupStatus(t, ctx, srv2, gidB); st != string(model.GroupReadyToMerge) {
		t.Fatalf("group B status after roll-forward = %s, want ready_to_merge", st)
	}
	if tip := irRefSHA(t, ctx, srv2, repoID, mgit.GroupMainRef(gidB)); tip != c2 {
		t.Fatalf("group B group ref lost commit c2: %s", tip)
	}
	if tip := irRefSHA(t, ctx, srv2, repoID, mgit.GroupBaseRef(gidB)); tip != c1 {
		t.Fatalf("group B base ref must remain c1: %s", tip)
	}
	for _, id := range []string{"op-crash-create-group", "op-crash-approve-wave", "op-crash-wave-delete"} {
		it, err := srv2.GetOpIntent(ctx, id)
		if err != nil || it.Status != model.OpIntentCommitted {
			t.Fatalf("intent %s expected committed after reconcile: %+v err=%v", id, it, err)
		}
	}
	if n := irEventCount(t, ctx, srv2, gidA, "group_created"); n != 1 {
		t.Fatalf("group A group_created events = %d, want 1", n)
	}
	if n := irEventCount(t, ctx, srv2, gidB, "wave_approved"); n != 1 || irEventCount(t, ctx, srv2, gidB, "wave_invalidated") != 1 {
		t.Fatalf("group B missing rolled-forward events: wave_approved=%d", n)
	}
	evsB, err := srv2.store.ListGroupEventsSince(ctx, gidB, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evsB) != 3 {
		t.Fatalf("expected 3 group_events for group B, got %d", len(evsB))
	}
	for i, ev := range evsB {
		if ev.GroupSeq != int64(i+1) {
			t.Fatalf("group B group_seq gap after roll-forward: %+v", evsB)
		}
	}

	res2, err := srv2.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.RolledForwardIntents) != 0 || len(res2.AbortedIntents) != 0 {
		t.Fatalf("second reconcile must be no-op: %+v", res2)
	}
	if n := irEventCount(t, ctx, srv2, gidB, "wave_approved"); n != 1 {
		t.Fatalf("second reconcile duplicated events: %d", n)
	}
}

// TestIntentReconcileBeforeCASAbortsAndNeverDeletesRefs 故障注入②与铁律：CAS 前崩溃安全 aborted；分歧 SHA 不盲删不改写任何受控 ref。
func TestIntentReconcileBeforeCASAbortsAndNeverDeletesRefs(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	gid := "G270101-RECON-AB"
	repoID := "G270101RECONAB"
	irInsertGroup(t, ctx, srv, gid, string(model.GroupActive))
	c1 := irCommit(t, ctx, srv, repoID, "", "base-c1")
	c2 := irCommit(t, ctx, srv, repoID, c1, "wave-c2")
	c3 := irCommit(t, ctx, srv, repoID, c2, "other-c3")
	if err := srv.mgitStore.InitGroupRefs(ctx, repoID, gid, c1); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.mgitStore.CreateMergedRefDeterministic(ctx, repoID, gid); err != nil {
		t.Fatal(err)
	}
	waveRef := mgit.WaveBranchRef(gid, "S1", 1)
	repoDir, _ := srv.mgitStore.RepoDir(repoID)
	irGit(t, repoDir, "", "update-ref", waveRef, c1)
	groupRef := mgit.GroupMainRef(gid)
	baseRef := mgit.GroupBaseRef(gid)
	mergedRef := mgit.GroupMergedRef(gid)

	// 模拟 Git CAS 前崩溃遗留的三条 pending 意图（包含 ref 尚不存在 expected_old 为空的场景）。
	intents := []model.OpIntent{
		{OpID: "op-pre-cas-group", GroupID: gid, Kind: IntentKindAdvanceGroupRef, TargetRef: groupRef,
			ExpectedOldSHA: c1, ExpectedNewSHA: c2, TargetState: string(model.GroupReadyToMerge), EventType: "wave_approved"},
		{OpID: "op-pre-cas-wave", GroupID: gid, Kind: IntentKindUpdateRef, TargetRef: waveRef,
			ExpectedOldSHA: c1, ExpectedNewSHA: c2, EventType: "wave_advanced"},
		{OpID: "op-pre-cas-new-task", GroupID: gid, Kind: IntentKindUpdateRef, TargetRef: mgit.TaskBranchRef(gid, "NEW"),
			ExpectedOldSHA: "", ExpectedNewSHA: c2, EventType: "task_branch_created"},
	}
	for _, it := range intents {
		it.PayloadJSON = "{\"repo_id\":\"" + repoID + "\"}"
		if err := srv.store.CreateOpIntent(ctx, nil, it); err != nil {
			t.Fatalf("CreateOpIntent %s: %v", it.OpID, err)
		}
	}

	res, err := srv.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.RolledForwardIntents) != 0 || len(res.AbortedIntents) != 3 {
		t.Fatalf("expected 0 rolled forward and 3 aborted, got %+v", res)
	}
	for _, id := range []string{"op-pre-cas-group", "op-pre-cas-wave", "op-pre-cas-new-task"} {
		if !irHasString(res.AbortedIntents, id) {
			t.Fatalf("missing aborted intent %s in %v", id, res.AbortedIntents)
		}
		it, err := srv.GetOpIntent(ctx, id)
		if err != nil || it.Status != model.OpIntentAborted {
			t.Fatalf("intent %s expected aborted: %+v err=%v", id, it, err)
		}
	}

	// 受控 ref 与业务 ref 均绝不被删除或回写。
	if got := irRefSHA(t, ctx, srv, repoID, baseRef); got != c1 {
		t.Fatalf("base ref changed/deleted: %s", got)
	}
	if got := irRefSHA(t, ctx, srv, repoID, groupRef); got != c1 {
		t.Fatalf("group ref changed/deleted: %s", got)
	}
	if got := irRefSHA(t, ctx, srv, repoID, mergedRef); got != c1 {
		t.Fatalf("merged ref changed/deleted: %s", got)
	}
	if got := irRefSHA(t, ctx, srv, repoID, waveRef); got != c1 {
		t.Fatalf("wave ref changed/deleted: %s", got)
	}
	if st := irGroupStatus(t, ctx, srv, gid); st != string(model.GroupActive) {
		t.Fatalf("group status must stay active, got %s", st)
	}
	if n := irEventCount(t, ctx, srv, gid, "wave_approved"); n != 0 {
		t.Fatalf("aborted intent must not emit group_event: %d", n)
	}

	// 第三方分歧 SHA：group 已被外部推进到 c3，意图期望 old=c1/new=c2 → 保持 pending 且绝不动 ref。
	irGit(t, repoDir, "", "update-ref", groupRef, c3)
	if err := srv.store.CreateOpIntent(ctx, nil, model.OpIntent{
		OpID: "op-diverged", GroupID: gid, Kind: IntentKindAdvanceGroupRef, TargetRef: groupRef,
		ExpectedOldSHA: c1, ExpectedNewSHA: c2, TargetState: string(model.GroupReadyToMerge), EventType: "wave_approved",
		PayloadJSON: "{\"repo_id\":\"" + repoID + "\"}",
	}); err != nil {
		t.Fatal(err)
	}
	irRes, err := srv.ReconcileOpIntents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(irRes.Warnings) != 1 || !strings.Contains(irRes.Warnings[0], "diverges") || len(irRes.RolledForward) != 0 || len(irRes.Aborted) != 0 {
		t.Fatalf("diverged intent must only warn and stay pending, got %+v", irRes)
	}
	if divIt, _ := srv.GetOpIntent(ctx, "op-diverged"); divIt == nil || divIt.Status != model.OpIntentPending {
		t.Fatalf("diverged intent must remain pending: %+v", divIt)
	}
	if got := irRefSHA(t, ctx, srv, repoID, groupRef); got != c3 {
		t.Fatalf("reconcile must never touch diverged ref: got %s want %s", got, c3)
	}
}

// TestReconcileTerminalGroupRollForwardGuard 大组在崩溃间隙进入 abandoned 终态后，前滚绝不覆写终态（安全标 aborted，不删 ref）。
func TestReconcileTerminalGroupRollForwardGuard(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	gid := "G270101-RECON-TERM"
	repoID := "G270101RECONTERM"
	irInsertGroup(t, ctx, srv, gid, string(model.GroupActive))
	c1 := irCommit(t, ctx, srv, repoID, "", "base-c1")
	c2 := irCommit(t, ctx, srv, repoID, c1, "wave-c2")
	if err := srv.mgitStore.InitGroupRefs(ctx, repoID, gid, c1); err != nil {
		t.Fatal(err)
	}
	groupRef := mgit.GroupMainRef(gid)
	if err := srv.mgitStore.AdvanceGroupRefCAS(ctx, repoID, gid, c1, c2); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateOpIntent(ctx, nil, model.OpIntent{
		OpID: "op-crash-then-terminal", GroupID: gid, Kind: IntentKindAdvanceGroupRef, TargetRef: groupRef,
		ExpectedOldSHA: c1, ExpectedNewSHA: c2, TargetState: string(model.GroupReadyToMerge), EventType: "wave_approved",
		PayloadJSON: "{\"repo_id\":\"" + repoID + "\"}",
	}); err != nil {
		t.Fatal(err)
	}
	irInsertGroup(t, ctx, srv, gid, string(model.GroupAbandoned))

	res, err := srv.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !irHasString(res.AbortedIntents, "op-crash-then-terminal") {
		t.Fatalf("expected terminal group pending intent safely aborted, got %+v", res)
	}
	if st := irGroupStatus(t, ctx, srv, gid); st != string(model.GroupAbandoned) {
		t.Fatalf("terminal group status must never be overwritten, got %s", st)
	}
	if tip := irRefSHA(t, ctx, srv, repoID, groupRef); tip != c2 {
		t.Fatalf("reconcile must not delete/rewind group ref even on terminal abort: %s", tip)
	}
}

// TestAbandonGroupTerminalRejectsWritesAndPreservesState 负样本③：done/merged/abandoned 终态硬拒回写且事务零部分残留。
func TestAbandonGroupTerminalRejectsWritesAndPreservesState(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	for i, termSt := range []string{"done", "merged", "abandoned"} {
		gid := fmt.Sprintf("G-TERM-%d", i)
		tid := fmt.Sprintf("task-term-%d", i)
		irInsertGroup(t, ctx, srv, gid, termSt)
		lease, err := srv.store.AcquireOrRotateSessionLease(ctx, model.SessionLease{
			TaskID: tid, GroupID: gid, SessionID: "sess-" + termSt, ExecutorID: "exec-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		cred, err := srv.store.IssueApprovalCredential(ctx, model.ApprovalCredential{
			GroupID: gid, TaskID: tid, SessionID: "sess-" + termSt, LeaseEpoch: lease.LeaseEpoch,
		})
		if err != nil {
			t.Fatal(err)
		}
		// 租约与凭据在 abandon 尝试前均为活跃可用。
		if _, err := srv.store.ValidateApprovalCredential(ctx, cred.CredentialID, "sess-"+termSt, lease.LeaseEpoch); err != nil {
			t.Fatalf("pre-check credential should be valid: %v", err)
		}

		err = srv.AbandonGroupImmediate(ctx, gid, "should fail", []string{"node-offline"})
		if !errors.Is(err, ErrGroupTerminal) {
			t.Fatalf("group status %s: expected ErrGroupTerminal, got %v", termSt, err)
		}

		// 校验单事务整体回滚：状态、租约、凭据、清理队列、事件全部零变化。
		if got := irGroupStatus(t, ctx, srv, gid); got != termSt {
			t.Fatalf("terminal group status changed from %s to %s", termSt, got)
		}
		lAfter, err := srv.store.GetSessionLease(ctx, tid)
		if err != nil || lAfter.RevokedAt != "" || lAfter.LeaseEpoch != lease.LeaseEpoch {
			t.Fatalf("lease must remain unrevoked after rejected abandon: %+v err=%v", lAfter, err)
		}
		if _, err := srv.store.ValidateApprovalCredential(ctx, cred.CredentialID, "sess-"+termSt, lease.LeaseEpoch); err != nil {
			t.Fatalf("credential must remain valid after rejected abandon: %v", err)
		}
		if jobs, err := srv.store.ListPendingCleanupJobsByNode(ctx, "node-offline"); err != nil || len(jobs) != 0 {
			t.Fatalf("cleanup jobs must not be enqueued on rejected abandon: %+v err=%v", jobs, err)
		}
		if n := irEventCount(t, ctx, srv, gid, "group_abandoned"); n != 0 {
			t.Fatalf("group_abandoned event must not be written on rejected abandon: %d", n)
		}

		// ExecuteGitIntent 带目标状态写入终态大组同样硬拒，且不执行 Git CAS。
		if _, err := srv.ExecuteGitIntent(ctx, GitIntentParams{
			GroupID: gid, Kind: IntentKindUpdateRef, TargetRef: mgit.TaskBranchRef(gid, "T1"),
			ExpectedNewSHA: strings.Repeat("a", 40), TargetState: string(model.GroupActive),
		}); !errors.Is(err, ErrGroupTerminal) {
			t.Fatalf("expected ExecuteGitIntent on terminal group to reject with ErrGroupTerminal, got %v", err)
		}
	}

	if err := srv.AbandonGroupImmediate(ctx, "G-DOES-NOT-EXIST", "missing", nil); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing group abandon expected ErrNotFound, got %v", err)
	}

	// 首次 abandon 成功后再调用因已进入 abandoned 终态而拒绝。
	irInsertGroup(t, ctx, srv, "G-DOUBLE-AB", string(model.GroupActive))
	l, err := srv.store.AcquireOrRotateSessionLease(ctx, model.SessionLease{TaskID: "t-double", GroupID: "G-DOUBLE-AB", SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.AbandonGroupImmediate(ctx, "G-DOUBLE-AB", "first", []string{"n1"}); err != nil {
		t.Fatalf("first abandon: %v", err)
	}
	if err := srv.AbandonGroupImmediate(ctx, "G-DOUBLE-AB", "second", []string{"n1"}); !errors.Is(err, ErrGroupTerminal) {
		t.Fatalf("second abandon must reject with ErrGroupTerminal, got %v", err)
	}
	l2, _ := srv.store.GetSessionLease(ctx, "t-double")
	if l2.LeaseEpoch != l.LeaseEpoch+1 {
		t.Fatalf("rejected second abandon must not bump lease_epoch twice: %d -> %d", l.LeaseEpoch, l2.LeaseEpoch)
	}
}

// TestAbandonGroupOfflineNodesNonBlockingCleanupAckLoop 负样本④：存在离线节点时立即返回不死锁、签名入队与上线 ACK 闭环。
func TestAbandonGroupOfflineNodesNonBlockingCleanupAckLoop(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	gid := "G-OFFLINE-ABANDON"
	irInsertGroup(t, ctx, srv, gid, string(model.GroupActive))
	for _, tid := range []string{"task-a", "task-b"} {
		if _, err := srv.store.AcquireOrRotateSessionLease(ctx, model.SessionLease{
			TaskID: tid, GroupID: gid, SessionID: "sess-" + tid, ExecutorID: "exec-1",
		}); err != nil {
			t.Fatal(err)
		}
	}
	openCred, err := srv.store.IssueApprovalCredential(ctx, model.ApprovalCredential{
		GroupID: gid, TaskID: "task-a", SessionID: "sess-task-a", LeaseEpoch: 1, Nonce: "nonce-open-" + gid,
	})
	if err != nil {
		t.Fatal(err)
	}
	usedCred, err := srv.store.IssueApprovalCredential(ctx, model.ApprovalCredential{
		GroupID: gid, TaskID: "task-a", SessionID: "sess-task-a", LeaseEpoch: 1, Nonce: "nonce-used-" + gid,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.ConsumeApprovalCredential(ctx, usedCred.CredentialID, mgit.TaskBranchRef(gid, "T"), strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}

	offlineNodes := []string{"node-offline-alpha", "node-offline-beta", "node-online-gamma", "node-offline-alpha"} // 含重复项测试去重
	type abandonResult struct {
		err     error
		elapsed time.Duration
	}
	doneCh := make(chan abandonResult, 1)
	go func() {
		start := time.Now()
		err := srv.AbandonGroupImmediate(ctx, gid, "architect abort due to offline nodes", offlineNodes)
		doneCh <- abandonResult{err: err, elapsed: time.Since(start)}
	}()

	var res abandonResult
	select {
	case res = <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("AbandonGroupImmediate deadlocked/blocked on offline nodes (exceeded 3s)")
	}
	if res.err != nil {
		t.Fatalf("AbandonGroupImmediate returned error: %v", res.err)
	}
	if res.elapsed > 1*time.Second {
		t.Fatalf("AbandonGroupImmediate took too long (%s), must be immediate without waiting offline ACK", res.elapsed)
	}
	if st := irGroupStatus(t, ctx, srv, gid); st != string(model.GroupAbandoned) {
		t.Fatalf("group status must be immediately abandoned, got %s", st)
	}

	for _, tid := range []string{"task-a", "task-b"} {
		l, err := srv.store.GetSessionLease(ctx, tid)
		if err != nil || l.RevokedAt == "" || l.LeaseEpoch != 2 {
			t.Fatalf("lease %s must be revoked with lease_epoch incremented: %+v err=%v", tid, l, err)
		}
	}
	var openRev, usedRev string
	if err := srv.store.DB().QueryRowContext(ctx, "SELECT revoked_at FROM approval_credentials WHERE credential_id = ?", openCred.CredentialID).Scan(&openRev); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.DB().QueryRowContext(ctx, "SELECT revoked_at FROM approval_credentials WHERE credential_id = ?", usedCred.CredentialID).Scan(&usedRev); err != nil {
		t.Fatal(err)
	}
	if openRev == "" {
		t.Fatal("unconsumed credential must be revoked on abandon")
	}
	if usedRev != "" {
		t.Fatal("already consumed credential must not be marked revoked")
	}

	if n := irEventCount(t, ctx, srv, gid, groupAbandonedEventType); n != 1 {
		t.Fatalf("expected exactly 1 group_abandoned persistent event, got %d", n)
	}
	evs, err := srv.store.ListGroupEventsSince(ctx, gid, 0, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("list group_abandoned events: %+v err=%v", evs, err)
	}
	if evs[0].GroupSeq != 1 || !strings.Contains(evs[0].PayloadJSON, "architect abort due to offline nodes") {
		t.Fatalf("unexpected group_abandoned event payload/seq: %+v", evs[0])
	}

	// 全部离线参与节点均可直接取出带有效 HMAC 签名的清理作业（无需在线/注册）。
	for _, nodeID := range []string{"node-offline-alpha", "node-offline-beta", "node-online-gamma"} {
		jobs, err := srv.store.ListPendingCleanupJobsByNode(ctx, nodeID)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("expected 1 pending cleanup job for %s, got %+v err=%v", nodeID, jobs, err)
		}
		j := jobs[0]
		if j.GroupID != gid || j.Status != model.CleanupJobPending || j.Signature == "" {
			t.Fatalf("invalid cleanup job record: %+v", j)
		}
		ok, verr := srv.VerifyCleanupJobSignature(j)
		if verr != nil || !ok {
			t.Fatalf("cleanup job signature must verify with hub key: ok=%v err=%v", ok, verr)
		}
		// 跨节点/跨组篡改负样本：替换 NodeID 或 GroupID 后验签必须失败。
		tamperedNode := j
		tamperedNode.NodeID = "node-other"
		if VerifyCleanupJobSignature(mustCleanupKey(t, srv), tamperedNode) {
			t.Fatal("signature verification must fail when node_id is tampered")
		}
		tamperedGroup := j
		tamperedGroup.GroupID = "G-OTHER"
		if VerifyCleanupJobSignature(mustCleanupKey(t, srv), tamperedGroup) {
			t.Fatal("signature verification must fail when group_id is tampered")
		}
	}

	// 离线节点后续上线 → 拉取队列 → 本地清理 → AckCleanupJob 闭环，互不影响其他离线节点。
	if err := srv.store.AckCleanupJob(ctx, gid, "node-offline-alpha"); err != nil {
		t.Fatalf("AckCleanupJob: %v", err)
	}
	if err := srv.store.AckCleanupJob(ctx, gid, "node-offline-alpha"); err != nil {
		t.Fatalf("idempotent AckCleanupJob: %v", err)
	}
	alphaJobs, _ := srv.store.ListPendingCleanupJobsByNode(ctx, "node-offline-alpha")
	for _, j := range alphaJobs {
		if j.GroupID == gid {
			t.Fatalf("acked cleanup job still listed as pending: %+v", j)
		}
	}
	betaJobs, _ := srv.store.ListPendingCleanupJobsByNode(ctx, "node-offline-beta")
	if len(betaJobs) != 1 {
		t.Fatalf("unrelated offline node job must remain pending until ACK, got %+v", betaJobs)
	}
}

func mustCleanupKey(t *testing.T, srv *Server) []byte {
	t.Helper()
	k, err := srv.CleanupSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// TestAbandonGroupConcurrentRaceExactlyOnce 8 路并发争抢 abandon 同一大组：恰好 1 次成功、其余全部终态拒绝，epoch 仅 +1。
func TestAbandonGroupConcurrentRaceExactlyOnce(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	gid := "G-CONCURRENT-ABANDON"
	irInsertGroup(t, ctx, srv, gid, string(model.GroupActive))
	if _, err := srv.store.AcquireOrRotateSessionLease(ctx, model.SessionLease{
		TaskID: "task-race", GroupID: gid, SessionID: "sess-race",
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var okCount, termCount int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			err := srv.AbandonGroupImmediate(ctx, gid, fmt.Sprintf("racer %d", idx), []string{"n-offline"})
			if err == nil {
				atomic.AddInt32(&okCount, 1)
			} else if errors.Is(err, ErrGroupTerminal) {
				atomic.AddInt32(&termCount, 1)
			} else {
				t.Errorf("unexpected error from racer %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	if okCount != 1 || termCount != 7 {
		t.Fatalf("expected exactly 1 winner and 7 terminal rejections, got ok=%d terminal=%d", okCount, termCount)
	}
	l, _ := srv.store.GetSessionLease(ctx, "task-race")
	if l.LeaseEpoch != 2 || l.RevokedAt == "" {
		t.Fatalf("lease epoch must be bumped exactly once (1->2): %+v", l)
	}
	if n := irEventCount(t, ctx, srv, gid, groupAbandonedEventType); n != 1 {
		t.Fatalf("group_abandoned event must be written exactly once, got %d", n)
	}
	jobs, err := srv.store.ListPendingCleanupJobsByNode(ctx, "n-offline")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("cleanup job must be enqueued exactly once: %+v err=%v", jobs, err)
	}
}

// TestReconcileLegacyMergingRecoveryPreserved 保留既有 Reconcile 对 merging 任务的恢复逻辑，同时新增字段就绪。
func TestReconcileLegacyMergingRecoveryPreserved(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	srv := newIntentServer(t, t.TempDir())
	defer srv.Close()

	gid := "G-LEGACY-RECON"
	irInsertGroup(t, ctx, srv, gid, string(model.GroupPendingMerge))
	_, err := srv.store.DB().ExecContext(ctx,
		"INSERT INTO tasks (task_id, group_id, title, status) VALUES (?, ?, ?, ?)",
		"task-legacy-merge", gid, "legacy merging task", string(model.StatusMerging))
	if err != nil {
		t.Fatal(err)
	}

	res, err := srv.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !irHasString(res.RevertedTasks, "task-legacy-merge") {
		t.Fatalf("legacy merging task must still be reverted: %+v", res)
	}
	if res.RolledForwardIntents == nil || res.AbortedIntents == nil {
		t.Fatalf("new ReconcileResult intent fields must initialize to non-nil slices: %+v", res)
	}
	var st string
	if err := srv.store.DB().QueryRowContext(ctx, "SELECT status FROM tasks WHERE task_id = ?", "task-legacy-merge").Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != string(model.StatusPendingVerify) {
		t.Fatalf("legacy task status = %s, want %s", st, model.StatusPendingVerify)
	}
}
