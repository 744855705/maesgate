// Package agentui serves the lightweight local maesgate-agent settings page.
// It binds to the loopback interface only and embeds every asset so the page
// never loads third-party scripts or styles.
package agentui

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/daemon"
)

// LoopbackHost is the only network address the settings page may bind to.
const LoopbackHost = "127.0.0.1"

// AgentProtocolVersion is advertised to the Hub during node hello.
const AgentProtocolVersion = "v1"

//go:embed static
var staticFS embed.FS

// Server exposes the settings page, same-origin JSON API, and local client gateway.
type Server struct {
	store          *agentcli.Store
	client         *http.Client
	mux            *http.ServeMux
	version        string
	localSecret    string
	connMu         sync.Mutex
	connections    map[string]*connectionState
	connWG         sync.WaitGroup
	localMu        sync.Mutex
	localClients   map[string]*localClient
	localWG        sync.WaitGroup
	archWaitMu     sync.Mutex
	archWaiters    map[string]context.CancelFunc
	archWaitWG     sync.WaitGroup
	uiEventsMu     sync.Mutex
	uiEventSubs    map[chan string]struct{}
	uiEventsClosed bool
}

// New builds a settings & local gateway server over an existing agentcli state store.
func New(store *agentcli.Store) (*Server, error) {
	if store == nil {
		return nil, errors.New("agentui: state store is required")
	}
	secret, err := loadOrCreateLocalSecret(store.StateDir())
	if err != nil {
		return nil, fmt.Errorf("agentui: init local secret: %w", err)
	}
	s := &Server{
		store:        store,
		client:       &http.Client{},
		mux:          http.NewServeMux(),
		version:      daemon.Version,
		localSecret:  secret,
		connections:  make(map[string]*connectionState),
		localClients: make(map[string]*localClient),
		archWaiters:  make(map[string]context.CancelFunc),
		uiEventSubs:  make(map[chan string]struct{}),
	}
	s.registerRoutes()
	s.registerLocalGatewayRoutes()
	s.syncRegisteredArchitectWaiters()
	return s, nil
}

// SetVersion overrides the version reported by the settings API.
func (s *Server) SetVersion(version string) {
	if trimmed := strings.TrimSpace(version); trimmed != "" {
		s.version = trimmed
	}
}

// Handler returns the settings page handler wrapped with same-origin CSRF protection.
func (s *Server) Handler() http.Handler { return s.sameOriginGuard(s.mux) }

