package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/model"
)

// ============================================================================
// Phase 3 双端实时状态中心 / 确定性恢复提示词 / 收口面板 / 清理队列测试
// ============================================================================

func v3pGetPresence(t *testing.T, h *harness, cookie, csrf, gid string) map[string]any {
	t.Helper()
	code, body, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/presence", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, body)
	return body
}

func v3pPresenceTask(t *testing.T, body map[string]any, tid string) map[string]any {
	t.Helper()
	list, ok := body["tasks"].([]any)
	if !ok {
		t.Fatalf("presence tasks missing: %v", body)
	}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item != nil && item["task_id"] == tid {
			return item
		}
	}
	t.Fatalf("task %s not in presence: %v", tid, body)
	return nil
}

func v3pPresenceExecutor(t *testing.T, body map[string]any, execID string) map[string]any {
	t.Helper()
	list, ok := body["executors"].([]any)
	if !ok {
		t.Fatalf("presence executors missing: %v", body)
	}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item != nil && item["executor_id"] == execID {
			return item
		}
	}
	t.Fatalf("executor %s not in presence: %v", execID, body)
	return nil
}

func v3pFindCommand(t *testing.T, panel map[string]any, mode string) map[string]any {
	t.Helper()
	list, ok := panel["commands"].([]any)
	if !ok {
		t.Fatalf("landing-panel commands missing: %v", panel)
	}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item != nil && item["mode"] == mode {
			return item
		}
	}
	t.Fatalf("command mode %s not found: %v", mode, panel)
	return nil
}

// v3pMergedGroup 通过完整 v3 正向链路把单个执行器任务的大组推进到 merged。
func v3pMergedGroup(t *testing.T, h *harness, cookie, csrf, gid, repoID, baseSHA string, files map[string]string) string {
	t.Helper()
	tid := gid + "-T1"
	sid := gid + "-S1"
	createBody := v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: sid, Seq: 1, Title: "stage " + gid, StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: tid, Title: "task " + gid, AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: "dsh"}},
	}})
	v3tCreateGroupOK(t, h, cookie, csrf, createBody)
	code, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	wid := v3tWaveID(t, h, cookie, csrf, gid, sid, 1)
	v3tSubmitPlanAndApproveWave(t, h, cookie, csrf, []string{tid}, wid)
	code, startResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/start-execution", map[string]any{"session_id": "sess-" + tid}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusOK, startResp)
	csha := v3tCommitFiles(t, h, repoID, baseSHA, files)
	code, vresp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/verify", map[string]any{"verified_task_head_sha": csha}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusOK, vresp)
	code, mergeResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/merge", map[string]any{"request_id": "req-v3p-wmerge-" + gid}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, mergeResp)
	waveSHA, _ := mergeResp["wave_commit_sha"].(string)
	if waveSHA == "" {
		t.Fatalf("wave merge returned no wave_commit_sha: %v", mergeResp)
	}
	code, appResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/approve", map[string]any{"request_id": "req-v3p-wave-" + gid}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, appResp)
	code, chk, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/checks/result", map[string]any{"passed": true}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, chk)
	code, hr, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/helper-review", map[string]any{"reviewed_commit_sha": waveSHA, "summary": "ok", "findings_pointer": "ref://presence-review"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, hr)
	code, sealed, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/seal", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, sealed)
	code, gm, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups/"+gid+"/merge", map[string]any{"request_id": "req-v3p-gmerge-" + gid}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, gm)
	if gm["status"] != string(model.GroupMerged) {
		t.Fatalf("group merge status = %v", gm)
	}
	_ = snap
	return waveSHA
}

