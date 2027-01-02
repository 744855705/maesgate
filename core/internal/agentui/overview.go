package agentui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

const hubExecutorRequestTimeout = 3 * time.Second

type hostInfoView struct {
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Version  string `json:"version"`
	StateDir string `json:"state_dir"`
}

type overviewPayload struct {
	OK            bool               `json:"ok"`
	HostInfo      hostInfoView       `json:"host_info"`
	DefaultHub    string             `json:"default_hub"`
	Hubs          []hubView          `json:"hubs"`
	Agents        []agentView        `json:"agents"`
	HubExecutors  []hubExecutorGroup `json:"hub_executors"`
	OnlineClients []onlineClientView `json:"online_clients"`
}

type onlineClientView struct {
	ID             string              `json:"id"`
	AgentID        string              `json:"agent_id"`
	DisplayName    string              `json:"display_name"`
	Host           string              `json:"host"`
	Role           string              `json:"role"`
	Profile        string              `json:"profile,omitempty"`
	Source         string              `json:"source"`
	HubAlias       string              `json:"hub_alias"`
	HubURL         string              `json:"hub_url"`
	NodeID         string              `json:"node_id,omitempty"`
	Hostname       string              `json:"hostname,omitempty"`
	IsLocalHost    bool                `json:"is_local_host"`
	Online         bool                `json:"online"`
	Authorized     bool                `json:"authorized"`
	AuthStatus     string              `json:"auth_status"`
	State          string              `json:"state"` // "online" | "pending_approval"
	ModelsCount    int                 `json:"models_count"`
	Models         []executorModelView `json:"models,omitempty"`
	ActiveTasks    int                 `json:"active_tasks"`
	LastSeenAt     string              `json:"last_seen_at,omitempty"`
	Connected      bool                `json:"connected"`
	CredentialPath string              `json:"credential_path,omitempty"`
	MCPCommand     string              `json:"mcp_command,omitempty"`
	ConnectCommand string              `json:"connect_command,omitempty"`
	CanWaitAuth    bool                `json:"can_wait_auth"`
	CanPair        bool                `json:"can_pair"`
	CanTest        bool                `json:"can_test"`
	CanUnbind      bool                `json:"can_unbind"`
	CanConnect     bool                `json:"can_connect"`
}

type hubView struct {
	agentcli.HubProfile
	IsDefault   bool            `json:"is_default"`
	OnlineCount int             `json:"online_count"`
	HubError    string          `json:"hub_error,omitempty"`
	Agents      []hubAgentState `json:"agents"`
}

type hubAgentState struct {
	AgentID     string `json:"agent_id"`
	Role        string `json:"role"`
	Source      string `json:"source,omitempty"`
	Authorized  bool   `json:"authorized"`
	CredentialE string `json:"credential_error,omitempty"`
}

type agentView struct {
	agentcli.AgentIdentity
	Source         string          `json:"source"`
	NodeID         string          `json:"node_id,omitempty"`
	ServerURL      string          `json:"server_url,omitempty"`
	CredentialPath string          `json:"credential_path,omitempty"`
	Authorized     bool            `json:"authorized"`
	Online         bool            `json:"online"`
	AuthStatus     string          `json:"auth_status,omitempty"`
	Hostname       string          `json:"hostname,omitempty"`
	IsLocalHost    bool            `json:"is_local_host"`
	ModelsCount    int             `json:"models_count"`
	ActiveTasks    int             `json:"active_tasks"`
	LastSeenAt     string          `json:"last_seen_at,omitempty"`
	Hubs           []agentHubState `json:"hubs"`
}

type agentHubState struct {
	HubID      string `json:"hub_id"`
	Alias      string `json:"alias"`
	Authorized bool   `json:"authorized"`
}

type hubExecutorGroup struct {
	HubID     string            `json:"hub_id"`
	Alias     string            `json:"alias"`
	URL       string            `json:"url"`
	Executors []hubExecutorView `json:"executors"`
	HubError  string            `json:"hub_error,omitempty"`
}

