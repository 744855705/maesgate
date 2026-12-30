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
	runGit(t, work, "init", "-b", "main")
	runGit(t, work, "config", "user.name", "MaesGate Test")
	runGit(t, work, "config", "user.email", "test@maesgate.local")
	if err := os.WriteFile(filepath.Join(work, "base.txt"), []byte("base\\n"), 0o644); err != nil {
		t.Fatalf("write base.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "base commit")
	base := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	runGit(t, work, "checkout", "-b", "task-branch")
	if err := os.WriteFile(filepath.Join(work, "task.txt"), []byte("task\\n"), 0o644); err != nil {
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

// setupMergeHardeningTask 创建任务组、完成任务终验并把任务分支推入 Managed Git，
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

func TestTwoStageMergeKeepsPendingMergeAndCompletesOnStageTwo(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	groupID := "G261"
	work, base, taskHead, taskID, nodeToken := setupMergeHardeningTask(t, h, groupID)

	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "stage1 ready"})
	if code != http.StatusOK {
		t.Fatalf("approve delivery: got %d (%v)", code, approved)
	}
	if approved["status"] != string(model.StatusMerging) {
		t.Fatalf("approve delivery status = %v, want merging", approved)
	}
	mergeTaskID, _ := approved["merge_task_id"].(string)
	if !strings.HasPrefix(mergeTaskID, "mt_") {
		t.Fatalf("missing merge_task_id: %v", approved)
	}
	if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusMerging {
		t.Fatalf("task status after Stage1 dispatch = %s, want merging", got)
	}

	// Stage 1：子任务分支合入任务组集成分支。
	ctxBody := mergeHardeningContext(t, h, mergeTaskID, nodeToken)
	grant, _ := ctxBody["merge_grant"].(string)
	if !strings.HasPrefix(grant, "mgg_") {
		t.Fatalf("invalid Stage1 merge_grant: %v", ctxBody)
	}
	runGit(t, work, "checkout", "-b", "group-base", base)
	runGit(t, work, "merge", "--no-ff", "task-branch", "-m", "stage1 merge task into group base")
	stage1Merge := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	gitURL := h.http.URL + "/git/" + groupID + ".git"
	out, err := gitPushHTTP(work, gitURL,
		stage1Merge+":refs/heads/maesgate/"+groupID+"/base",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant,
		"http.extraHeader="+mergeTaskHeader+": "+mergeTaskID)
	if err != nil {
		t.Fatalf("push Stage1 base merge: %v\n%s", err, out)
	}
	// 进入 pushing 后禁止再次刷新 merge_grant。
	code, refresh := clusterRequest(t, h, http.MethodGet, "/api/v1/merge-tasks/"+mergeTaskID+"/context",
		map[string]string{"Authorization": "Bearer " + nodeToken}, nil)
	if code != http.StatusConflict || helperErrCode(refresh) != "merge_task_pushing" {
		t.Fatalf("pushing context refresh: got %d (%v), want 409 merge_task_pushing", code, refresh)
	}
	code, reported := mergeHardeningReport(t, h, mergeTaskID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": stage1Merge,
		"merge_grant":  grant,
	})
	if code != http.StatusOK {
		t.Fatalf("Stage1 report: got %d (%v)", code, reported)
	}
	if reported["task_status"] != string(model.StatusDone) {
		t.Fatalf("Stage1 report task_status = %v, want done", reported["task_status"])
	}
	if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusDone {
		t.Fatalf("task status after Stage1 = %s, want done", got)
	}
	if got := mergeHardeningGroupStatus(t, h, groupID); got != model.GroupPendingMerge {
		t.Fatalf("group status after Stage1 = %s, want pending_merge", got)
	}

	// Stage 2：任务组集成分支整体合入 main。
	code, stage2 := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
	if code != http.StatusAccepted {
		t.Fatalf("create Stage2 merge: got %d (%v)", code, stage2)
	}
	stage2MergeTaskID, _ := stage2["merge_task_id"].(string)
	if !strings.HasPrefix(stage2MergeTaskID, "mt_") {
		t.Fatalf("missing Stage2 merge_task_id: %v", stage2)
	}
	stage2Ctx := mergeHardeningContext(t, h, stage2MergeTaskID, nodeToken)
	if stage2Ctx["target_base_branch"] != "refs/heads/main" {
		t.Fatalf("Stage2 target_base_branch = %v, want refs/heads/main", stage2Ctx["target_base_branch"])
	}
	stage2Grant, _ := stage2Ctx["merge_grant"].(string)
	runGit(t, work, "checkout", "main")
	runGit(t, work, "merge", "--no-ff", "group-base", "-m", "stage2 merge group base into main")
	stage2Merge := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	out, err = gitPushHTTP(work, gitURL,
		stage2Merge+":refs/heads/main",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+stage2Grant,
		"http.extraHeader="+mergeTaskHeader+": "+stage2MergeTaskID)
	if err != nil {
		t.Fatalf("push Stage2 main merge: %v\n%s", err, out)
	}
	code, stage2Report := mergeHardeningReport(t, h, stage2MergeTaskID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": stage2Merge,
		"merge_grant":  stage2Grant,
	})
	if code != http.StatusOK {
		t.Fatalf("Stage2 report: got %d (%v)", code, stage2Report)
	}
	if got := mergeHardeningGroupStatus(t, h, groupID); got != model.GroupDone {
		t.Fatalf("group status after Stage2 = %s, want done", got)
	}
	if tip, err := h.server.mgitStore.BranchTip(context.Background(), groupID, "refs/heads/main"); err != nil || tip != stage2Merge {
		t.Fatalf("managed main tip = %q err=%v, want %q", tip, err, stage2Merge)
	}
	// 任务分支与 base 分支都已含完整成果，快进关系成立。
	if _, err := h.server.mgitStore.IsAncestor(context.Background(), groupID, taskHead, stage2Merge); err != nil {
		t.Fatalf("task head should be ancestor of final main merge: %v", err)
	}
}

