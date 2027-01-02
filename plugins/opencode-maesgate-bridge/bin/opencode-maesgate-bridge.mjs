#!/usr/bin/env node
/**
 * CLI & background daemon entrypoint for opencode-maesgate-bridge
 * (MaesGate ExecutorAdapter over OpenCode v2 HTTP/SSE API).
 *
 * Subcommands:
 *   up [options]       Start detached background daemon (idempotent)
 *   down [options]     Stop background daemon cleanly
 *   status [options]   Check daemon process & registration status
 *   run [options]      Run in foreground (default when no subcommand is given)
 */
import fs from 'node:fs';
import http from 'node:http';
import https from 'node:https';
import os from 'node:os';
import path from 'node:path';
import process from 'node:process';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { resolveLocalAgentConfig } from '../../../packages/maesgate-executor-sdk/src/index.js';
import { createOpenCodeAdapter, resolveTokenPath, startOpenCodeBridge } from '../src/index.js';

const THIS_FILE = fileURLToPath(import.meta.url);
const SUBCOMMANDS = new Set(['up', 'down', 'status', 'run']);

const USAGE = `opencode-maesgate-bridge — MaesGate OpenCode Client Executor Bridge

Usage:
  opencode-maesgate-bridge [up|down|status|run] [options]

Subcommands:
  up                          Start background daemon and register OpenCode executor online
  down                        Stop running background daemon cleanly
  status                      Print daemon PID liveness and registration status
  run                         Run in foreground (default when omitted)

Options:
  --executor-id <id>          Registered executor ID (default: MAESGATE_EXECUTOR_ID or "opencode")
  --display-name <name>       Human-readable display name (default: "OpenCode Client")
  --opencode-bin <path>       OpenCode CLI binary (default: "opencode")
  --opencode-url <url>        Optional existing OpenCode server URL (default: managed private server)
  --opencode-password <pw>    Optional OpenCode server Basic-auth password (or OPENCODE_SERVER_PASSWORD)
  --permission-mode <mode>    Formal task permission mode: auto | ask (default: "auto")
  --server-url <url>          Optional direct MaesGate Hub URL override (default: local maesgate-agent)
  --token-path <path>         Node token path for direct Hub override
  --no-preflight              Skip startup OpenCode server preflight check
  --dry-run                   Print resolved JSON options and exit without connecting
  -h, --help                  Show this help message
`;

function resolveMaesGateHome() {
  const envHome = String(process.env.MAESGATE_HOME || '').trim();
  if (envHome) {
    if (envHome === '~') return os.homedir();
    if (envHome.startsWith('~/') || envHome.startsWith('~\\')) {
      return path.join(os.homedir(), envHome.slice(2));
    }
    return path.resolve(envHome);
  }
  return path.join(os.homedir(), '.maesgate');
}

function daemonFiles(executorId) {
  const home = resolveMaesGateHome();
  const safeId = String(executorId || 'opencode').replace(/[^a-zA-Z0-9._-]+/g, '_');
  const stem = safeId === 'opencode' ? 'opencode-bridge' : `opencode-bridge-${safeId}`;
  return {
    home,
    stateFile: path.join(home, `${stem}.json`),
    logFile: path.join(home, `${stem}.log`),
  };
}

function isPidAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return err && err.code === 'EPERM';
  }
}

function readDaemonState(stateFile) {
  try {
    const parsed = JSON.parse(fs.readFileSync(stateFile, 'utf8'));
    return parsed && typeof parsed === 'object' ? parsed : null;
  } catch {
    return null;
  }
}

function writeDaemonState(stateFile, state) {
  fs.mkdirSync(path.dirname(stateFile), { recursive: true });
  const tmp = `${stateFile}.tmp.${process.pid}`;
  fs.writeFileSync(tmp, `${JSON.stringify(state, null, 2)}\n`, { mode: 0o600 });
  fs.renameSync(tmp, stateFile);
}

function removeDaemonState(stateFile, expectedPid) {
  try {
    if (expectedPid) {
      const cur = readDaemonState(stateFile);
      if (cur && cur.pid && cur.pid !== expectedPid) return;
    }
    fs.unlinkSync(stateFile);
  } catch { /* ignore */ }
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function fetchLocalAgentClientStatus(executorId) {
  const cfg = resolveLocalAgentConfig({ env: process.env });
  if (!cfg || !cfg.url) return Promise.resolve('waiting_local_agent');
  return new Promise((resolve) => {
    let parsedUrl;
    try {
      parsedUrl = new URL(`${cfg.url}/api/v1/overview`);
    } catch {
      resolve(null);
      return;
    }
    const mod = parsedUrl.protocol === 'https:' ? https : http;
    const req = mod.request(parsedUrl, { method: 'GET', headers: { Accept: 'application/json' }, timeout: 2000 }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => {
        try {
          const body = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}');
          const list = Array.isArray(body.online_clients) ? body.online_clients : [];
          const found = list.find((c) => c && (c.id === executorId || c.agent_id === executorId));
          resolve(found ? String(found.state || 'online') : 'unregistered');
        } catch {
          resolve(null);
        }
      });
    });
    req.on('timeout', () => { req.destroy(); resolve(null); });
    req.on('error', () => resolve(null));
    req.end();
  });
}

