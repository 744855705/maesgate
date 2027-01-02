# MaesGate 自动化安装指南（AI Agent & 人类通用）

> 适用对象：**空白环境全新安装**（若本机曾安装过旧版 TaskHub V1 请先按 [TASKHUB_UNINSTALL_GUIDE.md](./TASKHUB_UNINSTALL_GUIDE.md) 彻底卸载；若曾安装过旧版 MaesGate V2 请先按 [MAESGATE_V2_UNINSTALL_GUIDE.md](./MAESGATE_V2_UNINSTALL_GUIDE.md) 彻底卸载并清零，再执行本指南）。
> 架构原则：**服务端**（`maesgate`）与**节点端**（`maesgate-agent`）物理拆包；本地与远端走同一套认证与 API 链路；严禁调用任何外部 shell 安装脚本，所有安装动作均由原生二进制子命令完成。

---

## 一、发布包清单

从发布目录（或 GitHub Release）按当前机器操作系统/架构（`linux-amd64` / `darwin-arm64` / `windows-amd64` 等）下载所需压缩包并先校验 `SHA256SUMS.txt`：

| 压缩包 | 支持角色 | 包含内容 |
|---|---|---|
| `maesgate-server-<ver>-<os>-<arch>.*` | 中心服务端主机（仅需装一台） | `maesgate` 服务端二进制、`manifest.json`、`INSTALL_FOR_AGENT.md` |
| `maesgate-plugin-antigravity-<ver>-<os>-<arch>.*` | 架构师（`--role architect`） | `maesgate-agent`、Antigravity 插件（`plugins/antigravity`）、MCP 配置清单 |
| `maesgate-plugin-claude-code-<ver>-<os>-<arch>.*` | 架构师（`--role architect`） | `maesgate-agent`、Claude Code 架构师 Skill 与 MCP 配置清单 |
| `maesgate-plugin-dsh-<ver>-<os>-<arch>.*` | 执行器（`--role executor`）或架构师（`--role architect`） | `maesgate-agent`、DSH 桥接插件与执行器 Skill、架构师 Skill、profile 软链自动注册 |
| `maesgate-plugin-codex-<ver>-<os>-<arch>.*` | 执行器（`--role executor`）或架构师（`--role architect`） | `maesgate-agent`、Codex 桥接插件、内置 `maesgate-executor-sdk`、执行器与架构师 Skill |
| `maesgate-plugin-opencode-<ver>-<os>-<arch>.*` | 执行器（`--role executor`）或架构师（`--role architect`） | `maesgate-agent`、OpenCode 桥接插件（对接 OpenCode v2 HTTP/SSE）、内置 `maesgate-executor-sdk`、执行器与架构师 Skill |

> 角色边界说明：**架构师（Architect）支持全部 5 种宿主**（Antigravity、Claude Code、Codex、DeepSeek Harness、OpenCode）；**执行器（Executor）支持 DeepSeek Harness (DSH)、Codex 与 OpenCode**（自带自动拉起/插话桥接插件）。
> 若同一台机器同时运行多个宿主，`maesgate-agent` 为系统级单份安装（`~/.local/bin/maesgate-agent`），重复安装不同宿主插件包会自动检测版本并幂等更新，各宿主凭据按 `agent_id` 独立隔离（`0600` 权限），互不干扰。

---

## 二、安装 MaesGate 服务端（中心主机）

### 1. 解压并执行原生安装

```bash
# Linux / macOS
mkdir -p /tmp/maesgate-server && tar -xzf maesgate-server-*.tar.gz -C /tmp/maesgate-server --strip-components=1
cd /tmp/maesgate-server
./maesgate install
```

```powershell
# Windows (PowerShell)
Expand-Archive -Path maesgate-server-*.zip -DestinationPath $env:TEMP\maesgate-server -Force
Set-Location (Get-ChildItem $env:TEMP\maesgate-server -Directory | Select-Object -First 1).FullName
.\maesgate.exe install
```

### 2. 启动服务端并确认监听状态

```bash
maesgate up
maesgate status
```

- 默认监听地址为 **`0.0.0.0:7420`**（同时支持本机与局域网/远端浏览器及节点接入；如需修改可通过 `MAESGATE_ADDR` 环境变量指定）。
- 数据目录默认位于 `~/.maesgate/`（包含 `maesgate.db`、Managed Git 裸仓目录 `git/repos/`、Helper 留痕目录 `helper/runs/`）。

