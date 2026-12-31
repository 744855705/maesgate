// Package auth implements MaesGate's domain-free cluster authentication engine:
// Admin Key + Admin Session (with CSRF), Node Token (mgn_<id>.<secret>),
// one-time Pairing Codes, scoped one-time merge grants, memory rate limiting,
// and audit logging using only the Go standard library and SQLite.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/db"
)

const (
	DefaultAdminID     = "admin"
	DefaultSessionTTL  = 30 * 24 * time.Hour
	DefaultPairingTTL  = 10 * time.Minute
	hashIterations     = 60000
	nodeTokenPrefix    = "mgn_"
	pairingCodePrefix  = "mgp_"
	mergeGrantPrefix   = "mgg_"
	pendingTokenPrefix = "mgw_"
)

var (
	ErrAdminNotInitialized     = errors.New("auth: admin key not initialized")
	ErrInvalidCredentials      = errors.New("auth: invalid credentials")
	ErrSessionExpired          = errors.New("auth: session expired or revoked")
	ErrTokenRevoked            = errors.New("auth: node token revoked or expired")
	ErrPairingCodeInvalid      = errors.New("auth: pairing code invalid, expired, or already used")
	ErrInvalidRole             = errors.New("auth: invalid role")
	ErrAdminAlreadyInitialized = errors.New("auth: admin key already initialized")
	ErrNodeIdentityConflict    = errors.New("auth: existing node identity cannot be changed by hello")
)

type Service struct {
	store *db.Store
	now   func() time.Time
}

