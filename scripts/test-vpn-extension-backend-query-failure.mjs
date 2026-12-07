import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import vm from 'node:vm';
import test from 'node:test';

// The 1 Hz snapshot tick used to publish "FAILED | backend status" whenever one 2 s LocalAPI query
// missed. The UI, the background-task keeper and RPC callers all read that file and treated a live
// tunnel as dead. Production code runs unmodified; only the status writer and clock are fake.
const source = readFileSync(
  new URL('../entry/src/main/ets/vpnextensionability/TailscaleVpnExtensionAbility.ets', import.meta.url), 'utf8');

function method(name) {
  const text = source.match(new RegExp('^  (?:private )?' + name + '\\([\\s\\S]*?^  \\}', 'm'))?.[0];
  assert.ok(text, name);
  return stripTypeScriptTypes(text.replace(/^  (?:private )?/, 'function '));
}

function constants() {
  const values = {};
  for (const m of source.matchAll(/^const ([A-Z_]+): number = (\d+);/gm)) values[m[1]] = Number(m[2]);
  for (const m of source.matchAll(/^const ([A-Z_]+): string = '([^']*)';/gm)) values[m[1]] = m[2];
  return values;
}

const RUNNING = 'OK | state=Running | tun=true | tailscaleIPs=2';
const QUERY_FAILED = 'FAILED | backend status | context deadline exceeded';

function fixture(visible = RUNNING) {
  const clock = { now: 1_000_000 };
  const sandbox = { ...constants(), Date: { now: () => clock.now } };
  vm.createContext(sandbox);
  vm.runInContext(method('publishBackendSnapshotStatus'), sandbox);
  const calls = { written: [], events: [] };
  const owner = {
    currentVisibleStatus: visible, backendSnapshotMs: 0, backendQueryFailureSinceMs: 0,
    writeStatus(status) { this.currentVisibleStatus = status; calls.written.push(status); },
    recordDiagnosticEvent: (...args) => calls.events.push(args)
  };
  const publish = status => sandbox.publishBackendSnapshotStatus.call(owner, status);
  return { owner, calls, publish, advance: ms => { clock.now += ms; }, clock };
}

test('one failed backend status query leaves the running status published', () => {
  const f = fixture();
  f.publish(QUERY_FAILED);
  assert.deepEqual(f.calls.written, []);
  assert.equal(f.owner.currentVisibleStatus, RUNNING);
  assert.equal(f.owner.backendSnapshotMs, 0, 'snapshotMs keeps reporting the last real snapshot');
});

test('a query failure that persists for the grace window is published', () => {
  const f = fixture();
  for (let i = 0; i < 29; i++) { f.advance(1000); f.publish(QUERY_FAILED); }
  assert.deepEqual(f.calls.written, [], 'still inside the grace window');
  f.advance(2000); f.publish(QUERY_FAILED);
  assert.deepEqual(f.calls.written, [QUERY_FAILED]);
});

test('a good snapshot resets the failure window and is published normally', () => {
  const f = fixture();
  for (let i = 0; i < 20; i++) { f.advance(1000); f.publish(QUERY_FAILED); }
  f.advance(1000); f.publish(RUNNING);
  assert.deepEqual(f.calls.written, [RUNNING]);
  assert.equal(f.owner.backendSnapshotMs, f.clock.now);
  for (let i = 0; i < 20; i++) { f.advance(1000); f.publish(QUERY_FAILED); }
  assert.deepEqual(f.calls.written, [RUNNING], 'second streak is still inside a fresh window');
});

test('a query failure before the tunnel is running is published immediately', () => {
  const f = fixture('VPN interface established | backend starting');
  f.publish(QUERY_FAILED);
  assert.deepEqual(f.calls.written, [QUERY_FAILED]);
});

test('other failures are published immediately even while running', () => {
  for (const failed of ['FAILED | backend start | listen error', 'FAILED | VPN DNS | startup unavailable']) {
    const f = fixture();
    f.publish(failed);
    assert.deepEqual(f.calls.written, [failed]);
  }
});

test('a held failure streak is recorded once for diagnostics', () => {
  const f = fixture();
  for (let i = 0; i < 10; i++) { f.advance(1000); f.publish(QUERY_FAILED); }
  assert.equal(f.calls.events.filter(e => e[0] === 'vpn_backend_query_failure_held').length, 1);
});

test('a tunnel rebuild or fresh running writeStatus resets any prior query-failure timestamp', () => {
  const clock = { now: 1_000_000 };
  const sandbox = { ...constants(), Date: { now: () => clock.now } };
  vm.createContext(sandbox);
  vm.runInContext(method('publishBackendSnapshotStatus') + '\n' + method('writeStatus'), sandbox);
  const heartbeats = [];
  const owner = {
    currentVisibleStatus: RUNNING, backendSnapshotMs: 0, backendQueryFailureSinceMs: 0,
    dnsInternalRebuild: false, dnsBootstrapInFlight: false, terminalDestroyPublished: false,
    writeStatus: sandbox.writeStatus,
    writeCurrentStatusHeartbeat() { heartbeats.push(this.currentVisibleStatus); },
    recordDiagnosticEvent() {}
  };
  sandbox.publishBackendSnapshotStatus.call(owner, QUERY_FAILED);
  assert.equal(owner.backendQueryFailureSinceMs, 1_000_000);
  // A DNS/TUN rebuild takes 35 seconds and publishes a fresh Running status directly via writeStatus.
  clock.now += 35_000;
  owner.writeStatus(RUNNING);
  clock.now += 1_000;
  sandbox.publishBackendSnapshotStatus.call(owner, QUERY_FAILED);
  assert.equal(owner.currentVisibleStatus, RUNNING, 'new tunnel gets a fresh grace window instead of 0s grace');
});
