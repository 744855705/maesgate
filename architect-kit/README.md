# architect-kit：面向接口的多架构师适配套件

MaesGate 2.0 架构师侧「**单接口、多实现**」套件：唯一客户端无关的核心协议 + 一份 JSON Schema 适配器契约 + 各客户端薄适配器。所有与 Hub 的交互统一收口于 `maesgate-agent`（纯 HTTP API + Managed Git + MCP），`maesgate` 仅为中心服务端与管理员运维二进制。

## 目录结构

```text
architect-kit/
├── interface.schema.json          # 统一 ArchitectClientAdapter 契约（JSON Schema）
├── core/                          # 唯一客户端无关核心协议
│   ├── SKILL.md                   # 架构师核心 Skill（四层建包/选型/双闸门/三阶验收/收口）
│   ├── references/
│   │   ├── verify-loop.md         # 事件驱动双闸门 + 三阶验收 + resolve-escalation
│   │   ├── executor-selection.md  # task executors --online 三步选型与绑定
│   │   └── owner-isolation.md     # owner_architect 归属锁定、403 architect_mismatch、禁止接盘
│   ├── rules/coding-standards.md  # 常驻编码守则（由 shared/standards 经 sync-standards.sh 同步）
│   └── skills/{code-advice,worktrace}/  # 同步自 shared/standards 的通用 Skill
└── adapters/                      # 4 个客户端薄实现（仅允许以下四份）
    ├── antigravity.json           # async_background_watch
    ├── claude-code.json           # async_background_watch
    ├── dsh.json                   # async_background_watch
    └── codex.json                 # sync_watch_or_pending_actions
```

## 统一契约 `interface.schema.json`

每个 `adapters/<id>.json` 必须满足 Schema，必需字段：`id`、`display_name`、`architect_id`、`event_loop_mode`、`skill_target`、`mcp_config`（可选 `notes`）。

| 字段 | 说明 |
|---|---|
| `id` | 适配器唯一标识（与文件名一致） |
| `display_name` | 客户端展示名 |
| `architect_id` | 写入 `owner_architect` 与各命令 `--agent <agent-id>` 的架构师身份 |
| `event_loop_mode` | `async_background_watch`（后台单条阻塞 `maesgate-agent task watch --once --coalesce` 自动唤醒）或 `sync_watch_or_pending_actions`（分段 `task watch --once` + 一次性 `task pending-actions` 补收） |
| `skill_target` | 技能/插件安装目标：`path`（`~/` 开头）、`source`（仓库内源目录）、`kind`（`skill_symlink` / `plugin_symlink` ） |
| `mcp_config` | MCP 接入声明：`config_path`、`strategy`、`server_name`、`snippet`（统一调用 `maesgate-agent mcp --hub <hub-alias> --agent <agent-id>`） |
| `notes` | 可选维护说明 |

## 本期 4 个客户端适配器

| 适配器 | `architect_id` | `event_loop_mode` | 技能挂载目标 | MCP 接入 |
|---|---|---|---|---|
| `antigravity.json` | `antigravity` | `async_background_watch` | `~/.gemini/config/plugins/plan-and-verify`（→ `plugins/antigravity` 原生插件） | `~/.gemini/settings.json`（`mcpServers.maesgate`，command `maesgate-agent`） |
| `claude-code.json` | `claude-code` | `async_background_watch` | `~/.claude/skills/maesgate`（→ `architect-kit/core`） | `claude mcp add maesgate -- maesgate-agent mcp --hub <hub-alias> --agent claude-code`（`~/.claude.json`） |
| `dsh.json` | `dsh` | `async_background_watch` | `~/.dsh/skills/maesgate-architect`（→ `architect-kit/core`） | `~/.dsh/profiles/<profile>/cordis.yml`（dsh-mcp-client，command `maesgate-agent`） |
| `codex.json` | `codex` | `sync_watch_or_pending_actions` | `~/.codex/skills/maesgate`（→ `architect-kit/core`） | `~/.codex/config.toml`（`[mcp_servers.maesgate]`，command `maesgate-agent`） |

## 安装

`maesgate-agent install --plugin <plugin-dir> --role architect` 按插件包内 `manifest.json`（由 `scripts/build-release.{sh,ps1}` 生成）完成原生安装、安全合并 MCP 配置与身份注册。

- 安装器只创建/替换 Skill 或插件目录，安全合并 `~/.gemini/settings.json`、`~/.claude.json`、`~/.codex/config.toml` 中的 `maesgate` MCP 条目（`command=maesgate-agent`，`args=["mcp","--hub",...,"--agent",...]`），并注册对应 `architect` 身份。
- 各端凭据按 `agent_id` 隔离（`~/.maesgate-agent/credentials/`，`0600` 权限），不进版本库、不回显。
- 任何一端出现 `403 architect_mismatch` 立即停止，绝不接盘或转交归属（见 `core/references/owner-isolation.md`）。

## 扩展开发：如何接入新客户端（例如未来的 OpenCode）

1. 在 `architect-kit/adapters/` 新增一份满足 `interface.schema.json` 的 `<id>.json`（填入 `architect_id`、`event_loop_mode`、`skill_target`、`mcp_config` 等）；
2. 若该客户端需要自己的技能展示形态，可新增薄的客户端技能目录（可引用 `architect-kit/core`），**不要改写 core 协议**；
3. 无需修改 MaesGate 核心：适配器 JSON 由安装器与发布脚本按 `manifest.json` 驱动；
4. 该适配器须接入四层流程（Group → Stage → Wave → Task）、`task watch --once --coalesce` 事件循环与 `maesgate-agent` 唯一命令面。

> 本期明确**不包含 OpenCode 适配器**：`architect-kit/adapters/` 仅允许 `antigravity.json`、`claude-code.json`、`dsh.json`、`codex.json` 四份实现。

## 相关目录

- `executor-kit/skills/maesgate/SKILL.md`：客户端无关通用执行器 Skill（供 DSH、Codex 等执行端共用）。
- `dsh-kit/skills/maesgate/SKILL.md`：DSH 侧执行端 Skill。
- `plugins/antigravity/`：Antigravity 原生 `/maesgate` 插件（含 `skills/maesgate` 与 `skills/worktrace`、`skills/code-advice`、`rules/AGENTS.md`，常驻守则由 `scripts/sync-standards.sh` 同步）。
