/**
 * opencode-maesgate-bridge — OpenCode v2 ExecutorAdapter over maesgate-executor-sdk.
 *
 * The shared SDK owns local maesgate-agent registration, Hub proxy & SSE, leases,
 * pre-claim task spec injection, telemetry, heartbeats and disposal. This adapter
 * maps OpenCode v2 HTTP/SSE sessions (/api/session, /api/session/{id}/prompt,
 * /api/session/{id}/interrupt, /api/event) cleanly to the ExecutorAdapter contract.
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import { createBridgeRuntime, resolveTokenPath, validateAdapter } from '../../../packages/maesgate-executor-sdk/src/index.js';
import { createOpenCodeClient } from './opencode-client.js';
import {
  OpenCodeHelperExecutor,
  createOpenCodeHelperExecutor,
  createOpenCodeHelperSessionArchiver,
} from './helper-executor.js';

export { resolveTokenPath };
export { createOpenCodeClient };
export { OpenCodeHelperExecutor, createOpenCodeHelperExecutor, createOpenCodeHelperSessionArchiver };

const DEFAULT_EXECUTOR_ID = 'opencode';
const DEFAULT_DISPLAY_NAME = 'OpenCode Client';
const DEFAULT_INTERRUPT_SETTLE_MS = 500;
const MAX_EXCERPT_CHARS = 10_000;

/**
 * Create the OpenCode implementation of the shared ExecutorAdapter contract.
 */
export function createOpenCodeAdapter(options = {}) {
  const adapter = new OpenCodeExecutorAdapter(options);
  return validateAdapter(adapter);
}

/**
 * Start the OpenCode adapter together with the shared MaesGate bridge runtime.
 * Defaults to local maesgate-agent gateway mode when no explicit serverUrl / MAESGATE_URL is set.
 */
export function startOpenCodeBridge(options = {}) {
  const raw = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
  const logger = createLogger(raw.logger);
  const env = raw.env && typeof raw.env === 'object' ? raw.env : process.env;
  const adapter = raw.adapter && typeof raw.adapter.subscribeEvents === 'function'
    ? raw.adapter
    : createOpenCodeAdapter({ ...raw, env, logger });
  const helperExecutor = resolveHelperExecutor(raw, adapter, logger);
  const hasExplicitServerUrl = Boolean(
    (typeof raw.serverUrl === 'string' && raw.serverUrl.trim())
    || (typeof env?.MAESGATE_URL === 'string' && env.MAESGATE_URL.trim()),
  );
  const localAgent = raw.localAgent !== undefined
    ? Boolean(raw.localAgent)
    : !hasExplicitServerUrl;

  const runtime = createBridgeRuntime(adapter, {
    localAgent,
    localAgentUrl: raw.localAgentUrl,
    localAgentSecret: raw.localAgentSecret,
    serverUrl: raw.serverUrl,
    tokenPath: raw.tokenPath,
    reconnectBaseMs: raw.reconnectBaseMs,
    reconnectMaxMs: raw.reconnectMaxMs,
    heartbeatMs: raw.heartbeatMs,
    questionPollMs: raw.questionPollMs,
    questionTimeoutMs: raw.questionTimeoutMs,
    logger,
    instanceId: raw.instanceId,
    env,
    helperExecutor,
    preClaim: raw.preClaim,
    hubAlias: raw.hubAlias,
    agentId: raw.agentId,
    agentCli: raw.agentCli,
    agentRunner: raw.agentRunner,
  });

  if (typeof adapter.setCatalogRefreshHandler === 'function') {
    adapter.setCatalogRefreshHandler(() => {
      if (typeof runtime.refreshRegistration === 'function') {
        void runtime.refreshRegistration({ onlyIfChanged: true });
      }
    });
  }

  const stop = runtime.start();
  let disposePromise = null;
  const dispose = () => {
    if (!disposePromise) {
      disposePromise = (async () => {
        try {
          await runtime.dispose();
        } finally {
          if (typeof adapter.dispose === 'function') await adapter.dispose();
        }
      })();
    }
    return disposePromise;
  };
  return {
    adapter,
    runtime,
    helperExecutor,
    stop,
    dispose,
    handleQuestion: runtime.handleQuestion,
    request: runtime.request,
    isManagedSession: runtime.isManagedSession,
    getManagedTaskId: runtime.getManagedTaskId,
  };
}

