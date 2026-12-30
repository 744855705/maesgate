/* Git / Worktree 维护分区：列出与清理 worktree、删除任务分支（含 local 选项）。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};

  function value(id) {
    var input = ns.dom.byId(id);
    return input ? String(input.value || "").trim() : "";
  }

  function checked(id) {
    var input = ns.dom.byId(id);
    return !!(input && input.checked);
  }

  function renderAction(action, payload) {
    var dom = ns.dom;
    var container = dom.byId("git-action-result");
    if (!container) { return; }
    dom.clear(container);
    container.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("strong", { text: "操作结果：" + action }),
      dom.badge(payload && payload.ok === false ? "失败" : "成功", payload && payload.ok === false ? "danger" : "ok")
    ]));
    container.appendChild(dom.kv(payload));
  }

  function renderWorktrees(payload) {
    var dom = ns.dom;
    var container = dom.byId("git-worktrees-result");
    if (!container) { return; }
    dom.clear(container);
    container.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("strong", { text: "Worktree 列表" }),
      dom.el("span", { className: "mg-muted", text: payload.dir || "" })
    ]));
    container.appendChild(dom.el("div", { className: "mg-meta-grid" }, [
      dom.metaItem("仓库根目录", payload.dir || "—"),
      dom.metaItem("worktrees 目录", payload.worktrees_dir || "—")
    ]));
    var worktrees = payload.worktrees || [];
    if (!worktrees.length) {
      container.appendChild(dom.empty("未发现任何 worktree 记录。"));
    } else {
      container.appendChild(dom.table(["路径", "分支", "HEAD", "任务 ID", "状态", "操作"], worktrees.map(function (entry) {
        var stateNode = dom.el("span", {}, [
          dom.badge(entry.is_task_worktree ? "任务 worktree" : "主 / 其他", entry.is_task_worktree ? "accent" : "muted")
        ]);
        if (entry.locked) { stateNode.appendChild(dom.badge("locked", "warn")); }
        if (entry.prunable) { stateNode.appendChild(dom.badge("prunable", "warn")); }
        if (!entry.exists) { stateNode.appendChild(dom.badge("目录缺失", "danger")); }
        var actionCell = dom.el("span", {});
        if (entry.task_id) {
          actionCell.appendChild(dom.button("清理", "mg-btn-danger mg-btn-small", function () {
            return cleanWorktree(value("git-dir") || payload.dir || "", entry.task_id);
          }));
        }
        return [
          entry.path || "—",
          entry.branch || (entry.detached ? "（detached）" : "—"),
          entry.head || "—",
          entry.task_id || "—",
          stateNode,
          actionCell
        ];
      })));
    }
    var locals = payload.local_worktrees || [];
    container.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("strong", { text: ".worktrees 本地目录" })
    ]));
    if (!locals.length) {
      container.appendChild(dom.empty(".worktrees 目录下没有任务目录。"));
    } else {
      container.appendChild(dom.table(["名称", "路径", "已注册", "分支", "HEAD", "操作"], locals.map(function (entry) {
        var actionCell = dom.el("span", {});
        actionCell.appendChild(dom.button("清理", "mg-btn-danger mg-btn-small", function () {
          return cleanWorktree(value("git-dir") || payload.dir || "", entry.task_id || entry.name);
        }));
        return [
          entry.name || "—",
          entry.path || "—",
          entry.registered ? "是" : "否",
          entry.branch || "—",
          entry.head || "—",
          actionCell
        ];
      })));
    }
  }

  function fetchWorktrees(announce) {
    var dir = value("git-dir");
    if (!dir) { throw new Error("请填写仓库路径（dir）"); }
    if (announce) { ns.api.setStatus("正在读取 worktree 列表…"); }
    return ns.api.post("/api/v1/git/worktrees", { dir: dir }).then(function (payload) {
      renderWorktrees(payload);
      if (announce) { ns.api.setStatus("已读取 worktree 列表", "ok"); }
      return payload;
    });
  }

  function cleanWorktree(repoDir, taskID) {
    if (!repoDir) { throw new Error("请填写仓库路径（dir）"); }
    if (!taskID) { throw new Error("请填写要清理的 task_id"); }
    if (!window.confirm("清理 worktree " + taskID + "（任务分支会保留）？")) { return null; }
    ns.api.setStatus("正在清理 worktree " + taskID + "…");
    return ns.api.post("/api/v1/git/worktrees/clean", { dir: repoDir, task_id: taskID }).then(function (payload) {
      renderAction("clean worktree " + taskID, payload);
      var dirInput = ns.dom.byId("git-dir");
      if (dirInput) { dirInput.value = repoDir; }
      return fetchWorktrees(false).then(function () {
        ns.api.setStatus("已清理 worktree " + taskID, "ok");
      }, function () {
        ns.api.setStatus("已清理 worktree " + taskID, "ok");
      });
    });
  }

  function deleteBranch() {
    var dir = value("git-dir");
    var taskID = value("git-branch-task");
    if (!dir) { throw new Error("请填写仓库路径（dir）"); }
    if (!taskID) { throw new Error("请填写删除分支的 task_id"); }
    var local = checked("git-branch-local");
    var body = { dir: dir, task_id: taskID, local: local };
    var group = value("git-branch-group");
    var baseBranch = value("git-branch-base");
    var hub = value("git-branch-hub");
    var agent = value("git-branch-agent");
    if (group) { body.group = group; }
    if (baseBranch) { body.base_branch = baseBranch; }
    if (hub) { body.hub = hub; }
    if (agent) { body.agent_id = agent; }
    var label = local ? "本地任务分支" : "Managed Git 任务分支";
    if (!window.confirm("删除 " + taskID + " 的" + label + "？")) { return null; }
    ns.api.setStatus("正在删除任务分支 " + taskID + "…");
    return ns.api.post("/api/v1/git/branches/delete", body).then(function (payload) {
      renderAction("branch delete " + taskID, payload);
      ns.api.setStatus("已删除任务分支 " + taskID, "ok");
    });
  }

  function bind() {
    Array.prototype.forEach.call(document.querySelectorAll("[data-git-action]"), function (buttonNode) {
      var action = buttonNode.getAttribute("data-git-action");
      ns.dom.bindBusy(buttonNode, function () {
        if (action === "list") { return fetchWorktrees(true); }
        if (action === "clean") { return cleanWorktree(value("git-dir"), value("git-clean-task")); }
        if (action === "branch-delete") { return deleteBranch(); }
        throw new Error("未知 Git 操作：" + action);
      });
    });
  }

  ns.gitops = { bind: bind };
})();
