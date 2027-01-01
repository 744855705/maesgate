package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/model"
)

// ============================================================================
// Hub v3 HTTP/SSE 端到端与安全负样本测试
// ============================================================================

func v3tSetup(t *testing.T) (*harness, string, string) {
	t.Helper()
	setupIntentTestGitEnv(t)
	h := newHarness(t)
	cookie, csrf := clusterLoginAdmin(t, h, "v3t-admin-secret-key")
	return h, cookie, csrf
}

func v3tAdminHdr(cookie, csrf string) map[string]string {
	return map[string]string{"Cookie": cookie, "X-CSRF-Token": csrf}
}

func v3tDo(t *testing.T, h *harness, method, path string, body any, hdr map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	var raw []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		raw = b
	}
	req, err := http.NewRequest(method, h.http.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(bytes.TrimSpace(data)) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return resp.StatusCode, out, resp.Header
}

func v3tBind(t *testing.T, v any, dst any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("bind marshal: %v", err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("bind unmarshal: %v (raw=%s)", err, b)
	}
}

func v3tRequireCode(t *testing.T, code, want int, body map[string]any) {
	t.Helper()
	if code != want {
		t.Fatalf("status = %d, want %d, body=%v", code, want, body)
	}
}

func v3tCommitFiles(t *testing.T, h *harness, repoID, parent string, files map[string]string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := h.server.mgitStore.EnsureRepo(ctx, repoID); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	repoDir, err := h.server.mgitStore.RepoDir(repoID)
	if err != nil {
		t.Fatalf("RepoDir: %v", err)
	}
	entries := map[string]string{}
	if strings.TrimSpace(parent) != "" {
		ls := irGit(t, repoDir, "", "ls-tree", parent+"^{tree}")
		for _, line := range strings.Split(ls, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, "\t", 2)
			if len(parts) == 2 {
				entries[parts[1]] = line
			}
		}
	}
	for name, content := range files {
		blob := irGit(t, repoDir, content, "hash-object", "-w", "--stdin")
		entries[name] = fmt.Sprintf("100644 blob %s\t%s", blob, name)
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, entries[k])
	}
	treeSHA := irGit(t, repoDir, strings.Join(lines, "\n")+"\n", "mktree")
	args := []string{"-c", "user.name=MaesGate Test", "-c", "user.email=test@maesgate.local", "commit-tree", treeSHA, "-m", "v3 test commit"}
	if strings.TrimSpace(parent) != "" {
		args = append(args, "-p", parent)
	}
	return irGit(t, repoDir, "", args...)
}

func v3tGetSnapshot(t *testing.T, h *harness, cookie, csrf, gid string) *dag.V3GroupSnapshot {
	t.Helper()
	code, body, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid, nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, body)
	var snap dag.V3GroupSnapshot
	v3tBind(t, body["snapshot"], &snap)
	return &snap
}

func v3tWaveByNum(snap *dag.V3GroupSnapshot, stageID string, num int) model.Wave {
	for _, w := range snap.Waves {
		if w.StageID == stageID && w.WaveNumber == num {
			return w
		}
	}
	return model.Wave{}
}

func v3tTaskByID(snap *dag.V3GroupSnapshot, tid string) model.Task {
	for _, t := range snap.Tasks {
		if t.TaskID == tid {
			return t
		}
	}
	return model.Task{}
}

func v3tCreateGroupBody(gid, repoID, baseSHA string, stages []dag.V3StageSpec) map[string]any {
	return map[string]any{
		"group_id":                 gid,
		"project_id":               repoID,
		"repo_path":                "/tmp/v3-e2e-project",
		"folder_name":              "agent-taskhub",
		"normalized_remote_url":    "https://github.com/org/agent-taskhub.git",
		"base_commit":              baseSHA,
		"title":                    "v3 group " + gid,
		"owner_architect":          "antigravity",
		"default_executor":         "dsh",
		"default_model":            "kimi-k3",
		"default_model_provider":   "openai",
		"default_reasoning_effort": "high",
		"stages":                   stages,
	}
}

func v3tCreateGroupOK(t *testing.T, h *harness, cookie, csrf string, body map[string]any) {
	t.Helper()
	code, resp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups", body, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, resp)
}

func v3tWaveID(t *testing.T, h *harness, cookie, csrf, gid, sid string, waveNum int) string {
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	w := v3tWaveByNum(snap, sid, waveNum)
	return w.WaveID
}

func v3tSubmitPlanAndApproveWave(t *testing.T, h *harness, cookie, csrf string, taskIDs []string, waveID string) {
	t.Helper()
	for i, tid := range taskIDs {
		code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/plan", map[string]any{
			"files":    []string{fmt.Sprintf("src_%s.go", tid)},
			"commands": []string{"go test ./..."},
			"summary":  fmt.Sprintf("plan %d", i+1),
		}, map[string]string{"Authorization": "Bearer " + h.execToken})
		v3tRequireCode(t, code, http.StatusOK, body)
		if body["status"] != string(model.StatusPendingApproval) {
			t.Fatalf("task %s expected pending_approval after plan, got %v", tid, body["status"])
		}
	}
	code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+waveID+"/approve-plans", map[string]any{
		"request_id": "req-approve-plans-" + waveID,
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, body)
	creds, _ := body["credentials"].(map[string]any)
	if len(creds) != len(taskIDs) {
		t.Fatalf("approve-plans credentials = %d, want %d (body=%v)", len(creds), len(taskIDs), body)
	}
}

// ---------------------------------------------------------------------------
// ① 四层完整正向闭环 + 三阶验收 + 0 Token merge + cleanup ACK + 幂等与游标/SSE/metrics
// ---------------------------------------------------------------------------