class OpenCodeExecutorAdapter {
  constructor(options) {
    const cfg = normalizeAdapterOptions(options);
    this.id = cfg.executorId;
    this.displayName = cfg.displayName;
    this.kind = 'opencode';
    this.capabilities = { autoSession: true, steer: true, interrupt: true, questionModal: false };
    this._config = cfg;
    this._log = cfg.logger;
    this._client = cfg.client || null;
    this._sessions = new Map();
    this._emitters = new Set();
    this._unsubscribeEvents = null;
    this._onCatalogRefresh = null;
    this._catalogRefreshTimer = null;
    this._disposed = false;
    this._disposePromise = null;
  }

  setCatalogRefreshHandler(fn) {
    this._onCatalogRefresh = typeof fn === 'function' ? fn : null;
  }

  onManagedSessionChange(sessionId, taskId) {
    if (!taskId) return;
    const state = this._sessions.get(sessionId);
    if (!state) return;
    if (state.running) {
      if (state.excerpt) this._emit({ type: 'excerpt', sessionId, text: state.excerpt });
      this._emit({ type: 'status', sessionId, status: 'running' });
    } else {
      this._emit({ type: 'status', sessionId, status: 'idle' });
    }
  }

  async getClient() {
    if (this._disposed) throw new Error('opencode adapter is disposed');
    if (!this._client) {
      this._client = createOpenCodeClient({
        opencodeBin: this._config.opencodeBin,
        serverUrl: this._config.opencodeUrl,
        password: this._config.opencodePassword,
        requestTimeoutMs: this._config.requestTimeoutMs,
        env: this._config.env,
        logger: this._log,
      });
    }
    if (!this._unsubscribeEvents && typeof this._client.onEvent === 'function') {
      this._unsubscribeEvents = this._client.onEvent((event) => this._handleOpenCodeEvent(event));
    }
    await this._client.ensureReady();
    return this._client;
  }

  async preflight() {
    const client = await this.getClient();
    return client.preflight();
  }

  async listModels() {
    try {
      const client = await this.getClient();
      return await client.listModels();
    } catch (err) {
      this._log.debug(`[opencode-maesgate-bridge] listModels failed (${describeError(err)})`);
      return [];
    }
  }

  subscribeEvents(emit) {
    if (typeof emit !== 'function') {
      throw new TypeError('OpenCodeExecutorAdapter.subscribeEvents requires a function');
    }
    this._emitters.add(emit);
    return () => {
      this._emitters.delete(emit);
    };
  }

  async createSession(req) {
    const source = req && typeof req === 'object' ? req : {};
    const cwd = readString(source.repoPath) || readString(source.worktreePath);
    if (!cwd) {
      throw new Error('opencode-maesgate-bridge: createSession requires worktreePath or repoPath');
    }
    const client = await this.getClient();
    const title = readString(source.taskId)
      ? `[${readString(source.taskId)}] ${readString(source.title) ?? ''}`.trim()
      : (readString(source.title) ?? 'MaesGate Task');
    const modelRef = resolveModelRef(source.model, source.modelProvider, source.reasoningEffort);
    const permissions = this._config.permissionMode === 'auto'
      ? [{ action: '*', resource: '*', effect: 'allow' }]
      : undefined;

    const created = await client.createSession({
      title,
      directory: cwd,
      model: modelRef,
      permissions,
    });
    const sessionId = created.id;
    const state = {
      sessionId,
      running: false,
      excerpt: '',
      interruptResolvers: [],
    };
    this._sessions.set(sessionId, state);

    const prompt = typeof source.prompt === 'string' ? source.prompt : '';
    if (prompt.trim()) {
      state.running = true;
      await client.sendPrompt(sessionId, { text: prompt, delivery: 'queue' });
      this._emit({ type: 'status', sessionId, status: 'running' });
    }
    return { sessionId };
  }

