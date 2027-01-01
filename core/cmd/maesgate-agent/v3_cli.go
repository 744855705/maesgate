package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/mgit"
)

const v3DefaultRequestTimeout = 60 * time.Second

// newV3RequestID returns an explicit request id or generates a random hex one.
// Every v3 write command must carry an idempotency key through X-Request-Id.
func newV3RequestID(explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, nil
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate request id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// v3JSON performs a Hub HTTP call with optional extra headers and timeout.
func (e *env) v3JSON(ctx context.Context, target *hubTarget, method, path string, payload any, headers map[string]string, timeout time.Duration) (any, error) {
	if target == nil || target.Hub == nil {
		return nil, fmt.Errorf("hub target is not resolved")
	}
	merged := map[string]string{}
	for key, value := range headers {
		merged[key] = value
	}
	if target.Credential != nil {
		if token := strings.TrimSpace(target.Credential.Token); token != "" {
			if _, exists := merged["Authorization"]; !exists {
				merged["Authorization"] = "Bearer " + token
			}
		}
	}
	return e.v3RawDo(ctx, target.Hub.URL, method, path, payload, merged, timeout)
}

// v3RawDo issues a Hub HTTP call without attaching the node token, so human
// admin-key endpoints (workspace continue) never carry a node bearer token.
func (e *env) v3RawDo(ctx context.Context, baseURL, method, path string, payload any, headers map[string]string, timeout time.Duration) (any, error) {
	if timeout <= 0 {
		timeout = v3DefaultRequestTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/") + path
	req, err := http.NewRequestWithContext(reqCtx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		if strings.TrimSpace(value) != "" {
			req.Header.Set(key, value)
		}
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, errorDetail(raw))
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("%s %s returned invalid JSON: %w", method, path, err)
	}
	return decoded, nil
}

// v3Request is the idempotent write helper: it always attaches X-Request-Id.
func (e *env) v3Request(ctx context.Context, target *hubTarget, method, path string, payload any, requestID string, extra map[string]string, timeout time.Duration) (any, error) {
	id, err := newV3RequestID(requestID)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{"X-Request-Id": id}
	for key, value := range extra {
		headers[key] = value
	}
	return e.v3JSON(ctx, target, method, path, payload, headers, timeout)
}

// v3Read performs a read-only Hub call (no idempotency header needed).
func (e *env) v3Read(ctx context.Context, target *hubTarget, path string) (any, error) {
	return e.v3JSON(ctx, target, http.MethodGet, path, nil, nil, v3DefaultRequestTimeout)
}

// resolveV3Target validates --hub/--agent and loads the bound credential.
func (e *env) resolveV3Target(hubAlias, agentID string) (*hubTarget, error) {
	if err := requireString("hub", hubAlias); err != nil {
		return nil, err
	}
	if err := requireString("agent", agentID); err != nil {
		return nil, err
	}
	return e.resolveTarget(strings.TrimSpace(hubAlias), strings.TrimSpace(agentID), true)
}

// readSpecInput reads a JSON spec from --spec (where "-" reads stdin) or --file.
// It returns nil when neither flag was provided.
func readSpecInput(e *env, specFlag, fileFlag string) (map[string]any, error) {
	spec := strings.TrimSpace(specFlag)
	file := strings.TrimSpace(fileFlag)
	if spec != "" && file != "" {
		return nil, fmt.Errorf("--spec and --file are mutually exclusive")
	}
	var raw []byte
	var err error
	switch {
	case spec == "-":
		if e.stdin == nil {
			return nil, fmt.Errorf("stdin is unavailable for --spec -")
		}
		raw, err = io.ReadAll(io.LimitReader(e.stdin, 4<<20))
	case spec != "":
		raw, err = readFileLimited(spec)
	case file != "":
		raw, err = readFileLimited(file)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("spec input is empty")
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("parse spec JSON: %w", err)
	}
	if decoded == nil {
		return nil, fmt.Errorf("spec JSON must be an object")
	}
	return decoded, nil
}

func readFileLimited(path string) ([]byte, error) {
	file, err := os.Open(strings.TrimSpace(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(io.LimitReader(file, 4<<20))
}

// isTaskV3Subcommand lists every task subcommand routed to the v3 CLI layer.
func isTaskV3Subcommand(sub string) bool {
	switch sub {
	case "create-group", "add-stage", "delete-stage", "delete-group", "abandon-group",
		"start-stage", "seal-stage", "reject-stage", "diff", "metrics", "executors",
		"pending-actions", "reassign-executor", "add-task", "approve-plan", "approve-wave",
		"resolve-escalation", "hold", "release", "cancel", "ask", "answer", "send",
		"issues", "session-state":
		return true
	default:
		return false
	}
}

// cmdTaskV3 dispatches the v3 task command surface.
func cmdTaskV3(ctx context.Context, e *env, sub string, args []string) error {
	switch sub {
	case "create-group":
		return cmdTaskV3CreateGroup(ctx, e, args)
	case "add-stage":
		return cmdTaskV3AddStage(ctx, e, args)
	case "delete-stage":
		return cmdTaskV3SimpleWrite(ctx, e, "delete-stage", args, http.MethodDelete, "/api/v1/v3/stages/%s", nil)
	case "delete-group":
		return cmdTaskV3SimpleWrite(ctx, e, "delete-group", args, http.MethodDelete, "/api/v1/v3/groups/%s", nil)
	case "abandon-group":
		return cmdTaskV3AbandonGroup(ctx, e, args)
	case "start-stage":
		return cmdTaskV3StartStage(ctx, e, args)
	case "seal-stage":
		return cmdTaskV3SealStage(ctx, e, args)
	case "reject-stage":
		return cmdTaskV3RejectStage(ctx, e, args)
	case "diff":
		return cmdTaskV3Diff(ctx, e, args)
	case "metrics":
		return cmdTaskV3ReadByID(ctx, e, "metrics", args, "/api/v1/v3/groups/%s/metrics")
	case "executors":
		return cmdTaskV3Executors(ctx, e, args)
	case "pending-actions":
		return cmdTaskV3PendingActions(ctx, e, args)
	case "reassign-executor":
		return cmdTaskV3ReassignExecutor(ctx, e, args)
	case "add-task":
		return cmdTaskV3AddTask(ctx, e, args)
	case "approve-plan":
		return cmdTaskV3ApprovePlan(ctx, e, args)
	case "approve-wave":
		return cmdTaskV3ApproveWave(ctx, e, args)
	case "resolve-escalation":
		return cmdTaskV3ResolveEscalation(ctx, e, args)
	case "hold":
		return cmdTaskV3SimpleTaskAction(ctx, e, "hold", args, "/api/v1/v3/tasks/%s/hold", true)
	case "release":
		return cmdTaskV3SimpleTaskAction(ctx, e, "release", args, "/api/v1/v3/tasks/%s/release", false)
	case "cancel":
		return cmdTaskV3Cancel(ctx, e, args)
	case "ask":
		return cmdTaskV3Ask(ctx, e, args)
	case "answer":
		return cmdTaskV3Answer(ctx, e, args)
	case "send":
		return cmdTaskV3Send(ctx, e, args)
	case "issues":
		return cmdTaskV3Issues(ctx, e, args)
	case "session-state":
		return cmdTaskV3ReadByID(ctx, e, "session-state", args, "/api/v1/tasks/%s/session-state")
	default:
		return fmt.Errorf("unknown task subcommand %q", sub)
	}
}

// cmdTaskV3CreateGroup always creates a pure v3 group via POST /api/v1/v3/groups.
// When --dir points to a local git repo containing base_commit (and --no-push-base
// is not set), it pushes base_commit to refs/heads/maesgate/<gid>/base on Managed
// Git first so remote executors immediately have the exact base commit.
func cmdTaskV3CreateGroup(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task create-group")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	file := fs.String("file", "", "任务组 JSON 文件")
	spec := fs.String("spec", "", "任务组 JSON（- 表示 stdin）")
	dir := fs.String("dir", "", "可选：本地仓库目录（若存在 base_commit 自动推送 base ref 到 Managed Git）")
	noPushBase := fs.Bool("no-push-base", false, "跳过建组前自动推送 base ref 到 Managed Git")
	_ = fs.Bool("v3", true, "始终使用 /api/v1/v3/groups")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("create-group does not accept positional arguments")
	}
	payload, err := readSpecInput(e, *spec, *file)
	if err != nil {
		return err
	}
	if payload == nil {
		return fmt.Errorf("--file or --spec is required")
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	if !*noPushBase {
		if pushErr := e.maybePushV3GroupBase(ctx, target, payload, strings.TrimSpace(*dir)); pushErr != nil {
			return pushErr
		}
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/groups", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func (e *env) maybePushV3GroupBase(ctx context.Context, target *hubTarget, payload map[string]any, dir string) error {
	gid := strings.TrimSpace(stringField(payload, "group_id"))
	baseCommit := strings.TrimSpace(stringField(payload, "base_commit"))
	if gid == "" || baseCommit == "" {
		return nil
	}
	if dir == "" {
		dir = strings.TrimSpace(stringField(payload, "repo_path"))
	}
	if dir == "" {
		return nil
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	// Only push when base_commit actually resolves to a commit in dir.
	check := exec.CommandContext(ctx, "git", "cat-file", "-e", baseCommit+"^{commit}")
	check.Dir = dir
	check.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if err := check.Run(); err != nil {
		return nil
	}
	repoID := strings.TrimSpace(stringField(payload, "repo_id"))
	if repoID == "" {
		repoID = strings.TrimSpace(stringField(payload, "project_id"))
	}
	if repoID == "" {
		repoID = gid
	}
	if err := mgit.ValidateRepoID(repoID); err != nil {
		return err
	}
	managedURL := strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(repoID) + ".git"
	remoteRef := "refs/heads/maesgate/" + gid + "/base"
	headers := agentcli.PushHeaders{
		V3Mode:       "base",
		GroupID:      gid,
		CredentialID: target.Credential.NodeID,
	}
	if err := agentcli.PushExplicitRefWithHeaders(ctx, dir, managedURL, target.Credential.Token, baseCommit, remoteRef, headers); err != nil {
		return fmt.Errorf("push base commit %s to %s: %w", baseCommit, remoteRef, err)
	}
	return nil
}

// cmdTaskV3AddStage appends a stage to a v3 group.
func cmdTaskV3AddStage(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task add-stage")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	spec := fs.String("spec", "", "阶段 JSON（- 表示 stdin）")
	file := fs.String("file", "", "阶段 JSON 文件")
	docsOnly := fs.Bool("docs-only", false, "显式声明纯文档阶段")
	stageID := fs.String("stage-id", "", "阶段 ID")
	title := fs.String("title", "", "阶段标题")
	verifyCmds := fs.String("verify-commands", "", "阶段验收命令 CSV")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task add-stage <group-id> --hub <alias> --agent <agent-id> [--docs-only] [--spec -|--file <f>]"); err != nil {
		return err
	}
	payload, err := readSpecInput(e, *spec, *file)
	if err != nil {
		return err
	}
	if payload == nil {
		payload = map[string]any{}
	}
	if *docsOnly {
		payload["docs_only"] = true
	}
	if trimmed := strings.TrimSpace(*stageID); trimmed != "" {
		payload["stage_id"] = trimmed
	}
	if trimmed := strings.TrimSpace(*title); trimmed != "" {
		payload["title"] = trimmed
	}
	if cmds := splitCSV(*verifyCmds); len(cmds) > 0 {
		payload["stage_verify_commands"] = cmds
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/groups/"+url.PathEscape(pos[0])+"/stages", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// cmdTaskV3SimpleWrite deletes a single resource identified by the positional id.
func cmdTaskV3SimpleWrite(ctx context.Context, e *env, name string, args []string, method, pathTemplate string, payload map[string]any) error {
	fs := newCommand("task " + name)
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task "+name+" <id> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	path := fmt.Sprintf(pathTemplate, url.PathEscape(pos[0]))
	result, err := e.v3Request(ctx, target, method, path, payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3AbandonGroup(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task abandon-group")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	reason := fs.String("reason", "", "放弃原因")
	nodeIDs := fs.String("node-ids", "", "清理节点 CSV")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task abandon-group <group-id> --hub <alias> --agent <agent-id> [--reason <r>]"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*reason); trimmed != "" {
		payload["reason"] = trimmed
	}
	if ids := splitCSV(*nodeIDs); len(ids) > 0 {
		payload["node_ids"] = ids
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/groups/"+url.PathEscape(pos[0])+"/abandon", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3StartStage(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task start-stage")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	baseSHA := fs.String("base-sha", "", "显式基线 SHA")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task start-stage <stage-id> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*baseSHA); trimmed != "" {
		payload["base_sha"] = trimmed
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(pos[0])+"/start", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3SealStage(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task seal-stage")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	headSHA := fs.String("group-head-sha", "", "大组 HEAD SHA")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task seal-stage <stage-id> --hub <alias> --agent <agent-id> [--group-head-sha <sha>]"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*headSHA); trimmed != "" {
		payload["group_head_sha"] = trimmed
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(pos[0])+"/seal", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3RejectStage(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task reject-stage")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	reason := fs.String("reason", "", "驳回原因")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task reject-stage <stage-id> --hub <alias> --agent <agent-id> --reason <text>"); err != nil {
		return err
	}
	if err := requireString("reason", *reason); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(pos[0])+"/reject", map[string]any{"reason": strings.TrimSpace(*reason)}, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// cmdTaskV3Diff resolves gid / sid / tid to the matching Managed Git diff route.
func cmdTaskV3Diff(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task diff")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	scope := fs.String("scope", "", "可选：group|task|stage（默认自动识别）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task diff <gid|sid|tid> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	id := strings.TrimSpace(pos[0])
	resolved := strings.ToLower(strings.TrimSpace(*scope))
	if resolved == "" {
		switch {
		case strings.Contains(id, "-T"):
			resolved = "task"
		case strings.HasPrefix(id, "W") || strings.Contains(id, "-w"):
			resolved = "group"
		default:
			resolved = "group"
		}
	}
	var path string
	switch resolved {
	case "task":
		path = "/api/v1/tasks/" + url.PathEscape(id) + "/diff"
	case "group":
		path = "/api/v1/groups/" + url.PathEscape(id) + "/diff"
	case "stage":
		gid := resolveGroupID("", id)
		if gid == "" {
			return fmt.Errorf("stage diff requires a stage id like <group>-S1 or --scope group with a group id")
		}
		path = "/api/v1/groups/" + url.PathEscape(gid) + "/diff"
	default:
		return fmt.Errorf("--scope must be group, stage or task")
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	result, err := e.v3Read(ctx, target, path)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// cmdTaskV3ReadByID performs a read-only GET to a path template that takes one id.
func cmdTaskV3ReadByID(ctx context.Context, e *env, name string, args []string, pathTemplate string) error {
	fs := newCommand("task " + name)
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task "+name+" <id> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	result, err := e.v3Read(ctx, target, fmt.Sprintf(pathTemplate, url.PathEscape(pos[0])))
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3Executors(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task executors")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	online := fs.Bool("online", false, "仅在线执行器")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("executors does not accept positional arguments")
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	path := "/api/v1/executors"
	if *online {
		path += "?online=true"
	}
	result, err := e.v3Read(ctx, target, path)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3PendingActions(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task pending-actions")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	group := fs.String("group", "", "任务组 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("pending-actions does not accept positional arguments")
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	path := "/api/v1/v3/pending-actions"
	if gid := strings.TrimSpace(*group); gid != "" {
		path = "/api/v1/v3/groups/" + url.PathEscape(gid) + "/pending-actions"
	}
	result, err := e.v3Read(ctx, target, path)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3ReassignExecutor(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task reassign-executor")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	executor := fs.String("executor", "", "目标执行器 ID")
	updateGroupDefault := fs.Bool("update-group-default", false, "同步更新大组验收机 default_executor")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task reassign-executor <wave-id> --hub <alias> --agent <agent-id> --executor <id>"); err != nil {
		return err
	}
	if err := requireString("executor", *executor); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"new_executor":         strings.TrimSpace(*executor),
		"executor_id":          strings.TrimSpace(*executor),
		"wave_executor":        strings.TrimSpace(*executor),
		"update_group_default": *updateGroupDefault,
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/waves/"+url.PathEscape(pos[0])+"/reassign-executor", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3AddTask(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task add-task")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	spec := fs.String("spec", "", "任务 JSON（- 表示 stdin）")
	file := fs.String("file", "", "任务 JSON 文件")
	stage := fs.String("stage", "", "目标阶段 ID（缺省取大组最后/唯一阶段）")
	taskID := fs.String("task-id", "", "任务 ID")
	title := fs.String("title", "", "任务标题")
	assignee := fs.String("assignee", "", "executor 或 architect")
	wave := fs.Int("wave", 0, "显式批次号 N")
	executor := fs.String("executor", "", "目标执行器 ID")
	codingProfile := fs.String("coding-profile", "", "编码画像")
	dependsOn := fs.String("depends-on", "", "前置任务 CSV")
	notes := fs.String("notes", "", "任务备注")
	goal := fs.String("goal", "", "任务目标")
	purpose := fs.String("purpose", "", "任务目的")
	impactScope := fs.String("impact-scope", "", "影响面")
	targetModel := fs.String("model", "", "目标模型 ID")
	modelProvider := fs.String("model-provider", "", "模型提供方 ID")
	effort := fs.String("reasoning-effort", "", "推理强度")
	maxRejects := fs.Int("max-rejects", 0, "计划打回上限")
	maxReworks := fs.Int("max-reworks", 0, "返工上限")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task add-task <group-id> --hub <alias> --agent <agent-id> [--assignee executor|architect] [--wave N] [--executor <id>] [--coding-profile <p>]"); err != nil {
		return err
	}
	gid := strings.TrimSpace(pos[0])
	payload, err := readSpecInput(e, *spec, *file)
	if err != nil {
		return err
	}
	if payload == nil {
		payload = map[string]any{}
	}
	assigneeRole := strings.ToLower(strings.TrimSpace(*assignee))
	if assigneeRole != "" && assigneeRole != "executor" && assigneeRole != "architect" {
		return fmt.Errorf("--assignee must be executor or architect")
	}
	if assigneeRole != "" {
		payload["assignee_role"] = assigneeRole
	}
	if strings.TrimSpace(*taskID) != "" {
		payload["task_id"] = strings.TrimSpace(*taskID)
	}
	if strings.TrimSpace(*title) != "" {
		payload["title"] = strings.TrimSpace(*title)
	}
	if *wave > 0 {
		payload["wave"] = *wave
	}
	if strings.TrimSpace(*executor) != "" {
		payload["target_executor"] = strings.TrimSpace(*executor)
		payload["wave_executor"] = strings.TrimSpace(*executor)
	}
	if strings.TrimSpace(*codingProfile) != "" {
		payload["coding_profile"] = strings.TrimSpace(*codingProfile)
	}
	if deps := splitCSV(*dependsOn); len(deps) > 0 {
		payload["depends_on"] = deps
	}
	if strings.TrimSpace(*notes) != "" {
		payload["notes"] = strings.TrimSpace(*notes)
	}
	if strings.TrimSpace(*goal) != "" {
		payload["goal"] = strings.TrimSpace(*goal)
	}
	if strings.TrimSpace(*purpose) != "" {
		payload["purpose"] = strings.TrimSpace(*purpose)
	}
	if strings.TrimSpace(*impactScope) != "" {
		payload["impact_scope"] = strings.TrimSpace(*impactScope)
	}
	if strings.TrimSpace(*targetModel) != "" {
		payload["target_model"] = strings.TrimSpace(*targetModel)
	}
	if strings.TrimSpace(*modelProvider) != "" {
		payload["target_model_provider"] = strings.TrimSpace(*modelProvider)
	}
	if strings.TrimSpace(*effort) != "" {
		payload["target_reasoning_effort"] = strings.TrimSpace(*effort)
	}
	if *maxRejects > 0 {
		payload["max_rejects"] = *maxRejects
	}
	if *maxReworks > 0 {
		payload["max_reworks"] = *maxReworks
	}
	if strings.TrimSpace(*taskID) == "" && strings.TrimSpace(*title) == "" && strings.TrimSpace(*spec) == "" && strings.TrimSpace(*file) == "" {
		return fmt.Errorf("--task-id/--title or --spec/--file is required")
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	stageID := strings.TrimSpace(*stage)
	if stageID == "" {
		if fromSpec, ok := payload["stage_id"].(string); ok {
			stageID = strings.TrimSpace(fromSpec)
		}
	}
	if stageID == "" {
		snap, snapErr := e.fetchV3Snapshot(ctx, target, gid)
		if snapErr == nil && len(snap.Stages) > 0 {
			stageID = strings.TrimSpace(snap.Stages[len(snap.Stages)-1].StageID)
		}
	}
	if stageID == "" {
		return fmt.Errorf("add-task requires a stage id (pass --stage or ensure group %s has at least one stage)", gid)
	}
	payload["stage_id"] = stageID
	body := map[string]any{"tasks": []any{payload}}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(stageID)+"/waves", body, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3ApprovePlan(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task approve-plan")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	_ = fs.Bool("batch", false, "按 Wave 批量审批")
	reason := fs.String("reason", "", "批准理由")
	taskIDs := fs.String("task-ids", "", "批量审批指定任务 CSV")
	sessionID := fs.String("session", "", "批量审批使用的会话 ID")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task approve-plan [--batch] <task-id|wave-id> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	id := strings.TrimSpace(pos[0])
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	ids := splitCSV(*taskIDs)
	waveID := id
	if !mechanicalWaveSuffixPattern.MatchString(waveID) {
		meta, err := e.fetchTaskWaveMeta(ctx, target, id)
		if err != nil {
			return fmt.Errorf("cannot derive wave id from %q: %w", id, err)
		}
		waveID = fmt.Sprintf("%s-w%d", meta.StageID, meta.WaveNumber)
		if len(ids) == 0 {
			ids = []string{id}
		}
	}
	payload := map[string]any{}
	if len(ids) > 0 {
		payload["task_ids"] = ids
	}
	if strings.TrimSpace(*reason) != "" {
		payload["reason"] = strings.TrimSpace(*reason)
	}
	if strings.TrimSpace(*sessionID) != "" {
		payload["session_id"] = strings.TrimSpace(*sessionID)
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/waves/"+url.PathEscape(waveID)+"/approve-plans", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

type v3TaskWaveMeta struct {
	StageID    string `json:"stage_id"`
	WaveNumber int    `json:"wave_number"`
}

func (e *env) fetchTaskWaveMeta(ctx context.Context, target *hubTarget, taskID string) (*v3TaskWaveMeta, error) {
	raw, err := e.v3Read(ctx, target, "/api/v1/tasks/"+url.PathEscape(taskID))
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var meta v3TaskWaveMeta
	if err := json.Unmarshal(encoded, &meta); err != nil {
		return nil, fmt.Errorf("decode task metadata: %w", err)
	}
	if strings.TrimSpace(meta.StageID) == "" || meta.WaveNumber <= 0 {
		return nil, fmt.Errorf("task %s has no v3 wave binding", taskID)
	}
	return &meta, nil
}

func cmdTaskV3ApproveWave(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task approve-wave")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task approve-wave <wave-id|stage-id wave-number> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	waveID := strings.TrimSpace(pos[0])
	if len(pos) >= 2 {
		waveID = fmt.Sprintf("%s-w%s", strings.TrimSpace(pos[0]), strings.TrimSpace(pos[1]))
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/waves/"+url.PathEscape(waveID)+"/approve", map[string]any{}, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3ResolveEscalation(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task resolve-escalation")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	action := fs.String("action", "", "retry|takeover|skip")
	reason := fs.String("reason", "", "裁决理由")
	taskID := fs.String("task", "", "目标故障任务 ID")
	sessionID := fs.String("session", "", "接管/重试会话 ID")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task resolve-escalation <wave-id|task-id> --action retry|takeover|skip --hub <alias> --agent <agent-id> [--reason <r>]"); err != nil {
		return err
	}
	act := strings.ToLower(strings.TrimSpace(*action))
	switch act {
	case "retry", "takeover", "skip":
	default:
		return fmt.Errorf("--action must be retry, takeover or skip")
	}
	id := strings.TrimSpace(pos[0])
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	waveID := id
	resolvedTask := strings.TrimSpace(*taskID)
	if !mechanicalWaveSuffixPattern.MatchString(waveID) {
		meta, err := e.fetchTaskWaveMeta(ctx, target, id)
		if err != nil {
			return fmt.Errorf("cannot derive wave id from %q: %w", id, err)
		}
		waveID = fmt.Sprintf("%s-w%d", meta.StageID, meta.WaveNumber)
		if resolvedTask == "" {
			resolvedTask = id
		}
	}
	payload := map[string]any{"action": act, "reason": strings.TrimSpace(*reason)}
	if resolvedTask != "" {
		payload["task_id"] = resolvedTask
	}
	if strings.TrimSpace(*sessionID) != "" {
		payload["session_id"] = strings.TrimSpace(*sessionID)
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/waves/"+url.PathEscape(waveID)+"/resolve-escalation", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3SimpleTaskAction(ctx context.Context, e *env, name string, args []string, pathTemplate string, withReason bool) error {
	fs := newCommand("task " + name)
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	reason := fs.String("reason", "", "原因")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task "+name+" <task-id> --hub <alias> --agent <agent-id>"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if withReason {
		payload["reason"] = strings.TrimSpace(*reason)
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, fmt.Sprintf(pathTemplate, url.PathEscape(pos[0])), payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3Cancel(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task cancel")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	reason := fs.String("reason", "", "终止原因")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task cancel <task-id> --hub <alias> --agent <agent-id> [--reason <r>]"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{"reason": strings.TrimSpace(*reason)}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/cancel", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3Ask(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task ask")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	question := fs.String("question", "", "问题正文")
	options := fs.String("options", "", "可选项 CSV")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task ask <task-id> --hub <alias> --agent <agent-id> --question <text>"); err != nil {
		return err
	}
	if err := requireString("question", *question); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"source":   "cli_ask",
		"question": strings.TrimSpace(*question),
	}
	if opts := splitCSV(*options); len(opts) > 0 {
		payload["options"] = opts
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/questions", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3Answer(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task answer")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	answer := fs.String("answer", "", "答复正文")
	answersJSON := fs.String("answers-json", "", "结构化答复 JSON")
	selected := fs.String("selected", "", "选中选项 CSV")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 2, "maesgate-agent task answer <task-id> <question-id> --hub <alias> --agent <agent-id> --answer <text>"); err != nil {
		return err
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*answer); trimmed != "" {
		payload["answer"] = trimmed
	}
	if trimmed := strings.TrimSpace(*answersJSON); trimmed != "" {
		if !json.Valid([]byte(trimmed)) {
			return fmt.Errorf("--answers-json must be valid JSON")
		}
		payload["answers_json"] = trimmed
	}
	if sel := splitCSV(*selected); len(sel) > 0 {
		payload["selected"] = sel
	}
	if len(payload) == 0 {
		return fmt.Errorf("--answer, --answers-json or --selected is required")
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	path := "/api/v1/tasks/" + url.PathEscape(pos[0]) + "/questions/" + url.PathEscape(pos[1]) + "/answer"
	result, err := e.v3Request(ctx, target, http.MethodPost, path, payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3Issues(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task issues")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	status := fs.String("status", "", "状态筛选")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task issues <task-id> --hub <alias> --agent <agent-id> [--status open|resolved|wontfix]"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	path := "/api/v1/tasks/" + url.PathEscape(pos[0]) + "/issues"
	if trimmed := strings.TrimSpace(*status); trimmed != "" {
		path += "?status=" + url.QueryEscape(trimmed)
	}
	result, err := e.v3Read(ctx, target, path)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskV3Send(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task send")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	message := fs.String("message", "", "消息正文")
	file := fs.String("file", "", "从文件读取正文")
	mode := fs.String("mode", "", "投递模式")
	interrupt := fs.Bool("interrupt", false, "立刻中止当前回合并投递")
	reason := fs.String("reason", "", "急停原因")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task send <task-id> --hub <alias> --agent <agent-id> --message <text> [--interrupt]"); err != nil {
		return err
	}
	body := strings.TrimSpace(*message)
	if trimmed := strings.TrimSpace(*file); trimmed != "" {
		raw, err := readFileLimited(trimmed)
		if err != nil {
			return err
		}
		body = strings.TrimSpace(string(raw))
	}
	if body == "" {
		return fmt.Errorf("--message or --file is required")
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	if *interrupt {
		payload := map[string]any{"message": body, "reason": strings.TrimSpace(*reason)}
		result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(pos[0])+"/interrupt", payload, *requestID, nil, v3DefaultRequestTimeout)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	}
	payload := map[string]any{"message": body, "interrupt": false}
	if trimmed := strings.TrimSpace(*mode); trimmed != "" {
		payload["mode"] = trimmed
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/message", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---------------------------------------------------------------------------
// helper inspect/review/test/triage
// ---------------------------------------------------------------------------

func cmdHelper(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: maesgate-agent helper inspect|review|test|triage ...")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	switch sub {
	case "inspect", "review", "test", "triage":
		return cmdHelperRun(ctx, e, sub, args[1:])
	default:
		return fmt.Errorf("unknown helper subcommand %q", sub)
	}
}

// v3GroupRoute captures the group-level default route used for helper inheritance.
type v3GroupRoute struct {
	DefaultExecutor        string `json:"default_executor"`
	DefaultModel           string `json:"default_model"`
	DefaultModelProvider   string `json:"default_model_provider"`
	DefaultReasoningEffort string `json:"default_reasoning_effort"`
}

func (e *env) fetchV3GroupRoute(ctx context.Context, target *hubTarget, groupID string) (*v3GroupRoute, error) {
	raw, err := e.v3Read(ctx, target, "/api/v1/v3/groups/"+url.PathEscape(groupID))
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Group v3GroupRoute `json:"group"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return nil, fmt.Errorf("decode group route: %w", err)
	}
	return &envelope.Group, nil
}

func strPtr(value string) *string {
	return &value
}

func cmdHelperRun(ctx context.Context, e *env, kind string, args []string) error {
	fs := newCommand("helper " + kind)
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	executor := fs.String("executor", "", "目标执行器 ID")
	model := fs.String("model", "", "目标模型 ID")
	provider := fs.String("provider", "", "模型提供方 ID")
	effort := fs.String("reasoning-effort", "", "推理强度")
	prompt := fs.String("prompt", "", "任务说明")
	repoPath := fs.String("repo-path", "", "仓库路径")
	worktreePath := fs.String("worktree-path", "", "工作树路径")
	group := fs.String("group", "", "任务组 ID（继承大组模型）")
	task := fs.String("task", "", "任务 ID")
	focusPaths := fs.String("focus-paths", "", "重点路径 CSV")
	specPaths := fs.String("spec-paths", "", "规格文档 CSV")
	testCommands := fs.String("test-commands", "", "测试命令 CSV")
	logPaths := fs.String("log-paths", "", "日志路径 CSV")
	baseRef := fs.String("base-ref", "", "复核基线 ref")
	includeGitHistory := fs.Bool("include-git-history", false, "包含只读 Git 历史")
	allowRepro := fs.String("allow-repro", "", "是否允许复现（true|false）")
	timeout := fs.Int("timeout", 0, "超时秒数（默认 1800，上限 3600）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("helper %s does not accept positional arguments", kind)
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	if err := requireString("prompt", *prompt); err != nil {
		return err
	}
	if err := requireString("repo-path", *repoPath); err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	if target.Agent.Role != agentcli.RoleArchitect {
		return fmt.Errorf("helper commands are architect-only; %s is role %q", target.Agent.AgentID, target.Agent.Role)
	}
	groupID := strings.TrimSpace(*group)
	resolvedExecutor := strings.TrimSpace(*executor)
	resolvedModel := strings.TrimSpace(*model)
	resolvedEffort := strings.TrimSpace(*effort)
	if groupID == "" {
		missing := []string{}
		if resolvedExecutor == "" {
			missing = append(missing, "--executor")
		}
		if resolvedModel == "" {
			missing = append(missing, "--model")
		}
		if resolvedEffort == "" {
			missing = append(missing, "--reasoning-effort")
		}
		if len(missing) > 0 {
			return fmt.Errorf("before group creation helper requires explicit %s (or pass --group to inherit the group route)", strings.Join(missing, "/"))
		}
	} else {
		route, routeErr := e.fetchV3GroupRoute(ctx, target, groupID)
		if routeErr != nil {
			return routeErr
		}
		if resolvedExecutor == "" {
			resolvedExecutor = route.DefaultExecutor
		}
		if resolvedModel == "" {
			resolvedModel = route.DefaultModel
			if strings.TrimSpace(*provider) == "" {
				provider = strPtr(route.DefaultModelProvider)
			}
		}
		if resolvedEffort == "" {
			resolvedEffort = route.DefaultReasoningEffort
		}
	}
	payload := map[string]any{
		"kind":             kind,
		"prompt":           strings.TrimSpace(*prompt),
		"repo_path":        strings.TrimSpace(*repoPath),
		"executor_id":      resolvedExecutor,
		"model_id":         resolvedModel,
		"reasoning_effort": resolvedEffort,
	}
	if trimmed := strings.TrimSpace(*provider); trimmed != "" {
		payload["provider"] = trimmed
	}
	if trimmed := strings.TrimSpace(*worktreePath); trimmed != "" {
		payload["worktree_path"] = trimmed
	}
	if trimmed := strings.TrimSpace(*task); trimmed != "" {
		payload["task_id"] = trimmed
	}
	if groupID != "" {
		payload["group_id"] = groupID
	}
	if items := splitCSV(*focusPaths); len(items) > 0 {
		payload["focus_paths"] = items
	}
	if items := splitCSV(*specPaths); len(items) > 0 {
		payload["spec_paths"] = items
	}
	if items := splitCSV(*testCommands); len(items) > 0 {
		payload["test_commands"] = items
	}
	if items := splitCSV(*logPaths); len(items) > 0 {
		payload["log_paths"] = items
	}
	if *includeGitHistory {
		payload["include_git_history"] = true
	}
	if trimmed := strings.TrimSpace(*baseRef); trimmed != "" {
		payload["base_ref"] = trimmed
	}
	if repro := strings.ToLower(strings.TrimSpace(*allowRepro)); repro != "" {
		switch repro {
		case "true", "false":
			payload["allow_repro"] = repro == "true"
		default:
			return fmt.Errorf("--allow-repro must be true or false")
		}
	}
	if *timeout > 0 {
		payload["timeout_sec"] = *timeout
	}
	timeoutSec := *timeout
	if timeoutSec <= 0 {
		timeoutSec = 1800
	}
	if timeoutSec > 3600 {
		timeoutSec = 3600
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/helper/runs", payload, "", nil, time.Duration(timeoutSec+30)*time.Second)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---------------------------------------------------------------------------
// workspace status-probe / workspace continue
// ---------------------------------------------------------------------------

// v3WorkspaceProbe is the local read-only probe result: branch, HEAD, dirty
// state, repository identity and the workspace-preflight facts.
type v3WorkspaceProbe struct {
	OK              bool     `json:"ok"`
	WorkspacePath   string   `json:"workspace_path"`
	FolderExists    bool     `json:"folder_exists"`
	FolderName      string   `json:"folder_name"`
	IsGitRepo       bool     `json:"is_git_repo"`
	CurrentBranch   string   `json:"current_branch"`
	HeadCommit      string   `json:"head_commit"`
	IsDirty         bool     `json:"is_dirty"`
	WorkspaceRoot   string   `json:"workspace_root"`
	RepoTopLevel    string   `json:"repo_toplevel"`
	RemoteURL       string   `json:"remote_url,omitempty"`
	HasRemote       bool     `json:"has_remote"`
	IsShallow       bool     `json:"is_shallow"`
	IsEmptyRepo     bool     `json:"is_empty_repo"`
	RootCommitCount int      `json:"root_commit_count"`
	RepoFingerprint string   `json:"repo_fingerprint,omitempty"`
	GitIdentity     any      `json:"git_identity,omitempty"`
	GitVersion      string   `json:"git_version,omitempty"`
	AgentCLIVersion string   `json:"agent_cli_version"`
	ProtocolVersion string   `json:"protocol_version"`
	Capabilities    []string `json:"capabilities"`
}

// gitProbeOutput runs a local read-only git command in dir and returns stdout.
func gitProbeOutput(ctx context.Context, dir string, args ...string) (string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// collectWorkspaceProbe builds the read-only status probe JSON from the local
// workspace. It never writes to the repository or any remote.
func collectWorkspaceProbe(ctx context.Context, dir string) (*v3WorkspaceProbe, error) {
	info, err := agentcli.InspectWorkspace(dir)
	if err != nil {
		return nil, err
	}
	probe := &v3WorkspaceProbe{
		OK:              true,
		WorkspacePath:   info.Path,
		FolderExists:    info.Exists,
		FolderName:      info.FolderName,
		IsGitRepo:       info.IsGitRepo,
		CurrentBranch:   info.CurrentBranch,
		HeadCommit:      info.HeadCommit,
		IsDirty:         info.IsDirty,
		WorkspaceRoot:   info.Path,
		RepoFingerprint: info.RepoFingerprint,
		GitIdentity:     info.GitIdentity,
		GitVersion:      info.GitVersion,
	}
	if !info.IsGitRepo {
		return probe, nil
	}
	if top, ok := gitProbeOutput(ctx, info.Path, "rev-parse", "--show-toplevel"); ok {
		probe.RepoTopLevel = top
	}
	if remotes, ok := gitProbeOutput(ctx, info.Path, "remote"); ok && strings.TrimSpace(remotes) != "" {
		names := strings.Fields(remotes)
		selected := ""
		for _, name := range names {
			if name == "origin" {
				selected = name
				break
			}
		}
		if selected == "" {
			selected = names[0]
		}
		if urlOut, ok := gitProbeOutput(ctx, info.Path, "remote", "get-url", selected); ok {
			probe.RemoteURL = agentcli.NormalizeRemoteURL(urlOut)
			probe.HasRemote = true
		}
	}
	if shallow, ok := gitProbeOutput(ctx, info.Path, "rev-parse", "--is-shallow-repository"); ok {
		probe.IsShallow = shallow == "true"
	}
	if roots, ok := gitProbeOutput(ctx, info.Path, "rev-list", "--max-parents=0", "HEAD"); ok {
		count := 0
		for _, line := range strings.Split(roots, "\n") {
			if strings.TrimSpace(line) != "" {
				count++
			}
		}
		probe.RootCommitCount = count
	}
	if probe.HeadCommit == "" {
		probe.IsEmptyRepo = true
	}
	return probe, nil
}

func cmdWorkspaceStatusProbe(e *env, args []string) error {
	fs := newCommand("workspace status-probe")
	dir := fs.String("dir", ".", "工作区目录")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("workspace status-probe does not accept positional arguments")
	}
	probe, err := collectWorkspaceProbe(context.Background(), strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	probe.AgentCLIVersion = e.version
	probe.ProtocolVersion = e.protocol
	probe.Capabilities = capabilities
	return printJSON(e.stdout, probe)
}

func cmdWorkspaceContinue(ctx context.Context, e *env, args []string) error {
	fs := newCommand("workspace continue")
	wave := fs.String("wave", "", "Wave ID")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	adminKey := fs.String("admin-key", "", "人工管理员凭证")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	dir := fs.String("dir", "", "可选：本机工作区目录（附带只读探针事实）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent workspace continue <wave-id> --hub <alias> --agent <agent-id> --admin-key <key>"); err != nil {
		return err
	}
	waveID := strings.TrimSpace(*wave)
	if waveID == "" {
		waveID = strings.TrimSpace(pos[0])
	}
	if waveID == "" {
		return fmt.Errorf("wave id is required")
	}
	if err := requireString("admin-key", *adminKey); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	// Local role hard guard: executor identities must never call workspace continue.
	if target.Agent.Role != agentcli.RoleArchitect {
		return fmt.Errorf("workspace continue is restricted to human admin credentials; %s has role %q and must not call it", target.Agent.AgentID, target.Agent.Role)
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*dir); trimmed != "" {
		probe, probeErr := collectWorkspaceProbe(ctx, trimmed)
		if probeErr != nil {
			return probeErr
		}
		payload["workspace"] = map[string]any{
			"folder_exists":     probe.FolderExists,
			"is_git_repo":       probe.IsGitRepo,
			"workspace_root":    probe.WorkspaceRoot,
			"repo_toplevel":     probe.RepoTopLevel,
			"folder_name":       probe.FolderName,
			"remote_url":        probe.RemoteURL,
			"has_remote":        probe.HasRemote,
			"is_shallow":        probe.IsShallow,
			"is_empty_repo":     probe.IsEmptyRepo,
			"root_commit_count": probe.RootCommitCount,
			"repo_fingerprint":  probe.RepoFingerprint,
		}
	}
	id, err := newV3RequestID(*requestID)
	if err != nil {
		return err
	}
	headers := map[string]string{
		"X-Admin-Key":  strings.TrimSpace(*adminKey),
		"X-Request-Id": id,
	}
	// Deliberately do not attach the node bearer token: workspace continue
	// accepts only human admin credentials.
	result, err := e.v3RawDo(ctx, target.Hub.URL, http.MethodPost, "/api/v1/v3/waves/"+url.PathEscape(waveID)+"/workspace/continue", payload, headers, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}
