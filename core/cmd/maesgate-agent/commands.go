package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/agentui"
	"github.com/744855705/maesgate/core/internal/mcp"
	"github.com/744855705/maesgate/core/internal/mgit"
)

// ---- version ----

func cmdVersion(e *env, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("version does not accept arguments")
	}
	return printJSON(e.stdout, map[string]any{
		"ok":               true,
		"binary":           binaryName,
		"version":          e.version,
		"protocol_version": e.protocol,
		"capabilities":     capabilities,
	})
}

// ---- register / unregister / agents ----

func cmdRegister(ctx context.Context, e *env, args []string) error {
	fs := newCommand("register")
	host := fs.String("host", "", "宿主标识")
	role := fs.String("role", "", "architect 或 executor")
	hostConfig := fs.String("host-config", "", "宿主配置目录")
	workspaces := fs.String("workspaces", "", "以逗号分隔的工作区路径")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("register does not accept positional arguments")
	}
	if err := requireString("host", *host); err != nil {
		return err
	}
	if err := requireString("role", *role); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	agent, err := store.RegisterAgent(agentcli.AgentIdentity{
		Host:          strings.TrimSpace(*host),
		Role:          strings.ToLower(strings.TrimSpace(*role)),
		HostConfigDir: strings.TrimSpace(*hostConfig),
		Workspaces:    splitCSV(*workspaces),
	})
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "agent": agent})
}

func cmdUnregister(ctx context.Context, e *env, args []string) error {
	fs := newCommand("unregister")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unregister does not accept positional arguments")
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	if err := store.UnregisterAgent(strings.TrimSpace(*agentID)); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "unregistered": strings.TrimSpace(*agentID)})
}

func cmdAgents(ctx context.Context, e *env, args []string) error {
	fs := newCommand("agents")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("agents does not accept positional arguments")
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	agents, err := store.ListAgents()
	if err != nil {
		return err
	}
	hubs, err := store.ListHubs()
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(agents))
	for _, agent := range agents {
		states := make([]map[string]any, 0, len(hubs))
		for _, hub := range hubs {
			state := map[string]any{"hub_id": hub.HubID, "alias": hub.Alias, "authorized": false}
			if _, err := store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
				state["authorized"] = true
			}
			states = append(states, state)
		}
		out = append(out, map[string]any{
			"agent_id":        agent.AgentID,
			"host":            agent.Host,
			"role":            agent.Role,
			"host_config_dir": agent.HostConfigDir,
			"workspaces":      agent.Workspaces,
			"hubs":            states,
		})
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "agents": out})
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ---- hub ----

func cmdHub(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: maesgate-agent hub add|pair|wait-auth|list|test|use|remove ...")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "add":
		return cmdHubAdd(ctx, e, rest)
	case "list":
		return cmdHubList(e, rest)
	case "use":
		return cmdHubUse(e, rest)
	case "remove":
		return cmdHubRemove(e, rest)
	case "pair":
		return cmdHubPair(ctx, e, rest)
	case "wait-auth":
		return cmdHubWaitAuth(ctx, e, rest)
	case "test":
		return cmdHubTest(ctx, e, rest)
	default:
		return fmt.Errorf("unknown hub subcommand %q", sub)
	}
}

func cmdHubAdd(ctx context.Context, e *env, args []string) error {
	fs := newCommand("hub add")
	name := fs.String("name", "", "Hub 别名")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent hub add <url> [--name <alias>]"); err != nil {
		return err
	}
	normalizedURL, err := agentcli.ProbeHub(ctx, e.client, pos[0])
	if err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.AddHub(normalizedURL, strings.TrimSpace(*name))
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": hub})
}

func cmdHubList(e *env, args []string) error {
	fs := newCommand("hub list")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hubs, err := store.ListHubs()
	if err != nil {
		return err
	}
	agents, err := store.ListAgents()
	if err != nil {
		return err
	}
	defaultAlias := ""
	if def, err := store.DefaultHub(); err == nil && def != nil {
		defaultAlias = def.Alias
	} else if err != nil && !errors.Is(err, agentcli.ErrNoDefaultHub) && !errors.Is(err, agentcli.ErrHubNotFound) {
		return err
	}
	out := make([]map[string]any, 0, len(hubs))
	for _, hub := range hubs {
		states := make([]map[string]any, 0, len(agents))
		for _, agent := range agents {
			state := map[string]any{"agent_id": agent.AgentID, "role": agent.Role, "authorized": false}
			if _, err := store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
				state["authorized"] = true
			}
			states = append(states, state)
		}
		out = append(out, map[string]any{
			"hub_id":     hub.HubID,
			"alias":      hub.Alias,
			"url":        hub.URL,
			"status":     hub.Status,
			"is_default": hub.Alias == defaultAlias,
			"agents":     states,
		})
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "default_hub": defaultAlias, "hubs": out})
}

func cmdHubUse(e *env, args []string) error {
	fs := newCommand("hub use")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent hub use <alias>"); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.SetDefaultHub(pos[0])
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "default_hub": hub.Alias})
}

func cmdHubRemove(e *env, args []string) error {
	fs := newCommand("hub remove")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent hub remove <alias>"); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	if err := store.RemoveHub(pos[0]); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "removed": pos[0]})
}

func cmdHubPair(ctx context.Context, e *env, args []string) error {
	fs := newCommand("hub pair")
	agentID := fs.String("agent", "", "身份 ID")
	code := fs.String("code", "", "Pairing Code")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent hub pair <alias> --agent <agent-id> --code <pairing-code>"); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	if err := requireString("code", *code); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.GetHub(pos[0])
	if err != nil {
		return err
	}
	agent, err := store.GetAgent(strings.TrimSpace(*agentID))
	if err != nil {
		return err
	}
	hubTarget := &hubTarget{Hub: hub, Agent: agent}
	token, err := e.exchangePairingCode(ctx, hub, agent, strings.TrimSpace(*code))
	if err != nil {
		return err
	}
	if err := e.saveNodeToken(hub, agent, token); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": hubTarget.Hub.Alias, "agent_id": agent.AgentID, "authorized": true})
}

func cmdHubWaitAuth(ctx context.Context, e *env, args []string) error {
	fs := newCommand("hub wait-auth")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent hub wait-auth <alias> --agent <agent-id>"); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.GetHub(pos[0])
	if err != nil {
		return err
	}
	agent, err := store.GetAgent(strings.TrimSpace(*agentID))
	if err != nil {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	nodeID, token, err := e.waitForNodeToken(waitCtx, hub, agent, nil)
	if err != nil {
		return err
	}
	if err := e.saveNodeToken(hub, agent, token); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": hub.Alias, "agent_id": agent.AgentID, "node_id": nodeID, "authorized": true})
}

func cmdHubTest(ctx context.Context, e *env, args []string) error {
	fs := newCommand("hub test")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent hub test <alias> --agent <agent-id>"); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.GetHub(pos[0])
	if err != nil {
		return err
	}
	agent, err := store.GetAgent(strings.TrimSpace(*agentID))
	if err != nil {
		return err
	}
	var credential *agentcli.NodeCredential
	if loaded, err := store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
		credential = loaded
	} else if !errors.Is(err, agentcli.ErrCredentialNotFound) {
		return err
	}
	result, err := e.testHubConnection(ctx, hub, credential)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---- ui ----

func cmdUI(ctx context.Context, e *env, args []string) error {
	fs := newCommand("ui")
	port := fs.Int("port", -1, "监听端口（留空自动连接/拉起常驻守护进程；传 0 或 --foreground 前台运行）")
	noOpen := fs.Bool("no-open", false, "不自动打开浏览器")
	foreground := fs.Bool("foreground", false, "前台阻塞运行（不分离为后台守护进程）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if *port < -1 || *port > 65535 {
		return fmt.Errorf("--port %d is out of range", *port)
	}
	if *foreground || *port >= 0 {
		listenPort := *port
		if listenPort < 0 {
			listenPort = defaultDaemonPort()
		}
		return e.serveAgentDaemonForeground(ctx, listenPort, true, !*noOpen)
	}
	info, alreadyRunning, err := e.ensureAgentDaemonRunning(ctx, defaultDaemonPort())
	if err != nil {
		return err
	}
	if err := printJSONLine(e.stdout, map[string]any{
		"ok":              true,
		"url":             info.URL,
		"bind":            agentui.LoopbackHost,
		"pid":             info.PID,
		"already_running": alreadyRunning,
		"daemon":          true,
		"service":         binaryName + " ui",
	}); err != nil {
		return err
	}
	if !*noOpen {
		openBrowser(info.URL)
	}
	return nil
}

func openBrowser(target string) {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", target)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		command = exec.Command("xdg-open", target)
	}
	_ = command.Start()
}

// ---- connect ----

