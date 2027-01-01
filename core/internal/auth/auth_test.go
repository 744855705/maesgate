package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/db"
)

func openTestService(t *testing.T) (*Service, *db.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "maesgate.db")
	store, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return NewService(store), store, dbPath
}

func TestAdminKeySessionAndNoPlaintextInDB(t *testing.T) {
	ctx := context.Background()
	svc, _, dbPath := openTestService(t)

	if _, err := svc.LoginAdmin(ctx, "anything", time.Hour); err != ErrAdminNotInitialized {
		t.Fatalf("expected ErrAdminNotInitialized, got %v", err)
	}
	adminKey, err := svc.InitAdminKey(ctx, "")
	if err != nil || !strings.HasPrefix(adminKey, "mga_") {
		t.Fatalf("InitAdminKey = (%q, %v)", adminKey, err)
	}
	if _, err := svc.LoginAdmin(ctx, "wrong-key", time.Hour); err != ErrInvalidCredentials {
		t.Fatalf("expected ErrInvalidCredentials, got %v", err)
	}
	sess, err := svc.LoginAdmin(ctx, adminKey, time.Hour)
	if err != nil || sess.SessionID == "" || sess.CSRFToken == "" {
		t.Fatalf("LoginAdmin = (%+v, %v)", sess, err)
	}
	if !svc.VerifyCSRF(sess, sess.CSRFToken) || svc.VerifyCSRF(sess, "bad") {
		t.Fatalf("CSRF check failed")
	}
	if _, err := svc.ValidateSession(ctx, sess.SessionID); err != nil {
		t.Fatalf("ValidateSession: %v", err)
	}

	// Expired session rejected
	now := time.Now().UTC()
	svc.now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, err := svc.ValidateSession(ctx, sess.SessionID); err != ErrSessionExpired {
		t.Fatalf("expected ErrSessionExpired, got %v", err)
	}
	svc.now = func() time.Time { return now }

	// Revoke session
	if err := svc.RevokeSession(ctx, sess.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if _, err := svc.ValidateSession(ctx, sess.SessionID); err != ErrSessionExpired {
		t.Fatalf("expected ErrSessionExpired after revoke, got %v", err)
	}

	// Plaintext Admin Key must not appear in DB file
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile db: %v", err)
	}
	if strings.Contains(string(rawDB), adminKey) {
		t.Fatalf("plaintext admin key leaked into SQLite database")
	}
}

