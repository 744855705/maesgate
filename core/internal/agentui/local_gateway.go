package agentui

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

const (
	localSecretFileName      = "local.secret"
	localClientHeaderSecret  = "X-Maesgate-Local-Secret"
	localClientTTL           = 75 * time.Second
	localSSEKeepalive        = 20 * time.Second
	upstreamHeartbeatPeriod  = 25 * time.Second
	hubBridgeRetryBaseDelay  = 500 * time.Millisecond
	hubBridgeRetryMaxDelay   = 5 * time.Second
)

type localSSEFrame struct {
	Event string
	Data  string
}

type localClient struct {
	ClientID     string              `json:"client_id"`
	DisplayName  string              `json:"display_name"`
	Host         string              `json:"host"`
	Role         string              `json:"role"`
	Profile      string              `json:"profile,omitempty"`
	Capabilities map[string]any      `json:"capabilities,omitempty"`
	Models       []executorModelView `json:"models,omitempty"`
	GitIdentity  map[string]any      `json:"git_identity,omitempty"`
	PID          int                 `json:"pid,omitempty"`

	RegisteredAt time.Time
	LastSeenAt   time.Time

	HubAlias  string
	HubID     string
	HubURL    string
	HubStatus string // "unbound" | "pending_approval" | "authorized" | "error"
	NodeID    string
	HubError  string

	sseSubs      map[chan localSSEFrame]struct{}
	bridgeCancel context.CancelFunc
	bridgeHubID  string
}

type localClientSnapshot struct {
	ClientID     string
	DisplayName  string
	Host         string
	Role         string
	Profile      string
	Capabilities map[string]any
	Models       []executorModelView
	GitIdentity  map[string]any
	PID          int
	RegisteredAt time.Time
	LastSeenAt   time.Time
	HubAlias     string
	HubID        string
	HubURL       string
	HubStatus    string
	NodeID       string
	HubError     string
}

func loadOrCreateLocalSecret(stateDir string) (string, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", err
	}
	secretPath := filepath.Join(stateDir, localSecretFileName)
	if raw, err := os.ReadFile(secretPath); err == nil {
		if trimmed := strings.TrimSpace(string(raw)); len(trimmed) >= 16 {
			return trimmed, nil
		}
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(buf)
	if err := os.WriteFile(secretPath, []byte(secret+"\n"), 0o600); err != nil {
		return "", err
	}
	return secret, nil
}

// LocalSecret returns the 0600 local daemon secret used by local host clients.
func (s *Server) LocalSecret() string {
	return s.localSecret
}

// LocalSecretPath returns the path to ~/.maesgate-agent/local.secret.
func (s *Server) LocalSecretPath() string {
	return filepath.Join(s.store.StateDir(), localSecretFileName)
}

func (s *Server) verifyLocalSecret(w http.ResponseWriter, r *http.Request) bool {
	got := strings.TrimSpace(r.Header.Get(localClientHeaderSecret))
	if got == "" || s.localSecret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.localSecret)) != 1 {
		writeError(w, http.StatusUnauthorized, "invalid_local_secret", "missing or invalid X-Maesgate-Local-Secret")
		return false
	}
	return true
}

func (s *Server) registerLocalGatewayRoutes() {
	s.mux.HandleFunc("POST /local/v1/clients/register", s.handleLocalClientRegister)
	s.mux.HandleFunc("POST /local/v1/clients/{client_id}/heartbeat", s.handleLocalClientHeartbeat)
	s.mux.HandleFunc("DELETE /local/v1/clients/{client_id}", s.handleLocalClientUnregister)
	s.mux.HandleFunc("GET /local/v1/clients/{client_id}/events", s.handleLocalClientEvents)
	s.mux.HandleFunc("/local/v1/clients/{client_id}/hub/{path...}", s.handleLocalClientHubProxy)
}

