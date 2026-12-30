/* 安全 DOM 渲染工具：全部通过 createElement / textContent 构建，不使用字符串拼接注入。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};

  function byId(id) { return document.getElementById(id); }

  function clear(node) {
    if (!node) { return; }
    while (node.firstChild) { node.removeChild(node.firstChild); }
  }

  function el(tag, options, children) {
    var node = document.createElement(tag);
    var opts = options || {};
    if (opts.className) { node.className = opts.className; }
    if (opts.text !== undefined && opts.text !== null) { node.textContent = String(opts.text); }
    if (opts.attrs) {
      Object.keys(opts.attrs).forEach(function (key) {
        if (opts.attrs[key] !== undefined && opts.attrs[key] !== null) {
          node.setAttribute(key, String(opts.attrs[key]));
        }
      });
    }
    if (opts.on) {
      Object.keys(opts.on).forEach(function (eventName) {
        node.addEventListener(eventName, opts.on[eventName]);
      });
    }
    var list = children || [];
    list.forEach(function (child) {
      if (child === null || child === undefined) { return; }
      if (typeof child === "string") { node.appendChild(document.createTextNode(child)); }
      else { node.appendChild(child); }
    });
    return node;
  }

  function badge(text, kind) {
    return el("span", { className: "mg-badge" + (kind ? " mg-badge-" + kind : ""), text: text });
  }

  function metaItem(label, value) {
    var valueNode;
    if (value instanceof Node) { valueNode = value; }
    else { valueNode = el("span", { className: "mg-meta-value", text: displayValue(value) }); }
    return el("div", { className: "mg-meta-item" }, [
      el("span", { className: "mg-meta-label", text: label }),
      valueNode
    ]);
  }

  function displayValue(value) {
    if (value === null || value === undefined) { return "—"; }
    if (typeof value === "string") { return value.trim() === "" ? "—" : value; }
    return String(value);
  }

  function bindBusy(node, handler) {
    if (!node) { return; }
    node.addEventListener("click", function (event) {
      if (node.disabled) { return; }
      node.disabled = true;
      Promise.resolve()
        .then(function () { return handler(event); })
        .catch(function (err) { ns.api.reportError(err); })
        .then(function () { node.disabled = false; });
    });
  }

  function button(label, className, handler) {
    var node = el("button", { className: "mg-btn" + (className ? " " + className : ""), text: label });
    node.type = "button";
    bindBusy(node, handler);
    return node;
  }

  function empty(message) {
    return el("div", { className: "mg-empty", text: message });
  }

  function code(text) {
    return el("pre", { className: "mg-code" }, [el("code", { text: displayValue(text) })]);
  }

  function safeJson(value) {
    try { return JSON.stringify(value, null, 2); } catch (err) { return String(value); }
  }

  function renderValue(value, depth) {
    if (value === null || value === undefined) { return document.createTextNode("—"); }
    if (Array.isArray(value)) {
      if (value.length === 0) { return document.createTextNode("（空）"); }
      var allPrimitive = value.every(function (item) {
        return item === null || typeof item !== "object";
      });
      if (allPrimitive) {
        return document.createTextNode(value.map(displayValue).join(", "));
      }
      return el("div", { className: "mg-kv-nested" }, value.map(function (item, index) {
        return el("div", {}, [
          el("span", { className: "mg-meta-label", text: "[" + index + "]" }),
          (item !== null && typeof item === "object" && depth < 5)
            ? kvList(item, depth + 1)
            : el("span", { text: displayValue(item) })
        ]);
      }));
    }
    if (typeof value === "object") {
      if (depth >= 5) { return el("pre", { className: "mg-code", text: safeJson(value) }); }
      return kvList(value, depth + 1);
    }
    return document.createTextNode(displayValue(value));
  }

  function kvList(object, depth) {
    var list = el("dl", { className: "mg-kv" });
    Object.keys(object || {}).forEach(function (key) {
      list.appendChild(el("dt", { text: key }));
      var dd = el("dd");
      dd.appendChild(renderValue(object[key], depth || 0));
      list.appendChild(dd);
    });
    return list;
  }

  function kv(object) { return kvList(object || {}, 0); }

  function table(headers, rows) {
    var headRow = el("tr", {}, headers.map(function (header) {
      return el("th", { text: header });
    }));
    var body = el("tbody");
    rows.forEach(function (row) {
      var tr = el("tr");
      row.forEach(function (cellValue) {
        var td = el("td");
        if (cellValue instanceof Node) { td.appendChild(cellValue); }
        else { td.textContent = displayValue(cellValue); }
        tr.appendChild(td);
      });
      body.appendChild(tr);
    });
    var tableNode = el("table", { className: "mg-table" }, [
      el("thead", {}, [headRow]),
      body
    ]);
    return el("div", { className: "mg-table-wrap" }, [tableNode]);
  }

  function timeText(value) {
    if (!value) { return "—"; }
    return String(value);
  }

  function copyText(text) {
    var value = String(text || "");
    if (!value) { return Promise.reject(new Error("没有可复制的内容")); }
    if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
      return navigator.clipboard.writeText(value);
    }
    return new Promise(function (resolve, reject) {
      var area = document.createElement("textarea");
      area.value = value;
      area.setAttribute("readonly", "readonly");
      area.className = "mg-hidden";
      document.body.appendChild(area);
      area.select();
      var ok = false;
      try { ok = document.execCommand("copy"); } catch (err) { ok = false; }
      document.body.removeChild(area);
      if (ok) { resolve(); } else { reject(new Error("当前环境不支持自动复制，请手动选择文本")); }
    });
  }

  ns.dom = {
    byId: byId,
    clear: clear,
    el: el,
    badge: badge,
    metaItem: metaItem,
    displayValue: displayValue,
    bindBusy: bindBusy,
    button: button,
    empty: empty,
    code: code,
    kv: kv,
    kvList: kvList,
    table: table,
    timeText: timeText,
    copyText: copyText
  };
})();