type hubExecutorView struct {
	ExecutorID  string              `json:"executor_id"`
	DisplayName string              `json:"display_name"`
	Kind        string              `json:"kind"`
	Profile     string              `json:"profile,omitempty"`
	Status      string              `json:"status"`
	AuthStatus  string              `json:"auth_status,omitempty"`
	NodeID      string              `json:"node_id,omitempty"`
	Hostname    string              `json:"hostname,omitempty"`
	ActiveTasks int                 `json:"active_tasks"`
	Models      []executorModelView `json:"models"`
	ModelsCount int                 `json:"models_count"`
	LastSeenAt  string              `json:"last_seen_at,omitempty"`
	IsLocalHost bool                `json:"is_local_host"`
}

type executorModelView struct {
	ID               string   `json:"id"`
	Provider         string   `json:"provider,omitempty"`
	DisplayName      string   `json:"display_name,omitempty"`
	ReasoningEfforts []string `json:"reasoning_efforts,omitempty"`
	DefaultEffort    string   `json:"default_effort,omitempty"`
	IsDefault        bool     `json:"is_default,omitempty"`
}

func (s *Server) hostInfo() hostInfoView {
	return hostInfoView{
		Hostname: hostname(),
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Version:  s.version,
		StateDir: s.store.StateDir(),
	}
}

func (s *Server) snapshotConnections() map[string]connectionView {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	out := make(map[string]connectionView, len(s.connections))
	for id, st := range s.connections {
		out[id] = st.viewLocked()
	}
	return out
}

