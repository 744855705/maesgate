package dag_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/model"
)

func v3tEnv(t *testing.T) (context.Context, *db.Store, *dag.Engine) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "v3.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return context.Background(), store, dag.NewEngine(store)
}

func v3tBaseInput(gid string, tasks []dag.V3TaskSpec) dag.CreateV3GroupInput {
	return dag.CreateV3GroupInput{
		GroupID: gid, BaseCommit: "sha-base-0001", Title: "v3 group", OwnerArchitect: "arch-1",
		DefaultExecutor: "exec-a", DefaultModel: "m-1", DefaultReasoningEffort: "high",
		StageVerifyCommands: []string{"go test ./..."}, Tasks: tasks,
	}
}

func v3tWaveByNum(t *testing.T, waves []model.Wave, num int) model.Wave {
	t.Helper()
	for _, w := range waves {
		if w.WaveNumber == num {
			return w
		}
	}
	t.Fatalf("wave number %d not found in %v", num, waves)
	return model.Wave{}
}

func v3tTaskFromList(tasks []model.Task, id string) model.Task {
	for _, t := range tasks {
		if t.TaskID == id {
			return t
		}
	}
	return model.Task{}
}

func v3tTask(snap *dag.V3GroupSnapshot, id string) model.Task {
	return v3tTaskFromList(snap.Tasks, id)
}

func v3tSnapTask(snap *dag.V3StageSnapshot, id string) model.Task {
	return v3tTaskFromList(snap.Tasks, id)
}

func v3tMustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func v3tMustInvalid(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected invalid transition error, got nil")
	}
	if !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition, got %v", err)
	}
}

func v3tEventsMonotonic(t *testing.T, store *db.Store, gid string) []model.GroupEvent {
	t.Helper()
	evs, err := store.ListGroupEventsSince(context.Background(), gid, 0, 5000)
	if err != nil {
		t.Fatalf("ListGroupEventsSince: %v", err)
	}
	for i, ev := range evs {
		if ev.GroupSeq != int64(i+1) {
			t.Fatalf("group_seq not contiguous at %d: got %d", i, ev.GroupSeq)
		}
	}
	return evs
}

func v3tHasEvent(evs []model.GroupEvent, evType string) bool {
	for _, ev := range evs {
		if ev.EventType == evType {
			return true
		}
	}
	return false
}

func v3tRunWaveToVerifying(ctx context.Context, t *testing.T, eng *dag.Engine, gid, taskID string) {
	t.Helper()
	snap, err := eng.GetV3GroupSnapshot(ctx, gid)
	v3tMustNoErr(t, err)
	sid := snap.Stages[0].StageID
	_, err = eng.StartV3Stage(ctx, sid)
	v3tMustNoErr(t, err)
	wid := v3tWaveByNum(t, snap.Waves, 1).WaveID
	_, err = eng.SubmitV3Plan(ctx, taskID, model.PlanSubmission{Files: []string{"f.go"}, Commands: []string{"go test"}})
	v3tMustNoErr(t, err)
	_, err = eng.ApproveV3PlanBatch(ctx, wid, nil)
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Execution(ctx, taskID)
	v3tMustNoErr(t, err)
	_, err = eng.SubmitV3Verify(ctx, taskID, "sha-v")
	v3tMustNoErr(t, err)
	_, err = eng.MarkV3WaveMergedForReview(ctx, wid, "sha-wc")
	v3tMustNoErr(t, err)
	_, err = eng.ApproveV3Wave(ctx, wid, "sha-gh")
	v3tMustNoErr(t, err)
}

func TestV3CreateGroupValidationAndTopologicalLayers(t *testing.T) {
	ctx, store, eng := v3tEnv(t)

	bad := v3tBaseInput("G-V3-BAD", []dag.V3TaskSpec{{TaskID: "T1"}})
	bad.StageVerifyCommands = []string{"  "}
	if _, err := eng.CreateV3Group(ctx, bad); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected non docs_only missing commands rejection, got %v", err)
	}
	mix := v3tBaseInput("G-V3-MIX", []dag.V3TaskSpec{
		{TaskID: "A", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1},
		{TaskID: "B", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1},
	})
	if _, err := eng.CreateV3Group(ctx, mix); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected mixed-role wave rejection, got %v", err)
	}
	multiArch := v3tBaseInput("G-V3-MA", []dag.V3TaskSpec{
		{TaskID: "A", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1},
		{TaskID: "B", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1},
	})
	if _, err := eng.CreateV3Group(ctx, multiArch); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected multi-architect wave rejection, got %v", err)
	}
	diffExec := v3tBaseInput("G-V3-DE", []dag.V3TaskSpec{
		{TaskID: "A", Wave: 1, WaveExecutor: "e1"},
		{TaskID: "B", Wave: 1, WaveExecutor: "e2"},
	})
	if _, err := eng.CreateV3Group(ctx, diffExec); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected multiple wave_executor rejection, got %v", err)
	}
	cyc := v3tBaseInput("G-V3-CYC", []dag.V3TaskSpec{
		{TaskID: "A", DependsOn: []string{"B"}},
		{TaskID: "B", DependsOn: []string{"A"}},
	})
	if _, err := eng.CreateV3Group(ctx, cyc); !errors.Is(err, model.ErrCycleDetected) {
		t.Fatalf("expected ErrCycleDetected, got %v", err)
	}
	unknown := v3tBaseInput("G-V3-UNK", []dag.V3TaskSpec{{TaskID: "A", DependsOn: []string{"GHOST"}}})
	if _, err := eng.CreateV3Group(ctx, unknown); !errors.Is(err, model.ErrUnknownDependency) {
		t.Fatalf("expected ErrUnknownDependency, got %v", err)
	}

	auto := v3tBaseInput("G-V3-AUTO", []dag.V3TaskSpec{
		{TaskID: "A", WaveExecutor: "exec-a"},
		{TaskID: "B", WaveExecutor: "exec-a"},
		{TaskID: "C", WaveExecutor: "exec-b"},
		{TaskID: "D", AssigneeRole: model.AssigneeRoleArchitect},
		{TaskID: "E", WaveExecutor: "exec-a", DependsOn: []string{"A", "C"}},
	})
	snap, err := eng.CreateV3Group(ctx, auto)
	v3tMustNoErr(t, err)
	if snap.Group.Status != model.GroupStaged || len(snap.Stages) != 1 || snap.Stages[0].Status != model.StageStaged {
		t.Fatalf("unexpected initial statuses: %+v", snap)
	}
	wA := v3tWaveByNum(t, snap.Waves, v3tTask(snap, "A").WaveNumber)
	wB := v3tWaveByNum(t, snap.Waves, v3tTask(snap, "B").WaveNumber)
	wC := v3tWaveByNum(t, snap.Waves, v3tTask(snap, "C").WaveNumber)
	wD := v3tWaveByNum(t, snap.Waves, v3tTask(snap, "D").WaveNumber)
	wE := v3tWaveByNum(t, snap.Waves, v3tTask(snap, "E").WaveNumber)
	if wA.WaveID != wB.WaveID || wA.WaveRole != model.WaveRoleExecutor {
		t.Fatalf("A and B should share pure executor wave, got %s vs %s", wA.WaveID, wB.WaveID)
	}
	if wC.WaveRole != model.WaveRoleExecutor || wC.WaveExecutor != "exec-b" || wC.WaveNumber == wA.WaveNumber {
		t.Fatalf("C should be in own exec-b wave, got %+v", wC)
	}
	if wD.WaveRole != model.WaveRoleArchitect {
		t.Fatalf("D should be in pure architect wave")
	}
	for _, other := range snap.Tasks {
		if other.TaskID != "D" && other.WaveNumber == wD.WaveNumber {
			t.Fatalf("pure architect wave contains another task %s", other.TaskID)
		}
	}
	if wE.WaveNumber <= wA.WaveNumber || wE.WaveNumber <= wC.WaveNumber || wE.WaveNumber == wD.WaveNumber {
		t.Fatalf("E must be placed after deps and avoid mixed-role wave, got %d", wE.WaveNumber)
	}
	_ = v3tEventsMonotonic(t, store, "G-V3-AUTO")
}

