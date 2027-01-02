/* 在线客户端模块：按当前选中的 Hub 标签展示该 Hub 下所有在线客户端与授权状态；未绑定任何 Hub 时展示本机在线客户端。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};

  function roleLabel(role) {
    if (role === "architect") { return "架构师"; }
    if (role === "executor") { return "执行器"; }
    return role || "节点";
  }

  function stateBadge(client) {
    if (client.state === "unbound") { return ns.dom.badge("已连本机 · 未绑定 Hub", "muted"); }
    if (client.state === "pending_approval") { return ns.dom.badge("已连本机 · 待 Hub 授权", "warn"); }
    if (client.online && client.authorized) { return ns.dom.badge("已授权在线", "ok"); }
    if (client.online) { return ns.dom.badge("在线", "ok"); }
    return ns.dom.badge(client.auth_status || "在线", "muted");
  }

  function waitAuthAndConnect(client) {
    ns.api.setStatus("正在等待 Hub（" + client.hub_alias + "）批准 " + client.display_name + "，请前往 Hub 控制台「节点与授权」点击一键授权…", "warn");
    return ns.api.post("/api/v1/agents/" + ns.api.enc(client.agent_id) + "/hubs/" + ns.api.enc(client.hub_alias) + "/wait-auth", {})
      .then(function () {
        return ns.api.post("/api/v1/connections/" + ns.api.enc(client.agent_id) + "/start", { hub: client.hub_alias })
          .catch(function () { return null; });
      })
      .then(function () {
        ns.api.setStatus(client.display_name + " 已获 Hub " + client.hub_alias + " 授权并上线", "ok");
        return ns.app.refresh();
      });
  }

  function pairClient(client, code) {
    var trimmed = String(code || "").trim();
    if (!trimmed) {
      ns.api.setStatus("请输入配对码", "warn");
      return Promise.resolve();
    }
    return ns.api.post("/api/v1/agents/" + ns.api.enc(client.agent_id) + "/hubs/" + ns.api.enc(client.hub_alias) + "/pair", { code: trimmed })
      .then(function () {
        return ns.api.post("/api/v1/connections/" + ns.api.enc(client.agent_id) + "/start", { hub: client.hub_alias })
          .catch(function () { return null; });
      })
      .then(function () {
        ns.api.setStatus(client.display_name + " 已通过配对码完成 Hub " + client.hub_alias + " 授权并上线", "ok");
        return ns.app.refresh();
      });
  }

  function testClient(client) {
    return ns.api.post("/api/v1/agents/" + ns.api.enc(client.agent_id) + "/hubs/" + ns.api.enc(client.hub_alias) + "/test", {})
      .then(function (payload) {
        if (payload.reachable && payload.authorized) {
          ns.api.setStatus(client.display_name + " 连接与凭证正常（Hub：" + client.hub_alias + "）", "ok");
        } else {
          ns.api.setStatus(client.display_name + " 测试未通过：" + (payload.auth_error || payload.error || "未知原因"), "warn");
        }
      });
  }

  function unbindClient(client) {
    if (!window.confirm("确认解绑 " + client.display_name + " 在 Hub " + client.hub_alias + " 上的凭证？（不影响该客户端在其他 Hub 上的授权）")) {
      return Promise.resolve();
    }
    return ns.api.del("/api/v1/agents/" + ns.api.enc(client.agent_id) + "/hubs/" + ns.api.enc(client.hub_alias) + "/credential")
      .then(function () {
        ns.api.setStatus("已解绑凭证：" + client.display_name + "（Hub：" + client.hub_alias + "）", "ok");
        return ns.app.refresh();
      });
  }

  function toggleConnection(client) {
    if (client.connected) {
      return ns.api.post("/api/v1/connections/" + ns.api.enc(client.agent_id) + "/stop", { hub: client.hub_alias }).then(function () {
        ns.api.setStatus("已停止 " + client.display_name + " 对 Hub " + client.hub_alias + " 的长连接心跳", "ok");
        return ns.app.refresh();
      });
    }
    return ns.api.post("/api/v1/connections/" + ns.api.enc(client.agent_id) + "/start", { hub: client.hub_alias }).then(function () {
      ns.api.setStatus("已启动 " + client.display_name + " 对 Hub " + client.hub_alias + " 的长连接心跳", "ok");
      return ns.app.refresh();
    });
  }

  function renderClientCard(client) {
    var dom = ns.dom;
    var badges = [
      dom.badge(roleLabel(client.role), client.role === "architect" ? "accent" : "muted"),
      stateBadge(client)
    ];
    if (client.is_local_host) {
      badges.push(dom.badge("本机", "ok"));
    } else if (client.hostname) {
      badges.push(dom.badge(client.hostname, "muted"));
    }
    if (client.profile) {
      badges.push(dom.badge("profile: " + client.profile, "muted"));
    }

    var metaItems = [
      dom.metaItem("客户端 ID", client.agent_id),
      dom.metaItem("所属 Hub", client.hub_alias || "—")
    ];
    if (client.role === "executor") {
      metaItems.push(dom.metaItem("可用模型", String(client.models_count || 0) + " 个"));
      metaItems.push(dom.metaItem("活跃任务", String(client.active_tasks || 0)));
    } else {
      metaItems.push(dom.metaItem("节点 ID", client.node_id || (client.state === "unbound" ? "绑定 Hub 后分配" : "等待授权分配")));
      metaItems.push(dom.metaItem("连接状态", client.connected ? "长连接运行中" : (client.state === "unbound" ? "已连本机 · 未绑定 Hub" : (client.online ? "在线" : "待授权"))));
    }
    if (client.last_seen_at) {
      metaItems.push(dom.metaItem("最近心跳", dom.timeText(client.last_seen_at)));
    }

    var roleIconSrc = client.role === "architect"
      ? "/static/icons/icon-architect.png"
      : (client.role === "executor" ? "/static/icons/icon-executor.png" : "");
    var titleChildren = [];
    if (roleIconSrc) {
      titleChildren.push(dom.el("img", {
        className: "mg-role-icon",
        attrs: { src: roleIconSrc, alt: roleLabel(client.role) }
      }));
    }
    titleChildren.push(dom.el("strong", { text: client.display_name || client.agent_id }));

    var children = [
      dom.el("div", { className: "mg-card-head" }, [
        dom.el("div", { className: "mg-card-title" }, titleChildren),
        dom.el("div", { className: "mg-badge-group" }, badges)
      ]),
      dom.el("div", { className: "mg-meta-grid" }, metaItems)
    ];

    if (client.state === "unbound") {
      children.push(dom.el("p", {
        className: "mg-callout",
        text: "该客户端已连入本机 maesgate-agent；请在页面顶部绑定 Hub，绑定后将自动向所有已绑定 Hub 上报等待授权。"
      }));
    } else if (client.state === "pending_approval") {
      children.push(dom.el("p", {
        className: "mg-callout",
        text: "maesgate-agent 已将该客户端上报至 Hub「" + client.hub_alias + "」，请前往该 Hub 控制台「节点与授权」点击一键授权，或在此输入配对码。"
      }));
    }
    if (client.hub_error) {
      children.push(dom.el("p", {
        className: "mg-warn-text",
        text: "Hub 通信提示：" + client.hub_error
      }));
    }

    var actions = [];
    if (client.can_wait_auth) {
      actions.push(dom.button("等待一键授权", "mg-btn-primary", function () { return waitAuthAndConnect(client); }));
    }
    if (client.can_test) {
      actions.push(dom.button("测试连接", "", function () { return testClient(client); }));
    }
    if (client.can_connect) {
      actions.push(dom.button(client.connected ? "停止长连接" : "启动长连接", "", function () { return toggleConnection(client); }));
    }
    if (client.can_unbind) {
      actions.push(dom.button("解绑凭证", "mg-btn-danger", function () { return unbindClient(client); }));
    }
    if (actions.length > 0) {
      children.push(dom.el("div", { className: "mg-action-row" }, actions));
    }

    if (client.can_pair) {
      var codeInput = dom.el("input", {
        className: "mg-input mg-input-inline",
        attrs: { type: "text", placeholder: "输入一次性配对码" }
      });
      children.push(dom.el("div", { className: "mg-inline-pair" }, [
        codeInput,
        dom.button("配对授权", "", function () { return pairClient(client, codeInput.value); })
      ]));
    }

    return dom.el("article", { className: "mg-card" }, children);
  }

  function renderOnlineClients(overview) {
    var dom = ns.dom;
    var container = dom.byId("online-clients-list");
    var summary = dom.byId("online-clients-summary");
    if (!container) { return; }
    dom.clear(container);

    var hubs = Array.isArray(overview && overview.hubs) ? overview.hubs : [];
    var allClients = Array.isArray(overview && overview.online_clients) ? overview.online_clients : [];
    var selectedHub = ns.hubs && typeof ns.hubs.getSelectedHub === "function"
      ? ns.hubs.getSelectedHub(overview)
      : null;

    var clients = selectedHub
      ? allClients.filter(function (c) {
        return (selectedHub.hub_id && c.hub_id === selectedHub.hub_id) || c.hub_alias === selectedHub.alias;
      })
      : allClients;

    var authorizedCount = clients.filter(function (c) { return c.authorized && c.state === "online"; }).length;
    var pendingCount = clients.filter(function (c) { return c.state === "pending_approval"; }).length;
    var unboundCount = clients.filter(function (c) { return c.state === "unbound"; }).length;
    if (summary) {
      var parts = [];
      if (selectedHub) {
        parts.push("当前查看 Hub：" + selectedHub.alias);
        parts.push("已授权在线 " + authorizedCount + " 个");
        if (pendingCount > 0) { parts.push("待 Hub 授权 " + pendingCount + " 个"); }
      } else {
        parts.push("本机在线 " + clients.length + " 个");
        if (unboundCount > 0) { parts.push("未绑定 Hub " + unboundCount + " 个"); }
      }
      summary.textContent = parts.join(" · ");
    }

    if (clients.length === 0) {
      var emptyMsg = hubs.length === 0
        ? "当前尚未检测到连接到本机 maesgate-agent 的客户端。请启动客户端（或在上方绑定 Hub）。"
        : "Hub「" + (selectedHub ? selectedHub.alias : "") + "」下当前没有在线客户端。请启动已安装的宿主客户端，或切换到「客户端安装」查看安装命令。";
      container.appendChild(dom.empty(emptyMsg));
      return;
    }

    clients.forEach(function (client) {
      container.appendChild(renderClientCard(client));
    });
  }

  ns.overview = { renderOnlineClients: renderOnlineClients };
})();
