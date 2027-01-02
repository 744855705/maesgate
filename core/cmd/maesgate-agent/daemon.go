package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/agentui"
)

const (
	defaultAgentDaemonPort = 7421
	agentDaemonFileName    = "daemon.json"
	agentDaemonLogFileName = "daemon.log"
)

type agentDaemonInfo struct {
	PID        int    `json:"pid"`
	Port       int    `json:"port"`
	URL        string `json:"url"`
	SecretPath string `json:"secret_path"`
	Version    string `json:"version"`
	StartedAt  string `json:"started_at"`
}

func agentDaemonInfoPath(store *agentcli.Store) string {
	return filepath.Join(store.StateDir(), agentDaemonFileName)
}

func defaultDaemonPort() int {
	if raw := strings.TrimSpace(os.Getenv("MAESGATE_AGENT_PORT")); raw != "" {
		if p, err := strconv.Atoi(raw); err == nil && p > 0 && p <= 65535 {
			return p
		}
	}
	return defaultAgentDaemonPort
}

func readAgentDaemonInfo(store *agentcli.Store) (*agentDaemonInfo, error) {
	raw, err := os.ReadFile(agentDaemonInfoPath(store))
	if err != nil {
		return nil, err
	}
	var info agentDaemonInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	if strings.TrimSpace(info.URL) == "" {
		return nil, errors.New("daemon.json missing url")
	}
	return &info, nil
}

func writeAgentDaemonInfo(store *agentcli.Store, info agentDaemonInfo) error {
	if err := os.MkdirAll(store.StateDir(), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(agentDaemonInfoPath(store), raw, 0o600)
}

func removeAgentDaemonInfoIfOwned(store *agentcli.Store, pid int) {
	info, err := readAgentDaemonInfo(store)
	if err != nil || info.PID != pid {
		return
	}
	_ = os.Remove(agentDaemonInfoPath(store))
}

func probeAgentDaemonHealth(ctx context.Context, client *http.Client, baseURL string) bool {
	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func findLiveAgentDaemon(ctx context.Context, client *http.Client, store *agentcli.Store) *agentDaemonInfo {
	info, err := readAgentDaemonInfo(store)
	if err != nil || info == nil {
		return nil
	}
	if !probeAgentDaemonHealth(ctx, client, info.URL) {
		return nil
	}
	return info
}

func cmdDaemon(ctx context.Context, e *env, args []string) error {
	fs := newCommand("daemon")
	port := fs.Int("port", defaultDaemonPort(), "本机守护进程监听端口（仅绑定 127.0.0.1）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	return e.serveAgentDaemonForeground(ctx, *port, false, false)
}

func (e *env) serveAgentDaemonForeground(ctx context.Context, port int, printBanner bool, autoOpen bool) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("--port %d is out of range", port)
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	ui, err := agentui.New(store)
	if err != nil {
		return err
	}
	defer ui.Close()
	ui.SetVersion(e.version)
	listener, baseURL, err := ui.Listen(port)
	if err != nil {
		return err
	}
	parsedURL, _ := url.Parse(baseURL)
	actualPort := port
	if parsedURL != nil && parsedURL.Port() != "" {
		if p, pErr := strconv.Atoi(parsedURL.Port()); pErr == nil {
			actualPort = p
		}
	}
	pid := os.Getpid()
	_ = writeAgentDaemonInfo(store, agentDaemonInfo{
		PID:        pid,
		Port:       actualPort,
		URL:        baseURL,
		SecretPath: ui.LocalSecretPath(),
		Version:    e.version,
		StartedAt:  time.Now().UTC().Format(time.RFC3339),
	})
	defer removeAgentDaemonInfoIfOwned(store, pid)

	if printBanner {
		if err := printJSONLine(e.stdout, map[string]any{
			"ok":      true,
			"url":     baseURL,
			"bind":    agentui.LoopbackHost,
			"pid":     pid,
			"service": binaryName + " ui",
		}); err != nil {
			_ = listener.Close()
			return err
		}
	}
	if autoOpen {
		openBrowser(baseURL)
	}

	httpServer := &http.Server{
		Handler:           ui.Handler(),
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
		<-errCh
		return nil
	case err := <-errCh:
		return err
	}
}

func (e *env) ensureAgentDaemonRunning(ctx context.Context, port int) (*agentDaemonInfo, bool, error) {
	store, err := e.stateStore()
	if err != nil {
		return nil, false, err
	}
	if live := findLiveAgentDaemon(ctx, e.client, store); live != nil {
		return live, true, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, false, fmt.Errorf("locate executable: %w", err)
	}
	if err := os.MkdirAll(store.StateDir(), 0o700); err != nil {
		return nil, false, err
	}
	logPath := filepath.Join(store.StateDir(), agentDaemonLogFileName)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, false, err
	}
	defer logFile.Close()

	cmd := exec.Command(exe, "daemon", "--port", strconv.Itoa(port))
	cmd.Env = append(os.Environ(), agentcli.StateDirEnvVar+"="+store.StateDir())
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		return nil, false, fmt.Errorf("start maesgate-agent daemon: %w", err)
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if live := findLiveAgentDaemon(ctx, e.client, store); live != nil {
			return live, false, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
	return nil, false, fmt.Errorf("maesgate-agent daemon failed to become healthy within 6s (see %s)", logPath)
}

func cmdUp(ctx context.Context, e *env, args []string) error {
	fs := newCommand("up")
	port := fs.Int("port", defaultDaemonPort(), "本机守护进程监听端口（仅绑定 127.0.0.1）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	info, alreadyRunning, err := e.ensureAgentDaemonRunning(ctx, *port)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{
		"ok":              true,
		"running":         true,
		"already_running": alreadyRunning,
		"pid":             info.PID,
		"port":            info.Port,
		"url":             info.URL,
	})
}

func cmdDown(ctx context.Context, e *env, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("down does not accept arguments")
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	info, err := readAgentDaemonInfo(store)
	if err != nil {
		return printJSON(e.stdout, map[string]any{"ok": true, "stopped": false, "running": false})
	}
	if info.PID > 0 {
		if proc, pErr := os.FindProcess(info.PID); pErr == nil {
			_ = proc.Signal(syscall.SIGTERM)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if !probeAgentDaemonHealth(ctx, e.client, info.URL) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if probeAgentDaemonHealth(ctx, e.client, info.URL) {
				_ = proc.Kill()
			}
		}
	}
	_ = os.Remove(agentDaemonInfoPath(store))
	return printJSON(e.stdout, map[string]any{"ok": true, "stopped": true, "pid": info.PID})
}

func cmdStatus(ctx context.Context, e *env, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("status does not accept arguments")
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	live := findLiveAgentDaemon(ctx, e.client, store)
	if live == nil {
		return printJSON(e.stdout, map[string]any{
			"ok":        true,
			"running":   false,
			"state_dir": store.StateDir(),
		})
	}
	out := map[string]any{
		"ok":        true,
		"running":   true,
		"pid":       live.PID,
		"port":      live.Port,
		"url":       live.URL,
		"version":   live.Version,
		"state_dir": store.StateDir(),
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(live.URL, "/")+"/api/v1/overview", nil)
	if reqErr == nil {
		if resp, doErr := e.client.Do(req); doErr == nil {
			defer resp.Body.Close()
			if raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20)); readErr == nil && resp.StatusCode == http.StatusOK {
				var ov map[string]any
				if json.Unmarshal(raw, &ov) == nil {
					out["default_hub"] = ov["default_hub"]
					if clients, ok := ov["online_clients"].([]any); ok {
						out["online_clients_count"] = len(clients)
					}
				}
			}
		}
	}
	return printJSON(e.stdout, out)
}

