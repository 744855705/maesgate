---
name: maesgate
description: MaesGate 2.0 DSH Executor skill (pure HTTP API + Managed Git + maesgate-agent). Guides DeepSeek Harness executor sessions through claiming tasks, read-only planning, isolated .worktrees execution, Managed Git push/merge, and API-based verification.
---

# MaesGate 2.0 — DeepSeek Harness Executor Skill

> 唯一入口：所有执行端交互统一通过 `maesgate-agent` CLI / MCP 与 MaesGate 服务端 HTTP API 完成。
> **严禁旧版 `.tasks/` 文件交互与静态双 Token**：不再读写 `<repo>/.tasks/` 下的任何文件，也不再使用 `~/.maesgate/executor.token`。DSH 桥接插件通过 `POST /api/v1/nodes/hello` 注册并在控制台审批授权后获取独立 `Node Token`。

## 1. 核心约束

1. **未获批不改代码**：未收到 `status=approved` 与一次性 `approval_id` 前，严格保持只读。
2. **隔离工作树**：根据 `repo_name` 定位本机项目目录，在 `.worktrees/<task_id>` 内基于 `effective_base_commit` 开展改动；整组人工合并后清理 `.worktrees/` 及本地临时任务组分支（仅在任务系统 Managed Git 仓库保留），绝不污染工作区原开发分支。
3. **真实 Git 身份与凭据保密**：使用本机真实 `git user.name` / `user.email`（或任务下发的临时身份）；严禁在输出、代码或日志中泄露 `Node Token`。

## 2. 执行闭环

1. **读取与认领**：
   - `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 获取任务目标、影响面与 `effective_base_commit`。
   - `maesgate-agent task claim <TaskID> --hub <hub-alias> --agent <agent-id> --executor <executor_id> --session <session_id>`。
2. **只读规划与送审**：
   - 盘点改动文件、构建/测试命令与回滚方案。
   - `maesgate-agent task submit-plan <TaskID> --hub <hub-alias> --agent <agent-id> --files <csv> --commands <csv> --summary "<摘要>" --rollback "<回滚方式>"`。
   - `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 查看裁决结果（等待期间可重复查询，禁止改代码）。
3. **隔离施工与进度上报**：
   - 拿到 `status=approved` 与一次性 `approval_id` 后，先执行 `maesgate-agent task start-execution <TaskID> --hub <hub-alias> --agent <agent-id> --approval-id <approval_id>`，再在 `.worktrees/<task_id>` 实施改动并执行全量验证。
   - 遇不确定问题通过 `maesgate-agent mcp` 暴露的 `ask_question` 工具（或 `POST /api/v1/tasks/<TaskID>/questions`）向架构师提问；答复可用 `maesgate-agent task questions <TaskID> --hub <hub-alias> --agent <agent-id>` 查询，进度用 `maesgate-agent task progress <TaskID> --hub <hub-alias> --agent <agent-id> --message "<进度>"` 上报。
4. **推送 Managed Git 与终验**：
   - 提交改动并推送：`maesgate-agent git push --hub <hub-alias> --agent <agent-id> --task <TaskID> --group <GroupID> --dir .worktrees/<TaskID>`（目标分支 `refs/heads/maesgate/<group_id>/task/<task_id>`）。
   - 调用 `maesgate-agent task submit-verify <TaskID> --hub <hub-alias> --agent <agent-id> --report <交付报告路径> --summary "<交付摘要与验证结果>"`。
5. **合并收口（仅人工整组触发）**：
   - 收到人工在控制台触发的整组合并任务后，先执行 `maesgate-agent git merge-context --hub <hub-alias> --agent <agent-id> --merge-task <merge_task_id>` 获取 `merge_grant`，核对需求、改动、人工指定的目标分支与基线后安全合入；用 `maesgate-agent git push --hub <hub-alias> --agent <agent-id> --dir <合并 worktree> --repo-id <repo_id> --base-branch <目标分支> --merge-task <merge_task_id> --merge-grant <merge_grant>` 推送合并结果，快进本地目标分支、销毁临时 `.worktrees/` 并**删除本地工作区中的任务组/子任务临时分支（严禁删除 MaesGate Managed Git 仓库中的任务组分支）**，再用 `maesgate-agent git merge-report --hub <hub-alias> --agent <agent-id> --merge-task <merge_task_id> --status merged --commit <SHA>` 回报。
