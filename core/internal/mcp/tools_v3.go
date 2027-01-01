package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

// v3ArchitectTools 是 v3 架构师专属工具集：覆盖大组/Stage/Wave/Task/Helper/
// metrics/pending-actions/diff/executors 全部结构化入参工具。所有写工具经
// requestIDTransport 自动附带 X-Request-Id 幂等键。
func (s *Server) v3ArchitectTools() []tool {
	return []tool{
		s.v3CreateGroupTool(),
		s.v3AddStageTool(),
		s.v3DeleteStageTool(),
		s.v3DeleteGroupTool(),
		s.v3AbandonGroupTool(),
		s.v3StartStageTool(),
		s.v3SealStageTool(),
		s.v3RejectStageTool(),
		s.v3GroupDiffTool(),
		s.v3MetricsTool(),
		s.v3ExecutorsTool(),
		s.v3PendingActionsTool(),
		s.v3ReassignExecutorTool(),
		s.v3AddTaskTool(),
		s.v3ApprovePlanTool(),
		s.v3RejectPlanTool(),
		s.v3RequestReworkTool(),
		s.v3ApproveWaveTool(),
		s.v3ResolveEscalationTool(),
		s.v3HoldTool(),
		s.v3ReleaseTool(),
		s.v3CancelTool(),
		s.v3AskTool(),
		s.v3AnswerTool(),
		s.v3IssuesTool(),
		s.v3SessionStateTool(),
		s.v3SendTool(),
		s.v3StageHelperReviewTool(),
		s.v3WorkspaceStatusProbeTool(),
		s.v3WorkspaceContinueTool(),
	}
}

// v3ExecutorTools 是 v3 执行器受控工具集：仅暴露绑定执行器允许的只读查询、
// claim、submit-plan、start-execution、progress、submit-verify、ask、questions、
// run-stage-checks 回报等。
//
// 安全硬红线：这里绝不注册 workspace_continue、workspace_init 或任何架构师
// 审批/裁决/封口/放弃/Helper 工具（双保险：协议层 tools/list 根本不暴露）。
func (s *Server) v3ExecutorTools() []tool {
	return []tool{
		s.v3GetGroupTool(),
		s.v3ExecutorClaimTool(),
		s.v3ExecutorSubmitPlanTool(),
		s.v3ExecutorStartExecutionTool(),
		s.v3ExecutorProgressTool(),
		s.v3ExecutorSubmitVerifyTool(),
		s.v3AskTool(),
		s.v3ListQuestionsTool(),
		s.v3ReportStageChecksTool(),
		s.v3AutoFixCompleteTool(),
		s.v3AutoFixScopeExceededTool(),
		s.v3WorkspaceStatusProbeTool(),
	}
}

// v3Call 在显式 request_id 时附带 X-Request-Id；否则由传输层自动生成。
func (s *Server) v3Call(ctx context.Context, method, path string, body any, requestID string) (any, error) {
	if trimmed := strings.TrimSpace(requestID); trimmed != "" {
		return s.callWithHeaders(ctx, method, path, body, map[string]string{"X-Request-Id": trimmed}, 0)
	}
	return s.call(ctx, method, path, body)
}

// ---- 大组与阶段 ----

func (s *Server) v3CreateGroupTool() tool {
	return tool{
		Name:        "v3_create_group",
		Description: "【Architect 特权 v3】整组原子建包：POST /api/v1/v3/groups，绑定组模型、推只读 base、初始化 group；支持结构化 stages/tasks 入参（等价 CLI --spec -）。",
		InputSchema: jsonObject(map[string]any{
			"group_id":                 strProp("任务组 ID"),
			"repo_path":                strProp("仓库绝对路径"),
			"base_commit":              strProp("基线提交 SHA"),
			"project_id":               strProp("可选：Managed Git 项目仓库 ID"),
			"title":                    strProp("任务组标题"),
			"notes":                    strProp("可选：备注"),
			"purpose":                  strProp("可选：任务组目的"),
			"goal":                     strProp("可选：任务组目标"),
			"impact_scope":             strProp("可选：影响面"),
			"design_doc_path":          strProp("可选：设计文档路径"),
			"manifest_path":            strProp("可选：清单路径"),
			"integration_branch":       strProp("可选：集成分支名"),
			"owner_architect":          strProp("可选：归属架构师"),
			"dispatch_mode":            strProp("可选：gated|auto"),
			"default_executor":         strProp("组级默认执行器"),
			"default_model":            strProp("组级默认模型"),
			"default_model_provider":   strProp("组级默认模型提供方"),
			"default_reasoning_effort": strProp("组级默认推理强度"),
			"folder_name":              strProp("可选：工作区文件夹名"),
			"normalized_remote_url":    strProp("可选：规范化远端 URL"),
			"repo_fingerprint":         strProp("可选：仓库指纹"),
			"docs_only":                map[string]any{"type": "boolean", "description": "可选：纯文档阶段"},
			"stage_verify_commands":    arrayProp("可选：单阶段快捷验收命令"),
			"stages": map[string]any{
				"type":        "array",
				"description": "可选：多阶段数组，每项含 stage_id/title/docs_only/stage_verify_commands/tasks",
				"items":       map[string]any{"type": "object"},
			},
			"tasks": map[string]any{
				"type":        "array",
				"description": "可选：单阶段快捷任务数组",
				"items":       map[string]any{"type": "object"},
			},
			"request_id": strProp("可选：显式幂等键"),
		}, "group_id", "base_commit"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			payload, err := decodeObjectArgs(args)
			if err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", stringArg(payload, "group_id")); err != nil {
				return nil, err
			}
			if err := s.requiredString("base_commit", stringArg(payload, "base_commit")); err != nil {
				return nil, err
			}
			requestID := stringArg(payload, "request_id")
			delete(payload, "request_id")
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/groups", payload, requestID)
		},
	}
}

