# MaesGate

> **Maestro + Gate** — 纯多节点智能体任务调度与代码交付系统：以节省高端模型额度、保护高端模型上下文干净为核心目标，由架构师负责需求评估、拆解、关键契约把关、Wave 级汇总审批与精细终验，把可拆分的开发、机械测试、自动修复与全量语义验收下沉给执行器与确定性命令。
>
> 全部架构与业务流程的唯一权威规格书：[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)。

---

## 核心特性

- **物理拆包双命令（唯一客户端入口）**：
  - **`maesgate`（中心服务端 / 管理员运维）**：部署于中心主机，默认监听 `0.0.0.0:7420`，承载 Web 控制台、SQLite 真值源、SSE 持久事件流、Managed Git 项目级裸仓与 Helper Broker；不直接读写节点业务仓库磁盘。
  - **`maesgate-agent`（唯一交互入口）**：系统级单份安装（`~/.local/bin/maesgate-agent`），同机多宿主（架构师 / 执行器）共用同一二进制，统一承载 CLI + MCP + SSE 监听 + 本地探针 + 9 类机械操作 + 原子 Git；按 `agent_id` 隔离 `0600` `Node Token`。
- **四层层级：Group → Stage → Wave → Task**：
  - **Group** 拥有唯一只读 `base`、唯一总分支 `group` 与最终唯一 `merged`；
  - **Stage** 首次从 `staged → running` 时写死唯一 `stage_base_sha`（修复启动不重算），进入 `verifying` 时执行三阶全量验收；
  - **Wave** 是纯角色并行栅栏（纯架构师 Wave 固定 1 任务 / 纯执行器 Wave 固定单台 `wave_executor`，严禁混排）；
  - **Task** 是最小执行单元，区分 `assignee_role=executor` 与 `assignee_role=architect`。
- **纯多机架构，零单机模式**：即使服务端、架构师与执行器同机，也 100% 走远端网络协议链路；彻底移除单机模式与共享任务文件流。
- **工作区去路径化与人工建仓闸门**：跨机不依赖绝对路径，仅校验 Git 根目录 + 目录基名 + 脱敏归一化远端 URL；缺失直接打回 `blocked_workspace`，必须由人工修好后在控制台点击「继续」复检通过才下发。
- **本地 Git 零侵入 + `info/exclude` 零脏区**：创建 `.worktrees/<gid>/<tid>` 与 `.worktrace/` 前由 `maesgate-agent` 经 `git rev-parse --git-path info/exclude` 原子幂等写入忽略项；**绝不修改受跟踪 `.gitignore`，绝不触碰真实远端 `origin`**。
- **项目级 Managed Git 裸仓 + 全 Ref 级 `pre-receive` 权限矩阵**：`base` 只读不可改不可删，`group` 与 `merged` 仅由 Hub 内部进程 CAS 推进，任务/冲突/修复分支须持绑定 `(session_id, lease_epoch)` 的一次性审批凭据，服务端重算 diff 强检 `approved_scope` 与敏感黑名单。
- **双闸门 + 三阶全量验收**：
  - **Gate 1（方案审批）**：`submit-plan` 经机械预检（路径真实性、敏感黑名单、`proposed_files` 重叠预警、非空验证命令）后按 Wave 聚合 `approve-plan --batch`；未获一次性 `approval_id` 严禁改代码。
  - **Gate 2（终验与合并）**：执行器本地 `.worktrees/<gid>/<tid>` 隔离施工 → `submit-verify` 本地与服务端双硬门禁 + 自动实跑批准测试命令 + 规范提交推送 → Hub 机械合并到 Wave 暂存分支（真冲突由同台执行器持 `conflict_approval_id` 解决并复测）→ 架构师 1 轮 `approve-wave` 经 CAS 推进 `group`。
  - **Stage 三阶验收**：① `run-stage-checks` 在干净 `.worktrees/<gid>/verify-<sid>` 跑全量测试 + 0 Token 静态门禁，失败自动归因并签发排除测试与测试配置的受限 `repair_approval_id` 自动派修（最多 2 轮）；② 强制只读 `helper_review` 全量语义验收（必带 `reviewed_commit_sha`）；③ 架构师 `seal-stage`（CAS 硬校验 `reviewed_commit_sha == last_verified_group_sha == group HEAD`）。
