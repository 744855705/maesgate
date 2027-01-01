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
	var gotAuth, gotSince string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/v3/groups/G001/events" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("stream") == "1" {
			sseCalls.Add(1)
			http.Error(w, `{"error":"SSE should not be called when preflight hits"}`, http.StatusInternalServerError)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotSince = r.URL.Query().Get("since_seq")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"events":[
			{"group_seq":10,"group_id":"G001","task_id":"G001-T01","event_type":"plan_batch_ready"},
			{"group_seq":11,"group_id":"G001","task_id":"G001-T02","event_type":"workspace_preflight_failed"},
			{"group_seq":12,"group_id":"G001","task_id":"G001-T02","event_type":"plan_batch_ready"},
			{"group_seq":13,"group_id":"G001","task_id":"G001-T03","event_type":"wave_ready_for_review"}
		]}`))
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
		t.Fatalf("SSE should not be opened after preflight hit, got %d calls", sseCalls.Load())
	}
	if gotAuth != "Bearer "+secretToken || gotSince != "10" {
		t.Fatalf("unexpected preflight request: auth=%q since=%q", gotAuth, gotSince)
	}
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected single JSON line on stdout, got %d: %q", len(lines), res.stdout)
	}
	payload := decodeJSONOutput(t, lines[0])
	if payload["ok"] != true ||
		payload["wakeup"] != true ||
		payload["group_id"] != "G001" ||
		payload["task_id"] != "G001-T02" ||
		payload["event_type"] != "plan_batch_ready" ||
		payload["status"] != "plan_batch_ready" ||
		payload["seq"] != float64(12) {
		t.Fatalf("unexpected watch hit payload: %v", payload)
	}
}

func TestTaskWatchIgnoresNoiseThenHitsAllNineSemanticEventsOverSSE(t *testing.T) {
	const secretToken = "tok-arch-sse-secret"

	cases := []struct {
		eventType string
		taskID    string
	}{
		{"plan_batch_ready", "G001-T01"},
		{"wave_ready_for_review", ""},
		{"architect_task_ready", "G001-T02"},
		{"stage_verifying_ready", ""},
		{"stage_verify_escalated", ""},
		{"wave_exception", ""},
		{"wave_merge_escalated", ""},
		{"executor_question", "G001-T03"},
		{"task_failed_escalated", "G001-T04"},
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
				if r.URL.Path != "/api/v1/v3/groups/G001/events" {
					http.NotFound(w, r)
					return
				}
				if r.URL.Query().Get("stream") != "1" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"ok": true,
						"events": []map[string]any{
							{"group_seq": seqBase + 1, "group_id": "G001", "task_id": "G001-T01", "event_type": "workspace_preflight_failed"},
						},
					})
					return
				}
				if r.URL.Query().Get("timeout_ms") != "" {
					t.Errorf("SSE request must not force timeout_ms=10000, got %q", r.URL.Query().Get("timeout_ms"))
				}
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
				write(fmt.Sprintf("event: presence_updated\ndata: {\"group_seq\":%d,\"group_id\":\"G001\",\"event_type\":\"presence_updated\"}\n\n", seqBase+2))
				write(fmt.Sprintf("event: workspace_preflight_failed\ndata: {\"group_seq\":%d,\"group_id\":\"G001\",\"event_type\":\"workspace_preflight_failed\"}\n\n", seqBase+3))
				time.Sleep(10 * time.Millisecond)
				write(fmt.Sprintf("event: %s\ndata: {\"group_seq\":%d,\"group_id\":\"G001\",\"task_id\":%q,\"event_type\":%q}\n\n", tc.eventType, seqBase+4, tc.taskID, tc.eventType))
			}))
			defer srv.Close()

			archID := setupWatchAgent(t, "architect", srv.URL, secretToken)
			res := runCLI(t, "task", "watch",
				"--group", "G001",
				"--once",
				"--hub", "local",
				"--agent", archID,
				"--since-seq", fmt.Sprintf("%d", seqBase),
			)
			if res.code != 0 {
				t.Fatalf("expected rc=0, got %d; stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
			}
			if strings.Contains(res.stdout+res.stderr, secretToken) {
				t.Fatalf("token leaked in output")
			}
			payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
			if payload["ok"] != true ||
				payload["wakeup"] != true ||
				payload["group_id"] != "G001" ||
				payload["event_type"] != tc.eventType ||
				payload["status"] != tc.eventType ||
				payload["seq"] != float64(seqBase+4) {
				t.Fatalf("unexpected SSE hit payload: %v", payload)
			}
		})
	}
}

func TestTaskWatchExplicitTimeoutEmitsIdleWithoutWakeup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream") != "1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"events":[]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	archID := setupWatchAgent(t, "architect", srv.URL, "tok-timeout")
	res := runCLI(t, "task", "watch",
		"--group", "G001",
		"--once",
		"--hub", "local",
		"--agent", archID,
		"--timeout", "1",
	)
	if res.code != 0 {
		t.Fatalf("explicit timeout must exit 0 with wakeup=false, got %d stderr=%s", res.code, res.stderr)
	}
	payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
	if payload["wakeup"] != false || payload["status"] != "timeout" {
		t.Fatalf("unexpected idle payload: %v", payload)
	}
}

func TestTaskWatchUnreachableAfterGraceReturns125(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"hub unavailable"}`))
	}))
	defer srv.Close()

	archID := setupWatchAgent(t, "architect", srv.URL, "tok-unreach")
	res := runCLI(t, "task", "watch",
		"--group", "G001",
		"--once",
		"--hub", "local",
		"--agent", archID,
		"--reconnect-grace", "0",
	)
	if res.code != watchExitUnreachable {
		t.Fatalf("expected rc=%d, got %d stdout=%s stderr=%s", watchExitUnreachable, res.code, res.stdout, res.stderr)
	}
	payload := decodeJSONOutput(t, strings.TrimSpace(res.stdout))
	if payload["status"] != "server_unreachable" || payload["wakeup"] != false {
		t.Fatalf("unexpected unreachable payload: %v", payload)
	}
}

func TestTaskWatchRejectsExecutorRole(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	execID := setupWatchAgent(t, "executor", srv.URL, "tok-exec")
	res := runCLI(t, "task", "watch",
		"--group", "G001",
		"--once",
		"--hub", "local",
		"--agent", execID,
	)
	if res.code == 0 || !strings.Contains(res.stderr, "architect role") {
		t.Fatalf("executor watch must fail clearly, got code=%d stderr=%s", res.code, res.stderr)
	}
}
