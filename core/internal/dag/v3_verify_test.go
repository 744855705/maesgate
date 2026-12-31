package dag

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// ---------------------------------------------------------------------------
// 测试夹具（全部以 v3vtest 前缀避免与同包测试助手重名）
// ---------------------------------------------------------------------------

func v3vtestNewEngine(t *testing.T) (*Engine, *db.Store, string) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "v3verify.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	gid := "G270101-003-V"
	_, err = store.DB().Exec(`INSERT INTO groups (group_id, title, status, default_executor, default_model, default_model_provider, default_reasoning_effort, project_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		gid, "v3 verify test group", string(model.GroupActive), "exec-default", "model-default", "prov-default", "medium", "proj-v3-test")
	if err != nil {
		t.Fatalf("insert group: %v", err)
	}
	return NewEngine(store), store, gid
}

func v3vtestCreateStage(t *testing.T, store *db.Store, gid, sid string, docsOnly bool, cmds []string, attempts int) {
	t.Helper()
	err := store.CreateStage(context.Background(), model.Stage{
		StageID: sid, GroupID: gid, Seq: 1, Title: "stage " + sid,
		Status: model.StageVerifying, FixSubStatus: model.StageFixNone,
		StageBaseSHA: "base-sha-" + sid, DocsOnly: docsOnly,
		StageVerifyCommands: cmds, AutoFixAttempts: attempts,
	})
	if err != nil {
		t.Fatalf("CreateStage %s: %v", sid, err)
	}
}

func v3vtestAddTask(t *testing.T, store *db.Store, gid, sid, tid, scopeJSON string) {
	t.Helper()
	if scopeJSON == "" {
		scopeJSON = `{"files":[]}`
	}
	_, err := store.DB().Exec(`INSERT INTO tasks (task_id, group_id, title, status, stage_id, approved_scope_json, session_id, lease_epoch) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		tid, gid, "task "+tid, string(model.StatusAwaitingWaveMerge), sid, scopeJSON, "sess-"+tid, 2)
	if err != nil {
		t.Fatalf("insert task %s: %v", tid, err)
	}
}

func v3vtestGetStage(t *testing.T, store *db.Store, sid string) *model.Stage {
	t.Helper()
	st, err := store.GetStage(context.Background(), sid)
	if err != nil {
		t.Fatalf("GetStage %s: %v", sid, err)
	}
	return st
}

func v3vtestGroupStatus(t *testing.T, store *db.Store, gid string) model.GroupStatus {
	t.Helper()
	var s model.GroupStatus
	if err := store.DB().QueryRow(`SELECT status FROM groups WHERE group_id = ?`, gid).Scan(&s); err != nil {
		t.Fatalf("query group status: %v", err)
	}
	return s
}

func v3vtestEvents(t *testing.T, store *db.Store, gid string) []model.GroupEvent {
	t.Helper()
	evs, err := store.ListGroupEventsSince(context.Background(), gid, 0, 1000)
	if err != nil {
		t.Fatalf("ListGroupEventsSince: %v", err)
	}
	return evs
}

func v3vtestRequireEvent(t *testing.T, evs []model.GroupEvent, wantType string) model.GroupEvent {
	t.Helper()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].EventType == wantType {
			return evs[i]
		}
	}
	t.Fatalf("event %q not found in %+v", wantType, evTypesV3(evs))
	return model.GroupEvent{}
}

func evTypesV3(evs []model.GroupEvent) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.EventType)
	}
	return out
}

func v3vtestEventPayload(t *testing.T, ev model.GroupEvent) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &m); err != nil {
		t.Fatalf("decode payload %s: %v", ev.PayloadJSON, err)
	}
	return m
}

func v3vtestAssertGroupSeqContiguous(t *testing.T, store *db.Store, gid string) {
	t.Helper()
	evs := v3vtestEvents(t, store, gid)
	for i, ev := range evs {
		want := int64(i + 1)
		if ev.GroupSeq != want {
			t.Fatalf("group_seq not contiguous at index %d: got %d, want %d (all=%+v)", i, ev.GroupSeq, want, evTypesV3(evs))
		}
	}
}

// ---------------------------------------------------------------------------
// 纯洁态守卫与基础纯函数
// ---------------------------------------------------------------------------

