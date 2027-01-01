package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// architectTools 是 Architect 共享基础工具集（与 v3ArchitectTools 组合形成纯 v3 工具面）。
func (s *Server) architectTools() []tool {
	return []tool{
		s.listGroupsTool(),
		s.groupInfoTool(),
		s.updateGroupNotesTool(),
		s.listTasksTool(),
		s.getTaskTool(),
		s.recoverTool(),
		s.addTaskIssueTool(),
		s.updateTaskIssueTool(),
		s.listTaskIssuesTool(),
		s.listTaskQuestionsTool(),
		s.listExecutorsTool(),
		s.helperInspectTool(),
		s.helperReviewTool(),
		s.helperTestTool(),
		s.helperTriageTool(),
	}
}

// executorTools 是执行器共享只读/台账工具集（与 v3ExecutorTools 组合形成纯 v3 受控工具面）。
//
// 严禁出现任何架构师审批/裁决/封口/放弃/Helper/workspace_continue 入口。
func (s *Server) executorTools() []tool {
	return []tool{
		s.listTasksTool(),
		s.getTaskTool(),
		s.addTaskIssueTool(),
		s.updateTaskIssueTool(),
		s.listTaskIssuesTool(),
		s.listTaskQuestionsTool(),
		s.listExecutorsTool(),
	}
}

// ---- 通用只读与台账工具 ----

