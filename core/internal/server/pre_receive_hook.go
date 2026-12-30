package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	clusterauth "github.com/744855705/maesgate/core/internal/auth"
	"github.com/744855705/maesgate/core/internal/daemon"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// PreReceiveHookOptions 是 Go pre-receive hook 的运行参数。
type PreReceiveHookOptions struct {
	HomeDir string
	Stdin   io.Reader
	Getenv  func(string) string
}

// RunPreReceiveHook 实现 `maesgate git hook pre-receive` 的全部 ACL 逻辑：
//   - 按环境变量识别推送来源与仓库；
//   - 调用 mgit.EvaluateRefUpdate 校验任务分支归属与 base 保护；
//   - 对携带一次性 merge_grant 的 base 更新，在校验通过后消费授权并推进合并任务状态。
//
// 裸仓的 pre-receive shim 只负责把 stdin 原样交给本函数，不包含任何 shell ACL。
func RunPreReceiveHook(ctx context.Context, opts PreReceiveHookOptions) error {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		home = strings.TrimSpace(getenv("MAESGATE_HOME"))
	}
	if home == "" {
		home = daemon.HomeDir()
	}
	dbStore, err := db.Open(filepath.Join(home, "maesgate.db"))
	if err != nil {
		return fmt.Errorf("open maesgate database: %w", err)
	}
	defer func() { _ = dbStore.Close() }()
	gitStore, err := mgit.NewStore(filepath.Join(home, "git", "repos"))
	if err != nil {
		return err
	}
	authSvc := clusterauth.NewService(dbStore)
	repoID := hookRepoID(getenv)
	role := strings.TrimSpace(getenv(mgit.EnvRole))
	groupID := strings.TrimSpace(getenv(mgit.EnvGroupID))
	taskID := strings.TrimSpace(getenv(mgit.EnvTaskID))
	nodeID := strings.TrimSpace(getenv(mgit.EnvNodeID))
	agentID := strings.TrimSpace(getenv(EnvGitAgentID))
	grant := strings.TrimSpace(getenv(EnvMergeGrant))
	mergeTaskID := strings.TrimSpace(getenv(EnvMergeTaskID))

	type pendingGrant struct {
		mergeTaskID string
		grant       string
	}
	grantsToConsume := make([]pendingGrant, 0, 1)
	seenTasks := make(map[string]struct{})

	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lines := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return fmt.Errorf("malformed pre-receive line %q", line)
		}
		lines++
		oldSHA, newSHA, ref := fields[0], fields[1], fields[2]
		input := mgit.RefUpdateInput{
			Ref:     ref,
			OldSHA:  oldSHA,
			NewSHA:  newSHA,
			GroupID: groupID,
			TaskID:  taskID,
			Role:    role,
		}
		if refGroup, _, isTask := mgit.ParseTaskRef(ref); isTask {
			expectedRepoID := managedRepoID("", refGroup)
			if repoID == "" || repoID != expectedRepoID {
				return fmt.Errorf("task ref %s belongs to repository %s, not push repository %s", ref, expectedRepoID, repoID)
			}
		} else {
			if _, isBase := mgit.ParseBaseRef(ref); isBase && repoID == "" {
				return fmt.Errorf("missing repository id for protected base ref %s", ref)
			}
			if grant != "" && mergeTaskID != "" {
				if repoID == "" {
					return fmt.Errorf("missing repository id for merge grant ref %s", ref)
				}
				mergeTask, err := dbStore.GetMergeTask(ctx, mergeTaskID)
				if err != nil {
					return fmt.Errorf("merge grant task %s: %w", mergeTaskID, err)
				}
				if mergeTaskClosed(mergeTask.Status) {
					return fmt.Errorf("merge task %s is already %s", mergeTaskID, mergeTask.Status)
				}
				mergeRepoID := managedRepoID(mergeTask.ProjectID, mergeTask.GroupID)
				if mergeRepoID != repoID {
					return fmt.Errorf("merge task %s repository %s does not match push repository %s", mergeTaskID, mergeRepoID, repoID)
				}
				if !nodeExecutorIDMatches(db.AgentNode{NodeID: nodeID, AgentID: agentID}, mergeTask.ExecutorID) {
					return fmt.Errorf("merge task %s is bound to executor %s, not pushing node %s", mergeTaskID, mergeTask.ExecutorID, firstNonEmpty(agentID, nodeID))
				}
				targetRef := normalizeBranchRef(mergeTask.TargetBaseBranch)
				if targetRef == "" {
					targetRef = normalizeBranchRef(mgit.GroupBaseRef(mergeTask.GroupID))
				}
				if targetRef != ref {
					return fmt.Errorf("merge task %s target branch %s does not match pushed ref %s", mergeTaskID, targetRef, ref)
				}
				input.MergeGrantValid = true
				input.MergeGrantGroup = mergeTask.GroupID
				input.MergeGrantRef = targetRef
				expectedBaseTip := firstNonEmpty(strings.TrimSpace(mergeTask.ExpectedBaseTip), strings.TrimSpace(mergeTask.TaskBaseCommit))
				headCommit := strings.TrimSpace(mergeTask.HeadCommit)
				if expectedBaseTip == "" || headCommit == "" {
					return fmt.Errorf("merge task %s is missing expected base tip or head commit lineage", mergeTaskID)
				}
				input.ExpectedBaseTip = expectedBaseTip
				input.HeadCommit = headCommit
				if _, seen := seenTasks[mergeTaskID]; !seen {
					seenTasks[mergeTaskID] = struct{}{}
					grantsToConsume = append(grantsToConsume, pendingGrant{mergeTaskID: mergeTaskID, grant: grant})
				}
			}
		}
		if err := gitStore.EvaluateRefUpdate(ctx, repoID, input); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read pre-receive input: %w", err)
	}
	if lines == 0 {
		return nil
	}
	for _, pending := range grantsToConsume {
		ok, err := authSvc.ConsumeMergeGrant(ctx, pending.mergeTaskID, pending.grant)
		if err != nil {
			return fmt.Errorf("consume merge grant for %s: %w", pending.mergeTaskID, err)
		}
		if !ok {
			return fmt.Errorf("merge grant for %s is invalid or already consumed", pending.mergeTaskID)
		}
		if _, err := dbStore.DB().ExecContext(ctx,
			`UPDATE merge_tasks SET status = 'pushing', updated_at = ?
			 WHERE merge_task_id = ? AND status NOT IN ('merged','conflict','failed','cancelled')`,
			model.Now(), pending.mergeTaskID); err != nil {
			return fmt.Errorf("mark merge task %s pushing: %w", pending.mergeTaskID, err)
		}
	}
	return nil
}

// hookRepoID 取服务端可信注入的 repo_id；手工调用时回退到 GIT_DIR 目录名。
func hookRepoID(getenv func(string) string) string {
	if value := strings.TrimSpace(getenv(EnvGitRepoID)); value != "" {
		return value
	}
	gitDir := strings.TrimSpace(getenv("GIT_DIR"))
	if gitDir == "" {
		return ""
	}
	abs, err := filepath.Abs(gitDir)
	if err != nil {
		return ""
	}
	base := filepath.Base(abs)
	if strings.HasSuffix(base, ".git") {
		return strings.TrimSuffix(base, ".git")
	}
	return ""
}
