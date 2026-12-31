# MaesGate 纯多节点架构与全业务流程规格书

> **文档状态**：权威架构与业务流程定稿（取代历次 v1.x / 单机 TaskHub / 零散草案）  
> **适用范围**：MaesGate Hub 服务端（`maesgate`）、唯一节点客户端（`maesgate-agent`）、执行器桥接插件（DSH / Codex）、架构师与执行器 Skill、Web 控制台。  
> **关联有效文档**：[AGENT_INSTALL_GUIDE.md](./AGENT_INSTALL_GUIDE.md)（自动化安装）、[TASKHUB_UNINSTALL_GUIDE.md](./TASKHUB_UNINSTALL_GUIDE.md)（旧版卸载）、[THEME_SPEC.md](./THEME_SPEC.md)（前端主题与模板规范）。

### 核心术语约定（全文统一口径）
| 术语 | 精确含义 |
|---|---|
| **大组（Group）** | 顶层交付、默认模型绑定与 Git 收口单元；拥有唯一只读 `base`、唯一总分支 `group`、最终唯一 `merged`。 |
| **阶段（Stage）** | 大组内渐进推进的阶段工作包与验收单元（大组默认含 1 个 Stage，可按需追加）；首次启动锁定唯一 `stage_base_sha`。 |
| **批次（Wave）** | Stage 内的纯角色并行栅栏：纯架构师 Wave（固定 1 任务）或纯执行器 Wave（固定单台 `wave_executor`）。 |
| **任务（Task）** | 最小执行单元，区分 `assignee_role=executor`（执行器）与 `assignee_role=architect`（架构师直出）。 |
| **本地忽略文件** | 经 `git rev-parse --git-path info/exclude` 解析的本机非跟踪忽略文件，绝不修改受跟踪 `.gitignore`。 |

---

## 1. 产品第一性原理与 7 条架构铁律

MaesGate 的本质是一个**以节省高端模型额度、保护高端模型上下文干净为核心目标的多节点智能体任务调度与代码交付系统**：由高端模型（架构师）负责需求评估、拆解、关键契约把关、Wave 级汇总审批与精细终验，将可拆分的开发、机械测试、自动修复与全量语义验收下沉给更快更便宜的模型（执行器 / Helper）以及确定性命令完成。

全系统必须无条件遵守以下 7 条铁律：

1. **先评 ROI，三层最优分工（省额度优先）**：
   - 整体不值得建大组的小需求，由架构师直接完成；
   - 值得建大组的中大型需求，采用**「Helper 查证 + 架构师契约/划算节点直出 + 执行器隔离铺量」**三层分工：建组前只读查证交 **Helper**（人工显式选路由）；高耦合核心契约或沟通税高于直写的小节点由架构师作为单任务纯架构师 Wave 直出并留极简摘要；其余 80–90% 编码、自动修复与全量语义验收下沉给便宜模型。
2. **纯多机架构，零单机模式**：彻底移除单机模式、本地共享目录与本地直连捷径。即使服务端、架构师与执行器位于同一台物理机，也 100% 走远端网络协议链路。
3. **唯一交互入口 `maesgate-agent`**：架构师、执行器及本地桥接插件与 Hub 的全部交互（HTTP API、SSE、Managed Git、MCP、本地探针、机械测试与清理）统一收口至 `maesgate-agent`；`maesgate` 仅作为中心服务端与管理员运维二进制。
4. **工作区去路径化与人工建仓闸门**：跨机严禁依赖绝对路径。仅校验 Git 根目录（`--show-toplevel`）+ 目录名 `folder_name` + 脱敏归一化远端 Git URL（无远端仓库仅限非浅克隆/单根/非空时回退 `repo_fingerprint`）；不要求执行器本机预先存在 `base_commit`；缺失或校验失败直接打回，必须由人工建好后在控制台点击「继续」复检通过才下发。
5. **本地 Git 零侵入 + `info/exclude` 零脏区忽略**：创建 `.worktrees/`、`.worktrace/` 前，由 `maesgate-agent` 经 `git rev-parse --git-path info/exclude` 原子幂等写入本地忽略（绝不修改受跟踪 `.gitignore`）；除人工在架构师本机执行拉回合并命令外，系统不得污染本地现有分支与工作区，且**绝不向项目真实远端推送任何内容**。
6. **四层层级 + 不可变 `base` + 纯角色 Wave 栅栏 + 确定性 `merged`**：Hub 维护项目级裸仓与全 Ref 级 `pre-receive` 权限矩阵；大组 `base` 永远只读不可改不可删；执行器 Wave 固定单执行器，全员过本地门禁后先合并至 Wave 暂存分支（先机械合并、真冲突拉智能体解决并复测），再统一交架构师 1 轮 `approve-wave` 经 Hub CAS 推进 `group`；人工在大组层级点击「合并」由 Hub 纯命令 0 Token 产出 `merged`，经「架构师本地收口面板」落地架构师本机。
7. **机械操作全下沉命令 + 状态严格纯洁 + 持久化零丢唤醒**：全部 9 类机械操作由确定性命令执行（详见 §6.1.2）；**每个状态只做自己的事，终态不可逆**，同大组写操作受大组单写锁、幂等键与持久操作意图日志保护；事件与清理队列持久化入 SQLite，长连接内部静默续连且过滤暂态掉线噪声，**严禁向运行中执行器主动询问进度**。

---

## 2. 边界划分：保留的外围能力 vs 重构的核心链路

### 2.1 明确保留的外围基础设施（零破坏清单）
1. **认证体系与 30 天滑动长会话**：
   - 保留单管理员 `admin` 首次设密、密码登录、HttpOnly Session Cookie + `X-CSRF-Token` 防护、活跃会话查看与吊销；
   - **长登录态滑动续期（Sliding Expiration）**：登录会话默认保存 **30 天（1 个月）**；有效期内任意活跃使用或中途重新登录均刷新过期时间，重新顺延 30 天；
   - 保留节点接入双通道（通道 A：一键审批推送流；通道 B：一次性 Pairing Code 兑换）、`0600` 隔离 `Node Token`、令牌轮换（`rotate`）、吊销（`revoke`）、解绑（`unbind`）以及 `owner_architect` / `executor_id` 作用域隔离。
2. **现有前端架构、主题模板化机制与 3 套现有主题**：
   - 保留 `core/web/` 内嵌单页应用架构（`//go:embed`、`core/web/modules/`、`core/web/sdk/`）；
   - 保留符合 [THEME_SPEC.md](./THEME_SPEC.md) 的主题发现、静态路由与模板化机制，以及现有的 **3 套前端主题模板**（`maesgate-paper`、`maesgate-studio`、`maesgate-terminal`）；
   - 新增控制台能力直接基于现有模块与 3 套主题样式体系增量实现。
