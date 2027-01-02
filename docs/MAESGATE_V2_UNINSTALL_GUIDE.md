# MaesGate V2（旧版）彻底卸载与清零指南（AI Agent & 人类通用）

> 目的：在全新安装与测试 **MaesGate V3（纯多机四层架构）** 之前，彻底卸载并清除本机残留的 **MaesGate V2（2.x 旧版）** 全部进程、守护服务、二进制、数据库、Managed Git 裸仓、凭证、宿主插件、运行时软链与 MCP 注册项，还原出一个 100% 干净的测试与安装环境。
> 若本机还可能残留更早期的 **TaskHub 1.x / 2.0（V1 旧版）**，请先同时执行 [TASKHUB_UNINSTALL_GUIDE.md](./TASKHUB_UNINSTALL_GUIDE.md)。
> 安全保证：**本指南所有步骤均幂等，且默认绝不删除任何用户业务代码仓库**（测试仓库内残留的 `.worktrees/`、`maesgate/*` 分支与 `.git/info/exclude` 仅在第六节提供可选安全清理流程）。

---

## 一、快速清单：MaesGate V2 全部落盘位置总览

| 类别 | Linux / macOS 路径 | Windows 路径 | 说明 |
|---|---|---|---|
| 服务端二进制 | `~/.local/bin/maesgate` | `%USERPROFILE%\.local\bin\maesgate.exe` | 中心 Hub 服务端 |
| 节点端二进制 | `~/.local/bin/maesgate-agent` | `%LOCALAPPDATA%\maesgate-agent\bin\maesgate-agent.exe` | 节点客户端（可通过 `MAESGATE_AGENT_INSTALL_DIR` 覆盖） |
| Codex 桥接启动器 | `~/.local/bin/codex-maesgate-bridge` | `%LOCALAPPDATA%\maesgate-agent\bin\codex-maesgate-bridge.*` | Codex 桥接软链 / 启动器 |
| 服务端数据目录 | `~/.maesgate/` | `%USERPROFILE%\.maesgate\` | `maesgate.db*`、`config.json`、`maesgate.pid`、`maesgate.log`、`git/repos/`、`helper/runs/`、`backups/`、Codex 桥接日志（可通过 `MAESGATE_HOME` 覆盖） |
| 节点端状态与凭证 | `~/.maesgate-agent/` | `%USERPROFILE%\.maesgate-agent\` | `hubs.json`、`agents.json`、`credentials/*.json`（可通过 `MAESGATE_AGENT_STATE_DIR` 覆盖） |
| Antigravity 插件与配置 | `~/.gemini/config/plugins/maesgate`<br>`~/.antigravity/maesgate`<br>`~/.gemini/settings.json` (`mcpServers.maesgate`) | `%USERPROFILE%\.gemini\config\plugins\maesgate`<br>`%USERPROFILE%\.antigravity\maesgate`<br>`%USERPROFILE%\.gemini\settings.json` | 规则、Skill、安装清单与 MCP 注册 |
| DSH 插件、软链与配置 | `~/.dsh/skills/maesgate`<br>`~/.dsh/maesgate`<br>`~/.dsh/profiles/*/node_modules/dsh-maesgate-bridge`<br>`~/.dsh/profiles/*/package.json` | `%USERPROFILE%\.dsh\skills\maesgate`<br>`%USERPROFILE%\.dsh\maesgate`<br>`%USERPROFILE%\.dsh\profiles\*\node_modules\dsh-maesgate-bridge`<br>`%USERPROFILE%\.dsh\profiles\*\package.json` | DSH Skill、桥接包、profile 依赖/bundle 与本地软链 |
| Codex 插件与配置 | `~/.codex/skills/maesgate-executor`<br>`~/.codex/skills/maesgate`<br>`~/.codex/maesgate`<br>`~/.codex/packages/maesgate-executor-sdk`<br>`~/.codex/config.toml` (`[mcp_servers.maesgate]`) | `%USERPROFILE%\.codex\skills\maesgate-executor`<br>`%USERPROFILE%\.codex\maesgate`<br>`%USERPROFILE%\.codex\packages\maesgate-executor-sdk`<br>`%USERPROFILE%\.codex\config.toml` | Codex Skill、桥接包、Executor SDK 与 TOML MCP 注册 |
| Claude Code 插件与配置 | `~/.claude/skills/maesgate`<br>`~/.claude-code/maesgate`<br>`~/.claude/maesgate`<br>`~/.claude.json` (`mcpServers.maesgate`) | `%USERPROFILE%\.claude\skills\maesgate`<br>`%USERPROFILE%\.claude-code\maesgate`<br>`%USERPROFILE%\.claude.json` | Claude Code Skill、安装清单与 MCP 注册 |

---

## 二、停止所有运行中的 MaesGate V2 进程

### Linux / macOS

```bash
# 1. 优先优雅停服（Hub 服务端 & Codex 桥接守护进程）
if command -v maesgate >/dev/null 2>&1; then
  maesgate down || true
elif [ -x "$HOME/.local/bin/maesgate" ]; then
  "$HOME/.local/bin/maesgate" down || true
fi

if command -v maesgate-agent >/dev/null 2>&1; then
  maesgate-agent down || true
elif [ -x "$HOME/.local/bin/maesgate-agent" ]; then
  "$HOME/.local/bin/maesgate-agent" down || true
fi

if command -v codex-maesgate-bridge >/dev/null 2>&1; then
  codex-maesgate-bridge down || true
elif [ -x "$HOME/.local/bin/codex-maesgate-bridge" ]; then
  "$HOME/.local/bin/codex-maesgate-bridge" down || true
fi

# 2. 终止残留的 maesgate / maesgate-agent（connect/ui/mcp/watch）/ codex-maesgate-bridge 进程
pkill -f '(^|/)maesgate( |$)' 2>/dev/null || true
pkill -f '(^|/)maesgate-agent( |$)' 2>/dev/null || true
pkill -f 'codex-maesgate-bridge' 2>/dev/null || true
```

### Windows (PowerShell)

```powershell
if (Get-Command maesgate -ErrorAction SilentlyContinue) { maesgate down }
if (Get-Command codex-maesgate-bridge -ErrorAction SilentlyContinue) { codex-maesgate-bridge down }
Get-Process | Where-Object { $_.ProcessName -match 'maesgate' } | Stop-Process -Force -ErrorAction SilentlyContinue
```

> 若使用 DSH（Web / Desktop），`dsh-maesgate-bridge` 运行在 DSH 宿主进程内；请在完成第四节清理后**重启 DSH** 以卸载内存中的旧桥接模块。

---

## 三、先执行内置原生卸载（推荐，可自动反注册宿主清单）

若本机旧版 `maesgate-agent` / `maesgate` 仍可执行，先走内置命令反注册各宿主与安装标记（不存在的宿主跳过即可）：

```bash
if command -v maesgate-agent >/dev/null 2>&1; then
  for h in antigravity dsh codex claude-code; do
    maesgate-agent uninstall --host "$h" 2>/dev/null || true
  done
  maesgate-agent uninstall 2>/dev/null || true
fi

if command -v maesgate >/dev/null 2>&1; then
  maesgate uninstall 2>/dev/null || true
fi
```

> 注意：内置 `uninstall` **刻意保留** `~/.maesgate` 和 `~/.maesgate-agent` 数据目录以防误删。要获得**全新干净测试环境**，必须继续执行第四节与第五节彻底清零。

---

## 四、彻底清除二进制、数据库、Managed Git 裸仓与凭证目录

> 若需要留存旧版数据库/配置做归档，先备份再删：
> `cp -a "$HOME/.maesgate" "$HOME/maesgate-v2-backup-$(date +%Y%m%d%H%M%S)"`

### Linux / macOS

```bash
# 1. 删除服务端、节点端及桥接二进制（含自定义安装目录）
rm -f "$HOME/.local/bin/maesgate" \
      "$HOME/.local/bin/maesgate-agent" \
      "$HOME/.local/bin/codex-maesgate-bridge"
if [ -n "${MAESGATE_AGENT_INSTALL_DIR:-}" ]; then
  rm -f "$MAESGATE_AGENT_INSTALL_DIR/maesgate-agent" \
        "$MAESGATE_AGENT_INSTALL_DIR/codex-maesgate-bridge"
fi

# 2. 删除服务端全部数据目录（SQLite、Managed Git 裸仓、Helper 留痕、配置、日志、备份）
rm -rf "${MAESGATE_HOME:-$HOME/.maesgate}" "$HOME/.maesgate"

# 3. 删除节点端状态与凭证目录（hubs.json、agents.json、credentials/*.json）
rm -rf "${MAESGATE_AGENT_STATE_DIR:-$HOME/.maesgate-agent}" "$HOME/.maesgate-agent"

# 4. 清理临时解压/安装目录（如有）
rm -rf /tmp/maesgate-server /tmp/maesgate-antigravity /tmp/maesgate-dsh \
       /tmp/maesgate-codex /tmp/maesgate-claude /tmp/maesgate-release-*
```

### Windows (PowerShell)

```powershell
$bins = @(
  "$env:USERPROFILE\.local\bin\maesgate.exe",
  "$env:LOCALAPPDATA\maesgate-agent\bin\maesgate-agent.exe",
  "$env:LOCALAPPDATA\maesgate-agent\bin\codex-maesgate-bridge.cmd",
  "$env:LOCALAPPDATA\maesgate-agent\bin\codex-maesgate-bridge.ps1"
)
$bins | ForEach-Object { Remove-Item -Force -ErrorAction SilentlyContinue $_ }
Remove-Item -Recurse -Force -ErrorAction SilentlyContinue `
  "$env:LOCALAPPDATA\maesgate-agent",
  "$env:USERPROFILE\.maesgate",
  "$env:USERPROFILE\.maesgate-agent"
```

---

## 五、按宿主彻底清理插件、软链与 MCP 配置

> 即使第三节已执行过原生卸载，也建议执行本节做兜底清零，防止残留 `maesgate-agent-install.json`、手工软链或历史 MCP 配置干扰新版本测试。

### 5.1 Antigravity（架构师）

```bash
rm -rf "$HOME/.gemini/config/plugins/maesgate" \
       "$HOME/.antigravity/maesgate" \
       "$HOME/.gemini/maesgate"
```

移除 `~/.gemini/settings.json` 中的 `mcpServers.maesgate`（保留其他 MCP 服务）：

```bash
python3 - <<'PY'
import json, pathlib
p = pathlib.Path.home() / ".gemini" / "settings.json"
if p.exists():
    doc = json.loads(p.read_text(encoding="utf-8"))
    if isinstance(doc.get("mcpServers"), dict) and "maesgate" in doc["mcpServers"]:
        del doc["mcpServers"]["maesgate"]
        p.write_text(json.dumps(doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
        print("Removed mcpServers.maesgate from", p)
PY
```

### 5.2 DeepSeek Harness / DSH（执行器）

```bash
# 删除 DSH Skill、桥接安装目录与各 profile 下的 node_modules 软链
rm -rf "$HOME/.dsh/skills/maesgate" \
       "$HOME/.dsh/maesgate" \
       "$HOME/.dsh/profiles/"*/node_modules/dsh-maesgate-bridge
