# MaesGate 主题与模板规范（THEME_SPEC v1）

> 状态：MaesGate 2.0 定稿（对应任务 G261230-001-T01）
> 适用范围：`core/web` 前端主题资源、`core/internal/server` 主题发现与静态服务、主题作者与 Level 2 模板开发者。

## 1. 目标与设计原则

MaesGate 采用「零重型构建链 + 两级可扩展主题」方案：

1. **零前端构建依赖**：主题资源全部由 Go `//go:embed` 打包进单二进制，不引入 npm、webpack、vite 等构建步骤。
2. **两级主题模型**：
   - **Level 1（纯 CSS 皮肤）**：`theme.json` + `tokens.css`，通过语义 CSS 变量完成换肤，必须同时支持亮/暗模式。
   - **Level 2（完整模板）**：在 Level 1 基础上提供 `template.js`，实现 `mount` / `onColorModeChange` / `unmount` 生命周期，可接管页面主内容布局。
3. **双源热插拔**：内置主题位于 `core/web/themes/<id>/`；外部主题位于 `$MAESGATE_HOME/themes/<id>/`（默认 `~/.maesgate/themes/<id>/`）。服务端每次请求实时扫描，不缓存，新增、修改、删除主题无需重启。
4. **零外部依赖**：主题不得引用任何外部网络资源（字体、CDN、图片等）；内嵌资源与页面脚本不得包含 `console.*` 调用。
5. **兼容优先**：不改变既有 `/api/v1/*` 业务契约、鉴权门禁（管理员首次设密/登录/CSRF）与 Helper 路由。

## 2. 目录结构与主题发现

```text
core/web/themes/                 # 内置主题（Go embed，随二进制发布）
  <id>/
    theme.json                   # 必需：主题 manifest
    tokens.css                   # 必需：entry_css 指向的语义 Token 样式
    template.js                  # 可选：Level 2 模板入口（entry_js）
    assets/...                   # 可选：主题自有静态资源

~/.maesgate/themes/              # 外部主题（$MAESGATE_HOME/themes/，热插拔）
  <id>/
    theme.json
    tokens.css
    template.js
```

内置官方主题（均支持 `light` / `dark` / `system`）：

| 主题 id | 风格定位 | Level |
| --- | --- | --- |
| `maesgate-studio` | 默认精密工坊风 | 1 |
| `maesgate-paper` | 极简纸感高对比效率风 | 1 |
| `maesgate-terminal` | 等宽字体高密度极客控制台风（Solarized 亮色 / 冷峻暗色） | 2 |

### 2.1 主题 id 规则

- 必须与主题目录名完全一致；
- 1–64 个字符，首字符必须是 ASCII 字母或数字，其余允许字母、数字、`.`、`_`、`-`；
- 禁止包含 `..`、`/`、``、NUL 或空白字符。

### 2.2 发现与覆盖规则

- **内置主题**：扫描 `core/web/themes/<id>/theme.json`（embed.FS）。
- **外部主题**：扫描 `$MAESGATE_HOME/themes/<id>/theme.json`（真实目录，不跟随主题根目录本身的符号链接）。
- **同名覆盖**：外部合法 manifest 覆盖同 id 内置 manifest（`source` 变为 `external`）。
- **容错**：单个主题 manifest 畸形、缺字段、缺少 `theme.json` 或不是普通文件时，仅跳过该主题，不影响其他主题，也不得返回 500。
- **排序**：`GET /api/v1/themes` 结果按 `id` 字典序升序稳定输出。

## 3. theme.json manifest 规范

### 3.1 字段定义

| 字段 | 类型 | 必需 | 说明 |
| --- | --- | --- | --- |
| `id` | string | 是 | 主题唯一标识，必须等于目录名，满足 §2.1 规则 |
| `name` | string | 是 | 人类可读主题名（非空） |
| `description` | string | 否 | 主题简介；缺省为空字符串 |
| `level` | int | 是 | `1`（纯 CSS 皮肤）或 `2`（完整模板） |
| `supports_modes` | string[] | 是 | 非空子集，取值 `light`、`dark`、`system`；重复项去重，返回时固定按 `light`、`dark`、`system` 顺序 |
| `entry_css` | string | 是 | 入口 CSS 相对路径（如 `tokens.css`），必须满足安全相对路径规则 |
| `entry_js` | string | Level 2 必需 | 入口模板 JS 相对路径（如 `template.js`）；Level 1 可省略或为空字符串 |