func (s *Server) handleLocalClientRegister(w http.ResponseWriter, r *http.Request) {
	if !s.verifyLocalSecret(w, r) {
		return
	}
	var body struct {
		ClientID     string              `json:"client_id"`
		ExecutorID   string              `json:"executor_id"`
		DisplayName  string              `json:"display_name"`
		Host         string              `json:"host"`
		Kind         string              `json:"kind"`
		Role         string              `json:"role"`
		Profile      string              `json:"profile"`
		Capabilities map[string]any      `json:"capabilities"`
		Models       []executorModelView `json:"models"`
		GitIdentity  map[string]any      `json:"git_identity"`
		PID          int                 `json:"pid"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	clientID := strings.TrimSpace(body.ClientID)
	if clientID == "" {
		clientID = strings.TrimSpace(body.ExecutorID)
	}
	if clientID == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "client_id is required")
		return
	}
	role := strings.ToLower(strings.TrimSpace(body.Role))
	if role == "" {
		role = agentcli.RoleExecutor
	}
	if role != agentcli.RoleExecutor && role != agentcli.RoleArchitect {
		writeError(w, http.StatusBadRequest, "invalid_body", "role must be executor or architect")
		return
	}
	host := strings.ToLower(strings.TrimSpace(body.Host))
	if host == "" {
		host = strings.ToLower(strings.TrimSpace(body.Kind))
	}
	if host == "" {
		host = bridgeHostApp(clientID)
	}
	displayName := strings.TrimSpace(body.DisplayName)
	if displayName == "" {
		displayName = hostDisplayName(host, body.Profile)
	}
	now := time.Now().UTC()

	var needPushModels bool
	var activeHub *agentcli.HubProfile

	s.localMu.Lock()
	existing, exists := s.localClients[clientID]
	if !exists {
		existing = &localClient{
			ClientID:     clientID,
			RegisteredAt: now,
			HubStatus:    "unbound",
			sseSubs:      make(map[chan localSSEFrame]struct{}),
		}
		s.localClients[clientID] = existing
	}
	existing.DisplayName = displayName
	existing.Host = host
	existing.Role = role
	existing.Profile = strings.TrimSpace(body.Profile)
	if body.Capabilities != nil {
		existing.Capabilities = body.Capabilities
	}
	if body.Models != nil {
		existing.Models = body.Models
		needPushModels = existing.HubStatus == "authorized" && existing.Role == agentcli.RoleExecutor
	}
	if body.GitIdentity != nil {
		existing.GitIdentity = body.GitIdentity
	}
	if body.PID > 0 {
		existing.PID = body.PID
	}
	existing.LastSeenAt = now
	s.localMu.Unlock()

	s.syncLocalClientToActiveHub(clientID)
	s.notifyUIStateChanged("client_registered")
	if needPushModels {
		if defHub, err := s.store.DefaultHub(); err == nil && defHub != nil {
			activeHub = defHub
			go s.pushExecutorRegistrationIfAuthorized(context.Background(), clientID, activeHub)
		}
	}

	snap, _ := s.snapshotLocalClient(clientID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"client_id":  clientID,
		"hub_bound":  snap.HubAlias != "",
		"hub_alias":  snap.HubAlias,
		"hub_status": snap.HubStatus,
		"authorized": snap.HubStatus == "authorized",
		"node_id":    snap.NodeID,
	})
}

func (s *Server) handleLocalClientHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !s.verifyLocalSecret(w, r) {
		return
	}
	clientID := strings.TrimSpace(r.PathValue("client_id"))
	if clientID == "" {
		writeError(w, http.StatusBadRequest, "invalid_client_id", "client_id is required")
		return
	}
	var body struct {
		Models      []executorModelView `json:"models"`
		GitIdentity map[string]any      `json:"git_identity"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	var pushRefresh bool
	s.localMu.Lock()
	c, ok := s.localClients[clientID]
	if !ok {
		s.localMu.Unlock()
		writeError(w, http.StatusNotFound, "client_not_found", "local client not registered")
		return
	}
	c.LastSeenAt = time.Now().UTC()
	if body.Models != nil {
		c.Models = body.Models
		pushRefresh = c.HubStatus == "authorized" && c.Role == agentcli.RoleExecutor
	}
	if body.GitIdentity != nil {
		c.GitIdentity = body.GitIdentity
	}
	snap := c.snapshotLocked()
	s.localMu.Unlock()

	if pushRefresh {
		if defHub, err := s.store.DefaultHub(); err == nil && defHub != nil {
			go s.pushExecutorRegistrationIfAuthorized(context.Background(), clientID, defHub)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"client_id":  clientID,
		"hub_bound":  snap.HubAlias != "",
		"hub_alias":  snap.HubAlias,
		"hub_status": snap.HubStatus,
		"authorized": snap.HubStatus == "authorized",
		"node_id":    snap.NodeID,
	})
}

func (s *Server) handleLocalClientUnregister(w http.ResponseWriter, r *http.Request) {
	if !s.verifyLocalSecret(w, r) {
		return
	}
	clientID := strings.TrimSpace(r.PathValue("client_id"))
	if clientID == "" {
		writeError(w, http.StatusBadRequest, "invalid_client_id", "client_id is required")
		return
	}
	s.removeLocalClient(clientID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "client_id": clientID, "removed": true})
}