func (s *Server) overview(ctx context.Context, includeExecutors bool) (overviewPayload, error) {
	hubs, err := s.store.ListHubs()
	if err != nil {
		return overviewPayload{}, err
	}
	agents, err := s.store.ListAgents()
	if err != nil {
		return overviewPayload{}, err
	}
	bridges, err := s.store.ListBridgeCredentials()
	if err != nil {
		return overviewPayload{}, err
	}
	defaultAlias := ""
	if def, err := s.store.DefaultHub(); err == nil && def != nil {
		defaultAlias = def.Alias
	} else if err != nil && !errors.Is(err, agentcli.ErrNoDefaultHub) && !errors.Is(err, agentcli.ErrHubNotFound) {
		return overviewPayload{}, err
	}

	conns := s.snapshotConnections()
	bridgeByID := make(map[string]agentcli.BridgeCredentialSummary, len(bridges))
	for _, b := range bridges {
		bridgeByID[b.AgentID] = b
	}

	hubViews := make([]hubView, 0, len(hubs))
	hubExecutorGroups := make([]hubExecutorGroup, 0, len(hubs))
	executorByKey := make(map[string]*hubExecutorView)
	var defaultHubProfile *agentcli.HubProfile
	for i := range hubs {
		hub := &hubs[i]
		if hub.Alias == defaultAlias || (defaultAlias == "" && i == 0) {
			defaultHubProfile = hub
		}
		view := hubView{HubProfile: *hub, IsDefault: hub.Alias == defaultAlias, Agents: []hubAgentState{}}
		for _, agent := range agents {
			state := hubAgentState{AgentID: agent.AgentID, Role: agent.Role, Source: "cli"}
			if _, err := s.store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
				state.Authorized = true
			} else if !errors.Is(err, agentcli.ErrCredentialNotFound) {
				state.CredentialE = err.Error()
			}
			view.Agents = append(view.Agents, state)
		}
		hubNorm := normalizeServerURL(hub.URL)
		for _, bridge := range bridges {
			if hubNorm == "" || normalizeServerURL(bridge.ServerURL) != hubNorm {
				continue
			}
			view.Agents = append(view.Agents, hubAgentState{
				AgentID: bridge.AgentID, Role: bridge.Role, Source: "bridge", Authorized: bridge.HasToken,
			})
		}
		if includeExecutors {
			group := hubExecutorGroup{HubID: hub.HubID, Alias: hub.Alias, URL: hub.URL, Executors: []hubExecutorView{}}
			executors, hubErr := s.fetchHubExecutors(ctx, hub, executorByKey)
			if hubErr != nil {
				// Not having an approved credential yet is the normal pending state, not a connection error.
				if !strings.Contains(hubErr.Error(), "no authorized local credential") {
					group.HubError = hubErr.Error()
					view.HubError = hubErr.Error()
				}
			} else {
				group.Executors = executors
				for _, ex := range executors {
					if ex.Status == "online" {
						view.OnlineCount++
					}
				}
			}
			hubExecutorGroups = append(hubExecutorGroups, group)
		}
		hubViews = append(hubViews, view)
	}

	// Build local live clients FIRST: every client connected to local maesgate-agent
	// is visible immediately regardless of whether a Hub is bound or authorized.
	agentViews := make([]agentView, 0, len(agents)+len(bridges))
	localHost := hostname()
	onlineClients := make([]onlineClientView, 0, len(agents)+len(bridges))
	seenClientKeys := make(map[string]bool)

	activeLocal := s.listActiveLocalClients()
	for _, lc := range activeLocal {
		hubAlias := lc.HubAlias
		hubURL := lc.HubURL
		if hubAlias == "" && defaultHubProfile != nil {
			hubAlias = defaultHubProfile.Alias
			hubURL = defaultHubProfile.URL
		}
		state := "unbound"
		authorized := false
		authStatus := "unbound"
		switch lc.HubStatus {
		case "authorized":
			state = "online"
			authorized = true
			authStatus = "authorized"
		case "pending_approval":
			state = "pending_approval"
			authStatus = "pending"
		default:
			if defaultHubProfile != nil {
				state = "pending_approval"
				authStatus = "pending"
			}
		}
		credPath := ""
		if defaultHubProfile != nil && authorized {
			if p, pErr := s.store.CredentialPath(defaultHubProfile.HubID, lc.ClientID); pErr == nil {
				credPath = p
			}
		}
		key := hubAlias + ":" + lc.ClientID
		seenClientKeys[key] = true
		seenClientKeys[lc.ClientID] = true
		activeTasks := 0
		if ex := findExecutor(executorByKey, lc.ClientID, lc.NodeID); ex != nil {
			activeTasks = ex.ActiveTasks
		}
		onlineClients = append(onlineClients, onlineClientView{
			ID:             lc.ClientID,
			AgentID:        lc.ClientID,
			DisplayName:    firstNonEmptyStr(lc.DisplayName, hostDisplayName(lc.Host, lc.Profile)),
			Host:           lc.Host,
			Role:           lc.Role,
			Profile:        lc.Profile,
			Source:         "local_client",
			HubAlias:       hubAlias,
			HubURL:         hubURL,
			NodeID:         lc.NodeID,
			Hostname:       localHost,
			IsLocalHost:    true,
			Online:         true,
			Authorized:     authorized,
			AuthStatus:     authStatus,
			State:          state,
			ModelsCount:    len(lc.Models),
			Models:         lc.Models,
			ActiveTasks:    activeTasks,
			LastSeenAt:     lc.LastSeenAt.UTC().Format(time.RFC3339),
			Connected:      true,
			CredentialPath: credPath,
			MCPCommand:     "maesgate-agent mcp --host " + lc.Host + " --role " + lc.Role,
			CanWaitAuth:    hubAlias != "" && !authorized,
			CanPair:        hubAlias != "" && !authorized,
			CanTest:        hubAlias != "" && authorized,
			CanUnbind:      hubAlias != "" && authorized,
		})
	}

	for _, agent := range agents {
		view := agentView{AgentIdentity: agent, Source: "cli", Hubs: []agentHubState{}, Hostname: localHost, IsLocalHost: true}
		lookupKeys := []string{agent.AgentID}
		for _, hub := range hubs {
			state := agentHubState{HubID: hub.HubID, Alias: hub.Alias}
			credential, credErr := s.store.LoadCredential(hub.HubID, agent.AgentID)
			if credErr == nil {
				state.Authorized = true
				view.Authorized = true
				if nodeID := strings.TrimSpace(credential.NodeID); nodeID != "" {
					view.NodeID = nodeID
					lookupKeys = append(lookupKeys, nodeID)
				}
			}
			view.Hubs = append(view.Hubs, state)
		}
		applyExecutorOverlay(&view, findExecutor(executorByKey, lookupKeys...))
		conn, hasConn := conns[agent.AgentID]
		if hasConn && conn.Status == "running" {
			view.Online = true
			view.AuthStatus = "active"
			if conn.NodeID != "" {
				view.NodeID = conn.NodeID
			}
			if conn.LastHeartbeatAt != "" {
				view.LastSeenAt = conn.LastHeartbeatAt
			}
		}

		// Architect identities (e.g. Antigravity, Claude Code, DSH architect) are never
		// listed in /api/v1/executors. Before a Hub is bound, show them in online_clients
		// with state="unbound" using the exact same local-first lifecycle as executors;
		// once a Hub is bound, refresh their live status via POST /api/v1/nodes/hello so:
		//   1) Unauthorized architects immediately appear in Hub Console for one-click approval;
		//   2) Authorized architects immediately reflect Online=true.
		if agent.Role == agentcli.RoleArchitect && defaultHubProfile == nil && !seenClientKeys[agent.AgentID] {
			seenClientKeys[agent.AgentID] = true
			view.Online = true
			view.AuthStatus = "unbound"
			onlineClients = append(onlineClients, onlineClientView{
				ID:          agent.AgentID,
				AgentID:     agent.AgentID,
				DisplayName: hostDisplayName(agent.Host, ""),
				Host:        agent.Host,
				Role:        agent.Role,
				Source:      "architect",
				Hostname:    localHost,
				IsLocalHost: true,
				Online:      true,
				Authorized:  false,
				AuthStatus:  "unbound",
				State:       "unbound",
				MCPCommand:  "maesgate-agent mcp --host " + agent.Host + " --role " + agent.Role,
			})
		}
		if includeExecutors && agent.Role == agentcli.RoleArchitect && defaultHubProfile != nil && !seenClientKeys[agent.AgentID] {
			hubAuth := false
			credPath := ""
			if _, cErr := s.store.LoadCredential(defaultHubProfile.HubID, agent.AgentID); cErr == nil {
				hubAuth = true
				if p, pErr := s.store.CredentialPath(defaultHubProfile.HubID, agent.AgentID); pErr == nil {
					credPath = p
				}
			}
			hello := s.pingAgentHello(ctx, defaultHubProfile, agent)
			if hello.NodeID != "" {
				view.NodeID = hello.NodeID
			}
			if hello.Error == "" {
				if hubAuth || strings.EqualFold(hello.Status, "active") {
					view.Online = true
					view.AuthStatus = "active"
					view.LastSeenAt = time.Now().UTC().Format(time.RFC3339)
				} else {
					view.AuthStatus = "pending"
				}
			} else if hubAuth && !view.Online {
				view.AuthStatus = "offline"
			} else if !hubAuth {
				view.AuthStatus = "pending"
			}

			state := "pending_approval"
			if view.Online {
				state = "online"
				for i := range hubViews {
					if hubViews[i].Alias == defaultHubProfile.Alias {
						hubViews[i].OnlineCount++
					}
				}
			}
			// Show architect in OnlineClients whenever online OR awaiting one-click approval on the bound Hub.
			if (view.Online || !hubAuth) && !seenClientKeys[agent.AgentID] {
				key := defaultHubProfile.Alias + ":" + agent.AgentID
				seenClientKeys[key] = true
				onlineClients = append(onlineClients, onlineClientView{
					ID:             agent.AgentID,
					AgentID:        agent.AgentID,
					DisplayName:    hostDisplayName(agent.Host, ""),
					Host:           agent.Host,
					Role:           agent.Role,
					Source:         "architect",
					HubAlias:       defaultHubProfile.Alias,
					HubURL:         defaultHubProfile.URL,
					NodeID:         view.NodeID,
					Hostname:       localHost,
					IsLocalHost:    true,
					Online:         view.Online,
					Authorized:     hubAuth,
					AuthStatus:     firstNonEmptyStr(view.AuthStatus, "pending"),
					State:          state,
					LastSeenAt:     view.LastSeenAt,
					Connected:      hasConn && conn.Status == "running",
					CredentialPath: credPath,
					MCPCommand:     "maesgate-agent mcp --host " + agent.Host + " --role " + agent.Role,
					ConnectCommand: "maesgate-agent connect --hub " + defaultHubProfile.Alias + " --agent " + agent.AgentID,
					CanWaitAuth:    !hubAuth,
					CanPair:        !hubAuth,
					CanTest:        hubAuth,
					CanUnbind:      hubAuth,
					CanConnect:     hubAuth,
				})
			}
		}

		agentViews = append(agentViews, view)
	}

	for _, bridge := range bridges {
		view := agentView{
			AgentIdentity: agentcli.AgentIdentity{
				AgentID:    bridge.AgentID,
				Host:       bridgeHostApp(bridge.AgentID),
				Role:       bridge.Role,
				UpdatedAt:  bridge.UpdatedAt,
				Workspaces: []string{},
			},
			Source:         "bridge",
			NodeID:         bridge.NodeID,
			ServerURL:      bridge.ServerURL,
			CredentialPath: bridge.FilePath,
			Authorized:     bridge.HasToken,
			Hubs:           []agentHubState{},
		}
		bridgeNorm := normalizeServerURL(bridge.ServerURL)
		for _, hub := range hubs {
			matched := bridgeNorm != "" && bridgeNorm == normalizeServerURL(hub.URL)
			view.Hubs = append(view.Hubs, agentHubState{
				HubID: hub.HubID, Alias: hub.Alias, Authorized: matched && bridge.HasToken,
			})
		}
		applyExecutorOverlay(&view, findExecutor(executorByKey, bridge.AgentID, bridge.NodeID))
		agentViews = append(agentViews, view)
	}

	// Add every genuinely online (or pending_approval) executor from bound Hub(s).
	// Each running DSH profile (e.g. dsh-web, dsh-desktop) gets its own distinct card.
	for _, group := range hubExecutorGroups {
		for _, ex := range group.Executors {
			isOnline := ex.Status == "online"
			isPending := strings.EqualFold(ex.AuthStatus, "pending")
			if !isOnline && !isPending {
				continue
			}
			key := group.Alias + ":" + ex.ExecutorID
			if seenClientKeys[key] || seenClientKeys[ex.ExecutorID] {
				continue
			}
			seenClientKeys[key] = true
			bridge, hasBridge := bridgeByID[ex.ExecutorID]
			hostApp := strings.ToLower(strings.TrimSpace(ex.Kind))
			if hostApp == "" {
				hostApp = bridgeHostApp(ex.ExecutorID)
			}
			displayName := strings.TrimSpace(ex.DisplayName)
			if displayName == "" {
				displayName = hostDisplayName(hostApp, ex.Profile)
			}
			state := "online"
			if !isOnline && isPending {
				state = "pending_approval"
			}
			authorized := !isPending && (strings.EqualFold(ex.AuthStatus, "active") || hasBridge && bridge.HasToken || isOnline)
			credPath := ""
			if hasBridge {
				credPath = bridge.FilePath
			}
			conn, hasConn := conns[ex.ExecutorID]
			onlineClients = append(onlineClients, onlineClientView{
				ID:             ex.ExecutorID,
				AgentID:        ex.ExecutorID,
				DisplayName:    displayName,
				Host:           hostApp,
				Role:           agentcli.RoleExecutor,
				Profile:        ex.Profile,
				Source:         "hub_executor",
				HubAlias:       group.Alias,
				HubURL:         group.URL,
				NodeID:         ex.NodeID,
				Hostname:       ex.Hostname,
				IsLocalHost:    ex.IsLocalHost || hasBridge,
				Online:         isOnline,
				Authorized:     authorized,
				AuthStatus:     firstNonEmptyStr(ex.AuthStatus, "active"),
				State:          state,
				ModelsCount:    ex.ModelsCount,
				Models:         ex.Models,
				ActiveTasks:    ex.ActiveTasks,
				LastSeenAt:     ex.LastSeenAt,
				Connected:      hasConn && conn.Status == "running",
				CredentialPath: credPath,
				MCPCommand:     "maesgate-agent mcp --hub " + group.Alias + " --agent " + ex.ExecutorID,
				CanTest:        hasBridge && bridge.HasToken,
				CanUnbind:      hasBridge && bridge.HasToken,
			})
		}
	}

	sort.Slice(onlineClients, func(i, j int) bool {
		if onlineClients[i].IsLocalHost != onlineClients[j].IsLocalHost {
			return onlineClients[i].IsLocalHost
		}
		if onlineClients[i].Role != onlineClients[j].Role {
			return onlineClients[i].Role == agentcli.RoleArchitect
		}
		return onlineClients[i].ID < onlineClients[j].ID
	})

	return overviewPayload{
		OK:            true,
		HostInfo:      s.hostInfo(),
		DefaultHub:    defaultAlias,
		Hubs:          hubViews,
		Agents:        agentViews,
		HubExecutors:  hubExecutorGroups,
		OnlineClients: onlineClients,
	}, nil
}

