/* 在线诊断模块：严格只展示当前选中 Hub（或未绑定本机）下在线的客户端诊断信息，离线宿主不展示。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};

  function copyWithToast(label, text) {
    return ns.dom.copyText(text).then(function () {
      ns.api.setStatus("已复制 " + label, "ok");
    });
  }

  function render(overview) {
    var dom = ns.dom;
    var container = dom.byId("diagnostics-list");
    var summary = dom.byId("diagnostics-summary");
    if (!container) { return; }
    dom.clear(container);

    var selectedHub = ns.hubs && typeof ns.hubs.getSelectedHub === "function"
      ? ns.hubs.getSelectedHub(overview)
      : null;
    var clients = Array.isArray(overview && overview.online_clients) ? overview.online_clients : [];
    var scoped = selectedHub
      ? clients.filter(function (c) {
        return (selectedHub.hub_id && c.hub_id === selectedHub.hub_id) || c.hub_alias === selectedHub.alias;
      })
      : clients;
    var onlineOnly = scoped.filter(function (c) { return c.online === true; });

    if (summary) {
      summary.textContent = selectedHub
        ? ("Hub「" + selectedHub.alias + "」在线 " + onlineOnly.length + " 个")
        : ("在线 " + onlineOnly.length + " 个");
    }
    if (onlineOnly.length === 0) {
      container.appendChild(dom.empty("当前没有在线客户端可诊断。请先启动客户端并保持至少一个客户端在线。"));
      return;
    }

    onlineOnly.forEach(function (client) {
      var children = [
        dom.el("div", { className: "mg-card-head" }, [
          dom.el("div", { className: "mg-card-title" }, [
            dom.el("strong", { text: client.display_name || client.agent_id }),
            dom.badge(client.role === "architect" ? "架构师" : "执行器", "accent"),
            dom.badge(client.authorized ? "已授权在线" : (client.state === "unbound" ? "本机在线" : "待授权"), client.authorized ? "ok" : "warn")
          ]),
          dom.el("span", { className: "mg-muted", text: "Hub: " + (client.hub_alias || "未绑定") })
        ]),
        dom.el("div", { className: "mg-meta-grid" }, [
          dom.metaItem("Agent ID", client.agent_id),
          dom.metaItem("Node ID", client.node_id || "—"),
          dom.metaItem("宿主 / Profile", (client.host || "—") + (client.profile ? (" / " + client.profile) : "")),
          dom.metaItem("来源主机", client.hostname || "—"),
          dom.metaItem("凭证路径", client.credential_path || "由宿主管理"),
          dom.metaItem("最近心跳", dom.timeText(client.last_seen_at))
        ])
      ];

      if (client.mcp_command) {
        children.push(dom.el("div", { className: "mg-cmd-row" }, [
          dom.el("code", { className: "mg-cmd-inline", text: client.mcp_command }),
          dom.button("复制 MCP 命令", "", function () { return copyWithToast("MCP 命令", client.mcp_command); })
        ]));
      }

      if (Array.isArray(client.models) && client.models.length > 0) {
        children.push(dom.el("div", { className: "mg-models-wrap" }, [
          dom.el("span", { className: "mg-meta-label", text: "已上报模型（" + client.models.length + "）：" }),
          dom.el("div", { className: "mg-chip-list" }, client.models.map(function (m) {
            var label = m.id + (m.provider ? (" (" + m.provider + ")") : "");
            return dom.badge(label, m.is_default ? "accent" : "muted");
          }))
        ]));
      }

      container.appendChild(dom.el("article", { className: "mg-card" }, children));
    });
  }

  ns.hosts = { render: render };
})();