func TestV3VerifyPurityGuardsAndStageBaseSHAOnce(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-PURE", false, []string{"go test ./..."}, 0)

	st := v3vtestGetStage(t, store, "S-PURE")
	for _, err := range []error{
		EnsureV3StageNotVerifying(st),
		EnsureV3StageCodeChangeAllowed(st),
		EnsureV3StageCanAddWave(st),
		EnsureV3StageCanAddTask(st),
		e.AssertV3StageNotVerifying(ctx, "S-PURE"),
		e.AssertV3StageCanAddWave(ctx, "S-PURE"),
	} {
		if !errors.Is(err, ErrV3StageVerifyingPurity) {
			t.Fatalf("expected ErrV3StageVerifyingPurity, got %v", err)
		}
	}

	// verifying 状态下 RecordV3StageCheckResult 合法，但不能在 done/running 态调用。
	if _, err := store.DB().Exec(`UPDATE stages SET status = ? WHERE stage_id = ?`, string(model.StageRunning), "S-PURE"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-PURE", Passed: true, GroupHeadSHA: "h1"}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition outside verifying, got %v", err)
	}

	// architect_fixing 允许追加修补 Wave；auto_fixing 禁止手动追加。
	if _, err := store.DB().Exec(`UPDATE stages SET status = ?, fix_sub_status = ? WHERE stage_id = ?`, string(model.StageVerifyFailedFixing), string(model.StageFixArchitectFixing), "S-PURE"); err != nil {
		t.Fatal(err)
	}
	if err := e.AssertV3StageCanAddWave(ctx, "S-PURE"); err != nil {
		t.Fatalf("architect_fixing should allow adding repair Wave: %v", err)
	}
	if _, err := store.DB().Exec(`UPDATE stages SET fix_sub_status = ? WHERE stage_id = ?`, string(model.StageFixAutoFixing), "S-PURE"); err != nil {
		t.Fatal(err)
	}
	if err := e.AssertV3StageCanAddWave(ctx, "S-PURE"); err == nil {
		t.Fatal("auto_fixing must not allow manual Wave append")
	}

	// stage_base_sha 首次锁死后绝不覆写（即便传不同 baseSHA）。
	s1, err := e.LockV3StageBaseSHAOnce(ctx, "S-PURE", "base-sha-S-PURE")
	if err != nil || s1 != "base-sha-S-PURE" {
		t.Fatalf("LockV3StageBaseSHAOnce first = %q, %v", s1, err)
	}
	s2, err := e.LockV3StageBaseSHAOnce(ctx, "S-PURE", "forged-other-base")
	if err != nil || s2 != "base-sha-S-PURE" {
		t.Fatalf("LockV3StageBaseSHAOnce overwrote immutable base: %q, %v", s2, err)
	}

	if ValidateV3StageVerifyCommands(false, nil) == nil {
		t.Fatal("non docs_only with empty commands must fail")
	}
	if ValidateV3StageVerifyCommands(true, nil) != nil {
		t.Fatal("docs_only with empty commands must pass")
	}
	if !IsV3StageDocsOnlyDiff([]string{"docs/a.md", "README.md", "doc/img.png"}) {
		t.Fatal("docs files should be recognized as doc-only")
	}
	if IsV3StageDocsOnlyDiff([]string{"docs/a.md", "core/a.go"}) {
		t.Fatal("non-doc code file must fail doc-only check")
	}
}

// ---------------------------------------------------------------------------
// 第一阶：infra_transient、docs_only 门禁、通过锚点
// ---------------------------------------------------------------------------

func TestV3VerifyInfraTransientDoesNotConsumeAttempts(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-INFRA", false, []string{"go test ./..."}, 1)

	res, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{
		StageID: "S-INFRA", ErrorClass: model.ErrorClassInfraTransient, Passed: false,
		GroupHeadSHA: "sha-infra-1", Message: "executor node offline: dial tcp timeout",
	})
	if err != nil {
		t.Fatalf("RecordV3StageCheckResult infra: %v", err)
	}
	if res.Outcome != V3VerifyOutcomeInfraWaiting || res.Stage.Status != model.StageVerifying || res.Stage.AutoFixAttempts != 1 {
		t.Fatalf("infra_transient must stay verifying without incrementing attempts: %+v", res.Stage)
	}
	if res.Stage.FixSubStatus != model.StageFixNone {
		t.Fatalf("fix_sub_status must stay empty on infra: %q", res.Stage.FixSubStatus)
	}
	ev := v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventStageVerifyInfraWait)
	p := v3vtestEventPayload(t, ev)
	if p["error_class"] != string(model.ErrorClassInfraTransient) {
		t.Fatalf("infra event payload missing error_class: %v", p)
	}
	v3vtestAssertGroupSeqContiguous(t, store, gid)
}

