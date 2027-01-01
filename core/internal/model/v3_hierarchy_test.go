package model_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/744855705/maesgate/core/internal/model"
)

// checkTransitionMatrix 对全状态笛卡尔积核对迁移矩阵，确保未列出的边一律拒绝。
func checkTransitionMatrix[T comparable](t *testing.T, name string, states []T, legal map[T][]T, can func(T, T) bool, isTerminal func(T) bool) {
	t.Helper()
	want := make(map[[2]T]bool)
	for _, from := range states {
		for _, to := range legal[from] {
			if isTerminal(from) {
				t.Fatalf("%s: terminal state %v must not have outgoing edge to %v in fixture", name, from, to)
			}
			want[[2]T{from, to}] = true
		}
	}
	for _, from := range states {
		for _, to := range states {
			if got := can(from, to); got != want[[2]T{from, to}] {
				t.Errorf("%s CanTransition(%v, %v) = %v, want %v", name, from, to, got, want[[2]T{from, to}])
			}
		}
	}
}

func TestGroupStatusValuesAndTerminal(t *testing.T) {
	literals := map[model.GroupStatus]string{
		model.GroupStaged:       "staged",
		model.GroupActive:       "active",
		model.GroupReadyToMerge: "ready_to_merge",
		model.GroupMerged:       "merged",
		model.GroupAbandoned:    "abandoned",
		// 旧版兼容常量原值不变
		model.GroupRunning:      "running",
		model.GroupPendingMerge: "pending_merge",
		model.GroupFrozen:       "frozen",
		model.GroupDone:         "done",
	}
	for s, lit := range literals {
		if s.String() != lit {
			t.Fatalf("GroupStatus String() = %q, want %q", s.String(), lit)
		}
	}
	if !model.GroupMerged.IsTerminal() || !model.GroupAbandoned.IsTerminal() {
		t.Fatal("merged and abandoned must be terminal")
	}
	for _, s := range []model.GroupStatus{model.GroupStaged, model.GroupActive, model.GroupReadyToMerge} {
		if s.IsTerminal() {
			t.Fatalf("%s must not be terminal", s)
		}
	}
}

func TestCanTransitionGroupMatrix(t *testing.T) {
	states := []model.GroupStatus{model.GroupStaged, model.GroupActive, model.GroupReadyToMerge, model.GroupMerged, model.GroupAbandoned}
	legal := map[model.GroupStatus][]model.GroupStatus{
		model.GroupStaged:       {model.GroupActive, model.GroupAbandoned},
		model.GroupActive:       {model.GroupReadyToMerge, model.GroupAbandoned},
		model.GroupReadyToMerge: {model.GroupMerged, model.GroupActive, model.GroupAbandoned},
	}
	checkTransitionMatrix(t, "Group", states, legal, model.CanTransitionGroup, func(s model.GroupStatus) bool { return s.IsTerminal() })
}

func TestStageStatusAndTransitions(t *testing.T) {
	states := []model.StageStatus{model.StageStaged, model.StageRunning, model.StageVerifying, model.StageVerifyFailedFixing, model.StageDone}
	literals := map[model.StageStatus]string{
		model.StageStaged:             "staged",
		model.StageRunning:            "running",
		model.StageVerifying:          "verifying",
		model.StageVerifyFailedFixing: "verify_failed_fixing",
		model.StageDone:               "done",
	}
	for s, lit := range literals {
		if s.String() != lit {
			t.Fatalf("StageStatus literal = %q, want %q", s.String(), lit)
		}
	}
	if !model.StageDone.IsTerminal() || model.StageStaged.IsTerminal() {
		t.Fatal("only StageDone is terminal")
	}
	legal := map[model.StageStatus][]model.StageStatus{
		model.StageStaged:             {model.StageRunning},
		model.StageRunning:            {model.StageVerifying},
		model.StageVerifying:          {model.StageDone, model.StageVerifyFailedFixing},
		model.StageVerifyFailedFixing: {model.StageVerifying, model.StageRunning},
	}
	checkTransitionMatrix(t, "Stage", states, legal, model.CanTransitionStage, func(s model.StageStatus) bool { return s.IsTerminal() })

	fixSubs := map[model.StageFixSubStatus]string{
		model.StageFixNone:            "",
		model.StageFixAutoFixing:      "auto_fixing",
		model.StageFixArchitectFixing: "architect_fixing",
	}
	for sub, lit := range fixSubs {
		if sub.String() != lit {
			t.Fatalf("StageFixSubStatus = %q, want %q", sub.String(), lit)
		}
	}
}

