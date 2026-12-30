package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// newMergeHardeningWorkRepo 创建带 base 与 task 两条提交链的本地工作仓库，返回仓库目录、
// base 提交与 task 提交（全部为完整 SHA）。
func newMergeHardeningWorkRepo(t *testing.T) (string, string, string) {
	t.Helper()
	work := t.TempDir()
	runGit(t, work, "init", "-b", "dev/feature")
	runGit(t, work, "config", "user.name", "MaesGate Test")
	runGit(t, work, "config", "user.email", "test@maesgate.local")
	if err := os.WriteFile(filepath.Join(work, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write base.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "base commit")
	base := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	runGit(t, work, "checkout", "-b", "task-branch")
	if err := os.WriteFile(filepath.Join(work, "task.txt"), []byte("task\n"), 0o644); err != nil {
		t.Fatalf("write task.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "task commit")
	taskHead := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	return work, base, taskHead
}

// createMergeHardeningGroup 以指定完整 base 提交创建单任务任务组并启动。
func createMergeHardeningGroup(t *testing.T, h *harness, groupID, baseCommit string) string {
	t.Helper()
	taskID := groupID + "-T01"
	payload := map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              baseCommit,
		"title":                    "Merge Hardening Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{{
			"task_id":    taskID,
			"title":      "Merge Hardening Task",
			"task_dir":   ".tasks/" + groupID + "/" + taskID,
			"depends_on": []string{},
		}},
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, payload, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", h.archToken, nil, http.StatusOK)
	return taskID
}

// setupMergeHardeningTask 创建任务组、完成任务提交并把任务分支推入 Managed Git，
// 返回工作仓库、base/task 提交、任务 ID 与绑定该执行器的 Node Token。
func setupMergeHardeningTask(t *testing.T, h *harness, groupID string) (string, string, string, string, string) {
	t.Helper()
	work, base, taskHead := newMergeHardeningWorkRepo(t)
	taskID := createMergeHardeningGroup(t, h, groupID, base)
	h.finishTask(groupID, taskID, "sess-"+strings.ToLower(groupID))
	nodeToken := createExecutorNode(t, h, "node-"+strings.ToLower(groupID), "dsh")
	gitURL := h.http.URL + "/git/" + groupID + ".git"
	out, err := gitPushHTTP(work, gitURL,
		taskHead+":refs/heads/maesgate/"+groupID+"/task/"+taskID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+groupID,
		"http.extraHeader="+taskIDHeader+": "+taskID)
	if err != nil {
		t.Fatalf("push task branch: %v\n%s", err, out)
	}
	return work, base, taskHead, taskID, nodeToken
}

func setupPendingMergeGroup(t *testing.T, h *harness, groupID string) (string, string, string, string, string) {
	t.Helper()
	work, base, taskHead, taskID, nodeToken := setupMergeHardeningTask(t, h, groupID)
	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "approved"})
	if code != http.StatusOK {
		t.Fatalf("approve delivery %s: got %d (%v)", taskID, code, approved)
	}
	if approved["status"] != string(model.StatusDone) {
		t.Fatalf("approve delivery status = %v, want done", approved)
	}
	if mt, _ := approved["merge_task_id"].(string); mt != "" {
		t.Fatalf("approve delivery unexpectedly triggered merge_task_id=%q", mt)
	}
	if got := mergeHardeningGroupStatus(t, h, groupID); got != model.GroupPendingMerge {
		t.Fatalf("group %s status = %s, want pending_merge", groupID, got)
	}
	return work, base, taskHead, taskID, nodeToken
}

func mergeHardeningContext(t *testing.T, h *harness, mergeTaskID, nodeToken string) map[string]any {
	t.Helper()
	code, body := clusterRequest(t, h, http.MethodGet, "/api/v1/merge-tasks/"+mergeTaskID+"/context",
		map[string]string{"Authorization": "Bearer " + nodeToken}, nil)
	if code != http.StatusOK {
		t.Fatalf("fetch merge context %s: got %d (%v)", mergeTaskID, code, body)
	}
	return body
}

func mergeHardeningReport(t *testing.T, h *harness, mergeTaskID, nodeToken string, payload map[string]any) (int, map[string]any) {
	t.Helper()
	return clusterRequest(t, h, http.MethodPost, "/api/v1/merge-tasks/"+mergeTaskID+"/report",
		map[string]string{"Authorization": "Bearer " + nodeToken}, payload)
}