func TestV3EndToEndFourLevelLifecycle(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()
	gid := "GV3E2E"
	repoID := "proj-v3-e2e"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"README.md": "hello\n", "shared.txt": "base\n"})

	widPlaceholder := ""
	_ = widPlaceholder
	createBody := v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: "SV3E2E", Seq: 1, Title: "Stage 1", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{
			{TaskID: "E2E-T1", Title: "task1", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: "dsh"},
			{TaskID: "E2E-T2", Title: "task2", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: "dsh"},
		},
	}})
	createBody["request_id"] = "req-v3-create-e2e-1"

	code, createResp, hdr := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups", createBody, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, createResp)
	sid := createResp["stages"].([]any)[0].(map[string]any)["stage_id"].(string)
	if sid != "SV3E2E" {
		t.Fatalf("stage id = %s", sid)
	}
	// X-Request-Id 幂等重放：返回首次快照且不重复建组/写事件。
	replayHdr := map[string]string{"Cookie": cookie, "X-CSRF-Token": csrf, "X-Request-Id": "req-v3-create-e2e-1"}
	code2, replayResp, replayHTTPHdr := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups", createBody, replayHdr)
	v3tRequireCode(t, code2, http.StatusOK, replayResp)
	if replayHTTPHdr.Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("expected X-Idempotent-Replay=true on create-group replay, got %v", replayHTTPHdr)
	}
	_ = hdr
	snapAfterCreate := v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snapAfterCreate.Group.Status != model.GroupStaged || len(snapAfterCreate.Tasks) != 2 {
		t.Fatalf("unexpected group after create: %+v", snapAfterCreate.Group)
	}
	if got, _ := h.server.mgitStore.ResolveRef(ctx, repoID, mgitGroupBaseRefForTest(gid)); got != baseSHA {
		t.Fatalf("base ref = %s, want %s", got, baseSHA)
	}

	// 执行器 Token 调架构师路由必须 403。
	codeExec, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups/"+gid+"/abandon", map[string]any{}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, codeExec, http.StatusForbidden, map[string]any{})

	// start-stage：stage_base_sha 锁死 + group active + Wave1 active + 任务 ready；request_id 重放幂等。
	startHdr := map[string]string{"Cookie": cookie, "X-CSRF-Token": csrf, "X-Request-Id": "req-v3-start-stage-1"}
	code, startResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/start", map[string]any{}, startHdr)
	v3tRequireCode(t, code, http.StatusOK, startResp)
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snap.Group.Status != model.GroupActive || snap.Stages[0].Status != model.StageRunning || snap.Stages[0].StageBaseSHA != baseSHA {
		t.Fatalf("after start-stage group=%s stage=%s base=%s", snap.Group.Status, snap.Stages[0].Status, snap.Stages[0].StageBaseSHA)
	}
	w1 := v3tWaveByNum(snap, sid, 1)
	if w1.Status != model.WaveActive || v3tTaskByID(snap, "E2E-T1").Status != model.StatusReady {
		t.Fatalf("wave1 status=%s task1 status=%s", w1.Status, v3tTaskByID(snap, "E2E-T1").Status)
	}
	v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/start", map[string]any{}, startHdr)

	// 未过 Gate 1 直接 start-execution 必须 409。
	codeNoGate, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/E2E-T1/start-execution", map[string]any{"session_id": "s1"}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, codeNoGate, http.StatusConflict, map[string]any{})

	v3tSubmitPlanAndApproveWave(t, h, cookie, csrf, []string{"E2E-T1", "E2E-T2"}, w1.WaveID)

	// start-execution + submit-verify（真实裸仓子提交）。
	var commits []string
	for _, tid := range []string{"E2E-T1", "E2E-T2"} {
		sess := "exec-sess-" + tid
		code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/start-execution", map[string]any{"session_id": sess}, map[string]string{"Authorization": "Bearer " + h.execToken})
		v3tRequireCode(t, code, http.StatusOK, body)
		var st model.Task
		v3tBind(t, body["task"], &st)
		if st.Status != model.StatusInProgress {
			t.Fatalf("start-execution status = %s", st.Status)
		}
		csha := v3tCommitFiles(t, h, repoID, baseSHA, map[string]string{"file_" + tid + ".go": "package p\n"})
		commits = append(commits, csha)
		code, vbody, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/verify", map[string]any{"verified_task_head_sha": csha}, map[string]string{"Authorization": "Bearer " + h.execToken})
		v3tRequireCode(t, code, http.StatusOK, vbody)
	}

	// Wave 机械合并 → pending_review。
	code, mergeResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+w1.WaveID+"/merge", map[string]any{"request_id": "req-v3-wave-merge-e2e"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, mergeResp)
	if mergeResp["status"] != string(model.WavePendingReview) || mergeResp["wave_commit_sha"] == "" {
		t.Fatalf("wave merge resp = %v", mergeResp)
	}
	waveSHA := mergeResp["wave_commit_sha"].(string)

	// approve-wave：ExecuteGitIntent CAS 推 group ref + Wave/Task done + Stage verifying。
	code, appResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+w1.WaveID+"/approve", map[string]any{"request_id": "req-v3-approve-wave-e2e"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, appResp)
	if appResp["group_head_sha"] != waveSHA {
		t.Fatalf("approve-wave group_head_sha=%v want %s", appResp["group_head_sha"], waveSHA)
	}
	if got, _ := h.server.mgitStore.ResolveRef(ctx, repoID, "refs/heads/maesgate/"+gid+"/group"); got != waveSHA {
		t.Fatalf("bare group ref after approve-wave = %s, want %s", got, waveSHA)
	}
	snap = v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snap.Stages[0].Status != model.StageVerifying || v3tTaskByID(snap, "E2E-T1").Status != model.StatusDone {
		t.Fatalf("after approve-wave stage=%s task=%s", snap.Stages[0].Status, v3tTaskByID(snap, "E2E-T1").Status)
	}

	// 第一阶机械检查通过（锚定 last_verified_group_sha = group HEAD）。
	code, chkResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/checks/result", map[string]any{"passed": true}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusOK, chkResp)
	if chkResp["outcome"] != "checks_passed" {
		t.Fatalf("checks result = %v", chkResp)
	}

	// 第二阶 helper_review：只写 reviewed_commit_sha，Stage 仍保持 verifying，并发 stage_verifying_ready 唤醒事件。
	code, hrResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/helper-review", map[string]any{
		"reviewed_commit_sha": waveSHA,
		"summary":             "整体逻辑符合 Stage 目标与红线要求",
		"findings":            []map[string]any{{"path": "file_E2E-T1.go", "line": 1, "severity": "info"}},
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, hrResp)
	snap = v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snap.Stages[0].Status != model.StageVerifying || snap.Stages[0].ReviewedCommitSHA != waveSHA {
		t.Fatalf("helper review must keep verifying: %+v", snap.Stages[0])
	}

	// 第三阶 seal 三方 SHA 一致性 CAS：先人为推进裸仓 group HEAD 制造不一致 → 409 拒封口。
	extraSHA := v3tCommitFiles(t, h, repoID, waveSHA, map[string]string{"extra.go": "package p\n"})
	if err := h.server.mgitStore.AdvanceGroupRefCAS(ctx, repoID, gid, waveSHA, extraSHA); err != nil {
		t.Fatalf("AdvanceGroupRefCAS extra: %v", err)
	}
	code, sealFail, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/seal", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusConflict, sealFail)
	snap = v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snap.Stages[0].Status != model.StageVerifying {
		t.Fatalf("stage must remain verifying after failed CAS seal, got %s", snap.Stages[0].Status)
	}
	// 重新跑第一阶+二阶对齐新 HEAD 后 seal 通过，Stage done 且 Group 自动 ready_to_merge。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/checks/result", map[string]any{"passed": true}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/helper-review", map[string]any{
		"reviewed_commit_sha": extraSHA, "summary": "复检通过", "findings_pointer": "ref://review-e2e",
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, sealOK, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/seal", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, sealOK)
	snap = v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snap.Stages[0].Status != model.StageDone || snap.Group.Status != model.GroupReadyToMerge {
		t.Fatalf("after seal stage=%s group=%s", snap.Stages[0].Status, snap.Group.Status)
	}

	// 人工 0 Token merge：生成 merged ref + 同事务/队列持久 cleanup_jobs。
	code, gmerge, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups/"+gid+"/merge", map[string]any{"request_id": "req-v3-group-merge"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, gmerge)
	if gmerge["status"] != string(model.GroupMerged) {
		t.Fatalf("group merge status = %v", gmerge)
	}
	if got, err := h.server.mgitStore.ResolveRef(ctx, repoID, "refs/heads/maesgate/"+gid+"/merged"); err != nil || got != extraSHA {
		t.Fatalf("merged ref = %s err=%v, want %s", got, err, extraSHA)
	}

	code, jobsResp, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/cleanup-jobs?group_id="+gid+"&status=pending", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, jobsResp)
	jobs := jobsResp["jobs"].([]any)
	if len(jobs) == 0 {
		t.Fatal("expected pending cleanup_jobs after group merge")
	}
	// ACK cleanup job（幂等重复 ACK）。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+gid+"/ack", map[string]any{"node_id": "test-exec-node"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, ackedResp, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/cleanup-jobs?group_id="+gid+"&status=acked", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, ackedResp)
	if len(ackedResp["jobs"].([]any)) != 1 {
		t.Fatalf("expected 1 acked cleanup job, got %v", ackedResp)
	}

	// merged 终态拒接任何回写。
	for _, req := range [][2]string{
		{"POST", "/api/v1/v3/stages/" + sid + "/start"},
		{"POST", "/api/v1/v3/groups/" + gid + "/abandon"},
		{"POST", "/api/v1/v3/groups/" + gid + "/merge"},
		{"POST", "/api/v1/v3/stages/" + sid + "/reject"},
	} {
		c, _, _ := v3tDo(t, h, req[0], req[1], map[string]any{"reason": "x"}, v3tAdminHdr(cookie, csrf))
		if c < 400 {
			t.Fatalf("terminal merged group endpoint %s must reject, got %d", req[1], c)
		}
	}
	snap = v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snap.Group.Status != model.GroupMerged {
		t.Fatalf("group status mutated on terminal write: %s", snap.Group.Status)
	}

	// 持久 group_seq 游标连续性 + since_seq 断点续读。
	code, evResp, _ := v3tDo(t, h, http.MethodGet, fmt.Sprintf("/api/v1/v3/groups/%s/events?since_seq=0&limit=500", gid), nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, evResp)
	evs := evResp["events"].([]any)
	if len(evs) < 5 {
		t.Fatalf("too few group events: %d", len(evs))
	}
	for i, raw := range evs {
		ev := raw.(map[string]any)
		wantSeq := float64(i + 1)
		if ev["group_seq"].(float64) != wantSeq {
			t.Fatalf("group_seq gap at %d: got %v want %v", i, ev["group_seq"], wantSeq)
		}
	}
	midSeq := int64(evs[2].(map[string]any)["group_seq"].(float64))
	code, evTail, _ := v3tDo(t, h, http.MethodGet, fmt.Sprintf("/api/v1/v3/groups/%s/events?since_seq=%d", gid, midSeq), nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, evTail)
	tailEvents := evTail["events"].([]any)
	if len(tailEvents) != len(evs)-3 {
		t.Fatalf("since_seq=%d returned %d events, want %d", midSeq, len(tailEvents), len(evs)-3)
	}

	// SSE 流式读取事件游标。
	sseURL := h.http.URL + fmt.Sprintf("/api/v1/v3/groups/%s/events?stream=1&since_seq=0&max_events=3&timeout_ms=3000", gid)
	sseReq, _ := http.NewRequest(http.MethodGet, sseURL, nil)
	for k, v := range v3tAdminHdr(cookie, csrf) {
		sseReq.Header.Set(k, v)
	}
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := h.http.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("sse request: %v", err)
	}
	sseBody, _ := io.ReadAll(sseResp.Body)
	_ = sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.Contains(sseResp.Header.Get("Content-Type"), "text/event-stream") || strings.Count(string(sseBody), "event: group_event") < 3 {
		t.Fatalf("sse response invalid: status=%d body=%s", sseResp.StatusCode, sseBody)
	}

	// pending-actions 含游标；metrics 精确核对唤醒次数与审批轮次（排除非唤醒事件）。
	code, paResp, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/pending-actions", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, paResp)
	if paResp["last_seq"] == nil {
		t.Fatalf("pending-actions missing last_seq: %v", paResp)
	}
	code, mResp, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/metrics", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, mResp)
	expectedWakeups := 0
	for _, raw := range evs {
		evType := raw.(map[string]any)["event_type"].(string)
		switch evType {
		case "plan_batch_ready", "wave_ready_for_review", "architect_task_ready", "stage_verifying_ready", "stage_verify_escalated", "wave_exception", "wave_merge_escalated", "executor_question", "task_failed_escalated":
			expectedWakeups++
		}
	}
	if mResp["architect_wakeups"].(float64) != float64(expectedWakeups) {
		t.Fatalf("architect_wakeups = %v, want %d", mResp["architect_wakeups"], expectedWakeups)
	}
	// 本组共 1 轮 Gate 1 批审 + 1 轮 Gate 2 approve-wave = 2。
	if mResp["approval_rounds"].(float64) != 2 || mResp["gate1_rounds"].(float64) != 1 || mResp["gate2_rounds"].(float64) != 1 {
		t.Fatalf("approval rounds mismatch: gate1=%v gate2=%v total=%v", mResp["gate1_rounds"], mResp["gate2_rounds"], mResp["approval_rounds"])
	}
	if mResp["estimated_input_tokens"].(float64) <= 0 {
		t.Fatalf("estimated_input_tokens must be > 0: %v", mResp)
	}
	_ = commits
}