3. **Helper 助手控制面（分阶段路由规则）**：
   - 保留 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage` 四个只读/只测工具、服务端 `~/.maesgate/helper/runs/` 集中留痕与 Web 复核页；
   - **建大组前（独立调研/排查）**：保持无全局/默认持久化路由，每次调用由人工/架构师显式选定在线已授权执行器、模型与推理强度；
   - **建大组后（组内辅助与 Stage 二阶全量语义验收）**：直接沿用大组创建时选定的默认执行器与模型配置，强制只读且无 push 权限。
4. **单向出站推送引擎**：
   - 保留 `wecom-webhook`、`wecom-aibot`（含扫码关联，硬编码纯单向禁用入站回复）、`system` 跨平台系统通知、`shell_hook` 及最近 200 条投递台账。
5. **运维、分析、本机设置页与发布体系**：
   - 保留配置热读写、运维日志、`prune`、SQLite `backup`、DAG/Wave 图、`metrics`（新增**架构师唤醒次数、审批轮次与估算输入 Token** 省额度指标）、Diff 视图；
   - 保留 `maesgate-agent ui` 本机设置页、全平台原生 `install`/`uninstall` 与 `scripts/build-release.{sh,ps1}` 构建体系。

### 2.2 重点重构与清理范围
- **彻底收口 `maesgate-agent`**：补齐 §7 全部 CLI/MCP 对称能力，下沉 §6.1.2 全部 9 类机械动作与安全门禁。
- **瘦身 `maesgate`**：删除 `core/cmd/maesgate` 遗留单机任务客户端命令及服务端直接操作节点磁盘（`gitwt`）的逻辑。
- **重构模型、Managed Git 与可靠性底座**：以 `Group → Stage → Wave → Task` 取代旧平级串行任务组与 `frozen` 态；落地项目级裸仓、全 Ref 级 `pre-receive` 权限矩阵、SQLite 持久意图日志与持久事件表、执行会话单活租约、三阶验收与受限自动修复、架构师本地收口面板。
- **清理所有 Skill 与提示词残留**：清除 `.tasks/`、旧 `maesgate watch`、`worktree_path` 跨机直访等单机假设。

---

## 3. 系统拓扑与组件职责

```mermaid
flowchart LR
    subgraph ARCH["架构师主机（操作端 / 高端模型）"]
        A_HOST["架构师宿主<br/>(Antigravity / Claude Code)"]
        A_AGENT["maesgate-agent<br/>(唯一入口: CLI + MCP + 状态探针 + 原子 Git)"]
        A_REPO["本地项目工作区<br/>(规划分支零侵入, info/exclude 零脏区)"]
    end

    subgraph HUB["MaesGate Hub 中心服务端 (maesgate serve)"]
        AUTH["鉴权与隔离<br/>(Admin 30天滑动会话 / Node Token / Ref ACL / 一次性审批凭据)"]
        CORE["Group→Stage→Wave→Task 调度引擎<br/>+ 大组单写锁 + 严格状态机 + 会话租约 + Helper Broker"]
        STATE["双端状态与持久化中心<br/>(SQLite 意图日志 / 持久事件表 group_seq / 清理队列 ACK)"]
        MGIT["项目级 Managed Git 裸仓<br/>(/git/<project_id>.git + pre-receive 全 Ref 守卫 + CAS)"]
        DB["SQLite 唯一真值源"]
        NOTIFY["单向出站推送引擎"]
        WEB["内嵌 Web 控制台<br/>(保留现有架构与 3 套主题模板)"]
    end

    subgraph EXEC["执行器主机（算力端 / 便宜快速模型）"]
        E_BRIDGE["轻量宿主桥接<br/>(经本机 maesgate-agent 预 claim 开窗/状态回执/急停插话)"]
        E_AGENT["maesgate-agent<br/>(唯一入口: CLI + MCP + 预检 + run-stage-checks + 原子 Git)"]
        E_WT["匹配工作区/.worktrees/<gid>/<tid>"]
    end

    A_HOST <-->|"MCP / CLI"| A_AGENT
    A_AGENT <-->|"HTTP / SSE / Git Smart HTTP"| HUB
    A_AGENT --- A_REPO
    HUB -.->|"控制台按需反查架构师本地 Git 状态"| A_AGENT

    E_BRIDGE <-->|"宿主进程内调用本机 maesgate-agent"| E_AGENT
    E_BRIDGE --- E_WT
    E_WT <-->|"MCP / CLI"| E_AGENT
    E_AGENT <-->|"HTTP / SSE / Git Smart HTTP"| HUB
```

> **唯一入口口径**：`E_BRIDGE`（DSH / Codex 桥接插件）仅在宿主进程内收发开窗、插话与终止信号，所有与 Hub 的任务状态、幂等 `claim`、Git 及长连接交互一律复用本机 `maesgate-agent`（同一 `Node Token` 与协议层），绝不另起第二套 API 栈。

---

## 4. 工作区去路径化与本地零侵入纪律

### 4.1 同一工作区的认定与脱敏归一化规则
跨机器严禁传递或依赖绝对路径。Hub 与执行器通过以下**必要条件同时满足**来认定同一项目工作区（确保命中同项目配置与同一记忆库）：
1. **Git 根目录一致**：`git rev-parse --show-toplevel` 与目标工作区根目录完全相等（杜绝嵌套子目录误认外层仓库）；
2. **目录基名一致**：`folder_name`（项目名）一致；
3. **脱敏归一化远端 Git URL 一致**：归一化前**先剥离 `user:token@` 等 userinfo 凭据**（严禁把含令牌 URL 落库或展示到控制台），再去除首尾空白、尾部 `.git`、统一主机名大小写及 `ssh://`/`git@host:org/repo`/`https://host/org/repo` 规范形式；
4. **无远端项目的受限回退**：仅当确认仓库无任何 remote、且为**非浅克隆、非空、单根提交**仓库时，允许回退校验 `folder_name + repo_fingerprint`（有远端时禁止指纹旁路；不满足条件则 fail-closed 提示配置远端）。

- **不要求执行器本机预先存在 `base_commit`**：大组基准由架构师推至 Hub Managed Git，执行器统一从 Hub 拉取基线。

### 4.2 多执行器工作区预检与人工「继续」闭环
1. Stage 启动或派发某执行器 Wave 前，Hub 按 **`(Wave, 目标执行器)`** 粒度并发发起预检。
2. **区分离线与缺失**：
   - 目标执行器不在线 → 预检结果/阻塞原因记 `executor_offline`（非新 Wave 状态，等待上线，不误导人工修工作区）；
   - 目标执行器在线但工作区缺失或校验失败 → **直接打回，不下发、不开窗**，Wave 置 `blocked_workspace`，关联任务保持 `blocked` 并记 `blocked_reason=workspace_preflight`；写入持久事件 `workspace_preflight_failed` 并触发控制台告警与单向通知（纯人工事项，不唤醒架构师；控制台可附只读参考命令，绝不自动替人建仓）。
3. **人工放行权限与原子恢复**：
   - 人工在执行器主机建好/修正工作区后，在 Web 控制台点击**「继续」**（或使用人工管理员凭证执行 `maesgate-agent workspace continue`）；
   - **权限硬约束**：`workspace continue` 仅限已认证 Admin Web 会话（含 CSRF）或人工管理员凭证调用，**严禁 `executor` Node Token 与桥接自动调用**；`workspace init` 仅作为本机人工 bootstrap 工具，不暴露给执行器 MCP/桥接；
   - Hub 复检通过后，在同一 SQLite 事务内原子将 `Wave: blocked_workspace → active`，并仅将 `blocked_reason=workspace_preflight` 的关联任务恢复至 `ready`。

