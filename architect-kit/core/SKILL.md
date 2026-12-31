---
name: maesgate
description: MaesGate 2.0 Architect orchestrator skill (pure HTTP API + Managed Git + maesgate-agent). Decomposes requirements into staged task groups via API, binds target executor/model/reasoning_effort, supervises dual-gate plan & delivery verification, and dispatches Managed Git merges to executor agents.
---

# MaesGate 2.0 — Architect Skill

> 唯一入口：所有架构师动作统一通过 `maesgate-agent` CLI / MCP 与 MaesGate 服务端 HTTP API 交互。
> **严禁旧版 `.tasks/` 共享文件交互**：不再向业务仓库写入 `.tasks/DESIGN.md`、`MANIFEST.md`、`TASK.md`、`PATCH.md`、`delivery_report.md` 或 `.tasks/INDEX.md`；不再读取或依赖 `~/.maesgate/architect.token`。

## 1. 认证与节点身份

- 本机架构师使用 `maesgate-agent` 管理的独立 `Node Token`（`~/.maesgate-agent/credentials/`，`0600` 权限）。
- 首次接入需在 MaesGate Web 控制台「认证与节点」审批通过后方可访问业务 API。
- 本地与远端共用完全一致的 API 与认证链路，无本地回环免认证捷径。

## 2. 拆包与建组（纯 API）

1. **评估拆分 ROI**：小改动或单点修复直接本地完成，不强行拆组；需要并行/隔离/可审计的多模块工作才建任务组。
2. **明确工作区基线**：
   - 确认本地项目目录存在（以目录名作为跨节点项目匹配依据）并确认起始 `base_commit` 与目标开发分支（可为任意开发分支或其派生分支）。
   - 若为全新仓库且尚未配置远端 Git，可先以 MaesGate Managed Git 兜底（后续再配远端）。
3. **注册任务组（纯 API）**：
   - 通过 `maesgate-agent` 创建 `staged` 任务组，把完整的 `title`、`purpose`、`goal`、`impact_scope`、`notes` 及各子任务的 `title`、`purpose`、`goal`、`impact_scope`、`notes`、`depends_on` 全部写入中心 SQLite。
   - **自包含要求**：任何全新空白会话仅凭 API 查询（`maesgate-agent task group-info <GroupID> --hub <hub-alias> --agent <architect-id>` / `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <architect-id>`）即可完整重建需求上下文，无需依赖本地聊天记录或 `.tasks/` 文件。
   - 默认 `dispatch_mode = "gated"`，建组时暂不强行绑定执行器三元组。
4. **选定执行三元组并启动**：
   - 通过 MCP 工具 `list_executors`（`online=true`，或 HTTP `GET /api/v1/executors`）获取在线且已授权的执行器及其可用模型与推理强度。
   - 向用户分步确认执行器 → 模型 → 推理强度后，调用 `start_group` 启动任务组（**`start_group` 会自动派发首波 Wave 1 所有无前置任务并返回 `launched` 列表，严禁紧接着对首波任务补调 `dispatch_tasks`**）；后续仅在下游波次解锁或动态 `add_task` 后再显式调用 `dispatch_tasks`。

## 3. 双闸门监管与验收

- **阻塞等待推进（硬性规范）**：
  - 启动任务组、派发波次或处理完一次事件后，必须用单条后台阻塞命令等待下一次事件：
    ```bash
    maesgate-agent task watch --group <GroupID> --once --since-seq <N> --timeout 3600 --hub <hub-alias> --agent <architect-id>
    ```
  - 严禁使用 `schedule`、定时器或 `while`/`for` 循环轮询 `pending_actions`、`task-info`、`list_groups`、`get_session_state` 等状态接口。
  - `pending_actions` 仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，绝不能放进循环。
  - 命中事件并处理完成后，使用返回的 `seq` 重新挂起下一次等待；`rc=124` 按同一 `--since-seq` 续挂；`rc=125` 保持现状并稍后重挂；首次等待可省略 `--since-seq`（默认 `0`，会先补收历史未闭环事件）。
