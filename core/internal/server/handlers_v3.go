package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
	"github.com/744855705/maesgate/core/internal/notify"
)

// ============================================================================
// Hub v3 四层 HTTP/SSE 控制面 API
//
// 纪律与铁律：
//  1. 所有写路由先经过鉴权 guard，再进入 v3Idempotent（防止未授权调用读取他人幂等快照）；
//  2. ExecuteGitIntent 与 AbandonGroupImmediate 内部已获取 s.LockGroup(gid)，调用它们的
//     代码路径严禁在外层持有同 gid 的 LockGroup（非重入互斥锁会自死锁）；
//  3. 跨 SQLite + Managed Git 变更统一先 ExecuteGitIntent 完成 ref CAS 与意图提交，
//     再调用 T01/T02 的 DAG 状态机方法（各自内部单事务迁移并写 group_events）；
//  4. 纯数据库的 DAG 写调用统一在 s.LockGroup(gid) 大组单写锁内串行执行。
// ============================================================================

// registerV3Routes 挂载全部 /api/v1/v3 路由。
func (s *Server) registerV3Routes(mux *http.ServeMux) {
	architectGuard := func(h http.HandlerFunc) http.HandlerFunc {
		return s.guardWithUICookie(roleArchitect, h)
	}
	anyGuard := func(h http.HandlerFunc) http.HandlerFunc {
		return s.guardWithUICookie(roleAny, h)
	}
	idemp := func(op string, h http.HandlerFunc) http.HandlerFunc {
		return s.v3Idempotent(op, h)
	}

	// 大组与阶段
	mux.HandleFunc("POST /api/v1/v3/groups", architectGuard(idemp("v3.group.create", s.handleV3CreateGroup)))
	mux.HandleFunc("GET /api/v1/v3/groups/{gid}", anyGuard(s.handleV3GetGroup))
	mux.HandleFunc("DELETE /api/v1/v3/groups/{gid}", architectGuard(idemp("v3.group.delete", s.handleV3DeleteGroup)))
	mux.HandleFunc("POST /api/v1/v3/groups/{gid}/abandon", architectGuard(idemp("v3.group.abandon", s.handleV3AbandonGroup)))
	mux.HandleFunc("POST /api/v1/v3/groups/{gid}/merge", architectGuard(idemp("v3.group.merge", s.handleV3MergeGroup)))
	mux.HandleFunc("POST /api/v1/v3/groups/{gid}/stages", architectGuard(idemp("v3.stage.add", s.handleV3AddStage)))
	mux.HandleFunc("DELETE /api/v1/v3/stages/{sid}", architectGuard(idemp("v3.stage.delete", s.handleV3DeleteStage)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/waves", architectGuard(idemp("v3.stage.append_waves", s.handleV3AppendStageWaves)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/start", architectGuard(idemp("v3.stage.start", s.handleV3StartStage)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/checks/result", anyGuard(idemp("v3.stage.checks_result", s.handleV3StageChecksResult)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/autofix/complete", anyGuard(idemp("v3.stage.autofix_complete", s.handleV3StageAutoFixComplete)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/autofix/scope-exceeded", anyGuard(idemp("v3.stage.autofix_scope_exceeded", s.handleV3StageAutoFixScopeExceeded)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/helper-review", architectGuard(idemp("v3.stage.helper_review", s.handleV3StageHelperReview)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/seal", architectGuard(idemp("v3.stage.seal", s.handleV3SealStage)))
	mux.HandleFunc("POST /api/v1/v3/stages/{sid}/reject", architectGuard(idemp("v3.stage.reject", s.handleV3RejectStage)))

	// Wave 与任务
	mux.HandleFunc("POST /api/v1/v3/waves/{wid}/approve-plans", architectGuard(idemp("v3.wave.approve_plans", s.handleV3ApprovePlans)))
	mux.HandleFunc("POST /api/v1/v3/waves/{wid}/merge", anyGuard(idemp("v3.wave.merge", s.handleV3WaveMerge)))
	mux.HandleFunc("POST /api/v1/v3/waves/{wid}/approve", architectGuard(idemp("v3.wave.approve", s.handleV3ApproveWave)))
	mux.HandleFunc("POST /api/v1/v3/waves/{wid}/resolve-escalation", architectGuard(idemp("v3.wave.resolve_escalation", s.handleV3ResolveEscalation)))
	mux.HandleFunc("POST /api/v1/v3/waves/{wid}/reassign-executor", architectGuard(idemp("v3.wave.reassign_executor", s.handleV3ReassignWaveExecutor)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/plan", anyGuard(idemp("v3.task.plan", s.handleV3TaskPlan)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/start-execution", anyGuard(idemp("v3.task.start_execution", s.handleV3TaskStartExecution)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/verify", anyGuard(idemp("v3.task.verify", s.handleV3TaskVerify)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/rework", architectGuard(idemp("v3.task.rework", s.handleV3TaskRework)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/interrupt", architectGuard(idemp("v3.task.interrupt", s.handleV3TaskInterrupt)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/hold", architectGuard(idemp("v3.task.hold", s.handleV3TaskHold)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/release", architectGuard(idemp("v3.task.release", s.handleV3TaskRelease)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/architect-begin", architectGuard(idemp("v3.task.architect_begin", s.handleV3ArchitectBegin)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/architect-finish", architectGuard(idemp("v3.task.architect_finish", s.handleV3ArchitectFinish)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/architect-abort", architectGuard(idemp("v3.task.architect_abort", s.handleV3ArchitectAbort)))
	// 双端实时状态与执行器控制（仅架构师/管理员可查可操作；nudge / trigger-continue 受单活租约去重保护）。
	mux.HandleFunc("GET /api/v1/v3/presence", architectGuard(s.handleV3GlobalPresence))
	mux.HandleFunc("GET /api/v1/v3/groups/{gid}/presence", architectGuard(s.handleV3GroupPresence))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/nudge", architectGuard(idemp("v3.task.nudge", s.handleV3TaskNudge)))
	mux.HandleFunc("POST /api/v1/v3/tasks/{tid}/trigger-continue", architectGuard(idemp("v3.task.trigger_continue", s.handleV3TaskTriggerContinue)))

	// 架构师本地收口面板与离线清理队列可视化/重试。
	mux.HandleFunc("POST /api/v1/v3/groups/{gid}/architect-probe", architectGuard(idemp("v3.group.architect_probe", s.handleV3ArchitectProbe)))
	mux.HandleFunc("GET /api/v1/v3/groups/{gid}/landing-panel", architectGuard(s.handleV3LandingPanel))

	// 工作区预检与仅限人工管理员的「继续」闭环
	mux.HandleFunc("POST /api/v1/v3/waves/{wid}/preflight", anyGuard(idemp("v3.wave.preflight", s.handleV3WavePreflight)))
	mux.HandleFunc("POST /api/v1/v3/waves/{wid}/workspace/continue", s.guardWorkspaceContinue(idemp("v3.wave.workspace_continue", s.handleV3WorkspaceContinue)))

	// 持久事件游标（含 SSE）、pending-actions、清理队列与省额度指标
	mux.HandleFunc("GET /api/v1/v3/groups/{gid}/events", anyGuard(s.handleV3GroupEvents))
	mux.HandleFunc("GET /api/v1/v3/pending-actions", architectGuard(s.handleV3GlobalPendingActions))
	mux.HandleFunc("GET /api/v1/v3/groups/{gid}/pending-actions", architectGuard(s.handleV3PendingActions))
	mux.HandleFunc("GET /api/v1/v3/cleanup-jobs", anyGuard(s.handleV3ListCleanupJobs))
	mux.HandleFunc("POST /api/v1/v3/cleanup-jobs/{gid}/ack", anyGuard(idemp("v3.cleanup.ack", s.handleV3AckCleanupJobs)))
	mux.HandleFunc("GET /api/v1/v3/groups/{gid}/cleanup-jobs", architectGuard(s.handleV3GroupCleanupJobs))
	mux.HandleFunc("POST /api/v1/v3/cleanup-jobs/{job_id}/retry", architectGuard(idemp("v3.cleanup.retry", s.handleV3RetryCleanupJob)))
	mux.HandleFunc("GET /api/v1/v3/groups/{gid}/metrics", architectGuard(s.handleV3GroupMetrics))
}

// ---------------------------------------------------------------------------
// 通用工具与中间件
// ---------------------------------------------------------------------------

type v3CaptureWriter struct {
	header http.Header
	code   int
	buf    bytes.Buffer
}

func (w *v3CaptureWriter) Header() http.Header { return w.header }

func (w *v3CaptureWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *v3CaptureWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.buf.Write(p)
}

func (w *v3CaptureWriter) Flush() {}

func v3ReadRawBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read request body: %v", model.ErrInvalidTransition, err)
	}
	if int64(len(raw)) > maxRequestBody {
		return nil, fmt.Errorf("%w: request body too large", model.ErrInvalidTransition)
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return raw, nil
}

func v3BodyRequestID(raw []byte) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, k := range []string{"request_id", "requestId", "idempotency_key"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func v3BodyGroupID(r *http.Request, raw []byte) string {
	if gid := strings.TrimSpace(r.PathValue("gid")); gid != "" {
		return gid
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err == nil {
			if s, ok := m["group_id"].(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// v3Idempotent 为 v3 写接口提供按调用方隔离、并发串行化的 X-Request-Id / body.request_id 幂等保护。
// 同一 (actor, request_id) 并发写入由进程内互斥锁串行化，绝不穿透双执行副作用，也绝不跨调用方泄露响应快照。
func (s *Server) v3Idempotent(op string, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := v3ReadRawBody(r)
		if err != nil {
			s.v3WriteErr(w, err)
			return
		}
		requestID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if requestID == "" {
			requestID = v3BodyRequestID(raw)
		}
		if requestID == "" {
			fn(w, r)
			return
		}
		scopedKey := v3ActorScopeKey(r) + ":" + requestID
		flightMu := s.v3IdempLock(scopedKey)
		flightMu.Lock()
		defer flightMu.Unlock()

		operation := op
		if rec, getErr := s.store.GetIdempotencyRecord(r.Context(), scopedKey); getErr == nil && rec != nil {
			if rec.Operation != "" && rec.Operation != operation {
				writeError(w, http.StatusConflict, "request_id_conflict", "request_id already used by another operation: "+rec.Operation)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("X-Idempotent-Replay", "true")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, rec.ResponseJSON)
			return
		}

		cw := &v3CaptureWriter{header: make(http.Header)}
		fn(cw, r)
		status := cw.code
		if status == 0 {
			status = http.StatusOK
		}
		respBody := cw.buf.Bytes()
		if status >= 200 && status < 300 && json.Valid(respBody) {
			rec, created, putErr := s.store.PutIdempotencyRecordIfAbsent(r.Context(), model.IdempotencyRecord{
				RequestID:    scopedKey,
				GroupID:      v3BodyGroupID(r, raw),
				Operation:    operation,
				ResponseJSON: string(respBody),
				ExpiresAt:    time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339Nano),
			})
			if putErr == nil && !created && rec != nil && rec.ResponseJSON != "" {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("X-Idempotent-Replay", "true")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, rec.ResponseJSON)
				return
			}
		}
		for k, vals := range cw.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write(respBody)
	}
}

// guardWorkspaceContinue 是 workspace continue 专属硬权限中间件：
// 仅接受已认证 Admin Web Session（含 CSRF）或 VerifyAdminKey 通过的人工管理员 Admin Key（受速率限制）；
// 任何 executor / architect Node Token 一律返回 403 forbidden。
func (s *Server) guardWorkspaceContinue(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		adminKey := strings.TrimSpace(r.Header.Get("X-Admin-Key"))
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if authHeader != "" {
			const prefix = "Bearer "
			if len(authHeader) <= len(prefix) || !strings.EqualFold(authHeader[:len(prefix)], prefix) {
				writeError(w, http.StatusForbidden, "forbidden", "workspace continue forbids non-admin bearer tokens")
				return
			}
			bearer := strings.TrimSpace(authHeader[len(prefix):])
			if adminKey == "" {
				adminKey = bearer
			}
		}
		if adminKey != "" {
			if s.loginLimiter != nil && !s.loginLimiter.Allow("ws_continue:"+clientIP(r)) {
				writeError(w, http.StatusTooManyRequests, "rate_limited", "too many attempts; try again later")
				return
			}
			if s.authSvc != nil {
				if ok, err := s.authSvc.VerifyAdminKey(r.Context(), adminKey); err == nil && ok {
					p := authPrincipal{level: roleArchitect, role: RoleArchitect, admin: true}
					fn(w, r.WithContext(withPrincipal(r.Context(), p)))
					return
				}
			}
			writeError(w, http.StatusForbidden, "forbidden", "workspace continue is restricted to human admin credentials; node tokens are not allowed")
			return
		}
		sess, renewed, ok := s.adminSessionWithRenewal(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid admin session")
			return
		}
		if !s.authSvc.VerifyCSRF(sess, strings.TrimSpace(r.Header.Get(csrfHeader))) {
			writeError(w, http.StatusForbidden, "forbidden", "workspace continue requires a valid csrf token")
			return
		}
		if renewed {
			setAdminSessionCookie(w, sess)
		}
		p := authPrincipal{level: roleArchitect, role: RoleArchitect, admin: true}
		fn(w, r.WithContext(withPrincipal(r.Context(), p)))
	}
}

func (s *Server) v3WriteErr(w http.ResponseWriter, err error) {
	status, code := httpStatusFor(err)
	switch {
	case errors.Is(err, ErrGroupTerminal):
		status, code = http.StatusConflict, "group_terminal"
	case errors.Is(err, dag.ErrV3StageSealCAS):
		status, code = http.StatusConflict, "seal_cas_mismatch"
	case errors.Is(err, dag.ErrV3StageReviewInvalid):
		status, code = http.StatusBadRequest, "review_invalid"
	case errors.Is(err, dag.ErrV3StageVerifyingPurity):
		status, code = http.StatusConflict, "stage_verifying_purity"
	case errors.Is(err, mgit.ErrCASConflict):
		status, code = http.StatusConflict, "cas_conflict"
	case errors.Is(err, mgit.ErrMergeConflict):
		status, code = http.StatusConflict, "merge_conflict"
	case errors.Is(err, mgit.ErrForcePushRejected):
		status, code = http.StatusConflict, "force_push_rejected"
	case errors.Is(err, mgit.ErrRefNotFound):
		status, code = http.StatusBadRequest, "ref_not_found"
	case status >= http.StatusInternalServerError:
		s.logger.Printf("v3 request failed: %v", err)
	}
	writeError(w, status, code, err.Error())
}

func v3Decode(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	err := json.NewDecoder(r.Body).Decode(dst)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return fmt.Errorf("%w: invalid json body: %v", model.ErrInvalidTransition, err)
}

func v3MarshalPayload(m map[string]any) string {
	if m == nil {
		m = map[string]any{}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func v3FirstStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func v3FindWave(snap *dag.V3GroupSnapshot, waveID string) (*model.Wave, []model.Task, error) {
	if snap == nil {
		return nil, nil, fmt.Errorf("%w: group snapshot is nil", model.ErrNotFound)
	}
	for i := range snap.Waves {
		if snap.Waves[i].WaveID == waveID {
			w := snap.Waves[i]
			var wt []model.Task
			for _, t := range snap.Tasks {
				if t.StageID == w.StageID && t.WaveNumber == w.WaveNumber {
					wt = append(wt, t)
				}
			}
			return &w, wt, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: wave %s", model.ErrNotFound, waveID)
}

func (s *Server) v3CheckGroup(w http.ResponseWriter, r *http.Request, gid string) (*model.Group, bool) {
	if !s.checkGroupAccess(w, r, gid) {
		return nil, false
	}
	g, err := s.engine.GetGroup(r.Context(), gid)
	if err != nil {
		s.v3WriteErr(w, err)
		return nil, false
	}
	if p, ok := principalOf(r); ok && (p.admin || p.role == RoleArchitect) {
		s.hub.touchArchitectSeen(gid, time.Now().UTC())
	}
	return g, true
}

func (s *Server) v3RepoID(ctx context.Context, gid string) string {
	var pid string
	if err := s.store.DB().QueryRowContext(ctx, `SELECT COALESCE(project_id, '') FROM groups WHERE group_id = ?`, gid).Scan(&pid); err == nil {
		return managedRepoID(pid, gid)
	}
	return managedRepoID("", gid)
}

func (s *Server) v3GroupWSExpect(ctx context.Context, gid string) (folder, remoteURL, fp string) {
	_ = s.store.DB().QueryRowContext(ctx, `SELECT COALESCE(folder_name, ''), COALESCE(normalized_remote_url, ''), COALESCE(repo_fingerprint, '') FROM groups WHERE group_id = ?`, gid).Scan(&folder, &remoteURL, &fp)
	return folder, remoteURL, fp
}

func (s *Server) v3GroupHead(ctx context.Context, repoID, gid string) string {
	sha, err := s.mgitStore.ResolveRef(ctx, repoID, mgit.GroupMainRef(gid))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(sha))
}

func (s *Server) v3EnsureGroupNonTerminal(ctx context.Context, gid string) (*model.Group, error) {
	g, err := s.engine.GetGroup(ctx, gid)
	if err != nil {
		return nil, err
	}
	if g.Status.IsTerminal() {
		return nil, fmt.Errorf("%w: group %s status=%s", ErrGroupTerminal, gid, g.Status)
	}
	return g, nil
}

func (s *Server) v3ParticipatingNodeIDs(ctx context.Context, extra []string) []string {
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" {
			seen[id] = true
		}
	}
	if nodes, err := s.store.ListAgentNodes(ctx, db.NodeFilter{}); err == nil {
		for _, n := range nodes {
			add(n.NodeID)
		}
	}
	if execs, err := s.executors.List(ctx, false); err == nil {
		for _, e := range execs {
			if strings.TrimSpace(e.NodeID) != "" {
				add(e.NodeID)
			}
		}
	}
	for _, id := range extra {
		add(id)
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (s *Server) v3EnqueueGroupCleanupJobs(ctx context.Context, gid string, nodeIDs []string) error {
	key, err := s.CleanupSigningKey()
	if err != nil {
		return err
	}
	jobs := make([]model.CleanupJob, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		jobs = append(jobs, model.CleanupJob{
			GroupID:   gid,
			NodeID:    id,
			Signature: SignCleanupJobSignature(key, gid, id),
			Status:    model.CleanupJobPending,
		})
	}
	return s.store.InTx(ctx, func(tx *sql.Tx) error {
		return s.store.EnqueueCleanupJobsTx(ctx, tx, jobs)
	})
}

// ---------------------------------------------------------------------------
// 大组与阶段 Handlers
// ---------------------------------------------------------------------------

func (s *Server) handleV3CreateGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in dag.CreateV3GroupInput
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if caller := s.callerArchitect(r); caller != "" {
		if reqOwner := strings.TrimSpace(in.OwnerArchitect); reqOwner != "" && !strings.EqualFold(reqOwner, caller) {
			writeArchitectMismatch(w, strings.TrimSpace(in.GroupID))
			return
		}
		in.OwnerArchitect = caller
	}
	snap, err := s.engine.CreateV3Group(ctx, in)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	gid := snap.Group.GroupID
	repoID := managedRepoID(in.ProjectID, gid)
	if _, err := s.mgitStore.EnsureRepo(ctx, repoID); err != nil {
		_ = s.engine.DeleteV3StagedGroup(ctx, gid)
		s.v3WriteErr(w, err)
		return
	}
	it, err := s.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID:     gid,
		RepoID:      repoID,
		Kind:        IntentKindInitGroupRefs,
		TargetRef:   mgit.GroupBaseRef(gid),
		BaseCommit:  in.BaseCommit,
		EventType:   "group_refs_initialized",
		PayloadJSON: v3MarshalPayload(map[string]any{"base_commit": in.BaseCommit, "stage_count": len(snap.Stages)}),
	})
	if err != nil {
		_ = s.engine.DeleteV3StagedGroup(ctx, gid)
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(gid, "group_created")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"group_id":  gid,
		"group":     snap.Group,
		"stages":    snap.Stages,
		"waves":     snap.Waves,
		"tasks":     snap.Tasks,
		"snapshot":  snap,
		"op_intent": it,
		"repo_id":   repoID,
	})
}

func (s *Server) handleV3GetGroup(w http.ResponseWriter, r *http.Request) {
	gid := strings.TrimSpace(r.PathValue("gid"))
	if g, ok := s.v3RequireGroupParticipant(w, r, gid); !ok || g == nil {
		return
	}
	snap, err := s.engine.GetV3GroupSnapshot(r.Context(), gid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": snap, "group": snap.Group, "stages": snap.Stages, "waves": snap.Waves, "tasks": snap.Tasks})
}

func (s *Server) handleV3DeleteGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	unlock := s.LockGroup(gid)
	err := s.engine.DeleteV3StagedGroup(ctx, gid)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group_id": gid, "deleted": true})
}

func (s *Server) handleV3AbandonGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	var in struct {
		Reason  string   `json:"reason"`
		NodeIDs []string `json:"node_ids"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		in.Reason = "manual abandon group"
	}
	nodes := s.v3ParticipatingNodeIDs(ctx, in.NodeIDs)
	if err := s.AbandonGroupImmediate(ctx, gid, in.Reason, nodes); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(gid, "group_abandoned")
	g, _ := s.engine.GetGroup(ctx, gid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group_id": gid, "status": model.GroupAbandoned, "group": g, "cleanup_node_ids": nodes})
}

func (s *Server) handleV3MergeGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	g, ok := s.v3CheckGroup(w, r, gid)
	if !ok || g == nil {
		return
	}
	var in struct {
		NodeIDs []string `json:"node_ids"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if g.Status != model.GroupReadyToMerge {
		writeError(w, http.StatusConflict, "invalid_transition", fmt.Sprintf("group merge requires ready_to_merge, got %s", g.Status))
		return
	}
	repoID := s.v3RepoID(ctx, gid)
	nodes := s.v3ParticipatingNodeIDs(ctx, in.NodeIDs)
	it, err := s.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID:        gid,
		RepoID:         repoID,
		Kind:           IntentKindCreateMergedRef,
		TargetRef:      mgit.GroupMergedRef(gid),
		TargetState:    `{"group_status":"merged"}`,
		EventType:      "group_merged",
		PayloadJSON:    v3MarshalPayload(map[string]any{"group_id": gid, "zero_token": true}),
		CleanupNodeIDs: nodes,
	})
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(gid, "group_merged")
	s.v3NotifyMilestone(ctx, notify.EventGroupDone, gid, "", "任务组已合并，可本地收口", fmt.Sprintf("refs/heads/maesgate/%s/merged @ %s", gid, it.ExpectedNewSHA))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"group_id":          gid,
		"status":            model.GroupMerged,
		"merged_ref":        mgit.GroupMergedRef(gid),
		"merged_commit_sha": it.ExpectedNewSHA,
		"op_intent":         it,
		"cleanup_node_ids":  nodes,
	})
}

func (s *Server) handleV3AddStage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	var spec dag.V3StageSpec
	if err := v3Decode(r, &spec); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(gid)
	snap, err := s.engine.AddV3Stage(ctx, gid, spec)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": snap.Stage, "stages": []model.Stage{snap.Stage}, "waves": snap.Waves, "tasks": snap.Tasks, "snapshot": snap})
}

func (s *Server) handleV3DeleteStage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, st.GroupID); !ok {
		return
	}
	unlock := s.LockGroup(st.GroupID)
	err = s.engine.DeleteV3Stage(ctx, sid)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage_id": sid, "group_id": st.GroupID, "deleted": true})
}

func (s *Server) handleV3AppendStageWaves(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, st.GroupID); !ok {
		return
	}
	var in struct {
		Tasks []dag.V3TaskSpec `json:"tasks"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if len(in.Tasks) == 0 {
		s.v3WriteErr(w, fmt.Errorf("%w: append waves requires non-empty tasks", model.ErrInvalidTransition))
		return
	}
	unlock := s.LockGroup(st.GroupID)
	snap, err := s.engine.AppendV3Wave(ctx, sid, in.Tasks)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": snap.Stage, "waves": snap.Waves, "tasks": snap.Tasks, "snapshot": snap})
}

func (s *Server) handleV3StartStage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, st.GroupID); !ok {
		return
	}
	var in struct {
		BaseSHA string `json:"base_sha"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(st.GroupID)
	snap, err := s.engine.StartV3Stage(ctx, sid, strings.TrimSpace(in.BaseSHA))
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(st.GroupID, "stage_started")
	s.v3DispatchActiveWaveTasks(ctx, st.GroupID, sid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": snap.Stage, "waves": snap.Waves, "tasks": snap.Tasks, "snapshot": snap})
}

func (s *Server) handleV3StageChecksResult(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, st.GroupID)
	if !ok || g == nil {
		return
	}
	if !s.v3RequireStageExecutor(w, r, g, st) {
		return
	}
	var in dag.V3StageCheckInput
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	repoID := s.v3RepoID(ctx, st.GroupID)
	if strings.TrimSpace(in.GroupHeadSHA) == "" {
		in.GroupHeadSHA = s.v3GroupHead(ctx, repoID, st.GroupID)
	}
	in.StageID = sid
	in.GroupID = st.GroupID
	in.MGit = s.mgitStore
	in.RepoID = repoID
	if strings.TrimSpace(in.ActorRole) == "" {
		in.ActorRole = roleOf(r)
	}
	unlock := s.LockGroup(st.GroupID)
	res, err := s.engine.RecordV3StageCheckResult(ctx, in)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(st.GroupID, "stage_checks_result")
	if res.Outcome == dag.V3VerifyOutcomeAutoFixing {
		s.v3DispatchStageRepair(ctx, g, res.Stage, res)
	} else if res.Outcome == dag.V3VerifyOutcomeArchitectFixing {
		s.v3NotifyMilestone(ctx, notify.EventEscalated, st.GroupID, "", "Stage 机械验收升级，需架构师介入", sid)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"stage":                   res.Stage,
		"outcome":                 res.Outcome,
		"suspected_tasks":         res.SuspectedTasks,
		"repair_approval_id":      res.RepairApprovalID,
		"repair_credential":       res.RepairCredential,
		"repair_ref":              res.RepairRef,
		"last_verified_group_sha": res.LastVerifiedGroupSHA,
		"result":                  res,
	})
}

func (s *Server) handleV3StageAutoFixComplete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, st.GroupID)
	if !ok || g == nil {
		return
	}
	if !s.v3RequireStageExecutor(w, r, g, st) {
		return
	}
	var in dag.V3StageAutoFixCompleteInput
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	repoID := s.v3RepoID(ctx, st.GroupID)
	in.StageID = sid
	in.GroupID = st.GroupID
	in.MGit = s.mgitStore
	in.RepoID = repoID

	// 前置状态与归属硬校验：绝不允许在未确认 Stage 处于 auto_fixing 前提前推进 group Ref。
	if st.Status != model.StageVerifyFailedFixing || st.FixSubStatus != model.StageFixAutoFixing {
		s.v3WriteErr(w, fmt.Errorf("%w: stage %s is not in verify_failed_fixing(auto_fixing), got %s(%s)", model.ErrInvalidTransition, sid, st.Status, st.FixSubStatus))
		return
	}
	cleanPass := in.ErrorClass != model.ErrorClassInfraTransient && in.CleanTreeVerified && strings.TrimSpace(in.FixCommitSHA) != "" && strings.TrimSpace(in.VerifiedHeadSHA) == strings.TrimSpace(in.FixCommitSHA)
	if cleanPass {
		groupTip := s.v3GroupHead(ctx, repoID, st.GroupID)
		fixSHA := strings.TrimSpace(in.FixCommitSHA)
		if groupTip != strings.ToLower(fixSHA) {
			if _, err := s.v3EnsureGroupNonTerminal(ctx, st.GroupID); err != nil {
				s.v3WriteErr(w, err)
				return
			}
			if _, err := s.ExecuteGitIntent(ctx, GitIntentParams{
				GroupID:        st.GroupID,
				RepoID:         repoID,
				Kind:           IntentKindAdvanceGroupRef,
				TargetRef:      mgit.GroupMainRef(st.GroupID),
				ExpectedOldSHA: groupTip,
				ExpectedNewSHA: fixSHA,
				TargetState:    "autofix_group_advance",
				EventType:      "stage_auto_fix_group_advanced",
				PayloadJSON:    v3MarshalPayload(map[string]any{"stage_id": sid, "fix_commit_sha": fixSHA}),
			}); err != nil {
				s.v3WriteErr(w, err)
				return
			}
		}
	}
	unlock := s.LockGroup(st.GroupID)
	res, err := s.engine.CompleteV3StageAutoFix(ctx, in)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(st.GroupID, "stage_autofix_complete")
	if res.Outcome == dag.V3VerifyOutcomeArchitectFixing {
		s.v3NotifyMilestone(ctx, notify.EventEscalated, st.GroupID, "", "Stage 自动修复超限，需架构师介入", sid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": res.Stage, "outcome": res.Outcome, "result": res})
}

func (s *Server) handleV3StageAutoFixScopeExceeded(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, st.GroupID)
	if !ok || g == nil {
		return
	}
	if !s.v3RequireStageExecutor(w, r, g, st) {
		return
	}
	var in struct {
		RequestedFiles []string `json:"requested_files"`
		Reason         string   `json:"reason"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(st.GroupID)
	stage, err := s.engine.ReportV3StageAutoFixScopeExceeded(ctx, sid, in.RequestedFiles, in.Reason)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(st.GroupID, "stage_autofix_scope_exceeded")
	s.v3NotifyMilestone(ctx, notify.EventEscalated, st.GroupID, "", "自动修复范围越界，需架构师介入", sid+": "+in.Reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": stage, "outcome": "architect_fixing"})
}

func (s *Server) handleV3StageHelperReview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, st.GroupID); !ok {
		return
	}
	var in dag.V3StageHelperReviewInput
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	in.StageID = sid
	in.GroupID = st.GroupID
	if strings.TrimSpace(in.ActorRole) == "" {
		in.ActorRole = "architect"
	}
	unlock := s.LockGroup(st.GroupID)
	res, err := s.engine.RecordV3StageHelperReview(ctx, in)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(st.GroupID, "stage_helper_review")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": res.Stage, "reviewed_commit_sha": in.ReviewedCommitSHA, "summary_lines": res.SummaryLines, "event": res.Event})
}

func (s *Server) handleV3SealStage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, st.GroupID)
	if !ok || g == nil {
		return
	}
	var in struct {
		GroupHeadSHA string `json:"group_head_sha"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	repoID := s.v3RepoID(ctx, st.GroupID)
	headSHA := s.v3GroupHead(ctx, repoID, st.GroupID)
	if headSHA == "" {
		headSHA = strings.ToLower(strings.TrimSpace(in.GroupHeadSHA))
	}
	if headSHA == "" {
		s.v3WriteErr(w, fmt.Errorf("%w: group HEAD sha unavailable for seal CAS", model.ErrInvalidTransition))
		return
	}
	unlock := s.LockGroup(st.GroupID)
	sealed, err := s.engine.SealV3Stage(ctx, sid, headSHA)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(st.GroupID, "stage_sealed")
	if freshG, gErr := s.engine.GetGroup(ctx, st.GroupID); gErr == nil && freshG != nil && freshG.Status == model.GroupReadyToMerge {
		s.v3NotifyMilestone(ctx, notify.EventGroupDone, st.GroupID, "", "任务组待人工合并", firstNonEmpty(freshG.Title, st.GroupID))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": sealed, "status": sealed.Status, "group_head_sha": headSHA})
}

func (s *Server) handleV3RejectStage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sid := strings.TrimSpace(r.PathValue("sid"))
	st, err := s.store.GetStage(ctx, sid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, st.GroupID); !ok {
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(st.GroupID)
	stage, err := s.engine.RejectV3Stage(ctx, sid, in.Reason)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(st.GroupID, "stage_rejected")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stage": stage, "status": stage.Status, "fix_sub_status": stage.FixSubStatus})
}

// ---------------------------------------------------------------------------
// Wave 与任务 Handlers
// ---------------------------------------------------------------------------

func (s *Server) handleV3ApprovePlans(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wid := strings.TrimSpace(r.PathValue("wid"))
	wv, err := s.store.GetWave(ctx, wid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, wv.GroupID); !ok {
		return
	}
	var in struct {
		TaskIDs   []string `json:"task_ids"`
		SessionID string   `json:"session_id"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(wv.GroupID)
	res, err := s.engine.ApproveV3PlanBatch(ctx, wid, in.TaskIDs, in.SessionID)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(wv.GroupID, "plans_approved")
	for _, t := range res.ApprovedTasks {
		s.v3WakeTaskSession(ctx, t.TaskID, string(model.StatusApproved),
			fmt.Sprintf("Gate 1 已批复，approval_id=%s，请执行 `maesgate-agent task start-execution %s --approval-id %s` 开始施工。", t.ApprovalID, t.TaskID, t.ApprovalID), false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "wave": res.Wave, "approved_tasks": res.ApprovedTasks, "credentials": res.Credentials, "result": res})
}

func (s *Server) handleV3WaveMerge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wid := strings.TrimSpace(r.PathValue("wid"))
	wv, err := s.store.GetWave(ctx, wid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, wv.GroupID)
	if !ok || g == nil {
		return
	}
	if !s.v3RequireWaveExecutor(w, r, wv) {
		return
	}
	var in struct {
		SessionID string `json:"session_id"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if wv.WaveRole != model.WaveRoleExecutor {
		return
	}
	switch wv.Status {
	case model.WaveActive, model.WaveMerging, model.WaveConflictResolving:
	default:
		s.v3WriteErr(w, fmt.Errorf("%w: wave %s cannot merge from status %s", model.ErrInvalidTransition, wid, wv.Status))
		return
	}

	unlock := s.LockGroup(wv.GroupID)
	snap, err := s.engine.GetV3GroupSnapshot(ctx, wv.GroupID)
	if err != nil {
		unlock()
		s.v3WriteErr(w, err)
		return
	}
	_, wt, err := v3FindWave(snap, wid)
	if err != nil {
		unlock()
		s.v3WriteErr(w, err)
		return
	}
	commits := make([]mgit.WaveTaskCommit, 0, len(wt))
	for _, t := range wt {
		if t.Status == model.StatusCancelled || t.Status == model.StatusDone {
			if strings.TrimSpace(t.VerifiedTaskHeadSHA) != "" {
				commits = append(commits, mgit.WaveTaskCommit{TaskID: t.TaskID, Commit: t.VerifiedTaskHeadSHA})
			}
			continue
		}
		if t.Status != model.StatusAwaitingWaveMerge || strings.TrimSpace(t.VerifiedTaskHeadSHA) == "" {
			unlock()
			writeError(w, http.StatusConflict, "wave_tasks_not_ready", fmt.Sprintf("task %s status=%s has not completed submit-verify", t.TaskID, t.Status))
			return
		}
		commits = append(commits, mgit.WaveTaskCommit{TaskID: t.TaskID, Commit: t.VerifiedTaskHeadSHA})
	}
	if len(commits) == 0 {
		unlock()
		writeError(w, http.StatusConflict, "wave_no_commits", "wave has no mergeable verified task commits")
		return
	}
	if wv.Status == model.WaveActive {
		if err := s.store.UpdateWaveStatus(ctx, wid, model.WaveMerging); err != nil {
			unlock()
			s.v3WriteErr(w, err)
			return
		}
	}
	repoID := s.v3RepoID(ctx, wv.GroupID)
	waveBase := strings.TrimSpace(wv.WaveBaseSHA)
	if waveBase == "" {
		waveBase = s.v3GroupHead(ctx, repoID, wv.GroupID)
	}
	waveSHA, conflictFiles, mergeErr := s.mgitStore.MergeTasksIntoWaveRef(ctx, repoID, wv.GroupID, wv.StageID, wv.WaveNumber, waveBase, commits)
	if mergeErr == nil {
		mw, err := s.engine.MarkV3WaveMergedForReview(ctx, wid, waveSHA)
		unlock()
		if err != nil {
			s.v3WriteErr(w, err)
			return
		}
		s.v3AfterMutation(wv.GroupID, "wave_merged_for_review")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"merged":          true,
			"conflict":        false,
			"wave":            mw,
			"status":          mw.Status,
			"wave_commit_sha": waveSHA,
		})
		return
	}
	if errors.Is(mergeErr, mgit.ErrMergeConflict) {
		cr, err := s.engine.MarkV3WaveConflict(ctx, wid, in.SessionID)
		unlock()
		if err != nil {
			s.v3WriteErr(w, err)
			return
		}
		s.v3AfterMutation(wv.GroupID, "wave_conflict")
		if cr.Escalated {
			s.v3NotifyMilestone(ctx, notify.EventMergeConflict, wv.GroupID, "", "Wave 冲突解决熔断，需架构师介入", wid)
		} else {
			s.v3DispatchWaveConflict(ctx, g, cr.Wave, cr, conflictFiles)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                   true,
			"merged":               false,
			"conflict":             true,
			"conflict_files":       conflictFiles,
			"wave":                 cr.Wave,
			"status":               cr.Wave.Status,
			"conflict_attempts":    cr.ConflictAttempts,
			"escalated":            cr.Escalated,
			"conflict_approval_id": cr.ConflictApprovalID,
			"credential":           cr.Credential,
		})
		return
	}
	unlock()
	s.v3WriteErr(w, mergeErr)
}

