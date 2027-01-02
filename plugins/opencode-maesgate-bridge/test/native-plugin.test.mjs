import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { discoverOpenCodeService, setupNativeOpenCodeBridge } from '../src/native-plugin.js';

function createMemoryLogger() {
  const entries = [];
  return {
    entries,
    info: (m) => entries.push(['info', m]),
    warn: (m) => entries.push(['warn', m]),
    error: (m) => entries.push(['error', m]),
    debug: () => {},
  };
}

test('native-plugin: skips when MAESGATE_OPENCODE_MANAGED_CHILD=1 (recursion guard)', async () => {
  const holder = {};
  let starts = 0;
  const cleanup = await setupNativeOpenCodeBridge({}, {
    env: { MAESGATE_OPENCODE_MANAGED_CHILD: '1' },
    singletonHolder: holder,
    registerProcessSignals: false,
    startBridge: () => {
      starts += 1;
      return { dispose: async () => {} };
    },
  });
  assert.equal(typeof cleanup, 'function');
  cleanup();
  assert.equal(starts, 0);
});

test('native-plugin: discovers running OpenCode service.json matching current PID first', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'oc-svc-'));
  try {
    const svcFile = path.join(dir, 'service.json');
    fs.writeFileSync(svcFile, JSON.stringify({
      url: 'http://127.0.0.1:49374/',
      pid: process.pid,
      password: 'secret-pass-value',
    }));
    const found = discoverOpenCodeService({
      env: {},
      pid: process.pid,
      servicePaths: [svcFile],
    });
    assert.ok(found);
    assert.equal(found.url, 'http://127.0.0.1:49374');
    assert.equal(found.password, 'secret-pass-value');
    assert.equal(found.pid, process.pid);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('native-plugin: ref-counted singleton starts once across multiple workspaces and debounces dispose', async () => {
  const holder = {};
  const logger = createMemoryLogger();
  const startedOpts = [];
  let disposeCount = 0;

  const opts = {
    env: {},
    singletonHolder: holder,
    logger,
    registerProcessSignals: false,
    discoverAttempts: 1,
    discoverIntervalMs: 0,
    disposeDebounceMs: 40,
    discoverService: () => ({ url: 'http://127.0.0.1:49374', password: 'pw' }),
    probeServer: async () => true,
    startBridge: (cfg) => {
      startedOpts.push(cfg);
      return {
        dispose: async () => {
          disposeCount += 1;
        },
      };
    },
  };

  const cleanup1 = await setupNativeOpenCodeBridge({ location: { directory: '/repo-a' } }, opts);
  const cleanup2 = await setupNativeOpenCodeBridge({ location: { directory: '/repo-b' } }, opts);
  // Wait a microtask tick for async startup to complete.
  await new Promise((r) => setTimeout(r, 20));

  assert.equal(startedOpts.length, 1);
  assert.equal(startedOpts[0].localAgent, true);
  assert.equal(startedOpts[0].opencodeUrl, 'http://127.0.0.1:49374');
  assert.equal(startedOpts[0].opencodePassword, 'pw');
  assert.equal(startedOpts[0].executorId, 'opencode');

  // Closing workspace 1 must keep bridge alive because workspace 2 is still open.
  cleanup1();
  cleanup1(); // idempotent double cleanup must not decrement twice
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(disposeCount, 0);

  // Closing workspace 2 schedules debounced dispose; reopening workspace 3 cancels it!
  cleanup2();
  const cleanup3 = await setupNativeOpenCodeBridge({ location: { directory: '/repo-c' } }, opts);
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(disposeCount, 0);
  assert.equal(startedOpts.length, 1);

  // Closing workspace 3 drops refCount to 0 -> disposes after debounce.
  cleanup3();
  await new Promise((r) => setTimeout(r, 80));
  assert.equal(disposeCount, 1);
});
