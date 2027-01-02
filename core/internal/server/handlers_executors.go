package server

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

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
	if p, ok := principalOf(r); ok && p.isExecutorNode() && strings.TrimSpace(p.nodeID) != "" {
		_ = s.store.TouchAgentNodeSeen(r.Context(), p.nodeID)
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
	if p, ok := principalOf(r); ok && p.isExecutorNode() && strings.TrimSpace(p.nodeID) != "" {
		_ = s.store.TouchAgentNodeSeen(r.Context(), p.nodeID)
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
	// 始终读取全量 executors 以便与 agent_nodes 做 1:1 精确归并与去重，最终再按 onlineOnly 过滤，
	// 防止已注册但离线的执行器落空后被误合成幽灵在线卡片。
	records, err := s.executors.List(r.Context(), false)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if records == nil {
		records = []model.ExecutorRecord{}
	}
	now := time.Now().UTC()
	nodes, nodeErr := s.store.ListAgentNodes(r.Context(), db.NodeFilter{Role: "executor"})
	if nodeErr == nil && len(nodes) > 0 {
		nodeByID := make(map[string]db.AgentNode, len(nodes))
		nodesByAgent := make(map[string][]db.AgentNode, len(nodes))
		activeAgentCount := make(map[string]int, len(nodes))
		for _, n := range nodes {
			if id := strings.TrimSpace(n.NodeID); id != "" {
				nodeByID[id] = n
			}
			if aid := strings.TrimSpace(n.AgentID); aid != "" {
				nodesByAgent[aid] = append(nodesByAgent[aid], n)
				if n.Status != "revoked" {
					activeAgentCount[strings.ToLower(aid)]++
				}
			}
		}

		seenNode := make(map[string]bool, len(nodes))
		claimedAgentHost := make(map[string]bool, len(nodes))
		claimedAgent := make(map[string]int, len(nodes))
		exactMatched := make([]bool, len(records))
		filtered := make([]model.ExecutorRecord, 0, len(records)+len(nodes))

		appendMatched := func(rec model.ExecutorRecord, n db.AgentNode) {
			rec.NodeID = n.NodeID
			rec.AuthStatus = n.Status
			if strings.TrimSpace(rec.Hostname) == "" {
				rec.Hostname = strings.TrimSpace(n.Hostname)
			}
			if n.Status == "revoked" {
				rec.Status = model.ExecutorStatusOffline
			}
			seenNode[n.NodeID] = true
			if rec.AuthStatus != "authorized" && !includeUnauthorized {
				return
			}
			if onlineOnly && (rec.AuthStatus != "authorized" || rec.Status != model.ExecutorStatusOnline) {
				return
			}
			filtered = append(filtered, rec)
		}

		// 第一轮：按全局唯一 node_id 精确绑定（多台设备同名执行器 1:1 严格隔离）。
		for i, rec := range records {
			if n, ok := nodeByID[strings.TrimSpace(rec.ExecutorID)]; ok {
				exactMatched[i] = true
				if aid := strings.ToLower(strings.TrimSpace(n.AgentID)); aid != "" {
					claimedAgent[aid]++
					if host := strings.ToLower(strings.TrimSpace(n.Hostname)); host != "" {
						claimedAgentHost[aid+"\x00"+host] = true
					}
				}
				appendMatched(rec, n)
			}
		}

		// 第二轮：兼容旧版以裸 agent_id 注册的执行器记录；严格按 hostname 配对，
		// 禁止把 A 设备的记录错绑到 B 设备节点上，并跳过已被同设备 node_id 记录取代的陈旧裸行。
		for i, rec := range records {
			if exactMatched[i] {
				continue
			}
			execID := strings.TrimSpace(rec.ExecutorID)
			execIDLower := strings.ToLower(execID)
			recHost := strings.TrimSpace(rec.Hostname)
			recHostLower := strings.ToLower(recHost)
			if recHostLower != "" && claimedAgentHost[execIDLower+"\x00"+recHostLower] {
				continue
			}
			if matched, ok := pickUnclaimedNodeForLegacyExecutor(nodesByAgent[execID], recHost, seenNode); ok {
				appendMatched(rec, matched)
				continue
			}
			if claimedAgent[execIDLower] > 0 && recHostLower == "" {
				continue
			}
			rec.AuthStatus = "pending"
			rec.Status = model.ExecutorStatusOffline
			if !includeUnauthorized || onlineOnly {
				continue
			}
			filtered = append(filtered, rec)
		}

		// 第三轮：补出尚未上报 /api/v1/executors/register 的节点（未授权待审、或刚授权等待注册），
		// 一律使用实时活跃度判定在线/离线，杜绝过期静态节点假在线。
		for _, n := range nodes {
			if seenNode[n.NodeID] {
				continue
			}
			if n.Status != "authorized" && !includeUnauthorized {
				continue
			}
			live := s.isAgentNodeLive(n, nil, now)
			if onlineOnly && (!live || n.Status != "authorized") {
				continue
			}
			agentID := strings.TrimSpace(n.AgentID)
			execID := agentID
			if execID == "" || activeAgentCount[strings.ToLower(agentID)] > 1 {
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
			if live {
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
		records = filtered
	} else {
		// agent_nodes 中尚无任何执行器节点：未授权历史记录一律对任务系统隐藏。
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

// pickUnclaimedNodeForLegacyExecutor 为按裸 agent_id 注册的旧执行器记录挑选未认领节点：
// 多机同名场景（>1 个候选）严格按 hostname 匹配，绝不跨设备吞并节点；
// 仅存在唯一未认领候选（如单机或设备改名）时允许直接回退匹配。
func pickUnclaimedNodeForLegacyExecutor(candidates []db.AgentNode, recHost string, seenNode map[string]bool) (db.AgentNode, bool) {
	if len(candidates) == 0 {
		return db.AgentNode{}, false
	}
	unclaimed := make([]db.AgentNode, 0, len(candidates))
	for _, n := range candidates {
		if !seenNode[n.NodeID] {
			unclaimed = append(unclaimed, n)
		}
	}
	if len(unclaimed) == 0 {
		return db.AgentNode{}, false
	}
	recHost = strings.TrimSpace(recHost)
	scoreNode := func(n db.AgentNode, hostMatch int) int {
		statusScore := 0
		switch n.Status {
		case "authorized":
			statusScore = 30
		case "pending":
			statusScore = 20
		default:
			statusScore = 10
		}
		return hostMatch*100 + statusScore
	}
	var best db.AgentNode
	bestScore := -1
	for _, n := range unclaimed {
		nHost := strings.TrimSpace(n.Hostname)
		hostMatch := 0
		switch {
		case recHost != "" && nHost != "":
			if !strings.EqualFold(recHost, nHost) {
				if len(unclaimed) > 1 {
					continue
				}
				hostMatch = 0
			} else {
				hostMatch = 3
			}
		case recHost == "" && nHost == "":
			hostMatch = 2
		default:
			hostMatch = 1
		}
		sc := scoreNode(n, hostMatch)
		if sc > bestScore || (sc == bestScore && n.LastSeenAt > best.LastSeenAt) {
			best = n
			bestScore = sc
		}
	}
	return best, bestScore >= 0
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
