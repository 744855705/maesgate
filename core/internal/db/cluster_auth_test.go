package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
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

// TestRevokeAllAuthSessionsInvalidatesActiveSessions 覆盖 P1-8 的持久层能力。
func TestRevokeAllAuthSessionsInvalidatesActiveSessions(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "maesgate.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	now := time.Now().UTC()
	for _, id := range []string{"s1", "s2"} {
		if err := store.CreateAuthSession(ctx, AuthSession{
			SessionID:  id,
			AdminID:    "admin",
			CSRFToken:  "csrf-" + id,
			CreatedAt:  now.Format(time.RFC3339Nano),
			ExpiresAt:  now.Add(time.Hour).Format(time.RFC3339Nano),
			LastSeenAt: now.Format(time.RFC3339Nano),
			TTLSeconds: 3600,
		}); err != nil {
			t.Fatalf("CreateAuthSession %s: %v", id, err)
		}
	}
	if err := store.RevokeAuthSession(ctx, "s2", now.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("RevokeAuthSession s2: %v", err)
	}
	n, err := store.RevokeAllAuthSessions(ctx, now.Add(time.Second).Format(time.RFC3339Nano))
	if err != nil || n != 1 {
		t.Fatalf("RevokeAllAuthSessions = (%d, %v), want (1, nil)", n, err)
	}
	active, err := store.ListActiveAuthSessions(ctx, now.Format(time.RFC3339Nano))
	if err != nil || len(active) != 0 {
		t.Fatalf("active sessions after revoke-all = %+v err=%v, want empty", active, err)
	}
}

// TestAuthSessionTTLPersistedAcrossReads 验证原始 TTL 持久化，供滑动续期不漂移。
func TestAuthSessionTTLPersistedAcrossReads(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "maesgate.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	now := time.Now().UTC()
	if err := store.CreateAuthSession(ctx, AuthSession{
		SessionID:  "s-ttl",
		AdminID:    "admin",
		CSRFToken:  "csrf",
		CreatedAt:  now.Format(time.RFC3339Nano),
		ExpiresAt:  now.Add(2 * time.Hour).Format(time.RFC3339Nano),
		LastSeenAt: now.Format(time.RFC3339Nano),
		TTLSeconds: 7200,
	}); err != nil {
		t.Fatalf("CreateAuthSession: %v", err)
	}
	got, err := store.GetAuthSession(ctx, "s-ttl")
	if err != nil || got.TTLSeconds != 7200 {
		t.Fatalf("GetAuthSession TTLSeconds = %d err=%v, want 7200", got.TTLSeconds, err)
	}
	active, err := store.ListActiveAuthSessions(ctx, now.Format(time.RFC3339Nano))
	if err != nil || len(active) != 1 || active[0].TTLSeconds != 7200 {
		t.Fatalf("ListActiveAuthSessions = %+v err=%v, want 1 row with TTL 7200", active, err)
	}
}

// TestUpsertAgentNodeDoesNotFillAgentIDAfterAuthorization 覆盖 P1-10 的持久层兜底。
func TestUpsertAgentNodeDoesNotFillAgentIDAfterAuthorization(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "maesgate.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	if err := store.UpsertAgentNode(ctx, AgentNode{
		NodeID: "n-auth-empty", Role: "executor", HostApp: "dsh", Hostname: "box", Status: "authorized",
	}); err != nil {
		t.Fatalf("insert authorized node: %v", err)
	}
	if err := store.UpsertAgentNode(ctx, AgentNode{
		NodeID: "n-auth-empty", Role: "executor", AgentID: "injected", HostApp: "dsh", Hostname: "box2", Status: "authorized",
	}); err != nil {
		t.Fatalf("refresh authorized node: %v", err)
	}
	got, err := store.GetAgentNode(ctx, "n-auth-empty")
	if err != nil || got.AgentID != "" {
		t.Fatalf("authorized node agent_id mutated: %+v err=%v", got, err)
	}
	if err := store.UpsertAgentNode(ctx, AgentNode{
		NodeID: "n-pending-empty", Role: "executor", HostApp: "dsh", Hostname: "box", Status: "pending",
	}); err != nil {
		t.Fatalf("insert pending node: %v", err)
	}
	if err := store.UpsertAgentNode(ctx, AgentNode{
		NodeID: "n-pending-empty", Role: "executor", AgentID: "filled", HostApp: "dsh", Hostname: "box", Status: "pending",
	}); err != nil {
		t.Fatalf("refresh pending node: %v", err)
	}
	got, err = store.GetAgentNode(ctx, "n-pending-empty")
	if err != nil || got.AgentID != "filled" {
		t.Fatalf("pending node should still bind agent_id once: %+v err=%v", got, err)
	}
}