function fetchRegisteredStatus(serverUrl, tokenPath, executorId) {
  if (!serverUrl) return fetchLocalAgentClientStatus(executorId);
  return new Promise((resolve) => {
    let token = '';
    try {
      token = fs.readFileSync(tokenPath, 'utf8').trim();
    } catch {
      resolve(null);
      return;
    }
    let parsedUrl;
    try {
      parsedUrl = new URL(`${serverUrl}/api/v1/executors`);
    } catch {
      resolve(null);
      return;
    }
    const mod = parsedUrl.protocol === 'https:' ? https : http;
    const req = mod.request(parsedUrl, {
      method: 'GET',
      headers: { Authorization: `Bearer ${token}`, Accept: 'application/json' },
      timeout: 2000,
    }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => {
        try {
          const body = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}');
          const list = Array.isArray(body.executors) ? body.executors : [];
          const found = list.find((e) => e && e.executor_id === executorId);
          resolve(found ? String(found.status || 'unknown') : 'unregistered');
        } catch {
          resolve(null);
        }
      });
    });
    req.on('timeout', () => { req.destroy(); resolve(null); });
    req.on('error', () => resolve(null));
    req.end();
  });
}

function parseArgs(argv) {
  const opts = {
    command: 'run',
    executorId: process.env.MAESGATE_EXECUTOR_ID || 'opencode',
    displayName: 'OpenCode Client',
    opencodeBin: 'opencode',
    opencodeUrl: process.env.OPENCODE_SERVER_URL || '',
    opencodePassword: process.env.OPENCODE_SERVER_PASSWORD || '',
    permissionMode: 'auto',
    serverUrl: process.env.MAESGATE_URL || '',
    tokenPath: undefined,
    preflight: true,
    dryRun: false,
    help: false,
    internalDaemon: false,
  };

  let startIndex = 0;
  if (argv.length > 0 && !argv[0].startsWith('-')) {
    if (!SUBCOMMANDS.has(argv[0])) throw new Error(`unknown subcommand: ${argv[0]}`);
    opts.command = argv[0];
    startIndex = 1;
  }

  for (let i = startIndex; i < argv.length; i += 1) {
    const arg = argv[i];
    const nextValue = () => {
      if (i + 1 >= argv.length) throw new Error(`missing value for ${arg}`);
      i += 1;
      return argv[i];
    };
    switch (arg) {
      case '-h':
      case '--help':
        opts.help = true;
        break;
      case '--dry-run':
        opts.dryRun = true;
        break;
      case '--internal-daemon':
        opts.internalDaemon = true;
        break;
      case '--executor-id':
        opts.executorId = nextValue();
        break;
      case '--display-name':
        opts.displayName = nextValue();
        break;
      case '--opencode-bin':
        opts.opencodeBin = nextValue();
        break;
      case '--opencode-url':
        opts.opencodeUrl = nextValue();
        break;
      case '--opencode-password':
        opts.opencodePassword = nextValue();
        break;
      case '--permission-mode':
        opts.permissionMode = nextValue();
        break;
      case '--server-url':
        opts.serverUrl = nextValue();
        break;
      case '--token-path':
        opts.tokenPath = nextValue();
        break;
      case '--no-preflight':
        opts.preflight = false;
        break;
      default:
        throw new Error(`unknown option: ${arg}`);
    }
  }

  if (!opts.help) {
    if (opts.serverUrl) {
      const u = opts.serverUrl.trim();
      if (!/^https?:\/\//i.test(u)) throw new Error(`--server-url must be an http(s) URL, got: ${u}`);
      opts.serverUrl = u.replace(/\/+$/, '');
    }
    if (opts.opencodeUrl) {
      const u = opts.opencodeUrl.trim();
      if (!/^https?:\/\//i.test(u)) throw new Error(`--opencode-url must be an http(s) URL, got: ${u}`);
      opts.opencodeUrl = u.replace(/\/+$/, '');
    }
    if (opts.permissionMode !== 'auto' && opts.permissionMode !== 'ask') {
      throw new Error(`--permission-mode must be auto or ask, got: ${opts.permissionMode}`);
    }
  }
  return opts;
}

async function handleUp(opts, resolvedTokenPath) {
  const { home, stateFile, logFile } = daemonFiles(opts.executorId);
  const existing = readDaemonState(stateFile);
  if (existing && isPidAlive(existing.pid)) {
    const reg = await fetchRegisteredStatus(opts.serverUrl, resolvedTokenPath, opts.executorId);
    process.stdout.write(`${JSON.stringify({
      ok: true,
      started: false,
      running: true,
      pid: existing.pid,
      executor_id: opts.executorId,
      display_name: existing.display_name || opts.displayName,
      server_url: existing.server_url || opts.serverUrl,
      state_file: stateFile,
      log_file: existing.log_file || logFile,
      registered_status: reg,
    }, null, 2)}\n`);
    return;
  }

  fs.mkdirSync(home, { recursive: true });
  const logFd = fs.openSync(logFile, 'a');
  const childArgs = [
    THIS_FILE,
    'run',
    '--internal-daemon',
    '--executor-id', opts.executorId,
    '--display-name', opts.displayName,
    '--opencode-bin', opts.opencodeBin,
    '--permission-mode', opts.permissionMode,
    '--token-path', resolvedTokenPath,
  ];
  if (opts.opencodeUrl) childArgs.push('--opencode-url', opts.opencodeUrl);
  if (opts.serverUrl) childArgs.push('--server-url', opts.serverUrl);
  if (!opts.preflight) childArgs.push('--no-preflight');
  const childEnv = { ...process.env };
  if (opts.opencodePassword) childEnv.OPENCODE_SERVER_PASSWORD = opts.opencodePassword;

  const child = spawn(process.execPath, childArgs, {
    detached: true,
    windowsHide: true,
    stdio: ['ignore', logFd, logFd],
    env: childEnv,
  });
  fs.closeSync(logFd);
  child.unref();

  writeDaemonState(stateFile, {
    pid: child.pid,
    executor_id: opts.executorId,
    display_name: opts.displayName,
    opencode_bin: opts.opencodeBin,
    opencode_url: opts.opencodeUrl,
    permission_mode: opts.permissionMode,
    server_url: opts.serverUrl,
    token_path: resolvedTokenPath,
    log_file: logFile,
    started_at: new Date().toISOString(),
  });

  const deadline = Date.now() + 8000;
  let reg = null;
  while (Date.now() < deadline) {
    await sleep(150);
    if (!isPidAlive(child.pid)) {
      removeDaemonState(stateFile, child.pid);
      let tail = '';
      try {
        tail = fs.readFileSync(logFile, 'utf8').trim().split(/\r?\n/).slice(-10).join('\n');
      } catch { /* ignore */ }
      process.stderr.write(`error: opencode-maesgate-bridge daemon exited early; see log: ${logFile}\n${tail ? `${tail}\n` : ''}`);
      process.exit(1);
    }
    reg = await fetchRegisteredStatus(opts.serverUrl, resolvedTokenPath, opts.executorId);
    if (reg === 'online' || reg === 'unbound' || reg === 'pending_approval') break;
  }

  process.stdout.write(`${JSON.stringify({
    ok: true,
    started: true,
    running: true,
    pid: child.pid,
    executor_id: opts.executorId,
    display_name: opts.displayName,
    server_url: opts.serverUrl,
    state_file: stateFile,
    log_file: logFile,
    registered_status: reg,
  }, null, 2)}\n`);
}

async function handleDown(opts) {
  const { stateFile } = daemonFiles(opts.executorId);
  const existing = readDaemonState(stateFile);
  if (!existing || !isPidAlive(existing.pid)) {
    removeDaemonState(stateFile);
    process.stdout.write(`${JSON.stringify({
      ok: true,
      stopped: false,
      running: false,
      pid: existing?.pid || 0,
      executor_id: opts.executorId,
    }, null, 2)}\n`);
    return;
  }
  const pid = existing.pid;
  try { process.kill(pid, 'SIGTERM'); } catch { /* ignore */ }
  const deadline = Date.now() + 3000;
  while (Date.now() < deadline && isPidAlive(pid)) {
    await sleep(80);
  }
  if (isPidAlive(pid)) {
    try { process.kill(pid, 'SIGKILL'); } catch { /* ignore */ }
    await sleep(100);
  }
  removeDaemonState(stateFile, pid);
  process.stdout.write(`${JSON.stringify({
    ok: true,
    stopped: true,
    running: false,
    pid,
    executor_id: opts.executorId,
  }, null, 2)}\n`);
}

async function handleStatus(opts, resolvedTokenPath) {
  const { stateFile, logFile } = daemonFiles(opts.executorId);
  const existing = readDaemonState(stateFile);
  const running = Boolean(existing && isPidAlive(existing.pid));
  const serverUrl = existing?.server_url || opts.serverUrl;
  const reg = await fetchRegisteredStatus(serverUrl, resolvedTokenPath, opts.executorId);
  process.stdout.write(`${JSON.stringify({
    ok: true,
    running,
    pid: running ? existing.pid : 0,
    executor_id: opts.executorId,
    display_name: existing?.display_name || opts.displayName,
    server_url: serverUrl,
    state_file: stateFile,
    log_file: existing?.log_file || logFile,
    started_at: running ? existing.started_at : '',
    registered_status: reg,
  }, null, 2)}\n`);
}

async function main() {
  let opts;
  try {
    opts = parseArgs(process.argv.slice(2));
  } catch (err) {
    process.stderr.write(`error: ${err instanceof Error ? err.message : String(err)}\n`);
    process.exit(2);
  }
  if (opts.help) {
    process.stdout.write(USAGE);
    process.exit(0);
  }

  const resolvedTokenPath = resolveTokenPath(opts.tokenPath);
  if (opts.dryRun) {
    const { stateFile, logFile } = daemonFiles(opts.executorId);
    process.stdout.write(`${JSON.stringify({
      ok: true,
      dry_run: true,
      command: opts.command,
      executor_id: opts.executorId,
      display_name: opts.displayName,
      opencode_bin: opts.opencodeBin,
      opencode_url: opts.opencodeUrl,
      permission_mode: opts.permissionMode,
      server_url: opts.serverUrl,
      token_path: resolvedTokenPath,
      preflight: opts.preflight,
      state_file: stateFile,
      log_file: logFile,
    }, null, 2)}\n`);
    process.exit(0);
  }

  if (opts.command === 'up') { await handleUp(opts, resolvedTokenPath); return; }
  if (opts.command === 'down') { await handleDown(opts); return; }
  if (opts.command === 'status') { await handleStatus(opts, resolvedTokenPath); return; }

  const { stateFile, logFile } = daemonFiles(opts.executorId);
  if (opts.internalDaemon) {
    writeDaemonState(stateFile, {
      pid: process.pid,
      executor_id: opts.executorId,
      display_name: opts.displayName,
      opencode_bin: opts.opencodeBin,
      opencode_url: opts.opencodeUrl,
      permission_mode: opts.permissionMode,
      server_url: opts.serverUrl,
      token_path: resolvedTokenPath,
      log_file: logFile,
      started_at: new Date().toISOString(),
    });
  }

  const logger = {
    info: (msg) => process.stdout.write(`[${new Date().toISOString()}] INFO ${msg}\n`),
    warn: (msg) => process.stderr.write(`[${new Date().toISOString()}] WARN ${msg}\n`),
    error: (msg) => process.stderr.write(`[${new Date().toISOString()}] ERROR ${msg}\n`),
    debug: () => {},
  };

  const adapter = createOpenCodeAdapter({
    executorId: opts.executorId,
    displayName: opts.displayName,
    opencodeBin: opts.opencodeBin,
    opencodeUrl: opts.opencodeUrl,
    opencodePassword: opts.opencodePassword,
    permissionMode: opts.permissionMode,
    logger,
  });

  if (opts.preflight) {
    try {
      const probe = await adapter.preflight();
      logger.info(`[opencode-maesgate-bridge] preflight ok (${probe.url})`);
    } catch (err) {
      logger.error(`[opencode-maesgate-bridge] preflight failed (${err instanceof Error ? err.message : String(err)}); refusing to register online`);
      await adapter.dispose();
      if (opts.internalDaemon) removeDaemonState(stateFile, process.pid);
      process.exit(1);
    }
  }

  const bridge = startOpenCodeBridge({
    adapter,
    localAgent: !opts.serverUrl,
    executorId: opts.executorId,
    displayName: opts.displayName,
    serverUrl: opts.serverUrl,
    tokenPath: resolvedTokenPath,
    logger,
  });

  const shutdown = async () => {
    try {
      await bridge.dispose();
    } finally {
      if (opts.internalDaemon) removeDaemonState(stateFile, process.pid);
      process.exit(0);
    }
  };
  process.once('SIGINT', () => { void shutdown(); });
  process.once('SIGTERM', () => { void shutdown(); });
}

main().catch((err) => {
  process.stderr.write(`fatal: ${err instanceof Error ? err.message : String(err)}\n`);
  process.exit(1);
});
