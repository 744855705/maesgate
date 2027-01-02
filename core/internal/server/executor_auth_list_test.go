package server

import (
	"net/http"
	"testing"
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

	// 2b. Admin node management GET /api/v1/auth/nodes sees the pending node for approval
	adminHdr := map[string]string{"Cookie": cookie, "X-CSRF-Token": csrf}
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
