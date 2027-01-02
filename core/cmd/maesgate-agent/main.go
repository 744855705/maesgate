// Command maesgate-agent is the single lightweight client binary installed on
// architect and executor hosts. It manages Hub bindings, host identities,
// node credentials, the local settings page, the persistent connection, the
// host MCP entry and task/Git client commands.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/daemon"
)

const (
	binaryName      = "maesgate-agent"
	protocolVersion = "v1"
)

var capabilities = []string{
	"install",
	"uninstall",
	"ui",
	"bridge",
	"connect",
	"mcp",
	"task",
	"register",
	"unregister",
	"agents",
	"hub",
	"workspace",
	"git",
}

const usage = `maesgate-agent — MaesGate 节点客户端（每台架构师/执行器主机安装一份）

安装与版本:
  install [--plugin <dir>] [--role <architect|executor>]
  uninstall [--host <host>]
  version

本机常驻网关与设置页:
  up [--port <port>]
  down
  status
  ui [--port <port>] [--no-open] [--foreground]
  bridge <up|down|status|run> --host <host> [透传参数...]
  bridge list
  connect --agent <agent-id> [--hub <alias>]

宿主 MCP 与任务客户端:
  mcp --hub <alias> --agent <agent-id>
  task <subcommand> --hub <alias> --agent <agent-id> [选项]
  task watch --group <group-id> --once --hub <alias> --agent <architect-id> [--since-seq <n>] [--coalesce <sec>] [--reconnect-grace <sec>]
  helper <inspect|review|test|triage> --hub <alias> --agent <architect-id> [选项]

身份注册（同机多角色，令牌严格隔离）:
  register --host <antigravity|dsh|codex> --role <architect|executor> [--host-config <dir>]
  unregister --agent <agent-id>
  agents

多 Hub 绑定与授权管理:
  hub add <url> [--name <alias>]
  hub pair <alias> --agent <agent-id> --code <pairing-code>
  hub wait-auth <alias> --agent <agent-id>
  hub list
  hub test <alias> --agent <agent-id>
  hub use <alias>
  hub remove <alias>

工作区:
  workspace init [--remote <git-url> | --use-maesgate-git] [--dir <path>]
  workspace sync --hub <alias> --group <gid> [--dir <path>]
  workspace inspect [--dir <path>]
  workspace status-probe [--dir <path>]
  workspace preflight --hub <alias> --group <gid> [--task <tid>] [--dir <path>]
  workspace continue <wave-id> --hub <alias> --agent <architect-id> --admin-key <key> [--dir <path>]

任务 Git、校验与合并收口:
  git push --hub <alias> --group <gid> [--task <tid>] [--ref <remote-ref>] [--dir <path>]
  git checkout-verify --hub <alias> --agent <agent-id> --group <gid> --stage <sid> [--dir <path>]
  git wave-conflict-begin --hub <alias> --agent <agent-id> --wave <wid> [--dir <path>]
  git wave-conflict-finish --hub <alias> --agent <agent-id> --wave <wid> [--dir <path>]
  git apply-merged --hub <alias> --agent <architect-id> --group <gid> [--merge] [--dir <path>]
  git cleanup-group --hub <alias> --agent <agent-id> --group <gid> [--dir <path>]

环境变量:
  MAESGATE_AGENT_STATE_DIR  覆盖本机状态目录（默认 ~/.maesgate-agent）
`

type env struct {
	stdout   io.Writer
	stderr   io.Writer
	stdin    io.Reader
	client   *http.Client
	store    *agentcli.Store
	version  string
	protocol string
}

func newEnv(stdout, stderr io.Writer) *env {
	return &env{
		stdout:   stdout,
		stderr:   stderr,
		client:   &http.Client{},
		version:  daemon.Version,
		protocol: protocolVersion,
	}
}

