/* 顶部 Hub 绑定模块：未绑定时直接展示绑定入口；已绑定时展示当前默认 Hub，并支持切换与追加绑定。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var showAddForm = false;

  function setDrawerVisible(visible, allowCancel) {
    var drawer = ns.dom.byId("hub-add-drawer");
    var cancelBtn = ns.dom.byId("hub-add-cancel");
    if (drawer) { drawer.classList.toggle("mg-hidden", !visible); }
    if (cancelBtn) { cancelBtn.classList.toggle("mg-hidden", !allowCancel); }
  }

  function setDefaultHub(alias) {
    return ns.api.post("/api/v1/hubs/" + ns.api.enc(alias) + "/default", {}).then(function () {
      ns.api.setStatus("已将 " + alias + " 设为当前默认 Hub，并已通知本机架构师节点报到", "ok");
      return ns.app.refresh();
    });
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
    if (!window.confirm("确认移除 Hub 绑定 " + alias + "？（本地桥接将自动停止连接该 Hub）")) {
      return Promise.resolve();
    }
    return ns.api.del("/api/v1/hubs/" + ns.api.enc(alias)).then(function () {
      ns.api.setStatus("已移除 Hub 绑定：" + alias, "ok");
      return ns.app.refresh();
    });
  }

  function render(overview) {
    var dom = ns.dom;
    var body = dom.byId("hub-banner-body");
    if (!body) { return; }
    dom.clear(body);

    var hubs = Array.isArray(overview && overview.hubs) ? overview.hubs : [];
    var defaultAlias = (overview && overview.default_hub) || "";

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
            text: "尚未绑定任何 Hub。未绑定前，本机执行器与架构师客户端不会自动连接任何服务端；绑定后将自动向 Hub 报到以便在控制台一键授权。"
          })
        ])
      ]));
      setDrawerVisible(true, false);
      return;
    }

    var activeHub = hubs.find(function (h) { return h.is_default || h.alias === defaultAlias; }) || hubs[0];
    var otherHubs = hubs.filter(function (h) { return h.alias !== activeHub.alias; });
    var onlineCount = Array.isArray(overview && overview.online_clients)
      ? overview.online_clients.filter(function (c) { return c.online; }).length
      : 0;
    var pendingCount = Array.isArray(overview && overview.online_clients)
      ? overview.online_clients.filter(function (c) { return c.state === "pending_approval"; }).length
      : 0;

    var statusBadge = activeHub.hub_error
      ? dom.badge("连接异常", "warn")
      : dom.badge("已绑定", "ok");

    var headLeft = dom.el("div", { className: "mg-hub-active-info" }, [
      dom.el("div", { className: "mg-hub-title-row" }, [
        dom.el("span", { className: "mg-hub-eyebrow", text: "当前 Hub" }),
        dom.el("strong", { className: "mg-hub-name", text: activeHub.alias }),
        statusBadge,
        dom.badge("在线 " + onlineCount, onlineCount > 0 ? "ok" : "muted"),
        pendingCount > 0 ? dom.badge("待授权 " + pendingCount, "warn") : null
      ]),
      dom.el("div", { className: "mg-hub-url-line" }, [
        dom.el("code", { text: activeHub.url })
      ]),
      activeHub.hub_error
        ? dom.el("div", { className: "mg-muted", text: "提示：" + activeHub.hub_error })
        : null
    ]);

    var headActions = dom.el("div", { className: "mg-action-row" }, [
      dom.button("向 Hub 报到节点", "", function () { return announceHub(activeHub.alias); }),
      dom.button(showAddForm ? "收起添加" : "+ 添加 Hub", "mg-btn-primary", function () {
        showAddForm = !showAddForm;
        setDrawerVisible(showAddForm, true);
        render(overview);
      }),
      dom.button("解绑", "mg-btn-danger", function () { return removeHub(activeHub.alias); })
    ]);

    body.appendChild(dom.el("div", { className: "mg-hub-active-row" }, [headLeft, headActions]));

    if (otherHubs.length > 0) {
      var listNode = dom.el("div", { className: "mg-hub-others" }, [
        dom.el("span", { className: "mg-meta-label", text: "其他已绑定 Hub：" })
      ].concat(otherHubs.map(function (hub) {
        return dom.el("div", { className: "mg-hub-pill" }, [
          dom.el("strong", { text: hub.alias }),
          dom.el("code", { text: hub.url }),
          dom.button("设为当前", "", function () { return setDefaultHub(hub.alias); }),
          dom.button("移除", "mg-btn-danger", function () { return removeHub(hub.alias); })
        ]);
      })));
      body.appendChild(listNode);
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
        var announced = Array.isArray(payload.announced) ? payload.announced : [];
        var suffix = announced.length > 0 ? "，已自动向 Hub 报到架构师节点，可前往 Hub 一键授权" : "";
        ns.api.setStatus("已绑定 Hub：" + (added.alias || url) + suffix, "ok");
        return ns.app.refresh();
      }).catch(function (err) {
        ns.api.reportError(err);
      }).then(function () {
        if (submitButton) { submitButton.disabled = false; }
      });
    });
  }

  ns.hubs = { render: render, bindAddHubForm: bindAddHubForm };
})();
