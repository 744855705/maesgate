package dag_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/model"
)

func newChainTestEngine(t *testing.T) *dag.Engine {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "maesgate.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return dag.NewEngine(store)
}

func completeSingleTaskGroupToPendingMerge(t *testing.T, eng *dag.Engine, groupID, taskID, parentGroupID, repoPath, baseCommit string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       groupID,
		RepoPath:      repoPath,
		BaseCommit:    baseCommit,
		Title:         "Group " + groupID,
		ParentGroupID: parentGroupID,
		Tasks: []dag.CreateTaskInput{
			{TaskID: taskID, Title: "Task " + taskID},
		},
	}); err != nil {
		t.Fatalf("CreateGroup %s: %v", groupID, err)
	}
	if _, err := eng.StartGroup(ctx, groupID); err != nil {
		t.Fatalf("StartGroup %s: %v", groupID, err)
	}
	if _, _, err := eng.ClaimTask(ctx, taskID, "exec-1", "sess-"+taskID); err != nil {
		t.Fatalf("ClaimTask %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitPlan(ctx, taskID, model.PlanSubmission{Files: []string{"a.go"}, Summary: "plan"}); err != nil {
		t.Fatalf("SubmitPlan %s: %v", taskID, err)
	}
	ap, _, err := eng.ApprovePlan(ctx, taskID, "ok")
	if err != nil {
		t.Fatalf("ApprovePlan %s: %v", taskID, err)
	}
	if _, _, err := eng.StartExecution(ctx, taskID, ap.ApprovalID); err != nil {
		t.Fatalf("StartExecution %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitVerify(ctx, taskID, "report.md", "done"); err != nil {
		t.Fatalf("SubmitVerify %s: %v", taskID, err)
	}
	if _, _, _, _, err := eng.CompleteTask(ctx, taskID, "commit-"+taskID); err != nil {
		t.Fatalf("CompleteTask %s: %v", taskID, err)
	}
	g, err := eng.GetGroup(ctx, groupID)
	if err != nil || g.Status != model.GroupPendingMerge {
		t.Fatalf("group %s expected pending_merge, got %+v err=%v", groupID, g, err)
	}
}

func TestGroupChainTakeoverFreezeAndCascadeMerge(t *testing.T) {
	eng := newChainTestEngine(t)
	ctx := context.Background()
	repo := "/workspace/demo"

	// 1. G1 完成全部任务进入 pending_merge。
	completeSingleTaskGroupToPendingMerge(t, eng, "G1", "G1-T01", "", repo, "base-main")

	// 2. G2 以 G1 为父组建立串行链：G1 立即完全冻结。
	g2, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       "G2",
		ParentGroupID: "G1",
		BaseCommit:    "commit-G1-T01",
		Title:         "Group G2",
		Tasks:         []dag.CreateTaskInput{{TaskID: "G2-T01", Title: "Task G2-T01"}},
	})
	if err != nil {
		t.Fatalf("CreateGroup G2: %v", err)
	}
	if g2.ParentGroupID != "G1" || g2.RepoPath != repo {
		t.Fatalf("G2 should inherit repo and record parent: %+v", g2)
	}
	g1, err := eng.GetGroup(ctx, "G1")
	if err != nil {
		t.Fatalf("GetGroup G1: %v", err)
	}
	if g1.Status != model.GroupFrozen || g1.TakenOverBy != "G2" {
		t.Fatalf("G1 must be frozen and taken over by G2, got %+v", g1)
	}

	// 3. 严格单链：禁止分叉（G2B 不能再以 G1 为父组）。
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       "G2B",
		ParentGroupID: "G1",
		Title:         "Fork attempt",
		Tasks:         []dag.CreateTaskInput{{TaskID: "G2B-T01", Title: "T"}},
	}); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("forking from frozen parent must return ErrGroupFrozen, got %v", err)
	}

	// 4. 非 pending_merge 组不能被列为父组（G2 尚在 staged）。
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       "G3-EARLY",
		ParentGroupID: "G2",
		Title:         "Early child",
		Tasks:         []dag.CreateTaskInput{{TaskID: "G3E-T01", Title: "T"}},
	}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("taking over staged group must fail with ErrInvalidTransition, got %v", err)
	}

	// 5. G1 完全冻结：所有写/追加/合并/任务写操作均被拒绝。
	if _, _, err := eng.AddTask(ctx, "G1", dag.CreateTaskInput{TaskID: "G1-T02", Title: "Append"}); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("AddTask on frozen group: got %v", err)
	}
	if _, err := eng.UpdateGroupNotes(ctx, "G1", "new notes"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("UpdateGroupNotes on frozen group: got %v", err)
	}
	if _, err := eng.UpdateTaskNotes(ctx, "G1-T01", "task notes"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("UpdateTaskNotes on frozen group: got %v", err)
	}
	if _, err := eng.UpdateTaskExecutionTarget(ctx, "G1-T01", "exec-2", "m", "", "high"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("UpdateTaskExecutionTarget on frozen group: got %v", err)
	}
	if err := eng.DeleteStagedGroup(ctx, "G1"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("DeleteStagedGroup on frozen group: got %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G1"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("StartGroup on frozen group: got %v", err)
	}
	if _, _, err := eng.CompleteGroupMerge(ctx, "G1", "illegal-merge"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("CompleteGroupMerge on frozen group: got %v", err)
	}
	if _, _, err := eng.AddIssue(ctx, "G1-T01", "architect", "suggestion", "a.go", "note"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("AddIssue on frozen group: got %v", err)
	}
	if _, _, err := eng.RecordArchitectMessage(ctx, "G1-T01", "hello", "auto", nil); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("RecordArchitectMessage on frozen group: got %v", err)
	}
	if _, _, err := eng.HoldTask(ctx, "G1-T01", "hold"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("HoldTask on frozen group: got %v", err)
	}
	if _, _, err := eng.CancelTask(ctx, "G1-T01", "cancel"); !errors.Is(err, model.ErrGroupFrozen) {
		t.Fatalf("CancelTask on frozen group: got %v", err)
	}

	// 6. 推进 G2 至 pending_merge，再接 G3 并推进 G3 至 pending_merge。
	if _, err := eng.StartGroup(ctx, "G2"); err != nil {
		t.Fatalf("StartGroup G2: %v", err)
	}
	if _, _, err := eng.ClaimTask(ctx, "G2-T01", "exec-1", "sess-G2"); err != nil {
		t.Fatalf("ClaimTask G2-T01: %v", err)
	}
	if _, _, err := eng.SubmitPlan(ctx, "G2-T01", model.PlanSubmission{Files: []string{"b.go"}, Summary: "p2"}); err != nil {
		t.Fatalf("SubmitPlan G2-T01: %v", err)
	}
	ap2, _, err := eng.ApprovePlan(ctx, "G2-T01", "ok")
	if err != nil {
		t.Fatalf("ApprovePlan G2-T01: %v", err)
	}
	if _, _, err := eng.StartExecution(ctx, "G2-T01", ap2.ApprovalID); err != nil {
		t.Fatalf("StartExecution G2-T01: %v", err)
	}
	if _, _, err := eng.SubmitVerify(ctx, "G2-T01", "r2.md", "ok"); err != nil {
		t.Fatalf("SubmitVerify G2-T01: %v", err)
	}
	if _, _, _, _, err := eng.CompleteTask(ctx, "G2-T01", "commit-G2-T01"); err != nil {
		t.Fatalf("CompleteTask G2-T01: %v", err)
	}

	completeSingleTaskGroupToPendingMerge(t, eng, "G3", "G3-T01", "G2", repo, "commit-G2-T01")

	chain, err := eng.GetGroupChain(ctx, "G3")
	if err != nil {
		t.Fatalf("GetGroupChain G3: %v", err)
	}
	if len(chain) != 3 || chain[0].GroupID != "G1" || chain[1].GroupID != "G2" || chain[2].GroupID != "G3" {
		t.Fatalf("unexpected chain: %+v", chain)
	}

	// 7. 链尾 G3 完成 Stage 2 合并，G1/G2 原子级联收敛为 done 并记录 merged_via_group_id=G3。
	if _, _, err := eng.CompleteGroupMerge(ctx, "G3", "final-main-merge"); err != nil {
		t.Fatalf("CompleteGroupMerge G3: %v", err)
	}
	for _, id := range []string{"G1", "G2", "G3"} {
		g, gErr := eng.GetGroup(ctx, id)
		if gErr != nil {
			t.Fatalf("GetGroup %s: %v", id, gErr)
		}
		if g.Status != model.GroupDone {
			t.Fatalf("group %s expected done after cascade merge, got %s", id, g.Status)
		}
		wantVia := "G3"
		if id == "G3" {
			wantVia = ""
		}
		if g.MergedViaGroupID != wantVia {
			t.Fatalf("group %s merged_via_group_id=%q want %q", id, g.MergedViaGroupID, wantVia)
		}
	}
}