func (s *Server) removeLocalClient(clientID string) {
	s.localMu.Lock()
	c, ok := s.localClients[clientID]
	if ok {
		delete(s.localClients, clientID)
	}
	s.localMu.Unlock()
	if !ok {
		return
	}
	s.notifyUIStateChanged("client_unregistered")
	if c.bridgeCancel != nil {
		c.bridgeCancel()
	}
	s.localMu.Lock()
	for ch := range c.sseSubs {
		close(ch)
		delete(c.sseSubs, ch)
	}
	s.localMu.Unlock()
}

func (s *Server) handleLocalClientEvents(w http.ResponseWriter, r *http.Request) {
	if !s.verifyLocalSecret(w, r) {
		return
	}
	clientID := strings.TrimSpace(r.PathValue("client_id"))
	ch := make(chan localSSEFrame, 32)

	s.localMu.Lock()
	c, ok := s.localClients[clientID]
	if !ok {
		s.localMu.Unlock()
		writeError(w, http.StatusNotFound, "client_not_found", "register local client before opening events stream")
		return
	}
	c.LastSeenAt = time.Now().UTC()
	c.sseSubs[ch] = struct{}{}
	hubAuthorized := c.HubStatus == "authorized"
	hubAlias := c.HubAlias
	s.localMu.Unlock()

	defer func() {
		s.localMu.Lock()
		if cur, exists := s.localClients[clientID]; exists {
			if _, stillSub := cur.sseSubs[ch]; stillSub {
				delete(cur.sseSubs, ch)
				close(ch)
			}
		}
		s.localMu.Unlock()
	}()

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	if hubAuthorized {
		payload, _ := json.Marshal(map[string]any{"hub_alias": hubAlias, "client_id": clientID})
		_, _ = fmt.Fprintf(w, "event: hub_connected\ndata: %s\n\n", payload)
	}
	if flusher != nil {
		flusher.Flush()
	}

	keepalive := time.NewTicker(localSSEKeepalive)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			s.localMu.Lock()
			if cur, exists := s.localClients[clientID]; exists {
				cur.LastSeenAt = time.Now().UTC()
			}
			s.localMu.Unlock()
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		case frame, open := <-ch:
			if !open {
				return
			}
			if frame.Event != "" {
				_, _ = fmt.Fprintf(w, "event: %s\n", frame.Event)
			}
			for _, line := range strings.Split(frame.Data, "\n") {
				_, _ = fmt.Fprintf(w, "data: %s\n", line)
			}
			_, _ = fmt.Fprint(w, "\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) publishLocalSSE(clientID string, frame localSSEFrame) {
	s.localMu.Lock()
	c, ok := s.localClients[clientID]
	if !ok {
		s.localMu.Unlock()
		return
	}
	subs := make([]chan localSSEFrame, 0, len(c.sseSubs))
	for ch := range c.sseSubs {
		subs = append(subs, ch)
	}
	s.localMu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- frame:
		default:
		}
	}
}