// TestV3PresenceStatesWatchRecoveryPrompts 覆盖双端状态推导、watcher 登记、
// 暂态掉线仅发 UI presence_updated 不写语义唤醒事件、恢复提示词携带持久 since_seq。
func TestV3PresenceStatesWatchRecoveryPrompts(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()
	gid := "GPRES"
	repoID := "proj-pres"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"README.md": "pres\n"})
	execID := "dsh-pres-exec"
	if _, err := h.server.executors.Register(ctx, model.ExecutorRecord{ExecutorID: execID, DisplayName: "pres exec", Kind: "dsh"}); err != nil {
		t.Fatalf("register executor: %v", err)
	}
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: "SPRES", Seq: 1, Title: "Pres", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{
			{TaskID: "PRES-T1", Title: "pres1", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: execID},
			{TaskID: "PRES-T2", Title: "pres2", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: execID},
		},
	}}))

	// 1) 初始 presence：管理员交互后架构师状态 active；执行器为 waiting_gate。
	p0 := v3pGetPresence(t, h, cookie, csrf, gid)
	arch0, _ := p0["architect"].(map[string]any)
	if arch0 == nil || arch0["status"] != string(model.ArchitectPresenceActive) {
		t.Fatalf("architect status after admin interaction = %v, want active", arch0)
	}
	if int(arch0["connected_watchers"].(float64)) != 0 {
		t.Fatalf("no watch stream yet, connected_watchers = %v", arch0["connected_watchers"])
	}
	exec0 := v3pPresenceExecutor(t, p0, execID)
	if exec0["status"] != string(model.ExecutorRuntimeWaitingGate) {
		t.Fatalf("executor initial status = %v, want waiting_gate", exec0["status"])
	}

	// start-stage 后任务 ready，仍应为 waiting_gate。
	code, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SPRES/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	wid := snap.Waves[0].WaveID

	// 递交计划并批准 → 任务 approved（等待开工），可继续但健康租约尚未建立。
	execPresTok := makeTestNodeToken(t, h, "node-pres-exec", RoleExecutor, execID)
	for i, tid := range []string{"PRES-T1", "PRES-T2"} {
		code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/plan", map[string]any{
			"files":    []string{fmt.Sprintf("src_%s.go", tid)},
			"commands": []string{"go test ./..."},
			"summary":  fmt.Sprintf("plan %d", i+1),
		}, map[string]string{"Authorization": "Bearer " + execPresTok})
		v3tRequireCode(t, code, http.StatusOK, body)
	}
	code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/approve-plans", map[string]any{
		"request_id": "req-approve-plans-" + wid,
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, body)
	// 非绑定执行器调 start-execution 必须被 403 拦截。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/PRES-T1/start-execution", map[string]any{"session_id": "sess-bad"}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	// 仅对 T1 开工建立健康单活租约，T2 保持 approved。
	code, startResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/PRES-T1/start-execution", map[string]any{"session_id": "sess-pres-t1"}, map[string]string{"Authorization": "Bearer " + execPresTok})
	v3tRequireCode(t, code, http.StatusOK, startResp)

	p1 := v3pGetPresence(t, h, cookie, csrf, gid)
	arch1, _ := p1["architect"].(map[string]any)
	maxSeq := int64(p1["last_group_seq"].(float64))
	if maxSeq <= 0 {
		t.Fatalf("last_group_seq must be > 0, got %v", maxSeq)
	}
	prompt, _ := arch1["recovery_prompt"].(string)
	if !strings.Contains(prompt, "since_seq="+fmt.Sprint(maxSeq)) || !strings.Contains(prompt, "--group "+gid) || !strings.Contains(prompt, "--since-seq "+fmt.Sprint(maxSeq)) {
		t.Fatalf("architect recovery prompt must carry persistent since_seq and watch cmd: %s", prompt)
	}
	if !strings.Contains(prompt, "SPRES") {
		t.Fatalf("architect recovery prompt must carry current stage_id: %s", prompt)
	}
	if summary, _ := arch1["pending_summary"].(string); summary == "" {
		t.Fatalf("pending_summary must not be empty")
	}
	exec1 := v3pPresenceExecutor(t, p1, execID)
	if exec1["status"] != string(model.ExecutorRuntimeRunning) {
		t.Fatalf("executor status after start-execution = %v, want running", exec1["status"])
	}
	t1 := v3pPresenceTask(t, p1, "PRES-T1")
	if t1["can_nudge"] != true || t1["can_trigger_continue"] != true {
		t.Fatalf("in_progress task must allow nudge/continue: %v", t1)
	}
	if rp, _ := t1["recovery_prompt"].(string); !strings.Contains(rp, "PRES-T1") {
		t.Fatalf("task recovery prompt must carry task_id: %s", rp)
	}
	if execPrompt, _ := exec1["recovery_prompt"].(string); !strings.Contains(execPrompt, execID) {
		t.Fatalf("executor recovery prompt must carry executor_id: %s", execPrompt)
	}

	// 2) 打开架构师 watch SSE → connected_watching；关闭后恢复 active/offline。
	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, h.http.URL+"/api/v1/v3/groups/"+gid+"/events?stream=1&since_seq=0&timeout_ms=5000", nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	for k, v := range v3tAdminHdr(cookie, csrf) {
		req.Header.Set(k, v)
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("open group SSE: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	deadline := time.Now().Add(3 * time.Second)
	connected := false
	for time.Now().Before(deadline) {
		p := v3pGetPresence(t, h, cookie, csrf, gid)
		a, _ := p["architect"].(map[string]any)
		if int(a["connected_watchers"].(float64)) >= 1 && a["status"] == string(model.ArchitectPresenceConnectedWatching) {
			connected = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !connected {
		t.Fatalf("architect presence did not become connected_watching while watch stream open")
	}
	cancel()

	// 3) 暂态掉线只发布 UI/group presence_updated SSE 帧，不写语义唤醒事件、不增已存事件。
	beforeMetrics := v3tGetMetrics(t, h, cookie, csrf, gid)
	beforeWakeups := beforeMetrics["architect_wakeups"].(float64)
	sub := h.server.hub.subscribe("group:" + gid)
	defer h.server.hub.unsubscribe("group:"+gid, sub)
	h.server.publishPresenceUpdated(gid, "transient_offline")
	gotPresenceFrame := false
	for {
		select {
		case f, ok := <-sub.frames:
			if !ok {
				break
			}
			if f.name == "presence_updated" {
				gotPresenceFrame = true
			}
			if f.name == "wake_session" {
				t.Fatalf("transient offline must never publish wake_session")
			}
		case <-time.After(300 * time.Millisecond):
			goto frameLoopDone
		}
	}
frameLoopDone:
	if !gotPresenceFrame {
		t.Fatalf("expected presence_updated UI frame on transient offline")
	}
	afterMetrics := v3tGetMetrics(t, h, cookie, csrf, gid)
	if afterMetrics["architect_wakeups"].(float64) != beforeWakeups {
		t.Fatalf("transient offline must not change architect_wakeups: before=%v after=%v", beforeWakeups, afterMetrics["architect_wakeups"])
	}
	var groupEventsBefore, groupEventsAfter int
	_ = h.server.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM group_events WHERE group_id = ?`, gid).Scan(&groupEventsBefore)
	h.server.publishPresenceUpdated(gid, "transient_offline")
	_ = h.server.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM group_events WHERE group_id = ?`, gid).Scan(&groupEventsAfter)
	if groupEventsAfter != groupEventsBefore {
		t.Fatalf("presence transient update must not write group_events: before=%d after=%d", groupEventsBefore, groupEventsAfter)
	}

	// 4) 执行器被标记离线时 presence 为 offline 且带 active_task_ids。
	if err := h.server.executors.MarkOffline(ctx, execID); err != nil {
		t.Fatalf("MarkOffline: %v", err)
	}
	pOff := v3pGetPresence(t, h, cookie, csrf, gid)
	execOff := v3pPresenceExecutor(t, pOff, execID)
	if execOff["status"] != string(model.ExecutorRuntimeOffline) {
		t.Fatalf("executor offline status = %v, want offline", execOff["status"])
	}
	if active, ok := execOff["active_task_ids"].([]any); !ok || len(active) == 0 {
		t.Fatalf("offline executor must keep active_task_ids for continue: %v", execOff)
	}
	if _, err := h.server.executors.Register(ctx, model.ExecutorRecord{ExecutorID: execID, DisplayName: "pres exec", Kind: "dsh"}); err != nil {
		t.Fatalf("re-register executor: %v", err)
	}

	// 5) 全局 presence 端点契约。
	code, global, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/presence", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, global)
	if groups, ok := global["groups"].([]any); !ok || len(groups) == 0 {
		t.Fatalf("global presence missing groups: %v", global)
	}
	if _, ok := global["architect"].(map[string]any); !ok {
		t.Fatalf("global presence missing architect: %v", global)
	}
}

// TestV3NudgeLeaseDedupAndTriggerContinue 覆盖 nudge/trigger-continue 单活租约去重与权限。
func TestV3NudgeLeaseDedupAndTriggerContinue(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()
	gid := "GNUDGE"
	repoID := "proj-nudge"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"README.md": "nudge\n"})
	execID := "dsh-nudge-exec"
	if _, err := h.server.executors.Register(ctx, model.ExecutorRecord{ExecutorID: execID, DisplayName: "nudge exec", Kind: "dsh"}); err != nil {
		t.Fatalf("register executor: %v", err)
	}
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: "SNUDGE", Seq: 1, Title: "Nudge", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "NUDGE-T1", Title: "nudge", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: execID}},
	}}))
	code, _, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/SNUDGE/start", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	wid := snap.Waves[0].WaveID
	execNudgeTok := makeTestNodeToken(t, h, "node-nudge-exec", RoleExecutor, execID)
	code, planResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/NUDGE-T1/plan", map[string]any{
		"files": []string{"src_NUDGE-T1.go"}, "commands": []string{"go test ./..."}, "summary": "plan 1",
	}, map[string]string{"Authorization": "Bearer " + execNudgeTok})
	v3tRequireCode(t, code, http.StatusOK, planResp)
	code, appResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+wid+"/approve-plans", map[string]any{
		"request_id": "req-approve-plans-" + wid,
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, appResp)
	code, startResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/NUDGE-T1/start-execution", map[string]any{"session_id": "sess-nudge-t1"}, map[string]string{"Authorization": "Bearer " + execNudgeTok})
	v3tRequireCode(t, code, http.StatusOK, startResp)

	// 执行器 Token 调 nudge → 403。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/NUDGE-T1/nudge", map[string]any{}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})

	// 任务持有健康活跃租约 → nudge 幂等去重，不增加 nudge_count。
	code, d1, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/NUDGE-T1/nudge", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, d1)
	if d1["deduped"] != true || d1["cooldown"] != true {
		t.Fatalf("healthy lease nudge must be deduped: %v", d1)
	}
	state, err := h.server.engine.GetRuntimeState(ctx, "NUDGE-T1")
	if err != nil {
		t.Fatalf("GetRuntimeState: %v", err)
	}
	if state.NudgeCount != 0 {
		t.Fatalf("deduped nudge must not increment nudge_count, got %d", state.NudgeCount)
	}

	// 吊销租约后 nudge 下发恢复信号并递增 nudge_count。
	if err := h.server.store.RevokeSessionLease(ctx, "NUDGE-T1"); err != nil {
		t.Fatalf("RevokeSessionLease: %v", err)
	}
	code, d2, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/NUDGE-T1/nudge", map[string]any{"message": "请重试"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, d2)
	if d2["deduped"] != false {
		t.Fatalf("expired lease must allow nudge: %v", d2)
	}
	if d2["nudge_count"].(float64) < 1 {
		t.Fatalf("nudge_count after nudge = %v", d2["nudge_count"])
	}

	// trigger-continue 同样生效（租约已吊销）。
	code, c1, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/NUDGE-T1/trigger-continue", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, c1)
	if c1["action"] != "trigger-continue" || c1["deduped"] != false {
		t.Fatalf("trigger-continue response unexpected: %v", c1)
	}
}

