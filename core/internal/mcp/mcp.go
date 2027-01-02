// Package mcp 实现分角色的 stdio JSON-RPC 2.0 MCP Server。
//
// 协议面只做薄封装：MCP 工具一一映射到 127.0.0.1 的 HTTP API，鉴权仍由
// architect.token / executor.token 决定。因此「执行器看不到审批工具」是双保险：
// 工具集根本不暴露，即使被手工构造调用也会被服务端 403 拦下。
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/daemon"
)

// Role 决定暴露哪一套工具集。
type Role string

const (
	RoleArchitect Role = "architect"
	RoleExecutor  Role = "executor"

	protocolVersion = "2024-11-05"
	serverName      = "maesgate-mcp"

	jsonrpcParseError     = -32700
	jsonrpcMethodNotFound = -32601
	jsonrpcInvalidParams  = -32602
)

// tool 是一个 MCP 工具的完整定义。
type tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	handler     func(ctx context.Context, args json.RawMessage) (any, error)
}

// toolSpec 是 tools/list 的返回结构。
type toolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Target 保存单次 MCP 后端调用所需的 Hub 地址与节点令牌。
type Target struct {
	BaseURL string
	Token   string
}

// HubSummary 描述本机已绑定的单个 Hub 及其对当前节点的授权状态（供 list_hubs 展示）。
type HubSummary struct {
	HubID      string `json:"hub_id"`
	Alias      string `json:"alias"`
	URL        string `json:"url"`
	Authorized bool   `json:"authorized"`
	NodeID     string `json:"node_id,omitempty"`
}

// TargetResolver 在每次工具调用时动态解析目标 Hub 与授权令牌，
// 使 MCP 进程在未绑定 Hub 或待授权时仍能保持存活并在授权完成后热生效；
// 可通过 HubFromContext(ctx) 读取本次工具调用显式传入的 hub 参数。
type TargetResolver func(ctx context.Context) (Target, error)

// HubLister 列出本机 maesgate-agent 已绑定的全部 Hub（不发起远端调用）。
type HubLister func(ctx context.Context) ([]HubSummary, error)

type mcpHubContextKey struct{}

// HubFromContext 返回当前 MCP 工具调用显式传入的目标 Hub（别名或 hub_id）；未传返回空串。
func HubFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(mcpHubContextKey{}).(string)
	return strings.TrimSpace(v)
}

func withMCPHub(ctx context.Context, hub string) context.Context {
	trimmed := strings.TrimSpace(hub)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, mcpHubContextKey{}, trimmed)
}

// Server 是 stdio MCP 服务端。
type Server struct {
	role      Role
	client    *daemon.Client
	resolver  TargetResolver
	hubLister HubLister
	in        io.Reader
	out       io.Writer
	tools     []tool
}

// New 构造分角色 MCP Server；token 由调用方按角色选择。
func New(role Role, baseURL, token string, in io.Reader, out io.Writer) (*Server, error) {
	return NewWithArchitect(role, baseURL, token, "", in, out)
}

// NewWithArchitect 构造分角色 MCP Server，并把架构师身份透传到每次后端 HTTP 调用。
func NewWithArchitect(role Role, baseURL, token, architect string, in io.Reader, out io.Writer) (*Server, error) {
	return newServer(role, baseURL, token, architect, nil, in, out)
}

// NewWithResolver 构造动态解析 Hub 与节点令牌的分角色 MCP Server。
func NewWithResolver(role Role, architect string, resolver TargetResolver, in io.Reader, out io.Writer) (*Server, error) {
	if resolver == nil {
		return nil, fmt.Errorf("mcp: resolver is required")
	}
	return newServer(role, "", "", architect, resolver, in, out)
}

func newServer(role Role, baseURL, token, architect string, resolver TargetResolver, in io.Reader, out io.Writer) (*Server, error) {
	switch role {
	case RoleArchitect, RoleExecutor:
	default:
		return nil, fmt.Errorf("mcp: unsupported role %q (want architect or executor)", role)
	}
	client := daemon.NewClient(baseURL, token)
	base := http.DefaultTransport
	if client.HTTP == nil {
		client.HTTP = &http.Client{}
	} else if client.HTTP.Transport != nil {
		base = client.HTTP.Transport
	}
	var transport http.RoundTripper = &requestIDTransport{base: base}
	if trimmed := strings.TrimSpace(architect); trimmed != "" {
		transport = &architectTransport{base: transport, architect: trimmed}
	}
	client.HTTP.Transport = transport
	server := &Server{
		role:     role,
		client:   client,
		resolver: resolver,
		in:       in,
		out:      out,
	}
	server.tools = append(server.tools, server.architectTools()...)
	server.tools = append(server.tools, server.v3ArchitectTools()...)
	if role == RoleExecutor {
		server.tools = append(server.executorTools(), server.v3ExecutorTools()...)
	}
	return server, nil
}