func TestV3VerifyDocsOnlyAndMissingCommandsFailClosed(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)

	// 1) docs_only=false 但 stage_verify_commands 为空，即便回执 Passed=true 也必须 fail-closed。
	v3vtestCreateStage(t, store, gid, "S-EMPTYCMD", false, nil, 0)
	r1, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-EMPTYCMD", Passed: true, GroupHeadSHA: "h-empty", DiffFiles: []string{"core/a.go"}})
	if err != nil {
		t.Fatalf("S-EMPTYCMD err: %v", err)
	}
	if r1.Stage.Status != model.StageVerifyFailedFixing || r1.Stage.FixSubStatus != model.StageFixArchitectFixing {
		t.Fatalf("missing commands must fail-closed to architect_fixing: %+v", r1.Stage)
	}
	ev1 := v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventStageVerifyEscalated)
	if got := v3vtestEventPayload(t, ev1)["reason"]; got != "missing_stage_verify_commands" {
		t.Fatalf("escalation reason = %v", got)
	}

	// 2) docs_only=true 但实际 diff 含非文档文件 → fail-closed。
	v3vtestCreateStage(t, store, gid, "S-DOCBAD", true, nil, 0)
	r2, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-DOCBAD", Passed: true, GroupHeadSHA: "h-docbad", DiffFiles: []string{"docs/ok.md", "core/internal/foo.go"}})
	if err != nil {
		t.Fatalf("S-DOCBAD err: %v", err)
	}
	if r2.Stage.Status != model.StageVerifyFailedFixing || r2.Stage.FixSubStatus != model.StageFixArchitectFixing {
		t.Fatalf("docs_only non-doc diff must fail-closed: %+v", r2.Stage)
	}

	// 3) 正样本：docs_only=true 且全部 diff 为文档 → 正常过第一阶。
	v3vtestCreateStage(t, store, gid, "S-DOCOK", true, nil, 0)
	r3, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-DOCOK", Passed: true, GroupHeadSHA: "h-docok", DiffFiles: []string{"docs/guide.md", "README.md"}})
	if err != nil {
		t.Fatalf("S-DOCOK err: %v", err)
	}
	if r3.Outcome != V3VerifyOutcomeChecksPassed || r3.Stage.Status != model.StageVerifying || r3.Stage.LastVerifiedGroupSHA != "h-docok" {
		t.Fatalf("docs_only positive pass mismatch: %+v", r3)
	}
	v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventStageChecksPassed)
}

func TestV3VerifyPassAnchorsGroupHeadAndRequiresSHA(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-PASS", false, []string{"go test -race ./..."}, 0)

	// 空 GroupHeadSHA 拒绝锚定且不污染已有状态。
	if _, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-PASS", Passed: true}); err == nil {
		t.Fatal("pass without group_head_sha must fail")
	}
	if got := v3vtestGetStage(t, store, "S-PASS").LastVerifiedGroupSHA; got != "" {
		t.Fatalf("failed pass must roll back anchor, got %q", got)
	}

	res, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-PASS", ChecksPassed: true, GroupHeadSHA: "sha-group-abc", DiffFiles: []string{"core/a.go"}})
	if err != nil {
		t.Fatalf("RecordV3StageCheckResult pass: %v", err)
	}
	if res.Outcome != V3VerifyOutcomeChecksPassed || res.Stage.Status != model.StageVerifying || res.Stage.LastVerifiedGroupSHA != "sha-group-abc" || res.LastVerifiedGroupSHA != "sha-group-abc" {
		t.Fatalf("pass anchor mismatch: %+v", res)
	}
	ev := v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventStageChecksPassed)
	if ev.EventType != "stage_checks_passed" {
		t.Fatalf("event name mismatch: %q", ev.EventType)
	}
}

// ---------------------------------------------------------------------------
// 第一阶失败：0 Token 归因 + 排除测试与测试配置的 stage_repair 凭据 + 两轮限制
// ---------------------------------------------------------------------------

