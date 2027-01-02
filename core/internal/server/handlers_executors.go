package server

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/744855705/maesgate/core/internal/db"
	"github.com/744855705/maesgate/core/internal/model"
)

// handleRegisterExecutor 注册或更新执行器元数据（含可用模型目录）并置为 online。
func (s *Server) handleRegisterExecutor(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ExecutorID   string                     `json:"executor_id"`
		DisplayName  string                     `json:"display_name"`
		Kind         string                     `json:"kind"`
		Profile      string                     `json:"profile"`
		Hostname     string                     `json:"hostname"`
		Capabilities model.ExecutorCapabilities `json:"capabilities"`
		Models       []model.ExecutorModelInfo  `json:"models"`
		GitIdentity  *model.ExecutorGitIdentity `json:"git_identity"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	executorID := strings.TrimSpace(req.ExecutorID)
	if executorID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "executor_id is required")
		return
	}
	if p, ok := principalOf(r); ok && p.isExecutorNode() && !p.matchesExecutor(executorID) {
		// 执行器节点只能注册自身 executor_id，禁止跨执行器冒名注册或伪造他人在线。
		writeFlatError(w, http.StatusForbidden, "executor_mismatch", "executor_id does not match authenticated executor identity")
		return
	}
	models := make([]model.ExecutorModelInfo, 0, len(req.Models))
	for _, m := range req.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		efforts := make([]string, 0, len(m.ReasoningEfforts))
		for _, eff := range m.ReasoningEfforts {
			if trimmed := strings.TrimSpace(eff); trimmed != "" {
				efforts = append(efforts, trimmed)
			}
		}
		models = append(models, model.ExecutorModelInfo{
			ID:               id,
			Provider:         strings.TrimSpace(m.Provider),
			DisplayName:      strings.TrimSpace(m.DisplayName),
			ReasoningEfforts: efforts,
			DefaultEffort:    strings.TrimSpace(m.DefaultEffort),
			IsDefault:        m.IsDefault,
		})
	}
	record, err := s.executors.Register(r.Context(), model.ExecutorRecord{
		ExecutorID:   executorID,
		DisplayName:  strings.TrimSpace(req.DisplayName),
		Kind:         strings.TrimSpace(req.Kind),
		Profile:      strings.TrimSpace(req.Profile),
		Hostname:     strings.TrimSpace(req.Hostname),
		Capabilities: req.Capabilities,
		Models:       models,
		GitIdentity:  req.GitIdentity,
	})
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "executor": record})
}

// handleExecutorHeartbeat 续活执行器；不存在返回 404。
func (s *Server) handleExecutorHeartbeat(w http.ResponseWriter, r *http.Request) {
	executorID := strings.TrimSpace(r.PathValue("id"))
	if executorID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "executor_id is required")
		return
	}
	if p, ok := principalOf(r); ok && p.isExecutorNode() && !p.matchesExecutor(executorID) {
		// 执行器节点只能续活自身 executor_id，禁止替他人续活或伪造在线状态。
		writeFlatError(w, http.StatusForbidden, "executor_mismatch", "executor_id does not match authenticated executor identity")
		return
	}
	record, err := s.executors.Heartbeat(r.Context(), executorID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "executor": record})
}

// handleListExecutors 列出任务系统可用的执行器，支持 ?online=true 过滤。
//
// 安全硬边界：任务系统（架构师 / MCP / CLI / 派发器）只能看到已授权（authorized）的
// 执行器；未授权（pending）或已吊销（revoked）的节点一律不可见，仅管理员在节点授权
// 管理接口（/api/v1/auth/nodes）或显式带 ?include_unauthorized=true（仅管理员）可见。
func (s *Server) handleListExecutors(w http.ResponseWriter, r *http.Request) {
	onlineOnly := false
	if raw := strings.TrimSpace(r.URL.Query().Get("online")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "online must be true or false")
			return
		}
		onlineOnly = parsed
	}
	includeUnauthorized := false
	if raw := strings.TrimSpace(r.URL.Query().Get("include_unauthorized")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "include_unauthorized must be true or false")
			return
		}
		if parsed {
			if p, ok := principalOf(r); ok && p.admin {
				includeUnauthorized = true
			}
		}
	}
	records, err := s.executors.List(r.Context(), onlineOnly)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if records == nil {
		records = []model.ExecutorRecord{}
	}
	nodes, nodeErr := s.store.ListAgentNodes(r.Context(), db.NodeFilter{Role: "executor"})
	if nodeErr == nil && len(nodes) > 0 {
		nodeByKey := make(map[string]db.AgentNode, len(nodes)*2)
		for _, n := range nodes {
			if id := strings.TrimSpace(n.AgentID); id != "" {
				nodeByKey[id] = n
			}
			if id := strings.TrimSpace(n.NodeID); id != "" {
				nodeByKey[id] = n
			}
		}
		seenNode := make(map[string]bool, len(records))
		filtered := make([]model.ExecutorRecord, 0, len(records)+len(nodes))
		for _, rec := range records {
			if n, ok := nodeByKey[rec.ExecutorID]; ok {
				rec.NodeID = n.NodeID
				rec.AuthStatus = n.Status
				if strings.TrimSpace(rec.Hostname) == "" {
					rec.Hostname = strings.TrimSpace(n.Hostname)
				}
				seenNode[n.NodeID] = true
			} else {
				rec.AuthStatus = "pending"
				rec.Status = model.ExecutorStatusOffline
			}
			if rec.AuthStatus != "authorized" && !includeUnauthorized {
				continue
			}
			if onlineOnly && rec.AuthStatus != "authorized" {
				continue
			}
			filtered = append(filtered, rec)
		}
		if !onlineOnly {
			for _, n := range nodes {
				if seenNode[n.NodeID] {
					continue
				}
				if n.Status != "authorized" && !includeUnauthorized {
					continue
				}
				execID := strings.TrimSpace(n.AgentID)
				if execID == "" {
					execID = n.NodeID
				}
				display := strings.TrimSpace(n.HostApp)
				if display == "" {
					display = execID
				}
				if h := strings.TrimSpace(n.Hostname); h != "" {
					display = display + " (" + h + ")"
				}
				st := model.ExecutorStatusOffline
				if n.Online {
					st = model.ExecutorStatusOnline
				}
				filtered = append(filtered, model.ExecutorRecord{
					ExecutorID:  execID,
					DisplayName: display,
					Kind:        n.HostApp,
					Status:      st,
					AuthStatus:  n.Status,
					NodeID:      n.NodeID,
					Hostname:    strings.TrimSpace(n.Hostname),
					LastSeenAt:  n.LastSeenAt,
					CreatedAt:   n.CreatedAt,
					UpdatedAt:   n.LastSeenAt,
				})
			}
		}
		records = filtered
	} else {
		// agent_nodes 中尚无任何已授权执行器节点：未授权历史记录一律对任务系统隐藏。
		filtered := make([]model.ExecutorRecord, 0, len(records))
		for _, rec := range records {
			rec.AuthStatus = "pending"
			rec.Status = model.ExecutorStatusOffline
			if !includeUnauthorized || onlineOnly {
				continue
			}
			filtered = append(filtered, rec)
		}
		records = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "executors": records})
}

// pendingAction 是架构师待办列表中的一项。
type pendingAction struct {
	Action      string   `json:"action"`
	Kind        string   `json:"kind"`
	TaskID      string   `json:"task_id"`
	GroupID     string   `json:"group_id"`
	Title       string   `json:"title,omitempty"`
	Status      string   `json:"status,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	QuestionIDs []string `json:"question_ids,omitempty"`
}

