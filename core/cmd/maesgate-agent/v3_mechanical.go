package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/mgit"
)

// v3_mechanical.go wires the deterministic v3 mechanical operations into the
// maesgate-agent CLI (docs/ARCHITECTURE.md §4.3, §5.3, §6.1.1, §6.1.2, §6.3, §7):
//   - task run-stage-checks / review-bundle / architect-begin|finish|abort;
//   - git checkout-verify / wave-conflict-begin|finish / apply-merged / cleanup-group;
//   - connect daemon offline cleanup queue (ProcessPendingCleanupJobs).
// Every command only performs deterministic work and bounds any review output to
// a hard byte limit with truncated logs plus path:line pointers.

const (
	// mechanicalReviewBundleMaxBytes is the hard upper bound of a review bundle.
	mechanicalReviewBundleMaxBytes = 32 * 1024
	// mechanicalReviewBundleReserve leaves room for the JSON wrapper printed by
	// review-bundle so the whole stdout line never exceeds the hard limit.
	mechanicalReviewBundleReserve = 512
	// mechanicalReviewBundleMinBytes is the smallest accepted --max-bytes value.
	mechanicalReviewBundleMinBytes = 512
	// mechanicalSnapshotTimeout bounds a snapshot fetch.
	mechanicalSnapshotTimeout = 30 * time.Second
	// mechanicalCleanupMaxBackoff caps the connect cleanup retry backoff.
	mechanicalCleanupMaxBackoff = 5 * time.Minute
)

var mechanicalPointerPattern = regexp.MustCompile(`[A-Za-z0-9_./-]+\.[A-Za-z0-9]+:[0-9]+`)

// ---------------------------------------------------------------------------
// review bundle with hard byte limit
// ---------------------------------------------------------------------------

