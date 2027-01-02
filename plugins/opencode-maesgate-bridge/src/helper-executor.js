/**
 * OpenCodeHelperExecutor — OpenCode v2 implementation of the independent
 * HelperExecutor contract (isolated readonly/test helper sessions).
 *
 * Helper sessions are tracked strictly in helperSessions and never touch formal
 * managed task sessions. Completed helper sessions are archived via
 * PATCH /api/session/{id} { archived: true } (never deleted).
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import {
  archiveHelperSession,
  buildHelperPrompt,
  formatHelperSessionTitle,
  isSensitivePath,
  normalizeHelperResult,
  validateHelperSessionArchiver,
} from '../../../packages/maesgate-executor-sdk/src/index.js';

const DEFAULT_EXECUTOR_ID = 'opencode';
const DEFAULT_TIMEOUT_MS = 180_000;
const DEFAULT_ARCHIVE_TIMEOUT_MS = 5_000;
const MAX_TEXT_CHARS = 32_000;

const READONLY_ACTIONS = new Set([
  'read', 'view', 'glob', 'grep', 'search', 'list', 'ls', 'find', 'stat',
  'file_read', 'read_file', 'ripgrep', 'websearch', 'webfetch',
]);
const MUTATING_ACTION_RE = /(write|edit|patch|delete|remove|rm\b|mv\b|create|apply|format|install|commit|push)/i;
const COMMAND_TOOL_RE = /(bash|shell|exec|command|terminal|run)/i;
const DANGEROUS_SHELL_RE = /(?:^|[;&|]\s*)(?:rm|mv|cp|chmod|chown|git\s+(?:commit|push|reset|checkout|clean|rebase|merge|add|rm|am|apply)|dd|mkfs|tee|sed\s+-i|perl\s+-i)\b|[>]{1,2}\s*[^\s&]/i;

/**
 * OpenCode implementation of HelperSessionArchiver (archives via PATCH /api/session/{id}).
 */
export function createOpenCodeHelperSessionArchiver(options = {}) {
  const source = options && typeof options === 'object' ? options : {};
  const resolveClient = typeof source.resolveClient === 'function' ? source.resolveClient : null;
  const timeoutMs = positiveInt(source.timeoutMs, DEFAULT_ARCHIVE_TIMEOUT_MS);
  return {
    async archive(sessionId) {
      const id = readString(sessionId);
      if (!id || !resolveClient) return;
      const client = await resolveClient();
      if (!client || typeof client.archiveSession !== 'function') return;
      await withTimeout(client.archiveSession(id), timeoutMs);
    },
  };
}

/**
 * Build OpenCode Permission.Ruleset enforcing readonly or test mode on a helper session.
 */
export function buildHelperPermissions(execMode) {
  const isTest = execMode === 'test';
  return [
    { action: 'edit', resource: '*', effect: 'deny' },
    { action: 'write', resource: '*', effect: 'deny' },
    { action: 'patch', resource: '*', effect: 'deny' },
    { action: 'delete', resource: '*', effect: 'deny' },
    { action: 'bash', resource: '*', effect: isTest ? 'ask' : 'ask' },
    { action: 'read', resource: '*', effect: 'allow' },
    { action: 'glob', resource: '*', effect: 'allow' },
    { action: 'grep', resource: '*', effect: 'allow' },
    { action: 'list', resource: '*', effect: 'allow' },
  ];
}

export class OpenCodeHelperExecutor {
  constructor(options = {}) {
    const source = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
    this.id = readString(source.executorId) ?? DEFAULT_EXECUTOR_ID;
    this.helperSessions = new Map();
    this._client = source.client && typeof source.client.createSession === 'function' ? source.client : null;
    this._getClient = typeof source.getClient === 'function' ? source.getClient : null;
    this._log = normalizeLogger(source.logger);
    this.sessionArchiver = source.sessionArchiver
      ? validateHelperSessionArchiver(source.sessionArchiver)
      : createOpenCodeHelperSessionArchiver({
        resolveClient: () => this._resolveClient(),
      });
  }

  archiveSession(sessionId, context = {}) {
    return archiveHelperSession(this.sessionArchiver, sessionId, context, this._log);
  }

  isHelperSession(sessionId) {
    return Boolean(sessionId && this.helperSessions.has(sessionId));
  }

