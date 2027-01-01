# 双闸门 + 三阶验收托管闭环（核心参考）

> 本文件属于 `architect-kit/core` 的唯一核心协议；客户端适配器只决定事件循环模式，不改变事件处置规则。权威源 `docs/ARCHITECTURE.md` §5、§6。

## 1. 事件阻塞等待（硬性规范）

1. 处理完一次事件后，必须用单条后台阻塞命令等待下一次语义事件：

   ```bash
   maesgate-agent task watch --group <GroupID> --once --since-seq <N> --reconnect-grace 300 --coalesce 10 --hub <hub-alias> --agent <agent-id>
   ```

2. **严禁使用 `schedule`、定时器或 `while`/`for` 循环轮询** `pending-actions`、`task-info`、`group-info`、`session-state` 等状态接口。
3. `maesgate-agent task pending-actions` 仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，绝不能放进循环。
4. 退出码与续挂规则：
   - `rc=0`：命中九类语义唤醒事件之一（`plan_batch_ready` / `wave_ready_for_review` / `architect_task_ready` / `stage_verifying_ready` / `stage_verify_escalated` / `wave_exception` / `wave_merge_escalated` / `executor_question` / `task_failed_escalated`）并向 stdout 输出一行含 `seq` 的 JSON；处理完成后使用返回的 `seq` 作为新 `--since-seq` 重新挂起下一次等待。首次等待可省略 `--since-seq`（默认 `0`，会先补收历史未闭环事件）。
   - `rc=125`：持续断连超 `--reconnect-grace`（默认 300s），保持现状并稍后重挂，绝不回滚已完成改动。
   - `rc=1`：参数、鉴权或协议错误。
   - `--coalesce` 范围 `1..30` 秒，聚合语义决策事件；`workspace_preflight_failed` 仅记持久事件与控制台告警，**不唤醒架构师**。

## 2. 事件处置

