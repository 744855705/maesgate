import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import {
  buildManagedSessionPrompt,
  createBridgeRuntime,
  normalizePreClaimContext,
  resolveManagedSessionMode,
  resolveTokenPath,
  validateAdapter,
} from '../src/index.js';

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(predicate, { timeout = 3000, interval = 10 } = {}) {
  const startedAt = Date.now();
  while (Date.now() - startedAt < timeout) {
    if (await predicate()) return true;
    await delay(interval);
  }
  return Boolean(await predicate());
}

function readBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on('data', (chunk) => chunks.push(chunk));
    req.on('end', () => {
      try {
        resolve(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}'));
      } catch (err) {
        resolve({});
      }
    });
  });
}

async function createServer(handler) {
  const sockets = new Set();
  const server = http.createServer(handler);
  server.on('connection', (socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  return {
    baseUrl: `http://127.0.0.1:${server.address().port}`,
    async close() {
      for (const socket of sockets) socket.destroy();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

function writeSseHead(res) {
  res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
  res.write(': connected\n\n');
}

function writeSseEvent(res, event, payload) {
  res.write(`event: ${event}\ndata: ${JSON.stringify(payload)}\n\n`);
}

function tempTokenDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'maesgate-executor-sdk-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function writeToken(dir, value = 'sdk-test-token') {
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, `${value}\n`, 'utf8');
  return tokenPath;
}

function makeAdapter(options = {}) {
  const calls = { create: [], send: [], cancel: [], disposeSession: [], managed: [], order: [] };
  const emitter = { emit: null, unsubscribed: 0 };
  const adapter = {
    id: options.id ?? 'mock-exec',
    displayName: options.displayName ?? 'Mock Executor',
    kind: options.kind ?? 'mock',
    capabilities: options.capabilities ?? { autoSession: true, steer: true, interrupt: true, questionModal: false },
    async createSession(req) {
      calls.create.push(req);
      calls.order.push('create');
      if (options.createSession) return options.createSession(req);
      return { sessionId: options.sessionId ?? 'sess-mock-1' };
    },
    async sendMessage(req) {
      calls.send.push(req);
      calls.order.push('send');
      if (options.sendMessage) return options.sendMessage(req);
      return true;
    },
    async cancelTurn(req) {
      calls.cancel.push(req);
      calls.order.push('cancel');
      if (options.cancelTurn) return options.cancelTurn(req);
      return true;
    },
    subscribeEvents(emit) {
      emitter.emit = emit;
      return () => {
        emitter.emit = null;
        emitter.unsubscribed += 1;
      };
    },
    onManagedSessionChange(sessionId, taskId) {
      calls.managed.push([sessionId, taskId]);
    },
  };
  if (options.disposeSession) {
    adapter.disposeSession = async (req) => {
      calls.disposeSession.push(req);
      return options.disposeSession(req);
    };
  }
  return { adapter, calls, emitter };
}

async function createMaesGateMock(t, options = {}) {
  const state = {
    live: new Set(),
    connections: [],
    registrations: [],
    launcherUrls: [],
    tasksFetches: 0,
    stateReports: [],
    leaseBodies: [],
    boundBodies: [],
    registerAttempts: 0,
  };
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      state.launcherUrls.push(req.url);
      writeSseHead(res);
      state.live.add(res);
      state.connections.push(res);
      req.on('close', () => state.live.delete(res));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      state.registerAttempts += 1;
      if (options.registerStatus) {
        res.writeHead(options.registerStatus, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: false }));
        return;
      }
      const body = await readBody(req);
      state.registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      state.tasksFetches += 1;
      const tasks = typeof options.tasks === 'function' ? options.tasks() : (options.tasks ?? []);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/launch-lease')) {
      const body = await readBody(req);
      state.leaseBodies.push({ url: req.url, body });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-bound')) {
      const body = await readBody(req);
      state.boundBodies.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-state')) {
      const body = await readBody(req);
      state.stateReports.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (options.onRequest) {
      const body = req.method === 'POST' ? await readBody(req) : undefined;
      if (await options.onRequest(req, res, body, state)) return;
    }
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end('{}');
  });
  t.after(() => server.close());
  return { baseUrl: server.baseUrl, state };
}

function mountRuntime(t, adapter, config = {}) {
  const runtime = createBridgeRuntime(adapter, {
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 5000,
    preClaim: false,
    ...config,
  });
  t.after(() => runtime.dispose());
  runtime.start();
  return runtime;
}

test('validateAdapter rejects malformed contracts and accepts a complete adapter', () => {
  const { adapter } = makeAdapter();
  assert.equal(validateAdapter(adapter), adapter);
  const cases = [
    [null, /must be an object/],
    [42, /must be an object/],
    [{ ...adapter, id: '' }, /id must be a non-empty string/],
    [{ ...adapter, displayName: '   ' }, /displayName must be a non-empty string/],
    [{ ...adapter, kind: 7 }, /kind must be a non-empty string/],
    [{ ...adapter, capabilities: null }, /capabilities must be an object/],
    [{ ...adapter, capabilities: { ...adapter.capabilities, steer: 'yes' } }, /capabilities.steer must be a boolean/],
    [{ ...adapter, createSession: undefined }, /createSession must be a function/],
    [{ ...adapter, sendMessage: 'nope' }, /sendMessage must be a function/],
    [{ ...adapter, cancelTurn: null }, /cancelTurn must be a function/],
    [{ ...adapter, subscribeEvents: {} }, /subscribeEvents must be a function/],
    [{ ...adapter, disposeSession: 'nope' }, /disposeSession must be a function when provided/],
    [{ ...adapter, handleQuestion: 'nope' }, /handleQuestion must be a function when provided/],
    [{ ...adapter, onManagedSessionChange: 'nope' }, /onManagedSessionChange must be a function when provided/],
  ];
  for (const [candidate, pattern] of cases) {
    assert.throws(() => validateAdapter(candidate), pattern);
  }
});

test('resolveTokenPath expands ~ and rebases the default root onto MAESGATE_HOME', () => {
  const home = os.homedir();
  assert.equal(resolveTokenPath('~/.maesgate/executor.token', {}), path.join(home, '.maesgate', 'executor.token'));
  assert.equal(
    resolveTokenPath('~/.maesgate/executor.token', { MAESGATE_HOME: '/opt/maesgate' }),
    path.resolve('/opt/maesgate', 'executor.token'),
  );
  assert.equal(resolveTokenPath('/tmp/custom.token', { MAESGATE_HOME: '/opt/maesgate' }), path.resolve('/tmp/custom.token'));
});