### 4.3 `info/exclude` 零脏区忽略与 `.worktrees/<gid>/` 清理纪律
- **建前原子写 `info/exclude`**：创建 `.worktrees/` 或 `.worktrace/` 前，由 `maesgate-agent` 经 **`git rev-parse --git-path info/exclude`** 解析真实路径（兼容子模块与 linked worktree），自动建父目录并用**文件锁 + 临时文件原子替换**幂等追加 `.worktrees/`、`.worktrace/`（已有不动），绝不修改受跟踪 `.gitignore`。
- **`.worktrees/<gid>/` 按大组隔离且全程保留至大组终态**：
  - 任务施工树：`.worktrees/<gid>/<tid>`
  - Wave 冲突解决树：`.worktrees/<gid>/wave-<sid>-<wave>`
  - Stage 机械验收树：`.worktrees/<gid>/verify-<sid>`
  - 自动修复树：`.worktrees/<gid>/fix-<sid>-<attempt>`（`attempt` 按 Stage 单调递增不复用）
  - 单个任务、Wave 或 Stage 完成后均不删工作树；**仅在大组进入 `merged` 或 `abandoned` 时**，Hub 在同一 SQLite 事务内入队带签名的持久清理作业并异步派发全参与节点（大组终态永不等待离线节点 ACK；各节点清树前先本机确认旧进程退出）。
  - 各节点执行 `maesgate-agent git cleanup-group <gid>` 验签归属后，运行 **`git worktree remove --force` + `git worktree prune`** 并回传持久 ACK；离线节点下次 `connect` 上线自动补清，在线失败按退避重试并支持控制台人工兜底。
- 除人类在架构师本机显式执行拉回合并命令外，系统不得修改本地现有分支指针、不得修改 `origin`、不得向项目真实远端推送任何分支。

---

## 5. 四层任务层级、项目级 Managed Git 与全 Ref 权限闭环

### 5.1 四层层级：大组（Group）→ 阶段（Stage）→ 批次（Wave）→ 任务（Task）
废除旧版平级链表式串行任务组（`parent_group_id` + `frozen`），统一为四层结构：
- **大组（Group）**：唯一 Git 交付、默认模型绑定（`default_executor`、`default_model`、`default_reasoning_effort`）与本地收口单元；拥有唯一只读 `base`、唯一总分支 `group`、最终唯一 `merged`。默认含 1 个 Stage；大组处于 `ready_to_merge` 时可随时 `add-stage` 追加渐进 Stage（删除未启动 Stage 自动回落 `ready_to_merge`）。
- **阶段（Stage）**：渐进工作包与验收单元。**`stage_base_sha` 仅在 Stage 首次从 `staged → running` 启动时写死一次、永不覆写**（修复启动绝不重算，防原改动逃逸语义验收）。
- **批次（Wave · 纯角色阶段栅栏）**：**严禁在同一 Wave 内混排架构师任务与执行器任务**：
  - **纯架构师 Wave**：固定只含 **1 个** `assignee_role=architect` 任务；`architect-finish` 推送 `task/<tid>` 后调用 Hub 控制接口，由 **Hub 内部进程在大组单写锁内 CAS 推进 `group`**（不建 `wave` 暂存分支、不走自我 `approve-wave`）；若触发 `architect-abort --reassign executor`，事务内吊销架构师租约、重置任务为 `executor` 未审批态并绑定 `wave_executor`，整 Wave 转为纯执行器 Wave 回 `staged` 且**必走完整 Gate 1**；
  - **纯执行器 Wave**：同 Wave 全部任务固定绑定**同一台 `wave_executor`**（默认大组 `default_executor`），共享 `wave_base`；全员过 `submit-verify` 并合入 `wave` 暂存分支后，经架构师 1 轮 `approve-wave` 由 Hub CAS 推进 `group` 至唯一 `wave_commit`，再解锁下一 Wave；
  - 建包时可直接指定 `wave: 1, 2, 3`，也可仅写 `depends_on` 由 Hub 按 **`(依赖关系, 角色, wave_executor)`** 自动拓扑分层。
- **任务（Task）**：最小执行单元，分为 `assignee_role=executor` 与 `assignee_role=architect`。

### 5.2 项目级裸仓、主流程与 Hub 服务端 `pre-receive` Ref 权限矩阵

- Hub 按**项目级**维护单一裸仓 `/git/<project_id>.git`；建大组时由架构师侧 `maesgate-agent` 只读读取本机对象库无侵入单向推入（不拉取远端、不碰本地分支）。

```mermaid
flowchart TD
    L0["① 架构师本地规划分支 (dev @ base_commit，零侵入)"]
    L1["② 大组 Base 分支 (refs/heads/maesgate/<gid>/base · 只读不可改不可删)"]
    W1["③ 执行器 Wave k (单执行器 · Gate 1 聚合批审 → 施工 → 本地门禁)"]
    WA["③b 纯架构师 Wave (固定 1 任务 · architect-begin → architect-finish)"]
    WM["④ Wave 暂存分支 (refs/heads/maesgate/<gid>/wave/<sid>/<w>)<br/>先机械合并; 冲突在同台执行器拉 1 次冲突会话+复跑测试 → 架构师 1 轮 approve-wave"]
    L3["⑤ 大组总分支 (refs/heads/maesgate/<gid>/group · 唯一工作资产)"]
    VER["Stage 纯验收态 (verifying)<br/>① 0 Token 机械测试+静态门禁 → ② 只读 helper_review 出报告 → ③ 架构师精验"]
    FIX["校验失败·修改中 (verify_failed_fixing · 单写锁互斥)<br/>子态 auto_fixing: Hub 受限自动派修 (repair/<sid>/<attempt>)<br/>子态 architect_fixing: 架构师补修补 Wave + start-stage"]
    RTM["大组待决策态 (ready_to_merge)"]
    NEXT["add-stage 追加 Stage N+1 (staged → start-stage)"]
    MRG["⑥ 最终合并分支 (refs/heads/maesgate/<gid>/merged)<br/>人工点「合并」→ Hub 纯命令 0 Token 秒出 → merged + 异步全端清树"]
    ABN["人工放弃 (abandoned)<br/>事务内冻结写入+吊销租约 → abandoned + 异步全端清树"]
    PANEL["架构师本地收口面板 (实时探针 + 跨组告警 + 运行时复检)"]

    L0 -->|"create-group"| L1
    L1 --> L3
    L3 -->|"执行器 Wave"| W1
    L3 -->|"纯架构师 Wave"| WA
    WA -->|"architect-finish (Hub CAS 推进)"| L3
    WA -.->|"architect-abort --reassign (重走 Gate 1)"| W1
    W1 -->|"全员过本地门禁"| WM
    WM -.->|"request-rework 作废重建"| W1
    WM -->|"approve-wave (Hub CAS 推进)"| L3
    L3 -->|"下一 Wave"| W1
    L3 -->|"本 Stage 全 Wave 完成"| VER
    VER -->|"第一阶机械/超时失败 或 第三阶 reject-stage"| FIX
    FIX -->|"auto_fixing 干净树复测并入 group / architect_fixing 补 Wave 完成"| VER
    VER -->|"seal-stage → Stage done"| RTM
    RTM -.->|"继续渐进推进"| NEXT
    NEXT -->|"执行器 Wave"| W1
    NEXT -->|"纯架构师 Wave"| WA
    RTM -->|"人工点击「合并」"| MRG
    RTM -.->|"abandon-group"| ABN
    MRG --> PANEL
    PANEL -.->|"人工决定何时推远端"| ORIGIN["项目真实远端 origin"]
```

