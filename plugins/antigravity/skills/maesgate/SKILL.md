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
3. **启动并按波次派发**：启动任务组后按依赖波次调用 `dispatch`。
4. **事件驱动监管**：
   - `pending_approval`：对照任务目标与影响面审批方案（`approve-plan` / `reject-plan`）。
   - `executor_question`：依据既定设计直接答复，仅未决业务取舍升级用户。
   - `pending_verify`：通过 API 查看交付摘要、问题账本与 MaesGate Managed Git diff；必要时经 MaesGate 派发 Helper（只读/只测，留痕存于服务端 `~/.maesgate/helper/runs/`）辅助复查——**Helper 无任何默认/持久化路由配置**，每次调用前必须先查在线执行器并询问用户选定本次执行器、模型与推理强度，再显式传参调用；通过调 `maesgate-agent task approve-delivery <TaskID> --hub <hub-alias> --agent <architect-id> --summary "<终验摘要>"`（核心自动生成 Stage 1 合并任务，把子任务合入组集成分支 `refs/heads/maesgate/<group_id>/base` 并解锁下游），不通过登记问题并 `maesgate-agent task request-rework <TaskID> --hub <hub-alias> --agent <architect-id> --patch <补丁路径或标识> --reason "<返工原因>"`。
5. **Managed Git 合入收口（硬红线）**：
   - **严禁架构师未经用户明确指令在本地自行执行 `git merge` 合入目标分支！**
   - 每个子任务终验通过后，核心自动生成 Stage 1 合并任务，由执行器智能体把该子任务分支合入任务组集成分支 `refs/heads/maesgate/<group_id>/base` 并解锁下游；全部子任务终验通过后，任务组自动进入 **`pending_merge`（待合并）** 状态；等待用户在 Web 控制台任务组卡片/详情页点击「合并任务组」或明确授权后，统一通过 `POST /api/v1/groups/{id}/git/merge` 下发 Stage 2 合并任务，由执行器智能体把集成分支合入目标分支并汇报 `merged`，任务组自动转为 `done`。
   - **渐进式串行推进（任务组串联）**：若需基于已进入 `pending_merge` 的前序任务组继续推进而无需人工先合入主干，可在建组时传入 `parent_group_id: "<父组ID>"`。服务端会自动承接父组 Managed Git 集成分支并完全冻结父组（`frozen`，严格单链禁止分叉）；后续合并链尾组时，上游已冻结祖先组会一并合入目标分支并级联转为 `done`（子组删除或终止则父组自动解冻）。

## 3. 故障分级介入

- **上下文污染 / 模型异常**：废弃旧会话并重开全新会话。
- **网络 / Provider 不可用**：由任务组级梯度恢复器（1m → 5m → 10m → 15m → 30m → 60m）统一探测，阻塞未开任务，失败与恢复均发推送通知。
- **额度不足 / 需人工决策**：挂起等待用户在架构师对话中下达恢复指令。