func cmdConnect(ctx context.Context, e *env, args []string) error {
	fs := newCommand("connect")
	agentID := fs.String("agent", "", "身份 ID")
	hubAlias := fs.String("hub", "", "Hub 别名（默认使用默认 Hub）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), strings.TrimSpace(*agentID), false)
	if err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	credential, loadErr := store.LoadCredential(target.Hub.HubID, target.Agent.AgentID)
	if loadErr != nil {
		if !errors.Is(loadErr, agentcli.ErrCredentialNotFound) {
			return loadErr
		}
		nodeID, token, err := e.waitForNodeToken(ctx, target.Hub, target.Agent, func(event map[string]any) error {
			return printJSONLine(e.stdout, map[string]any{
				"event":    "authorization",
				"hub":      target.Hub.Alias,
				"agent_id": target.Agent.AgentID,
				"data":     event,
			})
		})
		if err != nil {
			return err
		}
		if err := e.saveNodeToken(target.Hub, target.Agent, token); err != nil {
			return err
		}
		if err := printJSONLine(e.stdout, map[string]any{
			"event":    "authorized",
			"hub":      target.Hub.Alias,
			"agent_id": target.Agent.AgentID,
			"node_id":  nodeID,
		}); err != nil {
			return err
		}
		credential, err = store.LoadCredential(target.Hub.HubID, target.Agent.AgentID)
		if err != nil {
			return err
		}
	}
	return e.connectLoop(ctx, target, credential, 20*time.Second)
}

func (e *env) connectLoop(ctx context.Context, target *hubTarget, credential *agentcli.NodeCredential, interval time.Duration) error {
	var emitMu sync.Mutex
	emit := func(event map[string]any) error {
		emitMu.Lock()
		defer emitMu.Unlock()
		return printJSONLine(e.stdout, event)
	}
	if err := emit(map[string]any{
		"event":    "connected",
		"hub":      target.Hub.Alias,
		"agent_id": target.Agent.AgentID,
		"role":     target.Agent.Role,
	}); err != nil {
		return err
	}
	heartbeat := func() {
		raw, err := e.apiJSONWithContext(ctx, http.MethodPost, target.Hub.URL, credential.Token, "/api/v1/nodes/hello", helloPayload(target.Agent, e.version))
		if err != nil {
			if ctx.Err() == nil {
				_ = emit(map[string]any{"event": "error", "hub": target.Hub.Alias, "agent_id": target.Agent.AgentID, "error": err.Error()})
			}
			return
		}
		payload, _ := raw.(map[string]any)
		_ = emit(map[string]any{
			"event":    "heartbeat",
			"hub":      target.Hub.Alias,
			"agent_id": target.Agent.AgentID,
			"node_id":  stringField(payload, "node_id"),
			"status":   stringField(payload, "status"),
		})
	}
	heartbeat()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	cleanupState := &cleanupRetryState{}
	repoDirs := connectCleanupRepoDirs(target)
	sweepCleanup := func() {
		if cleanupState.blocked(time.Now()) {
			return
		}
		sweepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, err := ProcessPendingCleanupJobs(sweepCtx, target, repoDirs); err != nil {
			cleanupState.recordFailure(time.Now())
			if ctx.Err() == nil {
				_ = emit(map[string]any{"event": "cleanup_error", "hub": target.Hub.Alias, "agent_id": target.Agent.AgentID, "error": err.Error()})
			}
			return
		}
		cleanupState.recordSuccess()
	}
	sweepCleanup()
	sweepProbes := func() {
		if target.Agent.Role != agentcli.RoleArchitect || len(repoDirs) == 0 {
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		e.sweepArchitectProbes(probeCtx, target, credential.Token, repoDirs)
	}
	sweepProbes()
	var listenerWG sync.WaitGroup
	if target.Agent.Role == agentcli.RoleExecutor && len(repoDirs) > 0 {
		listenerWG.Add(1)
		go func() {
			defer listenerWG.Done()
			e.runLauncherCheckListener(ctx, target, credential.Token, repoDirs, emit)
		}()
	}
	for {
		select {
		case <-ctx.Done():
			listenerWG.Wait()
			return nil
		case <-ticker.C:
			heartbeat()
			sweepCleanup()
			sweepProbes()
		}
	}
}

// sweepArchitectProbes refreshes architect-probe snapshots on merged groups
// matching local workspaces so the Web landing panel has live branch/dirty data.
func (e *env) sweepArchitectProbes(ctx context.Context, target *hubTarget, token string, repoDirs []string) {
	raw, err := e.apiJSONWithContext(ctx, http.MethodGet, target.Hub.URL, token, "/api/v1/groups?status=merged", nil)
	if err != nil {
		return
	}
	doc, _ := raw.(map[string]any)
	groups, _ := doc["groups"].([]any)
	if len(groups) == 0 {
		return
	}
	probes := make(map[string]*v3WorkspaceProbe, len(repoDirs))
	for _, dir := range repoDirs {
		if p, pErr := collectWorkspaceProbe(ctx, dir); pErr == nil && p != nil && p.IsGitRepo {
			probes[strings.ToLower(strings.TrimSpace(p.FolderName))] = p
		}
	}
	for _, item := range groups {
		g, _ := item.(map[string]any)
		gid := strings.TrimSpace(stringField(g, "group_id"))
		if gid == "" {
			continue
		}
		folder := strings.ToLower(strings.TrimSpace(stringField(g, "expected_folder_name")))
		if folder == "" {
			if rp := strings.TrimSpace(stringField(g, "repo_path")); rp != "" {
				folder = strings.ToLower(filepath.Base(rp))
			}
		}
		probe := probes[folder]
		if probe == nil {
			continue
		}
		baseSHA := strings.TrimSpace(stringField(g, "base_commit"))
		diverged := baseSHA != "" && probe.HeadCommit != "" && !strings.EqualFold(baseSHA, probe.HeadCommit)
		_, _ = e.apiJSONWithContext(ctx, http.MethodPost, target.Hub.URL, token,
			"/api/v1/v3/groups/"+url.PathEscape(gid)+"/architect-probe",
			map[string]any{
				"branch":             probe.CurrentBranch,
				"head_sha":           probe.HeadCommit,
				"dirty":              probe.IsDirty,
				"diverged_from_base": diverged,
			})
	}
}

// runLauncherCheckListener subscribes to /api/v1/events/launcher for executor
// nodes and handles deterministic run_stage_checks frames without involving LLM.
func (e *env) runLauncherCheckListener(ctx context.Context, target *hubTarget, token string, repoDirs []string, emit func(map[string]any) error) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := e.consumeLauncherCheckStream(ctx, target, token, repoDirs, emit)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			_ = emit(map[string]any{"event": "launcher_stream_retry", "hub": target.Hub.Alias, "agent_id": target.Agent.AgentID, "error": err.Error()})
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

func (e *env) consumeLauncherCheckStream(ctx context.Context, target *hubTarget, token string, repoDirs []string, emit func(map[string]any) error) error {
	endpoint := strings.TrimRight(target.Hub.URL, "/") + "/api/v1/events/launcher?executor_id=" + url.QueryEscape(target.Agent.AgentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	req.Header.Set("Accept", "text/event-stream")
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("launcher stream HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	eventName := ""
	var dataLines []string
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if eventName == "run_stage_checks" && len(dataLines) > 0 {
				e.handleRunStageChecksFrame(ctx, target, token, repoDirs, strings.Join(dataLines, "\n"), emit)
			}
			eventName = ""
			dataLines = dataLines[:0]
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	return scanner.Err()
}

func (e *env) handleRunStageChecksFrame(ctx context.Context, target *hubTarget, token string, repoDirs []string, raw string, emit func(map[string]any) error) {
	var frame struct {
		GroupID             string   `json:"group_id"`
		StageID             string   `json:"stage_id"`
		TargetSHA           string   `json:"target_sha"`
		GroupHeadSHA        string   `json:"group_head_sha"`
		BaseCommit          string   `json:"base_commit"`
		StageVerifyCommands []string `json:"stage_verify_commands"`
		ExpectedFolderName  string   `json:"expected_folder_name"`
	}
	if err := json.Unmarshal([]byte(raw), &frame); err != nil || strings.TrimSpace(frame.StageID) == "" {
		return
	}
	repoDir := ""
	for _, dir := range repoDirs {
		if frame.ExpectedFolderName == "" || strings.EqualFold(filepath.Base(dir), frame.ExpectedFolderName) {
			repoDir = dir
			break
		}
	}
	if repoDir == "" {
		return
	}
	headSHA := firstNonEmptyString(frame.TargetSHA, frame.GroupHeadSHA)
	report, runErr := agentcli.RunStageChecksLocal(ctx, agentcli.StageChecksOptions{
		RepoDir:             repoDir,
		GroupID:             frame.GroupID,
		StageID:             frame.StageID,
		StageBaseSHA:        frame.BaseCommit,
		GroupHeadSHA:        headSHA,
		StageVerifyCommands: frame.StageVerifyCommands,
	})
	status := "passed"
	if runErr != nil || !report.Passed {
		status = "failed"
	}
	payload := map[string]any{
		"status":         status,
		"group_head_sha": headSHA,
		"report":         report,
	}
	if runErr != nil {
		payload["error"] = runErr.Error()
	}
	_, _ = e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(frame.StageID)+"/checks/result", payload, "", nil, 60*time.Second)
	_ = emit(map[string]any{"event": "stage_checks_reported", "stage_id": frame.StageID, "status": status})
}

// ---- mcp ----

func cmdMCP(ctx context.Context, e *env, args []string) error {
	fs := newCommand("mcp")
	agentID := fs.String("agent", "", "身份 ID（可选；推荐用 --host 与 --role 通用定位）")
	hostFlag := fs.String("host", "", "宿主类型（antigravity / claude-code / dsh / codex / opencode）")
	roleFlag := fs.String("role", "", "角色（architect 或 executor）")
	hubAlias := fs.String("hub", "", "Hub 别名（留空默认取当前已绑定的默认 Hub）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	explicitAgentID := strings.TrimSpace(*agentID)
	resolvedAgentID := explicitAgentID
	var agent *agentcli.AgentIdentity
	if resolvedAgentID != "" {
		agent, err = store.GetAgent(resolvedAgentID)
		if err != nil {
			return err
		}
	} else {
		host := strings.ToLower(strings.TrimSpace(*hostFlag))
		role := strings.ToLower(strings.TrimSpace(*roleFlag))
		if host == "" {
			return fmt.Errorf("mcp requires --host <host> --role <role> (or --agent <id>)")
		}
		if role == "" {
			role = agentcli.RoleArchitect
		}
		agents, listErr := store.ListAgents()
		if listErr != nil {
			return listErr
		}
		for i := range agents {
			if strings.EqualFold(agents[i].Host, host) && strings.EqualFold(agents[i].Role, role) {
				copyAgent := agents[i]
				agent = &copyAgent
				break
			}
		}
		if agent == nil {
			// Auto-register generic host+role identity so universal MCP configs work zero-touch.
			agent, err = store.RegisterAgent(agentcli.AgentIdentity{
				Host: host,
				Role: role,
			})
			if err != nil {
				return err
			}
		}
		resolvedAgentID = agent.AgentID
	}
	// 架构师侧没有独立执行器桥接进程，拉起 MCP 即代表本机在线并向 maesgate-agent 报到；
	// 执行器侧由原生/桥接执行器上报在线与模型清单，避免 MCP 再多挂一条无模型的影子执行器。
	if agent.Role == agentcli.RoleArchitect {
		stopLocal := startMCPLocalRegistration(ctx, e.client, store, *agent)
		defer stopLocal()
	}

	architectID := ""
	if agent.Role == agentcli.RoleArchitect {
		architectID = agent.AgentID
	}
	trimmedHubAlias := strings.TrimSpace(*hubAlias)
	findAuthorizedCred := func(hub *agentcli.HubProfile) (*agentcli.NodeCredential, error) {
		cred, credErr := store.LoadCredential(hub.HubID, resolvedAgentID)
		if credErr == nil && cred != nil && strings.TrimSpace(cred.Token) != "" {
			if cred.Role != agent.Role {
				return nil, fmt.Errorf("%w: credential role %q, agent role %q", agentcli.ErrRoleMismatch, cred.Role, agent.Role)
			}
			return cred, nil
		}
		if explicitAgentID == "" && errors.Is(credErr, agentcli.ErrCredentialNotFound) {
			// 通用 --host/--role 模式下，复用同宿主同角色已获该 Hub 授权的凭证（如 opencode/dsh-web/codex 桥接节点）。
			if agents, listErr := store.ListAgents(); listErr == nil {
				for i := range agents {
					cand := agents[i]
					if !strings.EqualFold(cand.Host, agent.Host) || !strings.EqualFold(cand.Role, agent.Role) {
						continue
					}
					c, cErr := store.LoadCredential(hub.HubID, cand.AgentID)
					if cErr == nil && c != nil && strings.TrimSpace(c.Token) != "" && c.Role == agent.Role {
						return c, nil
					}
				}
			}
		}
		return nil, credErr
	}
	hubLister := func(context.Context) ([]mcp.HubSummary, error) {
		hubs, listErr := store.ListHubs()
		if listErr != nil {
			return nil, listErr
		}
		out := make([]mcp.HubSummary, 0, len(hubs))
		for i := range hubs {
			h := hubs[i]
			summary := mcp.HubSummary{
				HubID: h.HubID,
				Alias: h.Alias,
				URL:   h.URL,
			}
			if cred, cErr := findAuthorizedCred(&h); cErr == nil && cred != nil {
				summary.Authorized = true
				summary.NodeID = cred.NodeID
			}
			out = append(out, summary)
		}
		return out, nil
	}
	resolver := func(callCtx context.Context) (mcp.Target, error) {
		requestedHub := mcp.HubFromContext(callCtx)
		if requestedHub == "" {
			requestedHub = trimmedHubAlias
		}
		hubs, listErr := store.ListHubs()
		if listErr != nil {
			return mcp.Target{}, listErr
		}
		if len(hubs) == 0 {
			return mcp.Target{}, fmt.Errorf("本机 maesgate-agent 尚未绑定 Hub，请先在 maesgate-agent 本机设置（http://127.0.0.1:7421）绑定 Hub 后重试（无需重启宿主）")
		}
		if requestedHub == "" {
			if agent.Role == agentcli.RoleArchitect || len(hubs) > 1 {
				labels := make([]string, 0, len(hubs))
				for _, h := range hubs {
					labels = append(labels, fmt.Sprintf("%s (%s)", h.Alias, h.URL))
				}
				return mcp.Target{}, fmt.Errorf("未指定目标 Hub（不设默认 Hub）。当前已绑定 Hub：%s。请先调用 list_hubs 让用户选择本次使用的 Hub，再在工具参数中显式传入 hub", strings.Join(labels, "、"))
			}
			requestedHub = hubs[0].Alias
		}
		hub, hubErr := e.resolveHub(requestedHub)
		if hubErr != nil {
			return mcp.Target{}, hubErr
		}
		cred, credErr := findAuthorizedCred(hub)
		if credErr != nil {
			if errors.Is(credErr, agentcli.ErrCredentialNotFound) {
				return mcp.Target{}, fmt.Errorf("当前节点（%s / %s）在 Hub %q（%s）上尚未获得授权，请前往该 Hub 控制台「节点与授权」一键授权后重试（无需重启宿主）", agent.Host, agent.Role, hub.Alias, hub.URL)
			}
			return mcp.Target{}, credErr
		}
		return mcp.Target{BaseURL: hub.URL, Token: cred.Token}, nil
	}

	in := e.stdin
	if in == nil {
		in = os.Stdin
	}
	out := e.stdout
	if out == nil {
		out = os.Stdout
	}
	server, err := mcp.NewWithResolver(mcp.Role(agent.Role), architectID, resolver, in, out)
	if err != nil {
		return err
	}
	server.SetHubLister(hubLister)
	return server.Serve(ctx)
}

// ---- install / uninstall ----

type installMarker struct {
	Version       string   `json:"version"`
	Host          string   `json:"host"`
	Role          string   `json:"role"`
	Files         []string `json:"files,omitempty"`
	DeployedPaths []string `json:"deployed_paths,omitempty"`
	MCPConfig     string   `json:"mcp_config,omitempty"`
	MCPFormat     string   `json:"mcp_format,omitempty"`
	MCPServer     string   `json:"mcp_server,omitempty"`
	DSHProfiles   []string `json:"dsh_profiles,omitempty"`
}

func standardBinaryPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv("MAESGATE_AGENT_INSTALL_DIR")); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		name := binaryName
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		return filepath.Join(abs, name), nil
	}
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(base, binaryName, "bin", binaryName+".exe"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin", binaryName), nil
}

func standardHostPluginDir(host string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "."+host, "maesgate"), nil
}

func cmdInstall(ctx context.Context, e *env, args []string) error {
	fs := newCommand("install")
	pluginDir := fs.String("plugin", "", "插件包解压目录（含 manifest.json）")
	roleFlag := fs.String("role", "", "architect 或 executor")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("install does not accept positional arguments")
	}
	newVersion := e.version
	var manifest *agentcli.Manifest
	if strings.TrimSpace(*pluginDir) != "" {
		absPlugin, err := filepath.Abs(strings.TrimSpace(*pluginDir))
		if err != nil {
			return err
		}
		manifest, err = agentcli.LoadManifest(filepath.Join(absPlugin, "manifest.json"))
		if err != nil {
			return err
		}
		if manifest.PackageType != agentcli.PackageTypePlugin {
			return fmt.Errorf("install --plugin requires a plugin package, got %q", manifest.PackageType)
		}
		if manifest.Host == "" {
			return fmt.Errorf("plugin manifest is missing host")
		}
		newVersion = manifest.Version
		*pluginDir = absPlugin
	} else if strings.TrimSpace(*roleFlag) != "" {
		return fmt.Errorf("--role requires --plugin")
	}

	sourceBinary, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(sourceBinary); err == nil {
		sourceBinary = resolved
	}
	targetBinary, err := standardBinaryPath()
	if err != nil {
		return err
	}
	result := agentcli.InstallResult{
		TargetPath:    targetBinary,
		SourcePath:    sourceBinary,
		SourceVersion: newVersion,
	}
	sourceInfo, sourceErr := os.Stat(sourceBinary)
	targetInfo, targetErr := os.Stat(targetBinary)
	switch {
	case targetErr == nil && sourceErr == nil && os.SameFile(sourceInfo, targetInfo):
		result.Action = agentcli.InstallActionSkipped
		result.InstalledVersion = newVersion
	default:
		installed, err := agentcli.InstallBinaryIdempotent(sourceBinary, targetBinary, newVersion)
		if err != nil {
			return err
		}
		result = installed
	}

	output := map[string]any{"ok": true, "binary": result, "version": newVersion}
	if manifest == nil {
		return printJSON(e.stdout, output)
	}

	role := strings.ToLower(strings.TrimSpace(*roleFlag))
	if role == "" {
		role = strings.ToLower(strings.TrimSpace(manifest.DefaultRole))
	}
	if role != agentcli.RoleArchitect && role != agentcli.RoleExecutor {
		return fmt.Errorf("plugin install requires --role architect or --role executor")
	}
	hostConfigDir, err := standardHostPluginDir(manifest.Host)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(hostConfigDir, 0o700); err != nil {
		return err
	}
	marker := installMarker{Version: newVersion, Host: manifest.Host, Role: role}
	installedFiles := make([]string, 0, len(manifest.Files))
	deployedPaths := make([]string, 0, len(manifest.Files)+1)
	for _, file := range manifest.Files {
		if strings.TrimSpace(file.Host) != "" && strings.ToLower(strings.TrimSpace(file.Host)) != manifest.Host {
			continue
		}
		if strings.TrimSpace(file.Role) != "" && strings.ToLower(strings.TrimSpace(file.Role)) != role {
			continue
		}
		sourceRel := strings.TrimSpace(file.Source)
		if sourceRel == "" {
			sourceRel = strings.TrimSpace(file.Target)
		}
		targetSpec := strings.TrimSpace(file.Target)
		if targetSpec == "" {
			targetSpec = sourceRel
		}
		if sourceRel == "" || targetSpec == "" {
			continue
		}
		base := filepath.Base(targetSpec)
		if base == binaryName || base == binaryName+".exe" {
			continue
		}
		src, err := joinUnder(*pluginDir, sourceRel)
		if err != nil {
			return err
		}
		dst, isHomeTarget, err := resolvePluginTargetPath(hostConfigDir, targetSpec)
		if err != nil {
			return err
		}
		if err := deployPluginEntry(src, dst, file.Executable); err != nil {
			return err
		}
		installedFiles = append(installedFiles, targetSpec)
		if isHomeTarget {
			deployedPaths = append(deployedPaths, dst)
		}
	}
	if role == agentcli.RoleExecutor {
		if script := bridgeScriptInDir(hostConfigDir, manifest.Host); script != "" {
			if info, err := os.Stat(script); err == nil && !info.IsDir() {
				_ = os.Chmod(script, 0o755)
				output["bridge_command"] = fmt.Sprintf("maesgate-agent bridge up --host %s", manifest.Host)
			}
		}
	}
	if manifest.Host == "dsh" && role == agentcli.RoleExecutor {
		updatedProfiles, err := registerDSHBridgeInProfiles(filepath.Join(hostConfigDir, "dsh-maesgate-bridge"))
		if err != nil {
			return err
		}
		marker.DSHProfiles = updatedProfiles
		output["dsh_profiles"] = updatedProfiles
	}
	marker.Files = installedFiles
	marker.DeployedPaths = deployedPaths

	store, err := e.stateStore()
	if err != nil {
		return err
	}
	agent, err := store.RegisterAgent(agentcli.AgentIdentity{
		Host:          manifest.Host,
		Role:          role,
		HostConfigDir: hostConfigDir,
	})
	if err != nil {
		return err
	}
	output["agent"] = agent

	if manifest.MCPConfig != nil {
		entry := make(map[string]any, len(manifest.MCPConfig.Entry)+2)
		for key, value := range manifest.MCPConfig.Entry {
			entry[key] = value
		}
		command, _ := entry["command"].(string)
		if strings.TrimSpace(command) == "" || strings.TrimSpace(command) == binaryName {
			entry["command"] = targetBinary
		}
		if _, ok := entry["args"]; !ok {
			entry["args"] = []any{"mcp", "--host", manifest.Host, "--role", role}
		}
		serverName := manifest.MCPConfig.ServerName
		if strings.TrimSpace(serverName) == "" {
			serverName = "maesgate"
		}
		// On dual-role hosts (dsh / codex / opencode), keep "maesgate" unified for architect
		// across all hosts, and isolate the executor MCP server as "maesgate-executor" so both coexist.
		if isDualRoleHost(manifest.Host) && role == agentcli.RoleExecutor && serverName == "maesgate" {
			serverName = "maesgate-executor"
		}
		mcpFormat := strings.ToLower(strings.TrimSpace(manifest.MCPConfig.Format))
		if mcpFormat == "" {
			mcpFormat = "json"
		}
		mcpPath := filepath.Join(hostConfigDir, "mcp.json")
		if strings.TrimSpace(manifest.MCPConfig.ConfigPath) != "" {
			resolved, _, err := resolvePluginTargetPath(hostConfigDir, manifest.MCPConfig.ConfigPath)
			if err != nil {
				return err
			}
			mcpPath = resolved
		}
		switch mcpFormat {
		case "toml":
			if err := safeMergeTOMLMCPConfig(mcpPath, serverName, entry); err != nil {
				return err
			}
		case "opencode-json":
			cmdList := []any{targetBinary, "mcp", "--host", manifest.Host, "--role", role}
			ocEntry := map[string]any{
				"type":    "local",
				"command": cmdList,
				"enabled": true,
			}
			if err := agentcli.SafeMergeJSONMCPConfigUnderKey(mcpPath, "mcp", serverName, ocEntry); err != nil {
				return err
			}
		default:
			if err := agentcli.SafeMergeJSONMCPConfig(mcpPath, serverName, entry); err != nil {
				return err
			}
		}
		marker.MCPConfig = mcpPath
		marker.MCPFormat = mcpFormat
		marker.MCPServer = serverName
		output["mcp_config"] = map[string]any{"path": mcpPath, "format": mcpFormat, "server_name": serverName}
	}
	markerFile := installMarkerFilename(manifest.Host, role)
	markerPath := filepath.Join(hostConfigDir, markerFile)
	if err := writeInstallMarker(markerPath, marker); err != nil {
		return err
	}
	output["manifest"] = map[string]any{
		"package_type":   manifest.PackageType,
		"version":        manifest.Version,
		"host":           manifest.Host,
		"default_role":   manifest.DefaultRole,
		"files":          installedFiles,
		"deployed_paths": deployedPaths,
	}
	return printJSON(e.stdout, output)
}

func isDualRoleHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "dsh", "codex", "opencode":
		return true
	default:
		return false
	}
}

func installMarkerFilename(host, role string) string {
	if isDualRoleHost(host) && role == agentcli.RoleArchitect {
		return "maesgate-agent-install-architect.json"
	}
	return "maesgate-agent-install.json"
}

func cmdUninstall(ctx context.Context, e *env, args []string) error {
	fs := newCommand("uninstall")
	host := fs.String("host", "", "卸载指定宿主的插件与注册项")
	roleFilter := fs.String("role", "", "可选：仅卸载指定角色（architect 或 executor），不影响同宿主另一角色")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("uninstall does not accept positional arguments")
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hostName := strings.ToLower(strings.TrimSpace(*host))
	wantRole := strings.ToLower(strings.TrimSpace(*roleFilter))
	if wantRole != "" && wantRole != agentcli.RoleArchitect && wantRole != agentcli.RoleExecutor {
		return fmt.Errorf("--role must be architect or executor")
	}
	if hostName == "" {
		agents, err := store.ListAgents()
		if err != nil {
			return err
		}
		if len(agents) > 0 {
			return fmt.Errorf("still %d registered agent(s); pass --host <host> or unregister them first", len(agents))
		}
		targetBinary, err := standardBinaryPath()
		if err != nil {
			return err
		}
		removed, err := agentcli.UninstallBinaryIdempotent(targetBinary)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, map[string]any{"ok": true, "binary_removed": removed, "target_path": targetBinary})
	}
	agents, err := store.ListAgents()
	if err != nil {
		return err
	}
	removedAgents := make([]string, 0)
	hostConfigDirs := make(map[string]bool)
	for _, agent := range agents {
		if agent.Host != hostName {
			continue
		}
		if wantRole != "" && agent.Role != wantRole {
			continue
		}
		if strings.TrimSpace(agent.HostConfigDir) != "" {
			hostConfigDirs[agent.HostConfigDir] = true
		}
		if err := store.UnregisterAgent(agent.AgentID); err != nil {
			return err
		}
		removedAgents = append(removedAgents, agent.AgentID)
	}
	if len(removedAgents) == 0 {
		return fmt.Errorf("no registered identity found for host %q", hostName)
	}
	cleanupErrors := make([]string, 0)
	for dir := range hostConfigDirs {
		if wantRole != "" {
			if err := cleanupHostInstallMarker(dir, installMarkerFilename(hostName, wantRole)); err != nil {
				cleanupErrors = append(cleanupErrors, err.Error())
			}
		} else {
			if err := cleanupHostInstall(dir); err != nil {
				cleanupErrors = append(cleanupErrors, err.Error())
			}
		}
	}
	remaining, err := store.ListAgents()
	if err != nil {
		return err
	}
	binaryRemoved := false
	if len(remaining) == 0 {
		targetBinary, err := standardBinaryPath()
		if err == nil {
			removed, removeErr := agentcli.UninstallBinaryIdempotent(targetBinary)
			if removeErr != nil {
				cleanupErrors = append(cleanupErrors, removeErr.Error())
			} else {
				binaryRemoved = removed
			}
		}
	}
	output := map[string]any{
		"ok":             true,
		"host":           hostName,
		"agents_removed": removedAgents,
		"binary_removed": binaryRemoved,
	}
	if len(cleanupErrors) > 0 {
		output["cleanup_errors"] = cleanupErrors
	}
	return printJSON(e.stdout, output)
}

