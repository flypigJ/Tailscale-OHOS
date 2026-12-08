import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import test from 'node:test';
import vm from 'node:vm';
import {
  createMemoryFileIo,
  loadEtsModules,
  readEtsSource,
  stripEtsModuleSyntax
} from './helpers/ets-vm-loader.mjs';

function createNodeHuksMocks() {
  const keys = new Map();
  const sessions = new Map();
  let nextHandle = 1;

  const HuksTag = {
    HUKS_TAG_ALGORITHM: 1,
    HUKS_TAG_PURPOSE: 2,
    HUKS_TAG_KEY_SIZE: 3,
    HUKS_TAG_PADDING: 5,
    HUKS_TAG_BLOCK_MODE: 6,
    HUKS_TAG_ASSOCIATED_DATA: 11,
    HUKS_TAG_NONCE: 12,
    HUKS_TAG_AE_TAG: 15
  };
  const HuksKeyAlg = { HUKS_ALG_AES: 20 };
  const HuksKeySize = { HUKS_AES_KEY_SIZE_256: 256 };
  const HuksKeyPurpose = { HUKS_KEY_PURPOSE_ENCRYPT: 1, HUKS_KEY_PURPOSE_DECRYPT: 2 };
  const HuksCipherMode = { HUKS_MODE_GCM: 32 };
  const HuksKeyPadding = { HUKS_PADDING_NONE: 0 };

  function propMap(options) {
    const map = new Map();
    const props = (options && options.properties) || [];
    for (const item of props) {
      map.set(item.tag, item.value);
    }
    return map;
  }

  const huks = {
    HuksTag,
    HuksKeyAlg,
    HuksKeySize,
    HuksKeyPurpose,
    HuksCipherMode,
    HuksKeyPadding,
    async isKeyItemExist(alias) {
      return keys.has(alias);
    },
    async generateKeyItem(alias) {
      if (keys.has(alias)) {
        const err = new Error('exists');
        err.code = 12000017;
        throw err;
      }
      keys.set(alias, crypto.randomBytes(32));
    },
    async initSession(alias, options) {
      const key = keys.get(alias);
      if (!key) {
        throw new Error('key_not_found');
      }
      const props = propMap(options);
      const purpose = props.get(HuksTag.HUKS_TAG_PURPOSE);
      const nonce = Buffer.from(props.get(HuksTag.HUKS_TAG_NONCE));
      const aad = Buffer.from(props.get(HuksTag.HUKS_TAG_ASSOCIATED_DATA));
      const handle = nextHandle++;
      if (purpose === HuksKeyPurpose.HUKS_KEY_PURPOSE_ENCRYPT) {
        const cipher = crypto.createCipheriv('aes-256-gcm', key, nonce);
        cipher.setAAD(aad);
        sessions.set(handle, { purpose, engine: cipher });
      } else {
        const decipher = crypto.createDecipheriv('aes-256-gcm', key, nonce);
        decipher.setAAD(aad);
        decipher.setAuthTag(Buffer.from(props.get(HuksTag.HUKS_TAG_AE_TAG)));
        sessions.set(handle, { purpose, engine: decipher });
      }
      return { handle };
    },
    async updateSession(handle, options) {
      const sess = sessions.get(handle);
      if (!sess) {
        throw new Error('bad_handle');
      }
      const chunk = Buffer.from((options && options.inData) || []);
      const out = sess.engine.update(chunk);
      return { outData: new Uint8Array(out) };
    },
    async finishSession(handle, options) {
      const sess = sessions.get(handle);
      sessions.delete(handle);
      if (!sess) {
        throw new Error('bad_handle');
      }
      const tail = Buffer.from((options && options.inData) || []);
      const updated = sess.engine.update(tail);
      const finalChunk = sess.engine.final();
      if (sess.purpose === HuksKeyPurpose.HUKS_KEY_PURPOSE_ENCRYPT) {
        const tag = sess.engine.getAuthTag();
        return { outData: new Uint8Array(Buffer.concat([updated, finalChunk, tag])) };
      }
      return { outData: new Uint8Array(Buffer.concat([updated, finalChunk])) };
    },
    async abortSession(handle) {
      sessions.delete(handle);
    }
  };

  const cryptoFramework = {
    createRandom() {
      return {
        async generateRandom(len) {
          return { data: new Uint8Array(crypto.randomBytes(len)) };
        }
      };
    }
  };

  return { huks, cryptoFramework, keys };
}

const flushMicrotasks = async (ticks = 128) => {
  for (let i = 0; i < ticks; i++) {
    await Promise.resolve();
  }
};

function extractClassMethod(source, name) {
  const match = new RegExp(`^  (?:private )?(?:async )?${name}\\([\\s\\S]*?^  \\}`, 'm').exec(source);
  assert.ok(match, `expected method ${name} in TailscaleVpnExtensionAbility.ets`);
  return match[0];
}

