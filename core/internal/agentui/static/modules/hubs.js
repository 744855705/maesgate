/* Hub 绑定分区：添加、设默认、打开控制台、删除、授权矩阵与在线执行器摘要。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};

  function refresh() { return ns.app.refresh(); }

  function renderHubCard(hub, overview) {
    var dom = ns.dom;
    var card = dom.el("div", { className: "mg-card" });
    var head = dom.el("div", { className: "mg-card-head" }, [
      dom.el("span", { className: "mg-card-title", text: hub.alias || "（未命名）" }),
      hub.is_default ? dom.badge("默认", "accent") : dom.badge("非默认", "muted"),
      dom.el("span", { className: "mg-muted", text: hub.url || "" }),
      dom.el("span", { className: "mg-spacer" })
    ]);
    head.appendChild(dom.button("打开控制台", "", function () {
      window.open(hub.url, "_blank", "noopener,noreferrer");
      return null;
    }));
    if (!hub.is_default) {
      head.appendChild(dom.button("设为默认", "", function () {
        return ns.api.post("/api/v1/hubs/" + ns.api.enc(hub.alias) + "/default", {}).then(function () {
          ns.api.setStatus("已将 " + hub.alias + " 设为默认 Hub", "ok");
          return refresh();
        });
      }));
    }
    head.appendChild(dom.button("删除", "mg-btn-danger", function () {
      if (!window.confirm("删除 Hub " + hub.alias + " 及其本地凭证？")) { return null; }
      return ns.api.del("/api/v1/hubs/" + ns.api.enc(hub.alias)).then(function () {
        ns.api.setStatus("已删除 Hub " + hub.alias, "ok");
        return refresh();
      });
    }));
    card.appendChild(head);
    card.appendChild(dom.el("div", { className: "mg-meta-grid" }, [
      dom.metaItem("hub_id", hub.hub_id || "—"),
      dom.metaItem("状态", hub.status || "已绑定"),
      dom.metaItem("默认 Hub", hub.is_default ? "是" : "否"),
      dom.metaItem("绑定身份数", String((hub.agents || []).length))
    ]));

    var matrixPanel = dom.el("div", { className: "mg-subpanel" });
    matrixPanel.appendChild(dom.el("div", { className: "mg-subpanel-head" }, [
      dom.el("strong", { text: "身份授权矩阵" })
    ]));
    var agents = hub.agents || [];
    if (!agents.length) {
      matrixPanel.appendChild(dom.el("span", { className: "mg-muted", text: "该 Hub 尚未绑定任何本机身份。" }));
    } else {
      matrixPanel.appendChild(dom.table(["身份", "角色", "来源", "授权状态"], agents.map(function (item) {
        return [
          item.agent_id || "—",
          item.role || "—",
          dom.badge(item.source === "bridge" ? "桥接插件" : "CLI 身份", item.source === "bridge" ? "info" : "accent"),
          dom.badge(item.authorized ? "已授权" : "未授权", item.authorized ? "ok" : "warn")
        ];
      })));
    }
    card.appendChild(matrixPanel);

    var groups = overview.hub_executors || [];
    var group = null;
    for (var i = 0; i < groups.length; i += 1) {
      if (groups[i] && (groups[i].hub_id === hub.hub_id || groups[i].alias === hub.alias)) { group = groups[i]; break; }
    }
    var summaryPanel = dom.el("div", { className: "mg-subpanel" });
    summaryPanel.appendChild(dom.el("div", { className: "mg-subpanel-head" }, [
      dom.el("strong", { text: "在线执行器摘要" })
    ]));
    if (!group) {
      summaryPanel.appendChild(dom.el("span", { className: "mg-muted", text: "尚未获取该 Hub 的执行器列表。" }));
    } else if (group.hub_error) {
      summaryPanel.appendChild(dom.el("div", { className: "mg-error-text", text: "执行器列表获取失败：" + group.hub_error }));
    } else {
      var executors = group.executors || [];
      var online = executors.filter(function (executor) { return executor && executor.status === "online"; }).length;
      summaryPanel.appendChild(dom.el("span", { className: "mg-meta-value", text: "共 " + executors.length + " 个执行器，其中 " + online + " 个在线。" }));
      if (executors.length) {
        summaryPanel.appendChild(dom.table(["执行器", "来源设备", "状态"], executors.map(function (executor) {
          var hostNode = dom.el("span", {});
          hostNode.appendChild(document.createTextNode(executor.hostname || "—"));
          if (executor.is_local_host) {
            hostNode.appendChild(document.createTextNode(" "));
            hostNode.appendChild(dom.badge("本机", "ok"));
          }
          return [
            executor.executor_id || "—",
            hostNode,
            dom.badge(executor.status === "online" ? "🟢 在线" : "⚪ 离线", executor.status === "online" ? "ok" : "muted")
          ];
        })));
      }
    }
    card.appendChild(summaryPanel);
    return card;
  }

  function render(overview) {
    var dom = ns.dom;
    var container = dom.byId("hub-list");
    if (!container) { return; }
    dom.clear(container);
    var hubsList = overview.hubs || [];
    if (!hubsList.length) {
      container.appendChild(dom.empty("尚未绑定任何 Hub，请在上方添加。"));
      return;
    }
    hubsList.forEach(function (hub) { container.appendChild(renderHubCard(hub, overview)); });
  }

  function bindAddHubForm() {
    var form = ns.dom.byId("add-hub-form");
    if (!form) { return; }
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      var urlInput = ns.dom.byId("hub-url");
      var aliasInput = ns.dom.byId("hub-alias");
      var url = urlInput ? String(urlInput.value || "").trim() : "";
      if (!url) { ns.api.setStatus("请填写 Hub 地址", "error"); return; }
      var alias = aliasInput ? String(aliasInput.value || "").trim() : "";
      var submit = form.querySelector("button[type='submit']");
      if (submit) { submit.disabled = true; }
      ns.api.post("/api/v1/hubs", { url: url, alias: alias }).then(function (result) {
        if (urlInput) { urlInput.value = ""; }
        if (aliasInput) { aliasInput.value = ""; }
        ns.api.setStatus("已添加 Hub " + (result && result.hub ? result.hub.alias : ""), "ok");
        return refresh();
      }).catch(function (err) {
        ns.api.reportError(err);
      }).then(function () {
        if (submit) { submit.disabled = false; }
      });
    });
  }

  ns.hubs = { render: render, bindAddHubForm: bindAddHubForm };
})();