func mergeHardeningTaskStatus(t *testing.T, h *harness, taskID string) model.TaskStatus {
	t.Helper()
	task, err := h.server.engine.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatalf("get task %s: %v", taskID, err)
	}
	return task.Status
}

func mergeHardeningGroupStatus(t *testing.T, h *harness, groupID string) model.GroupStatus {
	t.Helper()
	group, err := h.server.engine.GetGroup(context.Background(), groupID)
	if err != nil {
		t.Fatalf("get group %s: %v", groupID, err)
	}
	return group.Status
}

// TestApproveDeliveryNeverAutoTriggersMergeAndManualGroupMergeCompletes 验证：
// 1. 多任务组中首任务 approve-delivery 绝不创建合并任务、不触发合并会话；
// 2. 服务端裸仓静默维护单任务组唯一分支并清理临时任务分支，下游任务自动继承最新基线；
// 3. 整组进入 pending_merge 后由人工显式指定目标开发分支发起唯一一次整组合并。
func TestApproveDeliveryNeverAutoTriggersMergeAndManualGroupMergeCompletes(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	ctx := context.Background()

	work, base, t1Head := newMergeHardeningWorkRepo(t)
	groupID := "G261"
	t1ID := groupID + "-T01"
	t2ID := groupID + "-T02"
	nodeToken := createExecutorNode(t, h, "node-g261", "dsh")

	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              base,
		"title":                    "Two Task Single Branch Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{"task_id": t1ID, "title": "First task", "depends_on": []string{}},
			{"task_id": t2ID, "title": "Second task", "depends_on": []string{t1ID}},
		},
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", h.archToken, nil, http.StatusOK)

	// 完成首个任务并推送到 Managed Git。
	h.finishTask(groupID, t1ID, "sess-g261-t1")
	gitURL := h.http.URL + "/git/" + groupID + ".git"
	if out, err := gitPushHTTP(work, gitURL,
		t1Head+":refs/heads/maesgate/"+groupID+"/task/"+t1ID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+groupID,
		"http.extraHeader="+taskIDHeader+": "+t1ID); err != nil {
		t.Fatalf("push T1 branch: %v\n%s", err, out)
	}
	code, approved1 := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+t1ID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "t1 ok"})
	if code != http.StatusOK {
		t.Fatalf("approve T1: got %d (%v)", code, approved1)
	}
	if approved1["status"] != string(model.StatusDone) {
		t.Fatalf("T1 status after approve = %v, want done", approved1)
	}
	if mt, _ := approved1["merge_task_id"].(string); mt != "" {
		t.Fatalf("T1 approve unexpectedly created merge_task_id=%q", mt)
	}
	if mts, err := h.server.store.ListMergeTasksByGroup(ctx, groupID); err != nil || len(mts) != 0 {
		t.Fatalf("zero merge tasks expected after T1 done, got %d err=%v", len(mts), err)
	}
	if got := mergeHardeningGroupStatus(t, h, groupID); got != model.GroupRunning {
		t.Fatalf("group status after T1 = %s, want running", got)
	}
	// 单任务组唯一分支已更新到 t1Head，临时 task/T01 已清理。
	if tip, err := h.server.mgitStore.BranchTip(ctx, groupID, mgit.GroupBaseRef(groupID)); err != nil || tip != t1Head {
		t.Fatalf("group base tip after T1 = %q err=%v, want %q", tip, err, t1Head)
	}
	if _, err := h.server.mgitStore.ResolveRef(ctx, groupID, mgit.TaskBranchRef(groupID, t1ID)); err == nil {
		t.Fatalf("temporary T1 task ref should be removed after integration")
	}

	// 派发下游 T2：其 effective_base_commit 自动继承 T1 并入后的任务组分支最新提交。
	code, dispatched2 := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/dispatch",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"task_ids": []string{t2ID}})
	if code != http.StatusOK || dispatched2["effective_base_commit"] != t1Head {
		t.Fatalf("dispatch T2 = %d (%v), want effective_base_commit=%s", code, dispatched2, t1Head)
	}

	// 完成 T2 并推送，整组进入 pending_merge，仍零自动合并任务。
	h.finishTask(groupID, t2ID, "sess-g261-t2")
	runGit(t, work, "checkout", "-b", "t2-branch", t1Head)
	if err := os.WriteFile(filepath.Join(work, "task2.txt"), []byte("task2\n"), 0o644); err != nil {
		t.Fatalf("write task2.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "t2 commit")
	t2Head := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	if out, err := gitPushHTTP(work, gitURL,
		t2Head+":refs/heads/maesgate/"+groupID+"/task/"+t2ID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+groupID,
		"http.extraHeader="+taskIDHeader+": "+t2ID); err != nil {
		t.Fatalf("push T2 branch: %v\n%s", err, out)
	}
	code, approved2 := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+t2ID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "t2 ok"})
	if code != http.StatusOK || approved2["status"] != string(model.StatusDone) {
		t.Fatalf("approve T2 = %d (%v), want 200 done", code, approved2)
	}
	if got := mergeHardeningGroupStatus(t, h, groupID); got != model.GroupPendingMerge {
		t.Fatalf("group status after T2 = %s, want pending_merge", got)
	}
	if mts, err := h.server.store.ListMergeTasksByGroup(ctx, groupID); err != nil || len(mts) != 0 {
		t.Fatalf("still zero merge tasks before human trigger, got %d err=%v", len(mts), err)
	}

	// 人工显式指定非 main 开发分支 dev/feature 发起整组合并。
	targetBranch := "dev/feature"
	code, manual := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": targetBranch})
	if code != http.StatusAccepted {
		t.Fatalf("create manual merge: got %d (%v)", code, manual)
	}
	mergeTaskID, _ := manual["merge_task_id"].(string)
	ctxBody := mergeHardeningContext(t, h, mergeTaskID, nodeToken)
	if ctxBody["target_base_branch"] != "refs/heads/"+targetBranch {
		t.Fatalf("target_base_branch = %v, want refs/heads/%s", ctxBody["target_base_branch"], targetBranch)
	}
	grant, _ := ctxBody["merge_grant"].(string)

	runGit(t, work, "checkout", targetBranch)
	runGit(t, work, "merge", "--no-ff", t2Head, "-m", "manual merge G261 into "+targetBranch)
	finalMerge := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	out, err := gitPushHTTP(work, gitURL,
		finalMerge+":refs/heads/"+targetBranch,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant,
		"http.extraHeader="+mergeTaskHeader+": "+mergeTaskID)
	if err != nil {
		t.Fatalf("push manual merge: %v\n%s", err, out)
	}
	// 进入 pushing 后禁止再次刷新 merge_grant。
	code, refresh := clusterRequest(t, h, http.MethodGet, "/api/v1/merge-tasks/"+mergeTaskID+"/context",
		map[string]string{"Authorization": "Bearer " + nodeToken}, nil)
	if code != http.StatusConflict || helperErrCode(refresh) != "merge_task_pushing" {
		t.Fatalf("pushing context refresh: got %d (%v), want 409 merge_task_pushing", code, refresh)
	}
	code, reported := mergeHardeningReport(t, h, mergeTaskID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": finalMerge,
		"merge_grant":  grant,
	})
	if code != http.StatusOK {
		t.Fatalf("manual merge report: got %d (%v)", code, reported)
	}
	if got := mergeHardeningGroupStatus(t, h, groupID); got != model.GroupDone {
		t.Fatalf("group status after manual merge = %s, want done", got)
	}
	if tip, err := h.server.mgitStore.BranchTip(ctx, groupID, "refs/heads/"+targetBranch); err != nil || tip != finalMerge {
		t.Fatalf("managed target tip = %q err=%v, want %q", tip, err, finalMerge)
	}
	for _, commit := range []string{base, t1Head, t2Head} {
		ok, err := h.server.mgitStore.IsAncestor(ctx, groupID, commit, finalMerge)
		if err != nil || !ok {
			t.Fatalf("commit %s should be ancestor of final merge %s: ok=%v err=%v", commit, finalMerge, ok, err)
		}
	}
}