func TestNodeTokenApproveRotateRevokeAndPairingConcurrency(t *testing.T) {
	ctx := context.Background()
	svc, store, dbPath := openTestService(t)

	node, pending, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "exec-1", Role: "executor", HostApp: "dsh", Hostname: "host1",
	})
	if err != nil || node.Status != "pending" || !strings.HasPrefix(pending, pendingTokenPrefix) {
		t.Fatalf("RegisterNodeHello = (%+v, %q, %v)", node, pending, err)
	}

	// Channel A: Approve
	tok1, cred1, err := svc.ApproveNode(ctx, "exec-1", "admin", time.Hour)
	if err != nil || !strings.HasPrefix(tok1, nodeTokenPrefix) || cred1.Fingerprint == "" {
		t.Fatalf("ApproveNode = (%q, %+v, %v)", tok1, cred1, err)
	}
	if _, gotNode, err := svc.AuthenticateNodeToken(ctx, tok1); err != nil || gotNode.NodeID != "exec-1" {
		t.Fatalf("AuthenticateNodeToken tok1 = (%+v, %v)", gotNode, err)
	}

	// Rotate: old token must fail immediately
	tok2, _, err := svc.RotateNodeToken(ctx, "exec-1", "admin", time.Hour)
	if err != nil || tok2 == tok1 {
		t.Fatalf("RotateNodeToken = (%q, %v)", tok2, err)
	}
	if _, _, err := svc.AuthenticateNodeToken(ctx, tok1); err != ErrTokenRevoked {
		t.Fatalf("old token should be revoked, got %v", err)
	}
	if _, _, err := svc.AuthenticateNodeToken(ctx, tok2); err != nil {
		t.Fatalf("rotated token should work, got %v", err)
	}

	// Revoke: immediate 401/ErrTokenRevoked
	if err := svc.RevokeNode(ctx, "exec-1", "admin"); err != nil {
		t.Fatalf("RevokeNode: %v", err)
	}
	if _, _, err := svc.AuthenticateNodeToken(ctx, tok2); err != ErrTokenRevoked {
		t.Fatalf("revoked node token should fail, got %v", err)
	}

	// Channel B: Concurrent Pairing Code double-spend prevention
	code, _, err := svc.CreatePairingCode(ctx, "exec-1", "executor", "admin", 5*time.Minute)
	if err != nil || !strings.HasPrefix(code, pairingCodePrefix) {
		t.Fatalf("CreatePairingCode = (%q, %v)", code, err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := svc.ExchangePairingCode(ctx, code, "exec-1", time.Hour); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent pairing code win, got %d", wins.Load())
	}

	// Merge grant concurrent single-use
	if err := store.CreateMergeTask(ctx, db.MergeTask{
		MergeTaskID: "mt-race", SourceTaskID: "T1", GroupID: "G1",
		SourceTaskBranch: "maesgate/G1/task/T1", TargetBaseBranch: "main", TaskBaseCommit: "abc",
	}); err != nil {
		t.Fatalf("CreateMergeTask: %v", err)
	}
	grant, err := svc.IssueMergeGrant(ctx, "mt-race")
	if err != nil || !strings.HasPrefix(grant, mergeGrantPrefix) {
		t.Fatalf("IssueMergeGrant = (%q, %v)", grant, err)
	}
	var grantWins atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := svc.ConsumeMergeGrant(ctx, "mt-race", grant); err == nil && ok {
				grantWins.Add(1)
			}
		}()
	}
	wg.Wait()
	if grantWins.Load() != 1 {
		t.Fatalf("expected exactly 1 merge grant consumption, got %d", grantWins.Load())
	}

	// Verify no plaintext secrets in DB
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile db: %v", err)
	}
	for name, secret := range map[string]string{
		"tok1": tok1, "tok2": tok2, "code": code, "grant": grant,
	} {
		if strings.Contains(string(rawDB), secret) {
			t.Fatalf("plaintext %s leaked into SQLite database", name)
		}
	}
}

func TestRateLimiter(t *testing.T) {
	rl := NewRateLimiter(3, time.Minute)
	base := time.Now().UTC()
	rl.now = func() time.Time { return base }
	for i := 0; i < 3; i++ {
		if !rl.Allow("10.0.0.1") {
			t.Fatalf("call %d should be allowed", i)
		}
	}
	if rl.Allow("10.0.0.1") {
		t.Fatalf("4th call within window should be blocked")
	}
	if !rl.Allow("10.0.0.2") {
		t.Fatalf("independent key should be allowed")
	}
	rl.now = func() time.Time { return base.Add(2 * time.Minute) }
	if !rl.Allow("10.0.0.1") {
		t.Fatalf("call after window expiry should be allowed")
	}
}

