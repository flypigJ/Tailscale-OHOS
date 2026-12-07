import { fileIo } from '@kit.CoreFileKit';
import {
  PORT_FORWARD_REQUEST_FILE_NAME,
  PORT_FORWARD_RESPONSE_FILE_NAME,
  PORT_FORWARD_RULES_FILE_NAME,
  PORT_FORWARD_STATUS_FILE_NAME,
  PortForwardRpcRequest,
  PortForwardRule,
  PortForwardSnapshot,
  emptyPortForwardSnapshot,
  normalizePortForwardRules,
  parsePortForwardSnapshot,
  stripPortForwardRuntimeSecrets,
  validatePortForwardRule
} from '@tailscale/common';
import { AtomicFileStore, AtomicWriteOptions } from './AtomicFileStore';
import { PortForwardCredentialVault } from './PortForwardCredentialVault';
import { VpnExtensionRpcChannel, VpnRpcResult } from './VpnExtensionRpcChannel';

const MAX_RULES_FILE_BYTES: number = 65536;
const MAX_STATUS_FILE_BYTES: number = 65536;
const PORT_FORWARD_RPC_TIMEOUT_MS: number = 5000;
const PORT_FORWARD_RPC_POLL_MS: number = 50;
const RULES_SCHEMA_VERSION: number = 1;

interface PersistedPortForwardRulesRecord {
  schemaVersion?: number;
  rules?: Object[];
}

export class PortForwardService {
  private static lastRequestId: number = 0;
  private static rpcQueue: Promise<void> = Promise.resolve();

  private static nextRequestId(): number {
    PortForwardService.lastRequestId = Math.max(Date.now(), PortForwardService.lastRequestId + 1);
    return PortForwardService.lastRequestId;
  }

  private static enqueueRpc<T>(task: () => Promise<T>): Promise<T> {
    const run: Promise<T> = PortForwardService.rpcQueue.then(task, task);
    PortForwardService.rpcQueue = run.then((): void => {}, (): void => {});
    return run;
  }

  static rulesFilePath(filesDir: string): string {
    const cleanDir: string = typeof filesDir === 'string' ? filesDir.trim().replace(/\/+$/, '') : '';
    return cleanDir.length > 0 ? `${cleanDir}/${PORT_FORWARD_RULES_FILE_NAME}` : '';
  }

  static statusFilePath(filesDir: string): string {
    const cleanDir: string = typeof filesDir === 'string' ? filesDir.trim().replace(/\/+$/, '') : '';
    return cleanDir.length > 0 ? `${cleanDir}/${PORT_FORWARD_STATUS_FILE_NAME}` : '';
  }