// mechanicalBundleEvent is one wakeup event embedded in a review bundle.
// Payload is already trimmed and carries no credentials.
type mechanicalBundleEvent struct {
	Seq       int64  `json:"seq,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	EventType string `json:"event_type,omitempty"`
	Status    string `json:"status,omitempty"`
	Payload   string `json:"payload,omitempty"`
}

// mechanicalReviewBundle is a bounded, pointer-first review package.
type mechanicalReviewBundle struct {
	GroupID   string                  `json:"group_id,omitempty"`
	Kind      string                  `json:"kind,omitempty"`
	ID        string                  `json:"id,omitempty"`
	Summary   string                  `json:"summary,omitempty"`
	Events    []mechanicalBundleEvent `json:"events,omitempty"`
	Actions   []any                   `json:"actions,omitempty"`
	Files     []string                `json:"files,omitempty"`
	DiffStat  string                  `json:"diff_stat,omitempty"`
	LogTail   string                  `json:"log_tail,omitempty"`
	Pointers  []string                `json:"pointers,omitempty"`
	Truncated bool                    `json:"truncated,omitempty"`
	Bytes     int                     `json:"bytes,omitempty"`
}

// addPointers extracts path:line pointers from free text (bounded).
func (b *mechanicalReviewBundle) addPointers(text string) {
	if len(b.Pointers) >= 80 {
		return
	}
	seen := map[string]bool{}
	for _, existing := range b.Pointers {
		seen[existing] = true
	}
	for _, match := range mechanicalPointerPattern.FindAllString(text, 80) {
		if len(b.Pointers) >= 80 {
			break
		}
		if !seen[match] {
			seen[match] = true
			b.Pointers = append(b.Pointers, match)
		}
	}
}

// addPayload appends the payload of a wakeup event, keeping the tail for logs
// and pointers for the path:line index.
func (b *mechanicalReviewBundle) addPayload(eventType, payload string) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return
	}
	b.addPointers(trimmed)
	b.LogTail += "\n" + trimmed
}

func (b *mechanicalReviewBundle) normalize() {
	if len(b.Files) > 100 {
		b.Files = b.Files[:100]
	}
	if len(b.Pointers) > 80 {
		b.Pointers = b.Pointers[:80]
	}
	sort.Strings(b.Pointers)
}

// finalize enforces the hard byte limit: when the JSON encoding exceeds
// maxBytes it progressively trims logs, diff stat, actions, events and files
// while never dropping the path:line pointers first. Truncated reports that a
// trim took place and Bytes is the measured compact JSON size.
func (b *mechanicalReviewBundle) finalize(maxBytes int) *mechanicalReviewBundle {
	if maxBytes <= 0 {
		maxBytes = mechanicalReviewBundleMaxBytes
	}
	b.normalize()
	b.Bytes = 0
	raw, err := json.Marshal(b)
	if err != nil {
		return b
	}
	limit := maxBytes - 16
	if limit < mechanicalReviewBundleMinBytes {
		limit = mechanicalReviewBundleMinBytes
	}
	for attempt := 0; attempt < 80; attempt++ {
		if len(raw) <= limit {
			b.Bytes = len(raw)
			return b
		}
		b.Truncated = true
		switch {
		case len(b.LogTail) > 512:
			b.LogTail = tailText(b.LogTail, 512)
		case len(b.LogTail) > 0:
			b.LogTail = ""
		case len(b.DiffStat) > 512:
			b.DiffStat = b.DiffStat[:512]
		case len(b.DiffStat) > 0:
			b.DiffStat = ""
		case len(b.Actions) > 1:
			b.Actions = b.Actions[:len(b.Actions)/2]
		case len(b.Actions) == 1:
			b.Actions = nil
		case len(b.Events) > 1:
			b.Events = b.Events[len(b.Events)/2:]
		case len(b.Events) == 1 && len(b.Events[0].Payload) > 128:
			b.Events[0].Payload = tailText(b.Events[0].Payload, 128)
		case len(b.Events) == 1 && len(b.Events[0].Payload) > 0:
			b.Events[0].Payload = ""
		case len(b.Events) == 1:
			b.Events = nil
		case len(b.Files) > 5:
			b.Files = b.Files[:len(b.Files)/2]
		case len(b.Files) > 1:
			b.Files = b.Files[:1]
		case len(b.Files) == 1:
			b.Files = nil
		case len(b.Pointers) > 10:
			b.Pointers = b.Pointers[:len(b.Pointers)/2]
		case len(b.Pointers) > 0:
			b.Pointers = nil
		case len(b.Summary) > 128:
			b.Summary = tailText(b.Summary, 128)
		case len(b.Summary) > 0:
			b.Summary = ""
		default:
			b.Events = nil
			b.Actions = nil
			b.Files = nil
			b.Pointers = nil
			b.Summary = ""
			b.Kind = ""
			b.ID = ""
			b.GroupID = ""
			b.Bytes = 0
			return b
		}
		raw, err = json.Marshal(b)
		if err != nil {
			return b
		}
	}
	b.Bytes = 0
	return b
}

func tailText(text string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(text) <= max {
		return text
	}
	marker := "...[truncated]\n"
	if max <= len(marker) {
		return text[len(text)-max:]
	}
	return marker + text[len(text)-(max-len(marker)):]
}

// ---------------------------------------------------------------------------
// Hub v3 helpers
// ---------------------------------------------------------------------------

type mechanicalStageView struct {
	StageID              string   `json:"stage_id"`
	GroupID              string   `json:"group_id"`
	Status               string   `json:"status"`
	DocsOnly             bool     `json:"docs_only"`
	StageBaseSHA         string   `json:"stage_base_sha"`
	LastVerifiedGroupSHA string   `json:"last_verified_group_sha"`
	StageVerifyCommands  []string `json:"stage_verify_commands"`
}

type mechanicalWaveView struct {
	WaveID        string `json:"wave_id"`
	GroupID       string `json:"group_id"`
	StageID       string `json:"stage_id"`
	WaveNumber    int    `json:"wave_number"`
	Status        string `json:"status"`
	WaveBaseSHA   string `json:"wave_base_sha"`
	WaveCommitSHA string `json:"wave_commit_sha"`
	BlockedReason string `json:"blocked_reason"`
}

type mechanicalTaskView struct {
	TaskID              string `json:"task_id"`
	GroupID             string `json:"group_id"`
	StageID             string `json:"stage_id"`
	WaveNumber          int    `json:"wave_number"`
	Status              string `json:"status"`
	EffectiveBaseCommit string `json:"effective_base_commit"`
	VerifiedTaskHeadSHA string `json:"verified_task_head_sha"`
	TargetExecutor      string `json:"target_executor"`
	MergeCommit         string `json:"merge_commit"`
}

type mechanicalGroupView struct {
	GroupID           string `json:"group_id"`
	BaseCommit        string `json:"base_commit"`
	IntegrationBranch string `json:"integration_branch"`
	DefaultExecutor   string `json:"default_executor"`
	Status            string `json:"status"`
}

type mechanicalSnapshot struct {
	Group  mechanicalGroupView   `json:"group"`
	Stages []mechanicalStageView `json:"stages"`
	Waves  []mechanicalWaveView  `json:"waves"`
	Tasks  []mechanicalTaskView  `json:"tasks"`
}

func (s *mechanicalSnapshot) findStage(stageID string) *mechanicalStageView {
	for i := range s.Stages {
		if s.Stages[i].StageID == stageID {
			return &s.Stages[i]
		}
	}
	return nil
}

func (s *mechanicalSnapshot) findWave(waveID string) *mechanicalWaveView {
	for i := range s.Waves {
		if s.Waves[i].WaveID == waveID {
			return &s.Waves[i]
		}
	}
	return nil
}

func (s *mechanicalSnapshot) findTask(taskID string) *mechanicalTaskView {
	for i := range s.Tasks {
		if s.Tasks[i].TaskID == taskID {
			return &s.Tasks[i]
		}
	}
	return nil
}

func (e *env) fetchV3Snapshot(ctx context.Context, target *hubTarget, gid string) (*mechanicalSnapshot, error) {
	if strings.TrimSpace(gid) == "" {
		return nil, fmt.Errorf("group id is required")
	}
	reqCtx, cancel := context.WithTimeout(ctx, mechanicalSnapshotTimeout)
	defer cancel()
	raw, err := e.targetJSON(reqCtx, target, http.MethodGet, "/api/v1/v3/groups/"+url.PathEscape(gid), nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var snap mechanicalSnapshot
	if err := json.Unmarshal(encoded, &snap); err != nil {
		return nil, fmt.Errorf("decode group snapshot: %w", err)
	}
	return &snap, nil
}

var mechanicalStageGroupPattern = regexp.MustCompile(`^(.*)-S[0-9]+$`)
var mechanicalWaveSuffixPattern = regexp.MustCompile(`^(.*)-w([0-9]+)$`)

// resolveGroupID prefers the explicit --group flag and otherwise derives the
// group id from a default stage id (<gid>-S<n>).
func resolveGroupID(explicit, fallbackSource string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if m := mechanicalStageGroupPattern.FindStringSubmatch(strings.TrimSpace(fallbackSource)); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func managedGitURL(target *hubTarget, repoID string) string {
	return strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(strings.TrimSpace(repoID)) + ".git"
}

func mechanicalCredentials(target *hubTarget) string {
	if target == nil || target.Credential == nil {
		return ""
	}
	return strings.TrimSpace(target.Credential.Token)
}

func mechanicalNodeID(target *hubTarget) string {
	if target == nil || target.Credential == nil {
		return ""
	}
	return strings.TrimSpace(target.Credential.NodeID)
}

// lsRemoteManagedRef resolves the tip SHA of ref on the Hub Managed Git bare
// repo, passing the Node Token only through -c http.extraHeader.
func lsRemoteManagedRef(ctx context.Context, repoDir, remoteURL, token, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("ref is empty")
	}
	args := []string{
		"-c", "http.extraHeader=Authorization: Bearer " + strings.TrimSpace(token),
		"ls-remote", "--refs", strings.TrimSpace(remoteURL), ref,
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git ls-remote %s failed: %v", ref, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 || len(fields[0]) < 7 {
		return "", fmt.Errorf("ref %s not found on Hub Managed Git", ref)
	}
	return fields[0], nil
}

// ---------------------------------------------------------------------------
// task run-stage-checks
// ---------------------------------------------------------------------------

func cmdTaskRunStageChecks(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task run-stage-checks")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	group := fs.String("group", "", "任务组 ID（默认从阶段 ID 推导）")
	dir := fs.String("dir", ".", "工作区目录")
	groupHead := fs.String("group-head", "", "group HEAD SHA（默认从 Hub Managed Git 解析）")
	commandTimeout := fs.Int("timeout", 600, "每条验证命令的超时秒数")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task run-stage-checks <stage-id> --hub <alias> --agent <agent-id> [--group <gid>] [--dir <path>]"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	if *commandTimeout <= 0 {
		return fmt.Errorf("--timeout must be a positive integer")
	}
	sid := strings.TrimSpace(pos[0])
	gid := resolveGroupID(*group, sid)
	if gid == "" {
		return fmt.Errorf("--group is required when the stage id does not follow <gid>-S<n>")
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	snap, err := e.fetchV3Snapshot(ctx, target, gid)
	if err != nil {
		return err
	}
	stage := snap.findStage(sid)
	if stage == nil {
		return fmt.Errorf("stage %q not found in group %s", sid, gid)
	}
	if stage.GroupID != "" {
		gid = stage.GroupID
	}
	head := strings.TrimSpace(*groupHead)
	if head == "" {
		remoteURL := managedGitURL(target, gid)
		if sha, lsErr := lsRemoteManagedRef(ctx, *dir, remoteURL, mechanicalCredentials(target), mgit.GroupMainRef(gid)); lsErr == nil {
			head = sha
		} else {
			head = strings.TrimSpace(snap.Group.BaseCommit)
		}
	}
	if head == "" {
		return fmt.Errorf("group head sha is unavailable; pass --group-head <sha>")
	}
	report, runErr := agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:             strings.TrimSpace(*dir),
		GroupID:             gid,
		StageID:             sid,
		GroupHeadSHA:        head,
		StageBaseSHA:        strings.TrimSpace(stage.StageBaseSHA),
		StageVerifyCommands: stage.StageVerifyCommands,
		CommandTimeout:      time.Duration(*commandTimeout) * time.Second,
	})
	payload := map[string]any{
		"passed":         runErr == nil && report.Passed,
		"checks_passed":  runErr == nil && report.Passed,
		"group_head_sha": head,
		"output":         report.TruncatedLog,
		"failure_output": report.TruncatedLog,
	}
	if runErr != nil {
		payload["error_class"] = "execution_failure"
		payload["reason"] = runErr.Error()
	}
	hubResp, reportErr := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(sid)+"/checks/result", payload)
	output := map[string]any{
		"ok":       runErr == nil && report.Passed && reportErr == nil,
		"stage_id": sid,
		"group_id": gid,
		"report":   report,
		"hub":      hubResp,
	}
	if runErr != nil {
		output["error"] = runErr.Error()
	}
	if err := printJSON(e.stdout, output); err != nil {
		return err
	}
	if runErr != nil {
		return &exitError{code: 1, err: runErr, printed: true}
	}
	if reportErr != nil {
		return reportErr
	}
	return nil
}

// ---------------------------------------------------------------------------
// task review-bundle
// ---------------------------------------------------------------------------

func cmdTaskReviewBundle(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task review-bundle")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	group := fs.String("group", "", "任务组 ID（wave 形态必填或可由阶段 ID 推导）")
	maxBytes := fs.Int("max-bytes", mechanicalReviewBundleMaxBytes, "审阅包硬字节上限（≤32768）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task review-bundle <task-id|wave-id> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	if *maxBytes < mechanicalReviewBundleMinBytes || *maxBytes > mechanicalReviewBundleMaxBytes {
		return fmt.Errorf("--max-bytes must be within %d..%d; review bundles have a hard byte limit of %d", mechanicalReviewBundleMinBytes, mechanicalReviewBundleMaxBytes, mechanicalReviewBundleMaxBytes)
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(pos[0])
	bundle, err := e.buildReviewBundle(ctx, target, id, strings.TrimSpace(*group), *maxBytes)
	if err != nil {
		return err
	}
	output := map[string]any{
		"ok":            true,
		"id":            id,
		"kind":          bundle.Kind,
		"review_bundle": bundle,
		"bytes":         bundle.Bytes,
		"truncated":     bundle.Truncated,
	}
	raw, err := json.Marshal(output)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(e.stdout, string(raw)); err != nil {
		return err
	}
	return nil
}

// buildReviewBundle pulls the review context for either a task id or a wave id
// (stageID-w<N>) and bounds the result to the hard byte limit.
func (e *env) buildReviewBundle(ctx context.Context, target *hubTarget, id, groupFlag string, maxBytes int) (*mechanicalReviewBundle, error) {
	if m := mechanicalWaveSuffixPattern.FindStringSubmatch(id); m != nil {
		return e.buildWaveReviewBundle(ctx, target, id, strings.TrimSpace(m[1]), m[2], groupFlag, maxBytes)
	}
	reqCtx, cancel := context.WithTimeout(ctx, mechanicalSnapshotTimeout)
	defer cancel()
	raw, err := e.targetJSON(reqCtx, target, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(id)+"/detail", nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var detail struct {
		TaskID string `json:"task_id"`
		Task   struct {
			TaskID      string `json:"task_id"`
			GroupID     string `json:"group_id"`
			Title       string `json:"title"`
			Purpose     string `json:"purpose"`
			Goal        string `json:"goal"`
			ImpactScope string `json:"impact_scope"`
			Status      string `json:"status"`
		} `json:"task"`
		Group struct {
			GroupID string `json:"group_id"`
		} `json:"group"`
		GitDiff struct {
			DiffStat     string `json:"diff_stat"`
			FilesChanged int    `json:"files_changed"`
		} `json:"git_diff"`
		Approvals []struct {
			PlanJSON string `json:"plan_json"`
		} `json:"approvals"`
		Events []struct {
			Seq       int64  `json:"seq"`
			TaskID    string `json:"task_id"`
			EventType string `json:"event_type"`
			Status    string `json:"status"`
		} `json:"events"`
	}
	if err := json.Unmarshal(encoded, &detail); err != nil {
		return nil, fmt.Errorf("decode task detail: %w", err)
	}
	bundle := &mechanicalReviewBundle{
		Kind:     "task",
		ID:       id,
		GroupID:  detail.Task.GroupID,
		Summary:  strings.TrimSpace(detail.Task.Title + "\n" + detail.Task.Purpose + "\n" + detail.Task.Goal),
		DiffStat: strings.TrimSpace(detail.GitDiff.DiffStat),
	}
	if bundle.GroupID == "" {
		bundle.GroupID = detail.Group.GroupID
	}
	if len(detail.Events) > 12 {
		detail.Events = detail.Events[len(detail.Events)-12:]
	}
	for _, ev := range detail.Events {
		bundle.Events = append(bundle.Events, mechanicalBundleEvent{
			Seq: ev.Seq, TaskID: ev.TaskID, EventType: ev.EventType, Status: ev.Status,
		})
	}
	if n := len(detail.Approvals); n > 0 {
		var plan struct {
			Files []string `json:"files"`
		}
		if err := json.Unmarshal([]byte(detail.Approvals[n-1].PlanJSON), &plan); err == nil {
			bundle.Files = append(bundle.Files, plan.Files...)
		}
	}
	bundle.addPointers(bundle.DiffStat)
	return bundle.finalize(maxBytes - mechanicalReviewBundleReserve), nil
}

func (e *env) buildWaveReviewBundle(ctx context.Context, target *hubTarget, waveID, stageID, waveNumRaw, groupFlag string, maxBytes int) (*mechanicalReviewBundle, error) {
	gid := resolveGroupID(groupFlag, stageID)
	if gid == "" {
		return nil, fmt.Errorf("--group is required for wave review bundles when the stage id does not follow <gid>-S<n>")
	}
	reqCtx, cancel := context.WithTimeout(ctx, mechanicalSnapshotTimeout)
	defer cancel()
	raw, err := e.targetJSON(reqCtx, target, http.MethodGet, "/api/v1/v3/groups/"+url.PathEscape(gid)+"/pending-actions", nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var pending struct {
		GroupStatus  string           `json:"group_status"`
		Actions      []map[string]any `json:"actions"`
		WakeupEvents []map[string]any `json:"wakeup_events"`
	}
	if err := json.Unmarshal(encoded, &pending); err != nil {
		return nil, fmt.Errorf("decode pending actions: %w", err)
	}
	bundle := &mechanicalReviewBundle{
		Kind:    "wave",
		ID:      waveID,
		GroupID: gid,
		Summary: fmt.Sprintf("wave %s (stage %s, wave #%s) group status %s", waveID, stageID, waveNumRaw, pending.GroupStatus),
	}
	for _, action := range pending.Actions {
		if len(bundle.Actions) >= 20 {
			break
		}
		if wid, _ := action["wave_id"].(string); wid != "" && wid != waveID {
			continue
		}
		bundle.Actions = append(bundle.Actions, action)
	}
	for _, ev := range pending.WakeupEvents {
		if len(bundle.Events) >= 12 {
			break
		}
		entry := mechanicalBundleEvent{}
		if v, ok := ev["group_seq"].(float64); ok {
			entry.Seq = int64(v)
		}
		entry.TaskID, _ = ev["task_id"].(string)
		entry.EventType, _ = ev["event_type"].(string)
		payload, _ := ev["payload_json"].(string)
		entry.Payload = tailText(strings.TrimSpace(payload), 512)
		bundle.Events = append(bundle.Events, entry)
		bundle.addPointers(payload)
	}
	return bundle.finalize(maxBytes - mechanicalReviewBundleReserve), nil
}

// ---------------------------------------------------------------------------
// task architect-begin / architect-finish / architect-abort
// ---------------------------------------------------------------------------

func cmdTaskArchitectBegin(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task architect-begin")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	session := fs.String("session", "", "会话 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task architect-begin <task-id> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*session); trimmed != "" {
		payload["session_id"] = trimmed
	}
	result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(strings.TrimSpace(pos[0]))+"/architect-begin", payload)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskArchitectFinish(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task architect-finish")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	summary := fs.String("summary", "", "收口摘要")
	dir := fs.String("dir", ".", "任务工作树目录")
	session := fs.String("session", "", "会话 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task architect-finish <task-id> --hub <alias> --agent <agent-id> --summary <text> [--dir <path>]"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	if err := requireString("summary", *summary); err != nil {
		return err
	}
	tid := strings.TrimSpace(pos[0])
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	detailRaw, err := e.targetJSON(ctx, target, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(tid)+"/detail", nil)
	if err != nil {
		return err
	}
	gid, baseSHA := extractTaskGroupAndBase(detailRaw)
	if gid == "" {
		return fmt.Errorf("task %s group id is unavailable", tid)
	}
	remoteURL := managedGitURL(target, gid)
	finish, finErr := agentcli.RunArchitectFinishLocal(ctx, agentcli.ArchitectFinishOptions{
		RepoDir:   strings.TrimSpace(*dir),
		BaseSHA:   baseSHA,
		Summary:   strings.TrimSpace(*summary),
		GroupID:   gid,
		TaskID:    tid,
		HubGitURL: remoteURL,
		Token:     mechanicalCredentials(target),
		RemoteRef: "refs/heads/" + mgit.TaskBranchRef(gid, tid),
		SessionID: strings.TrimSpace(*session),
		V3Mode:    "architect",
	})
	if finErr != nil {
		return finErr
	}
	payload := map[string]any{
		"summary":             strings.TrimSpace(*summary),
		"verified_commit_sha": finish.CommitSHA,
	}
	hubResp, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(tid)+"/architect-finish", payload)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{
		"ok":       true,
		"task_id":  tid,
		"group_id": gid,
		"finish":   finish,
		"hub":      hubResp,
	})
}

// extractTaskGroupAndBase reads the task detail payload for the group id and
// the effective base commit (falling back to the group base commit).
func extractTaskGroupAndBase(raw any) (string, string) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return "", ""
	}
	var detail struct {
		Task struct {
			GroupID             string `json:"group_id"`
			EffectiveBaseCommit string `json:"effective_base_commit"`
		} `json:"task"`
		Group struct {
			GroupID    string `json:"group_id"`
			BaseCommit string `json:"base_commit"`
		} `json:"group"`
		EffectiveBaseCommit string `json:"effective_base_commit"`
	}
	if err := json.Unmarshal(encoded, &detail); err != nil {
		return "", ""
	}
	gid := strings.TrimSpace(detail.Task.GroupID)
	if gid == "" {
		gid = strings.TrimSpace(detail.Group.GroupID)
	}
	base := strings.TrimSpace(detail.EffectiveBaseCommit)
	if base == "" {
		base = strings.TrimSpace(detail.Task.EffectiveBaseCommit)
	}
	if base == "" {
		base = strings.TrimSpace(detail.Group.BaseCommit)
	}
	return gid, base
}

func cmdTaskArchitectAbort(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task architect-abort")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	reassign := fs.String("reassign", "", "改派目标执行器")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task architect-abort <task-id> --hub <alias> --agent <agent-id> [--reassign executor]"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*reassign); trimmed != "" {
		payload["reassign"] = trimmed
	}
	result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(strings.TrimSpace(pos[0]))+"/architect-abort", payload)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---------------------------------------------------------------------------
// git checkout-verify
// ---------------------------------------------------------------------------

func cmdGitCheckoutVerify(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git checkout-verify")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	group := fs.String("group", "", "任务组 ID（默认从阶段 ID 推导）")
	dir := fs.String("dir", ".", "工作区目录")
	groupHead := fs.String("group-head", "", "检出目标 SHA（默认 group HEAD 或阶段基线）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent git checkout-verify <stage-id> --hub <alias> --agent <agent-id> [--group <gid>] [--dir <path>]"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	sid := strings.TrimSpace(pos[0])
	gid := resolveGroupID(*group, sid)
	if gid == "" {
		return fmt.Errorf("--group is required when the stage id does not follow <gid>-S<n>")
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	snap, err := e.fetchV3Snapshot(ctx, target, gid)
	if err != nil {
		return err
	}
	stage := snap.findStage(sid)
	head := strings.TrimSpace(*groupHead)
	if head == "" && stage != nil {
		head = strings.TrimSpace(stage.LastVerifiedGroupSHA)
		if head == "" {
			head = strings.TrimSpace(stage.StageBaseSHA)
		}
	}
	if head == "" {
		if sha, lsErr := lsRemoteManagedRef(ctx, *dir, managedGitURL(target, gid), mechanicalCredentials(target), mgit.GroupMainRef(gid)); lsErr == nil {
			head = sha
		}
	}
	if head == "" {
		head = strings.TrimSpace(snap.Group.BaseCommit)
	}
	if head == "" {
		return fmt.Errorf("verify checkout target sha is unavailable; pass --group-head <sha>")
	}
	result, err := agentcli.CheckoutVerifyWorktreeLocal(ctx, agentcli.CheckoutVerifyOptions{
		RepoDir:      strings.TrimSpace(*dir),
		GroupID:      gid,
		StageID:      sid,
		GroupHeadSHA: head,
		HubGitURL:    managedGitURL(target, gid),
		Token:        mechanicalCredentials(target),
	})
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "group_id": gid, "stage_id": sid, "result": result})
}

// ---------------------------------------------------------------------------
// git wave-conflict-begin / wave-conflict-finish
// ---------------------------------------------------------------------------

func cmdGitWaveConflictBegin(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git wave-conflict-begin")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	group := fs.String("group", "", "任务组 ID")
	stage := fs.String("stage", "", "阶段 ID")
	wave := fs.Int("wave", 0, "Wave 序号")
	waveBase := fs.String("wave-base", "", "Wave 基线 SHA/ref")
	commits := fs.String("commits", "", "冲突任务提交（逗号分隔 SHA/ref）")
	dir := fs.String("dir", ".", "工作区目录")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("git wave-conflict-begin does not accept positional arguments")
	}
	for name, value := range map[string]string{"hub": *hub, "agent": *agent, "group": *group, "stage": *stage, "wave-base": *waveBase} {
		if err := requireString(name, value); err != nil {
			return err
		}
	}
	if *wave <= 0 {
		return fmt.Errorf("--wave must be a positive integer")
	}
	taskCommits := splitCSV(*commits)
	if len(taskCommits) == 0 {
		return fmt.Errorf("--commits is required")
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	gid := strings.TrimSpace(*group)
	result, err := agentcli.WaveConflictBeginLocal(ctx, agentcli.WaveConflictBeginOptions{
		RepoDir:     strings.TrimSpace(*dir),
		GroupID:     gid,
		StageID:     strings.TrimSpace(*stage),
		WaveNumber:  *wave,
		WaveBaseSHA: strings.TrimSpace(*waveBase),
		TaskCommits: taskCommits,
		HubGitURL:   managedGitURL(target, gid),
		Token:       mechanicalCredentials(target),
	})
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "group_id": gid, "result": result})
}

func cmdGitWaveConflictFinish(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git wave-conflict-finish")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	group := fs.String("group", "", "任务组 ID")
	stage := fs.String("stage", "", "阶段 ID")
	wave := fs.Int("wave", 0, "Wave 序号")
	waveBase := fs.String("wave-base", "", "Wave 基线 SHA/ref")
	scope := fs.String("scope", "", "Wave 批准的 scope 并集（逗号分隔）")
	commands := fs.String("commands", "", "双方批准的测试命令（逗号分隔）")
	approvalID := fs.String("approval-id", "", "冲突处理一次性授权号")
	session := fs.String("session", "", "会话 ID")
	leaseEpoch := fs.Int64("lease-epoch", 0, "租约代数")
	commandTimeout := fs.Int("timeout", 600, "每条测试命令的超时秒数")
	dir := fs.String("dir", ".", "工作区目录")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("git wave-conflict-finish does not accept positional arguments")
	}
	for name, value := range map[string]string{"hub": *hub, "agent": *agent, "group": *group, "stage": *stage, "wave-base": *waveBase, "approval-id": *approvalID} {
		if err := requireString(name, value); err != nil {
			return err
		}
	}
	if *wave <= 0 {
		return fmt.Errorf("--wave must be a positive integer")
	}
	if *commandTimeout <= 0 {
		return fmt.Errorf("--timeout must be a positive integer")
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	gid := strings.TrimSpace(*group)
	result, err := agentcli.WaveConflictFinishLocal(ctx, agentcli.WaveConflictFinishOptions{
		RepoDir:            strings.TrimSpace(*dir),
		GroupID:            gid,
		StageID:            strings.TrimSpace(*stage),
		WaveNumber:         *wave,
		WaveBaseSHA:        strings.TrimSpace(*waveBase),
		ApprovedScope:      splitCSV(*scope),
		Commands:           splitCSV(*commands),
		CommandTimeout:     time.Duration(*commandTimeout) * time.Second,
		ConflictApprovalID: strings.TrimSpace(*approvalID),
		HubGitURL:          managedGitURL(target, gid),
		Token:              mechanicalCredentials(target),
		SessionIDForPush:   strings.TrimSpace(*session),
		LeaseEpoch:         *leaseEpoch,
	})
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "group_id": gid, "result": result})
}

// ---------------------------------------------------------------------------
// git apply-merged (runtime dirty-tree recheck)
// ---------------------------------------------------------------------------

func cmdGitApplyMerged(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git apply-merged")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	mode := fs.String("mode", "fetch-only", "merge|fetch-only|diff")
	expectedBranch := fs.String("expected-branch", "", "--mode merge 要求的当前分支")
	baseSHA := fs.String("base-sha", "", "--mode diff 的对比基线")
	dir := fs.String("dir", ".", "工作区目录")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent git apply-merged <group-id> [--mode merge|fetch-only|diff] --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	gid := strings.TrimSpace(pos[0])
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	result, err := agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir:        strings.TrimSpace(*dir),
		GroupID:        gid,
		Mode:           strings.TrimSpace(*mode),
		ExpectedBranch: strings.TrimSpace(*expectedBranch),
		HubGitURL:      managedGitURL(target, gid),
		Token:          mechanicalCredentials(target),
		BaseSHA:        strings.TrimSpace(*baseSHA),
	})
	if err != nil {
		if errors.Is(err, agentcli.ErrDirtyWorktreeForMerge) || errors.Is(err, agentcli.ErrBranchMismatchForMerge) {
			return fmt.Errorf("%w; use --mode fetch-only to fetch safely without touching the workspace", err)
		}
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "group_id": gid, "result": result})
}

// ---------------------------------------------------------------------------
// cleanup jobs: git cleanup-group + connect offline queue
// ---------------------------------------------------------------------------

// mechanicalCleanupJob mirrors the Hub cleanup_jobs record. Signature is an
// HMAC over (group_id, node_id) produced by the Hub signing key; the node can
// not recompute it, so the client verifies binding (authenticated Hub response,
// exact group + node id match and non-empty signature) before deleting.
type mechanicalCleanupJob struct {
	GroupID   string `json:"group_id"`
	NodeID    string `json:"node_id"`
	Signature string `json:"signature"`
	Status    string `json:"status"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error"`
}

