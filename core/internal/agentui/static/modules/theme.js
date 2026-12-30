/* 主题控制：复用 /sdk/theme-manager.js 的 MaesGateThemeManager，驱动三套官方主题与 light/dark/system 切换。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var manager = null;

  function modeButtons() {
    return Array.prototype.slice.call(document.querySelectorAll("[data-color-mode-option]"));
  }

  function themeSelect() { return document.getElementById("theme-select"); }

  function appendOption(select, value, label) {
    var option = document.createElement("option");
    option.value = value;
    option.textContent = label;
    select.appendChild(option);
  }

  function render(snapshot) {
    if (!snapshot) { return; }
    var requestedMode = String(snapshot.colorMode || "system");
    modeButtons().forEach(function (button) {
      var active = button.getAttribute("data-color-mode-option") === requestedMode;
      button.classList.toggle("active", active);
      button.setAttribute("aria-pressed", active ? "true" : "false");
    });
    var select = themeSelect();
    if (!select) { return; }
    var themes = Array.isArray(snapshot.themes) ? snapshot.themes : [];
    var currentId = String(snapshot.themeId || "");
    if (!themes.length) {
      if (!select.options.length) { appendOption(select, "maesgate-studio", "MaesGate Studio"); }
      select.value = currentId || "maesgate-studio";
      return;
    }
    ns.dom.clear(select);
    var seen = {};
    themes.forEach(function (item) {
      if (!item || !item.id) { return; }
      seen[item.id] = true;
      var label = item.name ? String(item.name) : String(item.id);
      if (String(item.source || "") === "external") { label += "（外部）"; }
      appendOption(select, String(item.id), label);
    });
    if (currentId && !seen[currentId]) { appendOption(select, currentId, currentId); }
    if (currentId) { select.value = currentId; }
    select.disabled = false;
  }

  function init() {
    manager = window.MaesGateThemeManager || null;
    var select = themeSelect();
    if (!manager || typeof manager.init !== "function") {
      if (select) { select.disabled = true; }
      modeButtons().forEach(function (button) { button.disabled = true; });
      ns.api.setStatus("主题管理器不可用，已退回基础样式", "warn");
      return;
    }
    modeButtons().forEach(function (button) {
      button.addEventListener("click", function () {
        var mode = button.getAttribute("data-color-mode-option") || "system";
        try { manager.setColorMode(mode); } catch (err) { ns.api.reportError(err); }
      });
    });
    if (select) {
      select.addEventListener("change", function () {
        var themeId = select.value;
        if (!themeId || typeof manager.setTheme !== "function") { return; }
        Promise.resolve(manager.setTheme(themeId)).catch(function (err) {
          ns.api.reportError(err);
          render(typeof manager.getState === "function" ? manager.getState() : null);
        });
      });
    }
    if (typeof manager.subscribe === "function") {
      manager.subscribe(function (snapshot) { render(snapshot); });
    }
    render(typeof manager.getState === "function" ? manager.getState() : null);
    Promise.resolve(manager.init({
      container: function () { return document.getElementById("agentui-shell"); },
      core: window.MaesGateCore || null
    })).then(function (snapshot) {
      render(snapshot);
    }).catch(function (err) {
      ns.api.reportError(err);
    });
  }

  ns.theme = { init: init, render: render };
})();
