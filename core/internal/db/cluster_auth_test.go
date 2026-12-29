package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestClusterAuthTablesAndCRUD(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "maesgate.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Admin auth
	if err := store.UpsertAdminAuth(ctx, AdminAuth{AdminID: "admin", KeyHash: "hash1"}); err != nil {
		t.Fatalf("UpsertAdminAuth: %v", err)
	}
	gotAdmin, err := store.GetAdminAuth(ctx, "admin")
	if err != nil || gotAdmin.KeyHash != "hash1" {
		t.Fatalf("GetAdminAuth = (%+v, %v)", gotAdmin, err)
	}

	// Nodes & filter
	onlineTrue := true
	if err := store.UpsertAgentNode(ctx, AgentNode{NodeID: "n1", Role: "executor", HostApp: "dsh", Hostname: "box-a", Status: "authorized", Online: true}); err != nil {
		t.Fatalf("UpsertAgentNode n1: %v", err)
	}
	if err := store.UpsertAgentNode(ctx, AgentNode{NodeID: "n2", Role: "architect", HostApp: "antigravity", Hostname: "box-b", Status: "pending", Online: false}); err != nil {
		t.Fatalf("UpsertAgentNode n2: %v", err)
	}
	nodes, err := store.ListAgentNodes(ctx, NodeFilter{Role: "executor", Online: &onlineTrue, Query: "box-a"})
	if err != nil || len(nodes) != 1 || nodes[0].NodeID != "n1" {
		t.Fatalf("ListAgentNodes = (%+v, %v)", nodes, err)
	}

	// Workspaces
	if err := store.UpsertNodeWorkspace(ctx, NodeWorkspace{
		WorkspaceID: "ws1", NodeID: "n1", FolderName: "maesgate", WorkspacePath: "/work/maesgate", IsGitRepo: true,
	}); err != nil {
		t.Fatalf("UpsertNodeWorkspace: %v", err)
	}
	wsList, err := store.ListNodeWorkspaces(ctx, "n1", "maesgate")
	if err != nil || len(wsList) != 1 || !wsList[0].IsGitRepo {
		t.Fatalf("ListNodeWorkspaces = (%+v, %v)", wsList, err)
	}

	// Merge tasks
	if err := store.CreateMergeTask(ctx, MergeTask{
		MergeTaskID: "mt1", SourceTaskID: "T1", GroupID: "G1",
		SourceTaskBranch: "maesgate/G1/task/T1", TargetBaseBranch: "main", TaskBaseCommit: "abc1234",
		ExecutorID: "n1",
	}); err != nil {
		t.Fatalf("CreateMergeTask: %v", err)
	}
	if err := store.UpdateMergeTaskGrantHash(ctx, "mt1", "ghash"); err != nil {
		t.Fatalf("UpdateMergeTaskGrantHash: %v", err)
	}
	ok, err := store.ConsumeMergeTaskGrantHash(ctx, "mt1", "ghash")
	if err != nil || !ok {
		t.Fatalf("first ConsumeMergeTaskGrantHash = (%v, %v)", ok, err)
	}
	ok2, err := store.ConsumeMergeTaskGrantHash(ctx, "mt1", "ghash")
	if err != nil || ok2 {
		t.Fatalf("second ConsumeMergeTaskGrantHash = (%v, %v), want false", ok2, err)
	}
	if err := store.UpdateMergeTaskResult(ctx, "mt1", "merged", "def5678", "[]", ""); err != nil {
		t.Fatalf("UpdateMergeTaskResult: %v", err)
	}
	mt, err := store.GetMergeTask(ctx, "mt1")
	if err != nil || mt.Status != "merged" || mt.MergeCommit != "def5678" {
		t.Fatalf("GetMergeTask = (%+v, %v)", mt, err)
	}
}

func TestCreateAdminAuthIfAbsentAndAgentNodeIdentityFrozen(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "maesgate.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	created, err := store.CreateAdminAuthIfAbsent(ctx, AdminAuth{AdminID: "admin", KeyHash: "hash-first"})
	if err != nil || !created {
		t.Fatalf("first CreateAdminAuthIfAbsent = (%v, %v), want true", created, err)
	}
	created, err = store.CreateAdminAuthIfAbsent(ctx, AdminAuth{AdminID: "admin", KeyHash: "hash-second"})
	if err != nil || created {
		t.Fatalf("second CreateAdminAuthIfAbsent = (%v, %v), want false", created, err)
	}
	gotAdmin, err := store.GetAdminAuth(ctx, "admin")
	if err != nil || gotAdmin.KeyHash != "hash-first" {
		t.Fatalf("admin auth overwritten: %+v err=%v", gotAdmin, err)
	}

	if err := store.UpsertAgentNode(ctx, AgentNode{
		NodeID: "n-frozen", Role: "executor", AgentID: "exec-1", HostApp: "dsh", Hostname: "box-a", Status: "pending",
	}); err != nil {
		t.Fatalf("insert node: %v", err)
	}
	if err := store.UpsertAgentNode(ctx, AgentNode{
		NodeID: "n-frozen", Role: "architect", AgentID: "exec-2", HostApp: "dsh", Hostname: "box-b", Status: "authorized", Online: true,
	}); err != nil {
		t.Fatalf("update node: %v", err)
	}
	gotNode, err := store.GetAgentNode(ctx, "n-frozen")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if gotNode.Role != "executor" || gotNode.AgentID != "exec-1" || gotNode.Status != "pending" {
		t.Fatalf("identity columns must stay frozen: %+v", gotNode)
	}
	if !gotNode.Online || gotNode.Hostname != "box-b" {
		t.Fatalf("non-identity refresh fields should update: %+v", gotNode)
	}
}