**Hub 服务端 `pre-receive` Ref 权限矩阵（服务端强制，绝不依赖客户端自觉）**：

| Ref 模式 | 允许写入主体 | 允许操作与强制校验 |
|---|---|---|
| `refs/heads/maesgate/<gid>/base` | 仅建组时架构师 Node Token | 仅允许**创建一次**；永远禁止更新（含快进/强推）与删除 |
| `refs/heads/maesgate/<gid>/group` | 仅 Hub 内部进程 | 服务端 CAS 更新；禁止任何客户端（含架构师与执行器）直推与删除 |
| `refs/heads/maesgate/<gid>/merged` | 仅 Hub 内部进程 | 仅在 `ready_to_merge → merged` 时创建一次；禁止覆盖与删除 |
| `refs/heads/maesgate/<gid>/task/<tid>` | 执行器任务仅限绑定执行器 Token；架构师任务仅限归属架构师 Token | 执行器须持绑定当前 `(session_id, lease_epoch)` 的有效一次性 `approval_id`，**服务端重算 diff 强制校验 `approved_scope`** 与敏感黑名单；架构师 Token 仅可写归属本人的 `assignee_role=architect` 任务（检凭据/大文件）；禁止跨任务写与删除 ref |
| `refs/heads/maesgate/<gid>/wave/<sid>/<w>` | 仅 Hub 内部或带有效 `conflict_approval_id` 的同 Wave 执行器 | 冲突推送须校验一次性 `conflict_approval_id`（绑当前会话与 `lease_epoch`）；服务端校验 diff 严格落在 Wave `approved_scope` 并集内且**未触碰测试文件及测试运行器/构建测试配置** |
| `refs/heads/maesgate/<gid>/repair/<sid>/<attempt>` | 仅带有效 `repair_approval_id` 的目标执行器 | 校验绑定 Stage/attempt/会话/epoch/TTL/单次消费；服务端校验 diff 严格落在 `stage_base_sha..group` 非测试业务文件白名单内且**未触碰测试文件及测试运行器/构建测试配置** |
| 其他任意 Ref | 一律拒绝 | 拒绝未知 ref、禁止任意客户端删除受控 ref |

### 5.3 Web 控制台「架构师本地收口面板」（独立功能块）
大组进入 `merged` 后，详情页渲染独立的本地收口区块：
1. **资产信息与跨大组顺序告警**：展示 `refs/heads/maesgate/<gid>/merged`、Commit SHA、相对只读 `base` 的变更文件数与完整 Diff 入口；若同一项目存在多个尚未落盘的 `merged` 大组，醒目列出未收口列表并提示建议合并顺序。
2. **架构师本机实时状态探针**：经架构师 `maesgate-agent` 查询在线状态、当前分支、相对 `base_commit` 状态及工作区干净度（`info/exclude` 零系统假脏区）。
3. **分场景复制命令与运行时二次复检**：
   - **选项 1（本机干净且未分叉时展示）**：`maesgate-agent git apply-merged <gid> --mode merge`——**命令执行时在本地现场二次复检工作区干净与当前分支**，若用户在复制后改动了工作区或切了分支，命令硬拒绝 merge 并提示改用选项 2；
   - **选项 2（默认安全·有变化或脏区时强制推荐）**：`maesgate-agent git apply-merged <gid> --mode fetch-only`（仅拉取为独立本地分支 `maesgate-merged/<gid>`，不碰当前工作区）；
   - **选项 3（审查优先）**：`maesgate-agent git apply-merged <gid> --mode diff`。

---

## 6. 严格状态机、持久化可靠性、三阶验收与机械下沉清单

### 6.1 严格状态机与跨存储可靠性协议
**硬原则：每个状态只做自己的事，终态（`done / merged / abandoned`）绝对不可逆；同一大组的写操作（合并、`add-stage`、`delete-stage`、推进 `group`、`auto_fixing` vs `architect_fixing`）受大组单写锁与 SQLite 事务保护。**

#### 6.1.0 四层状态与合法转移表

| 层级 | 状态集合 | 合法转移与前置约束 |
|---|---|---|
| **大组 Group** | `staged`、`active`、`ready_to_merge`、`merged`、`abandoned` | • `staged` →（首次 `start-stage`）→ `active`；仅 `staged` 允许 `delete-group`。<br>• `active` →（全部 Stage `done`）→ `ready_to_merge`。<br>• `ready_to_merge` →（人工「合并」）→ `merged`；或（`add-stage`）→ `active`（删未启动 Stage 自动回 `ready_to_merge`）。<br>• 任一非终态 →（`abandon-group`：事务内冻结写入、吊销全部租约与未消费凭据、立即置 `abandoned` 并同事务入队异步持久清理作业，绝不等离线 ACK）→ `abandoned`。<br>• `merged` / `abandoned` 终态禁止任何回写。 |
| **阶段 Stage** | `staged`、`running`、`verifying`、`verify_failed_fixing`、`done` | • `staged`（仅此态允许自由增删改初始任务/Wave，未启动可 `delete-stage`）→（首次 `start-stage`，写死唯一 `stage_base_sha`）→ `running`。<br>• `running` →（全部 Wave `done`）→ `verifying`。<br>• `verifying`（纯验收态，禁改代码/禁建任务）→（`seal-stage` 且 CAS 校验 `reviewed_commit_sha == last_verified_group_sha == group HEAD`）→ `done`；或（第一阶真实测试/超时失败 或 第三阶 `reject-stage`）→ `verify_failed_fixing`。<br>• `verify_failed_fixing` 两子态严格互斥：<br>&nbsp;&nbsp;1. `auto_fixing`（第一阶自动派修）：推 `repair` 后在干净 `verify-<sid>` 复测通过并 CAS 快进 `group` → 自动重进 `verifying` 二阶；超限（2 次）或 `scope_exceeded` 转 `architect_fixing` 并唤醒架构师。<br>&nbsp;&nbsp;2. `architect_fixing`：允许**追加新修补 Wave**（不改历史 Wave，不重算 `stage_base_sha`）→ 调 `start-stage` 进入 `running` 执行新 Wave 后自动重进 `verifying`。 |
| **批次 Wave** | `staged`、`blocked_workspace`、`active`、`merging`、`conflict_resolving`、`pending_review`、`blocked_exception`、`done` | • **纯架构师 Wave**（固定 1 任务）：`staged → active → done`（`architect-finish` 经 Hub 内部 CAS 推进 `group`）；`architect-abort --reassign executor` 吊销租约、重置任务为 `executor` 未审批态并转为纯执行器 Wave 回 `staged`（必走完整 Gate 1）。<br>• **纯执行器 Wave**：`staged` →（预检通过）→ `active`；预检工作区缺失 → `blocked_workspace`（`workspace continue` 通过同事务回 `active` 并解锁工作区阻塞任务；节点离线记 `executor_offline` 原因字段）；`active` →（全员过 `submit-verify`）→ `merging`（无冲突直接 `pending_review`，有冲突进 `conflict_resolving` → 解决复测通过进 `pending_review`，连败 2 次进 `blocked_exception` 触发 `wave_merge_escalated`）。<br>• `pending_review` →（`approve-wave`）→ `done`（Hub CAS 推进 `group` 解锁下 Wave）；单任务 `request-rework` 记录意图作废旧 `wave` ref、同 Wave 其余任务回 `awaiting_wave_merge`、Wave 回 `active`。<br>• **`blocked_exception` 退出矩阵（经 `resolve-escalation`）**：<br>&nbsp;&nbsp;① `wave_merge_escalated`：`retry` 重置冲突次数并重签 `conflict_approval_id` 回 `conflict_resolving`；`takeover` 转为架构师接管新单任务纯架构师 Wave。<br>&nbsp;&nbsp;② `task_escalated/cancelled`：`retry` 目标任务回 `ready`/`rework` 且 Wave 回 `active`；`takeover` 取消故障任务并插入后续单任务纯架构师 Wave，原 Wave 合并剩余任务（无剩余直接 `done`）；`skip` 取消故障任务，以 `wave_base` 顺序重合其余未取消任务的 `verified_task_head_sha`（空 Wave 直接 `done`）并显式处置下游依赖。 |
| **任务 Task** | `staged`、`blocked`、`ready`、`planning`、`plan_rejected`、`pending_approval`、`approved`、`in_progress`、`awaiting_wave_merge`、`rework`、`escalated`、`manual_hold`、`cancelled`、`done` | • **正向主链**（无冗余任务级 `pending_wave_review`，由 Wave 态派生）：`staged → blocked`（等前置 Wave 或 `blocked_reason=workspace_preflight`）`→ ready`（前置 Wave `done` 或 `workspace continue` 通过）`→ planning`（`claim`）`→ pending_approval`（`submit-plan`）`→ approved`（`approve-plan`，**执行器 `start-execution` 硬前置不变量**）`→ in_progress`（`start-execution`）`→ awaiting_wave_merge`（`submit-verify` 落库 `verified_task_head_sha`）`→ done`（`approve-wave`）。纯架构师任务：`staged → blocked → ready → in_progress → done`。<br>• **回流与异常边**：`pending_approval → plan_rejected → planning`（修订上限 3 次，超限转 `escalated`）或 `cancelled`；`awaiting_wave_merge → rework`（范围不变由 `request-rework` 原子重签新 `approval_id`，扩范围回 `planning` 重走 Gate 1；`rework → in_progress` 续写 `.worktrees/<gid>/<tid>`，默认返工上限 **3 次** 可配，超限转 `escalated`）；`manual_hold` 仅可由 `staged`/`ready` 进入并由 `release` 恢复原态；`send --interrupt` 保持 `in_progress` 不变态。`done` 终态禁 `rework`/`cancel`/`architect-abort`。 |

