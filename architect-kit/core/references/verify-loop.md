# 双闸门托管闭环（核心参考）

> 本文件属于 `architect-kit/core` 的唯一核心协议；客户端适配器只决定事件循环模式，不改变事件处置规则。

## 1. 事件阻塞等待（硬性规范）

1. 启动任务组、派发波次或处理完一次事件后，必须用单条后台阻塞命令等待下一次事件：

   ```bash
   maesgate-agent task watch --group <GroupID> --once --since-seq <N> --timeout 3600 --hub <hub-alias> --agent <architect-id>
   ```

2. **严禁使用 `schedule`、定时器或 `while`/`for` 循环轮询** `pending_actions`、`task-info`、`list_groups`、`get_session_state` 等状态接口。
3. `pending_actions` 仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，绝不能放进循环。
4. 退出码与续挂规则：
   - `rc=0`：命中目标事件（`plan_submitted` / `verify_submitted` / `executor_question` / `session_stalled` / `task_escalated` / `group_pending_merge` / `group_done`）并向 stdout 输出一行含 `seq` 的 JSON；处理完成后使用返回的 `seq` 作为新 `--since-seq` 重新挂起下一次等待。首次等待可省略 `--since-seq`（默认 `0`，会先补收历史未闭环事件）。
   - `rc=124`：超时内无目标事件，保持现状并按同一 `--since-seq` 续挂。
   - `rc=125`：服务端不可达，保持现状并稍后重挂，绝不回滚已完成改动。
   - `rc=1`：参数、鉴权或协议错误。

## 2. 事件处置

1. **`pending_approval`（第一道闸门：计划审批）**
   - `maesgate task-info <TaskID> --role architect` 读取 `latest_plan` 的完整 `files` / `commands` / `summary` / `rollback`，并核对 `owner_architect` 与 `target_executor`；
   - 对照任务 `TASK.md` 的允许范围、禁改清单、契约与验收命令；合规 → `maesgate approve-plan <TaskID> --reason "<放行依据>" --architect <architect_id>`；偏题、超范围或漏护栏 → `maesgate reject-plan <TaskID> --reason "<打回原因>"`；
   - 执行器在审批前可修订重交（`plan_rev` 自增、不计打回）；以最新 `latest_plan` 为准。
2. **`pending_verify`（第二道闸门：独立终验）**
   - 读 `delivery_report.md`（或 `maesgate report <TaskID>`），核对 `Group ID` / `Task ID` / 链式 `Effective Base Commit` / `Merge Commit`；
   - 直接在隔离 `worktree_path` 复跑裁判脚本、回归测试与护栏 diff；不得轻信执行器自述；
   - 发现未处理问题（含非阻塞建议）用 `maesgate issue add <TaskID> --severity <blocker|suggestion|deferred> --location <位置> --summary "<问题>"` 登记；
   - 低风险边界微调可在 `worktree_path` 当场修好并复验；需要返工则写 `PATCH.md` 后 `maesgate request-rework <TaskID> --patch <PATCH.md> --reason "<原因>"`；
   - 通过 → `maesgate approve-delivery <TaskID> --summary "<终验摘要>"`（服务端在 Managed Git 裸仓静默把子任务提交并入任务组唯一分支 `refs/heads/maesgate/<group>/base`、清理临时任务分支，置任务 `done` 并解锁下游，绝不拉起合并会话）。
3. **`executor_question`**：`maesgate questions <TaskID> --role architect` → 常规技术问题直接 `maesgate answer <TaskID> <Q-xx> --answer "..."`；仅规格冲突/业务未决才升级人工。
4. **`session_stalled`**：`maesgate session-state <TaskID> --role executor` 看 `runtime_status` / `last_assistant_excerpt` / `last_error`，自主选择：
   - 普通插话：`maesgate send <TaskID> --message "<指令>"`；
   - 强制打断再发：`maesgate send <TaskID> --message "<新指令>" --interrupt`；
   - 纯急停：`maesgate interrupt <TaskID> --reason "<原因>"`；
   - 终止任务：`maesgate cancel <TaskID> --reason "<原因>"`（彻底放弃时才用）。
