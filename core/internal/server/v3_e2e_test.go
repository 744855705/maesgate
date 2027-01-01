package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
	"github.com/744855705/maesgate/core/internal/dag"
	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/model"
)

// ============================================================================
// Phase 4 多机闭环 E2E：机 A（架构师本地仓）↔ Hub（项目级裸仓 + pre-receive +
// SQLite）↔ 机 B（执行器不同绝对路径仓）。纯本地可复现、-race 安全、零外网依赖。
// ============================================================================

// e2eGit 以完全清理 GIT_DIR/GIT_WORK_TREE 等父进程环境后的最小环境执行 git，
// 避免被测试进程或宿主 git 环境污染。
func e2eGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := e2eGitAllowFail(t, dir, args...)
	if err != nil {
		t.Fatalf("e2eGit %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(out)
}

func e2eGitAllowFail(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=MaesGate E2E",
		"GIT_AUTHOR_EMAIL=e2e@maesgate.local",
		"GIT_COMMITTER_NAME=MaesGate E2E",
		"GIT_COMMITTER_EMAIL=e2e@maesgate.local",
		"LC_ALL=C",
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func e2eWriteFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func e2eReadFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

type e2eOriginSnapshot struct {
	refs []string
	objs []string
}

func e2eSnapshotOrigin(t *testing.T, orgDir string) e2eOriginSnapshot {
	t.Helper()
	refs := e2eGit(t, orgDir, "for-each-ref", "--format=%(refname) %(objectname)")
	objs := e2eGit(t, orgDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	return e2eOriginSnapshot{refs: strings.Split(refs, "\n"), objs: strings.Split(objs, "\n")}
}

func e2eAssertOriginUnchanged(t *testing.T, orgDir string, before e2eOriginSnapshot) {
	t.Helper()
	after := e2eSnapshotOrigin(t, orgDir)
	if strings.Join(before.refs, "\n") != strings.Join(after.refs, "\n") {
		t.Fatalf("origin refs changed:\nbefore=%v\nafter=%v", before.refs, after.refs)
	}
	if strings.Join(before.objs, "\n") != strings.Join(after.objs, "\n") {
		t.Fatalf("origin object set changed (len %d -> %d)", len(before.objs), len(after.objs))
	}
}

// e2eInitMachineRepo 建立机器本地仓库：带真实 origin remote（供归一化 URL 识别）、
// 受跟踪 .gitignore 与业务基线提交。
func e2eInitMachineRepo(t *testing.T, dir, remoteURL string) (base, trackedGitignore string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir machine dir: %v", err)
	}
	e2eGit(t, dir, "init", "-b", "main")
	e2eGit(t, dir, "config", "user.name", "MaesGate E2E")
	e2eGit(t, dir, "config", "user.email", "e2e@maesgate.local")
	e2eGit(t, dir, "remote", "add", "origin", remoteURL)
	trackedGitignore = "*.log\n# tracked gitignore must stay byte-identical\n"
	e2eWriteFile(t, dir, ".gitignore", trackedGitignore)
	e2eWriteFile(t, dir, "app.go", "package app\n\nconst Version = 1\n")
	e2eWriteFile(t, dir, "README.md", "demo repo\n")
	e2eGit(t, dir, "add", "-A")
	e2eGit(t, dir, "commit", "-m", "base commit")
	base = e2eGit(t, dir, "rev-parse", "HEAD")
	return base, trackedGitignore
}

// e2eCloneMachineB 模拟人工在执行器主机建仓：从真实远端克隆（得到同一基线提交），
// 再把 origin 指向远端归一化 URL，保持与机 A 完全不同的绝对路径。
func e2eCloneMachineB(t *testing.T, dir, originDir, remoteURL string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatalf("mkdir machine-b parent: %v", err)
	}
	e2eGit(t, filepath.Dir(dir), "clone", "--quiet", originDir, dir)
	e2eGit(t, dir, "config", "user.name", "MaesGate E2E")
	e2eGit(t, dir, "config", "user.email", "e2e@maesgate.local")
	e2eGit(t, dir, "remote", "set-url", "origin", remoteURL)
	return e2eGit(t, dir, "rev-parse", "HEAD")
}

// e2eTopology 是模拟多机拓扑：origin.git（真实远端只读参照）+ 机 A 架构师仓 + Hub
// （项目级裸仓 + SQLite + HTTP API + pre-receive）+ 机 B 执行器仓（绝对路径完全不同）。
type e2eTopology struct {
	t              *testing.T
	hub            *harness
	cookie         string
	csrf           string
	orgBase        string
	mA             string
	mB             string
	repoID         string
	baseSHA        string
	execID         string
	execToken      string
	gitURL         string
	execAuth       string
	managedRepoDir string
	trackedGitign  string
	originSnapshot e2eOriginSnapshot
}

func e2eNewTopology(t *testing.T) *e2eTopology {
	t.Helper()
	setupIntentTestGitEnv(t)
	h, cookie, csrf := v3tSetup(t)
	setupClusterHookHelper(t, h)

	root := t.TempDir()
	orgDir := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(orgDir, 0o755); err != nil {
		t.Fatalf("mkdir origin: %v", err)
	}
	e2eGit(t, orgDir, "init", "--bare", "-b", "main")
	remoteURL := "git@github.com:maesgate-e2e/demo-repo.git"

	mA := filepath.Join(root, "machine-a", "demo-repo")
	baseSHA, tracked := e2eInitMachineRepo(t, mA, remoteURL)
	e2eGit(t, orgDir, "fetch", "--quiet", mA, "HEAD:refs/heads/main")

	mB := filepath.Join(root, "machine-b", "demo-repo") // 尚未建仓

	const repoID = "e2e-proj-multi-machine"
	if _, err := h.server.mgitStore.EnsureRepo(context.Background(), repoID); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	managedRepoDir, err := h.server.mgitStore.RepoDir(repoID)
	if err != nil {
		t.Fatalf("RepoDir: %v", err)
	}
	e2eGit(t, managedRepoDir, "fetch", "--no-tags", "--quiet", mA, baseSHA)

	// 与 wave_executor 同 agentID 的执行器节点：pre-receive 身份绑定才匹配。
	const execID = "dsh-e2e-exec"
	execToken := createExecutorNode(t, h, "node-e2e-exec", execID)
	if _, err := h.server.executors.Register(context.Background(), model.ExecutorRecord{
		ExecutorID: execID, DisplayName: "e2e exec", Kind: "dsh", NodeID: "node-e2e-exec",
	}); err != nil {
		t.Fatalf("register executor: %v", err)
	}

	topo := &e2eTopology{
		t: t, hub: h, cookie: cookie, csrf: csrf,
		orgBase: orgDir, mA: mA, mB: mB,
		repoID: repoID, baseSHA: baseSHA, execID: execID, execToken: execToken,
		gitURL:         h.http.URL + "/git/" + repoID + ".git",
		execAuth:       "http.extraHeader=Authorization: Bearer " + execToken,
		managedRepoDir: managedRepoDir,
		trackedGitign:  tracked,
	}
	topo.originSnapshot = e2eSnapshotOrigin(t, orgDir)
	return topo
}

func (p *e2eTopology) adminHdr() map[string]string { return v3tAdminHdr(p.cookie, p.csrf) }

func (p *e2eTopology) execHdr() map[string]string {
	return map[string]string{"Authorization": "Bearer " + p.execToken}
}

func (p *e2eTopology) createGroupBody(gid, sid string, tasks []dag.V3TaskSpec, verifyCmds []string) map[string]any {
	return map[string]any{
		"group_id":                 gid,
		"project_id":               p.repoID,
		"repo_path":                p.mA,
		"folder_name":              "demo-repo",
		"normalized_remote_url":    "github.com/maesgate-e2e/demo-repo",
		"base_commit":              p.baseSHA,
		"title":                    "e2e group " + gid,
		"owner_architect":          "antigravity",
		"default_executor":         p.execID,
		"default_model":            "kimi-k3",
		"default_model_provider":   "openai",
		"default_reasoning_effort": "high",
		"stages": []dag.V3StageSpec{{
			StageID: sid, Seq: 1, Title: "stage " + sid,
			StageVerifyCommands: verifyCmds,
			Tasks:               tasks,
		}},
	}
}

// e2eWorkspaceFacts 以真实机 B 目录（或缺失目录）构造工作区预检请求体。
func e2eWorkspaceFacts(dir string) map[string]any {
	facts := map[string]any{
		"folder_name":    "demo-repo",
		"remote_url":     "git@github.com:maesgate-e2e/demo-repo.git",
		"has_remote":     true,
		"workspace_root": dir,
	}
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		facts["folder_exists"] = true
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			facts["is_git_repo"] = true
			facts["repo_toplevel"] = dir
		}
	}
	return facts
}

