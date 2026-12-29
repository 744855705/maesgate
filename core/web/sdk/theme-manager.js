/* MaesGateThemeManager — 主题生命周期管理器：拉取 /api/v1/themes，动态加载 Level 1 tokens.css 与 Level 2 template.js，
 * 管理 light/dark/system 配色持久化与 prefers-color-scheme 监听，按 unmount → mount 顺序安全切换。 */
(function () {
  "use strict";

  var root = typeof window !== "undefined" ? window : (typeof globalThis !== "undefined" ? globalThis : this);
  var STORAGE_KEYS = { themeId: "mg-theme", colorMode: "mg-color-mode" };
  var VALID_COLOR_MODES = { light: true, dark: true, system: true };
  var COLOR_MODE_ORDER = ["light", "dark", "system"];
  var DEFAULT_SUPPORTED_MODES = ["light", "dark", "system"];
  var DEFAULT_THEME_ID = "maesgate-studio";
  var DEFAULT_COLOR_MODE = "system";
  var THEMES_API = "/api/v1/themes";
  var COLOR_MODE_QUERY = "(prefers-color-scheme: dark)";
  var CSS_LINK_ATTR = "data-maesgate-theme-css";
  var CSS_LOAD_TIMEOUT_MS = 2000;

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

  function isValidColorMode(value) { return !!VALID_COLOR_MODES[String(value || "")]; }

  function normalizeColorMode(value, fallback) {
    var raw = String(value == null ? "" : value).trim().toLowerCase();
    if (isValidColorMode(raw)) { return raw; }
    return fallback === undefined || fallback === null ? DEFAULT_COLOR_MODE : String(fallback);
  }

  function readStorage(storage, key) {
    if (!storage || typeof storage.getItem !== "function") { return ""; }
    try { return String(storage.getItem(key) || ""); } catch (err) { return ""; }
  }

  function writeStorage(storage, key, value) {
    if (!storage || typeof storage.setItem !== "function") { return; }
    try { storage.setItem(key, String(value)); } catch (err) { /* 隐私模式或存储禁用时退化为内存态 */ }
  }

  function safeLocalStorage(win) {
    try { return win.localStorage || null; } catch (err) { return null; }
  }

  function isSafeThemeId(id) { return typeof id === "string" && /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(id); }

  function systemPrefersDark(win, doc) {
    if (typeof win.matchMedia === "function") {
      try {
        var mq = win.matchMedia(COLOR_MODE_QUERY);
        return !!(mq && mq.matches);
      } catch (err) { /* 回落已有属性 */ }
    }
    var html = doc && doc.documentElement;
    var existing = html && typeof html.getAttribute === "function" ? html.getAttribute("data-color-mode") : "";
    if (existing === "dark") { return true; }
    if (existing === "light") { return false; }
    return true;
  }

  function resolveModeForTheme(requested, supports, win, doc) {
    var list = Array.isArray(supports) ? supports.filter(isValidColorMode) : [];
    if (!list.length) { list = DEFAULT_SUPPORTED_MODES.slice(); }
    var has = function (mode) { return list.indexOf(mode) !== -1; };
    var systemResolved = function () { return systemPrefersDark(win, doc) ? "dark" : "light"; };
    if (requested === "light" || requested === "dark") {
      if (has(requested)) { return requested; }
      if (has("light")) { return "light"; }
      if (has("dark")) { return "dark"; }
      return systemResolved();
    }
    if (has("system") || (has("light") && has("dark"))) { return systemResolved(); }
    if (has("light")) { return "light"; }
    if (has("dark")) { return "dark"; }
    return systemResolved();
  }

  function templateRegistry() {
    if (!root.MaesGateThemeTemplates || typeof root.MaesGateThemeTemplates !== "object") {
      root.MaesGateThemeTemplates = {};
    }
    return root.MaesGateThemeTemplates;
  }

  function registerTemplate(themeId, impl) {
    var id = String(themeId || "").trim();
    if (!isSafeThemeId(id)) { throw new TypeError("主题模板 id 非法"); }
    if (!impl || typeof impl.mount !== "function") { throw new TypeError("主题模板必须提供 mount(container, core)"); }
    templateRegistry()[id] = impl;
    return impl;
  }

  function themeAssetUrl(themeId, entry, fallback) {
    var raw = String(entry || fallback || "").trim();
    if (!raw) { return ""; }
    if (raw.indexOf("://") !== -1 || raw.indexOf("//") === 0) { return ""; }
    if (raw.charAt(0) === "/") {
      if (raw.indexOf("/themes/") !== 0) { return ""; }
      return raw;
    }
    var clean = raw;
    while (clean.indexOf("./") === 0) { clean = clean.slice(2); }
    var parts = clean.split("/");
    for (var i = 0; i < parts.length; i += 1) {
      if (!parts[i] || parts[i] === "." || parts[i] === "..") { return ""; }
    }
    return "/themes/" + encodeURIComponent(themeId) + "/" + parts.map(encodeURIComponent).join("/");
  }

  function normalizeTheme(raw) {
    if (!raw || typeof raw !== "object") { return null; }
    var id = String(raw.id || "").trim();
    if (!isSafeThemeId(id)) { return null; }
    var level = Number(raw.level) === 2 ? 2 : 1;
    var supports = Array.isArray(raw.supports_modes)
      ? raw.supports_modes.filter(function (mode) { return isValidColorMode(mode); })
      : [];
    return {
      id: id,
      name: String(raw.name || id),
      description: String(raw.description || ""),
      level: level,
      supports_modes: supports,
      source: String(raw.source || ""),
      entry_css: String(raw.entry_css || "tokens.css"),
      entry_js: String(raw.entry_js || "")
    };
  }

  function normalizeThemeList(payload) {
    var list = Array.isArray(payload) ? payload : (payload && Array.isArray(payload.themes) ? payload.themes : []);
    var seen = {};
    var out = [];
    list.forEach(function (item) {
      var theme = normalizeTheme(item);
      if (!theme || seen[theme.id]) { return; }
      seen[theme.id] = true;
      out.push(theme);
    });
    return out;
  }

  function createThemeManager(options) {
    var opts = options || {};
    var doc = opts.document || (typeof root.document !== "undefined" ? root.document : null);
    var win = opts.window || root;
    var storage = opts.storage !== undefined ? opts.storage : safeLocalStorage(win);
    var fetchImpl = typeof opts.fetch === "function" ? opts.fetch : (typeof root.fetch === "function" ? root.fetch.bind(root) : null);
    var customApi = typeof opts.api === "function" ? opts.api : null;
    var customImport = typeof opts.importTheme === "function" ? opts.importTheme : null;
    var coreRef = opts.core || root.MaesGateCore || null;
    var storageKeys = Object.assign({}, STORAGE_KEYS, opts.storageKeys || {});
    var defaultThemeId = String(opts.defaultThemeId || DEFAULT_THEME_ID);
    var state = {
      themeId: "",
      colorMode: DEFAULT_COLOR_MODE,
      resolvedColorMode: "dark",
      themes: [],
      ready: false,
      loading: false,
      lastError: "",
      mounted: false,
      templateLoaded: false
    };
    var subscribers = [];
    var snapshotCache = null;
    var currentTemplate = null;
    var currentCssLink = null;
    var mediaQuery = null;
    var mediaHandler = null;
    var initialized = false;
    var destroyed = false;
    var applySeq = 0;

    function invalidateSnapshot() { snapshotCache = null; }

    function getState() {
      if (!snapshotCache) {
        snapshotCache = deepFreeze(cloneValue({
          themeId: state.themeId,
          colorMode: state.colorMode,
          resolvedColorMode: state.resolvedColorMode,
          themes: state.themes,
          ready: state.ready,
          loading: state.loading,
          lastError: state.lastError,
          mounted: state.mounted,
          templateLoaded: state.templateLoaded
        }));
      }
      return snapshotCache;
    }

    function emitState() {
      invalidateSnapshot();
      var snapshot = getState();
      subscribers.slice().forEach(function (listener) {
        try { listener(snapshot); } catch (err) { /* 订阅方渲染异常不影响主题管理器 */ }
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

    function addError(message) {
      var text = String(message || "");
      if (!text) { return; }
      state.lastError = state.lastError ? state.lastError + "；" + text : text;
    }

    function containerElement() {
      var value = opts.container;
      if (typeof value === "function") { value = value(); }
      if (value) { return value; }
      if (!doc) { return null; }
      return doc.getElementById("theme-root") || doc.getElementById("app-root") || doc.body || null;
    }

    function findTheme(id) {
      for (var i = 0; i < state.themes.length; i += 1) {
        if (state.themes[i].id === id) { return state.themes[i]; }
      }
      return null;
    }

    function themeExists(id) {
      return !!id && state.themes.some(function (theme) { return theme.id === id; });
    }

    function resolveColorMode(preference) {
      var requested = normalizeColorMode(preference, DEFAULT_COLOR_MODE);
      var theme = findTheme(state.themeId);
      var supports = theme && Array.isArray(theme.supports_modes) ? theme.supports_modes : DEFAULT_SUPPORTED_MODES;
      return resolveModeForTheme(requested, supports, win, doc);
    }

    function applyDocumentAttributes() {
      var resolved = resolveColorMode(state.colorMode);
      state.resolvedColorMode = resolved;
      var html = doc && doc.documentElement;
      if (!html) { return resolved; }
      if (typeof html.setAttribute === "function") {
        html.setAttribute("data-color-mode", resolved);
        if (state.themeId) { html.setAttribute("data-theme", state.themeId); }
      }
      if (html.style) {
        try { html.style.colorScheme = resolved; } catch (err) { /* 非关键样式 */ }
      }
      return resolved;
    }

    function callColorModeHook(mode) {
      if (!currentTemplate || typeof currentTemplate.onColorModeChange !== "function") { return true; }
      try {
        currentTemplate.onColorModeChange(mode, state.colorMode);
        return true;
      } catch (err) {
        addError("主题模板 onColorModeChange 执行失败：" + (err && err.message ? err.message : "未知错误"));
        return false;
      }
    }

    function attachMediaListener() {
      detachMediaListener();
      if (typeof win.matchMedia !== "function") { return; }
      try { mediaQuery = win.matchMedia(COLOR_MODE_QUERY); } catch (err) { mediaQuery = null; }
      if (!mediaQuery) { return; }
      mediaHandler = function () {
        if (state.colorMode !== "system") { return; }
        var previous = state.resolvedColorMode;
        applyDocumentAttributes();
        if (previous !== state.resolvedColorMode) {
          if (!callColorModeHook(state.resolvedColorMode)) { scheduleDefaultThemeFallback(); }
        }
        emitState();
      };
      if (typeof mediaQuery.addEventListener === "function") {
        mediaQuery.addEventListener("change", mediaHandler);
      } else if (typeof mediaQuery.addListener === "function") {
        mediaQuery.addListener(mediaHandler);
      }
    }

    function detachMediaListener() {
      if (!mediaQuery || !mediaHandler) {
        mediaQuery = null;
        mediaHandler = null;
        return;
      }
      if (typeof mediaQuery.removeEventListener === "function") {
        mediaQuery.removeEventListener("change", mediaHandler);
      } else if (typeof mediaQuery.removeListener === "function") {
        mediaQuery.removeListener(mediaHandler);
      }
      mediaQuery = null;
      mediaHandler = null;
    }

    function waitForCssLoad(link) {
      return new Promise(function (resolve) {
        var settled = false;
        var timer = null;
        function finish(ok) {
          if (settled) { return; }
          settled = true;
          if (timer) { win.clearTimeout(timer); timer = null; }
          resolve(ok);
        }
        if (typeof link.addEventListener === "function") {
          link.addEventListener("load", function () { finish(true); });
          link.addEventListener("error", function () { finish(false); });
        }
        link.onload = function () { finish(true); };
        link.onerror = function () { finish(false); };
        if (typeof win.setTimeout === "function") {
          timer = win.setTimeout(function () { finish(true); }, CSS_LOAD_TIMEOUT_MS);
        }
      });
    }

    function removeCssLink() {
      if (currentCssLink && currentCssLink.parentNode) { currentCssLink.parentNode.removeChild(currentCssLink); }
      currentCssLink = null;
    }

    async function unmountCurrentTemplate() {
      if (!currentTemplate) { return true; }
      var template = currentTemplate;
      currentTemplate = null;
      state.mounted = false;
      if (typeof template.unmount !== "function") { return true; }
      try {
        var result = template.unmount();
        if (result && typeof result.then === "function") { await result; }
        return true;
      } catch (err) {
        addError("主题模板 unmount 执行失败：" + (err && err.message ? err.message : "未知错误"));
        return false;
      }
    }

    async function loadThemeCss(theme) {
      removeCssLink();
      if (!theme || !doc || !doc.head) { return true; }
      var url = themeAssetUrl(theme.id, theme.entry_css, "tokens.css");
      if (!url) {
        addError("主题 CSS 路径非法：" + theme.id);
        return false;
      }
      var link = doc.createElement("link");
      link.rel = "stylesheet";
      link.href = url;
      if (typeof link.setAttribute === "function") { link.setAttribute(CSS_LINK_ATTR, theme.id); }
      var loaded = waitForCssLoad(link);
      doc.head.appendChild(link);
      currentCssLink = link;
      var ok = await loaded;
      if (!ok) { addError("主题 CSS 加载失败：" + url); }
      return ok;
    }

    function normalizeTemplateModule(candidate, themeId) {
      if (!candidate || typeof candidate !== "object") { return null; }
      var impl = candidate;
      if (typeof impl.mount !== "function" && impl.default && typeof impl.default === "object") { impl = impl.default; }
      if (typeof impl.mount !== "function") { return null; }
      return {
        id: themeId,
        mount: function (container, core) { return impl.mount.call(impl, container, core); },
        onColorModeChange: typeof impl.onColorModeChange === "function" ? function (mode) { return impl.onColorModeChange.call(impl, mode); } : null,
        unmount: typeof impl.unmount === "function" ? function () { return impl.unmount.call(impl); } : null
      };
    }

    async function loadThemeModule(theme) {
      if (!theme || !theme.entry_js) { return null; }
      var url = themeAssetUrl(theme.id, theme.entry_js, "");
      if (!url) {
        addError("主题模板脚本路径非法：" + theme.id);
        return null;
      }
      var registry = templateRegistry();
      delete registry[theme.id];
      var moduleValue = null;
      try {
        if (customImport) {
          moduleValue = await customImport(url);
        } else {
          moduleValue = await import(url);
        }
      } catch (err) {
        var registered = templateRegistry()[theme.id];
        if (registered) { return normalizeTemplateModule(registered, theme.id); }
        addError("主题模板加载失败：" + (err && err.message ? err.message : url));
        return null;
      }
      var impl = normalizeTemplateModule(moduleValue, theme.id);
      if (impl) { return impl; }
      var fallback = templateRegistry()[theme.id] || root.MaesGateThemeTemplate;
      if (fallback && typeof fallback.mount === "function") {
        if (fallback.id && String(fallback.id) !== theme.id) { return null; }
        return normalizeTemplateModule(fallback, theme.id);
      }
      addError("主题模板未导出 mount(container, core) 或 onColorModeChange/unmount：" + theme.id);
      return null;
    }

    async function mountThemeTemplate(theme, impl) {
      if (!impl) {
        state.mounted = false;
        return true;
      }
      var container = containerElement();
      if (!container) {
        state.mounted = false;
        addError("未找到主题挂载容器");
        return false;
      }
      try {
        var result = impl.mount(container, coreRef);
        if (result && typeof result.then === "function") { await result; }
        currentTemplate = impl;
        state.mounted = true;
        return true;
      } catch (err) {
        state.mounted = false;
        currentTemplate = null;
        addError("主题模板 mount 执行失败：" + (err && err.message ? err.message : "未知错误"));
        if (typeof impl.unmount === "function") {
          try { impl.unmount(); } catch (cleanupErr) { /* 清理失败不覆盖主错误 */ }
        }
        return false;
      }
    }

    async function requestThemes() {
      if (customApi) {
        var apiPayload = await customApi(THEMES_API);
        return normalizeThemeList(apiPayload);
      }
      if (!fetchImpl) { throw new Error("当前环境缺少 fetch，无法拉取主题列表"); }
      var response;
      try {
        response = await fetchImpl(THEMES_API, { credentials: "same-origin", headers: { Accept: "application/json" } });
      } catch (err) {
        throw new Error("主题列表请求失败：" + (err && err.message ? err.message : "未知错误"));
      }
      var raw = await response.text();
      var payload = null;
      if (raw) {
        try { payload = JSON.parse(raw); } catch (err) { payload = null; }
      }
      if (!response.ok) {
        var info = payload && payload.error ? payload.error : {};
        var error = new Error((info.message || ("主题列表请求失败（状态码 " + response.status + "）")) + (info.code ? " [" + info.code + "]" : ""));
        error.status = response.status;
        error.code = info.code || "";
        throw error;
      }
      if (raw && payload === null) { throw new Error("主题列表响应不是合法 JSON"); }
      return normalizeThemeList(payload);
    }

    async function fetchThemes() {
      var themes = await requestThemes();
      state.themes = themes;
      emitState();
      return themes;
    }

    function chooseThemeId(preferred) {
      if (themeExists(preferred)) { return preferred; }
      var persisted = readStorage(storage, storageKeys.themeId);
      if (themeExists(persisted)) { return persisted; }
      if (themeExists(defaultThemeId)) { return defaultThemeId; }
      if (state.themes.length) { return state.themes[0].id; }
      return preferred || persisted || "";
    }

    async function applyThemeInternal(themeId, allowFallback, preserveError) {
      if (destroyed) { throw new Error("主题管理器已销毁"); }
      var requested = String(themeId || "").trim();
      if (!isSafeThemeId(requested)) { throw new Error("themeId 非法：" + requested); }
      var theme = findTheme(requested);
      if (!theme) { throw new Error("未找到主题：" + requested); }
      var seq = applySeq + 1;
      applySeq = seq;
      if (!preserveError) { state.lastError = ""; }
      state.loading = true;
      emitState();
      var failed = false;
      var unmountOk = await unmountCurrentTemplate();
      if (!unmountOk) { failed = true; }
      if (seq !== applySeq || destroyed) { return getState(); }
      removeCssLink();
      state.themeId = theme.id;
      state.mounted = false;
      state.templateLoaded = false;
      if (!preserveError) { writeStorage(storage, storageKeys.themeId, theme.id); }
      applyDocumentAttributes();
      emitState();
      var cssOk = await loadThemeCss(theme);
      if (!cssOk) { failed = true; }
      if (seq !== applySeq || destroyed) { return getState(); }
      var impl = null;
      if (theme.entry_js) {
        impl = await loadThemeModule(theme);
        if (seq !== applySeq || destroyed) { return getState(); }
        state.templateLoaded = !!impl;
        if (!impl) { failed = true; }
      }
      if (impl) {
        var mountedOk = await mountThemeTemplate(theme, impl);
        if (seq !== applySeq || destroyed) { return getState(); }
        if (!mountedOk) { failed = true; }
        else if (!callColorModeHook(state.resolvedColorMode)) { failed = true; }
      }
      state.loading = false;
      state.ready = true;
      emitState();
      if (failed && allowFallback) {
        var fallbackId = themeExists(defaultThemeId) ? defaultThemeId : (state.themes.length ? state.themes[0].id : "");
        if (fallbackId && fallbackId !== theme.id) {
          try {
            return await applyThemeInternal(fallbackId, false, true);
          } catch (err) {
            addError("默认主题回退失败：" + (err && err.message ? err.message : "未知错误"));
            emitState();
          }
        }
      }
      return getState();
    }

    function applyTheme(themeId) { return applyThemeInternal(themeId, true, false); }

    async function init(initOptions) {
      if (destroyed) { throw new Error("主题管理器已销毁"); }
      if (initialized) { return getState(); }
      var override = initOptions || {};
      if (override.container !== undefined) { opts.container = override.container; }
      if (override.core) { coreRef = override.core; }
      state.colorMode = normalizeColorMode(readStorage(storage, storageKeys.colorMode), DEFAULT_COLOR_MODE);
      var persistedTheme = readStorage(storage, storageKeys.themeId);
      if (persistedTheme && isSafeThemeId(persistedTheme)) { state.themeId = persistedTheme; }
      attachMediaListener();
      applyDocumentAttributes();
      state.loading = true;
      emitState();
      var themes = [];
      try {
        themes = await requestThemes();
      } catch (err) {
        addError("主题列表加载失败：" + (err && err.message ? err.message : "未知错误"));
      }
      state.themes = themes;
      var chosen = chooseThemeId(state.themeId);
      if (themes.length && chosen) {
        try {
          await applyTheme(chosen);
        } catch (err) {
          addError("主题应用失败：" + (err && err.message ? err.message : "未知错误"));
        }
      }
      initialized = true;
      state.loading = false;
      state.ready = true;
      emitState();
      return getState();
    }

    async function setTheme(themeId) {
      if (destroyed) { throw new Error("主题管理器已销毁"); }
      if (!state.themes.length) { await fetchThemes(); }
      return applyTheme(themeId);
    }

    async function refreshThemes(refreshOptions) {
      if (destroyed) { throw new Error("主题管理器已销毁"); }
      var reload = !!(refreshOptions && refreshOptions.reload);
      state.loading = true;
      emitState();
      var themes;
      try {
        themes = await requestThemes();
      } catch (err) {
        addError("主题列表加载失败：" + (err && err.message ? err.message : "未知错误"));
        state.loading = false;
        emitState();
        throw err;
      }
      state.themes = themes;
      var currentExists = themeExists(state.themeId);
      var chosen = chooseThemeId(state.themeId);
      state.loading = false;
      emitState();
      if (chosen && (chosen !== state.themeId || !currentExists || (reload && initialized))) {
        return applyTheme(chosen);
      }
      return getState();
    }

    function scheduleDefaultThemeFallback() {
      if (destroyed) { return; }
      var fallbackId = themeExists(defaultThemeId) ? defaultThemeId : (state.themes.length ? state.themes[0].id : "");
      if (!fallbackId || fallbackId === state.themeId) { return; }
      Promise.resolve().then(function () { return applyThemeInternal(fallbackId, false, true); }).catch(function () { /* 回退异常已记录 */ });
    }

    function setColorMode(mode) {
      var normalized = normalizeColorMode(mode, "");
      if (!isValidColorMode(normalized)) { throw new Error("colorMode 必须是 light、dark 或 system"); }
      state.colorMode = normalized;
      writeStorage(storage, storageKeys.colorMode, normalized);
      var previous = state.resolvedColorMode;
      var resolved = applyDocumentAttributes();
      if (previous !== resolved) {
        if (!callColorModeHook(resolved)) { scheduleDefaultThemeFallback(); }
      }
      emitState();
      return getState();
    }

    function cycleColorMode() {
      var index = COLOR_MODE_ORDER.indexOf(state.colorMode);
      var next = COLOR_MODE_ORDER[(index + 1) % COLOR_MODE_ORDER.length];
      return setColorMode(next);
    }

    function getColorMode() { return state.colorMode; }
    function getResolvedColorMode() { return state.resolvedColorMode; }
    function getThemeId() { return state.themeId; }
    function getTheme() {
      var theme = findTheme(state.themeId);
      return theme ? deepFreeze(cloneValue(theme)) : null;
    }
    function getThemes() { return deepFreeze(cloneValue(state.themes)); }

    async function destroy() {
      destroyed = true;
      applySeq += 1;
      await unmountCurrentTemplate();
      removeCssLink();
      detachMediaListener();
      subscribers = [];
      initialized = false;
      state.mounted = false;
      state.templateLoaded = false;
      state.loading = false;
      emitState();
      return getState();
    }

    return {
      init: init,
      setTheme: setTheme,
      applyTheme: applyTheme,
      refreshThemes: refreshThemes,
      setColorMode: setColorMode,
      cycleColorMode: cycleColorMode,
      getColorMode: getColorMode,
      getResolvedColorMode: getResolvedColorMode,
      getThemeId: getThemeId,
      getTheme: getTheme,
      getThemes: getThemes,
      getState: getState,
      snapshot: getState,
      subscribe: subscribe,
      registerTemplate: registerTemplate,
      destroy: destroy,
      STORAGE_KEYS: STORAGE_KEYS
    };
  }

  templateRegistry();
  if (typeof root.registerMaesGateThemeTemplate !== "function") {
    root.registerMaesGateThemeTemplate = registerTemplate;
  }
  var defaultManager = createThemeManager();
  defaultManager.create = createThemeManager;
  if (typeof window !== "undefined") {
    window.MaesGateThemeManager = defaultManager;
    if (typeof window.MaesGateThemes === "undefined") { window.MaesGateThemes = defaultManager; }
  } else {
    root.MaesGateThemeManager = defaultManager;
    if (typeof root.MaesGateThemes === "undefined") { root.MaesGateThemes = defaultManager; }
  }
})();