未知字段被忽略，以保证向前兼容。

### 3.2 最小示例

```json
{
  "id": "maesgate-studio",
  "name": "MaesGate Studio",
  "description": "Precision workbench theme",
  "level": 1,
  "supports_modes": ["light", "dark", "system"],
  "entry_css": "tokens.css",
  "entry_js": ""
}
```

### 3.3 安全相对路径规则

`entry_css`、`entry_js` 以及 `/themes/{id}/{path...}` 中的路径必须：

- 非空且长度不超过 512；
- 不是绝对路径（不得以 `/` 开头或带盘符）；
- 不包含 `..`、`.` 路径段、空路径段、反斜杠 ``、NUL；
- 满足 `path.Clean(rel) == rel` 且 `fs.ValidPath(rel)`；
- 最终读取的必须是普通文件（目录、设备文件、悬空/越界符号链接均视为不存在或拒绝）。

## 4. 服务端 API 与安全规则

### 4.1 `GET /api/v1/themes`

- 公开只读（与 `/app.css`、`/app.js`、`/modules/*` 同级，免鉴权），供登录页与首帧换肤使用；
- 响应 `Content-Type: application/json; charset=utf-8`，`Cache-Control: no-store`；
- 响应体：

```json
{
  "ok": true,
  "themes": [
    {
      "id": "maesgate-studio",
      "name": "MaesGate Studio",
      "description": "...",
      "level": 1,
      "supports_modes": ["light", "dark", "system"],
      "source": "builtin",
      "entry_css": "tokens.css",
      "entry_js": ""
    }
  ]
}
```

- `source` 取值 `builtin` 或 `external`；
- `themes` 始终是数组（没有可用主题时为空数组 `[]`）；字段始终存在，`entry_js` 在 Level 1 下为空字符串。

### 4.2 `GET /themes/{id}/{path...}`

- 公开只读静态资源接口，`{path...}` 为相对主题目录的资源路径；
- **外部优先**：先尝试 `$MAESGATE_HOME/themes/<id>/<path...>`；该文件不存在（或不是普通文件）时回退内置 `core/web/themes/<id>/<path...>`；
- **同名覆盖**：外部同名主题的 manifest 覆盖内置 manifest；静态文件按文件级优先读取，外部缺失的文件回退内置；
- **热插拔**：不缓存目录与文件内容，每次请求实时读取；响应统一 `Cache-Control: no-store`；
- **安全拦截**：任何 `..`、绝对路径、反斜杠、NUL、非法 id、目录目标、以及解析后逃逸出主题目录的符号链接一律返回 `404`；
- 错误统一为既有错误信封：

```json
{ "ok": false, "error": { "code": "not_found", "message": "theme asset not found" } }
```

- 成功时按扩展名返回稳定 `Content-Type`：

| 扩展名 | Content-Type |
| --- | --- |
| `.css` | `text/css; charset=utf-8` |
| `.js` / `.mjs` | `text/javascript; charset=utf-8` |
| `.json` | `application/json; charset=utf-8` |
| `.html` / `.htm` | `text/html; charset=utf-8` |
| `.svg` | `image/svg+xml` |
| `.png` | `image/png` |
| `.jpg` / `.jpeg` | `image/jpeg` |
| `.gif` | `image/gif` |
| `.webp` | `image/webp` |
| `.ico` | `image/x-icon` |
| `.woff` / `.woff2` / `.ttf` / `.otf` | 对应字体 MIME |
| `.txt` / `.md` | `text/plain; charset=utf-8` |
| 其他 | `application/octet-stream` |

### 4.3 符号链接与路径穿越策略

- 外部主题根目录 `$MAESGATE_HOME/themes` 必须是真实目录；若本身是符号链接，则视为不存在外部主题根；
- 扫描发现时跳过符号链接主题目录与符号链接 `theme.json`；
- 提供静态文件时：主题目录先 `Lstat` 拒绝符号链接，再 `EvalSymlinks` 解析；最终文件的真实路径必须位于解析后的主题目录内部，否则返回 404；
- 中间路径段若为指向主题目录之外的符号链接，解析后同样因越界被拒绝；
- 解析后必须仍是普通文件，目录返回 404。

