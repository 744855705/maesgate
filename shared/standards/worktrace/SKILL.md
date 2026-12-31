---
name: worktrace
description: 跨执行器通用的工作区任务留痕与回滚落盘规范——按执行器隔离目录（.worktrace/<executor>/）、无日期 Group ID + Task ID（锚定 Base Commit）、轻/重两档记录、证据归档、防误覆回滚快照与 MaesGate 托管模式轻量边界。触发场景：有落地动作要建任务记录、写 spec / trace / 证据索引、改前留回滚点、回滚或清理 .worktrace 产物时。
---

# worktrace：多执行器工作区任务留痕与回滚规范

- 【前置门禁】本 skill 只管落盘与回滚格式，**绝不授予业务执行权**；修改业务文件或运行测试/脚本前，必须遵守宿主全局安全与授权门禁（例如 DSH 人工手打「执行」、MaesGate 一次性 `approval_id` 或宿主明确确认范围）。
- 【核心目标】不同执行器共用同一仓库时，按执行器隔离留痕目录 `.worktrace/<executor>/`，避免互写覆盖；与上游任务系统共享同一套 **`Group ID` + `Task ID` + `Base Commit`** 实现秒级倒查，并通过 `light` / `full` 分档与托管轻量模式减少冗余状态同步。
- 【运行模式判定】
  - **独立手工模式**（直接与单一 Agent/执行器交互，未经 MaesGate 托管）：完整适用本规范的 `light` / `full` 留痕与改前快照。
    - `light`（轻记录）：常规工作区内单点或局部可逆改动、一轮可完成、不涉及外部写入。
    - `full`（完整留档）：跨模块大改、多轮无人值守任务、高危或不可逆操作、涉及工作区外或外部系统写入；**判不准按 `full` 走**。
  - **MaesGate 托管模式**（由 MaesGate 派发且运行在隔离工作树 `.worktrees/<task_id>` 中）：`Group ID`、`Task ID`、`Base Commit`、方案审批、交付摘要与代码回滚已由 **Hub SQLite + Managed Git** 权威托管；**免建冗余 `spec.md` 与 `archive/` 快照**，仅按需使用 `.worktrace/<executor>/evidence/<Group ID>/<Task ID>/` 暂存长日志或截图以保持上下文清洁，且严禁将 `.worktrace/` 提交入库。

## 布局（按执行器隔离）

```text
<工作区>/
├── AGENTS.md                                       # 项目级规则，本机制不创建、不修改（亦不得放宽全局红线）
└── .worktrace/
    └── <executor>/                                 # 执行器标识：dsh / codex / claude / antigravity 等
        ├── trace.md                                # 该执行器全局索引（所有独立 light/full 任务必追加，不改历史）
        ├── archive/                                # 改前快照：<Group ID>/<Task ID>/<主题>/（仅脏文件/未跟踪/非Git/工作区外）
        ├── .tmp/                                   # 临时文件
        ├── evidence/<Group ID>/<Task ID>/          # 托管模式证据暂存目录
        └── sessions/<会话id>/
            ├── simple-tasks.md                     # light 任务记录卡片（按 <Task ID> 与 <Group ID> 登记）
            ├── evidence/<Group ID>/<Task ID>/      # light 任务按需留存的长日志/截图
            └── tasks/<Group ID>/<Task ID>/         # full 任务目录（如 tasks/G001/G001-T01/）
                ├── spec.md                         # 顶部内联 Group ID / Task ID / Base Commit / 状态
                ├── trace.md                        # 决策时间线（只追加）
                ├── evidence/                       # 原始输出/截图 + 精简 INDEX.md
                └── scratch/                        # 过程草稿，不留存
```

