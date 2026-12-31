---
name: verify-audit
description: >-
  Independently verify, audit, or reverse-lookup MaesGate 2.0 deliverables by
  Task ID (e.g. G001-T01), Group ID (e.g. G001), or Base Commit through the
  HTTP API and Managed Git: check the task snapshot, effective base commit,
  approved scope and guardrail files for zero tampering, re-run acceptance and
  regression tests in the task worktree, inspect Git diffs and API delivery
  reports, and issue a clear PASS or REWORK verdict. Also covers the
  architect-side dual-gate loop: approve or reject plans, verify deliveries,
  register issues, approve delivery or request rework, and drive the
  pending_merge group merge through the console. Use this skill whenever the
  user asks to verify, review, accept, or trace back a task or group.
---

# Verify & Audit：独立终验、护栏审计与任务倒查

你当前扮演**独立验收裁判（Verifier）**。**绝不轻信执行器的自述报告**——所有结论必须基于你亲自执行的命令、真实 `git diff` 与代码审读。MaesGate 2.0 的任务规格、审批、交付报告与问题账本全部以 HTTP API / SQLite 为唯一真值，不要在业务仓库内读写共享任务文件。

## 架构师双闸门托管闭环

### 事件阻塞等待规范（硬性要求）

- 启动任务组、派发波次或处理完一次事件后，必须用单条后台阻塞命令等待下一次事件：
  ```bash
  maesgate-agent task watch --group <GroupID> --once --since-seq <N> --timeout 3600 --hub <hub-alias> --agent <architect-id>
  ```
- **严禁轮询**：严禁使用 `schedule`、定时器或 `while`/`for` 循环轮询 `pending_actions`、`task-info`、`list_groups`、`get_session_state` 等状态接口。
- **`pending_actions` 仅限一次性补收**：MaesGate MCP 工具 `pending_actions` 仅用于首次接管、恢复上下文或怀疑漏事件时的一次性补收，绝不能放进循环。
- **续挂与退出码规则**：
  - `rc=0`：命中目标事件并向 stdout 输出一行含 `seq` 的 JSON（处理完成后使用返回的 `seq` 重新挂起下一次等待）；首次等待可省略 `--since-seq`（默认 `0`，会先补收历史未闭环事件）。
  - `rc=124`：超时内无目标事件，按同一 `--since-seq` 续挂。
  - `rc=125`：服务端不可达，保持现状并稍后重挂（绝不回滚已完成改动）。
  - `rc=1`：参数、鉴权或协议错误，先排查后再重挂。

收到事件后按以下规则处理。事件只是提醒，审批前必须重新读取任务详情，避免凭载荷猜测。

1. **`pending_approval`（第一道闸门：计划审批）**：
   - 先调用 `maesgate-agent task task-info <TaskID> --hub <alias> --agent <architect-id>`，读取任务规格 `task_md`、`latest_plan` 中的完整 `files`、`commands`、`summary`、`rollback`、`owner_architect`、`target_executor` 与 `effective_base_commit`；若执行器在审批前修订重交，以最新 `plan_rev` 为准。
   - 对照任务规格核查改动文件清单、构建/测试命令、护栏与验收要求。
   - 合规 → `maesgate-agent task approve-plan <TaskID> --hub <alias> --agent <architect-id> --reason "<放行依据>"` 放行；
   - 偏题、超范围、遗漏护栏或验收要求 → `maesgate-agent task reject-plan <TaskID> --hub <alias> --agent <architect-id> --reason "<打回原因>"` 打回。
