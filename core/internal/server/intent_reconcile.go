package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// 跨 SQLite / Managed Git 持久意图对账与大组单写锁（docs/ARCHITECTURE.md §4.3、§6.1、§6.1.0b）。
// 铁律：
//  1. 同一大组的 Git CAS、状态迁移、abandon-group 与意图前滚在同一进程内按 group_id 严格互斥；
//  2. op_intents(pending) 必须先于 Git CAS 独立提交落库；Git CAS 成功后若 SQLite 未提交，重启对账只能
//     依据裸仓 target_ref 真实 SHA 前滚或安全释放，绝不盲删 base/group/merged 等任何受控 ref；
//  3. 终态（done/merged/abandoned）大组拒绝任何状态回写；abandon-group 绝不等待离线节点 ACK。

const (
	IntentKindInitGroupRefs     = "init_group_refs"
	IntentKindAdvanceGroupRef   = "advance_group_ref"
	IntentKindCreateMergedRef   = "create_merged_ref"
	IntentKindInvalidateWaveRef = "invalidate_wave_ref"
	IntentKindUpdateRef         = "update_ref"

	intentZeroSHA           = "0000000000000000000000000000000000000000"
	defaultIntentEventType  = "op_intent_committed"
	groupAbandonedEventType = "group_abandoned"
	intentActorRole         = "hub"
	cleanupJobSignatureSalt = "maesgate-cleanup-job-v1"
	cleanupSigningKeyFile   = "cleanup_signing.key"
)

var (
	// ErrGroupTerminal 表示大组已处于不可逆终态（done/merged/abandoned），拒绝任何回写。
	ErrGroupTerminal = errors.New("server: group already in terminal status")
	// ErrIntentCommitInterrupted 表示 Git CAS 已成功但 SQLite 提交前中断（故障注入或上下文取消），意图保留 pending 待对账。
	ErrIntentCommitInterrupted = errors.New("server: interrupted after git cas before sqlite commit")
	errIntentAlreadyCommitted  = errors.New("server: op_intent already committed")
)

// ---------------------------------------------------------------------------
// GroupWriteLocker：按 group_id 维度的进程内单写锁
// ---------------------------------------------------------------------------

type groupWriteLockEntry struct {
	mu   sync.Mutex
	refs int
}

// GroupWriteLocker 为每个 group_id 维护独立互斥锁；引用计数归零后回收条目避免常驻膨胀。
type GroupWriteLocker struct {
	mu    sync.Mutex
	locks map[string]*groupWriteLockEntry
}

// NewGroupWriteLocker 构造独立的大组写锁注册表。
func NewGroupWriteLocker() *GroupWriteLocker {
	return &GroupWriteLocker{locks: make(map[string]*groupWriteLockEntry)}
}

// LockGroup 阻塞获取 gid 对应的写锁，返回释放函数（调用方须 defer 调用，不可同栈重入同 gid）。
func (l *GroupWriteLocker) LockGroup(gid string) func() {
	if l == nil {
		return func() {}
	}
	key := strings.TrimSpace(gid)
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*groupWriteLockEntry)
	}
	ent, ok := l.locks[key]
	if !ok {
		ent = &groupWriteLockEntry{}
		l.locks[key] = ent
	}
	ent.refs++
	l.mu.Unlock()

	ent.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			ent.mu.Unlock()
			l.mu.Lock()
			ent.refs--
			if ent.refs <= 0 {
				delete(l.locks, key)
			}
			l.mu.Unlock()
		})
	}
}

// hubGroupWriteLocker 是 Hub 进程级共享锁表：保证同一 Hub 进程内全部 Server 路径互斥同一 group_id。
var hubGroupWriteLocker = NewGroupWriteLocker()

// GroupWriteLocker 返回当前进程共享的大组写锁注册表。
func (s *Server) GroupWriteLocker() *GroupWriteLocker { return hubGroupWriteLocker }

// LockGroup 获取 gid 大组写锁并返回释放函数。
func (s *Server) LockGroup(gid string) func() { return hubGroupWriteLocker.LockGroup(gid) }

// ---------------------------------------------------------------------------
// ExecuteGitIntent：跨 SQLite / Managed Git 原子执行封装
// ---------------------------------------------------------------------------

// GitIntentParams 描述一次跨存储操作意图及其 Git CAS 与目标状态迁移。
type GitIntentParams struct {
	OpID           string `json:"op_id"`
	RequestID      string `json:"request_id"`
	GroupID        string `json:"group_id"`
	TaskID         string `json:"task_id"`
	RepoID         string `json:"repo_id"`          // Managed Git 裸仓 ID；为空默认 GroupID
	Kind           string `json:"kind"`             // init_group_refs / advance_group_ref / create_merged_ref / invalidate_wave_ref / update_ref
	TargetRef      string `json:"target_ref"`       // 目标完整 ref（或简写 base/group/merged）
	StageID        string `json:"stage_id"`         // invalidate_wave_ref 可选显式阶段 ID
	WaveNum        int    `json:"wave_num"`         // invalidate_wave_ref 可选显式批次号
	BaseCommit     string `json:"base_commit"`      // init_group_refs 初始基线 commit
	ExpectedOldSHA string `json:"expected_old_sha"` // 预期旧 SHA；空或全零表示 ref 不存在
	ExpectedNewSHA string `json:"expected_new_sha"` // 预期新 SHA；删除语义可传空或全零
	TargetState    string `json:"target_state"`     // 大组状态字符串或结构化 JSON（group_status/stage_status/wave_status/task_status）
	EventType      string `json:"event_type"`       // 持久 group_events 事件类型
	PayloadJSON    string   `json:"payload_json"`     // 事件负载 JSON（自动附带 repo_id 与 op_id）
	Nonce          string   `json:"nonce"`            // 预留 nonce
	CleanupNodeIDs []string `json:"cleanup_node_ids"` // 若意图将大组推进到 merged，在同 SQLite 事务内原子入队签名清理作业

	// CAS 自定义 Git CAS 闭包；非 nil 时优先于内置 Kind 分支执行。若返回错误，意图安全标记 aborted。
	CAS func(ctx context.Context) error `json:"-"`
	// BeforeCommit 在 Git CAS 成功后、SQLite 提交前调用；返回错误模拟 Hub 崩溃（保留 pending 意图，不写状态/事件）。
	BeforeCommit func(ctx context.Context) error `json:"-"`
}

