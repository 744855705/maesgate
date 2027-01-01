package dag_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/model"
)

func newEngine(t *testing.T) (*db.Store, *dag.Engine) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "maesgate.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, dag.NewEngine(store)
}

func seedLinear(t *testing.T, eng *dag.Engine) {
	t.Helper()
	ctx := context.Background()
	_, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "abc1234", IntegrationBranch: "maesgate/G001", Title: "Demo",
		Tasks: []dag.CreateTaskInput{
			{TaskID: "G001-T01", Title: "A"},
			{TaskID: "G001-T02", Title: "B", DependsOn: []string{"G001-T01"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G001"); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
}

func seedGroupWithTask(t *testing.T, groupID, taskID string) *dag.Engine {
	t.Helper()
	_, eng := newEngine(t)
	ctx := context.Background()
	_, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: groupID, RepoPath: "/repo", BaseCommit: "abc1234", IntegrationBranch: "maesgate/" + groupID, Title: "Demo",
		Tasks: []dag.CreateTaskInput{{TaskID: taskID, Title: "Task " + taskID}},
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, groupID); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	return eng
}

func claimAndApprove(t *testing.T, eng *dag.Engine, taskID, sessionID string) *model.Approval {
	t.Helper()
	ctx := context.Background()
	if _, _, err := eng.ClaimTask(ctx, taskID, "dsh", sessionID); err != nil {
		t.Fatalf("ClaimTask %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitPlan(ctx, taskID, model.PlanSubmission{
		Files: []string{taskID + ".go"}, Commands: []string{"go test ./..."}, Summary: "impl", Rollback: "git restore",
	}); err != nil {
		t.Fatalf("SubmitPlan %s: %v", taskID, err)
	}
	ap, _, err := eng.ApprovePlan(ctx, taskID, "ok")
	if err != nil {
		t.Fatalf("ApprovePlan %s: %v", taskID, err)
	}
	if _, _, err := eng.StartExecution(ctx, taskID, ap.ApprovalID); err != nil {
		t.Fatalf("StartExecution %s: %v", taskID, err)
	}
	return ap
}