func TestV3StageLifecycleDocsOnlyAndBaseSHALock(t *testing.T) {
	ctx, store, eng := v3tEnv(t)

	docIn := dag.CreateV3GroupInput{
		GroupID: "G-V3-DOC", BaseCommit: "sha-doc-base", OwnerArchitect: "arch-1", DefaultExecutor: "exec-a",
		DocsOnly: true, Tasks: []dag.V3TaskSpec{{TaskID: "D1", Wave: 1}},
	}
	docSnap, err := eng.CreateV3Group(ctx, docIn)
	v3tMustNoErr(t, err)
	docSid := docSnap.Stages[0].StageID
	_, err = eng.StartV3Stage(ctx, docSid)
	v3tMustNoErr(t, err)
	if _, err := eng.SubmitV3Plan(ctx, "D1", model.PlanSubmission{Files: []string{"core/main.go"}, Commands: []string{"ls"}}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected docs_only non-doc rejection, got %v", err)
	}
	planRes, err := eng.SubmitV3Plan(ctx, "D1", model.PlanSubmission{Files: []string{"docs/guide.md", "README.md"}, Commands: []string{"true"}})
	v3tMustNoErr(t, err)
	if planRes.Task.Status != model.StatusPendingApproval {
		t.Fatalf("expected pending_approval, got %s", planRes.Task.Status)
	}

	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-SHA", []dag.V3TaskSpec{
		{TaskID: "S1", Wave: 1},
		{TaskID: "S2", Wave: 2, DependsOn: []string{"S1"}},
	}))
	v3tMustNoErr(t, err)
	sid := snap.Stages[0].StageID
	stSnap, err := eng.StartV3Stage(ctx, sid, "sha-first")
	v3tMustNoErr(t, err)
	if stSnap.Stage.Status != model.StageRunning || stSnap.Stage.StageBaseSHA != "sha-first" {
		t.Fatalf("expected running with sha-first, got %+v", stSnap.Stage)
	}
	if v3tWaveByNum(t, stSnap.Waves, 1).Status != model.WaveActive || v3tWaveByNum(t, stSnap.Waves, 2).Status != model.WaveStaged {
		t.Fatalf("expected wave1 active and wave2 staged")
	}
	if v3tSnapTask(stSnap, "S1").Status != model.StatusReady || v3tSnapTask(stSnap, "S2").Status != model.StatusBlocked {
		t.Fatalf("expected S1 ready and S2 blocked")
	}
	stSnap2, err := eng.StartV3Stage(ctx, sid, "sha-other")
	v3tMustNoErr(t, err)
	if stSnap2.Stage.StageBaseSHA != "sha-first" {
		t.Fatalf("stage_base_sha was overwritten to %s", stSnap2.Stage.StageBaseSHA)
	}

	_, err = store.DB().Exec("UPDATE stages SET status = 'verifying' WHERE stage_id = ?", sid)
	v3tMustNoErr(t, err)
	if _, err := eng.AppendV3Wave(ctx, sid, []dag.V3TaskSpec{{TaskID: "R1"}}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected append wave on verifying rejected, got %v", err)
	}
	_, err = store.DB().Exec("UPDATE stages SET status = 'verify_failed_fixing', fix_sub_status = 'auto_fixing' WHERE stage_id = ?", sid)
	v3tMustNoErr(t, err)
	if _, err := eng.StartV3Stage(ctx, sid); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected start-stage on auto_fixing rejected, got %v", err)
	}
	_, err = store.DB().Exec("UPDATE stages SET fix_sub_status = 'architect_fixing' WHERE stage_id = ?", sid)
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE waves SET status = 'done' WHERE stage_id = ?", sid)
	v3tMustNoErr(t, err)
	_, err = eng.AppendV3Wave(ctx, sid, []dag.V3TaskSpec{{TaskID: "FIX1", Goal: "修补"}})
	v3tMustNoErr(t, err)
	repSnap, err := eng.StartV3Stage(ctx, sid, "sha-should-not-overwrite")
	v3tMustNoErr(t, err)
	if repSnap.Stage.Status != model.StageRunning || repSnap.Stage.StageBaseSHA != "sha-first" {
		t.Fatalf("repair start must keep original stage_base_sha, got %+v", repSnap.Stage)
	}
	if v3tWaveByNum(t, repSnap.Waves, 3).Status != model.WaveActive {
		t.Fatalf("new repair wave should be active")
	}
}

func TestV3StageAddDeleteAndStagedGroupDelete(t *testing.T) {
	ctx, store, eng := v3tEnv(t)
	_, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-ADD", []dag.V3TaskSpec{{TaskID: "G2T1", Wave: 1}}))
	v3tMustNoErr(t, err)
	s2, err := eng.AddV3Stage(ctx, "G-V3-ADD", dag.V3StageSpec{Title: "phase2", StageVerifyCommands: []string{"go test ./..."}, Tasks: []dag.V3TaskSpec{{TaskID: "G2S2", Wave: 1}}})
	v3tMustNoErr(t, err)
	if s2.Stage.Seq != 2 {
		t.Fatalf("expected seq 2, got %d", s2.Stage.Seq)
	}
	v3tMustNoErr(t, eng.DeleteV3Stage(ctx, s2.Stage.StageID))

	_, err = eng.CreateV3Group(ctx, v3tBaseInput("G-V3-DEL", []dag.V3TaskSpec{{TaskID: "DT1"}}))
	v3tMustNoErr(t, err)
	v3tMustNoErr(t, eng.DeleteV3StagedGroup(ctx, "G-V3-DEL"))
	if _, err := eng.GetV3GroupSnapshot(ctx, "G-V3-DEL"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("expected group deleted, got %v", err)
	}

	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-FB2", []dag.V3TaskSpec{{TaskID: "F1"}}))
	v3tMustNoErr(t, err)
	sid1 := snap.Stages[0].StageID
	v3tRunWaveToVerifying(ctx, t, eng, "G-V3-FB2", "F1")
	_, err = store.DB().Exec("UPDATE stages SET status = 'done' WHERE stage_id = ?", sid1)
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE groups SET status = 'active' WHERE group_id = ?", "G-V3-FB2")
	v3tMustNoErr(t, err)
	s2new, err := eng.AddV3Stage(ctx, "G-V3-FB2", dag.V3StageSpec{Title: "S2", DocsOnly: true, Tasks: []dag.V3TaskSpec{{TaskID: "F2"}}})
	v3tMustNoErr(t, err)
	gSnap, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-FB2")
	if gSnap.Group.Status != model.GroupActive {
		t.Fatalf("expected group active while S2 staged")
	}
	v3tMustNoErr(t, eng.DeleteV3Stage(ctx, s2new.Stage.StageID))
	gSnap2, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-FB2")
	if gSnap2.Group.Status != model.GroupReadyToMerge {
		t.Fatalf("expected group auto fallback to ready_to_merge after deleting staged stage, got %s", gSnap2.Group.Status)
	}
	_, err = eng.AddV3Stage(ctx, "G-V3-FB2", dag.V3StageSpec{Title: "S3", DocsOnly: true, Tasks: []dag.V3TaskSpec{{TaskID: "F3"}}})
	v3tMustNoErr(t, err)
	gSnap3, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-FB2")
	if gSnap3.Group.Status != model.GroupActive {
		t.Fatalf("expected ready_to_merge -> active on add-stage, got %s", gSnap3.Group.Status)
	}
	if err := eng.DeleteV3Stage(ctx, sid1); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("done stage must not be deleted, got %v", err)
	}
	if err := eng.DeleteV3StagedGroup(ctx, "G-V3-FB2"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("active group must not be deleted via delete-group, got %v", err)
	}
}