func (s *Server) handleV3ApproveWave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wid := strings.TrimSpace(r.PathValue("wid"))
	wv, err := s.store.GetWave(ctx, wid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, wv.GroupID)
	if !ok || g == nil {
		return
	}
	if err := v3Decode(r, &struct{}{}); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if wv.WaveRole != model.WaveRoleExecutor || wv.Status != model.WavePendingReview {
		writeError(w, http.StatusConflict, "invalid_transition", fmt.Sprintf("approve-wave requires pending_review executor wave, got %s (%s)", wv.Status, wv.WaveRole))
		return
	}
	repoID := s.v3RepoID(ctx, wv.GroupID)
	waveSHA := strings.TrimSpace(wv.WaveCommitSHA)
	if waveSHA == "" {
		if refSHA, err := s.mgitStore.ResolveRef(ctx, repoID, mgit.WaveBranchRef(wv.GroupID, wv.StageID, wv.WaveNumber)); err == nil {
			waveSHA = refSHA
		}
	}
	if waveSHA == "" {
		writeError(w, http.StatusConflict, "wave_ref_missing", "wave commit SHA is unavailable for group ref CAS")
		return
	}
	groupTip := s.v3GroupHead(ctx, repoID, wv.GroupID)
	it, err := s.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID:        wv.GroupID,
		RepoID:         repoID,
		Kind:           IntentKindAdvanceGroupRef,
		TargetRef:      mgit.GroupMainRef(wv.GroupID),
		ExpectedOldSHA: groupTip,
		ExpectedNewSHA: waveSHA,
		TargetState:    "wave_group_cas",
		EventType:      "wave_group_ref_advanced",
		PayloadJSON:    v3MarshalPayload(map[string]any{"wave_id": wid, "wave_commit_sha": waveSHA}),
	})
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(wv.GroupID)
	mw, err := s.engine.ApproveV3Wave(ctx, wid, waveSHA)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(wv.GroupID, "wave_approved")
	s.v3DispatchActiveWaveTasks(ctx, wv.GroupID, wv.StageID)
	s.v3NotifyStageVerifyingIfNeeded(ctx, wv.GroupID, wv.StageID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"wave":            mw,
		"status":          mw.Status,
		"group_head_sha":  waveSHA,
		"wave_commit_sha": waveSHA,
		"op_intent":       it,
	})
}

