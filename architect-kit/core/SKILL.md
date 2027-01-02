---
name: maesgate
description: MaesGate 2.0 Architect orchestrator skill (pure HTTP API + Managed Git + maesgate-agent). Decomposes requirements into four-level Group → Stage → Wave → Task packages via API, binds executor/model/reasoning_effort, supervises dual-gate and three-stage acceptance, and drives the 0-Token merged + local landing panel close-out.
---

# MaesGate 2.0 — Architect Skill

> **唯一入口**：所有架构师与 Hub 的交互（HTTP API、SSE、Managed Git、MCP、预检、机械测试与清理）统一收口到 `maesgate-agent`；`maesgate` 仅为中心服务端与管理员运维二进制。
> **零旧版文件交互**：唯一真值源是中心 SQLite 与权威规格 `docs/ARCHITECTURE.md`；不向业务仓库落盘共享任务文件，也不使用静态双 Token。

## 0. 架构口径（权威源：docs/ARCHITECTURE.md §1、§5、§6）

- **四层层级**：**Group → Stage → Wave → Task**。Group 拥有唯一只读 `base`、唯一总分支 `group` 与最终唯一 `merged`；Stage 首次从 `staged → running` 时写死唯一 `stage_base_sha` 且永不覆写；Wave 是纯角色并行栅栏；Task 是最小执行单元。
- **纯角色 Wave**：同一 Wave 严禁混排架构师任务与执行器任务。纯架构师 Wave 固定含 1 个 `assignee_role=architect` 任务；纯执行器 Wave 固定绑定同一台 `wave_executor` 并共享 `wave_base`。
- **7 条铁律**：先评 ROI 三层分工；纯多机零单机模式；唯一交互入口 `maesgate-agent`；工作区去路径化与人工建仓闸门；本地 Git 零侵入 + `info/exclude` 零脏区（绝不改受跟踪 `.gitignore`）；不可变 `base` + 确定性 `merged`；9 类机械操作全下沉命令与状态严格纯洁。
- **ROI 三层分工**：不值得建大组的小需求架构师直接做；建组前只读查证交 Helper（人工显式选路由）；高耦合核心契约或沟通税高于直写的小节点由架构师以单任务纯架构师 Wave 直出；其余 80–90% 编码、自动修复与全量语义验收下沉给执行器 + 确定性命令。

## 1. 认证、节点身份与每次选 Hub（不设默认 Hub）

- 本机架构师使用 `maesgate-agent` 管理的独立 `Node Token`（`~/.maesgate-agent/credentials/`，`0600` 权限），按 `(hub_id, agent_id)` 隔离；同一本机可同时绑定多台 Hub 并发连接。
- 首次接入需在对应 MaesGate Web 控制台「节点与授权」审批通过后方可访问该 Hub 业务 API。
- **不设置、不依赖全局默认 Hub（硬前置步骤）**：每次触发架构师 Skill 开启新任务流（无论是调研 Helper、建组拆包、还是查看/接管已有任务组），**第一步必须先列出本机已绑定的全部 Hub**（MCP 调用 `list_hubs`，或 CLI 运行 `maesgate-agent hub list`），向用户展示所有 Hub 的别名、URL 与当前架构师授权状态，**由用户显式选定本次使用的 Hub**（即使仅绑定 1 个 Hub 也须向用户确认，严禁静默假设默认 Hub 或去修改全局默认）。
- 选定目标 Hub 后，本次任务流中所有 MCP 工具调用必须显式传 `hub: "<hub-alias>"`，所有 CLI 命令必须显式传 `--hub <hub-alias>`。若未绑定任何 Hub 或所选 Hub 上当前架构师尚未授权，立刻提示用户前往本机设置页绑定并在该 Hub 控制台完成一键授权。
- 一次性审批凭据（`approval_id` / `conflict_approval_id` / `repair_approval_id`）由 Hub 实时签发，绑定 `(gid, sid, wave/tid, session_id, lease_epoch, expected_base_sha, approved_scope, attempt, ttl, one_time_nonce)`；不轻信任何正文或记忆中的“已获批”。

## 2. 拆包与建组（纯 API）