func TestV3PureArchitectWaveAndAbortReassign(t *testing.T) {
	ctx, store, eng := v3tEnv(t)
	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-ARCH", []dag.V3TaskSpec{
		{TaskID: "AT1", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1},
		{TaskID: "ET1", AssigneeRole: model.AssigneeRoleExecutor, Wave: 2},
	}))
	v3tMustNoErr(t, err)
	sid := snap.Stages[0].StageID
	_, err = eng.StartV3Stage(ctx, sid)
	v3tMustNoErr(t, err)

	beg, err := eng.ArchitectBeginTask(ctx, "AT1", "sess-arch-1")
	v3tMustNoErr(t, err)
	if beg.Task.Status != model.StatusInProgress || beg.Lease.LeaseEpoch != 1 {
		t.Fatalf("unexpected begin result: %+v", beg.Task)
	}
	if _, err := store.ValidateApprovalCredential(ctx, beg.Credential.CredentialID, "sess-arch-1", beg.Lease.LeaseEpoch); err != nil {
		t.Fatalf("plan_approval credential should validate: %v", err)
	}
	if _, err := store.ValidateApprovalCredential(ctx, beg.Credential.CredentialID, "sess-other", beg.Lease.LeaseEpoch); err == nil {
		t.Fatalf("expected session mismatch rejection")
	}
	if _, err := store.ValidateApprovalCredential(ctx, beg.Credential.CredentialID, "sess-arch-1", beg.Lease.LeaseEpoch+1); err == nil {
		t.Fatalf("expected lease_epoch mismatch rejection")
	}

	wAfterAbort, err := eng.ArchitectAbortAndReassign(ctx, "AT1", "exec-b")
	v3tMustNoErr(t, err)
	if wAfterAbort.WaveRole != model.WaveRoleExecutor || wAfterAbort.WaveExecutor != "exec-b" || wAfterAbort.Status != model.WaveStaged {
		t.Fatalf("unexpected wave after abort: %+v", wAfterAbort)
	}
	if _, err := store.ValidateApprovalCredential(ctx, beg.Credential.CredentialID, "sess-arch-1", beg.Lease.LeaseEpoch); err == nil {
		t.Fatalf("expected architect credential revoked after abort")
	}
	gSnap, err := eng.GetV3GroupSnapshot(ctx, "G-V3-ARCH")
	v3tMustNoErr(t, err)
	at1 := v3tTask(gSnap, "AT1")
	if at1.AssigneeRole != model.AssigneeRoleExecutor || at1.TargetExecutor != "exec-b" || at1.Status != model.StatusStaged || at1.ApprovalID != "" {
		t.Fatalf("expected AT1 reset as unapproved executor task, got %+v", at1)
	}
	stSnap, err := eng.StartV3Stage(ctx, sid)
	v3tMustNoErr(t, err)
	if v3tWaveByNum(t, stSnap.Waves, 1).Status != model.WaveActive {
		t.Fatalf("reassigned wave should be activated after start-stage")
	}
	if _, err := eng.StartV3Execution(ctx, "AT1"); err == nil {
		t.Fatalf("reassigned task must NOT bypass Gate 1 directly to start-execution")
	}
	if _, err := eng.SubmitV3Plan(ctx, "AT1", model.PlanSubmission{Files: []string{"a.go"}, Commands: []string{"go test ./..."}}); err != nil {
		t.Fatalf("reassigned task submit plan failed: %v", err)
	}
	if _, err := eng.ApproveV3PlanBatch(ctx, wAfterAbort.WaveID, nil); err != nil {
		t.Fatalf("reassigned task batch approve failed: %v", err)
	}
	if _, err := eng.StartV3Execution(ctx, "AT1", "sess-exec-at1"); err != nil {
		t.Fatalf("reassigned task start after Gate 1 failed: %v", err)
	}

	snap2, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-ARCH2", []dag.V3TaskSpec{
		{TaskID: "AA1", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1},
		{TaskID: "AA2", AssigneeRole: model.AssigneeRoleArchitect, Wave: 2},
	}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snap2.Stages[0].StageID)
	v3tMustNoErr(t, err)
	if _, err := eng.ArchitectBeginTask(ctx, "AA2", "sess-arch-too-early"); err == nil {
		t.Fatalf("wave2 architect task must be blocked before wave1 done")
	}
	_, err = eng.ArchitectBeginTask(ctx, "AA1", "sess-arch-aa1")
	v3tMustNoErr(t, err)
	_, err = eng.ArchitectFinishTask(ctx, "AA1", "完成首个架构师任务", "sha-aa1", "sha-group-after-aa1")
	v3tMustNoErr(t, err)
	g2Snap, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-ARCH2")
	if v3tTask(g2Snap, "AA1").Status != model.StatusDone || v3tTask(g2Snap, "AA2").Status != model.StatusReady {
		t.Fatalf("expected AA1 done and AA2 unlocked ready, got %s %s", v3tTask(g2Snap, "AA1").Status, v3tTask(g2Snap, "AA2").Status)
	}
	_, err = eng.ArchitectBeginTask(ctx, "AA2", "sess-arch-aa2")
	v3tMustNoErr(t, err)
	_, err = eng.ArchitectFinishTask(ctx, "AA2", "完成第二个", "sha-aa2")
	v3tMustNoErr(t, err)
	g2End, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-ARCH2")
	if g2End.Stages[0].Status != model.StageVerifying {
		t.Fatalf("expected stage verifying after all architect waves done, got %s", g2End.Stages[0].Status)
	}
}

