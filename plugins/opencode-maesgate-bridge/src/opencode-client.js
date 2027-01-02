/**
 * OpenCode v2 HTTP + SSE client with optional managed `opencode serve` lifecycle.
 *
 * Verified against OpenCode v2.6.7 OpenAPI (/openapi.json):
 *   - Auth: HTTP Basic (`opencode:<password>`) via OPENCODE_SERVER_PASSWORD
 *   - Sessions: POST /api/session, POST /api/session/{id}/prompt,
 *               POST /api/session/{id}/interrupt, PATCH /api/session/{id}
 *   - Permissions: POST /api/session/{id}/permission/{requestID}/reply
 *   - Models: GET /api/model?types=chat, GET /api/model/default
 *   - Events: GET /api/event (SSE JSON frames: { type, data })
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import { randomBytes } from 'node:crypto';
import { spawn } from 'node:child_process';
import net from 'node:net';

const DEFAULT_OPENCODE_BIN = 'opencode';
const DEFAULT_REQUEST_TIMEOUT_MS = 30_000;
const DEFAULT_STARTUP_TIMEOUT_MS = 15_000;
const DEFAULT_SSE_RECONNECT_MS = 1_000;
const MAX_SSE_RECONNECT_MS = 5_000;

/**
 * Resolve cross-platform spawn arguments for `opencode`.
 */
export function resolveOpenCodeSpawn(bin = DEFAULT_OPENCODE_BIN, args = [], platform = process.platform) {
  const command = readString(bin) ?? DEFAULT_OPENCODE_BIN;
  const list = Array.isArray(args) ? args.filter((item) => typeof item === 'string') : [];
  if (platform === 'win32' && /\.(cmd|bat)$/i.test(command)) {
    return { command, args: list, shell: true };
  }
  return { command, args: list, shell: false };
}

function allocateLoopbackPort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      const port = typeof addr === 'object' && addr ? addr.port : 0;
      srv.close((err) => {
        if (err) reject(err);
        else resolve(port);
      });
    });
  });
}

/**
 * Create an OpenCode v2 API & SSE client.
 *
 * When `serverUrl` is provided, connects to that existing OpenCode server.
 * Otherwise lazily spawns a private `opencode serve --hostname 127.0.0.1 --port <ephemeral>`
 * subprocess with a per-process random Basic-auth password.
 */