func (s *Server) v3AddStageTool() tool {
	return tool{
		Name:        "v3_add_stage",
		Description: "【Architect 特权 v3】向大组追加阶段：POST /api/v1/v3/groups/{gid}/stages（结构化 tasks/docs_only/stage_verify_commands，等价 CLI add-stage --spec -）。",
		InputSchema: jsonObject(map[string]any{
			"group_id":              strProp("任务组 ID"),
			"stage_id":              strProp("可选：阶段 ID"),
			"title":                 strProp("可选：阶段标题"),
			"docs_only":             map[string]any{"type": "boolean", "description": "可选：纯文档阶段"},
			"stage_verify_commands": arrayProp("可选：阶段验收命令"),
			"tasks": map[string]any{
				"type":        "array",
				"description": "可选：阶段任务数组",
				"items":       map[string]any{"type": "object"},
			},
			"request_id": strProp("可选：显式幂等键"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			payload, err := decodeObjectArgs(args)
			if err != nil {
				return nil, err
			}
			gid := strings.TrimSpace(stringArg(payload, "group_id"))
			if gid == "" {
				return nil, fmt.Errorf("missing required argument %q", "group_id")
			}
			requestID := stringArg(payload, "request_id")
			delete(payload, "group_id")
			delete(payload, "request_id")
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/groups/"+pathEscape(gid)+"/stages", payload, requestID)
		},
	}
}

func (s *Server) v3DeleteStageTool() tool {
	return tool{
		Name:        "v3_delete_stage",
		Description: "【Architect 特权 v3】删除 staged 阶段：DELETE /api/v1/v3/stages/{sid}。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":   strProp("阶段 ID"),
			"request_id": strProp("可选：显式幂等键"),
		}, "stage_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				StageID   string `json:"stage_id"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("stage_id", in.StageID); err != nil {
				return nil, err
			}
			return s.v3Call(ctx, http.MethodDelete, "/api/v1/v3/stages/"+pathEscape(in.StageID), nil, in.RequestID)
		},
	}
}

