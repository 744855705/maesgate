package server

import (
	"context"
	"net/http"
	"strings"
)

// roleLevel 是可比较的角色等级：architect 覆盖 executor 的全部权限，反向绝不成立。
type roleLevel int

const (
	roleNone roleLevel = iota
	roleExecutor
	roleArchitect

	// roleAny 表示两种角色都可调用。
	roleAny = roleExecutor
)

// 角色名，与事件流与日志口径一致。
const (
	RoleArchitect = "architect"
	RoleExecutor  = "executor"
)

// ctxKey 避免与其它包的同名 context key 冲突。
type ctxKey string

const roleCtxKey ctxKey = "maesgate.role"

// principalCtxKey 保存已认证节点/管理员的不可变身份快照，供归属与 Helper 鉴权使用。
const principalCtxKey ctxKey = "maesgate.principal"

// authPrincipal 是鉴权通过后写入请求上下文的身份；role 一律来自
// node_credentials.role，绝不读取可变的 agent_nodes.role。
type authPrincipal struct {
	level        roleLevel
	role         string
	credentialID string
	nodeID       string
	agentID      string
	admin        bool
}

func withPrincipal(ctx context.Context, p authPrincipal) context.Context {
	ctx = context.WithValue(ctx, roleCtxKey, p.level)
	return context.WithValue(ctx, principalCtxKey, p)
}

func principalOf(r *http.Request) (authPrincipal, bool) {
	if r == nil {
		return authPrincipal{}, false
	}
	p, ok := r.Context().Value(principalCtxKey).(authPrincipal)
	if !ok || p.level == roleNone {
		return authPrincipal{}, false
	}
	return p, true
}

// authenticate 仅认可 MaesGate 签发的节点访问令牌（Node Token，格式 mgn_<id>.<secret>），
// 不再接受旧版静态 architect.token / executor.token。
func (s *Server) authenticate(r *http.Request) (roleLevel, bool) {
	p, ok := s.authenticatePrincipal(r)
	return p.level, ok
}

// authenticatePrincipal 校验 Node Token，并以签发凭据表 node_credentials.role 作为权威角色。
func (s *Server) authenticatePrincipal(r *http.Request) (authPrincipal, bool) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return authPrincipal{}, false
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" || s.authSvc == nil {
		return authPrincipal{}, false
	}
	cred, node, err := s.authSvc.AuthenticateNodeToken(r.Context(), token)
	if err != nil {
		return authPrincipal{}, false
	}
	level := roleNone
	switch cred.Role {
	case RoleArchitect:
		level = roleArchitect
	case RoleExecutor:
		level = roleExecutor
	default:
		return authPrincipal{}, false
	}
	return authPrincipal{
		level:        level,
		role:         cred.Role,
		credentialID: cred.CredentialID,
		nodeID:       node.NodeID,
		agentID:      strings.TrimSpace(node.AgentID),
	}, true
}

// guard 包住 Agent 协议端点：只认 Node Token，先鉴权再校验最低角色等级。
func (s *Server) guard(min roleLevel, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticatePrincipal(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid node token")
			return
		}
		if p.level < min {
			// 执行器触碰 Architect 专用写端点：必须严格 403，不得降级成 401。
			writeError(w, http.StatusForbidden, "forbidden", "this endpoint requires an architect node token")
			return
		}
		fn(w, r.WithContext(withPrincipal(r.Context(), p)))
	}
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// guardWithUICookie 用于看板端点与人工运维操作：
//   - 带 Authorization 头时严格走 Node Token 鉴权（含 executor 越权 403）；
//   - 否则必须携带已登录的 Admin Session Cookie（写操作须带 X-CSRF-Token），不再放行回环免登。
func (s *Server) guardWithUICookie(min roleLevel, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			s.guard(min, fn)(w, r)
			return
		}
		sess, renewed, ok := s.adminSessionWithRenewal(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid admin session")
			return
		}
		if isMutatingMethod(r.Method) && !s.authSvc.VerifyCSRF(sess, strings.TrimSpace(r.Header.Get(csrfHeader))) {
			writeError(w, http.StatusForbidden, "csrf_invalid", "missing or invalid csrf token")
			return
		}
		if renewed {
			// 滑动续期命中后必须把新的持久化过期时间回写浏览器 Cookie。
			setAdminSessionCookie(w, sess)
		}
		p := authPrincipal{level: roleArchitect, role: RoleArchitect, admin: true}
		fn(w, r.WithContext(withPrincipal(r.Context(), p)))
	}
}

// guardLocalUI 统一收口到与 guardWithUICookie 相同的严格鉴权（Node Token 或 Admin Session），
// 彻底移除旧版回环免登绕过。
func (s *Server) guardLocalUI(min roleLevel, fn http.HandlerFunc) http.HandlerFunc {
	return s.guardWithUICookie(min, fn)
}

// matchesExecutor 判断认证节点的执行器身份（agent_id 或 node_id）是否等于 target。
func (p authPrincipal) matchesExecutor(target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	if id := strings.TrimSpace(p.agentID); id != "" && id == target {
		return true
	}
	if id := strings.TrimSpace(p.nodeID); id != "" && id == target {
		return true
	}
	return false
}

// isExecutorNode 表示当前请求来自 executor 角色的节点令牌（非管理员）。
func (p authPrincipal) isExecutorNode() bool {
	return !p.admin && p.role == RoleExecutor
}

// roleOf 返回当前请求的角色名，供审计事件与日志使用。
func roleOf(r *http.Request) string {
	if level, ok := r.Context().Value(roleCtxKey).(roleLevel); ok && level == roleArchitect {
		return RoleArchitect
	}
	return RoleExecutor
}