func TestApproveDeliveryReturnsConflictWithoutSpawningMergeTask(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	ctx := context.Background()

	work, base, t1Head := newMergeHardeningWorkRepo(t)
	groupID := "G261C"
	t1ID := groupID + "-T01"
	t2ID := groupID + "-T02"
	nodeToken := createExecutorNode(t, h, "node-g261c", "dsh")

	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              base,
		"title":                    "Parallel Conflict Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{"task_id": t1ID, "title": "P1", "depends_on": []string{}},
			{"task_id": t2ID, "title": "P2", "depends_on": []string{}},
		},
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", h.archToken, nil, http.StatusOK)

	gitURL := h.http.URL + "/git/" + groupID + ".git"
	h.finishTask(groupID, t1ID, "sess-p1")
	if out, err := gitPushHTTP(work, gitURL,
		t1Head+":refs/heads/maesgate/"+groupID+"/task/"+t1ID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+groupID,
		"http.extraHeader="+taskIDHeader+": "+t1ID); err != nil {
		t.Fatalf("push P1: %v\n%s", err, out)
	}
	code, ok1 := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+t1ID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "p1 ok"})
	if code != http.StatusOK || ok1["status"] != string(model.StatusDone) {
		t.Fatalf("approve P1 = %d (%v)", code, ok1)
	}

	// P2 从同一 base 修改了相同文件 task.txt，制造冲突。
	h.finishTask(groupID, t2ID, "sess-p2")
	runGit(t, work, "checkout", "-b", "p2-conflict", base)
	if err := os.WriteFile(filepath.Join(work, "task.txt"), []byte("conflicting p2\n"), 0o644); err != nil {
		t.Fatalf("write conflicting task.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "p2 conflicting commit")
	p2Head := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	if out, err := gitPushHTTP(work, gitURL,
		p2Head+":refs/heads/maesgate/"+groupID+"/task/"+t2ID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+groupID,
		"http.extraHeader="+taskIDHeader+": "+t2ID); err != nil {
		t.Fatalf("push P2: %v\n%s", err, out)
	}
	code, conflictBody := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+t2ID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "p2"})
	if code != http.StatusConflict || helperErrCode(conflictBody) != "merge_conflict" {
		t.Fatalf("conflicting approve = %d (%v), want 409 merge_conflict", code, conflictBody)
	}
	if mergeHardeningTaskStatus(t, h, t2ID) != model.StatusPendingVerify {
		t.Fatalf("P2 status should remain pending_verify on conflict, got %s", mergeHardeningTaskStatus(t, h, t2ID))
	}
	if mts, err := h.server.store.ListMergeTasksByGroup(ctx, groupID); err != nil || len(mts) != 0 {
		t.Fatalf("conflict must not create any merge task, got %d err=%v", len(mts), err)
	}
}

