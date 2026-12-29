/* MaesGate Terminal — Level 2 模板入口（docs/THEME_SPEC.md 第 6 节）
 * 导出 mount(container, core) / onColorModeChange(mode) / unmount()。
 * 采用非破坏式增强：只在根节点与容器上维护终端皮肤标记属性，不接管、不覆盖核心业务 DOM，
 * 确保登录门禁、任务总览、SSE 与既有事件绑定保持不变，并可在 unmount 时完整清理。 */

var ROOT_ATTR = "data-terminal-skin";
var MODE_ATTR = "data-terminal-mode";
var CONTAINER_CLASS = "mg-terminal-skin";
var mountedContainer = null;

function resolveDocument(container) {
  if (container && container.ownerDocument) { return container.ownerDocument; }
  if (typeof document !== "undefined") { return document; }
  return null;
}

function normalizeMode(mode) {
  return mode === "light" ? "light" : "dark";
}

function applyMode(mode) {
  var doc = resolveDocument(mountedContainer);
  var html = doc && doc.documentElement;
  if (html && typeof html.setAttribute === "function") {
    html.setAttribute(MODE_ATTR, normalizeMode(mode));
  }
}

export function mount(container, core) {
  var doc = resolveDocument(container);
  var html = doc && doc.documentElement;
  mountedContainer = container || null;
  if (html && typeof html.setAttribute === "function") {
    html.setAttribute(ROOT_ATTR, "active");
  }
  if (container && container.classList) {
    container.classList.add(CONTAINER_CLASS);
  }
  var initialMode = "dark";
  if (html && typeof html.getAttribute === "function") {
    var attr = html.getAttribute("data-color-mode");
    if (attr === "light" || attr === "dark") { initialMode = attr; }
  }
  if (initialMode === "dark" && core && typeof core.getColorMode === "function") {
    try { initialMode = normalizeMode(core.getColorMode()); } catch (err) { initialMode = "dark"; }
  }
  applyMode(initialMode);
}

export function onColorModeChange(mode) {
  applyMode(mode);
}

export function unmount() {
  var doc = resolveDocument(mountedContainer);
  var html = doc && doc.documentElement;
  if (html && typeof html.removeAttribute === "function") {
    html.removeAttribute(ROOT_ATTR);
    html.removeAttribute(MODE_ATTR);
  }
  if (mountedContainer && mountedContainer.classList) {
    mountedContainer.classList.remove(CONTAINER_CLASS);
  }
  mountedContainer = null;
}