func (s *Server) handleV3ResolveEscalation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wid := strings.TrimSpace(r.PathValue("wid"))
	wv, err := s.store.GetWave(ctx, wid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, wv.GroupID); !ok {
		return
	}
	var in dag.V3ResolveEscalationInput
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if caller := s.callerArchitect(r); caller != "" {
		if reqOwner := strings.TrimSpace(in.OwnerArchitect); reqOwner != "" && !strings.EqualFold(reqOwner, caller) {
			writeArchitectMismatch(w, wv.GroupID)
			return
		}
		in.OwnerArchitect = caller
	}
	unlock := s.LockGroup(wv.GroupID)
	res, err := s.engine.ResolveV3Escalation(ctx, wid, in)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(wv.GroupID, "escalation_resolved")
	s.v3DispatchActiveWaveTasks(ctx, wv.GroupID, wv.StageID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res, "wave": res.Wave})
}

func (s *Server) handleV3ReassignWaveExecutor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wid := strings.TrimSpace(r.PathValue("wid"))
	wv, err := s.store.GetWave(ctx, wid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, wv.GroupID); !ok {
		return
	}
	var in struct {
		NewExecutor        string `json:"new_executor"`
		WaveExecutor       string `json:"wave_executor"`
		ExecutorID         string `json:"executor_id"`
		UpdateGroupDefault bool   `json:"update_group_default"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	target := v3FirstStr(in.NewExecutor, in.WaveExecutor, in.ExecutorID)
	unlock := s.LockGroup(wv.GroupID)
	mw, err := s.engine.ReassignV3WaveExecutor(ctx, wid, target, in.UpdateGroupDefault)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(wv.GroupID, "wave_executor_reassigned")
	s.v3DispatchActiveWaveTasks(ctx, wv.GroupID, wv.StageID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "wave": mw, "wave_executor": mw.WaveExecutor})
}

func (s *Server) handleV3TaskPlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, t.GroupID); !ok {
		return
	}
	if !s.v3RequireTaskExecutor(w, r, t) {
		return
	}
	var plan model.PlanSubmission
	if err := v3Decode(r, &plan); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(t.GroupID)
	res, err := s.engine.SubmitV3Plan(ctx, tid, plan)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(t.GroupID, "plan_submitted")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"task":       res.Task,
		"task_id":    tid,
		"status":     res.Task.Status,
		"plan_rev":   res.Task.PlanRev,
		"overlaps":   res.Overlaps,
		"wave_ready": res.WaveReady,
		"result":     res,
	})
}

func (s *Server) handleV3TaskStartExecution(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, t.GroupID); !ok {
		return
	}
	if !s.v3RequireTaskExecutor(w, r, t) {
		return
	}
	var in struct {
		SessionID string `json:"session_id"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if strings.TrimSpace(in.SessionID) == "" {
		in.SessionID = t.SessionID
	}
	unlock := s.LockGroup(t.GroupID)
	res, err := s.engine.StartV3Execution(ctx, tid, in.SessionID)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(t.GroupID, "task_started")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": res.Task, "lease": res.Lease, "credential": res.Credential, "approval_id": res.Task.ApprovalID, "result": res})
}