test('PortForwardContracts validates rules, detects conflicts, enforces limits, and parses snapshots', () => {
  const sandbox = {};
  loadEtsModules(['@tailscale/common'], sandbox);

  const validTcp = {
    id: 'r1',
    name: 'NAS',
    protocol: 'tcp',
    bindAddr: '127.0.0.1',
    localPort: 8080,
    targetHost: '100.64.0.2',
    targetPort: 80,
    enabled: true
  };
  assert.equal(sandbox.validatePortForwardRule(validTcp, []), '');

  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, localPort: 80 }, []),
    'invalid_local_port'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, targetPort: 0 }, []),
    'invalid_target_port'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, targetHost: 'bad host/path' }, []),
    'invalid_target_host'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, targetHost: '100.64.0.2:80' }, []),
    'invalid_target_host'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, targetHost: 'fd7a:115c:a1e0::1' }, []),
    ''
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, protocol: 'icmp' }, []),
    'invalid_protocol'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, bindAddr: '192.168.1.2' }, []),
    'invalid_bind_addr'
  );

  // Duplicate protocol + localPort across 127.0.0.1 and 0.0.0.0 conflicts when both enabled.
  assert.equal(
    sandbox.validatePortForwardRule(
      { ...validTcp, id: 'r2', bindAddr: '0.0.0.0' },
      [validTcp]
    ),
    'port_conflict'
  );
  // Same port for UDP is allowed alongside TCP.
  assert.equal(
    sandbox.validatePortForwardRule(
      { ...validTcp, id: 'r2', protocol: 'udp' },
      [validTcp]
    ),
    ''
  );
  // Disabled rule does not conflict.
  assert.equal(
    sandbox.validatePortForwardRule(
      { ...validTcp, id: 'r2', enabled: false },
      [validTcp]
    ),
    ''
  );

  const maxRules = Array.from({ length: sandbox.PORT_FORWARD_MAX_RULES }, (_, idx) => ({
    ...validTcp,
    id: `r-${idx}`,
    localPort: 20000 + idx
  }));
  assert.equal(
    sandbox.validatePortForwardRule({ ...validTcp, id: 'extra', localPort: 29999 }, maxRules),
    'too_many_rules'
  );

  const normalized = sandbox.normalizePortForwardRules([
    validTcp,
    { ...validTcp, id: 'dup-id' },
    validTcp,
    { ...validTcp, id: 'bad', localPort: 22 }
  ]);
  assert.equal(normalized.length, 2);

  const parsedSnap = sandbox.parsePortForwardSnapshot(JSON.stringify({
    schemaVersion: 1,
    state: 'running',
    rules: [
      {
        id: 'r1',
        protocol: 'tcp',
        bindAddr: '127.0.0.1',
        localPort: 8080,
        targetHost: '100.64.0.2',
        targetPort: 80,
        state: 'listening',
        activeConnections: 2,
        txBytes: 512,
        rxBytes: 1024
      }
    ]
  }));
  assert.equal(parsedSnap.state, 'running');
  assert.equal(parsedSnap.rules.length, 1);
  assert.equal(parsedSnap.rules[0].state, 'listening');
  assert.equal(parsedSnap.rules[0].txBytes, 512);

  const fallbackSnap = sandbox.parsePortForwardSnapshot('{bad-json');
  assert.equal(fallbackSnap.state, 'stopped');
  assert.equal(fallbackSnap.rules.length, 0);
});

test('PortForwardService persists rules atomically, performs CRUD, and handles RPC sync & timeout fallback', async () => {
  let nowMs = 1_796_100_000_000;
  const mem = createMemoryFileIo();
  let respondMode = 'ok';
  let rpcServer;

  const sandbox = {
    Date: { now: () => nowMs },
    systemDateTime: {
      TimeType: { STARTUP: 0 },
      getUptime: () => nowMs
    },
    fileIo: mem.fileIo,
    setTimeout(resolve, delay) {
      nowMs += delay;
      if (respondMode === 'ok') {
        const env = rpcServer.peekRawRequest('/files', sandbox.PORT_FORWARD_REQUEST_FILE_NAME);
        if (env) {
          const parsed = JSON.parse(env.rawText);
          const reply = {
            schemaVersion: 1,
            state: 'running',
            rules: (parsed.rules || []).map((r) => ({
              id: r.id,
              protocol: r.protocol,
              bindAddr: r.bindAddr,
              localPort: r.localPort,
              targetHost: r.targetHost,
              targetPort: r.targetPort,
              state: r.enabled ? 'listening' : 'stopped',
              activeConnections: 0,
              txBytes: 128,
              rxBytes: 256
            }))
          };
          rpcServer.writeResponse(
            '/files',
            sandbox.PORT_FORWARD_RESPONSE_FILE_NAME,
            parsed.requestId,
            JSON.stringify(reply)
          );
        }
      }
      resolve();
    }
  };

  loadEtsModules([
    '@tailscale/common',
    'services/AtomicFileStore',
    'services/VpnExtensionRpcChannel',
    'services/PortForwardCredentialVault',
    'services/PortForwardService'
  ], Object.assign(sandbox, createNodeHuksMocks()));
  rpcServer = new sandbox.VpnExtensionRpcServer();

  assert.equal(sandbox.PortForwardService.loadRules('/files').length, 0);

  const r1 = {
    id: 'rule-1',
    name: 'Web',
    protocol: 'tcp',
    bindAddr: '127.0.0.1',
    localPort: 8080,
    targetHost: '100.64.0.2',
    targetPort: 80,
    enabled: true
  };
  const afterUpsert = sandbox.PortForwardService.upsertRule('/files', r1);
  assert.equal(afterUpsert.length, 1);
  assert.equal(sandbox.PortForwardService.loadRules('/files').length, 1);

  const afterToggle = sandbox.PortForwardService.setRuleEnabled('/files', 'rule-1', false);
  assert.equal(afterToggle[0].enabled, false);

  const synced = await sandbox.PortForwardService.syncToExtension('/files', afterToggle);
  assert.equal(synced.state, 'running');
  assert.equal(synced.rules[0].state, 'stopped');

  // Cached status fallback when RPC times out.
  mem.files.set(
    `/files/${sandbox.PORT_FORWARD_STATUS_FILE_NAME}`,
    JSON.stringify({
      schemaVersion: 1,
      state: 'running',
      rules: [{
        id: 'rule-1',
        protocol: 'tcp',
        bindAddr: '127.0.0.1',
        localPort: 8080,
        targetHost: '100.64.0.2',
        targetPort: 80,
        state: 'listening',
        activeConnections: 1,
        txBytes: 10,
        rxBytes: 20
      }]
    })
  );
  respondMode = 'timeout';
  const fallbackStatus = await sandbox.PortForwardService.queryStatus('/files');
  assert.equal(fallbackStatus.state, 'running');
  assert.equal(fallbackStatus.rules[0].activeConnections, 1);

  const afterDelete = sandbox.PortForwardService.deleteRule('/files', 'rule-1');
  assert.equal(afterDelete.length, 0);
  assert.equal(sandbox.PortForwardService.loadRules('/files').length, 0);
});