func TestStageTwoPromptShowsExpectedBaseTip(t *testing.T) {
	h := newHarness(t)
	group := &model.Group{GroupID: "G-PROMPT", RepoPath: "/repo"}
	mt := db.MergeTask{
		MergeTaskID:      "mt_prompt",
		GroupID:          group.GroupID,
		ProjectID:        group.GroupID,
		SourceTaskID:     "T1",
		SourceTaskBranch: mgit.GroupBaseRef(group.GroupID),
		TargetBaseBranch: "refs/heads/main",
		TaskBaseCommit:   "task-base-commit",
		ExpectedBaseTip:  "expected-base-tip",
		HeadCommit:       "group-head-commit",
	}
	prompt := h.server.mergeLaunchPrompt(group, mt, nil, "main")
	if !strings.Contains(prompt, "目标分支当前基线: `expected-base-tip`") {
		t.Fatalf("Stage2 prompt missing expected base tip: %s", prompt)
	}
	if strings.Contains(prompt, "任务组起始基线: `task-base-commit`") {
		t.Fatalf("Stage2 prompt still shows TaskBaseCommit as baseline: %s", prompt)
	}
}

func TestMergeFailurePathsRevertSourceTask(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, taskID, nodeToken := setupMergeHardeningTask(t, h, "G262")
		code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "stage1"})
		if code != http.StatusOK {
			t.Fatalf("approve delivery: got %d (%v)", code, approved)
		}
		mergeTaskID, _ := approved["merge_task_id"].(string)
		grant, _ := mergeHardeningContext(t, h, mergeTaskID, nodeToken)["merge_grant"].(string)
		code, conflict := mergeHardeningReport(t, h, mergeTaskID, nodeToken, map[string]any{
			"status":         "conflict",
			"merge_grant":    grant,
			"conflict_files": []string{"task.txt"},
		})
		if code != http.StatusOK {
			t.Fatalf("conflict report: got %d (%v)", code, conflict)
		}
		if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusPendingVerify {
			t.Fatalf("task status after conflict = %s, want pending_verify", got)
		}
		mt, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
		if err != nil || mt.Status != "conflict" {
			t.Fatalf("merge task after conflict = %+v err=%v", mt, err)
		}
	})

	t.Run("failed", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, taskID, nodeToken := setupMergeHardeningTask(t, h, "G263")
		code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "stage1"})
		if code != http.StatusOK {
			t.Fatalf("approve delivery: got %d (%v)", code, approved)
		}
		mergeTaskID, _ := approved["merge_task_id"].(string)
		grant, _ := mergeHardeningContext(t, h, mergeTaskID, nodeToken)["merge_grant"].(string)
		code, failed := mergeHardeningReport(t, h, mergeTaskID, nodeToken, map[string]any{
			"status":      "failed",
			"merge_grant": grant,
			"error":       "simulated failure",
		})
		if code != http.StatusOK {
			t.Fatalf("failed report: got %d (%v)", code, failed)
		}
		if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusPendingVerify {
			t.Fatalf("task status after failed = %s, want pending_verify", got)
		}
	})

	t.Run("lineage_invalid", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, taskID, nodeToken := setupMergeHardeningTask(t, h, "G264")
		code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "stage1"})
		if code != http.StatusOK {
			t.Fatalf("approve delivery: got %d (%v)", code, approved)
		}
		mergeTaskID, _ := approved["merge_task_id"].(string)
		grant, _ := mergeHardeningContext(t, h, mergeTaskID, nodeToken)["merge_grant"].(string)
		code, bad := mergeHardeningReport(t, h, mergeTaskID, nodeToken, map[string]any{
			"status":       "merged",
			"merge_commit": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			"merge_grant":  grant,
		})
		if code != http.StatusConflict || helperErrCode(bad) != "merge_lineage_invalid" {
			t.Fatalf("lineage failure report: got %d (%v)", code, bad)
		}
		if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusPendingVerify {
			t.Fatalf("task status after lineage failure = %s, want pending_verify", got)
		}
	})
}

