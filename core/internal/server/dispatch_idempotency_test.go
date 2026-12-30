package server

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func drainLaunchFrames(sub *subscriber, wait time.Duration) []frame {
	out := make([]frame, 0)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case f := <-sub.frames:
			if f.name == "launch_session" {
				out = append(out, f)
			}
		case <-timer.C:
			return out
		}
	}
}

// TestStartGroupThenImmediateDispatchTasksIsIdempotent 复现线上问题：
// start_group 刚下发首波 Wave 1、执行器尚未回写 session_id 的瞬间，立刻补调
// dispatch_tasks(task_ids=[T01]) / 无 task_ids / 单任务 /tasks/T01/dispatch，
// 服务端必须全部幂等跳过，绝不重复广播 launch_session。
func TestStartGroupThenImmediateDispatchTasksIsIdempotent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	sub, err := h.server.launcher.Subscribe(ctx, "dsh")
	if err != nil {
		t.Fatalf("subscribe launcher: %v", err)
	}
	defer func() { _ = h.server.launcher.Unsubscribe(ctx, sub) }()

	groupID := "G-IDEM-1"
	t1ID := groupID + "-T01"
	t2ID := groupID + "-T02"
	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              "base-sha",
		"title":                    "Idempotency Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{"task_id": t1ID, "title": "Wave 1", "depends_on": []string{}},
			{"task_id": t2ID, "title": "Wave 2", "depends_on": []string{t1ID}},
		},
	}, http.StatusCreated)

	// 1. start_group 自动派发首波 T01。
	started := h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", h.archToken, nil, http.StatusOK)
	launched, _ := started["launched"].([]any)
	if len(launched) != 1 || launched[0] != t1ID {
		t.Fatalf("start_group launched = %v, want [%s]", started["launched"], t1ID)
	}
	firstFrames := drainLaunchFrames(sub.sub, 50*time.Millisecond)
	if len(firstFrames) != 1 {
		t.Fatalf("start_group launch frames = %d, want 1", len(firstFrames))
	}

	// 2. 紧接着（session_id 仍为空！）显式传 task_ids=[T01] 调 dispatch_tasks：必须幂等跳过。
	dupExplicit := h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/dispatch", h.archToken, map[string]any{
		"task_ids": []string{t1ID, t1ID},
	}, http.StatusOK)
	if disp, _ := dupExplicit["dispatched"].([]any); len(disp) != 0 {
		t.Fatalf("explicit duplicate dispatch returned dispatched=%v, want empty", disp)
	}
	if skipped, _ := dupExplicit["skipped"].([]any); len(skipped) != 1 {
		t.Fatalf("explicit duplicate dispatch skipped=%v, want 1 entry", skipped)
	}

	// 3. 无 task_ids 调 dispatch_tasks：同样幂等跳过。
	dupAuto := h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/dispatch", h.archToken, map[string]any{}, http.StatusOK)
	if disp, _ := dupAuto["dispatched"].([]any); len(disp) != 0 {
		t.Fatalf("group duplicate dispatch returned dispatched=%v, want empty", disp)
	}

	// 4. 单任务 POST /api/v1/tasks/T01/dispatch：同样幂等跳过。
	dupSingle := h.mustDo(http.MethodPost, "/api/v1/tasks/"+t1ID+"/dispatch", h.archToken, map[string]any{}, http.StatusOK)
	if dupSingle["already_dispatched"] != true {
		t.Fatalf("single duplicate dispatch = %v, want already_dispatched=true", dupSingle)
	}

	extraFrames := drainLaunchFrames(sub.sub, 60*time.Millisecond)
	if len(extraFrames) != 0 {
		t.Fatalf("duplicate dispatches unexpectedly emitted %d launch_session frames", len(extraFrames))
	}
}