- **0 Token `merged` 与架构师本地收口面板**：大组全部 Stage `done` 后进入 `ready_to_merge`，由人工在 Web 控制台点击「合并」，Hub 纯命令以 `base + group → merged` 0 Token 产出；随后面板展示未收口大组列表与三种分场景命令（`git apply-merged <gid> --mode merge|fetch-only|diff`，`merge` 执行时现场二次复检干净度与分支）；大组进入终态时同事务入队带签名清理作业，各节点以 `git cleanup-group` 删 `.worktrees/<gid>` 并回传持久 ACK（离线节点上线自动补清）。
- **执行会话单活租约与严格状态机**：会话绑定 `(session_id, lease_epoch, executor_id, lease_ttl)`；`send --interrupt` 保持 `in_progress` 不转 `manual_hold`；持久意图日志 + 幂等键 + SQLite 持久事件表（`group_seq`）保证崩溃重启前滚与断网重连零丢唤醒；仅 9 类语义事件唤醒架构师，绝不轮询、绝不向运行中的执行器询问进度。
- **分阶段 Helper 路由**：保留 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage` 四个只读/只测工具与 `~/.maesgate/helper/runs/` 集中留痕。建大组前无全局或默认路由，每次显式选定在线已授权执行器/模型/推理强度；建大组后（含 Stage 二阶验收）沿用大组默认绑定，强制只读无 push 权限。
- **认证、长会话与 Web 控制台**：单管理员 `admin` 首次设密、HttpOnly Session Cookie + `X-CSRF-Token`、**30 天滑动长会话**（活跃自动续期）；保留 `core/web/` 内嵌单页架构与 **3 套官方前端主题模板**（`maesgate-paper`、`maesgate-studio`、`maesgate-terminal`，见 [docs/THEME_SPEC.md](docs/THEME_SPEC.md)）；新增双端实时状态中心（`connected_watching`/`active`/`offline`、`running`/`waiting_gate`/`succeeded`/`failed`/`stalled`/`offline`）、确定性恢复提示词、离线清理队列可视化与本地收口面板。
- **常驻编码标准与工作留痕**：权威源收敛于 `shared/standards/`，由 `scripts/sync-standards.sh` 同步至全端 `code-advice`（常驻层 + 最多 2 页二跳子页）与 `worktrace`（`.worktrace/<executor>/`，MaesGate 托管任务仅用 `.worktrace/<executor>/evidence/` 暂存长日志）。
- **多宿主原生插件**：架构师 — Antigravity、Claude Code；执行器 — DeepSeek Harness (DSH)、Codex（桥接插件经共享 `packages/maesgate-executor-sdk` 统一复本机 `maesgate-agent` 预 `claim` 上下文注入）。

---

## 快速开始

> 所有安装与卸载文档均面向 **AI Agent 直接执行** 与 **人类阅读操作** 双重优化，严禁使用外部 shell 安装脚本，全部由原生命令完成。

1. **全新空白环境安装**：直接阅读或交给 AI Agent 执行 [docs/AGENT_INSTALL_GUIDE.md](docs/AGENT_INSTALL_GUIDE.md)（同时内置在每个发布压缩包的 `INSTALL_FOR_AGENT.md` 中）。
2. **从旧版 TaskHub（1.x / 2.0）迁移**：先执行 [docs/TASKHUB_UNINSTALL_GUIDE.md](docs/TASKHUB_UNINSTALL_GUIDE.md) 彻底清零旧版残留，再按安装指南部署 MaesGate。

### 中心主机 3 步上线

```bash
# 1. 解压 maesgate-server-<ver>-<os>-<arch>.tar.gz 后原生安装
./maesgate install

# 2. 启动中心服务（默认监听 0.0.0.0:7420）
maesgate up
maesgate status

# 3. 浏览器打开 http://<中心机IP>:7420，首次为唯一管理员 admin 设置密码并登录（登录态 30 天滑动续期）
```

### 节点主机安装插件并授权

```bash
# 解压对应宿主插件包（antigravity / dsh / codex / claude-code）后执行：
./maesgate-agent install --plugin . --role <architect|executor>