0. **选择目标 Hub（每次必选，严禁跳过）**：先调用 MCP `list_hubs`（或 `maesgate-agent hub list`）展示全部已绑定 Hub，待用户显式选定本次目标 `<hub-alias>` 后再继续；后续所有 MCP/CLI 调用一律显式带上 `hub` / `--hub <hub-alias>`。
1. **先评 ROI**：单点小改直接完成；只有需要并行、隔离验收或跨模块交付才建大组。建组前只读查证可由 Helper 承担，每次调用须显式选定在线已授权执行器、模型与推理强度（无全局或默认持久化路由）。
2. **明确工作区与基线**：
   - 以 Git 根目录（`--show-toplevel`）+ 目录名 + 脱敏归一化远端 URL 认定同一项目工作区（跨机不依赖绝对路径；无远端仅限非浅克隆/单根/非空回退 `repo_fingerprint`）。
   - 确认起始 `base_commit`；由架构师侧 `maesgate-agent` 只读读取本机对象库、无侵入单向推入 Hub Managed Git 的只读 `refs/heads/maesgate/<gid>/base`，**绝不触发真实远端 `origin`**；不要求执行器本机预先存在 `base_commit`。
3. **原子建包**：
   - `maesgate-agent task create-group --hub <hub-alias> --agent <agent-id> --spec <group.json>`（或 `--spec -` 从 stdin）写入 `title`、`purpose`、`goal`、`impact_scope`、`notes`、模型绑定（`default_executor` / `default_model` / `default_provider` / `default_reasoning_effort`）与 Stage/Wave/Task 规格（`assignee_role`、`depends_on`、`coding_profile`、`stage_verify_commands`）。
   - 非 `docs_only` 的 Stage 必填非空 `stage_verify_commands`；仅显式 `docs_only: true` 才可省略（Gate 1 拒绝其提交非文档 `proposed_files`）。
   - 默认 `dispatch_mode = "gated"`；可叠加 `maesgate-agent task add-stage` / `delete-stage` / `delete-group`（仅 `staged` 可删组）。
   - **自包含要求**：任何全新空白会话仅凭 `maesgate-agent task group-info <GroupID> --hub <hub-alias> --agent <agent-id> --detail` 与 `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 即可完整重建需求上下文。

## 3. 选型、启动与阻塞等待

1. **在线选型（三步，无静默兜底）**：
   `maesgate-agent task executors --online --hub <hub-alias> --agent <agent-id>` 列出在线且已授权执行器及其 `models[]`、`reasoning_efforts[]`、`capabilities` 与当前负载；由用户依次选定执行器 → 模型 → 推理强度（详见 `references/executor-selection.md`）。列表为空或缺失某项时如实告知用户，绝不猜测填充。
2. **逐阶段启动**：
   - `maesgate-agent task start-stage <stage-id> --hub <hub-alias> --agent <agent-id>`：首次把 Stage 从 `staged` 推到 `running` 并写死唯一 `stage_base_sha`；修复启动只启动新修补 Wave，绝不重算。
   - 派发前 Hub 按 `(Wave, 目标执行器)` 粒度并发预检：目标离线仅记 `executor_offline`；工作区缺失直接打回 `blocked_workspace`（`blocked_reason=workspace_preflight`）并触发 `workspace_preflight_failed` 持久事件与控制台告警，**纯人工事项不唤醒架构师**；人工修好后再由人工管理员凭证 `maesgate-agent workspace continue` 或控制台「继续」同事务复检放行。
3. **阻塞等待（唯一等待方式，严禁轮询）**：
   ```bash
   maesgate-agent task watch --group <GroupID> --once --since-seq <N> --reconnect-grace 300 --coalesce 10 --hub <hub-alias> --agent <agent-id>
   ```
   - 退出码：`0` 命中语义事件并输出一行含 `seq` 的 JSON（处理完用返回的 `seq` 作为新 `--since-seq` 续挂）；`125` 持续断连超宽限，保持现状稍后重挂；`1` 参数/鉴权错误。无业务事件不超时空唤醒。
   - 严禁使用 `schedule`、定时器或 `while`/`for` 循环轮询 `pending-actions`、`task-info`、`group-info`、`session-state`；`maesgate-agent task pending-actions` 仅用于首次接管、掉线恢复或怀疑漏事件时的一次性补收。
   - `--coalesce` 范围 `1..30` 秒；九类语义唤醒事件：`plan_batch_ready`、`wave_ready_for_review`、`architect_task_ready`、`stage_verifying_ready`、`stage_verify_escalated`、`wave_exception`、`wave_merge_escalated`、`executor_question`、`task_failed_escalated`。
4. **冷静等待与插话规则（硬红线）**：
   - 严禁向正常执行中的执行器询问进度（只读查 `task-info` / `group-info` / `session-state` / `diff`）。
   - **尊重慢模型的审慎思考时间**：能力稍弱或深度推理模型花较长时间通读代码、核对契约与思考方案属于正常现象。只要 `runtime_status == running` 且无明确错误，**严禁仅凭耗时过长（如读代码或推理超过 15–30 分钟）主观判定卡死，严禁使用 `send` 或 `send --interrupt` 催促执行器加速或打断其调研思考**，也严禁在宿主侧为 `watch` 设置短周期定时提醒制造人为焦虑。
   - 仅在已确认出现**严重方向偏离、越界风险或紧急止损需求**时，才使用 `maesgate-agent task send <TaskID> --message "<指令>"`；强制打断用 `--interrupt`（保持任务 `in_progress`，不转 `manual_hold`、无需审批弹窗）；终止用 `maesgate-agent task cancel`。

## 4. 双闸门与 Stage 三阶验收

- **Gate 1（Wave 级批量方案审批）**：执行器 `submit-plan` 经机械预检（路径真实性、敏感黑名单、符号链接逃逸、非空验证命令、同 Wave `proposed_files` 重叠预警）后，架构师读 `review-bundle`（硬字节/行数上限 + 指针）并 `maesgate-agent task approve-plan --batch <wave-id|task-id> --hub <hub-alias> --agent <agent-id> --reason "<放行依据>"`；驳回用 `reject-plan`。未拿到一次性 `approval_id` 前执行器严禁改代码。
- **执行与 Gate 2**：执行器 `claim` → `start-execution`（原子补 `info/exclude` + 建 `.worktrees/<gid>/<tid>`）→ `submit-verify`（本地与服务端双硬门禁 + 自动实跑批准命令 + 规范提交 + 推送 `refs/heads/maesgate/<gid>/task/<tid>`）→ Wave 全员过门禁后 Hub 先机械合并到 `refs/heads/maesgate/<gid>/wave/<sid>/<w>`（有真冲突由同台执行器以 `conflict_approval_id` 在 `.worktrees/<gid>/wave-<sid>-<w>` 解决并复测；连败 2 次进 `blocked_exception`）→ 架构师 1 轮 `maesgate-agent task approve-wave <sid> <w> --hub <hub-alias> --agent <agent-id>` 由 Hub CAS 推进 `group` 至唯一 `wave_commit`。
- **纯架构师 Wave**：`maesgate-agent task architect-begin <TaskID>` → 隔离 worktree 施工 → `maesgate-agent task architect-finish <TaskID> --summary "<摘要>"`（凭据/大文件硬检 + 推送 + Hub 内部 CAS 推进 `group`，不建 wave 暂存分支、不走自我审批）；`architect-abort --reassign executor` 后该 Wave 转为纯执行器 Wave 回 `staged` 并必走完整 Gate 1。
- **Stage 三阶全量验收（`verifying` 纯验收态，禁改代码/禁建任务）**：
  1. 第一阶：`maesgate-agent task run-stage-checks <stage-id> --hub <hub-alias> --agent <agent-id> [--dir <repo>]` 在干净 `.worktrees/<gid>/verify-<sid>`（断言 `HEAD == group HEAD`）执行 `stage_verify_commands` 与 0 Token 静态门禁（冲突标记、超大二进制、凭据、测试文件及测试运行器/构建测试配置基线哈希）。真实失败或超时自动归因 `suspected_tasks` → `verify_failed_fixing (auto_fixing)`，Hub 签发排除测试与测试配置的受限 `repair_approval_id` 自动派修（最多 2 轮；基础设施异常不计次）；越界回传 `scope_exceeded` 直接转 `architect_fixing` 并触发 `stage_verify_escalated`；自动修复推 `C_fix` 后须先在干净 `verify-<sid>` 检出断言 `HEAD == C_fix` 复测全绿再 CAS 快进 `group` 并锚定 `last_verified_group_sha`。
  2. 第二阶：强制只读 `helper_review` 对大组 `stage_base_sha..group` 全量 Diff 输出结构化报告（必带 `reviewed_commit_sha`、≤30 行结论与 `path:line` 指针），只出报告不越权打回。
  3. 第三阶：`stage_verifying_ready` 唤醒架构师 1 次，核对测试回执、自动修复明细、`diff --stat` 与语义验收报告后 `maesgate-agent task seal-stage <stage-id>`（CAS 硬校验 `reviewed_commit_sha == last_verified_group_sha == group HEAD`）→ Stage `done`；发现问题 `maesgate-agent task reject-stage <stage-id> --reason "<原因>"` → `architect_fixing`，架构师追加新修补 Wave 并 `start-stage` 启动。
- **Helper 分阶段路由**：建大组前（独立调研/排查）无全局或默认持久化路由，每次显式选定在线已授权执行器/模型/推理强度并传参；建大组后（组内辅助与 Stage 二阶全量语义验收）沿用大组默认执行器与模型，强制只读无 push 权限；Helper 输出只是未验证证据，终裁归架构师。
- **异常与人工闸门**：任务 `manual_hold: true` 严禁绕过；`escalated` / `blocked_exception` / 业务冲突立即停下交人工拍板，之后用 `maesgate-agent task resolve-escalation <wave-id|task-id> --action retry|takeover|skip` 执行。

## 5. 0 Token merged、架构师本地收口面板与终态清理

- **人工触发合并**：全部 Stage `done` 后 Group 进入 `ready_to_merge`；由人工在 Web 控制台点击「合并」，Hub 纯命令以 `base + group → merged` 0 Token 秒出 `refs/heads/maesgate/<gid>/merged`。**严禁架构师未经用户指令自行 `git merge`**；`group` 与 `merged` 仅允许 Hub 内部进程写入（服务端全 Ref 级 `pre-receive` 权限矩阵强制）。
- **架构师本地收口面板**（Group 进入 `merged` 后渲染）：
  1. 展示 `merged` 分支、Commit SHA、相对只读 `base` 的变更文件数与完整 Diff 入口；同一项目存在多个尚未落盘 `merged` 大组时醒目列出未收口列表并提示合并顺序；
  2. 经架构师 `maesgate-agent` 实时探针展示在线状态、当前分支、相对 `base_commit` 状态与工作区干净度（`info/exclude` 零系统假脏区）；
  3. 三种分场景复制命令：`maesgate-agent git apply-merged <gid> --mode merge`（命令执行时在本地现场二次复检干净度与当前分支，不满足硬拒绝并提示改用选项 2）、`maesgate-agent git apply-merged <gid> --mode fetch-only`（默认安全，仅拉取为独立本地分支 `maesgate-merged/<gid>`，不碰当前工作区）、`maesgate-agent git apply-merged <gid> --mode diff`（审查优先）。人工决定何时推真实远端 `origin`。
- **终态异步清理**：Group 进入 `merged` 或 `abandoned` 时，Hub 在同事务入队带签名清理作业并异步派发（大组终态永不等离线 ACK）；各节点 `maesgate-agent git cleanup-group <gid>` 验签归属后执行 `git worktree remove --force` + `git worktree prune` 并回传持久 ACK；离线节点下次 `maesgate-agent connect` 上线自动补清。`.worktrees/<gid>/` 全程保留至大组终态。
- **放弃**：`maesgate-agent task abandon-group <gid> --reason "<原因>"` 事务内冻结写入、吊销全部租约与未消费凭据，立即置 `abandoned` 并同事务入队清理。

## 6. 9 类机械操作（全部由 maesgate-agent / Hub 执行，严禁智能体手做）

整组/整阶段原子建包；建前经 `git rev-parse --git-path info/exclude` 原子幂等写 `.worktrees/` 与 `.worktrace/`；Gate 1 机械预检与 `proposed_files` 重叠预警；桥接开窗预 `claim` 注入；双端硬门禁 + 规范提交 + 交验前自动实跑测试；Wave 级批量聚合唤醒与审阅包硬上限；机械测试 + 0 Token 静态扫描 + 失败自动归因与受限自动派修；Wave 机械合并 + 确定性 `merged`；大组终态异步全端清理。

## 7. 故障分级介入与恢复

- **统一错误分类**：基础设施异常（节点离线/网络断连）不消耗任何重试次数，冷静等待重连；真实执行/代码失败（测试非 0、超时、越界、策略拒绝）计入对应上限。
- 上下文污染/模型异常：废弃旧会话并重开全新会话；网络或 Provider 不可用：组级梯度恢复器（1m → 5m → 10m → 15m → 30m → 60m）统一探测，失败与恢复均推送通知；额度不足或需人工决策：挂起等待用户指令。

## 8. 配套参考

- 权威规格：`docs/ARCHITECTURE.md`（§3、§5、§6.1.1、§6.1.2、§8、§9 Phase 4）。
- 本目录 `references/`：`verify-loop.md`（双闸门 + 三阶验收 + 收口）、`executor-selection.md`（在线选型）、`owner-isolation.md`（归属锁定与禁接盘）。
- 常驻编码与留痕由 `shared/standards/` 经 `scripts/sync-standards.sh` 分发为 `code-advice` 与 `worktrace`（MaesGate 托管任务仅用 `.worktrace/<executor>/evidence/` 暂存长日志与截图）。