## 5. Level 1：语义 CSS Token 设计规范

### 5.1 DOM 属性与选择器

主题管理器在 `<html>` 上维护：

- `data-theme="<id>"`：当前主题 id；
- `data-color-mode="light" | "dark"`：解析后的实际颜色模式（即使偏好为 `system`，也解析为 `light` 或 `dark` 后写入）。

`tokens.css` 通过以下选择器定义变量：

```css
:root { /* 主题基础变量或亮色默认值 */ }
[data-color-mode="light"] { /* 亮色覆盖 */ }
[data-color-mode="dark"] { /* 暗色覆盖 */ }
[data-theme="<id>"] { /* 可选的品牌级补充覆盖 */ }
```

### 5.2 必需语义 Token

所有 Level 1 及 Level 2 主题必须定义以下 `--mg-*` 变量（亮/暗两套都要可解析）：

**背景与表面**
- `--mg-bg`：页面主背景
- `--mg-bg-subtle`：次级背景（侧栏/工具条）
- `--mg-surface`：卡片/面板表面
- `--mg-surface-elevated`：浮层/弹窗/下拉表面

**边框**
- `--mg-border`：常规边框
- `--mg-border-subtle`：弱分割线

**文字**
- `--mg-text`：主文字
- `--mg-text-secondary`：次级文字
- `--mg-text-muted`：弱化/占位文字

**强调与状态**
- `--mg-accent`：主强调色
- `--mg-accent-soft`：强调色柔和背景
- `--mg-ok` / `--mg-ok-soft`：成功色与其柔和背景
- `--mg-warn` / `--mg-warn-soft`：警告色与其柔和背景
- `--mg-danger` / `--mg-danger-soft`：危险色与其柔和背景

**几何、阴影与字体**
- `--mg-radius-sm` / `--mg-radius-md` / `--mg-radius-lg`
- `--mg-shadow-sm` / `--mg-shadow-md`
- `--mg-font-sans` / `--mg-font-mono`

### 5.3 推荐扩展 Token

主题可按需补充以下语义变量，应用样式优先使用它们：

- `--mg-surface-hover`、`--mg-border-strong`、`--mg-text-inverse`、`--mg-on-accent`、`--mg-accent-hover`、`--mg-focus-ring`
- `--mg-info`、`--mg-info-soft`
- `--mg-radius-full`、`--mg-shadow-lg`
- `--mg-font-size-sm` / `--mg-font-size-base` / `--mg-font-size-lg`、`--mg-line-height`
- `--mg-space-1` … `--mg-space-6`、`--mg-nav-width`、`--mg-toolbar-height`
- `--mg-z-header`、`--mg-z-modal`、`--mg-z-toast`、`--mg-transition-fast`、`--mg-transition-normal`

### 5.4 约束

- `app.css` 及模板不得硬编码主题色值，应只引用 `--mg-*` 变量；
- 亮/暗模式都需保证文本与背景的对比度可读；
- 尊重 `prefers-reduced-motion`，避免强制动画；
- 主题 CSS 不得包含外部网络地址。

## 6. Level 2：template.js 生命周期契约

### 6.1 模块形式

`entry_js` 指向的文件必须是 ES Module，导出以下三个函数：

```js
export function mount(container, core) {
  // 在 container 内挂载模板；可使用 core 读取状态与调用业务动作。
  // 可返回 Promise。
}

export function onColorModeChange(resolvedMode) {
  // resolvedMode 为 "light" 或 "dark"；挂载后立刻调用一次，之后每次有效切换调用。
}

export function unmount() {
  // 清理监听器、定时器、动画与 DOM；可返回 Promise。
}
```

- `mount(container, core)`：模板管理器先加载 tokens.css、应用 `data-theme`/`data-color-mode`，再调用 `mount`；`container` 由管理器传入，模板可在此节点内渲染布局；
- `onColorModeChange(mode)`：必须在 `mount` 之后首次调用，之后每次解析后颜色模式变化调用；
- `unmount()`：切换主题、回退默认主题或卸载页面时调用；必须在内部完成所有资源清理；管理器按 `unmount → 移除旧 CSS → 加载新 CSS → mount → onColorModeChange` 顺序切换；
- `mount` / `unmount` 返回 Promise 时管理器必须等待完成；
- 任一模板生命周期抛错时，管理器必须捕获并回退到默认主题或内置静态布局，不能阻塞登录门禁与任务列表渲染。

