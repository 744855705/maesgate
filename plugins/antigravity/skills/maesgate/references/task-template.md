# 任务 <TaskID>：<一句话动词 + 对象 + 可观测结果>

> 本模板内容作为任务规格保存到 MaesGate API（任务的 `notes` / `task_info.task_md`），由 `maesgate-agent task create-group --spec <group.json>` 或 `maesgate-agent task add-task` 落库；**不要在业务仓库内创建共享任务文件**。

## 任务元数据

- **Group ID**：`<G261225-001>`
- **Task ID**：`<G261225-001-T01>`
- **Stage / Wave**：`<GroupID>-S1` / `<GroupID>-S1-w1`（同一 Wave 纯执行器或纯架构师，严禁混排）
- **Assignee**：`executor` 或 `architect`
- **Base Commit**：`<git rev-parse --short HEAD>`
- **Effective Base Commit**：`<由 API 实时下发，缺省回退 Base Commit>`
- **Managed Git 分支**：
  - 任务分支：`refs/heads/maesgate/<GroupID>/task/<TaskID>`
  - 组总分支：`refs/heads/maesgate/<GroupID>/group`
  - 只读基线：`refs/heads/maesgate/<GroupID>/base`
- **隔离 worktree（本机相对路径，不跨机传递）**：`.worktrees/<GroupID>/<TaskID>`
- **`coding_profile`**：`<profile>`

## 背景与目标

- **具体目的**：<1–2 句说清为什么要做这个子任务、解决什么问题>
- **要达成的目标**：<明确交付物、可观测结果与验收口径，不留歧义>
- **影响面评估**：<涉及的文件/目录、接口/数据契约与上游/下游影响范围>
- **现状**：<1–3 句基于实查的仓库现状，列出相关现有文件>

## 硬护栏与禁改清单

- **允许修改/新建范围**（`approved_scope`，Gate 1 与 `submit-verify` 本地与服务端双重硬检）：<精确目录或文件清单>
- **严禁修改以下文件**（验收护栏与兼容性边界）：
  - `<既有兼容测试、锁定旧模块或本轮明确的护栏文件>`
  - `<测试文件与测试运行器/构建测试配置，自动修复场景物理禁止触碰>`
  - 受跟踪 `.gitignore` 与真实远端 `origin`（`.worktrees/`、`.worktrace/` 仅经 `git rev-parse --git-path info/exclude` 原子幂等写入）
- **依赖约束**：<如“零新增第三方依赖，仅使用项目现有依赖/标准库”或明确允许安装的精确包>
- **反作弊红线**：严禁修改、注释、跳过任何既有测试；严禁针对测试输入写死特判；严禁篡改验收标准；严禁调用 `workspace continue`/`workspace init`（仅人工管理员）。

## 精确契约（必须 100% 匹配）

### 模块 / 接口 1：`<精确文件路径>`
- **导出符号 / 路由**：`<精确函数签名 / CLI 参数 / HTTP Method + Path>`
- **输入约束**：<字段名、精确类型、必填/可选、默认值、合法范围>
- **正常返回**：<状态码、精确 JSON/数据结构与字段名>
- **错误与边界**：<每种非法输入/冲突/不存在/并发竞争对应的异常类型或 HTTP 状态码与错误码>
- **关键不变量**：<如事务原子性、幂等重放规则、并发锁序、零浮点金额、防数据丢失等>

<!-- 按需增加模块/接口 2、3…；若涉及数据迁移，写清旧数据保留与重复迁移幂等要求 -->

## 验收标准与命令

1. **既有兼容回归**：`<既有测试命令>` 全部通过；
2. **核心验收**：`<任务规格指定的验收命令>` 全部通过（并发/异步类任务须连续跑多次无抖动）；
3. **自补边界测试**：需要时新建自己的边界/坏样本单元测试文件（放于 `<路径>`）并通过；
4. **Stage 层 `stage_verify_commands`**：非 `docs_only` Stage 必填非空，由 `maesgate-agent task run-stage-checks <stage-id>` 在干净 `.worktrees/<gid>/verify-<sid>` 执行；
5. **卫生要求**：无遗留临时调试日志、无未关闭后台服务/端口、不顺手格式化无关代码、不受跟踪 `.gitignore` 不变。

## 执行与交付规范

- **编号沿用要求**：任务记录、日志与交付摘要必须原样沿用本任务的 `Group ID`、`Task ID` 与 `Base Commit`，不要另起日期编号。
- **流程**：执行器先 `maesgate-agent task claim <TaskID> --hub <hub-alias> --agent <agent-id> --executor <executor_id> --session <session_id>`（幂等单活租约，返回全规格 + 契约 + `coding_profile`）；再 `maesgate-agent task submit-plan`（`--files` / `--commands` / `--summary` / `--rollback`，机械预检 + 重叠检测）等待架构师 `approve-plan`；领取一次性 `approval_id` 后 `maesgate-agent task start-execution <TaskID> --approval-id <id>`（自动 `info/exclude` + `create` `.worktrees/<gid>/<tid>`），在隔离 worktree 内施工、验证、`maesgate-agent git push` 推送到 Managed Git 任务分支，最后 `maesgate-agent task submit-verify <TaskID> --report <交付报告路径或标识> --summary "<验证与改动摘要>"` 上报终验。
- **任务状态与反馈**：任务规格、审批、问题账本与交付报告均以 MaesGate API 为唯一真值，不要在业务仓库内写共享索引或报告文件；进度回执用 `maesgate-agent task progress <TaskID> --message "<进度>"` 单向上报。
- **建议留档与评审级别**：<单轮轻记录 | 完整多轮留档 + 1 份只读独立评审>
- **交付摘要**：至少包含改动文件（区分改已有/新建）、关键实现说明、实跑命令、退出码与关键输出摘要、未处理问题与回滚方式（禁止“应该没问题”式结论）。
- **回滚方式**：工作树内干净 Git 文件使用 `git restore <文件>`；本任务新建文件直接删除；存在未提交改动时先保留差异快照，禁止强行覆盖。
- **遇阻处理**：若连续排查 2 次仍无法通过或发现契约存在未覆盖的真实矛盾，立刻停止盲试并输出根因假设、已排除线索、最小复现命令与关键文件行号。
- **协作纪律**：凡落在任务允许范围与明确目标内的常规工程细节（如补自测、同步文档版本号），直接按稳妥默认值写入方案送审；只有真正遇到规格冲突/越界阻塞时才通过 MCP 工具 `ask_question`（或 HTTP `POST /api/v1/tasks/{id}/questions`）向架构师裁决。
