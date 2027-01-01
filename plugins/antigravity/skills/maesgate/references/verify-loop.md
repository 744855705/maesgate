---
name: verify-audit
description: >-
  Independently verify, audit, or reverse-lookup MaesGate 2.0 deliverables by
  Task ID, Group ID, Stage ID or Base Commit through the API and Managed Git:
  check task snapshots, effective base commit, approved scope and guardrail
  files for zero tampering, re-run acceptance and regression tests in the task
  worktree, inspect Git diffs and API delivery reports, and issue a clear PASS
  or REWORK verdict. Also covers the architect-side dual-gate + three-stage
  acceptance loop. Use whenever asked to verify, review, accept, or trace a
  task, stage, or group.
---

# Verify & Audit：独立终验、护栏审计与任务倒查

你当前扮演**独立验收裁判（Verifier）**。**绝不轻信执行器的自述报告**——所有结论必须基于你亲自执行的命令、真实 `git diff` 与代码审读。MaesGate 2.0 的 Task 规格、审批、交付报告与问题账本全部以 HTTP API / SQLite 为唯一真值，不要在业务仓库内读写共享任务文件。

## 1. 架构师托管闭环（双闸门 + Stage 三阶验收）

### 1.1 事件阻塞等待规范（硬性要求）

- 处理完一次事件后，必须用单条后台阻塞命令等待下一次语义事件：

  ```bash
  maesgate-agent task watch --group <GroupID> --once --since-seq <N> --reconnect-grace 300 --coalesce 10 --hub <hub-alias> --agent <agent-id>
  ```

- **严禁轮询**：严禁使用定时器或 `while`/`for` 循环轮询 `pending-actions`、`task-info`、`group-info`、`session-state`。
- `maesgate-agent task pending-actions --hub <hub-alias> --agent <agent-id>` 仅用于首次接管、掉线恢复或怀疑漏事件时的一次性补收，绝不能放进循环。
- 退出码与续挂规则：
  - `rc=0`：命中语义事件并在 stdout 输出一行含 `seq` 的 JSON（处理完成后使用返回的 `seq` 作为新 `--since-seq` 重新挂起下一次等待；首次等待可省略 `--since-seq`，默认 `0`）；
  - `rc=125`：持续断连超 `--reconnect-grace`，保持现状并稍后重挂（绝不回滚已完成改动）；
  - `rc=1`：参数、鉴权或协议错误，先排查后再重挂。
- `--coalesce` 范围 `1..30` 秒，聚合窗口内的语义决策事件。
- 九类语义唤醒事件：`plan_batch_ready`、`wave_ready_for_review`、`architect_task_ready`、`stage_verifying_ready`、`stage_verify_escalated`、`wave_exception`、`wave_merge_escalated`、`executor_question`、`task_failed_escalated`；仅人工修工作区的 `workspace_preflight_failed` 只记持久事件/告警与 `pending-actions` 快照，不唤醒架构师。

### 1.2 事件处置