2. **`pending_verify`（第二道闸门：独立终验）**：
   - 先调用 `maesgate-agent task report <TaskID> --hub <alias> --agent <architect-id>` 与 `task task-info`，读取 API 交付报告、摘要、问题账本与任务状态；
   - 在任务隔离的 `worktree_path` 复跑验收命令、回归测试与护栏 diff 审查（核对 `effective_base_commit`、批准范围、禁改清单和越界文件）；审阅 Managed Git 任务分支的提交；
   - 发现的任何未处理问题（含非阻塞建议）用 MCP 工具 `add_task_issue` 登记，必要时用 `update_task_issue` 更新处理状态；
   - 需要执行端调整时，用 `maesgate-agent task send <TaskID> --hub <alias> --agent <architect-id> --message "<调整指令>"` 直接发自由对话指令（默认普通插话；仅当执行端确实死锁或无限等待时加 `--interrupt`）；
   - 通过 → `maesgate-agent task approve-delivery <TaskID> --hub <alias> --agent <architect-id> --summary "<终验摘要>"`，服务端在 Managed Git 裸仓静默把子任务提交并入任务组唯一分支 `refs/heads/maesgate/<group>/base`、清理临时任务分支，置任务为 `done` 并解锁下游（绝不拉起合并会话）；
   - 不通过 → 将定向返工说明通过 `task send` 发给执行端，并用 `maesgate-agent task request-rework <TaskID> --hub <alias> --agent <architect-id> --patch <补丁路径或标识> --reason "<返工原因>"` 记录返工；`--patch` 是审计标识，不要依赖跨机器共享目录。
3. **`escalated` 或业务需求冲突**：
   - 同一任务计划打回或终验返工超过上限触发 `escalated`，或出现需求冲突时，**立刻停下**，不要自动放行或继续打回；
   - 向用户列明 `TaskID`、触发原因、证据与可选处置，交由人工拍板；人工决定后可通过 MCP 工具 `resolve_escalation` 执行 retry 或 cancel。
4. **渐进推送下一波（`gated` 模式）**：
   - 确认上游已合入集成枝、基线干净后，再调用 `maesgate-agent task dispatch <GroupID> --hub <alias> --agent <architect-id>` 推送下一波（单任务可加 `--task <TaskID>`）；
   - 活跃组需要追加任务时使用 API / MCP 工具 `add_task`，追加只落库，不绕过门控提前开窗。
5. **`executor_question`（托管提问直达架构师）**：
   - 收到后先查 `maesgate-agent task questions <TaskID> --hub <alias> --agent <architect-id>` 与 `task task-info`、任务规格、交付报告与问题账本；
   - 常规技术问题直接用 MCP 工具 `answer_question`（或 HTTP `POST /api/v1/tasks/{id}/questions/{qid}/answer`）拍板；仅真正业务冲突交人工。
6. **`session_stalled`（防停摆与运行中死锁熔断）**：
   - 先通过 MCP 工具 `get_session_state` 或任务详情 `runtime_state` 读取 `runtime_status`、`updated_at`、`last_assistant_excerpt`、`last_error`，由架构师自主判断介入模式：
     - **普通插话**：`maesgate-agent task send <TaskID> --hub <alias> --agent <architect-id> --message "<指令>"`（不要带 `--interrupt`），让执行端在当前步骤自然收尾后切入；
     - **强制打断再发**：同一 `task send` 加 `--interrupt`，或用 MCP 工具 `nudge_task` 并设置 `interrupt=true`；
     - **纯强制急停**：使用 MCP 工具 `interrupt_task`，不发新消息也不取消任务；
     - **终止任务**：`maesgate-agent task intervene <TaskID> --hub <alias> --agent <architect-id> --action cancel --reason "<原因>"`；
   - 会话正常输出新回复或执行端调用 `maesgate-agent task progress` 后，看门狗不会误报死锁。
7. **人工前置闸门与人工放行**：
   - 任务设有 `manual_hold: true` 时，严禁架构师绕过或自动放行；等待人类在 MaesGate Web 控制台点击放行；
   - 放行后按正常波次纪律调用 `task dispatch` 派发。

### 多架构师严格隔离与多执行器

- **归属锁定，严禁接盘**：任务组 `owner_architect` 建组后永久锁定，不提供跨架构师接盘/归属转移接口。读取 `group-info` / `task-info` 时核对归属；收到 `403 architect_mismatch` 立即停止并向用户如实说明，绝不伪造身份或尝试转交归属。
- **发布前在线选型**：用户未指定执行器时，必须通过 MCP 工具 `list_executors`（`online=true`）读取在线且已授权执行器及其可用模型、推理强度，再请用户选定；组级默认写入 `default_executor` / `default_model` / `default_reasoning_effort`，任务级定向写入 `target_*`（未填时继承组级）。列表为空时如实告知并让用户选择「暂存等待」或「稍后重试」，不得猜名字填充。
- **审批计划时校验执行器**：`pending_approval` 读取 `task-info` 时，同时核对任务的 `target_executor`（或所属任务组 `default_executor`）与用户选定一致且该执行器当前在线；若离线或未注册，先向用户确认「等待上线」或「改派其它在线执行器」，不得静默改派或留空。
- **派发前确认在线**：`gated` 模式 `task dispatch` 前先确认目标执行器在线，避免任务无人接单空转。