func TestV3VerifyExecutionFailureAttributionAndRepairScope(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-FAIL", false, []string{"go test ./..."}, 0)

	v3vtestAddTask(t, store, gid, "S-FAIL", "T-A", `{"files":["core/internal/a/foo.go","core/internal/a/foo_test.go","Makefile"]}`)
	v3vtestAddTask(t, store, gid, "S-FAIL", "T-B", `{"files":["core/internal/b/bar.go"]}`)
	v3vtestAddTask(t, store, gid, "S-FAIL", "T-C", `{"files":["core/internal/c/baz.go"]}`)

	diff := []string{
		"core/internal/a/foo.go", "core/internal/a/foo_test.go", "Makefile", "package.json",
		".env", "docs/guide.md", "core/internal/b/bar.go", "scripts/vitest.config.ts",
	}
	res, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{
		StageID: "S-FAIL", ErrorClass: model.ErrorClassExecutionFailure, Passed: false,
		GroupHeadSHA: "sha-head-1", DiffFiles: diff,
		FailureOutput: "--- FAIL: TestFoo (0.01s)\n    /workspace/repo/core/internal/a/foo.go:88: expected 1 got 2\n",
		SessionID:     "sess-repair-exec", LeaseEpoch: 9,
	})
	if err != nil {
		t.Fatalf("RecordV3StageCheckResult failure: %v", err)
	}
	if res.Outcome != V3VerifyOutcomeAutoFixing || res.Stage.Status != model.StageVerifyFailedFixing || res.Stage.FixSubStatus != model.StageFixAutoFixing || res.Stage.AutoFixAttempts != 1 {
		t.Fatalf("expected auto_fixing attempt 1: %+v", res.Stage)
	}
	if len(res.SuspectedTasks) != 1 || res.SuspectedTasks[0] != "T-A" {
		t.Fatalf("deterministic attribution mismatch: %v", res.SuspectedTasks)
	}
	cred := res.RepairCredential
	if cred == nil || res.RepairApprovalID != cred.CredentialID || cred.Kind != model.CredentialKindStageRepair {
		t.Fatalf("missing stage_repair credential: %+v", res)
	}
	if cred.Attempt != 1 || cred.StageID != "S-FAIL" || cred.GroupID != gid || cred.SessionID != "sess-repair-exec" || cred.LeaseEpoch != 9 || cred.ExpectedBaseSHA != "sha-head-1" {
		t.Fatalf("credential binding mismatch: %+v", cred)
	}
	if cred.TaskID != "T-A" {
		t.Fatalf("credential default task binding should be suspected task T-A, got %q", cred.TaskID)
	}
	if res.RepairRef != mgit.RepairBranchRef(gid, "S-FAIL", 1) {
		t.Fatalf("repair ref = %q", res.RepairRef)
	}

	var scope []string
	if err := json.Unmarshal([]byte(cred.ApprovedScopeJSON), &scope); err != nil {
		t.Fatalf("decode ApprovedScopeJSON: %v", err)
	}
	wantIn := map[string]bool{"core/internal/a/foo.go": false, "core/internal/b/bar.go": false, "docs/guide.md": false}
	for _, s := range scope {
		if _, ok := wantIn[s]; ok {
			wantIn[s] = true
		}
		if mgit.IsTestOrTestConfigFile(s) || mgit.IsForbiddenSensitivePath(s) {
			t.Fatalf("forbidden test/config/sensitive file leaked into repair whitelist: %s (scope=%v)", s, scope)
		}
	}
	for k, seen := range wantIn {
		if !seen {
			t.Fatalf("expected business file %s in whitelist %v", k, scope)
		}
	}

	// 凭据可用 Store.ValidateApprovalCredential 校验通过（证明落库格式与底座完全一致）。
	if _, err := store.ValidateApprovalCredential(ctx, res.RepairApprovalID, "sess-repair-exec", 9); err != nil {
		t.Fatalf("ValidateApprovalCredential failed on issued stage_repair: %v", err)
	}
}