func (e *env) listPendingCleanupJobs(ctx context.Context, target *hubTarget, groupID, nodeID string) ([]mechanicalCleanupJob, error) {
	query := url.Values{}
	query.Set("status", "pending")
	if strings.TrimSpace(groupID) != "" {
		query.Set("group_id", strings.TrimSpace(groupID))
	}
	if strings.TrimSpace(nodeID) != "" {
		query.Set("node_id", strings.TrimSpace(nodeID))
	}
	raw, err := e.targetJSON(ctx, target, http.MethodGet, "/api/v1/v3/cleanup-jobs?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Jobs []mechanicalCleanupJob `json:"jobs"`
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return nil, fmt.Errorf("decode cleanup jobs: %w", err)
	}
	return payload.Jobs, nil
}

func verifyCleanupJobBinding(job mechanicalCleanupJob, nodeID string) func(groupID, signature string) bool {
	return func(groupID, signature string) bool {
		if strings.TrimSpace(job.Signature) == "" || strings.TrimSpace(signature) == "" {
			return false
		}
		if strings.TrimSpace(job.GroupID) != strings.TrimSpace(groupID) {
			return false
		}
		if trimmed := strings.TrimSpace(nodeID); trimmed != "" && strings.TrimSpace(job.NodeID) != trimmed {
			return false
		}
		return strings.TrimSpace(job.Signature) == strings.TrimSpace(signature)
	}
}

