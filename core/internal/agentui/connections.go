package agentui

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

const (
	defaultHeartbeatInterval   = 20 * time.Second
	connectionHeartbeatTimeout = 5 * time.Second
)

type connectionState struct {
	AgentID         string
	Hub             string
	hubURL          string
	Role            string
	Host            string
	Token           string
	NodeID          string
	Status          string
	StartedAt       string
	LastHeartbeatAt string
	LastError       string
	cancel          context.CancelFunc
}

type connectionView struct {
	AgentID         string `json:"agent_id"`
	Hub             string `json:"hub"`
	Status          string `json:"status"`
	NodeID          string `json:"node_id,omitempty"`
	StartedAt       string `json:"started_at"`
	LastHeartbeatAt string `json:"last_heartbeat_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

func (c *connectionState) viewLocked() connectionView {
	return connectionView{
		AgentID:         c.AgentID,
		Hub:             c.Hub,
		Status:          c.Status,
		NodeID:          c.NodeID,
		StartedAt:       c.StartedAt,
		LastHeartbeatAt: c.LastHeartbeatAt,
		LastError:       c.LastError,
	}
}

func connKey(hubAlias, agentID string) string {
	return strings.TrimSpace(hubAlias) + "::" + strings.TrimSpace(agentID)
}

func (s *Server) handleListConnections(w http.ResponseWriter, r *http.Request) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	keys := make([]string, 0, len(s.connections))
	for key := range s.connections {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	views := make([]connectionView, 0, len(keys))
	for _, key := range keys {
		views = append(views, s.connections[key].viewLocked())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "connections": views})
}

func (s *Server) handleStartConnection(w http.ResponseWriter, r *http.Request) {
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "invalid_agent_id", "agent_id is required")
		return
	}
	var body struct {
		Hub string `json:"hub"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	hubAlias := strings.TrimSpace(body.Hub)
	var hub *agentcli.HubProfile
	var err error
	if hubAlias == "" {
		hub, err = s.store.DefaultHub()
	} else {
		hub, err = s.store.GetHub(hubAlias)
	}
	if err != nil {
		writeError(w, statusForStoreError(err), "start_connection_failed", err.Error())
		return
	}
	target, err := s.resolveIdentityTarget(hub, agentID)
	if err != nil {
		writeError(w, statusForStoreError(err), "start_connection_failed", err.Error())
		return
	}
	if !target.HasToken || target.Token == "" {
		message := "agent has no authorized node token for this hub"
		if target.CredentialError != "" {
			message = target.CredentialError
		}
		writeError(w, http.StatusBadRequest, "credential_required", message)
		return
	}
	key := connKey(hub.Alias, agentID)
	s.connMu.Lock()
	if existing, ok := s.connections[key]; ok {
		view := existing.viewLocked()
		s.connMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "started": false, "already_running": true, "connection": view,
		})
		return
	}
	connCtx, cancel := context.WithCancel(context.Background())
	state := &connectionState{
		AgentID:   target.AgentID,
		Hub:       hub.Alias,
		hubURL:    hub.URL,
		Role:      target.Role,
		Host:      target.Host,
		Token:     target.Token,
		NodeID:    target.NodeID,
		Status:    "connecting",
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		cancel:    cancel,
	}
	s.connections[key] = state
	s.connWG.Add(1)
	s.connMu.Unlock()

	s.heartbeatConnection(connCtx, state)
	s.connMu.Lock()
	view := state.viewLocked()
	s.connMu.Unlock()
	go func() {
		defer s.connWG.Done()
		s.runConnectionLoop(connCtx, state)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true, "connection": view})
}

func (s *Server) handleStopConnection(w http.ResponseWriter, r *http.Request) {
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "invalid_agent_id", "agent_id is required")
		return
	}
	var body struct {
		Hub string `json:"hub"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	hubAlias := strings.TrimSpace(body.Hub)
	if hubAlias == "" {
		hubAlias = strings.TrimSpace(r.URL.Query().Get("hub"))
	}
	var cancels []context.CancelFunc
	s.connMu.Lock()
	if hubAlias != "" {
		key := connKey(hubAlias, agentID)
		if state, ok := s.connections[key]; ok {
			delete(s.connections, key)
			if state.cancel != nil {
				cancels = append(cancels, state.cancel)
			}
		}
	} else {
		for key, state := range s.connections {
			if state.AgentID == agentID {
				delete(s.connections, key)
				if state.cancel != nil {
					cancels = append(cancels, state.cancel)
				}
			}
		}
	}
	s.connMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": agentID, "hub": hubAlias, "stopped": len(cancels) > 0})
}

func (s *Server) runConnectionLoop(ctx context.Context, state *connectionState) {
	ticker := time.NewTicker(defaultHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.heartbeatConnection(ctx, state)
		}
	}
}

func (s *Server) heartbeatConnection(parent context.Context, state *connectionState) {
	if state == nil {
		return
	}
	requestCtx, cancel := context.WithTimeout(parent, connectionHeartbeatTimeout)
	defer cancel()
	payload := map[string]any{
		"role":              state.Role,
		"host_app":          state.Host,
		"agent_id":          state.AgentID,
		"hostname":          hostname(),
		"agent_cli_version": s.version,
		"protocol_version":  AgentProtocolVersion,
		"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
	}
	if strings.TrimSpace(state.NodeID) != "" {
		payload["node_id"] = strings.TrimSpace(state.NodeID)
	}
	hub := &agentcli.HubProfile{Alias: state.Hub, URL: state.hubURL}
	result, err := s.requestHubJSON(requestCtx, hub, state.Token, http.MethodPost, "/api/v1/nodes/hello", payload)
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if err != nil {
		state.Status = "error"
		state.LastError = err.Error()
		return
	}
	state.Status = "running"
	state.LastError = ""
	state.LastHeartbeatAt = time.Now().UTC().Format(time.RFC3339)
	if nodeID := stringField(result, "node_id"); nodeID != "" {
		state.NodeID = nodeID
	}
}

func (s *Server) shutdownConnections() {
	s.connMu.Lock()
	states := make([]*connectionState, 0, len(s.connections))
	for id, state := range s.connections {
		states = append(states, state)
		delete(s.connections, id)
	}
	s.connMu.Unlock()
	for _, state := range states {
		if state.cancel != nil {
			state.cancel()
		}
	}
	s.connWG.Wait()
}

// Close cancels every active connection, architect approval waiter, UI event stream, and local client hub bridge cleanly.
func (s *Server) Close() {
	s.closeUIEvents()
	s.stopAllArchitectWaiters()
	s.shutdownConnections()
	s.shutdownLocalClients()
}