// sameOriginGuard blocks cross-origin browser CSRF against the loopback settings API.
// /local/v1/* endpoints authenticate with the 0600 X-Maesgate-Local-Secret header instead.
func (s *Server) sameOriginGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/local/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
			writeError(w, http.StatusForbidden, "csrf_rejected", "cross-site request blocked by Sec-Fetch-Site")
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			if !isLoopbackOrigin(origin) {
				writeError(w, http.StatusForbidden, "csrf_rejected", "cross-origin request blocked")
				return
			}
		}
		ct := strings.TrimSpace(r.Header.Get("Content-Type"))
		if r.ContentLength > 0 || ct != "" {
			mediaType, _, err := mime.ParseMediaType(ct)
			if err != nil || !strings.EqualFold(mediaType, "application/json") {
				writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "mutating requests with body require Content-Type: application/json")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /static/{path...}", s.handleStaticAsset)
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/events", s.handleUIEvents)
	s.mux.HandleFunc("GET /api/v1/overview", s.handleOverview)
	s.mux.HandleFunc("GET /api/v1/hosts", s.handleHosts)
	s.mux.HandleFunc("GET /api/v1/themes", s.handleThemesList)
	s.mux.HandleFunc("GET /themes/base.css", s.handleThemeBaseCSS)
	s.mux.HandleFunc("GET /themes/{id}/{path...}", s.handleThemeAsset)
	s.mux.HandleFunc("GET /sdk/theme-manager.js", s.handleThemeManagerJS)
	s.mux.HandleFunc("GET /api/v1/hubs", s.handleListHubs)
	s.mux.HandleFunc("POST /api/v1/hubs", s.handleAddHub)
	s.mux.HandleFunc("DELETE /api/v1/hubs/{alias}", s.handleRemoveHub)
	s.mux.HandleFunc("POST /api/v1/hubs/{alias}/default", s.handleSetDefaultHub)
	s.mux.HandleFunc("POST /api/v1/hubs/{alias}/announce", s.handleAnnounceHub)
	s.mux.HandleFunc("GET /api/v1/agents", s.handleListAgents)
	s.mux.HandleFunc("POST /api/v1/agents", s.handleRegisterAgent)
	s.mux.HandleFunc("POST /api/v1/agents/{agent_id}/hubs/{alias}/wait-auth", s.handleWaitAuth)
	s.mux.HandleFunc("POST /api/v1/agents/{agent_id}/hubs/{alias}/pair", s.handlePair)
	s.mux.HandleFunc("POST /api/v1/agents/{agent_id}/hubs/{alias}/test", s.handleTestConnection)
	s.mux.HandleFunc("DELETE /api/v1/agents/{agent_id}/hubs/{alias}/credential", s.handleUnbind)
	s.mux.HandleFunc("DELETE /api/v1/agents/{agent_id}", s.handleUnregisterAgent)
	s.mux.HandleFunc("GET /api/v1/connections", s.handleListConnections)
	s.mux.HandleFunc("POST /api/v1/connections/{agent_id}/start", s.handleStartConnection)
	s.mux.HandleFunc("POST /api/v1/connections/{agent_id}/stop", s.handleStopConnection)
	s.mux.HandleFunc("GET /api/v1/workspaces", s.handleListWorkspaces)
	s.mux.HandleFunc("POST /api/v1/workspaces", s.handleAddWorkspace)
	s.mux.HandleFunc("DELETE /api/v1/workspaces", s.handleRemoveWorkspace)
	s.mux.HandleFunc("POST /api/v1/workspaces/worktrees/remove", s.handleRemoveWorkspaceWorktree)
	s.mux.HandleFunc("GET /api/v1/install-guide", s.handleInstallGuide)
	s.mux.HandleFunc("POST /api/v1/workspace/inspect", s.handleWorkspaceInspect)
	s.mux.HandleFunc("POST /api/v1/workspace/init", s.handleWorkspaceInit)
	s.mux.HandleFunc("POST /api/v1/workspace/sync", s.handleWorkspaceSync)
	s.mux.HandleFunc("POST /api/v1/workspace/preflight", s.handleWorkspacePreflight)
	s.mux.HandleFunc("POST /api/v1/git/worktrees", s.handleListWorktrees)
	s.mux.HandleFunc("POST /api/v1/git/worktrees/clean", s.handleCleanWorktree)
	s.mux.HandleFunc("POST /api/v1/git/branches/delete", s.handleDeleteBranch)
}

// Listen creates the loopback listener on a random port when port is 0.
func (s *Server) Listen(port int) (net.Listener, string, error) {
	if port < 0 || port > 65535 {
		return nil, "", fmt.Errorf("agentui: port %d out of range", port)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(LoopbackHost, strconv.Itoa(port)))
	if err != nil {
		return nil, "", fmt.Errorf("agentui: listen on %s:%d: %w", LoopbackHost, port, err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		_ = listener.Close()
		return nil, "", fmt.Errorf("agentui: refusing non-loopback listener %s", addr.String())
	}
	return listener, "http://" + net.JoinHostPort(LoopbackHost, strconv.Itoa(addr.Port)), nil
}

// Serve serves the settings page on the loopback interface until ctx ends.
func (s *Server) Serve(ctx context.Context, port int) (string, error) {
	listener, baseURL, err := s.Listen(port)
	if err != nil {
		return "", err
	}
	httpServer := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		s.shutdownConnections()
		<-errCh
		return baseURL, nil
	case err := <-errCh:
		s.shutdownConnections()
		return baseURL, err
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET is supported")
		return
	}
	data, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "index_unavailable", "settings page asset is unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "maesgate-agent-ui",
		"version": s.version,
		"bind":    LoopbackHost,
	})
}

