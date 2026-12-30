package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

func TestStackedGroupChainEndToEndManagedGitAndCascadeMerge(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	ctx := context.Background()

	// 1. G1 完成子任务：approve-delivery 仅在服务端裸仓静默并入任务组唯一分支，绝不创建合并任务，直接进入 pending_merge。
	g1ID := "GC1"
	work, base, g1TaskHead, g1TaskID, nodeToken := setupMergeHardeningTask(t, h, g1ID)

	code, approved1 := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+g1TaskID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "g1 done"})
	if code != http.StatusOK {
		t.Fatalf("G1 approve delivery: got %d (%v)", code, approved1)
	}
	if approved1["status"] != string(model.StatusDone) {
		t.Fatalf("G1 approve delivery status = %v, want done (no auto merge)", approved1)
	}
	if mt, _ := approved1["merge_task_id"].(string); mt != "" {
		t.Fatalf("G1 approve delivery unexpectedly created merge_task_id=%q", mt)
	}
	if mts, mErr := h.server.store.ListMergeTasksByGroup(ctx, g1ID); mErr != nil || len(mts) != 0 {
		t.Fatalf("G1 should have zero merge tasks after approve-delivery, got %d err=%v", len(mts), mErr)
	}
	if got := mergeHardeningGroupStatus(t, h, g1ID); got != model.GroupPendingMerge {
		t.Fatalf("G1 status = %s, want pending_merge", got)
	}
	// 单任务组仅维持一条唯一分支 refs/heads/maesgate/GC1/base，临时 task ref 已自动清理。
	g1BaseTip, err := h.server.mgitStore.BranchTip(ctx, g1ID, mgit.GroupBaseRef(g1ID))
	if err != nil || g1BaseTip != g1TaskHead {
		t.Fatalf("G1 base tip = %q err=%v, want %q", g1BaseTip, err, g1TaskHead)
	}
	if _, err := h.server.mgitStore.ResolveRef(ctx, g1ID, mgit.TaskBranchRef(g1ID, g1TaskID)); err == nil {
		t.Fatalf("G1 temporary task branch ref should be deleted after integrating into group branch")
	}

	// 2. 创建子组 G2（省略 repo_path 和 base_commit，自动继承 G1 仓库并承接 G1 唯一任务组分支）。
	g2ID := "GC2"
	g2TaskID := g2ID + "-T01"
	code, created2 := clusterRequest(t, h, http.MethodPost, "/api/v1/groups",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{
			"group_id":                 g2ID,
			"parent_group_id":          g1ID,
			"title":                    "Chained Group 2",
			"default_executor":         "dsh",
			"default_model":            "test-model",
			"default_reasoning_effort": "medium",
			"tasks": []map[string]any{{
				"task_id":    g2TaskID,
				"title":      "Chained Task 2",
				"depends_on": []string{},
			}},
		})
	if code != http.StatusCreated {
		t.Fatalf("create G2: got %d (%v)", code, created2)
	}
	if created2["parent_group_id"] != g1ID {
		t.Fatalf("G2 parent_group_id = %v, want %s", created2["parent_group_id"], g1ID)
	}

	// 校验 G2 Managed Git 裸仓已自动承接 G1 的任务组分支。
	seededTip, err := h.server.mgitStore.BranchTip(ctx, g2ID, mgit.GroupBaseRef(g2ID))
	if err != nil || seededTip != g1BaseTip {
		t.Fatalf("G2 seeded base tip = %q err=%v, want %q", seededTip, err, g1BaseTip)
	}
	g2Rec, err := h.server.engine.GetGroup(ctx, g2ID)
	if err != nil || g2Rec.BaseCommit != g1BaseTip || g2Rec.RepoPath != h.repo {
		t.Fatalf("G2 record mismatch: %+v err=%v", g2Rec, err)
	}

	// 校验 G1 已被完全冻结，所有写/合并/分叉操作均返回 409 group_frozen。
	g1Rec, err := h.server.engine.GetGroup(ctx, g1ID)
	if err != nil || g1Rec.Status != model.GroupFrozen || g1Rec.TakenOverBy != g2ID {
		t.Fatalf("G1 must be frozen and taken over by G2: %+v err=%v", g1Rec, err)
	}
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"merge frozen parent", http.MethodPost, "/api/v1/groups/" + g1ID + "/git/merge", map[string]any{"base_branch": "feat/chain/sub-dev"}},
		{"add task to frozen parent", http.MethodPost, "/api/v1/groups/" + g1ID + "/tasks", map[string]any{"task_id": g1ID + "-T02", "title": "blocked"}},
		{"update notes on frozen parent", http.MethodPatch, "/api/v1/groups/" + g1ID + "/notes", map[string]any{"notes": "no"}},
		{"dispatch frozen parent", http.MethodPost, "/api/v1/groups/" + g1ID + "/dispatch", map[string]any{}},
		{"delete branch on frozen parent", http.MethodDelete, "/api/v1/groups/" + g1ID + "/git/branches/" + g1TaskID, nil},
		{"fork second child from frozen parent", http.MethodPost, "/api/v1/groups", map[string]any{
			"group_id":        "GC2-FORK",
			"parent_group_id": g1ID,
			"title":           "Fork",
			"tasks":           []map[string]any{{"task_id": "GC2-FORK-T01", "title": "F"}},
		}},
	} {
		c, body := clusterRequest(t, h, tc.method, tc.path,
			map[string]string{"Authorization": "Bearer " + h.archToken}, tc.body)
		if c != http.StatusConflict || helperErrCode(body) != "group_frozen" {
			t.Fatalf("%s: got %d (%v), want 409 group_frozen", tc.name, c, body)
		}
	}

	// 校验组详情返回完整串行链条 [GC1, GC2]。
	code, detail2 := clusterRequest(t, h, http.MethodGet, "/api/v1/groups/"+g2ID+"/detail",
		map[string]string{"Authorization": "Bearer " + h.archToken}, nil)
	if code != http.StatusOK {
		t.Fatalf("get G2 detail: got %d (%v)", code, detail2)
	}
	rawChain, _ := detail2["chain"].([]any)
	if len(rawChain) != 2 {
		t.Fatalf("G2 detail chain len = %d (%v), want 2", len(rawChain), detail2["chain"])
	}

	// 3. 启动并完成 G2 子任务（基于 G1 任务组分支开发新提交），终验后静默并入 G2 唯一分支且无合并会话。
	h.mustDo(http.MethodPost, "/api/v1/groups/"+g2ID+"/start", h.archToken, nil, http.StatusOK)
	h.finishTask(g2ID, g2TaskID, "sess-gc2")

	runGit(t, work, "checkout", "-b", "g2-task-branch", g1BaseTip)
	if err := os.WriteFile(filepath.Join(work, "g2.txt"), []byte("from G2\n"), 0o644); err != nil {
		t.Fatalf("write g2.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "G2 task commit")
	g2TaskHead := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))

	g2GitURL := h.http.URL + "/git/" + g2ID + ".git"
	if out, err := gitPushHTTP(work, g2GitURL,
		g2TaskHead+":refs/heads/maesgate/"+g2ID+"/task/"+g2TaskID,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+groupIDHeader+": "+g2ID,
		"http.extraHeader="+taskIDHeader+": "+g2TaskID); err != nil {
		t.Fatalf("push G2 task branch: %v\n%s", err, out)
	}
	code, approved2 := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+g2TaskID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "g2 done"})
	if code != http.StatusOK {
		t.Fatalf("G2 approve delivery: got %d (%v)", code, approved2)
	}
	if approved2["status"] != string(model.StatusDone) {
		t.Fatalf("G2 approve delivery status = %v, want done", approved2)
	}
	if mt, _ := approved2["merge_task_id"].(string); mt != "" {
		t.Fatalf("G2 approve delivery unexpectedly created merge_task_id=%q", mt)
	}
	if got := mergeHardeningGroupStatus(t, h, g2ID); got != model.GroupPendingMerge {
		t.Fatalf("G2 status = %s, want pending_merge", got)
	}
	g2BaseTip, err := h.server.mgitStore.BranchTip(ctx, g2ID, mgit.GroupBaseRef(g2ID))
	if err != nil || g2BaseTip != g2TaskHead {
		t.Fatalf("G2 base tip = %q err=%v, want %q", g2BaseTip, err, g2TaskHead)
	}

	// 4. 在链尾 G2 由人工显式指定多级派生开发分支触发唯一一次整组合并（空目标分支必须拒绝）。
	code, missingTarget := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+g2ID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("G2 merge without base_branch: got %d (%v), want 400", code, missingTarget)
	}
	targetBranch := "feat/chain/sub-dev"
	code, manualMerge := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+g2ID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"base_branch": targetBranch})
	if code != http.StatusAccepted {
		t.Fatalf("G2 manual merge create: got %d (%v)", code, manualMerge)
	}
	mtMergeID, _ := manualMerge["merge_task_id"].(string)
	ctxMerge := mergeHardeningContext(t, h, mtMergeID, nodeToken)
	if ctxMerge["target_base_branch"] != "refs/heads/"+targetBranch {
		t.Fatalf("target_base_branch = %v, want refs/heads/%s", ctxMerge["target_base_branch"], targetBranch)
	}
	grantMerge, _ := ctxMerge["merge_grant"].(string)

	runGit(t, work, "checkout", "-b", targetBranch, base)
	runGit(t, work, "merge", "--no-ff", g2BaseTip, "-m", "manual merge chain GC1 -> GC2 into "+targetBranch)
	finalTargetMerge := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	if out, err := gitPushHTTP(work, g2GitURL,
		finalTargetMerge+":refs/heads/"+targetBranch,
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grantMerge,
		"http.extraHeader="+mergeTaskHeader+": "+mtMergeID); err != nil {
		t.Fatalf("push G2 manual merge to %s: %v\n%s", targetBranch, err, out)
	}
	code, repMerge := mergeHardeningReport(t, h, mtMergeID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": finalTargetMerge,
		"merge_grant":  grantMerge,
	})
	if code != http.StatusOK {
		t.Fatalf("G2 manual merge report: got %d (%v)", code, repMerge)
	}

	// G2 和被接管的 G1 均变为 done，且 G1 记录 merged_via_group_id=GC2；托管仓内任务组分支仍保留。
	g2Final, err := h.server.engine.GetGroup(ctx, g2ID)
	if err != nil || g2Final.Status != model.GroupDone {
		t.Fatalf("G2 expected done, got %+v err=%v", g2Final, err)
	}
	g1Final, err := h.server.engine.GetGroup(ctx, g1ID)
	if err != nil || g1Final.Status != model.GroupDone || g1Final.MergedViaGroupID != g2ID {
		t.Fatalf("G1 expected cascaded done via %s, got %+v err=%v", g2ID, g1Final, err)
	}
	if _, err := h.server.mgitStore.BranchTip(ctx, g2ID, mgit.GroupBaseRef(g2ID)); err != nil {
		t.Fatalf("G2 group branch must remain preserved in Managed Git after merge: %v", err)
	}
	// 最终合并提交同时包含 G1 与 G2 的全部代码提交。
	for _, commit := range []string{base, g1TaskHead, g1BaseTip, g2TaskHead, g2BaseTip} {
		ok, aErr := h.server.mgitStore.IsAncestor(ctx, g2ID, commit, finalTargetMerge)
		if aErr != nil || !ok {
			t.Fatalf("commit %s must be ancestor of final target merge %s: ok=%v err=%v", commit, finalTargetMerge, ok, aErr)
		}
	}
}

