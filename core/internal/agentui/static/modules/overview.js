/* 总览与执行器分区：设备概览栏、本机全部身份、Hub 全部执行器筛选与全量操作。 */
(function () {
  "use strict";
  var ns = window.MaesGateAgentUI = window.MaesGateAgentUI || {};
  var filterState = { status: "all", host: "all" };

  function refresh() { return ns.app.refresh(); }

  function setText(id, text) {
    var node = ns.dom.byId(id);
    if (node) { node.textContent = text; }
  }

  function appendOption(select, value, label) {
    var option = document.createElement("option");
    option.value = value;
    option.textContent = label;
    select.appendChild(option);
  }

  function renderHostBar(overview) {
    var hostInfo = overview.host_info || {};
    setText("host-name", hostInfo.hostname || "—");
    setText("host-os-arch", (hostInfo.os || "—") + " / " + (hostInfo.arch || "—"));
    setText("host-version", hostInfo.version || "—");
    setText("host-default-hub", overview.default_hub || "—");
    setText("host-state-dir", hostInfo.state_dir || "—");
    var agents = overview.agents || [];
    var onlineExecutors = 0;
    (overview.hub_executors || []).forEach(function (group) {
      (group.executors || []).forEach(function (executor) {
        if (executor && executor.status === "online") { onlineExecutors += 1; }
      });
    });
    var onlineAgents = agents.filter(function (agent) { return agent && agent.online === true; }).length;
    var displayOnline = onlineExecutors > 0 ? onlineExecutors : onlineAgents;
    setText("host-online-count", displayOnline + " 在线 / " + agents.length + " 本机身份");
    setText("host-updated-at", new Date().toLocaleTimeString());
  }

  function connectionFor(connections, agentID) {
    for (var i = 0; i < connections.length; i += 1) {
      if (connections[i] && connections[i].agent_id === agentID) { return connections[i]; }
    }
    return null;
  }

  function preferredHubAlias(agent, overview) {
    var hubs = agent.hubs || [];
    var defaultAlias = overview.default_hub || "";
    var i;
    for (i = 0; i < hubs.length; i += 1) {
      if (hubs[i].alias === defaultAlias) { return defaultAlias; }
    }
    for (i = 0; i < hubs.length; i += 1) {
      if (hubs[i].authorized) { return hubs[i].alias; }
    }
    if (hubs.length) { return hubs[0].alias; }
    return defaultAlias;
  }

  function identityStatusBadge(agent) {
    if (!agent.authorized) { return ns.dom.badge("🔒 未授权", "warn"); }
    if (agent.online) { return ns.dom.badge("🟢 在线", "ok"); }
    return ns.dom.badge("⚪ 离线", "muted");
  }

  function connectionStatusText(connection) {
    if (!connection) { return "未启动"; }
    var detail = connection.last_error ? "（" + connection.last_error + "）" : "";
    if (connection.status === "running") {
      return "运行中" + (connection.last_heartbeat_at ? "，最近心跳 " + connection.last_heartbeat_at : "");
    }
    return (connection.status || "未知") + detail;
  }

  function startConnection(agentID, hubAlias) {
    if (!hubAlias) { throw new Error("尚未绑定 Hub，无法启动长连接"); }
    ns.api.setStatus("正在启动 " + agentID + " 到 " + hubAlias + " 的长连接…");
    return ns.api.post("/api/v1/connections/" + ns.api.enc(agentID) + "/start", { hub: hubAlias }).then(function (result) {
      ns.api.setStatus(agentID + " 长连接" + (result && result.started ? "已启动" : "已存在运行中的连接"), "ok");
      return refresh();
    });
  }

  function stopConnection(agentID) {
    ns.api.setStatus("正在停止 " + agentID + " 的长连接…");
    return ns.api.post("/api/v1/connections/" + ns.api.enc(agentID) + "/stop", {}).then(function (result) {
      ns.api.setStatus(agentID + " 长连接" + (result && result.stopped ? "已停止" : "本就未启动"), "ok");
      return refresh();
    });
  }

  function waitAuth(agentID, hubAlias) {
    ns.api.setStatus("正在等待 " + hubAlias + " 管理员授权 " + agentID + "（最长约 120 秒）…");
    return ns.api.post("/api/v1/agents/" + ns.api.enc(agentID) + "/hubs/" + ns.api.enc(hubAlias) + "/wait-auth", {}).then(function () {
      ns.api.setStatus(agentID + " 已通过一键授权绑定 " + hubAlias, "ok");
      return refresh();
    });
  }

  function pairIdentity(agentID, hubAlias, code) {
    var trimmed = String(code || "").trim();
    if (!trimmed) { throw new Error("请先粘贴 Pairing Code"); }
    return ns.api.post("/api/v1/agents/" + ns.api.enc(agentID) + "/hubs/" + ns.api.enc(hubAlias) + "/pair", { code: trimmed }).then(function () {
      ns.api.setStatus(agentID + " 已用 Pairing Code 绑定 " + hubAlias, "ok");
      return refresh();
    });
  }

  function testConnection(agentID, hubAlias) {
    ns.api.setStatus("正在测试 " + agentID + " 与 " + hubAlias + " 的连接…");
    return ns.api.post("/api/v1/agents/" + ns.api.enc(agentID) + "/hubs/" + ns.api.enc(hubAlias) + "/test", {}).then(function (result) {
      var parts = [
        "可达:" + (result.reachable ? "是" : "否"),
        "健康:" + (result.hub_healthy ? "是" : "否"),
        "令牌有效:" + (result.token_valid ? "是" : "否"),
        "已授权:" + (result.authorized ? "是" : "否")
      ];
      if (result.hub_version) { parts.push("Hub版本:" + result.hub_version); }
      if (result.executor_count !== undefined) { parts.push("执行器数:" + result.executor_count); }
      if (result.error) { parts.push("错误:" + result.error); }
      if (result.token_error) { parts.push("令牌错误:" + result.token_error); }
      ns.api.setStatus(hubAlias + " · " + agentID + " " + parts.join("，"), result.ok ? "ok" : "error");
    });
  }

  function unbindIdentity(agentID, hubAlias) {
    if (!window.confirm("解绑 " + agentID + " 在 " + hubAlias + " 的凭证？")) { return null; }
    return ns.api.del("/api/v1/agents/" + ns.api.enc(agentID) + "/hubs/" + ns.api.enc(hubAlias) + "/credential").then(function () {
      ns.api.setStatus("已解绑 " + agentID + " 与 " + hubAlias, "ok");
      return refresh();
    });
  }

  function unregisterIdentity(agent) {
    var isBridge = agent.source === "bridge";
    var verb = isBridge ? "清理桥接身份 " : "注销身份 ";
    if (!window.confirm(verb + agent.agent_id + " 并清理其本地凭证？")) { return null; }
    var path = "/api/v1/agents/" + ns.api.enc(agent.agent_id) + (isBridge ? "?source=bridge" : "");
    return ns.api.del(path).then(function () {
      ns.api.setStatus("已清理身份 " + agent.agent_id, "ok");
      return refresh();
    });
  }

  function renderIdentityHubLine(agent, hubState) {
    var dom = ns.dom;
    var alias = hubState.alias || hubState.hub_id || "";
    var wrap = dom.el("div", { className: "mg-hub-line" });
    var top = dom.el("div", { className: "mg-subpanel-head" }, [
      dom.el("strong", { text: alias || "（未知 Hub）" }),
      dom.badge(hubState.authorized ? "已授权" : "未授权", hubState.authorized ? "ok" : "warn"),
      dom.el("span", { className: "mg-spacer" })
    ]);
    if (agent.source !== "bridge") {
      top.appendChild(dom.button("等待一键授权", "", function () { return waitAuth(agent.agent_id, alias); }));
    }
    top.appendChild(dom.button("测试连接", "", function () { return testConnection(agent.agent_id, alias); }));
    top.appendChild(dom.button("解绑", "mg-btn-danger", function () { return unbindIdentity(agent.agent_id, alias); }));
    wrap.appendChild(top);
    if (agent.source !== "bridge") {
      var pairInput = dom.el("input", {
        className: "mg-input mg-inline-input",
        attrs: { type: "text", placeholder: "粘贴 Pairing Code", "aria-label": "Pairing Code" }
      });
      wrap.appendChild(dom.el("div", { className: "mg-command-row" }, [
        pairInput,
        dom.button("粘贴配对码并绑定", "", function () { return pairIdentity(agent.agent_id, alias, pairInput.value); })
      ]));
    }
    return wrap;
  }

  function renderIdentityCard(agent, overview, connections) {
    var dom = ns.dom;
    var card = dom.el("div", { className: "mg-card" });
    card.appendChild(dom.el("div", { className: "mg-card-head" }, [
      dom.el("span", { className: "mg-card-title", text: agent.agent_id || "（未知身份）" }),
      dom.badge(agent.source === "bridge" ? "桥接插件" : "CLI 身份", agent.source === "bridge" ? "info" : "accent"),
      dom.badge(agent.role || "—", "muted"),
      identityStatusBadge(agent)
    ]));

    var connection = connectionFor(connections || [], agent.agent_id);
    var hostNode = dom.el("span", { className: "mg-meta-value", text: agent.hostname || "—" });
    if (agent.is_local_host) {
      hostNode.appendChild(document.createTextNode(" "));
      hostNode.appendChild(dom.badge("本机", "ok"));
    }
    card.appendChild(dom.el("div", { className: "mg-meta-grid" }, [
      dom.metaItem("来源设备（hostname）", hostNode),
      dom.metaItem("宿主（host）", agent.host || "—"),
      dom.metaItem("角色（role）", agent.role || "—"),
      dom.metaItem("node_id", agent.node_id || "—"),
      dom.metaItem("可用模型数", String(agent.models_count === undefined ? 0 : agent.models_count)),
      dom.metaItem("活跃任务数", String(agent.active_tasks === undefined ? 0 : agent.active_tasks)),
      dom.metaItem("最近心跳", dom.timeText(agent.last_seen_at)),
      dom.metaItem("长连接", connectionStatusText(connection)),
      dom.metaItem("授权状态", dom.badge(agent.authorized ? "已授权" : "未授权", agent.authorized ? "ok" : "warn")),
      dom.metaItem("服务器地址", agent.server_url || "—")
    ]));

    var hubAlias = preferredHubAlias(agent, overview);
    var actions = dom.el("div", { className: "mg-action-row" });
    if (connection && connection.status && connection.status !== "stopped") {
      actions.appendChild(dom.button("停止长连接", "", function () { return stopConnection(agent.agent_id); }));
    } else {
      actions.appendChild(dom.button("启动长连接", "mg-btn-primary", function () { return startConnection(agent.agent_id, hubAlias); }));
    }
    actions.appendChild(dom.button(agent.source === "bridge" ? "清理桥接身份" : "注销身份", "mg-btn-danger", function () {
      return unregisterIdentity(agent);
    }));
    card.appendChild(actions);

    var hubs = agent.hubs || [];
    if (!hubs.length) {
      card.appendChild(dom.el("div", { className: "mg-subpanel" }, [
        dom.el("span", { className: "mg-muted", text: "尚未绑定 Hub。" })
      ]));
      return card;
    }
    hubs.forEach(function (hubState) {
      card.appendChild(renderIdentityHubLine(agent, hubState));
    });
    return card;
  }

  function renderIdentities(overview, connections) {
    var dom = ns.dom;
    var container = dom.byId("identity-list");
    var summary = dom.byId("identity-summary");
    if (!container) { return; }
    dom.clear(container);
    var agents = overview.agents || [];
    var bridgeCount = agents.filter(function (agent) { return agent && agent.source === "bridge"; }).length;
    var cliCount = agents.length - bridgeCount;
    var onlineCount = agents.filter(function (agent) { return agent && agent.online === true; }).length;
    if (summary) {
      summary.textContent = "共 " + agents.length + " 个本机身份（CLI " + cliCount + "，桥接 " + bridgeCount + "），在线 " + onlineCount;
    }
    if (!agents.length) {
      container.appendChild(dom.empty("尚未注册任何本机身份，请先在下方注册，或在本机运行 maesgate-agent register。"));
      return;
    }
    agents.forEach(function (agent) {
      container.appendChild(renderIdentityCard(agent, overview, connections));
    });
  }

  function executorCategory(executor) {
    var auth = String(executor.auth_status || "");
    if (auth && auth !== "authorized") { return "unauthorized"; }
    return executor.status === "online" ? "online" : "offline";
  }

  function executorTitle(executor) {
    var dom = ns.dom;
    var meta = [executor.display_name, executor.kind].filter(function (value) { return !!value; }).join(" · ");
    return dom.el("span", {}, [
      dom.el("strong", { text: executor.executor_id || "—" }),
      document.createTextNode(meta ? "（" + meta + "）" : "")
    ]);
  }

  function populateHostFilter(executors) {
    var select = ns.dom.byId("executor-host-filter");
    if (!select) { return; }
    var hosts = {};
    executors.forEach(function (executor) {
      var hostname = String(executor.hostname || "");
      if (hostname) { hosts[hostname] = true; }
    });
    var current = filterState.host || "all";
    ns.dom.clear(select);
    appendOption(select, "all", "全部设备");
    Object.keys(hosts).sort().forEach(function (hostname) { appendOption(select, hostname, hostname); });
    if (current !== "all" && !hosts[current]) { current = "all"; }
    filterState.host = current;
    select.value = current;
  }

  function renderHubExecutors(overview) {
    var dom = ns.dom;
    var container = dom.byId("hub-executors");
    var countLabel = dom.byId("executor-filter-count");
    if (!container) { return; }
    dom.clear(container);
    var statusFilter = dom.byId("executor-status-filter");
    if (statusFilter) { filterState.status = statusFilter.value || "all"; }
    var groups = overview.hub_executors || [];
    var allExecutors = [];
    groups.forEach(function (group) {
      (group.executors || []).forEach(function (executor) { if (executor) { allExecutors.push(executor); } });
    });
    populateHostFilter(allExecutors);
    var total = allExecutors.length;
    var shown = 0;
    if (!groups.length) {
      container.appendChild(dom.empty("尚未绑定任何 Hub。"));
      if (countLabel) { countLabel.textContent = "共 0 个执行器"; }
      return;
    }
    groups.forEach(function (group) {
      var card = dom.el("div", { className: "mg-card" });
      card.appendChild(dom.el("div", { className: "mg-card-head" }, [
        dom.el("span", { className: "mg-card-title", text: group.alias || group.hub_id || "Hub" }),
        dom.el("span", { className: "mg-muted", text: group.url || "" })
      ]));
      if (group.hub_error) {
        card.appendChild(dom.el("div", { className: "mg-error-text", text: "Hub 请求失败：" + group.hub_error }));
        container.appendChild(card);
        return;
      }
      var executors = (group.executors || []).filter(function (executor) {
        if (!executor) { return false; }
        if (filterState.status !== "all" && executorCategory(executor) !== filterState.status) { return false; }
        if (filterState.host !== "all" && String(executor.hostname || "") !== filterState.host) { return false; }
        return true;
      });
      shown += executors.length;
      if (!executors.length) {
        card.appendChild(dom.empty("当前筛选条件下没有执行器。"));
        container.appendChild(card);
        return;
      }
      var rows = executors.map(function (executor) {
        var category = executorCategory(executor);
        var hostNode = dom.el("span", {});
        hostNode.appendChild(document.createTextNode(executor.hostname || "—"));
        if (executor.is_local_host) {
          hostNode.appendChild(document.createTextNode(" "));
          hostNode.appendChild(dom.badge("本机", "ok"));
        }
        var statusKind = category === "online" ? "ok" : (category === "unauthorized" ? "warn" : "muted");
        var statusText = category === "online" ? "🟢 在线" : (category === "unauthorized" ? "🔒 未授权" : "⚪ 离线");
        return [
          executorTitle(executor),
          hostNode,
          dom.badge(statusText, statusKind),
          dom.badge(executor.auth_status || "—", executor.auth_status === "authorized" ? "ok" : "warn"),
          String(executor.models_count === undefined ? 0 : executor.models_count),
          String(executor.active_tasks === undefined ? 0 : executor.active_tasks),
          dom.timeText(executor.last_seen_at),
          group.alias || "—"
        ];
      });
      card.appendChild(dom.table(["执行器", "来源设备", "状态", "授权", "模型数", "活跃任务", "最近心跳", "Hub"], rows));
      container.appendChild(card);
    });
    if (countLabel) { countLabel.textContent = "共 " + total + " 个执行器，筛选后 " + shown; }
  }

  function rerenderFromState() {
    var state = ns.app && ns.app.state ? ns.app.state : null;
    if (state && state.overview) { renderHubExecutors(state.overview); }
  }

  function bindExecutorFilters() {
    var statusFilter = ns.dom.byId("executor-status-filter");
    var hostFilter = ns.dom.byId("executor-host-filter");
    if (statusFilter) {
      statusFilter.addEventListener("change", function () {
        filterState.status = statusFilter.value || "all";
        rerenderFromState();
      });
    }
    if (hostFilter) {
      hostFilter.addEventListener("change", function () {
        filterState.host = hostFilter.value || "all";
        rerenderFromState();
      });
    }
  }

  function bindRegisterForm() {
    var form = ns.dom.byId("register-agent-form");
    if (!form) { return; }
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      var hostInput = ns.dom.byId("register-host");
      var roleInput = ns.dom.byId("register-role");
      var dirInput = ns.dom.byId("register-host-config-dir");
      var wsInput = ns.dom.byId("register-workspaces");
      var host = hostInput ? String(hostInput.value || "").trim() : "";
      var role = roleInput ? String(roleInput.value || "").trim() : "";
      if (!host || !role) {
        ns.api.setStatus("请选择宿主与角色", "error");
        return;
      }
      var body = { host: host, role: role };
      var dirValue = dirInput ? String(dirInput.value || "").trim() : "";
      if (dirValue) { body.host_config_dir = dirValue; }
      var workspaces = (wsInput ? String(wsInput.value || "") : "")
        .split(/[\n,]+/)
        .map(function (item) { return item.trim(); })
        .filter(function (item) { return item !== ""; });
      if (workspaces.length) { body.workspaces = workspaces; }
      var submit = form.querySelector("button[type='submit']");
      if (submit) { submit.disabled = true; }
      ns.api.post("/api/v1/agents", body).then(function (result) {
        var agent = result && result.agent ? result.agent : {};
        ns.api.setStatus("已注册身份 " + (agent.agent_id || ""), "ok");
        return refresh();
      }).catch(function (err) {
        ns.api.reportError(err);
      }).then(function () {
        if (submit) { submit.disabled = false; }
      });
    });
  }

  ns.overview = {
    renderHostBar: renderHostBar,
    renderIdentities: renderIdentities,
    renderHubExecutors: renderHubExecutors,
    bindExecutorFilters: bindExecutorFilters,
    bindRegisterForm: bindRegisterForm
  };
})();