func (s *Server) handleAddHub(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL   string `json:"url"`
		Alias string `json:"alias"`
		Name  string `json:"name"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	alias := strings.TrimSpace(body.Alias)
	if alias == "" {
		alias = strings.TrimSpace(body.Name)
	}
	normalizedURL, err := agentcli.ProbeHub(r.Context(), s.client, body.URL)
	if err != nil {
		if errors.Is(err, agentcli.ErrHubUnreachable) {
			writeError(w, http.StatusBadGateway, "hub_unreachable", err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "add_hub_failed", err.Error())
		return
	}
	hub, err := s.store.AddHub(normalizedURL, alias)
	if err != nil {
		writeError(w, http.StatusBadRequest, "add_hub_failed", err.Error())
		return
	}
	announced := s.announceLocalAgentsToHub(r.Context(), hub)
	s.resyncAllLocalClients()
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "hub": hub, "announced": announced})
}

func (s *Server) handleRemoveHub(w http.ResponseWriter, r *http.Request) {
	alias := strings.TrimSpace(r.PathValue("alias"))
	if err := s.store.RemoveHub(alias); err != nil {
		writeError(w, statusForStoreError(err), "remove_hub_failed", err.Error())
		return
	}
	s.resyncAllLocalClients()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": alias})
}

func (s *Server) handleSetDefaultHub(w http.ResponseWriter, r *http.Request) {
	alias := strings.TrimSpace(r.PathValue("alias"))
	hub, err := s.store.SetDefaultHub(alias)
	if err != nil {
		writeError(w, statusForStoreError(err), "set_default_hub_failed", err.Error())
		return
	}
	announced := s.announceLocalAgentsToHub(r.Context(), hub)
	s.resyncAllLocalClients()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "default_hub": hub.Alias, "hub": hub, "announced": announced})
}

func (s *Server) handleAnnounceHub(w http.ResponseWriter, r *http.Request) {
	alias := strings.TrimSpace(r.PathValue("alias"))
	hub, err := s.store.GetHub(alias)
	if err != nil {
		writeError(w, statusForStoreError(err), "announce_failed", err.Error())
		return
	}
	announced := s.announceLocalAgentsToHub(r.Context(), hub)
	s.resyncAllLocalClients()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hub": hub.Alias, "announced": announced})
}

type announceResult struct {
	AgentID string `json:"agent_id"`
	Role    string `json:"role"`
	NodeID  string `json:"node_id,omitempty"`
	Status  string `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
}

// announceLocalAgentsToHub sends a short-timeout POST /api/v1/nodes/hello for
// locally registered agents (especially architects like Antigravity) so the Hub
// Console immediately lists them for one-click approval or marks them online.
func (s *Server) announceLocalAgentsToHub(parentCtx context.Context, hub *agentcli.HubProfile) []announceResult {
	if hub == nil {
		return []announceResult{}
	}
	agents, err := s.store.ListAgents()
	if err != nil || len(agents) == 0 {
		return []announceResult{}
	}
	results := make([]announceResult, 0, len(agents))
	for _, ag := range agents {
		// Only auto-announce architect identities (executors like DSH/Codex
		// announce themselves when their host bridge is actually running).
		if ag.Role != agentcli.RoleArchitect {
			continue
		}
		res := s.pingAgentHello(parentCtx, hub, ag)
		results = append(results, res)
	}
	return results
}

func (s *Server) pingAgentHello(parentCtx context.Context, hub *agentcli.HubProfile, ag agentcli.AgentIdentity) announceResult {
	res := announceResult{AgentID: ag.AgentID, Role: ag.Role}
	token := ""
	nodeID := ""
	if cred, err := s.store.LoadCredential(hub.HubID, ag.AgentID); err == nil && cred != nil {
		token = strings.TrimSpace(cred.Token)
		nodeID = strings.TrimSpace(cred.NodeID)
	}
	helloCtx, cancel := context.WithTimeout(parentCtx, 2*time.Second)
	defer cancel()
	payload := map[string]any{
		"role":              ag.Role,
		"host_app":          ag.Host,
		"agent_id":          ag.AgentID,
		"hostname":          hostname(),
		"agent_cli_version": s.version,
		"protocol_version":  AgentProtocolVersion,
		"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
	}
	if nodeID != "" {
		payload["node_id"] = nodeID
	}
	resp, err := s.requestHubJSON(helloCtx, hub, token, http.MethodPost, "/api/v1/nodes/hello", payload)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.NodeID = stringField(resp, "node_id")
	res.Status = stringField(resp, "status")
	return res
}

