/* 客户端安装模块：列出支持的客户端卡片，点击任意卡片才展开该客户端的安装命令与 MCP 配置。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var guides = [];
  var selectedId = "";

  function findSelected() {
    for (var i = 0; i < guides.length; i += 1) {
      if (guides[i].id === selectedId) { return guides[i]; }
    }
    return guides.length > 0 ? guides[0] : null;
  }

  function statusBadge(client) {
    if (client.online) { return ns.dom.badge("在线", "ok"); }
    if (client.installed) { return ns.dom.badge("已安装", "accent"); }
    return ns.dom.badge("未安装", "muted");
  }

  function renderTabs() {
    var dom = ns.dom;
    var root = dom.byId("install-client-tabs");
    if (!root) { return; }
    dom.clear(root);

    guides.forEach(function (client) {
      var active = client.id === selectedId;
      var card = dom.el("button", {
        className: "mg-install-card" + (active ? " active" : ""),
        attrs: { type: "button", "aria-pressed": active ? "true" : "false" },
        on: {
          click: function () {
            selectedId = client.id;
            renderTabs();
            renderDetail(client);
          }
        }
      }, [
        dom.el("div", { className: "mg-tile-head" }, [
          dom.el("strong", { text: client.name }),
          statusBadge(client)
        ]),
        dom.el("span", { className: "mg-muted", text: client.role_label + " · " + client.id })
      ]);
      root.appendChild(card);
    });
  }

  function renderDetail(client) {
    var dom = ns.dom;
    var panel = dom.byId("install-client-detail");
    if (!panel) { return; }
    dom.clear(panel);
    if (!client) {
      panel.appendChild(dom.empty("暂无可展示的客户端安装说明。"));
      return;
    }

    panel.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("div", { className: "mg-card-title" }, [
        dom.el("h3", { text: client.name }),
        dom.badge(client.role_label, "accent"),
        statusBadge(client)
      ]),
      dom.el("code", { className: "mg-muted", text: client.package_name })
    ]));

    panel.appendChild(dom.el("p", { className: "mg-hint", text: client.summary }));

    if (Array.isArray(client.steps) && client.steps.length > 0) {
      var ol = dom.el("ol", { className: "mg-step-list" }, client.steps.map(function (step) {
        return dom.el("li", { text: step });
      }));
      panel.appendChild(ol);
    }

    var commands = Array.isArray(client.commands) ? client.commands : [];
    if (commands.length > 0) {
      var cmdBlock = dom.el("div", { className: "mg-subpanel" }, [
        dom.el("div", { className: "mg-panel-head" }, [
          dom.el("h3", { text: "安装与启动命令" }),
          dom.button("复制全部命令", "mg-btn-primary", function () {
            return dom.copyText(commands.join("\n")).then(function () {
              ns.api.setStatus("已复制 " + client.name + " 安装命令", "ok");
            });
          })
        ]),
        dom.code(commands.join("\n"))
      ]);
      panel.appendChild(cmdBlock);
    }

    if (client.mcp_snippet) {
      var snippetText = JSON.stringify(client.mcp_snippet, null, 2);
      var mcpBlock = dom.el("div", { className: "mg-subpanel" }, [
        dom.el("div", { className: "mg-panel-head" }, [
          dom.el("h3", { text: "MCP 配置参考（" + (client.mcp_config_path || "") + "）" }),
          dom.button("复制配置", "", function () {
            return dom.copyText(snippetText).then(function () {
              ns.api.setStatus("已复制 " + client.name + " MCP 配置", "ok");
            });
          })
        ]),
        dom.code(snippetText)
      ]);
      panel.appendChild(mcpBlock);
    }
  }

  function load() {
    return ns.api.get("/api/v1/install-guide").then(function (payload) {
      guides = Array.isArray(payload.clients) ? payload.clients : [];
      if (!selectedId && guides.length > 0) {
        selectedId = guides[0].id;
      }
      renderTabs();
      renderDetail(findSelected());
    }).catch(function (err) {
      ns.api.reportError(err);
    });
  }

  function bind() {}

  ns.install = { bind: bind, load: load };
})();