  async sendMessage(req) {
    const source = req && typeof req === 'object' ? req : {};
    const sessionId = readString(source.sessionId);
    const message = typeof source.message === 'string' ? source.message.trim() : '';
    if (!sessionId || !message) return false;
    const state = this._sessions.get(sessionId);
    if (!state) return false;
    const client = await this.getClient();
    const delivery = source.mode === 'queue' ? 'queue' : 'steer';
    await client.sendPrompt(sessionId, { text: message, delivery });
    state.running = true;
    this._emit({ type: 'status', sessionId, status: 'running' });
    return true;
  }

  async cancelTurn(req) {
    const source = req && typeof req === 'object' ? req : {};
    const sessionId = readString(source.sessionId);
    if (!sessionId) return false;
    const state = this._sessions.get(sessionId);
    if (!state || !state.running) return false;
    const client = await this.getClient();

    const settlePromise = new Promise((resolve) => {
      const timer = setTimeout(() => {
        removeResolver();
        resolve();
      }, this._config.interruptSettleMs);
      const done = () => {
        clearTimeout(timer);
        removeResolver();
        resolve();
      };
      const removeResolver = () => {
        const idx = state.interruptResolvers.indexOf(done);
        if (idx >= 0) state.interruptResolvers.splice(idx, 1);
      };
      state.interruptResolvers.push(done);
    });

    await client.interruptSession(sessionId);
    await settlePromise;
    state.running = false;
    return true;
  }

  async archiveSession(req) {
    const sessionId = readString(typeof req === 'string' ? req : req?.sessionId);
    if (!sessionId) return;
    this._sessions.delete(sessionId);
    try {
      const client = await this.getClient();
      await client.archiveSession(sessionId);
    } catch (err) {
      this._log.debug(`[opencode-maesgate-bridge] archiveSession(${sessionId}) failed (${describeError(err)})`);
    }
  }

  async disposeSession(req) {
    const sessionId = readString(typeof req === 'string' ? req : req?.sessionId);
    if (!sessionId) return;
    if (req?.stopActivity) {
      try { await this.cancelTurn({ sessionId }); } catch { /* ignore */ }
    }
    this._sessions.delete(sessionId);
  }

  dispose() {
    if (this._disposePromise) return this._disposePromise;
    this._disposed = true;
    if (this._catalogRefreshTimer) {
      clearTimeout(this._catalogRefreshTimer);
      this._catalogRefreshTimer = null;
    }
    if (this._unsubscribeEvents) {
      try { this._unsubscribeEvents(); } catch { /* ignore */ }
      this._unsubscribeEvents = null;
    }
    this._sessions.clear();
    this._emitters.clear();
    const client = this._client;
    this._client = null;
    this._disposePromise = (async () => {
      if (client && typeof client.close === 'function') {
        await client.close();
      }
    })();
    return this._disposePromise;
  }

  _scheduleCatalogRefresh() {
    if (!this._onCatalogRefresh || this._disposed) return;
    if (this._catalogRefreshTimer) clearTimeout(this._catalogRefreshTimer);
    this._catalogRefreshTimer = setTimeout(() => {
      this._catalogRefreshTimer = null;
      if (this._onCatalogRefresh && !this._disposed) this._onCatalogRefresh();
    }, 300);
    if (typeof this._catalogRefreshTimer.unref === 'function') this._catalogRefreshTimer.unref();
  }