// OpIntentReconcileResult 是一次意图对账的可观测汇总（记录 op_id 列表）。
type OpIntentReconcileResult struct {
	RolledForward []string `json:"rolled_forward"`
	Aborted       []string `json:"aborted"`
	Warnings      []string `json:"warnings"`
}

const intentReconcileColumns = `op_id, request_id, group_id, task_id, kind, target_ref, expected_old_sha, expected_new_sha, target_state, event_type, payload_json, nonce, status, last_error, created_at, updated_at`

type intentRowScanner interface {
	Scan(dest ...any) error
}

func scanIntentRow(sc intentRowScanner) (*model.OpIntent, error) {
	var it model.OpIntent
	if err := sc.Scan(&it.OpID, &it.RequestID, &it.GroupID, &it.TaskID, &it.Kind, &it.TargetRef,
		&it.ExpectedOldSHA, &it.ExpectedNewSHA, &it.TargetState, &it.EventType, &it.PayloadJSON,
		&it.Nonce, &it.Status, &it.LastError, &it.CreatedAt, &it.UpdatedAt); err != nil {
		return nil, err
	}
	return &it, nil
}

func intentNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func randomIntentHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// GetOpIntent 按 op_id 读取持久意图快照（不存在时包装 model.ErrNotFound）。
func (s *Server) GetOpIntent(ctx context.Context, opID string) (*model.OpIntent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	it, err := scanIntentRow(s.store.DB().QueryRowContext(ctx,
		`SELECT `+intentReconcileColumns+` FROM op_intents WHERE op_id = ?`, strings.TrimSpace(opID)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: op_intent %s", model.ErrNotFound, opID)
	}
	if err != nil {
		return nil, fmt.Errorf("server: get op_intent %s: %w", opID, err)
	}
	return it, nil
}

func canonicalIntentKind(kind string) string {
	switch strings.TrimSpace(kind) {
	case IntentKindInitGroupRefs, "init_group":
		return IntentKindInitGroupRefs
	case IntentKindAdvanceGroupRef, "advance_group":
		return IntentKindAdvanceGroupRef
	case IntentKindCreateMergedRef, "create_merged":
		return IntentKindCreateMergedRef
	case IntentKindInvalidateWaveRef, "invalidate_wave":
		return IntentKindInvalidateWaveRef
	case IntentKindUpdateRef, "", "cas", "generic":
		return IntentKindUpdateRef
	default:
		return strings.TrimSpace(kind)
	}
}

func resolveIntentTargetRef(p GitIntentParams, kind string) string {
	gid := strings.TrimSpace(p.GroupID)
	r := strings.TrimSpace(p.TargetRef)
	if r != "" {
		switch r {
		case "base":
			return mgit.GroupBaseRef(gid)
		case "group":
			return mgit.GroupMainRef(gid)
		case "merged":
			return mgit.GroupMergedRef(gid)
		}
		return r
	}
	switch kind {
	case IntentKindCreateMergedRef:
		return mgit.GroupMergedRef(gid)
	case IntentKindInvalidateWaveRef:
		if strings.TrimSpace(p.StageID) != "" {
			return mgit.WaveBranchRef(gid, strings.TrimSpace(p.StageID), p.WaveNum)
		}
		return ""
	default:
		return mgit.GroupMainRef(gid)
	}
}

// normalizeGitOID 将空串与全零 OID 统一归一为 ""（表示 ref 不存在），其余转小写 40 hex。
func normalizeGitOID(sha string) string {
	s := strings.ToLower(strings.TrimSpace(sha))
	if s == "" || strings.Trim(s, "0") == "" {
		return ""
	}
	return s
}

func sameGitOID(a, b string) bool {
	return normalizeGitOID(a) == normalizeGitOID(b)
}

func withIntentRepoIDPayload(raw, repoID string) (string, error) {
	m := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
			return "", fmt.Errorf("%w: intent payload_json must be a JSON object", model.ErrInvalidTransition)
		}
	}
	m["repo_id"] = repoID
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func repoIDFromIntent(it *model.OpIntent) string {
	if it != nil && strings.TrimSpace(it.PayloadJSON) != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(it.PayloadJSON), &m); err == nil {
			if s, ok := m["repo_id"].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	if it == nil {
		return ""
	}
	return strings.TrimSpace(it.GroupID)
}