func (s *Server) handleRegisterAgent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Host          string   `json:"host"`
		Role          string   `json:"role"`
		HostConfigDir string   `json:"host_config_dir"`
		Workspaces    []string `json:"workspaces"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	host := strings.ToLower(strings.TrimSpace(body.Host))
	if host == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "host is required")
		return
	}
	role := strings.ToLower(strings.TrimSpace(body.Role))
	if role == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "role is required")
		return
	}
	agent, err := s.store.RegisterAgent(agentcli.AgentIdentity{
		Host:          host,
		Role:          role,
		HostConfigDir: strings.TrimSpace(body.HostConfigDir),
		Workspaces:    body.Workspaces,
	})
	if err != nil {
		writeError(w, statusForStoreError(err), "register_agent_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "agent": agent})
}

func (s *Server) handleUnregisterAgent(w http.ResponseWriter, r *http.Request) {
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	switch source {
	case "", "cli", "auto":
		err := s.store.UnregisterAgent(agentID)
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": agentID, "source": "cli"})
			return
		}
		if !errors.Is(err, agentcli.ErrAgentNotFound) {
			writeError(w, statusForStoreError(err), "unregister_agent_failed", err.Error())
			return
		}
		bridge, bridgeErr := s.findBridgeCredential(agentID)
		if bridgeErr != nil {
			writeError(w, http.StatusInternalServerError, "unregister_agent_failed", bridgeErr.Error())
			return
		}
		if bridge == nil {
			writeError(w, http.StatusNotFound, "unregister_agent_failed", err.Error())
			return
		}
		if err := s.store.DeleteBridgeCredential(agentID); err != nil {
			writeError(w, statusForStoreError(err), "unregister_agent_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": agentID, "source": "bridge"})
	case "bridge":
		bridge, bridgeErr := s.findBridgeCredential(agentID)
		if bridgeErr != nil {
			writeError(w, http.StatusInternalServerError, "unregister_agent_failed", bridgeErr.Error())
			return
		}
		if bridge == nil {
			writeError(w, http.StatusNotFound, "unregister_agent_failed", fmt.Sprintf("%v: %q", agentcli.ErrAgentNotFound, agentID))
			return
		}
		if err := s.store.DeleteBridgeCredential(agentID); err != nil {
			writeError(w, statusForStoreError(err), "unregister_agent_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": agentID, "source": "bridge"})
	default:
		writeError(w, http.StatusBadRequest, "invalid_source", "source must be cli or bridge")
	}
}

func (s *Server) handleUnbind(w http.ResponseWriter, r *http.Request) {
	hub, err := s.store.GetHub(strings.TrimSpace(r.PathValue("alias")))
	if err != nil {
		writeError(w, statusForStoreError(err), "unbind_failed", err.Error())
		return
	}
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	if _, err := s.store.GetAgent(agentID); err == nil {
		_, loadErr := s.store.LoadCredential(hub.HubID, agentID)
		if err := s.store.DeleteCredential(hub.HubID, agentID); err != nil {
			writeError(w, statusForStoreError(err), "unbind_failed", err.Error())
			return
		}
		if errors.Is(loadErr, agentcli.ErrCredentialNotFound) {
			if bridge, bridgeErr := s.findBridgeCredential(agentID); bridgeErr == nil && bridge != nil {
				if err := s.store.DeleteBridgeCredential(agentID); err != nil {
					writeError(w, statusForStoreError(err), "unbind_failed", err.Error())
					return
				}
				s.resyncLocalClientHub(agentID, hub.HubID)
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hub": hub.Alias, "agent_id": agentID, "unbound": true, "source": "bridge"})
				return
			}
		}
		s.resyncLocalClientHub(agentID, hub.HubID)
		s.syncRegisteredArchitectWaiters()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hub": hub.Alias, "agent_id": agentID, "unbound": true, "source": "cli"})
		return
	}
	if _, ok := s.snapshotLocalClient(agentID); ok {
		if err := s.store.DeleteCredential(hub.HubID, agentID); err != nil {
			writeError(w, statusForStoreError(err), "unbind_failed", err.Error())
			return
		}
		s.resyncLocalClientHub(agentID, hub.HubID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hub": hub.Alias, "agent_id": agentID, "unbound": true, "source": "local_client"})
		return
	}
	bridge, bridgeErr := s.findBridgeCredential(agentID)
	if bridgeErr != nil {
		writeError(w, http.StatusInternalServerError, "unbind_failed", bridgeErr.Error())
		return
	}
	if bridge == nil {
		writeError(w, http.StatusNotFound, "unbind_failed", fmt.Sprintf("%v: %q", agentcli.ErrAgentNotFound, agentID))
		return
	}
	if err := s.store.DeleteBridgeCredential(agentID); err != nil {
		writeError(w, statusForStoreError(err), "unbind_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hub": hub.Alias, "agent_id": agentID, "unbound": true, "source": "bridge"})
}

func (s *Server) handleWaitAuth(w http.ResponseWriter, r *http.Request) {
	hub, agent, err := s.resolveAgentHub(r)
	if err != nil {
		writeError(w, statusForStoreError(err), "wait_auth_failed", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	nodeID, token, err := s.waitForApproval(ctx, hub, agent)
	if err != nil {
		writeError(w, http.StatusBadGateway, "wait_auth_failed", err.Error())
		return
	}
	if err := s.saveNodeToken(hub, agent, token); err != nil {
		writeError(w, http.StatusInternalServerError, "save_credential_failed", err.Error())
		return
	}
	s.resyncLocalClientHub(agent.AgentID, hub.HubID)
	s.syncRegisteredArchitectWaiters()
	helloRes := s.pingAgentHello(r.Context(), hub, *agent)
	if helloRes.NodeID != "" {
		nodeID = helloRes.NodeID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"authorized": true,
		"online":     helloRes.Error == "",
		"node_id":    nodeID,
		"hub":        hub.Alias,
		"agent_id":   agent.AgentID,
	})
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	hub, agent, err := s.resolveAgentHub(r)
	if err != nil {
		writeError(w, statusForStoreError(err), "pair_failed", err.Error())
		return
	}
	var body struct {
		Code        string `json:"code"`
		PairingCode string `json:"pairing_code"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	code := strings.TrimSpace(body.Code)
	if code == "" {
		code = strings.TrimSpace(body.PairingCode)
	}
	if code == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "pairing code is required")
		return
	}
	payload, err := s.requestHubJSON(r.Context(), hub, "", http.MethodPost, "/api/v1/nodes/exchange", map[string]any{
		"code":              code,
		"pairing_code":      code,
		"role":              agent.Role,
		"host_app":          agent.Host,
		"agent_id":          agent.AgentID,
		"hostname":          hostname(),
		"agent_cli_version": s.version,
		"protocol_version":  AgentProtocolVersion,
		"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "pair_failed", err.Error())
		return
	}
	token := extractToken(payload)
	if token == "" {
		writeError(w, http.StatusBadGateway, "pair_failed", "hub response did not include a node token")
		return
	}
	if err := s.saveNodeToken(hub, agent, token); err != nil {
		writeError(w, http.StatusInternalServerError, "save_credential_failed", err.Error())
		return
	}
	s.resyncLocalClientHub(agent.AgentID, hub.HubID)
	s.syncRegisteredArchitectWaiters()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "authorized": true, "hub": hub.Alias, "agent_id": agent.AgentID})
}

