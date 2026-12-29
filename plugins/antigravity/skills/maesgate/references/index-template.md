# 任务组与任务索引（API 视图模板）

> MaesGate 2.0 不再把索引文件写入业务仓库；任务组、任务状态与验收结论的唯一真值保存在中心 SQLite，通过 HTTP API / `maesgate-agent` 查询。本模板仅用于生成交付摘要或人工报表，数据必须从 API 实时读取。

## 查询入口

```bash
maesgate-agent task list-groups --hub <alias> --agent <architect-id> [--status <status>] [--repo <path>]
maesgate-agent task group-info <GroupID> --hub <alias> --agent <architect-id> [--detail]
maesgate-agent task task-info <TaskID> --hub <alias> --agent <architect-id>
```

## 任务组总表（Groups）

| Group ID | 组目标 | Base Commit | 子任务数 | 集成枝 | 组状态 | 备注 |
|---|---|---|---|---|---|---|
| `G001` | `<一句话组目标>` | `<short-sha>` | 1 | `maesgate/G001` | `active` | `pending_merge` 待用户确认合并 |

## 任务明细表（Tasks）

| Task ID | Group ID | Effective Base Commit | 目标执行器 | 一句话目标 | 状态 | 终验 / 合并提交 |
|---|---|---|---|---|---|---|
| `G001-T01` | `G001` | `<short-sha>` | `<executor_id>` | `<一句话任务目标>` | `ready` | `-` |

<!--
状态字典（以 API 返回为准）：
- 组状态：staged | running | pending_merge | done | abandoned
- 任务状态：pending | ready | planning | pending_approval | approved | in_progress | pending_verify | rework | escalated | merging | done | blocked
-->
