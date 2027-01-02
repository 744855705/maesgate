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
	HubID          string              `json:"hub_id,omitempty"`
	HubAlias       string              `json:"hub_alias"`
	HubURL         string              `json:"hub_url"`
	HubError       string              `json:"hub_error,omitempty"`
	NodeID         string              `json:"node_id,omitempty"`
	Hostname       string              `json:"hostname,omitempty"`
	IsLocalHost    bool                `json:"is_local_host"`
	Online         bool                `json:"online"`
	Authorized     bool                `json:"authorized"`
	AuthStatus     string              `json:"auth_status"`
	State          string              `json:"state"` // "unbound" | "pending_approval" | "online"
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
	IsDefault       bool            `json:"is_default"`
	OnlineCount     int             `json:"online_count"`
	AuthorizedCount int             `json:"authorized_count"`
	PendingCount    int             `json:"pending_count"`
	HubError        string          `json:"hub_error,omitempty"`
	Agents          []hubAgentState `json:"agents"`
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
	for key, st := range s.connections {
		out[key] = st.viewLocked()
	}
	return out
}

func findConnection(conns map[string]connectionView, hubAlias, agentID string) (connectionView, bool) {
	if hubAlias != "" {
		if c, ok := conns[connKey(hubAlias, agentID)]; ok {
			return c, true
		}
	}
	for _, c := range conns {
		if c.AgentID == agentID && (hubAlias == "" || c.Hub == hubAlias) {
			return c, true
		}
	}
	return connectionView{}, false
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
	executorsByHub := make(map[string]map[string]*hubExecutorView, len(hubs))
	hubIndexByID := make(map[string]int, len(hubs))

	for i := range hubs {
		hub := &hubs[i]
		hubIndexByID[hub.HubID] = i
		perHubIndex := make(map[string]*hubExecutorView)
		executorsByHub[hub.HubID] = perHubIndex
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
			executors, hubErr := s.fetchHubExecutors(ctx, hub, executorByKey, perHubIndex)
			if hubErr != nil {
				// Not having an approved credential yet is the normal pending state, not a connection error.
				if !strings.Contains(hubErr.Error(), "no authorized local credential") {
					group.HubError = hubErr.Error()
					view.HubError = hubErr.Error()
				}
			} else {
				group.Executors = executors
			}
			hubExecutorGroups = append(hubExecutorGroups, group)
		}
		hubViews = append(hubViews, view)
	}

	agentViews := make([]agentView, 0, len(agents)+len(bridges))
	localHost := hostname()
	onlineClients := make([]onlineClientView, 0, len(agents)+len(bridges))
	seenByHub := make(map[string]bool) // key: hubID + ":" + clientID (or ":" + clientID when unbound)

	activeLocal := s.listActiveLocalClients()
	localClientIDs := make(map[string]bool, len(activeLocal))
	for _, lc := range activeLocal {
		localClientIDs[lc.ClientID] = true
	}

	// 1. Local live clients (executors & MCP-online architects connected to local maesgate-agent).
	// Before any Hub is bound, emit unbound cards; once Hubs are bound, emit one status card per
	// bound Hub so every Hub Tab independently reflects that client's authorization & online state.
	if len(hubs) == 0 {
		for _, lc := range activeLocal {
			seenByHub[":"+lc.ClientID] = true
			onlineClients = append(onlineClients, onlineClientView{
				ID:          lc.ClientID,
				AgentID:     lc.ClientID,
				DisplayName: firstNonEmptyStr(lc.DisplayName, hostDisplayName(lc.Host, lc.Profile)),
				Host:        lc.Host,
				Role:        lc.Role,
				Profile:     lc.Profile,
				Source:      "local_client",
				Hostname:    localHost,
				IsLocalHost: true,
				Online:      true,
				Authorized:  false,
				AuthStatus:  "unbound",
				State:       "unbound",
				ModelsCount: len(lc.Models),
				Models:      lc.Models,
				LastSeenAt:  lc.LastSeenAt.UTC().Format(time.RFC3339),
				Connected:   true,
				MCPCommand:  "maesgate-agent mcp --host " + lc.Host + " --role " + lc.Role,
			})
		}
	} else {
		for i := range hubs {
			hub := &hubs[i]
			perHubExec := executorsByHub[hub.HubID]
			for _, lc := range activeLocal {
				link, hasLink := lc.Hubs[hub.HubID]
				state := "pending_approval"
				authorized := false
				authStatus := "pending"
				nodeID := ""
				hubErr := ""
				if hasLink {
					nodeID = link.NodeID
					hubErr = link.HubError
					if link.HubStatus == "authorized" {
						state = "online"
						authorized = true
						authStatus = "authorized"
					}
				} else if cred, cErr := s.store.LoadCredential(hub.HubID, lc.ClientID); cErr == nil && cred != nil && strings.TrimSpace(cred.Token) != "" {
					state = "online"
					authorized = true
					authStatus = "authorized"
					nodeID = cred.NodeID
				}
				credPath := ""
				if authorized {
					if p, pErr := s.store.CredentialPath(hub.HubID, lc.ClientID); pErr == nil {
						credPath = p
					}
				}
				activeTasks := 0
				if ex := findExecutor(perHubExec, nodeID, lc.ClientID); ex != nil {
					activeTasks = ex.ActiveTasks
				}
				seenByHub[hub.HubID+":"+lc.ClientID] = true
				if nodeID != "" {
					seenByHub[hub.HubID+":"+nodeID] = true
				}
				onlineClients = append(onlineClients, onlineClientView{
					ID:             lc.ClientID,
					AgentID:        lc.ClientID,
					DisplayName:    firstNonEmptyStr(lc.DisplayName, hostDisplayName(lc.Host, lc.Profile)),
					Host:           lc.Host,
					Role:           lc.Role,
					Profile:        lc.Profile,
					Source:         "local_client",
					HubID:          hub.HubID,
					HubAlias:       hub.Alias,
					HubURL:         hub.URL,
					HubError:       hubErr,
					NodeID:         nodeID,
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
					CanWaitAuth:    !authorized,
					CanPair:        !authorized,
					CanTest:        authorized,
					CanUnbind:      authorized,
				})
			}
		}
	}

	// 2. Registered CLI identities (including architects not currently connected via /local/v1).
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
		if conn, hasConn := findConnection(conns, "", agent.AgentID); hasConn && conn.Status == "running" {
			view.Online = true
			view.AuthStatus = "active"
			if conn.NodeID != "" {
				view.NodeID = conn.NodeID
			}
			if conn.LastHeartbeatAt != "" {
				view.LastSeenAt = conn.LastHeartbeatAt
			}
		}

		if agent.Role == agentcli.RoleArchitect && len(hubs) == 0 && !localClientIDs[agent.AgentID] && !seenByHub[":"+agent.AgentID] {
			seenByHub[":"+agent.AgentID] = true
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

		if includeExecutors && agent.Role == agentcli.RoleArchitect && len(hubs) > 0 && !localClientIDs[agent.AgentID] {
			for i := range hubs {
				hub := &hubs[i]
				if seenByHub[hub.HubID+":"+agent.AgentID] {
					continue
				}
				hubAuth := false
				credPath := ""
				nodeID := ""
				if cred, cErr := s.store.LoadCredential(hub.HubID, agent.AgentID); cErr == nil && cred != nil {
					hubAuth = true
					nodeID = strings.TrimSpace(cred.NodeID)
					if p, pErr := s.store.CredentialPath(hub.HubID, agent.AgentID); pErr == nil {
						credPath = p
					}
				}
				conn, hasConn := findConnection(conns, hub.Alias, agent.AgentID)
				hubOnline := hasConn && conn.Status == "running"
				authStatus := ""
				lastSeen := ""
				if hasConn && conn.LastHeartbeatAt != "" {
					lastSeen = conn.LastHeartbeatAt
				}
				if hasConn && conn.NodeID != "" && nodeID == "" {
					nodeID = conn.NodeID
				}
				hello := s.pingAgentHello(ctx, hub, agent)
				if hello.NodeID != "" {
					nodeID = hello.NodeID
					if view.NodeID == "" {
						view.NodeID = hello.NodeID
					}
				}
				hubErr := ""
				if hello.Error == "" {
					if hubAuth || strings.EqualFold(hello.Status, "active") {
						hubOnline = true
						authStatus = "active"
						lastSeen = time.Now().UTC().Format(time.RFC3339)
						view.Online = true
						view.AuthStatus = "active"
						view.LastSeenAt = lastSeen
					} else {
						authStatus = "pending"
					}
				} else if hubAuth && !hubOnline {
					authStatus = "offline"
					hubErr = hello.Error
				} else if !hubAuth {
					authStatus = "pending"
					hubErr = hello.Error
				}

				state := "pending_approval"
				if hubOnline {
					state = "online"
				}
				if hubOnline || !hubAuth {
					seenByHub[hub.HubID+":"+agent.AgentID] = true
					if nodeID != "" {
						seenByHub[hub.HubID+":"+nodeID] = true
					}
					onlineClients = append(onlineClients, onlineClientView{
						ID:             agent.AgentID,
						AgentID:        agent.AgentID,
						DisplayName:    hostDisplayName(agent.Host, ""),
						Host:           agent.Host,
						Role:           agent.Role,
						Source:         "architect",
						HubID:          hub.HubID,
						HubAlias:       hub.Alias,
						HubURL:         hub.URL,
						HubError:       hubErr,
						NodeID:         nodeID,
						Hostname:       localHost,
						IsLocalHost:    true,
						Online:         hubOnline,
						Authorized:     hubAuth,
						AuthStatus:     firstNonEmptyStr(authStatus, "pending"),
						State:          state,
						LastSeenAt:     lastSeen,
						Connected:      hasConn && conn.Status == "running",
						CredentialPath: credPath,
						MCPCommand:     "maesgate-agent mcp --host " + agent.Host + " --role " + agent.Role,
						ConnectCommand: "maesgate-agent connect --hub " + hub.Alias + " --agent " + agent.AgentID,
						CanWaitAuth:    !hubAuth,
						CanPair:        !hubAuth,
						CanTest:        hubAuth,
						CanUnbind:      hubAuth,
						CanConnect:     hubAuth,
					})
				}
			}
		}

		agentViews = append(agentViews, view)
	}

	// 3. Legacy bridge credential files (for compatibility with direct-mode bridges).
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

	// 4. Hub-reported online/pending executors (e.g. remote executors in the cluster or
	// direct-mode executors not connected via this machine's local gateway).
	for _, group := range hubExecutorGroups {
		for _, ex := range group.Executors {
			isOnline := ex.Status == "online"
			isPending := strings.EqualFold(ex.AuthStatus, "pending")
			if !isOnline && !isPending {
				continue
			}
			key := group.HubID + ":" + ex.ExecutorID
			nodeKey := ""
			if strings.TrimSpace(ex.NodeID) != "" {
				nodeKey = group.HubID + ":" + strings.TrimSpace(ex.NodeID)
			}
			if seenByHub[key] || (nodeKey != "" && seenByHub[nodeKey]) {
				continue
			}
			seenByHub[key] = true
			if nodeKey != "" {
				seenByHub[nodeKey] = true
			}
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
			authorized := !isPending && (strings.EqualFold(ex.AuthStatus, "active") || strings.EqualFold(ex.AuthStatus, "authorized") || (hasBridge && bridge.HasToken) || isOnline)
			credPath := ""
			if hasBridge {
				credPath = bridge.FilePath
			}
			conn, hasConn := findConnection(conns, group.Alias, ex.ExecutorID)
			onlineClients = append(onlineClients, onlineClientView{
				ID:             ex.ExecutorID,
				AgentID:        ex.ExecutorID,
				DisplayName:    displayName,
				Host:           hostApp,
				Role:           agentcli.RoleExecutor,
				Profile:        ex.Profile,
				Source:         "hub_executor",
				HubID:          group.HubID,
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

	// Tally per-Hub authorized/online/pending counts directly from onlineClients so
	// every Hub Tab badge matches its card list 1-for-1.
	for _, c := range onlineClients {
		idx, ok := hubIndexByID[c.HubID]
		if !ok {
			continue
		}
		if c.Authorized && c.State == "online" {
			hubViews[idx].AuthorizedCount++
			hubViews[idx].OnlineCount++
		} else if c.State == "pending_approval" {
			hubViews[idx].PendingCount++
		}
	}

	sort.Slice(onlineClients, func(i, j int) bool {
		if onlineClients[i].HubAlias != onlineClients[j].HubAlias {
			return onlineClients[i].HubAlias < onlineClients[j].HubAlias
		}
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

func (s *Server) fetchHubExecutors(ctx context.Context, hub *agentcli.HubProfile, globalIndex, hubIndex map[string]*hubExecutorView) ([]hubExecutorView, error) {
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
			if hubIndex != nil {
				if _, exists := hubIndex[snapshot.ExecutorID]; !exists {
					hubIndex[snapshot.ExecutorID] = &snapshot
				}
			}
			if globalIndex != nil {
				if _, exists := globalIndex[snapshot.ExecutorID]; !exists {
					globalIndex[snapshot.ExecutorID] = &snapshot
				}
			}
		}
		if snapshot.NodeID != "" {
			if hubIndex != nil {
				if _, exists := hubIndex[snapshot.NodeID]; !exists {
					hubIndex[snapshot.NodeID] = &snapshot
				}
			}
			if globalIndex != nil {
				if _, exists := globalIndex[snapshot.NodeID]; !exists {
					globalIndex[snapshot.NodeID] = &snapshot
				}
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
