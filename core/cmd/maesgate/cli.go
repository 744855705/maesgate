package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/daemon"
)

// 退出码：0 成功 / 1 运行错误 / 2 用法错误（124/125 为历史 watch 契约保留值）。
const (
	exitOK          = 0
	exitError       = 1
	exitUsage       = 2
	exitTimeout     = 124
	exitUnreachable = 125
)

// 角色名：决定 CLI 使用哪一份 Token。
const (
	roleArchitect = "architect"
	roleExecutor  = "executor"
)

// apiTimeout 是单次 CLI 请求的上限（合并等操作可能涉及 git 子进程）。
const apiTimeout = 60 * time.Second

// env 是 CLI 的运行期配置。
type env struct {
	home           string
	addr           string
	baseURL        string
	architectToken string
	executorToken  string
	architectID    string
}

// architectOverride 是本次 CLI 进程内 --architect 的覆盖值；run 每轮都会重置。
var architectOverride string

// effectiveArchitectID 返回 --architect 覆盖值，否则回退 MAESGATE_ARCHITECT_ID。
func effectiveArchitectID() string {
	if trimmed := strings.TrimSpace(architectOverride); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv("MAESGATE_ARCHITECT_ID"))
}

// extractArchitectFlag 从任意位置抽取全局 --architect，保证所有子命令统一支持身份覆盖。
func extractArchitectFlag(args []string) ([]string, string, error) {
	cleaned := make([]string, 0, len(args))
	architect := ""
	for i := 0; i < len(args); i++ {
		current := args[i]
		switch {
		case current == "--architect":
			if i+1 >= len(args) {
				return nil, "", errors.New("--architect requires a value")
			}
			architect = args[i+1]
			i++
		case strings.HasPrefix(current, "--architect="):
			architect = strings.TrimPrefix(current, "--architect=")
		default:
			cleaned = append(cleaned, current)
		}
	}
	return cleaned, strings.TrimSpace(architect), nil
}

// loadEnv 解析环境变量（2.0 已彻底移除静态双 Token，改用 MAESGATE_NODE_TOKEN）。
func loadEnv() (*env, error) {
	home := daemon.HomeDir()
	nodeToken := strings.TrimSpace(os.Getenv("MAESGATE_NODE_TOKEN"))
	return &env{
		home:           home,
		addr:           daemon.Addr(),
		baseURL:        daemon.BaseURL(),
		architectToken: nodeToken,
		executorToken:  nodeToken,
		architectID:    effectiveArchitectID(),
	}, nil
}

// client 按角色返回携带对应 Token 的 HTTP 客户端。
func (e *env) client(role string) *daemon.Client {
	var client *daemon.Client
	if role == roleArchitect {
		client = daemon.NewClient(e.baseURL, e.architectToken)
	} else {
		client = daemon.NewClient(e.baseURL, e.executorToken)
	}
	return withArchitectHeader(client, e.architectID)
}

// architectHeaderTransport 为 CLI 的每次后端请求附加 X-Maesgate-Architect 头。
// 通过包装 Transport 实现，避免修改 core/internal/daemon 的公共客户端。
type architectHeaderTransport struct {
	base      http.RoundTripper
	architect string
}

