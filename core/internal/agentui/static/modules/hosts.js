/* 宿主与诊断分区：宿主接入状态、桥接凭据摘要与可复制的 MCP / connect 配置命令。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};

  function copyButton(label, text) {
    return ns.dom.button(label, "mg-btn-small", function () {
      if (!text) { throw new Error("没有可复制的内容"); }
      return ns.dom.copyText(text).then(function () {
        ns.api.setStatus("已复制：" + label, "ok");
      });
    });
  }

  function renderHostCard(host) {
    var dom = ns.dom;
    var card = dom.el("div", { className: "mg-card" });
    card.appendChild(dom.el("div", { className: "mg-card-head" }, [
      dom.el("span", { className: "mg-card-title", text: host.agent_id || "（未知身份）" }),
      dom.badge(host.role || "—", "muted"),
      dom.badge(host.authorized ? "已授权" : "未授权", host.authorized ? "ok" : "warn"),
      dom.badge(host.host_declaration_exists ? "宿主声明存在" : "无宿主声明", host.host_declaration_exists ? "ok" : "muted")
    ]));
    card.appendChild(dom.el("div", { className: "mg-meta-grid" }, [
      dom.metaItem("宿主（host）", host.host || "—"),
      dom.metaItem("宿主配置目录", host.host_config_dir || "—"),
      dom.metaItem("宿主声明路径", host.host_declaration_path || "—"),
      dom.metaItem("工作区", (host.workspaces || []).length ? (host.workspaces || []).join(", ") : "—"),
      dom.metaItem("注册时间", dom.timeText(host.registered_at)),
      dom.metaItem("更新时间", dom.timeText(host.updated_at))
    ]));

    var commandPanel = dom.el("div", { className: "mg-subpanel" });
    commandPanel.appendChild(dom.el("div", { className: "mg-subpanel-head" }, [
      dom.el("strong", { text: "MCP / connect 配置命令" })
    ]));
    commandPanel.appendChild(dom.el("div", { className: "mg-command-row" }, [
      dom.el("code", { className: "mg-code", text: host.mcp_command || "—" }),
      copyButton("MCP 命令", host.mcp_command || "")
    ]));
    commandPanel.appendChild(dom.el("div", { className: "mg-command-row" }, [
      dom.el("code", { className: "mg-code", text: host.connect_command || "—" }),
      copyButton("connect 命令", host.connect_command || "")
    ]));
    if (host.mcp_config) {
      var configText = JSON.stringify(host.mcp_config, null, 2);
      commandPanel.appendChild(dom.el("div", { className: "mg-command-row" }, [
        copyButton("MCP 配置 JSON", configText)
      ]));
      commandPanel.appendChild(dom.code(configText));
    }
    card.appendChild(commandPanel);

    var credentials = host.credentials || [];
    var credentialPanel = dom.el("div", { className: "mg-subpanel" });
    credentialPanel.appendChild(dom.el("div", { className: "mg-subpanel-head" }, [
      dom.el("strong", { text: "Hub 凭证状态" })
    ]));
    if (!credentials.length) {
      credentialPanel.appendChild(dom.el("span", { className: "mg-muted", text: "尚无 Hub 凭证。" }));
    } else {
      credentialPanel.appendChild(dom.table(["Hub 别名", "授权状态", "凭证路径"], credentials.map(function (credential) {
        return [
          credential.alias || credential.hub_id || "—",
          dom.badge(credential.authorized ? "已授权" : "未授权", credential.authorized ? "ok" : "warn"),
          credential.credential_path || "—"
        ];
      })));
    }
    card.appendChild(credentialPanel);
    return card;
  }

  function renderPage(payload) {
    var dom = ns.dom;
    var container = dom.byId("hosts-result");
    if (!container) { return; }
    dom.clear(container);

    var summaryPanel = dom.el("div", { className: "mg-panel" });
    summaryPanel.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("h3", { text: "本机宿主信息" })
    ]));
    summaryPanel.appendChild(dom.kv({
      host_info: payload.host_info || {},
      default_hub: payload.default_hub || "—",
      state_dir: payload.state_dir || "—",
      version: payload.version || "—"
    }));
    container.appendChild(summaryPanel);

    var hostsPanel = dom.el("div", { className: "mg-panel" });
    hostsPanel.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("h3", { text: "宿主接入状态" })
    ]));
    var hostList = payload.hosts || [];
    if (!hostList.length) {
      hostsPanel.appendChild(dom.empty("尚未注册任何宿主身份。"));
    } else {
      hostList.forEach(function (host) { hostsPanel.appendChild(renderHostCard(host)); });
    }
    container.appendChild(hostsPanel);

    var bridgePanel = dom.el("div", { className: "mg-panel" });
    bridgePanel.appendChild(dom.el("div", { className: "mg-panel-head" }, [
      dom.el("h3", { text: "桥接凭据摘要" })
    ]));
    var bridges = payload.bridge_credentials || [];
    if (!bridges.length) {
      bridgePanel.appendChild(dom.empty("未发现任何桥接凭据。"));
    } else {
      bridgePanel.appendChild(dom.table(["桥接身份", "角色", "node_id", "服务器地址", "令牌", "凭据文件", "更新时间"], bridges.map(function (bridge) {
        return [
          bridge.agent_id || "—",
          bridge.role || "—",
          bridge.node_id || "—",
          bridge.server_url || "—",
          dom.badge(bridge.has_token ? "已保存" : "缺失", bridge.has_token ? "ok" : "warn"),
          bridge.file_path || "—",
          dom.timeText(bridge.updated_at)
        ];
      })));
    }
    container.appendChild(bridgePanel);
  }

  function load() {
    ns.api.setStatus("正在加载宿主与诊断信息…");
    return ns.api.get("/api/v1/hosts").then(function (payload) {
      renderPage(payload);
      ns.api.setStatus("已加载宿主与诊断信息", "ok");
    });
  }

  function bind() {
    var buttonNode = ns.dom.byId("hosts-refresh");
    if (buttonNode) { ns.dom.bindBusy(buttonNode, function () { return load(); }); }
  }

  ns.hosts = { bind: bind, load: load };
})();