// expectedNewSHAForIntent 在写 pending 意图前确定 expected_new_sha，确保 Git CAS 崩溃后重启可据此比对。
func (s *Server) expectedNewSHAForIntent(ctx context.Context, kind, repoID, gid, targetRef string, p GitIntentParams) (string, error) {
	if strings.TrimSpace(p.ExpectedNewSHA) != "" {
		return strings.ToLower(strings.TrimSpace(p.ExpectedNewSHA)), nil
	}
	switch kind {
	case IntentKindInitGroupRefs:
		bc := strings.TrimSpace(p.BaseCommit)
		if targetRef == mgit.GroupBaseRef(gid) {
			return bc, nil
		}
		if tip, err := s.mgitStore.ResolveRef(ctx, repoID, mgit.GroupMainRef(gid)); err == nil && strings.TrimSpace(tip) != "" {
			return tip, nil
		}
		return bc, nil
	case IntentKindCreateMergedRef:
		tip, err := s.mgitStore.ResolveRef(ctx, repoID, mgit.GroupMainRef(gid))
		if err != nil {
			return "", fmt.Errorf("resolve group head for deterministic merged intent: %w", err)
		}
		return strings.ToLower(strings.TrimSpace(tip)), nil
	case IntentKindInvalidateWaveRef:
		return intentZeroSHA, nil
	default:
		return "", nil
	}
}

// ExecuteGitIntent 在大组单写锁内执行：先落库 pending 意图 → Managed Git CAS → 单 SQLite 事务提交目标状态+事件+committed。
// Git CAS 失败安全标记 aborted；Git CAS 后 SQLite 提交前失败保留 pending，交由 ReconcileOpIntents 前滚，绝不丢提交。
func (s *Server) ExecuteGitIntent(ctx context.Context, params GitIntentParams) (*model.OpIntent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gid := strings.TrimSpace(params.GroupID)
	if gid == "" {
		return nil, fmt.Errorf("%w: git intent group_id is required", model.ErrInvalidTransition)
	}
	unlock := s.LockGroup(gid)
	defer unlock()

	kind := canonicalIntentKind(params.Kind)
	if params.CAS == nil {
		switch kind {
		case IntentKindInitGroupRefs, IntentKindAdvanceGroupRef, IntentKindCreateMergedRef, IntentKindInvalidateWaveRef, IntentKindUpdateRef:
		default:
			return nil, fmt.Errorf("%w: unsupported git intent kind %q", model.ErrInvalidTransition, params.Kind)
		}
	}
	targetRef := resolveIntentTargetRef(params, kind)
	if targetRef == "" {
		return nil, fmt.Errorf("%w: git intent target_ref is required", model.ErrInvalidTransition)
	}
	repoID := strings.TrimSpace(params.RepoID)
	if repoID == "" {
		repoID = gid
	}

	// 终态大组预检：拒绝向终态大组发起带目标状态写入的新意图（applyIntentTargetStateTx 内亦有硬校验兜底）。
	if strings.TrimSpace(params.TargetState) != "" {
		if st, exists, err := readIntentGroupStatus(ctx, s.store.DB(), gid); err == nil && exists && isHardTerminalGroupStatus(st) {
			return nil, fmt.Errorf("%w: group %s status=%s", ErrGroupTerminal, gid, st)
		}
	}

	expectedNew, err := s.expectedNewSHAForIntent(ctx, kind, repoID, gid, targetRef, params)
	if err != nil {
		return nil, err
	}
	expectedOld := strings.ToLower(strings.TrimSpace(params.ExpectedOldSHA))
	if kind == IntentKindAdvanceGroupRef && expectedOld == "" {
		if tip, err := s.mgitStore.ResolveRef(ctx, repoID, mgit.GroupMainRef(gid)); err == nil {
			expectedOld = tip
		}
	}

	opID := strings.TrimSpace(params.OpID)
	if opID == "" {
		opID = "op-" + randomIntentHex(12)
	}

	// 显式传入重复 op_id 时的幂等处理：已 committed 直接返回原快照，已 aborted 拒绝复用，pending 继续执行。
	existing, getErr := s.GetOpIntent(ctx, opID)
	if getErr != nil && !errors.Is(getErr, model.ErrNotFound) {
		return nil, getErr
	}
	var it *model.OpIntent
	if getErr == nil {
		switch existing.Status {
		case model.OpIntentCommitted:
			return existing, nil
		case model.OpIntentAborted:
			return nil, fmt.Errorf("%w: op_intent %s already aborted", model.ErrInvalidTransition, opID)
		default:
			it = existing
		}
	} else {
		payload, err := withIntentRepoIDPayload(params.PayloadJSON, repoID)
		if err != nil {
			return nil, err
		}
		if len(params.CleanupNodeIDs) > 0 {
			var pm map[string]any
			if json.Unmarshal([]byte(payload), &pm) == nil && pm != nil {
				pm["cleanup_node_ids"] = params.CleanupNodeIDs
				if b, merr := json.Marshal(pm); merr == nil {
					payload = string(b)
				}
			}
		}
		eventType := strings.TrimSpace(params.EventType)
		if eventType == "" {
			eventType = defaultIntentEventType
		}
		it = &model.OpIntent{
			OpID:           opID,
			RequestID:      strings.TrimSpace(params.RequestID),
			GroupID:        gid,
			TaskID:         strings.TrimSpace(params.TaskID),
			Kind:           kind,
			TargetRef:      targetRef,
			ExpectedOldSHA: expectedOld,
			ExpectedNewSHA: expectedNew,
			TargetState:    params.TargetState,
			EventType:      eventType,
			PayloadJSON:    payload,
			Nonce:          strings.TrimSpace(params.Nonce),
			Status:         model.OpIntentPending,
		}
		// 步骤 1：先于 Git CAS 将 pending 意图独立事务提交落库（进程崩溃后重启仍可查到）。
		if err := s.store.CreateOpIntent(ctx, nil, *it); err != nil {
			return nil, err
		}
	}

	// 步骤 2：在 Managed Git 裸仓执行 CAS（不持有 SQLite 写事务，避免长事务与子进程 IO 叠加）。
	var casErr error
	if params.CAS != nil {
		casErr = params.CAS(ctx)
	} else {
		casErr = s.runManagedGitCAS(ctx, kind, repoID, gid, targetRef, expectedOld, it.ExpectedNewSHA, params)
	}
	if casErr != nil {
		_ = s.store.MarkOpIntentAborted(ctx, opID, "git cas failed: "+casErr.Error())
		return nil, fmt.Errorf("server: git intent %s CAS failed: %w", opID, casErr)
	}

	// 步骤 3 前故障注入/上下文取消：Git 已推进，严禁标 aborted，保留 pending 等待启动前滚。
	if params.BeforeCommit != nil {
		if herr := params.BeforeCommit(ctx); herr != nil {
			return nil, fmt.Errorf("%w: %v", ErrIntentCommitInterrupted, herr)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrIntentCommitInterrupted, ctxErr)
	}

	// 步骤 4：单 SQLite 事务原子提交目标状态迁移 + 持久 group_events + committed。
	txErr := s.store.InTx(ctx, func(tx *sql.Tx) error {
		return s.commitOpIntentTx(ctx, tx, opID)
	})
	if txErr != nil && !errors.Is(txErr, errIntentAlreadyCommitted) {
		return nil, fmt.Errorf("server: commit op_intent %s after git cas failed (kept pending for reconcile): %w", opID, txErr)
	}
	return s.GetOpIntent(ctx, opID)
}

