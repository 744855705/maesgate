package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/model"
)

func TestListExecutorsIncludesUnauthorizedNodesAndApproves(t *testing.T) {
	h := newHarness(t)
	cookie, csrf := clusterLoginAdmin(t, h, testClusterAdminKey)

	// 1. Pending executor connects via /api/v1/nodes/hello
	code, helloResp := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id":  "node-exec-pending",
		"role":     "executor",
		"host_app": "dsh",
		"agent_id": "dsh-remote-01",
		"hostname": "worker-box",
	})
	if code != http.StatusOK || helloResp["ok"] != true {
		t.Fatalf("hello = (%d, %+v)", code, helloResp)
	}

	// 2. Task-system GET /api/v1/executors MUST hide pending/unauthorized executors
	authHdr := map[string]string{"Authorization": "Bearer " + h.archToken}
	code, listResp := clusterRequest(t, h, http.MethodGet, "/api/v1/executors", authHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("list executors = %d", code)
	}
	for _, item := range listResp["executors"].([]any) {
		m, _ := item.(map[string]any)
		if m["node_id"] == "node-exec-pending" || m["auth_status"] == "pending" {
			t.Fatalf("unauthorized executor must be invisible to task system GET /api/v1/executors: %+v", m)
		}
	}

	// 2a. Admin dashboard GET /api/v1/executors?include_unauthorized=true MUST include pending executors
	adminHdr := map[string]string{"Cookie": cookie, "X-CSRF-Token": csrf}
	code, adminListResp := clusterRequest(t, h, http.MethodGet, "/api/v1/executors?include_unauthorized=true", adminHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("admin list executors with include_unauthorized = %d", code)
	}
	foundPendingInDashboard := false
	for _, item := range adminListResp["executors"].([]any) {
		m, _ := item.(map[string]any)
		if m["node_id"] == "node-exec-pending" && m["auth_status"] == "pending" {
			foundPendingInDashboard = true
		}
	}
	if !foundPendingInDashboard {
		t.Fatalf("expected pending executor in admin GET /api/v1/executors?include_unauthorized=true, got %+v", adminListResp["executors"])
	}

	// 2a-sec. Non-admin architect token passing ?include_unauthorized=true MUST still be ignored
	code, archUnauthResp := clusterRequest(t, h, http.MethodGet, "/api/v1/executors?include_unauthorized=true", authHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("architect list executors with include_unauthorized = %d", code)
	}
	for _, item := range archUnauthResp["executors"].([]any) {
		m, _ := item.(map[string]any)
		if m["node_id"] == "node-exec-pending" {
			t.Fatalf("non-admin must never bypass unauthorized filter: %+v", m)
		}
	}

	// 2b. Admin node management GET /api/v1/auth/nodes sees the pending node for approval
	code, nodesResp := clusterRequest(t, h, http.MethodGet, "/api/v1/auth/nodes", adminHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("list auth nodes = %d", code)
	}
	foundPendingNode := false
	for _, item := range nodesResp["nodes"].([]any) {
		m, _ := item.(map[string]any)
		if m["node_id"] == "node-exec-pending" && m["status"] == "pending" {
			foundPendingNode = true
		}
	}
	if !foundPendingNode {
		t.Fatalf("expected pending executor in GET /api/v1/auth/nodes, got %+v", nodesResp["nodes"])
	}

	// 3. GET /api/v1/executors?online=true excludes unauthorized executors
	code, onlineResp := clusterRequest(t, h, http.MethodGet, "/api/v1/executors?online=true", authHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("list online executors = %d", code)
	}
	for _, item := range onlineResp["executors"].([]any) {
		m, _ := item.(map[string]any)
		if m["node_id"] == "node-exec-pending" {
			t.Fatalf("unauthorized executor must not appear in ?online=true: %+v", m)
		}
	}

	// 4. Approve via Admin Session + CSRF -> now visible in GET /api/v1/executors as authorized
	code, approveResp := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-exec-pending/approve", adminHdr, map[string]any{})
	if code != http.StatusOK || approveResp["ok"] != true {
		t.Fatalf("approve = (%d, %+v)", code, approveResp)
	}
	code, afterResp := clusterRequest(t, h, http.MethodGet, "/api/v1/executors", authHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("list executors after approve = %d", code)
	}
	foundAuthorized := false
	for _, item := range afterResp["executors"].([]any) {
		m, _ := item.(map[string]any)
		if m["node_id"] == "node-exec-pending" && m["auth_status"] == "authorized" {
			foundAuthorized = true
		}
	}
	if !foundAuthorized {
		t.Fatalf("expected authorized executor after approve, got %+v", afterResp["executors"])
	}
}