func e2eWave(t *testing.T, h *harness, cookie, csrf, gid, stageID string, waveNum int) model.Wave {
	t.Helper()
	snap := v3tGetSnapshot(t, h, cookie, csrf, gid)
	w := v3tWaveByNum(snap, stageID, waveNum)
	if w.WaveID == "" {
		t.Fatalf("wave %s/%d not found in %s", stageID, waveNum, gid)
	}
	return w
}

var e2eReqSeq atomic.Int64

func e2eReqID(prefix string) string { return fmt.Sprintf("e2e-%s-%d", prefix, e2eReqSeq.Add(1)) }

// e2eCommitOn 在本地仓从 parent 检出并写文件提交（清零未跟踪残留后的显式 diff）。
func e2eCommitOn(t *testing.T, dir, parent string, files map[string]string, msg string) string {
	t.Helper()
	e2eGit(t, dir, "checkout", "-f", "--detach", parent)
	e2eGit(t, dir, "clean", "-fd")
	for name, content := range files {
		e2eWriteFile(t, dir, name, content)
	}
	e2eGit(t, dir, "add", "-A")
	e2eGit(t, dir, "commit", "-m", msg)
	return e2eGit(t, dir, "rev-parse", "HEAD")
}

func e2eSetRef(t *testing.T, dir, ref, sha string) {
	t.Helper()
	e2eGit(t, dir, "update-ref", ref, sha)
}

func e2eRefSHA(t *testing.T, dir, ref string) string {
	t.Helper()
	out, err := e2eGitAllowFail(t, dir, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func e2ePush(t *testing.T, dir, gitURL, refspec string, configs ...string) (string, error) {
	t.Helper()
	args := make([]string, 0, len(configs)*2+3)
	for _, cfg := range configs {
		args = append(args, "-c", cfg)
	}
	args = append(args, "push", gitURL, refspec)
	return e2eGitAllowFail(t, dir, args...)
}

func e2eEventsContain(body map[string]any, want string) bool {
	events, _ := body["events"].([]any)
	for _, raw := range events {
		ev, _ := raw.(map[string]any)
		if ev != nil && ev["event_type"] == want {
			return true
		}
	}
	return false
}

func e2ePanelCommand(t *testing.T, panel map[string]any, mode string) map[string]any {
	t.Helper()
	list, ok := panel["commands"].([]any)
	if !ok {
		t.Fatalf("landing-panel commands missing: %v", panel)
	}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item != nil && item["mode"] == mode {
			return item
		}
	}
	t.Fatalf("command mode %s not found: %v", mode, panel)
	return nil
}

// e2ePlanTask 以执行器 Token 提交任务计划并通过 Wave 级 Gate 1 批审。
func e2ePlanTask(t *testing.T, h *harness, cookie, csrf string, execHdr map[string]string, tid string, files []string, commands []string, waveID string) map[string]string {
	t.Helper()
	code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/plan", map[string]any{
		"files": files, "commands": commands, "summary": "plan " + tid, "rollback": "git restore",
	}, execHdr)
	v3tRequireCode(t, code, http.StatusOK, body)
	if body["status"] != string(model.StatusPendingApproval) {
		t.Fatalf("task %s expected pending_approval, got %v", tid, body["status"])
	}
	code, resp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+waveID+"/approve-plans", map[string]any{
		"request_id": e2eReqID("approve-plans-" + waveID),
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, resp)
	creds, _ := resp["credentials"].(map[string]any)
	out := map[string]string{}
	for k, v := range creds {
		out[k], _ = v.(string)
	}
	if out[tid] == "" {
		t.Fatalf("approve-plans returned no credential for %s: %v", tid, resp)
	}
	return out
}

