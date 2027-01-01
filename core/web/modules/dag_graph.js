(function () {
  "use strict";

  var root = (window.MaesGateModules = window.MaesGateModules || {});
  var STATUS_LABELS = {
    staged: "已登记", blocked: "阻塞", ready: "就绪", planning: "规划中",
    pending_approval: "待审批", plan_rejected: "计划被驳回", approved: "已授权",
    in_progress: "执行中", pending_verify: "待验收", rework: "返工中",
    merging: "合并中", done: "已完成", escalated: "需人工处理", cancelled: "已终止"
  };
  var STATUS_COLORS = {
    staged: "var(--mg-text-muted)", blocked: "var(--mg-warn)", ready: "var(--mg-accent)", planning: "var(--mg-accent)",
    pending_approval: "var(--mg-warn)", plan_rejected: "var(--mg-warn)", approved: "var(--mg-accent)",
    in_progress: "var(--mg-info)", pending_verify: "var(--mg-warn)", rework: "var(--mg-warn)",
    merging: "var(--mg-info)", done: "var(--mg-ok)", escalated: "var(--mg-danger)", cancelled: "var(--mg-text-muted)"
  };

  function escapeHtml(value) {
    return String(value == null ? "" : value)
      .split("&").join("&amp;")
      .split("<").join("&lt;")
      .split(">").join("&gt;")
      .split(String.fromCharCode(34)).join("&quot;")
      .split(String.fromCharCode(39)).join("&#39;");
  }

  function charCols(ch) {
    var code = ch.charCodeAt(0);
    return code > 0x7f ? 2 : 1;
  }

  function truncateByWidth(text, maxCols) {
    var value = String(text == null ? "" : text);
    var total = 0;
    for (var i = 0; i < value.length; i += 1) {
      total += charCols(value.charAt(i));
    }
    if (total <= maxCols) { return value; }
    var budget = Math.max(2, maxCols - 2);
    var used = 0;
    var out = "";
    for (var j = 0; j < value.length; j += 1) {
      var c = value.charAt(j);
      var w = charCols(c);
      if (used + w > budget) { break; }
      out += c;
      used += w;
    }
    return out + "…";
  }

  function statusLabel(status) {
    return STATUS_LABELS[status] || status || "未知";
  }

  function renderGroupDagSvg(container, group, tasks, onSelectTask) {
    if (!container) { return; }
    var list = Array.isArray(tasks) ? tasks.slice() : [];
    if (!list.length) {
      container.innerHTML = '<p class="muted">暂无子任务可绘制依赖拓扑。</p>';
      return;
    }
    var byId = {};
    list.forEach(function (task) {
      if (task && task.task_id) { byId[String(task.task_id)] = task; }
    });
    var ids = Object.keys(byId).sort();
    var deps = {};
    var children = {};
    var indegree = {};
    ids.forEach(function (id) {
      deps[id] = [];
      children[id] = [];
      indegree[id] = 0;
    });
    ids.forEach(function (id) {
      var raw = Array.isArray(byId[id].depends_on) ? byId[id].depends_on : [];
      raw.forEach(function (depRaw) {
        var dep = String(depRaw == null ? "" : depRaw);
        if (!dep || dep === id || !byId[dep]) { return; }
        if (deps[id].indexOf(dep) >= 0) { return; }
        deps[id].push(dep);
        children[dep].push(id);
        indegree[id] += 1;
      });
    });

    // Kahn 分层：缺失依赖忽略、环上节点最后兜底分配到末层，保证不崩溃。
    var level = {};
    var queue = [];
    ids.forEach(function (id) {
      if (indegree[id] === 0) {
        level[id] = 0;
        queue.push(id);
      }
    });
    var queueIndex = 0;
    while (queueIndex < queue.length) {
      var current = queue[queueIndex];
      queueIndex += 1;
      children[current].forEach(function (child) {
        var candidate = (level[current] || 0) + 1;
        if (level[child] === undefined || level[child] < candidate) {
          level[child] = candidate;
        }
        indegree[child] -= 1;
        if (indegree[child] === 0) { queue.push(child); }
      });
    }
    var maxLevel = 0;
    ids.forEach(function (id) {
      if (level[id] !== undefined && level[id] > maxLevel) { maxLevel = level[id]; }
    });
    ids.forEach(function (id) {
      if (level[id] === undefined) { level[id] = maxLevel + 1; }
    });

    var columns = {};
    ids.forEach(function (id) {
      var lv = level[id];
      if (!columns[lv]) { columns[lv] = []; }
      columns[lv].push(id);
    });
    var levels = Object.keys(columns).map(Number).sort(function (a, b) { return a - b; });
    var maxRows = 0;
    levels.forEach(function (lv) {
      if (columns[lv].length > maxRows) { maxRows = columns[lv].length; }
    });
    var NODE_W = 212;
    var NODE_H = 60;
    var GAP_X = 72;
    var GAP_Y = 24;
    var PAD_X = 26;
    var PAD_Y = 24;
    var width = PAD_X * 2 + levels.length * NODE_W + Math.max(0, levels.length - 1) * GAP_X;
    var height = PAD_Y * 2 + maxRows * NODE_H + Math.max(0, maxRows - 1) * GAP_Y;
    var position = {};
    levels.forEach(function (lv, columnIndex) {
      columns[lv].forEach(function (id, rowIndex) {
        position[id] = {
          x: PAD_X + columnIndex * (NODE_W + GAP_X),
          y: PAD_Y + rowIndex * (NODE_H + GAP_Y)
        };
      });
    });

    var markerId = "dag-arrowhead";
    var parts = [];
    parts.push('<div class="dag-legend">' +
      '<span><i class="dag-dot" style="background:var(--mg-accent)"></i>就绪/执行</span>' +
      '<span><i class="dag-dot" style="background:var(--mg-warn)"></i>待审批/待验收/返工</span>' +
      '<span><i class="dag-dot" style="background:var(--mg-ok)"></i>已完成</span>' +
      '<span><i class="dag-dot" style="background:var(--mg-danger)"></i>需人工处理</span>' +
      '<span><i class="dag-dot" style="background:var(--mg-text-muted)"></i>已登记/阻塞/已终止</span>' +
      '<span class="muted">悬停节点高亮上下游依赖链，点击节点进入子任务详情</span>' +
      '</div>');
    parts.push('<svg class="dag-svg" role="img" aria-label="任务组依赖拓扑图" viewBox="0 0 ' + width + ' ' + height + '" width="100%" preserveAspectRatio="xMidYMid meet">');
    parts.push('<defs>' +
      '<marker id="' + markerId + '" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path class="dag-arrow" d="M0,0 L10,5 L0,10 z"></path></marker>' +
      '<clipPath id="dag-node-clip"><rect x="10" y="2" width="' + (NODE_W - 20) + '" height="' + (NODE_H - 4) + '" rx="6" ry="6"></rect></clipPath>' +
      '</defs>');
    ids.forEach(function (id) {
      deps[id].forEach(function (dep) {
        var from = position[dep];
        var to = position[id];
        if (!from || !to) { return; }
        var x1 = from.x + NODE_W;
        var y1 = from.y + NODE_H / 2;
        var x2 = to.x;
        var y2 = to.y + NODE_H / 2;
        var bend = Math.max(42, Math.abs(x2 - x1) / 2);
        var path = "M" + x1 + "," + y1 + " C" + (x1 + bend) + "," + y1 + " " + (x2 - bend) + "," + y2 + " " + x2 + "," + y2;
        parts.push('<path class="dag-svg-edge" data-from="' + escapeHtml(dep) + '" data-to="' + escapeHtml(id) + '" d="' + path + '" fill="none" stroke-width="1.6" marker-end="url(#' + markerId + ')"></path>');
      });
    });
    ids.forEach(function (id) {
      var task = byId[id];
      var point = position[id];
      var status = String(task.status || "");
      var color = STATUS_COLORS[status] || "var(--mg-text-muted)";
      var held = !!task.manual_hold;
      var escalated = status === "escalated";
      var badge = "";
      if (held) { badge += "✋"; }
      if (escalated) { badge += "⚠"; }
      var titleText = truncateByWidth(task.title || id, badge ? 22 : 26);
      var idText = truncateByWidth(id, 18);
      var aria = id + " " + (task.title || "") + " " + statusLabel(status);
      parts.push('<g class="dag-node dag-status-' + escapeHtml(status) + '" data-task-id="' + escapeHtml(id) + '" tabindex="0" role="button" aria-label="' + escapeHtml(aria) + '" transform="translate(' + point.x + ',' + point.y + ')">');
      parts.push('<title>' + escapeHtml(id + " · " + (task.title || "") + " (" + statusLabel(status) + ")") + '</title>');
      parts.push('<rect class="dag-node-box" rx="10" ry="10" width="' + NODE_W + '" height="' + NODE_H + '" stroke="' + color + '" stroke-width="1.8"></rect>');
      parts.push('<rect x="0" y="0" width="6" height="' + NODE_H + '" rx="3" fill="' + color + '"></rect>');
      parts.push('<g clip-path="url(#dag-node-clip)">');
      parts.push('<text class="dag-node-id" x="16" y="21" font-size="11.5">' + escapeHtml(idText) + '</text>');
      parts.push('<text class="dag-node-title" x="16" y="42" font-size="10.5">' + escapeHtml(titleText) + '</text>');
      parts.push('<text class="dag-node-status" x="' + (NODE_W - 10) + '" y="18" text-anchor="end" fill="' + color + '" font-size="10">' + escapeHtml(statusLabel(status)) + '</text>');
      if (badge) {
        parts.push('<text x="' + (NODE_W - 10) + '" y="49" text-anchor="end" fill="var(--mg-warn)" font-size="13">' + escapeHtml(badge) + '</text>');
      }
      parts.push('</g>');
      parts.push('</g>');
    });
    parts.push('</svg>');
    container.innerHTML = parts.join("");

    var svg = container.querySelector("svg.dag-svg");
    if (!svg) { return; }
    function relatedSet(kind, startId) {
      var seen = {};
      var stack = [startId];
      while (stack.length) {
        var current = stack.pop();
        var next = kind === "up" ? deps[current] : children[current];
        (next || []).forEach(function (neighbor) {
          if (!neighbor || neighbor === startId || seen[neighbor]) { return; }
          seen[neighbor] = true;
          stack.push(neighbor);
        });
      }
      return seen;
    }
    function clearHighlight() {
      var dimmed = svg.querySelectorAll(".dag-dim, .dag-active");
      Array.prototype.forEach.call(dimmed, function (node) {
        node.classList.remove("dag-dim", "dag-active");
      });
    }
    function highlight(startId) {
      clearHighlight();
      var up = relatedSet("up", startId);
      var down = relatedSet("down", startId);
      var related = {};
      related[startId] = true;
      Object.keys(up).forEach(function (id) { related[id] = true; });
      Object.keys(down).forEach(function (id) { related[id] = true; });
      var nodes = svg.querySelectorAll("g.dag-node");
      Array.prototype.forEach.call(nodes, function (node) {
        var id = node.getAttribute("data-task-id");
        if (related[id]) {
          node.classList.add("dag-active");
        } else {
          node.classList.add("dag-dim");
        }
      });
      var edges = svg.querySelectorAll("path.dag-svg-edge");
      Array.prototype.forEach.call(edges, function (edge) {
        var from = edge.getAttribute("data-from");
        var to = edge.getAttribute("data-to");
        if (related[from] && related[to]) {
          edge.classList.add("dag-active");
        } else {
          edge.classList.add("dag-dim");
        }
      });
    }
    var nodeEls = svg.querySelectorAll("g.dag-node");
    Array.prototype.forEach.call(nodeEls, function (node) {
      var id = node.getAttribute("data-task-id");
      node.addEventListener("mouseenter", function () { highlight(id); });
      node.addEventListener("mouseleave", clearHighlight);
      node.addEventListener("focus", function () { highlight(id); });
      node.addEventListener("blur", clearHighlight);
      node.addEventListener("click", function () {
        if (typeof onSelectTask === "function") { onSelectTask(id); }
      });
      node.addEventListener("keydown", function (event) {
        if (event.key !== "Enter" && event.key !== " ") { return; }
        event.preventDefault();
        if (typeof onSelectTask === "function") { onSelectTask(id); }
      });
    });
  }

  root.renderGroupDagSvg = renderGroupDagSvg;

  var STAGE_STATUS_LABELS = {
    staged: "已排期", running: "进行中", verifying: "验收中",
    verify_failed_fixing: "验收未过·修复中", done: "已完成"
  };
  var STAGE_STATUS_COLORS = {
    staged: "var(--mg-text-muted)", running: "var(--mg-accent)", verifying: "var(--mg-info)",
    verify_failed_fixing: "var(--mg-warn)", done: "var(--mg-ok)"
  };
  var STAGE_FIX_LABELS = { auto_fixing: "自动修复", architect_fixing: "架构师修复" };
  var WAVE_STATUS_LABELS = {
    staged: "已排期", blocked_workspace: "工作区阻塞", active: "进行中", merging: "合并中",
    conflict_resolving: "冲突解决中", pending_review: "待批审", blocked_exception: "异常阻塞", done: "已完成"
  };
  var WAVE_STATUS_COLORS = {
    staged: "var(--mg-text-muted)", blocked_workspace: "var(--mg-warn)", active: "var(--mg-accent)",
    merging: "var(--mg-info)", conflict_resolving: "var(--mg-warn)", pending_review: "var(--mg-warn)",
    blocked_exception: "var(--mg-danger)", done: "var(--mg-ok)"
  };
  var WAVE_ROLE_LABELS = { architect: "纯架构师 Wave", executor: "纯执行器 Wave" };
  var TASK_TERMINAL = { done: true, cancelled: true };
  var TASK_EXCEPTION = { escalated: true, blocked: true, plan_rejected: true, manual_hold: true, rework: true };

  function shortSha(value, len) {
    var text = String(value == null ? "" : value).trim();
    if (!text) { return ""; }
    var limit = Number(len) > 0 ? Number(len) : 8;
    return text.length > limit ? text.slice(0, limit) : text;
  }

  function badgeHtml(label, color, extraClass) {
    return '<span class="v3-badge' + (extraClass ? " " + extraClass : "") + '" style="border-color:' + escapeHtml(color) + ';color:' + escapeHtml(color) + '">' + escapeHtml(label) + '</span>';
  }

  function slotHtml(slot, attrs) {
    if (typeof slot === "function") {
      try { return String(slot(attrs || {}) || ""); } catch (err) { return ""; }
    }
    return "";
  }

  function renderV3Hierarchy(container, v3Group, options) {
    if (!container) { return; }
    var opts = options || {};
    var snapshot = v3Group && v3Group.snapshot ? v3Group.snapshot : (v3Group || {});
    var group = snapshot.group || (v3Group && v3Group.group) || {};
    var stages = Array.isArray(snapshot.stages) ? snapshot.stages : (Array.isArray(v3Group && v3Group.stages) ? v3Group.stages : []);
    var waves = Array.isArray(snapshot.waves) ? snapshot.waves : (Array.isArray(v3Group && v3Group.waves) ? v3Group.waves : []);
    var tasks = Array.isArray(snapshot.tasks) ? snapshot.tasks : (Array.isArray(v3Group && v3Group.tasks) ? v3Group.tasks : []);
    if (!stages.length && !waves.length && !tasks.length) {
      container.innerHTML = '<p class="muted">暂无四层结构数据。</p>';
      return;
    }
    var onSelectTask = typeof opts.onSelectTask === "function" ? opts.onSelectTask : null;
    var onSelectWave = typeof opts.onSelectWave === "function" ? opts.onSelectWave : null;
    var onSelectStage = typeof opts.onSelectStage === "function" ? opts.onSelectStage : null;
    var stageSlot = opts.stageActions;
    var waveSlot = opts.waveActions;
    var taskSlot = opts.taskActions;
    var waveByStage = {};
    waves.forEach(function (wave) {
      var key = String(wave.stage_id || "");
      if (!waveByStage[key]) { waveByStage[key] = []; }
      waveByStage[key].push(wave);
    });
    var taskByWave = {};
    tasks.forEach(function (task) {
      var key = String(task.wave_number == null ? "" : task.wave_number) + "|" + String(task.stage_id || "");
      if (!taskByWave[key]) { taskByWave[key] = []; }
      taskByWave[key].push(task);
    });
    var parts = [];
    parts.push('<div class="v3-hierarchy" data-v3-group="' + escapeHtml(group.group_id || "") + '">');
    parts.push('<div class="v3-group-head">');
    parts.push('<span class="v3-group-id">' + escapeHtml(group.group_id || "任务组") + '</span>');
    parts.push('<strong class="v3-group-title">' + escapeHtml(group.title || "") + '</strong>');
    if (group.status) { parts.push(badgeHtml(group.status, "var(--mg-accent)", "v3-group-status")); }
    parts.push('</div>');
    var orderedStages = stages.slice().sort(function (a, b) {
      return (Number(a.seq) || 0) - (Number(b.seq) || 0);
    });
    if (!orderedStages.length) {
      parts.push('<p class="muted">暂无阶段数据。</p>');
    }
    orderedStages.forEach(function (stage, stageIndex) {
      var sid = String(stage.stage_id || "");
      var stStatus = String(stage.status || "");
      var stColor = STAGE_STATUS_COLORS[stStatus] || "var(--mg-text-muted)";
      parts.push('<section class="v3-stage" data-v3-stage="' + escapeHtml(sid) + '" data-stage-status="' + escapeHtml(stStatus) + '">');
      parts.push('<header class="v3-stage-head">');
      parts.push('<span class="v3-stage-seq">阶段 ' + escapeHtml(Number(stage.seq) || (stageIndex + 1)) + '</span>');
      parts.push('<strong class="v3-stage-title">' + escapeHtml(stage.title || sid) + '</strong>');
      parts.push(badgeHtml(STAGE_STATUS_LABELS[stStatus] || stStatus || "未知", stColor, "v3-stage-badge"));
      if (stStatus === "verify_failed_fixing") {
        var fixLabel = STAGE_FIX_LABELS[String(stage.fix_sub_status || "")] || "修复中";
        parts.push(badgeHtml(fixLabel, "var(--mg-warn)", "v3-stage-fix-badge"));
      }
      if (stage.stage_base_sha) {
        parts.push('<span class="v3-stage-base" title="' + escapeHtml(String(stage.stage_base_sha)) + '">基准 ' + escapeHtml(shortSha(stage.stage_base_sha, 8)) + '</span>');
      }
      if (stage.docs_only) { parts.push(badgeHtml("仅文档", "var(--mg-info)", "v3-stage-docs-only")); }
      var stageActions = slotHtml(stageSlot, { stage: stage, group: group, snapshot: snapshot });
      if (stageActions) { parts.push('<span class="v3-stage-actions">' + stageActions + '</span>'); }
      parts.push('</header>');
      var stageWaves = (waveByStage[sid] || []).slice().sort(function (a, b) {
        return (Number(a.wave_number) || 0) - (Number(b.wave_number) || 0);
      });
      if (!stageWaves.length) {
        parts.push('<p class="muted v3-stage-empty">该阶段暂无 Wave。</p>');
      }
      stageWaves.forEach(function (wave) {
        var wid = String(wave.wave_id || "");
        var wStatus = String(wave.status || "");
        var wColor = WAVE_STATUS_COLORS[wStatus] || "var(--mg-text-muted)";
        var role = String(wave.wave_role || "");
        parts.push('<div class="v3-wave" data-v3-wave="' + escapeHtml(wid) + '" data-wave-status="' + escapeHtml(wStatus) + '">');
        parts.push('<div class="v3-wave-head">');
        parts.push('<span class="v3-wave-number">Wave ' + escapeHtml(Number(wave.wave_number) || 0) + '</span>');
        parts.push(badgeHtml(WAVE_ROLE_LABELS[role] || role || "Wave", "var(--mg-accent)", "v3-wave-role"));
        parts.push(badgeHtml(WAVE_STATUS_LABELS[wStatus] || wStatus || "未知", wColor, "v3-wave-badge"));
        if (wave.wave_executor) {
          parts.push('<span class="v3-wave-executor">执行器：' + escapeHtml(String(wave.wave_executor)) + '</span>');
        }
        if (wave.blocked_reason) {
          parts.push('<span class="v3-wave-blocked-reason">' + escapeHtml(String(wave.blocked_reason)) + '</span>');
        }
        var waveActions = slotHtml(waveSlot, { wave: wave, stage: stage, group: group, snapshot: snapshot });
        if (waveActions) { parts.push('<span class="v3-wave-actions">' + waveActions + '</span>'); }
        parts.push('</div>');
        var key = String(wave.wave_number == null ? "" : wave.wave_number) + "|" + sid;
        var waveTasks = (taskByWave[key] || []).slice();
        if (!waveTasks.length) {
          parts.push('<p class="muted v3-wave-empty">该 Wave 暂无任务。</p>');
        }
        waveTasks.forEach(function (task) {
          var tid = String(task.task_id || "");
          var tStatus = String(task.status || "");
          var tColor = STATUS_COLORS[tStatus] || "var(--mg-text-muted)";
          var isArchitect = String(task.assignee_role || "") === "architect";
          var classes = ["v3-task", "v3-task-status-" + tStatus];
          if (TASK_TERMINAL[tStatus]) { classes.push("v3-task-terminal"); }
          if (TASK_EXCEPTION[tStatus]) { classes.push("v3-task-exception"); }
          if (isArchitect) { classes.push("v3-task-architect"); }
          parts.push('<div class="' + escapeHtml(classes.join(" ")) + '" data-v3-task="' + escapeHtml(tid) + '" data-task-status="' + escapeHtml(tStatus) + '" tabindex="0" role="button">');
          parts.push('<span class="v3-task-id">' + escapeHtml(tid) + '</span>');
          parts.push('<strong class="v3-task-title">' + escapeHtml(task.title || "") + '</strong>');
          parts.push(badgeHtml(statusLabel(tStatus), tColor, "v3-task-badge"));
          if (isArchitect) { parts.push('<span class="v3-task-architect-badge">架构师独立完成</span>'); }
          if (TASK_TERMINAL[tStatus]) { parts.push('<span class="v3-task-terminal-flag">终态</span>'); }
          if (TASK_EXCEPTION[tStatus]) { parts.push('<span class="v3-task-exception-flag">异常</span>'); }
          if (task.executor) { parts.push('<span class="v3-task-executor">' + escapeHtml(String(task.executor)) + '</span>'); }
          var taskActions = slotHtml(taskSlot, { task: task, wave: wave, stage: stage, group: group, snapshot: snapshot });
          if (taskActions) { parts.push('<span class="v3-task-actions">' + taskActions + '</span>'); }
          parts.push('</div>');
        });
        parts.push('</div>');
      });
      parts.push('</section>');
    });
    parts.push('</div>');
    container.innerHTML = parts.join("");
    var taskEls = container.querySelectorAll("[data-v3-task]");
    Array.prototype.forEach.call(taskEls, function (el) {
      var tid = el.getAttribute("data-v3-task");
      if (onSelectTask) {
        el.addEventListener("click", function () { onSelectTask(tid); });
        el.addEventListener("keydown", function (event) {
          if (event.key !== "Enter" && event.key !== " ") { return; }
          event.preventDefault();
          onSelectTask(tid);
        });
      }
    });
    var waveEls = container.querySelectorAll("[data-v3-wave]");
    Array.prototype.forEach.call(waveEls, function (el) {
      if (!onSelectWave) { return; }
      var wid = el.getAttribute("data-v3-wave");
      el.addEventListener("click", function (event) {
        if (event.target && event.target.closest && event.target.closest("[data-v3-task]")) { return; }
        onSelectWave(wid);
      });
    });
    var stageEls = container.querySelectorAll("[data-v3-stage]");
    Array.prototype.forEach.call(stageEls, function (el) {
      if (!onSelectStage) { return; }
      var sid = el.getAttribute("data-v3-stage");
      el.addEventListener("click", function (event) {
        if (event.target && event.target.closest && (event.target.closest("[data-v3-task]") || event.target.closest("[data-v3-wave]"))) { return; }
        onSelectStage(sid);
      });
    });
  }

  root.renderV3Hierarchy = renderV3Hierarchy;
})();