func TestManualMergePromptShowsExplicitTargetAndLocalBranchCleanup(t *testing.T) {
	h := newHarness(t)
	group := &model.Group{GroupID: "G-PROMPT", RepoPath: "/repo"}
	mt := db.MergeTask{
		MergeTaskID:      "mt_prompt",
		GroupID:          group.GroupID,
		ProjectID:        group.GroupID,
		SourceTaskID:     "T1",
		SourceTaskBranch: mgit.GroupBaseRef(group.GroupID),
		TargetBaseBranch: "refs/heads/feat/sub-branch",
		TaskBaseCommit:   "task-base-commit",
		ExpectedBaseTip:  "expected-base-tip",
		HeadCommit:       "group-head-commit",
	}
	prompt := h.server.mergeLaunchPrompt(group, mt, nil, "feat/sub-branch")
	if !strings.Contains(prompt, "目标分支当前基线: `expected-base-tip`") {
		t.Fatalf("prompt missing expected base tip: %s", prompt)
	}
	if !strings.Contains(prompt, "feat/sub-branch") {
		t.Fatalf("prompt missing explicit target branch: %s", prompt)
	}
	if !strings.Contains(prompt, "删除本地工作区中与任务组") || !strings.Contains(prompt, "任务系统 Git 仓库永久保留") {
		t.Fatalf("prompt missing local branch cleanup & Managed Git retention instruction: %s", prompt)
	}
}

