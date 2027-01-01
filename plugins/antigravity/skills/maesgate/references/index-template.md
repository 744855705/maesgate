# 任务组与任务索引（API 视图模板）

> MaesGate 2.0 不把索引文件写入业务仓库；Group / Stage / Wave / Task 状态与验收结论的唯一真值保存在中心 SQLite，通过 `maesgate-agent` 实时读取。本模板仅用于生成交付摘要或人工报表，数据必须从 API 实时读取。

## 查询入口

```bash
maesgate-agent task list-groups --hub <hub-alias> --agent <agent-id> [--status <status>] [--repo <path>]
maesgate-agent task group-info <GroupID> --hub <hub-alias> --agent <agent-id> [--detail]
maesgate-agent task task-info <TaskID> --hub <hub-alias> --agent <agent-id>
```

## 任务组总表（Groups）

| Group ID | 组目标 | Base Commit | Stage 数 | 总分支 | 组状态 | 备注 |
|---|---|---|---|---|---|---|
| `G001` | `<一句话组目标>` | `<short-sha>` | 1 | `refs/heads/maesgate/G001/group` | `ready_to_merge` | 待人工在控制台点击「合并」 |

> 组状态：`staged` / `active` / `ready_to_merge` / `merged` / `abandoned`（终态不可逆）。

## Stage 与 Wave 明细

| Stage ID | Stage 状态 | `stage_base_sha` | Wave | Wave 状态 | 目标执行器 | 备注 |
|---|---|---|---|---|---|---|
| `G001-S1` | `verifying` | `<short-sha>` | `G001-S1-w1` | `pending_review` | `<wave_executor>` | 三阶验收中 |

> Stage 状态：`staged` / `running` / `verifying` / `verify_failed_fixing`（`auto_fixing` | `architect_fixing`）/ `done`。
> Wave 状态：`staged` / `blocked_workspace` / `active` / `merging` / `conflict_resolving` / `pending_review` / `blocked_exception` / `done`。

## 任务明细表（Tasks）

| Task ID | Group ID | Stage / Wave | Assignee | Effective Base Commit | 一句话目标 | 状态 | 终验 / 合并提交 |
|---|---|---|---|---|---|---|---|
| `G001-T01` | `G001` | `G001-S1` / w1 | `executor` | `<short-sha>` | `<一句话任务目标>` | `awaiting_wave_merge` | `-` |

> Task 状态：`staged` / `blocked` / `ready` / `planning` / `plan_rejected` / `pending_approval` / `approved` / `in_progress` / `awaiting_wave_merge` / `rework` / `escalated` / `manual_hold` / `cancelled` / `done`。