func mgitGroupBaseRefForTest(gid string) string {
	return "refs/heads/maesgate/" + gid + "/base"
}

// ---------------------------------------------------------------------------
// ② 纯架构师任务 architect-begin/finish CAS 推 group、architect-abort 重走 Gate 1、rework 作废 wave ref
// ---------------------------------------------------------------------------

func TestV3PureArchitectFlowAndRework(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()

	// A. 纯架构师单任务 Wave：begin -> 推 task commit -> finish 经 Hub CAS 推进 group -> 解锁后续执行器 Wave。
	gidA := "GV3ARCHA"
	repoA := "proj-v3-arch-a"
	baseA := v3tCommitFiles(t, h, repoA, "", map[string]string{"README.md": "init\n"})
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gidA, repoA, baseA, []dag.V3StageSpec{{
		StageID: "SA", Seq: 1, Title: "S", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{
			{TaskID: "ARCH-T1", Title: "arch", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1},
			{TaskID: "EXEC-NEXT", Title: "exec", AssigneeRole: model.AssigneeRoleExecutor, Wave: 2, WaveExecutor: "dsh", DependsOn: []string{"ARCH-T1"}},
		},
	}}))
	code, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SA/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snapA := v3tGetSnapshot(t, h, cookie, csrf, gidA)
	if v3tTaskByID(snapA, "ARCH-T1").Status != model.StatusReady {
		t.Fatalf("architect task after start-stage = %s, want ready", v3tTaskByID(snapA, "ARCH-T1").Status)
	}

	code, beginBody, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-T1/architect-begin", map[string]any{"session_id": "arch-sess-a"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, beginBody)
	var beginStart struct {
		Task *model.Task `json:"task"`
	}
	v3tBind(t, beginBody, &beginStart)
	if beginStart.Task.Status != model.StatusInProgress || beginStart.Task.ApprovalID == "" {
		t.Fatalf("architect-begin expected in_progress with approval credential, got %+v", beginStart.Task)
	}
	archSHA := v3tCommitFiles(t, h, repoA, baseA, map[string]string{"design.md": "# arch design\n"})
	code, finishBody, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-T1/architect-finish", map[string]any{
		"summary": "架构师独立完成设计文档", "verified_commit_sha": archSHA,
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, finishBody)
	if got, _ := h.server.mgitStore.ResolveRef(ctx, repoA, "refs/heads/maesgate/"+gidA+"/group"); got != archSHA {
		t.Fatalf("group ref after architect-finish = %s, want %s", got, archSHA)
	}
	snapA = v3tGetSnapshot(t, h, cookie, csrf, gidA)
	if v3tTaskByID(snapA, "ARCH-T1").Status != model.StatusDone || v3tWaveByNum(snapA, "SA", 1).Status != model.WaveDone {
		t.Fatalf("architect wave not done after finish: %+v", snapA.Waves)
	}
	if v3tTaskByID(snapA, "EXEC-NEXT").Status != model.StatusReady {
		t.Fatalf("next executor wave task should unlock to ready, got %s", v3tTaskByID(snapA, "EXEC-NEXT").Status)
	}
	if snapA.Stages[0].StageBaseSHA != baseA {
		t.Fatalf("stage_base_sha must stay locked: got %s want %s", snapA.Stages[0].StageBaseSHA, baseA)
	}

	// B. architect-abort --reassign executor：转纯执行器 Wave 回 staged，强制重走完整 Gate 1。
	gidB := "GV3ARCHB"
	repoB := "proj-v3-arch-b"
	baseB := v3tCommitFiles(t, h, repoB, "", map[string]string{"README.md": "init\n"})
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gidB, repoB, baseB, []dag.V3StageSpec{{
		StageID: "SB", Seq: 1, Title: "S", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "ARCH-B1", Title: "arch", AssigneeRole: model.AssigneeRoleArchitect, Wave: 1}},
	}}))
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SB/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/architect-begin", map[string]any{"session_id": "arch-sess-b"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, abortResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/architect-abort", map[string]any{
		"reassign": "executor", "wave_executor": "dsh",
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, abortResp)
	snapB := v3tGetSnapshot(t, h, cookie, csrf, gidB)
	wB := snapB.Waves[0]
	tB := snapB.Tasks[0]
	if wB.WaveRole != model.WaveRoleExecutor || wB.Status != model.WaveStaged || tB.AssigneeRole != model.AssigneeRoleExecutor || tB.ApprovalID != "" {
		t.Fatalf("unexpected wave/task after architect-abort: wave=%+v task=%+v", wB, tB)
	}
	// 重新启动 Stage 激活新执行器 Wave（stage_base_sha 不变）。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SB/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	// 未经 Gate 1 直接 start-execution 必须拒绝。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/start-execution", map[string]any{"session_id": "exec-sess-ab"}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusConflict, map[string]any{})
	// 走完整 Gate 1 -> 批审 -> start-execution 成功。
	v3tSubmitPlanAndApproveWave(t, h, cookie, csrf, []string{"ARCH-B1"}, wB.WaveID)
	code, seBody, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/start-execution", map[string]any{"session_id": "exec-sess-ab"}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusOK, seBody)

	// C. submit-verify + Wave 合并后 request-rework：作废 wave ref、重签新 approval_id 且 request_id 幂等。
	code, seAgain, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/start-execution", map[string]any{"session_id": "exec-sess-ab"}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusConflict, seAgain)
	cB := v3tCommitFiles(t, h, repoB, baseB, map[string]string{"fix.go": "package p\n"})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/verify", map[string]any{"verified_task_head_sha": cB}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wB.WaveID+"/merge", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	if _, err := h.server.mgitStore.ResolveRef(ctx, repoB, "refs/heads/maesgate/"+gidB+"/wave/SB/"+fmt.Sprint(wB.WaveNumber)); err != nil {
		t.Fatalf("expected wave ref to exist before rework: %v", err)
	}
	code, rwResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/rework", map[string]any{"reason": "发现边界缺陷", "request_id": "req-v3-rework-1"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, rwResp)
	newCredID, _ := rwResp["new_approval_id"].(string)
	if newCredID == "" || rwResp["status"] != string(model.StatusRework) {
		t.Fatalf("rework response expected new_approval_id and rework status: %v", rwResp)
	}
	if _, err := h.server.mgitStore.ResolveRef(ctx, repoB, "refs/heads/maesgate/"+gidB+"/wave/SB/"+fmt.Sprint(wB.WaveNumber)); err == nil {
		t.Fatal("wave ref must be invalidated (deleted) on request-rework")
	}
	// 幂等重放 rework：返回首次 new_approval_id，rework_count 不重复加。
	code, rwReplay, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/ARCH-B1/rework", map[string]any{"reason": "发现边界缺陷", "request_id": "req-v3-rework-1"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, rwReplay)
	if rwReplay["new_approval_id"] != newCredID {
		t.Fatalf("rework replay new_approval_id=%v, want %s", rwReplay["new_approval_id"], newCredID)
	}
	snapB = v3tGetSnapshot(t, h, cookie, csrf, gidB)
	if v3tTaskByID(snapB, "ARCH-B1").ReworkCount != 1 {
		t.Fatalf("rework_count after idempotent replay = %d, want 1", v3tTaskByID(snapB, "ARCH-B1").ReworkCount)
	}
}

