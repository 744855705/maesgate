package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/744855705/maesgate/core/internal/model"
)

// groupSessionItem 描述任务组下的一条执行器会话记录（含子任务会话与 Stage 1/2 合并任务会话）。
type groupSessionItem struct {
	SessionID      string `json:"session_id"`
	ExecutorID     string `json:"executor_id"`
	Kind           string `json:"kind"` // "task" | "merge" | "discarded"
	TaskID         string `json:"task_id,omitempty"`
	MergeTaskID    string `json:"merge_task_id,omitempty"`
	Title          string `json:"title,omitempty"`
	Status         string `json:"status,omitempty"`
	Active         bool   `json:"active"`
	ExecutorOnline bool   `json:"executor_online"`
	Archived       bool   `json:"archived"`
	ArchivedAt     string `json:"archived_at,omitempty"`
	ArchiveReason  string `json:"archive_reason,omitempty"`
}

func isActiveTaskStatus(status model.TaskStatus) bool {
	switch status {
	case model.StatusDone, model.StatusCancelled, model.StatusStaged, model.StatusReady, model.StatusBlocked:
		return false
	default:
		return true
	}
}

func isActiveMergeStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "merged", "conflict", "failed":
		return false
	default:
		return true
	}
}

// collectGroupSessions 汇总任务组下的全部执行器会话（子任务 + 合并任务 + 历史废弃会话），
// 并结合 session_archived 审计事件与实时执行器在线态生成结构化视图；绝不清除历史 session_id。
func (s *Server) collectGroupSessions(ctx context.Context, group *model.Group) ([]groupSessionItem, error) {
	if group == nil {
		return nil, nil
	}
	tasks, err := s.engine.ListTasks(ctx, group.GroupID, "")
	if err != nil {
		return nil, err
	}
	taskByID := make(map[string]model.Task, len(tasks))
	for _, t := range tasks {
		taskByID[t.TaskID] = t
	}

	onlineExecutors := make(map[string]bool)
	if s.executors != nil {
		if recs, listErr := s.executors.List(ctx, true); listErr == nil {
			for _, rec := range recs {
				if rec.Status == model.ExecutorStatusOnline {
					onlineExecutors[strings.TrimSpace(rec.ExecutorID)] = true
				}
			}
		}
	}

	// 从历史事件索引 session_archived 与旧版 merge_task_dispatched 的 session_id。
	type archiveMeta struct {
		at     string
		reason string
	}
	archivedBySession := make(map[string]archiveMeta)
	mergeSessionFromEvents := make(map[string]string) // merge_task_id -> session_id
	type discardedRec struct {
		sessionID string
		taskID    string
		reason    string
		at        string
	}
	var discarded []discardedRec

	if events, evErr := s.engine.ListEventsSince(ctx, group.GroupID, "", 0); evErr == nil {
		for _, ev := range events {
			var payload map[string]any
			if strings.TrimSpace(ev.PayloadJSON) != "" {
				_ = json.Unmarshal([]byte(ev.PayloadJSON), &payload)
			}
			switch ev.EventType {
			case "session_archived":
				sid := strings.TrimSpace(strVal(payload["session_id"]))
				if sid != "" {
					archivedBySession[sid] = archiveMeta{
						at:     ev.CreatedAt,
						reason: strings.TrimSpace(strVal(payload["reason"])),
					}
				}
			case "merge_task_dispatched":
				mtID := strings.TrimSpace(strVal(payload["merge_task_id"]))
				sid := strings.TrimSpace(strVal(payload["session_id"]))
				if mtID != "" && sid != "" {
					mergeSessionFromEvents[mtID] = sid
				}
			case "session_discarded":
				sid := strings.TrimSpace(strVal(payload["old_session_id"]))
				if sid != "" {
					discarded = append(discarded, discardedRec{
						sessionID: sid,
						taskID:    ev.TaskID,
						reason:    strings.TrimSpace(strVal(payload["reason"])),
						at:        ev.CreatedAt,
					})
				}
			}
		}
	}

	seen := make(map[string]bool)
	items := make([]groupSessionItem, 0, len(tasks))

	// 1. 子任务当前绑定会话
	for _, t := range tasks {
		sid := strings.TrimSpace(t.SessionID)
		if sid == "" || seen[sid] {
			continue
		}
		seen[sid] = true
		execID := firstNonEmpty(strings.TrimSpace(t.TargetExecutor), strings.TrimSpace(t.Executor), strings.TrimSpace(group.DefaultExecutor))
		meta, isArchived := archivedBySession[sid]
		items = append(items, groupSessionItem{
			SessionID:      sid,
			ExecutorID:     execID,
			Kind:           "task",
			TaskID:         t.TaskID,
			Title:          t.Title,
			Status:         string(t.Status),
			Active:         isActiveTaskStatus(t.Status),
			ExecutorOnline: onlineExecutors[execID],
			Archived:       isArchived,
			ArchivedAt:     meta.at,
			ArchiveReason:  meta.reason,
		})
	}

	// 2. Stage 1 / Stage 2 合并任务会话（优先 merge_tasks.session_id，历史数据回退 merge_task_dispatched 事件）
	if s.store != nil {
		if mergeTasks, mtErr := s.store.ListMergeTasksByGroup(ctx, group.GroupID); mtErr == nil {
			for _, mt := range mergeTasks {
				sid := strings.TrimSpace(mt.SessionID)
				if sid == "" {
					sid = mergeSessionFromEvents[mt.MergeTaskID]
				}
				if sid == "" || seen[sid] {
					continue
				}
				seen[sid] = true
				execID := firstNonEmpty(strings.TrimSpace(mt.ExecutorID), strings.TrimSpace(group.DefaultExecutor))
				meta, isArchived := archivedBySession[sid]
				title := "合并任务 " + mt.MergeTaskID
				if src, ok := taskByID[mt.SourceTaskID]; ok && strings.TrimSpace(src.Title) != "" {
					title = "合并 " + mt.SourceTaskID + "（" + src.Title + "）"
				}
				items = append(items, groupSessionItem{
					SessionID:      sid,
					ExecutorID:     execID,
					Kind:           "merge",
					TaskID:         mt.SourceTaskID,
					MergeTaskID:    mt.MergeTaskID,
					Title:          title,
					Status:         mt.Status,
					Active:         isActiveMergeStatus(mt.Status),
					ExecutorOnline: onlineExecutors[execID],
					Archived:       isArchived,
					ArchivedAt:     meta.at,
					ArchiveReason:  meta.reason,
				})
			}
		}
	}

	// 3. 曾因重置/改派废弃的历史会话（保留 session_id 以便按 ID 溯源）
	for _, d := range discarded {
		if seen[d.sessionID] {
			continue
		}
		seen[d.sessionID] = true
		t := taskByID[d.taskID]
		execID := firstNonEmpty(strings.TrimSpace(t.TargetExecutor), strings.TrimSpace(t.Executor), strings.TrimSpace(group.DefaultExecutor))
		meta, isArchived := archivedBySession[d.sessionID]
		archivedAt := meta.at
		if !isArchived {
			archivedAt = d.at
		}
		items = append(items, groupSessionItem{
			SessionID:      d.sessionID,
			ExecutorID:     execID,
			Kind:           "discarded",
			TaskID:         d.taskID,
			Title:          t.Title,
			Status:         "discarded",
			Active:         false,
			ExecutorOnline: onlineExecutors[execID],
			Archived:       true,
			ArchivedAt:     archivedAt,
			ArchiveReason:  firstNonEmpty(meta.reason, d.reason),
		})
	}

	return items, nil
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

// handleGroupSessions 返回任务组关联的全部执行器会话列表及归档状态，便于按 session_id 溯源。
func (s *Server) handleGroupSessions(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	ctx := r.Context()
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if group.Status == model.GroupFrozen {
		s.writeErr(w, groupFrozenErr(group))
		return
	}
	items, err := s.collectGroupSessions(ctx, group)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	archivedCount := 0
	activeCount := 0
	for _, item := range items {
		if item.Archived {
			archivedCount++
		}
		if item.Active {
			activeCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"group_id":       group.GroupID,
		"total_count":    len(items),
		"archived_count": archivedCount,
		"active_count":   activeCount,
		"sessions":       items,
	})
}

type archiveSessionsRequest struct {
	Reason        string `json:"reason"`
	ExecutorID    string `json:"executor_id"`
	SessionID     string `json:"session_id"`
	IncludeActive bool   `json:"include_active"`
}

func readOptionalArchiveRequest(w http.ResponseWriter, r *http.Request, req *archiveSessionsRequest) bool {
	if r.Body == nil {
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "read body: "+err.Error())
		return false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return true
	}
	if err := json.Unmarshal(raw, req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// handleArchiveGroupSessions 一键归档任务组下关联的执行器对话（子任务 + 合并任务）。
// 默认跳过仍在运行中的活跃任务会话（传 include_active=true 可强制含活跃会话），
// 且永不清空数据库中的 session_id，方便事后按 session_id 检索历史对话。
func (s *Server) handleArchiveGroupSessions(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	var req archiveSessionsRequest
	if !readOptionalArchiveRequest(w, r, &req) {
		return
	}
	ctx := r.Context()
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if group.Status == model.GroupFrozen {
		s.writeErr(w, groupFrozenErr(group))
		return
	}
	items, err := s.collectGroupSessions(ctx, group)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "任务组一键归档执行器对话"
	}
	filterExec := strings.TrimSpace(req.ExecutorID)
	filterSession := strings.TrimSpace(req.SessionID)

	archived, skippedActive, offlineSet := s.dispatchArchiveItems(ctx, group.GroupID, items, filterExec, filterSession, req.IncludeActive, reason, roleOf(r))
	offlineList := make([]string, 0, len(offlineSet))
	for id := range offlineSet {
		offlineList = append(offlineList, id)
	}
	sort.Strings(offlineList)

	updatedItems, _ := s.collectGroupSessions(ctx, group)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"group_id":             group.GroupID,
		"archived_count":       len(archived),
		"skipped_active_count": skippedActive,
		"offline_executors":    offlineList,
		"archived_sessions":    archived,
		"sessions":             updatedItems,
	})
}

