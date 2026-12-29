# TaskHub（1.x 旧版 & 2.0 新版）彻底卸载指南（AI Agent & 人类通用）

> 目的：在全新安装 **MaesGate** 之前，彻底清除本机可能残留的 **旧版 TaskHub 1.x** 与 **新版 TaskHub 2.0** 全部进程、二进制、配置目录、宿主插件、运行时软链与 MCP 注册项。
> 安全保证：**本指南所有步骤均幂等，且绝不删除任何用户业务代码仓库**（如需要，仅在最后提供可选的业务仓 `.tasks/` 清理提示）。

---

## 一、停止所有运行中的 TaskHub 进程

AI Agent 按顺序执行以下检查与停止动作：

```bash
# 1. 若旧的 taskhub 命令仍在，先优雅停服
if command -v taskhub >/dev/null 2>&1; then
  taskhub down || true
fi
if [ -x "$HOME/.local/bin/taskhub" ]; then
  "$HOME/.local/bin/taskhub" down || true
fi

# 2. 检查并停止残留的 taskhub / taskhub-agent / codex-taskhub-bridge 进程
pkill -f '(^|/)taskhub( |$)' 2>/dev/null || true
pkill -f '(^|/)taskhub-agent( |$)' 2>/dev/null || true
pkill -f 'codex-taskhub-bridge' 2>/dev/null || true
```

> Windows (PowerShell) 可使用：
> ```powershell
> Get-Process | Where-Object { $_.ProcessName -match 'taskhub' } | Stop-Process -Force -ErrorAction SilentlyContinue
> ```

---

## 二、清理 TaskHub 1.x / 2.0 服务端与节点端二进制及数据目录

```bash
# 删除二进制
rm -f "$HOME/.local/bin/taskhub" \
      "$HOME/.local/bin/taskhub-agent" \
      "$HOME/.local/bin/codex-taskhub-bridge"

# 删除服务端与节点端数据目录（含 1.x 的 architect.token/executor.token 与 2.0 的 admin.key/taskhub.db/credentials）
rm -rf "$HOME/.taskhub" "$HOME/.taskhub-agent"
```

> 若需要保留历史数据库做归档，可在删除前先执行 `cp -a "$HOME/.taskhub" "$HOME/taskhub-backup-$(date +%Y%m%d%H%M%S)"`。

---

## 三、按宿主彻底清理插件、软链与 MCP 配置

### 3.1 Antigravity（架构师）

```bash
# 删除插件目录（1.x 与 2.0 均安装在此）
rm -rf "$HOME/.gemini/config/plugins/plan-and-verify"
rm -rf "$HOME/.gemini/taskhub"
```

移除 `~/.gemini/settings.json` 中的 `mcpServers.taskhub` 条目（保留其他 MCP 配置）：

```bash
python3 - <<'PY'
import json, pathlib
p = pathlib.Path.home() / ".gemini" / "settings.json"
if p.exists():
    doc = json.loads(p.read_text(encoding="utf-8"))
    if isinstance(doc.get("mcpServers"), dict) and "taskhub" in doc["mcpServers"]:
        del doc["mcpServers"]["taskhub"]
        p.write_text(json.dumps(doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
        print("Removed mcpServers.taskhub from", p)
PY
```

### 3.2 DeepSeek Harness / DSH（执行器）

```bash
# 删除 DSH Skill、插件目录与两个 profile 下的 node_modules 软链
rm -rf "$HOME/.dsh/skills/taskhub" \
       "$HOME/.dsh/taskhub" \
       "$HOME/.dsh/profiles/web/node_modules/dsh-taskhub-bridge" \
       "$HOME/.dsh/profiles/desktop/node_modules/dsh-taskhub-bridge"
```

从所有 `~/.dsh/profiles/*/package.json` 中移除 `dsh-taskhub-bridge` 依赖与 bundle 声明：

```bash
python3 - <<'PY'
import json, pathlib
profiles_root = pathlib.Path.home() / ".dsh" / "profiles"
if profiles_root.is_dir():
    for pkg in profiles_root.glob("*/package.json"):
        doc = json.loads(pkg.read_text(encoding="utf-8"))
        changed = False
        deps = doc.get("dependencies")
        if isinstance(deps, dict) and "dsh-taskhub-bridge" in deps:
            del deps["dsh-taskhub-bridge"]
            changed = True
        bundles = doc.get("dsh", {}).get("profile", {}).get("bundles")
        if isinstance(bundles, list) and "dsh-taskhub-bridge" in bundles:
            doc["dsh"]["profile"]["bundles"] = [b for b in bundles if b != "dsh-taskhub-bridge"]
            changed = True
        if changed:
            pkg.write_text(json.dumps(doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
            print("Cleaned dsh-taskhub-bridge from", pkg)
PY
```