func writeInstallMarker(path string, marker installMarker) error {
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

func cleanupHostInstall(hostConfigDir string) error {
	for _, name := range []string{"maesgate-agent-install.json", "maesgate-agent-install-architect.json"} {
		if err := cleanupHostInstallMarker(hostConfigDir, name); err != nil {
			return err
		}
	}
	_ = os.Remove(hostConfigDir) // only succeeds when empty
	return nil
}

func cleanupHostInstallMarker(hostConfigDir, markerFile string) error {
	markerPath := filepath.Join(hostConfigDir, markerFile)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var marker installMarker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return fmt.Errorf("parse install marker: %w", err)
	}
	for _, rel := range marker.Files {
		if strings.HasPrefix(strings.ReplaceAll(strings.TrimSpace(rel), `\`, "/"), "~/") {
			continue
		}
		path, err := joinUnder(hostConfigDir, rel)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, absPath := range marker.DeployedPaths {
		if strings.TrimSpace(absPath) == "" {
			continue
		}
		if err := os.RemoveAll(absPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if len(marker.DSHProfiles) > 0 {
		if err := unregisterDSHBridgeFromProfiles(marker.DSHProfiles); err != nil {
			return err
		}
	}
	if marker.MCPConfig != "" && marker.MCPServer != "" {
		switch marker.MCPFormat {
		case "toml":
			if err := removeTOMLMCPEntry(marker.MCPConfig, marker.MCPServer); err != nil {
				return err
			}
		case "opencode-json":
			if err := removeMCPEntryUnderKey(marker.MCPConfig, "mcp", marker.MCPServer); err != nil {
				return err
			}
		default:
			if err := removeMCPEntry(marker.MCPConfig, marker.MCPServer); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(hostConfigDir) // only succeeds when empty
	return nil
}

func resolvePluginTargetPath(hostConfigDir, targetSpec string) (string, bool, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(targetSpec), `\`, "/")
	if strings.HasPrefix(normalized, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false, err
		}
		rel := strings.TrimPrefix(normalized, "~/")
		dst, err := joinUnder(home, filepath.FromSlash(rel))
		if err != nil {
			return "", false, err
		}
		return dst, true, nil
	}
	dst, err := joinUnder(hostConfigDir, filepath.FromSlash(normalized))
	if err != nil {
		return "", false, err
	}
	return dst, false, nil
}

func deployPluginEntry(src, dst string, forceExec bool) error {
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat plugin source %q: %w", src, err)
	}
	if !info.IsDir() {
		return copySinglePluginFile(src, dst, info.Mode().Perm(), forceExec)
	}
	// Replace an existing symlink/file at dst before copying a directory tree.
	if existing, err := os.Lstat(dst); err == nil {
		if existing.Mode()&os.ModeSymlink != 0 || !existing.IsDir() {
			if err := os.Remove(dst); err != nil {
				return err
			}
		}
	}
	return filepath.Walk(src, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := dst
		if rel != "." {
			target = filepath.Join(dst, rel)
		}
		if fi.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copySinglePluginFile(path, target, fi.Mode().Perm(), forceExec)
	})
}

func copySinglePluginFile(src, dst string, mode os.FileMode, forceExec bool) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read plugin file %q: %w", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if forceExec || mode&0o111 != 0 {
		mode = 0o755
	} else if mode == 0 {
		mode = 0o644
	}
	return os.WriteFile(dst, data, mode)
}

func registerDSHBridgeInProfiles(bridgeDir string) ([]string, error) {
	if _, err := os.Stat(bridgeDir); err != nil {
		return nil, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	profilesRoot := filepath.Join(home, ".dsh", "profiles")
	entries, err := os.ReadDir(profilesRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	updated := make([]string, 0)
	fileDep := "file:" + filepath.ToSlash(bridgeDir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pkgPath := filepath.Join(profilesRoot, entry.Name(), "package.json")
		raw, err := os.ReadFile(pkgPath)
		if err != nil {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		deps, _ := doc["dependencies"].(map[string]any)
		if deps == nil {
			deps = map[string]any{}
			doc["dependencies"] = deps
		}
		deps["dsh-maesgate-bridge"] = fileDep

		dshObj, _ := doc["dsh"].(map[string]any)
		if dshObj == nil {
			dshObj = map[string]any{}
			doc["dsh"] = dshObj
		}
		profObj, _ := dshObj["profile"].(map[string]any)
		if profObj == nil {
			profObj = map[string]any{}
			dshObj["profile"] = profObj
		}
		rawBundles, _ := profObj["bundles"].([]any)
		hasBundle := false
		for _, b := range rawBundles {
			if s, ok := b.(string); ok && s == "dsh-maesgate-bridge" {
				hasBundle = true
				break
			}
		}
		if !hasBundle {
			profObj["bundles"] = append(rawBundles, "dsh-maesgate-bridge")
		}
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return updated, err
		}
		out = append(out, '\n')
		if err := os.WriteFile(pkgPath, out, 0o644); err != nil {
			return updated, err
		}
		// 直接建立 profile/node_modules/dsh-maesgate-bridge 本地软链（离线生效，不依赖 pnpm 联网校验）。
		nodeModulesDir := filepath.Join(profilesRoot, entry.Name(), "node_modules")
		if err := os.MkdirAll(nodeModulesDir, 0o755); err != nil {
			return updated, err
		}
		linkPath := filepath.Join(nodeModulesDir, "dsh-maesgate-bridge")
		_ = os.RemoveAll(linkPath)
		if err := os.Symlink(bridgeDir, linkPath); err != nil {
			// Windows 无符号链接权限时回退为目录副本，保证 DSH profile 离线可直接加载。
			if copyErr := deployPluginEntry(bridgeDir, linkPath, false); copyErr != nil {
				return updated, fmt.Errorf("link or copy dsh-maesgate-bridge into %s: %w (copy fallback: %v)", linkPath, err, copyErr)
			}
		}
		updated = append(updated, pkgPath)
	}
	return updated, nil
}

func unregisterDSHBridgeFromProfiles(profilePkgPaths []string) error {
	for _, pkgPath := range profilePkgPaths {
		raw, err := os.ReadFile(pkgPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		if deps, ok := doc["dependencies"].(map[string]any); ok {
			delete(deps, "dsh-maesgate-bridge")
		}
		if dshObj, ok := doc["dsh"].(map[string]any); ok {
			if profObj, ok := dshObj["profile"].(map[string]any); ok {
				if rawBundles, ok := profObj["bundles"].([]any); ok {
					filtered := make([]any, 0, len(rawBundles))
					for _, b := range rawBundles {
						if s, ok := b.(string); ok && s == "dsh-maesgate-bridge" {
							continue
						}
						filtered = append(filtered, b)
					}
					profObj["bundles"] = filtered
				}
			}
		}
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		out = append(out, '\n')
		if err := os.WriteFile(pkgPath, out, 0o644); err != nil {
			return err
		}
		_ = os.RemoveAll(filepath.Join(filepath.Dir(pkgPath), "node_modules", "dsh-maesgate-bridge"))
	}
	return nil
}

func safeMergeTOMLMCPConfig(path, serverName string, entry map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	existing := ""
	if raw, err := os.ReadFile(path); err == nil {
		existing = string(raw)
	} else if !os.IsNotExist(err) {
		return err
	}
	sectionHeader := fmt.Sprintf("[mcp_servers.%s]", serverName)
	cleaned := removeTOMLSection(existing, sectionHeader)

	var b strings.Builder
	trimmed := strings.TrimRight(cleaned, "\r\n")
	if trimmed != "" {
		b.WriteString(trimmed)
		b.WriteString("\n\n")
	}
	b.WriteString(sectionHeader)
	b.WriteString("\n")
	if cmd, _ := entry["command"].(string); cmd != "" {
		b.WriteString(fmt.Sprintf("command = %q\n", cmd))
	}
	if rawArgs, ok := entry["args"].([]any); ok && len(rawArgs) > 0 {
		quoted := make([]string, 0, len(rawArgs))
		for _, a := range rawArgs {
			quoted = append(quoted, fmt.Sprintf("%q", fmt.Sprint(a)))
		}
		b.WriteString("args = [" + strings.Join(quoted, ", ") + "]\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o600)
}

func removeTOMLMCPEntry(path, serverName string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cleaned := removeTOMLSection(string(raw), fmt.Sprintf("[mcp_servers.%s]", serverName))
	if strings.TrimSpace(cleaned) == "" {
		return os.Remove(path)
	}
	return os.WriteFile(path, []byte(strings.TrimRight(cleaned, "\r\n")+"\n"), 0o600)
}

func removeTOMLSection(doc, header string) string {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	skip := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]") {
			if trim == header {
				skip = true
				continue
			}
			skip = false
		}
		if !skip {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func removeMCPEntry(path, serverName string) error {
	return removeMCPEntryUnderKey(path, "mcpServers", serverName)
}

func removeMCPEntryUnderKey(path, sectionKey, serverName string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		return err
	}
	servers, ok := document[sectionKey].(map[string]any)
	if !ok {
		return nil
	}
	delete(servers, serverName)
	if len(servers) == 0 {
		delete(document, sectionKey)
	}
	if len(document) == 0 {
		return os.Remove(path)
	}
	updated, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	updated = append(updated, '\n')
	info, err := os.Stat(path)
	mode := os.FileMode(0o600)
	if err == nil {
		mode = info.Mode().Perm()
	}
	return os.WriteFile(path, updated, mode)
}

func joinUnder(base, rel string) (string, error) {
	clean := filepath.Clean(rel)
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe relative path %q", rel)
	}
	joined := filepath.Join(base, clean)
	relative, err := filepath.Rel(base, joined)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes %q", rel, base)
	}
	return joined, nil
}

// ---- task ----

func cmdTask(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: maesgate-agent task <subcommand> --hub <alias> --agent <agent-id> ...")
	}
	sub := args[0]
	rest := args[1:]
	resolve := func(hub, agent *string, pos []string) (*hubTarget, error) {
		if err := requireString("hub", *hub); err != nil {
			return nil, err
		}
		if err := requireString("agent", *agent); err != nil {
			return nil, err
		}
		return e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	}
	switch sub {
	case "diff", "metrics", "executors", "pending-actions", "reassign-executor",
		"add-stage", "delete-stage", "delete-group", "abandon-group", "start-stage",
		"seal-stage", "reject-stage", "add-task", "approve-wave", "resolve-escalation",
		"hold", "release", "cancel", "ask", "answer", "issues", "session-state":
		return cmdTaskV3(ctx, e, sub, rest)
	case "watch":
		return cmdTaskWatch(ctx, e, rest)
	case "run-stage-checks":
		return cmdTaskRunStageChecks(ctx, e, rest)
	case "review-bundle":
		return cmdTaskReviewBundle(ctx, e, rest)
	case "architect-begin":
		return cmdTaskArchitectBegin(ctx, e, rest)
	case "architect-finish":
		return cmdTaskArchitectFinish(ctx, e, rest)
	case "architect-abort":
		return cmdTaskArchitectAbort(ctx, e, rest)
	case "create-group":
		return cmdTaskV3CreateGroup(ctx, e, rest)
	case "list-groups":
		fs := newCommand("task list-groups")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		status := fs.String("status", "", "状态筛选")
		repo := fs.String("repo", "", "工作区筛选")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		query := url.Values{}
		if trimmed := strings.TrimSpace(*status); trimmed != "" {
			query.Set("status", trimmed)
		}
		if trimmed := strings.TrimSpace(*repo); trimmed != "" {
			query.Set("repo", trimmed)
		}
		path := "/api/v1/groups"
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "group-info":
		fs := newCommand("task group-info")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		detail := fs.Bool("detail", false, "输出完整详情")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "maesgate-agent task group-info <group-id> --hub <alias> --agent <agent-id>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		path := "/api/v1/groups/" + url.PathEscape(pos[0])
		if *detail {
			path += "/detail"
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "claim":
		fs := newCommand("task claim")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		executor := fs.String("executor", "", "执行器名称")
		session := fs.String("session", "", "会话 ID")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "maesgate-agent task claim <task-id> --hub <alias> --agent <agent-id> [--executor <name>] [--session <id>]"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		name := strings.TrimSpace(*executor)
		if name == "" {
			name = target.Agent.AgentID
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/claim", map[string]any{
			"executor":   name,
			"session_id": strings.TrimSpace(*session),
		})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "submit-plan":
		return cmdTaskSubmitPlan(ctx, e, rest)
	case "approve-plan":
		return cmdTaskV3ApprovePlan(ctx, e, rest)
	case "reject-plan":
		fs := newCommand("task reject-plan")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		reason := fs.String("reason", "", "理由")
		requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "maesgate-agent task reject-plan <task-id> --hub <alias> --agent <agent-id> --reason <text>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(pos[0])+"/reject-plan", map[string]any{"reason": strings.TrimSpace(*reason)}, *requestID, nil, v3DefaultRequestTimeout)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "start-execution":
		return cmdTaskStartExecution(ctx, e, rest)
	case "submit-verify":
		return cmdTaskSubmitVerify(ctx, e, rest)
	case "request-rework":
		return cmdTaskRequestRework(ctx, e, rest)
	case "task-info":
		fs := newCommand("task task-info")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "maesgate-agent task task-info <task-id> --hub <alias> --agent <agent-id>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/detail", nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "progress":
		fs := newCommand("task progress")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		message := fs.String("message", "", "进度消息")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "maesgate-agent task progress <task-id> --hub <alias> --agent <agent-id> --message <text>"); err != nil {
			return err
		}
		if err := requireString("message", *message); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/progress", map[string]any{"message": *message, "role": target.Agent.Role})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "questions":
		fs := newCommand("task questions")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		status := fs.String("status", "", "状态筛选")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "maesgate-agent task questions <task-id> --hub <alias> --agent <agent-id>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		query := url.Values{}
		if trimmed := strings.TrimSpace(*status); trimmed != "" {
			query.Set("status", trimmed)
		}
		path := "/api/v1/tasks/" + url.PathEscape(pos[0]) + "/questions"
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "send":
		return cmdTaskV3Send(ctx, e, rest)
	case "intervene":
		fs := newCommand("task intervene")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		action := fs.String("action", "", "必选：resume|reset|reassign|hard_block|cancel")
		reason := fs.String("reason", "", "介入原因")
		interruptFirst := fs.Bool("interrupt-first", false, "resume 时先强停当前回合")
		keepSession := fs.Bool("keep-session", false, "reassign 保留原会话与 worktree")
		preserveWorktree := fs.Bool("preserve-worktree", false, "reassign 保留未合入 worktree")
		executor := fs.String("executor", "", "目标执行器")
		modelName := fs.String("model", "", "目标模型")
		provider := fs.String("provider", "", "目标 Provider")
		effort := fs.String("effort", "", "目标推理强度")
		noDispatch := fs.Bool("no-dispatch", false, "不自动派发")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "maesgate-agent task intervene <task-id> --hub <alias> --agent <agent-id> --action <resume|reset|reassign|hard_block|cancel>"); err != nil {
			return err
		}
		if err := requireString("action", *action); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		payload := map[string]any{
			"action":            strings.TrimSpace(*action),
			"reason":            strings.TrimSpace(*reason),
			"interrupt_first":   *interruptFirst,
			"keep_session":      *keepSession,
			"preserve_worktree": *preserveWorktree,
			"auto_dispatch":     !*noDispatch,
		}
		if trimmed := strings.TrimSpace(*executor); trimmed != "" {
			payload["executor"] = trimmed
		}
		if trimmed := strings.TrimSpace(*modelName); trimmed != "" {
			payload["model"] = trimmed
		}
		if trimmed := strings.TrimSpace(*provider); trimmed != "" {
			payload["provider"] = trimmed
		}
		if trimmed := strings.TrimSpace(*effort); trimmed != "" {
			payload["reasoning_effort"] = trimmed
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/intervene", payload)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	default:
		return fmt.Errorf("unknown task subcommand %q", sub)
	}
}

func cmdTaskSubmitPlan(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task submit-plan")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	file := fs.String("file", "", "计划 JSON 文件")
	filesFlag := fs.String("files", "", "改动文件 CSV")
	commandsFlag := fs.String("commands", "", "验证命令 CSV")
	summary := fs.String("summary", "", "计划摘要")
	rollback := fs.String("rollback", "", "回滚方式")
	dir := fs.String("dir", "", "可选：本地工作区目录（执行 Gate 1 机械预检）")
	docsOnly := fs.Bool("docs-only", false, "纯文档阶段计划")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task submit-plan <task-id> --hub <alias> --agent <agent-id> ..."); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	var files, commands []string
	var planSummary, planRollback string
	if trimmed := strings.TrimSpace(*file); trimmed != "" {
		raw, err := os.ReadFile(trimmed)
		if err != nil {
			return err
		}
		var doc struct {
			Files    []string `json:"files"`
			Commands []string `json:"commands"`
			Summary  string   `json:"summary"`
			Rollback string   `json:"rollback"`
			Plan     struct {
				Files    []string `json:"files"`
				Commands []string `json:"commands"`
				Summary  string   `json:"summary"`
				Rollback string   `json:"rollback"`
			} `json:"plan"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("parse plan file: %w", err)
		}
		files = doc.Files
		commands = doc.Commands
		planSummary = doc.Summary
		planRollback = doc.Rollback
		if len(files) == 0 {
			files = doc.Plan.Files
		}
		if len(commands) == 0 {
			commands = doc.Plan.Commands
		}
		if planSummary == "" {
			planSummary = doc.Plan.Summary
		}
		if planRollback == "" {
			planRollback = doc.Plan.Rollback
		}
	}
	if csv := splitCSV(*filesFlag); len(csv) > 0 {
		files = csv
	}
	if csv := splitCSV(*commandsFlag); len(csv) > 0 {
		commands = csv
	}
	if trimmed := strings.TrimSpace(*summary); trimmed != "" {
		planSummary = trimmed
	}
	if trimmed := strings.TrimSpace(*rollback); trimmed != "" {
		planRollback = trimmed
	}
	if repoDir := strings.TrimSpace(*dir); repoDir != "" {
		if err := agentcli.ValidatePlanSubmissionLocal(repoDir, files, commands, *docsOnly); err != nil {
			return err
		}
	}
	payload := map[string]any{}
	if len(files) > 0 {
		payload["files"] = files
	}
	if len(commands) > 0 {
		payload["commands"] = commands
	}
	if planSummary != "" {
		payload["summary"] = planSummary
	}
	if planRollback != "" {
		payload["rollback"] = planRollback
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(pos[0])+"/plan", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdTaskStartExecution(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task start-execution")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	approvalID := fs.String("approval-id", "", "一次性授权号")
	session := fs.String("session", "", "执行会话 ID")
	dir := fs.String("dir", "", "可选：本地仓库目录（自动初始化 .worktrees/<gid>/<tid> 与 info/exclude）")
	group := fs.String("group", "", "任务组 ID（默认从任务 ID 推导）")
	baseCommit := fs.String("base-commit", "", "任务基线 SHA（配合 --dir 自动创建 worktree）")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task start-execution <task-id> --hub <alias> --agent <agent-id> [--approval-id <id>] [--dir <repo>]"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	tid := strings.TrimSpace(pos[0])
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*approvalID); trimmed != "" {
		payload["approval_id"] = trimmed
	}
	if trimmed := strings.TrimSpace(*session); trimmed != "" {
		payload["session_id"] = trimmed
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(tid)+"/start-execution", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	if repoDir := strings.TrimSpace(*dir); repoDir != "" {
		if err := agentcli.EnsureLocalInfoExclude(ctx, repoDir); err != nil {
			return err
		}
		gid := strings.TrimSpace(*group)
		if gid == "" {
			gid = groupFromTaskID(tid)
		}
		base := strings.TrimSpace(*baseCommit)
		if respMap, ok := result.(map[string]any); ok {
			if gid == "" {
				gid = strings.TrimSpace(stringField(respMap, "group_id"))
			}
			if base == "" {
				base = strings.TrimSpace(stringField(respMap, "base_commit"))
			}
		}
		if gid != "" && base != "" {
			wtPath, err := agentcli.GroupTaskWorktreePath(repoDir, gid, tid)
			if err != nil {
				return err
			}
			branch := "maesgate/" + gid + "/task/" + tid
			if err := agentcli.CreateGroupWorktree(ctx, repoDir, branch, wtPath, base); err != nil {
				return err
			}
			if respMap, ok := result.(map[string]any); ok {
				respMap["worktree_path"] = wtPath
				respMap["branch"] = branch
			}
		}
	}
	return printJSON(e.stdout, result)
}

func cmdTaskSubmitVerify(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task submit-verify")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	summary := fs.String("summary", "", "验证与改动摘要")
	commitSHA := fs.String("commit-sha", "", "已验证任务提交 SHA（未传 --dir 时使用）")
	repair := fs.Bool("repair", false, "阶段验收自动修复模式（禁改测试/配置，执行 stage_verify_commands）")
	dir := fs.String("dir", "", "本地工作树目录（执行硬闸门校验、本地测试、规范提交与推送）")
	group := fs.String("group", "", "任务组 ID")
	stage := fs.String("stage", "", "阶段 ID（--repair 必填）")
	attempt := fs.Int("attempt", 1, "修复轮次（--repair 使用）")
	baseSHA := fs.String("base-sha", "", "对比基线 SHA（配合 --dir）")
	approvalID := fs.String("approval-id", "", "审批号（写入 commit trailer）")
	session := fs.String("session", "", "执行会话 ID")
	leaseEpoch := fs.Int64("lease-epoch", 0, "租约纪元")
	scope := fs.String("scope", "", "已批白名单文件 CSV（配合 --dir）")
	commands := fs.String("commands", "", "已批验证命令 CSV（配合 --dir）")
	stageCommands := fs.String("stage-commands", "", "阶段验收命令 CSV（--repair 配合 --dir）")
	repoID := fs.String("repo-id", "", "Managed Git 仓库 ID（默认 group）")
	noPush := fs.Bool("no-push", false, "本地硬闸门提交后不推送到 Managed Git")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task submit-verify <task-id|stage-id> --hub <alias> --agent <agent-id> [--dir <wt> --base-sha <sha> ...] [--summary <text>]"); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(pos[0])
	gid := strings.TrimSpace(*group)
	sid := strings.TrimSpace(*stage)
	if *repair && sid == "" {
		sid = id
	}
	if gid == "" {
		gid = groupFromTaskID(id)
	}
	verifiedSHA := strings.TrimSpace(*commitSHA)
	var gateResult *agentcli.VerifyGateResult

	if wtDir := strings.TrimSpace(*dir); wtDir != "" {
		hubGitURL := ""
		if !*noPush {
			rid := strings.TrimSpace(*repoID)
			if rid == "" {
				rid = gid
			}
			if rid != "" {
				hubGitURL = strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(rid) + ".git"
			}
		}
		gateOpts := agentcli.VerifyGateOptions{
			RepoDir:             wtDir,
			BaseSHA:             strings.TrimSpace(*baseSHA),
			ApprovedScope:       splitCSV(*scope),
			Commands:            splitCSV(*commands),
			StageVerifyCommands: splitCSV(*stageCommands),
			RepairMode:          *repair,
			GroupID:             gid,
			TaskID:              id,
			StageID:             sid,
			Attempt:             *attempt,
			ApprovalID:          strings.TrimSpace(*approvalID),
			HubGitURL:           hubGitURL,
			Token:               target.Credential.Token,
			CredentialID:        target.Credential.NodeID,
			SessionID:           strings.TrimSpace(*session),
			LeaseEpoch:          *leaseEpoch,
		}
		res, gateErr := agentcli.RunLocalVerifyGate(ctx, gateOpts)
		gateResult = &res
		if gateErr != nil {
			if *repair && sid != "" && errors.Is(gateErr, agentcli.ErrV3GateScopeExceeded) {
				_, _ = e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(sid)+"/autofix/scope-exceeded", map[string]any{
					"out_of_scope_files": res.OutOfScopeFiles,
					"attempt":            *attempt,
					"reason":             gateErr.Error(),
				}, "", nil, v3DefaultRequestTimeout)
			}
			_ = printJSON(e.stdout, map[string]any{"ok": false, "gate": res, "error": gateErr.Error()})
			return gateErr
		}
		verifiedSHA = res.CommitSHA
	}

	if *repair {
		if sid == "" {
			return fmt.Errorf("--repair requires a stage id")
		}
		payload := map[string]any{
			"repair_head_sha": verifiedSHA,
			"attempt":         *attempt,
			"summary":         strings.TrimSpace(*summary),
		}
		if strings.TrimSpace(*session) != "" {
			payload["session_id"] = strings.TrimSpace(*session)
		}
		result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/stages/"+url.PathEscape(sid)+"/autofix/complete", payload, *requestID, nil, v3DefaultRequestTimeout)
		if err != nil {
			return err
		}
		if gateResult != nil {
			if respMap, ok := result.(map[string]any); ok {
				respMap["gate"] = gateResult
			}
		}
		return printJSON(e.stdout, result)
	}

	payload := map[string]any{
		"verified_task_head_sha": verifiedSHA,
		"commit_sha":             verifiedSHA,
		"summary":                strings.TrimSpace(*summary),
	}
	if strings.TrimSpace(*session) != "" {
		payload["session_id"] = strings.TrimSpace(*session)
	}
	if gateResult != nil && len(gateResult.ChangedFiles) > 0 {
		payload["changed_files"] = gateResult.ChangedFiles
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(id)+"/verify", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	if gateResult != nil {
		if respMap, ok := result.(map[string]any); ok {
			respMap["gate"] = gateResult
		}
	}
	return printJSON(e.stdout, result)
}

func cmdTaskRequestRework(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task request-rework")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	reason := fs.String("reason", "", "返工原因")
	filesFlag := fs.String("files", "", "扩权/变更文件 CSV")
	commandsFlag := fs.String("commands", "", "补充验证命令 CSV")
	expandScope := fs.Bool("expand-scope", false, "是否申请扩大白名单")
	session := fs.String("session", "", "执行会话 ID")
	requestID := fs.String("request-id", "", "幂等请求 ID（为空自动生成）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "maesgate-agent task request-rework <task-id> --hub <alias> --agent <agent-id> --reason <text>"); err != nil {
		return err
	}
	if err := requireString("reason", *reason); err != nil {
		return err
	}
	target, err := e.resolveV3Target(*hub, *agent)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"reason":       strings.TrimSpace(*reason),
		"expand_scope": *expandScope,
	}
	if files := splitCSV(*filesFlag); len(files) > 0 {
		payload["proposed_files"] = files
		payload["files"] = files
	}
	if cmds := splitCSV(*commandsFlag); len(cmds) > 0 {
		payload["commands"] = cmds
	}
	if strings.TrimSpace(*session) != "" {
		payload["session_id"] = strings.TrimSpace(*session)
	}
	result, err := e.v3Request(ctx, target, http.MethodPost, "/api/v1/v3/tasks/"+url.PathEscape(pos[0])+"/rework", payload, *requestID, nil, v3DefaultRequestTimeout)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---- workspace ----

func cmdWorkspace(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: maesgate-agent workspace init|sync|inspect|preflight ...")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "inspect":
		return cmdWorkspaceInspect(e, rest)
	case "init":
		return cmdWorkspaceInit(ctx, e, rest)
	case "sync":
		return cmdWorkspaceSync(ctx, e, rest)
	case "preflight":
		return cmdWorkspacePreflight(ctx, e, rest)
	case "status-probe":
		return cmdWorkspaceStatusProbe(e, rest)
	case "continue":
		return cmdWorkspaceContinue(ctx, e, rest)
	default:
		return fmt.Errorf("unknown workspace subcommand %q", sub)
	}
}

func cmdWorkspaceInspect(e *env, args []string) error {
	fs := newCommand("workspace inspect")
	dir := fs.String("dir", ".", "工作区目录")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	info, err := agentcli.InspectWorkspace(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "workspace": info})
}

func (e *env) defaultAgentID(agentID string) (string, error) {
	if trimmed := strings.TrimSpace(agentID); trimmed != "" {
		return trimmed, nil
	}
	store, err := e.stateStore()
	if err != nil {
		return "", err
	}
	agents, err := store.ListAgents()
	if err != nil {
		return "", err
	}
	switch len(agents) {
	case 0:
		return "", fmt.Errorf("no registered agent; run maesgate-agent register first")
	case 1:
		return agents[0].AgentID, nil
	default:
		return "", fmt.Errorf("multiple agents registered; pass --agent <agent-id>")
	}
}

func cmdWorkspaceInit(ctx context.Context, e *env, args []string) error {
	fs := newCommand("workspace init")
	dir := fs.String("dir", ".", "工作区目录")
	remote := fs.String("remote", "", "真实 Git 远端 URL")
	useManaged := fs.Bool("use-maesgate-git", false, "使用 MaesGate Managed Git 兜底")
	hubAlias := fs.String("hub", "", "Hub 别名（Managed Git 必填）")
	agentID := fs.String("agent", "", "身份 ID（Managed Git 必填）")
	repoID := fs.String("repo-id", "", "Managed Git 仓库 ID（默认取文件夹名）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	absDir, err := filepath.Abs(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	if *useManaged && strings.TrimSpace(*remote) != "" {
		return fmt.Errorf("--remote and --use-maesgate-git are mutually exclusive")
	}
	if !*useManaged && strings.TrimSpace(*remote) == "" {
		return fmt.Errorf("either --remote <git-url> or --use-maesgate-git is required")
	}
	if *useManaged {
		if err := requireString("hub", *hubAlias); err != nil {
			return err
		}
		resolvedAgent, err := e.defaultAgentID(*agentID)
		if err != nil {
			return err
		}
		id := strings.TrimSpace(*repoID)
		if id == "" {
			id = filepath.Base(absDir)
		}
		if err := mgit.ValidateRepoID(id); err != nil {
			return err
		}
		target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
		if err != nil {
			return err
		}
		managedURL := strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(id) + ".git"
		if err := agentcli.InitWorkspace(ctx, absDir, "", true, managedURL, target.Credential.Token); err != nil {
			return err
		}
		return printJSON(e.stdout, map[string]any{"ok": true, "dir": absDir, "managed_git": true, "remote": managedURL, "repo_id": id})
	}
	if err := agentcli.InitWorkspace(ctx, absDir, strings.TrimSpace(*remote), false, "", ""); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "dir": absDir, "managed_git": false, "remote": strings.TrimSpace(*remote)})
}