### 最终工作流规则

- **首次启动由用户触发**：任务组在 API 中注册为 `staged` 后，由用户在 MaesGate Web 控制台或明确授权的 API 操作启动；此后审批、问答、停摆处理、终验与波次派发由架构师托管。
- **动态 `Effective Base Commit` 优先**：后置任务以 API 实时返回的 `effective_base_commit` 为当前真实基线。
- **单任务组单分支，合并仅由人工触发**：子任务临时推至 `refs/heads/maesgate/<group>/task/<task>`，终验通过后由服务端在裸仓静默并入任务组唯一分支 `refs/heads/maesgate/<group>/base` 并清理临时任务分支（无自动合并会话）；全部子任务完成后任务组进入 `pending_merge`，仅在无活跃子任务组时由用户在 Web 控制台点击「合并任务组」并显式指定目标分支发起合并，完成后删除本地临时任务组分支（仅在 Managed Git 保留），回报 `merged` 后任务组及冻结祖先组统一转为 `done`。严禁架构师未经用户指令在本地自行执行 `git merge`。
- **架构师终验直修边界**：终验审读时若发现为达成最终需求或衔接下游波次所需的低风险小微调，不打回返工，直接在任务隔离的 `worktree_path` 内当场微调并全量复验，在裁决报告中明示微调内容后再调用 `approve-delivery`；只有真实阻塞、功能缺失或业务冲突才判 `REWORK` 或交人工。

### Helper 辅助与整组统一回归（按需调用）