func (s *Server) handleLocalClientHubProxy(w http.ResponseWriter, r *http.Request) {
	if !s.verifyLocalSecret(w, r) {
		return
	}
	clientID := strings.TrimSpace(r.PathValue("client_id"))
	rawPath := strings.TrimPrefix(r.PathValue("path"), "/")
	if clientID == "" || rawPath == "" {
		writeError(w, http.StatusBadRequest, "invalid_proxy_request", "client_id and upstream path are required")
		return
	}
	if _, ok := s.snapshotLocalClient(clientID); !ok {
		writeError(w, http.StatusNotFound, "client_not_found", "local client is not registered")
		return
	}
	hub, err := s.store.DefaultHub()
	if err != nil || hub == nil {
		writeError(w, http.StatusServiceUnavailable, "hub_not_bound", "no MaesGate Hub is bound")
		return
	}
	cred, err := s.store.LoadCredential(hub.HubID, clientID)
	if err != nil || cred == nil || strings.TrimSpace(cred.Token) == "" {
		writeError(w, http.StatusUnauthorized, "client_unauthorized", "client is not yet authorized on the bound Hub")
		return
	}

	targetURL := strings.TrimRight(hub.URL, "/") + "/" + rawPath
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	var bodyReader io.Reader
	if r.Body != nil {
		rawBody, readErr := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if readErr != nil {
			writeError(w, http.StatusBadRequest, "read_body_failed", readErr.Error())
			return
		}
		if len(rawBody) > 0 {
			bodyReader = bytes.NewReader(rawBody)
		}
	}
	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bodyReader)
	if err != nil {
		writeError(w, http.StatusBadGateway, "proxy_request_failed", err.Error())
		return
	}
	proxyReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cred.Token))
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		proxyReq.Header.Set("Content-Type", ct)
	}
	if acc := strings.TrimSpace(r.Header.Get("Accept")); acc != "" {
		proxyReq.Header.Set("Accept", acc)
	}
	if reqID := strings.TrimSpace(r.Header.Get("X-Request-Id")); reqID != "" {
		proxyReq.Header.Set("X-Request-Id", reqID)
	}
	resp, err := s.client.Do(proxyReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "hub_unreachable", err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		// Token revoked or invalid on Hub: drop cached token and re-enter pending approval.
		_ = s.store.DeleteCredential(hub.HubID, clientID)
		go s.resyncLocalClient(clientID)
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

func (c *localClient) snapshotLocked() localClientSnapshot {
	modelsCopy := make([]executorModelView, len(c.Models))
	copy(modelsCopy, c.Models)
	return localClientSnapshot{
		ClientID:     c.ClientID,
		DisplayName:  c.DisplayName,
		Host:         c.Host,
		Role:         c.Role,
		Profile:      c.Profile,
		Capabilities: c.Capabilities,
		Models:       modelsCopy,
		GitIdentity:  c.GitIdentity,
		PID:          c.PID,
		RegisteredAt: c.RegisteredAt,
		LastSeenAt:   c.LastSeenAt,
		HubAlias:     c.HubAlias,
		HubID:        c.HubID,
		HubURL:       c.HubURL,
		HubStatus:    c.HubStatus,
		NodeID:       c.NodeID,
		HubError:     c.HubError,
	}
}

func (s *Server) snapshotLocalClient(clientID string) (localClientSnapshot, bool) {
	s.localMu.Lock()
	defer s.localMu.Unlock()
	c, ok := s.localClients[clientID]
	if !ok {
		return localClientSnapshot{}, false
	}
	return c.snapshotLocked(), true
}

func (s *Server) listActiveLocalClients() []localClientSnapshot {
	now := time.Now().UTC()
	var expired []string

	s.localMu.Lock()
	out := make([]localClientSnapshot, 0, len(s.localClients))
	for id, c := range s.localClients {
		if now.Sub(c.LastSeenAt) > localClientTTL && len(c.sseSubs) == 0 {
			expired = append(expired, id)
			continue
		}
		out = append(out, c.snapshotLocked())
	}
	s.localMu.Unlock()

	for _, id := range expired {
		s.removeLocalClient(id)
	}
	return out
}

// resyncAllLocalClients reconciles every active local client against the current default Hub
// (called whenever a Hub is bound, switched, or unbound).
func (s *Server) resyncAllLocalClients() {
	s.localMu.Lock()
	ids := make([]string, 0, len(s.localClients))
	for id := range s.localClients {
		ids = append(ids, id)
	}
	s.localMu.Unlock()
	for _, id := range ids {
		s.resyncLocalClient(id)
	}
	s.syncRegisteredArchitectWaiters()
	s.notifyUIStateChanged("hub_resync")
}

// syncRegisteredArchitectWaiters ensures every registered unauthorized architect
// automatically holds an open /api/v1/nodes/pending/stream listener on the bound
// default Hub, so Admin one-click approval pushes and saves the Node Token right away
// without requiring the user to click "等待一键授权" first or fall back to Pairing Codes.
func (s *Server) syncRegisteredArchitectWaiters() {
	hub, err := s.store.DefaultHub()
	if err != nil || hub == nil {
		s.stopAllArchitectWaiters()
		return
	}
	agents, err := s.store.ListAgents()
	if err != nil {
		return
	}

	s.archWaitMu.Lock()
	if s.archWaitHubID != "" && s.archWaitHubID != hub.HubID {
		for id, cancel := range s.archWaiters {
			cancel()
			delete(s.archWaiters, id)
		}
	}
	s.archWaitHubID = hub.HubID

	want := make(map[string]agentcli.AgentIdentity)
	for _, ag := range agents {
		if ag.Role != agentcli.RoleArchitect {
			continue
		}
		if _, hasLocal := s.snapshotLocalClient(ag.AgentID); hasLocal {
			continue
		}
		if cred, cErr := s.store.LoadCredential(hub.HubID, ag.AgentID); cErr == nil && cred != nil && strings.TrimSpace(cred.Token) != "" {
			continue
		}
		want[ag.AgentID] = ag
	}

	for id, cancel := range s.archWaiters {
		if _, needed := want[id]; !needed {
			cancel()
			delete(s.archWaiters, id)
		}
	}

	hubCopy := *hub
	for id, ag := range want {
		if _, already := s.archWaiters[id]; already {
			continue
		}
		waitCtx, cancel := context.WithCancel(context.Background())
		s.archWaiters[id] = cancel
		s.archWaitWG.Add(1)
		agCopy := ag
		go func() {
			defer s.archWaitWG.Done()
			s.runRegisteredArchitectApprovalLoop(waitCtx, &hubCopy, &agCopy)
		}()
	}
	s.archWaitMu.Unlock()
}

func (s *Server) runRegisteredArchitectApprovalLoop(ctx context.Context, hub *agentcli.HubProfile, agent *agentcli.AgentIdentity) {
	defer func() {
		s.archWaitMu.Lock()
		delete(s.archWaiters, agent.AgentID)
		s.archWaitMu.Unlock()
	}()
	backoff := hubBridgeRetryBaseDelay
	for ctx.Err() == nil {
		if cred, err := s.store.LoadCredential(hub.HubID, agent.AgentID); err == nil && cred != nil && strings.TrimSpace(cred.Token) != "" {
			return
		}
		nodeID, token, err := s.waitForApproval(ctx, hub, agent)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = minDuration(backoff*2, hubBridgeRetryMaxDelay)
			continue
		}
		if strings.TrimSpace(token) != "" {
			if _, saveErr := s.store.SaveCredential(&agentcli.NodeCredential{
				HubID:     hub.HubID,
				AgentID:   agent.AgentID,
				Role:      agent.Role,
				Token:     strings.TrimSpace(token),
				NodeID:    strings.TrimSpace(nodeID),
				UpdatedAt: time.Now().UTC().Format(time.RFC3339),
			}); saveErr == nil {
				// Confirm token persistence on Hub so the node immediately marks online.
				confirmCtx, cancelConfirm := context.WithTimeout(ctx, 5*time.Second)
				_, _, _ = s.doHubJSONWithStatus(confirmCtx, hub, strings.TrimSpace(token), http.MethodPost, "/api/v1/nodes/"+url.PathEscape(nodeID)+"/confirm", map[string]any{})
				cancelConfirm()
				s.notifyUIStateChanged("architect_authorized")
				return
			}
		}
		if !sleepContext(ctx, backoff) {
			return
		}
		backoff = minDuration(backoff*2, hubBridgeRetryMaxDelay)
	}
}