func TestWaveStatusAndRoleConstraints(t *testing.T) {
	states := []model.WaveStatus{
		model.WaveStaged, model.WaveBlockedWorkspace, model.WaveActive, model.WaveMerging,
		model.WaveConflictResolving, model.WavePendingReview, model.WaveBlockedException, model.WaveDone,
	}
	literals := map[model.WaveStatus]string{
		model.WaveStaged:            "staged",
		model.WaveBlockedWorkspace:  "blocked_workspace",
		model.WaveActive:            "active",
		model.WaveMerging:           "merging",
		model.WaveConflictResolving: "conflict_resolving",
		model.WavePendingReview:     "pending_review",
		model.WaveBlockedException:  "blocked_exception",
		model.WaveDone:              "done",
	}
	for s, lit := range literals {
		if s.String() != lit {
			t.Fatalf("WaveStatus literal = %q, want %q", s.String(), lit)
		}
	}
	if !model.WaveDone.IsTerminal() {
		t.Fatal("WaveDone must be terminal")
	}
	legal := map[model.WaveStatus][]model.WaveStatus{
		model.WaveStaged:            {model.WaveActive, model.WaveBlockedWorkspace},
		model.WaveBlockedWorkspace:  {model.WaveActive},
		model.WaveActive:            {model.WaveDone, model.WaveMerging, model.WaveStaged},
		model.WaveMerging:           {model.WavePendingReview, model.WaveConflictResolving, model.WaveActive},
		model.WaveConflictResolving: {model.WavePendingReview, model.WaveBlockedException},
		model.WavePendingReview:     {model.WaveDone, model.WaveActive},
		model.WaveBlockedException:  {model.WaveConflictResolving, model.WaveActive, model.WaveDone},
	}
	checkTransitionMatrix(t, "Wave", states, legal, model.CanTransitionWave, func(s model.WaveStatus) bool { return s.IsTerminal() })

	if model.WaveRoleArchitect != "architect" || model.WaveRoleExecutor != "executor" {
		t.Fatal("WaveRole literals mismatch")
	}

	t.Run("pure architect wave path", func(t *testing.T) {
		archLegal := map[model.WaveStatus][]model.WaveStatus{
			model.WaveStaged: {model.WaveActive},
			model.WaveActive: {model.WaveDone, model.WaveStaged},
		}
		checkTransitionMatrix(t, "ArchitectWave", states, archLegal, func(from, to model.WaveStatus) bool {
			return model.CanTransitionWaveForRole(model.WaveRoleArchitect, from, to)
		}, func(s model.WaveStatus) bool { return s.IsTerminal() })
	})

	t.Run("pure executor wave path", func(t *testing.T) {
		execLegal := map[model.WaveStatus][]model.WaveStatus{
			model.WaveStaged:            {model.WaveActive, model.WaveBlockedWorkspace},
			model.WaveBlockedWorkspace:  {model.WaveActive},
			model.WaveActive:            {model.WaveMerging},
			model.WaveMerging:           {model.WavePendingReview, model.WaveConflictResolving, model.WaveActive},
			model.WaveConflictResolving: {model.WavePendingReview, model.WaveBlockedException},
			model.WavePendingReview:     {model.WaveDone, model.WaveActive},
			model.WaveBlockedException:  {model.WaveConflictResolving, model.WaveActive, model.WaveDone},
		}
		checkTransitionMatrix(t, "ExecutorWave", states, execLegal, func(from, to model.WaveStatus) bool {
			return model.CanTransitionWaveForRole(model.WaveRoleExecutor, from, to)
		}, func(s model.WaveStatus) bool { return s.IsTerminal() })
	})

	if model.CanTransitionWaveForRole(model.WaveRole("mixed"), model.WaveStaged, model.WaveActive) {
		t.Fatal("unknown WaveRole must be rejected")
	}
}