func (s *Server) listGroupsTool() tool {
	return tool{
		Name:        "list_groups",
		Description: "列出任务组，可按仓库路径与状态（staged/running/awaiting_merge/merged/abandoned）过滤。",
		InputSchema: jsonObject(map[string]any{
			"repo":   strProp("可选：仓库路径"),
			"status": strProp("可选：状态过滤"),
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				Repo   string `json:"repo"`
				Status string `json:"status"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			parts := []string{}
			if strings.TrimSpace(in.Repo) != "" {
				parts = append(parts, "repo="+pathEscape(strings.TrimSpace(in.Repo)))
			}
			if strings.TrimSpace(in.Status) != "" {
				parts = append(parts, "status="+pathEscape(strings.TrimSpace(in.Status)))
			}
			path := "/api/v1/groups"
			if len(parts) > 0 {
				path += "?" + strings.Join(parts, "&")
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

func (s *Server) groupInfoTool() tool {
	return tool{
		Name:        "group_info",
		Description: "【Architect 特权】获取任务组详情与全部任务快照（GET /api/v1/v3/groups/{gid}）。",
		InputSchema: jsonObject(map[string]any{
			"group_id": strProp("任务组 ID"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID string `json:"group_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			return s.call(ctx, "GET", "/api/v1/v3/groups/"+pathEscape(in.GroupID), nil)
		},
	}
}

func (s *Server) updateGroupNotesTool() tool {
	return tool{
		Name:        "update_group_notes",
		Description: "【Architect 特权】修改任务组人类备注（title 锁定不可改）。",
		InputSchema: jsonObject(map[string]any{
			"group_id": strProp("任务组 ID"),
			"notes":    strProp("备注正文（留空可清空备注）"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID string `json:"group_id"`
				Notes   string `json:"notes"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			return s.call(ctx, "PATCH", "/api/v1/groups/"+pathEscape(in.GroupID)+"/notes", map[string]any{
				"notes": in.Notes,
			})
		},
	}
}

func (s *Server) listTasksTool() tool {
	return tool{
		Name:        "list_tasks",
		Description: "按任务组列出任务，可按状态精确过滤。",
		InputSchema: jsonObject(map[string]any{
			"group_id": strProp("任务组 ID"),
			"status":   strProp("可选：任务状态，如 ready / pending_approval / awaiting_wave_merge"),
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID string `json:"group_id"`
				Status  string `json:"status"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			query := make([]string, 0, 2)
			if strings.TrimSpace(in.GroupID) != "" {
				query = append(query, "group_id="+pathEscape(in.GroupID))
			}
			if strings.TrimSpace(in.Status) != "" {
				query = append(query, "status="+pathEscape(in.Status))
			}
			path := "/api/v1/tasks"
			if len(query) > 0 {
				path += "?" + strings.Join(query, "&")
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

func (s *Server) getTaskTool() tool {
	return tool{
		Name:        "get_task",
		Description: "读取单个任务的最新状态、审批单、依赖与会话信息。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "GET", "/api/v1/tasks/"+pathEscape(in.TaskID), nil)
		},
	}
}

func (s *Server) recoverTool() tool {
	return tool{
		Name:        "recover",
		Description: "【Architect 特权】崩溃恢复扫描：巡检未完成任务组并返回待收口摘要。",
		InputSchema: jsonObject(map[string]any{}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.call(ctx, "POST", "/api/v1/recover", nil)
		},
	}
}

func (s *Server) listExecutorsTool() tool {
	return tool{
		Name:        "list_executors",
		Description: "列出已注册执行器（ID、显示名、类型、模型列表、能力与在线状态），可按 online 过滤。",
		InputSchema: jsonObject(map[string]any{
			"online": map[string]any{
				"type":        "boolean",
				"description": "可选：true 只返回在线执行器",
			},
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				Online bool `json:"online"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			path := "/api/v1/executors"
			if in.Online {
				path += "?online=true"
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

func (s *Server) addTaskIssueTool() tool {
	return tool{
		Name:        "add_task_issue",
		Description: "向任务问题台账追加一条结构化问题记录（纯 SQLite 存储）。",
		InputSchema: jsonObject(map[string]any{
			"task_id":  strProp("任务 ID"),
			"severity": strProp("严重级别：blocker|major|minor|nit"),
			"title":    strProp("问题标题"),
			"detail":   strProp("问题详情与证据"),
			"file":     strProp("可选：相关文件路径"),
			"line":     numProp("可选：相关行号"),
		}, "task_id", "title"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID   string `json:"task_id"`
				Severity string `json:"severity"`
				Title    string `json:"title"`
				Detail   string `json:"detail"`
				File     string `json:"file"`
				Line     int    `json:"line"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("title", in.Title); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/issues", map[string]any{
				"severity": strings.TrimSpace(in.Severity),
				"title":    strings.TrimSpace(in.Title),
				"detail":   strings.TrimSpace(in.Detail),
				"file":     strings.TrimSpace(in.File),
				"line":     in.Line,
			})
		},
	}
}

func (s *Server) updateTaskIssueTool() tool {
	return tool{
		Name:        "update_task_issue",
		Description: "更新任务问题台账条目状态（open|resolved|wontfix）或补充说明。",
		InputSchema: jsonObject(map[string]any{
			"task_id":  strProp("任务 ID"),
			"issue_id": strProp("问题 ID"),
			"status":   strProp("新状态：open|resolved|wontfix"),
			"note":     strProp("可选：处理说明"),
		}, "task_id", "issue_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID  string `json:"task_id"`
				IssueID string `json:"issue_id"`
				Status  string `json:"status"`
				Note    string `json:"note"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("issue_id", in.IssueID); err != nil {
				return nil, err
			}
			return s.call(ctx, "PATCH", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/issues/"+pathEscape(in.IssueID), map[string]any{
				"status": strings.TrimSpace(in.Status),
				"note":   strings.TrimSpace(in.Note),
			})
		},
	}
}

func (s *Server) listTaskIssuesTool() tool {
	return tool{
		Name:        "list_task_issues",
		Description: "查询任务问题台账列表，可按 status 过滤。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"status":  strProp("可选：open|resolved|wontfix"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
				Status string `json:"status"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			path := "/api/v1/tasks/" + pathEscape(in.TaskID) + "/issues"
			if st := strings.TrimSpace(in.Status); st != "" {
				path += "?status=" + pathEscape(st)
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

func (s *Server) listTaskQuestionsTool() tool {
	return tool{
		Name:        "list_task_questions",
		Description: "列出任务的问答记录，可按 status（pending|answered）过滤。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"status":  strProp("可选：pending|answered"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
				Status string `json:"status"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			path := "/api/v1/tasks/" + pathEscape(in.TaskID) + "/questions"
			if st := strings.TrimSpace(in.Status); st != "" {
				path += "?status=" + pathEscape(st)
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

// call / callWithTimeout 是对 doMCPCall 的薄封装，默认携带角色令牌并由 requestIDTransport 自动注入 X-Request-Id。
func (s *Server) call(ctx context.Context, method, path string, body any) (any, error) {
	return s.callWithHeaders(ctx, method, path, body, nil, 0)
}

func (s *Server) callWithTimeout(ctx context.Context, method, path string, body any, timeout time.Duration) (any, error) {
	return s.callWithHeaders(ctx, method, path, body, nil, timeout)
}

func trimString(raw string) string {
	return strings.TrimSpace(raw)
}