// architectTransport 为 MCP 后端调用附加 X-Maesgate-Architect 头。
type architectTransport struct {
	base      http.RoundTripper
	architect string
}

func (t *architectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("X-Maesgate-Architect", t.architect)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// requestIDTransport 为每个写请求自动附带 X-Request-Id 幂等键（已显式指定则保留）。
type requestIDTransport struct {
	base http.RoundTripper
}

func (t *requestIDTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if isMCPMutatingMethod(req.Method) && strings.TrimSpace(clone.Header.Get("X-Request-Id")) == "" {
		clone.Header.Set("X-Request-Id", newMCPRequestID())
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func isMCPMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// newMCPRequestID 生成 16 字节随机 hex 幂等键。
func newMCPRequestID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("mcp-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// SetHubLister 注入本机 Hub 列表查询函数，并注册 list_hubs 工具供每次调用前显式选 Hub。
func (s *Server) SetHubLister(lister HubLister) {
	s.hubLister = lister
	if lister == nil {
		return
	}
	for _, t := range s.tools {
		if t.Name == "list_hubs" {
			return
		}
	}
	s.tools = append([]tool{s.listHubsTool()}, s.tools...)
}

func (s *Server) listHubsTool() tool {
	return tool{
		Name:        "list_hubs",
		Description: "列出本机 maesgate-agent 已绑定的全部 Hub（别名、URL、当前角色授权状态）。不设默认 Hub：架构师每次使用 Skill 时须先调用本工具让用户选定目标 Hub，并在后续每次工具调用中显式传入 hub 参数。",
		InputSchema: jsonObject(map[string]any{}),
		handler: func(ctx context.Context, _ json.RawMessage) (any, error) {
			if s.hubLister == nil {
				return nil, fmt.Errorf("mcp: hub lister is unavailable")
			}
			hubs, err := s.hubLister(ctx)
			if err != nil {
				return nil, err
			}
			if hubs == nil {
				hubs = []HubSummary{}
			}
			return map[string]any{
				"ok":   true,
				"hubs": hubs,
				"hint": "不设默认 Hub；请由用户选定目标 Hub 后，在后续每次工具调用中显式传入 hub 参数（别名或 hub_id）。",
			}, nil
		},
	}
}

// Tools 返回当前角色暴露的工具名（供 CLI 自检与测试断言）。
func (s *Server) Tools() []string {
	names := make([]string, 0, len(s.tools))
	for _, t := range s.tools {
		names = append(names, t.Name)
	}
	return names
}

// rpcRequest / rpcResponse 是 JSON-RPC 2.0 的最小实现。
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve 逐行读取 stdin，处理请求直到 EOF。
func (s *Server) Serve(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	encoder := json.NewEncoder(s.out)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if writeErr := encoder.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: jsonrpcParseError, Message: "parse error: " + err.Error()},
			}); writeErr != nil {
				return writeErr
			}
			continue
		}
		response, respond := s.handle(ctx, req)
		if !respond {
			continue
		}
		if err := encoder.Encode(response); err != nil {
			return fmt.Errorf("mcp: write response: %w", err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("mcp: read stdin: %w", err)
	}
	return nil
}

// handle 分派单个 JSON-RPC 请求；通知类消息不产生响应。
func (s *Server) handle(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	respond := func(result any, rpcErr *rpcError) (rpcResponse, bool) {
		if isNotification {
			return rpcResponse{}, false
		}
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}, true
	}

	switch req.Method {
	case "initialize":
		return respond(map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": serverName, "version": daemon.Version},
			"role":            string(s.role),
		}, nil)
	case "notifications/initialized", "initialized", "notifications/cancelled":
		return rpcResponse{}, false
	case "ping":
		return respond(map[string]any{}, nil)
	case "tools/list":
		return respond(map[string]any{"tools": s.toolSpecs()}, nil)
	case "tools/call":
		return respond(s.callTool(ctx, req.Params))
	}
	return respond(nil, &rpcError{Code: jsonrpcMethodNotFound, Message: "method not found: " + req.Method})
}

// toolSpecs 返回当前角色的工具清单；动态解析模式下自动为所有远端工具注入可选/显式 hub 参数。
func (s *Server) toolSpecs() []toolSpec {
	specs := make([]toolSpec, 0, len(s.tools))
	for _, t := range s.tools {
		schema := t.InputSchema
		if s.resolver != nil && t.Name != "list_hubs" {
			schema = injectHubSchemaProperty(schema)
		}
		specs = append(specs, toolSpec{Name: t.Name, Description: t.Description, InputSchema: schema})
	}
	return specs
}

func injectHubSchemaProperty(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return raw
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || props == nil {
		props = map[string]any{}
		schema["properties"] = props
	}
	if _, exists := props["hub"]; !exists {
		props["hub"] = strProp("目标 Hub 别名或 hub_id（不设默认 Hub；架构师调用时必填，请先调用 list_hubs 由用户选定）")
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return raw
	}
	return encoded
}

