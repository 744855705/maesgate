/* 同源 JSON API 客户端与全局状态条（仅访问本机 127.0.0.1 同源接口）。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var statusEl = null;

  function statusElement() {
    if (!statusEl) { statusEl = document.getElementById("global-status"); }
    return statusEl;
  }

  function setStatus(message, kind) {
    var el = statusElement();
    if (!el) { return; }
    el.textContent = message || "";
    el.className = "mg-status-bar" + (kind ? " status-" + kind : "");
  }

  function reportError(err) {
    var message = err && err.message ? err.message : String(err);
    setStatus(message, "error");
  }

  function request(method, path, body) {
    var options = {
      method: method,
      credentials: "same-origin",
      headers: { "Accept": "application/json" }
    };
    if (body !== undefined) {
      options.headers["Content-Type"] = "application/json";
      options.body = JSON.stringify(body);
    }
    return fetch(path, options).then(function (resp) {
      return resp.text().then(function (raw) {
        var payload = {};
        if (raw) {
          try { payload = JSON.parse(raw); } catch (err) { payload = {}; }
        }
        if (!resp.ok) {
          var message = payload.message || payload.error || ("HTTP " + resp.status);
          var error = new Error(message);
          error.status = resp.status;
          error.code = payload.error || "";
          throw error;
        }
        return payload;
      });
    });
  }

  function enc(value) { return encodeURIComponent(String(value)); }

  ns.api = {
    setStatus: setStatus,
    reportError: reportError,
    request: request,
    get: function (path) { return request("GET", path); },
    post: function (path, body) { return request("POST", path, body === undefined ? {} : body); },
    del: function (path) { return request("DELETE", path); },
    enc: enc
  };
})();