// startMCPLocalRegistration registers an active architect MCP process (Antigravity /
// Claude Code) with the local maesgate-agent daemon so it appears online immediately
// in the local settings page and automatically syncs to the bound Hub.
func startMCPLocalRegistration(ctx context.Context, client *http.Client, store *agentcli.Store, agent agentcli.AgentIdentity) func() {
	if store == nil || strings.TrimSpace(agent.AgentID) == "" {
		return func() {}
	}
	regCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	callLocal := func(method, path string, body any) bool {
		info, err := readAgentDaemonInfo(store)
		if err != nil || info == nil || strings.TrimSpace(info.URL) == "" {
			return false
		}
		secretRaw, err := os.ReadFile(info.SecretPath)
		if err != nil {
			return false
		}
		secret := strings.TrimSpace(string(secretRaw))
		if secret == "" {
			return false
		}
		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				return false
			}
			reader = bytes.NewReader(raw)
		}
		reqCtx, reqCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer reqCancel()
		req, err := http.NewRequestWithContext(reqCtx, method, strings.TrimRight(info.URL, "/")+path, reader)
		if err != nil {
			return false
		}
		req.Header.Set("X-Maesgate-Local-Secret", secret)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode >= 200 && resp.StatusCode < 300
	}

	register := func() bool {
		return callLocal(http.MethodPost, "/local/v1/clients/register", map[string]any{
			"client_id": agent.AgentID,
			"host":      agent.Host,
			"role":      agent.Role,
			"pid":       os.Getpid(),
		})
	}

	go func() {
		defer close(done)
		registered := register()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-regCtx.Done():
				if registered {
					callLocal(http.MethodDelete, "/local/v1/clients/"+url.PathEscape(agent.AgentID), nil)
				}
				return
			case <-ticker.C:
				if !registered {
					registered = register()
				} else if !callLocal(http.MethodPost, "/local/v1/clients/"+url.PathEscape(agent.AgentID)+"/heartbeat", map[string]any{}) {
					registered = register()
				}
			}
		}
	}()

	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}
