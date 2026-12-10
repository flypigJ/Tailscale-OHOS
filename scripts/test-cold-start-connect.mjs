import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import test from 'node:test';
import vm from 'node:vm';
import { createMemoryFileIo, loadEtsModules, readEtsSource } from './helpers/ets-vm-loader.mjs';

const flush = async () => { for (let i = 0; i < 40; i++) await Promise.resolve(); };
const deferred = () => { let resolve, reject; const promise = new Promise((a, b) => { resolve = a; reject = b; }); return { promise, resolve, reject }; };

function createControllerFixture(options = {}) {
  const mem = createMemoryFileIo();
  const state = {
    controlServerConfirmed: true,
    controlURL: 'https://controlplane.tailscale.com',
    profileId: 'default',
    lifecycleGeneration: 1,
    appInForeground: options.appInForeground ?? true,
    connectInProgress: false,
    disconnectInProgress: false,
    connected: false,
    hasAuthenticatedSession: options.hasAuthenticatedSession ?? true,
    backendStatus: options.backendStatus ?? 'OK | backend starting | phase=netns-disabled',
    vpnStatus: 'Stopped',
    exitNodeUpdateInProgress: false,
    routeAllUpdateInProgress: false,
    exitNodeLanUpdateInProgress: false
  };
  const calls = {
    startBackend: [],
    stopBackend: 0,
    startVpnExtension: 0,
    events: [],
    writeExitNode: [],
    writeNetworkSetting: []
  };
  let nextStopPromise = null;

  const intervals = new Set();
  let nextTimerId = 1;
  const timers = new Set();
  const scope = {
    Date: { now: () => 1_795_847_900_000 },
    fileIo: mem.fileIo,
    nativeBridge: {
      backendStart: (...args) => {
        calls.startBackend.push(args);
        return 'OK | backend starting | persistent private state';
      },
      backendStopAsync: async () => {
        calls.stopBackend++;
        if (options.stopGate) return await options.stopGate.promise;
        return 'OK | backend stopped';
      },
      backendStatus: () => state.backendStatus,
      backendStatusAsync: async () => state.backendStatus,
      backendVpnConfigAsync: async () => options.liveVpnConfig ?? 'FAILED | VPN config | backend not ready'
    },
    vpnExtension: {
      startVpnExtensionAbility: async () => { calls.startVpnExtension++; },
      stopVpnExtensionAbility: async () => {}
    },
    connection: {},
    setTimeout(cb, ms) {
      const id = setTimeout(cb, ms);
      timers.add(id);
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
      clearTimeout(id);
    },
    setInterval() {
      const id = nextTimerId++;
      intervals.add(id);
      return id;
    },
    clearInterval(id) {
      intervals.delete(id);
    }
  };

  loadEtsModules([
    'services/AtomicFileStore',
    'services/DiagnosticPrivacy',
    'services/ControlServerConfig',
    'services/ControlServerPresets',
    'services/AccountProfiles',
    'services/DeviceNameService',
    'services/AuthKeyLogin',
    'services/VpnAutoRecovery',
    'services/HomeReadOnlyGateway',
    'services/NetworkSettingsGateway',
    'services/SettingsPreferencesGateway',
    'services/VpnStopOrigin'
  ], scope);

  const gwRaw = readEtsSource('services/VpnCommandGateway')
    .replace(/^import\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
    .replace(/^import\s+(?:type\s+)?[\s\S]*?\bfrom\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
    .replace(/^export\s+/gm, '');
  vm.runInContext(
    `${stripTypeScriptTypes(gwRaw, { mode: 'transform' })}\nglobalThis.VpnCommandState = VpnCommandState; globalThis.VpnCoreCommand = VpnCoreCommand; globalThis.VpnCommandStateMachine = VpnCommandStateMachine; globalThis.VpnCommandGateway = VpnCommandGateway;`,
    scope
  );
  loadEtsModules(['services/VpnSessionController'], scope);
  scope.ControlServerPresets.ensure('/files', 'https://controlplane.tailscale.com');
  scope.AccountProfiles.ensure('/files', 'https://controlplane.tailscale.com');

  const host = {
    getFilesDir: () => '/files',
    getCacheDir: () => '/cache',
    getLifecycleGeneration: () => state.lifecycleGeneration,
    isAppShellReady: () => true,
    isAppInForeground: () => state.appInForeground,
    isAppLockRequired: () => false,
    isLogoutInProgress: () => false,
    isDiagnosticActionInProgress: () => false,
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
    setConnectInProgressState: v => { state.connectInProgress = v; },
    isDisconnectInProgress: () => state.disconnectInProgress,
    setDisconnectInProgress: v => { state.disconnectInProgress = v; },
    isLoginInProgress: () => false,
    setLoginInProgress() {},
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
    getControlServerURL: () => state.controlURL,
    setControlServerURL: u => { state.controlURL = u; },
    setControlServerInput() {},
    setControlServerStatus() {},
    setControlServerEditorVisible() {},
    setControlServerPresets() {},
    isControlServerSwitching: () => false,
    setControlServerSwitching() {},
    getAccountProfileId: () => state.profileId,
    setAccountProfileId: id => { state.profileId = id; },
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
    isExitNodeUpdateInProgress: () => state.exitNodeUpdateInProgress,
    setExitNodeUpdateInProgress: v => { state.exitNodeUpdateInProgress = v; },
    isExitNodeStatusFailed: () => false,
    setExitNodeNoneStatus() {},
    setExitNodeSelectedStatus() {},
    setExitNodeUnavailableStatus() {},
    setExitNodeRawStatus() {},
    getNetworkSettings: () => ({ routeAll: true, exitNodeAllowLANAccess: false }),
    setNetworkSettings() {},
    setNetworkSettingStatus() {},
    isRouteAllUpdateInProgress: () => state.routeAllUpdateInProgress,
    setRouteAllUpdateInProgress: v => { state.routeAllUpdateInProgress = v; },
    isExitNodeLanUpdateInProgress: () => state.exitNodeLanUpdateInProgress,
    setExitNodeLanUpdateInProgress: v => { state.exitNodeLanUpdateInProgress = v; },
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
    deviceModel: () => 'Pura 80 Pro',
    harmonyOSHostinfoVersion: () => '6.0',
    openControlServerSettings() {},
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
    recordDiagnosticEvent: (...args) => calls.events.push(args)
  };

  const ctrl = new scope.VpnSessionController(host, {
    networkSettingsGateway: {
      readExitNodes: () => '[]',
      readNetworkSettings: () => '{"routeAll":true,"exitNodeAllowLANAccess":false}',
      async writeExitNode(id) {
        calls.writeExitNode.push(id);
        return 'OK | exit node updated';
      },
      async writeNetworkSetting(key, enabled) {
        calls.writeNetworkSetting.push([key, enabled]);
        return 'OK | updated';
      }
    }
  });
  return { mem, scope, state, calls, ctrl };
}

test('cold-start preflight uses persisted config for matching server and profile when the backend is not ready', async () => {
  const f = createControllerFixture();
  f.ctrl.persistLastConnectConfig('100.64.0.9|fd7a:115c:a1e0::9|10.0.0.0/24');
  assert.equal(f.mem.files.has('/files/vpn-last-connect-config-v1.json'), true);

  const commandId = f.ctrl.vpnCommandStateMachine.begin(f.scope.VpnCoreCommand.CONNECT);
  const cfg = await f.ctrl.backendVpnConfigWithRecovery(commandId, f.state.lifecycleGeneration);
  assert.equal(cfg, '100.64.0.9|fd7a:115c:a1e0::9|10.0.0.0/24');
  assert.equal(f.calls.startBackend.length, 0);
  assert.ok(f.calls.events.some(e => e[0] === 'vpn_config_cached_cold_start'));

  // Mismatched profileId or controlURL must ignore persisted config.
  f.state.profileId = 'profile-2';
  assert.equal(f.ctrl.readPersistedConnectConfig(), '');
  f.state.profileId = 'default';
  f.state.controlURL = 'https://headscale.example.test';
  assert.equal(f.ctrl.readPersistedConnectConfig(), '');
  f.state.controlURL = 'https://controlplane.tailscale.com';
  assert.equal(f.ctrl.readPersistedConnectConfig(), '100.64.0.9|fd7a:115c:a1e0::9|10.0.0.0/24');

  // Exit node update invalidates persisted config.
  f.ctrl.queueExitNodeUpdate('exit-1');
  await f.ctrl.exitNodeUpdatePromise;
  assert.equal(f.ctrl.readPersistedConnectConfig(), '');

  // Re-persist and verify routeAll update also invalidates it.
  f.ctrl.persistLastConnectConfig('100.64.0.9|fd7a:115c:a1e0::9|');
  assert.equal(f.ctrl.readPersistedConnectConfig(), '100.64.0.9|fd7a:115c:a1e0::9|');
  f.ctrl.queueNetworkSettingUpdate('routeAll', false);
  await f.ctrl.routeAllUpdatePromise;
  assert.equal(f.ctrl.readPersistedConnectConfig(), '');
});

test('an authoritative exit-route failure bypasses both disk and warm reconnect caches', async () => {
  const cached = '100.64.0.9|fd7a:115c:a1e0::9|0.0.0.0/0,::/0';
  for (const reason of ['exit node restore pending', 'exit route unavailable']) {
    for (const warm of [false, true]) {
      const f = createControllerFixture({
        backendStatus: 'OK | state=Running | tun=false',
        liveVpnConfig: `FAILED | VPN config | ${reason}`
      });
      f.ctrl.persistLastConnectConfig(cached);
      if (warm) {
        f.ctrl.backendRestartDeferred = true;
        f.ctrl.cachedVpnConnectConfig = cached;
        f.ctrl.cachedVpnConnectConfigAtMs = f.scope.Date.now();
      }
      f.scope.setTimeout = callback => queueMicrotask(callback);
      f.ctrl.startBackendReadinessPolling = () => {};
      const commandId = f.ctrl.vpnCommandStateMachine.begin(f.scope.VpnCoreCommand.CONNECT);
      f.ctrl.connectCommandId = commandId;
      f.state.connectInProgress = true;

      await f.ctrl.startVpnProbe(commandId);

      assert.equal(f.mem.files.has('/files/vpn-connect-config.json'), false);
      assert.equal(f.calls.startVpnExtension, 0);
      assert.equal(f.state.vpnStatus, 'FAILED | VPN preflight | configuration unavailable');
      assert.ok(f.calls.events.some(event => event[0] === 'backend_recovery_failed'));
    }
  }
});

test('preflight ignores a native config result after the UI lifecycle changes', async () => {
  const f = createControllerFixture();
  const nativeResult = deferred();
  f.ctrl.vpnCommandGateway.requestVpnConfig = () => nativeResult.promise;
  const commandId = f.ctrl.vpnCommandStateMachine.begin(f.scope.VpnCoreCommand.CONNECT);
  f.ctrl.connectCommandId = commandId;
  f.state.connectInProgress = true;

  const preflight = f.ctrl.startVpnProbe(commandId);
  f.state.lifecycleGeneration++;
  nativeResult.resolve('100.64.0.9|fd7a:115c:a1e0::9|');
  await preflight;

  assert.equal(f.mem.files.has('/files/vpn-last-connect-config-v1.json'), false);
  assert.equal(f.mem.files.has('/files/vpn-connect-config.json'), false);
  assert.equal(f.calls.startVpnExtension, 0);
});

test('cold automatic recovery stages the disk config for the restored identity before starting the extension', async () => {
  const config = '100.64.0.9|fd7a:115c:a1e0::9|10.0.0.0/24';
  for (const identityMatches of [true, false]) {
    const f = createControllerFixture({ backendStatus: 'STOPPED | backend not started' });
    let now = f.scope.Date.now();
    f.scope.Date.now = () => now;
    f.ctrl.persistLastConnectConfig(config);
    f.ctrl.vpnAutoRecovery.request(now - 1000);
    f.ctrl.vpnAutoRecovery.connected(now - 500, now);
    assert.equal(f.ctrl.vpnAutoRecovery.save('/files'), true);
    f.ctrl.vpnAutoRecovery.cancel();
    f.ctrl.resetOnAppear('/files');
    assert.equal(f.ctrl.vpnAutoRecovery.armed(), true);
    assert.equal(f.ctrl.cachedVpnConnectConfig, '');
    if (!identityMatches) f.state.profileId = 'profile-2';

    f.ctrl.systemVpnAbsentFn = async () => true;
    f.ctrl.refreshVpnProbeStatus = () => false;
    let runPreflight;
    f.ctrl.host.scheduleLifecycleTask = callback => { runPreflight = callback; return 1; };
    let handoffAtLaunch;
    const startVpn = f.ctrl.vpnCommandGateway.startVpnExtension.bind(f.ctrl.vpnCommandGateway);
    f.ctrl.vpnCommandGateway.startVpnExtension = async want => {
      handoffAtLaunch = f.mem.files.get('/files/vpn-connect-config.json');
      await startVpn(want);
    };

    await f.ctrl.maybeAutoReconnectVpn(f.state.lifecycleGeneration);
    now += 15001;
    await f.ctrl.maybeAutoReconnectVpn(f.state.lifecycleGeneration);
    await flush();
    assert.equal(typeof runPreflight, 'function');
    await runPreflight();
    await flush();

    assert.equal(f.calls.startBackend.length, 0);
    assert.equal(f.calls.startVpnExtension, 1);
    assert.equal(handoffAtLaunch === undefined ? '' : JSON.parse(handoffAtLaunch).config,
      identityMatches ? config : '');
    assert.equal(f.calls.events.some(event => event[0] === 'vpn_config_cached_cold_start'), identityMatches);
    f.ctrl.teardownOnDisappear();
  }
});

test('startBackend(true, false) defers UI tsnet startup when auto-recovery is armed while startBackend(false) starts normally', () => {
  const f = createControllerFixture();
  f.ctrl.vpnAutoRecovery.request(1000);
  f.ctrl.vpnAutoRecovery.connected(1000, 1000);
  assert.equal(f.ctrl.vpnAutoRecovery.wanted(), true);
  assert.equal(f.ctrl.vpnAutoRecovery.armed(), true);

  // Cold-start onAppear startBackend(true, false) defers UI tsnet.
  f.ctrl.startBackend(true, false);
  assert.equal(f.calls.startBackend.length, 0);
  assert.ok(f.calls.events.some(e => e[0] === 'backend_start_deferred' && e[1] === 'auto_reconnect'));

  // Explicit recovery / silent startBackend(false) still starts normally.
  f.ctrl.startBackendReadinessPolling = () => {};
  f.ctrl.startBackend(false);
  assert.equal(f.calls.startBackend.length, 1);
});

test('requestVpnExtensionStart preempts running/starting UI backend in parallel and shares uiBackendPreemptPromise with handoff', async () => {
  const stopGate = deferred();
  const f = createControllerFixture({
    backendStatus: 'OK | backend starting | phase=netns-disabled',
    stopGate
  });
  const cmdId = f.ctrl.vpnCommandStateMachine.begin(f.scope.VpnCoreCommand.CONNECT);
  f.ctrl.connectCommandId = cmdId;
  f.ctrl.vpnAutoRecovery.watchAuthorization = () => {};

  f.ctrl.requestVpnExtensionStart(cmdId);
  assert.equal(f.calls.stopBackend, 1, 'preemption must stop starting UI backend immediately');
  assert.equal(f.calls.startVpnExtension, 1, 'extension start must proceed in parallel');
  assert.ok(f.ctrl.uiBackendPreemptPromise !== undefined);

  // Handoff arriving while preempt stop is in flight must reuse the same promise.
  f.mem.files.set('/files/vpn-backend-handoff-request.json', JSON.stringify({ requestId: 901 }));
  f.ctrl.processVpnBackendHandoffRequest('/files', 'VPN interface established | backend handoff pending', true);
  assert.equal(f.calls.stopBackend, 1, 'handoff must not issue duplicate stopBackend calls');

  stopGate.resolve('OK | backend stopped');
  await flush();
  assert.equal(f.ctrl.uiBackendPreemptPromise, undefined);
  assert.equal(f.ctrl.vpnBackendHandoffInFlight, false);
  assert.deepEqual(
    JSON.parse(f.mem.files.get('/files/vpn-backend-handoff-response.json')),
    { requestId: 901, status: 'OK | backend stopped' }
  );
  f.ctrl.teardownOnDisappear();
});

test('non-MagicDNS startup rebuilds TUN once when live route/IP config changed while offline', async () => {
  const extensionSource = readFileSync(
    new URL('../entry/src/main/ets/vpnextensionability/TailscaleVpnExtensionAbility.ets', import.meta.url),
    'utf8'
  );
  const extract = name => {
    const m = new RegExp('^  private (?:async )?' + name + '\\([\\s\\S]*?^  \\}', 'm').exec(extensionSource);
    assert.ok(m, name);
    return m[0];
  };
  const mem = createMemoryFileIo();
  const createdConfigs = [];
  const events = [];
  let liveResponses = ['100.64.0.1|fd7a:115c:a1e0::1|10.20.0.0/16', '100.64.0.1|fd7a:115c:a1e0::1|10.20.0.0/16'];
  let stopNativeCount = 0;

  const sandbox = {
    BUNDLE_NAME: 'io.github.tailscaleohos',
    DOMAIN: 0,
    TAG: 'Test',
    VPN_EXISTS_ERROR_CODE: 2203002,
    VPN_REPLACE_APPROVAL_POLL_INTERVAL_MS: 100,
    VpnAutoRecovery: { systemVpnPresent: async () => false },
    VPN_CONNECT_CONFIG_FILE_NAME: 'vpn-connect-config.json',
    VPN_LAST_CONNECT_CONFIG_FILE_NAME: 'vpn-last-connect-config-v1.json',
    VPN_CONNECT_CONFIG_TTL_MS: 15000,
    ControlServerConfig: { load: () => ({ confirmed: true, controlURL: 'https://controlplane.tailscale.com' }) },
    ControlServerPresets: { ensure: () => ({ servers: [] }) },
    AccountProfiles: { token: () => 'default:0' },
    TailnetDnsPreferences: { enabled: () => false },
    DnsSettingsStore: {
      load: () => ({ enabled: false, primary: '', secondary: '', searchDomains: [] }),
      upstreams: () => []
    },
    PhysicalDnsService: { read: async () => ({ networkId: 1, resolvers: [] }) },
    DnsRuntimeService: {
      stage: async () => {},
      read: async () => ({ schemaVersion: 1, session: 'a'.repeat(32), revision: 1, state: 'not_required', dnsAddresses: [], searchDomains: [] }),
      sameConfiguration: () => true
    },
    fileIo: mem.fileIo,
    hilog: { info() {}, error() {} },
    nativeBridge: {
      tunFdProbe: () => 'OK',
      backendRestartWithTunAsync: async () => 'OK | state=Running | tun=true',
      backendVpnConfigAsync: async () => liveResponses.shift(),
      backendPeerProbeAsync: async () => 'OK',
      backendStopAsync: async () => { stopNativeCount++; return 'OK'; }
    }
  };
  const cls = stripTypeScriptTypes('class Ext {\n' +
    [
      'createProbeTun', 'writeDnsSystemStatus', 'persistLastVpnConnectConfig',
      'stageVpnReconnectConfig', 'consumeVpnConnectConfig', 'restoreBackendVpnConfig'
    ].map(extract).join('\n') +
    '\n}\nglobalThis.Ext = Ext;');
  vm.runInNewContext(cls, sandbox);

  let destroys = 0;
  const ext = new sandbox.Ext();
  Object.assign(ext, {
    context: { filesDir: '/files' },
    serverControlURL: 'https://controlplane.tailscale.com',
    serverProfileId: 'default',
    serverProfileToken: 'default:0',
    serverStateRoot: '/files/tailscale',
    vpnConnection: { protectProcessNet: async () => {}, destroy: async () => { destroys++; } },
    tunFd: -1,
    destroying: false,
    explicitStopRequested: false,
    backendStopInFlight: false,
    dnsInternalRebuild: false,
    dnsRecoverWithoutTailnetDns: false,
    dnsSystemApplied: false,
    dnsObserver: { stop() {}, republish() {} },
    networkMonitor: { start() {} },
    startupIntentAllowed: () => true,
    stopCancelledStartup: async () => false,
    stopNativeBackend: async () => { stopNativeCount++; return 'OK'; },
    createTunWithConflictReplacement: async (cfg) => {
      createdConfigs.push(JSON.parse(JSON.stringify(cfg)));
      return createdConfigs.length + 10;
    },
    requestUiBackendHandoff: async () => 'OK',
    deviceModel: () => 'Phone',
    harmonyOSHostinfoVersion: () => '6.0',
    waitForVpnBackend: async (s) => s,
    startStatusUpdates: () => {},
    writePeerStatus: () => {},
    writeVpnConfigSummary: () => {},
    recordDiagnosticEvent: (...args) => events.push(args),
    writeStatus: () => {},
    writeTextFile: (path, text) => { mem.files.set(path, text); return true; },
    writeAtomicTextFile: (path, text) => { mem.files.set(path, text); return true; }
  });

  // Hand off stale config without 10.20.0.0/16 route.
  mem.files.set('/files/vpn-connect-config.json', JSON.stringify({
    createdAtMs: Date.now(),
    config: '100.64.0.1|fd7a:115c:a1e0::1|'
  }));

  await ext.createProbeTun();
  assert.equal(createdConfigs.length, 2, 'mismatching route must rebuild TUN once');
  assert.equal(destroys, 1);
  assert.equal(stopNativeCount, 1);
  assert.ok(events.some(e => e[0] === 'vpn_config_changed_rebuild'));
  assert.ok(events.some(e => e[0] === 'vpn_connected'));
  assert.equal(ext.dnsInternalRebuild, false);
  const persisted = JSON.parse(mem.files.get('/files/vpn-last-connect-config-v1.json'));
  assert.equal(persisted.config, '100.64.0.1|fd7a:115c:a1e0::1|10.20.0.0/16');
});

test('refreshBackendStatus seeds persisted config once per identity and skips NeedsMachineAuth', async () => {
  const f = createControllerFixture();
  let snapshotStatus = 'OK | state=Running | tun=false';
  let needsApproval = false;
  let vpnConfigCalls = 0;
  let readDiskCalls = 0;

  f.ctrl.homeReadOnlyGateway.readBackendSnapshot = async () => ({
    status: snapshotStatus,
    peers: [],
    exitNodes: [],
    networkSettings: { routeAll: true, exitNodeAllowLANAccess: false },
    taildrop: { state: 'idle', targets: [], incoming: [] },
    account: {
      displayName: 'Alice',
      loginName: 'alice@example.com',
      profilePicURL: '',
      tailnetName: 'tail.ts.net',
      deviceName: 'Phone',
      addresses: ['100.64.0.1'],
      needsApproval,
      keyExpired: false,
      keyExpiryUnixMs: 0
    }
  });
  const origReadLast = f.ctrl.vpnCommandGateway.readLastConnectConfig.bind(f.ctrl.vpnCommandGateway);
  f.ctrl.vpnCommandGateway.readLastConnectConfig = (...args) => {
    readDiskCalls++;
    return origReadLast(...args);
  };
  f.ctrl.vpnCommandGateway.requestVpnConfig = async () => {
    vpnConfigCalls++;
    return '100.64.0.1|fd7a:115c:a1e0::1|';
  };
  f.ctrl.host.applyBackendTaildropSnapshot = () => {};
  f.ctrl.host.setAuthKeyStatus = () => {};
  f.ctrl.host.getAuthKeyStatus = () => '';
  f.ctrl.host.setAccountSummary = () => {};
  f.ctrl.host.setAvatarLoadFailed = () => {};

  // NeedsMachineAuth must never invoke requestVpnConfig or seed persisted config.
  snapshotStatus = 'OK | state=NeedsMachineAuth';
  needsApproval = true;
  await f.ctrl.refreshBackendStatus();
  await flush();
  assert.equal(vpnConfigCalls, 0);
  assert.equal(f.mem.files.has('/files/vpn-last-connect-config-v1.json'), false);

  // First Running tick checks disk once, fetches config once, and marks identity seeded.
  snapshotStatus = 'OK | state=Running | tun=false';
  needsApproval = false;
  await f.ctrl.refreshBackendStatus();
  await flush();
  assert.equal(vpnConfigCalls, 1);
  assert.equal(readDiskCalls, 1);
  assert.equal(f.mem.files.has('/files/vpn-last-connect-config-v1.json'), true);

  // Subsequent Running ticks must not re-read disk or invoke requestVpnConfig again.
  await f.ctrl.refreshBackendStatus();
  await f.ctrl.refreshBackendStatus();
  await flush();
  assert.equal(vpnConfigCalls, 1);
  assert.equal(readDiskCalls, 1);

  f.ctrl.teardownOnDisappear();
});

test('route-mismatch rebuild resets dnsInternalRebuild on destroy throw or cancellation', async () => {
  const extensionSource = readFileSync(
    new URL('../entry/src/main/ets/vpnextensionability/TailscaleVpnExtensionAbility.ets', import.meta.url),
    'utf8'
  );
  const extract = name => {
    const m = new RegExp('^  private (?:async )?' + name + '\\([\\s\\S]*?^  \\}', 'm').exec(extensionSource);
    assert.ok(m, name);
    return m[0];
  };
  for (const mode of ['throw', 'cancel']) {
    const mem = createMemoryFileIo();
    let stopCancelled = false;
    const sandbox = {
      BUNDLE_NAME: 'io.github.tailscaleohos',
      DOMAIN: 0,
      TAG: 'Test',
      VPN_EXISTS_ERROR_CODE: 2203002,
      VPN_REPLACE_APPROVAL_POLL_INTERVAL_MS: 100,
      VpnAutoRecovery: { systemVpnPresent: async () => false },
      VPN_CONNECT_CONFIG_FILE_NAME: 'vpn-connect-config.json',
      VPN_LAST_CONNECT_CONFIG_FILE_NAME: 'vpn-last-connect-config-v1.json',
      VPN_CONNECT_CONFIG_TTL_MS: 15000,
      ControlServerConfig: { load: () => ({ confirmed: true, controlURL: 'https://controlplane.tailscale.com' }) },
      ControlServerPresets: { ensure: () => ({ servers: [] }) },
      AccountProfiles: { token: () => 'default:0' },
      TailnetDnsPreferences: { enabled: () => false },
      DnsSettingsStore: {
        load: () => ({ enabled: false, primary: '', secondary: '', searchDomains: [] }),
        upstreams: () => []
      },
      PhysicalDnsService: { read: async () => ({ networkId: 1, resolvers: [] }) },
      DnsRuntimeService: {
        stage: async () => {},
        read: async () => ({ schemaVersion: 1, session: 'a'.repeat(32), revision: 1, state: 'not_required', dnsAddresses: [], searchDomains: [] }),
        sameConfiguration: () => true
      },
      fileIo: mem.fileIo,
      hilog: { info() {}, error() {} },
      nativeBridge: {
        tunFdProbe: () => 'OK',
        backendRestartWithTunAsync: async () => 'OK | state=Running | tun=true',
        backendVpnConfigAsync: async () => '100.64.0.1|fd7a:115c:a1e0::1|10.20.0.0/16',
        backendPeerProbeAsync: async () => 'OK'
      }
    };
    const cls = stripTypeScriptTypes('class Ext {\n' +
      [
        'createProbeTun', 'writeDnsSystemStatus', 'persistLastVpnConnectConfig',
        'stageVpnReconnectConfig', 'consumeVpnConnectConfig', 'restoreBackendVpnConfig'
      ].map(extract).join('\n') +
      '\n}\nglobalThis.Ext = Ext;');
    vm.runInNewContext(cls, sandbox);

    const ext = new sandbox.Ext();
    Object.assign(ext, {
      context: { filesDir: '/files' },
      serverControlURL: 'https://controlplane.tailscale.com',
      serverProfileId: 'default',
      serverProfileToken: 'default:0',
      serverStateRoot: '/files/tailscale',
      vpnConnection: {
        protectProcessNet: async () => {},
        destroy: async () => {
          if (mode === 'throw') throw new Error('destroy boom');
          stopCancelled = true;
        }
      },
      tunFd: -1,
      destroying: false,
      explicitStopRequested: false,
      backendStopInFlight: false,
      dnsInternalRebuild: false,
      dnsRecoverWithoutTailnetDns: false,
      dnsSystemApplied: false,
      dnsObserver: { stop() {}, republish() {} },
      networkMonitor: { start() {} },
      startupIntentAllowed: () => true,
      stopCancelledStartup: async () => stopCancelled,
      stopNativeBackend: async () => 'OK',
      finishDestroyedBackend: async () => {},
      createTunWithConflictReplacement: async () => 11,
      requestUiBackendHandoff: async () => 'OK',
      deviceModel: () => 'Phone',
      harmonyOSHostinfoVersion: () => '6.0',
      waitForVpnBackend: async (s) => s,
      startStatusUpdates: () => {},
      writePeerStatus: () => {},
      writeVpnConfigSummary: () => {},
      recordDiagnosticEvent: () => {},
      writeStatus: () => {},
      writeTextFile: (p, text) => { mem.files.set(p, text); return true; },
      writeAtomicTextFile: (p, text) => { mem.files.set(p, text); return true; }
    });
    mem.files.set('/files/vpn-connect-config.json', JSON.stringify({
      createdAtMs: Date.now(),
      config: '100.64.0.1|fd7a:115c:a1e0::1|'
    }));

    await ext.createProbeTun();
    assert.equal(ext.dnsInternalRebuild, false, `dnsInternalRebuild leaked in mode=${mode}`);
    assert.equal(ext.backendStopInFlight, false, `backendStopInFlight leaked in mode=${mode}`);
  }
});

test('manual connect prompts VPN conflict immediately when a foreign system VPN is active', async () => {
  const f = createControllerFixture();
  f.ctrl.systemVpnPresentFn = async () => true;
  f.ctrl.refreshVpnProbeStatus = () => false;

  f.ctrl.beginVpnConnection(false);
  await flush();
  await flush();

  assert.equal(f.calls.startVpnExtension, 0);
  assert.ok(f.calls.events.some(event => event[0] === 'vpn_conflict_detected' && event[2] === 2203002));

  // If our own TUN heartbeat is currently live, never misclassify it as a foreign VPN conflict.
  const g = createControllerFixture();
  g.ctrl.systemVpnPresentFn = async () => true;
  g.mem.files.set('/files/vpn-probe-status.txt', `OK | state=Running | tun=true | heartbeatMs=${g.scope.Date.now()}`);
  assert.equal(await g.ctrl.detectForeignSystemVpnConflict(), false);
});

test('deferBackendRestart skips background UI Go startup and refreshOrRecoverBackend expires overdue deferral in foreground', async () => {
  const f = createControllerFixture({
    appInForeground: false,
    backendStatus: 'STOPPED | backend not started'
  });
  let now = f.scope.Date.now();
  f.scope.Date.now = () => now;
  f.mem.files.set('/files/vpn-connect-config.json', JSON.stringify({
    createdAtMs: now,
    config: '100.64.0.9|fd7a:115c:a1e0::9|10.0.0.0/24'
  }));
  let deferredCallback;
  f.ctrl.host.scheduleLifecycleTask = cb => { deferredCallback = cb; return 1; };
  f.ctrl.startBackendReadinessPolling = () => {};
  f.ctrl.refreshBackendStatus = async () => {};

  assert.equal(f.ctrl.deferBackendRestart(), true);
  assert.equal(f.ctrl.backendRestartDeferred, true);
  assert.equal(typeof deferredCallback, 'function');

  // Timer firing while backgrounded must NOT launch a background UI tsnet.Server.
  deferredCallback();
  assert.equal(f.calls.startBackend.length, 0);
  assert.equal(f.ctrl.backendRestartDeferred, false);
  assert.equal(f.state.backendStatus, 'STOPPED | backend deferred in background');
  assert.ok(f.calls.events.some(e => e[0] === 'backend_restart_deferred_completed' && e[1] === 'background_skipped'));

  // Returning to foreground triggers refreshOrRecoverBackend, which starts the UI backend cleanly.
  f.state.appInForeground = true;
  await f.ctrl.refreshOrRecoverBackend(f.state.lifecycleGeneration);
  assert.equal(f.calls.startBackend.length, 1);

  // If the app returns to foreground past FAST_RECONNECT_TTL_MS before the timer fires,
  // refreshOrRecoverBackend expires the overdue deferral immediately and starts the UI backend.
  const g = createControllerFixture({
    appInForeground: false,
    backendStatus: 'STOPPED | backend not started'
  });
  let gNow = g.scope.Date.now();
  g.scope.Date.now = () => gNow;
  g.mem.files.set('/files/vpn-connect-config.json', JSON.stringify({
    createdAtMs: gNow,
    config: '100.64.0.9|fd7a:115c:a1e0::9|10.0.0.0/24'
  }));
  g.ctrl.host.scheduleLifecycleTask = () => 1;
  g.ctrl.startBackendReadinessPolling = () => {};
  g.ctrl.refreshBackendStatus = async () => { g.state.backendStatus = 'STOPPED | backend not started'; };
  assert.equal(g.ctrl.deferBackendRestart(), true);
  gNow += 15001;
  g.state.appInForeground = true;
  await g.ctrl.refreshOrRecoverBackend(g.state.lifecycleGeneration);
  assert.equal(g.ctrl.backendRestartDeferred, false);
  assert.equal(g.calls.startBackend.length, 1);
  assert.ok(g.calls.events.some(e => e[0] === 'backend_restart_deferred_completed' && e[1] === 'foreground_expired'));
});

test('backendVpnConfigWithRecovery uses disk cache for authenticated backend not running but fails fast on live NeedsLogin', async () => {
  const cached = '100.64.0.9|fd7a:115c:a1e0::9|10.0.0.0/24';

  // Case 1: Authenticated session with stuck/non-running UI backend -> safe to use disk cache.
  const f = createControllerFixture({
    backendStatus: 'OK | state=Starting | tun=false',
    liveVpnConfig: 'FAILED | VPN config | backend not running'
  });
  f.ctrl.persistLastConnectConfig(cached);
  const cmd1 = f.ctrl.vpnCommandStateMachine.begin(f.scope.VpnCoreCommand.CONNECT);
  f.ctrl.connectCommandId = cmd1;
  f.state.connectInProgress = true;
  const cfg1 = await f.ctrl.backendVpnConfigWithRecovery(cmd1, f.state.lifecycleGeneration);
  assert.equal(cfg1, cached);
  assert.equal(f.calls.startBackend.length, 0);
  assert.ok(f.calls.events.some(e => e[0] === 'vpn_config_cached_cold_start'));

  // Case 2: Live backend status is NeedsLogin -> must NOT use cached config and must fail fast into NeedsLogin.
  const g = createControllerFixture({
    backendStatus: 'OK | state=NeedsLogin | loginURLReady=true | tun=false',
    liveVpnConfig: 'FAILED | VPN config | backend not running'
  });
  g.ctrl.persistLastConnectConfig(cached);
  const cmd2 = g.ctrl.vpnCommandStateMachine.begin(g.scope.VpnCoreCommand.CONNECT);
  g.ctrl.connectCommandId = cmd2;
  g.state.connectInProgress = true;
  await g.ctrl.startVpnProbe(cmd2);
  assert.equal(g.calls.startBackend.length, 0);
  assert.equal(g.calls.startVpnExtension, 0);
  assert.equal(g.state.vpnStatus, 'Sign in to Tailscale before connecting');
  assert.ok(g.calls.events.some(e => e[0] === 'vpn_preflight_failed' && e[1] === 'backend_config_not_running'));
});

test('backendVpnConfigWithRecovery stops wedged UI backend before restarting and logs exact failure branch', async () => {
  // Case 1: Wedged UI backend stops first, then fresh backendStart recovers config.
  let recovered = false;
  const f = createControllerFixture({
    backendStatus: 'OK | state=Starting | tun=false'
  });
  f.ctrl.vpnCommandGateway.requestVpnConfig = async () => recovered ?
    '100.64.0.9|fd7a:115c:a1e0::9|' : 'FAILED | VPN config | backend not running';
  f.ctrl.vpnCommandGateway.stopBackend = async () => {
    f.calls.stopBackend++;
    f.state.backendStatus = 'OK | backend stopped';
    return 'OK | backend stopped';
  };
  f.ctrl.vpnCommandGateway.startBackend = (...args) => {
    f.calls.startBackend.push(args);
    recovered = true;
    return 'OK | backend starting | persistent private state';
  };
  f.scope.setTimeout = cb => queueMicrotask(cb);
  f.ctrl.startBackendReadinessPolling = () => {};
  const cmd1 = f.ctrl.vpnCommandStateMachine.begin(f.scope.VpnCoreCommand.CONNECT);
  f.ctrl.connectCommandId = cmd1;
  f.state.connectInProgress = true;
  const cfg = await f.ctrl.backendVpnConfigWithRecovery(cmd1, f.state.lifecycleGeneration);
  assert.equal(cfg, '100.64.0.9|fd7a:115c:a1e0::9|');
  assert.equal(f.calls.stopBackend, 1);
  assert.equal(f.calls.startBackend.length, 1);
  assert.ok(f.calls.events.some(e => e[0] === 'backend_recovery_completed'));

  // Case 2: Unrecoverable exit-node failure records exact allowlisted branch token on both events.
  const g = createControllerFixture({
    backendStatus: 'OK | state=Running | tun=false',
    liveVpnConfig: 'FAILED | VPN config | exit node restore pending'
  });
  g.scope.setTimeout = cb => queueMicrotask(cb);
  g.ctrl.startBackendReadinessPolling = () => {};
  const cmd2 = g.ctrl.vpnCommandStateMachine.begin(g.scope.VpnCoreCommand.CONNECT);
  g.ctrl.connectCommandId = cmd2;
  g.state.connectInProgress = true;
  await g.ctrl.startVpnProbe(cmd2);
  assert.ok(g.calls.events.some(e => e[0] === 'backend_recovery_failed' && e[1] === 'backend_config_exit_restore_pending'));
  assert.ok(g.calls.events.some(e => e[0] === 'vpn_preflight_failed' && e[1] === 'backend_config_exit_restore_pending'));
});

test('startBackend records synchronous failure phase and preemptUiBackendForConnect handles Starting/LocalClient/FAILED', () => {
  const f = createControllerFixture();
  f.ctrl.vpnCommandGateway.startBackend = () => 'FAILED | backend start | private state upgrade';
  let pollingStarted = false;
  f.ctrl.startBackendReadinessPolling = () => { pollingStarted = true; };
  f.ctrl.startBackend(false);
  assert.equal(pollingStarted, false);
  assert.equal(f.state.backendStatus, 'FAILED | backend start | private state upgrade');
  assert.ok(f.calls.events.some(e => e[0] === 'backend_start_failed' && e[1] === 'private_state_upgrade'));

  for (const status of [
    'OK | state=Starting | tun=false',
    'OK | backend initialized | LocalClient pending',
    'FAILED | backend start | some error'
  ]) {
    const g = createControllerFixture({ backendStatus: status });
    g.ctrl.vpnBackendWasRunningBeforeConnect = false;
    g.ctrl.preemptUiBackendForConnect();
    assert.equal(g.calls.stopBackend, 1, `preempt must stop UI backend for status=${status}`);
  }

  for (const stoppedStatus of [
    '',
    'STOPPED | backend not started',
    'Tailscale Backend Stopped | control server not configured',
    'OK | backend stopped'
  ]) {
    const g = createControllerFixture({ backendStatus: stoppedStatus });
    g.ctrl.vpnBackendWasRunningBeforeConnect = false;
    g.ctrl.preemptUiBackendForConnect();
    assert.equal(g.calls.stopBackend, 0, `preempt must skip stopped UI backend for status=${stoppedStatus}`);
  }
});

test('backendVpnConfigWithRecovery breaks early when async backendStatusAsync transitions to NeedsLogin or FAILED', async () => {
  for (const scenario of [
    {
      asyncStatus: 'OK | state=NeedsLogin | loginURLReady=true | tun=false',
      wantVpnStatus: 'Sign in to Tailscale before connecting',
      wantFailedEvent: false
    },
    {
      asyncStatus: 'FAILED | backend start | private state upgrade',
      wantVpnStatus: 'FAILED | VPN preflight | configuration unavailable',
      wantFailedEvent: true
    }
  ]) {
    let configCalls = 0;
    let statusPolls = 0;
    const f = createControllerFixture({
      backendStatus: 'STOPPED | backend not started'
    });
    f.ctrl.vpnCommandGateway.requestVpnConfig = async () => {
      configCalls++;
      return 'FAILED | VPN config | backend not ready';
    };
    f.ctrl.vpnCommandGateway.backendStatusAsync = async () => {
      statusPolls++;
      return statusPolls >= 2 ? scenario.asyncStatus : 'OK | backend starting | phase=netns-disabled';
    };
    f.scope.setTimeout = cb => queueMicrotask(cb);
    f.ctrl.startBackendReadinessPolling = () => {};
    const cmdId = f.ctrl.vpnCommandStateMachine.begin(f.scope.VpnCoreCommand.CONNECT);
    f.ctrl.connectCommandId = cmdId;
    f.state.connectInProgress = true;

    await f.ctrl.startVpnProbe(cmdId);

    assert.ok(configCalls <= 12, `recovery loop must break early instead of polling 200 times (got ${configCalls})`);
    assert.equal(f.state.vpnStatus, scenario.wantVpnStatus);
    assert.equal(
      f.calls.events.some(e => e[0] === 'backend_start_failed' && e[1] === 'private_state_upgrade'),
      scenario.wantFailedEvent
    );
  }
});
