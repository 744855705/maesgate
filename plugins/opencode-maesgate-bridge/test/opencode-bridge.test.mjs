/**
 * Offline & end-to-end tests for opencode-maesgate-bridge.
 *
 * All OpenCode v2 HTTP/SSE and MaesGate / local-agent endpoints are loopback mocks;
 * no external LLM request is ever made.
 */
import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

import {
  createOpenCodeAdapter,
  createOpenCodeClient,
  createOpenCodeHelperExecutor,
  startOpenCodeBridge,
} from '../src/index.js';
import { isHelperPermissionAllowed } from '../src/helper-executor.js';
import { validateAdapter } from '../../../packages/maesgate-executor-sdk/src/index.js';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const BIN = path.resolve(HERE, '..', 'bin', 'opencode-maesgate-bridge.mjs');

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(predicate, { timeout = 3000, interval = 10 } = {}) {
  const start = Date.now();
  while (Date.now() - start < timeout) {
    if (await predicate()) return true;
    await delay(interval);
  }
  return Boolean(await predicate());
}

function readBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on('data', (c) => chunks.push(c));
    req.on('end', () => {
      try { resolve(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}')); } catch { resolve({}); }
    });
  });
}

function createTempDir(t, prefix = 'opencode-bridge-test-') {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

async function createOpenCodeMock(t, { password = 'test-opencode-pw' } = {}) {
  const expectedAuth = 'Basic ' + Buffer.from(`opencode:${password}`).toString('base64');
  const state = {
    sseClients: new Set(),
    createdSessions: [],
    prompts: [],
    interrupts: [],
    archived: [],
    permissionReplies: [],
    sessionSeq: 0,
  };
  const sockets = new Set();
  const server = http.createServer(async (req, res) => {
    if (password && req.headers.authorization !== expectedAuth) {
      res.writeHead(401, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ error: 'unauthorized' }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/config') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url.startsWith('/api/event')) {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      res.write('data: {"type":"server.connected","data":{}}\n\n');
      state.sseClients.add(res);
      req.on('close', () => state.sseClients.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url.startsWith('/api/model/default')) {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ data: { id: 'deepseek-v4-pro', modelID: 'deepseek-v4-pro', providerID: 'opencode-go' } }));
      return;
    }
    if (req.method === 'GET' && req.url.startsWith('/api/model')) {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({
        data: [
          {
            id: 'deepseek-v4-pro',
            modelID: 'deepseek-v4-pro',
            providerID: 'opencode-go',
            name: 'DeepSeek V4 Pro',
            variants: [{ id: 'low' }, { id: 'high' }],
          },
          {
            id: 'gemini-3.6-flash',
            modelID: 'gemini-3.6-flash',
            providerID: 'google',
            name: 'Gemini 3.6 Flash',
          },
        ],
      }));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/session') {
      const body = await readBody(req);
      state.sessionSeq += 1;
      const id = `ses_mock_${state.sessionSeq}`;
      state.createdSessions.push({ id, body });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ data: { id, ...body } }));
      return;
    }
    const promptMatch = /^\/api\/session\/([^/]+)\/prompt$/.exec(req.url);
    if (req.method === 'POST' && promptMatch) {
      const sessionId = decodeURIComponent(promptMatch[1]);
      const body = await readBody(req);
      state.prompts.push({ sessionId, body });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ data: { id: `msg_${state.prompts.length}`, sessionID: sessionId } }));
      return;
    }
    const interruptMatch = /^\/api\/session\/([^/]+)\/interrupt/.exec(req.url);
    if (req.method === 'POST' && interruptMatch) {
      const sessionId = decodeURIComponent(interruptMatch[1]);
      state.interrupts.push(sessionId);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ interrupted: true }));
      const frame = `data: ${JSON.stringify({ type: 'session.execution.interrupted', data: { sessionID: sessionId } })}\n\n`;
      for (const client of state.sseClients) client.write(frame);
      return;
    }
    const permMatch = /^\/api\/session\/([^/]+)\/permission\/([^/]+)\/reply$/.exec(req.url);
    if (req.method === 'POST' && permMatch) {
      const body = await readBody(req);
      state.permissionReplies.push({
        sessionId: decodeURIComponent(permMatch[1]),
        requestId: decodeURIComponent(permMatch[2]),
        body,
      });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    const patchMatch = /^\/api\/session\/([^/]+)$/.exec(req.url);
    if (req.method === 'PATCH' && patchMatch) {
      const sessionId = decodeURIComponent(patchMatch[1]);
      const body = await readBody(req);
      if (body.archived === true) state.archived.push(sessionId);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ data: { id: sessionId, archived: Boolean(body.archived) } }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  server.on('connection', (sock) => {
    sockets.add(sock);
    sock.on('close', () => sockets.delete(sock));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  t.after(async () => {
    for (const r of state.sseClients) r.destroy();
    for (const s of sockets) s.destroy();
    await new Promise((resolve) => server.close(resolve));
  });
  return {
    url: `http://127.0.0.1:${server.address().port}`,
    password,
    state,
    emitEvent(type, data) {
      const frame = `data: ${JSON.stringify({ type, data })}\n\n`;
      for (const r of state.sseClients) r.write(frame);
    },
  };
}

async function createMaesGateMock(t) {
  const state = { live: new Set(), registrations: [], boundBodies: [], stateReports: [] };
  const sockets = new Set();
  const server = http.createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      res.write(': connected\n\n');
      state.live.add(res);
      req.on('close', () => state.live.delete(res));
      return;
    }
    const body = req.method === 'POST' ? await readBody(req) : null;
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') state.registrations.push(body);
    else if (req.method === 'POST' && req.url.endsWith('/session-bound')) state.boundBodies.push(body);
    else if (req.method === 'POST' && req.url.endsWith('/session-state')) state.stateReports.push(body);
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify(req.url === '/api/v1/tasks' ? { ok: true, tasks: [] } : { ok: true }));
  });
  server.on('connection', (s) => { sockets.add(s); s.on('close', () => sockets.delete(s)); });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  t.after(async () => {
    for (const r of state.live) r.destroy();
    for (const s of sockets) s.destroy();
    await new Promise((resolve) => server.close(resolve));
  });
  return {
    baseUrl: `http://127.0.0.1:${server.address().port}`,
    state,
    sendEvent(event, payload) {
      const frame = `event: ${event}\ndata: ${JSON.stringify(payload)}\n\n`;
      for (const r of state.live) r.write(frame);
    },
  };
}

