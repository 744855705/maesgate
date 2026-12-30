/* 工作区管理分区：inspect / init / sync / preflight 结构化展示。 */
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

  function renderResult(action, payload) {
    var dom = ns.dom;
    var container = dom.byId("workspace-result");
    if (!container) { return; }
    dom.clear(container);
    container.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("strong", { text: "操作结果：" + action }),
      dom.badge(payload && payload.ok === false ? "失败" : "成功", payload && payload.ok === false ? "danger" : "ok")
    ]));
    container.appendChild(dom.kv(payload));
  }

  function buildRequest(action) {
    var dir = value("workspace-dir");
    var hub = value("workspace-hub");
    var agent = value("workspace-agent");
    var group = value("workspace-group");
    var task = value("workspace-task");
    var repo = value("workspace-repo");
    var baseRef = value("workspace-base-ref");
    var remote = value("workspace-remote");
    var useMaesgate = checked("workspace-use-maesgate");
    if (!dir) { throw new Error("请填写工作区路径（dir）"); }
    var body = { dir: dir };
    if (action === "inspect") {
      return { path: "/api/v1/workspace/inspect", body: body };
    }
    if (action === "init") {
      if (useMaesgate) {
        if (remote) { throw new Error("Managed Git 初始化与 remote 互斥，请只保留一个"); }
        body.use_maesgate_git = true;
        if (hub) { body.hub = hub; }
        if (agent) { body.agent_id = agent; }
        if (repo) { body.repo_id = repo; }
      } else {
        if (!remote) { throw new Error("请填写远程地址 remote，或勾选接入 Managed Git"); }
        body.remote = remote;
      }
      return { path: "/api/v1/workspace/init", body: body };
    }
    if (action === "sync") {
      if (!hub) { throw new Error("请填写 Hub 别名"); }
      if (!group) { throw new Error("请填写任务组（group_id）"); }
      body.hub = hub;
      body.group_id = group;
      if (agent) { body.agent_id = agent; }
      if (repo) { body.repo_id = repo; }
      if (baseRef) { body.base_ref = baseRef; }
      return { path: "/api/v1/workspace/sync", body: body };
    }
    if (action === "preflight") {
      if (!hub) { throw new Error("请填写 Hub 别名"); }
      if (!group) { throw new Error("请填写任务组（group_id）"); }
      body.hub = hub;
      body.group_id = group;
      if (task) { body.task_id = task; }
      if (agent) { body.agent_id = agent; }
      return { path: "/api/v1/workspace/preflight", body: body };
    }
    throw new Error("未知工作区操作：" + action);
  }

  function runAction(action) {
    var spec = buildRequest(action);
    ns.api.setStatus("正在执行工作区操作：" + action + "…");
    return ns.api.post(spec.path, spec.body).then(function (payload) {
      renderResult(action, payload);
      ns.api.setStatus("工作区操作完成：" + action, "ok");
    });
  }

  function bind() {
    Array.prototype.forEach.call(document.querySelectorAll("[data-workspace-action]"), function (buttonNode) {
      var action = buttonNode.getAttribute("data-workspace-action");
      ns.dom.bindBusy(buttonNode, function () { return runAction(action); });
    });
  }

  ns.workspace = { bind: bind, runAction: runAction };
})();