// TestV3LandingPanelUnlandedAndCommandRecommendation 覆盖多未收口 merged 告警、
// diff 统计与探针在线/离线/脏区/分叉场景的命令推荐切换。
func TestV3LandingPanelUnlandedAndCommandRecommendation(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()
	repoID := "proj-landing"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"README.md": "landing\n"})
	g1 := "GLP-L1"
	g2 := "GLP-L2"
	v3pMergedGroup(t, h, cookie, csrf, g1, repoID, baseSHA, map[string]string{"a_l1.go": "package p\n"})
	v3pMergedGroup(t, h, cookie, csrf, g2, repoID, baseSHA, map[string]string{"a_l2.go": "package p\n"})
	t.Cleanup(func() {
		v3pProbeCache.Delete(v3pProbeCacheKey(h.server, g1))
		v3pProbeCache.Delete(v3pProbeCacheKey(h.server, g2))
	})

	panelPath := "/api/v1/v3/groups/" + g2 + "/landing-panel"
	code, panel0, _ := v3tDo(t, h, http.MethodGet, panelPath, nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, panel0)
	if panel0["merged_ref"] != "refs/heads/maesgate/"+g2+"/merged" {
		t.Fatalf("merged_ref = %v", panel0["merged_ref"])
	}
	if sha, _ := panel0["merged_commit_sha"].(string); sha == "" {
		t.Fatalf("merged_commit_sha must not be empty: %v", panel0)
	}
	if panel0["base_ref"] != "refs/heads/maesgate/"+g2+"/base" {
		t.Fatalf("base_ref = %v", panel0["base_ref"])
	}
	if panel0["probe_status"] != "offline" {
		t.Fatalf("probe_status without probe = %v, want offline", panel0["probe_status"])
	}
	ds, _ := panel0["diff_stats"].(map[string]any)
	if ds == nil || ds["files_changed"].(float64) < 1 {
		t.Fatalf("diff_stats must count changed files: %v", ds)
	}
	if ds["diff_url"] != "/api/v1/groups/"+g2+"/diff" {
		t.Fatalf("diff_url = %v", ds["diff_url"])
	}
	unlanded, _ := panel0["unlanded_merged_groups"].([]any)
	if len(unlanded) != 2 {
		t.Fatalf("unlanded_merged_groups = %d, want 2: %v", len(unlanded), panel0)
	}
	orderByID := map[string]int{}
	for _, raw := range unlanded {
		item, _ := raw.(map[string]any)
		orderByID[item["group_id"].(string)] = int(item["recommended_order"].(float64))
	}
	if orderByID[g1] != 1 || orderByID[g2] != 2 {
		t.Fatalf("recommended order must ascend by merged_at/group_id: %v", orderByID)
	}
	// 探针离线：强制推荐 fetch-only，merge 不安全。
	if v3pFindCommand(t, panel0, "merge")["recommended"] != false || v3pFindCommand(t, panel0, "fetch-only")["recommended"] != true {
		t.Fatalf("offline probe must recommend fetch-only: %v", panel0["commands"])
	}

	probePath := "/api/v1/v3/groups/" + g2 + "/architect-probe"
	// 非法 head_sha 必须 400。
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": "zzz!"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusBadRequest, map[string]any{})
	// 探针在线且干净未分叉：推荐 merge。
	code, pr, _ := v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": baseSHA, "dirty": false, "diverged_from_base": false, "probed_at": model.Now()}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, pr)
	code, panelClean, _ := v3tDo(t, h, http.MethodGet, panelPath, nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, panelClean)
	if panelClean["probe_status"] != "online" {
		t.Fatalf("probe_status after report = %v, want online", panelClean["probe_status"])
	}
	mp := panelClean["architect_probe"].(map[string]any)
	if mp["branch"] != "main" || mp["dirty"] != false || mp["diverged_from_base"] != false {
		t.Fatalf("architect_probe snapshot mismatch: %v", mp)
	}
	if v3pFindCommand(t, panelClean, "merge")["recommended"] != true || v3pFindCommand(t, panelClean, "merge")["safe"] != true {
		t.Fatalf("clean online probe must recommend merge: %v", panelClean["commands"])
	}
	if v3pFindCommand(t, panelClean, "fetch-only")["recommended"] != false {
		t.Fatalf("clean online probe must not recommend fetch-only")
	}
	// 探针脏区：强制推荐 fetch-only，merge 不安全。
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": baseSHA, "dirty": true, "diverged_from_base": false, "probed_at": model.Now()}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, panelDirty, _ := v3tDo(t, h, http.MethodGet, panelPath, nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, panelDirty)
	if v3pFindCommand(t, panelDirty, "merge")["safe"] != false || v3pFindCommand(t, panelDirty, "merge")["recommended"] != false || v3pFindCommand(t, panelDirty, "fetch-only")["recommended"] != true {
		t.Fatalf("dirty probe must force fetch-only: %v", panelDirty["commands"])
	}
	// 探针分叉：同样强制推荐 fetch-only。
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": baseSHA, "dirty": false, "diverged_from_base": true, "probed_at": model.Now()}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, panelDiv, _ := v3tDo(t, h, http.MethodGet, panelPath, nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, panelDiv)
	if v3pFindCommand(t, panelDiv, "merge")["recommended"] != false || v3pFindCommand(t, panelDiv, "fetch-only")["recommended"] != true {
		t.Fatalf("diverged probe must force fetch-only: %v", panelDiv["commands"])
	}
	// 探针权限：executor Token 调 architect-probe → 403。
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": baseSHA, "probed_at": model.Now()}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	_ = ctx
}