func TestRegisterNodeHelloRejectsIdentityChanges(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := openTestService(t)
	node, _, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-hello-1", Role: "executor", AgentID: "exec-1", HostApp: "dsh", Hostname: "host-a",
	})
	if err != nil || node.Status != "pending" {
		t.Fatalf("initial hello = (%+v, %v)", node, err)
	}
	token, cred, err := svc.ApproveNode(ctx, "node-hello-1", "admin", time.Hour)
	if err != nil || cred.Role != "executor" {
		t.Fatalf("approve = (%q, %+v, %v)", token, cred, err)
	}

	if _, _, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-hello-1", Role: "architect", AgentID: "exec-1", HostApp: "dsh", Hostname: "host-b",
	}); !errors.Is(err, ErrNodeIdentityConflict) {
		t.Fatalf("role-change hello must be ErrNodeIdentityConflict, got %v", err)
	}
	if _, _, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-hello-1", Role: "executor", AgentID: "other-exec", HostApp: "dsh", Hostname: "host-b",
	}); !errors.Is(err, ErrNodeIdentityConflict) {
		t.Fatalf("agent-id-change hello must be ErrNodeIdentityConflict, got %v", err)
	}
	stored, err := store.GetAgentNode(ctx, "node-hello-1")
	if err != nil || stored.Role != "executor" || stored.Status != "authorized" || stored.AgentID != "exec-1" {
		t.Fatalf("stored node mutated: %+v err=%v", stored, err)
	}
	_, authNode, err := svc.AuthenticateNodeToken(ctx, token)
	if err != nil || authNode.Role != "executor" {
		t.Fatalf("authenticate token = (%+v, %v)", authNode, err)
	}

	refreshed, pending, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-hello-1", Role: "executor", AgentID: "exec-1", HostApp: "dsh", Hostname: "host-c",
	})
	if err != nil || !strings.HasPrefix(pending, pendingTokenPrefix) {
		t.Fatalf("same-role hello refresh = (%+v, %q, %v)", refreshed, pending, err)
	}
	if refreshed.Role != "executor" || refreshed.Status != "authorized" || refreshed.AgentID != "exec-1" {
		t.Fatalf("refresh mutated identity: %+v", refreshed)
	}

	// 坏样本：篡改 agent_nodes.role 后，签发凭据表的 role 仍是权威来源。
	if _, err := store.DB().ExecContext(ctx, "UPDATE agent_nodes SET role = ? WHERE node_id = ?", "architect", "node-hello-1"); err != nil {
		t.Fatalf("tamper node role: %v", err)
	}
	authCred, authNode, err := svc.AuthenticateNodeToken(ctx, token)
	if err != nil || authCred.Role != "executor" || authNode.Role != "executor" {
		t.Fatalf("credential role must override tampered node role: cred=%+v node=%+v err=%v", authCred, authNode, err)
	}
}

func TestInitAdminKeyOnceConcurrent(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := openTestService(t)
	const workers = 8
	keys := make([]string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range keys {
		keys[i] = fmt.Sprintf("setup-password-%d", i)
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			_, err := svc.InitAdminKeyOnce(ctx, key)
			errs <- err
		}(keys[i])
	}
	wg.Wait()
	close(errs)

	successes := 0
	for err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrAdminAlreadyInitialized):
		default:
			t.Fatalf("unexpected concurrent init error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("InitAdminKeyOnce successes = %d, want exactly 1", successes)
	}
	winner := ""
	for _, key := range keys {
		ok, err := svc.VerifyAdminKey(ctx, key)
		if err != nil {
			t.Fatalf("VerifyAdminKey(%q): %v", key, err)
		}
		if ok {
			winner = key
		}
	}
	if winner == "" {
		t.Fatalf("no winning admin key verified")
	}
	if _, err := svc.InitAdminKeyOnce(ctx, "late-password"); !errors.Is(err, ErrAdminAlreadyInitialized) {
		t.Fatalf("repeated InitAdminKeyOnce must be ErrAdminAlreadyInitialized, got %v", err)
	}
	if ok, err := svc.VerifyAdminKey(ctx, winner); err != nil || !ok {
		t.Fatalf("winning admin key no longer valid: ok=%v err=%v", ok, err)
	}
	if ok, err := svc.VerifyAdminKey(ctx, "late-password"); err != nil || ok {
		t.Fatalf("late password must not overwrite existing key: ok=%v err=%v", ok, err)
	}
}

// TestInitAdminKeyResetRevokesAllSessions 覆盖 P1-8：重置管理员密码时旧会话必须全部失效。
func TestInitAdminKeyResetRevokesAllSessions(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := openTestService(t)
	key1, err := svc.InitAdminKey(ctx, "first-admin-key")
	if err != nil {
		t.Fatalf("InitAdminKey first = %v", err)
	}
	sess1, err := svc.LoginAdmin(ctx, key1, time.Hour)
	if err != nil {
		t.Fatalf("LoginAdmin sess1: %v", err)
	}
	sess2, err := svc.LoginAdmin(ctx, key1, time.Hour)
	if err != nil {
		t.Fatalf("LoginAdmin sess2: %v", err)
	}
	key2, err := svc.InitAdminKey(ctx, "second-admin-key")
	if err != nil {
		t.Fatalf("InitAdminKey reset = %v", err)
	}
	for _, sid := range []string{sess1.SessionID, sess2.SessionID} {
		if _, err := svc.ValidateSession(ctx, sid); !errors.Is(err, ErrSessionExpired) {
			t.Fatalf("old session %s after password reset must be ErrSessionExpired, got %v", sid, err)
		}
	}
	sess3, err := svc.LoginAdmin(ctx, key2, time.Hour)
	if err != nil {
		t.Fatalf("LoginAdmin with new key: %v", err)
	}
	if _, err := svc.ValidateSession(ctx, sess3.SessionID); err != nil {
		t.Fatalf("new session after reset must be valid, got %v", err)
	}
}