test('runtime registers executor first, subscribes with executor_id and exposes capabilities', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter } = makeAdapter({
    id: 'mock-exec',
    displayName: 'Mock Executor',
    kind: 'mock',
    capabilities: { autoSession: true, steer: true, interrupt: false, questionModal: true },
  });
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });

  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.registrations.length >= 1 && mock.state.tasksFetches >= 1));
  const { git_identity: gitIdentity, hostname, ...registered } = mock.state.registrations[0];
  assert.equal(typeof gitIdentity?.configured, 'boolean');
  assert.equal(hostname, os.hostname().trim() || undefined);
  assert.deepEqual(registered, {
    executor_id: 'mock-exec',
    display_name: 'Mock Executor',
    kind: 'mock',
    capabilities: { auto_session: true, steer: true, interrupt: false, question_modal: true },
  });
  assert.equal(mock.state.launcherUrls[0], '/api/v1/events/launcher?executor_id=mock-exec');
  assert.equal(mock.state.tasksFetches, 1);
  assert.equal(runtime.isManagedSession('anything'), false);
});

test('legacy servers returning 404 on executor registration are tolerated silently', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const warnings = [];
  const mock = await createMaesGateMock(t, { registerStatus: 404 });
  const { adapter } = makeAdapter();
  mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    logger: { warn: (message) => warnings.push(message) },
  });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.equal(mock.state.registerAttempts, 1);
  assert.ok(warnings.every((line) => !line.includes('registration')), '404 registration must not surface as a warning');
});

test('launch_session leases with executor_id, creates the session and posts session-bound', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter, calls } = makeAdapter({ sessionId: 'sess-launched-1' });
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-LAUNCH',
      group_id: 'G-LAUNCH',
      title: 'Launch Test',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-LAUNCH',
      prompt: 'do the work',
    });
  }
  assert.ok(await waitFor(() => mock.state.leaseBodies.length === 1 && mock.state.boundBodies.length === 1 && calls.managed.length === 1));

  const lease = mock.state.leaseBodies[0];
  assert.equal(lease.url, '/api/v1/tasks/T-LAUNCH/launch-lease');
  assert.equal(lease.body.executor_id, 'mock-exec');
  assert.ok(typeof lease.body.instance_id === 'string' && lease.body.instance_id.length > 0);
  assert.deepEqual(calls.create[0], {
    taskId: 'T-LAUNCH',
    groupId: 'G-LAUNCH',
    title: 'Launch Test',
    repoPath: '/tmp/repo',
    worktreePath: '/tmp/repo/.worktrees/T-LAUNCH',
    prompt: 'do the work',
  });
  assert.deepEqual(mock.state.boundBodies[0], {
    session_id: 'sess-launched-1',
    instance_id: lease.body.instance_id,
  });
  assert.deepEqual(calls.managed, [['sess-launched-1', 'T-LAUNCH']]);
  assert.equal(calls.send.length, 0, 'createSession owns the initial prompt; runtime only delivers wake messages');
});

test('wake_session uses steer normally, cancels before send on interrupt, and tolerates a cold cancel error', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  let cancelThrows = false;
  const { adapter, calls } = makeAdapter({
    cancelTurn: () => {
      if (cancelThrows) throw new Error('session/not-found');
    },
  });
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-WAKE',
      session_id: 'sess-wake-1',
      message: 'adjust now',
    });
  }
  assert.ok(await waitFor(() => calls.send.length === 1));
  assert.deepEqual(calls.send[0], { sessionId: 'sess-wake-1', message: 'adjust now', mode: 'steer' });
  assert.equal(calls.cancel.length, 0, 'ordinary steer wake must not cancel an active turn');

  const orderBeforeInterrupt = calls.order.length;
  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-WAKE',
      session_id: 'sess-wake-1',
      interrupt: true,
      message: 'stop and fix',
    });
  }
  assert.ok(await waitFor(() => calls.send.length === 2));
  assert.deepEqual(calls.order.slice(orderBeforeInterrupt), ['cancel', 'send']);
  assert.deepEqual(calls.send[1], { sessionId: 'sess-wake-1', message: 'stop and fix', mode: 'steer' });

  cancelThrows = true;
  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-WAKE',
      session_id: 'sess-wake-1',
      interrupt: true,
      prompt_mode: 'queue',
      message: 'cold interrupt still prompts',
    });
  }
  assert.ok(await waitFor(() => calls.send.length === 3));
  assert.deepEqual(calls.send[2], { sessionId: 'sess-wake-1', message: 'cold interrupt still prompts', mode: 'queue' });
  assert.equal(calls.cancel.length, 2);
});

test('cancel_session preempts the serial launch queue without prompting', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  let releaseCreate;
  const createGate = new Promise((resolve) => {
    releaseCreate = resolve;
  });
  t.after(() => releaseCreate());
  const { adapter, calls } = makeAdapter({
    async createSession() {
      await createGate;
      return { sessionId: 'sess-late' };
    },
  });
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-BLOCKED',
      worktree_path: '/tmp/wt-blocked',
      title: 'Blocked',
      prompt: 'go',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1), 'launch handler should be blocked inside createSession');

  for (const res of mock.state.live) {
    writeSseEvent(res, 'cancel_session', { session_id: 'sess-preempt', reason: 'emergency' });
  }
  assert.ok(await waitFor(() => calls.cancel.length === 1));
  assert.deepEqual(calls.cancel[0], { sessionId: 'sess-preempt' });
  assert.equal(calls.send.length, 0, 'cancel_session must never send a prompt');
  assert.equal(mock.state.boundBodies.length, 0, 'blocked launch must not bind a session before createSession resolves');

  releaseCreate();
  assert.ok(await waitFor(() => mock.state.boundBodies.length === 1));
});

test('remove_managed detaches the session, stops heartbeats and disposes the session', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t, {
    tasks: () => [{ task_id: 'T-HB', status: 'in_progress', session_id: 'sess-hb' }],
  });
  const { adapter, calls, emitter } = makeAdapter({
    disposeSession: async () => {},
  });
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, heartbeatMs: 25 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-hb')));

  emitter.emit({ type: 'status', sessionId: 'sess-hb', status: 'running' });
  assert.ok(await waitFor(() => mock.state.stateReports.length >= 1));
  assert.ok(await waitFor(() => calls.managed.some(([sid]) => sid === 'sess-hb')));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'cancel_session', {
      task_id: 'T-HB',
      session_id: 'sess-hb',
      reason: 'task cancelled',
      remove_managed: true,
    });
  }
  assert.ok(await waitFor(() => calls.managed.some(([sid, taskId]) => sid === 'sess-hb' && taskId === null)));
  assert.ok(await waitFor(() => calls.disposeSession.length === 1));
  assert.equal(runtime.isManagedSession('sess-hb'), false);
  await delay(20);
  const stableCount = mock.state.stateReports.length;
  await delay(110);
  assert.equal(mock.state.stateReports.length, stableCount, 'remove_managed must stop heartbeat reports immediately');
});