// TestMultiDeviceSameNameExecutorsIsolatedAndDeduplicated verifies that multiple devices running
// identically named local clients (dsh-web / opencode) never overwrite each other, never spawn
// duplicate ghost cards, deduplicate legacy bare-agent_id rows once upgraded to node_id, and
// compute stale node online state accurately.
func TestMultiDeviceSameNameExecutorsIsolatedAndDeduplicated(t *testing.T) {
	h := newHarness(t)
	cookie, csrf := clusterLoginAdmin(t, h, testClusterAdminKey)
	adminHdr := map[string]string{"Cookie": cookie, "X-CSRF-Token": csrf}

	registerHelloAndApprove := func(host, app, agentID string) (string, string) {
		t.Helper()
		code, resp := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
			"role":     RoleExecutor,
			"host_app": app,
			"agent_id": agentID,
			"hostname": host,
		})
		if code != http.StatusOK || resp["ok"] != true {
			t.Fatalf("hello %s/%s = (%d, %+v)", host, agentID, code, resp)
		}
		nodeID, _ := resp["node_id"].(string)
		code, appResp := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/"+nodeID+"/approve", adminHdr, map[string]any{})
		if code != http.StatusOK || appResp["ok"] != true {
			t.Fatalf("approve %s = (%d, %+v)", nodeID, code, appResp)
		}
		token, _ := appResp["node_token"].(string)
		return nodeID, token
	}

	// Device A (MacBookPro.lan): dsh-web + opencode
	macDshNode, macDshTok := registerHelloAndApprove("MacBookPro.lan", "dsh", "dsh-web")
	macOcNode, macOcTok := registerHelloAndApprove("MacBookPro.lan", "opencode", "opencode")
	// Device B (cachyos-x8664): dsh-web (online) + opencode (pending unauthorized)
	linuxDshNode, linuxDshTok := registerHelloAndApprove("cachyos-x8664", "dsh", "dsh-web")
	code, pendingResp := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"role":     RoleExecutor,
		"host_app": "opencode",
		"agent_id": "opencode",
		"hostname": "cachyos-x8664",
	})
	if code != http.StatusOK {
		t.Fatalf("hello pending linux opencode = %d %+v", code, pendingResp)
	}
	linuxOcPendingNode, _ := pendingResp["node_id"].(string)

	// Seed a stale legacy bare-agent_id row for MacBookPro.lan (simulating pre-upgrade DB residue)
	// to verify it is deduplicated once macDshNode registers by node_id.
	if _, err := h.server.executors.Register(context.Background(), model.ExecutorRecord{
		ExecutorID:  "dsh-web",
		DisplayName: "Legacy DSH",
		Kind:        "dsh",
		Hostname:    "MacBookPro.lan",
	}); err != nil {
		t.Fatalf("seed legacy dsh-web: %v", err)
	}

	// All 3 authorized executors register by their globally unique node_id.
	for _, item := range []struct {
		nodeID, token, display, kind, host, modelID string
	}{
		{macDshNode, macDshTok, "DeepSeek Harness (web)", "dsh", "MacBookPro.lan", "m-mac-dsh"},
		{macOcNode, macOcTok, "OpenCode", "opencode", "MacBookPro.lan", "m-mac-oc"},
		{linuxDshNode, linuxDshTok, "DeepSeek Harness (web)", "dsh", "cachyos-x8664", "m-linux-dsh"},
	} {
		code, resp := h.do(http.MethodPost, "/api/v1/executors/register", item.token, map[string]any{
			"executor_id":  item.nodeID,
			"display_name": item.display,
			"kind":         item.kind,
			"hostname":     item.host,
			"capabilities": map[string]any{"auto_session": true, "helper": true},
			"models":       []map[string]any{{"id": item.modelID, "display_name": item.modelID}},
		})
		if code != http.StatusOK {
			t.Fatalf("register %s = (%d, %+v)", item.nodeID, code, resp)
		}
	}

	// Admin dashboard query with ?include_unauthorized=true must see:
	// - Exactly 3 online authorized executors (2 on MacBookPro.lan, 1 on cachyos-x8664), NO duplicates, NO ghost 0-model cards
	// - Exactly 1 unauthorized pending executor (linuxOcPendingNode on cachyos-x8664)
	code, listResp := clusterRequest(t, h, http.MethodGet, "/api/v1/executors?include_unauthorized=true", adminHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("admin list executors = %d", code)
	}
	byNode := map[string]map[string]any{}
	onlineMac := 0
	onlineLinux := 0
	pendingCount := 0
	for _, raw := range listResp["executors"].([]any) {
		m, _ := raw.(map[string]any)
		nid, _ := m["node_id"].(string)
		if nid == "" || nid == "test-exec-node" {
			continue
		}
		if _, dup := byNode[nid]; dup {
			t.Fatalf("duplicate executor entry for node_id %q: %+v", nid, listResp["executors"])
		}
		byNode[nid] = m
		switch m["auth_status"] {
		case "authorized":
			if m["status"] != "online" {
				t.Fatalf("expected authorized executor %s online, got %+v", nid, m)
			}
			if m["hostname"] == "MacBookPro.lan" {
				onlineMac++
			}
			if m["hostname"] == "cachyos-x8664" {
				onlineLinux++
			}
			models, _ := m["models"].([]any)
			if len(models) != 1 {
				t.Fatalf("expected real model list (not 0-model ghost) for %s, got %+v", nid, m)
			}
		case "pending":
			pendingCount++
		}
	}
	if onlineMac != 2 || onlineLinux != 1 || pendingCount != 1 {
		t.Fatalf("unexpected counts onlineMac=%d onlineLinux=%d pending=%d; full=%+v", onlineMac, onlineLinux, pendingCount, listResp["executors"])
	}
	if _, ok := byNode[linuxOcPendingNode]; !ok {
		t.Fatalf("missing pending linux opencode node %s", linuxOcPendingNode)
	}
	if byNode[linuxOcPendingNode]["executor_id"] != linuxOcPendingNode {
		t.Fatalf("shared-agent_id fallback card must use unique node_id, got %+v", byNode[linuxOcPendingNode])
	}

	// Stale fallback node (> 90s old last_seen_at with no active waiter) must report offline, not fake online.
	staleNode, _ := registerHelloAndApprove("stale-box", "codex", "codex")
	staleTime := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339Nano)
	if _, err := h.server.store.DB().ExecContext(context.Background(),
		`UPDATE agent_nodes SET online = 1, last_seen_at = ? WHERE node_id = ?`, staleTime, staleNode); err != nil {
		t.Fatalf("age stale node: %v", err)
	}
	code, staleList := clusterRequest(t, h, http.MethodGet, "/api/v1/executors?include_unauthorized=true", adminHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("list executors for stale check = %d", code)
	}
	foundStaleOffline := false
	for _, raw := range staleList["executors"].([]any) {
		m, _ := raw.(map[string]any)
		if m["node_id"] == staleNode {
			if m["status"] != "offline" {
				t.Fatalf("stale fallback node must be offline, got %+v", m)
			}
			foundStaleOffline = true
		}
	}
	if !foundStaleOffline {
		t.Fatalf("stale node %s not found in list", staleNode)
	}
}