func (s *Server) stopAllArchitectWaiters() {
	s.archWaitMu.Lock()
	for id, cancel := range s.archWaiters {
		cancel()
		delete(s.archWaiters, id)
	}
	s.archWaitHubID = ""
	s.archWaitMu.Unlock()
	s.archWaitWG.Wait()
}

// resyncLocalClient forces a restart of the client's upstream Hub bridge.
func (s *Server) resyncLocalClient(clientID string) {
	s.localMu.Lock()
	if c, ok := s.localClients[clientID]; ok {
		if c.bridgeCancel != nil {
			c.bridgeCancel()
			c.bridgeCancel = nil
		}
		c.bridgeHubID = ""
	}
	s.localMu.Unlock()
	s.syncLocalClientToActiveHub(clientID)
}

func (s *Server) syncLocalClientToActiveHub(clientID string) {
	hub, err := s.store.DefaultHub()
	if err != nil || hub == nil {
		s.localMu.Lock()
		if c, ok := s.localClients[clientID]; ok {
			if c.bridgeCancel != nil {
				c.bridgeCancel()
				c.bridgeCancel = nil
			}
			c.bridgeHubID = ""
			c.HubAlias = ""
			c.HubID = ""
			c.HubURL = ""
			c.HubStatus = "unbound"
			c.HubError = ""
		}
		s.localMu.Unlock()
		return
	}

	s.localMu.Lock()
	c, ok := s.localClients[clientID]
	if !ok {
		s.localMu.Unlock()
		return
	}
	if c.bridgeCancel != nil && c.bridgeHubID == hub.HubID {
		s.localMu.Unlock()
		return
	}
	if c.bridgeCancel != nil {
		c.bridgeCancel()
	}
	bridgeCtx, cancel := context.WithCancel(context.Background())
	c.bridgeCancel = cancel
	c.bridgeHubID = hub.HubID
	c.HubAlias = hub.Alias
	c.HubID = hub.HubID
	c.HubURL = hub.URL
	if cred, credErr := s.store.LoadCredential(hub.HubID, clientID); credErr == nil && cred != nil && strings.TrimSpace(cred.Token) != "" {
		c.HubStatus = "authorized"
		if cred.NodeID != "" {
			c.NodeID = cred.NodeID
		}
	} else {
		c.HubStatus = "pending_approval"
	}
	c.HubError = ""
	hubCopy := *hub
	s.localWG.Add(1)
	s.localMu.Unlock()

	go func() {
		defer s.localWG.Done()
		s.runClientHubBridge(bridgeCtx, clientID, &hubCopy)
	}()
}