Helper 由 MaesGate Core 作为 Broker 路由，全量留痕落盘服务端 `~/.maesgate/helper/runs/<run_id>/`，主模型只收到紧凑结论。调用 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage` 返回 `helper_not_configured` 时，先按三步独立问题框请用户选定执行器（仅在线且 `capabilities.helper == true`）→ 模型 → 推理强度，再显式传参发起调用；严禁静默选默认或混用正式任务三元组。

- **`pending_approval`**：长计划或大范围改动可用 `helper_review` 初筛、`helper_inspect` 核查影响面与代码事实；是否放行仍由主模型对照任务规格与完整 `latest_plan` 亲自裁决。
- **`executor_question`**：可用 `helper_inspect` 查证代码事实、Git 历史或第三方源码，用 `helper_review` 核对跨端一致性；答复前必须复核，禁止把 Helper 推测当事实。
- **`session_stalled`**：长日志与卡死根因可用 `helper_triage` 定位、`helper_inspect` 查现状；是否插话或强停仍由主模型依据运行态决定。
- **`pending_verify`**：大 diff 或跨端一致性可用 `helper_review` 辅助，回归失败可用 `helper_triage` 分析日志，也可用 `helper_test` 只测不改地复跑回归；但不得以 Helper 自述替代架构师亲自复跑与审读。
- **整组收尾**：全部子任务合入开发集成枝后、向用户汇报交付前，对涉及功能联动或非平凡改动的任务组调用 `helper_test` 跑统一回归与需求级集成测试，核查 `workspace_mutated == false` 与测试退出码；任一失败先定位修复并复跑，通过后才交付。
- **边界**：需求拆解、撰写任务规格与验收脚本、最终审批与终验裁决禁止外包给 Helper；护栏 diff、`git status` 等确定性命令优先主模型直接执行。Helper 输出一律只是**未验证证据**，最终裁决与独立复验始终归架构师主模型。

## 支持入口（验收与倒查通用）

- 用户可直接给 **`Task ID`**（如 `G001-T02`）、**`Group ID`**（如 `G001`）、**`Base Commit`** 或任务分支名；
- 第一步通过 `maesgate-agent task task-info <TaskID> --hub <alias> --agent <architect-id>` 或 `task group-info <GroupID> --detail` 解析任务组、任务规格、`effective_base_commit` 与隔离 `worktree_path`；
- 若用户仅询问**倒查记录**（如“倒查 `G001` 的改动、基线与验收状态”），结合 API 返回的任务规格、`task report`、问题账本、Managed Git 任务分支的 `git log` / `git diff <Base Commit>` 给出清晰溯源摘要，无需无故重跑测试。

## 独立终验执行步骤

### 1. 基线、护栏与边界完整性核查（先查防作弊）

对照 API 返回的任务规格（`task-info.task_md` / `notes`）中的允许范围、护栏与验收要求运行检查：
- **Base Commit 核对**：检查当前工作树 `git rev-parse HEAD` 与 API 返回的 `effective_base_commit` 关系，运行 `git status --porcelain` 与 `git log -n 5`：确认没有越界改动清单外目录或无关文件；
- 对任务规格列出的**严禁修改文件**（既有兼容测试、锁定旧模块、护栏文件等）执行 `git diff -- <护栏文件>`：有任何非空 diff 直接判 **BLOCKER（违规篡改护栏）**；
- 核查是否违反依赖约束（如偷偷改动 `package.json` / `pyproject.toml` / `requirements.txt` / `go.mod` 或引入未声明依赖）；
- 核查是否残留临时调试打印、明文凭据泄漏或未关闭的测试后台服务进程。

### 2. 独立复跑全部验收与回归测试

亲自运行（不复用执行器声称的历史通过结果）：
1. 任务规格中列出的既有兼容/回归测试；
2. 任务规格中的验收命令——若包含并发、超时、网络或异步测试，连续复跑 2–3 次验证零抖动；
3. 执行器自己补充的单元测试/坏样本测试。

### 3. 核心代码与反糊弄过关审读

逐文件审读新增与修改的核心代码（以及 `git diff`）：
- **契约一致性**：函数签名、路由、错误码、边界类型（如 `bool` / `None` / 空串 / 越界 / 负数）是否逐条满足任务规格；
- **反 Reward Hacking 检查**：是否存在针对测试用例硬编码特判、吞掉异常、注释/弱化断言、虚假通过；
- **工程质量**：并发锁序与事务边界、资源关闭（连接/文件句柄/端口）、错误处理与可读性，不顺手改花无关行。

### 4. 交叉核对交付报告与编号一致性

- 读取 `maesgate-agent task report <TaskID> --hub <alias> --agent <architect-id>` 返回的 API 报告、摘要与问题账本，必要时读取工作区内的评审记录；
- 核对报告中的 `Group ID`、`Task ID`、`effective_base_commit`、`merge_commit` 与 API 和任务规格一致；
- 比对其宣称的改动、测试结果与回滚说明是否与磁盘事实一致。

### 5. 通过 API 输出结构化终验裁决

1. 不再更新任何仓库内索引文件；通过 API 动作落终态：
   - 通过：`maesgate-agent task approve-delivery <TaskID> --hub <alias> --agent <architect-id> --summary "<终验摘要>"`；
   - 返工：先 `task send` 发送定向修正说明，再 `task request-rework` 记录返工原因与补丁标识；
   - 整组全部任务通过后，任务组进入 `pending_merge`，等待用户在 Web 控制台显式指定目标分支发起整组合并（有子任务组时父组冻结不可合并，由链尾子组统一合并）。
2. 向用户输出简明、带文件链接的裁决报告：
   - **任务标识**：`Group ID` / `Task ID` / `Base Commit`；
   - **裁决结论**：`PASS（可合入集成枝）` 或 `REWORK（需返工）`；
   - **核验表**：基线与护栏完整性 / 回归与验收复跑结果（含复跑次数与耗时）/ 代码质量要点 / 编号与卫生检查；
   - **若为 `REWORK`**：逐条列出 `[阻塞]` 问题（精确到文件与行号），并给出可直接发回执行器的续跑说明；
   - **若为 `PASS`**：给出 1–2 条可选的非阻塞优化建议（如有），并说明任务成果已静默并入任务组唯一分支、整组全部通过后按 `pending_merge` 流程由用户显式指定目标分支发起人工合并。