test('TailscaleVpnExtensionAbility auto-syncs persisted rules on startup, serves RPC, and clears status on destroy', async () => {
  const mem = createMemoryFileIo();
  const vpnSource = readEtsSource('vpnextensionability/TailscaleVpnExtensionAbility');
  const nativeCalls = [];

  const sandbox = {
    Date: { now: () => 1_796_200_000_000 },
    DOMAIN: 0,
    TAG: 'TestVpn',
    hilog: { info() {}, error() {} },
    fileIo: mem.fileIo,
    PathDiagnosticService: { resume() {}, poll() {} },
    setInterval() { return 1; },
    clearInterval() {},
    nativeBridge: {
      backendSnapshot: () => new Promise(() => {}),
      backendPortForwardAsync: async (commandJson) => {
        nativeCalls.push(JSON.parse(commandJson));
        const cmd = JSON.parse(commandJson);
        return JSON.stringify({
          schemaVersion: 1,
          state: cmd.operation === 'stop_all' ? 'stopped' : 'running',
          rules: (cmd.rules || []).map((r) => ({
            id: r.id,
            protocol: r.protocol,
            bindAddr: r.bindAddr,
            localPort: r.localPort,
            targetHost: r.targetHost,
            targetPort: r.targetPort,
            state: r.enabled ? 'listening' : 'stopped',
            activeConnections: 0,
            txBytes: 0,
            rxBytes: 0
          }))
        });
      }
    }
  };

  loadEtsModules([
    '@tailscale/common',
    'services/AtomicFileStore',
    'services/VpnExtensionRpcChannel',
    'services/PortForwardCredentialVault',
    'services/PortForwardService'
  ], Object.assign(sandbox, createNodeHuksMocks()));

  const snippet = [
    'class PortForwardExtensionHost {',
    '  context = { filesDir: "/files" };',
    '  statusTimer = -1;',
    '  taildropRequestTimer = -1;',
    '  taildropIncomingTimer = -1;',
    '  peerSnapshotRequestId = 0;',
    '  peerSnapshotInFlight = false;',
    '  statusUpdateInFlight = false;',
    '  portForwardInFlight = false;',
    '  portForwardReapplyPending = false;',
    '  destroying = false;',
    '  backendStopInFlight = false;',
    '  explicitStopRequested = false;',
    '  dnsRebuildInFlight = false;',
    '  dnsInternalRebuild = false;',
    '  rpcChannelsInitialized = false;',
    '  rpcServer = undefined;',
    '  vpnConnection = undefined;',
    '  tunFd = -1;',
    '  latestTaildropSnapshot = { transfer: { state: "idle" } };',
    '  runtimeDiagnostic = { stop() {} };',
    '  networkMonitor = { stop() {} };',
    '  dnsObserver = { start() {}, refresh() {}, stop() {} };',
    '  refreshDeviceSnapshot() {}',
    '  refreshTaildropIncomingNotification() {}',
    '  writeDnsSystemStatus() {}',
    '  stopBackendStopWatcher() {}',
    '  finishDestroyedBackend() { return Promise.resolve(); }',
    '  writeTaildropSnapshot() {}',
    '  writeStatus() {}',
    '  destroyedStatus() { return "VPN extension destroyed"; }',
    '  recordDiagnosticEvent() {}',
    '  writeAtomicTextFile(path, content) { return AtomicFileStore.writeAtomic(path, content, { owner: "vpn-test", fsync: false }); }',
    extractClassMethod(vpnSource, 'ensureRpcServer'),
    extractClassMethod(vpnSource, 'resetRpcChannels'),
    extractClassMethod(vpnSource, 'scrubRuntimeRules'),
    extractClassMethod(vpnSource, 'syncRulesToNative'),
    extractClassMethod(vpnSource, 'applyPersistedPortForwards'),
    extractClassMethod(vpnSource, 'finishPortForwardCommand'),
    extractClassMethod(vpnSource, 'processPortForwardRequest'),
    extractClassMethod(vpnSource, 'startStatusUpdates'),
    extractClassMethod(vpnSource, 'onDestroy'),
    '}',
    'globalThis.PortForwardExtensionHost = PortForwardExtensionHost;'
  ].join('\n');
  vm.runInContext(stripEtsModuleSyntax(snippet), sandbox);

  const persistedRule = {
    id: 'pf-boot',
    name: 'SSH',
    protocol: 'tcp',
    bindAddr: '127.0.0.1',
    localPort: 2222,
    targetHost: '100.64.0.5',
    targetPort: 22,
    enabled: true
  };
  sandbox.PortForwardService.saveRules('/files', [persistedRule]);

  const ext = new sandbox.PortForwardExtensionHost();
  ext.startStatusUpdates();
  await flushMicrotasks();

  assert.equal(nativeCalls.length, 1);
  assert.equal(nativeCalls[0].operation, 'sync');
  assert.equal(nativeCalls[0].rules.length, 1);
  assert.equal(nativeCalls[0].rules[0].localPort, 2222);

  const statusAfterStart = sandbox.PortForwardService.readCachedStatus('/files');
  assert.equal(statusAfterStart.state, 'running');
  assert.equal(statusAfterStart.rules[0].state, 'listening');

  // Now simulate an RPC request from the UI process.
  const reqPayload = {
    requestId: 888,
    operation: 'sync',
    rules: [{ ...persistedRule, localPort: 2223 }]
  };
  sandbox.AtomicFileStore.writeAtomic(
    `/files/${sandbox.PORT_FORWARD_REQUEST_FILE_NAME}`,
    JSON.stringify(reqPayload),
    { owner: 'rpc-req', fsync: false }
  );
  ext.processPortForwardRequest();
  await flushMicrotasks();

  assert.equal(nativeCalls.length, 2);
  assert.equal(nativeCalls[1].rules[0].localPort, 2223);
  const rpcReply = JSON.parse(mem.files.get(`/files/${sandbox.PORT_FORWARD_RESPONSE_FILE_NAME}`));
  assert.equal(rpcReply.requestId, 888);
  const replySnap = JSON.parse(rpcReply.result);
  assert.equal(replySnap.rules[0].localPort, 2223);

  // Destroy clears cached status snapshot back to stopped.
  ext.onDestroy();
  const statusAfterDestroy = sandbox.PortForwardService.readCachedStatus('/files');
  assert.equal(statusAfterDestroy.state, 'stopped');
  assert.equal(statusAfterDestroy.rules.length, 0);
});