test('reconnect re-registers and immediately re-reports already-running sessions', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t, {
    tasks: () => [{ task_id: 'T-RECONNECT', status: 'in_progress', session_id: 'sess-reconnect' }],
  });
  const { adapter, emitter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    heartbeatMs: 60000,
  });

  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-reconnect')));
  emitter.emit({ type: 'status', sessionId: 'sess-reconnect', status: 'running' });
  assert.ok(await waitFor(() => mock.state.stateReports.length >= 1));
  const beforeReconnect = mock.state.stateReports.length;

  mock.state.connections[0].destroy();
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.connections.length >= 2 && mock.state.tasksFetches >= 2));
  assert.ok(
    await waitFor(
      () => mock.state.stateReports.slice(beforeReconnect).some((report) => report.session_id === 'sess-reconnect' && report.runtime_status === 'running'),
      { timeout: 2000 },
    ),
    'reconnect must re-report running sessions without waiting for the 60s heartbeat',
  );
  assert.ok(mock.state.registrations.length >= 2, 'each subscription attempt registers before connecting');
});

test('question interception polls managed sessions and passes unmanaged sessions through without telemetry', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  let questionMode = 'json';
  let pollCount = 0;
  const questions = [{ id: 'q1', question: 'Use A?' }];
  const mock = await createMaesGateMock(t, {
    tasks: () => [{ task_id: 'T-QUESTIONS', status: 'in_progress', session_id: 'sess-q' }],
    async onRequest(req, res, body, state) {
      if (req.method === 'POST' && req.url === '/api/v1/tasks/T-QUESTIONS/questions') {
        state.questionPosts = state.questionPosts ?? [];
        state.questionPosts.push(body);
        res.writeHead(201, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-1', status: 'pending' } }));
        return true;
      }
      if (req.method === 'GET' && req.url === '/api/v1/tasks/T-QUESTIONS/questions/Q-1') {
        pollCount += 1;
        if (questionMode === 'fail') {
          res.writeHead(503, { 'content-type': 'application/json' });
          res.end(JSON.stringify({ ok: false }));
          return true;
        }
        res.writeHead(200, { 'content-type': 'application/json' });
        if (pollCount < 2) {
          res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-1', status: 'pending' } }));
          return true;
        }
        res.end(JSON.stringify({
          ok: true,
          question: {
            question_id: 'Q-1',
            status: 'answered',
            answers_json: JSON.stringify([{ id: 'q1', selected: ['A'], custom: 'confirmed' }]),
          },
        }));
        return true;
      }
      return false;
    },
  });
  const { adapter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, questionPollMs: 10, questionTimeoutMs: 500 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-q')));

  const unmanaged = await runtime.handleQuestion(
    { agent: { id: 'manual-session' }, questions },
    async () => 'manual-next',
  );
  assert.equal(unmanaged, 'manual-next');
  assert.equal(mock.state.questionPosts?.length ?? 0, 0);
  assert.equal(mock.state.stateReports.length, 0);

  const managed = await runtime.handleQuestion(
    { agent: { id: 'sess-q' }, questions },
    async () => 'managed-next',
  );
  assert.deepEqual(managed, { answers: [{ id: 'q1', selected: ['A'], custom: 'confirmed' }] });
  assert.equal(mock.state.questionPosts.length, 1);
  assert.equal(mock.state.questionPosts[0].source, 'bridge_modal');
  assert.deepEqual(mock.state.questionPosts[0].questions, questions);
  assert.ok(await waitFor(() => mock.state.stateReports.some((report) => report.runtime_status === 'waiting_question' && report.pending_input === 'question')));
  assert.ok(await waitFor(() => mock.state.stateReports.some((report) => report.runtime_status === 'running' && report.pending_input === '')));
  assert.ok(mock.state.stateReports.every((report) => report.session_id === 'sess-q'));

  questionMode = 'fail';
  pollCount = 0;
  let nextCalls = 0;
  const fallback = await runtime.handleQuestion(
    { agent: { id: 'sess-q' }, questions },
    async () => {
      nextCalls += 1;
      return 'fallback-next';
    },
  );
  assert.equal(nextCalls, 1);
  assert.equal(fallback, 'fallback-next');
});

test('adapter events for unmanaged sessions never leak telemetry', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter, emitter } = makeAdapter();
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, heartbeatMs: 25 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  emitter.emit({ type: 'status', sessionId: 'manual-session', status: 'running' });
  emitter.emit({ type: 'excerpt', sessionId: 'manual-session', text: 'secret' });
  emitter.emit({ type: 'error', sessionId: 'manual-session', message: 'boom' });
  emitter.emit({ type: 'turn_error', sessionId: 'manual-session', message: 'turn boom' });
  emitter.emit({ type: 'usage', sessionId: 'manual-session', inputTokens: 10, outputTokens: 5 });
  await delay(90);
  assert.equal(mock.state.stateReports.length, 0);
});

test('usage events forward token counters in session-state payloads and are omitted when absent', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t, {
    tasks: () => [{ task_id: 'T-USAGE', status: 'in_progress', session_id: 'sess-usage' }],
  });
  const { adapter, emitter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, heartbeatMs: 60000 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-usage')));

  emitter.emit({ type: 'status', sessionId: 'sess-usage', status: 'running' });
  assert.ok(await waitFor(() => mock.state.stateReports.length >= 1));
  assert.ok(
    mock.state.stateReports.every((report) => !('usage' in report)),
    'session-state reports must omit usage when no usage event has been seen',
  );

  emitter.emit({
    type: 'usage',
    sessionId: 'sess-usage',
    inputTokens: 120,
    outputTokens: 45,
    cachedInputTokens: 30,
  });
  assert.ok(
    await waitFor(() =>
      mock.state.stateReports.some(
        (report) =>
          report.session_id === 'sess-usage' &&
          report.usage &&
          report.usage.input_tokens === 120 &&
          report.usage.output_tokens === 45 &&
          report.usage.cached_input_tokens === 30,
      ),
    ),
  );

  const beforeInvalid = mock.state.stateReports.length;
  emitter.emit({ type: 'usage', sessionId: 'sess-usage', inputTokens: -1, outputTokens: 'many' });
  await delay(40);
  assert.equal(mock.state.stateReports.length, beforeInvalid, 'invalid usage must not trigger a report');
});