// runManagedGitCAS 执行内置或通用裸仓 CAS，绝不使用本地工作树。
func (s *Server) runManagedGitCAS(ctx context.Context, kind, repoID, gid, targetRef, expectedOld, expectedNew string, p GitIntentParams) error {
	switch kind {
	case IntentKindInitGroupRefs:
		bc := strings.TrimSpace(p.BaseCommit)
		if bc == "" {
			bc = strings.TrimSpace(p.ExpectedNewSHA)
		}
		if bc == "" {
			return fmt.Errorf("%w: init_group_refs requires base_commit or expected_new_sha", model.ErrInvalidTransition)
		}
		return s.mgitStore.InitGroupRefs(ctx, repoID, gid, bc)
	case IntentKindAdvanceGroupRef:
		return s.mgitStore.AdvanceGroupRefCAS(ctx, repoID, gid, expectedOld, expectedNew)
	case IntentKindCreateMergedRef:
		_, err := s.mgitStore.CreateMergedRefDeterministic(ctx, repoID, gid)
		return err
	case IntentKindInvalidateWaveRef:
		sid := strings.TrimSpace(p.StageID)
		wn := p.WaveNum
		if pgid, psid, pwn, ok := mgit.ParseWaveRef(targetRef); ok {
			if pgid != gid {
				return fmt.Errorf("%w: wave ref group %s mismatch group %s", mgit.ErrRefNotAllowed, pgid, gid)
			}
			if sid == "" {
				sid, wn = psid, pwn
			}
		}
		return s.mgitStore.InvalidateWaveRef(ctx, repoID, gid, sid, wn)
	default:
		return s.genericBareUpdateRefCAS(ctx, repoID, targetRef, expectedOld, expectedNew)
	}
}

// genericBareUpdateRefCAS 对任意合法 ref 执行 git update-ref CAS；严禁删除 base/group/merged 受控分支。
func (s *Server) genericBareUpdateRefCAS(ctx context.Context, repoID, targetRef, expectedOld, expectedNew string) error {
	if strings.TrimSpace(targetRef) == "" || !strings.HasPrefix(targetRef, "refs/") || strings.Contains(targetRef, "..") || strings.ContainsAny(targetRef, " \t\n") {
		return fmt.Errorf("%w: invalid target ref %q", mgit.ErrInvalidRef, targetRef)
	}
	if normalizeGitOID(expectedNew) == "" {
		switch mgit.ClassifyManagedRef(targetRef) {
		case mgit.RefKindBase, mgit.RefKindGroup, mgit.RefKindMerged:
			return fmt.Errorf("%w: refusing to delete protected ref %q", mgit.ErrRefNotAllowed, targetRef)
		}
	}
	repoDir, err := s.mgitStore.RepoDir(repoID)
	if err != nil {
		return err
	}
	if info, statErr := os.Stat(filepath.Join(repoDir, "HEAD")); statErr == nil && !info.IsDir() {
		// 裸仓已存在
	} else if normalizeGitOID(expectedNew) != "" {
		if _, err := s.mgitStore.EnsureRepo(ctx, repoID); err != nil {
			return err
		}
	}
	newArg := strings.TrimSpace(expectedNew)
	if newArg == "" {
		newArg = intentZeroSHA
	}
	oldArg := strings.TrimSpace(expectedOld)
	if oldArg == "" {
		oldArg = intentZeroSHA
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "update-ref", targetRef, newArg, oldArg)
	cmd.Env = intentGitEnv()
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git update-ref %s: %w: %s", targetRef, runErr, strings.TrimSpace(string(out)))
	}
	return nil
}

func intentGitEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}