test('PortForwardContracts supports legacy migration, SSH -L rules, and strips transient secrets', () => {
  const sandbox = {};
  loadEtsModules(['@tailscale/common'], sandbox);

  const legacyNormalized = sandbox.normalizePortForwardRules([
    {
      id: 'legacy-1',
      name: 'NAS',
      protocol: 'tcp',
      bindAddr: '127.0.0.1',
      localPort: 8080,
      targetHost: '100.64.0.2',
      targetPort: 80,
      enabled: true
    }
  ]);
  assert.equal(legacyNormalized.length, 1);
  assert.equal(legacyNormalized[0].mode, 'direct');

  const validSsh = {
    id: 'ssh-1',
    name: 'Remote API',
    mode: 'ssh',
    protocol: 'tcp',
    bindAddr: '127.0.0.1',
    localPort: 18080,
    targetHost: '[::1]',
    targetPort: 8000,
    enabled: true,
    sshHost: '100.64.0.9',
    sshPort: 22,
    sshUser: 'ubuntu',
    sshAuthType: 'password'
  };
  assert.equal(sandbox.validatePortForwardRule(validSsh, []), '');
  assert.equal(
    sandbox.validatePortForwardRule({ ...validSsh, targetHost: 'localhost' }, []),
    ''
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validSsh, protocol: 'udp' }, []),
    'ssh_requires_tcp'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validSsh, sshHost: 'bad host' }, []),
    'invalid_ssh_host'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validSsh, sshPort: 70000 }, []),
    'invalid_ssh_port'
  );
  assert.equal(
    sandbox.validatePortForwardRule({ ...validSsh, sshUser: '' }, []),
    'invalid_ssh_user'
  );

  const dirtyList = sandbox.normalizePortForwardRules([
    {
      ...validSsh,
      sshPassword: 'plaintext-should-be-stripped',
      sshPrivateKey: '-----BEGIN OPENSSH PRIVATE KEY-----',
      sshPassphrase: 'secret'
    }
  ]);
  assert.equal(dirtyList.length, 1);
  assert.equal(dirtyList[0].mode, 'ssh');
  assert.equal(dirtyList[0].sshPassword, undefined);
  assert.equal(dirtyList[0].sshPrivateKey, undefined);
  assert.equal(dirtyList[0].sshPassphrase, undefined);
});

