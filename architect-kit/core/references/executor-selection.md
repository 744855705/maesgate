# Hub、执行器、模型与推理强度选型（核心参考）

> 权威源 `docs/ARCHITECTURE.md` §7 与 §2.1：不设默认 Hub，每次使用架构师 Skill 必须先选定目标 Hub；执行器默认模型绑定到 Group，Wave 绑定 `wave_executor`；本文件只使用 `maesgate-agent` 命令面与 MCP 工具。

## 0. 第 0 步 — 选择目标 Hub（每次必选，无默认 Hub）

- **无论走暂存路线还是执行路线，也无论本机绑定了 1 个还是多个 Hub**，开始前都必须先列出已绑定 Hub：
  - MCP：`list_hubs`
  - CLI：`maesgate-agent hub list`
- 向用户展示所有已绑定 Hub 的 `alias · url · authorized（架构师是否已授权）`，由用户显式选定本次操作的 `<hub-alias>`。
- 严禁依赖、预设或切换全局默认 Hub；选定后后续每条 MCP 调用均显式传 `hub: "<hub-alias>"`，每条 CLI 命令均显式传 `--hub <hub-alias>`。

## 1. 两条唯一路线（无静默默认）

- **暂存路线**：用户选定目标 Hub 并选择暂存（`staged`）→ **不询问执行器、模型或推理强度**，直接落库并终止。
- **执行路线**：用户选定目标 Hub 并选择启动（`start-stage` / 派发）→ 必须严格按序完成 **执行器 → 模型 → 推理强度** 三步确认；服务端对缺失任意一项的启动/派发请求直接返回 **HTTP 400**（`missing_executor` / `missing_model` / `missing_reasoning_effort`），绝不做静默默认回退。

## 2. 命令与响应

```bash
maesgate-agent task executors --online --hub <hub-alias> --agent <agent-id>
```

响应 `{"ok":true,"executors":[...]}`（MCP 同步工具 `list_executors`，HTTP `GET /api/v1/executors`），每项字段：

| 字段 | 说明 |
|---|---|
| `executor_id` | 执行器唯一 ID（写进 Group `default_executor` 或 Wave `wave_executor`） |
| `display_name` | 展示名 |
| `profile` | 执行器 Profile 标识（如 `web` / `desktop`），同类型多实例按 profile 区分并各自以独立 `executor_id` 注册；未识别时为空省略 |
| `kind` | 执行器类型标签 |
| `capabilities` | `auto_session` / `steer` / `interrupt` / `question_modal` / `helper` |
| `models[]` | 该执行器上报的可用模型目录，每项含 `id`、`provider`、`display_name`、`reasoning_efforts[]`、`default_effort`、`is_default` |
| `status` | `online` / `offline` |
| `active_tasks` | 当前承载中的任务数 |
| `last_seen_at` | 最近心跳时间 |

## 3. 强制三步交互模板（逐框弹出，严禁跳过）

1. **第 1 框 — 选择执行器（必选）**
   - 展示所有在线执行器的 `executor_id · display_name · 能力标签 · 可用模型数 · 当前负载`。
   - 若在线列表为空 → 如实告知无在线执行器，只提供「保持暂存」或「稍后重试」，绝不自行猜测。
2. **第 2 框 — 选择模型（必选）**
   - 根据第 1 步选定的执行器，展示该执行器 `models[]` 中的全部可选模型（含 `display_name` / `id` / `provider`）。
   - 若 `models[]` 为空 → 明确提示用户手工输入模型 ID 或先重启/更新执行器桥接以同步模型列表，绝不留空硬启。
3. **第 3 框 — 选择推理强度（必选）**
   - 根据选定的模型展示 `reasoning_efforts[]` 档位（如 `low` / `medium` / `high` / `xhigh` / `max` / `ultra`，标注 `default_effort` 供参考）；
   - 若该模型不支持分档（`reasoning_efforts` 为空），显式展示 `default` 作为确认选项；
   - 用户选择并提交后，才可写入 Group / Wave 绑定并启动。

## 4. 绑定与启动命令

- **建大组时写入默认绑定**（推荐，`maesgate-agent task create-group --spec <group.json>` 的 Group 字段）：
  `default_executor`、`default_model`、`default_provider`（可选）、`default_reasoning_effort`；纯执行器 Wave 的 `wave_executor` 默认继承大组 `default_executor`。
- **启动 Stage**（首次写死 `stage_base_sha`，并触发 Wave 预检与派发）：
  ```bash
  maesgate-agent task start-stage <stage-id> --hub <hub-alias> --agent <agent-id>
  ```
- **动态追加任务并定向**：`maesgate-agent task add-task <group-id> --assignee executor|architect --wave N --executor <executor_id> --model <model_id> --model-provider <provider> --reasoning-effort <effort> --coding-profile <profile> --depends-on <csv> --hub <hub-alias> --agent <agent-id>`（追加只落库，不绕过 Gate；`--assignee architect` 任务固定为纯架构师 Wave 的单个任务）。
- **整 Wave 换机**：`maesgate-agent task reassign-executor <wave-id> --executor <executor_id> [--update-group-default] --hub <hub-alias> --agent <agent-id>`（换机目标不同于当前 `wave_executor` 时事务内迁移该 Wave 未完成任务并触发预检；`--update-group-default` 同时更新大组验收机 `default_executor`，新验收机须过预检）。
- **Helper 执行器**：仅 `capabilities.helper == true` 的在线已授权执行器可被选为 Helper；建大组前每次显式选型，建大组后复用大组默认绑定。

## 5. 优先级规则

- Wave 级 `wave_executor` / 任务级 `target_executor` / `target_model` / `target_model_provider` / `target_reasoning_effort` > Group 级 `default_*`；
- 最终解析出的三元组任一为空都会被服务端 400 拦截，不存在静默兜底；
- 不在技能文本中硬编码任何具体执行器或模型名称：一切以 `task executors --online` 的实时结果为准。