func TestV3VerifyCompleteAutoFixCleanTreeAndExhaustion(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-LOOP", false, []string{"go test ./..."}, 0)

	// 启动第 1 轮自动修复。
	r1, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{
		StageID: "S-LOOP", ErrorClass: model.ErrorClassExecutionFailure, DiffFiles: []string{"pkg/a.go", "pkg/a_test.go"},
		GroupHeadSHA: "h-0", FailureOutput: "pkg/a.go:10: fail",
	})
	if err != nil || r1.RepairCredential == nil {
		t.Fatalf("round 1 dispatch failed: %v", err)
	}
	cred1 := r1.RepairCredential.CredentialID

	// 复测期间 infra_transient 不计次、保持 auto_fixing。
	ri, err := e.CompleteV3StageAutoFix(ctx, V3StageAutoFixCompleteInput{StageID: "S-LOOP", ErrorClass: model.ErrorClassInfraTransient, Message: "network cut"})
	if err != nil || ri.Stage.Status != model.StageVerifyFailedFixing || ri.Stage.FixSubStatus != model.StageFixAutoFixing || ri.Stage.AutoFixAttempts != 1 {
		t.Fatalf("infra retest should stay auto_fixing attempts=1: res=%+v err=%v", ri, err)
	}

	// 第 1 轮干净树复测未通过 → 自动进入第 2 轮并签发 Attempt=2 凭据（范围沿用非测试白名单）。
	r2, err := e.CompleteV3StageAutoFix(ctx, V3StageAutoFixCompleteInput{
		StageID: "S-LOOP", FixCommitSHA: "C-fix-1", CleanTreeVerified: true, VerifiedHeadSHA: "WRONG-HEAD",
		FailureOutput: "pkg/a.go:12: still failing",
	})
	if err != nil {
		t.Fatalf("CompleteV3StageAutoFix round 2: %v", err)
	}
	if r2.Outcome != V3VerifyOutcomeAutoFixing || r2.Stage.AutoFixAttempts != 2 || r2.Stage.FixSubStatus != model.StageFixAutoFixing {
		t.Fatalf("expected attempt 2 auto_fixing: %+v", r2.Stage)
	}
	if r2.RepairCredential == nil || r2.RepairCredential.Attempt != 2 || r2.RepairRef != mgit.RepairBranchRef(gid, "S-LOOP", 2) {
		t.Fatalf("attempt 2 credential mismatch: %+v", r2.RepairCredential)
	}
	if r2.RepairCredential.ApprovedScopeJSON != `["pkg/a.go"]` {
		t.Fatalf("attempt 2 scope should exclude tests and preserve business whitelist: %s", r2.RepairCredential.ApprovedScopeJSON)
	}
	if _, err := store.ValidateApprovalCredential(ctx, cred1, r1.RepairCredential.SessionID, r1.RepairCredential.LeaseEpoch); err == nil {
		t.Fatal("round 1 unconsumed repair credential must be revoked once round 2 starts")
	}

	// 第 2 轮复测仍未通过（已达 2 次上限）→ 转 architect_fixing + stage_verify_escalated。
	r3, err := e.CompleteV3StageAutoFix(ctx, V3StageAutoFixCompleteInput{
		StageID: "S-LOOP", FixCommitSHA: "C-fix-2", CleanTreeVerified: false, VerifiedHeadSHA: "C-fix-2",
	})
	if err != nil {
		t.Fatalf("CompleteV3StageAutoFix exhaustion: %v", err)
	}
	if r3.Outcome != V3VerifyOutcomeArchitectFixing || r3.Stage.FixSubStatus != model.StageFixArchitectFixing || r3.Stage.Status != model.StageVerifyFailedFixing {
		t.Fatalf("expected architect_fixing after 2 failed attempts: %+v", r3.Stage)
	}
	evLast := v3vtestEvents(t, store, gid)
	last := evLast[len(evLast)-1]
	if last.EventType != V3EventStageVerifyEscalated {
		t.Fatalf("last event must be stage_verify_escalated, got %s", last.EventType)
	}
	if _, err := store.ValidateApprovalCredential(ctx, r2.RepairCredential.CredentialID, r2.RepairCredential.SessionID, r2.RepairCredential.LeaseEpoch); err == nil {
		t.Fatal("unconsumed repair credential must be revoked once escalated to architect_fixing")
	}

	// 干净树复测通过路径（独立 Stage 验证 CleanTreeVerified + VerifiedHeadSHA == FixCommitSHA）。
	v3vtestCreateStage(t, store, gid, "S-CLEAN", false, []string{"go test ./..."}, 0)
	_, err = e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-CLEAN", ErrorClass: model.ErrorClassExecutionFailure, DiffFiles: []string{"pkg/b.go"}, GroupHeadSHA: "h-c0", FailureOutput: "pkg/b.go:3: fail"})
	if err != nil {
		t.Fatal(err)
	}
	okRes, err := e.CompleteV3StageAutoFix(ctx, V3StageAutoFixCompleteInput{
		StageID: "S-CLEAN", FixCommitSHA: "C_fix_clean", CleanTreeVerified: true, VerifiedHeadSHA: "C_fix_clean",
	})
	if err != nil {
		t.Fatalf("clean tree pass failed: %v", err)
	}
	if okRes.Stage.Status != model.StageVerifying || okRes.Stage.FixSubStatus != model.StageFixNone || okRes.Stage.LastVerifiedGroupSHA != "C_fix_clean" || okRes.Stage.ReviewedCommitSHA != "" {
		t.Fatalf("clean tree pass stage state wrong: %+v", okRes.Stage)
	}
	if okRes.Outcome != V3VerifyOutcomeAutoFixVerified {
		t.Fatalf("outcome = %s", okRes.Outcome)
	}
}

func TestV3VerifyReportScopeExceededSkipsRemainingRetries(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-SCOPE", false, []string{"go test ./..."}, 0)

	r1, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{
		StageID: "S-SCOPE", ErrorClass: model.ErrorClassExecutionFailure, DiffFiles: []string{"pkg/x.go"}, GroupHeadSHA: "h-s1", FailureOutput: "pkg/x.go:1: err",
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := e.ReportV3StageAutoFixScopeExceeded(ctx, "S-SCOPE", []string{"Makefile", "pkg/x_test.go"}, "must modify Makefile test target")
	if err != nil {
		t.Fatalf("ReportV3StageAutoFixScopeExceeded: %v", err)
	}
	if st.Status != model.StageVerifyFailedFixing || st.FixSubStatus != model.StageFixArchitectFixing || st.AutoFixAttempts != 1 {
		t.Fatalf("scope_exceeded must skip remaining retries (attempts stays 1) and go architect_fixing: %+v", st)
	}
	ev := v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventStageVerifyEscalated)
	p := v3vtestEventPayload(t, ev)
	if p["reason"] != "scope_exceeded" {
		t.Fatalf("escalation reason = %v", p["reason"])
	}
	// scope_exceeded 后架构师可以追加修补 Wave。
	if err := EnsureV3StageCanAddWave(st); err != nil {
		t.Fatalf("architect_fixing after scope_exceeded must allow appending Wave: %v", err)
	}
	if _, err := store.ValidateApprovalCredential(ctx, r1.RepairApprovalID, r1.RepairCredential.SessionID, r1.RepairCredential.LeaseEpoch); err == nil {
		t.Fatal("prior stage_repair credential must be revoked on scope_exceeded")
	}
}