test('PortForwardCredentialVault encrypts via HUKS AES-GCM (chunked), enforces AAD, and hydrates extension in memory only', async () => {
  const mem = createMemoryFileIo();
  const huksMocks = createNodeHuksMocks();
  const vpnSource = readEtsSource('vpnextensionability/TailscaleVpnExtensionAbility');
  const nativeCalls = [];

  const sandbox = {
    Date: { now: () => 1_796_300_000_000 },
    DOMAIN: 0,
    TAG: 'TestVpnSsh',
    hilog: { info() {}, error() {} },
    fileIo: mem.fileIo,
    PathDiagnosticService: { resume() {}, poll() {} },
    setInterval() { return 1; },
    clearInterval() {},
    nativeBridge: {
      backendSnapshot: () => new Promise(() => {}),
      backendPortForwardAsync: async (commandJson) => {
        nativeCalls.push(JSON.parse(commandJson));
        const cmd = JSON.parse(commandJson);
        return JSON.stringify({
          schemaVersion: 1,
          state: 'running',
          rules: (cmd.rules || []).map((r) => ({
            id: r.id,
            mode: r.mode,
            protocol: r.protocol,
            bindAddr: r.bindAddr,
            localPort: r.localPort,
            targetHost: r.targetHost,
            targetPort: r.targetPort,
            state: r.enabled ? 'listening' : 'stopped',
            activeConnections: 0,
            txBytes: 0,
            rxBytes: 0
          }))
        });
      }
    },
    ...huksMocks
  };

  loadEtsModules([
    '@tailscale/common',
    'services/AtomicFileStore',
    'services/VpnExtensionRpcChannel',
    'services/PortForwardCredentialVault',
    'services/PortForwardService'
  ], sandbox);

  const largePemKey = `-----BEGIN OPENSSH PRIVATE KEY-----\n${'A'.repeat(4600)}\n-----END OPENSSH PRIVATE KEY-----`;
  const keyPassphrase = 'vault-passphrase-xyz';
  const pwSecret = 'vault-password-123';

  await sandbox.PortForwardCredentialVault.saveSecret('/files', 'ssh-key-rule', {
    privateKey: largePemKey,
    passphrase: keyPassphrase
  });
  await sandbox.PortForwardCredentialVault.saveSecret('/files', 'ssh-pw-rule', {
    password: pwSecret
  });

  assert.equal(sandbox.PortForwardCredentialVault.hasSecret('/files', 'ssh-key-rule'), true);
  assert.equal(sandbox.PortForwardCredentialVault.hasSecret('/files', 'ssh-pw-rule'), true);
  assert.equal(sandbox.PortForwardCredentialVault.listSavedRuleIds('/files').size, 2);

  const vaultRaw = mem.files.get(`/files/${sandbox.PORT_FORWARD_SECRETS_FILE_NAME}`);
  assert.ok(vaultRaw, 'vault file must exist on disk');
  assert.equal(vaultRaw.includes(pwSecret), false, 'password must not appear in vault file');
  assert.equal(vaultRaw.includes(keyPassphrase), false, 'passphrase must not appear in vault file');
  assert.equal(vaultRaw.includes('AAAA'), false, 'private key must not appear in vault file');

  const loadedKey = await sandbox.PortForwardCredentialVault.loadSecret('/files', 'ssh-key-rule');
  assert.equal(loadedKey.privateKey, largePemKey);
  assert.equal(loadedKey.passphrase, keyPassphrase);

  // Swapping envelope between rules must fail GCM AAD authentication.
  const tamperedVault = JSON.parse(vaultRaw);
  const keyEntry = tamperedVault.entries.find((e) => e.ruleId === 'ssh-key-rule');
  const pwEntry = tamperedVault.entries.find((e) => e.ruleId === 'ssh-pw-rule');
  keyEntry.envelope = pwEntry.envelope;
  mem.files.set(`/files/${sandbox.PORT_FORWARD_SECRETS_FILE_NAME}`, JSON.stringify(tamperedVault));
  await assert.rejects(() => sandbox.PortForwardCredentialVault.loadSecret('/files', 'ssh-key-rule'));

  // Restore original secrets for extension hydration test.
  await sandbox.PortForwardCredentialVault.saveSecret('/files', 'ssh-key-rule', {
    privateKey: largePemKey,
    passphrase: keyPassphrase
  });

  const sshPwRule = {
    id: 'ssh-pw-rule',
    name: 'API PW',
    mode: 'ssh',
    protocol: 'tcp',
    bindAddr: '127.0.0.1',
    localPort: 18081,
    targetHost: '127.0.0.1',
    targetPort: 8000,
    enabled: true,
    sshHost: '100.64.0.10',
    sshPort: 22,
    sshUser: 'ops',
    sshAuthType: 'password'
  };
  const sshKeyRule = {
    id: 'ssh-key-rule',
    name: 'API Key',
    mode: 'ssh',
    protocol: 'tcp',
    bindAddr: '127.0.0.1',
    localPort: 18082,
    targetHost: 'localhost',
    targetPort: 9000,
    enabled: true,
    sshHost: '100.64.0.11',
    sshPort: 2222,
    sshUser: 'deploy',
    sshAuthType: 'key'
  };

  sandbox.PortForwardService.upsertRule('/files', sshPwRule);
  sandbox.PortForwardService.upsertRule('/files', sshKeyRule);

  // Verify SSH metadata survives toggling enabled state.
  const toggled = sandbox.PortForwardService.setRuleEnabled('/files', 'ssh-pw-rule', false);
  assert.equal(toggled[0].mode, 'ssh');
  assert.equal(toggled[0].sshHost, '100.64.0.10');
  assert.equal(toggled[0].sshAuthType, 'password');
  sandbox.PortForwardService.setRuleEnabled('/files', 'ssh-pw-rule', true);

  const rulesDisk = mem.files.get(`/files/${sandbox.PORT_FORWARD_RULES_FILE_NAME}`);
  assert.equal(rulesDisk.includes(pwSecret), false);
  assert.equal(rulesDisk.includes('OPENSSH PRIVATE KEY'), false);

  const snippet = [
    'class PortForwardExtensionHost {',
    '  context = { filesDir: "/files" };',
    '  statusTimer = -1;',
    '  taildropRequestTimer = -1;',
    '  taildropIncomingTimer = -1;',
    '  peerSnapshotRequestId = 0;',
    '  peerSnapshotInFlight = false;',
    '  statusUpdateInFlight = false;',
    '  portForwardInFlight = false;',
    '  portForwardReapplyPending = false;',
    '  destroying = false;',
    '  backendStopInFlight = false;',
    '  explicitStopRequested = false;',
    '  dnsRebuildInFlight = false;',
    '  dnsInternalRebuild = false;',
    '  rpcChannelsInitialized = false;',
    '  rpcServer = undefined;',
    '  vpnConnection = undefined;',
    '  tunFd = -1;',
    '  latestTaildropSnapshot = { transfer: { state: "idle" } };',
    '  runtimeDiagnostic = { stop() {} };',
    '  networkMonitor = { stop() {} };',
    '  dnsObserver = { start() {}, refresh() {}, stop() {} };',
    '  refreshDeviceSnapshot() {}',
    '  refreshTaildropIncomingNotification() {}',
    '  writeDnsSystemStatus() {}',
    '  stopBackendStopWatcher() {}',
    '  finishDestroyedBackend() { return Promise.resolve(); }',
    '  writeTaildropSnapshot() {}',
    '  writeStatus() {}',
    '  destroyedStatus() { return "VPN extension destroyed"; }',
    '  recordDiagnosticEvent() {}',
    '  writeAtomicTextFile(path, content) { return AtomicFileStore.writeAtomic(path, content, { owner: "vpn-test", fsync: false }); }',
    extractClassMethod(vpnSource, 'ensureRpcServer'),
    extractClassMethod(vpnSource, 'resetRpcChannels'),
    extractClassMethod(vpnSource, 'scrubRuntimeRules'),
    extractClassMethod(vpnSource, 'syncRulesToNative'),
    extractClassMethod(vpnSource, 'applyPersistedPortForwards'),
    extractClassMethod(vpnSource, 'finishPortForwardCommand'),
    extractClassMethod(vpnSource, 'processPortForwardRequest'),
    extractClassMethod(vpnSource, 'startStatusUpdates'),
    extractClassMethod(vpnSource, 'onDestroy'),
    '}',
    'globalThis.PortForwardExtensionHost = PortForwardExtensionHost;'
  ].join('\n');
  vm.runInContext(stripEtsModuleSyntax(snippet), sandbox);

  const ext = new sandbox.PortForwardExtensionHost();
  ext.startStatusUpdates();
  await flushMicrotasks();

  assert.equal(nativeCalls.length, 1);
  assert.equal(nativeCalls[0].rules[0].sshPassword, pwSecret);
  assert.equal(nativeCalls[0].rules[1].sshPrivateKey, largePemKey);
  assert.equal(nativeCalls[0].rules[1].sshPassphrase, keyPassphrase);

  // RPC sync request on disk must have zero plaintext secrets, while native bridge receives hydrated secrets.
  const reqPayload = {
    requestId: 999,
    operation: 'sync',
    rules: [sshPwRule]
  };
  sandbox.AtomicFileStore.writeAtomic(
    `/files/${sandbox.PORT_FORWARD_REQUEST_FILE_NAME}`,
    JSON.stringify(reqPayload),
    { owner: 'rpc-req', fsync: false }
  );
  const reqDisk = mem.files.get(`/files/${sandbox.PORT_FORWARD_REQUEST_FILE_NAME}`);
  assert.equal(reqDisk.includes(pwSecret), false);

  ext.processPortForwardRequest();
  await flushMicrotasks();
  assert.equal(nativeCalls.length, 2);
  assert.equal(nativeCalls[1].rules[0].sshPassword, pwSecret);

  // Deleting rule removes its secret from HUKS vault.
  sandbox.PortForwardService.deleteRule('/files', 'ssh-pw-rule');
  await flushMicrotasks();
  assert.equal(sandbox.PortForwardCredentialVault.hasSecret('/files', 'ssh-pw-rule'), false);
  assert.equal(sandbox.PortForwardCredentialVault.hasSecret('/files', 'ssh-key-rule'), true);
});

