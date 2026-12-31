package mgit

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const (
	v3TestSHA1 = "1111111111111111111111111111111111111111"
	v3TestSHA2 = "2222222222222222222222222222222222222222"
	v3TestZero = "0000000000000000000000000000000000000000"
)

func TestV3ValidateBaseRefMatrix(t *testing.T) {
	ref := GroupBaseRef("g1")
	// 仅架构师可从全零 SHA 创建一次。
	if err := ValidateV3RefUpdate(V3RefUpdateInput{Ref: ref, OldSHA: v3TestZero, NewSHA: v3TestSHA1, Role: "architect"}); err != nil {
		t.Fatalf("architect create base should succeed: %v", err)
	}
	if err := ValidateV3RefUpdate(V3RefUpdateInput{Ref: ref, OldSHA: v3TestZero, NewSHA: v3TestSHA1, Role: "executor"}); !errors.Is(err, ErrBaseImmutable) {
		t.Fatalf("executor create base must fail with ErrBaseImmutable, got %v", err)
	}
	// 任何角色更新（含快进/强推）与删除 base 一律拒绝。
	for _, role := range []string{"architect", "executor"} {
		for _, tc := range []struct{ oldSHA, newSHA string }{
			{v3TestSHA1, v3TestSHA2},
			{v3TestSHA2, v3TestSHA1},
			{v3TestSHA1, v3TestZero},
		} {
			if err := ValidateV3RefUpdate(V3RefUpdateInput{Ref: ref, OldSHA: tc.oldSHA, NewSHA: tc.newSHA, Role: role}); !errors.Is(err, ErrBaseImmutable) {
				t.Fatalf("role=%s update/delete base (%s->%s) must fail with ErrBaseImmutable, got %v", role, tc.oldSHA, tc.newSHA, err)
			}
		}
	}
}

func TestV3ValidateHubInternalAndUnknownRefs(t *testing.T) {
	refs := []string{GroupMainRef("g1"), GroupMergedRef("g1")}
	for _, ref := range refs {
		for _, role := range []string{"architect", "executor"} {
			for _, pair := range [][2]string{{v3TestZero, v3TestSHA1}, {v3TestSHA1, v3TestSHA2}, {v3TestSHA1, v3TestZero}} {
				if err := ValidateV3RefUpdate(V3RefUpdateInput{Ref: ref, OldSHA: pair[0], NewSHA: pair[1], Role: role, CredentialValid: true, CredentialKind: V3CredentialKindPlanApproval}); !errors.Is(err, ErrHubInternalRefOnly) {
					t.Fatalf("client push to %s (%s->%s) role=%s must fail with ErrHubInternalRefOnly, got %v", ref, pair[0], pair[1], role, err)
				}
			}
		}
	}
	for _, ref := range []string{"refs/heads/main", "refs/heads/maesgate/g1/random", "refs/heads/maesgate/g1/task/", "refs/tags/v1"} {
		if err := ValidateV3RefUpdate(V3RefUpdateInput{Ref: ref, OldSHA: v3TestZero, NewSHA: v3TestSHA1, Role: "executor"}); err == nil {
			t.Fatalf("unknown ref %q must be rejected", ref)
		}
		if err := ValidateV3RefUpdate(V3RefUpdateInput{Ref: ref, OldSHA: v3TestSHA1, NewSHA: v3TestZero, Role: "executor"}); err == nil {
			t.Fatalf("unknown ref deletion %q must be rejected", ref)
		}
	}
}

