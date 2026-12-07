/** Framework-free remote-to-local port forwarding DTOs and validation helpers. */

export type PortForwardMode = 'direct' | 'ssh';
export type PortForwardProtocol = 'tcp' | 'udp';
export type PortForwardBindAddr = '127.0.0.1' | '0.0.0.0';
export type PortForwardSshAuthType = 'tailscale' | 'key' | 'password';

export interface PortForwardSshSecret {
  password?: string;
  privateKey?: string;
  passphrase?: string;
}
export type PortForwardRuleState = 'listening' | 'stopped' | 'error';
export type PortForwardValidationError =
  '' | 'invalid_mode' | 'invalid_local_port' | 'invalid_target_host' | 'invalid_target_port' |
  'invalid_protocol' | 'invalid_bind_addr' | 'port_conflict' | 'too_many_rules' |
  'ssh_requires_tcp' | 'invalid_ssh_host' | 'invalid_ssh_port' | 'invalid_ssh_user' |
  'invalid_ssh_auth_type';

export const PORT_FORWARD_MAX_RULES: number = 32;
export const PORT_FORWARD_MIN_LOCAL_PORT: number = 1024;
export const PORT_FORWARD_MAX_PORT: number = 65535;
export const PORT_FORWARD_DEFAULT_SSH_PORT: number = 22;

export interface PortForwardRule {
  id: string;
  name: string;
  mode?: PortForwardMode;
  protocol: PortForwardProtocol;
  bindAddr: PortForwardBindAddr;
  localPort: number;
  targetHost: string;
  targetPort: number;
  enabled: boolean;
  sshHost?: string;
  sshPort?: number;
  sshUser?: string;
  sshAuthType?: PortForwardSshAuthType;
}

export interface PortForwardRuntimeRule extends PortForwardRule {
  sshPassword?: string;
  sshPrivateKey?: string;
  sshPassphrase?: string;
}

export interface PortForwardRuleStatus {
  id: string;
  mode?: PortForwardMode;
  protocol: PortForwardProtocol;
  bindAddr: PortForwardBindAddr;
  localPort: number;
  targetHost: string;
  targetPort: number;
  state: PortForwardRuleState;
  activeConnections: number;
  txBytes: number;
  rxBytes: number;
  errorCode?: string;
  errorMessage?: string;
}

export interface PortForwardSnapshot {
  schemaVersion: number;
  state: 'running' | 'stopped' | 'error';
  rules: PortForwardRuleStatus[];
  errorMessage?: string;
}

export interface PortForwardRpcRequest {
  requestId: number;
  operation: 'sync' | 'status' | 'stop_all';
  rules?: PortForwardRule[];
}

export function emptyPortForwardSnapshot(): PortForwardSnapshot {
  const snapshot: PortForwardSnapshot = {
    schemaVersion: 1,
    state: 'stopped',
    rules: []
  };
  return snapshot;
}

function hasControlOrSpace(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    const code: number = value.charCodeAt(i);
    if (code <= 0x20 || code >= 0x7f) {
      return true;
    }
  }
  return false;
}

function isLikelyIPv6Address(host: string): boolean {
  if (!host.includes(':') || host === '::' || host === '0:0:0:0:0:0:0:0') {
    return false;
  }
  if (!/^[0-9a-fA-F:.]+$/.test(host)) {
    return false;
  }
  const parts: string[] = host.split(':');
  return parts.length >= 3 && parts.length <= 8;
}

export function stripPortForwardRuntimeSecrets(rule: PortForwardRule | PortForwardRuntimeRule): PortForwardRule {
  const mode: PortForwardMode = resolvePortForwardMode(rule.mode);
  const cleaned: PortForwardRule = {
    id: rule.id,
    name: rule.name,
    mode: mode,
    protocol: rule.protocol,
    bindAddr: rule.bindAddr,
    localPort: rule.localPort,
    targetHost: rule.targetHost,
    targetPort: rule.targetPort,
    enabled: rule.enabled
  };
  if (mode === 'ssh') {
    cleaned.sshHost = typeof rule.sshHost === 'string' ? rule.sshHost.trim() : '';
    cleaned.sshPort = normalizeSshPort(rule.sshPort);
    cleaned.sshUser = typeof rule.sshUser === 'string' ? rule.sshUser.trim() : '';
    cleaned.sshAuthType = resolveSshAuthType(rule.sshAuthType);
  }
  return cleaned;
}