// e2eSubmitVerify 调 submit-verify 落库 verified_task_head_sha。
func e2eSubmitVerify(t *testing.T, h *harness, execHdr map[string]string, tid, sha string) {
	t.Helper()
	code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/verify", map[string]any{
		"verified_task_head_sha": sha,
	}, execHdr)
	v3tRequireCode(t, code, http.StatusOK, body)
}

// e2eExecPush 让机 B 推送任务分支（带一次性凭据 / 会话 / 租约代数请求头）。
func e2eExecPush(t *testing.T, dir, gitURL, refspec string, execAuth, credID, session string, epoch int64) (string, error) {
	t.Helper()
	return e2ePush(t, dir, gitURL, refspec, execAuth,
		"http.extraHeader="+credentialHeader+": "+credID,
		"http.extraHeader="+gitSessionHeader+": "+session,
		"http.extraHeader="+leaseEpochHeader+": "+fmt.Sprint(epoch),
		"http.extraHeader="+v3ModeHeader+": 1")
}

// e2eMergeAndApproveWave 合并并审批无冲突执行器 Wave，返回 wave_commit_sha。
func e2eMergeAndApproveWave(t *testing.T, h *harness, cookie, csrf, waveID string) string {
	t.Helper()
	code, mergeResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+waveID+"/merge", map[string]any{
		"request_id": e2eReqID("merge-" + waveID),
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, mergeResp)
	if mergeResp["status"] != string(model.WavePendingReview) {
		t.Fatalf("wave %s merge expected pending_review, got %v", waveID, mergeResp)
	}
	sha, _ := mergeResp["wave_commit_sha"].(string)
	if sha == "" {
		t.Fatalf("wave %s merge missing wave_commit_sha: %v", waveID, mergeResp)
	}
	code, appResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+waveID+"/approve", map[string]any{
		"request_id": e2eReqID("approve-" + waveID),
	}, v3tAdminHdr(cookie, csrf))
	v3tRequireCode(t, code, http.StatusOK, appResp)
	if appResp["group_head_sha"] != sha {
		t.Fatalf("approve-wave group_head_sha=%v want %s", appResp["group_head_sha"], sha)
	}
	return sha
}

// e2eStartExec 调 start-execution 并返回 approval_id / lease / credential。
func e2eStartExec(t *testing.T, h *harness, execHdr map[string]string, tid, sess string) (string, *model.SessionLease, *model.ApprovalCredential) {
	t.Helper()
	code, body, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/"+tid+"/start-execution", map[string]any{
		"session_id": sess,
	}, execHdr)
	v3tRequireCode(t, code, http.StatusOK, body)
	var res struct {
		ApprovalID string                    `json:"approval_id"`
		Lease      *model.SessionLease       `json:"lease"`
		Credential *model.ApprovalCredential `json:"credential"`
	}
	v3tBind(t, body, &res)
	if res.ApprovalID == "" || res.Lease == nil || res.Credential == nil {
		t.Fatalf("start-execution %s missing fields: %v", tid, body)
	}
	return res.ApprovalID, res.Lease, res.Credential
}