- **方案审批（Gate 1: `pending_approval`）**：
  - 核查执行器提交的 `files`、`commands`、`summary`、`rollback` 是否符合任务 `goal` 与 `impact_scope`。
  - 合规调用 `maesgate-agent task approve-plan <TaskID> --hub <hub-alias> --agent <architect-id> --reason "<放行依据>"`，偏题或超范围调用 `maesgate-agent task reject-plan <TaskID> --hub <hub-alias> --agent <architect-id> --reason "<打回原因>"`。
- **托管问答（`executor_question`）**：
  - 依据任务组目标与架构决策直接答复；仅真正未决的业务取舍才升级询问用户。
- **终验交付（Gate 2: `pending_verify`）**：
  - 从 API 读取任务摘要、问题账本与 MaesGate Managed Git diff（`refs/heads/maesgate/<group_id>/task/<task_id>`）。
  - 可选借助 Helper（只读/只测，经 MaesGate 派发，留痕存于服务端 `~/.maesgate/helper/runs/`）辅助复核；**Helper 无任何全局/默认配置**，每次准备调用 Helper 之前都必须先查在线已授权执行器并向用户确认本次使用的执行器、模型与推理强度，再显式传参发起调用，最终裁决归架构师主模型。
  - 通过调用 `maesgate-agent task approve-delivery <TaskID> --hub <hub-alias> --agent <architect-id> --summary "<终验摘要>"`（服务端在自有 Managed Git 裸仓内静默把子任务提交并入任务组唯一分支 `refs/heads/maesgate/<group_id>/base`、清理临时子任务分支，并将任务置为 `done` 解锁下游；**绝不拉起任何合并会话，绝不触碰目标开发分支**）；需返工则登记问题（`issue add`）并调用 `maesgate-agent task request-rework <TaskID> --hub <hub-alias> --agent <architect-id> --patch <补丁路径或标识> --reason "<返工原因>"`（附清晰返工要求）。
- **合入目标分支（Managed Git · 硬红线）**：
  - **严禁自动合并，也严禁架构师未经用户指令在本地自行执行 `git merge` 合入目标分支！** 架构师与执行器可能不在同一台机器上，且任务可能源自任意开发分支或派生分支。
  - 全部子任务终验通过后，任务组自动进入 **`pending_merge`（待合并）** 状态；**仅在不存在子任务组（未冻结）时**，由用户在 Web 控制台任务组上点击「合并任务组」并**显式指定目标分支**，通过 `POST /api/v1/groups/{id}/git/merge` 下发唯一一次整组合并任务；合入完成后删除本地工作区中的临时任务组/子任务分支（仅在 MaesGate Managed Git 仓库保留），回报 `merged` 后任务组自动转为 `done`。
  - **串行链条渐进推进（Stacked Group Chaining）**：若需在用户尚未合入目标分支前基于已有 `pending_merge` 任务组继续渐进推进，建组时传入 `parent_group_id: "<父组ID>"`。服务端会自动把父组 Managed Git 唯一分支 `refs/heads/maesgate/<parent>/base` 承接到新组裸仓，同时将父组置为 **`frozen`（完全冻结，禁止任何写/追加/合并操作，严格单链禁止分叉）**；待链尾最新任务组由人工点击合并合入目标分支时，所有前置冻结父任务组仅做状态级联收敛为 `done`（实际合并动作只由链尾组这一次人工操作完成；若子组在 `staged` 时被删除或运行中收敛为 `abandoned`，父组自动解冻回 `pending_merge`）。

## 4. 故障分级介入

- **上下文污染 / 模型异常**：通过介入接口废弃污染会话，销毁临时上下文并重开全新会话。
- **网络或 Provider 不可用**：由任务组级梯度恢复器（1m → 5m → 10m → 15m → 30m → 60m）统一探测恢复，未启动任务保持阻塞，进行中任务自然运行，失败/恢复均触发推送通知。
- **额度不足 / 需人工决策**：挂起等待用户在架构师对话中指示恢复。
