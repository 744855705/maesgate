/* 设置页入口：顶部 Hub 绑定、4 分区切换、SSE 实时推送与静默保底刷新。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var AUTO_REFRESH_MS = 5000;
  var SSE_DEBOUNCE_MS = 150;
  var state = {
    overview: null,
    connections: [],
    workspaces: [],
    installGuide: null,
    activeSection: "clients",
    refreshing: false,
    pendingSilent: false,
    lastHubsSig: "",
    lastClientsSig: "",
    lastHostsSig: "",
    eventSource: null,
    debounceTimer: null,
    pollTimer: null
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
      "仅监听 127.0.0.1",
      "实时刷新"
    ].filter(Boolean);
    node.textContent = parts.join(" · ");
  }

  function isEditingInside(containerId) {
    var active = document.activeElement;
    if (!active) { return false; }
    var tag = String(active.tagName || "").toUpperCase();
    if (tag !== "INPUT" && tag !== "TEXTAREA" && tag !== "SELECT") { return false; }
    var container = ns.dom.byId(containerId);
    return Boolean(container && container.contains(active));
  }

  function safeSig(value) {
    try {
      return JSON.stringify(value);
    } catch (_err) {
      return String(Date.now());
    }
  }

  function renderActiveHubView() {
    if (!state.overview) { return; }
    state.lastHubsSig = "";
    state.lastClientsSig = "";
    state.lastHostsSig = "";
    ns.hubs.render(state.overview);
    ns.overview.renderOnlineClients(state.overview, state.connections);
    ns.hosts.render(state.overview);
  }

  function refresh(options) {
    var silent = Boolean(options && options.silent);
    if (state.refreshing) {
      if (silent) { state.pendingSilent = true; }
      return Promise.resolve();
    }
    state.refreshing = true;
    var refreshButton = ns.dom.byId("refresh-all");
    if (refreshButton && !silent) { refreshButton.disabled = true; }
    return Promise.all([
      ns.api.get("/api/v1/overview"),
      ns.api.get("/api/v1/connections")
    ]).then(function (results) {
      state.overview = results[0] || {};
      var connPayload = results[1] || {};
      state.connections = Array.isArray(connPayload.connections) ? connPayload.connections : [];
      renderDeviceSummary(state.overview);

      var hubsSig = safeSig({
        default_hub: state.overview.default_hub || "",
        hubs: state.overview.hubs || [],
        clients_summary: (state.overview.online_clients || []).map(function (c) {
          return { id: c.id, online: c.online, state: c.state };
        })
      });
      if (!silent || hubsSig !== state.lastHubsSig) {
        state.lastHubsSig = hubsSig;
        ns.hubs.render(state.overview);
      }

      var clientsSig = safeSig({
        online_clients: state.overview.online_clients || [],
        connections: state.connections
      });
      if (!silent || (clientsSig !== state.lastClientsSig && !isEditingInside("online-clients-list"))) {
        state.lastClientsSig = clientsSig;
        ns.overview.renderOnlineClients(state.overview, state.connections);
      }

      var hostsSig = safeSig({
        online_clients: state.overview.online_clients || [],
        hub_executors: state.overview.hub_executors || []
      });
      if (!silent || hostsSig !== state.lastHostsSig) {
        state.lastHostsSig = hostsSig;
        ns.hosts.render(state.overview);
      }

      if (!silent) {
        if (state.activeSection === "workspaces") { return ns.workspace.load(); }
        if (state.activeSection === "install") { return ns.install.load(); }
      }
      return null;
    }).catch(function (err) {
      if (!silent) { ns.api.reportError(err); }
    }).then(function () {
      state.refreshing = false;
      if (refreshButton && !silent) { refreshButton.disabled = false; }
      if (state.pendingSilent) {
        state.pendingSilent = false;
        scheduleSilentRefresh(SSE_DEBOUNCE_MS);
      }
    });
  }

  function scheduleSilentRefresh(delayMs) {
    if (document.visibilityState === "hidden") { return; }
    if (state.debounceTimer) { clearTimeout(state.debounceTimer); }
    state.debounceTimer = setTimeout(function () {
      state.debounceTimer = null;
      refresh({ silent: true });
    }, typeof delayMs === "number" ? delayMs : SSE_DEBOUNCE_MS);
  }

  function connectLiveEvents() {
    if (typeof window.EventSource !== "function") { return; }
    if (state.eventSource) {
      try { state.eventSource.close(); } catch (_err) { /* ignore */ }
    }
    var es = new window.EventSource("/api/v1/events");
    es.addEventListener("state_changed", function () {
      scheduleSilentRefresh(SSE_DEBOUNCE_MS);
    });
    state.eventSource = es;
  }

  function startAutoRefresh() {
    connectLiveEvents();
    if (state.pollTimer) { clearInterval(state.pollTimer); }
    state.pollTimer = setInterval(function () {
      if (document.visibilityState !== "hidden") {
        refresh({ silent: true });
      }
    }, AUTO_REFRESH_MS);

    document.addEventListener("visibilitychange", function () {
      if (document.visibilityState === "visible") {
        scheduleSilentRefresh(50);
      }
    });
    window.addEventListener("focus", function () {
      scheduleSilentRefresh(50);
    });
    window.addEventListener("beforeunload", function () {
      if (state.eventSource) {
        try { state.eventSource.close(); } catch (_err) { /* ignore */ }
      }
      if (state.pollTimer) { clearInterval(state.pollTimer); }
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
    startAutoRefresh();
  }

  ns.app = { selectSection: selectSection, refresh: refresh, renderActiveHubView: renderActiveHubView, state: state };

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