func TestV3ExecutorGate1OverlapBatchAndWaveMerge(t *testing.T) {
	ctx, store, eng := v3tEnv(t)
	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-EXEC", []dag.V3TaskSpec{
		{TaskID: "T1", Wave: 1},
		{TaskID: "T2", Wave: 1},
	}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snap.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wid := v3tWaveByNum(t, snap.Waves, 1).WaveID

	for _, badFiles := range [][]string{{"../escape.go"}, {".git/config"}, {".env.local"}, {"/abs/path.go"}, {".worktrees/x/f.go"}} {
		if _, err := eng.SubmitV3Plan(ctx, "T1", model.PlanSubmission{Files: badFiles, Commands: []string{"go test"}}); !errors.Is(err, model.ErrInvalidTransition) {
			t.Fatalf("expected forbidden path %v rejected, got %v", badFiles, err)
		}
	}
	if _, err := eng.SubmitV3Plan(ctx, "T1", model.PlanSubmission{Files: []string{"a.go"}, Commands: nil}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected empty commands rejected, got %v", err)
	}

	p1, err := eng.SubmitV3Plan(ctx, "T1", model.PlanSubmission{Files: []string{"shared.go", "a.go"}, Commands: []string{"go test ./..."}})
	v3tMustNoErr(t, err)
	if p1.WaveReady {
		t.Fatalf("wave should not be ready before T2 submits")
	}
	p2, err := eng.SubmitV3Plan(ctx, "T2", model.PlanSubmission{Files: []string{"shared.go", "b.go"}, Commands: []string{"go test ./..."}})
	v3tMustNoErr(t, err)
	if !p2.WaveReady || len(p2.Overlaps) != 1 || p2.Overlaps[0].File != "shared.go" || len(p2.Overlaps[0].TaskIDs) != 1 || p2.Overlaps[0].TaskIDs[0] != "T1" {
		t.Fatalf("expected overlap warning on shared.go with T1, got %+v", p2)
	}

	if _, err := eng.StartV3Execution(ctx, "T1"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected start-execution before approve rejected, got %v", err)
	}
	batch, err := eng.ApproveV3PlanBatch(ctx, wid, []string{"T1"})
	v3tMustNoErr(t, err)
	if batch.ApprovedTasks[0].Status != model.StatusApproved || batch.Credentials["T1"] == "" {
		t.Fatalf("unexpected batch approve: %+v", batch)
	}
	if _, err := eng.StartV3Execution(ctx, "T2"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("unapproved T2 must not start execution")
	}
	// 凭据绑定的 epoch 与任务当前 lease_epoch 一致，可直接通过 G2 Store 校验。
	if _, err := store.ValidateApprovalCredential(ctx, batch.Credentials["T1"], batch.ApprovedTasks[0].SessionID, batch.ApprovedTasks[0].LeaseEpoch); err != nil {
		t.Fatalf("batch issued plan_approval credential invalid: %v", err)
	}

	batch2, err := eng.ApproveV3PlanBatch(ctx, wid, nil, "sess-batch")
	v3tMustNoErr(t, err)
	if len(batch2.ApprovedTasks) != 1 || batch2.ApprovedTasks[0].TaskID != "T2" {
		t.Fatalf("batch nil should approve remaining pending_approval tasks only, got %+v", batch2)
	}
	st1, err := eng.StartV3Execution(ctx, "T1", "sess-exec-1")
	v3tMustNoErr(t, err)
	if st1.Task.Status != model.StatusInProgress || st1.Lease.SessionID != "sess-exec-1" {
		t.Fatalf("unexpected start result: %+v", st1)
	}
	st2, err := eng.StartV3Execution(ctx, "T2", "sess-exec-2")
	v3tMustNoErr(t, err)
	if _, err := store.ValidateApprovalCredential(ctx, st2.Task.ApprovalID, "sess-exec-2", st2.Lease.LeaseEpoch); err != nil {
		t.Fatalf("start credential not bound to actual session: %v", err)
	}
	t1v, err := eng.SubmitV3Verify(ctx, "T1", "sha-t1-verified")
	v3tMustNoErr(t, err)
	if t1v.Status != model.StatusAwaitingWaveMerge || t1v.VerifiedTaskHeadSHA != "sha-t1-verified" {
		t.Fatalf("expected T1 awaiting_wave_merge, got %+v", t1v)
	}
	wSnap, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-EXEC")
	if v3tWaveByNum(t, wSnap.Waves, 1).Status != model.WaveActive {
		t.Fatalf("wave should stay active until all tasks verified")
	}
	_, err = eng.SubmitV3Verify(ctx, "T2", "sha-t2-verified")
	v3tMustNoErr(t, err)
	wSnap, _ = eng.GetV3GroupSnapshot(ctx, "G-V3-EXEC")
	if v3tWaveByNum(t, wSnap.Waves, 1).Status != model.WaveMerging {
		t.Fatalf("expected wave merging after all verified, got %s", v3tWaveByNum(t, wSnap.Waves, 1).Status)
	}
	wRev, err := eng.MarkV3WaveMergedForReview(ctx, wid, "sha-wave-commit")
	v3tMustNoErr(t, err)
	if wRev.Status != model.WavePendingReview || wRev.WaveCommitSHA != "sha-wave-commit" {
		t.Fatalf("expected pending_review with wave commit, got %+v", wRev)
	}
	wDone, err := eng.ApproveV3Wave(ctx, wid, "sha-group-head")
	v3tMustNoErr(t, err)
	if wDone.Status != model.WaveDone {
		t.Fatalf("expected wave done, got %s", wDone.Status)
	}
	gEnd, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-EXEC")
	if v3tTask(gEnd, "T1").Status != model.StatusDone || v3tTask(gEnd, "T2").Status != model.StatusDone || gEnd.Stages[0].Status != model.StageVerifying {
		t.Fatalf("expected tasks done and stage verifying after approve-wave, got %+v", gEnd.Stages[0].Status)
	}
	evs := v3tEventsMonotonic(t, store, "G-V3-EXEC")
	for _, wantEv := range []string{"plan_batch_ready", "plan_batch_approved", "wave_ready_for_review", "wave_approved", "stage_verifying"} {
		if !v3tHasEvent(evs, wantEv) {
			t.Fatalf("missing group event %s", wantEv)
		}
	}
}

func TestV3WaveConflictTwoStrikesEscalationAndRetry(t *testing.T) {
	ctx, store, eng := v3tEnv(t)
	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-CF", []dag.V3TaskSpec{{TaskID: "C1", Wave: 1}, {TaskID: "C2", Wave: 1}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snap.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wid := v3tWaveByNum(t, snap.Waves, 1).WaveID
	for _, tid := range []string{"C1", "C2"} {
		_, err = eng.SubmitV3Plan(ctx, tid, model.PlanSubmission{Files: []string{tid + ".go"}, Commands: []string{"go test"}})
		v3tMustNoErr(t, err)
	}
	_, err = eng.ApproveV3PlanBatch(ctx, wid, nil)
	v3tMustNoErr(t, err)
	for _, tid := range []string{"C1", "C2"} {
		_, err = eng.StartV3Execution(ctx, tid, "sess-"+tid)
		v3tMustNoErr(t, err)
		_, err = eng.SubmitV3Verify(ctx, tid, "sha-"+tid)
		v3tMustNoErr(t, err)
	}
	c1, err := eng.MarkV3WaveConflict(ctx, wid, "sess-conflict-c1")
	v3tMustNoErr(t, err)
	if c1.Escalated || c1.Wave.Status != model.WaveConflictResolving || c1.ConflictApprovalID == "" {
		t.Fatalf("expected first conflict to conflict_resolving with credential, got %+v", c1)
	}
	if _, err := store.ValidateApprovalCredential(ctx, c1.ConflictApprovalID, "sess-conflict-c1", c1.Credential.LeaseEpoch); err != nil {
		t.Fatalf("wave_conflict credential invalid: %v", err)
	}
	c2, err := eng.MarkV3WaveConflict(ctx, wid, "sess-conflict-c2")
	v3tMustNoErr(t, err)
	if !c2.Escalated || c2.Wave.Status != model.WaveBlockedException || c2.ConflictApprovalID != "" {
		t.Fatalf("expected 2nd conflict to blocked_exception without new credential, got %+v", c2)
	}
	if c2.Wave.BlockedReason != "wave_merge_escalated" {
		t.Fatalf("expected blocked_reason wave_merge_escalated, got %s", c2.Wave.BlockedReason)
	}
	if !v3tHasEvent(v3tEventsMonotonic(t, store, "G-V3-CF"), "wave_merge_escalated") {
		t.Fatalf("missing wave_merge_escalated event")
	}

	retryRes, err := eng.ResolveV3Escalation(ctx, wid, dag.V3ResolveEscalationInput{Action: "retry", SessionID: "sess-conflict-retry"})
	v3tMustNoErr(t, err)
	if retryRes.Wave.Status != model.WaveConflictResolving || retryRes.Wave.ConflictAttempts != 0 || retryRes.ConflictApprovalID == "" || retryRes.ConflictApprovalID == c1.ConflictApprovalID {
		t.Fatalf("unexpected conflict retry result: %+v", retryRes)
	}
	wRev, err := eng.MarkV3WaveMergedForReview(ctx, wid, "sha-wave-after-conflict")
	v3tMustNoErr(t, err)
	if wRev.Status != model.WavePendingReview {
		t.Fatalf("expected pending_review after conflict resolved, got %s", wRev.Status)
	}
}