func TestV3ValidateTaskRefMatrix(t *testing.T) {
	ref := TaskBranchRef("g1", "T1")
	base := V3RefUpdateInput{
		Ref: ref, OldSHA: v3TestSHA1, NewSHA: v3TestSHA2, Role: "executor",
		AgentID: "exec-1", NodeID: "node-1", SessionID: "sess-1", LeaseEpoch: 2,
		CredentialValid: true, CredentialKind: V3CredentialKindPlanApproval,
		CredentialGroupID: "g1", CredentialTaskID: "T1", CredentialSessionID: "sess-1", CredentialLeaseEpoch: 2,
		TaskFound: true, TaskAssigneeRole: "executor", TaskExecutorID: "exec-1",
		ApprovedScope: []string{"a.go"}, ChangedFiles: []string{"a.go"},
	}
	if err := ValidateV3RefUpdate(base); err != nil {
		t.Fatalf("valid executor task push failed: %v", err)
	}

	// 执行器缺凭据 / 凭据类型错误 / session 或 epoch 不匹配。
	for name, mut := range map[string]func(*V3RefUpdateInput){
		"missing credential": func(in *V3RefUpdateInput) { in.CredentialValid = false },
		"wrong kind":         func(in *V3RefUpdateInput) { in.CredentialKind = V3CredentialKindWaveConflict },
		"session mismatch":   func(in *V3RefUpdateInput) { in.SessionID = "sess-other" },
		"epoch mismatch":     func(in *V3RefUpdateInput) { in.LeaseEpoch = 3 },
		"other task cred":    func(in *V3RefUpdateInput) { in.CredentialTaskID = "T2" },
	} {
		in := base
		mut(&in)
		if err := ValidateV3RefUpdate(in); !errors.Is(err, ErrCredentialInvalid) {
			t.Fatalf("%s: expected ErrCredentialInvalid, got %v", name, err)
		}
	}

	// 跨任务写入（他人任务或绑定其他任务）拒绝。
	other := base
	other.TaskExecutorID = "exec-2"
	if err := ValidateV3RefUpdate(other); !errors.Is(err, ErrTaskBindingMismatch) {
		t.Fatalf("executor writing unbound task must fail with ErrTaskBindingMismatch, got %v", err)
	}

	// approved_scope 外文件拒绝。
	outScope := base
	outScope.ChangedFiles = []string{"a.go", "b.go"}
	if err := ValidateV3RefUpdate(outScope); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("out-of-scope file must fail with ErrScopeViolation, got %v", err)
	}

	// 敏感文件与 >5MB 大文件拒绝（即使写入 approved_scope 也在敏感/大文件红线拒绝）。
	sens := base
	sens.ApprovedScope = []string{".env.production"}
	sens.ChangedFiles = []string{".env.production"}
	if err := ValidateV3RefUpdate(sens); !errors.Is(err, ErrSensitiveFileForbidden) {
		t.Fatalf("sensitive file must fail with ErrSensitiveFileForbidden, got %v", err)
	}
	big := base
	big.ApprovedScope = []string{"big.bin"}
	big.ChangedFiles = []string{"big.bin"}
	big.LargeFiles = []string{"big.bin"}
	if err := ValidateV3RefUpdate(big); err == nil {
		t.Fatal("large >5MiB file must be rejected")
	}

	// 删除任务 ref 一律拒绝。
	del := base
	del.NewSHA = v3TestZero
	if err := ValidateV3RefUpdate(del); !errors.Is(err, ErrRefDeletionRejected) {
		t.Fatalf("task deletion must fail with ErrRefDeletionRejected, got %v", err)
	}

	// 架构师写执行器任务拒绝；写本人 architect 任务放行且不做 approved_scope 自缚。
	archPushExec := base
	archPushExec.Role = "architect"
	archPushExec.AgentID = "arch-1"
	archPushExec.TaskExecutorID = "exec-1"
	if err := ValidateV3RefUpdate(archPushExec); !errors.Is(err, ErrRoleNotAllowed) {
		t.Fatalf("architect pushing executor task must be rejected with ErrRoleNotAllowed, got %v", err)
	}

	ownArch := archPushExec
	ownArch.TaskAssigneeRole = "architect"
	ownArch.TaskExecutorID = "arch-1"
	ownArch.TaskTargetExecutorID = "arch-1"
	ownArch.CredentialTaskID = "T1"
	ownArch.ApprovedScope = nil
	ownArch.ChangedFiles = []string{"any/business.txt"}
	if err := ValidateV3RefUpdate(ownArch); err != nil {
		t.Fatalf("architect pushing own architect task should succeed without scope self-binding: %v", err)
	}
	otherArch := ownArch
	otherArch.TaskExecutorID = "arch-2"
	otherArch.TaskTargetExecutorID = "arch-2"
	if err := ValidateV3RefUpdate(otherArch); !errors.Is(err, ErrTaskBindingMismatch) {
		t.Fatalf("architect pushing another architect's task must fail, got %v", err)
	}
}

