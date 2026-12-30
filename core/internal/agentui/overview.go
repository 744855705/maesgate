package agentui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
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
	OK           bool               `json:"ok"`
	HostInfo     hostInfoView       `json:"host_info"`
	DefaultHub   string             `json:"default_hub"`
	Hubs         []hubView          `json:"hubs"`
	Agents       []agentView        `json:"agents"`
	HubExecutors []hubExecutorGroup `json:"hub_executors"`
}

type hubView struct {
	agentcli.HubProfile
	IsDefault bool            `json:"is_default"`
	Agents    []hubAgentState `json:"agents"`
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
	hubViews := make([]hubView, 0, len(hubs))
	hubExecutorGroups := make([]hubExecutorGroup, 0, len(hubs))
	executorByKey := make(map[string]*hubExecutorView)
	for i := range hubs {
		hub := &hubs[i]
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
		hubViews = append(hubViews, view)
		if !includeExecutors {
			continue
		}
		group := hubExecutorGroup{HubID: hub.HubID, Alias: hub.Alias, URL: hub.URL, Executors: []hubExecutorView{}}
		executors, hubErr := s.fetchHubExecutors(ctx, hub, executorByKey)
		if hubErr != nil {
			group.HubError = hubErr.Error()
		} else {
			group.Executors = executors
		}
		hubExecutorGroups = append(hubExecutorGroups, group)
	}
	agentViews := make([]agentView, 0, len(agents)+len(bridges))
	for _, agent := range agents {
		view := agentView{AgentIdentity: agent, Source: "cli", Hubs: []agentHubState{}}
		lookupKeys := []string{agent.AgentID}
		for _, hub := range hubs {
			state := agentHubState{HubID: hub.HubID, Alias: hub.Alias}
			credential, credErr := s.store.LoadCredential(hub.HubID, agent.AgentID)
			if credErr == nil {
				state.Authorized = true
				view.Authorized = true
				if nodeID := strings.TrimSpace(credential.NodeID); nodeID != "" {
					lookupKeys = append(lookupKeys, nodeID)
				}
			}
			view.Hubs = append(view.Hubs, state)
		}
		applyExecutorOverlay(&view, findExecutor(executorByKey, lookupKeys...))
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
	return overviewPayload{
		OK:           true,
		HostInfo:     s.hostInfo(),
		DefaultHub:   defaultAlias,
		Hubs:         hubViews,
		Agents:       agentViews,
		HubExecutors: hubExecutorGroups,
	}, nil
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
