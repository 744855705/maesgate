/* MaesGateCore SDK — Headless 核心：API 封装、认证状态机、SSE 自动重连、只读状态与标准业务动作。
 * 不依赖任何主题 DOM，供主题模板与现有控制台复用；不执行任何调试输出调用。 */
(function () {
  "use strict";

  var root = typeof window !== "undefined" ? window : (typeof globalThis !== "undefined" ? globalThis : this);
  var SSE_EVENTS = [
    "group_created", "group_started", "group_pending_merge", "group_done", "group_abandoned", "group_updated", "group_deleted", "task_claimed", "task_unlocked",
    "task_updated", "task_manual_held", "task_manual_released", "task_manual_gate_waiting", "task_progress",
    "plan_submitted", "plan_approved", "plan_rejected", "execution_started",
    "verify_submitted", "rework_requested", "merge_started", "merge_reverted", "task_done",
    "task_escalated", "task_cancelled", "wake_session", "launch_session", "cancel_session",
    "task_added", "task_dispatched", "architect_message", "issue_recorded", "issue_updated",
    "session_state_updated", "session_nudged", "session_stalled", "session_interrupted", "session_discarded", "session_archived", "executor_question", "question_answered",
    "merge_task_created", "merge_task_dispatched", "merge_task_merged", "merge_task_conflict", "merge_task_failed", "task_branch_deleted",
    "presence_updated", "group_event", "group_merged", "group_ready_to_merge",
    "stage_added", "stage_deleted", "stage_started", "stage_verifying", "stage_waves_added",
    "stage_verifying_ready", "stage_verify_escalated", "stage_auto_fix_group_advanced",
    "wave_started", "wave_approved", "wave_merging", "wave_merged_for_review", "wave_conflict",
    "wave_merge_escalated", "wave_rework_requested", "wave_escalation_resolved", "wave_executor_reassigned",
    "wave_ready_for_review", "wave_exception", "wave_group_cas", "wave_group_ref_advanced",
    "wave_no_commits", "wave_ref_invalidated", "wave_ref_missing",
    "architect_task_began", "architect_task_finished", "architect_abort_reassigned", "architect_task_ready",
    "architect_task_group_ref_advanced", "workspace_preflight_failed", "workspace_preflight_continued",
    "plan_batch_ready", "task_failed_escalated"
  ];
  var DEFAULT_SSE_URL = "/api/v1/events/ui";
  var REFRESH_DEBOUNCE_MS = 240;
  var AUTH_PATH_PREFIX = "/api/v1/auth/";

  function cloneValue(value) {
    if (value === null || typeof value !== "object") { return value; }
    if (Array.isArray(value)) { return value.map(cloneValue); }
    var out = {};
    Object.keys(value).forEach(function (key) { out[key] = cloneValue(value[key]); });
    return out;
  }

  function deepFreeze(value) {
    if (!value || typeof value !== "object" || Object.isFrozen(value)) { return value; }
    Object.freeze(value);
    Object.keys(value).forEach(function (key) { deepFreeze(value[key]); });
    return value;
  }

  function encodeId(value) { return encodeURIComponent(String(value == null ? "" : value)); }

  function hasHeader(headers, name) {
    var target = String(name || "").toLowerCase();
    var keys = Object.keys(headers || {});
    for (var i = 0; i < keys.length; i += 1) {
      if (keys[i].toLowerCase() === target) { return true; }
    }
    return false;
  }

  function appendQuery(params) {
    var parts = [];
    Object.keys(params || {}).forEach(function (key) {
      var value = params[key];
      if (value === undefined || value === null || value === "") { return; }
      parts.push(encodeURIComponent(key) + "=" + encodeURIComponent(String(value)));
    });
    return parts.length ? "?" + parts.join("&") : "";
  }

  function pickString(options, keys) {
    var source = options || {};
    for (var i = 0; i < keys.length; i += 1) {
      var value = source[keys[i]];
      if (typeof value === "string" && value) { return value; }
    }
    return "";
  }

  function createCore(options) {
    var opts = options || {};
    var fetchImpl = typeof opts.fetch === "function" ? opts.fetch : (typeof root.fetch === "function" ? root.fetch.bind(root) : null);
    var EventSourceImpl = opts.EventSource || (typeof root.EventSource === "function" ? root.EventSource : null);
    var eventsUrl = String(opts.eventsUrl || DEFAULT_SSE_URL);
    var autoRefresh = opts.autoRefresh !== false;
    var autoSSE = opts.autoSSE !== false;
    var loginGate = typeof opts.onLoginRequired === "function" ? opts.onLoginRequired : null;

    var internal = {
      auth: { initialized: false, authenticated: false, adminId: "", csrfToken: "", expiresAt: "", username: "admin" },
      groups: [], groupRecoveries: {}, tasks: [], observers: [], executors: [], executorsError: "",
      nodes: [], helperRuns: [], health: null, config: null,
      groupDetails: {}, groupDiffs: {}, groupMetrics: {}, taskDetails: {},
      groupV3: {}, presence: {}, landingPanels: {}, cleanupJobs: [],
      sse: { status: "closed", url: eventsUrl, retryCount: 0, lastEventAt: "", lastError: "" },
      loading: false, lastEvent: null, lastAction: null, lastError: ""
    };
    var subscribers = [];
    var snapshotCache = null;
    var sequence = { board: 0, group: {}, task: {} };
    var sseSource = null;
    var sseRetryTimer = null;
    var sseRetryCount = 0;
    var sseManualClose = false;
    var sseHandlers = [];
    var refreshTimer = null;
    var loadingCount = 0;

    function invalidateSnapshot() { snapshotCache = null; }

    function sseSnapshot() {
      return {
        status: internal.sse.status,
        url: internal.sse.url,
        retryCount: sseRetryCount,
        lastEventAt: internal.sse.lastEventAt,
        lastError: internal.sse.lastError
      };
    }

    function getState() {
      if (!snapshotCache) {
        snapshotCache = deepFreeze(cloneValue({
          auth: internal.auth,
          groups: internal.groups,
          groupRecoveries: internal.groupRecoveries,
          tasks: internal.tasks,
          observers: internal.observers,
          executors: internal.executors,
          executorsError: internal.executorsError,
          nodes: internal.nodes,
          helperRuns: internal.helperRuns,
          health: internal.health,
          config: internal.config,
          groupDetails: internal.groupDetails,
          groupDiffs: internal.groupDiffs,
          groupMetrics: internal.groupMetrics,
          groupV3: internal.groupV3,
          presence: internal.presence,
          landingPanels: internal.landingPanels,
          cleanupJobs: internal.cleanupJobs,
          taskDetails: internal.taskDetails,
          sse: sseSnapshot(),
          loading: internal.loading,
          lastEvent: internal.lastEvent,
          lastAction: internal.lastAction,
          lastError: internal.lastError
        }));
      }
      return snapshotCache;
    }

    function emitState() {
      invalidateSnapshot();
      var snapshot = getState();
      subscribers.slice().forEach(function (listener) {
        try { listener(snapshot); } catch (err) { /* 订阅方渲染异常不影响核心状态机 */ }
      });
    }

    function subscribe(listener) {
      if (typeof listener !== "function") { throw new TypeError("subscribe 需要函数回调"); }
      subscribers.push(listener);
      return function () {
        var index = subscribers.indexOf(listener);
        if (index !== -1) { subscribers.splice(index, 1); }
      };
    }

    function setLastError(message) { internal.lastError = String(message || ""); }

    function beginLoading() {
      loadingCount += 1;
      internal.loading = loadingCount > 0;
    }

    function endLoading() {
      loadingCount = Math.max(0, loadingCount - 1);
      internal.loading = loadingCount > 0;
    }

    function clearAuthState() {
      internal.auth.authenticated = false;
      internal.auth.adminId = "";
      internal.auth.csrfToken = "";
      internal.auth.expiresAt = "";
    }

    function applyAuthPayload(payload, flags) {
      var data = payload || {};
      var override = flags || {};
      if (typeof override.initialized === "boolean") { internal.auth.initialized = override.initialized; }
      else if (typeof data.initialized === "boolean") { internal.auth.initialized = data.initialized; }
      if (typeof override.authenticated === "boolean") { internal.auth.authenticated = override.authenticated; }
      else if (typeof data.authenticated === "boolean") { internal.auth.authenticated = data.authenticated; }
      if (typeof data.csrf_token === "string") { internal.auth.csrfToken = data.csrf_token; }
      if (typeof data.admin_id === "string" && data.admin_id) { internal.auth.adminId = data.admin_id; }
      if (typeof data.expires_at === "string") { internal.auth.expiresAt = data.expires_at; }
      if (typeof data.username === "string" && data.username) { internal.auth.username = data.username; }
      if (!internal.auth.authenticated) {
        internal.auth.adminId = "";
        internal.auth.csrfToken = "";
        internal.auth.expiresAt = "";
      }
    }

    function notifyLoginGate(message) {
      var text = message || "登录已过期，请重新登录";
      if (loginGate) {
        try { loginGate(text); } catch (err) { /* 门禁回调异常不影响状态清理 */ }
      } else if (root.MaesGateModules && root.MaesGateModules.authNodesPanel &&
          typeof root.MaesGateModules.authNodesPanel.openLogin === "function") {
        try { root.MaesGateModules.authNodesPanel.openLogin(text); } catch (err) { /* 同上 */ }
      }
      if (typeof root.dispatchEvent === "function" && typeof root.CustomEvent === "function") {
        try {
          root.dispatchEvent(new root.CustomEvent("maesgate:auth-required", { detail: { message: text } }));
        } catch (err) { /* 忽略事件派发失败 */ }
      }
    }

    function handleAuthExpired(message) {
      clearAuthState();
      emitState();
      disconnectSSE();
      notifyLoginGate(message);
    }

    async function api(path, options) {
      if (!fetchImpl) { throw new Error("当前环境缺少 fetch，无法调用 MaesGate API"); }
      var opts = Object.assign({ credentials: "same-origin" }, options || {});
      var headers = Object.assign({}, opts.headers || {});
      var method = String(opts.method || "GET").toUpperCase();
      if (internal.auth.csrfToken && !hasHeader(headers, "X-CSRF-Token") &&
          (method === "POST" || method === "PUT" || method === "PATCH" || method === "DELETE")) {
        headers["X-CSRF-Token"] = internal.auth.csrfToken;
      }
      if (opts.body !== undefined && opts.body !== null && typeof opts.body !== "string") {
        if (!hasHeader(headers, "Content-Type")) { headers["Content-Type"] = "application/json"; }
        opts.body = JSON.stringify(opts.body);
      }
      opts.headers = headers;
      var response;
      try {
        response = await fetchImpl(path, opts);
      } catch (err) {
        var networkError = new Error("网络请求失败：" + (err && err.message ? err.message : "未知错误"));
        networkError.status = 0;
        networkError.code = "network_error";
        throw networkError;
      }
      var raw = await response.text();
      var payload = null;
      if (raw) {
        try { payload = JSON.parse(raw); } catch (err) { payload = null; }
      }
      if (!response.ok) {
        var info = payload && payload.error ? payload.error : {};
        var message = info.message || ("请求失败（状态码 " + response.status + "）");
        var codeSuffix = info.code ? " [" + info.code + "]" : "";
        var httpError = new Error(message + codeSuffix);
        httpError.status = response.status;
        httpError.code = info.code || "";
        if (response.status === 401 && String(path || "").indexOf(AUTH_PATH_PREFIX) !== 0) {
          handleAuthExpired("登录已过期，请重新登录");
        }
        throw httpError;
      }
      if (raw && payload === null) { throw new Error("响应不是合法 JSON"); }
      return payload;
    }

    async function apiText(path, options) {
      if (!fetchImpl) { throw new Error("当前环境缺少 fetch，无法调用 MaesGate API"); }
      var opts = Object.assign({ credentials: "same-origin" }, options || {});
      var response;
      try {
        response = await fetchImpl(path, opts);
      } catch (err) {
        var networkError = new Error("网络请求失败：" + (err && err.message ? err.message : "未知错误"));
        networkError.status = 0;
        networkError.code = "network_error";
        throw networkError;
      }
      var raw = await response.text();
      if (!response.ok) {
        var payload = null;
        try { payload = JSON.parse(raw); } catch (err) { payload = null; }
        var info = payload && payload.error ? payload.error : {};
        var message = info.message || ("请求失败（状态码 " + response.status + "）");
        var httpError = new Error(message + (info.code ? " [" + info.code + "]" : ""));
        httpError.status = response.status;
        httpError.code = info.code || "";
        if (response.status === 401 && String(path || "").indexOf(AUTH_PATH_PREFIX) !== 0) {
          handleAuthExpired("登录已过期，请重新登录");
        }
        throw httpError;
      }
      return raw;
    }

    function scheduleSSEReconnect() {
      if (sseManualClose || sseRetryTimer) { return; }
      var attempt = Math.min(sseRetryCount, 5);
      var delay = Math.min(30000, 1000 * Math.pow(2, attempt));
      sseRetryCount += 1;
      internal.sse.retryCount = sseRetryCount;
      sseRetryTimer = root.setTimeout(function () {
        sseRetryTimer = null;
        if (!sseManualClose) { connectSSE(internal.sse.url); }
      }, delay);
    }

    function scheduleBoardRefresh() {
      if (refreshTimer) { return; }
      refreshTimer = root.setTimeout(function () {
        refreshTimer = null;
        if (!internal.auth.authenticated) { return; }
        loadBoard().catch(function () { /* 错误已写入 lastError 并由状态通知 */ });
      }, REFRESH_DEBOUNCE_MS);
    }

    function dispatchSSEEvent(name, data, rawData) {
      internal.sse.status = "live";
      internal.sse.lastError = "";
      internal.sse.lastEventAt = new Date().toISOString();
      sseRetryCount = 0;
      internal.sse.retryCount = 0;
      internal.lastEvent = { name: name, data: data, at: internal.sse.lastEventAt };
      if (name === "presence_updated" && data && typeof data === "object" && data.group_id) {
        internal.presence = Object.assign({}, internal.presence);
        internal.presence[String(data.group_id)] = data;
      }
      sseHandlers.slice().forEach(function (entry) {
        if (entry.name !== "*" && entry.name !== name) { return; }
        try {
          entry.handler(data, { name: name, raw: rawData, at: internal.sse.lastEventAt });
        } catch (err) { /* 订阅方回调异常不影响后续事件 */ }
      });
      if (autoRefresh && internal.auth.authenticated) { scheduleBoardRefresh(); }
      emitState();
    }

    function connectSSE(url) {
      if (!EventSourceImpl) {
        internal.sse.status = "unsupported";
        internal.sse.lastError = "当前环境不支持 EventSource";
        emitState();
        return null;
      }
      sseManualClose = false;
      if (sseRetryTimer) {
        root.clearTimeout(sseRetryTimer);
        sseRetryTimer = null;
      }
      if (sseSource && typeof sseSource.close === "function") {
        try { sseSource.close(); } catch (err) { /* 忽略关闭异常 */ }
        sseSource = null;
      }
      var target = String(url || eventsUrl);
      internal.sse.url = target;
      internal.sse.status = "connecting";
      internal.sse.lastError = "";
      emitState();
      var es;
      try {
        es = new EventSourceImpl(target);
      } catch (err) {
        internal.sse.status = "retry";
        internal.sse.lastError = err && err.message ? err.message : "SSE 连接创建失败";
        emitState();
        scheduleSSEReconnect();
        return null;
      }
      sseSource = es;
      var bind = function (name) {
        return function (event) {
          var raw = event && typeof event.data === "string" ? event.data : "";
          var data = raw;
          if (raw) {
            try { data = JSON.parse(raw); } catch (err) { data = raw; }
          }
          dispatchSSEEvent(name, data, raw);
        };
      };
      if (typeof es.addEventListener === "function") {
        SSE_EVENTS.forEach(function (name) { es.addEventListener(name, bind(name)); });
        es.addEventListener("message", bind("message"));
      }
      es.onopen = function () {
        if (sseSource !== es) { return; }
        internal.sse.status = "live";
        internal.sse.lastError = "";
        sseRetryCount = 0;
        internal.sse.retryCount = 0;
        emitState();
      };
      es.onerror = function () {
        if (sseSource !== es) { return; }
        internal.sse.status = "retry";
        internal.sse.lastError = "SSE 连接中断，准备重连";
        emitState();
        if (typeof es.close === "function") {
          try { es.close(); } catch (err) { /* 忽略关闭异常 */ }
        }
        sseSource = null;
        scheduleSSEReconnect();
      };
      return es;
    }

    function disconnectSSE() {
      sseManualClose = true;
      if (sseRetryTimer) {
        root.clearTimeout(sseRetryTimer);
        sseRetryTimer = null;
      }
      if (sseSource && typeof sseSource.close === "function") {
        try { sseSource.close(); } catch (err) { /* 忽略关闭异常 */ }
      }
      sseSource = null;
      if (internal.sse.status !== "closed") {
        internal.sse.status = "closed";
        emitState();
      }
    }

    function onSSE(name, handler) {
      if (typeof handler !== "function") { throw new TypeError("SSE 订阅回调必须是函数"); }
      var entry = { name: String(name || "*"), handler: handler };
      sseHandlers.push(entry);
      return function () {
        var index = sseHandlers.indexOf(entry);
        if (index !== -1) { sseHandlers.splice(index, 1); }
      };
    }

    function syncSSEWithAuth() {
      if (internal.auth.authenticated) {
        if (autoSSE && EventSourceImpl && !sseSource &&
            (internal.sse.status === "closed" || internal.sse.status === "unsupported")) {
          connectSSE();
        }
      } else if (internal.sse.status !== "closed") {
        disconnectSSE();
      }
    }

    var auth = {
      status: async function () {
        var payload = await api("/api/v1/auth/status");
        applyAuthPayload(payload, {});
        syncSSEWithAuth();
        emitState();
        return payload;
      },
      setup: async function (password, confirmPassword) {
        var secret = String(password == null ? "" : password).trim();
        var confirm = confirmPassword == null ? secret : String(confirmPassword).trim();
        var payload = await api("/api/v1/auth/setup", {
          method: "POST",
          body: { username: "admin", password: secret, confirm_password: confirm }
        });
        applyAuthPayload(payload, { initialized: true, authenticated: true });
        syncSSEWithAuth();
        emitState();
        return payload;
      },
      login: async function (password) {
        var secret = String(password == null ? "" : password).trim();
        var payload = await api("/api/v1/auth/login", {
          method: "POST",
          body: { username: "admin", password: secret }
        });
        applyAuthPayload(payload, { initialized: true, authenticated: true });
        syncSSEWithAuth();
        emitState();
        return payload;
      },
      logout: async function () {
        var result;
        try {
          result = await api("/api/v1/auth/logout", { method: "POST", body: {} });
        } catch (err) {
          if (!err || err.status !== 401) { throw err; }
          result = { ok: true, logged_out: true };
        }
        clearAuthState();
        disconnectSSE();
        emitState();
        return result;
      },
      me: async function () {
        try {
          var payload = await api("/api/v1/auth/me");
          applyAuthPayload(payload, { authenticated: true });
          syncSSEWithAuth();
          emitState();
          return payload;
        } catch (err) {
          if (err && err.status === 401) {
            clearAuthState();
            syncSSEWithAuth();
            emitState();
            return null;
          }
          throw err;
        }
      },
      snapshot: function () { return deepFreeze(cloneValue(internal.auth)); }
    };

    function requireId(value, label) {
      var text = String(value == null ? "" : value).trim();
      if (!text) { throw new Error(label + " 不能为空"); }
      return text;
    }

    async function loadBoard() {
      var seq = sequence.board + 1;
      sequence.board = seq;
      beginLoading();
      try {
        var results = await Promise.all([
          api("/api/v1/groups"),
          api("/api/v1/tasks"),
          api("/api/v1/observers"),
          api("/api/v1/executors").catch(function () { return null; })
        ]);
        if (seq === sequence.board) {
          var groupsPayload = results[0] || {};
          var tasksPayload = results[1] || {};
          var observersPayload = results[2] || {};
          var executorsPayload = results[3];
          internal.groups = Array.isArray(groupsPayload.groups) ? groupsPayload.groups : [];
          internal.groupRecoveries = groupsPayload.recoveries && typeof groupsPayload.recoveries === "object" ? groupsPayload.recoveries : {};
          internal.tasks = Array.isArray(tasksPayload.tasks) ? tasksPayload.tasks : [];
          internal.observers = Array.isArray(observersPayload.observers) ? observersPayload.observers : [];
          if (executorsPayload && Array.isArray(executorsPayload.executors)) {
            internal.executors = executorsPayload.executors;
            internal.executorsError = "";
          } else {
            internal.executorsError = "执行器列表加载失败";
          }
          setLastError("");
          invalidateSnapshot();
        }
        emitState();
        return {
          groups: cloneValue(internal.groups),
          recoveries: cloneValue(internal.groupRecoveries),
          tasks: cloneValue(internal.tasks),
          observers: cloneValue(internal.observers),
          executors: cloneValue(internal.executors),
          executorsError: internal.executorsError
        };
      } catch (err) {
        if (seq === sequence.board) {
          setLastError(err && err.message ? err.message : "看板加载失败");
          emitState();
        }
        throw err;
      } finally {
        endLoading();
        emitState();
      }
    }

    async function loadGroupDetail(groupId) {
      var id = requireId(groupId, "groupId");
      var seq = (sequence.group[id] || 0) + 1;
      sequence.group[id] = seq;
      beginLoading();
      try {
        var detail = await api("/api/v1/groups/" + encodeId(id) + "/detail");
        if (seq === sequence.group[id]) {
          internal.groupDetails = Object.assign({}, internal.groupDetails);
          internal.groupDetails[id] = detail;
          invalidateSnapshot();
        }
        emitState();
        return detail;
      } catch (err) {
        setLastError(err && err.message ? err.message : "任务组详情加载失败");
        emitState();
        throw err;
      } finally {
        endLoading();
        emitState();
      }
    }

    async function loadGroupDiff(groupId) {
      var id = requireId(groupId, "groupId");
      var diff = await api("/api/v1/groups/" + encodeId(id) + "/diff");
      internal.groupDiffs = Object.assign({}, internal.groupDiffs);
      internal.groupDiffs[id] = diff;
      emitState();
      return diff;
    }

    async function loadGroupMetrics(groupId) {
      var id = requireId(groupId, "groupId");
      var metrics = await api("/api/v1/v3/groups/" + encodeId(id) + "/metrics");
      internal.groupMetrics = Object.assign({}, internal.groupMetrics);
      internal.groupMetrics[id] = metrics;
      emitState();
      return metrics;
    }

    async function loadGroupBundle(groupId) {
      var id = requireId(groupId, "groupId");
      var results = await Promise.all([
        api("/api/v1/groups/" + encodeId(id) + "/detail"),
        api("/api/v1/groups/" + encodeId(id) + "/diff").catch(function () { return null; }),
        api("/api/v1/v3/groups/" + encodeId(id) + "/metrics").catch(function () { return null; })
      ]);
      var bundle = { detail: results[0] || {}, diff: results[1] || null, metrics: results[2] || null };
      internal.groupDetails = Object.assign({}, internal.groupDetails);
      internal.groupDetails[id] = bundle.detail;
      internal.groupDiffs = Object.assign({}, internal.groupDiffs);
      internal.groupDiffs[id] = bundle.diff;
      internal.groupMetrics = Object.assign({}, internal.groupMetrics);
      internal.groupMetrics[id] = bundle.metrics;
      emitState();
      return bundle;
    }

    async function loadTaskDetail(taskId) {
      var id = requireId(taskId, "taskId");
      var seq = (sequence.task[id] || 0) + 1;
      sequence.task[id] = seq;
      var base = "/api/v1/tasks/" + encodeId(id);
      beginLoading();
      try {
        var results = await Promise.all([
          api(base),
          api(base + "/detail"),
          api(base + "/session-state").catch(function () { return null; }),
          api(base + "/questions").catch(function () { return null; }),
          api(base + "/diff").catch(function () { return null; })
        ]);
        var task = results[0];
        var detail = results[1] || {};
        var runtime = results[2] && results[2].state ? results[2].state : (detail.runtime_state || null);
        var questions = results[3] && Array.isArray(results[3].questions)
          ? results[3].questions
          : (Array.isArray(detail.questions) ? detail.questions : []);
        var diff = results[4] && results[4].diff ? results[4].diff : null;
        var bundle = { task: task, detail: detail, runtime: runtime, runtimeState: runtime, questions: questions, diff: diff };
        if (seq === sequence.task[id]) {
          internal.taskDetails = Object.assign({}, internal.taskDetails);
          internal.taskDetails[id] = bundle;
          invalidateSnapshot();
        }
        emitState();
        return bundle;
      } catch (err) {
        setLastError(err && err.message ? err.message : "任务详情加载失败");
        emitState();
        throw err;
      } finally {
        endLoading();
        emitState();
      }
    }

    async function loadExecutors(options) {
      var query = "";
      if (options && options.online !== undefined && options.online !== null && options.online !== "") {
        query = "?online=" + encodeURIComponent(String(options.online));
      }
      beginLoading();
      try {
        var payload = await api("/api/v1/executors" + query);
        internal.executors = payload && Array.isArray(payload.executors) ? payload.executors : [];
        internal.executorsError = "";
        emitState();
        return cloneValue(internal.executors);
      } catch (err) {
        internal.executorsError = "执行器列表加载失败";
        emitState();
        throw err;
      } finally {
        endLoading();
        emitState();
      }
    }

    async function loadNodes(filters) {
      var query = appendQuery({
        status: pickString(filters, ["status"]),
        role: pickString(filters, ["role"]),
        online: filters && filters.online !== undefined && filters.online !== null ? String(filters.online) : "",
        q: pickString(filters, ["q", "query"])
      });
      beginLoading();
      try {
        var payload = await api("/api/v1/auth/nodes" + query);
        internal.nodes = payload && Array.isArray(payload.nodes) ? payload.nodes : [];
        emitState();
        return cloneValue(internal.nodes);
      } finally {
        endLoading();
        emitState();
      }
    }

    async function loadHelperRuns(filters) {
      var source = filters || {};
      var query = appendQuery({
        repo: pickString(source, ["repo", "repo_path", "repoPath"]),
        group: pickString(source, ["group", "group_id", "groupId"]),
        task: pickString(source, ["task", "task_id", "taskId"]),
        kind: pickString(source, ["kind"]),
        status: pickString(source, ["status"]),
        limit: source.limit !== undefined && source.limit !== null ? source.limit : ""
      });
      beginLoading();
      try {
        var payload = await api("/api/v1/helper/runs" + query);
        internal.helperRuns = payload && Array.isArray(payload.runs) ? payload.runs : [];
        emitState();
        return cloneValue(internal.helperRuns);
      } finally {
        endLoading();
        emitState();
      }
    }

    async function loadHelperRun(runId) {
      var id = requireId(runId, "runId");
      var payload = await api("/api/v1/helper/runs/" + encodeId(id));
      return payload && payload.run ? payload.run : payload;
    }

    async function loadHelperArtifact(runId, relPath) {
      var id = requireId(runId, "runId");
      var path = requireId(relPath, "relPath");
      return apiText("/api/v1/helper/runs/" + encodeId(id) + "/artifact?path=" + encodeURIComponent(path));
    }

    async function loadHealth() {
      var payload = await api("/api/v1/health");
      internal.health = payload;
      emitState();
      return cloneValue(payload);
    }

    async function loadConfig() {
      var payload = await api("/api/v1/config");
      internal.config = payload;
      emitState();
      return cloneValue(payload);
    }

    async function updateConfig(config) {
      var payload = await api("/api/v1/config", { method: "PUT", body: config || {} });
      internal.config = payload;
      emitState();
      return payload;
    }

    function optionReason(options) {
      if (typeof options === "string") { return options; }
      if (options && typeof options === "object") { return String(options.reason || ""); }
      return "";
    }

    async function postTaskAction(taskId, actionPath, body) {
      var id = requireId(taskId, "taskId");
      var payload = await api("/api/v1/tasks/" + encodeId(id) + "/" + actionPath, {
        method: "POST",
        body: body || {}
      });
      internal.lastAction = { taskId: id, action: actionPath, ok: true, at: new Date().toISOString() };
      emitState();
      await refreshAfterTaskAction(id);
      return payload;
    }

    async function refreshAfterTaskAction(taskId) {
      try { await loadBoard(); } catch (err) { /* 状态已写入 lastError */ }
      try { await loadTaskDetail(taskId); } catch (err) { /* 状态已写入 lastError */ }
    }

    async function refreshNodesAfterAction() {
      try { await loadNodes(); } catch (err) { /* 状态已写入 lastError */ }
    }

    async function approvePlan(taskId, options) {
      return postTaskAction(taskId, "approve-plan", { reason: optionReason(options) });
    }

    async function rejectPlan(taskId, options) {
      var id = requireId(taskId, "taskId");
      var payload = await v3Write("/api/v1/v3/tasks/" + encodeId(id) + "/reject-plan", { reason: optionReason(options) });
      internal.lastAction = { taskId: id, action: "v3/reject-plan", ok: true, at: new Date().toISOString() };
      emitState();
      await refreshAfterTaskAction(id);
      return payload;
    }

    async function dispatch(groupId, options) {
      var id = requireId(groupId, "groupId");
      var body = {};
      if (Array.isArray(options)) {
        body.task_ids = options;
      } else if (typeof options === "string" && options) {
        body.task_ids = [options];
      } else if (options && typeof options === "object") {
        if (Array.isArray(options.task_ids)) { body.task_ids = options.task_ids; }
        ["executor", "model", "model_provider", "reasoning_effort", "git_user_name", "git_user_email"].forEach(function (field) {
          if (typeof options[field] === "string" && options[field]) { body[field] = options[field]; }
        });
        if (!body.model_provider && typeof options.modelProvider === "string" && options.modelProvider) { body.model_provider = options.modelProvider; }
        if (!body.git_user_name && typeof options.gitUserName === "string" && options.gitUserName) { body.git_user_name = options.gitUserName; }
        if (!body.git_user_email && typeof options.gitUserEmail === "string" && options.gitUserEmail) { body.git_user_email = options.gitUserEmail; }
      }
      var result = await api("/api/v1/groups/" + encodeId(id) + "/dispatch", { method: "POST", body: body });
      try { await loadBoard(); } catch (err) { /* 状态已写入 lastError */ }
      return result;
    }

    async function dispatchTask(taskId, options) {
      var id = requireId(taskId, "taskId");
      var body = {};
      if (options && typeof options === "object") {
        ["executor", "model", "model_provider", "reasoning_effort", "git_user_name", "git_user_email"].forEach(function (field) {
          if (typeof options[field] === "string" && options[field]) { body[field] = options[field]; }
        });
      }
      var result = await api("/api/v1/tasks/" + encodeId(id) + "/dispatch", { method: "POST", body: body });
      try { await loadBoard(); } catch (err) { /* 状态已写入 lastError */ }
      return result;
    }

    async function approveDelivery(taskId, options) {
      var body = {};
      if (typeof options === "string") {
        body.summary = options;
      } else if (options && typeof options === "object") {
        body.summary = String(options.summary || "");
        if (options.git_user_name) { body.git_user_name = options.git_user_name; }
        if (options.git_user_email) { body.git_user_email = options.git_user_email; }
      }
      return postTaskAction(taskId, "approve-delivery", body);
    }

    async function requestRework(taskId, options, patchPath) {
      var body = {};
      if (typeof options === "string") {
        body.reason = options;
        body.patch_path = patchPath || "";
      } else if (options && typeof options === "object") {
        body.reason = String(options.reason || "");
        body.patch_path = String(options.patch_path || options.patchPath || "");
      }
      return postTaskAction(taskId, "request-rework", body);
    }

    async function intervene(taskId, actionOrOptions, maybeOptions) {
      var source = {};
      if (typeof actionOrOptions === "string") {
        source = Object.assign({}, maybeOptions || {});
        source.action = actionOrOptions;
      } else if (actionOrOptions && typeof actionOrOptions === "object") {
        source = Object.assign({}, actionOrOptions);
      }
      var action = String(source.action || "").trim();
      if (!action) { throw new Error("intervene 需要 action 参数"); }
      var body = { action: action };
      ["reason", "executor", "model", "provider", "reasoning_effort"].forEach(function (field) {
        if (typeof source[field] === "string" && source[field]) { body[field] = source[field]; }
      });
      ["interrupt_first", "keep_session", "preserve_worktree", "auto_dispatch"].forEach(function (field) {
        if (typeof source[field] === "boolean") { body[field] = source[field]; }
      });
      return postTaskAction(taskId, "intervene", body);
    }

    async function resetSession(taskId, options) {
      var source = typeof options === "string" ? { reason: options } : (options || {});
      var body = {};
      if (typeof source.reason === "string" && source.reason) { body.reason = source.reason; }
      return postTaskAction(taskId, "reset-session", body);
    }

    async function approveNode(nodeId, options) {
      var id = requireId(nodeId, "nodeId");
      var body = {};
      if (typeof options === "number") { body.ttl_seconds = options; }
      else if (options && typeof options === "object" && options.ttl_seconds !== undefined && options.ttl_seconds !== null) {
        body.ttl_seconds = options.ttl_seconds;
      }
      var payload = await api("/api/v1/auth/nodes/" + encodeId(id) + "/approve", { method: "POST", body: body });
      await refreshNodesAfterAction();
      return payload;
    }

    async function pairingCode(nodeId, options) {
      var id = requireId(nodeId, "nodeId");
      var body = {};
      if (options && typeof options === "object" && options.role) { body.role = options.role; }
      return api("/api/v1/auth/nodes/" + encodeId(id) + "/pairing-code", { method: "POST", body: body });
    }

    async function rotateNode(nodeId) {
      var id = requireId(nodeId, "nodeId");
      var payload = await api("/api/v1/auth/nodes/" + encodeId(id) + "/rotate", { method: "POST", body: {} });
      await refreshNodesAfterAction();
      return payload;
    }

    async function revokeNode(nodeId) {
      var id = requireId(nodeId, "nodeId");
      var payload = await api("/api/v1/auth/nodes/" + encodeId(id) + "/revoke", { method: "POST", body: {} });
      await refreshNodesAfterAction();
      return payload;
    }

    async function holdTask(taskId, reason) {
      return postTaskAction(taskId, "hold", { reason: String(reason || "") });
    }

    async function releaseTask(taskId, reason) {
      return postTaskAction(taskId, "release", { reason: String(reason || "") });
    }

    async function cancelTask(taskId, reason) {
      return postTaskAction(taskId, "cancel", { reason: String(reason || "") });
    }

    async function resolveEscalation(taskId, action, reason) {
      return postTaskAction(taskId, "resolve-escalation", {
        action: String(action || ""),
        reason: String(reason || "")
      });
    }

    async function sendMessage(taskId, message, options) {
      var source = options || {};
      var body = { message: String(message == null ? "" : message) };
      if (typeof source.mode === "string" && source.mode) { body.mode = source.mode; }
      if (typeof source.interrupt === "boolean") { body.interrupt = source.interrupt; }
      if (Array.isArray(source.issues)) { body.issues = source.issues; }
      return postTaskAction(taskId, "message", body);
    }

    async function addIssue(taskId, options) {
      var source = options || {};
      return postTaskAction(taskId, "issues", {
        severity: String(source.severity || "suggestion"),
        location: String(source.location || ""),
        summary: String(source.summary || "")
      });
    }

    async function updateIssue(taskId, issueId, options) {
      var id = requireId(taskId, "taskId");
      var issue = requireId(issueId, "issueId");
      var source = options || {};
      var body = {};
      if (typeof source.status === "string" && source.status) { body.status = source.status; }
      if (typeof source.resolution === "string") { body.resolution = source.resolution; }
      if (typeof source.severity === "string" && source.severity) { body.severity = source.severity; }
      if (typeof source.summary === "string" && source.summary) { body.summary = source.summary; }
      var payload = await api("/api/v1/tasks/" + encodeId(id) + "/issues/" + encodeId(issue), { method: "PATCH", body: body });
      internal.lastAction = { taskId: id, action: "issues", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function nudgeTask(taskId, options) {
      var source = options || {};
      var body = {};
      if (typeof source.interrupt === "boolean") { body.interrupt = source.interrupt; }
      if (typeof source.message === "string" && source.message) { body.message = source.message; }
      return postTaskAction(taskId, "nudge", body);
    }

    async function interruptTask(taskId, reason) {
      return postTaskAction(taskId, "interrupt", { reason: String(reason || "") });
    }

    async function answerQuestion(taskId, questionId, answerOrOptions) {
      var id = requireId(taskId, "taskId");
      var qid = requireId(questionId, "questionId");
      var body = typeof answerOrOptions === "string" ? { answer: answerOrOptions } : (answerOrOptions || {});
      var payload = await api("/api/v1/tasks/" + encodeId(id) + "/questions/" + encodeId(qid) + "/answer", {
        method: "POST",
        body: body
      });
      internal.lastAction = { taskId: id, action: "answer", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function wakeTask(taskId) {
      return postTaskAction(taskId, "wake", {});
    }

    async function updateGroupNotes(groupId, notes) {
      var id = requireId(groupId, "groupId");
      return api("/api/v1/groups/" + encodeId(id) + "/notes", { method: "PATCH", body: { notes: String(notes || "") } });
    }

    async function updateTaskNotes(taskId, notes) {
      var id = requireId(taskId, "taskId");
      return api("/api/v1/tasks/" + encodeId(id) + "/notes", { method: "PATCH", body: { notes: String(notes || "") } });
    }

    async function deleteGroup(groupId) {
      var id = requireId(groupId, "groupId");
      return api("/api/v1/groups/" + encodeId(id), { method: "DELETE" });
    }

    async function startGroup(groupId) {
      var id = requireId(groupId, "groupId");
      return api("/api/v1/groups/" + encodeId(id) + "/start", { method: "POST", body: {} });
    }

    async function mergeGroup(groupId, options) {
      var id = requireId(groupId, "groupId");
      var body = {};
      if (typeof options === "string" && options.trim()) {
        body.base_branch = options.trim();
      } else if (options && typeof options === "object") {
        ["base_branch", "task_id", "executor"].forEach(function (field) {
          if (typeof options[field] === "string" && options[field].trim()) { body[field] = options[field].trim(); }
        });
        if (!body.base_branch && typeof options.baseBranch === "string" && options.baseBranch.trim()) {
          body.base_branch = options.baseBranch.trim();
        }
        if (!body.task_id && typeof options.taskId === "string" && options.taskId.trim()) {
          body.task_id = options.taskId.trim();
        }
      }
      var result = await v3Write("/api/v1/v3/groups/" + encodeId(id) + "/merge", body);
      internal.lastAction = { groupId: id, action: "v3/merge", ok: true, at: new Date().toISOString() };
      emitState();
      try { await loadBoard(); } catch (err) { /* 状态已写入 lastError */ }
      try { await loadGroupDetail(id); } catch (err) { /* 状态已写入 lastError */ }
      return result;
    }

    async function recover() {
      return api("/api/v1/recover", { method: "POST", body: {} });
    }

    var requestSeq = 0;

    function nextRequestId() {
      requestSeq += 1;
      return "ui-" + Date.now().toString(36) + "-" + requestSeq.toString(36);
    }

    function v3Write(path, body) {
      var headers = {};
      headers["X-Request-Id"] = nextRequestId();
      return api(path, { method: "POST", body: body || {}, headers: headers });
    }

    async function v3GetGroup(groupId) {
      var id = requireId(groupId, "groupId");
      var payload = await api("/api/v1/v3/groups/" + encodeId(id));
      internal.groupV3 = Object.assign({}, internal.groupV3);
      internal.groupV3[id] = payload;
      emitState();
      return payload;
    }

    async function v3GetPresence(groupId) {
      var id = requireId(groupId, "groupId");
      var payload = await api("/api/v1/v3/groups/" + encodeId(id) + "/presence");
      internal.presence = Object.assign({}, internal.presence);
      internal.presence[id] = payload;
      emitState();
      return payload;
    }

    async function v3GetLandingPanel(groupId) {
      var id = requireId(groupId, "groupId");
      var payload = await api("/api/v1/v3/groups/" + encodeId(id) + "/landing-panel");
      internal.landingPanels = Object.assign({}, internal.landingPanels);
      internal.landingPanels[id] = payload;
      emitState();
      return payload;
    }

    async function v3GetMetrics(groupId) {
      var id = requireId(groupId, "groupId");
      var payload = await api("/api/v1/v3/groups/" + encodeId(id) + "/metrics");
      internal.groupMetrics = Object.assign({}, internal.groupMetrics);
      internal.groupMetrics[id] = payload;
      emitState();
      return payload;
    }

    async function v3GetCleanupJobs(groupId) {
      var path = "/api/v1/v3/cleanup-jobs";
      var id = groupId === undefined || groupId === null ? "" : String(groupId).trim();
      if (id) { path = "/api/v1/v3/groups/" + encodeId(id) + "/cleanup-jobs"; }
      var payload = await api(path);
      internal.cleanupJobs = payload && Array.isArray(payload.jobs) ? payload.jobs : [];
      emitState();
      return payload;
    }

    async function v3RetryCleanupJob(jobId) {
      var id = requireId(jobId, "jobId");
      var payload = await v3Write("/api/v1/v3/cleanup-jobs/" + encodeId(id) + "/retry", {});
      internal.lastAction = { jobId: id, action: "cleanup-jobs/retry", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function v3ContinueWorkspace(waveId) {
      var id = requireId(waveId, "waveId");
      var payload = await v3Write("/api/v1/v3/waves/" + encodeId(id) + "/workspace/continue", {});
      internal.lastAction = { waveId: id, action: "workspace/continue", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function v3MergeGroup(groupId, options) {
      var id = requireId(groupId, "groupId");
      var body = {};
      if (options && typeof options === "object" && Array.isArray(options.node_ids)) {
        body.node_ids = options.node_ids;
      }
      var payload = await v3Write("/api/v1/v3/groups/" + encodeId(id) + "/merge", body);
      internal.lastAction = { groupId: id, action: "v3/merge", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function v3AbandonGroup(groupId, reason, options) {
      var id = requireId(groupId, "groupId");
      var body = { reason: String(reason == null ? "" : reason) };
      if (options && typeof options === "object" && Array.isArray(options.node_ids)) {
        body.node_ids = options.node_ids;
      }
      var payload = await v3Write("/api/v1/v3/groups/" + encodeId(id) + "/abandon", body);
      internal.lastAction = { groupId: id, action: "v3/abandon", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function v3NudgeTask(taskId) {
      var id = requireId(taskId, "taskId");
      var payload = await v3Write("/api/v1/v3/tasks/" + encodeId(id) + "/nudge", {});
      internal.lastAction = { taskId: id, action: "v3/nudge", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function v3TriggerContinueTask(taskId) {
      var id = requireId(taskId, "taskId");
      var payload = await v3Write("/api/v1/v3/tasks/" + encodeId(id) + "/trigger-continue", {});
      internal.lastAction = { taskId: id, action: "v3/trigger-continue", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function v3ReassignWaveExecutor(waveId, executor) {
      var id = requireId(waveId, "waveId");
      var body = {};
      if (typeof executor === "string") {
        body.new_executor = requireId(executor, "executor");
      } else if (executor && typeof executor === "object") {
        var target = executor.new_executor || executor.executor || executor.executor_id || executor.wave_executor;
        body.new_executor = requireId(target, "executor");
        if (typeof executor.update_group_default === "boolean") {
          body.update_group_default = executor.update_group_default;
        }
      } else {
        throw new Error("executor 不能为空");
      }
      var payload = await v3Write("/api/v1/v3/waves/" + encodeId(id) + "/reassign-executor", body);
      internal.lastAction = { waveId: id, action: "v3/reassign-executor", ok: true, at: new Date().toISOString() };
      emitState();
      return payload;
    }

    async function v3SealStage(stageId, payload) {
      var id = requireId(stageId, "stageId");
      var body = payload && typeof payload === "object" ? payload : {};
      var result = await v3Write("/api/v1/v3/stages/" + encodeId(id) + "/seal", body);
      internal.lastAction = { stageId: id, action: "v3/seal", ok: true, at: new Date().toISOString() };
      emitState();
      return result;
    }

    async function v3RejectStage(stageId, reason) {
      var id = requireId(stageId, "stageId");
      var result = await v3Write("/api/v1/v3/stages/" + encodeId(id) + "/reject", { reason: String(reason == null ? "" : reason) });
      internal.lastAction = { stageId: id, action: "v3/reject", ok: true, at: new Date().toISOString() };
      emitState();
      return result;
    }

    async function v3ResolveWaveEscalation(waveId, payload) {
      var id = requireId(waveId, "waveId");
      var body = payload && typeof payload === "object" ? payload : {};
      var result = await v3Write("/api/v1/v3/waves/" + encodeId(id) + "/resolve-escalation", body);
      internal.lastAction = { waveId: id, action: "v3/resolve-escalation", ok: true, at: new Date().toISOString() };
      emitState();
      return result;
    }

    function themeManagerRef() { return root.MaesGateThemeManager || null; }

    function getTheme() {
      var manager = themeManagerRef();
      if (!manager || typeof manager.getTheme !== "function") { return null; }
      return manager.getTheme();
    }

    async function setTheme(themeId) {
      var manager = themeManagerRef();
      if (!manager || typeof manager.setTheme !== "function") { throw new Error("主题管理器未初始化"); }
      return manager.setTheme(themeId);
    }

    function getColorMode() {
      var manager = themeManagerRef();
      if (!manager || typeof manager.getResolvedColorMode !== "function") { return null; }
      return manager.getResolvedColorMode();
    }

    function setColorMode(mode) {
      var manager = themeManagerRef();
      if (!manager || typeof manager.setColorMode !== "function") { throw new Error("主题管理器未初始化"); }
      return manager.setColorMode(mode);
    }

    var core = {
      api: api,
      apiText: apiText,
      auth: auth,
      authStatus: auth.status,
      setup: auth.setup,
      login: auth.login,
      logout: auth.logout,
      me: auth.me,
      getTheme: getTheme,
      setTheme: setTheme,
      getColorMode: getColorMode,
      setColorMode: setColorMode,
      sse: {
        connect: connectSSE,
        disconnect: disconnectSSE,
        on: onSSE,
        state: function () { return deepFreeze(cloneValue(sseSnapshot())); }
      },
      connectSSE: connectSSE,
      disconnectSSE: disconnectSSE,
      onSSE: onSSE,
      getState: getState,
      snapshot: getState,
      subscribe: subscribe,
      setLoginGate: function (handler) { loginGate = typeof handler === "function" ? handler : null; },
      loadBoard: loadBoard,
      loadGroupDetail: loadGroupDetail,
      loadGroupDiff: loadGroupDiff,
      loadGroupMetrics: loadGroupMetrics,
      loadGroupBundle: loadGroupBundle,
      loadTaskDetail: loadTaskDetail,
      loadExecutors: loadExecutors,
      loadNodes: loadNodes,
      loadHelperRuns: loadHelperRuns,
      loadHelperRun: loadHelperRun,
      loadHelperArtifact: loadHelperArtifact,
      loadHealth: loadHealth,
      loadConfig: loadConfig,
      updateConfig: updateConfig,
      approvePlan: approvePlan,
      rejectPlan: rejectPlan,
      dispatch: dispatch,
      dispatchTask: dispatchTask,
      approveDelivery: approveDelivery,
      requestRework: requestRework,
      intervene: intervene,
      resetSession: resetSession,
      approveNode: approveNode,
      pairingCode: pairingCode,
      rotateNode: rotateNode,
      revokeNode: revokeNode,
      holdTask: holdTask,
      releaseTask: releaseTask,
      cancelTask: cancelTask,
      resolveEscalation: resolveEscalation,
      sendMessage: sendMessage,
      addIssue: addIssue,
      updateIssue: updateIssue,
      nudgeTask: nudgeTask,
      interruptTask: interruptTask,
      answerQuestion: answerQuestion,
      wakeTask: wakeTask,
      updateGroupNotes: updateGroupNotes,
      updateTaskNotes: updateTaskNotes,
      deleteGroup: deleteGroup,
      startGroup: startGroup,
      mergeGroup: mergeGroup,
      recover: recover,
      v3: {
        getGroup: v3GetGroup,
        getPresence: v3GetPresence,
        getLandingPanel: v3GetLandingPanel,
        getMetrics: v3GetMetrics,
        getCleanupJobs: v3GetCleanupJobs,
        retryCleanupJob: v3RetryCleanupJob,
        continueWorkspace: v3ContinueWorkspace,
        mergeGroup: v3MergeGroup,
        abandonGroup: v3AbandonGroup,
        nudgeTask: v3NudgeTask,
        triggerContinueTask: v3TriggerContinueTask,
        reassignWaveExecutor: v3ReassignWaveExecutor,
        sealStage: v3SealStage,
        rejectStage: v3RejectStage,
        resolveEscalation: v3ResolveWaveEscalation
      }
    };
    return core;
  }

  var defaultCore = createCore();
  defaultCore.create = createCore;
  if (typeof window !== "undefined") {
    window.MaesGateCore = defaultCore;
  } else {
    root.MaesGateCore = defaultCore;
  }
})();
