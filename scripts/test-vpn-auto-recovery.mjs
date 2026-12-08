import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import vm from 'node:vm';
import test from 'node:test';
import { loadEtsModules, readEtsSource } from './helpers/ets-vm-loader.mjs';

// Only platform boundaries are fake. Policy and controller come from production modules.
const atomicSource = readFileSync(new URL('../entry/src/main/ets/services/AtomicFileStore.ets', import.meta.url), 'utf8');
const policySource = readFileSync(new URL('../entry/src/main/ets/services/VpnAutoRecovery.ets', import.meta.url), 'utf8');
const extensionSource = readFileSync(new URL('../entry/src/main/ets/vpnextensionability/TailscaleVpnExtensionAbility.ets', import.meta.url), 'utf8');
const clean = source => stripTypeScriptTypes(source.replace(/^import .*;\r?$/gm, '').replace(/^export /gm, ''));
function method(source, name) {
  const match = new RegExp('^  (?:private )?(?:async )?' + name + '\\(', 'm').exec(source);
  assert.ok(match, 'production method ' + name);
  const end = source.indexOf('\n  }', match.index);
  assert.ok(end >= 0, name + ' closing brace');
  return source.slice(match.index, end + 4);
}
function loadVpnSessionController(scope) {
  loadEtsModules([
    'services/DiagnosticPrivacy',
    'services/ControlServerConfig',
    'services/ControlServerPresets',
    'services/AccountProfiles',
    'services/DeviceNameService',
    'services/AuthKeyLogin',
    'services/HomeReadOnlyGateway',
    'services/NetworkSettingsGateway',
    'services/SettingsPreferencesGateway',
    'services/VpnStopOrigin'
  ], scope);
  const gwRaw = readEtsSource('services/VpnCommandGateway')
    .replace(/^import\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
    .replace(/^import\s+(?:type\s+)?[\s\S]*?\bfrom\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
    .replace(/^export\s+/gm, '');
  const gwJs = stripTypeScriptTypes(gwRaw, { mode: 'transform' });
  vm.runInContext(
    `${gwJs}\nglobalThis.VpnCommandState = VpnCommandState; globalThis.VpnCoreCommand = VpnCoreCommand; globalThis.VpnCommandStateMachine = VpnCommandStateMachine; globalThis.VpnCommandGateway = VpnCommandGateway;`,
    scope
  );
  loadEtsModules(['services/VpnSessionController'], scope);
}
const flush = async () => { for (let i = 0; i < 30; i++) await Promise.resolve(); };
function deferred() {
  let resolve, reject;
  const promise = new Promise((a, b) => { resolve = a; reject = b; });
  return { promise, resolve, reject };
}
function fixture() {
  const f = {
    now: 1000000, files: new Map(), writes: [], timers: new Map(), timerId: 0,
    callbacks: [], observerOffs: 0, observerCreates: 0, nets: [{ netId: 1 }], caps: { bearerTypes: [1] },
    getNetsCalls: 0, capsCalls: 0, netGate: null, capsGate: null, queryError: null,
    ioError: false, polls: 0, starts: [], activeCommand: 0, events: []
  };
  const sandbox = {
    Date: { now: () => f.now }, console,
    setTimeout: (cb, ms) => { const id = ++f.timerId; f.timers.set(id, { cb, at: f.now + ms }); return id; },
    clearTimeout: id => f.timers.delete(id),
    fileIo: {
      OpenMode: { CREATE: 1, WRITE_ONLY: 2, TRUNC: 4 },
      statSync: path => { if (!f.files.has(path)) throw Error('missing'); return { size: Buffer.byteLength(f.files.get(path)) }; },
      readTextSync: path => { if (!f.files.has(path)) throw Error('missing'); return f.files.get(path); },
      openSync: path => { if (f.ioError) throw Error('I/O'); f.writes.push(['open', path]); f.files.set(path, ''); return { fd: path }; },
      writeSync: (fd, text) => { f.files.set(fd, text); f.writes.push(['write', fd]); return Buffer.byteLength(text); },
      fsyncSync: () => {},
      unlinkSync: path => { f.files.delete(path); },
      closeSync: () => {},
      renameSync: (from, to) => { f.files.set(to, f.files.get(from)); f.files.delete(from); f.writes.push(['rename', to]); }
    },
    connection: {
      NetBearType: { BEARER_CELLULAR: 0, BEARER_WIFI: 1, BEARER_VPN: 4, BEARER_ETHERNET: 3 },
      getAllNets: async () => { f.getNetsCalls++; if (f.netGate) await f.netGate.promise; if (f.queryError) throw f.queryError; return f.nets; },
      getNetCapabilities: async net => { f.capsCalls++; if (f.capsGate) await f.capsGate.promise; if (f.caps instanceof Error) throw f.caps; return typeof f.caps === 'function' ? f.caps(net) : f.caps; }
    },
    vpnExtension: {
      createVpnObserver: () => { f.observerCreates++; return {
        onAuthorizationResult: cb => f.callbacks.push(cb),
        offAuthorizationResult: () => { f.observerOffs++; }
      }; },
      stopVpnExtensionAbility: async () => { f.extensionStops = (f.extensionStops ?? 0) + 1; }
    },
    VpnCoreCommand: { CONNECT: 'connect' }, VpnCommandState: { STOPPED: 'stopped', NEEDS_LOGIN: 'needsLogin' }
  };
  vm.runInNewContext(clean(atomicSource) + '\n' + clean(policySource) + '\nglobalThis.Policy = VpnAutoRecovery;', sandbox);
  f.Policy = sandbox.Policy; f.policy = new sandbox.Policy(); f.sandbox = sandbox;
  f.intentFile = '/files/vpn-connect-intent.json';
  f.writeIntent = value => f.files.set(f.intentFile, typeof value === 'string' ? value : JSON.stringify(value));
  f.advance = async ms => {
    f.now += ms;
    for (const [id, item] of [...f.timers]) if (item.at <= f.now) { f.timers.delete(id); item.cb(); }
    await flush();
  };
  f.arm = () => { f.policy.request(f.now); assert.equal(f.policy.connected(f.now, f.now), true); f.policy.save('/files'); };
  return f;
}
function controllerFixture() {
  const f = fixture();
  loadVpnSessionController(f.sandbox);
  const state = {
    lifecycleGeneration: 1,
    appShellReady: true,
    hasAuthenticatedSession: true,
    controlServerConfirmed: true,
    connectInProgress: false,
    disconnectInProgress: false,
    loginInProgress: false,
    logoutInProgress: false,
    diagnosticActionInProgress: false,
    controlServerSwitching: false,
    backendStatus: 'Running',
    vpnStatus: ''
  };
  const host = {
    getFilesDir: () => '/files',
    getCacheDir: () => '/cache',
    getLifecycleGeneration: () => state.lifecycleGeneration,
    isAppShellReady: () => state.appShellReady,
    isAppLockRequired: () => false,
    isLogoutInProgress: () => state.logoutInProgress,
    isDiagnosticActionInProgress: () => state.diagnosticActionInProgress,
    isCacheClearInProgress: () => false,
    isTaildropSendActive: () => false,
    isTaildropReceiveInProgress: () => false,
    isTaildropMediaSaveInProgress: () => false,
    shouldPollHealthFast: () => false,
    getBackendStatus: () => state.backendStatus,
    setBackendStatus: s => { state.backendStatus = s; },
    getVpnStatus: () => state.vpnStatus,
    setVpnStatus: s => { state.vpnStatus = s; },
    isBackendReady: () => true,
    setBackendReady() {},
    isBackendInitializationVisible: () => false,
    setBackendInitializationVisible() {},
    setDevicesLoading() {},
    hasAuthenticatedSession: () => state.hasAuthenticatedSession,
    setHasAuthenticatedSession: v => { state.hasAuthenticatedSession = v; },
    isConnectInProgress: () => state.connectInProgress,
    setConnectInProgressState: value => { state.connectInProgress = value; },
    isDisconnectInProgress: () => state.disconnectInProgress,
    setDisconnectInProgress: value => { state.disconnectInProgress = value; },
    isLoginInProgress: () => state.loginInProgress,
    setLoginInProgress: value => { state.loginInProgress = value; },
    getLoginHandoffStatus: () => '',
    setLoginHandoffStatus() {},
    setLoginPromptKind() {},
    isAuthKeyLoginVisible: () => false,
    setAuthKeyLoginVisible() {},
    getAuthKeyInput: () => '',
    setAuthKeyInput() {},
    getAuthKeyStatus: () => '',
    setAuthKeyStatus() {},
    isControlServerConfirmed: () => state.controlServerConfirmed,
    setControlServerConfirmed: v => { state.controlServerConfirmed = v; },
    getControlServerURL: () => 'https://controlplane.tailscale.com',
    setControlServerURL() {},
    setControlServerInput() {},
    setControlServerStatus() {},
    setControlServerEditorVisible() {},
    setControlServerPresets() {},
    isControlServerSwitching: () => state.controlServerSwitching,
    setControlServerSwitching: v => { state.controlServerSwitching = v; },
    getAccountProfileId: () => 'default',
    setAccountProfileId() {},
    getAccountProfiles: () => [],
    setAccountProfiles() {},
    setAccountProfileStatus() {},
    getPeers: () => [],
    onPeersUpdated() {},
    onPeerPresenceInvalidated() {},
    setMeshArcReceiver() {},
    setAccountSummary() {},
    setAvatarLoadFailed() {},
    getExitNodes: () => [],
    setExitNodes() {},
    isExitNodeUpdateInProgress: () => false,
    setExitNodeUpdateInProgress() {},
    isExitNodeStatusFailed: () => false,
    setExitNodeNoneStatus() {},
    setExitNodeSelectedStatus() {},
    setExitNodeUnavailableStatus() {},
    setExitNodeRawStatus() {},
    getNetworkSettings: () => ({ routeAll: true, exitNodeAllowLANAccess: false }),
    setNetworkSettings() {},
    setNetworkSettingStatus() {},
    isRouteAllUpdateInProgress: () => false,
    setRouteAllUpdateInProgress() {},
    isExitNodeLanUpdateInProgress: () => false,
    setExitNodeLanUpdateInProgress() {},
    setTrafficDownloadBytes() {},
    setTrafficUploadBytes() {},
    setTrafficDownloadRate() {},
    setTrafficUploadRate() {},
    getTrafficSamples: () => [],
    setTrafficSamples() {},
    isVpnConflictDialogVisible: () => false,
    setVpnConflictDialogVisible() {},
    showVpnConflictAlertDialog() {},
    syncHomeTitleCompact() {},
    setHomeTitleCompact() {},
    deviceModel: () => 'test',
    harmonyOSHostinfoVersion: () => '6.0',
    openControlServerSettings: () => { throw Error('unexpected settings'); },
    openSecureLoginBrowser: async () => {},
    confirmControlServerSelection: () => undefined,
    invalidateAccountGuard() {},
    clearControlServerShellState() {},
    reloadTaildropStorageForActiveIdentity() {},
    resetTaildropSnapshot() {},
    applyBackendTaildropSnapshot() {},
    onLiveExtensionTick() {},
    resetStreamingStatesForDisconnect() {},
    autoProbeConnectedPeerServices() {},
    syncOfflinePeerStatusRefreshPolling() {},
    syncWindowPrivacyMode() {},
    logServiceStatusIfChanged() {},
    scheduleLifecycleTask: () => -1,
    recordDiagnosticEvent: (...args) => f.events.push(args)
  };
  const vpnCommandStateMachine = {
    begin: () => { f.activeCommand++; return f.activeCommand; },
    complete: id => { if (f.activeCommand === id) f.activeCommand = 0; },
    isActive: id => f.activeCommand === id && id > 0,
    timeout: id => { if (f.activeCommand === id) f.activeCommand = 0; }
  };
  const vpnCommandGateway = {
    startVpnExtension: async want => {
      f.startedWant = want;
      if (f.startGate) await f.startGate.promise;
      if (f.startError) throw f.startError;
    },
    stopVpnExtension: async () => { f.extensionStops = (f.extensionStops ?? 0) + 1; },
    writeCommandFile: (dir, name, text) => { f.files.set(dir + '/' + name, text); return true; }
  };
  const c = new f.sandbox.VpnSessionController(host, {
    vpnAutoRecovery: f.policy,
    vpnCommandStateMachine,
    vpnCommandGateway,
    systemVpnAbsent: () => f.Policy.systemVpnAbsent()
  });
  c.lastConfirmedVpnHeartbeatMs = f.now;
  c.refreshVpnProbeStatus = () => !!f.live;
  c.isConnecting = () => false;
  c.beginVpnConnectionAfterExitNodeUpdate = async () => { f.starts.push('normal-preflight'); };
  c.clearVpnBackendHandoffFiles = () => {};
  c.clearConnectionCompletionTimer = () => {};
  c.startConnectionPolling = () => { f.polls++; };
  c.refreshBackendStatus = async () => { f.uiBackendReads = (f.uiBackendReads ?? 0) + 1; };
  c.startBackend = () => { f.uiBackendStarts = (f.uiBackendStarts ?? 0) + 1; };
  c.tryFastReconnect = () => false;
  c.backendVpnConfigWithRecovery = async () => 'FAILED | no login';
  for (const key of Object.keys(state)) {
    Object.defineProperty(c, key, {
      get: () => state[key],
      set: v => { state[key] = v; },
      configurable: true
    });
  }
  f.c = c;
  f.host = host;
  f.state = state;
  f.observeMissing = async () => {
    f.now += 15000; await c.maybeAutoReconnectVpn(1);
    f.now += 15000;
  };
  return f;
}

test('no explicit intent and an unconnected first request cannot auto-reconnect', () => {
  const f = fixture();
  assert.equal(f.policy.takeAttempt(0, true, f.now), false);
  f.policy.request(f.now);
  assert.equal(f.policy.wanted(), true);
  assert.equal(f.policy.takeAttempt(0, true, f.now + 900000), false);
});
test('only a current nonfuture connection heartbeat arms the requested intent', () => {
  const f = fixture(); f.policy.request(f.now);
  assert.equal(f.policy.connected(f.now - 1, f.now), false);
  assert.equal(f.policy.connected(f.now + 1, f.now), false);
  assert.equal(f.policy.connected(f.now, f.now), true);
  assert.equal(f.policy.connected(f.now, f.now), false);
});
test('same-clock new request advances token and invalidates the cancelled old intent', () => {
  const f = fixture(); f.arm(); const old = f.policy.token();
  f.policy.cancel(); assert.equal(f.policy.current(old), false);
  f.policy.request(f.now); assert.equal(f.policy.token(), old + 1);
  assert.equal(f.policy.current(old), false);
});
test('intent persistence atomically renames a temporary file and reports write failure', () => {
  const f = fixture(); f.arm();
  assert.equal(f.writes.at(-1)[0], 'rename');
  assert.equal(f.files.has(f.intentFile + '.tmp'), false);
  assert.equal([...f.files.keys()].some(k => k.endsWith('.tmp')), false);
  const previous = f.files.get(f.intentFile); f.ioError = true;
  assert.equal(f.policy.save('/files'), false);
  assert.equal(f.files.get(f.intentFile), previous);
});
test('restore accepts a previously armed intent but never a pending first connection', () => {
  const f = fixture(); f.arm();
  const restored = new f.Policy(); restored.restore('/files');
  assert.equal(restored.wanted(), true);
  f.policy.request(f.now + 1); f.policy.save('/files'); restored.cancel(); restored.restore('/files');
  assert.equal(restored.wanted(), false);
});
for (const [name, value] of [
  ['absent', undefined], ['malformed', '{'], ['oversize', 'x'.repeat(1025)],
  ['cancelled', { desired: false, requestedAtMs: 1, connectedAtMs: 2 }],
  ['future', { desired: true, requestedAtMs: 1000001, connectedAtMs: 1000002 }],
  ['unconfirmed', { desired: true, requestedAtMs: 100, connectedAtMs: 0 }],
  ['old connection', { desired: true, requestedAtMs: 100, connectedAtMs: 99 }]
]) test('restore does not enable recovery for ' + name + ' intent', () => {
  const f = fixture(); if (value !== undefined) f.writeIntent(value);
  f.policy.restore('/files'); assert.equal(f.policy.wanted(), false);
});
test('extension launch requires the current persisted token and desired flag', () => {
  const f = fixture(); f.policy.request(f.now); f.policy.save('/files'); const old = f.policy.token();
  assert.equal(f.Policy.permitsStart('/files', old), true);
  f.policy.cancel(); f.policy.save('/files'); assert.equal(f.Policy.permitsStart('/files', old), false);
  f.policy.request(f.now + 1); f.now++; f.policy.save('/files');
  assert.equal(f.Policy.permitsStart('/files', old), false);
  assert.equal(f.Policy.permitsStart('/files', f.policy.token()), true);
});
test('recovery needs both a stale heartbeat and fifteen continuous seconds of confirmed absence', () => {
  const f = fixture(); f.arm();
  assert.equal(f.policy.takeAttempt(f.now, true, f.now + 14999), false);
  assert.equal(f.policy.takeAttempt(f.now, true, f.now + 15000), false);
  assert.equal(f.policy.takeAttempt(f.now, true, f.now + 29999), false);
  assert.equal(f.policy.takeAttempt(f.now, true, f.now + 30000), true);
});
test('an existing or unknown VPN resets the continuous absence window', () => {
  const f = fixture(); f.arm(); const hb = f.now;
  assert.equal(f.policy.takeAttempt(hb, true, hb + 15000), false);
  assert.equal(f.policy.takeAttempt(hb, false, hb + 29999), false);
  assert.equal(f.policy.takeAttempt(hb, true, hb + 30000), false);
  assert.equal(f.policy.takeAttempt(hb, true, hb + 44999), false);
  assert.equal(f.policy.takeAttempt(hb, true, hb + 45000), true);
});
test('attempts honor 15/30/60/120/300-second waits and then keep retrying every 300 seconds', () => {
  const f = fixture(); f.arm(); const hb = f.now;
  f.now += 15000; assert.equal(f.policy.takeAttempt(hb, true, f.now), false);
  for (const delay of [15000, 30000, 60000, 120000, 300000, 300000, 300000]) {
    assert.equal(f.policy.takeAttempt(hb, true, f.now + delay - 1), false, 'must wait ' + delay);
    f.now += delay; assert.equal(f.policy.takeAttempt(hb, true, f.now), true);
  }
  assert.equal(f.policy.wanted(), true, 'a long outage never drops the user intent');
});
test('a single recovered heartbeat does not reset budget; thirty stable seconds do', () => {
  const f = fixture(); f.arm(); const hb = f.now;
  f.policy.takeAttempt(hb, true, hb + 15000);
  let now = hb + 30000; assert.equal(f.policy.takeAttempt(hb, true, now), true);
  f.policy.connected(now, now);
  f.policy.takeAttempt(hb, true, now + 1);
  assert.equal(f.policy.takeAttempt(hb, true, now + 15001), false);
  now += 300000; f.policy.connected(now, now); f.policy.connected(now + 29999, now + 29999);
  assert.equal(f.policy.attempts, 1);
  f.policy.connected(now + 30000, now + 30000);
  assert.equal(f.policy.attempts, 0);
});
test('system query confirms absence only after every listed network has known non-VPN capabilities', async () => {
  const f = fixture(); f.nets = [{ netId: 1 }, { netId: 2 }];
  assert.equal(await f.Policy.systemVpnAbsent(), true); assert.equal(f.capsCalls, 2);
  f.caps = net => ({ bearerTypes: [net.netId === 2 ? 4 : 1] });
  assert.equal(await f.Policy.systemVpnAbsent(), false);
  assert.equal(await f.Policy.systemVpnPresent(), true);
  f.caps = net => ({ bearerTypes: [1] });
  assert.equal(await f.Policy.systemVpnPresent(), false);
  f.nets = [];
  assert.equal(await f.Policy.systemVpnPresent(), false);
  f.nets = [{ netId: 1 }];
  f.netGate = deferred();
  let presentResult;
  const pendingPresent = f.Policy.systemVpnPresent().then(value => { presentResult = value; });
  await flush(); await f.advance(1500); await pendingPresent;
  assert.equal(presentResult, false);
});
for (const [name, configure] of [
  ['empty network list', f => { f.nets = []; }],
  ['oversized network list', f => { f.nets = Array.from({ length: 33 }, (_, netId) => ({ netId })); }],
  ['network query rejection', f => { f.queryError = Error('denied'); }],
  ['capability rejection', f => { f.caps = Error('denied'); }],
  ['missing bearer list', f => { f.caps = {}; }],
  ['empty bearer list', f => { f.caps = { bearerTypes: [] }; }]
]) test('unknown system state never authorizes recovery: ' + name, async () => {
  const f = fixture(); configure(f); assert.equal(await f.Policy.systemVpnAbsent(), false);
});
for (const gate of ['netGate', 'capsGate']) test('delayed ' + gate + ' times out without late authorization', async () => {
  const f = fixture(); f[gate] = deferred(); let result;
  const pending = f.Policy.systemVpnAbsent().then(value => { result = value; });
  await flush(); await f.advance(2000); await pending; assert.equal(result, false);
  f[gate].resolve(); await flush(); assert.equal(result, false);
});
test('authorization watchers ignore removed and replaced observer callbacks', () => {
  const f = fixture(); let denies = 0;
  f.policy.watchAuthorization(() => denies++); const old = f.callbacks.at(-1);
  f.policy.watchAuthorization(() => denies++); const current = f.callbacks.at(-1);
  old(false); assert.equal(denies, 0); current(true); assert.equal(denies, 0);
  current(false); assert.equal(denies, 1);
  f.policy.stopObservingAuthorization(); current(false); assert.equal(denies, 1);
});

test('authorization observer is retained across repeated connection and cancellation cycles', () => {
  const f = fixture();
  for (let i = 0; i < 20; i++) {
    f.policy.watchAuthorization(() => assert.fail('removed callback'));
    f.policy.stopObservingAuthorization();
  }
  for (const callback of f.callbacks) callback(false);
  assert.equal(f.observerCreates, 1);
  assert.equal(f.observerOffs, 20);
});

test('a retired component cannot unregister the current owner of the shared native observer', () => {
  const f = fixture();
  const next = new f.Policy();
  let denied = 0;
  f.policy.watchAuthorization(() => assert.fail('old component callback'));
  const old = f.callbacks.at(-1);
  next.watchAuthorization(() => denied++);
  const current = f.callbacks.at(-1);
  const offs = f.observerOffs;
  f.policy.stopObservingAuthorization();
  assert.equal(f.observerOffs, offs);
  old(false);
  current(false);
  assert.equal(denied, 1);
  assert.equal(f.observerCreates, 1);
  next.stopObservingAuthorization();
  current(false);
  assert.equal(denied, 1);
});
test('armed controller suppresses UI backend fallback when absence is unknown', async () => {
  const f = controllerFixture(); f.arm(); f.caps = Error('unknown');
  await f.c.refreshOrRecoverBackend(1);
  assert.equal(f.uiBackendReads ?? 0, 0); assert.equal(f.uiBackendStarts ?? 0, 0);
  assert.equal(f.starts.length, 0);
});
test('recovery reuses the real normal connection preflight without creating a new intent', async () => {
  const f = controllerFixture(); f.arm(); const token = f.policy.token(); await f.observeMissing();
  await f.c.maybeAutoReconnectVpn(1); await flush();
  assert.deepEqual(f.starts, ['normal-preflight']); assert.equal(f.policy.token(), token);
  assert.ok(f.c.vpnAutoRecoveryCommandId > 0);
});
for (const change of ['cancel', 'new-intent', 'lifecycle', 'live', 'disconnect']) {
  test('async system query cannot start after ' + change, async () => {
    const f = controllerFixture(); f.arm(); await f.observeMissing();
    f.netGate = deferred(); const pending = f.c.maybeAutoReconnectVpn(1); await flush();
    if (change === 'cancel') f.c.cancelVpnAutoRecovery();
    if (change === 'new-intent') f.policy.request(f.now);
    if (change === 'lifecycle') f.c.lifecycleGeneration++;
    if (change === 'live') f.live = true;
    if (change === 'disconnect') f.c.disconnectInProgress = true;
    f.netGate.resolve(); await pending; assert.equal(f.starts.length, 0);
    if (change === 'cancel') assert.equal(JSON.parse(f.files.get(f.intentFile)).desired, false);
  });
}
test('overlapping health checks share the in-flight system query', async () => {
  const f = controllerFixture(); f.arm(); f.netGate = deferred();
  const first = f.c.maybeAutoReconnectVpn(1); await flush();
  assert.equal(await f.c.maybeAutoReconnectVpn(1), true);
  assert.equal(f.getNetsCalls, 1);
  f.netGate.resolve(); await first; assert.equal(f.c.vpnAutoRecoveryInFlight, false);
});
test('real start request carries the intent token; denied authorization cancels persisted intent', async () => {
  const f = controllerFixture(); f.arm(); f.activeCommand = 1; f.c.connectCommandId = 1; f.startGate = deferred();
  f.c.requestVpnExtensionStart(1);
  assert.equal(f.startedWant.parameters.mesharcIntentMs, f.policy.token());
  f.callbacks.at(-1)(false);
  assert.equal(f.policy.wanted(), false);
  assert.equal(JSON.parse(f.files.get(f.intentFile)).desired, false);
  f.startGate.resolve(); await flush(); assert.equal(f.polls, 0);
});
test('old denied authorization callback cannot cancel a replacement start', async () => {
  const f = controllerFixture(); f.arm(); f.activeCommand = 1; f.c.requestVpnExtensionStart(1); const old = f.callbacks.at(-1);
  f.policy.request(f.now + 1); f.now++; f.activeCommand = 2; f.c.requestVpnExtensionStart(2);
  old(false); assert.equal(f.policy.wanted(), true); assert.equal(f.activeCommand, 2);
  await flush();
});
for (const [name, automatic, code, retained] of [
  ['automatic transient', true, 500, true], ['automatic denied', true, 201, false],
  ['automatic invalid authorization', true, 2203001, false], ['manual failure', false, 500, false]
]) test(name + ' start failure handles recovery intent', async () => {
  const f = controllerFixture(); f.arm(); f.activeCommand = 1;
  f.c.vpnAutoRecoveryCommandId = automatic ? 1 : 0; f.startError = { code };
  f.c.requestVpnExtensionStart(1); await flush(); assert.equal(f.policy.wanted(), retained);
  assert.equal(f.activeCommand, 0);
});
test('real preflight login failure cancels automatic recovery', async () => {
  const f = controllerFixture(); f.arm(); f.activeCommand = 1; f.c.connectCommandId = 1;
  await f.c.startVpnProbe(1);
  assert.equal(f.policy.wanted(), false); assert.equal(f.activeCommand, 0);
});
test('manual cancellation invalidates the extension startup guard before any TUN work', () => {
  const f = fixture(); f.arm(); const token = f.policy.token(); f.policy.cancel(); f.policy.save('/files');
  const methods = ['startupIntentAllowed', 'onCreate'].map(n => method(extensionSource, n)).join('\n');
  vm.runInNewContext(clean('class Extension {\n' + methods + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension(); e.context = { filesDir: '/files' };
  e.recordDiagnosticEvent = () => { throw Error('cancelled start must not initialize'); };
  e.runtimeDiagnostic = { start() {} };
  e.onCreate({ parameters: { mesharcIntentMs: token } });
  assert.equal(e.destroying, true); assert.equal(f.extensionStops, 1);
  assert.equal(e.explicitStopRequested, true, 'rejecting a stale start is the app stopping itself');
});

function probeStatus(f, status, heartbeatMs) {
  f.files.set('/files/vpn-probe-status.txt', `${status} | heartbeatMs=${heartbeatMs}`);
  f.sandbox.fileIo.accessSync = path => f.files.has(path);
  return f.sandbox.VpnSessionController.prototype.refreshVpnProbeStatus.call(f.c);
}
test('a VPN stopped outside the app ends the auto-reconnect intent', () => {
  const f = controllerFixture(); f.arm(); f.now += 1000;
  probeStatus(f, 'VPN extension destroyed | system stop', f.now);
  assert.equal(f.policy.wanted(), false);
  assert.equal(JSON.parse(f.files.get(f.intentFile)).desired, false);
  assert.ok(f.events.some(event => event[0] === 'vpn_system_stop_observed'));
});
for (const [name, status, offset] of [
  ['an app-initiated stop', 'VPN extension destroyed', 1000],
  ['an outside stop of an older session', 'VPN extension destroyed | system stop', -1]
]) test(name + ' keeps the auto-reconnect intent', () => {
  const f = controllerFixture(); f.arm(); const heartbeat = f.now + offset; f.now += 1000;
  probeStatus(f, status, heartbeat);
  assert.equal(f.policy.wanted(), true);
  assert.equal(JSON.parse(f.files.get(f.intentFile)).desired, true);
});
test('the app records its own stop before it stops the extension', async () => {
  const f = controllerFixture(); const order = [];
  f.c.vpnCommandStateMachine.currentLifecycleGeneration = () => 1;
  f.c.vpnCommandGateway.writeCommandFile = (dir, name, text) => { order.push(['mark', dir, name, JSON.parse(text).requestedAtMs]); return true; };
  f.c.vpnCommandGateway.stopVpnExtension = async () => { order.push(['stop']); };
  f.c.recoverFailedVpnExtension('FAILED | VPN probe TUN | code=1');
  await flush();
  assert.deepEqual(order.slice(0, 2), [['mark', '/files', 'vpn-app-stop.json', f.now], ['stop']]);
});
test('the extension reports an outside stop only when the app did not ask for it', () => {
  const f = fixture(); loadEtsModules(['services/VpnStopOrigin'], f.sandbox);
  vm.runInContext(clean('class Extension {\n' + method(extensionSource, 'destroyedStatus') + '\n}') +
    '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension(); e.context = { filesDir: '/files' }; e.explicitStopRequested = false;
  assert.equal(e.destroyedStatus(), 'VPN extension destroyed | system stop');
  f.files.set('/files/vpn-app-stop.json', JSON.stringify({ requestedAtMs: f.now - 1000 }));
  assert.equal(e.destroyedStatus(), 'VPN extension destroyed');
  f.now += 31000;
  assert.equal(e.destroyedStatus(), 'VPN extension destroyed | system stop', 'an old app stop does not cover a new stop');
  e.explicitStopRequested = true;
  assert.equal(e.destroyedStatus(), 'VPN extension destroyed');
  // A stop record written before this extension instance was created cannot mask a later outside stop.
  e.explicitStopRequested = false;
  e.createdAtMs = f.now;
  f.files.set('/files/vpn-app-stop.json', JSON.stringify({ requestedAtMs: f.now - 1000 }));
  assert.equal(e.destroyedStatus(), 'VPN extension destroyed | system stop');
});
test('overlapping old onDestroy preserves app-stop while same-ms new session still detects outside stops', async () => {
  const f = controllerFixture();
  loadEtsModules(['services/VpnStopOrigin'], f.sandbox);
  const methods = ['startupIntentAllowed', 'onCreate', 'destroyedStatus'].map(n => method(extensionSource, n)).join('\n');
  vm.runInContext(clean('class Extension {\n' + methods + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);

  f.arm();
  const oldToken = f.policy.token();
  const oldCreatedAt = f.now;
  f.now += 1000;

  // App stops the first session, then immediately starts a new session in the same millisecond
  // before the old extension process reaches onDestroy().
  f.c.cancelVpnAutoRecovery();
  await f.c.stopVpnExtensionForApp();

  f.policy.request(f.now);
  f.policy.save('/files');
  const newToken = f.policy.token();
  f.activeCommand = 1;
  f.c.connectCommandId = 1;
  f.c.requestVpnExtensionStart(1);

  const oldExt = new f.sandbox.Extension();
  oldExt.context = { filesDir: '/files' };
  oldExt.explicitStopRequested = false;
  oldExt.createdAtMs = oldCreatedAt;
  oldExt.startupIntentMs = oldToken;

  const newExt = new f.sandbox.Extension();
  newExt.context = { filesDir: '/files' };
  newExt.explicitStopRequested = false;
  newExt.createdAtMs = f.now;
  newExt.startupIntentMs = newToken;

  f.now += 10;
  assert.equal(oldExt.destroyedStatus(), 'VPN extension destroyed',
    'starting a new session must not erase the pending app-stop for the overlapping old onDestroy');
  probeStatus(f, oldExt.destroyedStatus(), f.now);
  assert.equal(f.policy.wanted(), true, 'late old onDestroy must not cancel the new session intent');

  assert.equal(newExt.destroyedStatus(), 'VPN extension destroyed | system stop',
    'same-ms new session must not inherit the previous session app-stop record');
  probeStatus(f, newExt.destroyedStatus(), f.now);
  assert.equal(f.policy.wanted(), false, 'outside stop of the new session ends the new intent');

  // Narrow overlap: if a newer connect intent was already requested in the UI before the app
  // stops a lingering older extension instance, that older instance (oldToken < recordedToken)
  // is still covered as an app-initiated stop and must not emit system stop.
  f.policy.request(f.now + 100);
  f.policy.save('/files');
  await f.c.stopVpnExtensionForApp();
  assert.equal(oldExt.destroyedStatus(), 'VPN extension destroyed',
    'older lingering instance stopped after a newer intent token was allocated is still app-stopped');

  // VpnCommandGateway.writeCommandFile writes atomically via .tmp -> renameSync so readers in the
  // extension process never observe a truncated vpn-app-stop.json mid-write.
  const realGateway = new f.sandbox.VpnCommandGateway();
  f.writes.length = 0;
  f.sandbox.fileIo.accessSync = p => f.files.has(p);
  assert.equal(realGateway.writeCommandFile('/files', 'vpn-app-stop.json', '{"requestedAtMs":123}'), true);
  assert.ok(f.writes.some(([op, target]) => op === 'open' && target === '/files/vpn-app-stop.json.tmp'),
    'writeCommandFile must stage through .tmp');
  assert.ok(f.writes.some(([op, target]) => op === 'rename' && target === '/files/vpn-app-stop.json'),
    'writeCommandFile must atomically rename into place');

  // Early onCreate scope failure must still stamp createdAtMs before returning.
  const fEarly = fixture();
  loadEtsModules(['services/VpnStopOrigin'], fEarly.sandbox);
  vm.runInContext(clean('class Extension {\n' + methods + '\n}') + '\nglobalThis.Extension = Extension;', fEarly.sandbox);
  fEarly.policy.request(fEarly.now);
  fEarly.policy.save('/files');
  const earlyFailToken = fEarly.policy.token();
  fEarly.files.set('/files/vpn-app-stop.json', JSON.stringify({ requestedAtMs: fEarly.now - 5 }));
  fEarly.sandbox.ControlServerConfig = { load: () => ({ confirmed: true, controlURL: 'https://test.invalid' }) };
  fEarly.sandbox.ControlServerPresets = { ensure: () => undefined };
  const earlyExt = new fEarly.sandbox.Extension();
  earlyExt.context = { filesDir: '/files' };
  earlyExt.explicitStopRequested = false;
  earlyExt.serverProfileToken = '';
  earlyExt.runtimeDiagnostic = { start() {} };
  earlyExt.memoryRelief = { register() {} };
  earlyExt.recordDiagnosticEvent = () => { throw Error('must return on early scope failure'); };
  let earlyStatus = '';
  earlyExt.writeStatus = status => { earlyStatus = status; };
  earlyExt.onCreate({ parameters: { mesharcIntentMs: earlyFailToken } });
  assert.equal(earlyStatus, 'FAILED | VPN cache scope unavailable');
  assert.equal(earlyExt.createdAtMs, fEarly.now);
  assert.equal(earlyExt.destroyedStatus(), 'VPN extension destroyed | system stop');
});
test('restore resets in-memory intent when the persisted intent file was deleted or cancelled', () => {
  const f = fixture(); f.arm();
  f.files.delete(f.intentFile);
  f.policy.restore('/files');
  assert.equal(f.policy.wanted(), false);
  assert.equal(f.policy.armed(), false);
});
test('recoverFailedVpnExtension cancels unarmed intent and avoids UI backend churn while armed', async () => {
  const fUnarmed = controllerFixture();
  fUnarmed.policy.request(fUnarmed.now); fUnarmed.policy.save('/files');
  fUnarmed.c.vpnCommandStateMachine.currentLifecycleGeneration = () => 1;
  fUnarmed.c.recoverFailedVpnExtension('FAILED | VPN probe TUN | code=1');
  await flush();
  assert.equal(fUnarmed.policy.wanted(), false, 'failed initial manual connect cancels unarmed intent');
  assert.equal(fUnarmed.uiBackendStarts ?? 0, 1);

  const fArmed = controllerFixture(); fArmed.arm();
  let ready = false;
  let loading = true;
  fArmed.c.host.setBackendReady = v => { ready = v; };
  fArmed.c.host.setDevicesLoading = v => { loading = v; };
  fArmed.c.vpnCommandStateMachine.currentLifecycleGeneration = () => 1;
  fArmed.c.recoverFailedVpnExtension('FAILED | VPN DNS | reconfiguration unavailable');
  await flush();
  assert.equal(fArmed.policy.armed(), true, 'armed session stays eligible for auto-reconnect');
  assert.equal(fArmed.uiBackendStarts ?? 0, 0, 'does not boot UI tsnet right before auto-reconnect');
  assert.equal(ready, true, 'UI shell stays interactive while waiting for auto-reconnect');
  assert.equal(loading, false, 'devices spinner is cleared while waiting for auto-reconnect');
});
test('foreign VPN active after settled terminal failure requires 15s settle + 3 consecutive polls and throttles offline probes', async () => {
  const f = controllerFixture();
  f.arm();
  const token = f.policy.token();
  f.c.backendStatus = 'STOPPED';
  f.c.vpnCommandStateMachine.currentLifecycleGeneration = () => 1;
  f.c.recoverFailedVpnExtension('FAILED | VPN DNS | reconfiguration unavailable');
  await flush();

  const terminatedAt = f.now;
  f.files.set('/files/vpn-probe-status.txt', `VPN extension destroyed | heartbeatMs=${terminatedAt}`);

  // Even at +10 s (< 15 s settle window), slow kernel teardown reporting BEARER_VPN must NOT cancel recovery.
  f.caps = { bearerTypes: [4] };
  f.now = terminatedAt + 10000;
  for (let i = 0; i < 4; i++) {
    await f.c.refreshOrRecoverBackend(1);
  }
  assert.equal(f.policy.wanted(), true, 'within 15 s settle window, BEARER_VPN never cancels recovery');
  assert.equal(f.uiBackendStarts ?? 0, 0);

  // Offline (> 15 s settle window, 0 active nets): keep armed recovery waiting AND throttle extra present probes.
  f.now = terminatedAt + 16000;
  f.nets = [];
  const netsBeforeOfflinePolls = f.getNetsCalls;
  for (let tick = 0; tick < 4; tick++) {
    f.now += 1000;
    await f.c.refreshOrRecoverBackend(1);
  }
  const offlineNetQueries = f.getNetsCalls - netsBeforeOfflinePolls;
  assert.equal(f.policy.wanted(), true, 'offline state keeps armed auto-recovery waiting');
  assert.ok(offlineNetQueries <= 5, `offline polls must throttle duplicate present checks (got ${offlineNetQueries} getAllNets calls across 4 polls)`);
  assert.equal(f.uiBackendStarts ?? 0, 0);

  // Stale non-terminal Running status with BEARER_VPN: could be our own stalled extension, never hijack.
  f.now += 6000;
  f.nets = [{ netId: 1 }];
  f.caps = { bearerTypes: [4] };
  f.files.set('/files/vpn-probe-status.txt', `OK | state=Running | tun=true | heartbeatMs=${token + 500}`);
  for (let i = 0; i < 3; i++) {
    await f.c.refreshOrRecoverBackend(1);
  }
  assert.equal(f.policy.wanted(), true, 'non-terminal status with BEARER_VPN never cancels own session');
  assert.equal(f.uiBackendStarts ?? 0, 0);

  // Transient 1-2 poll BEARER_VPN blip followed by absence resets streak instead of cancelling recovery.
  f.files.set('/files/vpn-probe-status.txt', `VPN extension destroyed | heartbeatMs=${terminatedAt}`);
  await f.c.refreshOrRecoverBackend(1);
  await f.c.refreshOrRecoverBackend(1);
  assert.equal(f.policy.wanted(), true, 'fewer than 3 consecutive foreign-VPN observations must not cancel');
  f.caps = { bearerTypes: [1] };
  await f.c.refreshOrRecoverBackend(1);
  assert.equal(f.policy.wanted(), true);

  // 3 consecutive confirmed polls after >= 15 s settle window cancel armed recovery and start UI backend.
  f.caps = { bearerTypes: [4] };
  await f.c.refreshOrRecoverBackend(1);
  assert.equal(f.policy.wanted(), true);
  await f.c.refreshOrRecoverBackend(1);
  assert.equal(f.policy.wanted(), true);
  await f.c.refreshOrRecoverBackend(1);
  assert.equal(f.policy.wanted(), false, '3 consecutive settled observations of foreign BEARER_VPN cancel recovery');
  assert.equal(f.uiBackendStarts ?? 0, 1, 'UI backend recovers once foreign VPN blocks auto-reconnect');
  assert.ok(f.events.some(event => event[0] === 'vpn_foreign_active_observed'));
});


function extensionFixture() {
  const f = fixture(); f.arm(); f.trace = []; f.gates = new Map(); f.statuses = [];
  f.dnsEnabled = false; f.dnsReads = 0; f.dnsMismatch = false; f.dnsStatus = [];
  f.profileToken = 'default:0'; f.nativeRoots = [];
  f.pause = async name => { f.trace.push(name); const gate = f.gates.get(name); if (gate) await gate.promise; };
  Object.assign(f.sandbox, {
    BUNDLE_NAME: 'test', DOMAIN: 1, TAG: 'test', VPN_EXISTS_ERROR_CODE: 2203002, VPN_DNS_PLAN_RETRY_DELAY_MS: 30000,
    ControlServerConfig: { load: () => ({ confirmed: true, controlURL: 'https://test.invalid' }) },
    ControlServerPresets: { ensure: () => ({ servers: [] }) },
    AccountProfiles: { token: () => f.profileToken },
    TailnetDnsPreferences: { enabled: () => f.dnsEnabled },
    DnsSettingsStore: {
      load: () => ({ enabled: !!f.customDnsEnabled, primary: '2001:db8::53', secondary: '', searchDomains: ['corp.test'] }),
      upstreams: settings => settings.enabled ? [settings.primary] : []
    },
    PhysicalDnsService: { read: async () => { await f.pause('dns-physical'); return { networkId: 1, resolvers: ['192.0.2.53'] }; } },
    DnsRuntimeService: {
      stage: async (...args) => { f.dnsStageArgs = args; if (f.dnsEnabled || f.customDnsEnabled) await f.pause('dns-stage'); },
      read: async () => {
        const count = ++f.dnsReads; await f.pause(count === 1 ? 'dns-first-plan' : 'dns-final-plan');
        return { schemaVersion: 1, session: (count === 1 ? 'a' : 'b').repeat(32), revision: 1, state: 'ready',
          dnsAddresses: ['100.100.100.100'], searchDomains: [count > 1 && f.dnsMismatch ? 'changed.test' : 'private.test'] };
      },
      sameConfiguration: (a,b) => JSON.stringify(a.dnsAddresses) === JSON.stringify(b.dnsAddresses) && JSON.stringify(a.searchDomains) === JSON.stringify(b.searchDomains)
    },
    hilog: { info() {}, error() {} },
    DiagnosticPrivacy: { classifyError: () => ({ code: -1 }) },
    nativeBridge: {
      tunFdProbe: () => 'OK',
      backendStart: () => { f.trace.push('dns-bootstrap-start'); return 'OK | state=Running'; },
      backendVpnConfigAsync: async () => '100.64.0.1|fd7a:115c:a1e0::1',
      backendRestartWithTunAsync: async root => { f.nativeRoots.push(root); await f.pause('restart'); return 'OK | state=Running'; },
      backendStopAsync: async () => { f.trace.push('native-stop'); return 'OK'; },
      backendPeerProbeAsync: async () => { await f.pause('peer'); return 'OK'; }
    }
  });
  const methods = ['startupIntentAllowed', 'createProbeTun', 'stopCancelledStartup',
    'finishDestroyedBackend', 'stopNativeBackend', 'finishNativeStop', 'waitForDnsSystemPlan',
    'refreshPhysicalDnsBase'].map(n => method(extensionSource, n)).join('\n');
  vm.runInNewContext(clean('class Extension {\n' + methods + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension();
  f.originalConnection = {
    destroy: async () => { f.trace.push('tun-destroy'); },
    protectProcessNet: async () => { await f.pause('protect'); }
  };
  Object.assign(e, {
    context: { filesDir: '/files' }, startupIntentMs: f.policy.token(),
    serverControlURL: 'https://test.invalid', serverProfileId: 'default',
    serverProfileToken: f.profileToken, serverStateRoot: '/files/tailscale',
    vpnConnection: f.originalConnection, tunFd: -1,
    destroying: false, explicitStopRequested: false, backendStopInFlight: false,
    dnsObserver: { stop() {} },
    writeDnsSystemStatus: (state,applied) => f.dnsStatus.push({state,applied}),
    recordDiagnosticEvent: (...args) => f.events.push(args),
    writeStatus: value => f.statuses.push(value), writeVpnConfigSummary: () => {},
    restoreBackendVpnConfig: async () => { await f.pause('restore'); return '100.64.0.1|fd7a:115c:a1e0::1'; },
    createTunWithConflictReplacement: async () => { await f.pause('create'); return 7; },
    requestUiBackendHandoff: async () => { await f.pause('handoff'); return 'OK'; },
    deviceModel: () => 'test', harmonyOSHostinfoVersion: () => 'test',
    waitForVpnBackend: async () => { await f.pause('wait'); return 'OK | state=Running'; },
    startStatusUpdates: () => f.trace.push('status-start'),
    networkMonitor: { start: () => f.trace.push('monitor-start') },
    writePeerStatus: () => f.trace.push('peer-status')
  });
  f.e = e;
  return f;
}
test('DNS-on compiles before TUN creation and verifies the new engine before marking applied', async () => {
  const f = extensionFixture(); f.dnsEnabled = true;
  await f.e.createProbeTun();
  assert.ok(f.trace.indexOf('handoff') < f.trace.indexOf('dns-bootstrap-start'));
  assert.ok(f.trace.indexOf('dns-first-plan') < f.trace.indexOf('create'));
  assert.ok(f.trace.indexOf('restart') < f.trace.indexOf('dns-final-plan'));
  assert.equal(f.trace.filter(x => x === 'handoff').length, 1);
  assert.equal(f.e.dnsSystemPlan.session, 'b'.repeat(32));
  assert.equal(f.dnsStatus.at(-1).applied, true);
});
test('DNS-on mismatched new-session plan destroys the new TUN and stops its backend', async () => {
  const f = extensionFixture(); f.dnsEnabled = true; f.dnsMismatch = true;
  await f.e.createProbeTun();
  assert.ok(f.trace.includes('tun-destroy')); assert.ok(f.trace.includes('native-stop'));
  assert.equal(f.trace.includes('status-start'), false); assert.equal(f.dnsStatus.at(-1).applied, false);
});

test('an unverified handed-off VPN config cannot publish a connected tunnel', async () => {
  const f = extensionFixture();
  const failure = 'FAILED | VPN config | exit route unavailable';
  f.e.restoreBackendVpnConfig = async () => {
    f.e.usedPreStagedConnectConfig = true;
    return '100.64.0.1|fd7a:115c:a1e0::1|10.20.0.0/16';
  };
  f.e.waitForVpnBackend = async () => 'OK | state=Running | tun=true';
  f.sandbox.nativeBridge.backendVpnConfigAsync = async () => failure;
  f.e.persistLastVpnConnectConfig = () => f.trace.push('persist');

  await f.e.createProbeTun();

  assert.equal(f.e.tunFd, -1);
  assert.equal(f.statuses.at(-1), failure);
  assert.equal(f.statuses.some(status => status.includes('tun=true')), false);
  assert.equal(f.events.some(event => event[0] === 'vpn_connected'), false);
  assert.ok(f.trace.includes('tun-destroy'));
  assert.ok(f.trace.includes('native-stop'));
  assert.equal(f.trace.includes('persist'), false);
});

test('an unavailable exit route cannot be installed from a handed-off default route', async () => {
  const f = extensionFixture();
  const failure = 'FAILED | VPN config | exit route unavailable';
  const restore = method(extensionSource, 'restoreBackendVpnConfig');
  vm.runInNewContext(clean('class Restore {\n' + restore + '\n}\nglobalThis.Restore = Restore;'), f.sandbox);
  f.e.restoreBackendVpnConfig = f.sandbox.Restore.prototype.restoreBackendVpnConfig;
  f.e.consumeVpnConnectConfig = () => '100.64.0.1|fd7a:115c:a1e0::1|0.0.0.0/0,::/0';
  f.sandbox.nativeBridge.backendVpnConfigAsync = async () => failure;
  f.sandbox.setTimeout = queueMicrotask;

  await f.e.createProbeTun();

  assert.equal(f.trace.includes('create'), false);
  assert.ok(f.trace.includes('dns-bootstrap-start'));
  assert.ok(f.trace.includes('native-stop'));
  assert.equal(f.statuses.at(-1), failure);
});

test('MagicDNS degraded at startup schedules recovery when physical DNS comes back', async () => {
  const f = extensionFixture();
  f.dnsEnabled = true;
  let physicalAvailable = false;
  let rebuilds = 0;
  f.sandbox.PhysicalDnsService.read = async () => {
    if (!physicalAvailable) throw new Error('physical DNS unavailable');
    return { networkId: 1, resolvers: ['192.0.2.53'] };
  };
  f.e.waitForVpnBackend = async () => 'OK | state=Running | tun=true';
  f.e.writeStatus = status => { f.e.currentVisibleStatus = status; };
  f.e.rebuildDnsVpn = async () => { rebuilds++; };

  await f.e.createProbeTun();
  assert.equal(f.e.tunFd, 7);
  assert.equal(f.dnsStatus.at(-1).state, 'unavailable');
  await f.e.refreshPhysicalDnsBase();
  assert.equal(rebuilds, 0);
  physicalAvailable = true;
  f.now += 5000;
  await f.e.refreshPhysicalDnsBase();
  assert.equal(rebuilds, 1);
});

for (const tailnet of [false,true]) test('custom DNS uses the compiled lifecycle with Tailnet opt-in '+tailnet, async () => {
  const f=extensionFixture(); f.dnsEnabled=tailnet; f.customDnsEnabled=true;
  await f.e.createProbeTun();
  assert.deepEqual(JSON.parse(JSON.stringify(f.dnsStageArgs)),[tailnet,[],['2001:db8::53'],['corp.test']]);
  assert.equal(f.trace.includes('dns-physical'),false);
  assert.ok(f.trace.indexOf('dns-first-plan')<f.trace.indexOf('create'));
  assert.equal(f.dnsStatus.at(-1).applied,true);
  assert.equal(f.e.dnsSystemPlan.session,'b'.repeat(32));
});
for (const stage of ['dns-physical','dns-stage','dns-first-plan','dns-final-plan']) test('DNS startup cancellation at ' + stage + ' cannot publish applied or restart late', async () => {
  const f = extensionFixture(); f.dnsEnabled = true;
  const gate = deferred(); f.gates.set(stage,gate);
  const pending = f.e.createProbeTun(); await flush();
  for (let attempt = 0; attempt < 20 && !f.trace.includes(stage); attempt++) await flush();
  assert.ok(f.trace.includes(stage)); f.policy.cancel(); f.policy.save('/files'); gate.resolve();
  await pending; await flush();
  assert.equal(f.dnsStatus.some(s => s.applied), false);
  assert.ok(f.trace.includes('tun-destroy')); assert.ok(f.trace.includes('native-stop'));
  assert.equal(f.trace.includes('status-start'), false);
});
for (const stage of ['restore', 'create', 'protect', 'handoff', 'restart', 'wait', 'peer']) {
  test('cancelled extension startup cleans its TUN/backend after late ' + stage, async () => {
    const f = extensionFixture(); const gate = deferred(); f.gates.set(stage, gate);
    const pending = f.e.createProbeTun();
    for (let attempt = 0; attempt < 10 && !f.trace.includes(stage); attempt++) await flush();
    assert.ok(f.trace.includes(stage), 'reached real await boundary ' + stage);
    f.policy.cancel(); f.policy.save('/files');
    gate.resolve(); await pending; await flush();
    assert.equal(f.e.explicitStopRequested, true);
    assert.equal(f.e.tunFd, -1);
    assert.equal(f.trace.filter(x => x === 'tun-destroy').length, 1);
    assert.equal(f.trace.filter(x => x === 'native-stop').length, 1);
    assert.ok(f.trace.indexOf('tun-destroy') < f.trace.indexOf('native-stop'));
    assert.equal(f.extensionStops, 1);
    if (stage !== 'peer') assert.equal(f.trace.includes('status-start'), false);
    assert.equal(f.trace.includes('peer-status'), false);
  });
}
test('startup cleanup destroys its captured connection and is idempotent', async () => {
  const f = extensionFixture(); f.policy.cancel(); f.policy.save('/files');
  let unrelatedDestroyed = false;
  f.e.vpnConnection = { destroy: async () => { unrelatedDestroyed = true; } };
  assert.equal(await f.e.stopCancelledStartup(f.originalConnection), true);
  assert.equal(await f.e.stopCancelledStartup(f.originalConnection), true);
  assert.equal(unrelatedDestroyed, false);
  assert.equal(f.trace.filter(x => x === 'tun-destroy').length, 1);
  assert.equal(f.trace.filter(x => x === 'native-stop').length, 1);
});
test('startup cleanup releases TUN before awaiting an already queued native restart', async () => {
  const f = extensionFixture(); const gate = deferred(); f.e.backendRestartPromise = gate.promise;
  f.policy.cancel(); f.policy.save('/files');
  const pending = f.e.stopCancelledStartup(f.originalConnection); await flush();
  assert.ok(f.trace.includes('tun-destroy')); assert.equal(f.trace.includes('native-stop'), false);
  gate.resolve('OK'); await pending;
  assert.equal(f.trace.filter(x => x === 'native-stop').length, 1);
  assert.equal(f.extensionStops, 1);
});
test('an invalidated old token cannot continue when a new intent replaces it during startup', async () => {
  const f = extensionFixture(); const gate = deferred(); f.gates.set('protect', gate);
  const old = f.e.startupIntentMs;
  const pending = f.e.createProbeTun(); await flush();
  f.now++; f.policy.request(f.now); f.policy.save('/files');
  assert.notEqual(f.policy.token(), old);
  gate.resolve(); await pending;
  assert.equal(f.e.explicitStopRequested, true); assert.equal(f.trace.includes('status-start'), false);
  assert.equal(f.Policy.permitsStart('/files', f.policy.token()), true);
});


test('a completed transient start failure remains eligible through a backoff longer than the start watchdog', async () => {
  const f = controllerFixture(); f.arm(); f.activeCommand = 1;
  f.c.vpnAutoRecoveryCommandId = 1; f.c.vpnAutoRecoveryStartedAtMs = f.now;
  f.startError = { code: 500 }; f.c.requestVpnExtensionStart(1); await flush();
  assert.equal(f.activeCommand, 0); assert.equal(f.policy.wanted(), true);
  f.c.backendStatus = 'Running';
  f.c.vpnCommandStateMachine.timeout = id => { f.activeCommand = 0; f.timeouts = (f.timeouts ?? 0) + 1; };
  f.now += 90001; f.c.scheduleHealthPoll(1); await f.advance(1000);
  assert.equal(f.timeouts ?? 0, 0, 'finished command is not an outstanding authorization/start');
  assert.equal(f.policy.wanted(), true);
});
test('the start watchdog times out a still-active automatic start but keeps the intent for the next attempt', async () => {
  const f = controllerFixture(); f.arm(); f.activeCommand = 1;
  f.c.vpnAutoRecoveryCommandId = 1; f.c.vpnAutoRecoveryStartedAtMs = f.now;
  f.c.backendStatus = 'Running';
  f.c.vpnCommandStateMachine.timeout = id => { assert.equal(id, 1); f.activeCommand = 0; f.timeouts = (f.timeouts ?? 0) + 1; };
  f.now += 90001; f.c.scheduleHealthPoll(1); await f.advance(1000);
  assert.equal(f.timeouts, 1); assert.equal(f.policy.wanted(), true);
  assert.equal(f.state.connectInProgress, false);
  const restored = new f.Policy(); restored.restore('/files');
  assert.equal(restored.armed(), true, 'the persisted intent survives the watchdog');
});

test('page teardown keeps the persisted connect intent while the VPN keeps running', async () => {
  const f = controllerFixture(); f.arm(); const token = f.policy.token();
  f.c.vpnCommandStateMachine.invalidateLifecycle = () => {};
  f.c.teardownOnDisappear();
  assert.equal(f.Policy.permitsStart('/files', token), true, 'the running extension keeps its start permission');
  const restored = new f.Policy(); restored.restore('/files');
  assert.equal(restored.armed(), true, 'reopening the app can auto-reconnect');
  assert.equal(restored.token(), token);
});


test('an initial connection that never armed does not block normal UI backend recovery', async () => {
  const f = controllerFixture(); f.policy.request(f.now); f.policy.save('/files');
  f.c.backendStatus = 'STOPPED'; await f.c.refreshOrRecoverBackend(1);
  assert.equal(f.policy.wanted(), false);
  assert.equal(f.getNetsCalls, 0);
  assert.equal(f.uiBackendReads, 1); assert.equal(f.uiBackendStarts, 1);
});



test('VPN handoff uses the captured account state root', async () => {
  const f = extensionFixture();
  f.e.serverStateRoot = '/files/tailscale/account-profiles/server-1/profile-2';
  await f.e.createProbeTun();
  assert.deepEqual(f.nativeRoots, [f.e.serverStateRoot]);
});

test('an account change during TUN startup cleans up instead of publishing the old identity', async () => {
  const f = extensionFixture(); const gate = deferred(); f.gates.set('protect', gate);
  const pending = f.e.createProbeTun(); await flush();
  f.profileToken = 'profile-1:1'; gate.resolve(); await pending;
  assert.equal(f.e.explicitStopRequested, true);
  assert.equal(f.trace.includes('status-start'), false);
  assert.ok(f.trace.includes('tun-destroy'));
  assert.ok(f.trace.includes('native-stop'));
});


test('tryFastReconnect bypasses UI Go backend startup during automatic background recovery', () => {
  const f = controllerFixture();
  f.arm();
  f.activeCommand = 1;
  f.c.connectCommandId = 1;
  f.c.vpnAutoRecoveryCommandId = 1;
  f.c.vpnBackendWasRunningBeforeConnect = false;
  f.c.backendRestartDeferred = false;
  f.c.cachedVpnConnectConfig = '100.64.0.10|fd7a::10|';
  const staged = [];
  f.c.stageVpnConnectConfig = cfg => { staged.push(cfg); return true; };
  delete f.c.tryFastReconnect;

  const handled = f.c.tryFastReconnect(1);
  assert.equal(handled, true);
  assert.deepEqual(staged, ['100.64.0.10|fd7a::10|']);
  assert.equal(f.uiBackendStarts ?? 0, 0);
  assert.ok(f.startedWant);
  assert.ok(f.events.some(e => e[0] === 'fast_reconnect_used' && e[1] === 'auto_recovery'));
});

test('tryFastReconnect falls back to normal preflight for manual connect when restart is not deferred', () => {
  const f = controllerFixture();
  f.arm();
  f.activeCommand = 1;
  f.c.connectCommandId = 1;
  f.c.vpnAutoRecoveryCommandId = 0;
  f.c.vpnBackendWasRunningBeforeConnect = false;
  f.c.backendRestartDeferred = false;
  delete f.c.tryFastReconnect;

  assert.equal(f.c.tryFastReconnect(1), false);
  assert.equal(f.startedWant, undefined);
});

test('refreshOrRecoverBackend aborts UI backend startup if VPN becomes live or handoff starts while awaiting status', async () => {
  for (const lateCondition of ['live', 'handoff']) {
    const f = controllerFixture();
    f.c.backendStatus = 'STOPPED';
    f.c.refreshBackendStatus = async () => {
      f.uiBackendReads = (f.uiBackendReads ?? 0) + 1;
      if (lateCondition === 'live') {
        f.live = true;
      } else {
        f.c.vpnBackendHandoffInFlight = true;
      }
    };
    await f.c.refreshOrRecoverBackend(1);
    assert.equal(f.uiBackendReads, 1);
    assert.equal(f.uiBackendStarts ?? 0, 0, `must not start UI tsnet when ${lateCondition} becomes active`);
  }

  // Also skips immediately at entry when vpnBackendHandoffInFlight or live VPN is already active.
  const entryBlocked = controllerFixture();
  entryBlocked.c.vpnBackendHandoffInFlight = true;
  entryBlocked.c.backendStatus = 'STOPPED';
  await entryBlocked.c.refreshOrRecoverBackend(1);
  assert.equal(entryBlocked.uiBackendReads ?? 0, 0);
  assert.equal(entryBlocked.uiBackendStarts ?? 0, 0);
});

test('processVpnBackendHandoffRequest stops UI backend and writes OK even when connectInProgress is false and connectCommandId is 0', async () => {
  const f = controllerFixture();
  const cmdFiles = new Map();
  let stopCalls = 0;
  f.c.connectInProgress = false;
  f.c.connectCommandId = 0;
  f.c.disconnectInProgress = false;
  f.c.logoutInProgress = false;
  f.c.controlServerSwitching = false;
  f.c.vpnBackendHandoffInFlight = false;
  f.c.lifecycleGeneration = 3;
  f.c.backendStatus = 'Running';
  f.c.vpnCommandGateway.readCommandFile = (_dir, name) => cmdFiles.get(name);
  f.c.vpnCommandGateway.writeCommandFile = (_dir, name, text) => { cmdFiles.set(name, text); return true; };
  f.c.vpnCommandGateway.stopBackend = async () => {
    stopCalls++;
    return 'OK | stopped';
  };
  const c = f.c;

  cmdFiles.set('vpn-backend-handoff-request.json', JSON.stringify({ requestId: 404 }));

  // Stale heartbeat must not consume handoff request.
  c.processVpnBackendHandoffRequest('/files', 'VPN interface established | backend handoff pending', false);
  assert.equal(stopCalls, 0);
  assert.ok(cmdFiles.get('vpn-backend-handoff-request.json').length > 0);

  // Fresh heartbeat with connectInProgress=false and connectCommandId=0 must complete handoff.
  c.processVpnBackendHandoffRequest('/files', 'VPN interface established | backend handoff pending', true);
  await flush();
  assert.equal(stopCalls, 1);
  assert.equal(c.vpnBackendHandoffInFlight, false);
  assert.deepEqual(
    JSON.parse(cmdFiles.get('vpn-backend-handoff-response.json')),
    { requestId: 404, status: 'OK | stopped' }
  );
});

test('restoreBackendVpnConfig fallback awaits requestUiBackendHandoff before backendStart and avoids duplicate handoff', async () => {
  const f = extensionFixture();
  const order = [];
  const methods = [
    'startupIntentAllowed',
    'createProbeTun',
    'restoreBackendVpnConfig',
    'stopCancelledStartup',
    'finishDestroyedBackend',
    'stopNativeBackend',
    'finishNativeStop',
    'waitForDnsSystemPlan'
  ].map(n => method(extensionSource, n)).join('\n');
  f.sandbox.nativeBridge.backendStart = () => {
    order.push('backendStart');
    return 'OK | state=Running';
  };
  vm.runInNewContext(clean('class FallbackExtension {\n' + methods + '\n}') + '\nglobalThis.FallbackExtension = FallbackExtension;', f.sandbox);

  const e = Object.assign(new f.sandbox.FallbackExtension(), f.e, {
    consumeVpnConnectConfig: () => '',
    harmonyOSVersion: () => '6.0',
    requestUiBackendHandoff: async () => {
      order.push('handoff');
      return 'OK';
    }
  });
  delete e.restoreBackendVpnConfig;

  await e.createProbeTun();
  assert.deepEqual(order, ['handoff', 'backendStart'], 'UI backend handoff must finish before fallback backendStart and run only once');
  assert.equal(e.backendHandoffCompleted, true);
});

test('bind-only cold start never initializes runtime diagnostics or TUN setup', () => {
  const f = fixture();
  const methods = ['startupIntentAllowed', 'onCreate'].map(n => method(extensionSource, n)).join('\n');
  vm.runInNewContext(clean('class Extension {\n' + methods + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension();
  e.context = { filesDir: '/files' };
  e.runtimeDiagnostic = { start() { throw Error('bind-only cold start must not start diagnostics'); } };
  e.onCreate({ parameters: { mesharcBindOnly: true } });
  assert.equal(e.destroying, true);
  assert.equal(f.extensionStops, 1);
});

test('onConnect caches a lightweight RemoteObject and skips diagnostics while destroying', () => {
  const f = fixture();
  let created = 0;
  f.sandbox.rpc = {
    RemoteObject: class {
      constructor(descriptor) {
        this.descriptor = descriptor;
        created++;
      }
    }
  };
  const onConnectMethod = method(extensionSource, 'onConnect');
  vm.runInNewContext(clean('class Extension {\n' + onConnectMethod + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension();
  e.destroying = false;
  e.recordDiagnosticEvent = (...args) => f.events.push(args);

  const first = e.onConnect({});
  const second = e.onConnect({});
  assert.equal(first, second);
  assert.equal(created, 1);
  assert.equal(first.descriptor, 'io.github.tailscaleohos.vpn.bind');
  assert.deepEqual(f.events, [['vpn_extension_bound', 'lifecycle'], ['vpn_extension_bound', 'lifecycle']]);

  e.destroying = true;
  e.onConnect({});
  assert.equal(f.events.length, 2);
});

test('onDisconnect records unbind lifecycle event only when not destroying', () => {
  const f = fixture();
  const onDisconnectMethod = method(extensionSource, 'onDisconnect');
  vm.runInNewContext(clean('class Extension {\n' + onDisconnectMethod + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension();
  e.destroying = false;
  e.recordDiagnosticEvent = (...args) => f.events.push(args);

  e.onDisconnect({});
  assert.deepEqual(f.events, [['vpn_extension_unbound', 'lifecycle']]);

  e.destroying = true;
  e.onDisconnect({});
  assert.equal(f.events.length, 1);
});

test('DNS-on proceeds without OS DNS takeover when control plane reports not_required', async () => {
  const f = extensionFixture();
  f.dnsEnabled = true;
  f.events = [];
  const stageCalls = [];
  const createdConfigs = [];
  f.sandbox.DnsRuntimeService.stage = async (...args) => {
    stageCalls.push(args);
  };
  f.sandbox.DnsRuntimeService.read = async () => ({
    schemaVersion: 1,
    session: 'a'.repeat(32),
    revision: 1,
    state: 'not_required',
    dnsAddresses: [],
    searchDomains: []
  });
  f.e.createTunWithConflictReplacement = async (cfg) => {
    createdConfigs.push(JSON.parse(JSON.stringify(cfg)));
    return 7;
  };

  await f.e.createProbeTun();
  assert.equal(f.e.tunFd, 7);
  assert.equal(f.e.dnsSystemPlan, undefined);
  assert.deepEqual(JSON.parse(JSON.stringify(stageCalls.at(-1))), [false, [], [], []]);
  assert.equal(createdConfigs.length, 1);
  assert.deepEqual(createdConfigs[0].dnsAddresses, []);
  assert.deepEqual(createdConfigs[0].searchDomains, []);
  assert.ok(f.trace.includes('native-stop'));
  assert.deepEqual(f.dnsStatus.at(-1), { state: 'disabled', applied: false });
  assert.ok(f.events.some(e => e[0] === 'vpn_dns_not_required'));
  f.e.rebuildDnsVpn = async () => assert.fail('passthrough must not schedule DNS recovery');
  await f.e.refreshPhysicalDnsBase();
});

test('pre-TUN waitForDnsSystemPlan timeout degrades for Tailnet DNS and fails for explicit custom DNS', async () => {
  const f = extensionFixture();
  f.dnsEnabled = true;
  f.events = [];
  const createdConfigs = [];
  f.sandbox.DnsRuntimeService.read = async () => { throw new Error('DNS plan unavailable'); };
  f.e.waitForDnsSystemPlan = async () => { throw new Error('DNS plan unavailable'); };
  f.e.createTunWithConflictReplacement = async (cfg) => {
    createdConfigs.push(JSON.parse(JSON.stringify(cfg)));
    return 7;
  };

  await f.e.createProbeTun();
  assert.equal(f.e.tunFd, 7);
  assert.equal(f.e.dnsSystemPlan, undefined);
  assert.deepEqual(createdConfigs[0].dnsAddresses, []);
  assert.deepEqual(f.dnsStatus.at(-1), { state: 'unavailable', applied: false });
  assert.ok(f.events.some(e => e[0] === 'vpn_dns_plan_degraded'));
  let rebuilds = 0;
  f.e.rebuildDnsVpn = async () => { rebuilds++; };
  await f.e.refreshPhysicalDnsBase();
  assert.equal(rebuilds, 0);
  f.now += f.sandbox.VPN_DNS_PLAN_RETRY_DELAY_MS;
  await f.e.refreshPhysicalDnsBase();
  assert.equal(rebuilds, 1);

  const custom = extensionFixture();
  custom.customDnsEnabled = true;
  custom.events = [];
  custom.e.waitForDnsSystemPlan = async () => { throw new Error('DNS plan unavailable'); };
  await custom.e.createProbeTun();
  assert.equal(custom.e.tunFd, -1);
  assert.equal(custom.statuses.at(-1), 'FAILED | VPN DNS | startup unavailable');
  assert.deepEqual(custom.dnsStatus.at(-1), { state: 'unavailable', applied: false });
  assert.ok(custom.events.some(e => e[0] === 'vpn_dns_startup_failed' && e[1] === 'dns_plan'));
});

test('IPv4-only VPN filters IPv6 Quad100 from VpnConfig while dual-stack retains both', async () => {
  for (const hasIPv6 of [false, true]) {
    const f = extensionFixture();
    f.dnsEnabled = true;
    f.events = [];
    const createdConfigs = [];
    f.sandbox.DnsRuntimeService.read = async () => {
      const count = ++f.dnsReads;
      return {
        schemaVersion: 1,
        session: (count === 1 ? 'a' : 'b').repeat(32),
        revision: 1,
        state: 'ready',
        dnsAddresses: ['100.100.100.100', 'fd7a:115c:a1e0::53'],
        searchDomains: ['private.test']
      };
    };
    f.sandbox.nativeBridge.backendVpnConfigAsync = async () =>
      hasIPv6 ? '100.64.0.1|fd7a:115c:a1e0::1' : '100.64.0.1|';
    f.e.createTunWithConflictReplacement = async (cfg) => {
      createdConfigs.push(JSON.parse(JSON.stringify(cfg)));
      return 7;
    };

    await f.e.createProbeTun();
    assert.equal(createdConfigs.length, 1);
    assert.deepEqual(
      createdConfigs[0].dnsAddresses,
      hasIPv6 ? ['100.100.100.100', 'fd7a:115c:a1e0::53'] : ['100.100.100.100']
    );
    assert.equal(f.dnsStatus.at(-1).applied, true);
  }
});

test('writeStatus masks tun=false Running during DNS bootstrap and exposes real tun=true Running', () => {
  const f = extensionFixture();
  const writeStatusMethod = method(extensionSource, 'writeStatus');
  const writeHeartbeatMethod = method(extensionSource, 'writeCurrentStatusHeartbeat');
  const files = new Map();
  const box = {
    VPN_PROBE_STATUS_FILE_NAME: 'vpn-probe-status.txt',
    Date: { now: () => 12345 }
  };
  vm.runInNewContext(
    clean('class Extension {\n' + writeStatusMethod + '\n' + writeHeartbeatMethod + '\n}') +
      '\nglobalThis.Extension = Extension;',
    box
  );
  const e = new box.Extension();
  e.context = { filesDir: '/files' };
  e.dnsInternalRebuild = false;
  e.dnsBootstrapInFlight = true;
  e.backendSnapshotMs = 0;
  e.writeAtomicTextFile = (p, text) => files.set(p, text);

  e.writeStatus('OK | state=Running | tun=false');
  assert.equal(e.currentVisibleStatus, 'VPN DNS starting');

  e.dnsBootstrapInFlight = false;
  e.writeStatus('OK | state=Running | tun=true');
  assert.equal(e.currentVisibleStatus, 'OK | state=Running | tun=true');
});

test('bind-only cold start followed by onDestroy preserves status file, DNS state, and native backend', () => {
  const f = fixture();
  const methods = ['startupIntentAllowed', 'onCreate', 'onDestroy'].map(n => method(extensionSource, n)).join('\n');
  vm.runInNewContext(clean('class Extension {\n' + methods + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension();
  let stoppedBackend = 0;
  let wroteStatus = 0;
  let wroteDns = 0;
  let wroteTaildrop = 0;
  e.context = { filesDir: '/files' };
  e.runtimeDiagnostic = {
    start() { throw Error('bind-only cold start must not start diagnostics'); },
    stop() { throw Error('bind-only onDestroy must not stop diagnostics'); }
  };
  e.recordDiagnosticEvent = () => { throw Error('bind-only lifecycle must not emit destroy diagnostics'); };
  e.finishDestroyedBackend = () => { stoppedBackend++; };
  e.writeStatus = () => { wroteStatus++; };
  e.writeDnsSystemStatus = () => { wroteDns++; };
  e.writeTaildropSnapshot = () => { wroteTaildrop++; };

  e.onCreate({ parameters: { mesharcBindOnly: true } });
  assert.equal(e.bindOnlyAbort, true);
  assert.equal(e.destroying, true);
  assert.equal(f.extensionStops, 1);

  e.onDestroy();
  assert.equal(stoppedBackend, 0);
  assert.equal(wroteStatus, 0);
  assert.equal(wroteDns, 0);
  assert.equal(wroteTaildrop, 0);
});

test('startup polling loops refresh heartbeat when waiting exceeds 1000ms', async () => {
  const f = fixture();
  let heartbeats = 0;
  const stepClock = ms => { f.now += ms; };
  f.sandbox.Date = { now: () => f.now };
  f.sandbox.setTimeout = (cb, ms) => { stepClock(ms); cb(); return 1; };
  f.sandbox.VPN_BACKEND_HANDOFF_MAX_ATTEMPTS = 50;
  f.sandbox.VPN_BACKEND_HANDOFF_POLL_INTERVAL_MS = 100;
  f.sandbox.VPN_BACKEND_STATUS_MAX_ATTEMPTS = 50;
  f.sandbox.VPN_BACKEND_STATUS_POLL_INTERVAL_MS = 100;
  f.sandbox.VPN_BACKEND_HANDOFF_REQUEST_FILE_NAME = 'handoff-req.json';
  f.sandbox.VPN_BACKEND_HANDOFF_RESPONSE_FILE_NAME = 'handoff-res.json';
  f.sandbox.FILE_WATCH_CLOSE_WRITE = 8;
  f.sandbox.ControlServerConfig = { load: () => ({ confirmed: true, controlURL: 'https://test.invalid' }) };
  f.sandbox.DnsRuntimeService = {
    read: async () => ({
      schemaVersion: 1,
      session: 'a'.repeat(32),
      revision: f.dnsReads++ >= 26 ? 1 : 0,
      state: f.dnsReads >= 27 ? 'ready' : 'unavailable',
      dnsAddresses: ['100.100.100.100'],
      searchDomains: []
    })
  };
  f.sandbox.nativeBridge = {
    backendStart: () => 'OK | backend starting',
    backendStatusAsync: async () => (++f.statusCalls >= 45 ? 'OK | state=Running' : 'OK | backend starting'),
    backendVpnConfigAsync: async () => (++f.configCalls >= 6 ? '100.64.0.1||' : 'FAILED | VPN config | backend not ready')
  };
  f.dnsReads = 0;
  f.statusCalls = 0;
  f.configCalls = 0;
  f.sandbox.fileIo.accessSync = () => false;

  const methods = [
    'startupIntentAllowed',
    'waitForDnsSystemPlan',
    'requestUiBackendHandoff',
    'restoreBackendVpnConfig',
    'waitForVpnBackend'
  ].map(n => method(extensionSource, n)).join('\n');
  vm.runInNewContext(clean('class Extension {\n' + methods + '\n}') + '\nglobalThis.Extension = Extension;', f.sandbox);
  const e = new f.sandbox.Extension();
  e.context = { filesDir: '/files' };
  e.destroying = false;
  e.explicitStopRequested = false;
  e.backendStopInFlight = false;
  e.startupIntentMs = 0;
  e.serverProfileToken = '';
  e.serverStateRoot = '/files/tailscale';
  e.dnsInternalRebuild = false;
  e.consumeVpnConnectConfig = () => '';
  e.deviceModel = () => 'test';
  e.harmonyOSVersion = () => '6.0';
  e.harmonyOSHostinfoVersion = () => '6.0';
  e.writeStatus = () => {};
  e.writeAtomicTextFile = () => true;
  e.recordDiagnosticEvent = () => {};
  e.writeCurrentStatusHeartbeat = () => { heartbeats++; };

  const plan = await e.waitForDnsSystemPlan();
  assert.equal(plan.state, 'ready');
  assert.ok(heartbeats >= 1, 'waitForDnsSystemPlan must refresh heartbeat');

  const prev1 = heartbeats;
  let handoffPolls = 0;
  const handoffReqId = f.now;
  f.sandbox.fileIo.accessSync = p => p.endsWith('handoff-res.json') && ++handoffPolls >= 45;
  f.sandbox.fileIo.readTextSync = () => JSON.stringify({ requestId: handoffReqId, status: 'OK' });
  const handoffOk = await e.requestUiBackendHandoff();
  assert.equal(handoffOk, 'OK');
  assert.ok(heartbeats > prev1, 'requestUiBackendHandoff must refresh heartbeat');

  const prev2 = heartbeats;
  e.requestUiBackendHandoff = async () => 'OK';
  const cfg = await e.restoreBackendVpnConfig();
  assert.equal(cfg, '100.64.0.1||');
  assert.ok(heartbeats > prev2, 'restoreBackendVpnConfig must refresh heartbeat');

  const prev3 = heartbeats;
  const status = await e.waitForVpnBackend('OK | backend starting', false);
  assert.equal(status, 'OK | state=Running');
  assert.ok(heartbeats > prev3, 'waitForVpnBackend must refresh heartbeat');
});
