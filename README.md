# MaesGate

> **Maestro + Gate** — 分布式多智能体编排与双闸门校验控制面。  
> 架构师统筹拆单与双闸门把关，异构执行器在隔离 worktree 中并行施工，所有交互统一收口于 **HTTP API + SQLite + Managed Git**。

---

## 核心特性

- **物理拆包双命令**：
  - **`maesgate`（中心服务端）**：部署于中心主机，默认监听 `0.0.0.0:7420`，承载 Web 控制台、SQLite 真值源、SSE 事件流、Managed Git 裸仓与 Helper Broker。
  - **`maesgate-agent`（节点端）**：系统级单份安装（`~/.local/bin/maesgate-agent`），同机多宿主（架构师 / 执行器）共用同一二进制，按 `agent_id` 隔离 `0600` 独立凭据。
- **本地与远端一套逻辑，零旧版文件交互**：
  - 彻底移除共享 `.tasks/` 文件流与静态双 Token；服务端绝不直接读写节点业务仓库磁盘。
  - 首次打开 Web 控制台（`http://<中心机IP>:7420`）为唯一管理员账号 `admin` 设置密码并登录，随后一键授权接入的架构师与执行器节点（签发 `mgn_...` Node Token）。
- **双闸门交付流水线（Plan Gate + Delivery Verify Gate）**：
  - **Gate 1（方案审批）**：执行器只读规划并提交改动清单、测试命令与回滚方案，未获 `approve-plan` 放行前严禁改代码。
  - **Gate 2（终验与两段式合并）**：执行器在本地 `.worktrees/<task_id>` 隔离施工、推送至 MaesGate Managed Git 任务分支（`refs/heads/maesgate/<group_id>/task/<task_id>`）并提交终验；架构师验收通过后核心自动生成 Stage 1 合并任务，将子任务合入组集成分支 `refs/heads/maesgate/<group_id>/base` 并解锁下游；全部子任务通过后任务组进入 `pending_merge`，由用户在 Web 控制台触发 Stage 2（`POST /api/v1/groups/{id}/git/merge`）把集成分支合入目标分支，执行器完成后销毁临时 worktree。
- **按次显式选定的 Helper 助手**：
  - 无全局/默认路由配置；每次调用 Helper 前必须明确选定在线已授权执行器、模型与推理强度，经 MaesGate 派发，全量留痕集中落盘服务端 `~/.maesgate/helper/runs/`。
- **分级故障介入与梯度自动恢复**：
  - 支持 5 档任务介入（`resume` / `reset` / `reassign` / `hard_block` / `cancel`）与任务组级网络/Provider 梯度探测恢复（`1m → 5m → 10m → 15m → 30m → 60m`），配合单向推送及时告警。
- **多宿主原生插件支持**：
  - 架构师：**Antigravity**、**Claude Code**
  - 执行器：**DeepSeek Harness (DSH)**、**Codex**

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

# 3. 浏览器打开 http://<中心机IP>:7420，首次为唯一管理员 admin 设置密码并登录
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
  cmd/maesgate/                 # 中心服务端与运维 CLI
  cmd/maesgate-agent/           # 节点端 CLI、MCP 入口与原生插件安装器
  internal/
    auth/                       # 单管理员认证、Admin Session/CSRF、Node Token、Pairing Code
    dag/                        # 任务组与子任务 DAG 状态机、双闸门与熔断
    db/                         # SQLite 持久化层与 Schema 迁移
    helper/                     # Helper 中心 Broker、防污染快照与服务端留痕
    mgit/                       # MaesGate Managed Git Smart HTTP 与 pre-receive 守卫
    notify/                     # 单向推送通知引擎（含企业微信等）
    server/                     # HTTP API、SSE 事件总线、分级介入与梯度恢复器
  web/                          # 内嵌 Web 控制台（首次设密/登录门禁、看板、节点授权、Helper 复核）
packages/
  maesgate-executor-sdk/        # 通用执行器桥接 SDK（Node Token 认证 + SSE 订阅）
plugins/
  antigravity/                  # Antigravity 架构师插件与 Skill
  dsh-maesgate-bridge/          # DeepSeek Harness (DSH) 执行器桥接插件
  codex-maesgate-bridge/        # Codex 执行器桥接插件
architect-kit/                  # Claude Code 等架构师 Skill 套件
dsh-kit/ & executor-kit/        # 执行器端 Skill 套件
scripts/                        # 跨平台发布打包脚本（build-release.{sh,ps1}）
docs/
  AGENT_INSTALL_GUIDE.md        # MaesGate 全新安装指南（AI Agent & 人类通用）
  TASKHUB_UNINSTALL_GUIDE.md    # 旧版/新版 TaskHub 彻底卸载指南
```

---

## 开发与测试

```bash
# 运行 Go 全量竞态测试
cd core && go test -race -count=1 ./...

# 重新构建 DSH 桥接插件产物
node plugins/dsh-maesgate-bridge/scripts/build.mjs
```

---

## License

MIT