func (s *Server) v3DeleteGroupTool() tool {
	return tool{
		Name:        "v3_delete_group",
		Description: "【Architect 特权 v3】删除 staged 大组：DELETE /api/v1/v3/groups/{gid}。",
		InputSchema: jsonObject(map[string]any{
			"group_id":   strProp("任务组 ID"),
			"request_id": strProp("可选：显式幂等键"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID   string `json:"group_id"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			return s.v3Call(ctx, http.MethodDelete, "/api/v1/v3/groups/"+pathEscape(in.GroupID), nil, in.RequestID)
		},
	}
}

func (s *Server) v3AbandonGroupTool() tool {
	return tool{
		Name:        "v3_abandon_group",
		Description: "【Architect 特权 v3】放弃大组：冻结吊销租约→立即 abandoned 并入队异步清树：POST /api/v1/v3/groups/{gid}/abandon。",
		InputSchema: jsonObject(map[string]any{
			"group_id":   strProp("任务组 ID"),
			"reason":     strProp("可选：放弃原因"),
			"node_ids":   arrayProp("可选：清理节点 ID 列表"),
			"request_id": strProp("可选：显式幂等键"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID   string   `json:"group_id"`
				Reason    string   `json:"reason"`
				NodeIDs   []string `json:"node_ids"`
				RequestID string   `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			body := map[string]any{}
			if strings.TrimSpace(in.Reason) != "" {
				body["reason"] = strings.TrimSpace(in.Reason)
			}
			if len(in.NodeIDs) > 0 {
				body["node_ids"] = in.NodeIDs
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/groups/"+pathEscape(in.GroupID)+"/abandon", body, in.RequestID)
		},
	}
}

func (s *Server) v3StartStageTool() tool {
	return tool{
		Name:        "v3_start_stage",
		Description: "【Architect 特权 v3】启动阶段（首次写死 stage_base_sha）：POST /api/v1/v3/stages/{sid}/start。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":   strProp("阶段 ID"),
			"base_sha":   strProp("可选：显式基线 SHA"),
			"request_id": strProp("可选：显式幂等键"),
		}, "stage_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				StageID   string `json:"stage_id"`
				BaseSHA   string `json:"base_sha"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("stage_id", in.StageID); err != nil {
				return nil, err
			}
			body := map[string]any{}
			if trimmed := strings.TrimSpace(in.BaseSHA); trimmed != "" {
				body["base_sha"] = trimmed
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(in.StageID)+"/start", body, in.RequestID)
		},
	}
}

func (s *Server) v3SealStageTool() tool {
	return tool{
		Name:        "v3_seal_stage",
		Description: "【Architect 特权 v3】封口 Stage（CAS 校验 reviewed_commit_sha == last_verified_group_sha == group HEAD）：POST /api/v1/v3/stages/{sid}/seal。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":       strProp("阶段 ID"),
			"group_head_sha": strProp("可选：显式大组 HEAD SHA"),
			"request_id":     strProp("可选：显式幂等键"),
		}, "stage_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				StageID      string `json:"stage_id"`
				GroupHeadSHA string `json:"group_head_sha"`
				RequestID    string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("stage_id", in.StageID); err != nil {
				return nil, err
			}
			body := map[string]any{}
			if trimmed := strings.TrimSpace(in.GroupHeadSHA); trimmed != "" {
				body["group_head_sha"] = trimmed
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(in.StageID)+"/seal", body, in.RequestID)
		},
	}
}

func (s *Server) v3RejectStageTool() tool {
	return tool{
		Name:        "v3_reject_stage",
		Description: "【Architect 特权 v3】驳回 Stage 进入 architect_fixing：POST /api/v1/v3/stages/{sid}/reject。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":   strProp("阶段 ID"),
			"reason":     strProp("驳回原因"),
			"request_id": strProp("可选：显式幂等键"),
		}, "stage_id", "reason"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				StageID   string `json:"stage_id"`
				Reason    string `json:"reason"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("stage_id", in.StageID); err != nil {
				return nil, err
			}
			if err := s.requiredString("reason", in.Reason); err != nil {
				return nil, err
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(in.StageID)+"/reject", map[string]any{"reason": strings.TrimSpace(in.Reason)}, in.RequestID)
		},
	}
}

func (s *Server) v3GroupDiffTool() tool {
	return tool{
		Name:        "v3_diff",
		Description: "只读查询：从 Managed Git 返回大组/任务的变更摘要（GET /api/v1/groups/{gid}/diff 或 /api/v1/tasks/{tid}/diff）。",
		InputSchema: jsonObject(map[string]any{
			"id":    strProp("大组 ID 或任务 ID"),
			"scope": strProp("可选：group|task（默认按 ID 自动识别）"),
		}, "id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				ID    string `json:"id"`
				Scope string `json:"scope"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("id", in.ID); err != nil {
				return nil, err
			}
			scope := strings.ToLower(strings.TrimSpace(in.Scope))
			if scope == "" {
				if strings.Contains(in.ID, "-T") {
					scope = "task"
				} else {
					scope = "group"
				}
			}
			path := "/api/v1/groups/" + pathEscape(in.ID) + "/diff"
			if scope == "task" {
				path = "/api/v1/tasks/" + pathEscape(in.ID) + "/diff"
			}
			return s.call(ctx, http.MethodGet, path, nil)
		},
	}
}

func (s *Server) v3MetricsTool() tool {
	return tool{
		Name:        "v3_metrics",
		Description: "只读查询：大组省额度指标（架构师唤醒次数、审批轮次、估算输入 Token）：GET /api/v1/v3/groups/{gid}/metrics。",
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
			return s.call(ctx, http.MethodGet, "/api/v1/v3/groups/"+pathEscape(in.GroupID)+"/metrics", nil)
		},
	}
}

func (s *Server) v3ExecutorsTool() tool {
	return tool{
		Name:        "v3_executors",
		Description: "只读查询：列出已注册执行器（可 online 过滤）：GET /api/v1/executors。",
		InputSchema: jsonObject(map[string]any{
			"online": map[string]any{"type": "boolean", "description": "可选：仅在线执行器"},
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
			return s.call(ctx, http.MethodGet, path, nil)
		},
	}
}

func (s *Server) v3PendingActionsTool() tool {
	return tool{
		Name:        "v3_pending_actions",
		Description: "【Architect 特权 v3】按大组或全局补收待办（含持久游标）：GET /api/v1/v3/groups/{gid}/pending-actions 或 /api/v1/v3/pending-actions。",
		InputSchema: jsonObject(map[string]any{
			"group_id":  strProp("可选：任务组 ID（省略返回全部未闭环大组待办）"),
			"since_seq": numProp("可选：持久游标 since_seq"),
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID  string `json:"group_id"`
				SinceSeq int64  `json:"since_seq"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			gid := strings.TrimSpace(in.GroupID)
			path := "/api/v1/v3/pending-actions"
			if gid != "" {
				path = "/api/v1/v3/groups/" + pathEscape(gid) + "/pending-actions"
				if in.SinceSeq > 0 {
					path += fmt.Sprintf("?since_seq=%d", in.SinceSeq)
				}
			}
			return s.call(ctx, http.MethodGet, path, nil)
		},
	}
}

func (s *Server) v3ReassignExecutorTool() tool {
	return tool{
		Name:        "v3_reassign_executor",
		Description: "【Architect 特权 v3】整 Wave 换机并可选更新大组验收机 default_executor：POST /api/v1/v3/waves/{wid}/reassign-executor。",
		InputSchema: jsonObject(map[string]any{
			"wave_id":              strProp("Wave ID"),
			"executor":             strProp("目标执行器 ID"),
			"update_group_default": map[string]any{"type": "boolean", "description": "可选：同步更新大组 default_executor"},
			"request_id":           strProp("可选：显式幂等键"),
		}, "wave_id", "executor"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				WaveID             string `json:"wave_id"`
				Executor           string `json:"executor"`
				UpdateGroupDefault bool   `json:"update_group_default"`
				RequestID          string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("wave_id", in.WaveID); err != nil {
				return nil, err
			}
			if err := s.requiredString("executor", in.Executor); err != nil {
				return nil, err
			}
			body := map[string]any{
				"new_executor":         strings.TrimSpace(in.Executor),
				"executor_id":          strings.TrimSpace(in.Executor),
				"wave_executor":        strings.TrimSpace(in.Executor),
				"update_group_default": in.UpdateGroupDefault,
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/waves/"+pathEscape(in.WaveID)+"/reassign-executor", body, in.RequestID)
		},
	}
}

func (s *Server) v3AddTaskTool() tool {
	return tool{
		Name:        "v3_add_task",
		Description: "【Architect 特权 v3】向大组/阶段追加任务（支持 assignee executor|architect、wave、executor、coding_profile）：按阶段调用 POST /api/v1/v3/stages/{sid}/waves。",
		InputSchema: jsonObject(map[string]any{
			"group_id":         strProp("任务组 ID"),
			"stage_id":         strProp("可选：目标阶段 ID（缺省取大组最后阶段）"),
			"task_id":          strProp("任务 ID"),
			"title":            strProp("任务标题"),
			"assignee_role":    strProp("可选：executor|architect"),
			"wave":             numProp("可选：显式批次号 N"),
			"executor":         strProp("可选：目标执行器 ID"),
			"coding_profile":   strProp("可选：编码画像"),
			"depends_on":       arrayProp("可选：前置任务 ID"),
			"notes":            strProp("可选：备注"),
			"purpose":          strProp("可选：任务目的"),
			"goal":             strProp("可选：任务目标"),
			"impact_scope":     strProp("可选：影响面"),
			"model":            strProp("可选：目标模型"),
			"model_provider":   strProp("可选：模型提供方"),
			"reasoning_effort": strProp("可选：推理强度"),
			"request_id":       strProp("可选：显式幂等键"),
		}, "group_id", "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			payload, err := decodeObjectArgs(args)
			if err != nil {
				return nil, err
			}
			gid := strings.TrimSpace(stringArg(payload, "group_id"))
			if gid == "" {
				return nil, fmt.Errorf("missing required argument %q", "group_id")
			}
			if strings.TrimSpace(stringArg(payload, "task_id")) == "" {
				return nil, fmt.Errorf("missing required argument %q", "task_id")
			}
			requestID := stringArg(payload, "request_id")
			delete(payload, "request_id")
			delete(payload, "group_id")
			if executor := strings.TrimSpace(stringArg(payload, "executor")); executor != "" {
				payload["target_executor"] = executor
				payload["wave_executor"] = executor
				delete(payload, "executor")
			}
			if assignee := strings.ToLower(strings.TrimSpace(stringArg(payload, "assignee_role"))); assignee != "" {
				if assignee != "executor" && assignee != "architect" {
					return nil, fmt.Errorf("assignee_role must be executor or architect")
				}
				payload["assignee_role"] = assignee
			}
			stageID := strings.TrimSpace(stringArg(payload, "stage_id"))
			delete(payload, "stage_id")
			if stageID == "" {
				snap, snapErr := s.fetchV3Snapshot(ctx, gid)
				if snapErr == nil && len(snap.Stages) > 0 {
					stageID = strings.TrimSpace(snap.Stages[len(snap.Stages)-1].StageID)
				}
			}
			if stageID == "" {
				return nil, fmt.Errorf("stage_id is required (no stage found in group %s)", gid)
			}
			payload["stage_id"] = stageID
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(stageID)+"/waves", map[string]any{"tasks": []any{payload}}, requestID)
		},
	}
}

func (s *Server) v3ApprovePlanTool() tool {
	return tool{
		Name:        "v3_approve_plan",
		Description: "【Architect 特权 v3】按 Wave 审批计划（支持传 Wave ID 或单个 Task ID）：POST /api/v1/v3/waves/{wid}/approve-plans。",
		InputSchema: jsonObject(map[string]any{
			"id":         strProp("任务 ID 或 Wave ID"),
			"batch":      map[string]any{"type": "boolean", "description": "可选：按 Wave 批量审批"},
			"reason":     strProp("可选：批准理由"),
			"task_ids":   arrayProp("可选：批量审批指定任务 ID"),
			"session_id": strProp("可选：批量审批使用的会话 ID"),
			"request_id": strProp("可选：显式幂等键"),
		}, "id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				ID        string   `json:"id"`
				Batch     bool     `json:"batch"`
				Reason    string   `json:"reason"`
				TaskIDs   []string `json:"task_ids"`
				SessionID string   `json:"session_id"`
				RequestID string   `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("id", in.ID); err != nil {
				return nil, err
			}
			id := strings.TrimSpace(in.ID)
			ids := in.TaskIDs
			waveID := id
			if !isV3WaveID(waveID) {
				meta, metaErr := s.fetchV3TaskWaveMeta(ctx, id)
				if metaErr != nil {
					return nil, fmt.Errorf("cannot derive wave id from %q: %w", id, metaErr)
				}
				waveID = fmt.Sprintf("%s-w%d", meta.StageID, meta.WaveNumber)
				if len(ids) == 0 {
					ids = []string{id}
				}
			}
			body := map[string]any{}
			if len(ids) > 0 {
				body["task_ids"] = ids
			}
			if strings.TrimSpace(in.Reason) != "" {
				body["reason"] = strings.TrimSpace(in.Reason)
			}
			if strings.TrimSpace(in.SessionID) != "" {
				body["session_id"] = strings.TrimSpace(in.SessionID)
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/waves/"+pathEscape(waveID)+"/approve-plans", body, in.RequestID)
		},
	}
}

func (s *Server) v3RejectPlanTool() tool {
	return tool{
		Name:        "v3_reject_plan",
		Description: "【Architect 特权 v3】打回任务施工计划：POST /api/v1/v3/tasks/{tid}/reject-plan。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"reason":     strProp("打回原因"),
			"request_id": strProp("可选：显式幂等键"),
		}, "task_id", "reason"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				Reason    string `json:"reason"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("reason", in.Reason); err != nil {
				return nil, err
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/tasks/"+pathEscape(in.TaskID)+"/reject-plan", map[string]any{"reason": strings.TrimSpace(in.Reason)}, in.RequestID)
		},
	}
}

func (s *Server) v3RequestReworkTool() tool {
	return tool{
		Name:        "v3_request_rework",
		Description: "【Architect 特权 v3】要求任务返工：POST /api/v1/v3/tasks/{tid}/rework。",
		InputSchema: jsonObject(map[string]any{
			"task_id":      strProp("任务 ID"),
			"reason":       strProp("返工原因"),
			"files":        arrayProp("可选：扩权文件列表"),
			"commands":     arrayProp("可选：补充验证命令"),
			"expand_scope": map[string]any{"type": "boolean", "description": "可选：是否申请扩大白名单"},
			"request_id":   strProp("可选：显式幂等键"),
		}, "task_id", "reason"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID      string   `json:"task_id"`
				Reason      string   `json:"reason"`
				Files       []string `json:"files"`
				Commands    []string `json:"commands"`
				ExpandScope bool     `json:"expand_scope"`
				RequestID   string   `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("reason", in.Reason); err != nil {
				return nil, err
			}
			body := map[string]any{
				"reason":       strings.TrimSpace(in.Reason),
				"expand_scope": in.ExpandScope,
			}
			if len(in.Files) > 0 {
				body["proposed_files"] = in.Files
				body["files"] = in.Files
			}
			if len(in.Commands) > 0 {
				body["commands"] = in.Commands
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/tasks/"+pathEscape(in.TaskID)+"/rework", body, in.RequestID)
		},
	}
}

func (s *Server) v3ApproveWaveTool() tool {
	return tool{
		Name:        "v3_approve_wave",
		Description: "【Architect 特权 v3】终审 Wave：POST /api/v1/v3/waves/{wid}/approve，Hub 内部 CAS 推进 group ref 并解锁下游。",
		InputSchema: jsonObject(map[string]any{
			"wave_id":    strProp("Wave ID，例如 <stage>-w1"),
			"request_id": strProp("可选：显式幂等键"),
		}, "wave_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				WaveID    string `json:"wave_id"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("wave_id", in.WaveID); err != nil {
				return nil, err
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/waves/"+pathEscape(in.WaveID)+"/approve", map[string]any{}, in.RequestID)
		},
	}
}

func (s *Server) v3ResolveEscalationTool() tool {
	return tool{
		Name:        "v3_resolve_escalation",
		Description: "【Architect 特权 v3】统一裁决任务/Wave 异常与冲突熔断（retry|takeover|skip）：POST /api/v1/v3/waves/{wid}/resolve-escalation。",
		InputSchema: jsonObject(map[string]any{
			"wave_id":    strProp("Wave ID（或任务 ID，可自动推导 Wave）"),
			"action":     strProp("retry|takeover|skip"),
			"task_id":    strProp("可选：目标故障任务 ID"),
			"reason":     strProp("可选：裁决理由"),
			"session_id": strProp("可选：接管/重试会话 ID"),
			"request_id": strProp("可选：显式幂等键"),
		}, "wave_id", "action"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				WaveID    string `json:"wave_id"`
				TaskID    string `json:"task_id"`
				Action    string `json:"action"`
				Reason    string `json:"reason"`
				SessionID string `json:"session_id"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("wave_id", in.WaveID); err != nil {
				return nil, err
			}
			action := strings.ToLower(strings.TrimSpace(in.Action))
			switch action {
			case "retry", "takeover", "skip":
			default:
				return nil, fmt.Errorf("action must be retry, takeover or skip")
			}
			waveID := strings.TrimSpace(in.WaveID)
			if !isV3WaveID(waveID) {
				meta, metaErr := s.fetchV3TaskWaveMeta(ctx, waveID)
				if metaErr != nil {
					return nil, fmt.Errorf("cannot derive wave id from %q: %w", waveID, metaErr)
				}
				if strings.TrimSpace(in.TaskID) == "" {
					in.TaskID = waveID
				}
				waveID = fmt.Sprintf("%s-w%d", meta.StageID, meta.WaveNumber)
			}
			body := map[string]any{"action": action, "reason": strings.TrimSpace(in.Reason)}
			if strings.TrimSpace(in.TaskID) != "" {
				body["task_id"] = strings.TrimSpace(in.TaskID)
			}
			if strings.TrimSpace(in.SessionID) != "" {
				body["session_id"] = strings.TrimSpace(in.SessionID)
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/waves/"+pathEscape(waveID)+"/resolve-escalation", body, in.RequestID)
		},
	}
}

func (s *Server) v3HoldTool() tool {
	return tool{
		Name:        "v3_hold",
		Description: "【Architect 特权 v3】人工挂起任务（仅 staged/ready）：POST /api/v1/v3/tasks/{tid}/hold。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"reason":     strProp("可选：挂起原因"),
			"request_id": strProp("可选：显式幂等键"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.v3TaskAction(ctx, args, "/hold", true)
		},
	}
}

func (s *Server) v3ReleaseTool() tool {
	return tool{
		Name:        "v3_release",
		Description: "【Architect 特权 v3】解除人工挂起（精确恢复原态）：POST /api/v1/v3/tasks/{tid}/release。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"request_id": strProp("可选：显式幂等键"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.v3TaskAction(ctx, args, "/release", false)
		},
	}
}

func (s *Server) v3TaskAction(ctx context.Context, args json.RawMessage, suffix string, withReason bool) (any, error) {
	var in struct {
		TaskID    string `json:"task_id"`
		Reason    string `json:"reason"`
		RequestID string `json:"request_id"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if err := s.requiredString("task_id", in.TaskID); err != nil {
		return nil, err
	}
	body := map[string]any{}
	if withReason {
		body["reason"] = strings.TrimSpace(in.Reason)
	}
	return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/tasks/"+pathEscape(in.TaskID)+suffix, body, in.RequestID)
}

func (s *Server) v3CancelTool() tool {
	return tool{
		Name:        "v3_cancel",
		Description: "【Architect 特权 v3】立即终止任务：POST /api/v1/tasks/{tid}/cancel。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"reason":     strProp("可选：终止原因"),
			"request_id": strProp("可选：显式幂等键"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				Reason    string `json:"reason"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/tasks/"+pathEscape(in.TaskID)+"/cancel", map[string]any{"reason": strings.TrimSpace(in.Reason)}, in.RequestID)
		},
	}
}

func (s *Server) v3AskTool() tool {
	return tool{
		Name:        "v3_ask",
		Description: "向架构师发起托管提问（回写 delivery_report）：POST /api/v1/tasks/{tid}/questions。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"question":   strProp("问题正文"),
			"options":    arrayProp("可选：可选项标签"),
			"request_id": strProp("可选：显式幂等键"),
		}, "task_id", "question"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string   `json:"task_id"`
				Question  string   `json:"question"`
				Options   []string `json:"options"`
				RequestID string   `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("question", in.Question); err != nil {
				return nil, err
			}
			body := map[string]any{
				"source":   "cli_ask",
				"question": strings.TrimSpace(in.Question),
			}
			if len(in.Options) > 0 {
				body["options"] = in.Options
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/tasks/"+pathEscape(in.TaskID)+"/questions", body, in.RequestID)
		},
	}
}

func (s *Server) v3ListQuestionsTool() tool {
	return tool{
		Name:        "v3_questions",
		Description: "列出任务的托管提问与答复状态：GET /api/v1/tasks/{tid}/questions。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"status":  strProp("可选：pending|answered|cancelled|escalated"),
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
			if trimmed := strings.TrimSpace(in.Status); trimmed != "" {
				path += "?status=" + pathEscape(trimmed)
			}
			return s.call(ctx, http.MethodGet, path, nil)
		},
	}
}

func (s *Server) v3AnswerTool() tool {
	return tool{
		Name:        "v3_answer",
		Description: "【Architect 特权 v3】答复托管提问：POST /api/v1/tasks/{tid}/questions/{qid}/answer。",
		InputSchema: jsonObject(map[string]any{
			"task_id":      strProp("任务 ID"),
			"question_id":  strProp("问题 ID"),
			"answer":       strProp("可选：答复正文"),
			"answers_json": strProp("可选：结构化答复 JSON 字符串"),
			"selected":     arrayProp("可选：选中选项标签"),
			"request_id":   strProp("可选：显式幂等键"),
		}, "task_id", "question_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID      string   `json:"task_id"`
				QuestionID  string   `json:"question_id"`
				Answer      string   `json:"answer"`
				AnswersJSON string   `json:"answers_json"`
				Selected    []string `json:"selected"`
				RequestID   string   `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("question_id", in.QuestionID); err != nil {
				return nil, err
			}
			body := map[string]any{}
			if trimmed := strings.TrimSpace(in.AnswersJSON); trimmed != "" {
				if !json.Valid([]byte(trimmed)) {
					return nil, fmt.Errorf("answers_json must be valid JSON")
				}
				body["answers_json"] = trimmed
			}
			if trimmed := strings.TrimSpace(in.Answer); trimmed != "" {
				body["answer"] = trimmed
			}
			if len(in.Selected) > 0 {
				body["selected"] = in.Selected
			}
			if len(body) == 0 {
				return nil, fmt.Errorf("answer, answers_json or selected must not all be empty")
			}
			path := "/api/v1/tasks/" + pathEscape(in.TaskID) + "/questions/" + pathEscape(in.QuestionID) + "/answer"
			return s.v3Call(ctx, http.MethodPost, path, body, in.RequestID)
		},
	}
}

func (s *Server) v3IssuesTool() tool {
	return tool{
		Name:        "v3_issues",
		Description: "列出任务问题账本：GET /api/v1/tasks/{tid}/issues。",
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
			if trimmed := strings.TrimSpace(in.Status); trimmed != "" {
				path += "?status=" + pathEscape(trimmed)
			}
			return s.call(ctx, http.MethodGet, path, nil)
		},
	}
}

func (s *Server) v3SessionStateTool() tool {
	return tool{
		Name:        "v3_session_state",
		Description: "读取任务实时运行态（只读）：GET /api/v1/tasks/{tid}/session-state。",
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
			return s.call(ctx, http.MethodGet, "/api/v1/tasks/"+pathEscape(in.TaskID)+"/session-state", nil)
		},
	}
}

func (s *Server) v3SendTool() tool {
	return tool{
		Name:        "v3_send",
		Description: "【Architect 特权 v3】给执行端发消息（默认步骤后读取）；interrupt=true 时走 POST /api/v1/v3/tasks/{tid}/interrupt 立即中止当前回合并投递（任务保持 in_progress）。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"message":    strProp("消息正文"),
			"interrupt":  map[string]any{"type": "boolean", "description": "可选：立刻中止当前回合"},
			"reason":     strProp("可选：急停原因"),
			"mode":       strProp("可选：投递模式"),
			"request_id": strProp("可选：显式幂等键"),
		}, "task_id", "message"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				Message   string `json:"message"`
				Interrupt bool   `json:"interrupt"`
				Reason    string `json:"reason"`
				Mode      string `json:"mode"`
				RequestID string `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("message", in.Message); err != nil {
				return nil, err
			}
			if in.Interrupt {
				body := map[string]any{"message": strings.TrimSpace(in.Message), "reason": strings.TrimSpace(in.Reason)}
				return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/tasks/"+pathEscape(in.TaskID)+"/interrupt", body, in.RequestID)
			}
			body := map[string]any{"message": strings.TrimSpace(in.Message), "interrupt": false}
			if strings.TrimSpace(in.Mode) != "" {
				body["mode"] = strings.TrimSpace(in.Mode)
			}
			return s.v3Call(ctx, http.MethodPost, "/api/v1/tasks/"+pathEscape(in.TaskID)+"/message", body, in.RequestID)
		},
	}
}

func (s *Server) v3StageHelperReviewTool() tool {
	return tool{
		Name:        "v3_stage_helper_review",
		Description: "【Architect 特权 v3】记录 Stage 二阶只读语义验收报告：POST /api/v1/v3/stages/{sid}/helper-review（必带 reviewed_commit_sha 与 summary，须 >=1 行且 <=30 行）。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":            strProp("阶段 ID"),
			"reviewed_commit_sha": strProp("被审阅的提交 SHA"),
			"summary":             strProp("语义验收结论（1..30 行）"),
			"findings": map[string]any{
				"type":        "array",
				"description": "可选：结构化发现数组，每项含 path/line/severity/title",
				"items":       map[string]any{"type": "object"},
			},
			"findings_pointer": strProp("可选：发现指针"),
			"report_ref":       strProp("可选：报告引用"),
			"request_id":       strProp("可选：显式幂等键"),
		}, "stage_id", "reviewed_commit_sha", "summary"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			payload, err := decodeObjectArgs(args)
			if err != nil {
				return nil, err
			}
			sid := strings.TrimSpace(stringArg(payload, "stage_id"))
			if sid == "" {
				return nil, fmt.Errorf("missing required argument %q", "stage_id")
			}
			if strings.TrimSpace(stringArg(payload, "reviewed_commit_sha")) == "" {
				return nil, fmt.Errorf("missing required argument %q", "reviewed_commit_sha")
			}
			if strings.TrimSpace(stringArg(payload, "summary")) == "" {
				return nil, fmt.Errorf("missing required argument %q", "summary")
			}
			requestID := stringArg(payload, "request_id")
			delete(payload, "request_id")
			delete(payload, "stage_id")
			return s.v3Call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(sid)+"/helper-review", payload, requestID)
		},
	}
}

func (s *Server) v3WorkspaceStatusProbeTool() tool {
	return tool{
		Name:        "v3_workspace_status_probe",
		Description: "本地只读工作区状态探针：返回分支/HEAD/脏区/工作区身份 JSON（不访问 Hub，不写仓库）。",
		InputSchema: jsonObject(map[string]any{
			"dir": strProp("可选：工作区目录（默认当前目录）"),
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				Dir string `json:"dir"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			dir := strings.TrimSpace(in.Dir)
			if dir == "" {
				dir = "."
			}
			return collectWorkspaceProbeMCP(ctx, dir)
		},
	}
}

// v3WorkspaceContinueTool 仅注册在 architect 工具集；executor 工具集绝不含本工具。
// 同时发送的请求头不携带 Node Token（workspace continue 仅接受人工管理员凭证）。
func (s *Server) v3WorkspaceContinueTool() tool {
	return tool{
		Name:        "v3_workspace_continue",
		Description: "【人工管理员专用】触发工作区「继续」闭环（POST /api/v1/v3/waves/{wid}/workspace/continue，需 X-Admin-Key 人工管理员凭证；严禁 executor Token/桥接调用）。",
		InputSchema: jsonObject(map[string]any{
			"wave_id":    strProp("Wave ID"),
			"admin_key":  strProp("人工管理员凭证（X-Admin-Key）"),
			"workspace":  map[string]any{"type": "object", "description": "可选：本地工作区探针事实（folder_exists/is_git_repo/workspace_root/repo_toplevel/remote_url 等）"},
			"request_id": strProp("可选：显式幂等键"),
		}, "wave_id", "admin_key"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				WaveID    string         `json:"wave_id"`
				AdminKey  string         `json:"admin_key"`
				Workspace map[string]any `json:"workspace"`
				RequestID string         `json:"request_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("wave_id", in.WaveID); err != nil {
				return nil, err
			}
			if err := s.requiredString("admin_key", in.AdminKey); err != nil {
				return nil, err
			}
			body := map[string]any{}
			if len(in.Workspace) > 0 {
				body["workspace"] = in.Workspace
			}
			headers := map[string]string{"X-Admin-Key": strings.TrimSpace(in.AdminKey)}
			if trimmed := strings.TrimSpace(in.RequestID); trimmed != "" {
				headers["X-Request-Id"] = trimmed
			}
			// callWithHeaders attaches the node bearer token; override by clearing
			// it for this endpoint. We use a dedicated admin call helper.
			return s.callAdminWithHeaders(ctx, http.MethodPost, "/api/v1/v3/waves/"+pathEscape(in.WaveID)+"/workspace/continue", body, headers, 0)
		},
	}
}

// ---- v3 Executor 受控工具集 ----

func (s *Server) v3GetGroupTool() tool {
	return tool{
		Name:        "v3_get_group",
		Description: "只读查询 v3 大组完整快照（阶段/Wave/任务）：GET /api/v1/v3/groups/{gid}。",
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
			return s.call(ctx, http.MethodGet, "/api/v1/v3/groups/"+pathEscape(in.GroupID), nil)
		},
	}
}

func (s *Server) v3ExecutorClaimTool() tool {
	return tool{
		Name:        "v3_claim_task",
		Description: "认领 v3 任务（ready→planning）并确保 worktree 就绪：POST /api/v1/tasks/{tid}/claim。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"executor":   strProp("可选：执行器名称"),
			"session_id": strProp("可选：当前会话 ID"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				Executor  string `json:"executor"`
				SessionID string `json:"session_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, http.MethodPost, "/api/v1/tasks/"+pathEscape(in.TaskID)+"/claim", map[string]any{
				"executor":   strings.TrimSpace(in.Executor),
				"session_id": strings.TrimSpace(in.SessionID),
			})
		},
	}
}

func (s *Server) v3ExecutorSubmitPlanTool() tool {
	return tool{
		Name:        "v3_submit_plan",
		Description: "提交 v3 施工计划（Gate 1，自动附带 X-Request-Id 幂等键）：POST /api/v1/v3/tasks/{tid}/plan。",
		InputSchema: jsonObject(map[string]any{
			"task_id":  strProp("任务 ID"),
			"files":    arrayProp("proposed_files 清单"),
			"commands": arrayProp("验证命令"),
			"summary":  strProp("计划摘要"),
			"rollback": strProp("回滚方式"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID   string   `json:"task_id"`
				Files    []string `json:"files"`
				Commands []string `json:"commands"`
				Summary  string   `json:"summary"`
				Rollback string   `json:"rollback"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, http.MethodPost, "/api/v1/v3/tasks/"+pathEscape(in.TaskID)+"/plan", map[string]any{
				"files":    in.Files,
				"commands": in.Commands,
				"summary":  in.Summary,
				"rollback": in.Rollback,
			})
		},
	}
}