func (e *env) ackCleanupJob(ctx context.Context, target *hubTarget, gid, nodeID string) error {
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(nodeID); trimmed != "" {
		payload["node_id"] = trimmed
	}
	_, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+url.PathEscape(strings.TrimSpace(gid))+"/ack", payload)
	return err
}

func cmdGitCleanupGroup(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git cleanup-group")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	dir := fs.String("dir", ".", "工作区目录")
	nodeID := fs.String("node-id", "", "本机节点 ID（默认取凭据记录）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent git cleanup-group <group-id> --hub <alias> --agent <agent-id> [--dir <path>]"); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	gid := strings.TrimSpace(pos[0])
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	resolvedNode := strings.TrimSpace(*nodeID)
	if resolvedNode == "" {
		resolvedNode = mechanicalNodeID(target)
	}
	jobs, err := e.listPendingCleanupJobs(ctx, target, gid, resolvedNode)
	if err != nil {
		return err
	}
	var job *mechanicalCleanupJob
	for i := range jobs {
		candidate := jobs[i]
		if candidate.GroupID != gid {
			continue
		}
		if resolvedNode != "" && candidate.NodeID != resolvedNode {
			continue
		}
		job = &candidate
		break
	}
	if job == nil {
		return printJSON(e.stdout, map[string]any{
			"ok":       true,
			"group_id": gid,
			"skipped":  true,
			"reason":   "no pending cleanup job for this node",
		})
	}
	cleanupNode := strings.TrimSpace(job.NodeID)
	result, cleanupErr := agentcli.CleanupGroupWorktrees(ctx, strings.TrimSpace(*dir), gid, job.Signature, agentcli.CleanupGroupOptions{
		VerifySignature: verifyCleanupJobBinding(*job, cleanupNode),
	})
	if cleanupErr != nil {
		return cleanupErr
	}
	acked := false
	if result.CanACK {
		if ackErr := e.ackCleanupJob(ctx, target, gid, cleanupNode); ackErr != nil {
			return ackErr
		}
		acked = true
	}
	return printJSON(e.stdout, map[string]any{
		"ok":       true,
		"group_id": gid,
		"job":      job,
		"result":   result,
		"acked":    acked,
	})
}