- 【执行器标识 `<executor>`】使用简洁小写标识区分不同执行器（如 DeepSeek Harness 用 `dsh`、Codex 用 `codex`、Claude Code 用 `claude`、Antigravity 用 `antigravity`；优先取环境变量 `WORKTRACE_EXECUTOR` / `AGENT_EXECUTOR`，缺省按当前宿主固定标识，严禁为空）。
- 【会话 ID 兜底】会话 id 优先取宿主会话环境变量（如 `AGENT_SESSION_ID` / `DSH_SESSION_ID`）；若未设置或为空，兜底使用 `default`（严禁生成 `sessions//` 空路径段）。
- 【任务组与 Task ID（严禁使用日期编号）】
  - 统一采用 **`Group ID`（如 `G001`）+ `Task ID`（如 `G001-T01`）+ `Base Commit`（`git rev-parse --short HEAD`，非 Git 目录写 `N/A`）**，**绝不使用 `YYYYMMDD-HHMMSS` 日期编号**（同一天做多套任务即多个独立任务组，每组锚定一个 `Base Commit`）。
  - **优先原样继承上游编号**：若上游任务系统（如 MaesGate）或用户提示已给出 `Group ID`、`Task ID` 与 `Base Commit`，**必须 100% 原样沿用**，严禁自行改写成时间戳或日期格式。
  - **无上游编号时的独立兜底**：
    1. 只读检查 `.worktrace/<executor>/trace.md`（若存在），取已出现的最大 `G<NNN>` 编号；
    2. 若本任务明确归属当前正在推进的已有任务组（同 `Base Commit`），沿用该 `Group ID`，取组内已有最大 `T<NN>` 加 1 写成 `<Group ID>-T<NN>`；
    3. 否则新开任务组：取最大 `G<NNN>` 加 1 并左补零至 3 位（首次为 `G001`），将当前 `git rev-parse --short HEAD` 锚定为本组 `Base Commit`，`Task ID` 从 `<Group ID>-T01` 开始。
  - `light` 任务只写 `simple-tasks.md`（及按需写 `evidence/<Group ID>/<Task ID>/`），不建 `tasks/` 目录。

## 全局索引（独立模式所有任务必写）

- 每建一个任务或收尾关单，在 `.worktrace/<executor>/trace.md` 追加一行（8 列）：
  `时间 | 会话id | 任务组 | 任务id | Base Commit | light/full | 状态 | 一句话摘要`
- 示例：`2026-12-23T22:30:00+0800 | session-xxx | G001 | G001-T01 | 1893104 | full | active | 实现账本迁移模块`
- 状态词取 `active`、`closed`、`abandoned`（清理记录用 `delete`）。
- **严禁清空已有历史记录**：严格只追加新 8 列行，绝不修改或删除历史行。

## `light` 轻记录格式（`simple-tasks.md`）

每个 `light` 任务追加一段精简 5 行卡片（标题直接带 `Task ID`、`Group ID` 与 `Base Commit`，便于 `rg` 秒级倒查）：

```markdown
## <Task ID>（组 <Group ID>｜Base Commit: <short-sha>）
- 状态: active | closed | abandoned
- 目标: <一句话目标>
- 改动: <精确文件列表 + 改前 Git HEAD 短哈希或 archive 路径>
- 验证: <实跑命令 + 关键输出摘要(≤3行) + pass|fail；若有坏样本反证或无害警告说明一并写清>
- 回滚: <git restore 命令，或 archive 恢复命令>
```

- 长输出或截图按需存进 `sessions/<会话id>/evidence/<Group ID>/<Task ID>/`，在卡片的「验证」行写明文件名即可，**不要求手工计算字节数与 sha256**。

## `full` 完整留档格式（`tasks/<Group ID>/<Task ID>/`）

- **`spec.md`**：参照模板 `templates/spec.md`，顶部直接维护 `执行器`、`任务组`、`任务 ID`、`Base Commit`、`状态: active | closed | abandoned`、`上游来源` 与 `回滚点`（**不再单独维护 `manifest.json`**，避免多文件状态漂移）。
- **`trace.md`**：每有重要节点追加一行 `时间 | 状态 | 决策 | 依据 | 变更集与回滚命令`，只追加不改历史；状态词取 `new`、`task-blocked`、`rolled-back`、`incident`、`closed`、`abandoned`。
- **`evidence/INDEX.md`**：原始命令输出或截图存进 `evidence/`，用精简 4 列表登记：
  `| 文件 | 对应 AC | 结论与关键输出摘要 | 时间 |`
  - 正样本写 `AC<编号> rc=<N> pass|fail` 加关键输出/无害警告说明；人工验收写 `AC<编号> 人工 pass|fail`；坏样本反证写 `AC<编号> 坏样本反证 pass|fail`。