test('dispose is idempotent, unsubscribes adapter events and stops reconnecting', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter, emitter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  const p1 = runtime.dispose();
  const p2 = runtime.dispose();
  assert.equal(p1, p2);
  await p1;
  assert.equal(emitter.unsubscribed, 1);
  assert.ok(await waitFor(() => mock.state.live.size === 0, { timeout: 2000 }));

  const attemptsAfterDispose = mock.state.registerAttempts;
  const launcherAfterDispose = mock.state.launcherUrls.length;
  await delay(90);
  assert.equal(mock.state.registerAttempts, attemptsAfterDispose, 'disposed runtime must never register again');
  assert.equal(mock.state.launcherUrls.length, launcherAfterDispose, 'disposed runtime must never reconnect');
});

test('listModels catalog is reported on register and launch_session forwards model/provider/reasoningEffort', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter, calls } = makeAdapter();
  adapter.listModels = async () => [
    { id: 'deepseek-r1', provider: 'deepseek', display_name: 'DeepSeek R1', reasoning_efforts: ['low', 'high'], default_effort: 'high', is_default: true },
  ];
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.registrations.length >= 1 && mock.state.live.size === 1));
  assert.deepEqual(mock.state.registrations[0].models, [
    { id: 'deepseek-r1', provider: 'deepseek', display_name: 'DeepSeek R1', reasoning_efforts: ['low', 'high'], default_effort: 'high', is_default: true },
  ]);

  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-MODEL',
      group_id: 'G-MODEL',
      title: 'Model Test',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.wt/T-MODEL',
      target_model: 'deepseek-r1',
      target_model_provider: 'deepseek',
      target_reasoning_effort: 'high',
      prompt: 'go',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1));
  assert.equal(calls.create[0].model, 'deepseek-r1');
  assert.equal(calls.create[0].modelProvider, 'deepseek');
  assert.equal(calls.create[0].reasoningEffort, 'high');
});


test('detectHostGitIdentity reads env override and returns configured=false when unset', async () => {
  const { detectHostGitIdentity } = await import('../src/index.js');
  const fromEnv = detectHostGitIdentity({
    PATH: process.env.PATH,
    MAESGATE_GIT_USER_NAME: 'Remote Bot',
    MAESGATE_GIT_USER_EMAIL: 'remote@example.com',
  });
  assert.equal(fromEnv.configured, true);
  assert.equal(fromEnv.name, 'Remote Bot');
  assert.equal(fromEnv.email, 'remote@example.com');
  assert.equal(fromEnv.source, 'env');

  const emptyCfg = path.join(os.tmpdir(), `maesgate-empty-git-${Date.now()}.gitconfig`);
  const missing = detectHostGitIdentity({
    PATH: process.env.PATH,
    GIT_CONFIG_GLOBAL: emptyCfg,
    GIT_CONFIG_NOSYSTEM: '1',
    MAESGATE_GIT_USER_NAME: '',
    MAESGATE_GIT_USER_EMAIL: '',
  });
  assert.equal(missing.configured, false);
});

test('registerExecutor reports git_identity and launch_session forwards temporary git override', async () => {
  const { createBridgeRuntime } = await import('../src/index.js');
  const tokenDir = fs.mkdtempSync(path.join(os.tmpdir(), 'maesgate-sdk-gitid-'));
  const tokenPath = path.join(tokenDir, 'executor.token');
  fs.writeFileSync(tokenPath, 'exec-token-gitid\n', 'utf8');
  let registeredBody = null;
  let createdReq = null;
  let sseRes = null;
  const server = http.createServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      let raw = '';
      req.on('data', (c) => { raw += c; });
      req.on('end', () => {
        registeredBody = JSON.parse(raw);
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ ok: true }));
      });
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      sseRes = res;
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      res.write(': connected\n\n');
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/tasks') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/launch-lease')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/session-bound')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ ok: true }));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();
  const runtime = createBridgeRuntime(
    {
      id: 'remote-git-test',
      displayName: 'Remote Git Test',
      kind: 'test',
      capabilities: { autoSession: true, steer: true, interrupt: false, questionModal: false },
      createSession: async (req) => {
        createdReq = req;
        return { sessionId: 'sess-git-1' };
      },
      sendMessage: async () => true,
      cancelTurn: async () => true,
      subscribeEvents: () => () => {},
    },
    {
      serverUrl: `http://127.0.0.1:${port}`,
      tokenPath,
      preClaim: false,
      gitIdentity: { configured: true, name: 'Remote Dev', email: 'remote@dev.io', source: 'git_config' },
    },
  );
  runtime.start();
  try {
    for (let i = 0; i < 40 && (!registeredBody || !sseRes); i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.ok(registeredBody, 'expected executor registration');
    assert.deepEqual(registeredBody.git_identity, {
      configured: true,
      name: 'Remote Dev',
      email: 'remote@dev.io',
      source: 'git_config',
    });
    sseRes.write(`event: launch_session\ndata: ${JSON.stringify({
      task_id: 'G99-T01',
      group_id: 'G99',
      title: 'T',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/G99-T01',
      prompt: 'hi',
      git_user_name: 'Temp Name',
      git_user_email: 'temp@dev.io',
    })}\n\n`);
    for (let i = 0; i < 40 && !createdReq; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.ok(createdReq, 'expected createSession call');
    assert.equal(createdReq.gitUserName, 'Temp Name');
    assert.equal(createdReq.gitUserEmail, 'temp@dev.io');
  } finally {
    await runtime.dispose();
    if (sseRes) sseRes.end();
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(tokenDir, { recursive: true, force: true });
  }
});

