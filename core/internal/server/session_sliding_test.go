package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	clusterauth "github.com/744855705/maesgate/core/internal/auth"
)

// doSessionRequest 携带指定 Cookie 发起请求并返回状态码、解析后的 JSON 与所有响应 Cookie。
func doSessionRequest(t *testing.T, h *harness, method, path, body string, cookie *http.Cookie) (int, map[string]any, []*http.Cookie) {
	t.Helper()
	var reader *bytes.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return resp.StatusCode, payload, resp.Cookies()
}

// loginSessionCookie 通过 /api/v1/auth/login 登录并返回服务端下发的完整会话 Cookie。
func loginSessionCookie(t *testing.T, h *harness, adminKey string) (*http.Cookie, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"username": "admin", "password": adminKey})
	code, payload, cookies := doSessionRequest(t, h, http.MethodPost, "/api/v1/auth/login", string(body), nil)
	if code != http.StatusOK {
		t.Fatalf("login status = %d, payload = %v", code, payload)
	}
	for _, c := range cookies {
		if c.Name == adminSessionCookie {
			return c, payload
		}
	}
	t.Fatalf("login did not return %s cookie", adminSessionCookie)
	return nil, nil
}

// findAdminSessionCookie 从响应 Cookie 列表中挑出会话 Cookie（不存在返回 nil）。
func findAdminSessionCookie(cookies []*http.Cookie) *http.Cookie {
	for _, c := range cookies {
		if c.Name == adminSessionCookie {
			return c
		}
	}
	return nil
}

// assertThirtyDayCookie 校验 Cookie 为持久化 HttpOnly Cookie，过期时间约为当前时间 + 30 天。
func assertThirtyDayCookie(t *testing.T, c *http.Cookie) {
	t.Helper()
	if c == nil {
		t.Fatal("expected refreshed admin session cookie, got none")
	}
	if !c.HttpOnly || c.Path != "/" {
		t.Fatalf("cookie flags mismatch: %+v", c)
	}
	const wantMaxAge = int(clusterauth.DefaultSessionTTL / time.Second)
	if c.MaxAge < wantMaxAge-10 || c.MaxAge > wantMaxAge {
		t.Fatalf("cookie MaxAge = %d, want ~%d (30d)", c.MaxAge, wantMaxAge)
	}
	wantExp := time.Now().UTC().Add(clusterauth.DefaultSessionTTL)
	if c.Expires.Before(wantExp.Add(-15*time.Second)) || c.Expires.After(wantExp.Add(15*time.Second)) {
		t.Fatalf("cookie Expires = %s, want ~%s", c.Expires.UTC(), wantExp)
	}
}

// setSessionRemaining 直接调整持久化会话的剩余有效期，模拟登录后经过 N 天、剩余 remaining 的会话。
func setSessionRemaining(t *testing.T, h *harness, sessionID string, remaining time.Duration) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := h.server.store.RenewAuthSession(ctx, sessionID, now.Format(time.RFC3339Nano), now.Add(remaining).Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("RenewAuthSession(seed): %v", err)
	}
}

// TestSessionSlidingLoginCookieThirtyDays 验证默认登录与中途重新登录均下发 30 天 Cookie 并顺延 30 天。
func TestSessionSlidingLoginCookieThirtyDays(t *testing.T) {
	h := newHarness(t)
	key := "sliding-http-key-1"
	if _, err := h.server.authSvc.InitAdminKey(context.Background(), key); err != nil {
		t.Fatalf("InitAdminKey: %v", err)
	}
	c1, p1 := loginSessionCookie(t, h, key)
	assertThirtyDayCookie(t, c1)
	exp1, err := time.Parse(time.RFC3339Nano, p1["expires_at"].(string))
	if err != nil {
		t.Fatalf("parse login expires_at: %v", err)
	}
	if diff := time.Until(exp1) - clusterauth.DefaultSessionTTL; diff < -10*time.Second || diff > 10*time.Second {
		t.Fatalf("first login expires_at = %s, want now+30d (diff=%s)", exp1, diff)
	}

	// 模拟 10 天后剩余 20 天的旧会话，中途重新登录签发新会话并顺延 30 天。
	setSessionRemaining(t, h, c1.Value, 20*24*time.Hour)
	c2, p2 := loginSessionCookie(t, h, key)
	assertThirtyDayCookie(t, c2)
	if c2.Value == c1.Value {
		t.Fatalf("re-login should issue a fresh session cookie")
	}
	exp2, err := time.Parse(time.RFC3339Nano, p2["expires_at"].(string))
	if err != nil {
		t.Fatalf("parse re-login expires_at: %v", err)
	}
	if !exp2.After(exp1) || time.Until(exp2) < clusterauth.DefaultSessionTTL-10*time.Second {
		t.Fatalf("re-login expires_at = %s, want > %s and ~now+30d", exp2, exp1)
	}
}

