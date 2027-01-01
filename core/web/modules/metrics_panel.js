(function () {
  "use strict";

  var root = (window.MaesGateModules = window.MaesGateModules || {});

  function escapeHtml(value) {
    return String(value == null ? "" : value)
      .split("&").join("&amp;")
      .split("<").join("&lt;")
      .split(">").join("&gt;")
      .split(String.fromCharCode(34)).join("&quot;")
      .split(String.fromCharCode(39)).join("&#39;");
  }

  function formatDuration(seconds) {
    var total = Math.max(0, Number(seconds) || 0);
    if (total < 60) { return Math.round(total) + " 秒"; }
    var minutes = Math.floor(total / 60);
    if (minutes < 60) { return minutes + " 分 " + Math.round(total % 60) + " 秒"; }
    var hours = Math.floor(minutes / 60);
    return hours + " 小时 " + (minutes % 60) + " 分";
  }

  function formatNumber(value) {
    var num = Number(value) || 0;
    try {
      return num.toLocaleString("zh-CN");
    } catch (err) {
      return String(num);
    }
  }

  function formatPercent(rate) {
    return (Math.round((Number(rate) || 0) * 1000) / 10) + "%";
  }

  function usageHtml(title, usage) {
    var u = usage || {};
    return '<div class="metrics-usage-block">' +
      '<div class="metrics-usage-title">' + escapeHtml(title) + '</div>' +
      '<div class="metrics-usage-grid">' +
      '<div><span>输入 Token</span><strong>' + escapeHtml(formatNumber(u.input_tokens)) + '</strong></div>' +
      '<div><span>输出 Token</span><strong>' + escapeHtml(formatNumber(u.output_tokens)) + '</strong></div>' +
      '<div><span>缓存 Token</span><strong>' + escapeHtml(formatNumber(u.cached_input_tokens)) + '</strong></div>' +
      '</div></div>';
  }

  function metricCard(label, value, sub, className) {
    return '<div class="metric-card' + (className ? " " + className : "") + '">' +
      '<span class="metric-label">' + escapeHtml(label) + '</span>' +
      '<strong class="metric-value">' + escapeHtml(value) + '</strong>' +
      (sub ? '<span class="metric-sub">' + escapeHtml(sub) + '</span>' : '') +
      '</div>';
  }

  function stageBar(label, seconds, maxSeconds) {
    var sec = Math.max(0, Number(seconds) || 0);
    var max = Math.max(1, Number(maxSeconds) || 0);
    var pct = Math.min(100, Math.round((sec * 100) / max));
    return '<div class="metrics-stage">' +
      '<span class="metrics-stage-label">' + escapeHtml(label) + '</span>' +
      '<span class="metrics-stage-track"><span class="metrics-stage-fill" style="width:' + pct + '%"></span></span>' +
      '<span class="metrics-stage-value">' + escapeHtml(formatDuration(sec)) + '</span>' +
      '</div>';
  }

  function renderGroupMetrics(container, metrics) {
    if (!container) { return; }
    if (!metrics) {
      container.innerHTML = '<p class="muted">暂无任务组度量数据。</p>';
      return;
    }
    var html = "";
    if (hasV3Metrics(metrics)) {
      html += renderV3SavingsKpis(metrics);
    }
    html += '<div class="metrics-grid">' +
      metricCard("任务完成率",
        (Number(metrics.total_tasks) || 0) > 0
          ? (Math.round(((Number(metrics.done_tasks) || 0) * 1000) / (Number(metrics.total_tasks) || 1)) / 10) + "%"
          : "—",
        "已完成 " + (Number(metrics.done_tasks) || 0) + " / " + (Number(metrics.total_tasks) || 0)) +
      metricCard("一次通过率", formatPercent(metrics.first_pass_rate),
        "一次通过 " + (Number(metrics.first_pass_tasks) || 0) + " 个任务") +
      metricCard("返工 / 打回 / 轻推",
        (Number(metrics.total_reworks) || 0) + " / " + (Number(metrics.total_rejects) || 0) + " / " + (Number(metrics.total_nudges) || 0),
        "总返工 / 打回 / 轻推次数") +
      metricCard("总耗时 / 平均任务耗时",
        formatDuration(metrics.total_duration_sec) + " / " + formatDuration(metrics.avg_task_sec),
        "total_duration_sec / avg_task_sec") +
      '</div>';
    if (metrics.budget_exceeded) {
      html += '<div class="budget-alert">⚠ 预算告警：' + escapeHtml(metrics.budget_reason || "budget_exceeded") + '</div>';
    } else {
      html += '<div class="budget-ok">✅ 预算未超限</div>';
    }
    html += '<div class="metrics-usage-row">' + usageHtml("任务组 Token 用量", metrics.usage) + '</div>';
    var tasks = Array.isArray(metrics.tasks) ? metrics.tasks : [];
    if (!tasks.length) {
      html += '<p class="muted">组内暂无任务度量。</p>';
    }
    tasks.forEach(function (task) {
      var stages = task.stages || {};
      var maxSeconds = Math.max(
        Number(stages.total_sec) || 0,
        Number(stages.planning_sec) || 0,
        Number(stages.wait_approval_sec) || 0,
        Number(stages.execution_sec) || 0,
        Number(stages.wait_verify_sec) || 0,
        Number(stages.rework_sec) || 0,
        1
      );
      html += '<div class="metrics-task-card">' +
        '<div class="metrics-task-head">' +
        '<span class="task-id">' + escapeHtml(task.task_id || "") + '</span>' +
        '<strong>' + escapeHtml(task.title || task.task_id || "") + '</strong>' +
        '<span class="status-badge">' + escapeHtml(task.status || "") + '</span>' +
        (task.first_pass ? '<span class="tag tag-ok">一次通过</span>' : '<span class="tag tag-fail">非一次通过</span>') +
        '</div>' +
        '<div class="metrics-task-meta">总耗时 ' + escapeHtml(formatDuration(stages.total_sec)) +
        ' · 打回 ' + escapeHtml(Number(task.reject_count) || 0) +
        ' · 返工 ' + escapeHtml(Number(task.rework_count) || 0) +
        ' · 轻推 ' + escapeHtml(Number(task.nudge_count) || 0) +
        ' · Token 输入 ' + escapeHtml(formatNumber((task.usage || {}).input_tokens)) +
        ' / 输出 ' + escapeHtml(formatNumber((task.usage || {}).output_tokens)) +
        ' / 缓存 ' + escapeHtml(formatNumber((task.usage || {}).cached_input_tokens)) +
        '</div>' +
        '<div class="metrics-stages">' +
        stageBar("规划", stages.planning_sec, maxSeconds) +
        stageBar("等审批", stages.wait_approval_sec, maxSeconds) +
        stageBar("施工", stages.execution_sec, maxSeconds) +
        stageBar("等终验", stages.wait_verify_sec, maxSeconds) +
        stageBar("返工", stages.rework_sec, maxSeconds) +
        '</div>' +
        '</div>';
    });
    container.innerHTML = html;
  }

  function toNumber(value) {
    var num = Number(value);
    return isFinite(num) ? num : 0;
  }

  function hasV3Metrics(metrics) {
    return !!metrics && (
      metrics.architect_wakeups !== undefined ||
      metrics.approval_rounds !== undefined ||
      metrics.estimated_input_tokens !== undefined
    );
  }

  function actorSplit(metrics) {
    var tasks = Array.isArray(metrics.tasks) ? metrics.tasks : [];
    var executorTasks = metrics.executor_tasks;
    var architectTasks = metrics.architect_tasks;
    if (executorTasks === undefined || executorTasks === null) {
      executorTasks = 0;
      architectTasks = 0;
      tasks.forEach(function (task) {
        if (String((task || {}).assignee_role || "") === "architect") {
          architectTasks += 1;
        } else {
          executorTasks += 1;
        }
      });
    }
    executorTasks = toNumber(executorTasks);
    architectTasks = toNumber(architectTasks);
    var ratio = metrics.executor_task_ratio;
    if (ratio === undefined || ratio === null) {
      var total = executorTasks + architectTasks;
      ratio = total > 0 ? executorTasks / total : 0;
    }
    return { executor: executorTasks, architect: architectTasks, ratio: toNumber(ratio) };
  }

  function autoFixSummary(metrics) {
    if (metrics.auto_fix_attempts !== undefined && metrics.auto_fix_attempts !== null) {
      return toNumber(metrics.auto_fix_attempts) + " 次";
    }
    var stages = Array.isArray(metrics.stages) ? metrics.stages : [];
    var attempts = 0;
    stages.forEach(function (stage) {
      attempts += toNumber((stage || {}).auto_fix_attempts);
    });
    return stages.length ? attempts + " 次" : "—";
  }

  function renderV3SavingsKpis(metrics) {
    var split = actorSplit(metrics);
    var html = '<div class="metrics-v3-kpis" data-v3-metrics="savings">';
    html += metricCard("架构师唤醒次数", formatNumber(metrics.architect_wakeups), "仅统计九类语义唤醒事件", "metric-card-v3-wakeups");
    html += metricCard("审批轮次", formatNumber(metrics.approval_rounds),
      "Gate 1 " + formatNumber(metrics.gate1_rounds) + " 轮 / Gate 2 " + formatNumber(metrics.gate2_rounds) + " 轮", "metric-card-v3-approvals");
    html += metricCard("估算输入 Token", formatNumber(metrics.estimated_input_tokens), "0 Token 确定性口径估算省额度", "metric-card-v3-tokens");
    html += metricCard("执行器任务占比", formatPercent(split.ratio),
      "执行器 " + split.executor + " 个 / 架构师 " + split.architect + " 个", "metric-card-v3-split");
    html += metricCard("自动修复统计", autoFixSummary(metrics), "验收未过自动归因修复次数", "metric-card-v3-autofix");
    html += '</div>';
    return html;
  }

  root.renderGroupMetrics = renderGroupMetrics;
  root.renderV3SavingsKpis = renderV3SavingsKpis;
})();