// handleArchitectPendingActions 按当前架构师作用域聚合所有未闭环待办。
func (s *Server) handleArchitectPendingActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := s.callerArchitect(r)
	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	scoped := s.authorizer.FilterGroups(caller, groups)
	actions := make([]pendingAction, 0)
	for _, group := range scoped {
		tasks, listErr := s.engine.ListTasks(ctx, group.GroupID, "")
		if listErr != nil {
			s.writeErr(w, listErr)
			return
		}
		statuses := make(map[string]model.TaskStatus, len(tasks))
		for _, task := range tasks {
			statuses[task.TaskID] = task.Status
		}
		for _, task := range tasks {
			if task.Status == model.StatusDone || task.Status == model.StatusCancelled {
				continue
			}
			switch task.Status {
			case model.StatusPendingApproval:
				actions = append(actions, newPendingAction("approve_plan", "pending_approval", &task, ""))
			case model.StatusPendingVerify:
				actions = append(actions, newPendingAction("approve_delivery", "pending_verify", &task, ""))
			case model.StatusEscalated:
				actions = append(actions, newPendingAction("resolve_escalation", "escalated", &task, task.EscalationReason))
			}
			pendingQuestions, qErr := s.engine.ListQuestions(ctx, task.TaskID, model.QuestionPending)
			if qErr != nil {
				s.writeErr(w, qErr)
				return
			}
			if len(pendingQuestions) > 0 {
				ids := make([]string, 0, len(pendingQuestions))
				for _, q := range pendingQuestions {
					ids = append(ids, q.QuestionID)
				}
				action := newPendingAction("answer_question", "executor_question", &task, "")
				action.QuestionIDs = ids
				actions = append(actions, action)
			}
			if state, rErr := s.engine.GetRuntimeState(ctx, task.TaskID); rErr == nil && state != nil && state.StalledEmitted {
				actions = append(actions, newPendingAction("nudge_or_interrupt", "stalled_emitted", &task, state.LastAssistantExcerpt))
			}
			if task.ManualHold && task.Status == model.StatusBlocked {
				upstreamReady := true
				for _, dep := range task.DependsOn {
					if statuses[dep] != model.StatusDone {
						upstreamReady = false
						break
					}
				}
				if upstreamReady {
					actions = append(actions, newPendingAction("release_manual_hold", "manual_hold", &task, task.ManualHoldReason))
				}
			}
		}
	}
	sort.SliceStable(actions, func(i, j int) bool {
		if actions[i].GroupID != actions[j].GroupID {
			return actions[i].GroupID < actions[j].GroupID
		}
		if actions[i].TaskID != actions[j].TaskID {
			return actions[i].TaskID < actions[j].TaskID
		}
		return actions[i].Kind < actions[j].Kind
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"architect_id": caller,
		"actions":      actions,
	})
}

func newPendingAction(action, kind string, task *model.Task, reason string) pendingAction {
	return pendingAction{
		Action:  action,
		Kind:    kind,
		TaskID:  task.TaskID,
		GroupID: task.GroupID,
		Title:   task.Title,
		Status:  string(task.Status),
		Reason:  strings.TrimSpace(reason),
	}
}
