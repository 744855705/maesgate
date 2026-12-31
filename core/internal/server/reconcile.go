package server

import (
	"context"

	"github.com/744855705/maesgate/core/internal/daemon"
	"github.com/744855705/maesgate/core/internal/model"
)

// ReconcileResult 是一次容灾对账的可观测结果（纯数据库与运行态对账，绝不访问节点文件系统）。
type ReconcileResult struct {
	DetachedObservers int      `json:"detached_observers"`
	AbortedMerges     []string `json:"aborted_merges"`
	MissingWorktrees  []string `json:"missing_worktrees"`
	RevertedTasks     []string `json:"reverted_tasks"`
	PendingPlans      []string `json:"pending_plans"`
	PendingSubmits    []string `json:"pending_submits"`
	Warnings          []string `json:"warnings"`
	// RolledForwardIntents / AbortedIntents 记录本次对账前滚提交与安全释放的 op_intents op_id。
	RolledForwardIntents []string `json:"rolled_forward_intents"`
	AbortedIntents       []string `json:"aborted_intents"`
}

// Reconcile 执行启动自愈与容灾对账（幂等，纯控制面状态对账，零节点文件系统访问）：
//  1. 摘除失效 PID 的僵尸观察者；
//  2. 把异常中断停留在 merging 的任务安全退回 pending_verify。
func (s *Server) Reconcile(ctx context.Context) (*ReconcileResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := &ReconcileResult{
		AbortedMerges:        []string{},
		MissingWorktrees:     []string{},
		RevertedTasks:        []string{},
		PendingPlans:         []string{},
		PendingSubmits:       []string{},
		Warnings:             []string{},
		RolledForwardIntents: []string{},
		AbortedIntents:       []string{},
	}

	detached, err := s.store.DetachDeadObservers(ctx, daemon.ProcessAlive)
	if err != nil {
		result.Warnings = append(result.Warnings, "detach observers: "+err.Error())
	} else {
		result.DetachedObservers = detached
	}

	// 启动时重置所有遗留 online 执行器为 offline，防止旧进程/旧版残留在库中的状态误报在线。
	if _, execErr := s.store.DB().ExecContext(ctx, `UPDATE executors SET status = ? WHERE status = ?`, model.ExecutorStatusOffline, model.ExecutorStatusOnline); execErr != nil {
		result.Warnings = append(result.Warnings, "reset stale executors: "+execErr.Error())
	}

	// 跨 SQLite / Managed Git 持久意图前滚对账：在大组单写锁内依据裸仓真实 SHA 决定前滚或释放，
	// 绝不盲删 base/group/merged 等受控 ref；对账异常记入 Warnings 不阻断既有恢复流程。
	if intentRes, intentErr := s.ReconcileOpIntents(ctx); intentErr != nil {
		result.Warnings = append(result.Warnings, "reconcile op intents: "+intentErr.Error())
	} else if intentRes != nil {
		result.RolledForwardIntents = append(result.RolledForwardIntents, intentRes.RolledForward...)
		result.AbortedIntents = append(result.AbortedIntents, intentRes.Aborted...)
		result.Warnings = append(result.Warnings, intentRes.Warnings...)
	}

	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		return result, err
	}
	for _, group := range groups {
		tasks, err := s.engine.ListTasks(ctx, group.GroupID, "")
		if err != nil {
			result.Warnings = append(result.Warnings, group.GroupID+": "+err.Error())
			continue
		}
		for _, task := range tasks {
			if task.Status != model.StatusMerging {
				continue
			}
			if _, _, err := s.engine.RevertMergeToPendingVerify(ctx, task.TaskID, "reconcile: interrupted merge reverted to pending_verify"); err != nil {
				result.Warnings = append(result.Warnings, task.TaskID+": "+err.Error())
				continue
			}
			result.RevertedTasks = append(result.RevertedTasks, task.TaskID)
		}
	}
	s.publishNewEvents(ctx)
	return result, nil
}
