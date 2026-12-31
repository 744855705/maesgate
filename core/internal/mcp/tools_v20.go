package mcp

import (
	"context"
	"encoding/json"
	"strings"
)

// v2.0 工具集：执行器注册中心列表与架构师待办聚合。

func (s *Server) listExecutorsTool() tool {
	return tool{
		Name:        "list_executors",
		Description: "列出已注册执行器（ID、显示名、类型、profile、能力、在线状态与活跃任务数），可按 online 过滤。",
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

func (s *Server) pendingActionsTool() tool {
	return tool{
		Name:        "pending_actions",
		Description: "【Architect 特权】一次性补收当前架构师作用域下的未闭环待办（待审批、待终验、未答提问、停摆、升级、人工放行）。仅用于首次接管、恢复上下文或怀疑漏事件；严禁放入 schedule、定时器或 while/for 循环轮询。事件等待统一使用后台阻塞 CLI 命令：maesgate-agent task watch --group <GroupID> --once --since-seq <N> --timeout 3600 --hub <hub-alias> --agent <architect-id>。",
		InputSchema: jsonObject(map[string]any{}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct{}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			return s.call(ctx, "GET", "/api/v1/architect/pending-actions", nil)
		},
	}
}

// trimString 去掉首尾空白，避免 URL/参数拼接时带入脏空格。
func trimString(raw string) string {
	return strings.TrimSpace(raw)
}
