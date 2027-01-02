/* 设置页入口：顶部 Hub 绑定、4 分区切换与全局刷新。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var state = {
    overview: null,
    connections: [],
    workspaces: [],
    installGuide: null,
    activeSection: "clients",
    refreshing: false
  };

  function selectSection(section) {
    var target = section || "clients";
    state.activeSection = target;
    Array.prototype.forEach.call(document.querySelectorAll("[data-section]"), function (buttonNode) {
      var active = buttonNode.getAttribute("data-section") === target;
      buttonNode.classList.toggle("active", active);
      buttonNode.setAttribute("aria-selected", active ? "true" : "false");
    });
    Array.prototype.forEach.call(document.querySelectorAll("[data-section-panel]"), function (panel) {
      var active = panel.getAttribute("data-section-panel") === target;
      panel.classList.toggle("mg-hidden", !active);
      panel.setAttribute("aria-hidden", active ? "false" : "true");
    });
    if (target === "workspaces") { ns.workspace.load(); }
    if (target === "install") { ns.install.load(); }
  }

  function renderDeviceSummary(overview) {
    var info = (overview && overview.host_info) || {};
    var node = ns.dom.byId("device-summary");
    if (!node) { return; }
    var parts = [
      info.hostname || "localhost",
      (info.os && info.arch) ? (info.os + "/" + info.arch) : "",
      info.version ? ("v" + info.version) : "",
      "仅监听 127.0.0.1"
    ].filter(Boolean);
    node.textContent = parts.join(" · ");
  }

  function refresh() {
    if (state.refreshing) { return Promise.resolve(); }
    state.refreshing = true;
    var refreshButton = ns.dom.byId("refresh-all");
    if (refreshButton) { refreshButton.disabled = true; }
    return Promise.all([
      ns.api.get("/api/v1/overview"),
      ns.api.get("/api/v1/connections")
    ]).then(function (results) {
      state.overview = results[0] || {};
      var connPayload = results[1] || {};
      state.connections = Array.isArray(connPayload.connections) ? connPayload.connections : [];
      renderDeviceSummary(state.overview);
      ns.hubs.render(state.overview);
      ns.overview.renderOnlineClients(state.overview, state.connections);
      ns.hosts.render(state.overview);
      if (state.activeSection === "workspaces") { return ns.workspace.load(); }
      if (state.activeSection === "install") { return ns.install.load(); }
      return null;
    }).catch(function (err) {
      ns.api.reportError(err);
    }).then(function () {
      state.refreshing = false;
      if (refreshButton) { refreshButton.disabled = false; }
    });
  }

  function init() {
    ns.hubs.bindAddHubForm();
    ns.workspace.bind();
    ns.install.bind();
    Array.prototype.forEach.call(document.querySelectorAll("[data-section]"), function (buttonNode) {
      buttonNode.addEventListener("click", function () {
        selectSection(buttonNode.getAttribute("data-section"));
      });
    });
    var refreshButton = ns.dom.byId("refresh-all");
    if (refreshButton) { refreshButton.addEventListener("click", function () { refresh(); }); }
    ns.theme.init();
    selectSection("clients");
    refresh();
  }

  ns.app = { selectSection: selectSection, refresh: refresh, state: state };

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