func (s *Server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	hub, err := s.store.GetHub(strings.TrimSpace(r.PathValue("alias")))
	if err != nil {
		writeError(w, statusForStoreError(err), "test_failed", err.Error())
		return
	}
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	target, err := s.resolveIdentityTarget(hub, agentID)
	if err != nil {
		writeError(w, statusForStoreError(err), "test_failed", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	result := map[string]any{
		"ok":          false,
		"hub":         hub.Alias,
		"url":         hub.URL,
		"reachable":   false,
		"authorized":  target.HasToken,
		"token_valid": false,
		"agent_id":    target.AgentID,
		"role":        target.Role,
		"source":      target.Source,
	}
	if target.CredentialError != "" {
		result["credential_error"] = target.CredentialError
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(hub.URL, "/")+"/api/v1/health", nil)
	if err != nil {
		result["error"] = err.Error()
		writeJSON(w, http.StatusOK, result)
		return
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		result["error"] = err.Error()
		writeJSON(w, http.StatusOK, result)
		return
	}
	defer resp.Body.Close()
	var health map[string]any
	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		result["error"] = readErr.Error()
		writeJSON(w, http.StatusOK, result)
		return
	}
	if resp.StatusCode != http.StatusOK {
		result["status_code"] = resp.StatusCode
		result["error"] = fmt.Sprintf("hub health returned HTTP %d", resp.StatusCode)
		writeJSON(w, http.StatusOK, result)
		return
	}
	if err := json.Unmarshal(bodyBytes, &health); err != nil {
		result["error"] = "hub health response is not valid JSON"
		writeJSON(w, http.StatusOK, result)
		return
	}
	result["reachable"] = true
	result["status_code"] = resp.StatusCode
	if ok, _ := health["ok"].(bool); ok {
		result["hub_healthy"] = true
	}
	if version, ok := health["version"].(string); ok && strings.TrimSpace(version) != "" {
		result["hub_version"] = version
	}
	if protocol, ok := health["protocol_version"].(string); ok && strings.TrimSpace(protocol) != "" {
		result["protocol_version"] = protocol
		result["compatible"] = strings.TrimPrefix(protocol, "v") == strings.TrimPrefix(AgentProtocolVersion, "v")
	} else {
		result["compatible"] = true
	}
	if target.HasToken && target.Token != "" {
		payload, tokenErr := s.requestHubJSON(ctx, hub, target.Token, http.MethodGet, "/api/v1/executors", nil)
		if tokenErr != nil {
			result["token_error"] = tokenErr.Error()
		} else {
			result["token_valid"] = true
			result["hub_ok"] = payload["ok"]
			if executors, ok := payload["executors"].([]any); ok {
				result["executor_count"] = len(executors)
			}
		}
	}
	result["ok"] = result["reachable"] == true
	writeJSON(w, http.StatusOK, result)
}

type identityTarget struct {
	AgentID         string
	Role            string
	Host            string
	Source          string
	Token           string
	HasToken        bool
	NodeID          string
	CredentialError string
	Bridge          *agentcli.BridgeCredentialSummary
}

type localCredential struct {
	AgentID string
	Role    string
	Host    string
	Source  string
	Token   string
	NodeID  string
}

func normalizeServerURL(raw string) string {
	return agentcli.NormalizeRemoteURL(strings.TrimSpace(raw))
}

func bridgeHostApp(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if idx := strings.Index(agentID, "-"); idx > 0 {
		return agentID[:idx]
	}
	return agentID
}

func (s *Server) findBridgeCredential(agentID string) (*agentcli.BridgeCredentialSummary, error) {
	list, err := s.store.ListBridgeCredentials()
	if err != nil {
		return nil, err
	}
	agentID = strings.TrimSpace(agentID)
	for i := range list {
		if list[i].AgentID == agentID {
			return &list[i], nil
		}
	}
	return nil, nil
}

func (s *Server) resolveIdentityTarget(hub *agentcli.HubProfile, agentID string) (*identityTarget, error) {
	agentID = strings.TrimSpace(agentID)
	agent, err := s.store.GetAgent(agentID)
	if err == nil {
		target := &identityTarget{
			AgentID: agent.AgentID,
			Role:    agent.Role,
			Host:    agent.Host,
			Source:  "cli",
		}
		credential, credErr := s.store.LoadCredential(hub.HubID, agent.AgentID)
		if credErr == nil {
			target.Token = strings.TrimSpace(credential.Token)
			target.HasToken = target.Token != ""
			target.NodeID = credential.NodeID
		} else if !errors.Is(credErr, agentcli.ErrCredentialNotFound) {
			target.CredentialError = credErr.Error()
		}
		return target, nil
	}
	if !errors.Is(err, agentcli.ErrAgentNotFound) {
		return nil, err
	}
	if snap, ok := s.snapshotLocalClient(agentID); ok {
		target := &identityTarget{
			AgentID: snap.ClientID,
			Role:    snap.Role,
			Host:    snap.Host,
			Source:  "local_client",
		}
		if credential, credErr := s.store.LoadCredential(hub.HubID, snap.ClientID); credErr == nil {
			target.Token = strings.TrimSpace(credential.Token)
			target.HasToken = target.Token != ""
			target.NodeID = credential.NodeID
		} else if !errors.Is(credErr, agentcli.ErrCredentialNotFound) {
			target.CredentialError = credErr.Error()
		}
		return target, nil
	}
	bridge, bridgeErr := s.findBridgeCredential(agentID)
	if bridgeErr != nil {
		return nil, bridgeErr
	}
	if bridge == nil {
		return nil, err
	}
	target := &identityTarget{
		AgentID:  bridge.AgentID,
		Role:     bridge.Role,
		Host:     bridgeHostApp(bridge.AgentID),
		Source:   "bridge",
		HasToken: bridge.HasToken,
		NodeID:   bridge.NodeID,
		Bridge:   bridge,
	}
	if bridge.HasToken {
		token, tokenErr := s.store.LoadBridgeCredentialToken(bridge.AgentID)
		if tokenErr != nil {
			target.HasToken = false
			target.CredentialError = tokenErr.Error()
		} else {
			target.Token = token
		}
	}
	return target, nil
}

func (s *Server) pickHubCredential(hub *agentcli.HubProfile) (*localCredential, error) {
	agents, err := s.store.ListAgents()
	if err != nil {
		return nil, err
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].AgentID < agents[j].AgentID })
	for _, role := range []string{agentcli.RoleArchitect, agentcli.RoleExecutor} {
		for _, agent := range agents {
			if agent.Role != role {
				continue
			}
			credential, credErr := s.store.LoadCredential(hub.HubID, agent.AgentID)
			if credErr != nil {
				continue
			}
			token := strings.TrimSpace(credential.Token)
			if token == "" {
				continue
			}
			return &localCredential{
				AgentID: agent.AgentID,
				Role:    agent.Role,
				Host:    agent.Host,
				Source:  "cli",
				Token:   token,
				NodeID:  credential.NodeID,
			}, nil
		}
	}
	bridges, err := s.store.ListBridgeCredentials()
	if err != nil {
		return nil, err
	}
	hubURL := normalizeServerURL(hub.URL)
	for _, bridge := range bridges {
		if !bridge.HasToken || normalizeServerURL(bridge.ServerURL) != hubURL || hubURL == "" {
			continue
		}
		token, tokenErr := s.store.LoadBridgeCredentialToken(bridge.AgentID)
		if tokenErr != nil {
			continue
		}
		return &localCredential{
			AgentID: bridge.AgentID,
			Role:    bridge.Role,
			Host:    bridgeHostApp(bridge.AgentID),
			Source:  "bridge",
			Token:   token,
			NodeID:  bridge.NodeID,
		}, nil
	}
	return nil, fmt.Errorf("no authorized local credential for hub %q", hub.Alias)
}