func (s *Server) setLocalClientHubState(clientID, status, nodeID, hubErr string) {
	s.localMu.Lock()
	defer s.localMu.Unlock()
	c, ok := s.localClients[clientID]
	if !ok {
		return
	}
	if status != "" {
		c.HubStatus = status
	}
	if nodeID != "" {
		c.NodeID = nodeID
	}
	c.HubError = hubErr
}

func (s *Server) runClientHubBridge(ctx context.Context, clientID string, hub *agentcli.HubProfile) {
	backoff := hubBridgeRetryBaseDelay
	for ctx.Err() == nil {
		snap, ok := s.snapshotLocalClient(clientID)
		if !ok {
			return
		}
		cred, credErr := s.store.LoadCredential(hub.HubID, clientID)
		token := ""
		nodeID := snap.NodeID
		if credErr == nil && cred != nil {
			token = strings.TrimSpace(cred.Token)
			if strings.TrimSpace(cred.NodeID) != "" {
				nodeID = strings.TrimSpace(cred.NodeID)
			}
		}

		// 1. Unauthorized: announce client to Hub and wait for Admin one-click approval.
		if token == "" {
			s.setLocalClientHubState(clientID, "pending_approval", nodeID, "")
			agentIdent := &agentcli.AgentIdentity{
				AgentID: snap.ClientID,
				Host:    snap.Host,
				Role:    snap.Role,
			}
			approvedNodeID, approvedToken, err := s.waitForApproval(ctx, hub, agentIdent)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				s.setLocalClientHubState(clientID, "pending_approval", nodeID, err.Error())
				if !sleepContext(ctx, backoff) {
					return
				}
				backoff = minDuration(backoff*2, hubBridgeRetryMaxDelay)
				continue
			}
			if saveErr := s.saveClientNodeToken(hub, snap, approvedNodeID, approvedToken); saveErr != nil {
				s.setLocalClientHubState(clientID, "error", approvedNodeID, saveErr.Error())
				if !sleepContext(ctx, backoff) {
					return
				}
				continue
			}
			backoff = hubBridgeRetryBaseDelay
			s.setLocalClientHubState(clientID, "authorized", approvedNodeID, "")
			continue
		}

		// 2. Authorized: run role-specific upstream Hub channel.
		if snap.Role == agentcli.RoleExecutor {
			err := s.runAuthorizedExecutorUpstream(ctx, clientID, hub, token, nodeID)
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errUpstreamUnauthorized) {
				_ = s.store.DeleteCredential(hub.HubID, clientID)
				s.setLocalClientHubState(clientID, "pending_approval", nodeID, "token revoked or expired on Hub")
				backoff = hubBridgeRetryBaseDelay
				continue
			}
			if err != nil {
				s.setLocalClientHubState(clientID, "authorized", nodeID, err.Error())
			}
		} else {
			err := s.runAuthorizedArchitectUpstream(ctx, clientID, hub, token, nodeID)
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errUpstreamUnauthorized) {
				_ = s.store.DeleteCredential(hub.HubID, clientID)
				s.setLocalClientHubState(clientID, "pending_approval", nodeID, "token revoked or expired on Hub")
				backoff = hubBridgeRetryBaseDelay
				continue
			}
			if err != nil {
				s.setLocalClientHubState(clientID, "authorized", nodeID, err.Error())
			}
		}
		if !sleepContext(ctx, backoff) {
			return
		}
		backoff = minDuration(backoff*2, hubBridgeRetryMaxDelay)
	}
}