> 清理完成后请重启 DSH Web / Desktop 进程。

### 3.3 Codex（执行器）

```bash
# 删除 Codex Skill、桥接目录、SDK 目录与软链
rm -rf "$HOME/.codex/skills/taskhub-executor" \
       "$HOME/.codex/skills/taskhub" \
       "$HOME/.codex/taskhub" \
       "$HOME/.codex/packages/taskhub-executor-sdk"
```

移除 `~/.codex/config.toml` 中的 `[mcp_servers.taskhub]` 段（保留其他配置）：

```bash
python3 - <<'PY'
import pathlib, re
p = pathlib.Path.home() / ".codex" / "config.toml"
if p.exists():
    raw = p.read_text(encoding="utf-8")
    # 删除 [mcp_servers.taskhub] 及其子表直到下一个非 taskhub 表头
    cleaned = re.sub(r'(?ms)^\[mcp_servers\.taskhub(?:\.[^\]]+)?\]\n.*?(?=^\[|\Z)', '', raw)
    if cleaned != raw:
        p.write_text(cleaned.strip() + "\n", encoding="utf-8")
        print("Removed [mcp_servers.taskhub] from", p)
PY
```

### 3.4 Claude Code（架构师）

```bash
rm -rf "$HOME/.claude/skills/taskhub" "$HOME/.claude/taskhub"
python3 - <<'PY'
import json, pathlib
p = pathlib.Path.home() / ".claude.json"
if p.exists():
    doc = json.loads(p.read_text(encoding="utf-8"))
    if isinstance(doc.get("mcpServers"), dict) and "taskhub" in doc["mcpServers"]:
        del doc["mcpServers"]["taskhub"]
        p.write_text(json.dumps(doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
        print("Removed mcpServers.taskhub from", p)
PY
```

---

## 四、卸载验收清零检查（AI Agent 必跑）

执行以下命令，**所有项均应无残留输出**：

```bash
# 1. 无残留进程
pgrep -af 'taskhub' || echo "OK: no taskhub processes"

# 2. 无残留二进制
ls -la "$HOME/.local/bin/"*taskhub* 2>/dev/null || echo "OK: no taskhub binaries"

# 3. 无残留数据与插件目录
ls -ld "$HOME/.taskhub" "$HOME/.taskhub-agent" \
       "$HOME/.gemini/config/plugins/plan-and-verify" \
       "$HOME/.dsh/taskhub" "$HOME/.dsh/skills/taskhub" \
       "$HOME/.dsh/profiles/"*/node_modules/dsh-taskhub-bridge \
       "$HOME/.codex/taskhub" "$HOME/.codex/skills/taskhub-executor" \
       "$HOME/.codex/packages/taskhub-executor-sdk" \
       "$HOME/.claude/skills/taskhub" 2>/dev/null || echo "OK: all taskhub dirs removed"
```

确认全部显示 `OK` 后，本机已完全洁净，可直接按照 [AGENT_INSTALL_GUIDE.md](./AGENT_INSTALL_GUIDE.md) 安装 **MaesGate**。

---

## 五、可选：清理业务仓库历史 .tasks/ 目录

> 本节完全可选，卸载流程不会自动执行；是否清理由业务仓库负责人决定。MaesGate 2.0 不再读写业务仓库内的 `.tasks/` 目录。

旧版 TaskHub 可能在业务仓库根目录遗留 `.tasks/`（如 `INDEX.md`、`DESIGN.md`、`MANIFEST.md`、`TASK.md`、`PATCH.md`、`delivery_report.md`、`verify_*` 等）。如需清理，请先在目标业务仓库中确认现状：

```bash
git status --porcelain
git ls-files .tasks
ls -la .tasks
```

确认不再需要历史记录且工作区不存在未提交改动后，优先备份再清理（不要直接删除唯一副本）：

```bash
mv .tasks "$HOME/taskhub-legacy-tasks-backup-$(date +%Y%m%d%H%M%S)"
```

- 未纳入版本控制：移出业务仓库即可视为完成清理。
- 已纳入版本控制：按团队评审流程提交该目录的删除变更，避免在他人工作区强制覆盖。
