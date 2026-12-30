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

	// 1. G1 完成子任务并通过 Stage 1 合并进入 pending_merge。
	g1ID := "GC1"
	work, base, g1TaskHead, g1TaskID, nodeToken := setupMergeHardeningTask(t, h, g1ID)

	code, approved1 := clusterRequest(t, h, http.MethodPost, "/api/v1/tasks/"+g1TaskID+"/approve-delivery",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "g1 stage1"})
	if code != http.StatusOK {
		t.Fatalf("G1 approve delivery: got %d (%v)", code, approved1)
	}
	mt1ID, _ := approved1["merge_task_id"].(string)
	ctx1 := mergeHardeningContext(t, h, mt1ID, nodeToken)
	grant1, _ := ctx1["merge_grant"].(string)

	runGit(t, work, "checkout", "-b", "g1-base", base)
	runGit(t, work, "merge", "--no-ff", "task-branch", "-m", "stage1 merge G1 task")
	g1BaseTip := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	g1GitURL := h.http.URL + "/git/" + g1ID + ".git"
	if out, err := gitPushHTTP(work, g1GitURL,
		g1BaseTip+":refs/heads/maesgate/"+g1ID+"/base",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant1,
		"http.extraHeader="+mergeTaskHeader+": "+mt1ID); err != nil {
		t.Fatalf("push G1 Stage1 base: %v\n%s", err, out)
	}
	code, rep1 := mergeHardeningReport(t, h, mt1ID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": g1BaseTip,
		"merge_grant":  grant1,
	})
	if code != http.StatusOK {
		t.Fatalf("G1 Stage1 report: got %d (%v)", code, rep1)
	}
	if got := mergeHardeningGroupStatus(t, h, g1ID); got != model.GroupPendingMerge {
		t.Fatalf("G1 status = %s, want pending_merge", got)
	}

	// 2. 创建子组 G2（省略 repo_path 和 base_commit，自动继承 G1 仓库并承接 G1 集成分支）。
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

	// 校验 G2 Managed Git 裸仓已自动承接 G1 的集成分支。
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
		{"merge frozen parent", http.MethodPost, "/api/v1/groups/" + g1ID + "/git/merge", map[string]any{}},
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

	// 3. 启动并完成 G2 子任务（基于 G1 集成分支开发新提交），推送并完成 Stage 1。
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
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{"summary": "g2 stage1"})
	if code != http.StatusOK {
		t.Fatalf("G2 approve delivery: got %d (%v)", code, approved2)
	}
	mt2ID, _ := approved2["merge_task_id"].(string)
	ctx2 := mergeHardeningContext(t, h, mt2ID, nodeToken)
	grant2, _ := ctx2["merge_grant"].(string)

	runGit(t, work, "checkout", "-b", "g2-base", g1BaseTip)
	runGit(t, work, "merge", "--no-ff", "g2-task-branch", "-m", "stage1 merge G2 task into G2 base")
	g2BaseTip := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	if out, err := gitPushHTTP(work, g2GitURL,
		g2BaseTip+":refs/heads/maesgate/"+g2ID+"/base",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant2,
		"http.extraHeader="+mergeTaskHeader+": "+mt2ID); err != nil {
		t.Fatalf("push G2 Stage1 base: %v\n%s", err, out)
	}
	code, rep2 := mergeHardeningReport(t, h, mt2ID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": g2BaseTip,
		"merge_grant":  grant2,
	})
	if code != http.StatusOK {
		t.Fatalf("G2 Stage1 report: got %d (%v)", code, rep2)
	}
	if got := mergeHardeningGroupStatus(t, h, g2ID); got != model.GroupPendingMerge {
		t.Fatalf("G2 status = %s, want pending_merge", got)
	}

	// 4. 在链尾 G2 触发 Stage 2 合并至 main：G2 与上游冻结的 G1 一并收敛为 done！
	code, stage2 := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/"+g2ID+"/git/merge",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
	if code != http.StatusAccepted {
		t.Fatalf("G2 Stage2 merge create: got %d (%v)", code, stage2)
	}
	mtStage2ID, _ := stage2["merge_task_id"].(string)
	ctxStage2 := mergeHardeningContext(t, h, mtStage2ID, nodeToken)
	grantStage2, _ := ctxStage2["merge_grant"].(string)

	runGit(t, work, "checkout", "main")
	runGit(t, work, "merge", "--no-ff", "g2-base", "-m", "stage2 merge chain GC1 -> GC2 into main")
	finalMainMerge := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	if out, err := gitPushHTTP(work, g2GitURL,
		finalMainMerge+":refs/heads/main",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grantStage2,
		"http.extraHeader="+mergeTaskHeader+": "+mtStage2ID); err != nil {
		t.Fatalf("push G2 Stage2 main: %v\n%s", err, out)
	}
	code, repStage2 := mergeHardeningReport(t, h, mtStage2ID, nodeToken, map[string]any{
		"status":       "merged",
		"merge_commit": finalMainMerge,
		"merge_grant":  grantStage2,
	})
	if code != http.StatusOK {
		t.Fatalf("G2 Stage2 report: got %d (%v)", code, repStage2)
	}

	// G2 和被接管的 G1 均变为 done，且 G1 记录 merged_via_group_id=GC2。
	g2Final, err := h.server.engine.GetGroup(ctx, g2ID)
	if err != nil || g2Final.Status != model.GroupDone {
		t.Fatalf("G2 expected done, got %+v err=%v", g2Final, err)
	}
	g1Final, err := h.server.engine.GetGroup(ctx, g1ID)
	if err != nil || g1Final.Status != model.GroupDone || g1Final.MergedViaGroupID != g2ID {
		t.Fatalf("G1 expected cascaded done via %s, got %+v err=%v", g2ID, g1Final, err)
	}
	// 最终合并提交同时包含 G1 与 G2 的全部代码提交。
	for _, commit := range []string{base, g1TaskHead, g1BaseTip, g2TaskHead, g2BaseTip} {
		ok, aErr := h.server.mgitStore.IsAncestor(ctx, g2ID, commit, finalMainMerge)
		if aErr != nil || !ok {
			t.Fatalf("commit %s must be ancestor of final main merge %s: ok=%v err=%v", commit, finalMainMerge, ok, aErr)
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
