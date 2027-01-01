package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

const v3HookZeroSHA = "0000000000000000000000000000000000000000"

type v3HookTestEnv struct {
	home    string
	repoID  string
	repoDir string
	work    string
	baseSHA string
	db      *db.Store
	git     *mgit.Store
}

func newV3HookTestEnv(t *testing.T, groupID string) *v3HookTestEnv {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	dbStore, err := db.Open(filepath.Join(home, "maesgate.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = dbStore.Close() })
	gitStore, err := mgit.NewStore(filepath.Join(home, "git", "repos"))
	if err != nil {
		t.Fatalf("mgit.NewStore: %v", err)
	}
	repoID := "proj-v3-hook"
	repoDir, err := gitStore.EnsureRepo(ctx, repoID)
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	now := model.Now()
	if _, err := dbStore.DB().ExecContext(ctx,
		`INSERT INTO groups (group_id, status, owner_architect, created_at, updated_at) VALUES (?, 'active', 'arch-1', ?, ?) ON CONFLICT(group_id) DO NOTHING`,
		groupID, now, now); err != nil {
		t.Fatalf("insert group: %v", err)
	}
	work := t.TempDir()
	v3Git(t, work, "init", "-b", "main")
	v3Git(t, work, "config", "user.name", "V3 Test")
	v3Git(t, work, "config", "user.email", "v3@example.com")
	if err := os.WriteFile(filepath.Join(work, "app.go"), []byte("package app\nconst V = 1\n"), 0o644); err != nil {
		t.Fatalf("write app.go: %v", err)
	}
	v3Git(t, work, "add", "app.go")
	v3Git(t, work, "commit", "-m", "base commit")
	baseSHA := strings.TrimSpace(v3Git(t, work, "rev-parse", "HEAD"))
	v3SeedCommit(t, work, repoDir, baseSHA)
	return &v3HookTestEnv{home: home, repoID: repoID, repoDir: repoDir, work: work, baseSHA: baseSHA, db: dbStore, git: gitStore}
}

func v3Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=V3 Test", "GIT_AUTHOR_EMAIL=v3@example.com",
		"GIT_COMMITTER_NAME=V3 Test", "GIT_COMMITTER_EMAIL=v3@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func v3SeedCommit(t *testing.T, workDir, repoDir, sha string) {
	t.Helper()
	// git fetch 将提交及对象直接写入裸仓对象库，不触发 pre-receive 钩子也不留分支 ref。
	v3Git(t, repoDir, "fetch", "--no-tags", "--quiet", workDir, sha)
}

func (e *v3HookTestEnv) commitOn(t *testing.T, parentSHA string, files map[string]string, msg string) string {
	t.Helper()
	v3Git(t, e.work, "checkout", "-f", "--detach", parentSHA)
	// 清理未跟踪残留，保证每次 diff 只包含显式写入的文件。
	v3Git(t, e.work, "clean", "-fd")
	for name, content := range files {
		p := filepath.Join(e.work, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	v3Git(t, e.work, "add", "-A")
	v3Git(t, e.work, "commit", "-m", msg)
	sha := strings.TrimSpace(v3Git(t, e.work, "rev-parse", "HEAD"))
	v3SeedCommit(t, e.work, e.repoDir, sha)
	return sha
}

func (e *v3HookTestEnv) setRef(t *testing.T, ref, sha string) {
	t.Helper()
	if sha == "" {
		v3Git(t, e.repoDir, "update-ref", "-d", ref)
		return
	}
	v3Git(t, e.repoDir, "update-ref", ref, sha)
}

func (e *v3HookTestEnv) putTask(t *testing.T, groupID, taskID, execID, targetExec, role, scopeJSON string) {
	t.Helper()
	if scopeJSON == "" {
		scopeJSON = `[]`
	}
	now := model.Now()
	if _, err := e.db.DB().ExecContext(context.Background(),
		`INSERT INTO tasks (task_id, group_id, title, status, executor, target_executor, assignee_role, approved_scope_json, effective_base_commit, created_at, updated_at)
		 VALUES (?, ?, ?, 'in_progress', ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET executor=excluded.executor, target_executor=excluded.target_executor,
		 assignee_role=excluded.assignee_role, approved_scope_json=excluded.approved_scope_json, updated_at=excluded.updated_at`,
		taskID, groupID, "v3 test task", execID, targetExec, role, scopeJSON, e.baseSHA, now, now); err != nil {
		t.Fatalf("upsert task %s: %v", taskID, err)
	}
}

func (e *v3HookTestEnv) leaseAndCred(t *testing.T, taskID, groupID, execID, sessionID string, kind model.CredentialKind, stageID, waveID string, attempt int, scopeJSON string) (*model.SessionLease, *model.ApprovalCredential) {
	t.Helper()
	ctx := context.Background()
	if scopeJSON == "" {
		scopeJSON = `[]`
	}
	lease, err := e.db.AcquireOrRotateSessionLease(ctx, model.SessionLease{
		TaskID: taskID, GroupID: groupID, SessionID: sessionID, ExecutorID: execID, LeaseTTLSec: 600,
	})
	if err != nil {
		t.Fatalf("AcquireOrRotateSessionLease: %v", err)
	}
	cred, err := e.db.IssueApprovalCredential(ctx, model.ApprovalCredential{
		Kind: kind, GroupID: groupID, StageID: stageID, WaveID: waveID, TaskID: taskID,
		SessionID: sessionID, LeaseEpoch: lease.LeaseEpoch, ExpectedBaseSHA: e.baseSHA,
		ApprovedScopeJSON: scopeJSON, Attempt: attempt,
		ExpiresAt: time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("IssueApprovalCredential: %v", err)
	}
	return lease, cred
}

func (e *v3HookTestEnv) runHook(t *testing.T, role, groupID, taskID, nodeID, agentID, credID, sessionID, epoch, v3mode string, oldSHA, newSHA, ref string) error {
	t.Helper()
	env := map[string]string{
		mgit.EnvRole:    role,
		mgit.EnvGroupID: groupID,
		mgit.EnvTaskID:  taskID,
		mgit.EnvNodeID:  nodeID,
		EnvGitAgentID:   agentID,
		EnvGitRepoID:    e.repoID,
		"GIT_DIR":       e.repoDir,
	}
	if credID != "" {
		env[EnvGitCredentialID] = credID
	}
	if sessionID != "" {
		env[EnvGitSessionID] = sessionID
	}
	if epoch != "" {
		env[EnvGitLeaseEpoch] = epoch
	}
	if v3mode != "" {
		env[EnvGitV3Mode] = v3mode
	}
	return RunPreReceiveHook(context.Background(), PreReceiveHookOptions{
		HomeDir: e.home,
		Stdin:   strings.NewReader(fmt.Sprintf("%s %s %s\n", oldSHA, newSHA, ref)),
		Getenv:  func(k string) string { return env[k] },
	})
}

func TestPreReceiveV3RefMatrixDirect(t *testing.T) {
	const gid = "G270101-V3D"
	env := newV3HookTestEnv(t, gid)
	shaB := env.commitOn(t, env.baseSHA, map[string]string{"app.go": "package app\nconst V = 2\n"}, "update app")
	shaC := env.commitOn(t, shaB, map[string]string{"more.go": "package app\nconst W = 3\n"}, "add more")

	// ① 客户端（架构师与执行器）直推 group / merged 一律被拒。
	for _, role := range []string{"architect", "executor"} {
		for _, ref := range []string{mgit.GroupMainRef(gid), mgit.GroupMergedRef(gid)} {
			if err := env.runHook(t, role, gid, "", "node-x", "agent-x", "", "", "", "1", v3HookZeroSHA, shaB, ref); !errors.Is(err, mgit.ErrHubInternalRefOnly) {
				t.Fatalf("role=%s push %s must fail ErrHubInternalRefOnly, got %v", role, ref, err)
			}
			if err := env.runHook(t, role, gid, "", "node-x", "agent-x", "", "", "", "1", shaB, v3HookZeroSHA, ref); err == nil {
				t.Fatalf("role=%s delete %s must be rejected", role, ref)
			}
		}
	}

	// ② 任何角色更新或删除 base 被拒；仅架构师可创建一次 base。
	baseRef := mgit.GroupBaseRef(gid)
	if err := env.runHook(t, "executor", gid, "", "node-e", "exec-1", "", "", "", "1", v3HookZeroSHA, env.baseSHA, baseRef); !errors.Is(err, mgit.ErrBaseImmutable) {
		t.Fatalf("executor create base must fail ErrBaseImmutable, got %v", err)
	}
	if err := env.runHook(t, "architect", gid, "", "node-a", "arch-1", "", "", "", "1", v3HookZeroSHA, env.baseSHA, baseRef); err != nil {
		t.Fatalf("architect first create base should pass, got %v", err)
	}
	for _, pair := range [][2]string{{env.baseSHA, shaB}, {shaB, env.baseSHA}, {env.baseSHA, v3HookZeroSHA}} {
		for _, role := range []string{"architect", "executor"} {
			if err := env.runHook(t, role, gid, "", "node-a", "arch-1", "", "", "", "1", pair[0], pair[1], baseRef); !errors.Is(err, mgit.ErrBaseImmutable) {
				t.Fatalf("role=%s update/delete base must fail ErrBaseImmutable, got %v", role, err)
			}
		}
	}
	// 无 v3 标记的旧 merge_grant base 路径在没有 merge_grant 时同样拒绝更新。
	if err := env.runHook(t, "executor", gid, "", "node-e", "exec-1", "", "", "", "", env.baseSHA, shaB, baseRef); err == nil {
		t.Fatal("legacy base push without merge_grant must be rejected")
	}

	// ③ 架构师写执行器 task 被拒，写本人 architect 任务放行。
	execTaskRef := mgit.TaskBranchRef(gid, "T-exec")
	env.putTask(t, gid, "T-exec", "exec-1", "exec-1", "executor", `["app.go"]`)
	if err := env.runHook(t, "architect", gid, "", "node-a", "arch-1", "", "", "", "1", env.baseSHA, shaB, execTaskRef); err == nil {
		t.Fatal("architect writing executor task must be rejected")
	}
	env.putTask(t, gid, "T-arch", "arch-1", "arch-1", "architect", `["app.go"]`)
	archTaskRef := mgit.TaskBranchRef(gid, "T-arch")
	archLease, archCred := env.leaseAndCred(t, "T-arch", gid, "arch-1", "sess-arch", model.CredentialKindPlanApproval, "", "", 0, `["app.go"]`)
	if err := env.runHook(t, "architect", gid, "", "node-arch", "arch-1", archCred.CredentialID, archLease.SessionID, fmt.Sprint(archLease.LeaseEpoch), "1", env.baseSHA, shaB, archTaskRef); err != nil {
		t.Fatalf("architect pushing own architect task should pass: %v", err)
	}
	// 其他架构师不能冒写 arch-1 的任务。
	otherLease, archCred2 := env.leaseAndCred(t, "T-arch", gid, "arch-1", "sess-arch-other", model.CredentialKindPlanApproval, "", "", 0, `["app.go"]`)
	if err := env.runHook(t, "architect", gid, "", "node-arch2", "arch-2", archCred2.CredentialID, otherLease.SessionID, fmt.Sprint(otherLease.LeaseEpoch), "1", shaB, shaC, archTaskRef); err == nil {
		t.Fatal("different architect writing another architect's task must be rejected")
	}

	// ④ 执行器修改 approved_scope 外文件或夹带敏感文件 / >5MB 文件被拒；正常任务范围（含测试文件）放行。
	_, execCred := env.leaseAndCred(t, "T-exec", gid, "exec-1", "sess-exec", model.CredentialKindPlanApproval, "", "", 0, `["app.go"]`)
	leaseEpochStr := fmt.Sprint(execCred.LeaseEpoch)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", execCred.CredentialID, "sess-exec", leaseEpochStr, "1", env.baseSHA, shaB, execTaskRef); err != nil {
		t.Fatalf("executor in-scope push failed: %v", err)
	}
	// 凭据已被上面消费，后续越界负样本使用新签发的凭据验证 diff 门禁。
	outSHA := env.commitOn(t, env.baseSHA, map[string]string{"outside.go": "package app\n"}, "out of scope")
	_, credScope := env.leaseAndCred(t, "T-exec", gid, "exec-1", "sess-exec", model.CredentialKindPlanApproval, "", "", 0, `["app.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", credScope.CredentialID, "sess-exec", fmt.Sprint(credScope.LeaseEpoch), "1", env.baseSHA, outSHA, execTaskRef); !errors.Is(err, mgit.ErrScopeViolation) {
		t.Fatalf("out-of-scope push must fail ErrScopeViolation, got %v", err)
	}
	sensSHA := env.commitOn(t, env.baseSHA, map[string]string{"app.go": "package app\nconst V=9\n", ".env.local": "A=B\n"}, "with env")
	_, credSens := env.leaseAndCred(t, "T-exec", gid, "exec-1", "sess-exec", model.CredentialKindPlanApproval, "", "", 0, `["app.go",".env.local"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", credSens.CredentialID, "sess-exec", fmt.Sprint(credSens.LeaseEpoch), "1", env.baseSHA, sensSHA, execTaskRef); !errors.Is(err, mgit.ErrSensitiveFileForbidden) {
		t.Fatalf("sensitive .env push must fail ErrSensitiveFileForbidden, got %v", err)
	}
	bigSHA := env.commitOn(t, env.baseSHA, map[string]string{"big.bin": strings.Repeat("b", int(mgit.MaxDiffFileSize)+512)}, "big")
	_, credBig := env.leaseAndCred(t, "T-exec", gid, "exec-1", "sess-exec", model.CredentialKindPlanApproval, "", "", 0, `["big.bin"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", credBig.CredentialID, "sess-exec", fmt.Sprint(credBig.LeaseEpoch), "1", env.baseSHA, bigSHA, execTaskRef); err == nil {
		t.Fatal(">5MB file push must be rejected")
	}
	// 其他任务/跨任务推送拒绝（凭据绑定 T-exec 但推 T-other）。
	env.putTask(t, gid, "T-other", "exec-1", "exec-1", "executor", `["app.go"]`)
	_, credCross := env.leaseAndCred(t, "T-exec", gid, "exec-1", "sess-exec", model.CredentialKindPlanApproval, "", "", 0, `["app.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", credCross.CredentialID, "sess-exec", fmt.Sprint(credCross.LeaseEpoch), "1", env.baseSHA, shaB, mgit.TaskBranchRef(gid, "T-other")); !errors.Is(err, mgit.ErrCredentialInvalid) {
		t.Fatalf("cross-task credential push must fail ErrCredentialInvalid, got %v", err)
	}
	// 任务 ref 删除拒绝。
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", credCross.CredentialID, "sess-exec", fmt.Sprint(credCross.LeaseEpoch), "1", shaB, v3HookZeroSHA, execTaskRef); !errors.Is(err, mgit.ErrRefDeletionRejected) {
		t.Fatalf("task ref deletion must fail ErrRefDeletionRejected, got %v", err)
	}
	_ = shaC
}

func TestPreReceiveV3WaveRepairAndReplay(t *testing.T) {
	ctx := context.Background()
	const gid = "G270101-V3W"
	const sid = "S1"
	env := newV3HookTestEnv(t, gid)
	if err := env.db.CreateStage(ctx, model.Stage{StageID: sid, GroupID: gid, Seq: 1, Title: "stage1", Status: model.StageRunning, StageVerifyCommands: []string{"true"}}); err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	if _, err := env.db.LockStageBaseSHAOnce(ctx, sid, env.baseSHA); err != nil {
		t.Fatalf("LockStageBaseSHAOnce: %v", err)
	}
	// group 提交相对 stage_base 修改了 app.go（非测试业务白名单来源）。
	groupTip := env.commitOn(t, env.baseSHA, map[string]string{"app.go": "package app\nconst V = 100\n"}, "group change app")
	env.setRef(t, mgit.GroupMainRef(gid), groupTip)
	// task 行带 approved_scope 以支持 Wave 并集计算。
	env.putTask(t, gid, "T-w1", "exec-1", "exec-1", "executor", `["app.go","util.go"]`)
	if _, err := env.db.DB().ExecContext(ctx, `UPDATE tasks SET stage_id = ?, wave_number = ? WHERE task_id = ?`, sid, 1, "T-w1"); err != nil {
		t.Fatalf("link task to wave: %v", err)
	}
	if err := env.db.CreateWave(ctx, model.Wave{WaveID: "W-s1-1", GroupID: gid, StageID: sid, WaveNumber: 1, WaveRole: model.WaveRoleExecutor, WaveExecutor: "exec-1", Status: model.WaveConflictResolving}); err != nil {
		t.Fatalf("CreateWave: %v", err)
	}

	// ⑤ wave 冲突推送修改 *_test.go 或 Makefile 被拒，白名单内业务文件放行。
	waveRef := mgit.WaveBranchRef(gid, sid, 1)
	waveTestSHA := env.commitOn(t, groupTip, map[string]string{"app_test.go": "package app\n"}, "touch test")
	_, waveCredBad := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-wave", model.CredentialKindWaveConflict, sid, "W-s1-1", 0, `["app.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", waveCredBad.CredentialID, "sess-wave", fmt.Sprint(waveCredBad.LeaseEpoch), "1", groupTip, waveTestSHA, waveRef); !errors.Is(err, mgit.ErrTestModificationForbidden) {
		t.Fatalf("wave touching *_test.go must fail ErrTestModificationForbidden, got %v", err)
	}
	waveMakefileSHA := env.commitOn(t, groupTip, map[string]string{"Makefile": "test:\n\\ttrue\n"}, "touch makefile")
	_, waveCredMK := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-wave", model.CredentialKindWaveConflict, sid, "W-s1-1", 0, `["app.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", waveCredMK.CredentialID, "sess-wave", fmt.Sprint(waveCredMK.LeaseEpoch), "1", groupTip, waveMakefileSHA, waveRef); !errors.Is(err, mgit.ErrTestModificationForbidden) {
		t.Fatalf("wave touching Makefile must fail ErrTestModificationForbidden, got %v", err)
	}
	waveOKSHA := env.commitOn(t, groupTip, map[string]string{"util.go": "package app\nconst U = 1\n"}, "resolve conflict")
	waveLease, waveCredOK := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-wave", model.CredentialKindWaveConflict, sid, "W-s1-1", 0, `["app.go","util.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", waveCredOK.CredentialID, "sess-wave", fmt.Sprint(waveLease.LeaseEpoch), "1", groupTip, waveOKSHA, waveRef); err != nil {
		t.Fatalf("valid wave conflict resolution push should pass: %v", err)
	}

	// repair 负样本：改测试或 Makefile 被拒；非白名单业务文件被拒；合法业务文件放行。
	repRef := mgit.RepairBranchRef(gid, sid, 1)
	repTestSHA := env.commitOn(t, groupTip, map[string]string{"foo_test.go": "package app\n"}, "repair test")
	_, repCredT := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-rep", model.CredentialKindStageRepair, sid, "", 1, `["app.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", repCredT.CredentialID, "sess-rep", fmt.Sprint(repCredT.LeaseEpoch), "1", groupTip, repTestSHA, repRef); !errors.Is(err, mgit.ErrTestModificationForbidden) {
		t.Fatalf("repair touching *_test.go must fail ErrTestModificationForbidden, got %v", err)
	}
	repMKS := env.commitOn(t, groupTip, map[string]string{"Makefile": "all:\n"}, "repair mk")
	_, repCredMK := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-rep", model.CredentialKindStageRepair, sid, "", 1, `["app.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", repCredMK.CredentialID, "sess-rep", fmt.Sprint(repCredMK.LeaseEpoch), "1", groupTip, repMKS, repRef); !errors.Is(err, mgit.ErrTestModificationForbidden) {
		t.Fatalf("repair touching Makefile must fail ErrTestModificationForbidden, got %v", err)
	}
	repOtherSHA := env.commitOn(t, groupTip, map[string]string{"brand_new.go": "package app\n"}, "outside whitelist")
	_, repCredOut := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-rep", model.CredentialKindStageRepair, sid, "", 1, `["brand_new.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", repCredOut.CredentialID, "sess-rep", fmt.Sprint(repCredOut.LeaseEpoch), "1", groupTip, repOtherSHA, repRef); !errors.Is(err, mgit.ErrScopeViolation) {
		t.Fatalf("repair outside stage_base..group whitelist must fail ErrScopeViolation, got %v", err)
	}
	repOKSHA := env.commitOn(t, groupTip, map[string]string{"app.go": "package app\nconst V = 101\n"}, "fix app")
	_, repCredOK := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-rep", model.CredentialKindStageRepair, sid, "", 1, `["app.go"]`)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", repCredOK.CredentialID, "sess-rep", fmt.Sprint(repCredOK.LeaseEpoch), "1", groupTip, repOKSHA, repRef); err != nil {
		t.Fatalf("valid repair push in non-test whitelist failed: %v", err)
	}

	// ⑥ 旧凭据 / 递增 lease_epoch 后旧凭据重放被拒；(nonce, ref, new_sha) 网络重试幂等放行；新凭据正常推送。
	taskRef := mgit.TaskBranchRef(gid, "T-w1")
	push1 := env.commitOn(t, groupTip, map[string]string{"app.go": "package app\nconst V = 201\n"}, "commit 1")
	push2 := env.commitOn(t, push1, map[string]string{"app.go": "package app\nconst V = 202\n"}, "commit 2")
	lease, cred := env.leaseAndCred(t, "T-w1", gid, "exec-1", "sess-rp", model.CredentialKindPlanApproval, "", "", 0, `["app.go"]`)
	epochStr := fmt.Sprint(lease.LeaseEpoch)
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", cred.CredentialID, "sess-rp", epochStr, "1", groupTip, push1, taskRef); err != nil {
		t.Fatalf("first push with new credential failed: %v", err)
	}
	// 相同 (nonce/credential_id, ref, new_sha) 网络重试幂等放行。
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", cred.Nonce, "sess-rp", epochStr, "1", groupTip, push1, taskRef); err != nil {
		t.Fatalf("idempotent retry with same (nonce, ref, new_sha) must pass: %v", err)
	}
	// 用已消费旧凭据推送篡改后的新提交（不同 new_sha）必须拒绝。
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", cred.CredentialID, "sess-rp", epochStr, "1", push1, push2, taskRef); !errors.Is(err, mgit.ErrCredentialInvalid) {
		t.Fatalf("replaying consumed credential for new commit must be rejected, got %v", err)
	}
	// 用已消费凭据推到另一个 ref 也必须拒绝。
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", cred.CredentialID, "sess-rp", epochStr, "1", groupTip, push1, mgit.TaskBranchRef(gid, "T-other-ref")); !errors.Is(err, mgit.ErrCredentialInvalid) {
		t.Fatalf("replaying consumed credential to different ref must be rejected, got %v", err)
	}

	// 租约递增后旧凭据重放拒绝。
	newLease, err := env.db.AcquireOrRotateSessionLease(ctx, model.SessionLease{TaskID: "T-w1", GroupID: gid, SessionID: "sess-rp", ExecutorID: "exec-1"})
	if err != nil {
		t.Fatalf("rotate lease: %v", err)
	}
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", cred.CredentialID, "sess-rp", fmt.Sprint(lease.LeaseEpoch), "1", push1, push2, taskRef); !errors.Is(err, mgit.ErrCredentialInvalid) {
		t.Fatalf("old epoch replay after lease rotation must fail, got %v", err)
	}
	// 不轮换租约直接签发当前 epoch 凭据，再伪造 header lease_epoch 递增时必须拒绝。
	credFreshEpoch, err := env.db.IssueApprovalCredential(ctx, model.ApprovalCredential{
		Kind: model.CredentialKindPlanApproval, GroupID: gid, TaskID: "T-w1", SessionID: "sess-rp",
		LeaseEpoch: newLease.LeaseEpoch, ExpectedBaseSHA: groupTip, ApprovedScopeJSON: `["app.go"]`,
	})
	if err != nil {
		t.Fatalf("issue fresh epoch credential: %v", err)
	}
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", credFreshEpoch.CredentialID, "sess-rp", fmt.Sprint(newLease.LeaseEpoch+1), "1", push1, push2, taskRef); !errors.Is(err, mgit.ErrCredentialInvalid) {
		t.Fatalf("mismatched lease_epoch header must fail ErrCredentialInvalid, got %v", err)
	}
	// 新签发凭据正常推送。
	if err := env.runHook(t, "executor", gid, "", "node-e1", "exec-1", credFreshEpoch.CredentialID, "sess-rp", fmt.Sprint(newLease.LeaseEpoch), "1", push1, push2, taskRef); err != nil {
		t.Fatalf("newly issued credential push should succeed: %v", err)
	}
}