func (s *Server) handleV3TaskVerify(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, t.GroupID); !ok {
		return
	}
	if !s.v3RequireTaskExecutor(w, r, t) {
		return
	}
	var in struct {
		VerifiedTaskHeadSHA string `json:"verified_task_head_sha"`
		VerifiedCommitSHA   string `json:"verified_commit_sha"`
		CommitSHA           string `json:"commit_sha"`
		HeadSHA             string `json:"head_sha"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	sha := v3FirstStr(in.VerifiedTaskHeadSHA, in.VerifiedCommitSHA, in.CommitSHA, in.HeadSHA)
	unlock := s.LockGroup(t.GroupID)
	mt, err := s.engine.SubmitV3Verify(ctx, tid, sha)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(t.GroupID, "task_verified")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": mt, "status": mt.Status, "verified_task_head_sha": mt.VerifiedTaskHeadSHA})
}

func (s *Server) handleV3TaskRework(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, t.GroupID)
	if !ok || g == nil {
		return
	}
	if _, err := s.v3EnsureGroupNonTerminal(ctx, t.GroupID); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	var in dag.V3ReworkInput
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(t.GroupID)
	res, err := s.engine.RequestV3Rework(ctx, tid, in)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	repoID := s.v3RepoID(ctx, t.GroupID)
	waveRef := mgit.WaveBranchRef(t.GroupID, t.StageID, t.WaveNumber)
	stgID, wn := t.StageID, t.WaveNumber
	if res.Wave != nil {
		waveRef = mgit.WaveBranchRef(t.GroupID, res.Wave.StageID, res.Wave.WaveNumber)
		stgID, wn = res.Wave.StageID, res.Wave.WaveNumber
	}
	if _, err := s.ExecuteGitIntent(ctx, GitIntentParams{
		GroupID:     t.GroupID,
		RepoID:      repoID,
		Kind:        IntentKindInvalidateWaveRef,
		TargetRef:   waveRef,
		StageID:     stgID,
		WaveNum:     wn,
		TaskID:      tid,
		TargetState: "wave_ref_invalidated",
		EventType:   "wave_ref_invalidated",
		PayloadJSON: v3MarshalPayload(map[string]any{"task_id": tid, "wave_ref": waveRef}),
	}); err != nil && !errors.Is(err, mgit.ErrRepoNotFound) {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(t.GroupID, "task_rework")
	if !res.Escalated {
		msg := fmt.Sprintf("任务 %s 被打回返工（原因：%s）。", tid, strings.TrimSpace(in.Reason))
		if res.NewApprovalID != "" {
			msg += fmt.Sprintf(" 新一次性审批凭据 approval_id=%s。", res.NewApprovalID)
		}
		s.v3WakeTaskSession(ctx, tid, string(res.Task.Status), msg, false)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"task":                 res.Task,
		"wave":                 res.Wave,
		"status":               res.Task.Status,
		"new_approval_id":      res.NewApprovalID,
		"credential":           res.Credential,
		"scope_expanded":       res.ScopeExpanded,
		"escalated":            res.Escalated,
		"invalidated_wave_ref": waveRef,
	})
}

func (s *Server) handleV3TaskInterrupt(w http.ResponseWriter, r *http.Request) {
	s.handleV3TaskSimpleAction(w, r, "interrupt")
}

func (s *Server) handleV3TaskHold(w http.ResponseWriter, r *http.Request) {
	s.handleV3TaskSimpleAction(w, r, "hold")
}

func (s *Server) handleV3TaskRelease(w http.ResponseWriter, r *http.Request) {
	s.handleV3TaskSimpleAction(w, r, "release")
}

func (s *Server) handleV3TaskSimpleAction(w http.ResponseWriter, r *http.Request, action string) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, t.GroupID); !ok {
		return
	}
	var in struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	unlock := s.LockGroup(t.GroupID)
	switch action {
	case "interrupt":
		_, err = s.engine.SendV3Interrupt(ctx, tid, v3FirstStr(in.Message, in.Reason))
	case "hold":
		_, err = s.engine.HoldV3Task(ctx, tid, in.Reason)
	case "release":
		_, err = s.engine.ReleaseV3Task(ctx, tid)
	}
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	mt, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(t.GroupID, "task_"+action)
	if action == "interrupt" {
		s.v3WakeTaskSession(ctx, tid, string(mt.Status), v3FirstStr(in.Message, in.Reason), true)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": mt, "status": mt.Status})
}

func (s *Server) handleV3ArchitectBegin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, t.GroupID); !ok {
		return
	}
	var in struct {
		SessionID string `json:"session_id"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	sess := v3FirstStr(in.SessionID, t.SessionID)
	if sess == "" {
		if p, ok := principalOf(r); ok && strings.TrimSpace(p.agentID) != "" {
			sess = p.agentID + "-" + tid
		} else {
			sess = "architect-session-" + tid
		}
	}
	unlock := s.LockGroup(t.GroupID)
	res, err := s.engine.ArchitectBeginTask(ctx, tid, sess)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": res.Task, "lease": res.Lease, "credential": res.Credential, "approval_id": res.Task.ApprovalID, "session_id": sess, "result": res})
}