// TestValidateSessionRenewalPreservesOriginalTTL 覆盖 P2-10：自定义 TTL 多次续期不得递增漂移。
func TestValidateSessionRenewalPreservesOriginalTTL(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := openTestService(t)
	base := time.Now().UTC()
	svc.now = func() time.Time { return base }
	key, err := svc.InitAdminKey(ctx, "renewal-admin-key")
	if err != nil {
		t.Fatalf("InitAdminKey: %v", err)
	}
	ttl := 2 * time.Hour
	sess, err := svc.LoginAdmin(ctx, key, ttl)
	if err != nil {
		t.Fatalf("LoginAdmin: %v", err)
	}
	if _, renewed, err := svc.ValidateSessionWithRenewal(ctx, sess.SessionID); err != nil || renewed {
		t.Fatalf("fresh custom-TTL session renewed=%v err=%v, want false/nil", renewed, err)
	}
	svc.now = func() time.Time { return base.Add(90 * time.Minute) }
	got, renewed, err := svc.ValidateSessionWithRenewal(ctx, sess.SessionID)
	if err != nil || !renewed {
		t.Fatalf("first renewal renewed=%v err=%v, want true/nil", renewed, err)
	}
	want := base.Add(90 * time.Minute).Add(ttl).Format(time.RFC3339Nano)
	if got.ExpiresAt != want {
		t.Fatalf("first renewal expires_at = %s, want %s", got.ExpiresAt, want)
	}
	svc.now = func() time.Time { return base.Add(3 * time.Hour) }
	got, renewed, err = svc.ValidateSessionWithRenewal(ctx, sess.SessionID)
	if err != nil || !renewed {
		t.Fatalf("second renewal renewed=%v err=%v, want true/nil", renewed, err)
	}
	want = base.Add(3 * time.Hour).Add(ttl).Format(time.RFC3339Nano)
	if got.ExpiresAt != want {
		t.Fatalf("second renewal expires_at = %s, want %s (no TTL drift)", got.ExpiresAt, want)
	}
}