- **收尾核对**：确认 `INDEX.md` 列出的每个文件都真实存在，且 `spec.md` 的每条 AC 至少有一条实测验证记录。
- **评审模板**：触发独立评审时使用 `templates/pr-review.md`，产物落盘于 `tasks/<Group ID>/<Task ID>/evidence/`，头部如实填写同一套 `任务组`、`任务 ID` 与 `Base Commit`。

## 回滚点与防脏文件误覆（改前必查）

- 【改前先查状态】改动工作区文件前，先运行 `git status --porcelain` 区分目标文件状态：
  1. **Git 已跟踪且改前干净的文件**：记录改前 `git rev-parse --short HEAD`，回滚走 `git restore --source=<HEAD> -- <文件>`（或 `git restore <文件>`），**无需手工复制到 `archive/`**。
  2. **改前已有未提交修改的脏文件 / 未跟踪已有文件 / 非 Git 目录文件 / 工作区外文件**：**改动前必须先复制到 `.worktrace/<executor>/archive/<Group ID>/<Task ID>/<主题>/`** 留改前原始快照，防止回滚时用 `git restore` 误毁用户原有未提交代码。
  3. **本任务新建的文件**：改前不存在无需快照，直接在记录中列出新建文件清单；回滚方式为删除本任务新建的该文件（`rm <新文件>`，严禁对其误用 `git restore`）。
- 【路径保留】工作区内快照保持相对路径；工作区外文件按绝对路径镜像到同目录 `external/`（Windows 盘符写成 `external/C/`）；同一任务多次改动沿用同一份改前快照，不同任务各用独立目录。
- 【回滚须授权】记录回滚命令属于免授权准备，但**实际执行回滚属于写动作，必须先获宿主授权，严禁擅自回滚**。

## 删除边界与多会话接手

- **可删**：已 `closed` 或 `abandoned` 的任务目录、对应已关单任务的 `archive/` 副本、`.tmp/`。
- **严禁删**：活跃任务目录、其证据与改前快照，以及**其他执行器目录**（`.worktrace/<other-executor>/`）。
- **删后登记**：在 `.worktrace/<executor>/trace.md` 按 8 列格式追加一行（保留原任务组、任务 ID、Base Commit，状态为 `delete`，一句话以 `delete ` 开头）；**回滚说明涉及 `trace.md` 时，一律写“追加 `delete` 清理记录行”，严禁写“删除 `trace.md` 历史行”**。
- **`.worktrace/` 之外的删除**：一律遵守宿主高危删除授权流程。
- **多会话接手**：接手其他会话任务时，在任务 `trace.md` 或 `simple-tasks.md` 记一行 `接手 <Task ID>（组 <Group ID>），来自 <原会话id>`。

## 硬约束

- 过程产物进 `<repo>/.worktrace/<executor>/`，交付物放用户指定路径，两者不混放。
- `.worktrace/` 绝不得提交到版本库：在 Git 仓库建立 `.worktrace/` 目录前，**先通过 `git rev-parse --git-path info/exclude` 解析真实本地忽略文件路径**（兼容子模块与 linked worktree，必要时先建父目录）——已有 `.worktrace/`（及 DSH 下的 `.dsh-code-index/`）则跳过不动，缺失则原子幂等追加写入（不修改受 Git 跟踪的 `.gitignore`，避免弄脏工作区或触发范围越界）；若 `git ls-files .worktrace` 有输出，须经授权执行 `git rm -r --cached .worktrace`，确保最终 `git ls-files .worktrace` 为空。
- `scratch/` 不留存，需要保留的移入 `evidence/` 并登记。
- **机密严禁进入项目 `<repo>/.worktrace/`**：凭据、令牌、密钥统一隔离在宿主本机安全目录或环境变量中，绝不落盘到工作区 `.worktrace/`。
