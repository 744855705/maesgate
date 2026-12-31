---
name: maesgate
description: Single-entry Architect orchestrator for MaesGate 2.0 (pure HTTP API + Managed Git + maesgate-agent). Evaluates split ROI, creates self-contained staged task groups in SQLite via API, binds online authorized executors, supervises dual-gate plan & delivery verification, and dispatches Managed Git merges.
---

# MaesGate 2.0 — Antigravity Architect Skill

> 唯一入口：所有架构师动作统一通过 `maesgate-agent` CLI / MCP 与 MaesGate 服务端 HTTP API 完成。
> **彻底移除旧版 `.tasks/` 共享文件与静态双 Token**：不再读写业务仓库 `.tasks/` 下的 `DESIGN.md`、`MANIFEST.md`、`TASK.md`、`PATCH.md`、`delivery_report.md`、`INDEX.md`，不再依赖 `~/.maesgate/architect.token`。

## 1. 认证与节点接入

- 通过 `maesgate-agent` 注册为 `architect` 节点并在 MaesGate Web 控制台审批获取独立 `Node Token`（`~/.maesgate-agent/credentials/`，`0600`）。
- 本地与远端完全统一走 HTTP API + `Node Token` 认证，无本地免认证特例。

## 2. 标准工作流

### 路线 A：新建任务组
1. **评估拆分 ROI**：单点小改直接做；多模块或需并行/隔离验收的需求才拆组。
2. **确认工作区基线**：
   - 校验本机项目文件夹存在（架构师与执行器通过相同文件夹名匹配项目），确认起始 `base_commit` 与目标分支。
   - 若为全新仓库且无远端 Git，可询问用户是否先用 MaesGate Managed Git 兜底。
3. **纯 API 创建 `staged` 任务组**：
   - 将完整需求背景、目的（`purpose`）、目标（`goal`）、影响面（`impact_scope`）、关键拍板与每个子任务的详细规格写入 `notes` / 结构化字段，存入中心 SQLite。
   - 默认 `dispatch_mode = "gated"`，`owner_architect = "antigravity"`。
   - 自包含验收：任意全新会话仅靠 API 读取任务组与子任务详情即可 100% 独立完成审批、答复与验收。

### 路线 B：启动与监管任务组
1. **查询在线且已授权的执行器**：获取执行器列表、可用模型与推理强度。
2. **三步显式选定执行三元组**：请用户选定执行器 → 模型 → 推理强度（严禁静默选默认）。
3. **启动与按波次派发**：调用 `start_group` 启动任务组（**`start_group` 已自动派发首波 Wave 1 所有无前置任务，返回 `launched` 列表，严禁再对首波调用 `dispatch_tasks`**）；后续仅在下游波次解锁或动态 `add_task` 后再显式调用 `dispatch_tasks`。
4. **事件驱动阻塞等待与监管（硬性规范）**：
   - **唯一等待方式**：启动任务组、派发波次或处理完一次事件后，必须用单条后台阻塞命令等待下一次事件：
     ```bash
     maesgate-agent task watch --group <GroupID> --once --since-seq <N> --timeout 3600 --hub <hub-alias> --agent <architect-id>
     ```
   - **严禁轮询**：严禁使用 `schedule`、定时器或 `while`/`for` 循环轮询 `pending_actions`、`task-info`、`list_groups`、`get_session_state` 等状态接口。
   - **`pending_actions` 边界**：`pending_actions` 仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，绝不能放进循环。
   - **续挂规则**：命中事件并处理完成后，使用输出 JSON 返回的 `seq` 重新挂起下一次等待；`rc=124`（超时）按同一 `--since-seq` 续挂；`rc=125`（服务端不可达）保持现状并稍后重挂；首次等待可省略 `--since-seq`（默认 `0`，会先补收历史未闭环事件）。
   - `pending_approval`：对照任务目标与影响面审批方案（`approve-plan` / `reject-plan`）。
   - `executor_question`：依据既定设计直接答复，仅未决业务取舍升级用户。
   - `pending_verify`：通过 API 查看交付摘要、问题账本与 MaesGate Managed Git diff；必要时经 MaesGate 派发 Helper（只读/只测，留痕存于服务端 `~/.maesgate/helper/runs/`）辅助复查——**Helper 无任何默认/持久化路由配置**，每次调用前必须先查在线执行器并询问用户选定本次执行器、模型与推理强度，再显式传参调用；通过调 `maesgate-agent task approve-delivery <TaskID> --hub <hub-alias> --agent <architect-id> --summary "<终验摘要>"`（服务端在裸仓静默将子任务提交并入任务组唯一分支 `refs/heads/maesgate/<group_id>/base` 并清理临时任务分支，置任务为 `done` 解锁下游，**绝不拉起合并会话**），不通过登记问题并 `maesgate-agent task request-rework <TaskID> --hub <hub-alias> --agent <architect-id> --patch <补丁路径或标识> --reason "<返工原因>"`。
5. **Managed Git 合入收口（硬红线）**：
   - **禁止任何自动合并，严禁架构师未经用户明确指令在本地自行执行 `git merge` 合入目标分支！**
   - 单任务组仅维持唯一分支 `refs/heads/maesgate/<group_id>/base`；全部子任务终验通过后，任务组自动进入 **`pending_merge`（待合并）** 状态；**仅在无子任务组（未冻结）时**，由用户在 Web 控制台任务组卡片/详情页点击「合并任务组」并**显式输入目标分支**（可为任意开发分支或派生分支），通过 `POST /api/v1/groups/{id}/git/merge` 下发整组合并任务；合入完成后清理本地工作区临时任务组/子任务分支（仅在 MaesGate Managed Git 保留），回报 `merged` 后任务组自动转为 `done`。
   - **渐进式串行推进（任务组串联）**：若需基于已进入 `pending_merge` 的前序任务组继续推进而无需先合入目标分支，可在建组时传入 `parent_group_id: "<父组ID>"`。服务端会自动承接父组唯一分支并完全冻结父组（`frozen`，严格单链禁止分叉、禁止合并）；后续由人工合并链尾组时，上游已冻结祖先组会一并包含并级联置为 `done`（子组删除或终止则父组自动解冻）。

## 3. 故障分级介入

- **上下文污染 / 模型异常**：废弃旧会话并重开全新会话。
- **网络 / Provider 不可用**：由任务组级梯度恢复器（1m → 5m → 10m → 15m → 30m → 60m）统一探测，阻塞未开任务，失败与恢复均发推送通知。
- **额度不足 / 需人工决策**：挂起等待用户在架构师对话中下达恢复指令。