// TestAdminSessionSlidingRenewalThirtyDays 覆盖 30 天默认长会话：第 10/15 天活跃续满 30 天、1 分钟写库节流、
// 中途重登顺延 30 天，以及过期/已吊销会话拒绝续期。
func TestAdminSessionSlidingRenewalThirtyDays(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := openTestService(t)
	base := time.Now().UTC().Truncate(time.Second)
	svc.now = func() time.Time { return base }
	key, err := svc.InitAdminKey(ctx, "sliding-30d-admin-key")
	if err != nil {
		t.Fatalf("InitAdminKey: %v", err)
	}
	sess, err := svc.LoginAdmin(ctx, key, 0)
	if err != nil {
		t.Fatalf("LoginAdmin: %v", err)
	}
	wantTTLSeconds := int64(DefaultSessionTTL / time.Second)
	if sess.TTLSeconds != wantTTLSeconds {
		t.Fatalf("TTLSeconds = %d, want %d", sess.TTLSeconds, wantTTLSeconds)
	}
	if wantExp := base.Add(DefaultSessionTTL).Format(time.RFC3339Nano); sess.ExpiresAt != wantExp {
		t.Fatalf("default login ExpiresAt = %s, want %s", sess.ExpiresAt, wantExp)
	}

	// ① 刚创建的全新会话（30s 内）不触发续期写库。
	svc.now = func() time.Time { return base.Add(30 * time.Second) }
	got, renewed, err := svc.ValidateSessionWithRenewal(ctx, sess.SessionID)
	if err != nil || renewed {
		t.Fatalf("fresh session (<1m) renewed=%v err=%v, want false/nil", renewed, err)
	}
	if got.ExpiresAt != sess.ExpiresAt {
		t.Fatalf("fresh session ExpiresAt changed to %s, want %s", got.ExpiresAt, sess.ExpiresAt)
	}

	// ② 第 10 天活跃访问顺延满 30 天。
	day10 := base.Add(10 * 24 * time.Hour)
	svc.now = func() time.Time { return day10 }
	got, renewed, err = svc.ValidateSessionWithRenewal(ctx, sess.SessionID)
	if err != nil || !renewed {
		t.Fatalf("day-10 renewal renewed=%v err=%v, want true/nil", renewed, err)
	}
	if wantExp := day10.Add(DefaultSessionTTL).Format(time.RFC3339Nano); got.ExpiresAt != wantExp {
		t.Fatalf("day-10 ExpiresAt = %s, want %s", got.ExpiresAt, wantExp)
	}
	stored, err := store.GetAuthSession(ctx, sess.SessionID)
	if err != nil || stored.ExpiresAt != got.ExpiresAt || stored.TTLSeconds != wantTTLSeconds {
		t.Fatalf("persisted session after day-10 = (%+v, %v), want ExpiresAt=%s TTL=%d", stored, err, got.ExpiresAt, wantTTLSeconds)
	}

	// ② 第 15 天活跃访问继续顺延满 30 天（按当前时间 + 原始 TTL，不累积漂移）。
	day15 := base.Add(15 * 24 * time.Hour)
	svc.now = func() time.Time { return day15 }
	got, renewed, err = svc.ValidateSessionWithRenewal(ctx, sess.SessionID)
	if err != nil || !renewed {
		t.Fatalf("day-15 renewal renewed=%v err=%v, want true/nil", renewed, err)
	}
	if wantExp := day15.Add(DefaultSessionTTL).Format(time.RFC3339Nano); got.ExpiresAt != wantExp {
		t.Fatalf("day-15 ExpiresAt = %s, want %s (no drift)", got.ExpiresAt, wantExp)
	}

	// ③ 1 分钟内连续访问不重复触发 renewed 写库；达到 1 分钟边界即再次顺延。
	svc.now = func() time.Time { return day15.Add(59 * time.Second) }
	got, renewed, err = svc.ValidateSessionWithRenewal(ctx, sess.SessionID)
	if err != nil || renewed {
		t.Fatalf("59s after renewal renewed=%v err=%v, want false/nil", renewed, err)
	}
	if wantExp := day15.Add(DefaultSessionTTL).Format(time.RFC3339Nano); got.ExpiresAt != wantExp {
		t.Fatalf("throttled ExpiresAt = %s, want %s", got.ExpiresAt, wantExp)
	}
	svc.now = func() time.Time { return day15.Add(time.Minute) }
	got, renewed, err = svc.ValidateSessionWithRenewal(ctx, sess.SessionID)
	if err != nil || !renewed {
		t.Fatalf("at 1m boundary renewed=%v err=%v, want true/nil", renewed, err)
	}
	if wantExp := day15.Add(time.Minute).Add(DefaultSessionTTL).Format(time.RFC3339Nano); got.ExpiresAt != wantExp {
		t.Fatalf("1m boundary ExpiresAt = %s, want %s", got.ExpiresAt, wantExp)
	}

	// ④ 中途重新登录按 DefaultSessionTTL 签发新会话并顺延 30 天。
	reloginAt := base.Add(20 * 24 * time.Hour)
	svc.now = func() time.Time { return reloginAt }
	reSess, err := svc.LoginAdmin(ctx, key, DefaultSessionTTL)
	if err != nil {
		t.Fatalf("re-login LoginAdmin: %v", err)
	}
	if reSess.SessionID == sess.SessionID {
		t.Fatalf("re-login should issue a new session_id")
	}
	if wantExp := reloginAt.Add(DefaultSessionTTL).Format(time.RFC3339Nano); reSess.ExpiresAt != wantExp {
		t.Fatalf("re-login ExpiresAt = %s, want %s", reSess.ExpiresAt, wantExp)
	}

	// ⑤ 已吊销与已过期会话拒绝续期。
	if err := svc.RevokeSession(ctx, sess.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if _, renewed, err := svc.ValidateSessionWithRenewal(ctx, sess.SessionID); !errors.Is(err, ErrSessionExpired) || renewed {
		t.Fatalf("revoked session renewed=%v err=%v, want ErrSessionExpired/false", renewed, err)
	}
	svc.now = func() time.Time { return reloginAt.Add(DefaultSessionTTL + time.Second) }
	if _, renewed, err := svc.ValidateSessionWithRenewal(ctx, reSess.SessionID); !errors.Is(err, ErrSessionExpired) || renewed {
		t.Fatalf("expired session renewed=%v err=%v, want ErrSessionExpired/false", renewed, err)
	}
}

// TestRegisterNodeHelloAuthorizedEmptyAgentIDFrozen 覆盖 P1-10：已授权节点的空 agent_id 不可被 hello 写入。
func TestRegisterNodeHelloAuthorizedEmptyAgentIDFrozen(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := openTestService(t)
	node, _, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-empty-agent", Role: "executor", HostApp: "dsh", Hostname: "host-a",
	})
	if err != nil || node.AgentID != "" || node.Status != "pending" {
		t.Fatalf("initial hello = (%+v, %v)", node, err)
	}
	if _, _, err := svc.ApproveNode(ctx, "node-empty-agent", "admin", time.Hour); err != nil {
		t.Fatalf("ApproveNode: %v", err)
	}
	if _, _, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-empty-agent", Role: "executor", AgentID: "injected", HostApp: "dsh", Hostname: "host-b",
	}); !errors.Is(err, ErrNodeIdentityConflict) {
		t.Fatalf("authorized empty agent_id hello must be ErrNodeIdentityConflict, got %v", err)
	}
	stored, err := store.GetAgentNode(ctx, "node-empty-agent")
	if err != nil || stored.AgentID != "" || stored.Status != "authorized" {
		t.Fatalf("stored node mutated: %+v err=%v", stored, err)
	}
	if _, _, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-empty-agent", Role: "executor", HostApp: "dsh", Hostname: "host-c",
	}); err != nil {
		t.Fatalf("authorized node refresh without agent_id must succeed, got %v", err)
	}
	stored, err = store.GetAgentNode(ctx, "node-empty-agent")
	if err != nil || stored.AgentID != "" {
		t.Fatalf("refresh must keep empty agent_id: %+v err=%v", stored, err)
	}
}