### 3. 首次打开 Web 控制台设置唯一管理员密码

1. 在本机或远端浏览器访问：`http://<中心机IP>:7420`（本机也可访问 `http://127.0.0.1:7420`）。
2. 首次打开会自动弹出 **「首次初始化管理员密码」** 门禁：
   - 用户名固定为唯一管理员 **`admin`**（不做多用户与菜单权限）；
   - 输入 6 位以上密码并确认，点击 **「设置密码并登录」**。
3. 初始化完成后自动进入控制台，后续每次从任意终端打开页面均需使用 `admin` + 密码登录。

---

## 三、安装节点插件（按宿主任选一个或多个）

> AI Agent 执行规则：解压对应宿主的插件包后，进入解压根目录，**直接运行包内自带的 `./maesgate-agent install`**（不要手工复制文件或手工建软链）。

### 3.1 Antigravity（架构师）

```bash
mkdir -p /tmp/maesgate-antigravity && tar -xzf maesgate-plugin-antigravity-*.tar.gz -C /tmp/maesgate-antigravity --strip-components=1
cd /tmp/maesgate-antigravity
./maesgate-agent install --plugin . --role architect
```

安装器自动完成：
- 安装/更新 `~/.local/bin/maesgate-agent`；
- 部署插件至 `~/.gemini/config/plugins/maesgate`；
- 安全合并 `~/.gemini/settings.json` 中的 `maesgate` MCP 服务器条目；
- 在 `~/.maesgate-agent/` 注册 `antigravity` 架构师身份。

### 3.2 DeepSeek Harness / DSH（执行器）

```bash
mkdir -p /tmp/maesgate-dsh && tar -xzf maesgate-plugin-dsh-*.tar.gz -C /tmp/maesgate-dsh --strip-components=1
cd /tmp/maesgate-dsh
./maesgate-agent install --plugin . --role executor
```

安装器自动完成：
- 安装/更新 `~/.local/bin/maesgate-agent`；
- 部署执行器 Skill 至 `~/.dsh/skills/maesgate-executor`（架构师角色部署统一架构师 Skill 至 `~/.dsh/skills/maesgate`，`/maesgate` 全端语义一致）、桥接插件至 `~/.dsh/maesgate/dsh-maesgate-bridge`；
- 自动向 `~/.dsh/profiles/web/package.json` 与 `~/.dsh/profiles/desktop/package.json` 写入 `dsh-maesgate-bridge` 依赖与 bundle；
- **离线自动创建** `~/.dsh/profiles/<profile>/node_modules/dsh-maesgate-bridge` 本地软链（无需 `pnpm` 联网）；
- 写入 `~/.dsh/maesgate/mcp.json` 并注册 `dsh` 执行器身份。
- 安装后重启 DSH Web / Desktop 进程以加载桥接插件。

### 3.3 Codex（执行器）

```bash
mkdir -p /tmp/maesgate-codex && tar -xzf maesgate-plugin-codex-*.tar.gz -C /tmp/maesgate-codex --strip-components=1
cd /tmp/maesgate-codex
./maesgate-agent install --plugin . --role executor
```

安装器自动完成：
- 安装/更新 `~/.local/bin/maesgate-agent`；
- 部署 Skill 至 `~/.codex/skills/maesgate-executor`；
- 部署桥接至 `~/.codex/maesgate/codex-maesgate-bridge`，同时部署运行时依赖至 `~/.codex/packages/maesgate-executor-sdk`；
- 统一通过 `maesgate-agent bridge up --host codex`（及 `status` / `down`）管理执行器启停，不再在 `~/.local/bin/` 额外维护独立软链；
- 安全合并 `~/.codex/config.toml` 中的 `[mcp_servers.maesgate-executor]`（架构师角色为 `[mcp_servers.maesgate]`，Skill 统一为 `~/.codex/skills/maesgate`）；
- 注册 `codex` 执行器身份。

### 3.4 Claude Code（架构师）

```bash
mkdir -p /tmp/maesgate-claude && tar -xzf maesgate-plugin-claude-code-*.tar.gz -C /tmp/maesgate-claude --strip-components=1
cd /tmp/maesgate-claude
./maesgate-agent install --plugin . --role architect
```

安装器自动完成：
- 安装/更新 `~/.local/bin/maesgate-agent`；
- 部署 Skill 至 `~/.claude/skills/maesgate`；
- 安全合并 `~/.claude.json` 中的 `maesgate` MCP 服务器条目并注册 `claude-code` 架构师身份。