func TestV3ValidateWaveAndRepairRefMatrix(t *testing.T) {
	waveRef := WaveBranchRef("g1", "s1", 3)
	wave := V3RefUpdateInput{
		Ref: waveRef, OldSHA: v3TestSHA1, NewSHA: v3TestSHA2, Role: "executor", AgentID: "exec-1",
		SessionID: "sess-1", LeaseEpoch: 1,
		CredentialValid: true, CredentialKind: V3CredentialKindWaveConflict,
		CredentialGroupID: "g1", CredentialStageID: "s1", CredentialSessionID: "sess-1", CredentialLeaseEpoch: 1,
		WaveExecutor: "exec-1", WaveID: "w-1",
		WaveApprovedScope: []string{"a.go", "x_test.go", "Makefile"}, ChangedFiles: []string{"a.go"},
	}
	if err := ValidateV3RefUpdate(wave); err != nil {
		t.Fatalf("valid wave conflict push failed: %v", err)
	}
	for _, f := range []string{"x_test.go", "Makefile", "package.json", "go.mod"} {
		in := wave
		in.ChangedFiles = []string{f}
		in.WaveApprovedScope = []string{f}
		if err := ValidateV3RefUpdate(in); !errors.Is(err, ErrTestModificationForbidden) {
			t.Fatalf("wave conflict touching %q must fail with ErrTestModificationForbidden, got %v", f, err)
		}
	}
	outWave := wave
	outWave.ChangedFiles = []string{"other.go"}
	if err := ValidateV3RefUpdate(outWave); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("wave outside union scope must fail with ErrScopeViolation, got %v", err)
	}
	otherExec := wave
	otherExec.WaveExecutor = "exec-2"
	if err := ValidateV3RefUpdate(otherExec); !errors.Is(err, ErrTaskBindingMismatch) {
		t.Fatalf("different wave executor must fail, got %v", err)
	}
	archWave := wave
	archWave.Role = "architect"
	if err := ValidateV3RefUpdate(archWave); err == nil {
		t.Fatal("architect client push to wave must be rejected")
	}
	wrongKind := wave
	wrongKind.CredentialKind = V3CredentialKindPlanApproval
	if err := ValidateV3RefUpdate(wrongKind); !errors.Is(err, ErrCredentialInvalid) {
		t.Fatalf("wave push with plan_approval kind must fail, got %v", err)
	}

	repRef := RepairBranchRef("g1", "s1", 2)
	rep := V3RefUpdateInput{
		Ref: repRef, OldSHA: v3TestSHA1, NewSHA: v3TestSHA2, Role: "executor", AgentID: "exec-1",
		CredentialValid: true, CredentialKind: V3CredentialKindStageRepair,
		CredentialGroupID: "g1", CredentialStageID: "s1", CredentialAttempt: 2,
		RepairAllowedFiles: []string{"a.go"}, ChangedFiles: []string{"a.go"},
	}
	if err := ValidateV3RefUpdate(rep); err != nil {
		t.Fatalf("valid repair push failed: %v", err)
	}
	for _, f := range []string{"b_test.go", "Makefile"} {
		in := rep
		in.RepairAllowedFiles = []string{f}
		in.ChangedFiles = []string{f}
		if err := ValidateV3RefUpdate(in); !errors.Is(err, ErrTestModificationForbidden) {
			t.Fatalf("repair touching %q must fail with ErrTestModificationForbidden, got %v", f, err)
		}
	}
	repOut := rep
	repOut.ChangedFiles = []string{"outside.go"}
	if err := ValidateV3RefUpdate(repOut); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("repair outside whitelist must fail with ErrScopeViolation, got %v", err)
	}
	repAttempt := rep
	repAttempt.CredentialAttempt = 1
	if err := ValidateV3RefUpdate(repAttempt); !errors.Is(err, ErrCredentialInvalid) {
		t.Fatalf("repair wrong attempt must fail with ErrCredentialInvalid, got %v", err)
	}
}

