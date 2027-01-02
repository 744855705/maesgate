/* 工作区模块：方块卡片只读展示 + 新增工作区；点击卡片展开详情，仅允许在详情中清理 Worktree 与任务分支。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var workspaces = [];
  var selectedPath = "";

  function findSelected() {
    if (!selectedPath) { return null; }
    for (var i = 0; i < workspaces.length; i += 1) {
      if (workspaces[i].path === selectedPath) { return workspaces[i]; }
    }
    return null;
  }

  function removeWorkspaceFromList(path) {
    return ns.api.request("DELETE", "/api/v1/workspaces?path=" + ns.api.enc(path)).then(function () {
      if (selectedPath === path) { selectedPath = ""; }
      ns.api.setStatus("已从工作区列表移出（本地目录文件未受影响）", "ok");
      return load();
    });
  }

  function removeWorktree(repoDir, wtPath) {
    if (!window.confirm("确认清理 Worktree：" + wtPath + "？")) { return Promise.resolve(); }
    return ns.api.post("/api/v1/workspaces/worktrees/remove", {
      dir: repoDir,
      worktree_path: wtPath
    }).then(function () {
      ns.api.setStatus("已清理 Worktree：" + wtPath, "ok");
      return load();
    });
  }

  function deleteTaskBranch(repoDir, branch) {
    if (!window.confirm("确认删除本地任务分支：" + branch + "？")) { return Promise.resolve(); }
    return ns.api.post("/api/v1/workspaces/worktrees/remove", {
      dir: repoDir,
      branch: branch
    }).then(function () {
      ns.api.setStatus("已删除本地任务分支：" + branch, "ok");
      return load();
    });
  }

  function statusBadgeFor(ws) {
    var dom = ns.dom;
    if (!ws.exists) { return dom.badge("目录不存在", "warn"); }
    if (!ws.is_git_repo) { return dom.badge("非 Git 目录", "muted"); }
    if (ws.is_dirty) { return dom.badge("有未提交改动", "warn"); }
    return dom.badge("干净", "ok");
  }

  function renderDetail(ws) {
    var dom = ns.dom;
    var panel = dom.byId("workspace-detail");
    if (!panel) { return; }
    dom.clear(panel);
    if (!ws) {
      panel.classList.add("mg-hidden");
      return;
    }
    panel.classList.remove("mg-hidden");

    var gitIdText = (ws.git_identity && ws.git_identity.configured)
      ? (ws.git_identity.name + " <" + ws.git_identity.email + ">")
      : "未配置";

    panel.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("div", { className: "mg-card-title" }, [
        dom.el("h3", { text: ws.folder_name + " — 工作区详情（只读）" }),
        statusBadgeFor(ws)
      ]),
      dom.button("关闭详情", "", function () {
        selectedPath = "";
        renderGrid();
        renderDetail(null);
      })
    ]));

    panel.appendChild(dom.el("div", { className: "mg-meta-grid" }, [
      dom.metaItem("目录路径", dom.el("code", { text: ws.path })),
      dom.metaItem("当前分支", ws.current_branch || "—"),
      dom.metaItem("HEAD 提交", ws.head_commit || "—"),
      dom.metaItem("远端地址（只读）", ws.remote_url || "无远端"),
      dom.metaItem("仓库指纹", ws.repo_fingerprint || "—"),
      dom.metaItem("Git 身份", gitIdText)
    ]));

    // 唯一允许操作的区块：Worktree 与任务分支清理
    var wtBlock = dom.el("div", { className: "mg-subpanel" }, [
      dom.el("div", { className: "mg-panel-head" }, [
        dom.el("h3", { text: "Worktree 管理（唯一可操作区）" }),
        dom.el("span", { className: "mg-muted", text: "共 " + (ws.worktrees ? ws.worktrees.length : 0) + " 项" })
      ])
    ]);

    var wts = Array.isArray(ws.worktrees) ? ws.worktrees : [];
    if (wts.length === 0) {
      wtBlock.appendChild(dom.empty("当前工作区没有检测到 Worktree。"));
    } else {
      var rows = wts.map(function (wt) {
        var isManaged = wt.path && wt.path.indexOf(".worktrees") !== -1;
        var actionNode = isManaged
          ? dom.button("删除 Worktree", "mg-btn-danger", function () { return removeWorktree(ws.path, wt.path); })
          : dom.badge("主工作树（受保护）", "muted");
        return [
          dom.el("code", { text: wt.path }),
          wt.branch || (wt.detached ? "(detached)" : "—"),
          wt.head ? String(wt.head).slice(0, 8) : "—",
          actionNode
        ];
      });
      wtBlock.appendChild(dom.table(["路径", "分支", "HEAD", "操作"], rows));
    }
    panel.appendChild(wtBlock);

    var branches = Array.isArray(ws.task_branches) ? ws.task_branches : [];
    var branchBlock = dom.el("div", { className: "mg-subpanel" }, [
      dom.el("div", { className: "mg-panel-head" }, [
        dom.el("h3", { text: "本地任务分支（maesgate/* / merge/*）" }),
        dom.el("span", { className: "mg-muted", text: "共 " + branches.length + " 条" })
      ])
    ]);
    if (branches.length === 0) {
      branchBlock.appendChild(dom.empty("没有残留的本地任务分支。"));
    } else {
      branchBlock.appendChild(dom.table(["分支名", "操作"], branches.map(function (branch) {
        return [
          dom.el("code", { text: branch }),
          dom.button("删除分支", "mg-btn-danger", function () { return deleteTaskBranch(ws.path, branch); })
        ];
      })));
    }
    panel.appendChild(branchBlock);
  }

  function renderGrid() {
    var dom = ns.dom;
    var grid = dom.byId("workspace-grid");
    var summary = dom.byId("workspaces-summary");
    if (!grid) { return; }
    dom.clear(grid);
    if (summary) { summary.textContent = "共 " + workspaces.length + " 个工作区"; }

    if (workspaces.length === 0) {
      grid.appendChild(dom.empty("尚未添加任何工作区。请在上方输入本地项目路径点击「新增工作区」。"));
      return;
    }

    workspaces.forEach(function (ws) {
      var isSelected = ws.path === selectedPath;
      var card = dom.el("article", {
        className: "mg-workspace-tile" + (isSelected ? " active" : ""),
        attrs: { tabindex: "0", role: "button" },
        on: {
          click: function () {
            selectedPath = ws.path;
            renderGrid();
            renderDetail(ws);
          }
        }
      }, [
        dom.el("div", { className: "mg-tile-head" }, [
          dom.el("strong", { className: "mg-tile-title", text: ws.folder_name || ws.path }),
          statusBadgeFor(ws)
        ]),
        dom.el("div", { className: "mg-tile-meta" }, [
          dom.el("div", { className: "mg-tile-line", text: "分支：" + (ws.current_branch || "—") + (ws.short_head ? (" @ " + ws.short_head) : "") }),
          dom.el("div", { className: "mg-tile-path", attrs: { title: ws.path }, text: ws.path }),
          ws.remote_url ? dom.el("div", { className: "mg-tile-path", attrs: { title: ws.remote_url }, text: ws.remote_url }) : null
        ]),
        dom.el("div", { className: "mg-tile-foot" }, [
          dom.badge("Worktree: " + (ws.managed_worktree_count || 0), (ws.managed_worktree_count || 0) > 0 ? "accent" : "muted"),
          dom.el("button", {
            className: "mg-btn mg-btn-subtle",
            text: "移出列表",
            attrs: { type: "button" },
            on: {
              click: function (event) {
                event.stopPropagation();
                removeWorkspaceFromList(ws.path);
              }
            }
          })
        ])
      ]);
      grid.appendChild(card);
    });
  }

  function load() {
    return ns.api.get("/api/v1/workspaces").then(function (payload) {
      workspaces = Array.isArray(payload.workspaces) ? payload.workspaces : [];
      if (selectedPath && !findSelected()) {
        selectedPath = "";
      }
      renderGrid();
      renderDetail(findSelected());
    }).catch(function (err) {
      ns.api.reportError(err);
    });
  }

  function bind() {
    var form = ns.dom.byId("add-workspace-form");
    if (!form) { return; }
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      var input = ns.dom.byId("workspace-add-path");
      var dirPath = input ? input.value.trim() : "";
      if (!dirPath) {
        ns.api.setStatus("请填写工作区绝对路径", "warn");
        return;
      }
      var btn = form.querySelector("button[type='submit']");
      if (btn) { btn.disabled = true; }
      ns.api.post("/api/v1/workspaces", { path: dirPath }).then(function (payload) {
        if (input) { input.value = ""; }
        if (payload.workspace && payload.workspace.path) {
          selectedPath = payload.workspace.path;
        }
        ns.api.setStatus("已添加工作区：" + dirPath, "ok");
        return load();
      }).catch(function (err) {
        ns.api.reportError(err);
      }).then(function () {
        if (btn) { btn.disabled = false; }
      });
    });
  }

  ns.workspace = { bind: bind, load: load };
})();
