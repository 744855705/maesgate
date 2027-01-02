# MaesGate 三平台安装、更新与运维脚本指南

本目录提供 **Linux / macOS / Windows** 一致的安装、升级、执行器部署与交叉编译脚本。

> **说明**：`install.sh` 与 `install.ps1` 内部均已自动执行 `go build` 编译并覆盖安装 `maesgate` 二进制；`plugins/dsh-maesgate-bridge/lib/index.js` 与 `plugins/codex-maesgate-bridge/` 为纯 JS 产物并已随仓更新，拉取代码后无需手动编译。

---

## 目录脚本一览

| 脚本 | 适用平台 | 用途 |
|---|---|---|
| `install.sh` | Linux / macOS | 编译安装 `maesgate`、挂载架构师 Skill（`--architects`）与执行器（`--executors`） |
| `install.ps1` | Windows (PowerShell) | 与 `install.sh` 等价，编译 `maesgate.exe`、挂载目录联接、生成 `codex-maesgate-bridge.cmd` |
| `install-executors.sh` | Linux / macOS | 独立安装执行器（DSH / Codex），不重编 Go 二进制、不触碰架构师 Skill |
| `install-executors.ps1` | Windows (PowerShell) | 与 `install-executors.sh` 等价的 PowerShell 版 |
| `build-all.sh` / `build-all.ps1` | 全平台 | 一次交叉编译 Linux / Windows / macOS(arm64/amd64) 四个二进制与 `SHA256SUMS.txt` |
| `test_scripts.py` | Linux / macOS | 脚本自测（交叉编译与隔离干跑校验） |

---

## 0. 环境前提

- **Go**（用于编译 `maesgate`；默认内置国内友好 `GOPROXY` 回退）
- **Node.js ≥ 20**（用于运行 Codex / DSH 桥接插件）
- **Git**（用于隔离 worktree 与开发集成枝管理）
- **PATH 配置**：
  - Linux / macOS：确保 `~/.local/bin` 在 `PATH` 中（`export PATH="$HOME/.local/bin:$PATH"`）
  - Windows：确保 `%USERPROFILE%\.local\bin` 在用户环境变量 `Path` 中

---

## 1. Linux

### 1.1 首次完整安装（推荐）

```bash
cd /path/to/maesgate

# 可选：先预览安装计划（不编译、不写 $HOME）
bash scripts/install.sh --dry-run --architects all --executors all

# 安装 maesgate + 全部架构师适配器 + DSH & Codex 执行器
bash scripts/install.sh --architects all --executors all

# 仅单独安装执行器（不重编 Go、不碰架构师 Skill）
bash scripts/install-executors.sh --executors dsh,codex
```

### 1.2 DSH 桥接插件首次挂载（使用 DSH 时）

```bash
# Web profile
dsh plugin --profile web add "/path/to/maesgate/plugins/dsh-maesgate-bridge"

# Desktop profile（需先完全退出 DSH Desktop 再执行）
dsh plugin --profile desktop add "/path/to/maesgate/plugins/dsh-maesgate-bridge"
```

> 若插件已添加但未自动启用，请在 `~/.dsh/profiles/<profile>/package.json` 的 `dsh.profile.bundles` 中确认包含 `"dsh-maesgate-bridge"`（或在 DSH 插件管理页启用）。

### 1.3 日常拉代码更新

```bash
cd /path/to/maesgate
git pull
bash scripts/install.sh --architects all --executors all
maesgate down && maesgate up

# 若启用了 Codex 执行器：
codex-maesgate-bridge down && codex-maesgate-bridge up

# 若启用了 DSH 执行器：重启一次 DSH 即可加载新版 dsh-maesgate-bridge
```

---

## 2. macOS

macOS 与 Linux 使用完全相同的 Bash 脚本和命令。

### 2.1 首次完整安装

```bash
cd /path/to/maesgate

# 预览计划
bash scripts/install.sh --dry-run --architects all --executors all

# 完整安装 maesgate + 全部架构师适配器 + DSH & Codex 执行器
bash scripts/install.sh --architects all --executors all

# 仅单独安装执行器
bash scripts/install-executors.sh --executors dsh,codex
```

### 2.2 DSH 桥接插件首次挂载（使用 DSH 时）

```bash
dsh plugin --profile web add "/path/to/maesgate/plugins/dsh-maesgate-bridge"
# 或 Desktop profile（先完全退出 DSH Desktop）
dsh plugin --profile desktop add "/path/to/maesgate/plugins/dsh-maesgate-bridge"
```

### 2.3 日常拉代码更新