func TestV3EvaluateV3RefUpdateRealBareDiff(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)
	store := newTestStore(t)
	ctx := context.Background()
	const repoID = "proj-hook-v3"
	repoDir, err := store.EnsureRepo(ctx, repoID)
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	work := t.TempDir()
	initWorkRepo(t, work)
	baseSHA := strings.TrimSpace(gitOK(t, work, "rev-parse", "HEAD"))
	gitOK(t, work, "remote", "add", "mgit", repoDir)
	gitOK(t, work, "push", "--no-verify", "mgit", baseSHA+":refs/tmp/base")
	gitOK(t, work, "checkout", "-b", "taskwork")
	goodSHA := commitFile(t, work, "app.go", "package app\n// change\n", "change app.go")
	testSHA := commitFile(t, work, "app_test.go", "package app\n", "change test")
	secretSHA := commitFile(t, work, ".env.local", "SECRET=1\n", "add env")
	bigSHA := commitFile(t, work, "big.bin", strings.Repeat("x", int(MaxDiffFileSize)+1024), "add big file")
	for _, sha := range []string{goodSHA, testSHA, secretSHA, bigSHA} {
		gitOK(t, work, "push", "--no-verify", "mgit", sha+":refs/tmp/"+sha[:8])
	}
	gitOK(t, work, "push", "mgit", ":refs/tmp/base", ":refs/tmp/"+goodSHA[:8], ":refs/tmp/"+testSHA[:8], ":refs/tmp/"+secretSHA[:8], ":refs/tmp/"+bigSHA[:8])

	taskRef := TaskBranchRef("g1", "T1")
	if err := store.EvaluateV3RefUpdate(ctx, repoID, V3RefUpdateInput{
		Ref: taskRef, OldSHA: baseSHA, NewSHA: goodSHA, Role: "executor",
		AgentID: "exec-1", CredentialValid: true, CredentialKind: V3CredentialKindPlanApproval,
		TaskFound: true, TaskAssigneeRole: "executor", TaskExecutorID: "exec-1",
		ApprovedScope: []string{"app.go"},
	}); err != nil {
		t.Fatalf("in-scope diff evaluation failed: %v", err)
	}
	if err := store.EvaluateV3RefUpdate(ctx, repoID, V3RefUpdateInput{
		Ref: taskRef, OldSHA: baseSHA, NewSHA: goodSHA, Role: "executor",
		AgentID: "exec-1", CredentialValid: true, CredentialKind: V3CredentialKindPlanApproval,
		TaskFound: true, TaskAssigneeRole: "executor", TaskExecutorID: "exec-1",
		ApprovedScope: []string{"other.go"},
	}); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("server-recomputed out-of-scope diff must fail with ErrScopeViolation, got %v", err)
	}
	if err := store.EvaluateV3RefUpdate(ctx, repoID, V3RefUpdateInput{
		Ref: WaveBranchRef("g1", "s1", 1), OldSHA: baseSHA, NewSHA: testSHA, Role: "executor",
		AgentID: "exec-1", CredentialValid: true, CredentialKind: V3CredentialKindWaveConflict,
		WaveExecutor: "exec-1", WaveApprovedScope: []string{"app_test.go"},
	}); !errors.Is(err, ErrTestModificationForbidden) {
		t.Fatalf("server-recomputed wave test diff must fail with ErrTestModificationForbidden, got %v", err)
	}
	if err := store.EvaluateV3RefUpdate(ctx, repoID, V3RefUpdateInput{
		Ref: taskRef, OldSHA: baseSHA, NewSHA: secretSHA, Role: "executor",
		AgentID: "exec-1", CredentialValid: true, CredentialKind: V3CredentialKindPlanApproval,
		TaskFound: true, TaskAssigneeRole: "executor", TaskExecutorID: "exec-1",
		ApprovedScope: []string{".env.local"},
	}); !errors.Is(err, ErrSensitiveFileForbidden) {
		t.Fatalf("server-recomputed sensitive diff must fail with ErrSensitiveFileForbidden, got %v", err)
	}
	if err := store.EvaluateV3RefUpdate(ctx, repoID, V3RefUpdateInput{
		Ref: taskRef, OldSHA: baseSHA, NewSHA: bigSHA, Role: "executor",
		AgentID: "exec-1", CredentialValid: true, CredentialKind: V3CredentialKindPlanApproval,
		TaskFound: true, TaskAssigneeRole: "executor", TaskExecutorID: "exec-1",
		ApprovedScope: []string{"big.bin"},
	}); err == nil {
		t.Fatal("server-recomputed >5MiB diff must fail")
	}
}