```

从所有 `~/.dsh/profiles/*/package.json` 移除 `dsh-maesgate-bridge` 依赖与 bundle 声明（保留用户其他扩展与规则）：

```bash
python3 - <<'PY'
import json, pathlib
profiles_root = pathlib.Path.home() / ".dsh" / "profiles"
if profiles_root.is_dir():
    for pkg in profiles_root.glob("*/package.json"):
        doc = json.loads(pkg.read_text(encoding="utf-8"))
        changed = False
        deps = doc.get("dependencies")
        if isinstance(deps, dict) and "dsh-maesgate-bridge" in deps:
            del deps["dsh-maesgate-bridge"]
            changed = True
        bundles = doc.get("dsh", {}).get("profile", {}).get("bundles")
        if isinstance(bundles, list) and "dsh-maesgate-bridge" in bundles:
            doc["dsh"]["profile"]["bundles"] = [b for b in bundles if b != "dsh-maesgate-bridge"]
            changed = True
        if changed:
            pkg.write_text(json.dumps(doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
            print("Cleaned dsh-maesgate-bridge from", pkg)
PY
```

> 清理完成后请**重启 DSH Web / Desktop 进程**。
> 说明：若你在 `~/.dsh/skills/` 下有单独保留的通用 `worktrace` / `code-advice` Skill 且仍需保留，上述命令不会触碰它们；若也想一并清零，请自行确认后再删。

### 5.3 Codex（执行器）

```bash
rm -rf "$HOME/.codex/skills/maesgate-executor" \
       "$HOME/.codex/skills/maesgate" \
       "$HOME/.codex/maesgate" \
       "$HOME/.codex/packages/maesgate-executor-sdk"
```

移除 `~/.codex/config.toml` 中的 `[mcp_servers.maesgate]` 段及子表（保留其他配置）：

```bash
python3 - <<'PY'
import pathlib, re
p = pathlib.Path.home() / ".codex" / "config.toml"
if p.exists():
    raw = p.read_text(encoding="utf-8")
    cleaned = re.sub(r'(?ms)^\[mcp_servers\.maesgate(?:\.[^\]]+)?\]\n.*?(?=^\[|\Z)', '', raw)
    if cleaned != raw:
        out = cleaned.strip()
        p.write_text((out + "\n") if out else "", encoding="utf-8")
        print("Removed [mcp_servers.maesgate] from", p)
PY
```

### 5.4 Claude Code（架构师）

```bash
rm -rf "$HOME/.claude/skills/maesgate" \
       "$HOME/.claude-code/maesgate" \
       "$HOME/.claude/maesgate"
```

移除 `~/.claude.json` 中的 `mcpServers.maesgate`（保留其他 MCP 服务）：

```bash
python3 - <<'PY'
import json, pathlib
p = pathlib.Path.home() / ".claude.json"
if p.exists():
    doc = json.loads(p.read_text(encoding="utf-8"))
    if isinstance(doc.get("mcpServers"), dict) and "maesgate" in doc["mcpServers"]:
        del doc["mcpServers"]["maesgate"]
        p.write_text(json.dumps(doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
        print("Removed mcpServers.maesgate from", p)
PY
```

---

## 六、可选：清理业务 / 测试 Git 仓库中的 V2 运行残留

> 本节完全可选，仅在你曾用旧版 V2 跑过任务的本地业务仓 / 测试仓中按需执行；**绝不会修改 `origin` 远端或你的主业务分支**。

进入目标仓库根目录后，先只读检查现状：

```bash
git status --porcelain
git worktree list
git branch --list 'maesgate/*' 'merge/mt_*'
```

确认无需要保留的未合入改动后，按需清理：

```bash
# 1. 移除旧版隔离 worktree 并修剪 Git 记录
rm -rf .worktrees
git worktree prune

# 2. 删除旧版 V2 遗留的本地临时任务/合并分支（仅删除明确属于旧测试的分支）
git branch --list 'maesgate/*' 'merge/mt_*' | sed 's/^[* ]*//' | xargs -r git branch -D

# 3. 如有旧版残留的 .tasks/ 或 delivery_report.md，先确认未提交再移出备份
# mv .tasks "$HOME/maesgate-v2-legacy-tasks-$(date +%Y%m%d%H%M%S)"

# 4. 可选：检查 .git/info/exclude（新版本 V3 仍会自动维护 .worktrees/ 与 .worktrace/，一般无需手动清空）
cat "$(git rev-parse --git-path info/exclude)"
```

---

## 七、卸载清零验收检查（AI Agent 必跑）

在重新安装与测试新版前，运行以下验收脚本；**所有项均应输出 `OK`** 且无任何旧版路径残留：

```bash
# 1. 无残留进程（仅检查 maesgate / maesgate-agent / codex-maesgate-bridge）
pgrep -af '(^|/)(maesgate|maesgate-agent|codex-maesgate-bridge)( |$)' \
  || echo "OK: no maesgate processes"

# 2. 7420 默认端口未被旧服务占用
(ss -tlnp 2>/dev/null || lsof -iTCP:7420 -sTCP:LISTEN 2>/dev/null || true) | grep -q ':7420' \
  && echo "WARN: port 7420 is still listening" \
  || echo "OK: port 7420 is free"

# 3. 无残留二进制
ls -la "$HOME/.local/bin/"*maesgate* 2>/dev/null \
  || echo "OK: no maesgate binaries"

# 4. 无残留数据、凭证与宿主插件目录
ls -ld "$HOME/.maesgate" \
       "$HOME/.maesgate-agent" \
       "$HOME/.gemini/config/plugins/maesgate" \
       "$HOME/.antigravity/maesgate" \
       "$HOME/.gemini/maesgate" \
       "$HOME/.dsh/maesgate" \
       "$HOME/.dsh/skills/maesgate" \
       "$HOME/.dsh/profiles/"*/node_modules/dsh-maesgate-bridge \
       "$HOME/.codex/maesgate" \
       "$HOME/.codex/skills/maesgate-executor" \
       "$HOME/.codex/skills/maesgate" \
       "$HOME/.codex/packages/maesgate-executor-sdk" \
       "$HOME/.claude/skills/maesgate" \
       "$HOME/.claude-code/maesgate" \
       "$HOME/.claude/maesgate" 2>/dev/null \
  || echo "OK: all maesgate v2 dirs removed"

# 5. 无残留 MCP / DSH profile 注册项
python3 - <<'PY'
import json, pathlib, re
home = pathlib.Path.home()
issues = []

for path in [home / ".gemini" / "settings.json", home / ".claude.json"]:
    if path.exists():
        doc = json.loads(path.read_text(encoding="utf-8"))
        if isinstance(doc.get("mcpServers"), dict) and "maesgate" in doc["mcpServers"]:
            issues.append(f"mcpServers.maesgate still in {path}")

codex_toml = home / ".codex" / "config.toml"
if codex_toml.exists() and re.search(r'(?m)^\[mcp_servers\.maesgate(?:\.[^\]]+)?\]', codex_toml.read_text(encoding="utf-8")):
    issues.append(f"[mcp_servers.maesgate] still in {codex_toml}")

profiles = home / ".dsh" / "profiles"
if profiles.is_dir():
    for pkg in profiles.glob("*/package.json"):
        raw = pkg.read_text(encoding="utf-8")
        if "dsh-maesgate-bridge" in raw:
            issues.append(f"dsh-maesgate-bridge still in {pkg}")

if issues:
    for item in issues:
        print("FAIL:", item)
    raise SystemExit(1)
print("OK: all host MCP and DSH profile configs clean")
PY
```

全部显示 `OK` 后，当前主机已达到 100% 干净状态，可直接按照 [AGENT_INSTALL_GUIDE.md](./AGENT_INSTALL_GUIDE.md) 重新打包并全新安装测试最新版 **MaesGate**。