func TestWatchdogMergeTimeoutsRevertAndThrottle(t *testing.T) {
	t.Run("queued_timeout_reverts", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, taskID, _ := setupMergeHardeningTask(t, h, "G265")
		code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "stage1"})
		if code != http.StatusOK {
			t.Fatalf("approve delivery: got %d (%v)", code, approved)
		}
		mergeTaskID, _ := approved["merge_task_id"].(string)
		h.server.reconcileQueuedMergeTasks(context.Background(), time.Now().UTC().Add(3*time.Minute))
		mt, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
		if err != nil || mt.Status != "failed" {
			t.Fatalf("queued timeout merge task = %+v err=%v", mt, err)
		}
		if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusPendingVerify {
			t.Fatalf("task status after queued timeout = %s, want pending_verify", got)
		}
	})

	t.Run("dispatched_timeout_reverts", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, taskID, nodeToken := setupMergeHardeningTask(t, h, "G266")
		code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "stage1"})
		if code != http.StatusOK {
			t.Fatalf("approve delivery: got %d (%v)", code, approved)
		}
		mergeTaskID, _ := approved["merge_task_id"].(string)
		mergeHardeningContext(t, h, mergeTaskID, nodeToken)
		h.server.reconcileQueuedMergeTasks(context.Background(), time.Now().UTC().Add(16*time.Minute))
		mt, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
		if err != nil || mt.Status != "failed" {
			t.Fatalf("dispatched timeout merge task = %+v err=%v", mt, err)
		}
		if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusPendingVerify {
			t.Fatalf("task status after dispatched timeout = %s, want pending_verify", got)
		}
	})

	t.Run("redispatch_throttled_by_updated_at", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		_, _, _, taskID, _ := setupMergeHardeningTask(t, h, "G267")
		code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "stage1"})
		if code != http.StatusOK {
			t.Fatalf("approve delivery: got %d (%v)", code, approved)
		}
		mergeTaskID, _ := approved["merge_task_id"].(string)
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
		// 5s 后（不足 10s 节流窗口）再次巡检不应重复刷新 updated_at。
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
	work, base, taskHead, taskID, nodeToken := setupMergeHardeningTask(t, h, groupID)

	// 手工创建合并任务（任务仍处 pending_verify，处于可合并态），获取一次性 grant。
	code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"task_id": taskID})
	if code != http.StatusAccepted {
		t.Fatalf("create merge task: got %d (%v)", code, created)
	}
	mergeTaskID, _ := created["merge_task_id"].(string)
	grant, _ := created["merge_grant"].(string)
	if mergeTaskID == "" || !strings.HasPrefix(grant, "mgg_") {
		t.Fatalf("create merge task returned invalid ids: %v", created)
	}

	// 基于 base 另造一个不包含 taskHead 的快进提交：ExpectedBaseTip 满足但 HeadCommit 非祖先，必须被 pre-receive 拒绝。
	runGit(t, work, "checkout", "main")
	if err := os.WriteFile(filepath.Join(work, "evil.txt"), []byte("evil\n"), 0o644); err != nil {
		t.Fatalf("write evil.txt: %v", err)
	}
	runGit(t, work, "add", "evil.txt")
	runGit(t, work, "commit", "-m", "unrelated commit")
	evil := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	gitURL := h.http.URL + "/git/" + groupID + ".git"
	out, err := gitPushHTTP(work, gitURL,
		evil+":refs/heads/maesgate/"+groupID+"/base",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant,
		"http.extraHeader="+mergeTaskHeader+": "+mergeTaskID)
	if err == nil {
		t.Fatalf("invalid-lineage merge push unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "merge lineage mismatch") {
		t.Fatalf("expected merge lineage rejection, got:\n%s", out)
	}
	baseRef := "refs/heads/maesgate/" + groupID + "/base"
	if tip, tipErr := h.server.mgitStore.BranchTip(context.Background(), groupID, baseRef); tipErr == nil {
		t.Fatalf("rejected lineage push updated %s to %q (base=%q taskHead=%q)", baseRef, tip, base, taskHead)
	}
	mt, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
	if err != nil || mt.Status != "queued" {
		t.Fatalf("rejected lineage push changed merge task: %+v err=%v", mt, err)
	}
}