// ---------------------------------------------------------------------------
// 第二阶：只读 helper_review 报告格式校验（绝不越权直接打回）
// ---------------------------------------------------------------------------

func TestV3VerifyHelperReviewContract(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-REV", false, []string{"go test ./..."}, 0)
	if _, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-REV", Passed: true, GroupHeadSHA: "sha-reviewed-1"}); err != nil {
		t.Fatal(err)
	}
	beforeCount := len(v3vtestEvents(t, store, gid))

	lines30 := strings.TrimSpace(strings.Repeat("ok line\n", 30))
	lines31 := strings.TrimSpace(strings.Repeat("bad line\n", 31))

	invalidInputs := []V3StageHelperReviewInput{
		{StageID: "S-REV", ReviewedCommitSHA: "", Summary: "ok", FindingsPointer: "ref://1"},
		{StageID: "S-REV", ReviewedCommitSHA: "sha-reviewed-1", Summary: "", FindingsPointer: "ref://1"},
		{StageID: "S-REV", ReviewedCommitSHA: "sha-reviewed-1", Summary: lines31, FindingsPointer: "ref://1"},
		{StageID: "S-REV", ReviewedCommitSHA: "sha-reviewed-1", Summary: "ok summary"},
		{StageID: "S-REV", ReviewedCommitSHA: "sha-reviewed-1", Summary: "ok", Findings: []V3StageReviewFinding{{Path: "", Line: 1}}},
		{StageID: "S-REV", ReviewedCommitSHA: "sha-reviewed-1", Summary: "ok", Findings: []V3StageReviewFinding{{Path: "core/a.go", Line: 0}}},
		// reviewed_commit_sha 与第一阶 last_verified_group_sha 不一致（陈旧报告）。
		{StageID: "S-REV", ReviewedCommitSHA: "sha-stale-old", Summary: "ok", FindingsPointer: "ref://1"},
	}
	for i, in := range invalidInputs {
		if _, err := e.RecordV3StageHelperReview(ctx, in); err == nil {
			t.Fatalf("invalid review case %d must fail", i)
		}
	}
	if got := v3vtestGetStage(t, store, "S-REV"); got.Status != model.StageVerifying || got.ReviewedCommitSHA != "" {
		t.Fatalf("invalid review must not mutate stage: %+v", got)
	}
	if got := len(v3vtestEvents(t, store, gid)); got != beforeCount {
		t.Fatalf("invalid review must not emit events: %d -> %d", beforeCount, got)
	}

	ok, err := e.RecordV3StageHelperReview(ctx, V3StageHelperReviewInput{
		StageID: "S-REV", ReviewedCommitSHA: "sha-reviewed-1", Summary: lines30,
		Findings:        []V3StageReviewFinding{{Path: "core/a.go", Line: 42, Severity: "minor", Title: "note"}},
		FindingsPointer: "artifact://helper/runs/run-1/result.md",
	})
	if err != nil {
		t.Fatalf("valid helper review failed: %v", err)
	}
	if ok.Stage.Status != model.StageVerifying || ok.Stage.ReviewedCommitSHA != "sha-reviewed-1" {
		t.Fatalf("valid review must persist sha and keep verifying: %+v", ok.Stage)
	}
	ev := v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventStageVerifyingReady)
	if ev.EventType != "stage_verifying_ready" {
		t.Fatalf("must use exact semantic wakeup event stage_verifying_ready, got %q", ev.EventType)
	}

	// 在非 verifying 状态下拒绝落 review（绝不越权）。
	if _, err := e.RejectV3Stage(ctx, "S-REV", "architect wants changes"); err != nil {
		t.Fatalf("RejectV3Stage: %v", err)
	}
	if _, err := e.RecordV3StageHelperReview(ctx, V3StageHelperReviewInput{StageID: "S-REV", ReviewedCommitSHA: "sha-reviewed-1", Summary: "ok", FindingsPointer: "ref://2"}); err == nil {
		t.Fatal("helper review in architect_fixing must be rejected")
	}
}

// ---------------------------------------------------------------------------
// 第三阶：三方 SHA CAS 封口、ready_to_merge 联动、Reject 与终态不可逆
// ---------------------------------------------------------------------------