func TestManualMergeFailurePathsKeepGroupPendingMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		groupID string
		payload func(grant string) map[string]any
		wantErr string
	}{
		{
			name:    "conflict",
			groupID: "G262",
			payload: func(grant string) map[string]any {
				return map[string]any{"status": "conflict", "merge_grant": grant, "conflict_files": []string{"task.txt"}}
			},
		},
		{
			name:    "failed",
			groupID: "G263",
			payload: func(grant string) map[string]any {
				return map[string]any{"status": "failed", "merge_grant": grant, "error": "simulated failure"}
			},
		},
		{
			name:    "lineage_invalid",
			groupID: "G264",
			payload: func(grant string) map[string]any {
				return map[string]any{"status": "merged", "merge_commit": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "merge_grant": grant}
			},
			wantErr: "merge_lineage_invalid",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			setupClusterHookHelper(t, h)
			_, _, _, _, nodeToken := setupPendingMergeGroup(t, h, tc.groupID)
			code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+tc.groupID+"/git/merge",
				map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": "dev/feature"})
			if code != http.StatusAccepted {
				t.Fatalf("create merge task: got %d (%v)", code, created)
			}
			mergeTaskID, _ := created["merge_task_id"].(string)
			grant, _ := mergeHardeningContext(t, h, mergeTaskID, nodeToken)["merge_grant"].(string)
			code, rep := mergeHardeningReport(t, h, mergeTaskID, nodeToken, tc.payload(grant))
			if tc.wantErr != "" {
				if code != http.StatusConflict || helperErrCode(rep) != tc.wantErr {
					t.Fatalf("%s report = %d (%v), want 409 %s", tc.name, code, rep, tc.wantErr)
				}
			} else if code != http.StatusOK {
				t.Fatalf("%s report = %d (%v), want 200", tc.name, code, rep)
			}
			if got := mergeHardeningGroupStatus(t, h, tc.groupID); got != model.GroupPendingMerge {
				t.Fatalf("group status after %s = %s, want pending_merge", tc.name, got)
			}
		})
	}
}

func TestWatchdogMergeTimeoutsAndThrottle(t *testing.T) {
	t.Run("queued_timeout_fails_merge_task", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, _, _ = setupPendingMergeGroup(t, h, "G265")
		code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/G265/git/merge",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": "dev/feature"})
		if code != http.StatusAccepted {
			t.Fatalf("create merge: got %d (%v)", code, created)
		}
		mergeTaskID, _ := created["merge_task_id"].(string)
		h.server.reconcileQueuedMergeTasks(context.Background(), time.Now().UTC().Add(3*time.Minute))
		mt, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
		if err != nil || mt.Status != "failed" {
			t.Fatalf("queued timeout merge task = %+v err=%v", mt, err)
		}
		if got := mergeHardeningGroupStatus(t, h, "G265"); got != model.GroupPendingMerge {
			t.Fatalf("group status after queued timeout = %s, want pending_merge", got)
		}
	})

	t.Run("dispatched_timeout_fails_merge_task", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, _, nodeToken := setupPendingMergeGroup(t, h, "G266")
		code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/G266/git/merge",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": "dev/feature"})
		if code != http.StatusAccepted {
			t.Fatalf("create merge: got %d (%v)", code, created)
		}
		mergeTaskID, _ := created["merge_task_id"].(string)
		mergeHardeningContext(t, h, mergeTaskID, nodeToken)
		h.server.reconcileQueuedMergeTasks(context.Background(), time.Now().UTC().Add(16*time.Minute))
		mt, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
		if err != nil || mt.Status != "failed" {
			t.Fatalf("dispatched timeout merge task = %+v err=%v", mt, err)
		}
	})

	t.Run("redispatch_throttled_by_updated_at", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, _, _ = setupPendingMergeGroup(t, h, "G267")
		code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/G267/git/merge",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": "dev/feature"})
		if code != http.StatusAccepted {
			t.Fatalf("create merge: got %d (%v)", code, created)
		}
		mergeTaskID, _ := created["merge_task_id"].(string)
		now := time.Now().UTC().Add(15 * time.Second)
		h.server.reconcileQueuedMergeTasks(context.Background(), now)
		first, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
		if err != nil || first.Status != "queued" {
			t.Fatalf("throttle first pass merge task = %+v err=%v", first, err)
		}
		firstUpdated := first.UpdatedAt
		if firstUpdated != model.FormatTime(now) {
			t.Fatalf("throttle first UpdatedAt = %q, want %q", firstUpdated, model.FormatTime(now))
		}
		h.server.reconcileQueuedMergeTasks(context.Background(), now.Add(5*time.Second))
		second, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
		if err != nil || second.UpdatedAt != firstUpdated {
			t.Fatalf("throttle second pass UpdatedAt = %q, want %q (err=%v)", second.UpdatedAt, firstUpdated, err)
		}
	})
}