// TestExchangePairingCodeRejectsRoleMismatch 覆盖 P2-9：配对码角色与节点角色不一致时必须拒绝兑换。
func TestExchangePairingCodeRejectsRoleMismatch(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := openTestService(t)
	if _, _, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "node-pair-role", Role: "executor", AgentID: "exec-pair", HostApp: "dsh", Hostname: "host-a",
	}); err != nil {
		t.Fatalf("RegisterNodeHello: %v", err)
	}
	mismatchCode, _, err := svc.CreatePairingCode(ctx, "node-pair-role", "architect", "admin", 5*time.Minute)
	if err != nil {
		t.Fatalf("CreatePairingCode mismatch: %v", err)
	}
	if _, _, err := svc.ExchangePairingCode(ctx, mismatchCode, "node-pair-role", time.Hour); !errors.Is(err, ErrPairingCodeInvalid) {
		t.Fatalf("role-mismatched pairing code must be ErrPairingCodeInvalid, got %v", err)
	}
	matchCode, _, err := svc.CreatePairingCode(ctx, "node-pair-role", "executor", "admin", 5*time.Minute)
	if err != nil {
		t.Fatalf("CreatePairingCode match: %v", err)
	}
	token, cred, err := svc.ExchangePairingCode(ctx, matchCode, "node-pair-role", time.Hour)
	if err != nil || cred.Role != "executor" || !strings.HasPrefix(token, nodeTokenPrefix) {
		t.Fatalf("matching pairing code exchange = (%q, %+v, %v)", token, cred, err)
	}
}