#### 6.1.0b 跨存储可靠性、审批凭据与会话租约协议
- **持久意图日志 + 幂等键 + CAS**：所有写命令携带幂等键 `request_id`；跨 SQLite/Git ref 多步变更在 Git CAS 前先于同一 SQLite 事务写**持久操作意图记录（`op_id`、目标 ref、预期旧/新 SHA、目标迁移、待发事件、nonce 预留）**，Hub 启动按未完成意图前滚或安全释放（**严禁泛化盲删 `group` 等受控 ref**）；Wave 合并严格取 `submit-verify` 落库的 `verified_task_head_sha`。
- **SQLite 持久事件表与单调游标**：所有状态迁移与事件写入在**同一 SQLite 事务**内提交，生成全局单调 `group_seq`；`task watch`、`pending-actions` 与控制台恢复提示词全部消费持久游标，Hub 重启或断网重连零丢唤醒。
- **执行会话单活租约与整 Wave 换机**：任务执行绑定唯一 `(session_id, lease_epoch, executor_id, lease_ttl)` 与心跳；租约移交、过期、释放或 `abandon` 时递增 `lease_epoch` 立即作废旧凭据；`reassign-executor` 若换机目标不同于当前 `wave_executor`，原子迁移该 Wave 全部未完成任务至新 `wave_executor` 并执行预检（已完成任务保留已验证提交），同时支持更新大组验收机 `default_executor`（新验收机亦须过预检）。
- **统一错误分类**：全局区分 **基础设施异常**（节点离线/网络断连，不消耗任何重试次数，冷静等待重连）与 **真实执行/代码失败**（测试非 0、命令超时、范围越界、策略拒绝，计入对应上限）。
- **统一一次性审批凭据协议**：`approval_id`（Gate 1 / 返工重签）、`conflict_approval_id`（Wave 冲突）、`repair_approval_id`（第一阶自动修复）统一由 Hub 签发，强绑定 **`(gid, sid, wave/tid, session_id, lease_epoch, expected_base_sha, approved_scope, attempt, ttl, one_time_nonce)`**，支持本地 `maesgate-agent` 实时验签与服务端单次消费审计；TTL 从 `start-execution` 起算并随活跃租约心跳自动续期；nonce 幂等键为 `(nonce, ref, new_sha)`（同一提交的网络重推幂等放行）；`request-rework` / `resolve-escalation(retry)` 在范围不变时原子签发新凭据，扩范围强制重走 Gate 1。

### 6.1.1 阶段 `verifying` 三阶全量验收流水线
Stage 内所有 Wave 完成后进入 `verifying`（纯验收态，严禁改代码与建任务），按三阶串行执行：
1. **第一阶：机械全量构建/测试 + 0 Token 静态门禁（`run-stage-checks`）**
   - 默认所有 Stage 必填非空 `stage_verify_commands`；仅建 Stage 时显式声明 `docs_only: true` 才可省略（Gate 1 拒绝 `docs_only` 提交非文档 `proposed_files`；运行时若命令为空但实际 diff 含非文档文件，fail-closed 转 `verify_failed_fixing (architect_fixing)` 唤醒架构师）。
   - 非 `docs_only` 时，在 `group.default_executor` 上先**强制重置并清理 `.worktrees/<gid>/verify-<sid>` 到最新 `group` HEAD**（断言 `HEAD == group HEAD`），执行 `stage_verify_commands` 与 **0 Token 静态门禁扫描**（冲突标记 `<<<<<<<`、超大二进制、凭据正则、测试文件及测试运行器/构建测试配置基线哈希一致性）。
   - **节点离线/断网** → 基础设施异常，保持 `verifying` 等重连，不消耗重试。
   - **真实测试失败或命令执行超时**：
     - Hub 纯命令按报错路径自动归因 `suspected_tasks`（0 Token），Stage 转 `verify_failed_fixing (auto_fixing)`；
     - Hub 签发受限 `repair_approval_id`：**`approved_scope` 严格锁死在 `stage_base_sha..group` 非测试业务文件内（默认排除 `*_test.*`、`test/**` 及 `Makefile`/`package.json` 等测试运行器与构建测试配置脚本，物理防绕过测试门禁）**，自动派执行器在 `.worktrees/<gid>/fix-<sid>-<attempt>` 修复（最多 2 轮，基础设施异常不计次）；
     - 需改清单外文件或测试/配置脚本时，执行器立刻回传 `scope_exceeded` + 所需文件清单，跳过剩余重试直接转 `architect_fixing` 并触发 `stage_verify_escalated` 唤醒架构师；
     - 自动修复推 `C_fix` 至 `repair/<sid>/<attempt>` 后，Hub 必须先在**干净 `.worktrees/<gid>/verify-<sid>` 检出断言 `HEAD == C_fix`**，跑一次干净树 `stage_verify_commands` + 静态门禁（确保未依赖未跟踪文件且 `verify-<sid>` 同步至 `C_fix`）；全绿后 CAS 快进 `group` 至 `C_fix` 并锚定 `last_verified_group_sha = C_fix`，直接进入第二阶；连续 2 轮仍失败转 `architect_fixing` 并唤醒架构师。