func TestTaskStatusNewValuesAndTransitions(t *testing.T) {
	if model.StatusAwaitingWaveMerge != "awaiting_wave_merge" || model.StatusManualHold != "manual_hold" {
		t.Fatal("new TaskStatus literals mismatch")
	}
	states := []model.TaskStatus{
		model.StatusStaged, model.StatusBlocked, model.StatusReady, model.StatusPlanning,
		model.StatusPlanRejected, model.StatusPendingApproval, model.StatusApproved, model.StatusInProgress,
		model.StatusAwaitingWaveMerge, model.StatusRework, model.StatusEscalated, model.StatusManualHold,
		model.StatusCancelled, model.StatusDone,
	}
	if !model.StatusDone.IsTerminal() || !model.StatusCancelled.IsTerminal() {
		t.Fatal("done and cancelled must be terminal")
	}
	for _, s := range states {
		if s != model.StatusDone && s != model.StatusCancelled && s.IsTerminal() {
			t.Fatalf("non-terminal task status %s reported terminal", s)
		}
	}
	legal := map[model.TaskStatus][]model.TaskStatus{
		model.StatusStaged:            {model.StatusBlocked, model.StatusReady, model.StatusManualHold, model.StatusCancelled},
		model.StatusBlocked:           {model.StatusReady, model.StatusCancelled},
		model.StatusReady:             {model.StatusPlanning, model.StatusInProgress, model.StatusManualHold, model.StatusCancelled},
		model.StatusPlanning:          {model.StatusPendingApproval, model.StatusCancelled},
		model.StatusPendingApproval:   {model.StatusApproved, model.StatusPlanRejected, model.StatusCancelled},
		model.StatusPlanRejected:      {model.StatusPlanning, model.StatusEscalated, model.StatusCancelled},
		model.StatusApproved:          {model.StatusInProgress, model.StatusCancelled},
		model.StatusInProgress:        {model.StatusAwaitingWaveMerge, model.StatusDone, model.StatusEscalated, model.StatusCancelled},
		model.StatusAwaitingWaveMerge: {model.StatusDone, model.StatusRework, model.StatusPlanning, model.StatusCancelled},
		model.StatusRework:            {model.StatusInProgress, model.StatusPlanning, model.StatusEscalated, model.StatusCancelled},
		model.StatusEscalated:         {model.StatusReady, model.StatusRework, model.StatusCancelled},
		model.StatusManualHold:        {model.StatusStaged, model.StatusReady},
	}
	checkTransitionMatrix(t, "Task", states, legal, model.CanTransitionTask, func(s model.TaskStatus) bool { return s.IsTerminal() })

	// 显式锚点反例：绕过审批/验证/返工与挂起越权。
	for _, bad := range [][2]model.TaskStatus{
		{model.StatusApproved, model.StatusAwaitingWaveMerge},
		{model.StatusInProgress, model.StatusRework},
		{model.StatusManualHold, model.StatusInProgress},
		{model.StatusBlocked, model.StatusManualHold},
		{model.StatusDone, model.StatusCancelled},
		{model.StatusCancelled, model.StatusReady},
	} {
		if model.CanTransitionTask(bad[0], bad[1]) {
			t.Fatalf("forbidden task transition %s -> %s accepted", bad[0], bad[1])
		}
	}
}

func TestRemainingV3EnumLiterals(t *testing.T) {
	roles := map[model.AssigneeRole]string{model.AssigneeRoleArchitect: "architect", model.AssigneeRoleExecutor: "executor"}
	for r, lit := range roles {
		if r.String() != lit {
			t.Fatalf("AssigneeRole %q != %q", r.String(), lit)
		}
	}
	if model.ErrorClassInfraTransient != "infra_transient" || model.ErrorClassExecutionFailure != "execution_failure" {
		t.Fatal("ErrorClass literals mismatch")
	}
	if model.CredentialKindPlanApproval != "plan_approval" || model.CredentialKindWaveConflict != "wave_conflict" || model.CredentialKindStageRepair != "stage_repair" {
		t.Fatal("CredentialKind literals mismatch")
	}
	if model.OpIntentPending != "pending" || model.OpIntentCommitted != "committed" || model.OpIntentAborted != "aborted" {
		t.Fatal("OpIntentStatus literals mismatch")
	}
	if model.CleanupJobPending != "pending" || model.CleanupJobAcked != "acked" || model.CleanupJobFailed != "failed" {
		t.Fatal("CleanupJobStatus literals mismatch")
	}
	presence := map[model.ArchitectPresenceStatus]string{
		model.ArchitectPresenceConnectedWatching: "connected_watching",
		model.ArchitectPresenceActive:            "active",
		model.ArchitectPresenceOffline:           "offline",
	}
	for s, lit := range presence {
		if s.String() != lit {
			t.Fatalf("ArchitectPresenceStatus %q != %q", s.String(), lit)
		}
	}
	runtime := map[model.ExecutorRuntimeStatus]string{
		model.ExecutorRuntimeRunning:     "running",
		model.ExecutorRuntimeWaitingGate: "waiting_gate",
		model.ExecutorRuntimeSucceeded:   "succeeded",
		model.ExecutorRuntimeFailed:      "failed",
		model.ExecutorRuntimeStalled:     "stalled",
		model.ExecutorRuntimeOffline:     "offline",
	}
	for s, lit := range runtime {
		if s.String() != lit {
			t.Fatalf("ExecutorRuntimeStatus %q != %q", s.String(), lit)
		}
	}
}