function portForwardExtensionHarness(nativeImpl) {
  const mem = createMemoryFileIo();
  const vpnSource = readEtsSource('vpnextensionability/TailscaleVpnExtensionAbility');
  const sandbox = {
    Date: { now: () => 1_796_400_000_000 }, DOMAIN: 0, TAG: 'PfHarness', hilog: { info() {}, error() {} },
    fileIo: mem.fileIo, nativeBridge: { backendPortForwardAsync: nativeImpl }
  };
  loadEtsModules(['@tailscale/common', 'services/AtomicFileStore', 'services/VpnExtensionRpcChannel',
    'services/PortForwardCredentialVault', 'services/PortForwardService'], Object.assign(sandbox, createNodeHuksMocks()));
  const snippet = [
    'class PfHost {',
    '  context = { filesDir: "/files" };',
    '  portForwardInFlight = false;',
    '  portForwardReapplyPending = false;',
    '  destroying = false;',
    '  backendStopInFlight = false;',
    '  explicitStopRequested = false;',
    '  rpcServer = undefined;',
    '  events = [];',
    '  recordDiagnosticEvent(name) { this.events.push(name); }',
    '  writeAtomicTextFile(path, content) { return AtomicFileStore.writeAtomic(path, content, { owner: "vpn-test", fsync: false }); }',
    ...['ensureRpcServer', 'scrubRuntimeRules', 'syncRulesToNative', 'applyPersistedPortForwards',
      'finishPortForwardCommand', 'processPortForwardRequest'].map(name => extractClassMethod(vpnSource, name)),
    '}',
    'globalThis.PfHost = PfHost;'
  ].join('\n');
  vm.runInContext(stripEtsModuleSyntax(snippet), sandbox);
  return { mem, sandbox, ext: new sandbox.PfHost() };
}

test('a restore that lands during an in-flight port-forward sync is re-applied afterwards', async () => {
  const calls = [];
  let release;
  const h = portForwardExtensionHarness(command => {
    calls.push(JSON.parse(command));
    if (calls.length === 1) return new Promise(resolve => { release = resolve; });
    return Promise.resolve('{"schemaVersion":1,"state":"running","rules":[]}');
  });
  const rule = { id: 'r1', name: '', protocol: 'tcp', bindAddr: '127.0.0.1', localPort: 2200,
    targetHost: '100.64.0.5', targetPort: 22, enabled: true };
  h.sandbox.PortForwardService.saveRules('/files', [rule]);
  h.ext.applyPersistedPortForwards();
  await flushMicrotasks();
  // A backend restart re-applies rules while the first sync is still pending.
  h.ext.applyPersistedPortForwards();
  await flushMicrotasks();
  assert.equal(calls.length, 1, 'only one native command at a time');
  release('{"schemaVersion":1,"state":"running","rules":[]}');
  await flushMicrotasks();
  assert.equal(calls.length, 2, 'the skipped restore runs once the first sync finishes');
  assert.equal(calls[1].operation, 'sync');
  assert.equal(h.ext.portForwardInFlight, false);
});

