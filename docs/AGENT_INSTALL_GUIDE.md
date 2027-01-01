# MaesGate 自动化安装指南（AI Agent & 人类通用）

> 适用对象：**空白环境全新安装**（若本机曾安装过旧版 TaskHub V1 请先按 [TASKHUB_UNINSTALL_GUIDE.md](./TASKHUB_UNINSTALL_GUIDE.md) 彻底卸载；若曾安装过旧版 MaesGate V2 请先按 [MAESGATE_V2_UNINSTALL_GUIDE.md](./MAESGATE_V2_UNINSTALL_GUIDE.md) 彻底卸载并清零，再执行本指南）。
> 架构原则：**服务端**（`maesgate`）与**节点端**（`maesgate-agent`）物理拆包；本地与远端走同一套认证与 API 链路；严禁调用任何外部 shell 安装脚本，所有安装动作均由原生二进制子命令完成。

---

## 一、发布包清单

从发布目录（或 GitHub Release）按当前机器操作系统/架构（`linux-amd64` / `darwin-arm64` / `windows-amd64` 等）下载所需压缩包并先校验 `SHA256SUMS.txt`：

| 压缩包 | 安装机器 | 包含内容 |
|---|---|---|
| `maesgate-server-<ver>-<os>-<arch>.*` | 中心服务端主机（仅需装一台） | `maesgate` 服务端二进制、`manifest.json`、`INSTALL_FOR_AGENT.md` |
| `maesgate-plugin-antigravity-<ver>-<os>-<arch>.*` | Antigravity 架构师机器 | `maesgate-agent`、Antigravity 插件（`plugins/antigravity`）、MCP 配置清单 |
| `maesgate-plugin-dsh-<ver>-<os>-<arch>.*` | DeepSeek Harness 执行器机器 | `maesgate-agent`、DSH 桥接插件与 Skill、profile 软链自动注册 |
| `maesgate-plugin-codex-<ver>-<os>-<arch>.*` | Codex 执行器机器 | `maesgate-agent`、Codex 桥接插件、内置 `maesgate-executor-sdk` 与 Skill |
| `maesgate-plugin-claude-code-<ver>-<os>-<arch>.*` | Claude Code 架构师机器 | `maesgate-agent`、Claude Code Skill 与 MCP 配置清单 |

> 说明：若同一台机器同时运行多个宿主（例如同时装 Antigravity 架构师 + DSH/Codex 执行器），`maesgate-agent` 为系统级单份安装（`~/.local/bin/maesgate-agent`），重复安装不同宿主插件包会自动检测版本并幂等更新，各宿主凭据按 `agent_id` 独立隔离（`0600` 权限），互不干扰。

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
- 部署 Skill 至 `~/.dsh/skills/maesgate`、桥接插件至 `~/.dsh/maesgate/dsh-maesgate-bridge`；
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
- 自动建立 `~/.local/bin/codex-maesgate-bridge` 可执行软链；
- 安全合并 `~/.codex/config.toml` 中的 `[mcp_servers.maesgate]`；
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

---

## 四、节点接入与管理员授权（一次性）

1. **绑定中心服务端地址**：
   - 先查看本机已注册身份，记录对应宿主的 `<agent-id>`：
     ```bash
     maesgate-agent agents
     ```
   - 架构师或执行器节点登记中心 Hub 并建立连接：
     ```bash
     maesgate-agent hub add http://<中心机IP>:7420 --name local
     maesgate-agent connect --agent <agent-id> --hub local
     ```
   - 执行器桥接插件（DSH / Codex）启动后也会自动向 `POST /api/v1/nodes/hello` 报到，并在控制台显示为 **`🔒 未授权`**。
2. **管理员一键授权**：
   - 管理员登录 `http://<中心机IP>:7420`（用户名 `admin`）；
   - 在顶部 **「节点与授权」** 页签（或看板执行器卡片的 **「未授权」** 标签）找到对应节点，点击 **「一键授权」**；
   - 节点实时收到专属 `Node Token`（`mgn_...`）并以 `0600` 权限持久化至 `~/.maesgate-agent/credentials/`，自动变为在线状态。此后每次使用直接生效，无需重复授权。

---

## 五、安装后自检验收清单（AI Agent 必跑）

```bash
# 1. 校验服务端（仅中心机）
maesgate status
# 期望：ok: true, running: true, addr: "0.0.0.0:7420"

# 2. 校验节点端命令与已注册身份
maesgate-agent --version
maesgate-agent agents

# 3. 若安装了 Codex 执行器，验证桥接零手工补链即可运行
~/.local/bin/codex-maesgate-bridge --help

# 4. 若安装了 DSH 执行器，验证 profile 本地软链就位
ls -la ~/.dsh/profiles/*/node_modules/dsh-maesgate-bridge
```

全部命令退出码为 `0` 且输出符合预期，即表示 **MaesGate** 安装完成。