test('adapter: satisfies ExecutorAdapter, lists models with variants, and handles create/steer/cancel/events', async (t) => {
  const oc = await createOpenCodeMock(t);
  const adapter = createOpenCodeAdapter({ opencodeUrl: oc.url, opencodePassword: oc.password });
  t.after(() => adapter.dispose());
  assert.equal(validateAdapter(adapter), adapter);
  assert.equal(adapter.id, 'opencode');
  assert.equal(adapter.kind, 'opencode');
  assert.deepEqual(adapter.capabilities, { autoSession: true, steer: true, interrupt: true, questionModal: false });
  await assert.rejects(() => adapter.createSession({ prompt: 'missing dir' }), /worktreePath or repoPath/);

  const models = await adapter.listModels();
  assert.equal(models.length, 2);
  assert.equal(models[0].id, 'deepseek-v4-pro');
  assert.equal(models[0].provider, 'opencode-go');
  assert.deepEqual(models[0].reasoning_efforts, ['low', 'high']);
  assert.equal(models[0].is_default, true);

  const events = [];
  adapter.subscribeEvents((ev) => events.push(ev));
  assert.ok(await waitFor(() => oc.state.sseClients.size === 1));

  const created = await adapter.createSession({
    taskId: 'T01',
    title: 'Add OpenCode',
    repoPath: '/tmp/repo',
    model: 'deepseek-v4-pro',
    modelProvider: 'opencode-go',
    reasoningEffort: 'high',
    prompt: 'implement feature',
  });
  assert.equal(created.sessionId, 'ses_mock_1');
  assert.deepEqual(oc.state.createdSessions[0].body.model, { id: 'deepseek-v4-pro', providerID: 'opencode-go', variant: 'high' });
  assert.equal(oc.state.prompts[0].body.delivery, 'queue');

  await adapter.sendMessage({ sessionId: 'ses_mock_1', message: 'adjust plan', mode: 'steer' });
  assert.equal(oc.state.prompts[1].body.delivery, 'steer');

  oc.emitEvent('session.text.delta', { sessionID: 'ses_mock_1', delta: 'Working on it' });
  oc.emitEvent('session.usage.updated', { sessionID: 'ses_mock_1', tokens: { input: 120, output: 45, reasoning: 10, cache: { read: 30, write: 0 } } });
  oc.emitEvent('permission.asked', { id: 'perm_1', sessionID: 'ses_mock_1', action: 'bash', resources: ['go test'] });
  assert.ok(await waitFor(() => events.some((e) => e.type === 'excerpt' && e.text === 'Working on it')));
  assert.ok(await waitFor(() => events.some((e) => e.type === 'usage' && e.inputTokens === 120 && e.cachedInputTokens === 30)));
  assert.ok(await waitFor(() => oc.state.permissionReplies.some((p) => p.requestId === 'perm_1' && p.body.decision === 'once')));

  assert.equal(await adapter.cancelTurn({ sessionId: 'ses_mock_1' }), true);
  assert.deepEqual(oc.state.interrupts, ['ses_mock_1']);

  await adapter.archiveSession({ sessionId: 'ses_mock_1' });
  assert.deepEqual(oc.state.archived, ['ses_mock_1']);
});