// v3CreateArchitectNode 注册并批准一个独立 architect Node Token。
func v3CreateArchitectNode(t *testing.T, h *harness, nodeID, agentID string) string {
	t.Helper()
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id": nodeID, "role": "architect", "agent_id": agentID,
		"host_app": "antigravity", "hostname": "host-" + nodeID,
		"agent_cli_version": "1.0.0", "git_version": "2.40.0",
	})
	if code != http.StatusOK {
		t.Fatalf("architect node hello: %d %v", code, body)
	}
	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/"+nodeID+"/approve",
		map[string]string{"Authorization": "Bearer " + h.archToken}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("architect node approve: %d %v", code, approved)
	}
	tok, _ := approved["node_token"].(string)
	if tok == "" {
		t.Fatalf("missing architect token in %v", approved)
	}
	return tok
}

func TestPreReceiveV3SmartHTTPPassthrough(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	const gid = "GV3HTTP"
	archToken := v3CreateArchitectNode(t, h, "node-v3-arch", "arch-http")
	execToken := createExecutorNode(t, h, "node-v3-http-exec", "exec-http")

	work := t.TempDir()
	v3Git(t, work, "init", "-b", "main")
	v3Git(t, work, "config", "user.name", "V3 HTTP")
	v3Git(t, work, "config", "user.email", "v3http@example.com")
	if err := os.WriteFile(filepath.Join(work, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatalf("write app.go: %v", err)
	}
	v3Git(t, work, "add", "app.go")
	v3Git(t, work, "commit", "-m", "init")
	baseCommit := strings.TrimSpace(v3Git(t, work, "rev-parse", "HEAD"))

	gitURL := h.http.URL + "/git/" + gid + ".git"
	archAuth := "http.extraHeader=Authorization: Bearer " + archToken
	execAuth := "http.extraHeader=Authorization: Bearer " + execToken

	// 架构师 Node Token 经 Smart HTTP 创建 base（V3_MODE 自动注入 + architect 角色）。
	out, err := gitPushHTTP(work, gitURL, baseCommit+":"+mgit.GroupBaseRef(gid), archAuth)
	if err != nil {
		t.Fatalf("architect create base over Smart HTTP failed: %v\n%s", err, out)
	}
	// 架构师直推 group 被拒。
	if out, err := gitPushHTTP(work, gitURL, baseCommit+":"+mgit.GroupMainRef(gid), archAuth); err == nil {
		t.Fatalf("architect push group must be rejected, got:\n%s", out)
	}
	// 执行器直推 group/merged 被拒。
	for _, ref := range []string{mgit.GroupMainRef(gid), mgit.GroupMergedRef(gid)} {
		if out, err := gitPushHTTP(work, gitURL, baseCommit+":"+ref, execAuth); err == nil {
			t.Fatalf("executor push %s must be rejected, got:\n%s", ref, out)
		}
	}
	// 执行器尝试更新/删除 base（真实新提交快进更新）被拒。
	baseNext := commitFileHTTP(t, work, "next.go", "package app\n")
	if out, err := gitPushHTTP(work, gitURL, baseNext+":"+mgit.GroupBaseRef(gid), execAuth); err == nil {
		t.Fatalf("executor update base must be rejected, got:\n%s", out)
	}
	if out, err := gitPushHTTP(work, gitURL, ":"+mgit.GroupBaseRef(gid), execAuth); err == nil {
		t.Fatalf("executor delete base must be rejected, got:\n%s", out)
	}

	// 准备 DB 任务、租约与一次性凭据，验证请求头透传到 hook。
	now := model.Now()
	if _, err := h.server.store.DB().ExecContext(ctx, `INSERT INTO groups (group_id, status, owner_architect, created_at, updated_at) VALUES (?, 'active', 'arch-http', ?, ?) ON CONFLICT(group_id) DO NOTHING`, gid, now, now); err != nil {
		t.Fatalf("insert http group: %v", err)
	}
	if _, err := h.server.store.DB().ExecContext(ctx, `INSERT INTO tasks (task_id, group_id, title, status, executor, target_executor, assignee_role, approved_scope_json, effective_base_commit, created_at, updated_at) VALUES ('T-http', ?, 'http task', 'in_progress', 'exec-http', 'exec-http', 'executor', '["app.go"]', ?, ?, ?)`, gid, baseCommit, now, now); err != nil {
		t.Fatalf("insert http task: %v", err)
	}
	if _, err := h.server.store.AcquireOrRotateSessionLease(ctx, model.SessionLease{TaskID: "T-http", GroupID: gid, SessionID: "sess-http", ExecutorID: "exec-http"}); err != nil {
		t.Fatalf("lease: %v", err)
	}
	cred, err := h.server.store.IssueApprovalCredential(ctx, model.ApprovalCredential{
		Kind: model.CredentialKindPlanApproval, GroupID: gid, TaskID: "T-http",
		SessionID: "sess-http", LeaseEpoch: 1, ExpectedBaseSHA: baseCommit, ApprovedScopeJSON: `["app.go"]`,
	})
	if err != nil {
		t.Fatalf("issue cred: %v", err)
	}
	v3Git(t, work, "checkout", "-f", "--detach", baseCommit)
	if err := os.WriteFile(filepath.Join(work, "app.go"), []byte("package app\nconst OK = 1\n"), 0o644); err != nil {
		t.Fatalf("write app.go: %v", err)
	}
	v3Git(t, work, "add", "app.go")
	v3Git(t, work, "commit", "-m", "update app")
	commit1 := strings.TrimSpace(v3Git(t, work, "rev-parse", "HEAD"))
	taskRef := mgit.TaskBranchRef(gid, "T-http")

	// 携带 v3 凭据/会话/epoch 请求头 + v3 mode 推送 task ref（SHA 不在分支上也能通过 quarantine diff 检查）。
	out, err = gitPushHTTP(work, gitURL, commit1+":"+taskRef, execAuth,
		"http.extraHeader="+credentialHeader+": "+cred.CredentialID,
		"http.extraHeader="+gitSessionHeader+": sess-http",
		"http.extraHeader="+leaseEpochHeader+": 1",
		"http.extraHeader="+v3ModeHeader+": 1")
	if err != nil {
		t.Fatalf("executor v3 task push over Smart HTTP failed: %v\n%s", err, out)
	}
	// 不带凭据但开启 v3_mode=1 推同一任务被拒（验证 V3_MODE 查询参数/环境透传）。
	commit2 := commitFileHTTP(t, work, "extra.go", "package app\n")
	if out, err := gitPushHTTP(work, gitURL, commit2+":"+mgit.TaskBranchRef(gid, "T-http-2"), execAuth,
		"http.extraHeader="+v3ModeHeader+": 1"); err == nil {
		t.Fatalf("v3 task push without credential must be rejected, got:\n%s", out)
	}
	// 同一凭据不同 new_sha 重放（HTTP 层）拒绝。
	if out, err := gitPushHTTP(work, gitURL, commit2+":"+taskRef, execAuth,
		"http.extraHeader="+credentialHeader+": "+cred.CredentialID,
		"http.extraHeader="+gitSessionHeader+": sess-http",
		"http.extraHeader="+leaseEpochHeader+": 1"); err == nil {
		t.Fatalf("replaying consumed HTTP credential for new sha must fail, got:\n%s", out)
	}
}

func commitFileHTTP(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	v3Git(t, dir, "add", name)
	v3Git(t, dir, "commit", "-m", "add "+name)
	return strings.TrimSpace(v3Git(t, dir, "rev-parse", "HEAD"))
}