  static loadRules(filesDir: string): PortForwardRule[] {
    const path: string = PortForwardService.rulesFilePath(filesDir);
    if (path.length === 0) {
      return [];
    }
    try {
      if (typeof fileIo.accessSync === 'function' && !fileIo.accessSync(path)) {
        return [];
      }
      const raw: string | undefined = AtomicFileStore.readTextBounded(path, MAX_RULES_FILE_BYTES);
      if (raw === undefined || raw.trim().length === 0) {
        return [];
      }
      const parsed: PersistedPortForwardRulesRecord = JSON.parse(raw) as PersistedPortForwardRulesRecord;
      if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed) ||
        parsed.schemaVersion !== RULES_SCHEMA_VERSION || !Array.isArray(parsed.rules)) {
        return [];
      }
      return normalizePortForwardRules(parsed.rules);
    } catch (_error) {
      return [];
    }
  }

  static saveRules(filesDir: string, rules: PortForwardRule[]): boolean {
    const path: string = PortForwardService.rulesFilePath(filesDir);
    if (path.length === 0) {
      return false;
    }
    const normalized: PortForwardRule[] = normalizePortForwardRules(rules as Object[]);
    const payload: PersistedPortForwardRulesRecord = {
      schemaVersion: RULES_SCHEMA_VERSION,
      rules: normalized as Object[]
    };
    const options: AtomicWriteOptions = {
      owner: 'port-forward',
      fsync: true,
      maxBytes: MAX_RULES_FILE_BYTES
    };
    return AtomicFileStore.writeAtomic(path, JSON.stringify(payload), options);
  }

  static readCachedStatus(filesDir: string): PortForwardSnapshot {
    const path: string = PortForwardService.statusFilePath(filesDir);
    if (path.length === 0) {
      return emptyPortForwardSnapshot();
    }
    try {
      if (typeof fileIo.accessSync === 'function' && !fileIo.accessSync(path)) {
        return emptyPortForwardSnapshot();
      }
      const raw: string | undefined = AtomicFileStore.readTextBounded(path, MAX_STATUS_FILE_BYTES);
      if (raw === undefined) {
        return emptyPortForwardSnapshot();
      }
      return parsePortForwardSnapshot(raw);
    } catch (_error) {
      return emptyPortForwardSnapshot();
    }
  }

  static createRuleId(): string {
    const ts: string = Date.now().toString(36);
    const rand: string = Math.floor(Math.random() * 0xFFFF).toString(36);
    return `pf-${ts}-${rand}`;
  }

  static upsertRule(filesDir: string, rule: PortForwardRule): PortForwardRule[] {
    const cleanRule: PortForwardRule = stripPortForwardRuntimeSecrets(rule);
    const current: PortForwardRule[] = PortForwardService.loadRules(filesDir);
    if (validatePortForwardRule(cleanRule, current) !== '') {
      return current;
    }
    const next: PortForwardRule[] = current.slice();
    const index: number = next.findIndex((item: PortForwardRule) => item.id === cleanRule.id);
    if (index >= 0) {
      next[index] = cleanRule;
    } else {
      next.push(cleanRule);
    }
    if (!PortForwardService.saveRules(filesDir, next)) {
      return current;
    }
    if (cleanRule.mode !== 'ssh' || cleanRule.sshAuthType === 'tailscale') {
      void PortForwardCredentialVault.deleteSecret(filesDir, cleanRule.id).catch(() => {});
    }
    return next;
  }

  static deleteRule(filesDir: string, ruleId: string): PortForwardRule[] {
    const current: PortForwardRule[] = PortForwardService.loadRules(filesDir);
    const next: PortForwardRule[] = current.filter((item: PortForwardRule) => item.id !== ruleId);
    if (next.length === current.length) {
      return current;
    }
    if (!PortForwardService.saveRules(filesDir, next)) {
      return current;
    }
    void PortForwardCredentialVault.deleteSecret(filesDir, ruleId).catch(() => {});
    return next;
  }

  static setRuleEnabled(filesDir: string, ruleId: string, enabled: boolean): PortForwardRule[] {
    const current: PortForwardRule[] = PortForwardService.loadRules(filesDir);
    const index: number = current.findIndex((item: PortForwardRule) => item.id === ruleId);
    if (index < 0) {
      return current;
    }
    const existing: PortForwardRule = current[index];
    const updated: PortForwardRule = stripPortForwardRuntimeSecrets(existing);
    updated.enabled = enabled;
    if (validatePortForwardRule(updated, current) !== '') {
      return current;
    }
    const next: PortForwardRule[] = current.slice();
    next[index] = updated;
    if (!PortForwardService.saveRules(filesDir, next)) {
      return current;
    }
    return next;
  }

  static async syncToExtension(filesDir: string, rules: PortForwardRule[]): Promise<PortForwardSnapshot> {
    if (filesDir.trim().length === 0) {
      return emptyPortForwardSnapshot();
    }
    return PortForwardService.enqueueRpc(async (): Promise<PortForwardSnapshot> => {
      const requestId: number = PortForwardService.nextRequestId();
      const payload: PortForwardRpcRequest = {
        requestId: requestId,
        operation: 'sync',
        rules: normalizePortForwardRules(rules as Object[])
      };
      const rpcResult: VpnRpcResult = await VpnExtensionRpcChannel.request({
        filesDir: filesDir,
        requestFile: PORT_FORWARD_REQUEST_FILE_NAME,
        responseFile: PORT_FORWARD_RESPONSE_FILE_NAME,
        requestId: requestId,
        requestJson: JSON.stringify(payload),
        timeoutMs: PORT_FORWARD_RPC_TIMEOUT_MS,
        pollIntervalMs: PORT_FORWARD_RPC_POLL_MS,
        useMonotonicClock: true
      });
      if (rpcResult.status !== 'ok') {
        return emptyPortForwardSnapshot();
      }
      return parsePortForwardSnapshot(rpcResult.result);
    });
  }

  static async queryStatus(filesDir: string): Promise<PortForwardSnapshot> {
    if (filesDir.trim().length === 0) {
      return emptyPortForwardSnapshot();
    }
    return PortForwardService.enqueueRpc(async (): Promise<PortForwardSnapshot> => {
      const requestId: number = PortForwardService.nextRequestId();
      const payload: PortForwardRpcRequest = {
        requestId: requestId,
        operation: 'status'
      };
      const rpcResult: VpnRpcResult = await VpnExtensionRpcChannel.request({
        filesDir: filesDir,
        requestFile: PORT_FORWARD_REQUEST_FILE_NAME,
        responseFile: PORT_FORWARD_RESPONSE_FILE_NAME,
        requestId: requestId,
        requestJson: JSON.stringify(payload),
        timeoutMs: PORT_FORWARD_RPC_TIMEOUT_MS,
        pollIntervalMs: PORT_FORWARD_RPC_POLL_MS,
        useMonotonicClock: true
      });
      if (rpcResult.status !== 'ok') {
        return PortForwardService.readCachedStatus(filesDir);
      }
      return parsePortForwardSnapshot(rpcResult.result);
    });
  }
}