// TestV3E2EMultiMachineFullLoop 正向全链路 + 负样本硬断言。
func TestV3E2EMultiMachineFullLoop(t *testing.T) {
	topo := e2eNewTopology(t)
	h := topo.hub
	ctx := context.Background()

	const gid = "GE2E-MAIN"
	const sid = "SE2E-MAIN"
	code, createResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups", topo.createGroupBody(gid, sid, []dag.V3TaskSpec{
		{TaskID: "E2E-W1-T1", Title: "w1 t1", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: topo.execID},
		{TaskID: "E2E-W1-T2", Title: "w1 t2", AssigneeRole: model.AssigneeRoleExecutor, Wave: 1, WaveExecutor: topo.execID},
	}, []string{"sh -c 'true'"}), topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, createResp)

	// ============ 1) 工作区缺失拦截与人工继续 ============
	code, startResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/start", map[string]any{}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, startResp)
	w1 := e2eWave(t, h, topo.cookie, topo.csrf, gid, sid, 1)
	snap := v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid)
	if snap.Group.Status != model.GroupActive || snap.Stages[0].StageBaseSHA != topo.baseSHA {
		t.Fatalf("after start-stage group=%s base=%s", snap.Group.Status, snap.Stages[0].StageBaseSHA)
	}

	preflightBad := e2eWorkspaceFacts(topo.mB)
	preflightBad["folder_exists"] = false
	mBefore := v3tGetMetrics(t, h, topo.cookie, topo.csrf, gid)
	code, pfResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+w1.WaveID+"/preflight", preflightBad, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, pfResp)
	if pfResp["status"] != string(model.WaveBlockedWorkspace) {
		t.Fatalf("missing workspace preflight status = %v, want blocked_workspace", pfResp["status"])
	}
	snap = v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid)
	if snap.Waves[0].Status != model.WaveBlockedWorkspace {
		t.Fatalf("wave must be blocked_workspace, got %s", snap.Waves[0].Status)
	}
	t1Before := v3tTaskByID(snap, "E2E-W1-T1")
	if t1Before.Status != model.StatusBlocked || t1Before.BlockedReason != "workspace_preflight" {
		t.Fatalf("task must be blocked with workspace_preflight: %+v", t1Before)
	}
	code, evResp, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/events?since_seq=0&limit=200", nil, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, evResp)
	if !e2eEventsContain(evResp, "workspace_preflight_failed") {
		t.Fatalf("missing workspace_preflight_failed persistent event: %v", evResp)
	}
	if after := v3tGetMetrics(t, h, topo.cookie, topo.csrf, gid); after["architect_wakeups"].(float64) != mBefore["architect_wakeups"].(float64) {
		t.Fatalf("workspace_preflight_failed must not wake architect: before=%v after=%v", mBefore["architect_wakeups"], after["architect_wakeups"])
	}
	// executor Token 调 workspace continue → 403 且状态不变。
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+w1.WaveID+"/workspace/continue", map[string]any{}, topo.execHdr())
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	if got := v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid).Waves[0].Status; got != model.WaveBlockedWorkspace {
		t.Fatalf("unauthorized continue changed wave status: %s", got)
	}

	// 人工在机 B 建仓（不同绝对路径），Admin Session(+CSRF) 调 workspace/continue 原子恢复。
	baseB := e2eCloneMachineB(t, topo.mB, topo.orgBase, "git@github.com:maesgate-e2e/demo-repo.git")
	if baseB != topo.baseSHA {
		t.Fatalf("machine-b base %s != machine-a base %s", baseB, topo.baseSHA)
	}
	code, contResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/waves/"+w1.WaveID+"/workspace/continue", map[string]any{
		"request_id": e2eReqID("ws-continue"),
		"workspace":  e2eWorkspaceFacts(topo.mB),
	}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, contResp)
	snap = v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid)
	if snap.Waves[0].Status != model.WaveActive || v3tTaskByID(snap, "E2E-W1-T1").Status != model.StatusReady {
		t.Fatalf("continue must unlock wave/tasks: wave=%s t1=%s", snap.Waves[0].Status, v3tTaskByID(snap, "E2E-W1-T1").Status)
	}

	// ============ 2) Gate 1 批审 + 并行施工 + pre-receive 实检 ============
	code, _, _ = v3tDo(t, h, http.MethodPost, "/api/v1/v3/tasks/E2E-W1-T1/start-execution", map[string]any{"session_id": "premature"}, topo.execHdr())
	v3tRequireCode(t, code, http.StatusConflict, map[string]any{})

	e2ePlanTask(t, h, topo.cookie, topo.csrf, topo.execHdr(), "E2E-W1-T1", []string{"deliver_t1.go"}, []string{"sh -c 'true'"}, w1.WaveID)
	e2ePlanTask(t, h, topo.cookie, topo.csrf, topo.execHdr(), "E2E-W1-T2", []string{"deliver_t2.go"}, []string{"sh -c 'true'"}, w1.WaveID)

	for i, item := range []struct {
		tid  string
		file string
	}{{"E2E-W1-T1", "deliver_t1.go"}, {"E2E-W1-T2", "deliver_t2.go"}} {
		tid := item.tid
		sess := fmt.Sprintf("e2e-sess-w1-%d", i)
		approvalID, lease, _ := e2eStartExec(t, h, topo.execHdr(), tid, sess)
		sha := e2eCommitOn(t, topo.mB, topo.baseSHA, map[string]string{item.file: "from " + tid + "\n"}, "feat: deliver "+tid)
		taskRef := mgit.TaskBranchRef(gid, tid)
		// 越界文件 pre-receive 必须拒收（服务端重算 diff 校验 approved_scope）。
		bad := e2eCommitOn(t, topo.mB, topo.baseSHA, map[string]string{"out_of_scope.txt": "x\n"}, "bad scope")
		if out, err := e2eExecPush(t, topo.mB, topo.gitURL, bad+":"+taskRef, topo.execAuth, approvalID, sess, lease.LeaseEpoch); err == nil {
			t.Fatalf("out-of-scope push must be rejected, got:\n%s", out)
		}
		// 合法任务提交 pre-receive 放行。
		if out, err := e2eExecPush(t, topo.mB, topo.gitURL, sha+":"+taskRef, topo.execAuth, approvalID, sess, lease.LeaseEpoch); err != nil {
			t.Fatalf("in-scope task push %s must pass: %v\n%s", tid, err, out)
		}
		// 已消费凭据重放不同 commit 必须拒收。
		other := e2eCommitOn(t, topo.mB, topo.baseSHA, map[string]string{item.file: "v2\n"}, "replay")
		if out, err := e2eExecPush(t, topo.mB, topo.gitURL, other+":"+taskRef, topo.execAuth, approvalID, sess, lease.LeaseEpoch); err == nil {
			t.Fatalf("replaying consumed credential must be rejected, got:\n%s", out)
		}
		e2eSubmitVerify(t, h, topo.execHdr(), tid, sha)
	}

	// ============ 3) Wave 合并 → approve-wave CAS 推 group ============
	waveSHA := e2eMergeAndApproveWave(t, h, topo.cookie, topo.csrf, w1.WaveID)
	if got := e2eRefSHA(t, topo.managedRepoDir, mgit.GroupMainRef(gid)); got != waveSHA {
		t.Fatalf("bare group ref = %s want %s", got, waveSHA)
	}
	snap = v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid)
	if got := v3tTaskByID(snap, "E2E-W1-T1").Status; got != model.StatusDone {
		t.Fatalf("task after approve-wave = %s, want done", got)
	}
	if got := snap.Stages[0].Status; got != model.StageVerifying {
		t.Fatalf("stage after all waves done = %s, want verifying", got)
	}

	// ============ 4) 三阶验收 + 受限自动修复 ============
	// 一阶失败 → auto_fixing + repair 凭据签发与失败归因。
	code, chkFail, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/checks/result", map[string]any{
		"passed": false, "error_class": "execution_failure", "group_head_sha": waveSHA,
		"failure_output": "deliver_t1.go: assertion failed", "diff_files": []string{"deliver_t1.go"},
	}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, chkFail)
	if chkFail["outcome"] != "auto_fixing" || chkFail["repair_approval_id"] == "" {
		t.Fatalf("expected auto_fixing with repair credential: %v", chkFail)
	}
	suspected, _ := chkFail["suspected_tasks"].([]any)
	if len(suspected) == 0 {
		t.Fatalf("auto_fixing must attribute suspected task: %v", chkFail)
	}

	// scope_exceeded 负样本：需改测试配置 Makefile → 立即转 architect_fixing。
	code, seResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/autofix/scope-exceeded",
		map[string]any{"requested_files": []string{"Makefile"}, "reason": "需要改测试构建脚本"}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, seResp)
	var seStage model.Stage
	v3tBind(t, seResp["stage"], &seStage)
	if seStage.Status != model.StageVerifyFailedFixing || seStage.FixSubStatus != model.StageFixArchitectFixing {
		t.Fatalf("scope_exceeded must flip to architect_fixing: %+v", seStage)
	}

	// 架构师追加修补 Wave 并 start-stage（不重算 stage_base_sha）。
	code, appW, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/waves", map[string]any{
		"tasks": []dag.V3TaskSpec{{TaskID: "E2E-FIX-T1", Title: "repair wave", AssigneeRole: model.AssigneeRoleExecutor, WaveExecutor: topo.execID}},
	}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, appW)
	code, startFix, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/start",
		map[string]any{"base_sha": waveSHA}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, startFix)
	var startedStage model.Stage
	v3tBind(t, startFix["stage"], &startedStage)
	if startedStage.Status != model.StageRunning || startedStage.StageBaseSHA != topo.baseSHA {
		t.Fatalf("repair start-stage must preserve stage_base_sha=%s: %+v", topo.baseSHA, startedStage)
	}

	// 修补 Wave 走完：提交计划 → 批审 → 开工 → 推送修复提交 → submit-verify → 合并审批。
	fixWave := e2eWave(t, h, topo.cookie, topo.csrf, gid, sid, 2)
	e2ePlanTask(t, h, topo.cookie, topo.csrf, topo.execHdr(), "E2E-FIX-T1", []string{"deliver_t1.go", "deliver_t2.go"}, []string{"sh -c 'true'"}, fixWave.WaveID)
	approvalID, lease, _ := e2eStartExec(t, h, topo.execHdr(), "E2E-FIX-T1", "e2e-sess-fix")
	// 机 B 从项目级裸仓拉取 group HEAD 对象，修复提交基于最新 group HEAD。
	e2eGit(t, topo.mB, "fetch", "--no-tags", "--quiet", topo.managedRepoDir, waveSHA)
	fixSHA := e2eCommitOn(t, topo.mB, waveSHA, map[string]string{"deliver_t1.go": "fixed\n"}, "fix: deliver t1")
	taskRef := mgit.TaskBranchRef(gid, "E2E-FIX-T1")
	if out, err := e2eExecPush(t, topo.mB, topo.gitURL, fixSHA+":"+taskRef, topo.execAuth, approvalID, "e2e-sess-fix", lease.LeaseEpoch); err != nil {
		t.Fatalf("fix task push must pass: %v\n%s", err, out)
	}
	e2eSubmitVerify(t, h, topo.execHdr(), "E2E-FIX-T1", fixSHA)
	fixWaveSHA := e2eMergeAndApproveWave(t, h, topo.cookie, topo.csrf, fixWave.WaveID)

	// ============ 5) 三阶验收（helper_review + seal 三方 SHA 一致）============
	code, chkOK, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/checks/result",
		map[string]any{"passed": true}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, chkOK)
	if chkOK["outcome"] != "checks_passed" {
		t.Fatalf("checks result outcome = %v", chkOK["outcome"])
	}
	// reviewed_commit_sha 与 last_verified_group_sha 不一致的 helper_review 必须 409。
	code, hrBad, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/helper-review", map[string]any{
		"reviewed_commit_sha": waveSHA, "summary": "旧 SHA", "findings_pointer": "ref://e2e-review",
	}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusConflict, hrBad)
	code, hrResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/helper-review", map[string]any{
		"reviewed_commit_sha": fixWaveSHA, "summary": "整体逻辑符合 Stage 目标与红线要求", "findings_pointer": "ref://e2e-review",
	}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, hrResp)
	if got := v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid).Stages[0].Status; got != model.StageVerifying {
		t.Fatalf("helper-review must keep stage verifying, got %s", got)
	}
	code, sealResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/stages/"+sid+"/seal",
		map[string]any{}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, sealResp)
	if got := v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid).Group.Status; got != model.GroupReadyToMerge {
		t.Fatalf("group must be ready_to_merge after seal, got %s", got)
	}

	// ============ 6) 0 Token merged + 收口面板 + apply-merged 脏区保护 + 异步清理 ACK ============
	code, gMerge, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/groups/"+gid+"/merge",
		map[string]any{"request_id": e2eReqID("group-merge")}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, gMerge)
	if gMerge["status"] != string(model.GroupMerged) {
		t.Fatalf("group merge status = %v", gMerge)
	}
	mergedSHA, _ := gMerge["merged_commit_sha"].(string)
	if mergedSHA == "" {
		t.Fatalf("group merge missing merged_commit_sha: %v", gMerge)
	}
	if got := e2eRefSHA(t, topo.managedRepoDir, mgit.GroupMergedRef(gid)); got != mergedSHA {
		t.Fatalf("merged ref = %s want %s", got, mergedSHA)
	}

	// 收口面板。
	code, panel, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/landing-panel", nil, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, panel)
	if panel["merged_ref"] != mgit.GroupMergedRef(gid) || panel["merged_commit_sha"] != mergedSHA {
		t.Fatalf("landing panel merged fields mismatch: %v", panel)
	}
	if panel["probe_status"] != "offline" {
		t.Fatalf("probe_status before probe = %v, want offline", panel["probe_status"])
	}
	probePath := "/api/v1/v3/groups/" + gid + "/architect-probe"
	// 非法 head_sha → 400；executor Token → 403。
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": "zzz!"}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusBadRequest, map[string]any{})
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": "abcdef1234"}, topo.execHdr())
	v3tRequireCode(t, code, http.StatusForbidden, map[string]any{})
	// 干净在线未分叉 → 推荐 merge。
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": "abcdef1234", "dirty": false, "diverged_from_base": false, "probed_at": model.Now()}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, panel, _ = v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/landing-panel", nil, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, panel)
	if panel["probe_status"] != "online" || e2ePanelCommand(t, panel, "merge")["recommended"] != true {
		t.Fatalf("clean online probe must recommend merge: %v", panel)
	}
	// 脏区 → 强制推荐 fetch-only。
	code, _, _ = v3tDo(t, h, http.MethodPost, probePath, map[string]any{"branch": "main", "head_sha": "abcdef1234", "dirty": true, "probed_at": model.Now()}, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, map[string]any{})
	code, panel, _ = v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/landing-panel", nil, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, panel)
	if e2ePanelCommand(t, panel, "merge")["safe"] != false || e2ePanelCommand(t, panel, "fetch-only")["recommended"] != true {
		t.Fatalf("dirty probe must force fetch-only: %v", panel)
	}

	// apply-merged 运行时脏区保护：机 A 脏区必须硬拒 merge 并提示 fetch-only。
	e2eWriteFile(t, topo.mA, "dirty-e2e.txt", "dirty\n")
	_, applyErr := agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir: topo.mA, GroupID: gid, Mode: "merge", ExpectedBranch: "main",
		HubGitURL: topo.gitURL, Token: h.archToken,
	})
	if !errors.Is(applyErr, agentcli.ErrDirtyWorktreeForMerge) {
		t.Fatalf("apply-merged dirty merge err = %v, want ErrDirtyWorktreeForMerge", applyErr)
	}
	if !strings.Contains(applyErr.Error(), "fetch-only") {
		t.Fatalf("apply-merged dirty error must point to fetch-only: %v", applyErr)
	}
	if err := os.Remove(filepath.Join(topo.mA, "dirty-e2e.txt")); err != nil {
		t.Fatalf("remove dirty sample: %v", err)
	}
	// 干净工作区 fetch-only：拉取独立本地分支且不碰当前分支/工作区。
	res, err := agentcli.ApplyMergedLocal(ctx, agentcli.ApplyMergedOptions{
		RepoDir: topo.mA, GroupID: gid, Mode: "fetch-only", HubGitURL: topo.gitURL, Token: h.archToken,
	})
	if err != nil {
		t.Fatalf("apply-merged fetch-only: %v", err)
	}
	if res.LocalBranch != "maesgate-merged/"+gid || res.MergedSHA != mergedSHA {
		t.Fatalf("apply-merged fetch-only result = %+v", res)
	}
	if got := e2eRefSHA(t, topo.mA, "refs/heads/"+res.LocalBranch); got != mergedSHA {
		t.Fatalf("local merged branch = %s want %s", got, mergedSHA)
	}
	if got := e2eGit(t, topo.mA, "status", "--porcelain"); got != "" {
		t.Fatalf("fetch-only dirtied machine-a workspace: %q", got)
	}

	// 异步清理队列：merged 后入队签名作业，节点 ACK 幂等。
	code, jobsResp, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/cleanup-jobs?status=pending", nil, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, jobsResp)
	jobs, _ := jobsResp["jobs"].([]any)
	if len(jobs) == 0 {
		t.Fatalf("expected pending cleanup jobs after merge: %v", jobsResp)
	}
	for _, raw := range jobs {
		item, _ := raw.(map[string]any)
		nodeID, _ := item["node_id"].(string)
		sig, _ := item["signature"].(string)
		if nodeID == "" || sig == "" {
			t.Fatalf("cleanup job missing node/signature: %v", item)
		}
		code, ackResp, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+gid+"/ack",
			map[string]any{"node_id": nodeID}, topo.adminHdr())
		v3tRequireCode(t, code, http.StatusOK, ackResp)
		// 幂等重复 ACK。
		code, ackAgain, _ := v3tDo(t, h, http.MethodPost, "/api/v1/v3/cleanup-jobs/"+gid+"/ack",
			map[string]any{"node_id": nodeID}, topo.adminHdr())
		v3tRequireCode(t, code, http.StatusOK, ackAgain)
	}
	code, acked, _ := v3tDo(t, h, http.MethodGet, "/api/v1/v3/groups/"+gid+"/cleanup-jobs?status=acked", nil, topo.adminHdr())
	v3tRequireCode(t, code, http.StatusOK, acked)
	if len(acked["jobs"].([]any)) != len(jobs) {
		t.Fatalf("acked cleanup jobs count mismatch: %d != %d", len(acked["jobs"].([]any)), len(jobs))
	}

	// 终态 merged 拒接任何回写。
	for _, path := range []string{
		"/api/v1/v3/groups/" + gid + "/merge",
		"/api/v1/v3/groups/" + gid + "/abandon",
		"/api/v1/v3/stages/" + sid + "/start",
		"/api/v1/v3/stages/" + sid + "/reject",
	} {
		c, _, _ := v3tDo(t, h, http.MethodPost, path, map[string]any{"reason": "x"}, topo.adminHdr())
		if c < 400 {
			t.Fatalf("terminal merged group endpoint %s must reject, got %d", path, c)
		}
	}
	if got := v3tGetSnapshot(t, h, topo.cookie, topo.csrf, gid).Group.Status; got != model.GroupMerged {
		t.Fatalf("group mutated on terminal write: %s", got)
	}

	// ============ 7) 硬红线断言：受跟踪 .gitignore 与模拟远端 origin 零变动 ============
	if got := e2eReadFile(t, topo.mA, ".gitignore"); got != topo.trackedGitign {
		t.Fatalf("machine-a tracked .gitignore changed: %q", got)
	}
	if got := e2eReadFile(t, topo.mB, ".gitignore"); got != topo.trackedGitign {
		t.Fatalf("machine-b tracked .gitignore changed: %q", got)
	}
	// 机 A 未被系统污染：当前分支仍为 main 且工作区无脏区。
	if got := e2eGit(t, topo.mA, "status", "--porcelain"); got != "" {
		t.Fatalf("machine-a workspace dirtied: %q", got)
	}
	if got := e2eGit(t, topo.mA, "branch", "--show-current"); got != "main" {
		t.Fatalf("machine-a current branch changed: %q", got)
	}
	e2eAssertOriginUnchanged(t, topo.orgBase, topo.originSnapshot)
}