// handleArchiveTaskSession 归档单个子任务关联的执行器对话（含其 Stage 1 合并会话）。
func (s *Server) handleArchiveTaskSession(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.PathValue("id"))
	var req archiveSessionsRequest
	if !readOptionalArchiveRequest(w, r, &req) {
		return
	}
	ctx := r.Context()
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if group.Status == model.GroupFrozen {
		s.writeErr(w, groupFrozenErr(group))
		return
	}
	allItems, err := s.collectGroupSessions(ctx, group)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	taskItems := make([]groupSessionItem, 0, 2)
	for _, item := range allItems {
		if item.TaskID == task.TaskID {
			taskItems = append(taskItems, item)
		}
	}
	if len(taskItems) == 0 {
		writeError(w, http.StatusNotFound, "no_session", "task has no bound executor session to archive")
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "子任务归档执行器对话"
	}
	archived, skippedActive, offlineSet := s.dispatchArchiveItems(ctx, group.GroupID, taskItems, strings.TrimSpace(req.ExecutorID), strings.TrimSpace(req.SessionID), req.IncludeActive, reason, roleOf(r))
	if len(archived) == 0 && skippedActive > 0 {
		writeError(w, http.StatusConflict, "task_session_active", "task session is still active; pass include_active=true to archive anyway")
		return
	}
	offlineList := make([]string, 0, len(offlineSet))
	for id := range offlineSet {
		offlineList = append(offlineList, id)
	}
	sort.Strings(offlineList)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"group_id":             group.GroupID,
		"task_id":              task.TaskID,
		"archived_count":       len(archived),
		"skipped_active_count": skippedActive,
		"offline_executors":    offlineList,
		"archived_sessions":    archived,
	})
}