test('startOpenCodeBridge: registers models, launches task, steers, cancels, and disposes cleanly', async (t) => {
  const oc = await createOpenCodeMock(t);
  const hub = await createMaesGateMock(t);
  const dir = createTempDir(t);
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, 'opencode-token\n', 'utf8');

  const bridge = startOpenCodeBridge({
    serverUrl: hub.baseUrl,
    tokenPath,
    opencodeUrl: oc.url,
    opencodePassword: oc.password,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 5000,
    preClaim: false,
  });
  t.after(() => bridge.dispose());

  assert.ok(await waitFor(() => hub.state.live.size === 1 && hub.state.registrations.length >= 1));
  assert.equal(hub.state.registrations[0].executor_id, 'opencode');
  assert.equal(hub.state.registrations[0].kind, 'opencode');
  assert.equal(hub.state.registrations[0].models.length, 2);

  hub.sendEvent('launch_session', {
    task_id: 'T-OC-1',
    group_id: 'G-OC-1',
    title: 'OpenCode Launch',
    repo_path: '/tmp/repo',
    worktree_path: '/tmp/repo/.wt/T-OC-1',
    prompt: 'build bridge',
  });
  assert.ok(await waitFor(() => hub.state.boundBodies.length === 1));
  const sid = hub.state.boundBodies[0].session_id;
  oc.emitEvent('session.text.ended', { sessionID: sid, text: 'done!' });
  oc.emitEvent('session.execution.succeeded', { sessionID: sid });
  assert.ok(await waitFor(() => hub.state.stateReports.some((r) => r.runtime_status === 'idle')));
});

test('startOpenCodeBridge: defaults to local maesgate-agent gateway when no serverUrl is set', async (t) => {
  const oc = await createOpenCodeMock(t);
  const stateDir = createTempDir(t, 'oc-local-agent-');
  const secretPath = path.join(stateDir, 'local.secret');
  const secretValue = 'oc-local-secret-123';
  const registrations = [];
  const live = new Set();
  const sockets = new Set();

  const localAgent = http.createServer(async (req, res) => {
    assert.equal(req.headers['x-maesgate-local-secret'], secretValue);
    if (req.method === 'POST' && req.url === '/local/v1/clients/register') {
      registrations.push(await readBody(req));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, client_id: 'opencode', hub_status: 'unbound' }));
      return;
    }
    if (req.method === 'GET' && /^\/local\/v1\/clients\/[^/]+\/events/.test(req.url)) {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      res.write(': connected\n\n');
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ok: true }));
  });
  localAgent.on('connection', (s) => { sockets.add(s); s.on('close', () => sockets.delete(s)); });
  await new Promise((resolve) => localAgent.listen(0, '127.0.0.1', resolve));
  const port = localAgent.address().port;
  t.after(async () => {
    for (const r of live) r.destroy();
    for (const s of sockets) s.destroy();
    await new Promise((resolve) => localAgent.close(resolve));
  });

  fs.writeFileSync(secretPath, `${secretValue}\n`, { mode: 0o600 });
  fs.writeFileSync(path.join(stateDir, 'daemon.json'), JSON.stringify({
    pid: process.pid,
    port,
    url: `http://127.0.0.1:${port}`,
    secret_path: secretPath,
  }), 'utf8');

  const bridge = startOpenCodeBridge({
    opencodeUrl: oc.url,
    opencodePassword: oc.password,
    reconnectBaseMs: 15,
    reconnectMaxMs: 30,
    heartbeatMs: 5000,
    preClaim: false,
    env: { ...process.env, MAESGATE_URL: '', MAESGATE_AGENT_STATE_DIR: stateDir },
  });
  t.after(() => bridge.dispose());

  assert.ok(await waitFor(() => registrations.length >= 1 && live.size >= 1));
  assert.equal(registrations[0].client_id, 'opencode');
  assert.equal(registrations[0].host, 'opencode');
  assert.equal(registrations[0].role, 'executor');
});