2. **第二阶：全量语义验收（强制只读 `helper_review`，复用大组选定模型）**
   - 仅在第一阶全绿且 `.worktrees/<gid>/verify-<sid>` 已检出到精确 `group HEAD` 后触发；
   - **强制调用只读 `helper_review`**（无写工具、无 push 凭据、运行在只读 `verify-<sid>`），对照本 Stage 全部目标/AC/`code-advice` 红线审阅 `stage_base_sha..group` 全量 Diff，输出受控结构化 JSON 报告（必带 **`reviewed_commit_sha`** + ≤30 行结论 + `path:line` 指针）；**只出报告交第三阶架构师裁决，不越权直接打回 Stage**。
3. **第三阶：架构师精细终验与封口**
   - 架构师被 `stage_verifying_ready` 唤醒 1 次（载荷含字节上限与指针优先的精简包：测试通过回执、自动修复明细、`diff --stat`、全量语义验收报告）；
   - 确认通过 → `seal-stage <sid>`（事务 CAS 硬校验 **`reviewed_commit_sha == last_verified_group_sha == group HEAD`**）→ Stage `done`；
   - 发现问题 → `reject-stage <sid> --reason "..."` → Stage 进入 `verify_failed_fixing (architect_fixing)`，由架构师补加修补 Wave（执行器 Wave 或单任务纯架构师 Wave）并调 `start-stage` 启动。

### 6.1.2 拆包甜点区与 9 类机械操作全下沉权威清单（唯一真源）
- **拆包甜点区**：单执行器任务聚焦 1 个独立可验职责（推荐 1–8 个文件），单 Stage 推荐 3–6 个任务；建任务显式附契约锚点与 `coding_profile`；架构师直出任务不写 `spec.md`/交付报告/完整 `worktrace`，只留简明摘要并经 Hub 内部 CAS 推进 `group`。
- **9 类确定性机械操作（全部由 `maesgate-agent` / Hub 代码执行，严禁智能体手做）**：
  1. **整组/整阶段原子建包**：`create-group` / `add-stage` 支持 MCP 结构化参数与 CLI stdin（`--spec -`），单命令绑定模型、推只读 `base`、按 `(依赖, 角色, wave_executor)` 拓扑校验、校验非 `docs_only` Stage 必填 `stage_verify_commands`；
  2. **建前原子写 `info/exclude`**：通过 `git rev-parse --git-path info/exclude` + 文件锁原子幂等追加 `.worktrees/` 与 `.worktrace/`；
  3. **Gate 1 机械预检 + `proposed_files` 重叠预警**：`submit-plan` 校验路径真实性、敏感黑名单（`.git/**`、`.env*`、`*.key`、`*.pem`、`.worktrees`、`.worktrace` 与符号链接逃逸解析）及非空验证命令，交叉比对同 Wave 全部待审任务的 `proposed_files` 并在 Gate 1 聚合审阅包标红预警；
  4. **桥接开窗预 `claim` 注入**：桥接经本机 `maesgate-agent` 幂等 `claim` 并将任务规格、契约锚点、`coding_profile` 注入首轮提示；
  5. **双端硬门禁 + 规范提交 + 交验前自动实跑测试**：执行器 `submit-verify` 本地与服务端双重硬检 `approved_scope`、敏感黑名单、大二进制（>5MB）、固定模板生成 Commit Message 与 trailer，自动实跑批准测试命令（普通任务跑 Gate 1 `commands`，`--repair` 跑 `stage_verify_commands`），失败直接本地拒交；架构师 `architect-finish` 执行凭据/大文件硬检（不设 `approved_scope` 自缚）、规范提交与自动回填 SHA/改动文件；
  6. **Wave 级批量聚合唤醒与审阅包硬上限**：`task watch --once` 内部指数退避静默续连（无业务事件不超时空唤醒，暂态掉线仅显示控制台不唤醒架构师），按 `--coalesce`（`1..30` 秒）聚合语义决策事件并附带**硬字节/行数上限 + 截尾日志 + `path:line` 指针**的精简 `review-bundle`；Gate 1 走 `approve-plan --batch`，Gate 2 等 Wave 合并后再 1 轮 `approve-wave`（审批回包自带下一步态势）；
  7. **机械测试 + 0 Token 静态扫描 + 失败自动归因与受限自动派修**：`run-stage-checks` 自动跑测试与静态扫描，失败自动归因 `suspected_tasks` 并签发排除测试与测试配置的 `repair_approval_id` 自动派修（限 2 轮，越界即 `scope_exceeded` 速升，过测后在干净 `verify-<sid>` 复测再进二阶）；
  8. **Wave 机械合并 + 确定性 `merged` 生成**：同 Wave 无冲突合并与大组最终 `base + group → merged` 均由 Hub 纯命令 0 Token 秒完；仅同 Wave 真冲突时签发 `conflict_approval_id` 在同台执行器拉 1 次冲突会话（硬限 Wave 非测试/非测试配置 `approved_scope` 并集 + 自动复跑双方测试，上限 2 次超限转 `blocked_exception` 唤醒架构师）；
  9. **大组终态异步全端清理 `.worktrees/<gid>/`（含离线持久队列）**：大组进入 `merged`/`abandoned` 时同事务入队签名清理作业，各端本机确认旧进程退出后执行 `git worktree remove --force` + `prune` 并回传 ACK。

### 6.2 双端实时状态体系（一等公民）
架构师与执行器的状态精确可见，执行器每步成功/失败均上报回执，恢复提示词由 Hub 确定性模板读取持久 `group_seq` 生成（0 Token）：

| 角色 | 实时状态 | 掉线 / 异常时的控制台能力 |
|---|---|---|
| **架构师** | `connected_watching`（长连接阻塞等待中）<br>`active`（正在审批/验码/处理）<br>`offline`（掉线/未挂监听） | 标红提示「架构师离线，等待接入」+ **「复制架构师恢复提示词」按钮**（内含 GroupID/StageID、待办摘要、持久 `since_seq` 与续挂命令） |
| **执行器** | `running`（施工/规划/冲突合并/自动修复中）<br>`waiting_gate`（等审批/等答复/等 Wave 审核）<br>`succeeded` / `failed` / `stalled` / `offline` | 1. 失败/卡死支持**「推它一下 / 故障重试」**（受单活租约去重保护）；<br>2. 掉线重连后支持**「触发继续」按钮** + **「复制执行器上线/续跑提示词」按钮**兜底（暂态掉线仅显示控制台，不惊动架构师）；<br>3. 节点永久不可用时支持 `reassign-executor` 整 Wave 换机续写 |