1. **`plan_batch_ready`（Gate 1：Wave 级批量方案审批）**
   - 先 `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 读取 `task_md`、`latest_plan` 的 `files`/`commands`/`summary`/`rollback`、`owner_architect`、`wave_executor` 与 `effective_base_commit`；必要时读 `maesgate-agent task review-bundle <tid|wave> --hub <hub-alias> --agent <agent-id>`（硬字节上限 + 指针优先）。
   - 核查 `proposed_files` 是否落在任务允许范围、是否命中敏感黑名单（`.git/**`、`.env*`、`*.key`、`*.pem`、`.worktrees`、`.worktrace` 与符号链接逃逸）、非 `docs_only` 是否带非空验证命令、同 Wave 任务是否有 `proposed_files` 重叠预警。
   - 合规 → `maesgate-agent task approve-plan --batch <wave-id|task-id> --hub <hub-alias> --agent <agent-id> --reason "<放行依据>"`；偏题/超范围/漏护栏 → `maesgate-agent task reject-plan`。
   - 执行器在审批前修订重交（`plan_rev` 自增、不计打回）；以最新 `latest_plan` 为准。
2. **`wave_ready_for_review`（Gate 2：1 轮 `approve-wave`）**
   - 执行器 `submit-verify` 已本地与服务端双硬检 `approved_scope`、敏感黑名单、>5MiB 大二进制、冲突标记、凭据、自动实跑批准测试命令、规范提交与 trailer，并推送 `refs/heads/maesgate/<gid>/task/<tid>`；Hub 已先机械合并到 Wave 暂存分支 `refs/heads/maesgate/<gid>/wave/<sid>/<w>`（有真冲突则同台执行器以 `conflict_approval_id` 在 `.worktrees/<gid>/wave-<sid>-<w>` 解决并复测；连败 2 次进 `blocked_exception` 触发 `wave_merge_escalated`）。
   - 核查 Wave 审阅包与 diff 后，1 轮 `maesgate-agent task approve-wave <sid> <w> --hub <hub-alias> --agent <agent-id>` 由 Hub CAS 推进 `group` 至唯一 `wave_commit`；发现单任务缺陷用 `request-rework <tid>`（范围不变原子重签 `approval_id`，扩范围重走 Gate 1；默认连续返工上限 3 次可配，超限转 `escalated`）。
3. **`architect_task_ready`（纯架构师 Wave）**
   - 固定 1 个 `assignee_role=architect` 任务：`maesgate-agent task architect-begin <TaskID> --hub <hub-alias> --agent <agent-id> --session <session_id>` → 在分配的隔离 worktree 完成 → `maesgate-agent task architect-finish <TaskID> --summary "<摘要>"`（凭据/大文件硬检 + 推送 + Hub 内部 CAS 推进 `group`，不建 wave 暂存分支、不走自我审批）。
   - 若需改派执行器：`maesgate-agent task architect-abort <TaskID> --reassign executor`，该 Wave 转为纯执行器 Wave 回 `staged` 并必走完整 Gate 1。
4. **`stage_verifying_ready`（Stage 三阶验收第三阶：架构师精验与封口）**
   - 第一阶 `maesgate-agent task run-stage-checks <stage-id> --hub <hub-alias> --agent <agent-id> [--dir <repo>]` 已在干净 `.worktrees/<gid>/verify-<sid>`（断言 `HEAD == group HEAD`）跑全量 `stage_verify_commands` + 0 Token 静态门禁；真实失败自动归因 `suspected_tasks` 并转 `verify_failed_fixing (auto_fixing)`，Hub 签发排除测试文件与测试运行器/构建测试配置的受限 `repair_approval_id` 自动派修（最多 2 轮，基础设施异常不计次）；越界回传 `scope_exceeded` 直接转 `architect_fixing` 并触发 `stage_verify_escalated`。
   - 第二阶强制只读 `helper_review` 对大组 `stage_base_sha..group` 全量 Diff 输出结构化报告（必带 `reviewed_commit_sha`、≤30 行结论与 `path:line` 指针）；只出报告交第三阶裁决，不越权直接打回 Stage。
   - 第三阶收到 `stage_verifying_ready` 后，复核测试回执、自动修复明细、`diff --stat` 与语义验收报告：
     - 通过 → `maesgate-agent task seal-stage <stage-id> --hub <hub-alias> --agent <agent-id>`（CAS 硬校验 `reviewed_commit_sha == last_verified_group_sha == group HEAD`）→ Stage `done`；
     - 发现问题 → `maesgate-agent task reject-stage <stage-id> --reason "<原因>"` → 进入 `verify_failed_fixing (architect_fixing)`，由架构师追加新修补 Wave（不改历史 Wave、不重算 `stage_base_sha`）并 `maesgate-agent task start-stage <stage-id>` 后重进验收。
5. **`executor_question`**
   - `maesgate-agent task questions <TaskID> --hub <hub-alias> --agent <agent-id>` 读取问题；常规技术问题直接 MCP `answer_question`（或 HTTP `POST /api/v1/tasks/{id}/questions/{qid}/answer`，CLI `maesgate-agent task answer`）；仅真正业务冲突交人工。
6. **`wave_exception` / `wave_merge_escalated` / `task_failed_escalated`**
   - 立即停下自动放行，向人工列明 Task/Wave、触发原因、证据与可选处置；人工拍板后 `maesgate-agent task resolve-escalation <wave-id|task-id> --action retry|takeover|skip --hub <hub-alias> --agent <agent-id> --reason "<原因>"`。
7. **`send --interrupt` 与急停**：仅严重方向偏离或紧急止损时 `maesgate-agent task send <TaskID> --hub <hub-alias> --agent <agent-id> --message "<指令>"`；强制打断用 `--interrupt`（保持 `in_progress`，不转 `manual_hold`、无需审批弹窗）；终止用 `maesgate-agent task cancel <TaskID> --reason "<原因>"`。严禁向正常执行中的执行器询问进度。
8. **`manual_hold` 人工闸门**：任务 `manual_hold: true` 时严禁绕过，等人类在 Web 控制台放行后再推进。
9. **工作区缺失**：`blocked_workspace` 是纯人工事项——由人工在执行器主机修好工作区后在 Web 控制台点击「继续」（或 `maesgate-agent workspace continue`，仅人工管理员凭证，执行器 Token 与桥接严禁调用）；Hub 复检通过后同事务解锁。`workspace init` 仅本机人工 bootstrap。

### 1.3 `pending_actions` 一次性补收（严禁轮询）

MCP 工具 `pending_actions`（或 `maesgate-agent task pending-actions`）仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，返回 `{"ok":true,"architect_id":"...","actions":[...]}`，按 `action` 逐条处理后立即回到单条后台 `task watch` 阻塞等待，严禁循环调用。

### 1.4 双端实时状态与恢复
- 架构师状态：`connected_watching` / `active` / `offline`；执行器状态：`running` / `waiting_gate` / `succeeded` / `failed` / `stalled` / `offline`。
- 掉线/异常时控制台提供「复制架构师/执行器恢复提示词」（确定性模板读取持久 `group_seq`，0 Token）、「推它一下 / 故障重试」、「触发继续」与 `reassign-executor`（整 Wave 换机并支持更新验收机 `default_executor`）；执行器每步成功/失败均上报回执。

## 2. 多架构师隔离与多执行器

- **归属锁定，严禁接盘**：`owner_architect` 建组后永久锁定；跨架构师访问返回 `403 architect_mismatch` 立即停止并告知用户，绝不伪造身份或转交。
- **在线选型**：用户未指定时必须通过 `maesgate-agent task executors --online --hub <hub-alias> --agent <agent-id>`（或 HTTP `GET /api/v1/executors`）读取在线已授权执行器及其模型与推理强度，按「执行器 → 模型 → 推理强度」三步请用户选定；列表为空时如实告知并让用户选择「暂存等待」或「稍后重试」，不得猜名字填充。
- **派发前确认在线**：`blocked` 任务解锁或动态 `add-task` 后再显式解锁/派发，避免无人接单空转。

## 3. 最终工作流规则

- **首次启动由用户触发**：Group 在 API 中注册为 `staged` 后由用户启动；此后按事件驱动推进。
- **动态 `effective_base_commit` 优先**：后置任务以 API 实时下发的基线为准。
- **单任务组单分支，合并仅由人工操作**：子任务完成 `submit-verify` 后由 Hub 机械合并并交架构师 1 轮 `approve-wave`；全部 Stage `done` 后 Group 进入 `ready_to_merge`，由人工在 Web 控制台点击「合并」由 Hub 纯命令以 0 Token 产出 `merged`；架构师严禁自动合并或自行 `git merge`。
- **终验直修边界**：若为衔接所需低风险小微调，不在终验环节私改代码；应步骤化走返工/修补 Wave 与三阶验收，或由纯架构师 Wave 显式留痕，确保 `reviewed_commit_sha == last_verified_group_sha == group HEAD`。

## 4. Helper 辅助与整组统一回归（按分阶段路由）

Helper 经 MaesGate Core（唯一 Broker）路由，留痕集中落盘服务端 `~/.maesgate/helper/runs/<run_id>/`，主模型只收到紧凑结论。工具为 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage`（CLI `maesgate-agent helper inspect|review|test|triage`），强制只读或只测、无 push 权限。

- **建大组前（独立调研/排查）**：**无全局或默认持久化路由**；每次调用前必须查询在线且 `capabilities.helper == true` 的执行器，并请用户显式选定执行器、模型与推理强度后再传参发起。
- **建大组后（组内辅助与 Stage 二阶全量语义验收）**：直接沿用大组创建时选定的默认执行器与模型配置（无需再选型）。
- 用途按需：`pending_approval` 用 `helper_review`/`helper_inspect`；`executor_question` 用 `helper_inspect`/`helper_review`；`session_stalled` 用 `helper_triage`/`helper_inspect`；Stage 二阶验收强制 `helper_review`；整组收尾可用 `helper_test` 统一回归并核查 `workspace_mutated == false` 与退出码。
- **边界**：需求拆解、撰写规格/验收脚本、最终审批与终验裁决禁止外包；护栏 diff、`git status` 等确定性命令优先主模型直接执行。Helper 输出一律只是**未验证证据**。

## 5. 支持入口（验收与倒查通用）

- 用户可直接给 **Task ID**、**Group ID**、**Stage ID** 或 **Base Commit**；
- 第一步用 `maesgate-agent task task-info <TaskID>` / `maesgate-agent task group-info <GroupID> --detail` 解析四层结构与 `effective_base_commit`；`maesgate-agent task diff <gid|sid|tid>` 查看 Managed Git 差异。
- 若仅询问**倒查记录**，结合 API 快照与 Managed Git 任务/组分支的 `git log` / `git diff <Base Commit>` 给出溯源摘要，无需无故重跑测试。

## 6. 独立终验执行步骤（按需独立复跑）

1. **基线、护栏与边界完整性核查**：
   - `git status --porcelain`、`git log` 确认无越界改动；`git diff -- <护栏文件>` 有任何非空 diff 直接判 **BLOCKER**；
   - 核查是否违反依赖约束（改 `package.json`/`go.mod` 等）与受跟踪 `.gitignore`（必须零变动）、真实远端 `origin`（必须零触碰）。
2. **独立复跑验收与回归**：按 Stage `stage_verify_commands` 与任务批准命令亲自运行；并发/异步测试连续复跑 2–3 次验证零抖动；可 `maesgate-agent task run-stage-checks <stage-id>`（重置干净 `verify-<sid>` 到 `group HEAD`）或在对应 worktree 运行。
3. **核心代码与反糊弄审读**：逐文件读新增与修改及 `git diff`，核对契约一致性、吞异常、硬编码特判、注释/弱化断言、虚假通过；检查并发锁序/事务边界、资源关闭、错误处理与可读性。
4. **交叉核对**：读取 `maesgate-agent task report <TaskID>` 与 `task issues <TaskID>`，核对 `Group ID` / `Task ID` / `effective_base_commit` 与 API 和规格一致，比对宣称的改动与磁盘事实。
5. **输出裁决**：通过则按事件类型执行对应命令（`approve-plan` / `approve-wave` / `seal-stage`）并经 API 落终态；不通过则 `task send` 发定向修正说明 + `request-rework`（或 `reject-stage`）记录原因；需要人工裁决时交人工。
6. 向用户输出简明报告：任务标识（Group/Task/Stage/Base Commit）、裁决结论、核验表（基线护栏 / 回归复跑 / 代码质量 / 编号与卫生），以及后续合并收口指引（左大组进入 `ready_to_merge` 后由人工在控制台「合并」）。
