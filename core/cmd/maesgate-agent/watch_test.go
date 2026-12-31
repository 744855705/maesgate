package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setupWatchAgent(t *testing.T, role, hubURL, token string) (agentID string) {
	t.Helper()
	setupIsolatedState(t)
	agent := registerAgent(t, "antigravity", role, "")
	agentID, _ = agent["agent_id"].(string)
	if result := runCLI(t, "hub", "add", hubURL, "--name", "local"); result.code != 0 {
		t.Fatalf("hub add failed: %s", result.stderr)
	}
	store, err := newEnv(nil, nil).stateStore()
	if err != nil {
		t.Fatalf("stateStore: %v", err)
	}
	hub, err := store.GetHub("local")
	if err != nil {
		t.Fatalf("GetHub: %v", err)
	}
	identity, err := store.GetAgent(agentID)
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if err := newEnv(nil, nil).saveNodeToken(hub, identity, token); err != nil {
		t.Fatalf("saveNodeToken: %v", err)
	}
	return agentID
}

func TestTaskWatchHistoryPreflightHit(t *testing.T) {
	const secretToken = "tok-arch-history-secret"
	var sseCalls atomic.Int32
	var gotAuth, gotGroup, gotSince string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/events/history":
			gotAuth = r.Header.Get("Authorization")
			gotGroup = r.URL.Query().Get("group_id")
			gotSince = r.URL.Query().Get("since_seq")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"events":[
				{"seq":10,"group_id":"G001","task_id":"G001-T01","event_type":"plan_submitted","status":"pending_approval"},
				{"seq":11,"group_id":"G001","task_id":"G001-T02","event_type":"session_state_updated","status":"session_state_updated"},
				{"seq":12,"group_id":"G001","task_id":"G001-T02","event_type":"plan_submitted","status":"pending_approval"},
				{"seq":13,"group_id":"G001","task_id":"G001-T03","event_type":"verify_submitted","status":"pending_verify"}
			]}`))
		case "/api/v1/events/group":
			sseCalls.Add(1)
			http.Error(w, `{"error":"SSE should not be called when history hits"}`, http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	archID := setupWatchAgent(t, "architect", srv.URL, secretToken)
	res := runCLI(t, "task", "watch",
		"--group", "G001",
		"--once",
		"--hub", "local",
		"--agent", archID,
		"--since-seq", "10",
		"--timeout", "5",
	)
	if res.code != 0 {
		t.Fatalf("expected rc=0, got %d; stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
	}
	if strings.Contains(res.stdout+res.stderr, secretToken) {
		t.Fatalf("node token leaked in output: %s%s", res.stdout, res.stderr)
	}
	if sseCalls.Load() != 0 {
		t.Fatalf("SSE should not be opened after history hit, got %d calls", sseCalls.Load())
	}
	if gotAuth != "Bearer "+secretToken || gotGroup != "G001" || gotSince != "10" {
		t.Fatalf("unexpected history request: auth=%q group=%q since=%q", gotAuth, gotGroup, gotSince)
	}
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected single JSON line on stdout, got %d: %q", len(lines), res.stdout)
	}
	payload := decodeJSONOutput(t, lines[0])
	if payload["ok"] != true ||
		payload["group_id"] != "G001" ||
		payload["task_id"] != "G001-T02" ||
		payload["event_type"] != "plan_submitted" ||
		payload["status"] != "pending_approval" ||
		payload["seq"] != float64(12) {
		t.Fatalf("unexpected watch hit payload: %v", payload)
	}
}

func TestTaskWatchIgnoresNoiseThenHitsTargetOverSSE(t *testing.T) {
	const secretToken = "tok-arch-sse-secret"

	cases := []struct {
		eventType string
		want      string
		taskID    string
	}{
		{"plan_submitted", "pending_approval", "G001-T01"},
		{"verify_submitted", "pending_verify", "G001-T02"},
		{"executor_question", "executor_question", "G001-T03"},
		{"session_stalled", "session_stalled", "G001-T04"},
		{"task_escalated", "escalated", "G001-T05"},
		{"group_pending_merge", "pending_merge", ""},
		{"group_done", "group_done", ""},
	}

	for i, tc := range cases {
		t.Run(tc.eventType, func(t *testing.T) {
			seqBase := int64(20 + i*10)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+secretToken {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
					return
				}
				switch r.URL.Path {
				case "/api/v1/events/history":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"ok": true,
						"events": []map[string]any{
							{"seq": seqBase + 1, "group_id": "G001", "task_id": "G001-T01", "event_type": "session_state_updated", "status": "session_state_updated"},
						},
					})
				case "/api/v1/events/group":
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					w.WriteHeader(http.StatusOK)
					flusher, _ := w.(http.Flusher)
					write := func(chunk string) {
						_, _ = fmt.Fprint(w, chunk)
						if flusher != nil {
							flusher.Flush()
						}
					}
					write(": keepalive\n\n")
					write(fmt.Sprintf("event: session_state_updated\ndata: {\"seq\":%d,\"group_id\":\"G001\",\"task_id\":\"G001-T01\",\"event_type\":\"session_state_updated\",\"status\":\"session_state_updated\"}\n\n", seqBase+2))
					write(fmt.Sprintf("event: task_claimed\ndata: {\"seq\":%d,\"group_id\":\"G001\",\"task_id\":\"G001-T01\",\"event_type\":\"task_claimed\",\"status\":\"planning\"}\n\n", seqBase+3))
					time.Sleep(15 * time.Millisecond)
					write(fmt.Sprintf("event: %s\ndata: {\"seq\":%d,\"group_id\":\"G001\",\"task_id\":%q,\"event_type\":%q,\"status\":%q}\n\n", tc.eventType, seqBase+4, tc.taskID, tc.eventType, tc.eventType))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			archID := setupWatchAgent(t, "architect", srv.URL, secretToken)
			res := runCLI(t, "task", "watch",
				"--group", "G001",
				"--once",
				"--hub", "local",
				"--agent", archID,
				"--since-seq", fmt.Sprintf("%d", seqBase),
				"--timeout", "5",
			)
			if res.code != 0 {
				t.Fatalf("expected rc=0, got %d; stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
			}
			if strings.Contains(res.stdout+res.stderr, secretToken) {
				t.Fatalf("token leaked in output")
			}
			payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
			if payload["ok"] != true ||
				payload["group_id"] != "G001" ||
				payload["task_id"] != tc.taskID ||
				payload["event_type"] != tc.eventType ||
				payload["status"] != tc.want ||
				payload["seq"] != float64(seqBase+4) {
				t.Fatalf("unexpected SSE hit payload: %v", payload)
			}
		})
	}
}

func TestTaskWatchTimeoutReturns124(t *testing.T) {
	const secretToken = "tok-arch-timeout-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/events/history":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"events":[]}`))
		case "/api/v1/events/group":
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				_, _ = fmt.Fprint(w, ": keepalive\n\n")
				flusher.Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	archID := setupWatchAgent(t, "architect", srv.URL, secretToken)
	res := runCLI(t, "task", "watch",
		"--group", "G001",
		"--once",
		"--hub", "local",
		"--agent", archID,
		"--since-seq", "7",
		"--timeout", "1",
	)
	if res.code != watchExitTimeout {
		t.Fatalf("expected rc=%d, got %d; stdout=%s stderr=%s", watchExitTimeout, res.code, res.stdout, res.stderr)
	}
	if strings.Contains(res.stdout+res.stderr, secretToken) {
		t.Fatalf("token leaked on timeout")
	}
	payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
	if payload["ok"] != false || payload["status"] != "timeout" || payload["group_id"] != "G001" || payload["since_seq"] != float64(7) {
		t.Fatalf("unexpected timeout payload: %v", payload)
	}
}