func (s *Server) defaultAgentID() (string, error) {
	agents, err := s.store.ListAgents()
	if err != nil {
		return "", err
	}
	switch len(agents) {
	case 0:
		return "", errors.New("no registered agent; register an identity first")
	case 1:
		return agents[0].AgentID, nil
	default:
		return "", errors.New("multiple agents registered; specify agent_id")
	}
}

func (s *Server) resolveAgentHub(r *http.Request) (*agentcli.HubProfile, *agentcli.AgentIdentity, error) {
	hub, err := s.store.GetHub(strings.TrimSpace(r.PathValue("alias")))
	if err != nil {
		return nil, nil, err
	}
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	agent, err := s.store.GetAgent(agentID)
	if err == nil {
		return hub, agent, nil
	}
	if snap, ok := s.snapshotLocalClient(agentID); ok {
		return hub, &agentcli.AgentIdentity{
			AgentID: snap.ClientID,
			Host:    snap.Host,
			Role:    snap.Role,
		}, nil
	}
	return nil, nil, err
}

// helloPayload is the node registration body documented by the cluster spec.
// Always includes a deterministic node_id so repeated heartbeats or page refreshes
// update the exact same Hub node record instead of spawning duplicates.
func helloPayload(agent *agentcli.AgentIdentity, version string) map[string]any {
	hostName := hostname()
	return map[string]any{
		"node_id":           agentcli.DeterministicNodeID(hostName, agent.Role, agent.Host, agent.AgentID),
		"role":              agent.Role,
		"host_app":          agent.Host,
		"agent_id":          agent.AgentID,
		"hostname":          hostName,
		"agent_cli_version": version,
		"protocol_version":  AgentProtocolVersion,
		"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
	}
}