test('an unsupported port-forward request is answered at once instead of timing out', async () => {
  const calls = [];
  const h = portForwardExtensionHarness(command => { calls.push(command); return Promise.resolve('{}'); });
  h.sandbox.AtomicFileStore.writeAtomic(`/files/${h.sandbox.PORT_FORWARD_REQUEST_FILE_NAME}`,
    JSON.stringify({ requestId: 41, operation: 'drop_tables' }), { owner: 'rpc-req', fsync: false });
  h.ext.processPortForwardRequest();
  await flushMicrotasks();
  assert.equal(calls.length, 0);
  const reply = JSON.parse(h.mem.files.get(`/files/${h.sandbox.PORT_FORWARD_RESPONSE_FILE_NAME}`));
  assert.equal(reply.requestId, 41);
  assert.equal(JSON.parse(reply.result).errorMessage, 'invalid_operation');
});

test('PortForwardCredentialVault reports failed writes and keeps concurrent updates', async () => {
  const mem = createMemoryFileIo();
  const sandbox = { Date: { now: () => 1_796_500_000_000 }, fileIo: mem.fileIo, ...createNodeHuksMocks() };
  loadEtsModules(['@tailscale/common', 'services/AtomicFileStore', 'services/PortForwardCredentialVault'], sandbox);
  const vault = sandbox.PortForwardCredentialVault;

  await Promise.all([
    vault.saveSecret('/files', 'a', { password: 'pa' }),
    vault.saveSecret('/files', 'b', { password: 'pb' }),
    vault.saveSecret('/files', 'c', { password: 'pc' }),
    vault.deleteSecret('/files', 'a')
  ]);
  assert.deepEqual([...vault.listSavedRuleIds('/files')].sort(), ['b', 'c'], 'no concurrent update is lost');
  assert.equal((await vault.loadSecret('/files', 'c')).password, 'pc');

  const realWrite = sandbox.AtomicFileStore.writeAtomic;
  sandbox.AtomicFileStore.writeAtomic = () => false;
  await assert.rejects(() => vault.saveSecret('/files', 'd', { password: 'pd' }), /vault_write_failed/);
  sandbox.AtomicFileStore.writeAtomic = realWrite;
  await vault.saveSecret('/files', 'e', { password: 'pe' });
  assert.deepEqual([...vault.listSavedRuleIds('/files')].sort(), ['b', 'c', 'e'], 'a failed write does not block later saves');
});

test('PortForwardService serializes concurrent single-slot RPC requests without clobbering', async () => {
  const mem = createMemoryFileIo();
  let clockMs = 10_000;
  const seenRequests = [];
  const sandbox = {
    Date: { now: () => clockMs },
    systemDateTime: { TimeType: { STARTUP: 0 }, getUptime: () => clockMs },
    fileIo: mem.fileIo,
    setTimeout: (cb, ms) => {
      clockMs += ms;
      const rawReq = mem.files.get('/files/port-forward-request.json');
      if (rawReq && rawReq.trim().length > 0) {
        const parsed = JSON.parse(rawReq);
        if (!seenRequests.some(item => item.requestId === parsed.requestId)) {
          seenRequests.push(parsed);
          sandbox.AtomicFileStore.writeAtomic('/files/port-forward-response.json', JSON.stringify({
            requestId: parsed.requestId,
            result: JSON.stringify({
              schemaVersion: 1,
              state: 'running',
              rules: [{
                id: parsed.operation,
                protocol: 'tcp',
                bindAddr: '127.0.0.1',
                localPort: 8080,
                targetHost: '100.64.0.2',
                targetPort: 80,
                state: 'listening',
                activeConnections: 0,
                txBytes: 0,
                rxBytes: 0
              }]
            })
          }), { owner: 'test', fsync: false });
        }
      }
      queueMicrotask(cb);
      return 1;
    },
    clearTimeout() {}
  };
  loadEtsModules(['@tailscale/common', 'services/AtomicFileStore', 'services/VpnExtensionRpcChannel',
    'services/PortForwardCredentialVault', 'services/PortForwardService'], Object.assign(sandbox, createNodeHuksMocks()));

  const [syncSnap, statusSnap] = await Promise.all([
    sandbox.PortForwardService.syncToExtension('/files', []),
    sandbox.PortForwardService.queryStatus('/files')
  ]);
  assert.equal(seenRequests.length, 2, 'both RPC requests run sequentially without clobbering');
  assert.equal(syncSnap.rules[0]?.id, 'sync');
  assert.equal(statusSnap.rules[0]?.id, 'status');
});