func (e *env) stateStore() (*agentcli.Store, error) {
	if e.store != nil {
		return e.store, nil
	}
	store, err := agentcli.NewStore("")
	if err != nil {
		return nil, err
	}
	e.store = store
	return store, nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the testable command dispatcher.
func run(args []string, stdout, stderr io.Writer) int {
	e := newEnv(stdout, stderr)
	e.stdin = os.Stdin
	return runWithEnv(context.Background(), e, args)
}

// runWithEnv is the testable dispatcher that allows injecting stdin and env.
func runWithEnv(ctx context.Context, e *env, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(e.stderr, usage)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(e.stdout, usage)
		return 0
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch args[0] {
	case "version", "--version", "-v":
		err = cmdVersion(e, args[1:])
	case "install":
		err = cmdInstall(ctx, e, args[1:])
	case "uninstall":
		err = cmdUninstall(ctx, e, args[1:])
	case "up":
		err = cmdUp(ctx, e, args[1:])
	case "down":
		err = cmdDown(ctx, e, args[1:])
	case "status":
		err = cmdStatus(ctx, e, args[1:])
	case "daemon":
		err = cmdDaemon(ctx, e, args[1:])
	case "ui":
		err = cmdUI(ctx, e, args[1:])
	case "bridge":
		err = cmdBridge(ctx, e, args[1:])
	case "connect":
		err = cmdConnect(ctx, e, args[1:])
	case "mcp":
		err = cmdMCP(ctx, e, args[1:])
	case "task":
		err = cmdTask(ctx, e, args[1:])
	case "register":
		err = cmdRegister(ctx, e, args[1:])
	case "unregister":
		err = cmdUnregister(ctx, e, args[1:])
	case "agents":
		err = cmdAgents(ctx, e, args[1:])
	case "hub":
		err = cmdHub(ctx, e, args[1:])
	case "workspace":
		err = cmdWorkspace(ctx, e, args[1:])
	case "helper":
		err = cmdHelper(ctx, e, args[1:])
	case "git":
		err = cmdGit(ctx, e, args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown command %q\n\n", args[0])
		fmt.Fprint(e.stderr, usage)
		return 2
	}
	if err != nil {
		var exitErr *exitError
		if errors.As(err, &exitErr) {
			if !exitErr.printed && exitErr.err != nil {
				printError(e.stderr, exitErr.err)
			}
			return exitErr.code
		}
		printError(e.stderr, err)
		return 1
	}
	return 0
}

type exitError struct {
	code    int
	err     error
	printed bool
}

func (e *exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

func (e *exitError) Unwrap() error {
	return e.err
}

func printJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func printJSONLine(w io.Writer, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(raw))
	return err
}

func printError(w io.Writer, err error) {
	raw, marshalErr := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
	if marshalErr != nil {
		fmt.Fprintln(w, binaryName+": "+err.Error())
		return
	}
	fmt.Fprintln(w, string(raw))
}

func newCommand(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// splitArgs separates flags from positional arguments so `hub add <url>
// --name x` works with the standard flag package.
func splitArgs(fs *flag.FlagSet, args []string) ([]string, []string, error) {
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		trimmed := strings.TrimLeft(arg, "-")
		if trimmed == "" || strings.HasPrefix(trimmed, "-") {
			return nil, nil, fmt.Errorf("invalid flag %q", arg)
		}
		name := trimmed
		if idx := strings.IndexByte(trimmed, '='); idx >= 0 {
			name = trimmed[:idx]
		}
		found := fs.Lookup(name)
		if found == nil {
			return nil, nil, fmt.Errorf("flag provided but not defined: -%s", name)
		}
		flags = append(flags, arg)
		if strings.Contains(trimmed, "=") {
			continue
		}
		boolFlag := false
		if isBool, ok := found.Value.(interface{ IsBoolFlag() bool }); ok && isBool.IsBoolFlag() {
			boolFlag = true
		}
		if !boolFlag {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("flag needs an argument: -%s", name)
			}
			i++
			flags = append(flags, args[i])
		}
	}
	return flags, positional, nil
}

func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	flags, positional, err := splitArgs(fs, args)
	if err != nil {
		return nil, err
	}
	if err := fs.Parse(flags); err != nil {
		return nil, err
	}
	return positional, nil
}

func requirePositional(pos []string, count int, form string) error {
	if len(pos) < count {
		return fmt.Errorf("usage: %s", form)
	}
	return nil
}

func requireString(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("--%s is required", name)
	}
	return nil
}