export function resolvePortForwardMode(rawMode: string | undefined): PortForwardMode {
  return rawMode === 'ssh' ? 'ssh' : 'direct';
}

function normalizeSshPort(rawPort: number | undefined): number {
  if (rawPort === undefined || rawPort === 0) {
    return PORT_FORWARD_DEFAULT_SSH_PORT;
  }
  return rawPort;
}

function resolveSshAuthType(rawAuth: string | undefined): PortForwardSshAuthType {
  if (rawAuth === 'key' || rawAuth === 'password') {
    return rawAuth;
  }
  return 'tailscale';
}

export function isValidPortForwardTargetHost(rawHost: string): boolean {
  let host: string = rawHost.trim();
  if (host.startsWith('[') && host.endsWith(']') && host.length > 2) {
    host = host.slice(1, -1);
    return isLikelyIPv6Address(host);
  }
  if (host.length === 0 || host.length > 253 || hasControlOrSpace(host) ||
    host.includes('/') || host.includes('\\')) {
    return false;
  }
  if (host.includes(':')) {
    return isLikelyIPv6Address(host);
  }
  if (host === '0.0.0.0') {
    return false;
  }
  const cleanHost: string = host.endsWith('.') ? host.slice(0, -1) : host;
  if (cleanHost.length === 0 || cleanHost.length > 253) {
    return false;
  }
  const labels: string[] = cleanHost.split('.');
  for (let i = 0; i < labels.length; i++) {
    const label: string = labels[i];
    if (label.length === 0 || label.length > 63 || label.startsWith('-') || label.endsWith('-')) {
      return false;
    }
    if (!/^[A-Za-z0-9-]+$/.test(label)) {
      return false;
    }
  }
  return true;
}

export function validatePortForwardRule(rule: PortForwardRule,
  existingRules: PortForwardRule[]): PortForwardValidationError {
  const rawMode: string | undefined = rule.mode as string | undefined;
  if (rawMode !== undefined && rawMode !== 'direct' && rawMode !== 'ssh') {
    return 'invalid_mode';
  }
  const mode: PortForwardMode = resolvePortForwardMode(rawMode);
  if (rule.protocol !== 'tcp' && rule.protocol !== 'udp') {
    return 'invalid_protocol';
  }
  if (mode === 'ssh' && rule.protocol !== 'tcp') {
    return 'ssh_requires_tcp';
  }
  if (rule.bindAddr !== '127.0.0.1' && rule.bindAddr !== '0.0.0.0') {
    return 'invalid_bind_addr';
  }
  if (!Number.isSafeInteger(rule.localPort) || rule.localPort < PORT_FORWARD_MIN_LOCAL_PORT ||
    rule.localPort > PORT_FORWARD_MAX_PORT) {
    return 'invalid_local_port';
  }
  if (!isValidPortForwardTargetHost(rule.targetHost)) {
    return 'invalid_target_host';
  }
  if (!Number.isSafeInteger(rule.targetPort) || rule.targetPort < 1 || rule.targetPort > PORT_FORWARD_MAX_PORT) {
    return 'invalid_target_port';
  }
  if (mode === 'ssh') {
    const sshHost: string = typeof rule.sshHost === 'string' ? rule.sshHost.trim() : '';
    if (!isValidPortForwardTargetHost(sshHost)) {
      return 'invalid_ssh_host';
    }
    const sshPort: number = normalizeSshPort(rule.sshPort);
    if (!Number.isSafeInteger(sshPort) || sshPort < 1 || sshPort > PORT_FORWARD_MAX_PORT) {
      return 'invalid_ssh_port';
    }
    const sshUser: string = typeof rule.sshUser === 'string' ? rule.sshUser.trim() : '';
    if (sshUser.length === 0 || sshUser.length > 128 || hasControlOrSpace(sshUser)) {
      return 'invalid_ssh_user';
    }
    if (rule.sshAuthType !== 'tailscale' && rule.sshAuthType !== 'key' && rule.sshAuthType !== 'password') {
      return 'invalid_ssh_auth_type';
    }
  }
  const existsIndex: number = existingRules.findIndex((item: PortForwardRule) => item.id === rule.id);
  if (existsIndex < 0 && existingRules.length >= PORT_FORWARD_MAX_RULES) {
    return 'too_many_rules';
  }
  if (rule.enabled) {
    const conflict: boolean = existingRules.some((other: PortForwardRule) =>
      other.id !== rule.id && other.enabled && other.protocol === rule.protocol && other.localPort === rule.localPort);
    if (conflict) {
      return 'port_conflict';
    }
  }
  return '';
}