func (s *Server) dispatchArchiveItems(
	ctx context.Context,
	groupID string,
	items []groupSessionItem,
	filterExec, filterSession string,
	includeActive bool,
	reason, actorRole string,
) (archived []groupSessionItem, skippedActive int, offline map[string]bool) {
	archived = make([]groupSessionItem, 0, len(items))
	offline = make(map[string]bool)
	if actorRole == "" {
		actorRole = RoleArchitect
	}
	emittedAny := false
	for _, item := range items {
		if filterExec != "" && item.ExecutorID != filterExec {
			continue
		}
		if filterSession != "" && item.SessionID != filterSession {
			continue
		}
		if item.Active && !includeActive {
			skippedActive++
			continue
		}
		if strings.TrimSpace(item.SessionID) == "" {
			continue
		}
		if item.ExecutorID != "" && !item.ExecutorOnline {
			offline[item.ExecutorID] = true
		}
		s.publishArchiveSession(item.ExecutorID, groupID, item.TaskID, item.MergeTaskID, item.SessionID, reason, item.Active)
		if err := s.appendClusterEvent(ctx, groupID, item.TaskID, "session_archived", map[string]any{
			"session_id":      item.SessionID,
			"executor_id":     item.ExecutorID,
			"kind":            item.Kind,
			"merge_task_id":   item.MergeTaskID,
			"reason":          reason,
			"executor_online": item.ExecutorOnline,
		}, actorRole); err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Printf("record session_archived %s/%s: %v", groupID, item.SessionID, err)
		} else {
			emittedAny = true
		}
		item.Archived = true
		item.ArchiveReason = reason
		archived = append(archived, item)
	}
	if emittedAny {
		s.publishNewEvents(ctx)
	}
	return archived, skippedActive, offline
}
