---
name: maesgate
description: MaesGate 2.0 Executor skill (pure HTTP API + Managed Git + maesgate-agent). Guides executor agents through claiming tasks, read-only planning, isolated .worktrees execution, Managed Git push/merge, and API-based verification without legacy .tasks/ files.
---

# MaesGate 2.0 — Executor Skill

> 唯一入口：所有执行端交互统一通过 `maesgate-agent` CLI / MCP 与 MaesGate 服务端 HTTP API 完成。
> **严禁旧版 `.tasks/` 文件交互与静态双 Token**：不再读写 `<repo>/.tasks/` 下的任何文件，也不再使用 `~/.maesgate/executor.token`。

## 1. 硬约束

1. **双闸门铁律**：
   - 未通过 `approve-plan` 拿到 `status=approved` 与一次性 `approval_id` 前，**严禁修改任何业务代码**。
   - 严禁绕过 `submit-verify` 自行宣称完成。
2. **工作区与隔离分支**：
   - 按 `repo_name` 匹配本机工作区目录（目录不存在则立即报错并上报）。
   - 在本机工作区内基于 `effective_base_commit` 创建隔离工作树 `.worktrees/<task_id>` 开展施工，严禁直接改动工作区原开发分支；人工整组合并完成后销毁临时 `.worktrees/` 并删除本地临时任务组分支（任务系统 Managed Git 仓库中保留）。
3. **凭据安全**：
   - `maesgate-agent` 管理的 `Node Token`（`~/.maesgate-agent/credentials/`，`0600` 权限）不得回显、不得写入代码或日志。
4. **真实 Git 身份**：
   - 提交代码必须使用本机真实 `user.name` / `user.email`（或本次任务显式下发的临时身份），严禁虚构身份。

## 2. 标准执行流程

1. **读取任务与认领**：
   - `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 读取完整任务目标、目的、影响面、依赖与 `effective_base_commit`。
   - `maesgate-agent task claim <TaskID> --hub <hub-alias> --agent <agent-id> --executor <executor_id> --session <session_id>` 认领任务。
2. **只读规划（Gate 1）**：
   - 只读检视代码与测试，确定改动文件清单、验证命令与回滚方案。
   - `maesgate-agent task submit-plan <TaskID> --hub <hub-alias> --agent <agent-id> --files <csv> --commands <csv> --summary "<方案摘要>" --rollback "<回滚方式>"`。
   - `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 查看审批状态（等待期间可重复查询，禁止改代码）。
3. **隔离施工与自验**：
   - 拿到 `status=approved` 与一次性 `approval_id` 后，先执行 `maesgate-agent task start-execution <TaskID> --hub <hub-alias> --agent <agent-id> --approval-id <approval_id>`，再在 `.worktrees/<task_id>` 内按批准范围实施改动并运行验证命令。
   - 遇到规格歧义或阻塞时，通过 `maesgate-agent mcp` 暴露的 `ask_question` 工具（或 `POST /api/v1/tasks/<TaskID>/questions`）向架构师提问，严禁自行猜改需求；答复可用 `maesgate-agent task questions <TaskID> --hub <hub-alias> --agent <agent-id>` 查询。
4. **推送至 Managed Git 并提交终验（Gate 2）**：
   - 在隔离 worktree 内提交改动并推送：`maesgate-agent git push --hub <hub-alias> --agent <agent-id> --task <TaskID> --group <GroupID> --dir .worktrees/<TaskID>`，目标分支为 `refs/heads/maesgate/<group_id>/task/<task_id>`。
   - 调用 `maesgate-agent task submit-verify <TaskID> --hub <hub-alias> --agent <agent-id> --report <交付报告路径> --summary "<交付摘要与验证结果>"` 提交终验。
   - 若被 `request-rework`，按 API 返回的问题账本与返工说明在隔离分支修复后重新推送并 `submit-verify`。
5. **合并收口任务（仅人工整组触发）**：
   - 当收到人工在控制台触发的整组合并任务时，先执行 `maesgate-agent git merge-context --hub <hub-alias> --agent <agent-id> --merge-task <merge_task_id>` 获取 `merge_grant`；核对人工指定的目标分支、基线与变更内容，安全合入后用 `maesgate-agent git push --hub <hub-alias> --agent <agent-id> --dir <合并 worktree> --repo-id <repo_id> --base-branch <目标分支> --merge-task <merge_task_id> --merge-grant <merge_grant>` 推送，快进本地目标分支、清理临时 `.worktrees/` 并**删除本地工作区中的任务组/子任务临时分支（仅在 MaesGate Managed Git 仓库保留）**，最后用 `maesgate-agent git merge-report --hub <hub-alias> --agent <agent-id> --merge-task <merge_task_id> --status merged --commit <SHA>` 回报。