  async dispose() {
    const records = Array.from(this.helperSessions.values());
    const pending = [];
    for (const rec of records) {
      try {
        const res = rec.cancel('helper executor disposed');
        if (res && typeof res.then === 'function') pending.push(res);
      } catch { /* ignore */ }
    }
    this.helperSessions.clear();
    await Promise.allSettled(pending);
  }

  async _resolveClient() {
    if (this._client) return this._client;
    if (this._getClient) return await this._getClient();
    throw new Error('opencode helper executor has no client');
  }

  async execute(request, context = {}) {
    const source = request && typeof request === 'object' && !Array.isArray(request) ? request : {};
    const helperCtx = context && typeof context === 'object' ? context : {};
    const signal = helperCtx.signal;
    const req = normalizeHelperRequest(source);
    if (signal?.aborted) {
      return helperErrorResult('cancelled', 'helper_cancelled', abortText(signal.reason) || 'helper cancelled');
    }
    const cwd = req.worktreePath || req.repoPath;
    if (!cwd) {
      return helperErrorResult('error', 'helper_runner_error', 'helper request requires worktreePath or repoPath');
    }
    let client;
    try {
      client = await this._resolveClient();
    } catch (err) {
      return helperErrorResult('error', 'helper_runner_error', `opencode client unavailable: ${describeError(err)}`);
    }

    const startedAt = Date.now();
    const transcript = [];
    const accessedFiles = [];
    const commands = [];
    const rawArtifacts = [];
    const accessedSeen = new Set();
    const toolCalls = new Map();
    const usage = { inputTokens: 0, outputTokens: 0, cachedInputTokens: 0 };
    let answerBuf = '';
    let thinkingBuf = '';
    let seq = 0;

    let sessionId = '';
    let unsubscribe = null;
    let settled = false;
    let resolveDone = null;
    const donePromise = new Promise((resolve) => { resolveDone = resolve; });

    const finish = (outcome) => {
      if (settled) return;
      settled = true;
      resolveDone(outcome);
    };

    const handleEvent = (event) => {
      if (settled || !event || typeof event !== 'object') return;
      const evType = readString(event.type);
      const data = event.data && typeof event.data === 'object' ? event.data : {};
      if (!sessionId || readString(data.sessionID) !== sessionId) return;

      if (evType === 'permission.asked') {
        const permId = readString(data.id);
        const action = readString(data.action) ?? '';
        const resources = Array.isArray(data.resources) ? data.resources.filter((r) => typeof r === 'string') : [];
        const allowed = isHelperPermissionAllowed(req.execMode, action, resources);
        void client.replyPermission(
          sessionId,
          permId,
          allowed ? 'once' : 'reject',
          allowed ? undefined : `helper ${req.execMode} mode rejected ${action}`,
        ).catch(() => {});
        return;
      }

      if (evType === 'session.text.delta') {
        const delta = typeof data.delta === 'string' ? data.delta : '';
        if (delta) answerBuf = truncateTail(answerBuf + delta, MAX_TEXT_CHARS);
        return;
      }
      if (evType === 'session.text.ended') {
        const text = typeof data.text === 'string' ? data.text : '';
        if (text) answerBuf = truncateTail(text, MAX_TEXT_CHARS);
        return;
      }
      if (evType === 'session.reasoning.delta') {
        const delta = typeof data.delta === 'string' ? data.delta : '';
        if (delta) thinkingBuf = truncateTail(thinkingBuf + delta, MAX_TEXT_CHARS);
        return;
      }
      if (evType === 'session.usage.updated') {
        const tok = data.tokens && typeof data.tokens === 'object' ? data.tokens : null;
        if (tok) {
          usage.inputTokens = readNonNegInt(tok.input, usage.inputTokens);
          usage.outputTokens = readNonNegInt(tok.output, usage.outputTokens);
          usage.cachedInputTokens = readNonNegInt(tok.cache?.read, usage.cachedInputTokens);
        }
        return;
      }
      if (evType === 'session.tool.called') {
        const callId = readString(data.id) ?? `tool_${++seq}`;
        const toolName = readString(data.native?.name ?? data.name ?? data.tool) ?? 'tool';
        const input = data.input && typeof data.input === 'object' ? data.input : {};
        toolCalls.set(callId, { toolName, input, startedAt: Date.now() });
        transcript.push({ seq: ++seq, timestamp: new Date().toISOString(), type: 'tool_call', toolName, input: sanitizeToolInput(input) });
        recordAccessedFilesFromInput(input, toolName, accessedFiles, accessedSeen);
        return;
      }
      if (evType === 'session.tool.success' || evType === 'session.tool.failed') {
        const callId = readString(data.id) ?? '';
        const prev = toolCalls.get(callId);
        const toolName = prev?.toolName ?? readString(data.native?.name) ?? 'tool';
        const outputText = extractToolContentText(data.content);
        const exitCode = evType === 'session.tool.failed' ? 1 : 0;
        if (COMMAND_TOOL_RE.test(toolName) && prev?.input) {
          const cmd = readString(prev.input.command ?? prev.input.cmd);
          if (cmd && !isSensitivePath(cmd)) {
            commands.push({
              command: cmd,
              cwd,
              exitCode,
              durationMs: Math.max(0, Date.now() - prev.startedAt),
              output: truncateTail(outputText, 8_000),
            });
          }
        }
        transcript.push({
          seq: ++seq,
          timestamp: new Date().toISOString(),
          type: evType === 'session.tool.failed' ? 'tool_error' : 'tool_result',
          toolName,
          output: truncateTail(outputText, 4_000),
        });
        return;
      }
      if (evType === 'session.execution.succeeded' || evType === 'session.idle') {
        finish({ status: 'ok' });
        return;
      }
      if (evType === 'session.execution.interrupted') {
        finish({ status: 'cancelled', errorCode: 'helper_cancelled', errorMessage: 'opencode helper interrupted' });
        return;
      }
      if (evType === 'session.execution.failed') {
        const msg = readString(data.error?.message ?? data.error?.name) ?? 'opencode helper execution failed';
        finish({ status: 'error', errorCode: 'helper_execution_failed', errorMessage: msg });
      }
    };

    try {
      unsubscribe = client.onEvent(handleEvent);
      const modelSpec = resolveModelRef(req.model, req.modelProvider, req.reasoningEffort);
      const created = await client.createSession({
        title: formatHelperSessionTitle(req),
        directory: cwd,
        model: modelSpec,
        permissions: buildHelperPermissions(req.execMode),
      });
      sessionId = created.id;

      const cancelSession = async (reason) => {
        finish({ status: 'cancelled', errorCode: 'helper_cancelled', errorMessage: reason || 'helper cancelled' });
        try { await client.interruptSession(sessionId); } catch { /* ignore */ }
      };
      this.helperSessions.set(sessionId, { cancel: cancelSession });

      const onAbort = () => { void cancelSession(abortText(signal?.reason) || 'helper cancelled'); };
      if (signal) signal.addEventListener('abort', onAbort, { once: true });

      const timeoutMs = positiveInt(req.timeoutMs, DEFAULT_TIMEOUT_MS);
      const timer = setTimeout(() => {
        finish({ status: 'timeout', errorCode: 'helper_timeout', errorMessage: `helper timed out after ${timeoutMs}ms` });
        void client.interruptSession(sessionId).catch(() => {});
      }, timeoutMs);

      try {
        const promptText = buildHelperPrompt(req);
        await client.sendPrompt(sessionId, { text: promptText, delivery: 'queue' });
        const outcome = await donePromise;
        const elapsedMs = Math.max(0, Date.now() - startedAt);
        return normalizeHelperResult({
          status: outcome.status,
          answer: answerBuf.trim(),
          thinking: thinkingBuf.trim() || undefined,
          transcript,
          accessedFiles,
          commands,
          rawArtifacts,
          usage: { ...usage, elapsedMs },
          errorCode: outcome.errorCode,
          errorMessage: outcome.errorMessage,
        });
      } finally {
        clearTimeout(timer);
        if (signal) signal.removeEventListener('abort', onAbort);
      }
    } catch (err) {
      return helperErrorResult('error', 'helper_runner_error', describeError(err));
    } finally {
      if (typeof unsubscribe === 'function') {
        try { unsubscribe(); } catch { /* ignore */ }
      }
      if (sessionId) {
        this.helperSessions.delete(sessionId);
        void this.archiveSession(sessionId, { runId: req.runId, kind: req.kind });
      }
    }
  }
}