### 6.3 交互边界与冷静等待规则
1. **双闸门审批**：Gate 1 经机械预检后按 Wave 聚合 `approve-plan --batch`；Gate 2 经 `submit-verify` 硬门禁后先合并至 Wave 暂存分支再 1 轮 `approve-wave`（发现单任务缺陷 `request-rework <tid>` 作废并重建 `wave`，默认连续返工上限 3 次可配，超限转 `escalated`）；彻底移除 `--report <path>` / `--patch <path>`。
2. **禁止询问进度 vs 必须保留的紧急插话**：严禁向正常执行中的执行器询问进度（只读查 Hub `task-info` / `group-info` / `session-state` / `diff`）；仅严重方向偏离或紧急止损时使用 `send`（步骤后读取）、`send --interrupt`（立刻中止当前执行回合并投递急停修正指令，**任务保持 `in_progress`，不转为 `manual_hold`、无需审批弹窗**）或 `cancel`（立即终止任务）。
3. **冷静等待与语义唤醒事件清单**：
   - 架构师用 `maesgate-agent task watch --group <gid> --once` 阻塞等待（无业务事件不超时空唤醒，短暂抖动本机指数退避静默重连，仅在语义决策事件或断连超 `--reconnect-grace`（默认 `300s`）时返回；`--coalesce` 范围 `1..30` 秒；退出码：`0` 收到事件、`125` 断连超宽限、`1` 参数或鉴权错误）；
   - **语义唤醒事件清单**（纯人工修工作区的 `workspace_preflight_failed` 仅记持久事件、控制台/推送告警与 `pending-actions` 快照，不唤醒架构师）：`plan_batch_ready`、`wave_ready_for_review`、`architect_task_ready`、`stage_verifying_ready`、`stage_verify_escalated`、`wave_exception`、`wave_merge_escalated`、`executor_question`、`task_failed_escalated`；
   - `pending-actions` 仅用于首次接管、掉线恢复或核对漏事件的一次性补收（均源自 SQLite 持久事件表/状态快照），严禁放入定时器或轮询循环；执行器提交计划/提问/交付后同样静默等待零轮询。

---

## 7. `maesgate-agent` 唯一客户端命令面（CLI 与 MCP 同源）

所有架构师、执行器与桥接操作统一收口至 `maesgate-agent`，全部写命令带幂等键 `request_id`，服务端按 Node Token 角色（`architect` / `executor`）与归属强制鉴权：

| 分组 | 核心命令与能力 | 角色约束 |
|---|---|---|
| **节点与守护** | `install` / `uninstall` / `register` / `unregister` / `agents` / `hub add\|list\|use\|remove\|pair\|wait-auth\|test` / `ui` / `connect`（长连接守护：承载状态探针、调度本机 `run-stage-checks` 与 `cleanup-group` 持久队列执行）/ `mcp` | 通用 |
| **大组与阶段** | `task create-group`（MCP 结构化参数 / `--spec -` stdin，绑定组模型+推只读 `base`+初始化 `group`+可选启动）<br>`task add-stage [--docs-only]` / `delete-stage <sid>` / `delete-group <gid>`（仅 `staged`）/ `abandon-group <gid>`（冻结吊销租约→立即 `abandoned`+异步清树）/ `start-stage <sid>`（首次写死 `stage_base_sha`；修复态仅启动新修补 Wave 不重算）/ `seal-stage <sid>`（CAS 检 `reviewed_commit_sha == last_verified_group_sha == group HEAD`）/ `reject-stage <sid>`<br>`task list-groups` / `group-info` / `diff <gid\|sid\|tid>` / `metrics <gid>`（含架构师唤醒次数与估算输入 Token）/ `executors` / `pending-actions` / `reassign-executor`（整 Wave 迁移并支持更新验收机 `default_executor`） | 架构师（查询按作用域隔离） |
| **Wave 与任务双闸门** | `task add-task [--assignee executor\|architect] [--wave N] [--executor <id>] [--coding-profile ...]` / `dispatch` / `task-info` / `claim`（幂等单活租约，返回全规格+契约+`coding_profile`）/ `review-bundle <tid\|wave>`（硬字节上限）<br>`task submit-plan`（机械预检 + `proposed_files` 重叠检测）/ `approve-plan [--batch]` / `reject-plan` / `start-execution`（原子补 `info/exclude`+建 `.worktrees/<gid>/<tid>`）/ `progress`（仅执行器单向状态回执上报）/ `submit-verify [--repair]`（硬检范围/凭据/大文件+自动实跑测试+规范提交推送，越界可报 `scope_exceeded`）/ `approve-wave <sid> <wave>` / `request-rework`（范围不变原子重签 `approval_id`，扩范围重走 Gate 1）/ `resolve-escalation --action retry\|takeover\|skip`（统一裁决任务/Wave 异常与冲突熔断）/ `hold` / `release` / `cancel`<br>`task architect-begin <tid>` / `architect-finish <tid> --summary "..."`（凭据/大文件硬检+推 `task/<tid>` 并调 Hub 内部 CAS 推进 `group`+自动回填 SHA/文件）/ `architect-abort <tid> [--reassign executor]`（改派后必走完整 Gate 1）<br>`task ask` / `questions` / `answer` / `issues` / `session-state` / `send [--interrupt]` | 审批/裁决/插话仅架构师；执行器任务施工/提交/`progress` 仅绑定执行器；纯架构师任务仅归属架构师 Token |
| **Helper 只读/只测** | `helper inspect` / `helper review` / `helper test` / `helper triage`（建组前必填显式执行器/模型/强度；建组后组内与 Stage 二阶验收沿用大组选定模型且强制只读无 push 权限） | 仅架构师（二阶由 Hub 受控触发） |
| **阻塞等待** | `task watch --group <gid> --once [--since-seq N] [--reconnect-grace 300] [--coalesce 10]`（内部指数退避静默续连，无事件不超时空唤醒，`--coalesce` 范围 `1..30` 秒，退出码 `0 / 125 / 1`）<br>`task watch --task <tid> --once [--since-seq N]` | 角色隔离 |
| **工作区、验收与 Git 工具** | `workspace inspect` / `preflight` / `status-probe`；`workspace continue`（**仅限已认证 Admin Web 会话或人工管理员凭证，严禁 executor Token/桥接调用**）；`workspace init`（**仅本机人工 bootstrap，不暴露给执行器 MCP/桥接**）<br>`task run-stage-checks <sid>`（执行器 0 Token 重置 `.worktrees/<gid>/verify-<sid>` 跑全量测试+静态门禁+自动归因 `suspected_tasks`）<br>`git checkout-verify <sid>`（架构师只读检出到 `.worktrees/<gid>/verify-<sid>`，不碰主工作区）<br>`git wave-conflict-begin` / `wave-conflict-finish`（对称两命令：取 `conflict_approval_id` 与冲突上下文 → 建 `.worktrees/<gid>/wave-<sid>-<w>` → 硬检范围/非测试与测试配置+复跑双方测试+推临时引用）<br>`git apply-merged <gid> [--mode merge\|fetch-only\|diff]`（运行时二次复检脏区与分支，安全落盘架构师本机）<br>`git cleanup-group <gid>`（验签 Hub 清理指令，`git worktree remove --force` + `prune` + 回传 ACK） | 零修改受跟踪 `.gitignore`，绝不碰真实远端 |