func hostDisplayName(host, profile string) string {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "antigravity":
		return "Antigravity"
	case "dsh":
		if strings.TrimSpace(profile) != "" {
			return "DeepSeek Harness (" + strings.TrimSpace(profile) + ")"
		}
		return "DeepSeek Harness (DSH)"
	case "codex":
		return "Codex"
	case "opencode":
		return "OpenCode"
	case "claude-code":
		return "Claude Code"
	default:
		if strings.TrimSpace(host) != "" {
			return host
		}
		return "MaesGate Client"
	}
}

func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func (s *Server) fetchHubExecutors(ctx context.Context, hub *agentcli.HubProfile, executorByKey map[string]*hubExecutorView) ([]hubExecutorView, error) {
	credential, err := s.pickHubCredential(hub)
	if err != nil {
		return nil, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, hubExecutorRequestTimeout)
	defer cancel()
	payload, err := s.requestHubJSON(requestCtx, hub, credential.Token, http.MethodGet, "/api/v1/executors", nil)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload["executors"])
	if err != nil {
		return nil, err
	}
	var executors []hubExecutorView
	if err := json.Unmarshal(raw, &executors); err != nil {
		return nil, err
	}
	if executors == nil {
		executors = []hubExecutorView{}
	}
	localHost := hostname()
	for i := range executors {
		if executors[i].Models == nil {
			executors[i].Models = []executorModelView{}
		}
		executors[i].ModelsCount = len(executors[i].Models)
		executors[i].IsLocalHost = executors[i].Hostname != "" && strings.EqualFold(executors[i].Hostname, localHost)
		snapshot := executors[i]
		if snapshot.ExecutorID != "" {
			if _, exists := executorByKey[snapshot.ExecutorID]; !exists {
				executorByKey[snapshot.ExecutorID] = &snapshot
			}
		}
		if snapshot.NodeID != "" {
			if _, exists := executorByKey[snapshot.NodeID]; !exists {
				executorByKey[snapshot.NodeID] = &snapshot
			}
		}
	}
	return executors, nil
}

func findExecutor(index map[string]*hubExecutorView, keys ...string) *hubExecutorView {
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if executor, ok := index[key]; ok {
			return executor
		}
	}
	return nil
}

func applyExecutorOverlay(view *agentView, executor *hubExecutorView) {
	if view == nil || executor == nil {
		return
	}
	view.Online = executor.Status == "online"
	view.AuthStatus = executor.AuthStatus
	view.Hostname = executor.Hostname
	view.IsLocalHost = executor.IsLocalHost
	view.ModelsCount = executor.ModelsCount
	view.ActiveTasks = executor.ActiveTasks
	view.LastSeenAt = executor.LastSeenAt
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	payload, err := s.overview(r.Context(), true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "overview_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleListHubs(w http.ResponseWriter, r *http.Request) {
	payload, err := s.overview(r.Context(), false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_hubs_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"default_hub": payload.DefaultHub, "hubs": payload.Hubs})
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	payload, err := s.overview(r.Context(), false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_agents_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": payload.Agents})
}