func TestValidateMergeLineageUsesCurrentSourceBranchTip(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	groupID := "G272"
	work, base, taskHead, taskID, nodeToken := setupMergeHardeningTask(t, h, groupID)

	code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"task_id": taskID})
	if code != http.StatusAccepted {
		t.Fatalf("create merge task: got %d (%v)", code, created)
	}
	mergeTaskID, _ := created["merge_task_id"].(string)
	grant, _ := created["merge_grant"].(string)
	if mergeTaskID == "" || !strings.HasPrefix(grant, "mgg_") {
		t.Fatalf("create merge task returned invalid ids: %v", created)
	}

	// 先构造只包含旧 taskHead 的合并提交，再把源任务分支推进到新提交。
	runGit(t, work, "checkout", "-b", "stage-merge", base)
	runGit(t, work, "merge", "--no-ff", taskHead, "-m", "merge old task head")
	mergeCommit := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	runGit(t, work, "checkout", "task-branch")
	if err := os.WriteFile(filepath.Join(work, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatalf("write later.txt: %v", err)
	}
	runGit(t, work, "add", "later.txt")
	runGit(t, work, "commit", "-m", "advance task branch after merge task creation")
	advancedHead := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	gitURL := h.http.URL + "/git/" + groupID + ".git"
	out, err := gitPushHTTP(work, gitURL,
		advancedHead+":refs/heads/maesgate/"+groupID+"/task/"+taskID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+groupID,
		"http.extraHeader="+taskIDHeader+": "+taskID)
	if err != nil {
		t.Fatalf("advance task branch push: %v\n%s", err, out)
	}
	out, err = gitPushHTTP(work, gitURL,
		mergeCommit+":refs/heads/maesgate/"+groupID+"/base",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant,
		"http.extraHeader="+mergeTaskHeader+": "+mergeTaskID)
	if err != nil {
		t.Fatalf("push base merge with stored lineage: %v\n%s", err, out)
	}
	// 源分支当前 tip 已前进到 advancedHead，旧 mergeCommit 应因未包含当前源分支 tip 被拒绝。
	code, report := mergeHardeningReport(t, h, mergeTaskID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": mergeCommit,
		"merge_grant":  grant,
	})
	if code != http.StatusConflict || helperErrCode(report) != "merge_lineage_invalid" {
		t.Fatalf("stale source tip report: got %d (%v), want 409 merge_lineage_invalid", code, report)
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

func TestHandleGroupGitMergeValidatesStatesAndDispatchMutex(t *testing.T) {
	t.Run("group_and_task_state_validation", func(t *testing.T) {
		h := newHarness(t)
		work, base, _ := newMergeHardeningWorkRepo(t)
		_ = work
		groupID := "G270"
		taskID := createMergeHardeningGroup(t, h, groupID, base)
		// 非 pending_merge 组不得发起组级（Stage2）合并。
		code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
		if code != http.StatusConflict || helperErrCode(body) != "group_not_pending_merge" {
			t.Fatalf("group-level merge on running group: got %d (%v), want 409 group_not_pending_merge", code, body)
		}
		// 任务尚处 ready，未进入可合并态，不得创建单任务合并。
		code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"task_id": taskID})
		if code != http.StatusConflict || helperErrCode(body) != "task_not_mergeable" {
			t.Fatalf("single-task merge on ready task: got %d (%v), want 409 task_not_mergeable", code, body)
		}
		// 已 done 的僵尸组拒绝再合并。
		if _, _, err := h.server.engine.CompleteGroupMerge(context.Background(), groupID, "deadbeef"); err != nil {
			t.Fatalf("mark group done: %v", err)
		}
		code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+groupID+"/git/merge",
			map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"task_id": taskID})
		if code != http.StatusConflict || helperErrCode(body) != "group_closed" {
			t.Fatalf("single-task merge on done group: got %d (%v), want 409 group_closed", code, body)
		}
	})

	t.Run("dispatch_mutex_reuses_active_merge_check", func(t *testing.T) {
		h := newHarness(t)
		setupClusterHookHelper(t, h)
		groupID := "G271"
		_, _, taskHead, taskID, _ := setupMergeHardeningTask(t, h, groupID)
		group, err := h.server.engine.GetGroup(context.Background(), groupID)
		if err != nil {
			t.Fatalf("get group: %v", err)
		}
		task, err := h.server.engine.GetTask(context.Background(), taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		taskBranch := "refs/heads/maesgate/" + groupID + "/task/" + taskID
		first, err := h.server.dispatchTaskIntegrationMerge(context.Background(), group, task, groupID, taskBranch, taskHead, "dsh", "stage1 first")
		if err != nil {
			t.Fatalf("first dispatchTaskIntegrationMerge: %v", err)
		}
		if first.Status != "queued" {
			t.Fatalf("first dispatched merge task status = %q, want queued", first.Status)
		}
		second, err := h.server.dispatchTaskIntegrationMerge(context.Background(), group, task, groupID, taskBranch, taskHead, "dsh", "stage1 second")
		if err == nil {
			t.Fatalf("second dispatchTaskIntegrationMerge unexpectedly succeeded: %+v", second)
		}
		if !strings.Contains(err.Error(), "active merge task") {
			t.Fatalf("second dispatch error = %v, want active merge task rejection", err)
		}
		tasks, err := h.server.store.ListMergeTasksByGroup(context.Background(), groupID)
		if err != nil {
			t.Fatalf("list merge tasks: %v", err)
		}
		if len(tasks) != 1 {
			t.Fatalf("merge task count = %d, want 1", len(tasks))
		}
		if got := mergeHardeningTaskStatus(t, h, taskID); got != model.StatusPendingVerify {
			t.Fatalf("task status after duplicate dispatch = %s, want pending_verify", got)
		}
	})
}