func (t *architectHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if strings.TrimSpace(t.architect) != "" {
		clone.Header.Set("X-Maesgate-Architect", t.architect)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// withArchitectHeader 在 architectID 非空时包装客户端 Transport。
func withArchitectHeader(client *daemon.Client, architectID string) *daemon.Client {
	if client == nil || strings.TrimSpace(architectID) == "" {
		return client
	}
	base := http.DefaultTransport
	if client.HTTP == nil {
		client.HTTP = &http.Client{Timeout: apiTimeout}
	} else if client.HTTP.Transport != nil {
		base = client.HTTP.Transport
	}
	client.HTTP.Transport = &architectHeaderTransport{base: base, architect: strings.TrimSpace(architectID)}
	return client
}

// token 按角色返回 Token 原文（SSE 等需要自行拼 Authorization 的场景）。
func (e *env) token(role string) string {
	if role == roleArchitect {
		return e.architectToken
	}
	return e.executorToken
}

// ensureServer 在服务未存活时自拉起守护进程（可用 MAESGATE_NO_AUTOSTART=1 关闭）。
func (e *env) ensureServer(ctx context.Context) error {
	if daemon.ProbeHealth(ctx, e.baseURL) {
		return nil
	}
	if daemon.AutoStartDisabled() {
		return fmt.Errorf("maesgate server is not reachable at %s (autostart disabled)", e.baseURL)
	}
	// MAESGATE_URL 与 MAESGATE_ADDR 指向不同实例时绝不擅自拉起，避免把请求打到另一个进程。
	if strings.TrimSuffix(e.baseURL, "/") != daemon.BaseURLForAddr(e.addr) {
		return fmt.Errorf("maesgate server is not reachable at %s (MAESGATE_URL differs from MAESGATE_ADDR, refusing to autostart)", e.baseURL)
	}
	if err := daemon.EnsureDaemon(ctx, e.home, e.addr); err != nil {
		return err
	}
	return nil
}

// printJSON 输出缩进 JSON（成功路径的唯一 stdout 内容）。
func printJSON(value any) int {
	if format := effectiveFormat(); format != "json" {
		return printFormatted(value, format)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fail(fmt.Errorf("encode output: %w", err))
	}
	return exitOK
}

// fail 把错误以 JSON 打到 stderr，保持 stdout 始终是纯 JSON 结果。
func fail(err error) int {
	payload := map[string]any{"ok": false, "error": err.Error()}
	raw, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		fmt.Fprintln(os.Stderr, "maesgate: "+err.Error())
		return exitError
	}
	fmt.Fprintln(os.Stderr, string(raw))
	return exitError
}

// newCommand 创建静默的 FlagSet（用法错误由本包统一输出 JSON）。
func newCommand(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parseArgs 把位置参数与 flag 分离，允许 `maesgate auth node approve N1` 这种混排。
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	positional := make([]string, 0, len(args))
	flags := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		current := args[i]
		if !strings.HasPrefix(current, "-") || current == "-" {
			positional = append(positional, current)
			continue
		}
		flags = append(flags, current)
		if strings.Contains(current, "=") {
			continue
		}
		definition := fs.Lookup(strings.TrimLeft(current, "-"))
		if definition == nil {
			// 未知 flag 交给 Parse 统一报错，这里不猜它是否带值。
			continue
		}
		if boolFlag, ok := definition.Value.(interface{ IsBoolFlag() bool }); ok && boolFlag.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	if err := fs.Parse(flags); err != nil {
		return nil, fmt.Errorf("parse flags: %w", err)
	}
	return positional, nil
}

// requirePositional 校验位置参数个数。
func requirePositional(pos []string, count int, usage string) error {
	if len(pos) != count {
		return fmt.Errorf("usage: %s", usage)
	}
	return nil
}

// escapePath 对 URL 路径段做转义。
func escapePath(value string) string { return url.PathEscape(strings.TrimSpace(value)) }

// withTimeout 构造一次请求上下文。
func withTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), apiTimeout)
}

// callAndPrint 是所有「一次 HTTP 调用 + 打印 JSON」运维子命令的公共骨架。
func callAndPrint(role, method, path string, body any) int {
	return callAndPrintWithTimeout(role, method, path, body, apiTimeout)
}

// callAndPrintWithTimeout 允许长阻塞同步命令使用高于默认 60s 的客户端超时。
func callAndPrintWithTimeout(role, method, path string, body any, timeout time.Duration) int {
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	if timeout <= 0 {
		timeout = apiTimeout
	}
	ensureCtx, ensureCancel := withTimeout()
	ensureErr := e.ensureServer(ensureCtx)
	ensureCancel()
	if ensureErr != nil {
		return fail(ensureErr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out any
	if err := e.client(role).WithTimeout(timeout).Call(ctx, method, path, body, &out); err != nil {
		return fail(err)
	}
	return printJSON(out)
}