func (s *Server) handleV3ArchitectFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, t.GroupID)
	if !ok || g == nil {
		return
	}
	if _, err := s.v3EnsureGroupNonTerminal(ctx, t.GroupID); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	var in struct {
		Summary             string `json:"summary"`
		VerifiedCommitSHA   string `json:"verified_commit_sha"`
		VerifiedTaskHeadSHA string `json:"verified_task_head_sha"`
		CommitSHA           string `json:"commit_sha"`
		HeadSHA             string `json:"head_sha"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	repoID := s.v3RepoID(ctx, t.GroupID)
	verifiedSHA := v3FirstStr(in.VerifiedCommitSHA, in.VerifiedTaskHeadSHA, in.CommitSHA, in.HeadSHA)
	if verifiedSHA == "" {
		if refSHA, err := s.mgitStore.ResolveRef(ctx, repoID, mgit.TaskBranchRef(t.GroupID, tid)); err == nil {
			verifiedSHA = refSHA
		}
	}
	if verifiedSHA == "" {
		s.v3WriteErr(w, fmt.Errorf("%w: architect-finish requires verified commit sha", model.ErrInvalidTransition))
		return
	}
	groupTip := s.v3GroupHead(ctx, repoID, t.GroupID)
	if strings.ToLower(groupTip) != strings.ToLower(verifiedSHA) {
		if _, err := s.ExecuteGitIntent(ctx, GitIntentParams{
			GroupID:        t.GroupID,
			RepoID:         repoID,
			TaskID:         tid,
			Kind:           IntentKindAdvanceGroupRef,
			TargetRef:      mgit.GroupMainRef(t.GroupID),
			ExpectedOldSHA: groupTip,
			ExpectedNewSHA: verifiedSHA,
			TargetState:    "architect_finish_group_cas",
			EventType:      "architect_task_group_ref_advanced",
			PayloadJSON:    v3MarshalPayload(map[string]any{"task_id": tid, "verified_commit_sha": verifiedSHA}),
		}); err != nil {
			s.v3WriteErr(w, err)
			return
		}
	}
	unlock := s.LockGroup(t.GroupID)
	mt, err := s.engine.ArchitectFinishTask(ctx, tid, in.Summary, verifiedSHA, verifiedSHA)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(t.GroupID, "architect_task_finish")
	s.v3DispatchActiveWaveTasks(ctx, t.GroupID, t.StageID)
	s.v3NotifyStageVerifyingIfNeeded(ctx, t.GroupID, t.StageID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": mt, "status": mt.Status, "group_head_sha": verifiedSHA, "merge_commit": mt.MergeCommit})
}

func (s *Server) handleV3ArchitectAbort(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tid := strings.TrimSpace(r.PathValue("tid"))
	t, err := s.engine.GetTask(ctx, tid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, t.GroupID)
	if !ok || g == nil {
		return
	}
	var in struct {
		WaveExecutor string `json:"wave_executor"`
		Executor     string `json:"executor"`
		Reassign     string `json:"reassign"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	targetExec := v3FirstStr(in.WaveExecutor, in.Executor, in.Reassign, g.DefaultExecutor, t.TargetExecutor)
	if strings.EqualFold(strings.TrimSpace(in.Reassign), "executor") {
		targetExec = v3FirstStr(in.WaveExecutor, in.Executor, g.DefaultExecutor, t.TargetExecutor)
	}
	unlock := s.LockGroup(t.GroupID)
	mw, err := s.engine.ArchitectAbortAndReassign(ctx, tid, targetExec)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(t.GroupID, "architect_task_abort")
	mt, _ := s.engine.GetTask(ctx, tid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "wave": mw, "wave_role": mw.WaveRole, "wave_status": mw.Status, "task": mt})
}