test('readToken rejects JSON credentials whose agent_id does not match adapter.id', async () => {
  const tokenDir = fs.mkdtempSync(path.join(os.tmpdir(), 'maesgate-sdk-mismatch-'));
  const tokenPath = path.join(tokenDir, 'executor.token');
  fs.writeFileSync(tokenPath, JSON.stringify({
    node_id: 'node-dsh-web',
    agent_id: 'dsh-web',
    role: 'executor',
    node_token: 'mgn_wrong.secret',
  }), 'utf8');

  let registerCalls = 0;
  let launcherCalls = 0;
  let helloAgentId = null;
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString('utf8')) : null;
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      registerCalls += 1;
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      launcherCalls += 1;
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      res.end();
      return;
    }
    if (req.method === 'POST' && url.pathname === '/api/v1/nodes/hello') {
      helloAgentId = body?.agent_id ?? null;
      res.writeHead(503, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: false }));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();
  const warnings = [];
  const runtime = createBridgeRuntime(
    {
      id: 'dsh-desktop',
      displayName: 'DeepSeek Harness (desktop)',
      kind: 'dsh',
      capabilities: { autoSession: true, steer: true, interrupt: true, questionModal: true },
      createSession: async () => ({ sessionId: 's1' }),
      sendMessage: async () => true,
      cancelTurn: async () => true,
      subscribeEvents: () => () => {},
    },
    {
      serverUrl: `http://127.0.0.1:${port}`,
      tokenPath,
      preClaim: false,
      reconnectBaseMs: 50,
      reconnectMaxMs: 100,
      logger: { warn: (msg) => warnings.push(msg), info() {}, debug() {}, error() {} },
    },
  );
  runtime.start();
  try {
    for (let i = 0; i < 40 && !helloAgentId; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.equal(registerCalls, 0, 'mismatched credential must not be used for executor registration');
    assert.equal(launcherCalls, 0, 'mismatched credential must not be used for launcher SSE');
    assert.equal(helloAgentId, 'dsh-desktop', 'bridge should fall back to authorizing its own executor identity');
    assert.ok(
      warnings.some((w) => w.includes('dsh-web') && w.includes('dsh-desktop')),
      `expected mismatch warning, got: ${JSON.stringify(warnings)}`,
    );
  } finally {
    await runtime.dispose();
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(tokenDir, { recursive: true, force: true });
  }
});

test('launcher 403 executor_mismatch logs an explicit warning without deleting token file', async () => {
  const tokenDir = fs.mkdtempSync(path.join(os.tmpdir(), 'maesgate-sdk-403-'));
  const tokenPath = path.join(tokenDir, 'executor.token');
  fs.writeFileSync(tokenPath, 'plain-mismatched-token\n', 'utf8');

  let launcher403Count = 0;
  const server = http.createServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      res.writeHead(403, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: false, error: 'executor_mismatch' }));
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      launcher403Count += 1;
      res.writeHead(403, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: false, error: 'executor_mismatch' }));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();
  const warnings = [];
  const runtime = createBridgeRuntime(
    {
      id: 'dsh-desktop',
      displayName: 'DeepSeek Harness (desktop)',
      kind: 'dsh',
      capabilities: { autoSession: true, steer: true, interrupt: true, questionModal: true },
      createSession: async () => ({ sessionId: 's1' }),
      sendMessage: async () => true,
      cancelTurn: async () => true,
      subscribeEvents: () => () => {},
    },
    {
      serverUrl: `http://127.0.0.1:${port}`,
      tokenPath,
      preClaim: false,
      reconnectBaseMs: 50,
      reconnectMaxMs: 100,
      logger: { warn: (msg) => warnings.push(msg), info() {}, debug() {}, error() {} },
    },
  );
  runtime.start();
  try {
    for (let i = 0; i < 40 && launcher403Count === 0; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.ok(launcher403Count >= 1, 'expected launcher SSE attempt');
    assert.ok(fs.existsSync(tokenPath), '403 executor_mismatch must not delete potentially shared token file');
    assert.ok(
      warnings.some((w) => w.includes('403 executor_mismatch') && w.includes('dsh-desktop')),
      `expected 403 executor_mismatch warning, got: ${JSON.stringify(warnings)}`,
    );
  } finally {
    await runtime.dispose();
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(tokenDir, { recursive: true, force: true });
  }
});

test('archive_session detaches managed session and invokes adapter.archiveSession without prompting', async () => {
  const tokenDir = fs.mkdtempSync(path.join(os.tmpdir(), 'maesgate-sdk-archive-'));
  const tokenPath = path.join(tokenDir, 'executor.token');
  fs.writeFileSync(tokenPath, 'archive-test-token\n', 'utf8');

  let sseRes = null;
  const archived = [];
  let sentCount = 0;
  let cancelledCount = 0;
  const server = http.createServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      res.write(': connected\n\n');
      sseRes = res;
      return;
    }
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ ok: true, tasks: [] }));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();
  const runtime = createBridgeRuntime(
    {
      id: 'dsh-archive-test',
      displayName: 'DSH Archive Test',
      kind: 'dsh',
      capabilities: { autoSession: true, steer: true, interrupt: true, questionModal: true },
      createSession: async () => ({ sessionId: 'sess-arch-1' }),
      sendMessage: async () => { sentCount += 1; return true; },
      cancelTurn: async () => { cancelledCount += 1; return true; },
      archiveSession: async (req) => { archived.push(req); return true; },
      subscribeEvents: () => () => {},
    },
    { serverUrl: `http://127.0.0.1:${port}`, tokenPath, preClaim: false },
  );
  runtime.start();
  try {
    for (let i = 0; i < 40 && !sseRes; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.ok(sseRes, 'expected launcher SSE connection');
    sseRes.write(`event: archive_session\ndata: ${JSON.stringify({
      group_id: 'G261230-004',
      task_id: 'G261230-004-T01',
      session_id: 'sess-arch-1',
      reason: '任务组一键归档',
      stop_activity: false,
    })}\n\n`);
    for (let i = 0; i < 40 && archived.length === 0; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.equal(archived.length, 1);
    assert.equal(archived[0].sessionId, 'sess-arch-1');
    assert.equal(archived[0].groupId, 'G261230-004');
    assert.equal(archived[0].taskId, 'G261230-004-T01');
    assert.equal(archived[0].stopActivity, false);
    assert.equal(sentCount, 0, 'archive_session must never send a prompt');
    assert.equal(cancelledCount, 0, 'archive_session with stop_activity=false must not cancelTurn');
  } finally {
    await runtime.dispose();
    if (sseRes) sseRes.end();
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(tokenDir, { recursive: true, force: true });
  }
});