export function createOpenCodeClient(options = {}) {
  const cfg = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
  const externalUrl = normalizeBaseUrl(cfg.serverUrl ?? cfg.opencodeUrl);
  const opencodeBin = readString(cfg.opencodeBin) ?? DEFAULT_OPENCODE_BIN;
  const env = cfg.env && typeof cfg.env === 'object' ? cfg.env : process.env;
  const requestTimeoutMs = positiveInteger(cfg.requestTimeoutMs, DEFAULT_REQUEST_TIMEOUT_MS);
  const startupTimeoutMs = positiveInteger(cfg.startupTimeoutMs, DEFAULT_STARTUP_TIMEOUT_MS);
  const sseReconnectMs = positiveInteger(cfg.sseReconnectMs, DEFAULT_SSE_RECONNECT_MS);
  const log = createLogger(cfg.logger);

  let baseUrl = externalUrl || '';
  let password = readString(cfg.password ?? cfg.opencodePassword ?? env?.OPENCODE_SERVER_PASSWORD) || '';
  let child = null;
  let readyPromise = null;
  let closed = false;
  let closePromise = null;
  const lifetime = new AbortController();
  const eventListeners = new Set();
  let sseRunning = false;
  let sseTask = null;

  function authHeader() {
    if (!password) return undefined;
    return 'Basic ' + Buffer.from(`opencode:${password}`, 'utf8').toString('base64');
  }

  function buildHeaders(extra = {}) {
    const headers = { accept: 'application/json', ...extra };
    const auth = authHeader();
    if (auth) headers.authorization = auth;
    return headers;
  }

  async function probeServer(url) {
    const ctrl = new AbortController();
    const timer = setTimeout(() => ctrl.abort(), 1500);
    try {
      const res = await fetch(`${url}/api/config`, {
        method: 'GET',
        headers: buildHeaders(),
        signal: ctrl.signal,
      });
      if (!res.ok) return false;
      const ct = String(res.headers.get('content-type') || '');
      return ct.includes('application/json');
    } catch {
      return false;
    } finally {
      clearTimeout(timer);
    }
  }

  async function spawnManagedServer() {
    const port = await allocateLoopbackPort();
    if (!password) {
      password = randomBytes(24).toString('base64url');
    }
    const targetUrl = `http://127.0.0.1:${port}`;
    const target = resolveOpenCodeSpawn(opencodeBin, ['serve', '--hostname', '127.0.0.1', '--port', String(port)]);
    const childEnv = {
      ...env,
      OPENCODE_SERVER_PASSWORD: password,
      MAESGATE_OPENCODE_MANAGED_CHILD: '1',
    };
    const proc = spawn(target.command, target.args, {
      stdio: ['ignore', 'pipe', 'pipe'],
      windowsHide: true,
      shell: target.shell,
      env: childEnv,
    });
    child = proc;

    let stderrTail = '';
    proc.stderr?.on('data', (chunk) => {
      stderrTail = (stderrTail + chunk.toString('utf8')).slice(-2000);
    });
    proc.stdout?.on('data', () => {
      // Drain stdout so the child never blocks on a full pipe buffer.
    });

    let exitedEarly = false;
    let exitInfo = '';
    const onExit = (code, signal) => {
      exitedEarly = true;
      exitInfo = `code=${code ?? 'null'} signal=${signal ?? 'null'}`;
      if (child === proc) {
        child = null;
        baseUrl = '';
        readyPromise = null;
      }
      if (!closed) {
        log.warn(`[opencode-maesgate-bridge] managed opencode server exited (${exitInfo})`);
      }
    };
    proc.once('exit', onExit);

    let spawnErr = null;
    proc.once('error', (err) => {
      spawnErr = err;
      exitedEarly = true;
      if (child === proc) {
        child = null;
        baseUrl = '';
        readyPromise = null;
      }
    });

    const deadline = Date.now() + startupTimeoutMs;
    while (Date.now() < deadline) {
      if (closed) {
        terminateChild(proc);
        throw createClosedError();
      }
      if (spawnErr) {
        throw new Error(`failed to spawn ${opencodeBin}: ${describeError(spawnErr)}`);
      }
      if (exitedEarly) {
        throw new Error(`opencode serve exited during startup (${exitInfo})${stderrTail ? `: ${stderrTail.trim()}` : ''}`);
      }
      if (await probeServer(targetUrl)) {
        baseUrl = targetUrl;
        return baseUrl;
      }
      await sleep(120, lifetime.signal);
    }
    terminateChild(proc);
    throw new Error(`opencode serve did not become ready within ${startupTimeoutMs}ms`);
  }

  async function ensureReady() {
    if (closed) throw createClosedError();
    if (externalUrl) {
      if (!readyPromise) {
        readyPromise = (async () => {
          const ok = await probeServer(externalUrl);
          if (!ok) {
            readyPromise = null;
            throw new Error(`opencode server unreachable at ${externalUrl}`);
          }
          baseUrl = externalUrl;
          ensureEventLoop();
          return baseUrl;
        })();
      }
      return readyPromise;
    }
    if (baseUrl && child && !child.killed && child.exitCode === null) {
      ensureEventLoop();
      return baseUrl;
    }
    if (!readyPromise) {
      readyPromise = spawnManagedServer().then((url) => {
        ensureEventLoop();
        return url;
      }).catch((err) => {
        readyPromise = null;
        throw err;
      });
    }
    return readyPromise;
  }

  async function request(method, apiPath, body, opts = {}) {
    const url = await ensureReady();
    const timeoutMs = positiveInteger(opts.timeoutMs, requestTimeoutMs);
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(new Error('opencode request timeout')), timeoutMs);
    const onLifetimeAbort = () => controller.abort(new Error('opencode client closed'));
    const onCallerAbort = () => controller.abort(opts.signal?.reason || new Error('request aborted'));
    lifetime.signal.addEventListener('abort', onLifetimeAbort, { once: true });
    if (opts.signal) {
      if (opts.signal.aborted) {
        clearTimeout(timer);
        lifetime.signal.removeEventListener('abort', onLifetimeAbort);
        throw new Error('request aborted');
      }
      opts.signal.addEventListener('abort', onCallerAbort, { once: true });
    }
    try {
      const headers = buildHeaders(body === undefined ? {} : { 'content-type': 'application/json' });
      const res = await fetch(`${url}${apiPath}`, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: controller.signal,
      });
      const text = await res.text();
      let parsed = null;
      if (text && text.trim()) {
        try {
          parsed = JSON.parse(text);
        } catch {
          parsed = null;
        }
      }
      if (!res.ok) {
        const msg = readString(parsed?.error?.message ?? parsed?.message ?? parsed?.error)
          || text.trim().slice(0, 300)
          || `HTTP ${res.status}`;
        const err = new Error(`opencode ${method} ${apiPath} failed (${res.status}): ${msg}`);
        err.status = res.status;
        err.body = parsed;
        throw err;
      }
      return parsed;
    } finally {
      clearTimeout(timer);
      lifetime.signal.removeEventListener('abort', onLifetimeAbort);
      if (opts.signal) opts.signal.removeEventListener('abort', onCallerAbort);
    }
  }

  function dispatchEvent(event) {
    if (!event || typeof event !== 'object') return;
    for (const listener of Array.from(eventListeners)) {
      try {
        listener(event);
      } catch (err) {
        log.debug(`[opencode-maesgate-bridge] event listener failed (${describeError(err)})`);
      }
    }
  }

  function parseAndDispatchFrame(rawFrame) {
    const dataLines = [];
    for (const rawLine of rawFrame.split('\n')) {
      const line = rawLine.trimEnd();
      if (!line || line.startsWith(':')) continue;
      if (line.startsWith('data:')) {
        dataLines.push(line.slice(5).trimStart());
      }
    }
    if (!dataLines.length) return;
    const text = dataLines.join('\n').trim();
    if (!text || text === '[DONE]') return;
    try {
      const parsed = JSON.parse(text);
      dispatchEvent(parsed);
    } catch {
      log.debug('[opencode-maesgate-bridge] ignored malformed SSE JSON frame');
    }
  }

  async function subscribeEventStreamOnce() {
    const url = await ensureReady();
    const controller = new AbortController();
    const onLifetimeAbort = () => controller.abort(new Error('opencode client closed'));
    lifetime.signal.addEventListener('abort', onLifetimeAbort, { once: true });
    let connected = false;
    try {
      const res = await fetch(`${url}/api/event`, {
        method: 'GET',
        headers: buildHeaders({ accept: 'text/event-stream', 'cache-control': 'no-cache' }),
        signal: controller.signal,
      });
      if (!res.ok || !res.body) {
        return false;
      }
      connected = true;
      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buffer = '';
      try {
        while (!closed && !lifetime.signal.aborted) {
          const { done, value } = await reader.read();
          if (done) break;
          buffer = (buffer + decoder.decode(value, { stream: true })).replace(/\r\n/g, '\n');
          let sep = buffer.indexOf('\n\n');
          while (sep !== -1) {
            const frame = buffer.slice(0, sep);
            buffer = buffer.slice(sep + 2);
            parseAndDispatchFrame(frame);
            sep = buffer.indexOf('\n\n');
          }
        }
      } finally {
        try { await reader.cancel(); } catch { /* ignore */ }
      }
      return connected;
    } catch (err) {
      if (!closed && !lifetime.signal.aborted && !controller.signal.aborted) {
        log.debug(`[opencode-maesgate-bridge] SSE stream error (${describeError(err)})`);
      }
      return connected;
    } finally {
      lifetime.signal.removeEventListener('abort', onLifetimeAbort);
      if (!controller.signal.aborted) controller.abort();
    }
  }

  function ensureEventLoop() {
    if (sseRunning || closed) return;
    sseRunning = true;
    sseTask = (async () => {
      let attempt = 0;
      while (!closed && !lifetime.signal.aborted) {
        let ok = false;
        try {
          ok = await subscribeEventStreamOnce();
        } catch {
          ok = false;
        }
        if (closed || lifetime.signal.aborted) break;
        const delay = Math.min(MAX_SSE_RECONNECT_MS, sseReconnectMs * (2 ** Math.min(attempt, 6)));
        attempt = ok ? 0 : attempt + 1;
        await sleep(delay, lifetime.signal);
      }
      sseRunning = false;
    })();
  }

  function onEvent(listener) {
    if (typeof listener !== 'function') {
      throw new TypeError('opencode event listener must be a function');
    }
    eventListeners.add(listener);
    if (baseUrl && !closed) ensureEventLoop();
    return () => {
      eventListeners.delete(listener);
    };
  }

  async function listModels() {
    let defaultKey = '';
    try {
      const defRes = await request('GET', '/api/model/default');
      const defModel = defRes?.data;
      if (defModel && typeof defModel === 'object') {
        const pid = readString(defModel.providerID) ?? '';
        const mid = readString(defModel.modelID ?? defModel.id) ?? '';
        if (mid) defaultKey = `${pid}:${mid}`;
      }
    } catch {
      // Optional default probe; ignore failure.
    }
    const res = await request('GET', '/api/model?types=chat');
    const items = Array.isArray(res?.data) ? res.data : [];
    const out = [];
    const seen = new Set();
    for (const item of items) {
      if (!item || typeof item !== 'object') continue;
      const modelID = readString(item.modelID ?? item.id);
      if (!modelID) continue;
      const providerID = readString(item.providerID) ?? '';
      const dedupKey = `${providerID}:${modelID}`;
      if (seen.has(dedupKey)) continue;
      seen.add(dedupKey);
      const variants = Array.isArray(item.variants)
        ? item.variants.map((v) => readString(typeof v === 'string' ? v : v?.id)).filter(Boolean)
        : [];
      const displayName = readString(item.name) ?? (providerID ? `${providerID}/${modelID}` : modelID);
      out.push({
        id: modelID,
        provider: providerID || undefined,
        display_name: displayName,
        reasoning_efforts: variants.length > 0 ? variants : undefined,
        default_effort: variants.length > 0 ? variants[0] : undefined,
        is_default: Boolean(defaultKey && dedupKey === defaultKey),
      });
    }
    return out;
  }

  async function createSession(params = {}) {
    const payload = {};
    if (readString(params.title)) payload.title = readString(params.title);
    if (readString(params.directory)) payload.location = { directory: readString(params.directory) };
    if (readString(params.agent)) payload.agent = readString(params.agent);
    if (params.model && typeof params.model === 'object' && readString(params.model.id) && readString(params.model.providerID)) {
      const m = { id: readString(params.model.id), providerID: readString(params.model.providerID) };
      if (readString(params.model.variant)) m.variant = readString(params.model.variant);
      payload.model = m;
    }
    if (Array.isArray(params.permissions) && params.permissions.length > 0) {
      payload.permissions = params.permissions;
    }
    if (params.metadata && typeof params.metadata === 'object') {
      payload.metadata = params.metadata;
    }
    const res = await request('POST', '/api/session', payload);
    const session = res?.data ?? res;
    const id = readString(session?.id);
    if (!id) throw new Error('opencode POST /api/session did not return session.id');
    return { id, session };
  }

  async function sendPrompt(sessionId, params = {}) {
    const id = readString(sessionId);
    if (!id) throw new Error('sessionId is required');
    const text = typeof params.text === 'string' ? params.text : '';
    const delivery = params.delivery === 'queue' ? 'queue' : 'steer';
    const body = { text, delivery };
    if (params.resume === false) body.resume = false;
    return request('POST', `/api/session/${encodeURIComponent(id)}/prompt`, body);
  }

  async function interruptSession(sessionId) {
    const id = readString(sessionId);
    if (!id) return { interrupted: false };
    return request('POST', `/api/session/${encodeURIComponent(id)}/interrupt`, {});
  }

  async function archiveSession(sessionId) {
    const id = readString(sessionId);
    if (!id) return;
    return request('PATCH', `/api/session/${encodeURIComponent(id)}`, { archived: true });
  }

  async function replyPermission(sessionId, requestId, decision, message) {
    const sid = readString(sessionId);
    const rid = readString(requestId);
    if (!sid || !rid) return;
    const body = { decision: decision || 'reject' };
    if (readString(message)) body.message = readString(message);
    return request('POST', `/api/session/${encodeURIComponent(sid)}/permission/${encodeURIComponent(rid)}/reply`, body);
  }

  async function preflight() {
    const url = await ensureReady();
    const cfgRes = await request('GET', '/api/config');
    return { ok: true, url, config: cfgRes };
  }

  function close() {
    if (closePromise) return closePromise;
    closed = true;
    lifetime.abort(new Error('opencode client closed'));
    eventListeners.clear();
    const proc = child;
    child = null;
    baseUrl = '';
    readyPromise = null;
    closePromise = (async () => {
      if (proc) terminateChild(proc);
      if (sseTask) {
        try { await sseTask; } catch { /* ignore */ }
      }
    })();
    return closePromise;
  }

  return {
    get baseUrl() { return baseUrl; },
    get pid() { return child?.pid ?? null; },
    isClosed: () => closed,
    ensureReady,
    preflight,
    request,
    listModels,
    createSession,
    sendPrompt,
    interruptSession,
    archiveSession,
    replyPermission,
    onEvent,
    close,
  };
}