func TestV3VerifySealCASAndGroupReadyToMerge(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	for _, sid := range []string{"S-1", "S-2"} {
		v3vtestCreateStage(t, store, gid, sid, false, []string{"go test ./..."}, 0)
		if _, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: sid, Passed: true, GroupHeadSHA: "H-100"}); err != nil {
			t.Fatal(err)
		}
	}

	// 未做二阶 review 不可封口。
	if _, err := e.SealV3Stage(ctx, "S-1", "H-100"); !errors.Is(err, ErrV3StageSealCAS) {
		t.Fatalf("expected ErrV3StageSealCAS when review missing, got %v", err)
	}
	for _, sid := range []string{"S-1", "S-2"} {
		if _, err := e.RecordV3StageHelperReview(ctx, V3StageHelperReviewInput{StageID: sid, ReviewedCommitSHA: "H-100", Summary: "all good", FindingsPointer: "ref://r"}); err != nil {
			t.Fatal(err)
		}
	}

	// group HEAD 与 reviewed 不一致 → CAS 拒绝。
	if _, err := e.SealV3Stage(ctx, "S-1", "H-999"); !errors.Is(err, ErrV3StageSealCAS) {
		t.Fatalf("expected ErrV3StageSealCAS on head mismatch, got %v", err)
	}

	// 封口 S-1 后还有一个 Stage 未完成，大组保持 active。
	s1, err := e.SealV3Stage(ctx, "S-1", "H-100")
	if err != nil || s1.Status != model.StageDone {
		t.Fatalf("SealV3Stage S-1 failed: %v %+v", err, s1)
	}
	if gs := v3vtestGroupStatus(t, store, gid); gs != model.GroupActive {
		t.Fatalf("group must remain active while S-2 open, got %s", gs)
	}
	// done 终态不可逆，重复 seal 拒绝。
	if _, err := e.SealV3Stage(ctx, "S-1", "H-100"); err == nil {
		t.Fatal("sealing already-done stage must fail")
	}

	// 封口 S-2 后全部 Stage done → 大组自动转 ready_to_merge。
	if _, err := e.SealV3Stage(ctx, "S-2", "H-100"); err != nil {
		t.Fatalf("SealV3Stage S-2: %v", err)
	}
	if gs := v3vtestGroupStatus(t, store, gid); gs != model.GroupReadyToMerge {
		t.Fatalf("group should transition to ready_to_merge when all stages done, got %s", gs)
	}
	v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventGroupReadyToMerge)
}

func TestV3VerifyRejectAndTerminalGroupFreeze(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-RJ", false, []string{"go test ./..."}, 0)
	if _, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-RJ", Passed: true, GroupHeadSHA: "H-RJ"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordV3StageHelperReview(ctx, V3StageHelperReviewInput{StageID: "S-RJ", ReviewedCommitSHA: "H-RJ", Summary: "concerns", Findings: []V3StageReviewFinding{{Path: "pkg/a.go", Line: 5}}}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.RejectV3Stage(ctx, "S-RJ", ""); err == nil {
		t.Fatal("empty reject reason should be rejected")
	}
	st, err := e.RejectV3Stage(ctx, "S-RJ", "AC-3 not satisfied on boundary input")
	if err != nil {
		t.Fatalf("RejectV3Stage: %v", err)
	}
	if st.Status != model.StageVerifyFailedFixing || st.FixSubStatus != model.StageFixArchitectFixing || st.ReviewedCommitSHA != "" {
		t.Fatalf("RejectV3Stage state wrong: %+v", st)
	}
	ev := v3vtestRequireEvent(t, v3vtestEvents(t, store, gid), V3EventStageRejected)
	if p := v3vtestEventPayload(t, ev); p["reason"] != "AC-3 not satisfied on boundary input" {
		t.Fatalf("reject event payload missing reason: %v", p)
	}
	if _, err := e.SealV3Stage(ctx, "S-RJ", "H-RJ"); err == nil {
		t.Fatal("sealing rejected (architect_fixing) stage must fail")
	}

	// 大组进入 abandoned 终态后一切回写被拒绝（即便 Stage 处于 verifying）。
	v3vtestCreateStage(t, store, gid, "S-ABN", false, []string{"go test ./..."}, 0)
	if _, err := store.DB().Exec(`UPDATE groups SET status = ? WHERE group_id = ?`, string(model.GroupAbandoned), gid); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-ABN", Passed: true, GroupHeadSHA: "h"}); err == nil {
		t.Fatal("abandoned group must reject RecordV3StageCheckResult")
	}
	if _, err := e.RejectV3Stage(ctx, "S-ABN", "x"); err == nil {
		t.Fatal("abandoned group must reject RejectV3Stage")
	}
}

func TestV3VerifyConcurrentSealSingleWinnerAndNoSeqGap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	e, store, gid := v3vtestNewEngine(t)
	v3vtestCreateStage(t, store, gid, "S-CONC", false, []string{"go test ./..."}, 0)
	if _, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{StageID: "S-CONC", Passed: true, GroupHeadSHA: "H-CONC"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordV3StageHelperReview(ctx, V3StageHelperReviewInput{StageID: "S-CONC", ReviewedCommitSHA: "H-CONC", Summary: "clean", FindingsPointer: "ref://conc"}); err != nil {
		t.Fatal(err)
	}

	const n = 12
	var wg sync.WaitGroup
	results := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := e.SealV3Stage(ctx, "S-CONC", "H-CONC")
			results[idx] = err
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, err := range results {
		if err == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent SealV3Stage winners = %d, want exactly 1 (%v)", wins, results)
	}
	if st := v3vtestGetStage(t, store, "S-CONC"); st.Status != model.StageDone {
		t.Fatalf("stage should be done, got %s", st.Status)
	}
	v3vtestAssertGroupSeqContiguous(t, store, gid)
}