func TestV3RequestReworkResignScopeAndLimit(t *testing.T) {
	ctx, store, eng := v3tEnv(t)
	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-RW", []dag.V3TaskSpec{{TaskID: "R1", Wave: 1}, {TaskID: "R2", Wave: 1}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snap.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wid := v3tWaveByNum(t, snap.Waves, 1).WaveID
	for _, tid := range []string{"R1", "R2"} {
		_, err = eng.SubmitV3Plan(ctx, tid, model.PlanSubmission{Files: []string{strings.ToLower(tid) + ".go"}, Commands: []string{"go test"}})
		v3tMustNoErr(t, err)
		_, err = eng.ApproveV3PlanBatch(ctx, wid, []string{tid})
		v3tMustNoErr(t, err)
		_, err = eng.StartV3Execution(ctx, tid, "sess-"+tid)
		v3tMustNoErr(t, err)
		_, err = eng.SubmitV3Verify(ctx, tid, "sha-v1-"+tid)
		v3tMustNoErr(t, err)
	}
	_, err = eng.MarkV3WaveMergedForReview(ctx, wid, "sha-wave-rw")
	v3tMustNoErr(t, err)

	preSnap, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-RW")
	oldCred := v3tTask(preSnap, "R1").ApprovalID
	rw1, err := eng.RequestV3Rework(ctx, "R1", dag.V3ReworkInput{Reason: "修一个边界条件", SessionID: "sess-R1-rw"})
	v3tMustNoErr(t, err)
	if rw1.Task.Status != model.StatusRework || rw1.Task.ReworkCount != 1 || rw1.NewApprovalID == "" || rw1.NewApprovalID == oldCred {
		t.Fatalf("unexpected scope-unchanged rework result: %+v", rw1)
	}
	if rw1.Wave.Status != model.WaveActive || rw1.Wave.WaveCommitSHA != "" {
		t.Fatalf("expected wave back to active with cleared commit, got %+v", rw1.Wave)
	}
	// 同 Wave 其余未终态任务保持在 awaiting_wave_merge。
	midSnap, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-RW")
	if v3tTask(midSnap, "R2").Status != model.StatusAwaitingWaveMerge {
		t.Fatalf("expected R2 stays awaiting_wave_merge")
	}
	if _, err := store.ValidateApprovalCredential(ctx, oldCred, rw1.Task.SessionID, rw1.Credential.LeaseEpoch); err == nil {
		t.Fatalf("old approval_id must be revoked after rework re-sign")
	}
	if _, err := store.ValidateApprovalCredential(ctx, rw1.NewApprovalID, "sess-R1-rw", rw1.Credential.LeaseEpoch); err != nil {
		t.Fatalf("new rework credential invalid: %v", err)
	}
	started, err := eng.StartV3Execution(ctx, "R1", "sess-R1-rw")
	v3tMustNoErr(t, err)
	if started.Task.Status != model.StatusInProgress || started.Task.ApprovalID != rw1.NewApprovalID {
		t.Fatalf("expected rework->in_progress with re-signed credential, got %+v", started.Task)
	}
	_, err = eng.SubmitV3Verify(ctx, "R1", "sha-v2-R1")
	v3tMustNoErr(t, err)

	// 扩范围返工：回 planning 且清空授权，必须重走完整 Gate 1。
	rw2, err := eng.RequestV3Rework(ctx, "R1", dag.V3ReworkInput{Reason: "需要改额外模块", ProposedFiles: []string{"r1.go", "extra.go"}})
	v3tMustNoErr(t, err)
	if !rw2.ScopeExpanded || rw2.Task.Status != model.StatusPlanning || rw2.Task.ApprovalID != "" || rw2.Task.ApprovedScopeJSON != "" {
		t.Fatalf("expected scope-expanded rework to planning without approval, got %+v", rw2)
	}
	if _, err := eng.StartV3Execution(ctx, "R1"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expanded rework must not start before Gate 1")
	}
	_, err = eng.SubmitV3Plan(ctx, "R1", model.PlanSubmission{Files: []string{"r1.go", "extra.go"}, Commands: []string{"go test"}})
	v3tMustNoErr(t, err)
	_, err = eng.ApproveV3PlanBatch(ctx, wid, nil)
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Execution(ctx, "R1", "sess-R1-exp")
	v3tMustNoErr(t, err)
	_, err = eng.SubmitV3Verify(ctx, "R1", "sha-v3-R1")
	v3tMustNoErr(t, err)

	// 边界精确验证：另建一个 max_reworks=3 的任务，前 3 次返工成功，第 4 次超限转 escalated。
	snapLim, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-RWLIM", []dag.V3TaskSpec{{TaskID: "L1", Wave: 1, MaxReworks: 3}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapLim.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wLim := v3tWaveByNum(t, snapLim.Waves, 1).WaveID
	for i := 0; i < 3; i++ {
		_, err = eng.SubmitV3Plan(ctx, "L1", model.PlanSubmission{Files: []string{"l1.go"}, Commands: []string{"go test"}})
		v3tMustNoErr(t, err)
		_, err = eng.ApproveV3PlanBatch(ctx, wLim, nil)
		v3tMustNoErr(t, err)
		_, err = eng.StartV3Execution(ctx, "L1")
		v3tMustNoErr(t, err)
		_, err = eng.SubmitV3Verify(ctx, "L1", "sha-l1")
		v3tMustNoErr(t, err)
		r, err := eng.RequestV3Rework(ctx, "L1", dag.V3ReworkInput{Reason: "未达要求"})
		v3tMustNoErr(t, err)
		if r.Escalated {
			t.Fatalf("rework %d must not exceed limit 3 yet", i+1)
		}
	}
	rwOver, err := eng.RequestV3Rework(ctx, "L1", dag.V3ReworkInput{Reason: "第 4 次超限"})
	v3tMustNoErr(t, err)
	if !rwOver.Escalated || rwOver.Task.Status != model.StatusEscalated || rwOver.Wave.Status != model.WaveBlockedException || rwOver.Wave.BlockedReason != "task_escalated" {
		t.Fatalf("expected 4th rework to exceed limit and escalate, got %+v", rwOver)
	}
	if !v3tHasEvent(v3tEventsMonotonic(t, store, "G-V3-RWLIM"), "wave_exception") {
		t.Fatalf("expected wave_exception event")
	}
}