test('duplicate launch_session frames for the same taskId only open a single session', async () => {
  const tokenDir = fs.mkdtempSync(path.join(os.tmpdir(), 'maesgate-sdk-dedup-'));
  const tokenPath = path.join(tokenDir, 'executor.token');
  fs.writeFileSync(tokenPath, 'dedup-token\n', 'utf8');

  let sseRes = null;
  let createCalls = 0;
  let leaseCalls = 0;
  let boundCalls = 0;
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    for await (const _ of req) { /* drain */ }
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      res.write(': connected\n\n');
      sseRes = res;
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/launch-lease')) {
      leaseCalls += 1;
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/session-bound')) {
      boundCalls += 1;
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ ok: true, tasks: [] }));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();

  const runtime = createBridgeRuntime(
    {
      id: 'dsh-dedup-test',
      displayName: 'DSH Dedup Test',
      kind: 'dsh',
      capabilities: { autoSession: true, steer: true, interrupt: true, questionModal: true },
      createSession: async () => {
        createCalls += 1;
        await new Promise((r) => setTimeout(r, 80));
        return { sessionId: `sess-dedup-${createCalls}` };
      },
      sendMessage: async () => true,
      cancelTurn: async () => true,
      subscribeEvents: () => () => {},
    },
    { serverUrl: `http://127.0.0.1:${port}`, tokenPath, preClaim: false },
  );
  runtime.start();
  try {
    for (let i = 0; i < 40 && !sseRes; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.ok(sseRes, 'expected launcher SSE connection');
    const launchPayload = JSON.stringify({
      task_id: 'G-DEDUP-T01',
      group_id: 'G-DEDUP',
      title: 'Dedup Task',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/G-DEDUP-T01',
      prompt: 'hi',
    });
    // Back-to-back duplicate frames arriving before session-bound completes:
    sseRes.write(`event: launch_session\ndata: ${launchPayload}\n\n`);
    sseRes.write(`event: launch_session\ndata: ${launchPayload}\n\n`);
    for (let i = 0; i < 40 && boundCalls === 0; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    // Also a third duplicate frame after session is already bound:
    sseRes.write(`event: launch_session\ndata: ${launchPayload}\n\n`);
    await new Promise((r) => setTimeout(r, 120));

    assert.equal(createCalls, 1, 'duplicate launch_session frames must only create one session');
    assert.equal(leaseCalls, 1, 'duplicate launch_session frames must only request launch-lease once');
    assert.equal(boundCalls, 1, 'session-bound must only be sent once');
  } finally {
    await runtime.dispose();
    if (sseRes) sseRes.end();
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(tokenDir, { recursive: true, force: true });
  }
});

function makePreClaimRunner(claimBody, calls = []) {
  const handler = async (args) => {
    calls.push(args);
    if (args[0] === 'hub' && args[1] === 'list') {
      return { ok: true, body: { ok: true, default_hub: 'local', hubs: [{ alias: 'local', is_default: true }] } };
    }
    if (args[0] === 'agents') {
      return { ok: true, body: { ok: true, agents: [{ agent_id: 'dsh-exec-test', host: 'mock', role: 'executor', hubs: [{ alias: 'local', authorized: true }] }] } };
    }
    if (args[0] === 'task' && args[1] === 'claim') {
      if (typeof claimBody === 'function') return claimBody(args);
      return { ok: true, body: claimBody };
    }
    if (args[0] === 'task' && args[1] === 'task-info') {
      const result = typeof claimBody === 'function' ? await claimBody(args) : { ok: true, body: claimBody };
      return result;
    }
    return { ok: false, error: 'unexpected command: ' + args.join(' ') };
  };
  return handler;
}

test('pre-claim: local maesgate-agent claim injects full task spec into the first prompt', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter, calls } = makeAdapter({ id: 'dsh-exec-test', sessionId: 'sess-preclaim-1' });
  const cliCalls = [];
  const claimPayload = {
    ok: true,
    task_id: 'T-PRE',
    status: 'planning',
    worktree_path: '/tmp/repo/.worktrees/T-PRE',
    task: {
      task_id: 'T-PRE',
      group_id: 'G-PRE',
      title: 'Pre Claim Task',
      executor: 'dsh-exec-test',
      coding_profile: 'standard',
      effective_base_commit: 'base-sha-1',
      notes: '契约锚点：零外部 npm 依赖',
      lease_epoch: 4,
    },
    overview: { purpose: '实现预 claim', goal: '开窗即注入完整规格', impact_scope: '仅 3 个 Node 包' },
    task_md: { content: '契约锚点内容' },
  };
  mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    preClaim: true,
    hubAlias: 'local',
    agentId: 'dsh-exec-test',
    agentRunner: makePreClaimRunner(claimPayload, cliCalls),
  });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-PRE',
      group_id: 'G-PRE',
      title: 'Pre Claim Task',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-PRE',
      prompt: '原提示词',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1));
  const claimCall = cliCalls.find((args) => args[0] === 'task' && args[1] === 'claim');
  assert.ok(claimCall, 'pre-claim must invoke maesgate-agent task claim');
  assert.deepEqual(claimCall.slice(0, 6), ['task', 'claim', 'T-PRE', '--hub', 'local', '--agent']);
  assert.ok(claimCall.includes('dsh-exec-test'));
  const promptText = calls.create[0].prompt;
  assert.ok(promptText.startsWith('原提示词'), 'server prompt must stay verbatim first');
  for (const expected of ['G-PRE', '实现预 claim', '开窗即注入完整规格', '仅 3 个 Node 包', 'standard', 'base-sha-1', '契约锚点内容']) {
    assert.ok(promptText.includes(expected), 'pre-claim prompt should include ' + expected);
  }
  assert.ok(!promptText.includes('.tasks/'), 'prompt must not mention shared task dir');
  assert.ok(!promptText.includes('workspace continue'), 'prompt must not expose workspace continue');
  assert.ok(!promptText.includes('workspace init'), 'prompt must not expose workspace init');
  assert.equal(calls.create[0].worktreePath, '/tmp/repo/.worktrees/T-PRE', 'local code path stays unchanged');
});

test('pre-claim: infrastructure failure degrades to the server prompt without blocking launch', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter, calls } = makeAdapter({ id: 'dsh-exec-test', sessionId: 'sess-fallback' });
  mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    preClaim: true,
    hubAlias: 'local',
    agentId: 'dsh-exec-test',
    agentRunner: async (args) => {
      if (args[0] === 'task') return { ok: false, error: 'hub unreachable' };
      return { ok: true, body: { ok: true, default_hub: 'local', hubs: [{ alias: 'local' }] } };
    },
  });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-FALLBACK',
      group_id: 'G-FALLBACK',
      title: 'Fallback',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-FALLBACK',
      prompt: '降级原提示词',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1));
  assert.equal(calls.create[0].prompt, '降级原提示词', 'failed pre-claim must keep the server prompt verbatim');
});

