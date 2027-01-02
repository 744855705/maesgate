/**
 * Native OpenCode v2 plugin runtime for MaesGate.
 *
 * Loaded inside OpenCode's background server (`opencode-cli serve --service`,
 * shared by OpenCode Desktop and CLI) via `~/.config/opencode/plugins/opencode-maesgate-bridge.ts`.
 *
 * Design guarantees:
 *   1. Strict recursion guard: never runs inside a managed child `opencode serve`
 *      spawned by standalone `opencode-maesgate-bridge`.
 *   2. Process-wide ref-counted singleton: OpenCode invokes `setup(ctx)` once per
 *      open workspace location; only one bridge connection is kept per server process
 *      and workspace switches never flap online/offline (debounced dispose).
 *   3. Zero nested `opencode serve` spawns: attaches directly to the running
 *      OpenCode server discovered from `service.json` (or `OPENCODE_SERVER_URL`).
 *   4. Non-blocking startup & file-only logging: never delays OpenCode UI or
 *      corrupts server stdout/stderr.
 */
import fs from 'node:fs';
import { appendFile, mkdir } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import process from 'node:process';
import { startOpenCodeBridge } from './index.js';

const SINGLETON_KEY = Symbol.for('maesgate.opencode.native_bridge.v1');
const DEFAULT_DISPOSE_DEBOUNCE_MS = 2_000;
const DEFAULT_DISCOVER_ATTEMPTS = 6;
const DEFAULT_DISCOVER_INTERVAL_MS = 500;

function resolveHomeDir(env = process.env) {
  const home = String(env?.HOME || env?.USERPROFILE || '').trim();
  return home || os.homedir();
}

export function resolveLogPath(env = process.env, platform = process.platform) {
  const home = resolveHomeDir(env);
  if (platform === 'win32') {
    const base = String(env?.LOCALAPPDATA || path.join(home, 'AppData', 'Local')).trim();
    return path.join(base, 'opencode', 'maesgate-bridge.log');
  }
  const stateHome = String(env?.XDG_STATE_HOME || '').trim() || path.join(home, '.local', 'state');
  return path.join(stateHome, 'opencode-maesgate-bridge.log');
}

function createFileLogger(logPath) {
  let ensured = false;
  const write = (level, msg) => {
    void (async () => {
      try {
        if (!ensured) {
          await mkdir(path.dirname(logPath), { recursive: true });
          ensured = true;
        }
        await appendFile(logPath, `${new Date().toISOString()} | ${level} | ${msg}\n`);
      } catch {
        // Logging must never break OpenCode.
      }
    })();
  };
  return {
    info: (msg) => write('INFO', msg),
    warn: (msg) => write('WARN', msg),
    error: (msg) => write('ERROR', msg),
    debug: () => {},
  };
}

function candidateServiceJsonPaths(env = process.env, platform = process.platform) {
  const home = resolveHomeDir(env);
  const paths = [];
  const xdgState = String(env?.XDG_STATE_HOME || '').trim();
  if (xdgState) paths.push(path.join(xdgState, 'opencode', 'service.json'));
  paths.push(path.join(home, '.local', 'state', 'opencode', 'service.json'));
  if (platform === 'darwin') {
    paths.push(path.join(home, 'Library', 'Application Support', 'opencode', 'service.json'));
  }
  if (platform === 'win32') {
    const localAppData = String(env?.LOCALAPPDATA || path.join(home, 'AppData', 'Local')).trim();
    paths.push(path.join(localAppData, 'opencode', 'service.json'));
  }
  return Array.from(new Set(paths));
}

function readConfigPassword(env = process.env) {
  const home = resolveHomeDir(env);
  const xdgCfg = String(env?.XDG_CONFIG_HOME || '').trim();
  const candidates = [];
  if (xdgCfg) candidates.push(path.join(xdgCfg, 'opencode', 'service.json'));
  candidates.push(path.join(home, '.config', 'opencode', 'service.json'));
  for (const file of candidates) {
    try {
      const parsed = JSON.parse(fs.readFileSync(file, 'utf8'));
      if (parsed && typeof parsed.password === 'string' && parsed.password.trim()) {
        return parsed.password.trim();
      }
    } catch {
      // ignore missing/unreadable candidate
    }
  }
  return '';
}

function isPidAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return Boolean(err && err.code === 'EPERM');
  }
}

function normalizeHttpUrl(raw) {
  if (typeof raw !== 'string') return '';
  const trimmed = raw.trim().replace(/\/+$/, '');
  return /^https?:\/\//i.test(trimmed) ? trimmed : '';
}

/**
 * Discover the running OpenCode server URL and password without spawning a child server.
 */
export function discoverOpenCodeService(options = {}) {
  const env = options.env && typeof options.env === 'object' ? options.env : process.env;
  const platform = options.platform || process.platform;
  const currentPid = Number.isInteger(options.pid) ? options.pid : process.pid;

  const envUrl = normalizeHttpUrl(env?.OPENCODE_SERVER_URL);
  const envPassword = String(env?.OPENCODE_SERVER_PASSWORD || '').trim();
  if (envUrl) {
    return {
      url: envUrl,
      password: envPassword || readConfigPassword(env),
      source: 'env',
    };
  }

  const servicePaths = Array.isArray(options.servicePaths)
    ? options.servicePaths
    : candidateServiceJsonPaths(env, platform);

  let fallback = null;
  for (const file of servicePaths) {
    try {
      const parsed = JSON.parse(fs.readFileSync(file, 'utf8'));
      if (!parsed || typeof parsed !== 'object') continue;
      const url = normalizeHttpUrl(parsed.url);
      if (!url) continue;
      const password = (typeof parsed.password === 'string' && parsed.password.trim())
        ? parsed.password.trim()
        : (envPassword || readConfigPassword(env));
      const pid = Number(parsed.pid || 0);
      if (pid > 0 && pid === currentPid) {
        return { url, password, pid, source: file };
      }
      if (!fallback && (pid <= 0 || isPidAlive(pid))) {
        fallback = { url, password, pid, source: file };
      }
    } catch {
      // ignore missing/malformed candidate
    }
  }
  return fallback;
}

