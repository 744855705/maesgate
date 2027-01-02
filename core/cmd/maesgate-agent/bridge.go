package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

const bridgeUsage = `usage:
  maesgate-agent bridge <up|down|status|run> --host <host> [透传参数...]
  maesgate-agent bridge list

示例:
  maesgate-agent bridge up --host codex
  maesgate-agent bridge status --host codex
  maesgate-agent bridge down --host codex
  maesgate-agent bridge up --host opencode --executor-id opencode-headless
`

var validBridgeActions = map[string]bool{
	"up":     true,
	"down":   true,
	"status": true,
	"run":    true,
}

// cmdBridge provides one unified entry point under maesgate-agent for starting,
// stopping, inspecting, or foreground-running any bridge-based executor host
// (such as codex, opencode headless, or future CLI/HTTP bridge executors).
func cmdBridge(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, _ = fmt.Fprint(e.stdout, bridgeUsage)
		return nil
	}
	if args[0] == "list" {
		if len(args) > 1 {
			return fmt.Errorf("bridge list does not accept extra arguments")
		}
		return cmdBridgeList(e)
	}

	action, host, passthrough, err := parseBridgeArgs(args)
	if err != nil {
		return err
	}
	if host == "" {
		return fmt.Errorf("bridge %s requires --host <host> (e.g. --host codex)", action)
	}
	if !isSafeHostSlug(host) {
		return fmt.Errorf("invalid --host %q: must contain only letters, digits, '-' or '_'", host)
	}
	if host == "dsh" {
		return fmt.Errorf("dsh 执行器以宿主原生插件方式随 DSH 自动启动，无需通过 bridge 手动拉起")
	}

	store, err := e.stateStore()
	if err != nil {
		return err
	}
	scriptPath, err := resolveBridgeScript(store, host)
	if err != nil {
		return err
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		return fmt.Errorf("未找到 node 运行时（bridge 需要 Node.js >= 20）: %w", err)
	}

	cmdArgs := make([]string, 0, len(passthrough)+2)
	cmdArgs = append(cmdArgs, scriptPath, action)
	cmdArgs = append(cmdArgs, passthrough...)

	cmd := exec.CommandContext(ctx, nodeBin, cmdArgs...)
	cmd.Stdin = e.stdin
	if cmd.Stdin == nil {
		cmd.Stdin = os.Stdin
	}
	cmd.Stdout = e.stdout
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	cmd.Stderr = e.stderr
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Run(); err != nil {
		var execExit *exec.ExitError
		if errors.As(err, &execExit) {
			return &exitError{code: execExit.ExitCode(), err: err, printed: true}
		}
		return err
	}
	return nil
}

// parseBridgeArgs accepts both:
//   - bridge <action> --host <host> [extra...]
//   - bridge --host <host> <action> [extra...]
// Unknown flags are forwarded verbatim to the underlying host bridge script.
func parseBridgeArgs(args []string) (action, host string, passthrough []string, err error) {
	passthrough = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			passthrough = append(passthrough, args[i+1:]...)
			break
		}
		if arg == "--host" {
			if i+1 >= len(args) {
				return "", "", nil, fmt.Errorf("missing value for --host")
			}
			i++
			host = strings.ToLower(strings.TrimSpace(args[i]))
			continue
		}
		if strings.HasPrefix(arg, "--host=") {
			host = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--host=")))
			continue
		}
		if action == "" && !strings.HasPrefix(arg, "-") {
			cand := strings.ToLower(strings.TrimSpace(arg))
			if !validBridgeActions[cand] {
				return "", "", nil, fmt.Errorf("unknown bridge action %q (want up, down, status, run, or list)", arg)
			}
			action = cand
			continue
		}
		passthrough = append(passthrough, arg)
	}
	if action == "" {
		return "", "", nil, fmt.Errorf("bridge requires an action: up, down, status, run, or list")
	}
	return action, host, passthrough, nil
}

func isSafeHostSlug(host string) bool {
	if host == "" {
		return false
	}
	for _, ch := range host {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			continue
		}
		return false
	}
	return true
}

func bridgeScriptInDir(hostConfigDir, host string) string {
	bridgeName := host + "-maesgate-bridge"
	return filepath.Join(hostConfigDir, bridgeName, "bin", bridgeName+".mjs")
}

func resolveBridgeScript(store *agentcli.Store, host string) (string, error) {
	candidates := make([]string, 0, 3)
	if store != nil {
		if agents, err := store.ListAgents(); err == nil {
			for _, ag := range agents {
				if strings.EqualFold(ag.Host, host) && strings.TrimSpace(ag.HostConfigDir) != "" {
					candidates = append(candidates, bridgeScriptInDir(ag.HostConfigDir, host))
				}
			}
		}
	}
	if defaultDir, err := standardHostPluginDir(host); err == nil && defaultDir != "" {
		candidates = append(candidates, bridgeScriptInDir(defaultDir, host))
	}
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		clean := filepath.Clean(candidate)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if info, err := os.Stat(clean); err == nil && !info.IsDir() {
			return clean, nil
		}
	}
	return "", fmt.Errorf("未找到宿主 %q 已安装的执行器桥接脚本；请先运行 `maesgate-agent install --plugin <插件目录> --role executor`", host)
}

func cmdBridgeList(e *env) error {
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hostDirs := map[string]string{}
	if agents, err := store.ListAgents(); err == nil {
		for _, ag := range agents {
			h := strings.ToLower(strings.TrimSpace(ag.Host))
			if h == "" || !isSafeHostSlug(h) {
				continue
			}
			if _, ok := hostDirs[h]; !ok && strings.TrimSpace(ag.HostConfigDir) != "" {
				hostDirs[h] = ag.HostConfigDir
			}
		}
	}
	for _, known := range []string{"codex", "opencode"} {
		if _, ok := hostDirs[known]; !ok {
			if dir, err := standardHostPluginDir(known); err == nil {
				hostDirs[known] = dir
			}
		}
	}

	hosts := make([]string, 0, len(hostDirs))
	for h := range hostDirs {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)

	type bridgeEntry struct {
		Host        string `json:"host"`
		ScriptPath  string `json:"script_path"`
		AutoStart   string `json:"auto_start"`
		StartCmd    string `json:"start_command"`
		StatusCmd   string `json:"status_command"`
		StopCmd     string `json:"stop_command"`
	}
	items := make([]bridgeEntry, 0)
	for _, h := range hosts {
		script, err := resolveBridgeScript(store, h)
		if err != nil {
			continue
		}
		autoStart := "manual"
		if h == "opencode" {
			autoStart = "native_plugin"
		}
		items = append(items, bridgeEntry{
			Host:       h,
			ScriptPath: script,
			AutoStart:  autoStart,
			StartCmd:   fmt.Sprintf("maesgate-agent bridge up --host %s", h),
			StatusCmd:  fmt.Sprintf("maesgate-agent bridge status --host %s", h),
			StopCmd:    fmt.Sprintf("maesgate-agent bridge down --host %s", h),
		})
	}
	return printJSON(e.stdout, map[string]any{
		"ok":      true,
		"bridges": items,
	})
}