test('lease epoch: superseded instructions are dropped and the stale managed session is cleaned up', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const disposed = [];
  const { adapter, calls } = makeAdapter({
    id: 'dsh-exec-test',
    sessionId: 'sess-lease',
    disposeSession: async (req) => { disposed.push(req); },
  });
  mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    preClaim: true,
    hubAlias: 'local',
    agentId: 'dsh-exec-test',
    agentRunner: makePreClaimRunner({ ok: true, task: { task_id: 'T-LEASE', group_id: 'G-LEASE', lease_epoch: 5 } }),
  });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-LEASE',
      group_id: 'G-LEASE',
      title: 'Lease',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-LEASE',
      prompt: 'go',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1 && calls.managed.length === 1));
  assert.equal(mock.state.boundBodies[0].lease_epoch, 5, 'session-bound must carry the pre-claim lease_epoch');

  // A wake carrying an older epoch is superseded and must be dropped entirely.
  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-LEASE',
      session_id: 'sess-lease',
      lease_epoch: 3,
      interrupt: true,
      message: 'stale adjustment',
    });
  }
  await delay(150);
  assert.equal(calls.send.length, 0, 'stale epoch wake must be dropped');
  assert.equal(calls.cancel.length, 0, 'stale epoch wake must not cancel the turn');
  assert.equal(disposed.length, 1, 'stale epoch instruction must clean local managed state');
  assert.equal(disposed[0].sessionId, 'sess-lease');
});

test('interrupt: send --interrupt keeps the task in_progress and carries no manual_hold transition', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createMaesGateMock(t);
  const { adapter, calls } = makeAdapter({ id: 'dsh-exec-test', sessionId: 'sess-int' });
  mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    preClaim: true,
    hubAlias: 'local',
    agentId: 'dsh-exec-test',
    agentRunner: makePreClaimRunner({ ok: true, task: { task_id: 'T-INT', group_id: 'G-INT', lease_epoch: 2 } }),
  });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-INT',
      group_id: 'G-INT',
      title: 'Interrupt',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-INT',
      prompt: 'run',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1 && calls.managed.length === 1));
  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-INT',
      session_id: 'sess-int',
      lease_epoch: 2,
      status: 'in_progress',
      interrupt: true,
      message: '急停修正',
    });
  }
  assert.ok(await waitFor(() => calls.send.length === 1));
  assert.ok(calls.order.indexOf('cancel') >= 0 && calls.order.indexOf('send') > calls.order.indexOf('cancel'),
    'interrupt must cancel before delivering correction');
  await delay(120);
  const lastReport = mock.state.stateReports[mock.state.stateReports.length - 1];
  assert.equal(lastReport.runtime_status, 'running', 'interrupt keeps the managed session running, never manual_hold');
  assert.ok(mock.state.stateReports.every((report) => report.runtime_status !== 'manual_hold'));
});

test('session modes: wave_conflict and stage_repair inject their approval ids and CLI guidance', () => {
  const conflictPrompt = buildManagedSessionPrompt({
    basePrompt: 'base',
    mode: 'wave_conflict',
    hubAlias: 'local',
    agentId: 'a1',
    claim: {
      task_id: 'W1',
      group_id: 'G1',
      conflict_approval_id: 'capr-1',
      lease_epoch: 7,
    },
  });
  assert.ok(conflictPrompt.includes('conflict_approval_id=capr-1'));
  assert.ok(conflictPrompt.includes('wave-conflict-begin'));
  assert.ok(conflictPrompt.includes('wave-conflict-finish'));
  assert.ok(conflictPrompt.includes('wave_conflict'));

  const repairPrompt = buildManagedSessionPrompt({
    basePrompt: 'base',
    mode: 'stage_repair',
    hubAlias: 'local',
    agentId: 'a1',
    claim: {
      task_id: 'R1',
      group_id: 'G1',
      repair_approval_id: 'rapr-2',
      lease_epoch: 8,
    },
  });
  assert.ok(repairPrompt.includes('repair_approval_id=rapr-2'));
  assert.ok(repairPrompt.includes('submit-verify'));
  assert.ok(repairPrompt.includes('--repair'));
  assert.ok(repairPrompt.includes('严禁修改测试文件'));

  const taskPrompt = buildManagedSessionPrompt({
    basePrompt: 'base',
    mode: 'task',
    hubAlias: 'local',
    agentId: 'a1',
    claim: { task_id: 'T1', group_id: 'G1' },
  });
  for (const prompt of [conflictPrompt, repairPrompt, taskPrompt]) {
    assert.ok(!prompt.includes('.tasks/'));
    assert.ok(!prompt.includes('workspace continue'));
    assert.ok(!prompt.includes('workspace init'));
  }
});

test('pre-claim payload helpers normalize context and resolve modes without external calls', () => {
  const ctx = normalizePreClaimContext({
    task_id: 'T1',
    task: { group_id: 'G1', coding_profile: 'standard', effective_base_commit: 'abc', lease_epoch: 3, worktree_path: '/abs/wt' },
    overview: { purpose: 'P', goal: 'G', impact_scope: 'I' },
    task_md: { content: 'CT' },
  });
  assert.deepEqual(
    {
      task_id: ctx.task_id,
      group_id: ctx.group_id,
      coding_profile: ctx.coding_profile,
      wave_base: ctx.wave_base,
      purpose: ctx.purpose,
      goal: ctx.goal,
      impact_scope: ctx.impact_scope,
      contract: ctx.contract,
      lease_epoch: ctx.lease_epoch,
    },
    {
      task_id: 'T1',
      group_id: 'G1',
      coding_profile: 'standard',
      wave_base: 'abc',
      purpose: 'P',
      goal: 'G',
      impact_scope: 'I',
      contract: 'CT',
      lease_epoch: 3,
    },
  );
  assert.equal(resolveManagedSessionMode({ session_mode: 'wave_conflict' }), 'wave_conflict');
  assert.equal(resolveManagedSessionMode({ repair_approval_id: 'rapr-1' }), 'stage_repair');
  assert.equal(resolveManagedSessionMode({ session_mode: 'task' }), 'task');
  assert.equal(resolveManagedSessionMode({}), 'task');
});