func (s *Server) waitForApproval(ctx context.Context, hub *agentcli.HubProfile, agent *agentcli.AgentIdentity) (string, string, error) {
	hello, err := s.requestHubJSON(ctx, hub, "", http.MethodPost, "/api/v1/nodes/hello", helloPayload(agent, s.version))
	if err != nil {
		return "", "", err
	}
	nodeID := stringField(hello, "node_id")
	if nodeID == "" {
		nodeID = stringField(hello, "id")
	}
	pendingToken := stringField(hello, "pending_token")
	if pendingToken == "" {
		if token := extractToken(hello); token != "" {
			return nodeID, token, nil
		}
		return "", "", errors.New("hub hello response did not include a pending token")
	}
	endpoint := strings.TrimRight(hub.URL, "/") + "/api/v1/nodes/pending/stream?" + url.Values{"node_id": {nodeID}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+pendingToken)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("pending authorization stream returned HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			continue
		}
		if token := extractToken(event); token != "" {
			if id := stringField(event, "node_id"); id != "" {
				nodeID = id
			}
			return nodeID, token, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", err
	}
	return "", "", errors.New("authorization stream ended without a node token")
}

func (s *Server) requestHubJSON(ctx context.Context, hub *agentcli.HubProfile, token, method, path string, payload any) (map[string]any, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(hub.URL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("hub %s %s returned HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("hub %s %s returned invalid JSON: %w", method, path, err)
	}
	return out, nil
}

func (s *Server) saveNodeToken(hub *agentcli.HubProfile, agent *agentcli.AgentIdentity, token string) error {
	credential := &agentcli.NodeCredential{
		HubID:     hub.HubID,
		AgentID:   agent.AgentID,
		Role:      agent.Role,
		Token:     strings.TrimSpace(token),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	_, err := s.store.SaveCredential(credential)
	if err == nil {
		s.notifyUIStateChanged("credential_saved")
	}
	return err
}

func extractToken(payload map[string]any) string {
	for _, key := range []string{"token", "node_token", "plain_token"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"credential", "node_credential", "data"} {
		if nested, ok := payload[key].(map[string]any); ok {
			if token := extractToken(nested); token != "" {
				return token
			}
		}
	}
	return ""
}

func stringField(payload map[string]any, key string) string {
	if value, ok := payload[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return name
}

func statusForStoreError(err error) int {
	switch {
	case errors.Is(err, agentcli.ErrHubNotFound), errors.Is(err, agentcli.ErrAgentNotFound), errors.Is(err, agentcli.ErrCredentialNotFound), errors.Is(err, agentcli.ErrWorkspaceNotFound):
		return http.StatusNotFound
	case errors.Is(err, agentcli.ErrHubExists):
		return http.StatusConflict
	case errors.Is(err, agentcli.ErrWorkspaceNotDirectory), errors.Is(err, agentcli.ErrNotGitRepository),
		errors.Is(err, agentcli.ErrAlreadyGitRepository), errors.Is(err, agentcli.ErrInvalidRemoteURL),
		errors.Is(err, agentcli.ErrMissingToken), errors.Is(err, agentcli.ErrInvalidRef),
		errors.Is(err, agentcli.ErrInvalidWorktree), errors.Is(err, agentcli.ErrWorktreeExists),
		errors.Is(err, agentcli.ErrBaseCommitNotFound), errors.Is(err, agentcli.ErrInvalidID),
		errors.Is(err, agentcli.ErrInsecureCredential), errors.Is(err, agentcli.ErrCredentialMismatch):
		return http.StatusBadRequest
	case errors.Is(err, agentcli.ErrGitUnavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadRequest
	}
}

func decodeJSONBody(r *http.Request, out any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": code, "message": message})
}