func TestV3ResolveEscalationTaskRetryTakeoverSkipMatrix(t *testing.T) {
	ctx, store, eng := v3tEnv(t)

	// 1) retry：escalated 任务回 ready，Wave 回 active。
	snapRT, err := eng.CreateV3Group(ctx, v3tBaseInput("G-ESC-RT", []dag.V3TaskSpec{{TaskID: "RT1", Wave: 1}, {TaskID: "RT2", Wave: 1}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapRT.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wRT := v3tWaveByNum(t, snapRT.Waves, 1).WaveID
	_, err = store.DB().Exec("UPDATE tasks SET status = 'escalated', escalation_reason = 'boom' WHERE task_id = 'RT1'")
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE waves SET status = 'blocked_exception', blocked_reason = 'task_escalated' WHERE wave_id = ?", wRT)
	v3tMustNoErr(t, err)
	rtRes, err := eng.ResolveV3Escalation(ctx, wRT, dag.V3ResolveEscalationInput{Action: "retry", TaskID: "RT1"})
	v3tMustNoErr(t, err)
	if rtRes.Wave.Status != model.WaveActive {
		t.Fatalf("expected wave active after retry, got %s", rtRes.Wave.Status)
	}
	gRT, _ := eng.GetV3GroupSnapshot(ctx, "G-ESC-RT")
	if v3tTask(gRT, "RT1").Status != model.StatusReady {
		t.Fatalf("expected retried task ready, got %s", v3tTask(gRT, "RT1").Status)
	}

	// 2) takeover 有剩余任务 + 后续 Wave 编号顺移。
	snapTK, err := eng.CreateV3Group(ctx, v3tBaseInput("G-ESC-TK", []dag.V3TaskSpec{
		{TaskID: "TK1", Wave: 1}, {TaskID: "TK2", Wave: 1}, {TaskID: "TK3", Wave: 2},
	}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapTK.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wTK := v3tWaveByNum(t, snapTK.Waves, 1).WaveID
	_, err = store.DB().Exec("UPDATE tasks SET status = 'escalated' WHERE task_id = 'TK1'")
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE waves SET status = 'blocked_exception', blocked_reason = 'task_escalated' WHERE wave_id = ?", wTK)
	v3tMustNoErr(t, err)
	tkRes, err := eng.ResolveV3Escalation(ctx, wTK, dag.V3ResolveEscalationInput{Action: "takeover", TaskID: "TK1", Reason: "执行器反复失败，架构师接管"})
	v3tMustNoErr(t, err)
	gTk, err := eng.GetV3GroupSnapshot(ctx, "G-ESC-TK")
	v3tMustNoErr(t, err)
	if v3tWaveByNum(t, gTk.Waves, 1).Status != model.WaveActive {
		t.Fatalf("expected original wave active for remaining tasks")
	}
	tw := v3tWaveByNum(t, gTk.Waves, 2)
	if tw.WaveRole != model.WaveRoleArchitect || tw.WaveID != tkRes.TakeoverWaveID {
		t.Fatalf("expected takeover pure architect wave at number 2, got %+v", tw)
	}
	origNext := v3tWaveByNum(t, gTk.Waves, 3)
	if origNext.WaveNumber != 3 || origNext.WaveID == tkRes.TakeoverWaveID {
		t.Fatalf("expected original wave 2 shifted to number 3, got %+v", origNext)
	}
	if v3tTask(gTk, "TK1").Status != model.StatusCancelled || v3tTask(gTk, "TK3").WaveNumber != 3 {
		t.Fatalf("expected TK1 cancelled and TK3 moved to wave_number 3")
	}
	if v3tTask(gTk, "TK3").Status != model.StatusBlocked {
		t.Fatalf("takeover wave not done yet, downstream wave3 task must remain blocked, got %s", v3tTask(gTk, "TK3").Status)
	}

	// 3) takeover 无剩余任务：原 Wave 直接 done，新插入接管 Wave 立刻解锁。
	snapTK2, err := eng.CreateV3Group(ctx, v3tBaseInput("G-ESC-TK2", []dag.V3TaskSpec{{TaskID: "TKO1", Wave: 1}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapTK2.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wTK2 := v3tWaveByNum(t, snapTK2.Waves, 1).WaveID
	_, err = store.DB().Exec("UPDATE tasks SET status = 'escalated' WHERE task_id = 'TKO1'")
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE waves SET status = 'blocked_exception', blocked_reason = 'task_escalated' WHERE wave_id = ?", wTK2)
	v3tMustNoErr(t, err)
	tk2Res, err := eng.ResolveV3Escalation(ctx, wTK2, dag.V3ResolveEscalationInput{Action: "takeover", TaskID: "TKO1"})
	v3tMustNoErr(t, err)
	gTK2, _ := eng.GetV3GroupSnapshot(ctx, "G-ESC-TK2")
	if v3tWaveByNum(t, gTK2.Waves, 1).Status != model.WaveDone {
		t.Fatalf("expected empty original wave done after takeover, got %s", v3tWaveByNum(t, gTK2.Waves, 1).Status)
	}
	if v3tTask(gTK2, tk2Res.TakeoverTaskID).Status != model.StatusReady {
		t.Fatalf("expected takeover architect task unlocked ready, got %s", v3tTask(gTK2, tk2Res.TakeoverTaskID).Status)
	}

	// 4) skip：取消故障任务，显式取消下游依赖未启动任务，以 wave_base 顺序重合其余 verified_task_head_sha。
	snapSK, err := eng.CreateV3Group(ctx, v3tBaseInput("G-ESC-SK", []dag.V3TaskSpec{
		{TaskID: "SK1", Wave: 1}, {TaskID: "SK2", Wave: 1}, {TaskID: "SKDOWN", Wave: 2, DependsOn: []string{"SK1"}},
	}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapSK.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wSK := v3tWaveByNum(t, snapSK.Waves, 1).WaveID
	_, err = store.DB().Exec("UPDATE tasks SET status = 'awaiting_wave_merge', verified_task_head_sha = 'sha-good-sk2' WHERE task_id = 'SK2'")
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE tasks SET status = 'escalated', verified_task_head_sha = '' WHERE task_id = 'SK1'")
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE waves SET status = 'blocked_exception', blocked_reason = 'task_escalated' WHERE wave_id = ?", wSK)
	v3tMustNoErr(t, err)
	skRes, err := eng.ResolveV3Escalation(ctx, wSK, dag.V3ResolveEscalationInput{Action: "skip", TaskID: "SK1"})
	v3tMustNoErr(t, err)
	if skRes.Wave.Status != model.WaveActive || len(skRes.RemainingCommits) != 1 || skRes.RemainingCommits[0].VerifiedHeadSHA != "sha-good-sk2" {
		t.Fatalf("expected skip with remaining commits and active wave, got %+v", skRes)
	}
	if len(skRes.DownstreamCancelledIDs) != 1 || skRes.DownstreamCancelledIDs[0] != "SKDOWN" {
		t.Fatalf("expected downstream dependency explicitly cancelled, got %+v", skRes.DownstreamCancelledIDs)
	}
	_, err = eng.MarkV3WaveMergedForReview(ctx, wSK, "sha-wave-after-skip")
	v3tMustNoErr(t, err)
	_, err = eng.ApproveV3Wave(ctx, wSK, "sha-group-after-skip")
	v3tMustNoErr(t, err)
	gSk, _ := eng.GetV3GroupSnapshot(ctx, "G-ESC-SK")
	if v3tTask(gSk, "SK1").Status != model.StatusCancelled || v3tTask(gSk, "SK2").Status != model.StatusDone {
		t.Fatalf("expected skipped task cancelled and remaining task done, got %s %s", v3tTask(gSk, "SK1").Status, v3tTask(gSk, "SK2").Status)
	}

	// 5) skip 空 Wave（无剩余未取消任务）→ 原 Wave 直接 done 并推进下一 Wave。
	snapSKE, err := eng.CreateV3Group(ctx, v3tBaseInput("G-ESC-SKE", []dag.V3TaskSpec{{TaskID: "E1", Wave: 1}, {TaskID: "E2", Wave: 2}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapSKE.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wSKE := v3tWaveByNum(t, snapSKE.Waves, 1).WaveID
	_, err = store.DB().Exec("UPDATE tasks SET status = 'escalated' WHERE task_id = 'E1'")
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE waves SET status = 'blocked_exception', blocked_reason = 'task_escalated' WHERE wave_id = ?", wSKE)
	v3tMustNoErr(t, err)
	skEmptyRes, err := eng.ResolveV3Escalation(ctx, wSKE, dag.V3ResolveEscalationInput{Action: "skip", TaskID: "E1"})
	v3tMustNoErr(t, err)
	if skEmptyRes.Wave.Status != model.WaveDone {
		t.Fatalf("expected empty wave done after skip, got %s", skEmptyRes.Wave.Status)
	}
	gSKE, _ := eng.GetV3GroupSnapshot(ctx, "G-ESC-SKE")
	if v3tWaveByNum(t, gSKE.Waves, 2).Status != model.WaveActive || v3tTask(gSKE, "E2").Status != model.StatusReady {
		t.Fatalf("expected next wave unlocked after skip empty wave, got %+v", gSKE)
	}
}

func TestV3ReassignExecutorInterruptAndManualHold(t *testing.T) {
	ctx, store, eng := v3tEnv(t)

	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-HOLD", []dag.V3TaskSpec{{TaskID: "H1", Wave: 1}, {TaskID: "H2", Wave: 1}}))
	v3tMustNoErr(t, err)
	heldStaged, err := eng.HoldV3Task(ctx, "H1", "等人工确认配置")
	v3tMustNoErr(t, err)
	if heldStaged.Status != model.StatusManualHold || !heldStaged.ManualHold {
		t.Fatalf("expected staged -> manual_hold, got %+v", heldStaged)
	}
	relStaged, err := eng.ReleaseV3Task(ctx, "H1")
	v3tMustNoErr(t, err)
	if relStaged.Status != model.StatusStaged || relStaged.ManualHold {
		t.Fatalf("expected release back to staged, got %+v", relStaged)
	}
	_, err = eng.StartV3Stage(ctx, snap.Stages[0].StageID)
	v3tMustNoErr(t, err)
	_, err = eng.HoldV3Task(ctx, "H1", "hold ready")
	v3tMustNoErr(t, err)
	relReady, err := eng.ReleaseV3Task(ctx, "H1")
	v3tMustNoErr(t, err)
	if relReady.Status != model.StatusReady {
		t.Fatalf("expected release back to ready, got %s", relReady.Status)
	}
	for _, tid := range []string{"H1", "H2"} {
		_, err = eng.SubmitV3Plan(ctx, tid, model.PlanSubmission{Files: []string{strings.ToLower(tid) + ".go"}, Commands: []string{"go test"}})
		v3tMustNoErr(t, err)
	}
	wid := v3tWaveByNum(t, snap.Waves, 1).WaveID
	_, err = eng.ApproveV3PlanBatch(ctx, wid, nil)
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Execution(ctx, "H1", "sess-h1")
	v3tMustNoErr(t, err)
	if _, err := eng.HoldV3Task(ctx, "H1", "in_progress 不可挂起"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected hold on in_progress rejected, got %v", err)
	}
	intr, err := eng.SendV3Interrupt(ctx, "H1", "立刻停止修改 Makefile")
	v3tMustNoErr(t, err)
	if intr.Status != model.StatusInProgress || intr.ManualHold {
		t.Fatalf("send --interrupt must keep in_progress and manual_hold=false, got %+v", intr)
	}
	if !v3tHasEvent(v3tEventsMonotonic(t, store, "G-V3-HOLD"), "session_interrupted") {
		t.Fatalf("expected session_interrupted persistent event")
	}

	_, err = eng.StartV3Execution(ctx, "H2", "sess-h2")
	v3tMustNoErr(t, err)
	_, err = eng.SubmitV3Verify(ctx, "H2", "sha-h2-verified")
	v3tMustNoErr(t, err)
	wRe, err := eng.ReassignV3WaveExecutor(ctx, wid, "exec-new", true)
	v3tMustNoErr(t, err)
	if wRe.WaveExecutor != "exec-new" {
		t.Fatalf("expected wave_executor updated to exec-new, got %s", wRe.WaveExecutor)
	}
	gRe, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-HOLD")
	if gRe.Group.DefaultExecutor != "exec-new" {
		t.Fatalf("expected group default_executor updated, got %s", gRe.Group.DefaultExecutor)
	}
	h1 := v3tTask(gRe, "H1")
	h2 := v3tTask(gRe, "H2")
	if h1.TargetExecutor != "exec-new" || h1.Status != model.StatusReady || h1.ApprovalID != "" {
		t.Fatalf("expected unfinished H1 migrated to new executor and reset, got %+v", h1)
	}
	if h2.TargetExecutor != "exec-new" || h2.Status != model.StatusAwaitingWaveMerge || h2.VerifiedTaskHeadSHA != "sha-h2-verified" {
		t.Fatalf("expected H2 verified commit preserved and target updated, got %+v", h2)
	}
	if _, err := eng.ReassignV3WaveExecutor(ctx, wid, "exec-new"); err != nil {
		t.Fatalf("same executor reassign should be idempotent no-op: %v", err)
	}
}

func TestV3TerminalIrreversibleGuards(t *testing.T) {
	ctx, store, eng := v3tEnv(t)

	for _, term := range []string{"merged", "abandoned", "done"} {
		gid := "G-V3-TG-" + term
		snap, err := eng.CreateV3Group(ctx, v3tBaseInput(gid, []dag.V3TaskSpec{{TaskID: gid + "-T1"}}))
		v3tMustNoErr(t, err)
		sid := snap.Stages[0].StageID
		tid := gid + "-T1"
		_, err = store.DB().Exec("UPDATE groups SET status = ? WHERE group_id = ?", term, gid)
		v3tMustNoErr(t, err)
		v3tMustInvalid(t, func() error {
			_, err := eng.AddV3Stage(ctx, gid, dag.V3StageSpec{DocsOnly: true, Tasks: []dag.V3TaskSpec{{TaskID: gid + "-S2"}}})
			return err
		}())
		v3tMustInvalid(t, eng.DeleteV3Stage(ctx, sid))
		v3tMustInvalid(t, eng.DeleteV3StagedGroup(ctx, gid))
		v3tMustInvalid(t, func() error { _, err := eng.StartV3Stage(ctx, sid); return err }())
		v3tMustInvalid(t, func() error { _, err := eng.AppendV3Wave(ctx, sid, []dag.V3TaskSpec{{TaskID: gid + "-X"}}); return err }())
		v3tMustInvalid(t, func() error { _, err := eng.HoldV3Task(ctx, tid, "x"); return err }())
		v3tMustInvalid(t, func() error { _, err := eng.SendV3Interrupt(ctx, tid, "x"); return err }())
		v3tMustInvalid(t, func() error {
			_, err := eng.SubmitV3Plan(ctx, tid, model.PlanSubmission{Files: []string{"a.go"}, Commands: []string{"go test"}})
			return err
		}())
	}

	snap, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-TEND", []dag.V3TaskSpec{
		{TaskID: "AD1", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1},
	}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snap.Stages[0].StageID)
	v3tMustNoErr(t, err)
	_, err = eng.ArchitectBeginTask(ctx, "AD1", "sess-ad1")
	v3tMustNoErr(t, err)
	_, err = eng.ArchitectFinishTask(ctx, "AD1", "done", "sha-ad1")
	v3tMustNoErr(t, err)
	v3tMustInvalid(t, func() error { _, err := eng.ArchitectAbortAndReassign(ctx, "AD1", "exec-x"); return err }())
	v3tMustInvalid(t, func() error { _, err := eng.RequestV3Rework(ctx, "AD1", dag.V3ReworkInput{Reason: "x"}); return err }())
	v3tMustInvalid(t, func() error { _, err := eng.HoldV3Task(ctx, "AD1", "x"); return err }())
	_, err = store.DB().Exec("UPDATE stages SET status = 'done' WHERE stage_id = ?", snap.Stages[0].StageID)
	v3tMustNoErr(t, err)
	v3tMustInvalid(t, func() error { _, err := eng.StartV3Stage(ctx, snap.Stages[0].StageID); return err }())
	v3tMustInvalid(t, func() error {
		_, err := eng.AppendV3Wave(ctx, snap.Stages[0].StageID, []dag.V3TaskSpec{{TaskID: "NOPE"}})
		return err
	}())

	snapW, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-TW", []dag.V3TaskSpec{{TaskID: "W1", Wave: 1}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapW.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wid := v3tWaveByNum(t, snapW.Waves, 1).WaveID
	_, err = eng.SubmitV3Plan(ctx, "W1", model.PlanSubmission{Files: []string{"w.go"}, Commands: []string{"go test"}})
	v3tMustNoErr(t, err)
	_, err = eng.ApproveV3PlanBatch(ctx, wid, nil)
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Execution(ctx, "W1")
	v3tMustNoErr(t, err)
	_, err = eng.SubmitV3Verify(ctx, "W1", "sha-w1")
	v3tMustNoErr(t, err)
	_, err = eng.MarkV3WaveMergedForReview(ctx, wid, "sha-wv")
	v3tMustNoErr(t, err)
	_, err = eng.ApproveV3Wave(ctx, wid, "sha-g")
	v3tMustNoErr(t, err)
	v3tMustInvalid(t, func() error { _, err := eng.ApproveV3Wave(ctx, wid); return err }())
	v3tMustInvalid(t, func() error { _, err := eng.MarkV3WaveConflict(ctx, wid); return err }())
	v3tMustInvalid(t, func() error { _, err := eng.MarkV3WaveMergedForReview(ctx, wid); return err }())
	v3tMustInvalid(t, func() error { _, err := eng.ReassignV3WaveExecutor(ctx, wid, "other"); return err }())
	v3tMustInvalid(t, func() error {
		_, err := eng.ResolveV3Escalation(ctx, wid, dag.V3ResolveEscalationInput{Action: "skip"})
		return err
	}())
	v3tMustInvalid(t, func() error { _, err := eng.SubmitV3Verify(ctx, "W1", "sha-again"); return err }())

	// cancelled 任务终态拒写。
	snapC, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-TC", []dag.V3TaskSpec{{TaskID: "CXL", Wave: 1}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapC.Stages[0].StageID)
	v3tMustNoErr(t, err)
	_, err = store.DB().Exec("UPDATE tasks SET status = 'cancelled' WHERE task_id = 'CXL'")
	v3tMustNoErr(t, err)
	v3tMustInvalid(t, func() error { _, err := eng.HoldV3Task(ctx, "CXL", "x"); return err }())
	v3tMustInvalid(t, func() error { _, err := eng.RequestV3Rework(ctx, "CXL", dag.V3ReworkInput{Reason: "x"}); return err }())
	v3tMustInvalid(t, func() error { _, err := eng.ArchitectAbortAndReassign(ctx, "CXL", "e"); return err }())
}

func TestV3WorkspacePreflightBlockAndContinue(t *testing.T) {
	ctx, store, eng := v3tEnv(t)
	snapWS, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-WS", []dag.V3TaskSpec{{TaskID: "WS1", Wave: 1}}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, snapWS.Stages[0].StageID)
	v3tMustNoErr(t, err)
	wWS := v3tWaveByNum(t, snapWS.Waves, 1).WaveID
	v3tMustNoErr(t, eng.BlockV3WaveWorkspace(ctx, wWS, "workspace missing"))
	wsSnap, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-WS")
	if v3tWaveByNum(t, wsSnap.Waves, 1).Status != model.WaveBlockedWorkspace || v3tTask(wsSnap, "WS1").Status != model.StatusBlocked || v3tTask(wsSnap, "WS1").BlockedReason != "workspace_preflight" {
		t.Fatalf("unexpected workspace blocked state: %+v", wsSnap)
	}
	v3tMustNoErr(t, eng.ContinueV3WaveWorkspace(ctx, wWS))
	wsSnap2, _ := eng.GetV3GroupSnapshot(ctx, "G-V3-WS")
	if v3tWaveByNum(t, wsSnap2.Waves, 1).Status != model.WaveActive || v3tTask(wsSnap2, "WS1").Status != model.StatusReady {
		t.Fatalf("expected workspace continue unlock to active/ready, got %+v", wsSnap2)
	}
	if !v3tHasEvent(v3tEventsMonotonic(t, store, "G-V3-WS"), "workspace_preflight_failed") {
		t.Fatalf("expected workspace_preflight_failed event")
	}
}

// TestV3ConcurrentGroupOperationsDoNotDeadlock 验证高并发混合读写（单连接池下无嵌套事务死锁、group_seq 严格连续）。
func TestV3ConcurrentGroupOperationsDoNotDeadlock(t *testing.T) {
	ctx, store, eng := v3tEnv(t)
	_, err := eng.CreateV3Group(ctx, v3tBaseInput("G-V3-CONC", []dag.V3TaskSpec{
		{TaskID: "CC1", Wave: 1}, {TaskID: "CC2", Wave: 1}, {TaskID: "CC3", Wave: 2},
	}))
	v3tMustNoErr(t, err)
	_, err = eng.StartV3Stage(ctx, "G-V3-CONC-S1")
	v3tMustNoErr(t, err)

	done := make(chan error, 6)
	go func() {
		_, err := eng.SubmitV3Plan(ctx, "CC1", model.PlanSubmission{Files: []string{"cc1.go"}, Commands: []string{"go test"}})
		done <- err
	}()
	go func() {
		_, err := eng.SubmitV3Plan(ctx, "CC2", model.PlanSubmission{Files: []string{"cc2.go"}, Commands: []string{"go test"}})
		done <- err
	}()
	go func() {
		_, err := eng.GetV3GroupSnapshot(ctx, "G-V3-CONC")
		done <- err
	}()
	go func() {
		_, err := eng.HoldV3Task(ctx, "CC3", "并发挂起 staged/blocked? CC3 为 blocked 预期失败")
		done <- err
	}()
	go func() {
		_, err := store.ListGroupEventsSince(ctx, "G-V3-CONC", 0, 10)
		done <- err
	}()
	go func() {
		_, err := eng.MarkV3WaveConflict(ctx, "G-V3-CONC-S1-w1")
		done <- err // wave active 非 merging，预期 ErrInvalidTransition 但不死锁
	}()
	for i := 0; i < 6; i++ {
		<-done
	}
	evs := v3tEventsMonotonic(t, store, "G-V3-CONC")
	if len(evs) < 3 {
		t.Fatalf("expected persistent group events, got %d", len(evs))
	}
}