// ---------------------------------------------------------------------------
// 工作区预检与人工「继续」闭环
// ---------------------------------------------------------------------------

func (s *Server) v3ExecutorOnline(ctx context.Context, executorID string) bool {
	executorID = strings.TrimSpace(executorID)
	if executorID == "" {
		return false
	}
	if rec, err := s.executors.Get(ctx, executorID); err == nil && rec != nil {
		return rec.Status == model.ExecutorStatusOnline
	}
	if nodes, err := s.store.ListAgentNodes(ctx, db.NodeFilter{}); err == nil {
		for _, n := range nodes {
			if (n.AgentID == executorID || n.NodeID == executorID) && (n.Online || n.Status == model.ExecutorStatusOnline) {
				return true
			}
		}
	}
	return false
}

func (s *Server) v3BuildWorkspaceMatchReq(ctx context.Context, raw []byte, gid string) mgit.WorkspaceMatchRequest {
	folderName, normRemote, repoFP := s.v3GroupWSExpect(ctx, gid)
	var req mgit.WorkspaceMatchRequest
	_ = json.Unmarshal(raw, &req)
	var nested struct {
		Workspace      mgit.WorkspaceMatchRequest `json:"workspace"`
		WorkspaceFacts mgit.WorkspaceMatchRequest `json:"workspace_facts"`
		Preflight      mgit.WorkspaceMatchRequest `json:"preflight"`
	}
	_ = json.Unmarshal(raw, &nested)
	mergeWS := func(f mgit.WorkspaceMatchRequest) {
		if f.FolderExists {
			req.FolderExists = true
		}
		if f.IsGitRepo {
			req.IsGitRepo = true
		}
		if f.WorkspaceRoot != "" {
			req.WorkspaceRoot = f.WorkspaceRoot
		}
		if f.RepoTopLevel != "" {
			req.RepoTopLevel = f.RepoTopLevel
		}
		if f.FolderName != "" {
			req.FolderName = f.FolderName
		}
		if f.RemoteURL != "" {
			req.RemoteURL = f.RemoteURL
		}
		if f.NodeRemoteURL != "" {
			req.NodeRemoteURL = f.NodeRemoteURL
		}
		if f.HasRemote {
			req.HasRemote = true
		}
		if f.IsShallow {
			req.IsShallow = true
		}
		if f.IsEmptyRepo {
			req.IsEmptyRepo = true
		}
		if f.RootCommitCount != 0 {
			req.RootCommitCount = f.RootCommitCount
		}
		if f.RepoFingerprint != "" {
			req.RepoFingerprint = f.RepoFingerprint
		}
	}
	mergeWS(nested.Workspace)
	mergeWS(nested.WorkspaceFacts)
	mergeWS(nested.Preflight)
	if req.ExpectedFolder == "" {
		req.ExpectedFolder = folderName
	}
	if req.ExpectedRemoteURL == "" {
		req.ExpectedRemoteURL = mgit.SanitizeRemoteURL(normRemote)
	}
	if req.ExpectedFingerprint == "" {
		req.ExpectedFingerprint = repoFP
	}
	if req.RemoteURL == "" && req.NodeRemoteURL != "" {
		req.RemoteURL = req.NodeRemoteURL
	}
	req.RemoteURL = mgit.SanitizeRemoteURL(req.RemoteURL)
	req.NodeRemoteURL = mgit.SanitizeRemoteURL(req.NodeRemoteURL)
	req.ExpectedRemoteURL = mgit.SanitizeRemoteURL(req.ExpectedRemoteURL)
	return req
}

