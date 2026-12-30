/* 设置页入口：分区导航、全局刷新与各模块装配。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var state = { overview: null, connections: [], activeSection: "executors", refreshing: false };

  function selectSection(section) {
    var target = section || "executors";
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
    if (target === "hosts") { ns.hosts.load(); }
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
      var connectionPayload = results[1] || {};
      state.connections = Array.isArray(connectionPayload.connections) ? connectionPayload.connections : [];
      ns.overview.renderHostBar(state.overview);
      ns.overview.renderIdentities(state.overview, state.connections);
      ns.overview.renderHubExecutors(state.overview);
      ns.hubs.render(state.overview);
      if (state.activeSection === "hosts") { return ns.hosts.load(); }
      return null;
    }).catch(function (err) {
      ns.api.reportError(err);
    }).then(function () {
      state.refreshing = false;
      if (refreshButton) { refreshButton.disabled = false; }
    });
  }

  function init() {
    ns.overview.bindRegisterForm();
    ns.overview.bindExecutorFilters();
    ns.hubs.bindAddHubForm();
    ns.workspace.bind();
    ns.gitops.bind();
    ns.hosts.bind();
    Array.prototype.forEach.call(document.querySelectorAll("[data-section]"), function (buttonNode) {
      buttonNode.addEventListener("click", function () { selectSection(buttonNode.getAttribute("data-section")); });
    });
    var refreshButton = ns.dom.byId("refresh-all");
    if (refreshButton) { refreshButton.addEventListener("click", function () { refresh(); }); }
    ns.theme.init();
    selectSection("executors");
    refresh();
  }

  ns.app = { selectSection: selectSection, refresh: refresh, state: state };

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