func TestTaskWatchUnreachableReturns125(t *testing.T) {
	const secretToken = "tok-arch-unreachable-secret"

	// Closed local server produces an immediate connection refused.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	archID := setupWatchAgent(t, "architect", deadURL, secretToken)
	res := runCLI(t, "task", "watch",
		"--group", "G001",
		"--once",
		"--hub", "local",
		"--agent", archID,
		"--timeout", "5",
	)
	if res.code != watchExitUnreachable {
		t.Fatalf("expected rc=%d, got %d; stdout=%s stderr=%s", watchExitUnreachable, res.code, res.stdout, res.stderr)
	}
	if strings.Contains(res.stdout+res.stderr, secretToken) {
		t.Fatalf("token leaked on unreachable")
	}
	payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
	if payload["ok"] != false || payload["status"] != "server_unreachable" || payload["group_id"] != "G001" {
		t.Fatalf("unexpected unreachable payload: %v", payload)
	}
}

func TestTaskWatchAuthAndRoleFailuresReturn1(t *testing.T) {
	const secretToken = "tok-arch-auth-secret"

	t.Run("history_401_unauthorized", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid node token"}`))
		}))
		defer srv.Close()

		archID := setupWatchAgent(t, "architect", srv.URL, secretToken)
		res := runCLI(t, "task", "watch", "--group", "G001", "--once", "--hub", "local", "--agent", archID, "--timeout", "5")
		if res.code != 1 {
			t.Fatalf("expected rc=1 on 401, got %d; stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
		}
		if strings.Contains(res.stdout+res.stderr, secretToken) {
			t.Fatalf("token leaked on 401")
		}
		if !strings.Contains(res.stderr, "401") {
			t.Fatalf("expected HTTP 401 in stderr, got: %s", res.stderr)
		}
	})

	t.Run("sse_403_architect_mismatch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/events/history":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"events":[]}`))
			case "/api/v1/events/group":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"ok":false,"error":"architect_mismatch","message":"group belongs to another architect"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		archID := setupWatchAgent(t, "architect", srv.URL, secretToken)
		res := runCLI(t, "task", "watch", "--group", "G001", "--once", "--hub", "local", "--agent", archID, "--timeout", "5")
		if res.code != 1 {
			t.Fatalf("expected rc=1 on 403, got %d; stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
		}
		if strings.Contains(res.stdout+res.stderr, secretToken) {
			t.Fatalf("token leaked on 403")
		}
		if !strings.Contains(res.stderr, "403") {
			t.Fatalf("expected HTTP 403 in stderr, got: %s", res.stderr)
		}
	})

	t.Run("executor_role_rejected", func(t *testing.T) {
		var called atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		execID := setupWatchAgent(t, "executor", srv.URL, secretToken)
		res := runCLI(t, "task", "watch", "--group", "G001", "--once", "--hub", "local", "--agent", execID)
		if res.code != 1 {
			t.Fatalf("expected rc=1 for executor role, got %d; stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
		}
		if called.Load() != 0 {
			t.Fatalf("executor watch must fail locally before contacting server")
		}
		if !strings.Contains(res.stderr, "architect") {
			t.Fatalf("expected architect role error in stderr, got: %s", res.stderr)
		}
	})

	t.Run("invalid_args", func(t *testing.T) {
		setupIsolatedState(t)
		for _, args := range [][]string{
			{"task", "watch", "--hub", "local", "--agent", "a1"},
			{"task", "watch", "--group", "G001", "--agent", "a1"},
			{"task", "watch", "--group", "G001", "--hub", "local"},
			{"task", "watch", "--group", "G001", "--hub", "local", "--agent", "a1", "--since-seq", "-1"},
			{"task", "watch", "--group", "G001", "--hub", "local", "--agent", "a1", "--timeout", "0"},
		} {
			res := runCLI(t, args...)
			if res.code != 1 {
				t.Fatalf("args %v expected rc=1, got %d", args, res.code)
			}
		}
	})
}