func TestPreReceiveRejectsInvalidMergeLineage(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	groupID := "G268"
	work, base, taskHead, _, nodeToken := setupPendingMergeGroup(t, h, groupID)

	targetBranch := "dev/feature"
	code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": targetBranch})
	if code != http.StatusAccepted {
		t.Fatalf("create merge task: got %d (%v)", code, created)
	}
	mergeTaskID, _ := created["merge_task_id"].(string)
	grant, _ := created["merge_grant"].(string)
	if mergeTaskID == "" || !strings.HasPrefix(grant, "mgg_") {
		t.Fatalf("create merge task returned invalid ids: %v", created)
	}

	// 基于 base 另造一个不包含 taskHead 的提交，必须被 pre-receive 拒绝。
	runGit(t, work, "checkout", targetBranch)
	if err := os.WriteFile(filepath.Join(work, "evil.txt"), []byte("evil\n"), 0o644); err != nil {
		t.Fatalf("write evil.txt: %v", err)
	}
	runGit(t, work, "add", "evil.txt")
	runGit(t, work, "commit", "-m", "unrelated commit")
	evil := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	gitURL := h.http.URL + "/git/" + groupID + ".git"
	out, err := gitPushHTTP(work, gitURL,
		evil+":refs/heads/"+targetBranch,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant,
		"http.extraHeader="+mergeTaskHeader+": "+mergeTaskID)
	if err == nil {
		t.Fatalf("invalid-lineage merge push unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "merge lineage mismatch") {
		t.Fatalf("expected merge lineage rejection, got:\n%s", out)
	}
	if tip, tipErr := h.server.mgitStore.BranchTip(context.Background(), groupID, "refs/heads/"+targetBranch); tipErr == nil {
		t.Fatalf("rejected lineage push updated target ref to %q (base=%q taskHead=%q)", tip, base, taskHead)
	}
	mt, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
	if err != nil || mt.Status != "queued" {
		t.Fatalf("rejected lineage push changed merge task: %+v err=%v", mt, err)
	}
}

func TestPreReceiveRejectsTaskBranchCrossRepoPush(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	groupID := "G269"
	work, _, taskHead, taskID, nodeToken := setupMergeHardeningTask(t, h, groupID)
	wrongGitURL := h.http.URL + "/git/G269-OTHER.git"
	out, err := gitPushHTTP(work, wrongGitURL,
		taskHead+":refs/heads/maesgate/"+groupID+"/task/"+taskID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+groupID,
		"http.extraHeader="+taskIDHeader+": "+taskID)
	if err == nil {
		t.Fatalf("cross-repo task branch push unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "belongs to repository") {
		t.Fatalf("expected cross-repo rejection, got:\n%s", out)
	}
}

func TestHandleGroupGitMergeEnforcesHumanOnlyWholeGroupAndExplicitTarget(t *testing.T) {
	h := newHarness(t)
	_, base, _ := newMergeHardeningWorkRepo(t)
	groupID := "G270"
	taskID := createMergeHardeningGroup(t, h, groupID, base)

	// 1. running 状态的任务组严禁合并。
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": "dev/feature"})
	if code != http.StatusConflict || helperErrCode(body) != "group_not_pending_merge" {
		t.Fatalf("merge on running group: got %d (%v), want 409 group_not_pending_merge", code, body)
	}

	// 2. 单任务局部合并一律禁止。
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"task_id": taskID, "base_branch": "dev/feature"})
	if code != http.StatusBadRequest || helperErrCode(body) != "single_task_merge_forbidden" {
		t.Fatalf("single-task merge: got %d (%v), want 400 single_task_merge_forbidden", code, body)
	}

	// 3. 推进到 pending_merge 后，未显式传入目标分支必须 400（绝不默认合入 main）。
	h.finishTask(groupID, taskID, "sess-g270")
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery", h.archToken, map[string]any{"summary": "done"}, http.StatusOK)

	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
	if code != http.StatusBadRequest || helperErrCode(body) != "bad_request" {
		t.Fatalf("merge without base_branch: got %d (%v), want 400 bad_request", code, body)
	}

	// 4. 目标分支不能指向任务组自身内部分支。
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": mgit.GroupBaseRef(groupID)})
	if code != http.StatusBadRequest {
		t.Fatalf("merge into own group base: got %d (%v), want 400", code, body)
	}

	// 5. 已 done 的任务组拒绝再合并。
	if _, _, err := h.server.engine.CompleteGroupMerge(context.Background(), groupID, "deadbeef"); err != nil {
		t.Fatalf("mark group done: %v", err)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": "dev/feature"})
	if code != http.StatusConflict || helperErrCode(body) != "group_closed" {
		t.Fatalf("merge on done group: got %d (%v), want 409 group_closed", code, body)
	}
}
