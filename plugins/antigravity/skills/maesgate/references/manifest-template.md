# 任务组零上下文交接清单 — <GroupID>

> 本模板内容保存为 Group API 文档（可在 Group 详情中查看），是任何全新空白对话的零上下文真值交接单。任何新会话只需通过 `maesgate-agent task group-info <GroupID> --hub <hub-alias> --agent <agent-id> --detail` 读取 Group、Stage、Wave 与各 Task 规格即可完整接管启动、审批、问答、独立终验与收口；**不要读写业务仓库内的共享任务目录**。

## 1. 元数据

- **Group ID**：`<GroupID>`（格式 `G<YYMMDD>-<NNN>`，如 `G261225-001`）
- **标题（锁定不可改）**：`<任务组标题>`
- **人类备注**：`<面向人类阅读的简要备注，可经 API 或 Web 看板修改>`
- **目标主工作区（`repo_path`）**：`<绝对路径>`（仅用于本机定位；跨节点以目录名 + 归一化远端 URL 认定同一工作区）
- **初始基线（`base_commit`）**：`<short-sha>`
- **Managed Git 分支**：
  - 只读 `base`：`refs/heads/maesgate/<GroupID>/base`
  - 唯一总分支 `group`：`refs/heads/maesgate/<GroupID>/group`
  - 最终唯一 `merged`：`refs/heads/maesgate/<GroupID>/merged`
- **调度模式**：`gated`
- **原始总需求与设计文档**：`api://groups/<GroupID>/design`（见设计模板）
- **任务组交接清单**：`api://groups/<GroupID>/manifest`

## 2. 需求背景与已定稿架构决策（零上下文交接核心）

- **具体目的（Purpose）**：<1–2 句说清为什么要做这件事、解决什么核心痛点>
- **要达成的目标（Goal）**：<1–3 句说清交付给用户的最终结果与可量化验收标准>
- **影响面评估（Impact Scope）**：<列出涉及的模块、文件目录、对外接口、数据表与回滚/兼容影响范围>
- **已拍板的关键设计决策**（执行器提问时按以下口径直接答复）：
  1. <决策 1：例如数据格式/命名/兼容策略>
  2. <决策 2：例如边界行为/错误处理口径>
- **明确不做 / 范围边界**：<列出明确排除的模块或重构，防执行器范围蔓延>
- **硬护栏与依赖红线**：<例如禁止新增未批准依赖、禁止改动锁定旧接口、平台兼容要求、严禁改受跟踪 `.gitignore` 与真实远端 `origin`>

## 3. 四层执行拓扑（Group → Stage → Wave → Task）

| Stage | `stage_base_sha` | Wave（纯角色） | `wave_executor` / 模型 / 推理强度 | Task ID | Assignee | `coding_profile` | 一句话目标 | 状态 |
|---|---|---|---|---|---|---|---|---|
| `<GroupID>-S1` | `<short-sha>` | `<GroupID>-S1-w1` | `<executor_id> / <model_id> / <effort>` | `<GroupID>-T01` | `executor` | `<profile>` | `<目标>` | `ready` |
| `<GroupID>-S1` | `<short-sha>` | `<GroupID>-S1-w2` | `<executor_id> / <model_id> / <effort>` | `<GroupID>-T02` | `executor` | `<profile>` | `<目标>` | `staged` |

- 同一 Wave 严禁混排架构师与执行器任务；纯架构师 Wave 固定 1 个任务。
- 每个 Task 的状态、规格、审批号、租约与问题账本以 `api://tasks/<TaskID>/*` 为唯一真值；本机隔离工作树固定 `.worktrees/<gid>/<tid>`，跨机不传递绝对路径。

## 4. 整组验收、实测与人工指引

- **架构师整组回归命令**：`<命令 1>` / `<命令 2>`（优先 `maesgate-agent task run-stage-checks <stage-id>` 与 `helper_test`）。
- **三阶验收要点**：① 机械全量测试 + 0 Token 静态门禁；② 强制只读 `helper_review` 全量语义验收（必带 `reviewed_commit_sha`）；③ 架构师精验 `seal-stage`（CAS 校验 `reviewed_commit_sha == last_verified_group_sha == group HEAD`）。
- **人工实测要点（供用户收口后验证）**：
  - 在多未收口 `merged` 大组时按提示顺序通过架构师本地收口面板落盘：`maesgate-agent git apply-merged <gid> --mode merge|fetch-only|diff`；
  - <实测项 2>

## 5. 合并与收口

- 全部 Stage `done` 后大组进入 `ready_to_merge`，**不要由架构师在本地自行 `git merge` 合入主分支**。
- 由人工在 Web 控制台点击「合并」，Hub 以 0 Token 纯命令产出 `refs/heads/maesgate/<gid>/merged`，随后异步派发全端清理作业（各节点 `maesgate-agent git cleanup-group <gid>` 验签后 `git worktree remove --force` + `prune` 并回传 ACK）。
- 若需放弃：`maesgate-agent task abandon-group <gid>` 事务内冻结写入、吊销全部租约与未消费凭据，立即置 `abandoned` 并入队清理，不等离线节点 ACK。