func (s *Server) v3ExecutorStartExecutionTool() tool {
	return tool{
		Name:        "v3_start_execution",
		Description: "启动 v3 执行（approved/rework→in_progress，签发租约与凭据）：POST /api/v1/v3/tasks/{tid}/start-execution。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"session_id": strProp("可选：当前会话 ID"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				SessionID string `json:"session_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, http.MethodPost, "/api/v1/v3/tasks/"+pathEscape(in.TaskID)+"/start-execution", map[string]any{
				"session_id": strings.TrimSpace(in.SessionID),
			})
		},
	}
}

func (s *Server) v3ExecutorProgressTool() tool {
	return tool{
		Name:        "v3_progress",
		Description: "执行器单向状态回执上报（不改状态）：POST /api/v1/tasks/{tid}/progress。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"message": strProp("进度消息"),
		}, "task_id", "message"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID  string `json:"task_id"`
				Message string `json:"message"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("message", in.Message); err != nil {
				return nil, err
			}
			return s.call(ctx, http.MethodPost, "/api/v1/tasks/"+pathEscape(in.TaskID)+"/progress", map[string]any{
				"message": strings.TrimSpace(in.Message),
				"role":    string(RoleExecutor),
			})
		},
	}
}

func (s *Server) v3ExecutorSubmitVerifyTool() tool {
	return tool{
		Name:        "v3_submit_verify",
		Description: "提交 v3 终验（落库 verified_task_head_sha，汇合 Wave 合并）：POST /api/v1/v3/tasks/{tid}/verify。",
		InputSchema: jsonObject(map[string]any{
			"task_id":                strProp("任务 ID"),
			"verified_task_head_sha": strProp("已验证任务提交 SHA"),
			"delivery_report_path":   strProp("可选：交付报告路径"),
			"summary":                strProp("可选：验证摘要"),
		}, "task_id", "verified_task_head_sha"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID              string `json:"task_id"`
				VerifiedTaskHeadSHA string `json:"verified_task_head_sha"`
				CommitSHA           string `json:"commit_sha"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			sha := strings.TrimSpace(in.VerifiedTaskHeadSHA)
			if sha == "" {
				sha = strings.TrimSpace(in.CommitSHA)
			}
			if sha == "" {
				return nil, fmt.Errorf("missing required argument %q", "verified_task_head_sha")
			}
			return s.call(ctx, http.MethodPost, "/api/v1/v3/tasks/"+pathEscape(in.TaskID)+"/verify", map[string]any{
				"verified_task_head_sha": sha,
			})
		},
	}
}