func (s *Server) handleV3WavePreflight(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wid := strings.TrimSpace(r.PathValue("wid"))
	wv, err := s.store.GetWave(ctx, wid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	g, ok := s.v3CheckGroup(w, r, wv.GroupID)
	if !ok || g == nil {
		return
	}
	if !s.v3RequireWaveExecutor(w, r, wv) {
		return
	}
	raw, err := v3ReadRawBody(r)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	var meta struct {
		ExecutorID string `json:"executor_id"`
	}
	_ = json.Unmarshal(raw, &meta)
	execID := v3FirstStr(meta.ExecutorID, wv.WaveExecutor)
	if !s.v3ExecutorOnline(ctx, execID) {
		err := s.store.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE waves SET blocked_reason = ?, updated_at = ? WHERE wave_id = ? AND status NOT IN (?, ?)`,
				"executor_offline", time.Now().UTC().Format(time.RFC3339Nano), wid, string(model.WaveDone), string(model.WaveBlockedWorkspace)); err != nil {
				return err
			}
			_, err := s.store.AppendGroupEventTx(ctx, tx, model.GroupEvent{
				GroupID: wv.GroupID, EventType: "executor_offline", ActorRole: "hub",
				PayloadJSON: v3MarshalPayload(map[string]any{"wave_id": wid, "executor_id": execID, "blocked_reason": "executor_offline"}),
			})
			return err
		})
		if err != nil {
			s.v3WriteErr(w, err)
			return
		}
		uw, _ := s.store.GetWave(ctx, wid)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "executor_offline", "reason": "executor_offline", "preflight": map[string]any{"ok": false, "code": "executor_offline", "message": "target executor is offline"}, "wave": uw})
		return
	}

	req := s.v3BuildWorkspaceMatchReq(ctx, raw, wv.GroupID)
	res := mgit.EvaluateWorkspaceMatch(req)
	if !res.OK {
		unlock := s.LockGroup(wv.GroupID)
		err := s.engine.BlockV3WaveWorkspace(ctx, wid, res.Code)
		unlock()
		if err != nil {
			s.v3WriteErr(w, err)
			return
		}
		uw, _ := s.store.GetWave(ctx, wid)
		s.v3AfterMutation(wv.GroupID, "workspace_preflight_failed")
		s.v3NotifyMilestone(ctx, notify.EventManualGate, wv.GroupID, "", "工作区预检失败，需人工建仓并点击继续", fmt.Sprintf("Wave %s (%s): %s", wid, execID, res.Message))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": string(model.WaveBlockedWorkspace), "reason": "workspace_preflight", "preflight": res, "wave": uw})
		return
	}

	unlock := s.LockGroup(wv.GroupID)
	if wv.Status == model.WaveStaged {
		if err := s.store.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE waves SET status = ?, blocked_reason = ?, updated_at = ? WHERE wave_id = ? AND status = ?`,
				string(model.WaveActive), "", time.Now().UTC().Format(time.RFC3339Nano), wid, string(model.WaveStaged)); err != nil {
				return err
			}
			_, err := s.store.AppendGroupEventTx(ctx, tx, model.GroupEvent{
				GroupID: wv.GroupID, EventType: "wave_started", ActorRole: "hub",
				PayloadJSON: v3MarshalPayload(map[string]any{"wave_id": wid, "via": "workspace_preflight"}),
			})
			return err
		}); err != nil {
			unlock()
			s.v3WriteErr(w, err)
			return
		}
	}
	unlock()
	s.v3AfterMutation(wv.GroupID, "workspace_preflight_passed")
	s.v3DispatchActiveWaveTasks(ctx, wv.GroupID, wv.StageID)
	uw, _ := s.store.GetWave(ctx, wid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "preflight_passed", "preflight": res, "wave": uw})
}

func (s *Server) handleV3WorkspaceContinue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wid := strings.TrimSpace(r.PathValue("wid"))
	wv, err := s.store.GetWave(ctx, wid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	if _, ok := s.v3CheckGroup(w, r, wv.GroupID); !ok {
		return
	}
	raw, err := v3ReadRawBody(r)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	var probe map[string]any
	_ = json.Unmarshal(raw, &probe)
	_, hasRoot := probe["workspace_root"]
	_, hasFolder := probe["folder_exists"]
	if _, nested := probe["workspace"]; nested || hasRoot || hasFolder {
		req := s.v3BuildWorkspaceMatchReq(ctx, raw, wv.GroupID)
		res := mgit.EvaluateWorkspaceMatch(req)
		if !res.OK {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": map[string]string{"code": "workspace_preflight_failed", "message": res.Message}, "code": "workspace_preflight_failed", "preflight": res})
			return
		}
	}
	unlock := s.LockGroup(wv.GroupID)
	err = s.engine.ContinueV3WaveWorkspace(ctx, wid)
	unlock()
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	s.v3AfterMutation(wv.GroupID, "workspace_continued")
	s.v3DispatchActiveWaveTasks(ctx, wv.GroupID, wv.StageID)
	uw, _ := s.store.GetWave(ctx, wid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "wave": uw, "status": uw.Status})
}

// ---------------------------------------------------------------------------
// 持久游标事件（HTTP JSON / SSE）、pending-actions、清理队列、metrics
// ---------------------------------------------------------------------------

var v3SemanticWakeupSet = map[string]bool{
	"plan_batch_ready":       true,
	"wave_ready_for_review":  true,
	"architect_task_ready":   true,
	"stage_verifying_ready":  true,
	"stage_verify_escalated": true,
	"wave_exception":         true,
	"wave_merge_escalated":   true,
	"executor_question":      true,
	"task_failed_escalated":  true,
}