// extractHubArgument 从 tools/call 的 arguments JSON 中剥离顶层 hub 字段并透传剩余参数。
func extractHubArgument(raw json.RawMessage) (string, json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" || trimmed[0] != '{' {
		return "", raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return "", raw
	}
	rawHub, exists := obj["hub"]
	if !exists {
		return "", raw
	}
	var hub string
	if err := json.Unmarshal(rawHub, &hub); err != nil {
		return "", raw
	}
	delete(obj, "hub")
	cleaned, err := json.Marshal(obj)
	if err != nil {
		return strings.TrimSpace(hub), raw
	}
	return strings.TrimSpace(hub), cleaned
}

// callTool 执行 tools/call。
func (s *Server) callTool(ctx context.Context, rawParams json.RawMessage) (any, *rpcError) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, &rpcError{Code: jsonrpcInvalidParams, Message: "invalid params: " + err.Error()}
	}
	for _, t := range s.tools {
		if t.Name != params.Name {
			continue
		}
		callCtx := ctx
		callArgs := params.Arguments
		if t.Name != "list_hubs" {
			if hub, cleaned := extractHubArgument(params.Arguments); hub != "" {
				callCtx = withMCPHub(ctx, hub)
				callArgs = cleaned
			}
		}
		value, err := t.handler(callCtx, callArgs)
		if err != nil {
			return toolErrorContent(err), nil
		}
		return toolTextContent(value), nil
	}
	return nil, &rpcError{Code: jsonrpcMethodNotFound, Message: "unknown tool: " + params.Name}
}

// toolTextContent 把工具结果包成 MCP 文本内容（JSON 文本，便于 Agent 直读）。
func toolTextContent(value any) map[string]any {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("marshal result: %v", err)}},
			"isError": true,
		}
	}
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(raw)}},
	}
}

// toolErrorContent 把调用失败如实回给 MCP 客户端（isError=true），绝不静默吞错。
func toolErrorContent(err error) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": err.Error()}},
		"isError": true,
	}
}

// jsonObject 构造 object 类型的 inputSchema。
func jsonObject(properties map[string]any, required ...string) json.RawMessage {
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return json.RawMessage("{\"type\":\"object\"}")
	}
	return raw
}

// strProp / arrayProp 是 inputSchema 的属性构造助手。
func strProp(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func arrayProp(description string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": description,
		"items":       map[string]any{"type": "string"},
	}
}

// numProp 是数值属性的构造助手（上限阈值等整型入参）。
func numProp(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

// decodeArgs 把工具参数解成结构体；空参数视为零值。
func decodeArgs(raw json.RawMessage, out any) error {
	if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// requiredString 校验必填字符串参数。
func (s *Server) requiredString(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("missing required argument %q", name)
	}
	return nil
}

// pathEscape 对 URL 路径段做最小必要转义（ID 只含字母数字与连字符，但仍统一走此函数）。
func pathEscape(value string) string {
	return strings.ReplaceAll(strings.TrimSpace(value), " ", "%20")
}

// callWithHeaders 在角色令牌基础上附加自定义请求头（如 X-Request-Id）发起一次
// Hub HTTP 调用，并反序列化 2xx JSON 响应。
func (s *Server) callWithHeaders(ctx context.Context, method, path string, body any, headers map[string]string, timeout time.Duration) (any, error) {
	return s.doMCPCall(ctx, method, path, body, headers, timeout, true)
}

// callAdminWithHeaders 发起人工管理员端点调用：不带 Node Token，只带 headers。
func (s *Server) callAdminWithHeaders(ctx context.Context, method, path string, body any, headers map[string]string, timeout time.Duration) (any, error) {
	return s.doMCPCall(ctx, method, path, body, headers, timeout, false)
}

func (s *Server) doMCPCall(ctx context.Context, method, path string, body any, headers map[string]string, timeout time.Duration, withToken bool) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	baseURL := s.client.BaseURL
	token := s.client.Token
	if s.resolver != nil {
		target, resolveErr := s.resolver(reqCtx)
		if resolveErr != nil {
			return nil, resolveErr
		}
		baseURL = target.BaseURL
		token = target.Token
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, fmt.Errorf("mcp: Hub 地址未配置，请先在 maesgate-agent 本机设置绑定 Hub")
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("mcp: encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, strings.TrimRight(baseURL, "/")+path, reader)
	if err != nil {
		return nil, fmt.Errorf("mcp: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withToken && token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, value := range headers {
		if strings.TrimSpace(value) != "" {
			req.Header.Set(key, value)
		}
	}
	httpClient := s.client.HTTP
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	clientCopy := *httpClient
	clientCopy.Timeout = timeout
	resp, err := clientCopy.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("mcp: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &daemon.APIError{Status: resp.StatusCode, Body: string(raw)}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("mcp: decode response: %w", err)
	}
	return out, nil
}