// ---------------------------------------------------------------------------
// ③ 工作区预检 executor_offline / blocked_workspace 与 workspace continue 硬权限负样本
// ---------------------------------------------------------------------------

func TestV3WorkspacePreflightAndHumanContinueSecurity(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()
	gid := "GV3WS"
	repoID := "proj-v3-ws"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"README.md": "ws\n"})

	execID := "dsh-ws-exec"
	if _, err := h.server.executors.Register(ctx, model.ExecutorRecord{ExecutorID: execID, DisplayName: "ws exec", Kind: "dsh"}); err != nil {
		t.Fatalf("register executor: %v", err)
	}

	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: "SWS", Seq: 1, Title: "WS", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{
			{TaskID: "WS-T1", Title: "ws1", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: execID},
			{TaskID: "WS-T2", Title: "ws2", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: execID},
		},
	}}))
	code, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SWS/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	wid := snap.Waves[0].WaveID

	// a. 执行器离线：记 executor_offline 原因而非 blocked_workspace Wave 状态。
	if err := h.server.executors.MarkOffline(ctx, execID); err != nil {
		t.Fatalf("MarkOffline: %v", err)
	}
	code, pfOff, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/preflight", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, pfOff)
	if pfOff["status"] != "executor_offline" {
		t.Fatalf("offline preflight status = %v, want executor_offline", pfOff)
	}
	var offWave model.Wave
	v3tBind(t, pfOff["wave"], &offWave)
	if offWave.Status == model.WaveBlockedWorkspace {
		t.Fatalf("offline executor must not set wave blocked_workspace, got %s", offWave.Status)
	}

	// 执行器恢复在线但工作区校验失败（toplevel 与 workspace_root 不一致）→ blocked_workspace + 任务 blocked。
	if _, err := h.server.executors.Register(ctx, model.ExecutorRecord{ExecutorID: execID, DisplayName: "ws exec", Kind: "dsh"}); err != nil {
		t.Fatalf("re-register executor online: %v", err)
	}
	mBeforeWake := v3tGetMetrics(t, h, cookie, csrf, gid)
	code, pfBad, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/preflight", map[string]any{
		"folder_exists": true, "is_git_repo": true,
		"workspace_root": "/home/u/agent-taskhub/sub", "repo_toplevel": "/home/u/agent-taskhub",
		"folder_name": "agent-taskhub", "remote_url": "git@github.com:org/agent-taskhub.git", "has_remote": true,
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, pfBad)
	if pfBad["status"] != string(model.WaveBlockedWorkspace) {
		t.Fatalf("bad workspace preflight status = %v", pfBad)
	}
	snap = v3tGetSnapshot(t, h, cookie, csrf, gid)
	if snap.Waves[0].Status != model.WaveBlockedWorkspace || v3tTaskByID(snap, "WS-T1").Status != model.StatusBlocked || snap.Tasks[0].BlockedReason != "workspace_preflight" {
		t.Fatalf("expected blocked wave and tasks: wave=%+v task1=%+v", snap.Waves[0], snap.Tasks[0])
	}
	// workspace_preflight_failed 不得唤醒架构师（省额度语义红线）。
	mAfterWake := v3tGetMetrics(t, h, cookie, csrf, gid)
	if mAfterWake["architect_wakeups"].(float64) != mBeforeWake["architect_wakeups"].(float64) {
		t.Fatalf("workspace_preflight_failed must NOT wake architect: before=%v after=%v", mBeforeWake["architect_wakeups"], mAfterWake["architect_wakeups"])
	}

	// 构造一个非 workspace_preflight 原因的阻塞任务（确保人工继续只解锁 workspace_preflight 任务）。
	if _, err := h.server.store.DB().ExecContext(ctx, "UPDATE tasks SET blocked_reason = ? WHERE task_id = ?", "manual_other_block", "WS-T2"); err != nil {
		t.Fatalf("update task2 blocked_reason: %v", err)
	}

	continuePath := "/api/v1/v3/waves/" + wid + "/workspace/continue"
	// b1. executor Node Token 调 workspace continue → 硬拒 403。
	code, _, _ = v3tDo(t, h, http.MethodPost, continuePath, map[string]any{}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	// b2. architect Node Token 同样拒绝（只允许 Admin Session 或人工 Admin Key）。
	code, _, _ = v3tDo(t, h, http.MethodPost, continuePath, map[string]any{}, map[string]string{"Authorization": "Bearer " + h.archToken})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	// b3. Admin Session 缺 CSRF / 错 CSRF → 403。
	code, _, _ = v3tDo(t, h, http.MethodPost, continuePath, map[string]any{}, map[string]string{"Cookie": cookie})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, continuePath, map[string]any{}, map[string]string{"Cookie": cookie, "X-CSRF-Token": "wrong-csrf"})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	// 上述拒绝均不得改变 Wave 阻塞状态。
	if got := v3tGetSnapshot(t, h, cookie, csrf, gid).Waves[0].Status; got != model.WaveBlockedWorkspace {
		t.Fatalf("wave must stay blocked_workspace after unauthorized attempts, got %s", got)
	}

	// b4. 合法 Admin Session + CSRF → 200 原子解锁 Wave 和仅 workspace_preflight 任务；幂等重放返回首次结果。
	code, contOK, _ := v3tDo(t, h, http.MethodPost, continuePath, map[string]any{"request_id": "req-v3-ws-continue-1"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, contOK)
	snap = v3tGetSnapshot(t, h, cookie, csrf, gid)
	t1 := v3tTaskByID(snap, "WS-T1")
	t2 := v3tTaskByID(snap, "WS-T2")
	if snap.Waves[0].Status != model.WaveActive || t1.Status != model.StatusReady || t1.BlockedReason != "" {
		t.Fatalf("after continue wave=%s t1=%s(%s)", snap.Waves[0].Status, t1.Status, t1.BlockedReason)
	}
	if t2.Status != model.StatusBlocked || t2.BlockedReason != "manual_other_block" {
		t.Fatalf("non-preflight task must remain blocked: %+v", t2)
	}
	code, contReplay, _ := v3tDo(t, h, http.MethodPost, continuePath, map[string]any{"request_id": "req-v3-ws-continue-1"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, contReplay)

	// c. 显式人工管理员 Admin Key（Bearer 凭证，无 Cookie）也可继续另一个被工作区预检阻塞的 Wave。
	gid2 := "GV3WS2"
	sid2 := "SWS2"
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gid2, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: sid2, Seq: 1, Title: "WS2", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "WS2-T1", Title: "ws", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: execID}},
	}}))
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid2+"/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snap2 := v3tGetSnapshot(t, h, cookie, csrf, gid2)
	wid2 := snap2.Waves[0].WaveID
	// 先经一次在线失败预检置 blocked_workspace（缺目录）。
	code, pf2, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid2+"/preflight", map[string]any{"folder_exists": false}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, pf2)
	if pf2["status"] != string(model.WaveBlockedWorkspace) {
		t.Fatalf("expected wave2 blocked_workspace, got %v", pf2)
	}
	code, admKeyContinue, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid2+"/workspace/continue", map[string]any{}, map[string]string{"Authorization": "Bearer v3t-admin-secret-key"})
	v3tRequireCode(t, code, http.StatusOK, admKeyContinue)
	snap2 = v3tGetSnapshot(t, h, cookie, csrf, gid2)
	if snap2.Waves[0].Status != model.WaveActive || snap2.Tasks[0].Status != model.StatusReady {
		t.Fatalf("admin key workspace continue failed to unlock: wave=%s task=%s", snap2.Waves[0].Status, snap2.Tasks[0].Status)
	}
}