var errUpstreamUnauthorized = errors.New("agentui: hub rejected client token")

func (s *Server) saveClientNodeToken(hub *agentcli.HubProfile, snap localClientSnapshot, nodeID, token string) error {
	host := strings.TrimSpace(snap.Host)
	if host == "" {
		host = "dsh"
	}
	if _, err := s.store.RegisterAgent(agentcli.AgentIdentity{
		AgentID: snap.ClientID,
		Host:    host,
		Role:    snap.Role,
	}); err != nil {
		return err
	}
	_, err := s.store.SaveCredential(&agentcli.NodeCredential{
		HubID:   hub.HubID,
		AgentID: snap.ClientID,
		Role:    snap.Role,
		Token:   strings.TrimSpace(token),
		NodeID:  strings.TrimSpace(nodeID),
	})
	if err == nil {
		s.notifyUIStateChanged("client_authorized")
	}
	return err
}

func (s *Server) pushExecutorRegistrationIfAuthorized(ctx context.Context, clientID string, hub *agentcli.HubProfile) error {
	snap, ok := s.snapshotLocalClient(clientID)
	if !ok || snap.Role != agentcli.RoleExecutor {
		return nil
	}
	cred, err := s.store.LoadCredential(hub.HubID, clientID)
	if err != nil || cred == nil || strings.TrimSpace(cred.Token) == "" {
		return nil
	}
	regCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.registerExecutorUpstream(regCtx, snap, hub, strings.TrimSpace(cred.Token))
}

func (s *Server) registerExecutorUpstream(ctx context.Context, snap localClientSnapshot, hub *agentcli.HubProfile, token string) error {
	caps := snap.Capabilities
	if caps == nil {
		caps = map[string]any{"launch": true, "steer": true, "interrupt": true}
	}
	payload := map[string]any{
		"executor_id":  snap.ClientID,
		"display_name": snap.DisplayName,
		"kind":         snap.Host,
		"profile":      snap.Profile,
		"hostname":     hostname(),
		"capabilities": caps,
		"models":       snap.Models,
	}
	if snap.GitIdentity != nil {
		payload["git_identity"] = snap.GitIdentity
	}
	statusCode, _, err := s.doHubJSONWithStatus(ctx, hub, token, http.MethodPost, "/api/v1/executors/register", payload)
	if err != nil {
		return err
	}
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		return errUpstreamUnauthorized
	}
	if statusCode < 200 || statusCode >= 300 {
		return fmt.Errorf("executor register returned HTTP %d", statusCode)
	}
	return nil
}