// commitOpIntentTx 在调用方已持有的单个 SQLite 事务内应用 target_state、追加 group_events 并置 committed。
// ExecuteGitIntent 正常路径与 ReconcileOpIntents 前滚路径共用此函数，保证正常提交与崩溃前滚结果完全一致。
func (s *Server) commitOpIntentTx(ctx context.Context, tx *sql.Tx, opID string) error {
	it, err := scanIntentRow(tx.QueryRowContext(ctx, `SELECT `+intentReconcileColumns+` FROM op_intents WHERE op_id = ?`, opID))
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: op_intent %s", model.ErrNotFound, opID)
	}
	if err != nil {
		return err
	}
	if it.Status == model.OpIntentCommitted {
		return errIntentAlreadyCommitted
	}
	if it.Status != model.OpIntentPending {
		return fmt.Errorf("%w: op_intent %s in status %s cannot commit", model.ErrInvalidTransition, opID, it.Status)
	}

	if err := applyIntentTargetStateTx(ctx, tx, it); err != nil {
		return err
	}

	// 若本次意图将大组推进至 merged 且携带 cleanup_node_ids，在同一 SQLite 事务内原子入队签名清理作业
	// （正常提交与崩溃重启前滚共享此路径，绝不因双事务崩溃漏清树）。
	if it.Kind == IntentKindCreateMergedRef {
		if nodeIDs := intentCleanupNodeIDs(it.PayloadJSON); len(nodeIDs) > 0 {
			key, kerr := s.CleanupSigningKey()
			if kerr != nil {
				return fmt.Errorf("server: cleanup signing key for %s: %w", it.GroupID, kerr)
			}
			jobs := make([]model.CleanupJob, 0, len(nodeIDs))
			for _, id := range nodeIDs {
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				jobs = append(jobs, model.CleanupJob{
					GroupID:   it.GroupID,
					NodeID:    id,
					Signature: SignCleanupJobSignature(key, it.GroupID, id),
					Status:    model.CleanupJobPending,
				})
			}
			if len(jobs) > 0 {
				if err := s.store.EnqueueCleanupJobsTx(ctx, tx, jobs); err != nil {
					return err
				}
			}
		}
	}

	eventType := strings.TrimSpace(it.EventType)
	if eventType == "" {
		eventType = defaultIntentEventType
	}
	payload := strings.TrimSpace(it.PayloadJSON)
	if payload == "" {
		payload = "{}"
	}
	var pm map[string]any
	if json.Unmarshal([]byte(payload), &pm) == nil && pm != nil {
		if _, ok := pm["op_id"]; !ok {
			pm["op_id"] = it.OpID
		}
		if _, ok := pm["target_ref"]; !ok && it.TargetRef != "" {
			pm["target_ref"] = it.TargetRef
		}
		if b, merr := json.Marshal(pm); merr == nil {
			payload = string(b)
		}
	}
	if _, err := s.store.AppendGroupEventTx(ctx, tx, model.GroupEvent{
		GroupID:     it.GroupID,
		TaskID:      it.TaskID,
		EventType:   eventType,
		PayloadJSON: payload,
		ActorRole:   intentActorRole,
	}); err != nil {
		return err
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE op_intents SET status = ?, last_error = '', updated_at = ? WHERE op_id = ? AND status = ?`,
		string(model.OpIntentCommitted), intentNow(), opID, string(model.OpIntentPending))
	if err != nil {
		return fmt.Errorf("db: mark op_intent %s committed: %w", opID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("server: op_intent %s status changed concurrently during commit", opID)
	}
	return nil
}

func intentCleanupNodeIDs(payloadJSON string) []string {
	if strings.TrimSpace(payloadJSON) == "" {
		return nil
	}
	var pm map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &pm); err != nil || pm == nil {
		return nil
	}
	raw, ok := pm["cleanup_node_ids"]
	if !ok || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// target_state 解析与事务内状态迁移（不调用任何自建事务的 Store 方法，杜绝单连接死锁）
// ---------------------------------------------------------------------------

type intentTargetStateSpec struct {
	GroupStatus  string `json:"group_status"`
	TaskID       string `json:"task_id"`
	TaskStatus   string `json:"task_status"`
	StageID      string `json:"stage_id"`
	StageStatus  string `json:"stage_status"`
	FixSubStatus string `json:"fix_sub_status"`
	WaveID       string `json:"wave_id"`
	WaveStatus   string `json:"wave_status"`
}

func isHardTerminalGroupStatus(st string) bool {
	switch model.GroupStatus(strings.TrimSpace(st)) {
	case model.GroupDone, model.GroupMerged, model.GroupAbandoned:
		return true
	}
	return false
}

func isKnownGroupStatusToken(st string) bool {
	switch model.GroupStatus(strings.TrimSpace(st)) {
	case model.GroupStaged, model.GroupActive, model.GroupReadyToMerge, model.GroupMerged, model.GroupAbandoned,
		model.GroupRunning, model.GroupPendingMerge, model.GroupFrozen, model.GroupDone:
		return true
	}
	return false
}

func canTransitionGroupStatus(from, to string) bool {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == to || isHardTerminalGroupStatus(from) || !isKnownGroupStatusToken(to) {
		return false
	}
	if model.CanTransitionGroup(model.GroupStatus(from), model.GroupStatus(to)) {
		return true
	}
	// 非终态大组允许 abandon；兼容 v2.0 遗留组状态（running/pending_merge/frozen）向四层状态迁移。
	if to == string(model.GroupAbandoned) {
		return true
	}
	switch from {
	case string(model.GroupRunning):
		return to == string(model.GroupActive) || to == string(model.GroupReadyToMerge)
	case string(model.GroupPendingMerge):
		return to == string(model.GroupReadyToMerge) || to == string(model.GroupMerged) || to == string(model.GroupActive)
	case string(model.GroupFrozen):
		return to == string(model.GroupActive) || to == string(model.GroupReadyToMerge)
	}
	return false
}

type intentSQLQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func readIntentGroupStatus(ctx context.Context, q intentSQLQuerier, groupID string) (string, bool, error) {
	var st string
	err := q.QueryRowContext(ctx, `SELECT status FROM groups WHERE group_id = ?`, groupID).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return st, true, nil
}

func applyIntentGroupStatusTx(ctx context.Context, tx *sql.Tx, groupID, target string) error {
	groupID = strings.TrimSpace(groupID)
	target = strings.TrimSpace(target)
	if groupID == "" || target == "" {
		return fmt.Errorf("%w: group_status requires non-empty group_id and status", model.ErrInvalidTransition)
	}
	cur, exists, err := readIntentGroupStatus(ctx, tx, groupID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: group %s", model.ErrNotFound, groupID)
	}
	if isHardTerminalGroupStatus(cur) {
		return fmt.Errorf("%w: group %s status=%s rejects write %s", ErrGroupTerminal, groupID, cur, target)
	}
	if cur == target {
		return nil // 幂等：已处于目标状态（非终态）视为已应用
	}
	if !canTransitionGroupStatus(cur, target) {
		return fmt.Errorf("%w: group %s %s -> %s", model.ErrInvalidTransition, groupID, cur, target)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE groups SET status = ?, updated_at = ? WHERE group_id = ?`, target, intentNow(), groupID); err != nil {
		return fmt.Errorf("db: update group %s status: %w", groupID, err)
	}
	return nil
}