export function normalizePortForwardRules(raw: Object[]): PortForwardRule[] {
  const result: PortForwardRule[] = [];
  const seenIds: Set<string> = new Set<string>();
  for (let i = 0; i < raw.length && result.length < PORT_FORWARD_MAX_RULES; i++) {
    const item: Object = raw[i];
    if (item === null || typeof item !== 'object' || Array.isArray(item)) {
      continue;
    }
    const candidate: PortForwardRule = item as PortForwardRule;
    const id: string = typeof candidate.id === 'string' ? candidate.id.trim() : '';
    if (id.length === 0 || id.length > 64 || hasControlOrSpace(id) || seenIds.has(id)) {
      continue;
    }
    const rawMode: string = typeof candidate.mode === 'string' ? candidate.mode.trim().toLowerCase() : 'direct';
    if (rawMode !== 'direct' && rawMode !== 'ssh') {
      continue;
    }
    const mode: PortForwardMode = rawMode as PortForwardMode;
    const protocol: string = typeof candidate.protocol === 'string' ? candidate.protocol.trim().toLowerCase() : '';
    if (protocol !== 'tcp' && protocol !== 'udp') {
      continue;
    }
    if (mode === 'ssh' && protocol !== 'tcp') {
      continue;
    }
    const bindAddr: string = typeof candidate.bindAddr === 'string' ? candidate.bindAddr.trim() : '';
    if (bindAddr !== '127.0.0.1' && bindAddr !== '0.0.0.0') {
      continue;
    }
    const localPort: number = Number(candidate.localPort);
    const targetPort: number = Number(candidate.targetPort);
    const targetHost: string = typeof candidate.targetHost === 'string' ? candidate.targetHost.trim() : '';
    if (!Number.isSafeInteger(localPort) || localPort < PORT_FORWARD_MIN_LOCAL_PORT ||
      localPort > PORT_FORWARD_MAX_PORT) {
      continue;
    }
    if (!Number.isSafeInteger(targetPort) || targetPort < 1 || targetPort > PORT_FORWARD_MAX_PORT) {
      continue;
    }
    if (!isValidPortForwardTargetHost(targetHost)) {
      continue;
    }
    const name: string = typeof candidate.name === 'string' ? candidate.name.trim().slice(0, 64) : '';
    const normalizedRule: PortForwardRule = {
      id: id,
      name: name,
      mode: mode,
      protocol: protocol as PortForwardProtocol,
      bindAddr: bindAddr as PortForwardBindAddr,
      localPort: localPort,
      targetHost: targetHost,
      targetPort: targetPort,
      enabled: candidate.enabled === true
    };
    if (mode === 'ssh') {
      const sshHost: string = typeof candidate.sshHost === 'string' ? candidate.sshHost.trim() : '';
      const rawSshPort: number = candidate.sshPort === undefined || candidate.sshPort === 0 ?
        PORT_FORWARD_DEFAULT_SSH_PORT : Number(candidate.sshPort);
      const sshUser: string = typeof candidate.sshUser === 'string' ? candidate.sshUser.trim() : '';
      const sshAuthType: string = typeof candidate.sshAuthType === 'string' ?
        candidate.sshAuthType.trim().toLowerCase() : '';
      if (!isValidPortForwardTargetHost(sshHost) ||
        !Number.isSafeInteger(rawSshPort) || rawSshPort < 1 || rawSshPort > PORT_FORWARD_MAX_PORT ||
        sshUser.length === 0 || sshUser.length > 128 || hasControlOrSpace(sshUser) ||
        (sshAuthType !== 'tailscale' && sshAuthType !== 'key' && sshAuthType !== 'password')) {
        continue;
      }
      normalizedRule.sshHost = sshHost;
      normalizedRule.sshPort = rawSshPort;
      normalizedRule.sshUser = sshUser;
      normalizedRule.sshAuthType = sshAuthType as PortForwardSshAuthType;
    }
    seenIds.add(id);
    result.push(stripPortForwardRuntimeSecrets(normalizedRule));
  }
  return result;
}