func TestGroupChainUnfreezeOnDeleteOrAbandon(t *testing.T) {
	eng := newChainTestEngine(t)
	ctx := context.Background()
	repo := "/workspace/demo"

	completeSingleTaskGroupToPendingMerge(t, eng, "G1", "G1-T01", "", repo, "base-main")

	// Case 1: staged 子组删除 -> 父组自动解冻回 pending_merge。
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       "G2",
		ParentGroupID: "G1",
		Title:         "Temporary child",
		Tasks:         []dag.CreateTaskInput{{TaskID: "G2-T01", Title: "T"}},
	}); err != nil {
		t.Fatalf("CreateGroup G2: %v", err)
	}
	if err := eng.DeleteStagedGroup(ctx, "G2"); err != nil {
		t.Fatalf("DeleteStagedGroup G2: %v", err)
	}
	g1, err := eng.GetGroup(ctx, "G1")
	if err != nil {
		t.Fatalf("GetGroup G1: %v", err)
	}
	if g1.Status != model.GroupPendingMerge || g1.TakenOverBy != "" {
		t.Fatalf("G1 must unfreeze after deleting staged child, got %+v", g1)
	}

	// Case 2: 新子组启动后全部取消收敛为 abandoned -> 父组再次自动解冻。
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       "G2B",
		ParentGroupID: "G1",
		Title:         "Abandoned child",
		Tasks:         []dag.CreateTaskInput{{TaskID: "G2B-T01", Title: "T"}},
	}); err != nil {
		t.Fatalf("CreateGroup G2B: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G2B"); err != nil {
		t.Fatalf("StartGroup G2B: %v", err)
	}
	if _, _, err := eng.CancelTask(ctx, "G2B-T01", "drop"); err != nil {
		t.Fatalf("CancelTask G2B-T01: %v", err)
	}
	g2b, err := eng.GetGroup(ctx, "G2B")
	if err != nil || g2b.Status != model.GroupAbandoned {
		t.Fatalf("G2B expected abandoned, got %+v err=%v", g2b, err)
	}
	g1, err = eng.GetGroup(ctx, "G1")
	if err != nil {
		t.Fatalf("GetGroup G1 after abandon: %v", err)
	}
	if g1.Status != model.GroupPendingMerge || g1.TakenOverBy != "" {
		t.Fatalf("G1 must unfreeze after child abandoned, got %+v", g1)
	}
}

func TestGroupChainRejectsCrossRepoAndSelfParent(t *testing.T) {
	eng := newChainTestEngine(t)
	ctx := context.Background()

	completeSingleTaskGroupToPendingMerge(t, eng, "G1", "G1-T01", "", "/workspace/repo-a", "base-a")

	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       "G2",
		RepoPath:      "/workspace/repo-b",
		ParentGroupID: "G1",
		Title:         "Cross repo",
		Tasks:         []dag.CreateTaskInput{{TaskID: "G2-T01", Title: "T"}},
	}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("cross-repo parent must fail with ErrInvalidTransition, got %v", err)
	}

	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID:       "GSELF",
		RepoPath:      "/workspace/repo-a",
		ParentGroupID: "GSELF",
		Title:         "Self parent",
		Tasks:         []dag.CreateTaskInput{{TaskID: "GSELF-T01", Title: "T"}},
	}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("self parent must fail with ErrInvalidTransition, got %v", err)
	}
}