5. **`escalated`**：打回/返工超过上限或需求冲突 → 立即停止自动放行，列明 `TaskID`、原因、证据与选项交人工拍板。
6. **`task_manual_gate_waiting` / `task_manual_released`**：`manual_hold: true` 时绝不绕过人工闸门；收到 `task_manual_released` 后按波次纪律 `maesgate dispatch <GroupID> --task <TaskID>`。
7. **`task_unlocked` / 波次推进**：确认上游已合入集成枝且基线干净后，`maesgate dispatch <GroupID>` 推送下一波；追加波次用 `maesgate add-task <GroupID> --file <task.json>`（只落库，不自动开窗）。

## 3. `pending_actions` 一次性补收（严禁轮询）

MCP 工具 `pending_actions`（仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，绝不能放入 `schedule`、定时器或 `while`/`for` 循环）返回 `{"ok":true,"architect_id":"...","actions":[...]}`，按 `action` 逐条处理：

| `action` | `kind` | 处置 |
|---|---|---|
| `approve_plan` | `pending_approval` | 读取 `task-info` 审批计划 |
| `approve_delivery` | `pending_verify` | 独立终验后放行或返工 |
| `answer_question` | `executor_question` | 按 `question_ids` 答复 |
| `nudge_or_interrupt` | `stalled_emitted` | 查 `session-state` 后插话/强停 |
| `resolve_escalation` | `escalated` | 人工拍板后重试或取消 |
| `release_manual_hold` | `manual_hold` | 等人类放行，不自动处理 |

- 补收并处理完当前未闭环待办后，立即回到单条后台 `maesgate-agent task watch` 阻塞等待，严禁循环调用 `pending_actions`。

## 4. 工作流纪律

- **单任务组单分支，合并仅由人工操作**：子任务终验通过后由服务端在 Managed Git 裸仓静默并入任务组唯一分支 `refs/heads/maesgate/<group>/base` 并清理临时任务分支（无自动合并会话）；整组终验通过后任务组进入 `pending_merge`，仅在无子任务组时由用户在 Web 控制台点击「合并任务组」并显式指定目标分支（任意开发分支或派生分支）发起合并，合入完成后删除本地临时任务组分支（仅在 Managed Git 保留），严禁自动合并或架构师擅自在本地 `git merge`。
- **动态 `Effective Base Commit` 优先**：后置任务以任务实时下发的基线为准。
- **绝不自动回滚/绝不改判状态**；`done` 只能由 `approve-delivery` 触发。

## 5. Helper 辅助与整组统一回归（按需调用）

Helper 经 MaesGate Core（唯一 Broker）路由到执行器侧独立配置的三元组，只读或只测不改，全量留痕落盘 `<repo>/.tasks/_helper/runs/<run_id>/`，主模型只收到紧凑结论。调用 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage` 返回 `helper_not_configured` 时，先按三步独立问题框请用户选定执行器（仅在线且 `capabilities.helper == true`）→ 模型 → 推理强度，再 `helper_configure` 写入路由；严禁静默选默认或混用正式任务三元组。

- **`pending_approval`**：长计划/大范围改动可用 `helper_review` 初筛、`helper_inspect` 核查影响面与代码事实；审批裁决由主模型对照 `TASK.md` 与 `latest_plan` 亲自完成。
- **`executor_question`**：可用 `helper_inspect` 查证代码事实/Git 历史/第三方源码，用 `helper_review` 核对跨端一致性；答复前主模型必须复核，禁止把 Helper 推测当事实。
- **`session_stalled`**：长日志与卡死根因可用 `helper_triage`（必要时允许复现）定位、`helper_inspect` 查现状；插话/强停仍由主模型依据 `session-state` 决定。
- **`pending_verify`**：大 diff/跨端一致性用 `helper_review` 辅助、回归失败用 `helper_triage` 分析日志、也可用 `helper_test` 只测不改地复跑回归；但不得以 Helper 自述替代架构师亲自复跑与审读。
- **整组收尾**：全部子任务合入开发集成枝后、向用户汇报交付前，对涉及功能联动或非平凡改动的任务组调用 `helper_test` 针对整组 `DESIGN.md` / `MANIFEST.md` 跑统一回归与需求级集成测试，核查 `workspace_mutated == false` 与测试退出码后再交付；失败先定位修复并复跑。
- **边界**：需求拆解、撰写 `DESIGN.md` / `TASK.md` / 验收裁判脚本、最终审批与终验裁决禁止外包；护栏 diff、`git status` 等确定性命令优先直接执行。Helper 输出仅作**未验证证据**，最终裁决与独立复验归架构师主模型。