test('multi-hub localAgent mode multiplexes concurrent tasks and helpers with identical IDs back to their originating Hub', async (t) => {
  const secretValue = 'multi-hub-secret-123';
  const sseStreams = new Set();
  const proxiedCalls = [];
  const cliCalls = [];

  const localAgent = await createServer(async (req, res) => {
    assert.equal(req.headers['x-maesgate-local-secret'], secretValue);
    if (req.method === 'POST' && req.url === '/local/v1/clients/register') {
      await readBody(req);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, client_id: 'multi-exec' }));
      return;
    }
    if (req.method === 'GET' && req.url === '/local/v1/clients/multi-exec/events') {
      writeSseHead(res);
      sseStreams.add(res);
      req.on('close', () => sseStreams.delete(res));
      return;
    }
    if (req.url.startsWith('/local/v1/clients/multi-exec/hub/')) {
      const subPath = req.url.slice('/local/v1/clients/multi-exec/hub'.length);
      const body = await readBody(req);
      proxiedCalls.push({
        method: req.method,
        path: subPath,
        hubId: req.headers['x-maesgate-hub-id'] || '',
        hubAlias: req.headers['x-maesgate-hub-alias'] || '',
        body,
      });
      res.writeHead(200, { 'content-type': 'application/json' });
      if (subPath === '/api/v1/tasks') {
        res.end(JSON.stringify({ ok: true, tasks: [] }));
      } else {
        res.end(JSON.stringify({ ok: true }));
      }
      return;
    }
    if (req.method === 'DELETE' && req.url.startsWith('/local/v1/clients/')) {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(async () => {
    for (const s of sseStreams) s.destroy();
    await localAgent.close();
  });

  let sessionSeq = 0;
  const { adapter, calls, emitter } = makeAdapter({
    id: 'multi-exec',
    kind: 'mock',
    createSession: async () => {
      sessionSeq += 1;
      return { sessionId: `sess-mh-${sessionSeq}` };
    },
  });

  const helperExecutor = {
    id: 'multi-exec',
    async execute(req) {
      return { status: 'ok', answer: `helper-done:${req.runId}:${req.prompt}` };
    },
  };

  const runtime = createBridgeRuntime(adapter, {
    localAgent: true,
    localAgentUrl: localAgent.baseUrl,
    localAgentSecret: secretValue,
    reconnectBaseMs: 15,
    reconnectMaxMs: 30,
    helperExecutor,
    agentId: 'multi-exec',
    agentRunner: async (args) => {
      cliCalls.push(args);
      if (args[0] === 'task' && args[1] === 'claim') {
        const hubIdx = args.indexOf('--hub');
        const hubAlias = hubIdx >= 0 ? args[hubIdx + 1] : '';
        return {
          ok: true,
          body: {
            task_id: args[2],
            group_id: `G-${hubAlias}`,
            title: `Task from ${hubAlias}`,
            lease_epoch: 1,
          },
        };
      }
      return { ok: false, error: 'unexpected cli call' };
    },
  });
  runtime.start();
  t.after(() => runtime.dispose());

  assert.ok(await waitFor(() => sseStreams.size === 1, { timeout: 3000 }), 'bridge must open local SSE stream');

  // Dispatch TWO tasks with the EXACT SAME task_id ("T-SAME") from two different Hubs,
  // plus TWO helper_request frames with the EXACT SAME run_id ("H-SAME")!
  for (const stream of sseStreams) {
    writeSseEvent(stream, 'launch_session', {
      _hub_id: 'hub-a',
      _hub_alias: 'mine',
      task_id: 'T-SAME',
      worktree_path: '/tmp/wt-a',
      prompt: 'from hub A',
    });
    writeSseEvent(stream, 'launch_session', {
      _hub_id: 'hub-b',
      _hub_alias: 'team',
      task_id: 'T-SAME',
      worktree_path: '/tmp/wt-b',
      prompt: 'from hub B',
    });
    writeSseEvent(stream, 'helper_request', {
      _hub_id: 'hub-a',
      _hub_alias: 'mine',
      run_id: 'H-SAME',
      prompt: 'inspect A',
    });
    writeSseEvent(stream, 'helper_request', {
      _hub_id: 'hub-b',
      _hub_alias: 'team',
      run_id: 'H-SAME',
      prompt: 'inspect B',
    });
  }

  assert.ok(
    await waitFor(() => calls.create.length === 2
      && proxiedCalls.filter((c) => c.path === '/api/v1/helper/runs/H-SAME/result').length === 2, { timeout: 3000 }),
    'both Hub A and Hub B tasks and helpers must execute concurrently without ID collision',
  );

  // Verify prompts received the exact originating --hub flag for each Hub.
  assert.match(calls.create[0].prompt, /--hub mine\b/);
  assert.match(calls.create[1].prompt, /--hub team\b/);
  assert.ok(cliCalls.some((args) => args.includes('--hub') && args.includes('mine')));
  assert.ok(cliCalls.some((args) => args.includes('--hub') && args.includes('team')));

  // Emit status telemetry for each session and assert it routes back to its own Hub.
  emitter.emit({ type: 'status', sessionId: 'sess-mh-1', status: 'running' });
  emitter.emit({ type: 'status', sessionId: 'sess-mh-2', status: 'running' });
  assert.ok(
    await waitFor(() => proxiedCalls.filter((c) => c.path === '/api/v1/tasks/T-SAME/session-state').length >= 2, { timeout: 3000 }),
    'session-state telemetry must route back for both sessions',
  );

  const boundA = proxiedCalls.find((c) => c.path === '/api/v1/tasks/T-SAME/session-bound' && c.body.session_id === 'sess-mh-1');
  const boundB = proxiedCalls.find((c) => c.path === '/api/v1/tasks/T-SAME/session-bound' && c.body.session_id === 'sess-mh-2');
  assert.equal(boundA?.hubId, 'hub-a');
  assert.equal(boundA?.hubAlias, 'mine');
  assert.equal(boundB?.hubId, 'hub-b');
  assert.equal(boundB?.hubAlias, 'team');

  const stateA = proxiedCalls.find((c) => c.path === '/api/v1/tasks/T-SAME/session-state' && c.body.session_id === 'sess-mh-1');
  const stateB = proxiedCalls.find((c) => c.path === '/api/v1/tasks/T-SAME/session-state' && c.body.session_id === 'sess-mh-2');
  assert.equal(stateA?.hubId, 'hub-a');
  assert.equal(stateB?.hubId, 'hub-b');

  const helperA = proxiedCalls.find((c) => c.path === '/api/v1/helper/runs/H-SAME/result' && c.hubId === 'hub-a');
  const helperB = proxiedCalls.find((c) => c.path === '/api/v1/helper/runs/H-SAME/result' && c.hubId === 'hub-b');
  assert.equal(helperA?.body?.answer, 'helper-done:H-SAME:inspect A');
  assert.equal(helperB?.body?.answer, 'helper-done:H-SAME:inspect B');
});