func cmdWorkspaceSync(ctx context.Context, e *env, args []string) error {
	fs := newCommand("workspace sync")
	hubAlias := fs.String("hub", "", "Hub 别名")
	group := fs.String("group", "", "任务组 ID")
	dir := fs.String("dir", ".", "工作区目录")
	agentID := fs.String("agent", "", "身份 ID")
	baseRef := fs.String("base-ref", "", "基线分支 ref（默认 maesgate/<group>/base）")
	repoID := fs.String("repo-id", "", "Managed Git 仓库 ID（默认任务组 ID）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("workspace sync does not accept positional arguments")
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("group", *group); err != nil {
		return err
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*repoID)
	if id == "" {
		id = strings.TrimSpace(*group)
	}
	if err := mgit.ValidateRepoID(id); err != nil {
		return err
	}
	ref := strings.TrimSpace(*baseRef)
	if ref == "" {
		ref = "maesgate/" + strings.TrimSpace(*group) + "/base"
	}
	managedURL := strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(id) + ".git"
	if err := agentcli.SyncWorkspaceBaseline(ctx, strings.TrimSpace(*dir), managedURL, target.Credential.Token, ref); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": target.Hub.Alias, "group": strings.TrimSpace(*group), "dir": strings.TrimSpace(*dir), "base_ref": ref})
}

func cmdWorkspacePreflight(ctx context.Context, e *env, args []string) error {
	fs := newCommand("workspace preflight")
	hubAlias := fs.String("hub", "", "Hub 别名")
	group := fs.String("group", "", "任务组 ID")
	task := fs.String("task", "", "任务 ID")
	dir := fs.String("dir", ".", "工作区目录")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("workspace preflight does not accept positional arguments")
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("group", *group); err != nil {
		return err
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	info, err := agentcli.InspectWorkspace(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	payload := map[string]any{
		"group_id":          strings.TrimSpace(*group),
		"task_id":           strings.TrimSpace(*task),
		"agent_id":          target.Agent.AgentID,
		"role":              target.Agent.Role,
		"folder_exists":     info.Exists,
		"exists":            info.Exists,
		"folder_name":       info.FolderName,
		"workspace_path":    info.Path,
		"is_git_repo":       info.IsGitRepo,
		"repo_fingerprint":  info.RepoFingerprint,
		"current_branch":    info.CurrentBranch,
		"head_commit":       info.HeadCommit,
		"is_dirty":          info.IsDirty,
		"git_identity":      info.GitIdentity,
		"git_version":       info.GitVersion,
		"agent_cli_version": e.version,
		"protocol_version":  e.protocol,
		"capabilities":      capabilities,
	}
	result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/workspaces/preflight", payload)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---- git ----

func cmdGit(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: maesgate-agent git push|checkout-verify|wave-conflict-begin|wave-conflict-finish|apply-merged|cleanup-group ...")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "push":
		return cmdGitPush(ctx, e, rest)
	case "checkout-verify":
		return cmdGitCheckoutVerify(ctx, e, rest)
	case "wave-conflict-begin":
		return cmdGitWaveConflictBegin(ctx, e, rest)
	case "wave-conflict-finish":
		return cmdGitWaveConflictFinish(ctx, e, rest)
	case "apply-merged":
		return cmdGitApplyMerged(ctx, e, rest)
	case "cleanup-group":
		return cmdGitCleanupGroup(ctx, e, rest)
	default:
		return fmt.Errorf("unknown git subcommand %q", sub)
	}
}

func cmdGitPush(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git push")
	hubAlias := fs.String("hub", "", "Hub 别名")
	task := fs.String("task", "", "任务 ID")
	agentID := fs.String("agent", "", "身份 ID")
	dir := fs.String("dir", ".", "工作区目录")
	group := fs.String("group", "", "任务组 ID（默认从任务 ID 推导）")
	refFlag := fs.String("ref", "", "目标远端 ref（默认 refs/heads/maesgate/<group>/task/<task>）")
	v3Mode := fs.String("v3-mode", "task", "v3 推送模式（task|base|architect|wave-conflict|repair）")
	session := fs.String("session", "", "执行会话 ID")
	leaseEpoch := fs.Int64("lease-epoch", 0, "租约纪元")
	repoID := fs.String("repo-id", "", "Managed Git 仓库 ID（默认任务组 ID）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	taskID := strings.TrimSpace(*task)
	resolvedGroup := strings.TrimSpace(*group)
	if resolvedGroup == "" && taskID != "" {
		resolvedGroup = groupFromTaskID(taskID)
	}
	if resolvedGroup == "" && strings.TrimSpace(*repoID) == "" {
		return fmt.Errorf("unable to derive group; pass --group or --repo-id")
	}
	id := strings.TrimSpace(*repoID)
	if id == "" {
		id = resolvedGroup
	}
	if err := mgit.ValidateRepoID(id); err != nil {
		return err
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	managedURL := strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(id) + ".git"
	remoteRef := strings.TrimSpace(*refFlag)
	localRef := "HEAD"
	if remoteRef == "" {
		if taskID == "" {
			return fmt.Errorf("--task or --ref is required")
		}
		remoteRef = "refs/heads/maesgate/" + resolvedGroup + "/task/" + taskID
	} else if !strings.HasPrefix(remoteRef, "refs/") {
		remoteRef = "refs/heads/" + remoteRef
	}
	headers := agentcli.PushHeaders{
		V3Mode:       strings.TrimSpace(*v3Mode),
		GroupID:      resolvedGroup,
		TaskID:       taskID,
		CredentialID: target.Credential.NodeID,
		SessionID:    strings.TrimSpace(*session),
		LeaseEpoch:   *leaseEpoch,
	}
	if err := agentcli.PushExplicitRefWithHeaders(ctx, strings.TrimSpace(*dir), managedURL, target.Credential.Token, localRef, remoteRef, headers); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": target.Hub.Alias, "group": resolvedGroup, "task": taskID, "ref": remoteRef, "remote_url": managedURL})
}

func groupFromTaskID(taskID string) string {
	idx := strings.LastIndex(taskID, "-T")
	if idx <= 0 {
		return ""
	}
	for _, char := range taskID[idx+2:] {
		if char < '0' || char > '9' {
			return ""
		}
	}
	if idx+2 >= len(taskID) {
		return ""
	}
	return taskID[:idx]
}

func readJSONFile(path string) (any, error) {
	raw, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("parse %q: %w", path, err)
	}
	return decoded, nil
}
