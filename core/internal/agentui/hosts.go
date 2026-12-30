package agentui

import (
	"net/http"
	"os"
	"strings"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

type hostCredentialView struct {
	HubID          string `json:"hub_id"`
	Alias          string `json:"alias"`
	Authorized     bool   `json:"authorized"`
	CredentialPath string `json:"credential_path,omitempty"`
}

type hostView struct {
	AgentID               string               `json:"agent_id"`
	Host                  string               `json:"host"`
	Role                  string               `json:"role"`
	HostConfigDir         string               `json:"host_config_dir,omitempty"`
	Workspaces            []string             `json:"workspaces"`
	RegisteredAt          string               `json:"registered_at,omitempty"`
	UpdatedAt             string               `json:"updated_at,omitempty"`
	HostDeclarationPath   string               `json:"host_declaration_path,omitempty"`
	HostDeclarationExists bool                 `json:"host_declaration_exists"`
	Credentials           []hostCredentialView `json:"credentials"`
	Authorized            bool                 `json:"authorized"`
	MCPCommand            string               `json:"mcp_command"`
	ConnectCommand        string               `json:"connect_command"`
	MCPConfig             map[string]any       `json:"mcp_config"`
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	hubs, err := s.store.ListHubs()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_hubs_failed", err.Error())
		return
	}
	agents, err := s.store.ListAgents()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_hubs_failed", err.Error())
		return
	}
	bridges, err := s.store.ListBridgeCredentials()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_hubs_failed", err.Error())
		return
	}
	defaultAlias := ""
	if def, err := s.store.DefaultHub(); err == nil && def != nil {
		defaultAlias = def.Alias
	}
	commandAlias := defaultAlias
	if commandAlias == "" && len(hubs) > 0 {
		commandAlias = hubs[0].Alias
	}
	if commandAlias == "" {
		commandAlias = "<hub-alias>"
	}
	hosts := make([]hostView, 0, len(agents))
	for _, agent := range agents {
		credentials := make([]hostCredentialView, 0, len(hubs))
		authorized := false
		for _, hub := range hubs {
			state := hostCredentialView{HubID: hub.HubID, Alias: hub.Alias}
			if credential, credErr := s.store.LoadCredential(hub.HubID, agent.AgentID); credErr == nil {
				state.Authorized = strings.TrimSpace(credential.Token) != ""
				authorized = authorized || state.Authorized
			}
			if path, pathErr := s.store.CredentialPath(hub.HubID, agent.AgentID); pathErr == nil {
				state.CredentialPath = path
			}
			credentials = append(credentials, state)
		}
		declarationPath := ""
		declarationExists := false
		if strings.TrimSpace(agent.HostConfigDir) != "" {
			declarationPath = agentcli.HostDeclarationPath(agent.HostConfigDir)
			if _, statErr := os.Stat(declarationPath); statErr == nil {
				declarationExists = true
			}
		}
		workspaces := agent.Workspaces
		if workspaces == nil {
			workspaces = []string{}
		}
		hosts = append(hosts, hostView{
			AgentID:               agent.AgentID,
			Host:                  agent.Host,
			Role:                  agent.Role,
			HostConfigDir:         agent.HostConfigDir,
			Workspaces:            workspaces,
			RegisteredAt:          agent.RegisteredAt,
			UpdatedAt:             agent.UpdatedAt,
			HostDeclarationPath:   declarationPath,
			HostDeclarationExists: declarationExists,
			Credentials:           credentials,
			Authorized:            authorized,
			MCPCommand:            "maesgate-agent mcp --hub " + commandAlias + " --agent " + agent.AgentID,
			ConnectCommand:        "maesgate-agent connect --hub " + commandAlias + " --agent " + agent.AgentID,
			MCPConfig: map[string]any{
				"mcpServers": map[string]any{
					"maesgate": map[string]any{
						"command": "maesgate-agent",
						"args":    []string{"mcp", "--hub", commandAlias, "--agent", agent.AgentID},
					},
				},
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"host_info":          s.hostInfo(),
		"default_hub":        defaultAlias,
		"hubs":               hubs,
		"hosts":              hosts,
		"bridge_credentials": bridges,
		"state_dir":          s.store.StateDir(),
		"version":            s.version,
	})
}