export function createOpenCodeHelperExecutor(options = {}) {
  return new OpenCodeHelperExecutor(options);
}

export function isHelperPermissionAllowed(execMode, action, resources = []) {
  const act = String(action || '').trim().toLowerCase();
  for (const res of resources) {
    if (isSensitivePath(res)) return false;
  }
  if (READONLY_ACTIONS.has(act)) return true;
  if (MUTATING_ACTION_RE.test(act)) return false;
  if (COMMAND_TOOL_RE.test(act)) {
    for (const res of resources) {
      if (DANGEROUS_SHELL_RE.test(res)) return false;
    }
    return execMode === 'test' || execMode === 'readonly';
  }
  return false;
}

function normalizeHelperRequest(source) {
  const rawTimeoutSec = Number(source.timeoutSec ?? source.timeout_sec);
  const rawTimeoutMs = Number(source.timeoutMs ?? source.timeout_ms);
  const timeoutMs = Number.isFinite(rawTimeoutMs) && rawTimeoutMs > 0
    ? Math.floor(rawTimeoutMs)
    : (Number.isFinite(rawTimeoutSec) && rawTimeoutSec > 0 ? Math.floor(rawTimeoutSec * 1000) : DEFAULT_TIMEOUT_MS);
  return {
    runId: readString(source.runId ?? source.run_id) ?? '',
    kind: readString(source.kind) ?? 'inspect',
    execMode: readString(source.execMode ?? source.exec_mode) === 'test' ? 'test' : 'readonly',
    prompt: readString(source.prompt) ?? '',
    repoPath: readString(source.repoPath ?? source.repo_path) ?? '',
    worktreePath: readString(source.worktreePath ?? source.worktree_path) ?? '',
    model: readString(source.model ?? source.modelId ?? source.model_id),
    modelProvider: readString(source.modelProvider ?? source.model_provider ?? source.provider),
    reasoningEffort: readString(source.reasoningEffort ?? source.reasoning_effort),
    contextPaths: Array.isArray(source.contextPaths ?? source.context_paths) ? (source.contextPaths ?? source.context_paths) : [],
    testCommands: Array.isArray(source.testCommands ?? source.test_commands) ? (source.testCommands ?? source.test_commands) : [],
    timeoutMs,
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

function sanitizeToolInput(input) {
  if (!input || typeof input !== 'object') return {};
  const out = {};
  for (const [k, v] of Object.entries(input)) {
    if (typeof v === 'string' && isSensitivePath(v)) {
      out[k] = '[REDACTED_SENSITIVE_PATH]';
    } else {
      out[k] = v;
    }
  }
  return out;
}

function recordAccessedFilesFromInput(input, toolName, accessedFiles, seen) {
  if (!input || typeof input !== 'object') return;
  for (const key of ['filePath', 'file_path', 'path', 'file', 'target']) {
    const candidate = readString(input[key]);
    if (!candidate || isSensitivePath(candidate) || seen.has(candidate)) continue;
    seen.add(candidate);
    accessedFiles.push({ path: candidate, operation: toolName });
  }
}

function extractToolContentText(content) {
  if (typeof content === 'string') return content;
  if (!Array.isArray(content)) return '';
  return content
    .map((part) => (typeof part === 'string' ? part : readString(part?.text ?? part?.output ?? part?.value) ?? ''))
    .filter(Boolean)
    .join('\n');
}

function helperErrorResult(status, errorCode, errorMessage) {
  return normalizeHelperResult({
    status,
    answer: '',
    transcript: [],
    accessedFiles: [],
    commands: [],
    rawArtifacts: [],
    errorCode,
    errorMessage,
  });
}

function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed ? trimmed : undefined;
}

function positiveInt(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function readNonNegInt(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? Math.trunc(value) : fallback;
}

function truncateTail(str, max) {
  if (typeof str !== 'string') return '';
  return str.length <= max ? str : str.slice(-max);
}

function abortText(reason) {
  if (typeof reason === 'string') return reason.trim();
  if (reason && typeof reason === 'object' && typeof reason.message === 'string') return reason.message.trim();
  return '';
}

function describeError(err) {
  const code = err?.code ?? err?.name ?? 'Error';
  const msg = typeof err?.message === 'string' ? err.message : '';
  return msg ? `${code}: ${msg}` : String(code);
}

function normalizeLogger(logger) {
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

function withTimeout(promise, ms) {
  return Promise.race([
    promise,
    new Promise((_, reject) => setTimeout(() => reject(new Error(`timeout after ${ms}ms`)), ms)),
  ]);
}
