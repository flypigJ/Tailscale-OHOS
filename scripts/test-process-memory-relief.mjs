import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import test from 'node:test';
import vm from 'node:vm';

const source = readFileSync(new URL('../entry/src/main/ets/services/ProcessMemoryRelief.ets', import.meta.url), 'utf8');
const js = stripTypeScriptTypes(source
  .replace(/^import\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
  .replace(/^import\s+(?:type\s+)?[\s\S]*?\bfrom\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
  .replace('export class ProcessMemoryRelief', 'class ProcessMemoryRelief'));
const flush = async () => { for (let i = 0; i < 20; i++) await Promise.resolve(); };

function fixture(sourceType = 'ui') {
  const f = {
    now: 1000000,
    files: new Map(),
    trimCalls: [],
    evictCalls: [],
    events: [],
    intervals: new Map(),
    timeouts: new Map(),
    nextTimer: 1
  };
  const sandbox = {
    Date: { now: () => f.now },
    setInterval: (cb, delay) => { const id = f.nextTimer++; f.intervals.set(id, { cb, delay }); return id; },
    clearInterval: id => { f.intervals.delete(id); },
    setTimeout: (cb, delay) => { const id = f.nextTimer++; f.timeouts.set(id, { cb, delay }); return id; },
    clearTimeout: id => { f.timeouts.delete(id); },
    fileIo: {
      OpenMode: { CREATE: 1, WRITE_ONLY: 2, TRUNC: 4 },
      openSync: path => ({ fd: path }),
      writeSync: (fd, text) => { f.files.set(fd, text); return text.length; },
      closeSync: () => {},
      readTextSync: path => {
        if (!f.files.has(path)) throw Error('ENOENT');
        return f.files.get(path);
      }
    },
    nativeBridge: {
      backendTrimMemoryAsync: async force => {
        f.trimCalls.push(force);
        return force ? 'OK | trimmed' : 'OK | skipped';
      }
    },
    appMemoryOptimizer: {
      evictFilePages: async targets => { f.evictCalls.push(targets); }
    },
    DiagnosticEventStore: {
      record: (...args) => f.events.push(args)
    }
  };
  vm.runInNewContext(js + '\nglobalThis.Relief = ProcessMemoryRelief;', sandbox);
  f.relief = new sandbox.Relief();
  f.relief.register(undefined, '/files', sourceType);
  return f;
}

test('settle and background trims are non-forced while evicting cold file pages', async () => {
  const f = fixture('vpn');
  f.relief.scheduleStartupSettle(10);
  const settleTimer = [...f.timeouts.values()][0];
  settleTimer.cb();
  await flush();
  assert.deepEqual(f.trimCalls, [false]);
  assert.equal(f.evictCalls.length, 1);

  f.now += 20000;
  f.relief.onBackground();
  await flush();
  assert.deepEqual(f.trimCalls, [false, false]);
  assert.equal(f.evictCalls.length, 2);
});

test('UI background skips the 2-minute trim timer when VPN is inactive, disconnected, or stale', async () => {
  const f = fixture('ui');
  f.relief.onBackground();
  await flush();
  assert.equal(f.intervals.size, 0);
  assert.deepEqual(f.trimCalls, [false]);

  f.files.set('/files/vpn-probe-status.txt', `VPN disconnected | heartbeatMs=${f.now}`);
  f.relief.onBackground();
  await flush();
  assert.equal(f.intervals.size, 0);

  f.files.set('/files/vpn-probe-status.txt', `OK | state=Running | tun=true | heartbeatMs=${f.now - 16000}`);
  f.relief.onBackground();
  await flush();
  assert.equal(f.intervals.size, 0);
});

test('UI background runs threshold-gated 2-minute timer while VPN is active and stops once VPN stops', async () => {
  const f = fixture('ui');
  f.files.set('/files/vpn-probe-status.txt', `OK | state=Running | tun=true | heartbeatMs=${f.now}`);
  f.relief.onBackground();
  await flush();
  assert.equal(f.intervals.size, 1);
  assert.deepEqual(f.trimCalls, [false]);
  assert.equal(f.evictCalls.length, 1);

  const timer = [...f.intervals.values()][0];
  assert.equal(timer.delay, 120000);
  f.now += 120000;
  f.files.set('/files/vpn-probe-status.txt', `OK | state=Running | tun=true | heartbeatMs=${f.now}`);
  timer.cb();
  await flush();
  assert.deepEqual(f.trimCalls, [false, false]);
  assert.equal(f.evictCalls.length, 1); // background_idle does not evict pages

  // Pending connect intent also counts as active during startup handshake.
  f.files.delete('/files/vpn-probe-status.txt');
  f.files.set('/files/vpn-connect-intent.json', JSON.stringify({ desired: true, requestedAtMs: f.now }));
  timer.cb();
  await flush();
  assert.deepEqual(f.trimCalls, [false, false, false]);

  // Once VPN is disconnected/stale, the timer stops itself without calling Go trim.
  f.files.delete('/files/vpn-connect-intent.json');
  f.files.set('/files/vpn-probe-status.txt', `VPN disconnected | heartbeatMs=${f.now}`);
  timer.cb();
  await flush();
  assert.equal(f.intervals.size, 0);
  assert.deepEqual(f.trimCalls, [false, false, false]);
});

test('system memory pressure triggers forced Go trim and page eviction', async () => {
  const f = fixture('vpn');
  f.relief.onMemoryLevel(2);
  await flush();
  assert.deepEqual(f.trimCalls, [true]);
  assert.equal(f.evictCalls.length, 1);
});