func NewService(store *db.Store) *Service {
	return &Service{
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func randomBase64URL(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// pbkdf2SHA256 derives a 32-byte key using PBKDF2-HMAC-SHA256 (stdlib only).
func pbkdf2SHA256(password, salt []byte, iter int) []byte {
	prf := func(msg []byte) []byte {
		m := hmac.New(sha256.New, password)
		m.Write(msg)
		return m.Sum(nil)
	}
	var block [4]byte
	block[3] = 1
	u := prf(append(append([]byte{}, salt...), block[:]...))
	out := make([]byte, len(u))
	copy(out, u)
	for i := 1; i < iter; i++ {
		u = prf(u)
		for j := range out {
			out[j] ^= u[j]
		}
	}
	return out
}

func hashSecretSalted(raw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2SHA256([]byte(raw), salt, hashIterations)
	return fmt.Sprintf("pbkdf2$sha256$%d$%s$%s",
		hashIterations,
		hex.EncodeToString(salt),
		hex.EncodeToString(dk),
	), nil
}

func verifySecretSalted(raw, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "pbkdf2" || parts[1] != "sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[2])
	if err != nil || iter <= 0 {
		return false
	}
	salt, err := hex.DecodeString(parts[3])
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(parts[4])
	if err != nil {
		return false
	}
	actual := pbkdf2SHA256([]byte(raw), salt, iter)
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

func hashOpaqueSHA256(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func shortFingerprint(raw string) string {
	return hashOpaqueSHA256(raw)[:16]
}

// InitAdminKey initializes or resets the Admin Key, storing only its salted hash.
func (s *Service) InitAdminKey(ctx context.Context, rawKey string) (string, error) {
	key := strings.TrimSpace(rawKey)
	if key == "" {
		gen, err := randomBase64URL(24)
		if err != nil {
			return "", err
		}
		key = "mga_" + gen
	}
	hash, err := hashSecretSalted(key)
	if err != nil {
		return "", err
	}
	if err := s.store.UpsertAdminAuth(ctx, db.AdminAuth{
		AdminID:   DefaultAdminID,
		KeyHash:   hash,
		UpdatedAt: s.now().Format(time.RFC3339Nano),
	}); err != nil {
		return "", err
	}
	// 重置管理员密码必须同步吊销全部既有 auth_sessions，旧 Cookie 立即失效。
	if _, err := s.store.RevokeAllAuthSessions(ctx, s.now().Format(time.RFC3339Nano)); err != nil {
		return "", err
	}
	_ = s.RecordAudit(ctx, "system", DefaultAdminID, "admin_key_init", DefaultAdminID, nil)
	return key, nil
}

// InitAdminKeyOnce atomically initializes the Admin Key only when none exists.
// Concurrent or repeated first-time setup calls fail with ErrAdminAlreadyInitialized
// and never overwrite an existing credential.
func (s *Service) InitAdminKeyOnce(ctx context.Context, rawKey string) (string, error) {
	key := strings.TrimSpace(rawKey)
	if key == "" {
		gen, err := randomBase64URL(24)
		if err != nil {
			return "", err
		}
		key = "mga_" + gen
	}
	hash, err := hashSecretSalted(key)
	if err != nil {
		return "", err
	}
	created, err := s.store.CreateAdminAuthIfAbsent(ctx, db.AdminAuth{
		AdminID:   DefaultAdminID,
		KeyHash:   hash,
		UpdatedAt: s.now().Format(time.RFC3339Nano),
	})
	if err != nil {
		return "", err
	}
	if !created {
		return "", ErrAdminAlreadyInitialized
	}
	_ = s.RecordAudit(ctx, "system", DefaultAdminID, "admin_key_init", DefaultAdminID, nil)
	return key, nil
}

func (s *Service) IsAdminInitialized(ctx context.Context) (bool, error) {
	_, err := s.store.GetAdminAuth(ctx, DefaultAdminID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) VerifyAdminKey(ctx context.Context, rawKey string) (bool, error) {
	rec, err := s.store.GetAdminAuth(ctx, DefaultAdminID)
	if errors.Is(err, db.ErrNotFound) {
		return false, ErrAdminNotInitialized
	}
	if err != nil {
		return false, err
	}
	return verifySecretSalted(strings.TrimSpace(rawKey), rec.KeyHash), nil
}

func (s *Service) LoginAdmin(ctx context.Context, rawKey string, ttl time.Duration) (db.AuthSession, error) {
	ok, err := s.VerifyAdminKey(ctx, rawKey)
	if err != nil {
		return db.AuthSession{}, err
	}
	if !ok {
		_ = s.RecordAudit(ctx, "admin", DefaultAdminID, "admin_login_failed", DefaultAdminID, nil)
		return db.AuthSession{}, ErrInvalidCredentials
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	sid, err := randomHex(24)
	if err != nil {
		return db.AuthSession{}, err
	}
	csrf, err := randomHex(24)
	if err != nil {
		return db.AuthSession{}, err
	}
	now := s.now()
	ttlSeconds := int64(ttl / time.Second)
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	sess := db.AuthSession{
		SessionID:  sid,
		AdminID:    DefaultAdminID,
		CSRFToken:  csrf,
		CreatedAt:  now.Format(time.RFC3339Nano),
		ExpiresAt:  now.Add(ttl).Format(time.RFC3339Nano),
		LastSeenAt: now.Format(time.RFC3339Nano),
		TTLSeconds: ttlSeconds,
	}
	if err := s.store.CreateAuthSession(ctx, sess); err != nil {
		return db.AuthSession{}, err
	}
	_ = s.RecordAudit(ctx, "admin", DefaultAdminID, "admin_login", sid, nil)
	return sess, nil
}

func (s *Service) ValidateSession(ctx context.Context, sessionID string) (db.AuthSession, error) {
	sess, _, err := s.ValidateSessionWithRenewal(ctx, sessionID)
	return sess, err
}

// ValidateSessionWithRenewal 校验会话并报告本次是否触发了滑动续期。
func (s *Service) ValidateSessionWithRenewal(ctx context.Context, sessionID string) (db.AuthSession, bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return db.AuthSession{}, false, ErrSessionExpired
	}
	sess, err := s.store.GetAuthSession(ctx, sessionID)
	if errors.Is(err, db.ErrNotFound) {
		return db.AuthSession{}, false, ErrSessionExpired
	}
	if err != nil {
		return db.AuthSession{}, false, err
	}
	if sess.RevokedAt != "" {
		return db.AuthSession{}, false, ErrSessionExpired
	}
	now := s.now()
	exp, err := time.Parse(time.RFC3339Nano, sess.ExpiresAt)
	if err != nil || !exp.After(now) {
		return db.AuthSession{}, false, ErrSessionExpired
	}
	nowStr := now.Format(time.RFC3339Nano)
	// 滑动续期：按登录时持久化的原始 TTL 续期（长于默认值则夹到 DefaultSessionTTL），
	// 只要距上次过期基准推进达到最小写库节流阈值（1 分钟）即续满一个周期；
	// 新建或刚续期的会话（时间差 < 1 分钟）不重复写 expires_at，历史会话未记录 TTL 时按 expires-created 推导，
	// 全程不会因反复续期把 TTL 越推越大。
	renewalTTL := time.Duration(sess.TTLSeconds) * time.Second
	if renewalTTL <= 0 {
		if created, cErr := time.Parse(time.RFC3339Nano, sess.CreatedAt); cErr == nil {
			renewalTTL = exp.Sub(created)
		}
	}
	if renewalTTL > DefaultSessionTTL {
		renewalTTL = DefaultSessionTTL
	}
	renewed := false
	if renewalTTL >= time.Minute && now.Add(renewalTTL).Sub(exp) >= time.Minute {
		newExp := now.Add(renewalTTL).Format(time.RFC3339Nano)
		if rErr := s.store.RenewAuthSession(ctx, sessionID, nowStr, newExp); rErr == nil {
			sess.ExpiresAt = newExp
			sess.LastSeenAt = nowStr
			renewed = true
		}
	}
	if !renewed {
		_ = s.store.TouchAuthSession(ctx, sessionID, nowStr)
		sess.LastSeenAt = nowStr
	}
	return sess, renewed, nil
}

func (s *Service) VerifyCSRF(sess db.AuthSession, token string) bool {
	if sess.CSRFToken == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sess.CSRFToken), []byte(token)) == 1
}

func (s *Service) RevokeSession(ctx context.Context, sessionID string) error {
	if err := s.store.RevokeAuthSession(ctx, sessionID, s.now().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	_ = s.RecordAudit(ctx, "admin", DefaultAdminID, "session_revoke", sessionID, nil)
	return nil
}

func (s *Service) ListActiveSessions(ctx context.Context) ([]db.AuthSession, error) {
	return s.store.ListActiveAuthSessions(ctx, s.now().Format(time.RFC3339Nano))
}

func (s *Service) RecordAudit(ctx context.Context, actorType, actorID, action, target string, detail map[string]any) error {
	raw := "{}"
	if len(detail) > 0 {
		if b, err := json.Marshal(detail); err == nil {
			raw = string(b)
		}
	}
	return s.store.AppendAuthAuditLog(ctx, db.AuthAuditLog{
		ActorType:  actorType,
		ActorID:    actorID,
		Action:     action,
		Target:     target,
		DetailJSON: raw,
		CreatedAt:  s.now().Format(time.RFC3339Nano),
	})
}