### 3.5 OpenCode（执行器 / 架构师）

```bash
mkdir -p /tmp/maesgate-opencode && tar -xzf maesgate-plugin-opencode-*.tar.gz -C /tmp/maesgate-opencode --strip-components=1
cd /tmp/maesgate-opencode
# 作为执行器安装（自动部署 opencode-maesgate-bridge 与执行器 SDK）：
./maesgate-agent install --plugin . --role executor
# 或作为架构师安装（与执行器完全隔离共存）：
./maesgate-agent install --plugin . --role architect
```

安装器自动完成：
- 安装/更新 `~/.local/bin/maesgate-agent`；
- 执行器角色部署原生自动启动插件至 `~/.config/opencode/plugins/opencode-maesgate-bridge.ts`、Skill 至 `~/.config/opencode/skills/maesgate-executor`、桥接至 `~/.opencode/maesgate/opencode-maesgate-bridge`、SDK 至 `~/.opencode/packages/maesgate-executor-sdk`；
- 架构师角色部署统一架构师 Skill 至 `~/.config/opencode/skills/maesgate`（`/maesgate`）；
- 安全合并 `~/.config/opencode/opencode.json` 中的 `mcp.maesgate`（架构师）/ `mcp.maesgate-executor`（执行器），不覆盖已有 MCP 项；
- 打开 OpenCode（Desktop 或 CLI）时原生插件会自动向本机 `maesgate-agent` 报到在线；无界面服务器场景也可使用统一命令 `maesgate-agent bridge up --host opencode` 手动拉起。

---

## 四、启动本机网关、绑定 Hub 与管理员授权（一次性）

> 统一链路：**本机客户端（DSH / Codex / Antigravity / Claude Code）只连本机 `maesgate-agent`** → **`maesgate-agent` 绑定并连接 MaesGate Hub** → **Hub 管理员一键授权** → **任务系统可见并可调度**。未绑定 Hub 时绝不会默认连向本机或任何远端 Hub。

1. **启动本机 `maesgate-agent` 网关并打开本机设置页**：
   ```bash
   maesgate-agent up
   maesgate-agent ui
   ```
   - `maesgate-agent up` 在后台常驻运行本机网关（默认 `127.0.0.1:7421`），所有本机运行中的客户端会自动注册到本机 `maesgate-agent`；
   - 打开 `maesgate-agent ui` 后，**「在线客户端」** 页签会立刻列出本机已连上的客户端（如 DSH Web、DSH Desktop、Codex、Antigravity）；未绑定 Hub 时显示为 **「已连本机 · 未绑定 Hub」**。
2. **在 `maesgate-agent` 中绑定 Hub**：
   - 在本机设置页顶部 **「Hub 绑定」** 卡片输入中心机地址（如 `http://<中心机IP>:7420`）与别名完成绑定（也可命令行执行 `maesgate-agent hub add http://<中心机IP>:7420 --name local`）；
   - 绑定后，`maesgate-agent` 会自动将所有已连本机的客户端向该 Hub 报到，并在设置页显示为 **「已连本机 · 待 Hub 授权」**。
3. **在 MaesGate 控制台一键授权**：
   - 管理员登录 `http://<中心机IP>:7420`（用户名 `admin`）；
   - 在 **「节点与授权」** 中找到待授权客户端，点击 **「一键授权」**（未授权的客户端对任务系统完全不可见）；
   - 授权完成后，`maesgate-agent` 自动接收并保存专属 `Node Token`（`0600` 权限于 `~/.maesgate-agent/credentials/`），将客户端升级为 **「已授权在线」** 并接入任务系统。此后每次启动自动生效，无需重复授权。

---

## 五、安装后自检验收清单（AI Agent 必跑）

```bash
# 1. 校验服务端（仅中心机）
maesgate status
# 期望：ok: true, running: true, addr: "0.0.0.0:7420"

# 2. 校验本机节点网关与版本
maesgate-agent --version
maesgate-agent status

# 3. 若安装了 Codex / OpenCode 等桥接执行器，验证统一桥接入口可识别
maesgate-agent bridge list
maesgate-agent bridge status --host codex --dry-run

# 4. 若安装了 DSH 执行器，验证 profile 本地软链就位
ls -la ~/.dsh/profiles/*/node_modules/dsh-maesgate-bridge
```

全部命令退出码为 `0` 且输出符合预期，即表示 **MaesGate** 安装完成。