func (s *Server) handleV3GroupEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3RequireGroupParticipant(w, r, gid); !ok {
		return
	}
	sinceSeq, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("since_seq")), 10, 64)
	if sinceSeq <= 0 {
		if lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastID != "" {
			if v, err := strconv.ParseInt(lastID, 10, 64); err == nil && v > 0 {
				sinceSeq = v
			}
		}
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	if limit <= 0 {
		limit = 500
	}

	wantsSSE := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	if v := strings.TrimSpace(r.URL.Query().Get("stream")); v == "1" || strings.EqualFold(v, "true") {
		wantsSSE = true
	}
	if !wantsSSE {
		if p, ok := principalOf(r); ok && (p.admin || p.role == RoleArchitect) {
			s.hub.touchArchitectSeen(gid, time.Now().UTC())
		}
		events, err := s.store.ListGroupEventsSince(ctx, gid, sinceSeq, limit)
		if err != nil {
			s.v3WriteErr(w, err)
			return
		}
		cursor := sinceSeq
		for _, ev := range events {
			if ev.GroupSeq > cursor {
				cursor = ev.GroupSeq
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group_id": gid, "events": events, "last_seq": cursor, "next_since_seq": cursor})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "sse_unsupported", "response writer does not support flush")
		return
	}
	// 仅在调用方显式指定 timeout_ms 时启用短超时（如测试）；缺省保持长连接并由 hub 事件即时唤醒 + 30s 心跳保活。
	var deadlineCh <-chan time.Time
	if rawTimeout := strings.TrimSpace(r.URL.Query().Get("timeout_ms")); rawTimeout != "" {
		if timeoutMS, err := strconv.Atoi(rawTimeout); err == nil && timeoutMS > 0 {
			if timeoutMS > 300000 {
				timeoutMS = 300000
			}
			timer := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
			defer timer.Stop()
			deadlineCh = timer.C
		}
	}
	maxEvents, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("max_events")))

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if p, ok := principalOf(r); ok && (p.admin || p.role == RoleArchitect) {
		s.hub.addGroupWatcher(gid)
		s.hub.touchArchitectSeen(gid, time.Now().UTC())
		defer s.hub.removeGroupWatcher(gid)
	}
	notifyCh, unsub := s.hub.subscribeV3Group(gid)
	defer unsub()
	keepAlive := time.NewTicker(sseKeepAlive)
	defer keepAlive.Stop()
	// 安全兜底刷新（外部直接写 SQLite 时也能在 2s 内被发现，正常路径由 notifyCh 0ms 即时唤醒）。
	safetyTick := time.NewTicker(2 * time.Second)
	defer safetyTick.Stop()

	cursor := sinceSeq
	sent := 0
	flushSince := func() bool {
		events, err := s.store.ListGroupEventsSince(ctx, gid, cursor, limit)
		if err != nil {
			return true
		}
		for _, ev := range events {
			data, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "id: %d\nevent: group_event\ndata: %s\n\n", ev.GroupSeq, data)
			if ev.GroupSeq > cursor {
				cursor = ev.GroupSeq
			}
			sent++
			if maxEvents > 0 && sent >= maxEvents {
				flusher.Flush()
				return true
			}
		}
		flusher.Flush()
		return false
	}
	if flushSince() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadlineCh:
			return
		case <-notifyCh:
			if flushSince() {
				return
			}
		case <-safetyTick.C:
			if flushSince() {
				return
			}
		case <-keepAlive.C:
			_, _ = io.WriteString(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) handleV3PendingActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	g, ok := s.v3CheckGroup(w, r, gid)
	if !ok || g == nil {
		return
	}
	snap, err := s.engine.GetV3GroupSnapshot(ctx, gid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	sinceSeq, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("since_seq")), 10, 64)
	events, err := s.store.ListGroupEventsSince(ctx, gid, sinceSeq, 1000)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	cursor := sinceSeq
	wakeups := []model.GroupEvent{}
	for _, ev := range events {
		if ev.GroupSeq > cursor {
			cursor = ev.GroupSeq
		}
		if v3SemanticWakeupSet[ev.EventType] {
			wakeups = append(wakeups, ev)
		}
	}
	if maxSeq, err := s.v3MaxGroupSeq(ctx, gid); err == nil && maxSeq > cursor {
		cursor = maxSeq
	}

	actions := []map[string]any{}
	for _, st := range snap.Stages {
		switch st.Status {
		case model.StageVerifying:
			if st.LastVerifiedGroupSHA != "" && st.ReviewedCommitSHA != "" && st.ReviewedCommitSHA == st.LastVerifiedGroupSHA {
				actions = append(actions, map[string]any{"action": "seal_or_reject_stage", "kind": "stage_verifying_ready", "group_id": gid, "stage_id": st.StageID, "reviewed_commit_sha": st.ReviewedCommitSHA})
			} else if st.LastVerifiedGroupSHA != "" {
				actions = append(actions, map[string]any{"action": "helper_review", "kind": "stage_helper_review", "group_id": gid, "stage_id": st.StageID, "reviewed_commit_sha": st.LastVerifiedGroupSHA})
			}
		case model.StageVerifyFailedFixing:
			if st.FixSubStatus == model.StageFixArchitectFixing {
				actions = append(actions, map[string]any{"action": "append_repair_wave_and_start", "kind": "stage_verify_escalated", "group_id": gid, "stage_id": st.StageID})
			}
		}
	}
	for _, wv := range snap.Waves {
		switch wv.Status {
		case model.WavePendingReview:
			actions = append(actions, map[string]any{"action": "approve_wave", "kind": "wave_ready_for_review", "group_id": gid, "stage_id": wv.StageID, "wave_id": wv.WaveID, "wave_number": wv.WaveNumber})
		case model.WaveBlockedWorkspace:
			actions = append(actions, map[string]any{"action": "workspace_continue", "kind": "workspace_preflight", "group_id": gid, "stage_id": wv.StageID, "wave_id": wv.WaveID, "reason": "workspace_preflight", "requires_human_admin": true})
		case model.WaveBlockedException:
			actions = append(actions, map[string]any{"action": "resolve_escalation", "kind": "wave_exception", "group_id": gid, "stage_id": wv.StageID, "wave_id": wv.WaveID, "reason": wv.BlockedReason})
		}
	}
	pendingByWave := map[string][]string{}
	for _, t := range snap.Tasks {
		if t.Status == model.StatusPendingApproval {
			for _, wv := range snap.Waves {
				if wv.StageID == t.StageID && wv.WaveNumber == t.WaveNumber {
					pendingByWave[wv.WaveID] = append(pendingByWave[wv.WaveID], t.TaskID)
				}
			}
		}
		if t.Status == model.StatusEscalated {
			actions = append(actions, map[string]any{"action": "resolve_escalation", "kind": "task_escalated", "group_id": gid, "stage_id": t.StageID, "task_id": t.TaskID, "reason": t.EscalationReason})
		}
	}
	for wid, ids := range pendingByWave {
		actions = append(actions, map[string]any{"action": "approve_plans", "kind": "plan_batch_ready", "group_id": gid, "wave_id": wid, "task_ids": ids})
	}
	if g.Status == model.GroupReadyToMerge {
		actions = append(actions, map[string]any{"action": "merge_group", "kind": "group_ready_to_merge", "group_id": gid})
	}
	sort.Slice(actions, func(i, j int) bool {
		bi, _ := json.Marshal(actions[i])
		bj, _ := json.Marshal(actions[j])
		return string(bi) < string(bj)
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"group_id":       gid,
		"group_status":   g.Status,
		"actions":        actions,
		"wakeup_events":  wakeups,
		"last_seq":       cursor,
		"next_since_seq": cursor,
	})
}

func (s *Server) v3MaxGroupSeq(ctx context.Context, gid string) (int64, error) {
	var maxSeq sql.NullInt64
	if err := s.store.DB().QueryRowContext(ctx, `SELECT MAX(group_seq) FROM group_events WHERE group_id = ?`, gid).Scan(&maxSeq); err != nil {
		return 0, err
	}
	if maxSeq.Valid {
		return maxSeq.Int64, nil
	}
	return 0, nil
}

func (s *Server) handleV3ListCleanupJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("group_id"))
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	query := `SELECT group_id, node_id, signature, status, attempts, next_retry_at, last_error, acked_at, created_at, updated_at FROM cleanup_jobs WHERE 1=1`
	args := []any{}
	if q != "" {
		query += ` AND group_id = ?`
		args = append(args, q)
	}
	if nodeID != "" {
		query += ` AND node_id = ?`
		args = append(args, nodeID)
	}
	if status != "" && status != "all" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY created_at ASC, group_id ASC, node_id ASC`
	rows, err := s.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	defer func() { _ = rows.Close() }()
	type cleanupJobListItem struct {
		model.CleanupJob
		JobID string `json:"job_id"`
	}
	items := []cleanupJobListItem{}
	for rows.Next() {
		var j model.CleanupJob
		if err := rows.Scan(&j.GroupID, &j.NodeID, &j.Signature, &j.Status, &j.Attempts, &j.NextRetryAt, &j.LastError, &j.AckedAt, &j.CreatedAt, &j.UpdatedAt); err != nil {
			s.v3WriteErr(w, err)
			return
		}
		items = append(items, cleanupJobListItem{CleanupJob: j, JobID: v3pCleanupJobID(j.GroupID, j.NodeID)})
	}
	if err := rows.Err(); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobs": items})
}

func (s *Server) handleV3AckCleanupJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gid := strings.TrimSpace(r.PathValue("gid"))
	var in struct {
		NodeID  string   `json:"node_id"`
		NodeIDs []string `json:"node_ids"`
	}
	if err := v3Decode(r, &in); err != nil {
		s.v3WriteErr(w, err)
		return
	}
	nodes := append([]string{}, in.NodeIDs...)
	if strings.TrimSpace(in.NodeID) != "" {
		nodes = append(nodes, in.NodeID)
	}
	if len(nodes) == 0 {
		if p, ok := principalOf(r); ok && strings.TrimSpace(p.nodeID) != "" {
			nodes = append(nodes, p.nodeID)
		}
	}
	if len(nodes) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "node_id or node_ids is required for cleanup ack")
		return
	}
	// 非管理员节点令牌只能 ACK 自己名下的清理作业，禁止代他人签收。
	if p, ok := principalOf(r); ok && !p.admin && strings.TrimSpace(p.nodeID) != "" {
		for _, id := range nodes {
			trimmed := strings.TrimSpace(id)
			if trimmed != "" && trimmed != p.nodeID && (strings.TrimSpace(p.agentID) == "" || trimmed != p.agentID) {
				writeError(w, http.StatusForbidden, "forbidden", "node token may only ack its own cleanup job")
				return
			}
		}
	}
	acked := make([]string, 0, len(nodes))
	seen := map[string]bool{}
	for _, id := range nodes {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if err := s.store.AckCleanupJob(ctx, gid, id); err != nil {
			s.v3WriteErr(w, err)
			return
		}
		acked = append(acked, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group_id": gid, "acked": acked})
}

func (s *Server) handleV3GroupMetrics(w http.ResponseWriter, r *http.Request) {
	gid := strings.TrimSpace(r.PathValue("gid"))
	if _, ok := s.v3CheckGroup(w, r, gid); !ok {
		return
	}
	m, err := s.store.GroupV3Metrics(r.Context(), gid)
	if err != nil {
		s.v3WriteErr(w, err)
		return
	}
	snap, _ := s.engine.GetV3GroupSnapshot(r.Context(), gid)
	executorTasks, architectTasks := 0, 0
	autoFixAttempts := 0
	if snap != nil {
		for _, t := range snap.Tasks {
			if t.AssigneeRole == model.AssigneeRoleArchitect {
				architectTasks++
			} else {
				executorTasks++
			}
		}
		for _, st := range snap.Stages {
			autoFixAttempts += st.AutoFixAttempts
		}
	}
	executorTaskRatio := 0.0
	if total := executorTasks + architectTasks; total > 0 {
		executorTaskRatio = float64(executorTasks) / float64(total)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"metrics":                m,
		"architect_wakeups":      m.ArchitectWakeups,
		"approval_rounds":        m.ApprovalRounds,
		"estimated_input_tokens": m.EstimatedInputTokens,
		"gate1_rounds":           m.Gate1Rounds,
		"gate2_rounds":           m.Gate2Rounds,
		"executor_tasks":         executorTasks,
		"architect_tasks":        architectTasks,
		"executor_task_ratio":    executorTaskRatio,
		"auto_fix_attempts":      autoFixAttempts,
	})
}