// TestSessionSlidingGuardAdminAndAuthStatusCookie 验证 guardAdmin 与 handleAuthStatus 在 renewed=true 时
// 同步刷新 Cookie（第 10/15 天活跃访问顺延满 30 天），而在 1 分钟节流窗口内不重复下发 Cookie。
func TestSessionSlidingGuardAdminAndAuthStatusCookie(t *testing.T) {
	h := newHarness(t)
	key := "sliding-http-key-2"
	if _, err := h.server.authSvc.InitAdminKey(context.Background(), key); err != nil {
		t.Fatalf("InitAdminKey: %v", err)
	}
	c, _ := loginSessionCookie(t, h, key)

	// ③ 1 分钟内连续访问：会话仍有效，但不重复触发 renewed，也不重复刷新 Cookie。
	code, payload, cookies := doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/nodes", "", c)
	if code != http.StatusOK {
		t.Fatalf("guardAdmin fresh access status = %d, payload=%v", code, payload)
	}
	if sc := findAdminSessionCookie(cookies); sc != nil {
		t.Fatalf("fresh session (<1m) guardAdmin should not refresh cookie, got %+v", sc)
	}
	code, payload, cookies = doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/status", "", c)
	if code != http.StatusOK || payload["authenticated"] != true {
		t.Fatalf("auth/status fresh access = (%d, %v), want authenticated=true", code, payload)
	}
	if sc := findAdminSessionCookie(cookies); sc != nil {
		t.Fatalf("fresh session (<1m) handleAuthStatus should not refresh cookie, got %+v", sc)
	}

	// ② 第 10 天活跃访问（剩余 20 天）：guardAdmin 续满 30 天并刷新 Cookie。
	setSessionRemaining(t, h, c.Value, 20*24*time.Hour)
	code, payload, cookies = doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/nodes", "", c)
	if code != http.StatusOK {
		t.Fatalf("day-10 guardAdmin status = %d, payload=%v", code, payload)
	}
	assertThirtyDayCookie(t, findAdminSessionCookie(cookies))

	// 模拟第 10 天续期后的 1 分钟内又发起请求，不应重复刷新 Cookie。
	_, _, cookies = doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/status", "", c)
	if sc := findAdminSessionCookie(cookies); sc != nil {
		t.Fatalf("within 1m after day-10 renewal, handleAuthStatus must not re-refresh cookie, got %+v", sc)
	}

	// ② 第 15 天活跃访问（剩余 15 天）：handleAuthStatus 续满 30 天并刷新 Cookie。
	setSessionRemaining(t, h, c.Value, 15*24*time.Hour)
	code, payload, cookies = doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/status", "", c)
	if code != http.StatusOK || payload["authenticated"] != true {
		t.Fatalf("day-15 auth/status = (%d, %v)", code, payload)
	}
	assertThirtyDayCookie(t, findAdminSessionCookie(cookies))
	if expStr, ok := payload["expires_at"].(string); !ok {
		t.Fatalf("auth/status missing expires_at: %v", payload)
	} else if exp, pErr := time.Parse(time.RFC3339Nano, expStr); pErr != nil || time.Until(exp) < clusterauth.DefaultSessionTTL-10*time.Second {
		t.Fatalf("auth/status returned expires_at = %s (err=%v), want ~now+30d", expStr, pErr)
	}

	// 持久化 TTL 仍保持原始 30 天，不发生递增漂移。
	sess, err := h.server.store.GetAuthSession(context.Background(), c.Value)
	if err != nil || sess.TTLSeconds != int64(clusterauth.DefaultSessionTTL/time.Second) {
		t.Fatalf("persisted TTLSeconds = %d err=%v, want %d", sess.TTLSeconds, err, int64(clusterauth.DefaultSessionTTL/time.Second))
	}
}

// TestSessionSlidingExpiredAndRevokedRejected 验证过期与已吊销会话不能续期，且不会下发新 Cookie。
func TestSessionSlidingExpiredAndRevokedRejected(t *testing.T) {
	h := newHarness(t)
	key := "sliding-http-key-3"
	if _, err := h.server.authSvc.InitAdminKey(context.Background(), key); err != nil {
		t.Fatalf("InitAdminKey: %v", err)
	}

	// ⑤-a 已过期会话。
	cExp, _ := loginSessionCookie(t, h, key)
	setSessionRemaining(t, h, cExp.Value, -time.Minute)
	code, _, cookies := doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/nodes", "", cExp)
	if code != http.StatusUnauthorized || findAdminSessionCookie(cookies) != nil {
		t.Fatalf("expired session guardAdmin = %d cookies=%v, want 401 and no cookie", code, cookies)
	}
	code, payload, cookies := doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/status", "", cExp)
	if code != http.StatusOK || payload["authenticated"] != false || findAdminSessionCookie(cookies) != nil {
		t.Fatalf("expired session auth/status = (%d, %v, cookies=%v), want authenticated=false and no cookie", code, payload, cookies)
	}

	// ⑤-b 已吊销会话。
	cRev, _ := loginSessionCookie(t, h, key)
	if err := h.server.authSvc.RevokeSession(context.Background(), cRev.Value); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	code, _, cookies = doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/nodes", "", cRev)
	if code != http.StatusUnauthorized || findAdminSessionCookie(cookies) != nil {
		t.Fatalf("revoked session guardAdmin = %d cookies=%v, want 401 and no cookie", code, cookies)
	}
	code, payload, cookies = doSessionRequest(t, h, http.MethodGet, "/api/v1/auth/status", "", cRev)
	if code != http.StatusOK || payload["authenticated"] != false || findAdminSessionCookie(cookies) != nil {
		t.Fatalf("revoked session auth/status = (%d, %v, cookies=%v), want authenticated=false and no cookie", code, payload, cookies)
	}
}