// ---------------------------------------------------------------------------
// 真实 Managed Git 裸仓 diff 集成：从 stage_base_sha..group 派生非测试白名单与 docs_only 门禁
// ---------------------------------------------------------------------------

func v3vtestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	all := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", all...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@local",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@local",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestV3VerifyBareRepoDiffIntegration(t *testing.T) {
	ctx := context.Background()
	e, store, gid := v3vtestNewEngine(t)

	gm, err := mgit.NewStore(filepath.Join(t.TempDir(), "bare-repos"))
	if err != nil {
		t.Fatalf("mgit.NewStore: %v", err)
	}
	repoID := "proj-v3-verify-it"
	if _, err := gm.EnsureRepo(ctx, repoID); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	bareDir, err := gm.RepoDir(repoID)
	if err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	v3vtestGit(t, work, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "app.go"), []byte("package app\nconst V = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# doc v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v3vtestGit(t, work, "add", ".")
	v3vtestGit(t, work, "commit", "-m", "base")
	baseSHA := v3vtestGit(t, work, "rev-parse", "HEAD")

	// 第二笔提交：修改业务文件 app.go + 测试 app_test.go + Makefile（后两者必须被排除在修复白名单外）。
	if err := os.WriteFile(filepath.Join(work, "app.go"), []byte("package app\nconst V = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "app_test.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "Makefile"), []byte("test:\n\tgo test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v3vtestGit(t, work, "add", ".")
	v3vtestGit(t, work, "commit", "-m", "work")
	headSHA := v3vtestGit(t, work, "rev-parse", "HEAD")

	// 用 fetch 将对象写入裸仓 ODB（不触发 pre-receive push ACL）。
	v3vtestGit(t, bareDir, "fetch", work, "main")
	if ok, err := gm.CommitExists(ctx, repoID, headSHA); err != nil || !ok {
		t.Fatalf("head commit not visible in bare repo: ok=%v err=%v", ok, err)
	}

	// 1) 非 docs_only Stage 未传 DiffFiles：通过 MGit+RepoID 计算 stage_base_sha..groupHead diff 并排除测试/Makefile。
	v3vtestCreateStage(t, store, gid, "S-GIT", false, []string{"go test ./..."}, 0)
	if _, err := store.DB().Exec(`UPDATE stages SET stage_base_sha = ? WHERE stage_id = ?`, "", "S-GIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LockStageBaseSHAOnce(ctx, "S-GIT", baseSHA); err != nil {
		t.Fatal(err)
	}
	rFail, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{
		StageID: "S-GIT", ErrorClass: model.ErrorClassExecutionFailure, GroupHeadSHA: headSHA,
		MGit: gm, RepoID: repoID, FailureOutput: "app.go:3: test failed",
	})
	if err != nil {
		t.Fatalf("RecordV3StageCheckResult with bare repo diff: %v", err)
	}
	if rFail.Stage.StageBaseSHA != baseSHA {
		t.Fatalf("stage_base_sha must remain locked to %s, got %s", baseSHA, rFail.Stage.StageBaseSHA)
	}
	var scope []string
	if err := json.Unmarshal([]byte(rFail.RepairCredential.ApprovedScopeJSON), &scope); err != nil {
		t.Fatal(err)
	}
	if strings.Join(scope, ",") != "app.go" {
		t.Fatalf("repair scope from real bare diff = %v, want [app.go] (test/Makefile excluded)", scope)
	}

	// 2) docs_only=true 的 Stage 用真实裸仓 diff 含 app.go → fail-closed。
	v3vtestCreateStage(t, store, gid, "S-GITDOC", true, nil, 0)
	if _, err := store.DB().Exec(`UPDATE stages SET stage_base_sha = ? WHERE stage_id = ?`, "", "S-GITDOC"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LockStageBaseSHAOnce(ctx, "S-GITDOC", baseSHA); err != nil {
		t.Fatal(err)
	}
	rDoc, err := e.RecordV3StageCheckResult(ctx, V3StageCheckInput{
		StageID: "S-GITDOC", Passed: true, GroupHeadSHA: headSHA,
		MGit: gm, RepoID: repoID,
	})
	if err != nil {
		t.Fatalf("docs_only bare diff err: %v", err)
	}
	if rDoc.Stage.FixSubStatus != model.StageFixArchitectFixing {
		t.Fatalf("docs_only bare diff containing app.go must escalate to architect_fixing: %+v", rDoc.Stage)
	}
}