async function probeOpenCodeServer(url, password, fetchImpl = globalThis.fetch) {
  if (typeof fetchImpl !== 'function') return true;
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), 1500);
  try {
    const headers = { accept: 'application/json' };
    if (password) {
      headers.authorization = 'Basic ' + Buffer.from(`opencode:${password}`, 'utf8').toString('base64');
    }
    const res = await fetchImpl(`${url}/api/config`, {
      method: 'GET',
      headers,
      signal: ctrl.signal,
    });
    return res.ok;
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

function getSingletonState(holder = globalThis) {
  if (!holder[SINGLETON_KEY]) {
    holder[SINGLETON_KEY] = {
      refCount: 0,
      disposeTimer: null,
      bridge: null,
      starting: null,
      generation: 0,
      signalRegistered: false,
    };
  }
  return holder[SINGLETON_KEY];
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/**
 * Entry point called by `~/.config/opencode/plugins/opencode-maesgate-bridge.ts`.
 * Returns an idempotent teardown callback matching the OpenCode v2 plugin contract.
 */
export async function setupNativeOpenCodeBridge(_ctx, options = {}) {
  const env = options.env && typeof options.env === 'object' ? options.env : process.env;
  if (
    String(env?.MAESGATE_OPENCODE_MANAGED_CHILD || '').trim() === '1'
    || String(env?.MAESGATE_OPENCODE_PLUGIN_DISABLE || '').trim() === '1'
  ) {
    return () => {};
  }

  const holder = options.singletonHolder || globalThis;
  const state = getSingletonState(holder);
  const logger = options.logger || createFileLogger(options.logPath || resolveLogPath(env));
  const startBridgeFn = typeof options.startBridge === 'function' ? options.startBridge : startOpenCodeBridge;
  const discoverFn = typeof options.discoverService === 'function'
    ? options.discoverService
    : () => discoverOpenCodeService({ env });
  const probeFn = typeof options.probeServer === 'function' ? options.probeServer : probeOpenCodeServer;
  const disposeDebounceMs = Number.isFinite(options.disposeDebounceMs)
    ? Math.max(0, options.disposeDebounceMs)
    : DEFAULT_DISPOSE_DEBOUNCE_MS;
  const discoverAttempts = Number.isInteger(options.discoverAttempts) && options.discoverAttempts > 0
    ? options.discoverAttempts
    : DEFAULT_DISCOVER_ATTEMPTS;
  const discoverIntervalMs = Number.isFinite(options.discoverIntervalMs) && options.discoverIntervalMs >= 0
    ? options.discoverIntervalMs
    : DEFAULT_DISCOVER_INTERVAL_MS;

  if (state.disposeTimer) {
    clearTimeout(state.disposeTimer);
    state.disposeTimer = null;
  }
  state.refCount += 1;

  const ensureStarted = () => {
    if (state.bridge || state.starting) return;
    const myGen = ++state.generation;
    state.starting = (async () => {
      try {
        let svc = null;
        for (let attempt = 0; attempt < discoverAttempts; attempt += 1) {
          if (state.refCount <= 0 || state.generation !== myGen) return;
          const candidate = discoverFn();
          if (candidate && candidate.url) {
            const healthy = await probeFn(candidate.url, candidate.password);
            if (healthy) {
              svc = candidate;
              break;
            }
          }
          if (attempt + 1 < discoverAttempts && discoverIntervalMs > 0) {
            await sleep(discoverIntervalMs);
          }
        }
        if (state.refCount <= 0 || state.generation !== myGen) return;
        if (!svc || !svc.url) {
          logger.warn('[opencode-native-plugin] could not discover running OpenCode service.json; skipping auto-bridge');
          return;
        }
        const executorId = String(env?.MAESGATE_EXECUTOR_ID || 'opencode').trim() || 'opencode';
        const displayName = String(env?.MAESGATE_EXECUTOR_DISPLAY_NAME || 'OpenCode').trim() || 'OpenCode';
        const bridge = startBridgeFn({
          localAgent: true,
          executorId,
          displayName,
          opencodeUrl: svc.url,
          opencodePassword: svc.password || '',
          permissionMode: String(env?.MAESGATE_OPENCODE_PERMISSION_MODE || 'auto').trim() === 'ask' ? 'ask' : 'auto',
          env,
          logger,
        });
        if (state.refCount <= 0 || state.generation !== myGen) {
          await bridge?.dispose?.();
          return;
        }
        state.bridge = bridge;
        logger.info(`[opencode-native-plugin] auto-started bridge executor_id=${executorId} opencode_url=${svc.url}`);
      } catch (err) {
        logger.error(`[opencode-native-plugin] startup failed: ${err instanceof Error ? err.message : String(err)}`);
      } finally {
        state.starting = null;
      }
    })();
  };

  if (!state.signalRegistered && options.registerProcessSignals !== false) {
    state.signalRegistered = true;
    const onExitSignal = () => {
      state.generation += 1;
      state.refCount = 0;
      if (state.disposeTimer) {
        clearTimeout(state.disposeTimer);
        state.disposeTimer = null;
      }
      const active = state.bridge;
      state.bridge = null;
      if (active && typeof active.dispose === 'function') {
        void active.dispose().catch(() => {});
      }
    };
    process.once('SIGTERM', onExitSignal);
    process.once('SIGINT', onExitSignal);
  }

  // Fire-and-forget startup so OpenCode workspace opening is never blocked.
  ensureStarted();

  let disposed = false;
  return () => {
    if (disposed) return;
    disposed = true;
    state.refCount = Math.max(0, state.refCount - 1);
    if (state.refCount > 0) return;

    const doDispose = () => {
      state.disposeTimer = null;
      if (state.refCount > 0) return;
      state.generation += 1;
      const active = state.bridge;
      state.bridge = null;
      if (active && typeof active.dispose === 'function') {
        void active.dispose().catch((err) => {
          logger.warn(`[opencode-native-plugin] dispose failed: ${err instanceof Error ? err.message : String(err)}`);
        });
      }
    };

    if (disposeDebounceMs === 0) {
      doDispose();
    } else {
      state.disposeTimer = setTimeout(doDispose, disposeDebounceMs);
      state.disposeTimer.unref?.();
    }
  };
}
