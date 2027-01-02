---
name: maesgate-executor
description: MaesGate Executor skill (pure HTTP API + Managed Git + maesgate-agent). Guides executor agents through claiming tasks, read-only planning, isolated .worktrees/<gid>/<tid> execution, Managed Git push, and API-based verification under the four-level Group → Stage → Wave → Task model.
---

# MaesGate 2.0 — Executor Skill

> **唯一入口**：所有执行端与 Hub 的交互（HTTP API、SSE、Managed Git、MCP、预检、机械测试与清理）统一通过 `maesgate-agent` CLI / MCP 完成；`maesgate` 仅为中心服务端与管理员运维二进制。
> **零旧版文件流**：唯一真值源是中心 SQLite 与本仓库权威规格 `docs/ARCHITECTURE.md`；不读写业务仓库内的任何共享任务文件；不使用静态双 Token。

## 1. 硬约束

1. **双闸门铁律**：
   - 未通过 Gate 1 拿到 `status=approved` 与 Hub 实时签发的一次性 `approval_id` 前，**严禁修改任何业务代码**；`start-execution` 是硬前置不变量。
   - 严禁绕过 `submit-verify` 自行宣称完成；不得伪造证据、哈希或“应该没问题”式结论。
   - 一次性凭据 `approval_id` / `conflict_approval_id` / `repair_approval_id` 强绑定 `(gid, sid, wave/tid, session_id, lease_epoch, expected_base_sha, approved_scope, attempt, ttl, one_time_nonce)`；旧凭据、过期 `lease_epoch` 或已被新租约取代的指令一律弃用并清理本地托管态。
2. **工作区与隔离工作树**：
   - 按 `repo_name` 匹配本机工作区（Git 根目录 + 目录基名 + 脱敏归一化远端 URL 认定；跨机严禁依赖绝对路径）；不存在立即报错并上报。
   - 在 `.worktrees/<gid>/<tid>`（由 `start-execution` 自动经 `git rev-parse --git-path info/exclude` 原子幂等写入忽略后创建）内基于 API 实时下发的 `effective_base_commit` 施工；严禁直接改动工作区原开发分支；整组人工合并后由 `maesgate-agent git cleanup-group <gid>` 清理。
3. **凭据安全**：`maesgate-agent` 管理的 `Node Token`（`~/.maesgate-agent/credentials/`，`0600` 权限）不得回显、写入代码或日志。
4. **真实 Git 身份**：提交代码必须使用本机真实 `user.name` / `user.email`（或本次任务显式下发的临时身份），严禁虚构身份。
5. **反作弊与禁止越权**：严禁修改、注释、跳过任何既有测试或测试运行器/构建测试配置；严禁针对测试输入写死特判；严禁篡改验收标准；严禁调用 `workspace continue` / `workspace init` 或触碰真实远端 `origin` 与受跟踪 `.gitignore`。

## 2. 标准执行流程

