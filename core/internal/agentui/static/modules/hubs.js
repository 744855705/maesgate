/* 顶部 Hub 标签中心：所有已绑定 Hub 同时在线接单；每个 Hub 为一个标签页，切换标签仅查看该 Hub 下节点的授权状态，绝不断开其他 Hub 连接。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var showAddForm = false;
  var selectedHubAlias = "";
  var STORAGE_KEY = "mg-agentui-selected-hub";

  function readSavedHub() {
    try {
      return String(window.sessionStorage.getItem(STORAGE_KEY) || "").trim();
    } catch (_err) {
      return "";
    }
  }

  function saveSelectedHub(alias) {
    selectedHubAlias = String(alias || "").trim();
    try {
      if (selectedHubAlias) {
        window.sessionStorage.setItem(STORAGE_KEY, selectedHubAlias);
      } else {
        window.sessionStorage.removeItem(STORAGE_KEY);
      }
    } catch (_err) { /* ignore storage errors */ }
  }

  function resolveSelectedHub(overview) {
    var hubs = Array.isArray(overview && overview.hubs) ? overview.hubs : [];
    if (hubs.length === 0) {
      selectedHubAlias = "";
      return null;
    }
    if (!selectedHubAlias) {
      selectedHubAlias = readSavedHub();
    }
    var found = selectedHubAlias
      ? hubs.find(function (h) { return h.alias === selectedHubAlias || h.hub_id === selectedHubAlias; })
      : null;
    if (!found) {
      found = hubs[0];
      saveSelectedHub(found.alias);
    }
    return found;
  }

  function selectHub(alias) {
    saveSelectedHub(alias);
    if (ns.app && typeof ns.app.renderActiveHubView === "function") {
      ns.app.renderActiveHubView();
    }
  }

  function setDrawerVisible(visible, allowCancel) {
    var drawer = ns.dom.byId("hub-add-drawer");
    var cancelBtn = ns.dom.byId("hub-add-cancel");
    if (drawer) { drawer.classList.toggle("mg-hidden", !visible); }
    if (cancelBtn) { cancelBtn.classList.toggle("mg-hidden", !allowCancel); }
  }

  function announceHub(alias) {
    return ns.api.post("/api/v1/hubs/" + ns.api.enc(alias) + "/announce", {}).then(function (payload) {
      var list = Array.isArray(payload.announced) ? payload.announced : [];
      if (list.length === 0) {
        ns.api.setStatus("已触发向 Hub " + alias + " 同步（当前无本地架构师节点）", "ok");
      } else {
        ns.api.setStatus("已向 Hub " + alias + " 重新报到 " + list.length + " 个架构师节点，可在 Hub 控制台一键授权", "ok");
      }
      return ns.app.refresh();
    });
  }

  function removeHub(alias) {
    if (!window.confirm("确认解绑 Hub " + alias + "？（仅断开该 Hub 的连接，不影响其他已绑定 Hub）")) {
      return Promise.resolve();
    }
    return ns.api.del("/api/v1/hubs/" + ns.api.enc(alias)).then(function () {
      if (selectedHubAlias === alias) { saveSelectedHub(""); }
      ns.api.setStatus("已解绑 Hub：" + alias, "ok");
      return ns.app.refresh();
    });
  }

  function hubStats(hub, overview) {
    var clients = Array.isArray(overview && overview.online_clients) ? overview.online_clients : [];
    var scoped = clients.filter(function (c) {
      return (hub.hub_id && c.hub_id === hub.hub_id) || c.hub_alias === hub.alias;
    });
    var authorized = scoped.filter(function (c) { return c.authorized && c.state === "online"; }).length;
    var pending = scoped.filter(function (c) { return c.state === "pending_approval"; }).length;
    return {
      authorized: typeof hub.authorized_count === "number" ? hub.authorized_count : authorized,
      pending: typeof hub.pending_count === "number" ? hub.pending_count : pending
    };
  }

  function render(overview) {
    var dom = ns.dom;
    var body = dom.byId("hub-banner-body");
    if (!body) { return; }
    dom.clear(body);

    var hubs = Array.isArray(overview && overview.hubs) ? overview.hubs : [];

    if (hubs.length === 0) {
      showAddForm = true;
      body.appendChild(dom.el("div", { className: "mg-hub-unbound" }, [
        dom.el("div", { className: "mg-hub-unbound-text" }, [
          dom.el("div", { className: "mg-hub-title-row" }, [
            dom.el("h2", { text: "绑定 MaesGate Hub" }),
            dom.badge("未绑定", "warn")
          ]),
          dom.el("p", {
            className: "mg-hint",
            text: "尚未绑定任何 Hub。支持同时绑定多个 Hub，所有已绑定 Hub 并发连接接单；绑定后本机执行器与架构师将自动报到以便一键授权。"
          })
        ])
      ]));
      setDrawerVisible(true, false);
      return;
    }

    var activeHub = resolveSelectedHub(overview);
    var tabNodes = hubs.map(function (hub) {
      var isSelected = activeHub && hub.alias === activeHub.alias;
      var stats = hubStats(hub, overview);
      var dotClass = hub.hub_error
        ? "mg-hub-dot mg-hub-dot-warn"
        : (stats.authorized > 0 ? "mg-hub-dot mg-hub-dot-ok" : "mg-hub-dot mg-hub-dot-pending");
      var tabChildren = [
        dom.el("span", { className: dotClass, attrs: { "aria-hidden": "true" } }),
        dom.el("span", { className: "mg-hub-tab-name", text: hub.alias })
      ];
      if (stats.authorized > 0) {
        tabChildren.push(dom.badge("在线 " + stats.authorized, "ok"));
      }
      if (stats.pending > 0) {
        tabChildren.push(dom.badge("待授权 " + stats.pending, "warn"));
      }
      var btn = dom.el("button", {
        className: isSelected ? "mg-hub-tab active" : "mg-hub-tab",
        attrs: {
          type: "button",
          role: "tab",
          "aria-selected": isSelected ? "true" : "false",
          "data-hub-tab": hub.alias,
          title: hub.url + "（点击查看该 Hub 的节点授权状态，不会断开其他 Hub）"
        }
      }, tabChildren);
      btn.addEventListener("click", function () {
        selectHub(hub.alias);
      });
      return btn;
    });

    var addToggleBtn = dom.button(showAddForm ? "收起添加" : "+ 绑定新 Hub", "mg-btn-primary mg-hub-add-btn", function () {
      showAddForm = !showAddForm;
      setDrawerVisible(showAddForm, true);
      render(overview);
    });

    body.appendChild(dom.el("div", { className: "mg-hub-tabs-bar" }, [
      dom.el("div", { className: "mg-hub-tabs", attrs: { role: "tablist", "aria-label": "已绑定 Hub 标签" } }, tabNodes),
      addToggleBtn
    ]));

    if (activeHub) {
      var activeStats = hubStats(activeHub, overview);
      var statusBadge = activeHub.hub_error
        ? dom.badge("连接异常", "warn")
        : dom.badge("并发在线", "ok");

      var headLeft = dom.el("div", { className: "mg-hub-active-info" }, [
        dom.el("div", { className: "mg-hub-title-row" }, [
          dom.el("strong", { className: "mg-hub-name", text: activeHub.alias }),
          statusBadge,
          dom.badge("已授权在线 " + activeStats.authorized, activeStats.authorized > 0 ? "ok" : "muted"),
          activeStats.pending > 0 ? dom.badge("待授权 " + activeStats.pending, "warn") : null
        ]),
        dom.el("div", { className: "mg-hub-url-line" }, [
          dom.el("code", { text: activeHub.url })
        ]),
        dom.el("p", {
          className: "mg-hint",
          text: hubs.length > 1
            ? "共绑定 " + hubs.length + " 个 Hub，本机执行器同时连接全部已授权 Hub 并发接单；不设默认 Hub，架构师每次使用时按需选择目标 Hub，切换标签不会断开其他 Hub。"
            : "本机执行器与架构师已接入该 Hub；不设默认 Hub，可点击「+ 绑定新 Hub」同时接入多台任务中心并发接单。"
        }),
        activeHub.hub_error
          ? dom.el("div", { className: "mg-warn-text", text: "提示：" + activeHub.hub_error })
          : null
      ]);

      var actions = [
        dom.button("向该 Hub 报到节点", "", function () { return announceHub(activeHub.alias); }),
        dom.button("解绑该 Hub", "mg-btn-danger", function () { return removeHub(activeHub.alias); })
      ];

      body.appendChild(dom.el("div", { className: "mg-hub-active-row mg-hub-tab-panel" }, [
        headLeft,
        dom.el("div", { className: "mg-action-row" }, actions)
      ]));
    }

    setDrawerVisible(showAddForm, true);
  }

  function bindAddHubForm() {
    var form = ns.dom.byId("add-hub-form");
    var cancelBtn = ns.dom.byId("hub-add-cancel");
    if (cancelBtn) {
      cancelBtn.addEventListener("click", function () {
        showAddForm = false;
        setDrawerVisible(false, true);
        if (ns.app.state.overview) { render(ns.app.state.overview); }
      });
    }
    if (!form) { return; }
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      var urlInput = ns.dom.byId("hub-url");
      var aliasInput = ns.dom.byId("hub-alias");
      var url = urlInput ? urlInput.value.trim() : "";
      var alias = aliasInput ? aliasInput.value.trim() : "";
      if (!url) {
        ns.api.setStatus("请填写 Hub 地址", "warn");
        return;
      }
      var submitButton = form.querySelector("button[type='submit']");
      if (submitButton) { submitButton.disabled = true; }
      ns.api.post("/api/v1/hubs", { url: url, alias: alias }).then(function (payload) {
        var added = payload.hub || {};
        if (urlInput) { urlInput.value = ""; }
        if (aliasInput) { aliasInput.value = ""; }
        showAddForm = false;
        if (added.alias) { saveSelectedHub(added.alias); }
        var announced = Array.isArray(payload.announced) ? payload.announced : [];
        var suffix = announced.length > 0 ? "，已自动报到架构师节点，可前往该 Hub 一键授权" : "";
        ns.api.setStatus("已并发接入 Hub：" + (added.alias || url) + suffix, "ok");
        return ns.app.refresh();
      }).catch(function (err) {
        ns.api.reportError(err);
      }).then(function () {
        if (submitButton) { submitButton.disabled = false; }
      });
    });
  }

  ns.hubs = {
    render: render,
    bindAddHubForm: bindAddHubForm,
    getSelectedHub: resolveSelectedHub,
    selectHub: selectHub
  };
})();
