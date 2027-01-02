package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/744855705/maesgate/core/internal/helper"
	"github.com/744855705/maesgate/core/internal/model"
)

// maxHelperResultBody 是 /runs/{run_id}/result 回调的请求体上限（全量留痕与转录可能较大）。
const maxHelperResultBody = 16 << 20

// writeHelperErr 输出 Helper 结构化错误信封；非 Helper 错误交回统一错误映射。
func (s *Server) writeHelperErr(w http.ResponseWriter, err error) {
	if errors.Is(err, helper.ErrExecutorMismatch) {
		writeFlatError(w, http.StatusForbidden, "executor_mismatch", err.Error())
		return
	}
	var helperErr *helper.Error
	if errors.As(err, &helperErr) {
		payload := map[string]any{
			"ok": false,
			"error": map[string]string{
				"code":    helperErr.Code,
				"message": helperErr.Message,
			},
			"error_code": helperErr.Code,
		}
		if len(helperErr.Candidates) > 0 {
			payload["candidates"] = helperErr.Candidates
		}
		writeJSON(w, helperErr.HTTPStatus(), payload)
		return
	}
	s.writeErr(w, err)
}

// helperNodeIdentity 返回已认证节点身份：优先 agent_id，缺省回退 node_id。
func helperNodeIdentity(p authPrincipal) string {
	id := strings.TrimSpace(p.agentID)
	if id == "" {
		id = strings.TrimSpace(p.nodeID)
	}
	return id
}

// helperReadScope 解析 Helper 读取范围：Admin Session 全局可读，
// Architect 仅限自己发起的运行，Executor 仅限目标为本执行器的运行。
func (s *Server) helperReadScope(r *http.Request) (admin bool, architectID, executorID string, ok bool) {
	p, ok := principalOf(r)
	if !ok {
		return false, "", "", false
	}
	if p.admin {
		return true, "", "", true
	}
	id := helperNodeIdentity(p)
	if id == "" {
		return false, "", "", false
	}
	switch p.role {
	case RoleArchitect:
		return false, s.authorizer.NormalizeID(id), "", true
	case RoleExecutor:
		return false, "", id, true
	default:
		return false, "", "", false
	}
}

func (s *Server) helperCanReadRun(r *http.Request, rec *model.HelperRunRecord) bool {
	admin, architectID, _, ok := s.helperReadScope(r)
	if !ok || rec == nil {
		return false
	}
	if admin {
		return true
	}
	if architectID != "" {
		return strings.EqualFold(strings.TrimSpace(rec.ArchitectID), architectID)
	}
	if p, hasP := principalOf(r); hasP && p.isExecutorNode() {
		return p.matchesExecutor(rec.ExecutorID)
	}
	return false
}

// authenticatedExecutorID 仅允许认证为 executor 角色的节点执行 Helper 认领与回传。
func (s *Server) authenticatedExecutorID(r *http.Request) (string, bool) {
	p, ok := principalOf(r)
	if !ok || p.admin || p.role != RoleExecutor {
		return "", false
	}
	id := helperNodeIdentity(p)
	if id == "" {
		return "", false
	}
	return id, true
}

// resolveExecutorHelperIdentity 解析认证执行器在指定 helper_run 上的权威 executor_id
// （兼容多机 node_id 身份与历史单机 agent_id 身份，严禁跨节点认领/回传）。
func (s *Server) resolveExecutorHelperIdentity(r *http.Request, runID string) (string, authPrincipal, bool) {
	p, ok := principalOf(r)
	if !ok || p.admin || p.role != RoleExecutor {
		return "", authPrincipal{}, false
	}
	if rec, err := s.helper.GetRun(r.Context(), runID); err == nil && rec != nil {
		if p.matchesExecutor(rec.ExecutorID) {
			return strings.TrimSpace(rec.ExecutorID), p, true
		}
		return "", p, false
	}
	id := helperNodeIdentity(p)
	if id == "" {
		return "", p, false
	}
	return id, p, true
}