### 6.2 模板约束

- 不得删除或覆盖核心基础设施节点（登录门禁、全局弹窗/提示、脚本入口）；
- 不得发起跨域请求或引用外部资源；
- 不得使用 `console.log/warn/error`（内嵌代码单测会拒绝 `console.*`）；
- 不得使用 `eval` / `new Function` 执行不可信数据；
- 渲染 API/状态数据时必须转义或使用安全 DOM API，禁止直接把不可信字符串拼接进 `innerHTML`。

## 7. MaesGateCore SDK 契约（window.MaesGateCore）

主题通过 `mount` 的第二个参数 `core` 访问同一份 SDK 实例。SDK 至少暴露以下稳定能力：

### 7.1 网络与鉴权

- `core.api(path, options)`：封装同源 `fetch`，自动携带 Cookie 与 JSON 解析，写请求自动注入 `X-CSRF-Token`；401 自动触发登录门禁并返回可识别的错误对象；HTTP 非 2xx 按后端错误信封抛出。
- `core.auth.status()` / `core.auth.setup(password)` / `core.auth.login(password)` / `core.auth.logout()`：登录门禁状态机，更新只读 state。

### 7.2 状态订阅

- `core.getState()`：返回只读 state 快照，覆盖 `auth`、`groups`（状态含 `staged` / `running` / `pending_merge` / `done` / `abandoned`）、`tasks`、`executors`、`nodes`、`helperRuns`、`groupDetails`、`groupMetrics`（按任务组维度的度量，不含全局汇总报表）与加载/错误状态；
- `core.subscribe(listener)`：状态变化时通知监听器，返回取消订阅函数；模板在 `unmount` 时必须调用返回的函数取消订阅。

### 7.3 事件流

- SDK 内部订阅 `/api/v1/events/ui`（SSE），断线按退避策略自动重连，事件到达后更新 state 并通知 `subscribe` 监听器；
- 模板不直接维护 SSE 连接。

### 7.4 业务动作

SDK 提供以下 Promise 风格动作（具体参数与后端 `/api/v1/*` 契约一致；成功后更新 state）：

- `loadBoard()`、`loadGroupDetail(groupId)`、`loadGroupMetrics(groupId)`、`loadGroupBundle(groupId)`、`loadTaskDetail(taskId)`、`loadExecutors()`、`loadNodes()`、`loadHelperRuns()`
- `approvePlan(taskId)`、`rejectPlan(taskId, reason)`、`dispatch(groupId, taskId?)`、`approveDelivery(taskId)`、`requestRework(taskId, reason)`、`intervene(taskId, action, options)`、`mergeGroup(groupId, options?)`、`approveNode(nodeId)`

### 7.5 主题与颜色模式辅助

- `core.getTheme()`：当前主题摘要（字段与 `/api/v1/themes` 条目一致）；
- `core.setTheme(themeId)`：切换主题，触发卸载旧模板、加载新主题资源与挂载；
- `core.getColorMode()`：当前解析后的 `light` 或 `dark`；
- `core.setColorMode(mode)`：接受 `light|dark|system`，持久化并应用，随后触发 `onColorModeChange`。

## 8. 颜色模式、持久化与默认值

### 8.1 localStorage 约定

| key | 取值 | 说明 |
| --- | --- | --- |
| `mg-theme` | 主题 id | 当前主题；缺失或无效时回退 `maesgate-studio`，再无则取发现列表第一个 |
| `mg-color-mode` | `light` / `dark` / `system` | 默认 `system` |

### 8.2 解析规则

1. 请求模式为 `light` 或 `dark` 时直接采用；
2. 为 `system` 时，用 `window.matchMedia("(prefers-color-scheme: dark)")` 解析为 `light` 或 `dark`，并监听其变化；
3. 若当前主题的 `supports_modes` 不支持请求模式：`system` 允许在主题同时支持 `light` 与 `dark` 时解析；否则按 `light → dark → 列表首个支持项` 的顺序回退；
4. 最终把解析结果写入 `<html data-color-mode>`，并调用当前模板的 `onColorModeChange(resolvedMode)`。

### 8.3 首帧防闪烁