test('OpenCodeHelperExecutor: enforces readonly guard, collects trace/usage, and archives session', async (t) => {
  assert.equal(isHelperPermissionAllowed('readonly', 'read', ['src/index.js']), true);
  assert.equal(isHelperPermissionAllowed('readonly', 'write', ['src/index.js']), false);
  assert.equal(isHelperPermissionAllowed('readonly', 'read', ['.env']), false);
  assert.equal(isHelperPermissionAllowed('readonly', 'bash', ['rm -rf /tmp/x']), false);

  const oc = await createOpenCodeMock(t);
  const client = createOpenCodeClient({ serverUrl: oc.url, password: oc.password });
  t.after(() => client.close());
  await client.ensureReady();
  assert.ok(await waitFor(() => oc.state.sseClients.size === 1));

  const helper = createOpenCodeHelperExecutor({ executorId: 'opencode', client });
  const runPromise = helper.execute({
    runId: 'hlp_oc_1',
    kind: 'inspect',
    execMode: 'readonly',
    repoPath: '/tmp/repo',
    prompt: 'inspect server.go',
  });

  assert.ok(await waitFor(() => oc.state.createdSessions.length === 1));
  const sid = oc.state.createdSessions[0].id;
  oc.emitEvent('permission.asked', { id: 'p_deny', sessionID: sid, action: 'edit', resources: ['a.go'] });
  oc.emitEvent('permission.asked', { id: 'p_ok', sessionID: sid, action: 'read', resources: ['server.go'] });
  oc.emitEvent('session.reasoning.delta', { sessionID: sid, delta: 'checking handlers' });
  oc.emitEvent('session.tool.called', { sessionID: sid, id: 'tc_1', native: { name: 'read' }, input: { filePath: 'server.go' } });
  oc.emitEvent('session.tool.success', { sessionID: sid, id: 'tc_1', content: [{ text: 'package server' }] });
  oc.emitEvent('session.text.delta', { sessionID: sid, delta: 'Found route handler.' });
  oc.emitEvent('session.usage.updated', { sessionID: sid, tokens: { input: 200, output: 50, reasoning: 20, cache: { read: 10, write: 0 } } });
  oc.emitEvent('session.execution.succeeded', { sessionID: sid });

  const result = await runPromise;
  assert.equal(result.status, 'ok');
  assert.equal(result.answer, 'Found route handler.');
  assert.equal(result.thinking, 'checking handlers');
  assert.equal(result.accessedFiles.length, 1);
  assert.equal(result.accessedFiles[0].path, 'server.go');
  assert.equal(result.usage.inputTokens, 200);
  assert.ok(await waitFor(() => oc.state.archived.includes(sid)));
  assert.ok(oc.state.permissionReplies.some((r) => r.requestId === 'p_deny' && r.body.decision === 'reject'));
  assert.ok(oc.state.permissionReplies.some((r) => r.requestId === 'p_ok' && r.body.decision === 'once'));
});

test('CLI: --help, --dry-run, and bad options behave cleanly', () => {
  const help = spawnSync(process.execPath, [BIN, '--help'], { encoding: 'utf8' });
  assert.equal(help.status, 0, help.stderr);
  assert.match(help.stdout, /--opencode-bin/);
  assert.match(help.stdout, /--opencode-url/);

  const dry = spawnSync(process.execPath, [BIN, '--dry-run', '--executor-id', 'opencode-1', '--opencode-url', 'http://127.0.0.1:4096'], { encoding: 'utf8' });
  assert.equal(dry.status, 0, dry.stderr);
  const parsed = JSON.parse(dry.stdout);
  assert.equal(parsed.ok, true);
  assert.equal(parsed.executor_id, 'opencode-1');
  assert.equal(parsed.opencode_url, 'http://127.0.0.1:4096');

  const bad = spawnSync(process.execPath, [BIN, '--dry-run', '--permission-mode', 'invalid'], { encoding: 'utf8' });
  assert.equal(bad.status, 2);
});