export function parsePortForwardSnapshot(raw: string): PortForwardSnapshot {
  if (raw.trim().length === 0) {
    return emptyPortForwardSnapshot();
  }
  try {
    const parsed: PortForwardSnapshot = JSON.parse(raw) as PortForwardSnapshot;
    if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
      return emptyPortForwardSnapshot();
    }
    const state: 'running' | 'stopped' | 'error' =
      parsed.state === 'running' || parsed.state === 'stopped' || parsed.state === 'error' ?
        parsed.state : 'stopped';
    const rules: PortForwardRuleStatus[] = [];
    if (Array.isArray(parsed.rules)) {
      for (let i = 0; i < parsed.rules.length; i++) {
        const entry: PortForwardRuleStatus = parsed.rules[i];
        if (entry === null || typeof entry !== 'object' || Array.isArray(entry) || typeof entry.id !== 'string') {
          continue;
        }
        const protocol: PortForwardProtocol = entry.protocol === 'udp' ? 'udp' : 'tcp';
        const bindAddr: PortForwardBindAddr = entry.bindAddr === '0.0.0.0' ? '0.0.0.0' : '127.0.0.1';
        const ruleState: PortForwardRuleState =
          entry.state === 'listening' || entry.state === 'stopped' || entry.state === 'error' ?
            entry.state : 'stopped';
        const statusItem: PortForwardRuleStatus = {
          id: entry.id,
          mode: entry.mode === 'ssh' ? 'ssh' : 'direct',
          protocol: protocol,
          bindAddr: bindAddr,
          localPort: Number.isSafeInteger(entry.localPort) ? entry.localPort : 0,
          targetHost: typeof entry.targetHost === 'string' ? entry.targetHost : '',
          targetPort: Number.isSafeInteger(entry.targetPort) ? entry.targetPort : 0,
          state: ruleState,
          activeConnections: typeof entry.activeConnections === 'number' && Number.isFinite(entry.activeConnections) ?
            Math.max(0, Math.floor(entry.activeConnections)) : 0,
          txBytes: typeof entry.txBytes === 'number' && Number.isFinite(entry.txBytes) ?
            Math.max(0, Math.floor(entry.txBytes)) : 0,
          rxBytes: typeof entry.rxBytes === 'number' && Number.isFinite(entry.rxBytes) ?
            Math.max(0, Math.floor(entry.rxBytes)) : 0,
          errorCode: typeof entry.errorCode === 'string' ? entry.errorCode : undefined,
          errorMessage: typeof entry.errorMessage === 'string' ? entry.errorMessage : undefined
        };
        rules.push(statusItem);
      }
    }
    const result: PortForwardSnapshot = {
      schemaVersion: typeof parsed.schemaVersion === 'number' ? parsed.schemaVersion : 1,
      state: state,
      rules: rules,
      errorMessage: typeof parsed.errorMessage === 'string' ? parsed.errorMessage : undefined
    };
    return result;
  } catch (_error) {
    return emptyPortForwardSnapshot();
  }
}