---

## 8. 跨执行器工作留痕（`worktrace`）、常驻编码原则（`code-advice`）与宿主规则解耦

权威源收敛于仓库 `shared/standards/`，由 `scripts/sync-standards.sh` 分发至全端：

1. **跨执行器工作留痕 `worktrace`（`.worktrace/<executor>/`）**：
   - 取代旧 `dshwork`；按执行器分目录（`.worktrace/dsh/`、`.worktrace/codex/`、`.worktrace/claude/`、`.worktrace/antigravity/`），建目录前通过 `git rev-parse --git-path info/exclude` 原子写入忽略项（不改受跟踪 `.gitignore`），严禁入库、严禁 `.tasks/`；
   - 独立手工任务走完整 `light`/`full` 留痕；MaesGate 托管任务仅用 `.worktrace/<executor>/evidence/` 暂存长日志/截图，避免双写浪费上下文。
2. **双端常驻编码原则 `code-advice`（Always-On 核心 + 按需二跳）**：
   - **常驻层**（~25–30 行）：进入架构师与执行器原生常驻规则位置（`plugins/antigravity/rules/AGENTS.md`、DSH `~/.dsh/AGENTS.md`、`architect-kit/core/rules/coding-standards.md`、`executor-kit/rules/coding-standards.md`）；
   - **二跳层**：复杂任务按 `IF / SKIP` 门控最多读 2 页子页（`stacks/*`、`modes/*`、`references/patterns.md`，`legacy` 与 `refactor` 严格互斥），提交前必过 4 项跨栈 Diff 自检卡；
   - **冲突优先级**：宿主全局安全红线与已获授权清单 > 用户指令 / 上游任务契约与 AC > 编码红线 > 仓库既有风格 > 编码倾向。
3. **宿主全局规则去耦合协议**：
   - 宿主个人全局规则（如 `~/.dsh/AGENTS.md`）保留严格人工手打「执行」闸门，仅保留抽象的三条外部编排器托管豁免条件（受信任桥接带任务前缀 + 加载对应编排器 Skill + 本机编排器 CLI 实时验签一次性审批凭据），绝不硬编码产品子命令或旧 `TaskHub` 名称。

---

## 9. 分阶段重构实施路线图（含故障注入与安全负样本验收）

| 阶段 | 核心目标 | 验收口径（正样本 + 故障/权限负样本） |
|---|---|---|
| **Phase 1：认证长会话 + 四层模型与状态机 + 项目级 Managed Git + 可靠性底座** | 固化 Admin 30 天滑动续期；落地 `Group→Stage→Wave→Task` 完整状态转移表、大组单写锁、持久操作意图日志与幂等键；实现 SQLite 持久事件表（单调 `group_seq`）、持久清理队列与会话单活租约（`session_id` + `lease_epoch`）；升级 `mgit` 为项目级裸仓 + 全 Ref 级 `pre-receive` 权限矩阵 + CAS 更新 + 意图前滚对账；落地纯角色 Wave（纯架构师单任务经 Hub CAS 推进 `group`、`architect-abort --reassign` 必走 Gate 1；纯执行器单执行器合并批审、返工重签凭据与作废重建）、统一一次性审批凭据（绑 `session_id`/`lease_epoch` 与 TTL 租约续期）、三阶验收（显式 `docs_only`、干净树 `verify-<sid>` 复测 `C_fix`、自动修复禁改测试及测试配置、`reviewed_commit_sha == last_verified_group_sha == group HEAD` 三方一致校验）、工作区双重预检（`--show-toplevel` + URL 剥离凭据 + `workspace continue` 仅限人工管理员）。 | `go test -race ./...` 全绿；**负样本必过**：① 客户端直推 `group`/删 `base`/架构师 Token 写执行器 `task/<tid>`/改 `approved_scope` 外文件被 `pre-receive` 拒收；② 旧 `approval_id` 或过期 `lease_epoch` 重放被拒，`request-rework` 签发新凭据正常重推；③ `create-group` / `approve-wave` 中途 kill Hub 重启后按意图日志前滚零丢提交；④ `done`/`merged`/`abandoned` 终态拒接回写，离线节点存在时 `abandon-group` 不死锁；⑤ 自动修复改测试或 `Makefile` 测试脚本被拒并触发 `scope_exceeded`，`verify-<sid>` 必检出至 `C_fix`；⑥ `executor` Token 调 `workspace continue` 被拒，合法人工继续同事务解锁 `blocked` 任务。 |
| **Phase 2：`maesgate-agent` 全量收口 + 9 类机械操作硬下沉 + 清理 `maesgate` 旧单机代码** | 补齐 §7 全部 CLI/MCP 对称命令，落地 §6.1.2 全部 9 类机械下沉（MCP 结构化/stdin 建包、`--git-path info/exclude` 并发原子写、`submit-plan` 敏感黑名单与 `proposed_files` 重叠预警、`submit-verify [--repair]`、`run-stage-checks`、`wave-conflict-begin/finish`、`watch --coalesce` 无事件不空唤醒、`review-bundle` 字节上限、`apply-merged` 运行时脏区复检、`cleanup-group` `worktree remove + prune`）；删除 `core/cmd/maesgate` 旧单机任务客户端与服务端本地磁盘操作。 | 所有动作 100% 经 `maesgate-agent` 完成；并发大组同仓建树不冲突、不改受跟踪 `.gitignore`；`apply-merged --mode merge` 遇临时变脏工作区硬拒绝；离线节点上线自动补清 `.worktrees/<gid>/` 并回传 ACK；零旧 `maesgate` 客户端引用。 |
| **Phase 3：双端实时状态中心 + Web 控制台增量升级（保留 3 套主题）** | 落地双端实时状态机、确定性召回提示词（读持久 `group_seq`）、离线清理队列可视化；在现有 `core/web/` 与 3 套主题下新增：四层层级视图（`verifying` / `verify_failed_fixing` / `blocked_exception`）、工作区缺失拦截与「继续」、双端掉线召回与 `reassign-executor`、架构师本地收口面板（实时探针 + 跨未收口大组提示 + 脏区安全命令）、「架构师独立完成」徽章与 `metrics`（含架构师唤醒次数与估算输入 Token）。 | 3 套前端主题均正常渲染；暂态掉线不误唤醒架构师；多未收口 `merged` 大组面板清晰告警；掉线恢复提示词携带持久 `since_seq` 续接零丢事件。 |
| **Phase 4：桥接插件（预 `claim` 注入）、Skill 与文档全面对齐** | 更新 `dsh-maesgate-bridge`、`codex-maesgate-bridge`（统一经本机 `maesgate-agent` 预 `claim` 注入上下文与单活租约校验）、`plugins/antigravity`、`architect-kit`、`dsh-kit`、`executor-kit` 及 `README.md`（经 `scripts/sync-standards.sh` 分发 `shared/standards/`），彻底消除 `.tasks/`、旧 `maesgate` 与跨机 `worktree_path` 残留，跑通完整多机 E2E 与断网/重启恢复测试。 | 架构师（机 A）↔ Hub ↔ 执行器（机 B）全流程零路径污染、零受跟踪 `.gitignore` 污染、零真实远端触碰，断网重启与双机 E2E 闭环通过。 |