func v3tGetMetrics(t *testing.T, h *harness, cookie, csrf, gid string) map[string]any {
	t.Helper()
	code, body, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/metrics", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, body)
	return body
}

// ---------------------------------------------------------------------------
// ④ scope_exceeded 立即转 architect_fixing、修复波次补加、Wave 冲突与 resolve-escalation、abandoned 终态拒写
// ---------------------------------------------------------------------------

func TestV3AutoFixScopeExceededConflictAndAbandon(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()

	// A. 自动修复 scope_exceeded 立即转 architect_fixing + 补加修补 Wave 后 start-stage 不重算 stage_base_sha。
	gid := "GV3FIX"
	repoID := "proj-v3-fix"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"app.go": "package app\n", "shared.txt": "base\n"})
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: "SFIX", Seq: 1, Title: "Fix", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "FIX-T1", Title: "t1", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: "dsh"}},
	}}))
	code, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SFIX/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	wid := snap.Waves[0].WaveID
	v3tSubmitPlanAndApproveWave(t, h, cookie, csrf, []string{"FIX-T1"}, wid)
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/FIX-T1/start-execution", map[string]any{"session_id": "fix-sess-1"}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	c1 := v3tCommitFiles(t, h, repoID, baseSHA, map[string]string{"app.go": "package app\n// v1\n"})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/FIX-T1/verify", map[string]any{"verified_task_head_sha": c1}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/merge", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/approve", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	groupTip := h.server.v3GroupHead(ctx, repoID, gid)

	// 第一阶真实失败 → 进入 auto_fixing 并签发受限 stage_repair 凭据。
	code, chkFail, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SFIX/checks/result", map[string]any{
		"passed": false, "error_class": "execution_failure", "group_head_sha": groupTip,
		"failure_output": "app.go:1: assertion failed", "diff_files": []string{"app.go"},
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, chkFail)
	if chkFail["outcome"] != "auto_fixing" || chkFail["repair_approval_id"] == "" {
		t.Fatalf("expected auto_fixing with repair credential: %v", chkFail)
	}
	repairCredID := chkFail["repair_approval_id"].(string)

	// scope_exceeded → 立即转 architect_fixing（跳过剩余重试），吊销旧修复凭据并写 stage_verify_escalated。
	code, seResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SFIX/autofix/scope-exceeded", map[string]any{
		"requested_files": []string{"Makefile"}, "reason": "需要修改测试构建脚本 Makefile",
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, seResp)
	var seStage model.Stage
	v3tBind(t, seResp["stage"], &seStage)
	if seStage.Status != model.StageVerifyFailedFixing || seStage.FixSubStatus != model.StageFixArchitectFixing {
		t.Fatalf("scope_exceeded expected verify_failed_fixing(architect_fixing), got %s(%s)", seStage.Status, seStage.FixSubStatus)
	}
	if _, err := h.server.store.ValidateApprovalCredential(ctx, repairCredID, "", 0); err == nil {
		t.Fatal("old repair credential must be revoked after scope_exceeded")
	}

	// architect_fixing 允许追加修补 Wave，且 start-stage 后 stage_base_sha 仍为首次锁死的 baseSHA。
	code, appW, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SFIX/waves", map[string]any{
		"tasks": []dag.V3TaskSpec{{TaskID: "FIX-T2", Title: "repair wave", AssigneeRole: model.AssigneeRoleExecutor, WaveExecutor: "dsh"}},
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, appW)
	code, startFix, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SFIX/start", map[string]any{"base_sha": c1}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, startFix)
	var startedStage model.Stage
	v3tBind(t, startFix["stage"], &startedStage)
	if startedStage.Status != model.StageRunning || startedStage.StageBaseSHA != baseSHA {
		t.Fatalf("repair start-stage must preserve locked stage_base_sha=%s, got %+v", baseSHA, startedStage)
	}

	// B. Wave 真冲突合并：首次 conflict_resolving + wave_conflict 凭据，连败 2 次 blocked_exception，resolve-escalation retry 恢复。
	gidC := "GV3CONF"
	repoC := "proj-v3-conf"
	baseC := v3tCommitFiles(t, h, repoC, "", map[string]string{"shared.txt": "base\n"})
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gidC, repoC, baseC, []dag.V3StageSpec{{
		StageID: "SCONF", Seq: 1, Title: "Conf", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{
			{TaskID: "C-T1", Title: "c1", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: "dsh"},
			{TaskID: "C-T2", Title: "c2", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: "dsh"},
		},
	}}))
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SCONF/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snapC := v3tGetSnapshot(t, h, cookie, csrf, gidC)
	widC := snapC.Waves[0].WaveID
	v3tSubmitPlanAndApproveWave(t, h, cookie, csrf, []string{"C-T1", "C-T2"}, widC)
	for _, item := range [][2]string{{"C-T1", "from-T1\n"}, {"C-T2", "from-T2\n"}} {
		code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+item[0]+"/start-execution", map[string]any{"session_id": "sess-" + item[0]}, map[string]string{"Authorization": "Bearer " + h.execToken})
		v3tRequireCode(t, code, http.StatusOK, map[string]any{})
		sha := v3tCommitFiles(t, h, repoC, baseC, map[string]string{"shared.txt": item[1]})
		code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+item[0]+"/verify", map[string]any{"verified_task_head_sha": sha}, map[string]string{"Authorization": "Bearer " + h.execToken})
		v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	}
	code, m1, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+widC+"/merge", map[string]any{"session_id": "conf-sess-1"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, m1)
	if m1["status"] != string(model.WaveConflictResolving) || m1["conflict_approval_id"] == "" {
		t.Fatalf("expected conflict_resolving with conflict_approval_id: %v", m1)
	}
	code, m2, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+widC+"/merge", map[string]any{"session_id": "conf-sess-2"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, m2)
	if m2["status"] != string(model.WaveBlockedException) || m2["escalated"] != true {
		t.Fatalf("expected 2nd conflict to escalate to blocked_exception: %v", m2)
	}
	code, reResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+widC+"/resolve-escalation", map[string]any{"action": "retry"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, reResp)
	resMap := reResp["result"].(map[string]any)
	if resMap["conflict_approval_id"] == nil || resMap["conflict_approval_id"] == "" {
		t.Fatalf("resolve-escalation retry must reissue conflict_approval_id: %v", reResp)
	}

	// C. 人工 abandon-group 对离线节点立即入队清树（不死等 ACK），abandoned 终态拒写；delete-group 仅限 staged。
	gidAbn := "GV3ABN"
	repoAbn := "proj-v3-abn"
	baseAbn := v3tCommitFiles(t, h, repoAbn, "", map[string]string{"a.txt": "a\n"})
	// 先在 staged 组验证 delete-group 允许删除。
	gidDel := "GV3DEL"
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gidDel, repoAbn, baseAbn, []dag.V3StageSpec{{
		StageID: "SDEL", Seq: 1, Title: "D", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "DEL-T1", Title: "d", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1}},
	}}))
	code, delResp, _ := v3tDo(t, h, http.MethodDelete, "/api/v1/v3/groups/"+gidDel, nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, delResp)

	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gidAbn, repoAbn, baseAbn, []dag.V3StageSpec{{
		StageID: "SABN", Seq: 1, Title: "ABN", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "ABN-T1", Title: "a", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1}},
	}}))
	start := time.Now()
	code, abnResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups/"+gidAbn+"/abandon", map[string]any{
		"reason": "人工放弃", "node_ids": []string{"node-offline-dead-1", "node-offline-dead-2"},
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, abnResp)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("abandon-group must not block on offline nodes, took %v", time.Since(start))
	}
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SABN/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusConflict, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups/"+gidAbn+"/stages", map[string]any{"title": "x", "stage_verify_commands": []string{"go test ./..."}}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusConflict, map[string]any{})
	// 二次 abandon 也不得改写 abandoned 终态（返回 409）。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups/"+gidAbn+"/abandon", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusConflict, map[string]any{})
	snapAbn := v3tGetSnapshot(t, h, cookie, csrf, gidAbn)
	if snapAbn.Group.Status != model.GroupAbandoned {
		t.Fatalf("group status after abandon negative writes = %s", snapAbn.Group.Status)
	}
}