首页 `<head>` 内联极简脚本应在首帧渲染前读取 `mg-theme` / `mg-color-mode` 并写入 `data-theme` 与 `data-color-mode`；随后由 SDK/主题管理器接管并与服务端主题发现结果对账。

## 9. 失败降级与兼容性

- 主题发现失败或返回空列表：使用内置默认视觉样式，不阻塞页面；
- 主题 CSS 404/加载失败：回退默认主题；
- `template.js` 加载失败或生命周期异常：回退默认主题/静态布局并保留登录门禁；
- 不得因主题错误修改或绕过鉴权、DAG、Helper 或任何既有 `/api/v1/*` 行为；
- 新增路由均为只读 GET；主题资源接口与静态资源一样免鉴权，但不得返回主题目录之外的任何文件。

## 10. 最小外部主题示例

在 `~/.maesgate/themes/rose-pine/`（或 `$MAESGATE_HOME/themes/rose-pine/`）放置：

```json
// theme.json
{
  "id": "rose-pine",
  "name": "Rose Pine",
  "description": "External Level 1 theme example",
  "level": 1,
  "supports_modes": ["light", "dark", "system"],
  "entry_css": "tokens.css",
  "entry_js": ""
}
```

```css
/* tokens.css */
:root {
  --mg-radius-sm: 6px;
  --mg-radius-md: 10px;
  --mg-radius-lg: 14px;
  --mg-shadow-sm: 0 1px 2px rgba(0, 0, 0, .08);
  --mg-shadow-md: 0 6px 20px rgba(0, 0, 0, .12);
  --mg-font-sans: system-ui, sans-serif;
  --mg-font-mono: ui-monospace, monospace;
}
[data-color-mode="light"] {
  --mg-bg: #faf4ed;
  --mg-bg-subtle: #f2e9e1;
  --mg-surface: #fffaf3;
  --mg-surface-elevated: #ffffff;
  --mg-border: #dfdad9;
  --mg-border-subtle: #ebe5e3;
  --mg-text: #575279;
  --mg-text-secondary: #6e6a86;
  --mg-text-muted: #9893a5;
  --mg-accent: #907aa9;
  --mg-accent-soft: #f4eef8;
  --mg-ok: #56949f;
  --mg-ok-soft: #e9f3f4;
  --mg-warn: #ea9d34;
  --mg-warn-soft: #fdf3e3;
  --mg-danger: #b4637a;
  --mg-danger-soft: #f9e9ee;
}
[data-color-mode="dark"] {
  --mg-bg: #191724;
  --mg-bg-subtle: #1f1d2e;
  --mg-surface: #26233a;
  --mg-surface-elevated: #2e2a44;
  --mg-border: #403d52;
  --mg-border-subtle: #302d41;
  --mg-text: #e0def4;
  --mg-text-secondary: #c4c0d9;
  --mg-text-muted: #908caa;
  --mg-accent: #c4a7e7;
  --mg-accent-soft: #312a45;
  --mg-ok: #9ccfd8;
  --mg-ok-soft: #23343a;
  --mg-warn: #f6c177;
  --mg-warn-soft: #3d3124;
  --mg-danger: #eb6f92;
  --mg-danger-soft: #3c2530;
}
```

保存后无需重启，`GET /api/v1/themes` 即可发现 `rose-pine`（`source: external`），并通过 `/themes/rose-pine/tokens.css` 加载。

Level 2 模板示例见 `template.js` 生命周期契约（§6）；其 `theme.json` 需同时设置 `"level": 2` 与 `"entry_js": "template.js"`。

### 10.1 Level 2 外部模板主题：完整最小可运行示例

以下脚本在 `$MAESGATE_HOME/themes/rose-pine/`（缺省 `~/.maesgate/themes/rose-pine/`）落盘一套可直接运行的 Level 2 外部主题，保存后无需重启服务：

