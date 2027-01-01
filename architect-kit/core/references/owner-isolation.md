# 架构师身份与严格隔离（核心参考）

## 1. 身份传递（三选一，优先级从高到低）

1. 命令级 `--agent <agent-id>`（任意 `maesgate-agent` 子命令）；
2. 默认身份由 `maesgate-agent hub use` / 本机注册配置解析；
3. `create-group` 时 Group 字段 `owner_architect` 可省略，由调用身份写入（服务端要求与调用身份一致）。

> `maesgate-agent` 所有命令均需显式 `--hub <hub-alias> --agent <agent-id>`；`maesgate` 服务端不再承担旧客户端命令。

## 2. 归属锁定

- `create-group` 时服务端把调用者身份写入 `groups.owner_architect`，建组后**永久锁定不可修改**；
- Group / Stage / Wave / Task 均受 `owner_architect` 作用域约束：`list-groups`、`group-info`、`pending-actions`、`task watch` 等只返回/允许本架构师名下（及历史无主）任务组；
- 跨架构师访问返回 `403` 且错误码 `architect_mismatch`：收到后立即停止，如实告知用户归属不在自己名下，**绝不尝试切换身份、伪造请求头或转交归属**。

## 3. 严禁接盘

- MaesGate 2.0 明确**不提供跨架构师接盘/归属转移接口**；不要寻找、构造或建议绕过方案；
- 需要新架构师继续某 Group 时，正确做法是由原架构师收口（按 Stage/Wave 推进或 `abandon-group`）或由用户重新建组。

## 4. 历史兼容

- v1.x 时代未写入 `owner_architect` 的老组（空值）按「无主」兼容；
- 新任务必须显式选型并在建组时绑定 `default_executor` / `default_model` / `default_reasoning_effort`，不存在静默兜底。

## 5. 身份与凭据分离

- `owner_architect` 是逻辑归属，不等于凭据：架构师使用 `maesgate-agent` 管理的独立 `Node Token`（`~/.maesgate-agent/credentials/`，`0600`，按 `agent_id` 隔离）；
- 凭据不进版本库、不进日志、不回显；技能文本只写 `<agent-id>` 占位符；
- `workspace continue` / `workspace init` 仅限人工管理员凭证或本机人工 bootstrap，执行器 `Node Token` 与桥接插件严禁调用。