func applyIntentTargetStateTx(ctx context.Context, tx *sql.Tx, it *model.OpIntent) error {
	ts := strings.TrimSpace(it.TargetState)
	if ts == "" {
		return nil
	}
	if strings.HasPrefix(ts, "{") {
		var spec intentTargetStateSpec
		if err := json.Unmarshal([]byte(ts), &spec); err != nil {
			return fmt.Errorf("%w: invalid target_state JSON: %v", model.ErrInvalidTransition, err)
		}
		if strings.TrimSpace(spec.GroupStatus) != "" {
			if err := applyIntentGroupStatusTx(ctx, tx, it.GroupID, spec.GroupStatus); err != nil {
				return err
			}
		}
		if strings.TrimSpace(spec.TaskStatus) != "" {
			tid := strings.TrimSpace(spec.TaskID)
			if tid == "" {
				tid = strings.TrimSpace(it.TaskID)
			}
			if err := applyIntentTaskStatusTx(ctx, tx, tid, spec.TaskStatus); err != nil {
				return err
			}
		}
		if strings.TrimSpace(spec.StageStatus) != "" {
			if err := applyIntentStageStatusTx(ctx, tx, spec.StageID, spec.StageStatus, spec.FixSubStatus); err != nil {
				return err
			}
		}
		if strings.TrimSpace(spec.WaveStatus) != "" {
			if err := applyIntentWaveStatusTx(ctx, tx, spec.WaveID, spec.WaveStatus); err != nil {
				return err
			}
		}
		return nil
	}
	// 简写形式：纯大组状态字符串（如 "active" / "ready_to_merge"）直接迁移大组状态；
	// 非状态枚举的标签视为纯意图标记，仅落库事件而不篡改 groups.status。
	if isKnownGroupStatusToken(ts) {
		return applyIntentGroupStatusTx(ctx, tx, it.GroupID, ts)
	}
	return nil
}

func applyIntentTaskStatusTx(ctx context.Context, tx *sql.Tx, taskID, target string) error {
	if taskID == "" {
		return fmt.Errorf("%w: task_status requires task_id", model.ErrInvalidTransition)
	}
	var cur string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE task_id = ?`, taskID).Scan(&cur); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", model.ErrNotFound, taskID)
		}
		return err
	}
	to := model.TaskStatus(strings.TrimSpace(target))
	if cur == to.String() {
		return nil
	}
	curSt := model.TaskStatus(cur)
	if curSt.IsTerminal() || !model.CanTransitionTask(curSt, to) {
		return fmt.Errorf("%w: task %s %s -> %s", model.ErrInvalidTransition, taskID, cur, to)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ? WHERE task_id = ?`, to.String(), taskID); err != nil {
		return fmt.Errorf("db: update task %s status: %w", taskID, err)
	}
	return nil
}