```bash
cd /path/to/maesgate
git pull
bash scripts/install.sh --architects all --executors all
maesgate down && maesgate up

# 若启用了 Codex 执行器：
codex-maesgate-bridge down && codex-maesgate-bridge up

# 若启用了 DSH 执行器：重启一次 DSH 即可加载新版 dsh-maesgate-bridge
```

---

## 3. Windows（PowerShell）

除安装脚本改用 `.ps1` 外，安装完成后的 `maesgate` 与 `codex-maesgate-bridge` 命令、参数与运行行为与 Linux / macOS 完全一致（后台子进程均隐藏控制台窗口，不闪黑框）。

### 3.1 首次完整安装

```powershell
cd C:\path\to\maesgate

# 可选：先预览安装计划（不编译、不写 $HOME）
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -DryRun -Architects all -Executors all

# 完整安装 maesgate.exe + 全部架构师目录联接 + DSH & Codex 执行器（含 codex-maesgate-bridge.cmd）
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -Architects all -Executors all

# 仅单独安装执行器（不重编 Go、不碰架构师 Skill）
powershell -ExecutionPolicy Bypass -File .\scripts\install-executors.ps1 -Executors dsh,codex

# 当前会话临时加入 PATH（建议写入系统/用户环境变量持久化）
$env:Path = "$HOME\.local\bin;$env:Path"
```

### 3.2 DSH 桥接插件首次挂载（使用 DSH Desktop 时）

1. 先启动一次 DSH Desktop 完成初始化，并通过菜单安装内置 `dsh` 命令；
2. **从系统托盘完全退出 DSH Desktop**；
3. 在 PowerShell 执行：

```powershell
dsh plugin --profile desktop add "C:\path\to\maesgate\plugins\dsh-maesgate-bridge"
```

> 确认 `%USERPROFILE%\.dsh\profiles\desktop\package.json` 的 `dsh.profile.bundles` 包含 `"dsh-maesgate-bridge"`（或在 DSH 插件管理页启用）。

### 3.3 日常拉代码更新

> **注意**：Windows 不允许覆盖正在运行中的 `maesgate.exe`，更新前请先执行 `maesgate down` 解除文件占用。

```powershell
cd C:\path\to\maesgate
git pull
maesgate down
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -Architects all -Executors all
maesgate up

# 若启用了 Codex 执行器：
codex-maesgate-bridge down; codex-maesgate-bridge up

# 若启用了 DSH Desktop：从托盘完全退出后重开即可生效
```

---

## 4. 三平台统一的常用运维命令

以下 CLI 命令在 Linux / macOS / Windows 上完全相同：

```bash
# MaesGate 守护进程与 Web 看板（http://127.0.0.1:7420）
maesgate up
maesgate status
maesgate ui
maesgate down

# 查看所有在线执行器及其上报的可用模型与推理强度档位
maesgate list-executors --online

# Codex 执行器桥接守护进程（启动前自动执行 codex app-server initialize 预检，杜绝假在线）
codex-maesgate-bridge up                 # 静默后台启动（默认不自动打开 Codex 桌面端）
codex-maesgate-bridge up --launch-app    # 可选：启动时顺带打开 Codex 桌面端
codex-maesgate-bridge status             # 查看 PID、日志路径与 MaesGate 在线注册状态
codex-maesgate-bridge down               # 停止后台守护进程
codex-maesgate-bridge --help             # 查看全部参数（--executor-id / --sandbox / --app-cmd 等）
```

### 双身份 Skill 挂载路径（语义统一、零冲突）

| 身份 | 客户端 | 挂载位置（Linux / macOS / Windows） |
|---|---|---|
| 架构师（`/maesgate`） | Antigravity | `~/.gemini/config/plugins/maesgate/skills/maesgate` |
| 架构师（`/maesgate`） | Claude Code | `~/.claude/skills/maesgate` |
| 架构师（`/maesgate`） | DSH | `~/.dsh/skills/maesgate` |
| 架构师（`/maesgate`） | Codex | `~/.codex/skills/maesgate` |
| 架构师（`/maesgate`） | OpenCode | `~/.config/opencode/skills/maesgate` |
| 执行器（`/maesgate-executor`） | DSH | `~/.dsh/skills/maesgate-executor` |
| 执行器（`/maesgate-executor`） | Codex | `~/.codex/skills/maesgate-executor` |
| 执行器（`/maesgate-executor`） | OpenCode | `~/.config/opencode/skills/maesgate-executor` |

---

## 5. 四平台交叉编译与脚本自测

```bash
# Linux / macOS 一次编出四平台单文件二进制到 dist/
bash scripts/build-all.sh

# 运行安装与构建脚本自测
python3 -m unittest scripts/test_scripts.py -v
```

```powershell
# Windows 一次编出四平台单文件二进制到 dist\
powershell -ExecutionPolicy Bypass -File .\scripts\build-all.ps1
```