// TestV3CleanupQueueGroupQueryAndRetry 覆盖按组清理队列查询（带复合 job_id）与重试。
func TestV3CleanupQueueGroupQueryAndRetry(t *testing.T) {
	h, cookie, csrf := v3tSetup(t)
	ctx := context.Background()
	gid := "GCLN"
	repoID := "proj-cleanup"
	baseSHA := v3tCommitFiles(t, h, repoID, "", map[string]string{"README.md": "clean\n"})
	v3tCreateGroupOK(t, h, cookie, csrf, v3tCreateGroupBody(gid, repoID, baseSHA, []dag.V3StageSpec{{
		StageID: "SCLN", Seq: 1, Title: "Clean", StageVerifyCommands: []string{"go test ./..."},
		Tasks: []dag.V3TaskSpec{{TaskID: "CLN-T1", Title: "clean", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: "dsh"}},
	}}))
	key, err := h.server.CleanupSigningKey()
	if err != nil {
		t.Fatalf("CleanupSigningKey: %v", err)
	}
	jobs := []model.CleanupJob{
		{GroupID: gid, NodeID: "node-a", Signature: SignCleanupJobSignature(key, gid, "node-a"), Status: model.CleanupJobPending},
		{GroupID: gid, NodeID: "node-b", Signature: SignCleanupJobSignature(key, gid, "node-b"), Status: model.CleanupJobPending},
	}
	if err := h.server.store.EnqueueCleanupJobsTx(ctx, nil, jobs); err != nil {
		t.Fatalf("EnqueueCleanupJobsTx: %v", err)
	}
	code, list1, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/cleanup-jobs", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, list1)
	items, _ := list1["jobs"].([]any)
	if len(items) != 2 {
		t.Fatalf("group cleanup jobs = %d, want 2: %v", len(items), list1)
	}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		wantID := item["group_id"].(string) + ":" + item["node_id"].(string)
		if item["job_id"] != wantID {
			t.Fatalf("job_id = %v, want %s", item["job_id"], wantID)
		}
	}

	// 令 node-a 作业失败后重试 → 重新入队 pending 且立即到期。
	if _, err := h.server.store.DB().ExecContext(ctx, `UPDATE cleanup_jobs SET status = ?, attempts = 2, last_error = ? WHERE group_id = ? AND node_id = ?`, string(model.CleanupJobFailed), "boom", gid, "node-a"); err != nil {
		t.Fatalf("mark cleanup job failed: %v", err)
	}
	// executor Token 调 retry → 403。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+gid+":node-a/retry", map[string]any{}, map[string]string{"Authorization": "Bearer " + h.execToken})
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	code, retryResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+gid+":node-a/retry", map[string]any{"reason": "manual retry"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, retryResp)
	if retryResp["requeued"] != true || retryResp["status"] != string(model.CleanupJobPending) {
		t.Fatalf("retry response unexpected: %v", retryResp)
	}
	code, list2, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/cleanup-jobs", nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, list2)
	foundA := false
	for _, raw := range list2["jobs"].([]any) {
		item, _ := raw.(map[string]any)
		if item["node_id"] == "node-a" {
			foundA = true
			if item["status"] != string(model.CleanupJobPending) || item["next_retry_at"] != "" {
				t.Fatalf("retried job must be pending due now: %v", item)
			}
		}
	}
	if !foundA {
		t.Fatalf("node-a job missing after retry: %v", list2)
	}

	// 非法 job_id 格式 → 400；已 ACK 的作业重试 → 409。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/bad-format/retry", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusBadRequest, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+gid+"/ack", map[string]any{"node_id": "node-a"}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+gid+":node-a/retry", map[string]any{}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusConflict, map[string]any{})

	// 全局 cleanup-jobs 列表同样附带复合 job_id。
	code, allResp, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/cleanup-jobs?group_id="+gid, nil, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, allResp)
	for _, raw := range allResp["jobs"].([]any) {
		item, _ := raw.(map[string]any)
		if id, _ := item["job_id"].(string); !strings.Contains(id, ":") {
			t.Fatalf("global cleanup list missing composite job_id: %v", item)
		}
	}
}