// TestConcurrentDispatchTasksEmitsSingleLaunch 验证并发下多次同时 dispatch 同一刚解锁任务，
// 在 dispatchMu 保护下仅会广播一次 launch_session。
func TestConcurrentDispatchTasksEmitsSingleLaunch(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	sub, err := h.server.launcher.Subscribe(ctx, "dsh")
	if err != nil {
		t.Fatalf("subscribe launcher: %v", err)
	}
	defer func() { _ = h.server.launcher.Unsubscribe(ctx, sub) }()

	groupID := "G-IDEM-2"
	t1ID := groupID + "-T01"
	t2ID := groupID + "-T02"
	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              "base-sha",
		"title":                    "Concurrent Dispatch Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{"task_id": t1ID, "title": "Wave 1", "depends_on": []string{}},
			{"task_id": t2ID, "title": "Wave 2", "depends_on": []string{t1ID}},
		},
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", h.archToken, nil, http.StatusOK)
	_ = drainLaunchFrames(sub.sub, 50*time.Millisecond)

	// 完成 T1，使 T2 进入 ready（gated 模式等待显式 dispatch）。
	h.finishTask(groupID, t1ID, "sess-t1")
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+t1ID+"/approve-delivery", h.archToken, map[string]any{"summary": "done"}, http.StatusOK)

	const workers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	totalDispatched := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, body := h.do(http.MethodPost, "/api/v1/groups/"+groupID+"/dispatch", h.archToken, map[string]any{
				"task_ids": []string{t2ID},
			})
			if code != http.StatusOK {
				t.Errorf("concurrent dispatch status = %d (%v)", code, body)
				return
			}
			if disp, _ := body["dispatched"].([]any); len(disp) > 0 {
				mu.Lock()
				totalDispatched += len(disp)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if totalDispatched != 1 {
		t.Fatalf("total dispatched across %d concurrent calls = %d, want 1", workers, totalDispatched)
	}
	frames := drainLaunchFrames(sub.sub, 80*time.Millisecond)
	if len(frames) != 1 {
		t.Fatalf("concurrent dispatch emitted %d launch_session frames, want 1", len(frames))
	}
}

// TestLaunchLeaseRejectsAlreadyBoundTask 验证任务已绑定 session_id 后，
// 任何迟到或重放的 launch-lease 请求一律返回 409 already_bound。
func TestLaunchLeaseRejectsAlreadyBoundTask(t *testing.T) {
	h := newHarness(t)
	groupID := "G-IDEM-3"
	taskID := h.createGroup(groupID)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", h.archToken, nil, http.StatusOK)

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/launch-lease", h.archToken, map[string]any{
		"instance_id": "inst-1",
		"executor_id": "dsh",
	}, http.StatusOK)

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-bound", h.archToken, map[string]any{
		"session_id":  "sess-bound-1",
		"instance_id": "inst-1",
	}, http.StatusOK)

	code, body := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/launch-lease", h.archToken, map[string]any{
		"instance_id": "inst-1",
		"executor_id": "dsh",
	})
	if code != http.StatusConflict || helperErrCode(body) != "already_bound" {
		t.Fatalf("launch-lease on bound task = %d (%v), want 409 already_bound", code, body)
	}
}

// TestResetAllowsRedispatchAfterIdempotentGuard 验证 intervene reset 清除派发防重标记与租约，
// 合法重跑时能够正常再次派发。
func TestResetAllowsRedispatchAfterIdempotentGuard(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	sub, err := h.server.launcher.Subscribe(ctx, "dsh")
	if err != nil {
		t.Fatalf("subscribe launcher: %v", err)
	}
	defer func() { _ = h.server.launcher.Unsubscribe(ctx, sub) }()

	groupID := "G-IDEM-4"
	taskID := h.createGroup(groupID)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", h.archToken, nil, http.StatusOK)
	_ = drainLaunchFrames(sub.sub, 50*time.Millisecond)

	// 人工介入 reset（auto_dispatch=false），应清除派发防重标记。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/intervene", h.archToken, map[string]any{
		"action":        "reset",
		"reason":        "fresh rerun",
		"auto_dispatch": false,
	}, http.StatusOK)

	// 重置后再次显式派发必须成功开窗一次。
	redispatched := h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/dispatch", h.archToken, map[string]any{
		"task_ids": []string{taskID},
	}, http.StatusOK)
	if disp, _ := redispatched["dispatched"].([]any); len(disp) != 1 || disp[0] != taskID {
		t.Fatalf("redispatch after reset = %v, want [%s]", redispatched, taskID)
	}
	frames := drainLaunchFrames(sub.sub, 60*time.Millisecond)
	if len(frames) != 1 {
		t.Fatalf("redispatch after reset emitted %d launch frames, want 1", len(frames))
	}
}