function terminateChild(proc) {
  try {
    if (proc && !proc.killed && proc.exitCode === null) {
      proc.kill('SIGTERM');
    }
  } catch {
    // Ignore already exited child.
  }
}

function createClosedError() {
  const err = new Error('opencode client is closed');
  err.code = 'EOPENCODE_CLOSED';
  return err;
}

function normalizeBaseUrl(raw) {
  if (typeof raw !== 'string') return '';
  const trimmed = raw.trim().replace(/\/+$/, '');
  if (!/^https?:\/\/[^\s]+$/i.test(trimmed)) return '';
  return trimmed;
}

function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed ? trimmed : undefined;
}

function positiveInteger(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function describeError(err) {
  const code = err?.code ?? err?.name ?? 'Error';
  const msg = typeof err?.message === 'string' ? err.message : '';
  return msg ? `${code}: ${msg}` : String(code);
}

function createLogger(logger) {
  const emit = (level, msg) => {
    try {
      const fn = logger?.[level];
      if (typeof fn === 'function') fn.call(logger, msg);
    } catch { /* ignore */ }
  };
  return {
    info: (m) => emit('info', m),
    warn: (m) => emit('warn', m),
    error: (m) => emit('error', m),
    debug: (m) => emit('debug', m),
  };
}

function sleep(ms, signal) {
  return new Promise((resolve) => {
    if (signal?.aborted) { resolve(); return; }
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    signal?.addEventListener('abort', onAbort, { once: true });
  });
}