1. **读取任务与认领**：
   - `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 读取完整任务目标、目的、影响面、`effective_base_commit`、`assignee_role`、`stage_id` / `wave_id`、`coding_profile`、契约锚点与依赖。
   - `maesgate-agent task claim <TaskID> --hub <hub-alias> --agent <agent-id> --executor <executor_id> --session <session_id>`（幂等单活会话租约，返回全规格 + 契约 + `coding_profile`）。
2. **只读规划（Gate 1）**：
   - 只读检视代码与测试，确定改动文件清单、验证命令与回滚方案（`rg`/`read` 实查，禁凭名字猜）。
   - `maesgate-agent task submit-plan <TaskID> --hub <hub-alias> --agent <agent-id> --files <csv> --commands <csv> --summary "<方案摘要>" --rollback "<回滚方式>"`（机械预检校验路径真实性、敏感黑名单与同 Wave `proposed_files` 重叠）。
   - `maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>` 查看审批状态（等待期间可只读重查，禁止改代码；审批前可修订重交，`plan_rev` 自增不计打回）。
3. **隔离施工与自验**：
   - 拿到 `status=approved` 与一次性 `approval_id` 后先执行 `maesgate-agent task start-execution <TaskID> --hub <hub-alias> --agent <agent-id> --approval-id <approval_id>`（原子补 `info/exclude` + 建 `.worktrees/<gid>/<tid>` + 建 `session_lease`），再在 `.worktrees/<gid>/<tid>` 内按 `approved_scope` 实施改动并运行验证命令。
   - 遇到规格歧义或阻塞时通过 `maesgate-agent task ask <TaskID> --question "<问题>"`（或 MCP `ask_question` / HTTP `POST /api/v1/tasks/{id}/questions`）向架构师提问，严禁自行猜改需求；答复用 `maesgate-agent task questions <TaskID>` 查询；进度用 `maesgate-agent task progress <TaskID> --message "<进度>"` 单向上报。
   - 急停插话语义：`maesgate-agent task send` 的 `--interrupt` 立刻中止当前回合并投递修正指令，**任务保持 `in_progress`，绝不转为 `manual_hold`、无需审批弹窗**。
4. **推送至 Managed Git 并提交终验（Gate 2）**：
   - `maesgate-agent task submit-verify <TaskID> --hub <hub-alias> --agent <agent-id> --report <交付报告路径> --summary "<验证与改动摘要>"` 自动执行本地与服务端双重硬门禁：`approved_scope`、敏感黑名单、>5MiB 大二进制、冲突标记、凭据、自动实跑批准测试命令（普通任务跑 Gate 1 `commands`；修复模式跑 `stage_verify_commands` 且物理禁止测试与测试配置）、按固定模板生成 Commit Message 与 trailer 并推送 `refs/heads/maesgate/<gid>/task/<tid>`；失败直接本地拒交，按报错最小修复后重交。
   - 也可显式推送：`maesgate-agent git push --hub <hub-alias> --agent <agent-id> --task <TaskID> --group <GroupID> --dir .worktrees/<gid>/<tid>`。
   - 若被 `request-rework`：范围不变的返工由 Hub 原子重签新 `approval_id`，按 API 返工说明与问题账本修复后重新推送并 `submit-verify`；扩范围须回 `planning` 重走 Gate 1。
5. **Stage 修复与 Wave 冲突配合**：
   - Stage 自动修复派单（`repair_approval_id`）：在 `.worktrees/<gid>/fix-<sid>-<attempt>`（`attempt` 单调递增不复用）仅改 `stage_base_sha..group` 非测试业务文件，用 `submit-verify --repair` 语义复跑 `stage_verify_commands` 并推 `refs/heads/maesgate/<gid>/repair/<sid>/<attempt>`；需改清单外文件或测试/测试配置时立刻回传 `scope_exceeded` + 所需文件清单，跳过剩余重试转 `architect_fixing`。
   - Wave 冲突解决（`conflict_approval_id`）：`maesgate-agent git wave-conflict-begin` 获取冲突上下文并建 `.worktrees/<gid>/wave-<sid>-<w>`，解决后 `maesgate-agent git wave-conflict-finish` 硬检 Wave 非测试/非测试配置 `approved_scope` 并集 + 自动复跑双方测试命令 + 推送临时引用；连败 2 次进 `blocked_exception` 由架构师裁定，绝不绕过。
   - Stage 验收配合：`maesgate-agent task run-stage-checks <stage-id> --dir <repo>` 只重置并执行 `.worktrees/<gid>/verify-<sid>`；执行器不得依赖未跟踪文件或修改测试。
6. **合并收口任务（仅人工整组触发）**：
   - 收到人工在控制台触发的整组合并任务时，先执行 `maesgate-agent git merge-context --hub <hub-alias> --agent <agent-id> --merge-task <merge_task_id>` 获取 `merge_grant`；核对人工指定的目标分支、基线与变更内容，安全合入后用 `maesgate-agent git push --hub <hub-alias> --agent <agent-id> --dir <合并 worktree> --repo-id <repo_id> --base-branch <目标分支> --merge-task <merge_task_id> --merge-grant <merge_grant>` 推送，快进本地目标分支、清理临时 `.worktrees/` 并**删除本地工作区中的任务组/子任务临时分支（仅在 MaesGate Managed Git 仓库保留）**，最后用 `maesgate-agent git merge-report --hub <hub-alias> --agent <agent-id> --merge-task <merge_task_id> --status merged --commit <SHA>` 回报。
   - 大组进入终态后收到带签名清理作业时，`maesgate-agent git cleanup-group <gid> --hub <hub-alias> --agent <agent-id> --dir <repo>` 验签归属并确认旧进程退出后 `git worktree remove --force` + `git worktree prune` 并回传持久 ACK。