func (s *Server) v3ReportStageChecksTool() tool {
	return tool{
		Name:        "v3_report_stage_checks",
		Description: "执行器上报第一阶机械检查结果：POST /api/v1/v3/stages/{sid}/checks/result。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":       strProp("阶段 ID"),
			"passed":         map[string]any{"type": "boolean", "description": "阶段是否全绿"},
			"error_class":    strProp("可选：infra_transient|execution_failure 等"),
			"group_head_sha": strProp("可选：大组 HEAD SHA"),
			"output":         strProp("可选：截尾输出"),
			"failure_output": strProp("可选：失败输出"),
			"reason":         strProp("可选：原因"),
		}, "stage_id", "passed"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			payload, err := decodeObjectArgs(args)
			if err != nil {
				return nil, err
			}
			sid := strings.TrimSpace(stringArg(payload, "stage_id"))
			if sid == "" {
				return nil, fmt.Errorf("missing required argument %q", "stage_id")
			}
			if _, ok := payload["passed"]; !ok {
				return nil, fmt.Errorf("missing required argument %q", "passed")
			}
			delete(payload, "stage_id")
			return s.call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(sid)+"/checks/result", payload)
		},
	}
}

func (s *Server) v3AutoFixCompleteTool() tool {
	return tool{
		Name:        "v3_autofix_complete",
		Description: "执行器上报受限自动修复干净树复测回执：POST /api/v1/v3/stages/{sid}/autofix/complete。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":            strProp("阶段 ID"),
			"fix_commit_sha":      strProp("修复提交 SHA"),
			"clean_tree_verified": map[string]any{"type": "boolean", "description": "干净 verify-<sid> 树是否复测通过"},
			"verified_head_sha":   strProp("复测时的 HEAD SHA"),
			"error_class":         strProp("可选：错误分类"),
		}, "stage_id", "fix_commit_sha"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			payload, err := decodeObjectArgs(args)
			if err != nil {
				return nil, err
			}
			sid := strings.TrimSpace(stringArg(payload, "stage_id"))
			if sid == "" {
				return nil, fmt.Errorf("missing required argument %q", "stage_id")
			}
			if strings.TrimSpace(stringArg(payload, "fix_commit_sha")) == "" {
				return nil, fmt.Errorf("missing required argument %q", "fix_commit_sha")
			}
			delete(payload, "stage_id")
			return s.call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(sid)+"/autofix/complete", payload)
		},
	}
}