func (s *Server) runAuthorizedExecutorUpstream(ctx context.Context, clientID string, hub *agentcli.HubProfile, token, nodeID string) error {
	snap, ok := s.snapshotLocalClient(clientID)
	if !ok {
		return nil
	}
	regCtx, cancelReg := context.WithTimeout(ctx, 8*time.Second)
	err := s.registerExecutorUpstream(regCtx, snap, hub, token)
	cancelReg()
	if err != nil {
		return err
	}
	s.setLocalClientHubState(clientID, "authorized", nodeID, "")

	// Notify local bridge that Hub channel is live (so it can run reconnect hydration).
	connPayload, _ := json.Marshal(map[string]any{"hub_alias": hub.Alias, "client_id": clientID})
	s.publishLocalSSE(clientID, localSSEFrame{Event: "hub_connected", Data: string(connPayload)})

	// Background executor heartbeat while SSE stream is open.
	hbCtx, stopHB := context.WithCancel(ctx)
	defer stopHB()
	go func() {
		ticker := time.NewTicker(upstreamHeartbeatPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				reqCtx, cancel := context.WithTimeout(hbCtx, 5*time.Second)
				_, _, _ = s.doHubJSONWithStatus(reqCtx, hub, token, http.MethodPost, "/api/v1/executors/"+url.PathEscape(clientID)+"/heartbeat", map[string]any{})
				cancel()
			}
		}
	}()

	endpoint := strings.TrimRight(hub.URL, "/") + "/api/v1/events/launcher?executor_id=" + url.QueryEscape(clientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errUpstreamUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("launcher stream returned HTTP %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	eventName := ""
	var dataLines []string
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 {
				s.publishLocalSSE(clientID, localSSEFrame{
					Event: eventName,
					Data:  strings.Join(dataLines, "\n"),
				})
			}
			eventName = ""
			dataLines = dataLines[:0]
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return errors.New("upstream launcher stream closed")
}

func (s *Server) runAuthorizedArchitectUpstream(ctx context.Context, clientID string, hub *agentcli.HubProfile, token, nodeID string) error {
	sendHello := func() error {
		snap, ok := s.snapshotLocalClient(clientID)
		if !ok {
			return nil
		}
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		hostName := hostname()
		effectiveNodeID := strings.TrimSpace(nodeID)
		if effectiveNodeID == "" {
			effectiveNodeID = agentcli.DeterministicNodeID(hostName, snap.Role, snap.Host, snap.ClientID)
		}
		payload := map[string]any{
			"node_id":           effectiveNodeID,
			"role":              snap.Role,
			"host_app":          snap.Host,
			"agent_id":          snap.ClientID,
			"hostname":          hostName,
			"agent_cli_version": s.version,
			"protocol_version":  AgentProtocolVersion,
			"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
		}
		statusCode, body, err := s.doHubJSONWithStatus(reqCtx, hub, token, http.MethodPost, "/api/v1/nodes/hello", payload)
		if err != nil {
			return err
		}
		if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
			return errUpstreamUnauthorized
		}
		if statusCode < 200 || statusCode >= 300 {
			return fmt.Errorf("architect hello returned HTTP %d", statusCode)
		}
		if nid := stringField(body, "node_id"); nid != "" {
			nodeID = nid
		}
		s.setLocalClientHubState(clientID, "authorized", nodeID, "")
		return nil
	}
	if err := sendHello(); err != nil {
		return err
	}
	ticker := time.NewTicker(upstreamHeartbeatPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := sendHello(); err != nil {
				return err
			}
		}
	}
}

func (s *Server) doHubJSONWithStatus(ctx context.Context, hub *agentcli.HubProfile, token, method, path string, body any) (int, map[string]any, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	endpoint := strings.TrimRight(hub.URL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)
	return resp.StatusCode, parsed, nil
}

func (s *Server) shutdownLocalClients() {
	s.localMu.Lock()
	clients := make([]*localClient, 0, len(s.localClients))
	for id, c := range s.localClients {
		clients = append(clients, c)
		delete(s.localClients, id)
	}
	s.localMu.Unlock()
	for _, c := range clients {
		if c.bridgeCancel != nil {
			c.bridgeCancel()
		}
		s.localMu.Lock()
		for ch := range c.sseSubs {
			close(ch)
			delete(c.sseSubs, ch)
		}
		s.localMu.Unlock()
	}
	s.localWG.Wait()
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