// handleHelperCreateRun 同步执行一次 Helper 调用并返回紧凑结果（每次调用必须显式指定 executor_id / model_id / reasoning_effort）。
func (s *Server) handleHelperCreateRun(w http.ResponseWriter, r *http.Request) {
	var req model.HelperRunRequest
	if !s.readBody(w, r, &req) {
		return
	}
	resp, err := s.helper.Run(r.Context(), s.callerArchitect(r), req)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleHelperListRuns 按仓库/类型/任务组/任务与状态过滤运行记录。
func (s *Server) handleHelperListRuns(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	repo := strings.TrimSpace(query.Get("repo"))
	if repo == "" {
		repo = strings.TrimSpace(query.Get("repo_path"))
	}
	groupID := strings.TrimSpace(query.Get("group"))
	if groupID == "" {
		groupID = strings.TrimSpace(query.Get("group_id"))
	}
	taskID := strings.TrimSpace(query.Get("task"))
	if taskID == "" {
		taskID = strings.TrimSpace(query.Get("task_id"))
	}
	filter := model.HelperRunFilter{
		RepoPath: repo,
		Kind:     strings.TrimSpace(query.Get("kind")),
		GroupID:  groupID,
		TaskID:   taskID,
		Status:   strings.TrimSpace(query.Get("status")),
		Limit:    20,
	}
	if filter.Kind != "" && !model.IsValidHelperKind(filter.Kind) {
		writeError(w, http.StatusBadRequest, "bad_request", "kind must be inspect, review, test or triage")
		return
	}
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit must be a positive integer")
			return
		}
		filter.Limit = parsed
	}
	admin, architectID, executorID, ok := s.helperReadScope(r)
	if !ok {
		writeError(w, http.StatusForbidden, "forbidden", "helper runs require an authenticated identity")
		return
	}
	p, _ := principalOf(r)
	filterByPrincipal := !admin && executorID != "" && p.isExecutorNode() && strings.TrimSpace(p.nodeID) != "" && strings.TrimSpace(p.agentID) != "" && strings.TrimSpace(p.nodeID) != strings.TrimSpace(p.agentID)
	if !admin {
		if architectID != "" {
			filter.ArchitectID = architectID
		}
		if executorID != "" && !filterByPrincipal {
			filter.ExecutorID = executorID
		}
	}
	runs, err := s.helper.ListRuns(r.Context(), filter)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	if filterByPrincipal {
		scoped := make([]model.HelperRunRecord, 0, len(runs))
		for _, run := range runs {
			if p.matchesExecutor(run.ExecutorID) {
				scoped = append(scoped, run)
			}
		}
		runs = scoped
	}
	if runs == nil {
		runs = []model.HelperRunRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runs": runs})
}

// handleHelperGetRun 读取单条 Helper 运行记录。
func (s *Server) handleHelperGetRun(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	rec, err := s.helper.GetRun(r.Context(), runID)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	if !s.helperCanReadRun(r, rec) {
		writeError(w, http.StatusForbidden, "forbidden", "helper run is outside caller scope")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": rec})
}

// handleHelperArtifact 读取留痕文件（?path=...），拒绝任何路径穿越。
func (s *Server) handleHelperArtifact(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	rec, err := s.helper.GetRun(r.Context(), runID)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	if !s.helperCanReadRun(r, rec) {
		writeError(w, http.StatusForbidden, "forbidden", "helper run is outside caller scope")
		return
	}
	if strings.TrimSpace(rec.ArtifactRelDir) == "" {
		writeError(w, http.StatusNotFound, "not_found", "helper run has no artifacts")
		return
	}
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if relPath == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "path query parameter is required")
		return
	}
	data, err := s.helper.ReadArtifact(rec.RepoPath, rec.ArtifactRelDir, relPath)
	if err != nil {
		switch {
		case errors.Is(err, helper.ErrArtifactPathInvalid):
			writeError(w, http.StatusBadRequest, model.HelperErrInvalidPath, "artifact path is outside the run directory")
		case errors.Is(err, helper.ErrArtifactNotFound):
			writeError(w, http.StatusNotFound, "not_found", "artifact not found")
		default:
			s.writeErr(w, err)
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", helperArtifactContentType(relPath))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// helperArtifactContentType 按扩展名给出留痕文件的内容类型。
func helperArtifactContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		return "application/json; charset=utf-8"
	case ".jsonl", ".md", ".txt", ".log":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// handleHelperClaim 处理执行器认领；非目标执行器或重复认领返回 409。
func (s *Server) handleHelperClaim(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	var in struct {
		InstanceID string `json:"instance_id"`
		ExecutorID string `json:"executor_id"`
	}
	if !s.readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.InstanceID) == "" || strings.TrimSpace(in.ExecutorID) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "instance_id and executor_id are required")
		return
	}
	p, ok := principalOf(r)
	if !ok || !p.isExecutorNode() {
		writeError(w, http.StatusForbidden, "forbidden", "helper claim requires an authenticated executor node")
		return
	}
	if !p.matchesExecutor(in.ExecutorID) {
		writeFlatError(w, http.StatusForbidden, "executor_mismatch", "executor_id does not match authenticated executor identity")
		return
	}
	executorID, _, matched := s.resolveExecutorHelperIdentity(r, runID)
	if !matched {
		writeFlatError(w, http.StatusForbidden, "executor_mismatch", "executor_id does not match target helper run executor")
		return
	}
	rec, err := s.helper.Claim(r.Context(), runID, in.InstanceID, executorID)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": rec})
}

// handleHelperResult 接收执行器回传结果（最大 16MB），交由 Broker 做后处理。
func (s *Server) handleHelperResult(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxHelperResultBody)
	defer func() { _ = r.Body.Close() }()
	decoder := json.NewDecoder(r.Body)
	var payload model.HelperCallbackPayload
	if err := decoder.Decode(&payload); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "bad_request", "request body is required")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return
	}
	p, ok := principalOf(r)
	if !ok || !p.isExecutorNode() {
		writeError(w, http.StatusForbidden, "forbidden", "helper result requires an authenticated executor node")
		return
	}
	executorID, _, matched := s.resolveExecutorHelperIdentity(r, runID)
	if !matched {
		writeFlatError(w, http.StatusForbidden, "executor_mismatch", "executor_id does not match target helper run executor")
		return
	}
	rec, err := s.helper.Complete(r.Context(), runID, executorID, payload)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": strings.ToLower(strings.TrimSpace(payload.Status)),
		"run":    rec,
	})
}