1. **`plan_batch_ready`（Gate 1：Wave 级批量方案审批）**
   - `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 读取 `task_md`、`latest_plan` 的 `files`/`commands`/`summary`/`rollback`、`owner_architect`、`wave_executor` 与 `effective_base_commit`；用 `maesgate-agent task review-bundle <tid|wave> --hub <hub-alias> --agent <agent-id>` 读取硬字节上限、截尾日志与 `path:line` 指针的审阅包。
   - 核查 `proposed_files` 落在允许范围、敏感黑名单（`.git/**`、`.env*`、`*.key`、`*.pem`、`.worktrees`、`.worktrace`、符号链接逃逸）、非 `docs_only` 是否带非空验证命令、同 Wave 是否有 `proposed_files` 重叠预警。
   - 合规 → `maesgate-agent task approve-plan --batch <wave-id|task-id> --hub <hub-alias> --agent <agent-id> --reason "<放行依据>"`；偏题、超范围或漏护栏 → `reject-plan`。
   - 执行器在审批前修订重交（`plan_rev` 自增、不计打回）；以最新 `latest_plan` 为准。
2. **`wave_ready_for_review`（Gate 2：1 轮 `approve-wave`）**
   - 执行器 `submit-verify` 已本地与服务端双硬门禁（`approved_scope`、敏感黑名单、>5MiB、冲突标记、凭据、自动实跑批准命令、规范提交与 trailer，推送 `refs/heads/maesgate/<gid>/task/<tid>`）；Hub 先机械合并到 Wave 暂存分支，有真冲突由同台执行器以 `conflict_approval_id` 在 `.worktrees/<gid>/wave-<sid>-<w>` 解决并复测（连败 2 次进 `blocked_exception` 触发 `wave_merge_escalated`）。
   - 核查后 1 轮 `maesgate-agent task approve-wave <sid> <w> --hub <hub-alias> --agent <agent-id>` 由 Hub CAS 推进 `group` 至唯一 `wave_commit`；发现的单任务缺陷用 `request-rework <tid>`（范围不变原子重签 `approval_id`，扩范围重走 Gate 1；默认连续返工上限 3 次可配，超限转 `escalated`）。
3. **`architect_task_ready`（纯架构师 Wave，固定 1 个任务）**
   - `maesgate-agent task architect-begin <TaskID> --hub <hub-alias> --agent <agent-id> --session <session_id>` → 在分配的隔离 worktree 施工 → `maesgate-agent task architect-finish <TaskID> --summary "<摘要>"`（凭据/大文件硬检 + 推送 + Hub 内部 CAS 推进 `group`，不建 wave 暂存分支、不走自我 `approve-wave`）。
   - 若改派执行器：`maesgate-agent task architect-abort <TaskID> --reassign executor`，该 Wave 转为纯执行器 Wave 回 `staged` 并必走完整 Gate 1。
4. **`stage_verifying_ready`（Stage 三阶验收第三阶：架构师精细终验与封口）**
   - 第一阶已由 `maesgate-agent task run-stage-checks <stage-id>` 在干净 `.worktrees/<gid>/verify-<sid>`（断言 `HEAD == group HEAD`）执行全量 `stage_verify_commands` + 0 Token 静态门禁；真实失败自动归因 `suspected_tasks` 并转 `verify_failed_fixing (auto_fixing)`，Hub 签发排除 `*_test.*`、`test/**` 与 `Makefile`/`package.json` 等测试运行器/构建测试配置的受限 `repair_approval_id` 自动派修（最多 2 轮，基础设施异常不计次）；越界回传 `scope_exceeded` 直接转 `architect_fixing` 并触发 `stage_verify_escalated`。
   - 第二阶强制只读 `helper_review`（复用大组选定模型，无写工具无 push）对 `stage_base_sha..group` 全量 Diff 输出结构化报告（必带 `reviewed_commit_sha` + ≤30 行结论 + `path:line` 指针），只出报告交第三阶裁决。
   - 第三阶：核对测试回执、自动修复明细、`diff --stat` 与语义验收报告；通过 → `maesgate-agent task seal-stage <stage-id> --hub <hub-alias> --agent <agent-id>`（CAS 硬校验 `reviewed_commit_sha == last_verified_group_sha == group HEAD`）→ Stage `done`；发现问题 → `maesgate-agent task reject-stage <stage-id> --reason "<原因>"` → `architect_fixing`，架构师追加新修补 Wave（不改历史 Wave、不重算 `stage_base_sha`）并 `maesgate-agent task start-stage <stage-id>` 后重进验收。
5. **`executor_question`**：`maesgate-agent task questions <TaskID>` → 常规技术问题直接 MCP `answer_question`（或 HTTP `POST /api/v1/tasks/{id}/questions/{qid}/answer`，CLI `maesgate-agent task answer`）；仅真正未决的业务取舍才升级人工。
6. **`wave_exception` / `wave_merge_escalated` / `task_failed_escalated`**：`blocked_exception` 退出矩阵经 `maesgate-agent task resolve-escalation <wave-id|task-id> --action retry|takeover|skip --hub <hub-alias> --agent <agent-id> --reason "<原因>"` 执行：
   - `wave_merge_escalated`：`retry` 重置冲突次数并重签 `conflict_approval_id` 回 `conflict_resolving`；`takeover` 转为架构师接管新单任务纯架构师 Wave；
   - `task_escalated/cancelled`：`retry` 目标任务回 `ready`/`rework` 且 Wave 回 `active`；`takeover` 取消故障任务并插入后续单任务纯架构师 Wave；`skip` 取消故障任务并以 `wave_base` 顺序重合其余未取消任务的 `verified_task_head_sha`。
   任何 `escalated` 或业务冲突都必须先交人工拍板，严禁自动放行或继续打回。
7. **`send` / `send --interrupt` / `cancel`**：仅严重方向偏离或紧急止损时 `maesgate-agent task send <TaskID> --hub <hub-alias> --agent <agent-id> --message "<指令>"`；强制打断用 `--interrupt`（立刻中止当前回合并投递，**任务保持 `in_progress`，绝不转为 `manual_hold`、无需审批弹窗**）；终止用 `maesgate-agent task cancel <TaskID> --reason "<原因>"`（彻底放弃时才用）。
8. **`manual_hold` 人工闸门**：任务 `manual_hold: true` 时严禁绕过，等人类在 Web 控制台放行后再推进。`blocked_workspace` 同属纯人工事项：人工在执行器主机修好工作区后在控制台「继续」或 `maesgate-agent workspace continue`（仅人工管理员凭证，执行器 Token 与桥接严禁调用）。
9. **双端状态与任务 unlock**：架构师 `connected_watching` / `active` / `offline`、执行器 `running` / `waiting_gate` / `succeeded` / `failed` / `stalled` / `offline`；掉线/异常时控制台提供「复制恢复提示词」（读持久 `group_seq`，0 Token）、「推它一下 / 故障重试」、「触发继续」与 `reassign-executor` 整 Wave 换机。

## 3. `pending_actions` 一次性补收（严禁轮询）

MCP 工具 `pending_actions`（或 `maesgate-agent task pending-actions`）仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，返回 `{"ok":true,"architect_id":"...","actions":[...]}`，按 `action` 逐条处理后立即回到单条后台 `task watch` 阻塞等待，严禁循环调用。

## 4. 工作流纪律

- **单任务组单分支，合并仅由人工操作**：子任务终验通过后由 Hub 机械合并 + 1 轮 `approve-wave` 推进 `group`；全部 Stage `done` 后 Group 进入 `ready_to_merge`，由人工在 Web 控制台点击「合并」由 Hub 以 0 Token 纯命令产出 `merged`，并异步派发全端清理；严禁自动合并或架构师擅自在本地 `git merge`。
- **动态 `effective_base_commit` 优先**；终态（`done`/`merged`/`abandoned`）不可逆。
- **绝不自动回滚/绝不改判状态**；`seal-stage` 前必核 `reviewed_commit_sha == last_verified_group_sha == group HEAD`。

## 5. Helper 辅助与整组统一回归（分阶段路由）

Helper 经 MaesGate Core（唯一 Broker）路由，留痕集中落盘服务端 `~/.maesgate/helper/runs/<run_id>/`，主模型只收到紧凑结论；工具为 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage`（CLI `maesgate-agent helper inspect|review|test|triage`），强制只读或只测、无 push 权限。

- **建大组前（独立调研/排查）**：**无全局或默认持久化路由**；每次调用前必须查询在线且 `capabilities.helper == true` 的执行器，并请用户显式选定执行器、模型与推理强度后再传参发起。
- **建大组后（组内辅助与 Stage 二阶全量语义验收）**：直接沿用大组创建时选定的默认执行器与模型配置。
- 用途按需：`pending_approval` 用 `helper_review`/`helper_inspect`；`executor_question` 用 `helper_inspect`/`helper_review`；`session_stalled` 用 `helper_triage`/`helper_inspect`；Stage 二阶验收强制 `helper_review`；整组收尾可用 `helper_test` 跑统一回归并核查 `workspace_mutated == false` 与退出码。
- **边界**：需求拆解、撰写规格与验收脚本、最终审批与终验裁决禁止外包；护栏 diff、`git status` 等确定性命令优先主模型直接执行。Helper 输出仅作**未验证证据**，最终裁决归架构师主模型。
