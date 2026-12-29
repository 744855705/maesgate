---
name: rescue-patch
description: >-
  Diagnose a blocked or failing MaesGate 2.0 executor using the HTTP API task
  snapshot and Managed Git context: locate the task by Task ID, read its
  current specification, plan, report and issue ledger, write a concise
  targeted rework instruction, notify the matching executor with task send,
  and record the rework request through the API. Output a 1-line copy-paste
  resume prompt. Use this skill when an external executor hits a circuit
  breaker, fails tests repeatedly, reports a spec conflict, or gets stuck
  mid-task.
---

# Rescue & Patch：极低额度熔断救场

当外部执行器触发熔断、反复踩坑或发现契约盲区时，你用**最少上下文与最少轮次**完成精准排障，把定向修正指令交回给执行器继续施工——**不要在这里替执行器重写整个项目**。MaesGate 2.0 的任务快照、交付报告与问题账本全部从 API 读取，不要在业务仓库内创建共享补丁目录。

## 执行步骤

### 1. 按 Task ID 定点定位，严禁全仓乱扫

1. 先调用 `maesgate-agent task task-info <TaskID> --hub <alias> --agent <architect-id>`，读取 `group_id`、`task_md`、`effective_base_commit`、`worktree_path`、`latest_plan`、`runtime_state` 与 `issues`；
2. 只读与故障直接相关的最小文件集：
   - 任务规格（`task_md` / `notes`）及对应验收命令；
   - 执行器交接卡或自由消息中点出的关键文件与行号范围；
   - 必要时在任务隔离 `worktree_path` 跑 1 次最小复现命令与 `git diff --stat` 确认现场真实状态；
   - 必要时调用 `maesgate-agent task report <TaskID> --hub <alias> --agent <architect-id>` 核对交付摘要与问题账本。

### 2. 判定根因类型（3 选 1）

- **A. 实现缺陷**（执行器思路卡壳、并发/锁/边界/环境坑）→ 保持任务规格与验收命令不变，给出精准根因与具体改法；
- **B. 规格歧义或验收命令本身有误**（极少数情况，原任务规格漏写了某边界或验收命令与规格冲突）→ 明确向用户说明，修正任务规格并记录变更点；
- **C. 需用户拍板的业务冲突** → 给出 2–3 个清晰选项与推荐项，等用户定夺后再发送定向修正指令。

### 3. 生成精简返工指令

将返工内容组织为 4 个短块：
- 顶部元数据：`Group ID`、`Task ID`、`Base Commit`；
1. **根因结论**：1–3 句讲透为什么失败（附精确文件路径与行号）；
2. **定向修改指令**：只列出必须修改的文件与精确改法（明确声明其他已通过模块保持不动，**不要回滚无关成果**）；
3. **禁止事项**：明确禁止绕过/弱化测试、禁止扩散修改清单外文件；
4. **复验命令**：最小复现命令 + 全量验收命令。

将上述内容直接通过 `maesgate-agent task send` 发给执行器；如需保留审计文件，可写到执行器可读取的任务分支内或操作者本地临时路径，不要写入任何跨节点共享任务目录。

### 4. 记录返工并通过 API 通知执行器

1. 发送最小修正指令：

   ```bash
   maesgate-agent task send <TaskID> --hub <alias> --agent <architect-id> \
     --message "<最小修正指令>"
   ```

   只有执行器确实死锁或无限等待时，才追加 `--interrupt`。

2. 记录返工路径与原因：

   ```bash
   maesgate-agent task request-rework <TaskID> --hub <alias> --agent <architect-id> \
     --patch <补丁路径或标识> --reason "<一句话返工原因>"
   ```

   `--patch` 只作为审计标识保存，服务端不会读取其他节点磁盘；真正的修正说明必须通过 `task send` 或 `--reason` 传达。若命令失败，记录真实报错，保留第 5 节的手动续跑话术作为回退；不要回滚已完成且无问题的改动，也不要伪造状态。

### 5.1 与问题账本 / 自由对话指令衔接

- **登记问题**：定位到的任何阻塞或非阻塞问题（含非阻塞建议）统一用 MCP 工具 `add_task_issue`（或 HTTP `POST /api/v1/tasks/{id}/issues`）登记，严重级别使用 `blocker` / `suggestion` / `deferred`；
- **更新状态**：执行器处理后用 MCP 工具 `update_task_issue` 标记 `resolved` 并填写处理说明，用 `list_task_issues` 核对；
- **自由发消息**：除 `request-rework` 外，可用 `maesgate-agent task send <TaskID> --hub <alias> --agent <architect-id> --message "<最小修正指令>"` 直接向执行会话发自由对话指令（支持 `--mode auto|session|watch`，默认 `auto`）；
- **授权边界**：执行端仅可在原批准清单（`approved_scope`）内直改；需触碰清单外新文件必须先补交 `maesgate-agent task submit-plan` 获批；问题账本以 API 为唯一真值，不写入业务仓库共享文件。

### 5. 输出 1 句可直接粘贴的续跑话术

给用户简短说明根因（≤5 行），并给出可直接发回给执行器原会话的 1 句话：

```text
请读取任务 <TaskID> 的 API 任务详情与问题账本，按本次返工原因和 patch 标识执行定向修正，保留已完成且无问题的改动并重新运行验收测试，完成后推送 Managed Git 并提交 submit-verify。
```