func TestStackedGroupChainHTTPDeleteStagedChildUnfreezesParent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// 纯控制面快速完成 G1 进入 pending_merge。
	g1ID := "GU1"
	g1TaskID := g1ID + "-T01"
	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, map[string]any{
		"group_id":                 g1ID,
		"repo_path":                h.repo,
		"base_commit":              "base-sha",
		"title":                    "Parent Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks":                    []map[string]any{{"task_id": g1TaskID, "title": "T1"}},
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+g1ID+"/start", h.archToken, nil, http.StatusOK)
	h.finishTask(g1ID, g1TaskID, "sess-gu1")
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+g1TaskID+"/approve-delivery", h.archToken, map[string]any{"summary": "done"}, http.StatusOK)
	if got := mergeHardeningGroupStatus(t, h, g1ID); got != model.GroupPendingMerge {
		t.Fatalf("G1 status = %s, want pending_merge", got)
	}

	// 创建 staged 子组 GU2 -> GU1 冻结。
	g2ID := "GU2"
	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, map[string]any{
		"group_id":        g2ID,
		"parent_group_id": g1ID,
		"title":           "Child Group",
		"tasks":           []map[string]any{{"task_id": g2ID + "-T01", "title": "T1"}},
	}, http.StatusCreated)
	if got := mergeHardeningGroupStatus(t, h, g1ID); got != model.GroupFrozen {
		t.Fatalf("G1 status after child created = %s, want frozen", got)
	}

	// 删除 staged 子组 GU2 -> GU1 自动解冻回 pending_merge。
	h.mustDo(http.MethodDelete, "/api/v1/groups/"+g2ID, h.archToken, nil, http.StatusOK)
	g1After, err := h.server.engine.GetGroup(ctx, g1ID)
	if err != nil || g1After.Status != model.GroupPendingMerge || g1After.TakenOverBy != "" {
		t.Fatalf("G1 must unfreeze after DELETE child, got %+v err=%v", g1After, err)
	}
}