test('PortForwardSettings toggleRule rejects enabling a conflicting port, and passphrase-only edits update saved SSH key', async () => {
  const mem = createMemoryFileIo();
  const huksMocks = createNodeHuksMocks();
  const settingsSource = readEtsSource('components/PortForwardSettings');
  const vpnSource = readEtsSource('vpnextensionability/TailscaleVpnExtensionAbility');
  const ctrlSource = readEtsSource('services/VpnSessionController');
  const sandbox = {
    Date: { now: () => 1_796_600_000_000 },
    fileIo: mem.fileIo,
    $r: key => key,
    ...huksMocks
  };
  loadEtsModules(['@tailscale/common', 'services/AtomicFileStore', 'services/VpnExtensionRpcChannel',
    'services/PortForwardCredentialVault', 'services/PortForwardService'], sandbox);

  // 1. dnsRequestsDrained waits for portForwardInFlight, and clearControlServerIpcFiles clears port-forward IPC files.
  assert.match(extractClassMethod(vpnSource, 'dnsRequestsDrained'), /!this\.portForwardInFlight/);
  assert.match(extractClassMethod(ctrlSource, 'clearControlServerIpcFiles'), /PORT_FORWARD_STATUS_FILE_NAME/);

  // 2. Enabling a disabled rule that fails validation forces a new ForEach key (snapping Toggle back to OFF)
  //    and maps the exact PortForwardValidationError resource rather than hardcoding port_conflict.
  const ruleA = { id: 'a', name: 'A', protocol: 'tcp', bindAddr: '127.0.0.1', localPort: 8080,
    targetHost: '100.64.0.2', targetPort: 80, enabled: false };
  const ruleB = { id: 'b', name: 'B', protocol: 'tcp', bindAddr: '127.0.0.1', localPort: 8080,
    targetHost: '100.64.0.3', targetPort: 80, enabled: true };
  const ruleBadHost = { id: 'bad', name: 'Bad', protocol: 'tcp', bindAddr: '127.0.0.1', localPort: 8090,
    targetHost: 'invalid host!', targetPort: 80, enabled: false };
  sandbox.PortForwardService.saveRules('/files', [ruleA, ruleB]);

  const helperMatch = settingsSource.match(/function portForwardValidationErrorResource\([\s\S]*?\n\}/);
  assert.ok(helperMatch, 'expected portForwardValidationErrorResource helper in PortForwardSettings.ets');
  const toggleSnippet = [
    helperMatch[0],
    'class SettingsHarness {',
    '  rules = [];',
    '  busy = false;',
    '  vpnConnected = false;',
    '  saveErrorVisible = false;',
    '  toggleValidationError = "";',
    '  toggleSnapRevisions = new Map();',
    '  savedSecretIds = [];',
    '  activeComponent = true;',
    '  statusSnapshot = emptyPortForwardSnapshot();',
    '  filesDir() { return "/files"; }',
    '  notifyEnabledCount() {}',
    '  syncCurrentRules() { return Promise.resolve(); }',
    extractClassMethod(settingsSource, 'bannerErrorResource'),
    extractClassMethod(settingsSource, 'ruleForEachKey'),
    extractClassMethod(settingsSource, 'commitRules'),
    extractClassMethod(settingsSource, 'toggleRule'),
    extractClassMethod(settingsSource, 'saveRuleAndSecret'),
    '}',
    'globalThis.SettingsHarness = SettingsHarness;'
  ].join('\n');
  vm.runInContext(stripEtsModuleSyntax(toggleSnippet), sandbox);

  const harness = new sandbox.SettingsHarness();
  harness.rules = [...sandbox.PortForwardService.loadRules('/files'), ruleBadHost];
  const keyBeforeConflict = harness.ruleForEachKey(harness.rules.find(r => r.id === 'a'));
  const keyUnrelatedBefore = harness.ruleForEachKey(harness.rules.find(r => r.id === 'b'));
  harness.toggleRule('a', true);
  const keyAfterConflict = harness.ruleForEachKey(harness.rules.find(r => r.id === 'a'));
  const keyUnrelatedAfter = harness.ruleForEachKey(harness.rules.find(r => r.id === 'b'));
  assert.equal(harness.rules.find(r => r.id === 'a').enabled, false, 'conflicting rule stays disabled');
  assert.notEqual(keyAfterConflict, keyBeforeConflict, 'rejected toggle must advance ForEach key so Toggle snaps back to false');
  assert.equal(keyUnrelatedAfter, keyUnrelatedBefore, 'unrelated rule cards must keep their ForEach key without remounting');
  assert.equal(harness.bannerErrorResource(), 'app.string.port_forward_error_port_conflict');

  const keyBeforeBadHost = harness.ruleForEachKey(harness.rules.find(r => r.id === 'bad'));
  harness.toggleRule('bad', true);
  const keyAfterBadHost = harness.ruleForEachKey(harness.rules.find(r => r.id === 'bad'));
  assert.equal(harness.rules.find(r => r.id === 'bad').enabled, false);
  assert.notEqual(keyAfterBadHost, keyBeforeBadHost, 'second rejected toggle advances its own ForEach key');
  assert.equal(harness.ruleForEachKey(harness.rules.find(r => r.id === 'a')), keyAfterConflict,
    'previously rejected rule card keeps its existing ForEach key when another rule is rejected');
  assert.equal(harness.bannerErrorResource(), 'app.string.port_forward_error_invalid_target_host',
    'non-conflict validation error must surface its specific resource instead of port_conflict');

  // A subsequent save failure must not remain masked behind an earlier toggleValidationError.
  harness.rules = sandbox.PortForwardService.loadRules('/files');
  const origSaveRules = sandbox.PortForwardService.saveRules;
  sandbox.PortForwardService.saveRules = () => false;
  harness.toggleRule('b', false);
  assert.equal(harness.bannerErrorResource(), 'app.string.port_forward_error_save_failed',
    'save failure must replace stale toggle validation error');
  sandbox.PortForwardService.saveRules = origSaveRules;

  harness.toggleRule('b', false);
  assert.equal(harness.bannerErrorResource(), undefined, 'successful rule commit clears error banner');

  // 3. Updating only the passphrase of an existing saved SSH key rule preserves the key and updates the passphrase.
  const sshRule = {
    id: 'ssh-1', name: 'SSH', mode: 'ssh', protocol: 'tcp', bindAddr: '127.0.0.1', localPort: 9022,
    targetHost: '127.0.0.1', targetPort: 80, enabled: true,
    sshHost: '100.64.0.9', sshPort: 22, sshUser: 'ops', sshAuthType: 'key'
  };
  await sandbox.PortForwardCredentialVault.saveSecret('/files', 'ssh-1', {
    privateKey: '-----BEGIN OPENSSH PRIVATE KEY-----\nKEYDATA\n-----END OPENSSH PRIVATE KEY-----',
    passphrase: 'old-passphrase'
  });
  await harness.saveRuleAndSecret(sshRule, { passphrase: 'new-passphrase' }, true);
  const updatedSecret = await sandbox.PortForwardCredentialVault.loadSecret('/files', 'ssh-1');
  assert.equal(updatedSecret.privateKey, '-----BEGIN OPENSSH PRIVATE KEY-----\nKEYDATA\n-----END OPENSSH PRIVATE KEY-----');
  assert.equal(updatedSecret.passphrase, 'new-passphrase');
});