  _handleOpenCodeEvent(event) {
    if (!event || typeof event !== 'object') return;
    const type = readString(event.type);
    const data = event.data && typeof event.data === 'object' ? event.data : {};

    if (type === 'model.updated' || type === 'provider.updated' || type === 'models-dev.refreshed') {
      this._scheduleCatalogRefresh();
      return;
    }

    const sessionId = readString(data.sessionID);
    if (!sessionId) return;
    const state = this._sessions.get(sessionId);
    if (!state) return;

    if (type === 'permission.asked' && this._config.permissionMode === 'auto') {
      const requestId = readString(data.id);
      if (requestId && this._client) {
        void this._client.replyPermission(sessionId, requestId, 'once').catch(() => {});
      }
      return;
    }

    if (type === 'session.execution.started') {
      state.running = true;
      this._emit({ type: 'status', sessionId, status: 'running' });
      return;
    }
    if (type === 'session.execution.succeeded' || type === 'session.execution.interrupted' || type === 'session.idle') {
      state.running = false;
      for (const resolve of state.interruptResolvers.splice(0)) resolve();
      this._emit({ type: 'status', sessionId, status: 'idle' });
      return;
    }
    if (type === 'session.execution.failed') {
      state.running = false;
      for (const resolve of state.interruptResolvers.splice(0)) resolve();
      const message = readString(data.error?.message ?? data.error?.name) ?? 'OpenCode execution failed';
      this._emit({ type: 'error', sessionId, message });
      return;
    }
    if (type === 'session.text.delta') {
      const delta = typeof data.delta === 'string' ? data.delta : '';
      if (!delta) return;
      state.excerpt = truncateTail(state.excerpt + delta, MAX_EXCERPT_CHARS);
      this._emit({ type: 'excerpt', sessionId, text: state.excerpt });
      return;
    }
    if (type === 'session.text.ended') {
      const text = typeof data.text === 'string' ? data.text : '';
      if (!text) return;
      state.excerpt = truncateTail(text, MAX_EXCERPT_CHARS);
      this._emit({ type: 'excerpt', sessionId, text: state.excerpt });
      return;
    }
    if (type === 'session.usage.updated') {
      const tok = data.tokens && typeof data.tokens === 'object' ? data.tokens : null;
      if (!tok) return;
      this._emit({
        type: 'usage',
        sessionId,
        inputTokens: nonNegInt(tok.input),
        outputTokens: nonNegInt(tok.output),
        cachedInputTokens: nonNegInt(tok.cache?.read),
      });
    }
  }

  _emit(event) {
    for (const listener of Array.from(this._emitters)) {
      try {
        listener(event);
      } catch (err) {
        this._log.debug(`[opencode-maesgate-bridge] adapter event listener failed (${describeError(err)})`);
      }
    }
  }
}

function resolveHelperExecutor(raw, adapter, logger) {
  if (raw.enableHelper === false || raw.helperExecutor === null) return null;
  if (raw.helperExecutor && typeof raw.helperExecutor.execute === 'function') return raw.helperExecutor;
  if (typeof adapter?.getClient !== 'function') return null;
  return createOpenCodeHelperExecutor({
    executorId: adapter.id,
    getClient: () => adapter.getClient(),
    logger,
  });
}

function normalizeAdapterOptions(options) {
  const raw = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
  return {
    executorId: readString(raw.executorId) ?? DEFAULT_EXECUTOR_ID,
    displayName: readString(raw.displayName) ?? DEFAULT_DISPLAY_NAME,
    opencodeBin: readString(raw.opencodeBin) ?? 'opencode',
    opencodeUrl: readString(raw.opencodeUrl) ?? '',
    opencodePassword: readString(raw.opencodePassword) ?? '',
    permissionMode: readString(raw.permissionMode) === 'ask' ? 'ask' : 'auto',
    requestTimeoutMs: positiveInt(raw.requestTimeoutMs, 30_000),
    interruptSettleMs: positiveInt(raw.interruptSettleMs, DEFAULT_INTERRUPT_SETTLE_MS),
    client: raw.client && typeof raw.client.createSession === 'function' ? raw.client : null,
    env: raw.env && typeof raw.env === 'object' ? raw.env : process.env,
    logger: createLogger(raw.logger),
  };
}

function resolveModelRef(rawModel, rawProvider, rawVariant) {
  let id = readString(rawModel);
  let providerID = readString(rawProvider);
  if (id && !providerID && id.includes('/')) {
    const idx = id.indexOf('/');
    providerID = id.slice(0, idx).trim();
    id = id.slice(idx + 1).trim();
  }
  if (!id || !providerID) return undefined;
  const ref = { id, providerID };
  const variant = readString(rawVariant);
  if (variant) ref.variant = variant;
  return ref;
}

function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed ? trimmed : undefined;
}

function positiveInt(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function nonNegInt(value) {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? Math.trunc(value) : 0;
}

function truncateTail(str, max) {
  if (typeof str !== 'string') return '';
  return str.length <= max ? str : str.slice(-max);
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