# 登记中心服务 Hub，再用本机注册的 agent_id 建立连接并等待管理员在 Web 控制台一键授权
maesgate-agent hub add http://<中心机IP>:7420 --name local
maesgate-agent agents
maesgate-agent connect --agent <agent-id> --hub local
```

---

## 架构师与执行器工作流速查

| 角色 | 核心命令面 |
|---|---|
| 架构师 | `task create-group --spec -` / `add-stage` / `start-stage` / `executors --online` / `approve-plan --batch` / `approve-wave` / `seal-stage` / `reject-stage` / `resolve-escalation` / `run-stage-checks` / `architect-begin|finish|abort` / `git checkout-verify` / `git apply-merged <gid> --mode merge|fetch-only|diff` / `task watch --once --coalesce` |
| 执行器 | `task task-info` / `claim` / `submit-plan` / `start-execution` / `progress` / `ask` / `submit-verify [--repair]` / `submit-verify` 硬门禁推送 / `git wave-conflict-begin|finish` / `git cleanup-group` / `git merge-context|merge-report` |
| 桥接插件 | 仅经本机 `maesgate-agent` 执行幂等预 `claim` 上下文注入（规格、契约锚点、`coding_profile`、`wave_base`）与单活 `session_lease` 校验；绝不另起第二套 API 栈、绝不暴露 `workspace continue`/`workspace init` |

- 权威规格：`docs/ARCHITECTURE.md` §3（系统拓扑）、§5（四层与 Managed Git）、§6（状态机与三阶验收）、§8（`worktrace` / `code-advice` 与宿主解耦）。
- 架构师 Skill：`plugins/antigravity/skills/maesgate/`、`architect-kit/core/`；执行器 Skill：`dsh-kit/skills/maesgate/`、`executor-kit/skills/maesgate/`。

---

## 从源码构建发布包

支持一键构建全平台（Linux / macOS / Windows，amd64 / arm64）独立发布包与 `SHA256SUMS.txt`：

```bash
# 仅构建当前 Linux amd64 平台（生成 1 个服务端包 + 4 个宿主插件包）
bash scripts/build-release.sh --targets linux/amd64 --out-dir dist/release

# Windows PowerShell
pwsh scripts/build-release.ps1 -Targets windows/amd64 -OutDir dist/release
```

发布产物：
- `maesgate-server-<ver>-<os>-<arch>.*`
- `maesgate-plugin-antigravity-<ver>-<os>-<arch>.*`
- `maesgate-plugin-dsh-<ver>-<os>-<arch>.*`
- `maesgate-plugin-codex-<ver>-<os>-<arch>.*`
- `maesgate-plugin-claude-code-<ver>-<os>-<arch>.*`

---

## 仓库结构

```text
core/
  cmd/maesgate/                 # 中心服务端与管理员运维 CLI
  cmd/maesgate-agent/           # 唯一节点客户端（CLI + MCP + 机械操作 + 原子 Git）
  internal/
    auth/                       # 单管理员认证、30 天滑动会话、Admin Session/CSRF、Node Token、Pairing Code
    dag/                        # Group → Stage → Wave → Task 四层状态机、三阶验收、单活租约、意图日志
    db/                         # SQLite 持久化层、持久事件表（group_seq）与清理队列
    helper/                     # Helper Broker、分阶段路由、防污染快照与服务端留痕
    mgit/                       # 项目级 Managed Git 裸仓、全 Ref 级 pre-receive 守卫与 CAS
    notify/                     # 单向出站推送通知引擎（含企业微信等）
    server/                     # Hub HTTP/SSE API、双端实时状态中心、预检与梯度恢复器
  web/                          # 内嵌 Web 控制台（3 套主题、四层层级视图、本地收口面板、清理队列）
packages/
  maesgate-executor-sdk/        # 通用执行器桥接 SDK（预 claim 注入 + session_lease + 三类会话开窗）
plugins/
  antigravity/                  # Antigravity 架构师插件与 Skill（含常驻守则与 worktrace/code-advice）
  dsh-maesgate-bridge/          # DeepSeek Harness (DSH) 执行器桥接插件
  codex-maesgate-bridge/        # Codex 执行器桥接插件
architect-kit/                  # 客户端无关架构师 Skill 套件与适配器契约（interface.schema.json + adapters/）
dsh-kit/ & executor-kit/        # 执行器端 Skill 套件
shared/standards/               # 跨执行器标准唯一源（code-advice / worktrace），由 scripts/sync-standards.sh 分发
scripts/                        # 跨平台发布打包脚本（build-release.{sh,ps1}）与标准同步脚本
docs/
  ARCHITECTURE.md               # 权威架构与全业务流程规格书
  AGENT_INSTALL_GUIDE.md        # 全新安装指南（AI Agent & 人类通用）
  TASKHUB_UNINSTALL_GUIDE.md    # 旧版/新版 TaskHub 彻底卸载指南
  THEME_SPEC.md                 # 前端主题与模板规范
```

---

## 开发与测试

```bash
# 运行 Go 全量竞态测试
cd core && go test -race -count=1 ./...

# 重新构建 DSH 桥接插件产物并校验
node plugins/dsh-maesgate-bridge/scripts/build.mjs

# 同步跨端标准到所有 Skill/Kit
bash scripts/sync-standards.sh
```

---

## License

MIT