```bash
THEME_DIR="${MAESGATE_HOME:-$HOME/.maesgate}/themes/rose-pine"
mkdir -p "$THEME_DIR"

cat > "$THEME_DIR/theme.json" <<'JSON'
{
  "id": "rose-pine",
  "name": "Rose Pine Layer2",
  "description": "External Level 2 template theme example",
  "level": 2,
  "supports_modes": ["light", "dark", "system"],
  "entry_css": "tokens.css",
  "entry_js": "template.js"
}
JSON

cat > "$THEME_DIR/tokens.css" <<'CSS'
:root {
  --mg-radius-sm: 6px;
  --mg-radius-md: 10px;
  --mg-radius-lg: 14px;
  --mg-shadow-sm: 0 1px 2px rgba(0, 0, 0, .08);
  --mg-shadow-md: 0 6px 20px rgba(0, 0, 0, .12);
  --mg-font-sans: system-ui, sans-serif;
  --mg-font-mono: ui-monospace, monospace;
}
[data-color-mode="light"] {
  --mg-bg: #faf4ed;
  --mg-bg-subtle: #f2e9e1;
  --mg-surface: #fffaf3;
  --mg-surface-elevated: #ffffff;
  --mg-border: #dfdad9;
  --mg-border-subtle: #ebe5e3;
  --mg-text: #575279;
  --mg-text-secondary: #6e6a86;
  --mg-text-muted: #9893a5;
  --mg-accent: #907aa9;
  --mg-accent-soft: #f4eef8;
  --mg-ok: #56949f;
  --mg-ok-soft: #e9f3f4;
  --mg-warn: #ea9d34;
  --mg-warn-soft: #fdf3e3;
  --mg-danger: #b4637a;
  --mg-danger-soft: #f9e9ee;
}
[data-color-mode="dark"] {
  --mg-bg: #191724;
  --mg-bg-subtle: #1f1d2e;
  --mg-surface: #26233a;
  --mg-surface-elevated: #2e2a44;
  --mg-border: #403d52;
  --mg-border-subtle: #302d41;
  --mg-text: #e0def4;
  --mg-text-secondary: #c4c0d9;
  --mg-text-muted: #908caa;
  --mg-accent: #c4a7e7;
  --mg-accent-soft: #312a45;
  --mg-ok: #9ccfd8;
  --mg-ok-soft: #23343a;
  --mg-warn: #f6c177;
  --mg-warn-soft: #3d3124;
  --mg-danger: #eb6f92;
  --mg-danger-soft: #3c2530;
}
CSS

cat > "$THEME_DIR/template.js" <<'JS'
var unsubscribe = null;
var mountedContainer = null;

export function mount(container, core) {
  mountedContainer = container || null;
  if (container && container.setAttribute) {
    container.setAttribute("data-rose-pine", "mounted");
  }
  if (core && typeof core.subscribe === "function") {
    unsubscribe = core.subscribe(function () { /* 按需响应状态变化 */ });
  }
}

export function onColorModeChange(mode) {
  var html = typeof document !== "undefined" ? document.documentElement : null;
  if (html && html.setAttribute) {
    html.setAttribute("data-rose-pine-mode", mode === "light" ? "light" : "dark");
  }
}

export function unmount() {
  if (typeof unsubscribe === "function") { unsubscribe(); unsubscribe = null; }
  if (mountedContainer && mountedContainer.removeAttribute) {
    mountedContainer.removeAttribute("data-rose-pine");
  }
  mountedContainer = null;
  var html = typeof document !== "undefined" ? document.documentElement : null;
  if (html && html.removeAttribute) {
    html.removeAttribute("data-rose-pine-mode");
  }
}
JS
```

验证发现与加载（默认监听 `127.0.0.1:7420`）：

```bash
curl -sS http://127.0.0.1:7420/api/v1/themes
curl -sSI http://127.0.0.1:7420/themes/rose-pine/tokens.css
curl -sSI http://127.0.0.1:7420/themes/rose-pine/template.js
```

预期 `GET /api/v1/themes` 返回的 `rose-pine` 条目满足 `source: "external"`、`level: 2`、`entry_js: "template.js"`，两个静态资源均返回 `200` 且 `Cache-Control: no-store`。

## 11. 验收与测试命令

```bash
cd core && go test -race -count=1 ./...
```

测试至少覆盖：三套官方内置主题（`maesgate-studio` / `maesgate-paper` / `maesgate-terminal`）扫描与静态资源加载、外部目录覆盖与热加载、文件级回退内置、畸形 manifest 容错、路径穿越/绝对路径/反斜杠拦截、文件与主题目录符号链接逃逸拦截、Content-Type 映射、Level 2 模板生命周期契约、嵌入资源离线红线与现有页面测试。