func TestGroupTaskV3OptionalFieldsOmitEmpty(t *testing.T) {
	emptyG, err := json.Marshal(model.Group{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"project_id", "folder_name", "normalized_remote_url", "repo_fingerprint"} {
		if strings.Contains(string(emptyG), "\""+key+"\"") {
			t.Fatalf("zero Group should omit %s, got %s", key, emptyG)
		}
	}
	emptyT, err := json.Marshal(model.Task{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"stage_id", "wave_number", "assignee_role", "coding_profile", "blocked_reason", "verified_task_head_sha", "lease_epoch"} {
		if strings.Contains(string(emptyT), "\""+key+"\"") {
			t.Fatalf("zero Task should omit %s, got %s", key, emptyT)
		}
	}

	g := model.Group{GroupID: "G1", ProjectID: "proj", FolderName: "repo", NormalizedRemoteURL: "https://example.com/org/repo", RepoFingerprint: "fp"}
	tk := model.Task{TaskID: "T1", GroupID: "G1", StageID: "S1", WaveNumber: 2, AssigneeRole: model.AssigneeRoleExecutor, CodingProfile: "go", VerifiedTaskHeadSHA: "abc", LeaseEpoch: 3}
	gb, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	tb, err := json.Marshal(tk)
	if err != nil {
		t.Fatal(err)
	}
	var gBack, tBack map[string]any
	if err := json.Unmarshal(gb, &gBack); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(tb, &tBack); err != nil {
		t.Fatal(err)
	}
	if gBack["project_id"] != "proj" || gBack["folder_name"] != "repo" || gBack["normalized_remote_url"] == nil || gBack["repo_fingerprint"] != "fp" {
		t.Fatalf("Group v3 fields not serialized with snake_case: %v", gBack)
	}
	if tBack["stage_id"] != "S1" || tBack["wave_number"] != float64(2) || tBack["assignee_role"] != "executor" || tBack["coding_profile"] != "go" || tBack["lease_epoch"] != float64(3) {
		t.Fatalf("Task v3 fields not serialized with snake_case: %v", tBack)
	}
}

func TestV3StructsJSONRoundTrip(t *testing.T) {
	stage := model.Stage{StageID: "S1", GroupID: "G1", Seq: 1, Title: "底座", Status: model.StageVerifying, DocsOnly: false, StageVerifyCommands: []string{"go test ./..."}, StageBaseSHA: "base"}
	wave := model.Wave{WaveID: "S1-1", GroupID: "G1", StageID: "S1", WaveNumber: 1, WaveRole: model.WaveRoleArchitect, Status: model.WaveActive}
	leases := model.SessionLease{TaskID: "T1", GroupID: "G1", SessionID: "sess", LeaseEpoch: 4, ExecutorID: "exec", LeaseTTLSec: 1800}
	cred := model.ApprovalCredential{CredentialID: "c1", Kind: model.CredentialKindPlanApproval, GroupID: "G1", SessionID: "sess", LeaseEpoch: 4, Nonce: "n1"}
	event := model.GroupEvent{GroupSeq: 9, GroupID: "G1", EventType: "wave_done"}
	job := model.CleanupJob{GroupID: "G1", NodeID: "n1", Signature: "sig", Status: model.CleanupJobPending}
	intent := model.OpIntent{OpID: "op1", TargetRef: "refs/heads/maesgate/G1/group", ExpectedOldSHA: "a", ExpectedNewSHA: "b", Status: model.OpIntentPending}
	idem := model.IdempotencyRecord{RequestID: "req1", Operation: "approve_wave", ResponseJSON: "{}"}
	vals := []any{stage, wave, leases, cred, event, job, intent, idem}
	for _, v := range vals {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %T: %v", v, err)
		}
		if !json.Valid(data) {
			t.Fatalf("invalid JSON for %T: %s", v, data)
		}
	}
}