// cleanupRetryState tracks exponential backoff for retrying cleanup jobs inside
// the connect daemon so failures do not loop hot.
type cleanupRetryState struct {
	failures int
	next     time.Time
}

func (r *cleanupRetryState) blocked(now time.Time) bool {
	return now.Before(r.next)
}

func (r *cleanupRetryState) recordFailure(now time.Time) {
	r.failures++
	shift := r.failures - 1
	if shift > 8 {
		shift = 8
	}
	delay := time.Second << uint(shift)
	if delay > mechanicalCleanupMaxBackoff {
		delay = mechanicalCleanupMaxBackoff
	}
	r.next = now.Add(delay)
}

func (r *cleanupRetryState) recordSuccess() {
	r.failures = 0
	r.next = time.Time{}
}

// connectCleanupRepoDirs resolves the local repositories a connect daemon
// sweeps for terminal cleanup jobs: the agent's registered workspaces, or the
// current working directory when none were registered at pairing time.
func connectCleanupRepoDirs(target *hubTarget) []string {
	if target != nil && target.Agent != nil {
		dirs := make([]string, 0, len(target.Agent.Workspaces))
		for _, raw := range target.Agent.Workspaces {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				dirs = append(dirs, trimmed)
			}
		}
		if len(dirs) > 0 {
			return dirs
		}
	}
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return []string{wd}
	}
	return nil
}