// TestV3E2ECrashRestartAndOfflineRecovery 覆盖崩溃重启与断连恢复场景：
// 1) 模拟 OpIntent 未完成中断重启后 ReconcileOpIntents 前滚零丢提交；
// 2) 持久 group_seq 续接零丢事件；
// 3) 离线节点存在时 abandon-group 立即终态不死锁，节点上线后可补清 ACK。
func TestV3E2ECrashRestartAndOfflineRecovery(t *testing.T) {
	setupIntentTestGitEnv(t)
	ctx := context.Background()
	home := t.TempDir()

	srv1 := newIntentServer(t, home)
	srv1Closed := false
	curSrv := srv1
	defer func() {
		if !srv1Closed {
			_ = srv1.Close()
		}
		_ = curSrv.Close()
	}()

	// ---- Part A：崩溃前滚 + group_seq 续接（两个独立大组避免相互覆盖 ref）----
	const gidA = "GE2E-CRASH-A"
	const gidB = "GE2E-CRASH-B"
	const repoID = "e2e-crash-repo"
	irInsertGroup(t, ctx, srv1, gidA, string(model.GroupStaged))
	irInsertGroup(t, ctx, srv1, gidB, string(model.GroupStaged))
	c1 := irCommit(t, ctx, srv1, repoID, "", "base-c1")
	c2 := irCommit(t, ctx, srv1, repoID, c1, "wave-c2")

	crashErr := errors.New("simulated hub power loss after git cas")
	// 1) gidA：init_group_refs 在 Git CAS 后、SQLite 提交前崩溃。
	if _, err := srv1.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-e2e-crash-init", GroupID: gidA, RepoID: repoID, Kind: IntentKindInitGroupRefs,
		BaseCommit: c1, TargetState: string(model.GroupActive), EventType: "group_created",
		BeforeCommit: func(context.Context) error { return crashErr },
	}); !errors.Is(err, ErrIntentCommitInterrupted) {
		t.Fatalf("expected ErrIntentCommitInterrupted for crash init, got %v", err)
	}
	// Git 已推进但 SQLite 尚未提交：裸仓 group ref 已是 c1，DB 仍为 staged。
	if got := irRefSHA(t, ctx, srv1, repoID, mgit.GroupMainRef(gidA)); got != c1 {
		t.Fatalf("crash init group ref = %q, want %q", got, c1)
	}
	if st := irGroupStatus(t, ctx, srv1, gidA); st != string(model.GroupStaged) {
		t.Fatalf("group status before reconcile = %s, want staged", st)
	}
	if it, err := srv1.GetOpIntent(ctx, "op-e2e-crash-init"); err != nil || it.Status != model.OpIntentPending {
		t.Fatalf("crash init intent must stay pending: %+v err=%v", it, err)
	}

	// 2) gidB：正常 init 先提交（group_created seq=1），再造一条崩溃的 group 推进意图。
	if _, err := srv1.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-e2e-normal-init", GroupID: gidB, RepoID: repoID, Kind: IntentKindInitGroupRefs,
		BaseCommit: c1, TargetState: string(model.GroupActive), EventType: "group_created",
	}); err != nil {
		t.Fatalf("normal init: %v", err)
	}
	if _, err := srv1.ExecuteGitIntent(ctx, GitIntentParams{
		OpID: "op-e2e-crash-wave", GroupID: gidB, RepoID: repoID, Kind: IntentKindAdvanceGroupRef,
		TargetRef: mgit.GroupMainRef(gidB), ExpectedOldSHA: c1, ExpectedNewSHA: c2,
		TargetState: string(model.GroupReadyToMerge), EventType: "wave_approved",
		BeforeCommit: func(context.Context) error { return crashErr },
	}); !errors.Is(err, ErrIntentCommitInterrupted) {
		t.Fatalf("expected ErrIntentCommitInterrupted for crash wave, got %v", err)
	}

	// 3) 关闭 srv1 并重启 srv2，Reconcile 前滚。
	if err := srv1.Close(); err != nil {
		t.Fatalf("close srv1: %v", err)
	}
	srv1Closed = true
	srv2 := newIntentServer(t, home)
	curSrv = srv2

	res, err := srv2.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile after restart: %v", err)
	}
	if !irHasString(res.RolledForwardIntents, "op-e2e-crash-init") ||
		!irHasString(res.RolledForwardIntents, "op-e2e-crash-wave") {
		t.Fatalf("expected both crash intents rolled forward, got %+v warnings=%v", res.RolledForwardIntents, res.Warnings)
	}
	if len(res.AbortedIntents) != 0 {
		t.Fatalf("unexpected aborted intents during roll-forward: %v", res.AbortedIntents)
	}
	if st := irGroupStatus(t, ctx, srv2, gidA); st != string(model.GroupActive) {
		t.Fatalf("group A status after roll-forward = %s, want active", st)
	}
	if got := irRefSHA(t, ctx, srv2, repoID, mgit.GroupMainRef(gidA)); got != c1 {
		t.Fatalf("group A ref after roll-forward = %q, want %q", got, c1)
	}
	if st := irGroupStatus(t, ctx, srv2, gidB); st != string(model.GroupReadyToMerge) {
		t.Fatalf("group B status after roll-forward = %s, want ready_to_merge", st)
	}
	if got := irRefSHA(t, ctx, srv2, repoID, mgit.GroupMainRef(gidB)); got != c2 {
		t.Fatalf("group B ref after roll-forward = %q, want %q", got, c2)
	}
	if got := irRefSHA(t, ctx, srv2, repoID, mgit.GroupBaseRef(gidB)); got != c1 {
		t.Fatalf("base ref must remain %q, got %q", c1, got)
	}
	for _, id := range []string{"op-e2e-crash-init", "op-e2e-crash-wave"} {
		it, err := srv2.GetOpIntent(ctx, id)
		if err != nil || it.Status != model.OpIntentCommitted {
			t.Fatalf("intent %s must be committed after reconcile: %+v err=%v", id, it, err)
		}
	}

	// 持久 group_seq 续接零丢事件：崩溃前已提交的 group_created(seq=1) 与前滚
	// 写入的 wave_approved(seq=2) 连续无空洞，重启后无重复事件。
	evs, err := srv2.store.ListGroupEventsSince(ctx, gidB, 0, 100)
	if err != nil {
		t.Fatalf("ListGroupEventsSince: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("expected 2 persistent events after roll-forward, got %d: %+v", len(evs), evs)
	}
	for i, ev := range evs {
		if ev.GroupSeq != int64(i+1) {
			t.Fatalf("group_seq gap at %d: got %d want %d", i, ev.GroupSeq, i+1)
		}
	}
	if evs[0].EventType != "group_created" || evs[1].EventType != "wave_approved" {
		t.Fatalf("unexpected rolled-forward event types: %+v", evs)
	}
	evsA, err := srv2.store.ListGroupEventsSince(ctx, gidA, 0, 100)
	if err != nil || len(evsA) != 1 || evsA[0].EventType != "group_created" || evsA[0].GroupSeq != 1 {
		t.Fatalf("group A rolled-forward events unexpected: %+v err=%v", evsA, err)
	}
	// 第二次 Reconcile 必须幂等无重复事件。
	res2, err := srv2.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.RolledForwardIntents) != 0 || len(res2.AbortedIntents) != 0 {
		t.Fatalf("second reconcile must be no-op: %+v", res2)
	}
	evs2, err := srv2.store.ListGroupEventsSince(ctx, gidB, 0, 100)
	if err != nil || len(evs2) != 2 {
		t.Fatalf("second reconcile duplicated events: %+v err=%v", evs2, err)
	}

	// ---- Part B：离线节点存在时 abandon-group 立即终态不死锁 + 上线补清 ACK ----
	const gid2 = "GE2E-OFFLINE"
	irInsertGroup(t, ctx, srv2, gid2, string(model.GroupActive))
	if _, err := srv2.store.AcquireOrRotateSessionLease(ctx, model.SessionLease{
		TaskID: "e2e-offline-task", GroupID: gid2, SessionID: "sess-offline", ExecutorID: "exec-offline",
	}); err != nil {
		t.Fatalf("AcquireOrRotateSessionLease: %v", err)
	}
	openCred, err := srv2.store.IssueApprovalCredential(ctx, model.ApprovalCredential{
		GroupID: gid2, TaskID: "e2e-offline-task", SessionID: "sess-offline", LeaseEpoch: 1, Nonce: "nonce-e2e-" + gid2,
	})
	if err != nil {
		t.Fatalf("IssueApprovalCredential: %v", err)
	}

	offlineNodes := []string{"node-offline-alpha", "node-offline-beta", "node-online-gamma"}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- srv2.AbandonGroupImmediate(ctx, gid2, "e2e offline abandon", offlineNodes)
	}()
	var abandonErr error
	select {
	case abandonErr = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("abandon-group deadlocked on offline nodes (exceeded 3s)")
	}
	if abandonErr != nil {
		t.Fatalf("AbandonGroupImmediate: %v", abandonErr)
	}
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("abandon must be immediate, took %v", elapsed)
	}
	if st := irGroupStatus(t, ctx, srv2, gid2); st != string(model.GroupAbandoned) {
		t.Fatalf("group status must be abandoned, got %s", st)
	}
	if lease, err := srv2.store.GetSessionLease(ctx, "e2e-offline-task"); err != nil || lease.RevokedAt == "" || lease.LeaseEpoch != 2 {
		t.Fatalf("lease must be revoked with epoch+1: %+v err=%v", lease, err)
	}
	if _, err := srv2.store.ValidateApprovalCredential(ctx, openCred.CredentialID, "sess-offline", 1); err == nil {
		t.Fatal("unconsumed credential must be revoked on abandon")
	}
	if n := irEventCount(t, ctx, srv2, gid2, groupAbandonedEventType); n != 1 {
		t.Fatalf("expected exactly 1 group_abandoned event, got %d", n)
	}
	// 全部离线节点均已入队带有效 HMAC 签名的清理作业（无需在线）。
	for _, nodeID := range offlineNodes {
		jobs, err := srv2.store.ListPendingCleanupJobsByNode(ctx, nodeID)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("expected 1 pending cleanup job for %s, got %+v err=%v", nodeID, jobs, err)
		}
		job := jobs[0]
		if job.GroupID != gid2 || job.Status != model.CleanupJobPending || job.Signature == "" {
			t.Fatalf("invalid cleanup job: %+v", job)
		}
		ok, verr := srv2.VerifyCleanupJobSignature(job)
		if verr != nil || !ok {
			t.Fatalf("cleanup job signature must verify: ok=%v err=%v", ok, verr)
		}
		// 篡改 node_id 的负样本必须验签失败。
		tampered := job
		tampered.NodeID = "node-tampered"
		okT, _ := srv2.VerifyCleanupJobSignature(tampered)
		if okT {
			t.Fatal("tampered cleanup job signature must not verify")
		}
	}
	// 离线节点后续上线补清 ACK：ACK 后其 pending 作业清零，其他离线节点不受影响。
	if err := srv2.store.AckCleanupJob(ctx, gid2, "node-offline-alpha"); err != nil {
		t.Fatalf("AckCleanupJob: %v", err)
	}
	if err := srv2.store.AckCleanupJob(ctx, gid2, "node-offline-alpha"); err != nil {
		t.Fatalf("idempotent AckCleanupJob: %v", err)
	}
	alphaJobs, _ := srv2.store.ListPendingCleanupJobsByNode(ctx, "node-offline-alpha")
	if len(alphaJobs) != 0 {
		t.Fatalf("acked node must have no pending cleanup job: %+v", alphaJobs)
	}
	betaJobs, _ := srv2.store.ListPendingCleanupJobsByNode(ctx, "node-offline-beta")
	if len(betaJobs) != 1 {
		t.Fatalf("other offline node job must remain pending until ACK: %+v", betaJobs)
	}
}