func (s *Server) v3AutoFixScopeExceededTool() tool {
	return tool{
		Name:        "v3_autofix_scope_exceeded",
		Description: "执行器上报自动修复越界（需改清单外/测试/测试配置）：POST /api/v1/v3/stages/{sid}/autofix/scope-exceeded。",
		InputSchema: jsonObject(map[string]any{
			"stage_id":        strProp("阶段 ID"),
			"requested_files": arrayProp("所需文件清单"),
			"reason":          strProp("越界原因"),
		}, "stage_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			payload, err := decodeObjectArgs(args)
			if err != nil {
				return nil, err
			}
			sid := strings.TrimSpace(stringArg(payload, "stage_id"))
			if sid == "" {
				return nil, fmt.Errorf("missing required argument %q", "stage_id")
			}
			delete(payload, "stage_id")
			return s.call(ctx, http.MethodPost, "/api/v1/v3/stages/"+pathEscape(sid)+"/autofix/scope-exceeded", payload)
		},
	}
}

// ---- 通用解码助手 ----

// decodeObjectArgs 把结构化 MCP 入参解成 map[string]any（空参数视为空对象）。
func decodeObjectArgs(args json.RawMessage) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(args))
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(args, &out); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func stringArg(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	if value, ok := payload[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

// isV3WaveID reports whether id looks like a v3 wave id (<stage>-w<n>).
func isV3WaveID(id string) bool {
	trimmed := strings.TrimSpace(id)
	idx := strings.LastIndex(trimmed, "-w")
	if idx <= 0 || idx+2 >= len(trimmed) {
		return false
	}
	for _, char := range trimmed[idx+2:] {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

type v3TaskWaveMeta struct {
	StageID    string `json:"stage_id"`
	WaveNumber int    `json:"wave_number"`
}

func (s *Server) fetchV3TaskWaveMeta(ctx context.Context, taskID string) (*v3TaskWaveMeta, error) {
	raw, err := s.call(ctx, http.MethodGet, "/api/v1/tasks/"+pathEscape(taskID), nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var meta v3TaskWaveMeta
	if err := json.Unmarshal(encoded, &meta); err != nil {
		return nil, fmt.Errorf("decode task metadata: %w", err)
	}
	if strings.TrimSpace(meta.StageID) == "" || meta.WaveNumber <= 0 {
		return nil, fmt.Errorf("task %s has no v3 wave binding", taskID)
	}
	return &meta, nil
}

type v3MCPSnapshot struct {
	Stages []struct {
		StageID string `json:"stage_id"`
	} `json:"stages"`
}

func (s *Server) fetchV3Snapshot(ctx context.Context, gid string) (*v3MCPSnapshot, error) {
	raw, err := s.call(ctx, http.MethodGet, "/api/v1/v3/groups/"+pathEscape(gid), nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var snap v3MCPSnapshot
	if err := json.Unmarshal(encoded, &snap); err != nil {
		return nil, fmt.Errorf("decode v3 snapshot: %w", err)
	}
	return &snap, nil
}

// collectWorkspaceProbeMCP 收集本地只读工作区探针事实（不发 Hub 请求、不写仓库）。
func collectWorkspaceProbeMCP(ctx context.Context, dir string) (any, error) {
	info, err := agentcli.InspectWorkspace(dir)
	if err != nil {
		return nil, err
	}
	probe := map[string]any{
		"ok":               true,
		"workspace_path":   info.Path,
		"folder_exists":    info.Exists,
		"folder_name":      info.FolderName,
		"is_git_repo":      info.IsGitRepo,
		"current_branch":   info.CurrentBranch,
		"head_commit":      info.HeadCommit,
		"is_dirty":         info.IsDirty,
		"workspace_root":   info.Path,
		"repo_fingerprint": info.RepoFingerprint,
		"git_identity":     info.GitIdentity,
		"git_version":      info.GitVersion,
	}
	if !info.IsGitRepo {
		return probe, nil
	}
	if top, ok := mcpGitProbe(ctx, info.Path, "rev-parse", "--show-toplevel"); ok {
		probe["repo_toplevel"] = top
	}
	if remotes, ok := mcpGitProbe(ctx, info.Path, "remote"); ok && strings.TrimSpace(remotes) != "" {
		names := strings.Fields(remotes)
		selected := names[0]
		for _, name := range names {
			if name == "origin" {
				selected = name
				break
			}
		}
		if urlOut, ok := mcpGitProbe(ctx, info.Path, "remote", "get-url", selected); ok {
			probe["remote_url"] = agentcli.NormalizeRemoteURL(urlOut)
			probe["has_remote"] = true
		}
	}
	if shallow, ok := mcpGitProbe(ctx, info.Path, "rev-parse", "--is-shallow-repository"); ok {
		probe["is_shallow"] = shallow == "true"
	}
	if roots, ok := mcpGitProbe(ctx, info.Path, "rev-list", "--max-parents=0", "HEAD"); ok {
		count := 0
		for _, line := range strings.Split(roots, "\n") {
			if strings.TrimSpace(line) != "" {
				count++
			}
		}
		probe["root_commit_count"] = count
	}
	if info.HeadCommit == "" {
		probe["is_empty_repo"] = true
	}
	return probe, nil
}

func mcpGitProbe(ctx context.Context, dir string, args ...string) (string, bool) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}