// ProcessPendingCleanupJobs pulls the pending signed cleanup jobs for this node
// from the Hub and runs CleanupGroupWorktrees on every local repository. A job
// is ACKed only after every matching local repo cleaned successfully; failures
// stay pending so the next connect attempt retries them with backoff.
func ProcessPendingCleanupJobs(ctx context.Context, target *hubTarget, repoDirs []string) (int, error) {
	if target == nil || target.Hub == nil || target.Credential == nil {
		return 0, fmt.Errorf("cleanup: hub target is not resolved")
	}
	nodeID := mechanicalNodeID(target)
	if nodeID == "" {
		return 0, fmt.Errorf("cleanup: node id is unavailable; re-pair the agent to record its node id")
	}
	e := newEnv(nil, nil)
	jobs, err := e.listPendingCleanupJobs(ctx, target, "", nodeID)
	if err != nil {
		return 0, err
	}
	acked := 0
	var errs []error
	for _, job := range jobs {
		if strings.TrimSpace(job.GroupID) == "" || strings.TrimSpace(job.Signature) == "" {
			continue
		}
		if strings.TrimSpace(job.NodeID) != nodeID {
			continue
		}
		jobErr := error(nil)
		cleaned := false
		for _, repoDir := range repoDirs {
			trimmed := strings.TrimSpace(repoDir)
			if trimmed == "" {
				continue
			}
			result, cleanupErr := agentcli.CleanupGroupWorktrees(ctx, trimmed, job.GroupID, job.Signature, agentcli.CleanupGroupOptions{
				VerifySignature: verifyCleanupJobBinding(job, nodeID),
			})
			if cleanupErr != nil {
				if errors.Is(cleanupErr, agentcli.ErrNotGitRepository) {
					continue
				}
				jobErr = errors.Join(jobErr, fmt.Errorf("cleanup group %s in %s: %w", job.GroupID, trimmed, cleanupErr))
				continue
			}
			if result.CanACK {
				cleaned = true
			}
		}
		if jobErr != nil {
			errs = append(errs, jobErr)
			continue
		}
		if !cleaned {
			continue
		}
		if ackErr := e.ackCleanupJob(ctx, target, job.GroupID, nodeID); ackErr != nil {
			errs = append(errs, fmt.Errorf("cleanup ack %s: %w", job.GroupID, ackErr))
			continue
		}
		acked++
	}
	return acked, errors.Join(errs...)
}