// ---------------------------------------------------------------------------
// GroupV3Metrics 精确口径单测：9 类唤醒事件精确计数，排除 workspace_preflight_failed 等
// ---------------------------------------------------------------------------

func TestV3GroupMetricsExactSemantics(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()
	gid := "GV3MET"
	repoID := "proj-v3-met"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"m.txt": "m\n"})
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: "SMET", Seq: 1, Title: "M", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "MET-T1", Title: "metric task", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1}},
	}}))

	// 记录基线唤醒数（建组本身写 group_created，非唤醒事件）。
	baseM := v3tGetMetrics(t, h, cookie, csrf, gid)
	baseWake := baseM["architect_wakeups"].(float64)

	wakeTypes := []string{
		"plan_batch_ready", "wave_ready_for_review", "architect_task_ready",
		"stage_verifying_ready", "stage_verify_escalated", "wave_exception",
		"wave_merge_escalated", "executor_question", "task_failed_escalated",
	}
	nonWakeTypes := []string{"workspace_preflight_failed", "stage_checks_passed", "plan_submitted", "group_created"}
	for _, et := range wakeTypes {
		for k := 0; k < 2; k++ { // 每类注入 2 条
			if _, err := h.server.store.AppendGroupEventTx(ctx, nil, model.GroupEvent{GroupID: gid, EventType: et, PayloadJSON: "{}"}); err != nil {
				t.Fatalf("append wakeup event: %v", err)
			}
		}
	}
	for _, et := range nonWakeTypes {
		for k := 0; k < 3; k++ {
			if _, err := h.server.store.AppendGroupEventTx(ctx, nil, model.GroupEvent{GroupID: gid, EventType: et, PayloadJSON: "{}"}); err != nil {
				t.Fatalf("append non-wakeup event: %v", err)
			}
		}
	}
	// 审批轮次：2 轮 Gate 1 + 3 轮 Gate 2 = 5。
	for i := 0; i < 2; i++ {
		_, _ = h.server.store.AppendGroupEventTx(ctx, nil, model.GroupEvent{GroupID: gid, EventType: "plan_batch_approved", PayloadJSON: "{}"})
	}
	for i := 0; i < 3; i++ {
		_, _ = h.server.store.AppendGroupEventTx(ctx, nil, model.GroupEvent{GroupID: gid, EventType: "wave_approved", PayloadJSON: "{}"})
	}

	m := v3tGetMetrics(t, h, cookie, csrf, gid)
	if got := m["architect_wakeups"].(float64) - baseWake; got != float64(2*len(wakeTypes)) {
		t.Fatalf("ArchitectWakeups delta = %v, want %d (must exclude workspace_preflight_failed etc.)", got, 2*len(wakeTypes))
	}
	if got := m["approval_rounds"].(float64); got != 5 {
		t.Fatalf("ApprovalRounds = %v, want 5", got)
	}
	mObj := m["metrics"].(map[string]any)
	if mObj["estimated_input_tokens"].(float64) <= 0 {
		t.Fatalf("estimated_input_tokens must be positive: %v", mObj["estimated_input_tokens"])
	}
}