func applyIntentStageStatusTx(ctx context.Context, tx *sql.Tx, stageID, target, fixSub string) error {
	stageID = strings.TrimSpace(stageID)
	if stageID == "" {
		return fmt.Errorf("%w: stage_status requires stage_id", model.ErrInvalidTransition)
	}
	var cur, curSub string
	if err := tx.QueryRowContext(ctx, `SELECT status, fix_sub_status FROM stages WHERE stage_id = ?`, stageID).Scan(&cur, &curSub); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: stage %s", model.ErrNotFound, stageID)
		}
		return err
	}
	to := model.StageStatus(strings.TrimSpace(target))
	if cur == to.String() && to != model.StageVerifyFailedFixing {
		return nil
	}
	if !model.CanTransitionStage(model.StageStatus(cur), to) {
		return fmt.Errorf("%w: stage %s %s -> %s", model.ErrInvalidTransition, stageID, cur, to)
	}
	sub := model.StageFixNone
	if to == model.StageVerifyFailedFixing {
		if strings.TrimSpace(fixSub) != "" {
			sub = model.StageFixSubStatus(strings.TrimSpace(fixSub))
		} else {
			sub = model.StageFixSubStatus(curSub)
		}
		if sub != model.StageFixAutoFixing && sub != model.StageFixArchitectFixing {
			return fmt.Errorf("%w: stage %s requires valid fix_sub_status", model.ErrInvalidTransition, stageID)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stages SET status = ?, fix_sub_status = ?, updated_at = ? WHERE stage_id = ?`,
		to.String(), string(sub), intentNow(), stageID); err != nil {
		return fmt.Errorf("db: update stage %s status: %w", stageID, err)
	}
	return nil
}

func applyIntentWaveStatusTx(ctx context.Context, tx *sql.Tx, waveID, target string) error {
	waveID = strings.TrimSpace(waveID)
	if waveID == "" {
		return fmt.Errorf("%w: wave_status requires wave_id", model.ErrInvalidTransition)
	}
	var role, cur, reason string
	if err := tx.QueryRowContext(ctx, `SELECT wave_role, status, blocked_reason FROM waves WHERE wave_id = ?`, waveID).Scan(&role, &cur, &reason); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: wave %s", model.ErrNotFound, waveID)
		}
		return err
	}
	to := model.WaveStatus(strings.TrimSpace(target))
	if cur == to.String() {
		return nil
	}
	if !model.CanTransitionWaveForRole(model.WaveRole(role), model.WaveStatus(cur), to) {
		return fmt.Errorf("%w: wave %s (%s) %s -> %s", model.ErrInvalidTransition, waveID, role, cur, to)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE waves SET status = ?, blocked_reason = ?, updated_at = ? WHERE wave_id = ?`,
		to.String(), reason, intentNow(), waveID); err != nil {
		return fmt.Errorf("db: update wave %s status: %w", waveID, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// ReconcileOpIntents：启动按 pending 意图与裸仓真实 ref SHA 前滚或安全释放
// ---------------------------------------------------------------------------

func (s *Server) resolveIntentRefSHA(ctx context.Context, repoID, ref string) (string, error) {
	sha, err := s.mgitStore.ResolveRef(ctx, repoID, ref)
	if errors.Is(err, mgit.ErrRefNotFound) || errors.Is(err, mgit.ErrRepoNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sha), nil
}

// ReconcileOpIntents 遍历全部 pending 操作意图：
//   - target_ref 当前 SHA == expected_new_sha（Git CAS 成功、SQLite 未提交）：单事务前滚 target_state + group_events + committed；
//   - target_ref 当前 SHA == expected_old_sha（或双方均为不存在）：安全标记 aborted；
//   - 其他分歧 SHA：保持 pending 并记录告警，绝不强制回写或删除任何 ref（绝不盲删 base/group/merged）。
func (s *Server) ReconcileOpIntents(ctx context.Context) (*OpIntentReconcileResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pending, err := s.store.ListPendingOpIntents(ctx)
	if err != nil {
		return nil, err
	}
	res := &OpIntentReconcileResult{RolledForward: []string{}, Aborted: []string{}, Warnings: []string{}}
	for i := range pending {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, ctxErr
		}
		it := &pending[i]
		unlock := s.LockGroup(it.GroupID)
		s.reconcileOneOpIntent(ctx, it, res)
		unlock()
	}
	return res, nil
}

func (s *Server) reconcileOneOpIntent(ctx context.Context, it *model.OpIntent, res *OpIntentReconcileResult) {
	if strings.TrimSpace(it.TargetRef) == "" {
		res.Warnings = append(res.Warnings, "op_intent "+it.OpID+" missing target_ref; left pending")
		return
	}
	repoID := repoIDFromIntent(it)
	curSHA, err := s.resolveIntentRefSHA(ctx, repoID, it.TargetRef)
	if err != nil {
		res.Warnings = append(res.Warnings, "op_intent "+it.OpID+" resolve ref error: "+err.Error())
		return
	}

	normCur := normalizeGitOID(curSHA)
	normOld := normalizeGitOID(it.ExpectedOldSHA)
	normNew := normalizeGitOID(it.ExpectedNewSHA)

	rollForward := false
	if normNew != "" {
		rollForward = normCur == normNew
	} else {
		// 删除类意图（expected_new 为零/空）：ref 原先存在且现已不存在，说明删除 CAS 已成功。
		rollForward = normCur == "" && normOld != ""
	}

	if rollForward {
		txErr := s.store.InTx(ctx, func(tx *sql.Tx) error {
			return s.commitOpIntentTx(ctx, tx, it.OpID)
		})
		switch {
		case txErr == nil:
			res.RolledForward = append(res.RolledForward, it.OpID)
		case errors.Is(txErr, errIntentAlreadyCommitted):
			// 已被并发路径提交，幂等成功
		case errors.Is(txErr, ErrGroupTerminal):
			// 大组已进入终态：硬拒绝覆写终态，将未落地意图安全释放为 aborted。
			_ = s.store.MarkOpIntentAborted(ctx, it.OpID, "reconcile: group terminal; roll-forward rejected")
			res.Aborted = append(res.Aborted, it.OpID)
		default:
			res.Warnings = append(res.Warnings, "op_intent "+it.OpID+" roll-forward failed: "+txErr.Error())
		}
		return
	}

	if normCur == normOld {
		if err := s.store.MarkOpIntentAborted(ctx, it.OpID, "reconcile: target ref unchanged at expected_old_sha; git CAS not applied"); err != nil {
			res.Warnings = append(res.Warnings, "op_intent "+it.OpID+" abort failed: "+err.Error())
			return
		}
		res.Aborted = append(res.Aborted, it.OpID)
		return
	}

	res.Warnings = append(res.Warnings,
		fmt.Sprintf("op_intent %s ref %s tip %s diverges from expected_old=%s and expected_new=%s; kept pending without touching ref",
			it.OpID, it.TargetRef, normCur, normOld, normNew))
}

// ---------------------------------------------------------------------------
// AbandonGroupImmediate：终态冻结 + 租约/凭据吊销 + 签名清理作业同事务入队
// ---------------------------------------------------------------------------

// CleanupJobSigningPayload 返回清理作业签名的规范字节串（group_id 与 node_id 绑定，防跨组/跨节点重放）。
func CleanupJobSigningPayload(groupID, nodeID string) []byte {
	return []byte(cleanupJobSignatureSalt + "\n" + strings.TrimSpace(groupID) + "\n" + strings.TrimSpace(nodeID))
}

// SignCleanupJobSignature 使用 HMAC-SHA256 计算清理作业签名（hex 编码）。
func SignCleanupJobSignature(key []byte, groupID, nodeID string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(CleanupJobSigningPayload(groupID, nodeID))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyCleanupJobSignature 使用恒定时间比较校验清理作业签名是否合法。
func VerifyCleanupJobSignature(key []byte, job model.CleanupJob) bool {
	want := SignCleanupJobSignature(key, job.GroupID, job.NodeID)
	return hmac.Equal([]byte(want), []byte(strings.TrimSpace(job.Signature)))
}

// CleanupSigningKey 读取（首次自动生成并 0600 持久化）本 Hub 的清理作业 HMAC 签名密钥。
func (s *Server) CleanupSigningKey() ([]byte, error) {
	path := filepath.Join(s.opts.HomeDir, cleanupSigningKeyFile)
	if b, err := os.ReadFile(path); err == nil && len(b) >= 32 {
		return b, nil
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			if b, rerr := os.ReadFile(path); rerr == nil && len(b) >= 32 {
				return b, nil
			}
		}
		return nil, err
	}
	_, werr := f.Write(key)
	cerr := f.Close()
	if werr != nil {
		return nil, werr
	}
	if cerr != nil {
		return nil, cerr
	}
	return key, nil
}

// VerifyCleanupJobSignature 使用本 Hub 持久化密钥校验节点收到的清理作业签名。
func (s *Server) VerifyCleanupJobSignature(job model.CleanupJob) (bool, error) {
	key, err := s.CleanupSigningKey()
	if err != nil {
		return false, err
	}
	return VerifyCleanupJobSignature(key, job), nil
}

// AbandonGroupImmediate 在大组单写锁与单个 SQLite 事务内立即终止大组：
//  1. 校验大组非终态（done/merged/abandoned 终态硬拒绝回写并整体回滚）；
//  2. 吊销全部活跃会话租约（lease_epoch+1 且置 revoked_at）与未消费审批凭据；
//  3. groups.status 立即置为 abandoned，并写入持久 group_events（group_abandoned，分配单调 group_seq）；
//  4. 为全部参与节点（无论在线或离线）入队带 HMAC 签名的 cleanup_jobs，绝不检查在线状态或等待离线 ACK。
func (s *Server) AbandonGroupImmediate(ctx context.Context, groupID, reason string, participatingNodeIDs []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gid := strings.TrimSpace(groupID)
	if gid == "" {
		return fmt.Errorf("%w: abandon group requires group_id", model.ErrInvalidTransition)
	}
	unlock := s.LockGroup(gid)
	defer unlock()

	// 签名密钥文件准备放在事务外，遵循事务内零外部文件 IO 纪律。
	key, err := s.CleanupSigningKey()
	if err != nil {
		return fmt.Errorf("server: load cleanup signing key: %w", err)
	}

	nodeIDs := make([]string, 0, len(participatingNodeIDs))
	seen := make(map[string]struct{}, len(participatingNodeIDs))
	for _, n := range participatingNodeIDs {
		id := strings.TrimSpace(n)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)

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
		cur, exists, err := readIntentGroupStatus(ctx, tx, gid)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: group %s", model.ErrNotFound, gid)
		}
		if isHardTerminalGroupStatus(cur) {
			return fmt.Errorf("%w: group %s status=%s cannot be abandoned or rewritten", ErrGroupTerminal, gid, cur)
		}
		now := intentNow()
		leaseRes, err := tx.ExecContext(ctx,
			`UPDATE session_leases SET lease_epoch = lease_epoch + 1, revoked_at = ? WHERE group_id = ? AND revoked_at = ''`, now, gid)
		if err != nil {
			return fmt.Errorf("db: revoke group session leases on abandon %s: %w", gid, err)
		}
		revokedLeases, _ := leaseRes.RowsAffected()

		credRes, err := tx.ExecContext(ctx,
			`UPDATE approval_credentials SET revoked_at = ? WHERE group_id = ? AND consumed_at = '' AND revoked_at = ''`, now, gid)
		if err != nil {
			return fmt.Errorf("db: revoke group credentials on abandon %s: %w", gid, err)
		}
		revokedCreds, _ := credRes.RowsAffected()

		if _, err := tx.ExecContext(ctx, `UPDATE groups SET status = ?, updated_at = ? WHERE group_id = ?`,
			string(model.GroupAbandoned), now, gid); err != nil {
			return fmt.Errorf("db: set group %s abandoned: %w", gid, err)
		}

		payloadBytes, _ := json.Marshal(map[string]any{
			"group_id":            gid,
			"reason":              reason,
			"from_status":         cur,
			"revoked_leases":      revokedLeases,
			"revoked_credentials": revokedCreds,
			"cleanup_node_ids":    nodeIDs,
			"cleanup_node_count":  len(nodeIDs),
		})
		if _, err := s.store.AppendGroupEventTx(ctx, tx, model.GroupEvent{
			GroupID:     gid,
			EventType:   groupAbandonedEventType,
			PayloadJSON: string(payloadBytes),
			ActorRole:   intentActorRole,
		}); err != nil {
			return err
		}

		// EnqueueCleanupJobsTx 内部 runInTx 复用当前 tx，幂等保证重放不覆盖已有作业。
		if err := s.store.EnqueueCleanupJobsTx(ctx, tx, jobs); err != nil {
			return err
		}
		return nil
	})
}
