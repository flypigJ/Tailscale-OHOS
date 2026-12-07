import { huks } from '@kit.UniversalKeystoreKit';
import { cryptoFramework } from '@kit.CryptoArchitectureKit';
import { BusinessError } from '@kit.BasicServicesKit';
import {
  PORT_FORWARD_SECRETS_FILE_NAME,
  PortForwardRule,
  PortForwardRuntimeRule,
  PortForwardSshSecret,
  resolvePortForwardMode
} from '@tailscale/common';
import { AtomicFileStore } from './AtomicFileStore';

const VAULT_KEY_ALIAS: string = 'mesharc_port_forward_vault_aes256_v1';
const VAULT_AAD_PREFIX: string = 'mesharc-pf-v1:';
const VAULT_FILE_SCHEMA_VERSION: number = 1;
const VAULT_MAX_FILE_BYTES: number = 512 * 1024;
const HUKS_CHUNK_SIZE: number = 4096;
const GCM_NONCE_BYTES: number = 12;
const GCM_TAG_BYTES: number = 16;
const HUKS_ERR_ITEM_EXISTS: number = 12000017;

export interface PortForwardEncryptedEnvelope {
  v: number;
  nonce: string;
  ct: string;
  tag: string;
}

export interface PortForwardVaultEntry {
  ruleId: string;
  envelope: PortForwardEncryptedEnvelope;
}

interface PortForwardVaultFile {
  version: number;
  entries: PortForwardVaultEntry[];
}

export interface PortForwardVaultCipherAdapter {
  encrypt(aad: Uint8Array, plaintext: Uint8Array): Promise<PortForwardEncryptedEnvelope>;
  decrypt(aad: Uint8Array, envelope: PortForwardEncryptedEnvelope): Promise<Uint8Array>;
}

const BASE64_ALPHABET: string = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/';

function encodeBase64(bytes: Uint8Array): string {
  let out: string = '';
  for (let i = 0; i < bytes.length; i += 3) {
    const b0: number = bytes[i];
    const hasB1: boolean = i + 1 < bytes.length;
    const hasB2: boolean = i + 2 < bytes.length;
    const b1: number = hasB1 ? bytes[i + 1] : 0;
    const b2: number = hasB2 ? bytes[i + 2] : 0;
    const triplet: number = (b0 << 16) | (b1 << 8) | b2;
    out += BASE64_ALPHABET.charAt((triplet >> 18) & 0x3f);
    out += BASE64_ALPHABET.charAt((triplet >> 12) & 0x3f);
    out += hasB1 ? BASE64_ALPHABET.charAt((triplet >> 6) & 0x3f) : '=';
    out += hasB2 ? BASE64_ALPHABET.charAt(triplet & 0x3f) : '=';
  }
  return out;
}

function decodeBase64(input: string): Uint8Array {
  const clean: string = input.replace(/\s+/g, '');
  if (clean.length === 0 || clean.length % 4 !== 0) {
    throw new Error('invalid_base64_length');
  }
  let pad: number = 0;
  if (clean.endsWith('==')) {
    pad = 2;
  } else if (clean.endsWith('=')) {
    pad = 1;
  }
  const outLen: number = (clean.length / 4) * 3 - pad;
  const out: Uint8Array = new Uint8Array(outLen);
  let outIdx: number = 0;
  for (let i = 0; i < clean.length; i += 4) {
    const c0: number = BASE64_ALPHABET.indexOf(clean.charAt(i));
    const c1: number = BASE64_ALPHABET.indexOf(clean.charAt(i + 1));
    const ch2: string = clean.charAt(i + 2);
    const ch3: string = clean.charAt(i + 3);
    const c2: number = ch2 === '=' ? 0 : BASE64_ALPHABET.indexOf(ch2);
    const c3: number = ch3 === '=' ? 0 : BASE64_ALPHABET.indexOf(ch3);
    if (c0 < 0 || c1 < 0 || c2 < 0 || c3 < 0) {
      throw new Error('invalid_base64_char');
    }
    const triplet: number = (c0 << 18) | (c1 << 12) | (c2 << 6) | c3;
    if (outIdx < outLen) {
      out[outIdx++] = (triplet >> 16) & 0xff;
    }
    if (ch2 !== '=' && outIdx < outLen) {
      out[outIdx++] = (triplet >> 8) & 0xff;
    }
    if (ch3 !== '=' && outIdx < outLen) {
      out[outIdx++] = triplet & 0xff;
    }
  }
  return out;
}

function concatBytes(chunks: Uint8Array[]): Uint8Array {
  let total: number = 0;
  for (let i = 0; i < chunks.length; i++) {
    total += chunks[i].length;
  }
  const merged: Uint8Array = new Uint8Array(total);
  let offset: number = 0;
  for (let i = 0; i < chunks.length; i++) {
    merged.set(chunks[i], offset);
    offset += chunks[i].length;
  }
  return merged;
}

function buildKeyGenProperties(): huks.HuksParam[] {
  return [
    { tag: huks.HuksTag.HUKS_TAG_ALGORITHM, value: huks.HuksKeyAlg.HUKS_ALG_AES },
    { tag: huks.HuksTag.HUKS_TAG_KEY_SIZE, value: huks.HuksKeySize.HUKS_AES_KEY_SIZE_256 },
    {
      tag: huks.HuksTag.HUKS_TAG_PURPOSE,
      value: huks.HuksKeyPurpose.HUKS_KEY_PURPOSE_ENCRYPT | huks.HuksKeyPurpose.HUKS_KEY_PURPOSE_DECRYPT
    },
    { tag: huks.HuksTag.HUKS_TAG_BLOCK_MODE, value: huks.HuksCipherMode.HUKS_MODE_GCM },
    { tag: huks.HuksTag.HUKS_TAG_PADDING, value: huks.HuksKeyPadding.HUKS_PADDING_NONE }
  ];
}

function buildGcmSessionProperties(
  purpose: huks.HuksKeyPurpose,
  nonce: Uint8Array,
  aad: Uint8Array,
  aeTag?: Uint8Array
): huks.HuksParam[] {
  const params: huks.HuksParam[] = [
    { tag: huks.HuksTag.HUKS_TAG_ALGORITHM, value: huks.HuksKeyAlg.HUKS_ALG_AES },
    { tag: huks.HuksTag.HUKS_TAG_KEY_SIZE, value: huks.HuksKeySize.HUKS_AES_KEY_SIZE_256 },
    { tag: huks.HuksTag.HUKS_TAG_PURPOSE, value: purpose },
    { tag: huks.HuksTag.HUKS_TAG_BLOCK_MODE, value: huks.HuksCipherMode.HUKS_MODE_GCM },
    { tag: huks.HuksTag.HUKS_TAG_PADDING, value: huks.HuksKeyPadding.HUKS_PADDING_NONE },
    { tag: huks.HuksTag.HUKS_TAG_NONCE, value: nonce },
    { tag: huks.HuksTag.HUKS_TAG_ASSOCIATED_DATA, value: aad }
  ];
  if (aeTag !== undefined) {
    params.push({ tag: huks.HuksTag.HUKS_TAG_AE_TAG, value: aeTag });
  }
  return params;
}

class HuksAesGcmCipherAdapter implements PortForwardVaultCipherAdapter {
  private async ensureKeyExists(): Promise<void> {
    const emptyOpts: huks.HuksOptions = { properties: [] };
    const exists: boolean = await huks.isKeyItemExist(VAULT_KEY_ALIAS, emptyOpts);
    if (exists) {
      return;
    }
    const genOpts: huks.HuksOptions = { properties: buildKeyGenProperties() };
    try {
      await huks.generateKeyItem(VAULT_KEY_ALIAS, genOpts);
    } catch (err) {
      const bizErr: BusinessError = err as BusinessError;
      if (bizErr.code === HUKS_ERR_ITEM_EXISTS) {
        return;
      }
      const retryExists: boolean = await huks.isKeyItemExist(VAULT_KEY_ALIAS, emptyOpts).catch(() => false);
      if (!retryExists) {
        throw new Error(`huks_generate_failed:${bizErr.code ?? 'unknown'}`);
      }
    }
  }

  private async runSession(properties: huks.HuksParam[], input: Uint8Array): Promise<Uint8Array> {
    await this.ensureKeyExists();
    const initResult: huks.HuksSessionHandle = await huks.initSession(VAULT_KEY_ALIAS, { properties: properties });
    const handle: number = initResult.handle;
    const outputChunks: Uint8Array[] = [];
    try {
      let offset: number = 0;
      while (input.length - offset > HUKS_CHUNK_SIZE) {
        const chunk: Uint8Array = input.slice(offset, offset + HUKS_CHUNK_SIZE);
        const updateResult: huks.HuksReturnResult = await huks.updateSession(handle, {
          properties: properties,
          inData: chunk
        });
        if (updateResult.outData !== undefined && updateResult.outData.length > 0) {
          outputChunks.push(updateResult.outData);
        }
        offset += HUKS_CHUNK_SIZE;
      }
      const tail: Uint8Array = input.slice(offset);
      const finishResult: huks.HuksReturnResult = await huks.finishSession(handle, {
        properties: properties,
        inData: tail
      });
      if (finishResult.outData !== undefined && finishResult.outData.length > 0) {
        outputChunks.push(finishResult.outData);
      }
      return concatBytes(outputChunks);
    } catch (err) {
      await huks.abortSession(handle, { properties: [] }).catch(() => {});
      throw err instanceof Error ? err : new Error('huks_session_failed');
    }
  }

  async encrypt(aad: Uint8Array, plaintext: Uint8Array): Promise<PortForwardEncryptedEnvelope> {
    const rand: cryptoFramework.Random = cryptoFramework.createRandom();
    const nonceBlob: cryptoFramework.DataBlob = await rand.generateRandom(GCM_NONCE_BYTES);
    const nonce: Uint8Array = nonceBlob.data;
    const props: huks.HuksParam[] = buildGcmSessionProperties(
      huks.HuksKeyPurpose.HUKS_KEY_PURPOSE_ENCRYPT,
      nonce,
      aad
    );
    const fullOut: Uint8Array = await this.runSession(props, plaintext);
    if (fullOut.length < GCM_TAG_BYTES) {
      throw new Error('huks_invalid_gcm_output');
    }
    const ct: Uint8Array = fullOut.slice(0, fullOut.length - GCM_TAG_BYTES);
    const tag: Uint8Array = fullOut.slice(fullOut.length - GCM_TAG_BYTES);
    return {
      v: VAULT_FILE_SCHEMA_VERSION,
      nonce: encodeBase64(nonce),
      ct: encodeBase64(ct),
      tag: encodeBase64(tag)
    };
  }

  async decrypt(aad: Uint8Array, envelope: PortForwardEncryptedEnvelope): Promise<Uint8Array> {
    const nonce: Uint8Array = decodeBase64(envelope.nonce);
    const ct: Uint8Array = decodeBase64(envelope.ct);
    const tag: Uint8Array = decodeBase64(envelope.tag);
    if (nonce.length !== GCM_NONCE_BYTES || tag.length !== GCM_TAG_BYTES) {
      throw new Error('invalid_gcm_envelope');
    }
    const props: huks.HuksParam[] = buildGcmSessionProperties(
      huks.HuksKeyPurpose.HUKS_KEY_PURPOSE_DECRYPT,
      nonce,
      aad,
      tag
    );
    return await this.runSession(props, ct);
  }
}

export class PortForwardCredentialVault {
  private static readonly defaultAdapter: PortForwardVaultCipherAdapter = new HuksAesGcmCipherAdapter();
  private static overrideAdapter: PortForwardVaultCipherAdapter | null = null;

  static setTestCipherAdapter(adapter: PortForwardVaultCipherAdapter | null): void {
    PortForwardCredentialVault.overrideAdapter = adapter;
  }

  private static activeAdapter(): PortForwardVaultCipherAdapter {
    return PortForwardCredentialVault.overrideAdapter ?? PortForwardCredentialVault.defaultAdapter;
  }

  private static vaultPath(filesDir: string): string {
    return `${filesDir}/${PORT_FORWARD_SECRETS_FILE_NAME}`;
  }

  private static buildAad(ruleId: string): Uint8Array {
    return AtomicFileStore.encodeUtf8(`${VAULT_AAD_PREFIX}${ruleId}`);
  }

  private static readVaultFile(filesDir: string): PortForwardVaultFile {
    const empty: PortForwardVaultFile = { version: VAULT_FILE_SCHEMA_VERSION, entries: [] };
    if (filesDir.trim().length === 0) {
      return empty;
    }
    const raw: string | undefined = AtomicFileStore.readTextBounded(
      PortForwardCredentialVault.vaultPath(filesDir),
      VAULT_MAX_FILE_BYTES
    );
    if (raw === undefined || raw.trim().length === 0) {
      return empty;
    }
    try {
      const parsed: PortForwardVaultFile = JSON.parse(raw) as PortForwardVaultFile;
      if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed) ||
        !Array.isArray(parsed.entries)) {
        return empty;
      }
      const validEntries: PortForwardVaultEntry[] = [];
      for (let i = 0; i < parsed.entries.length; i++) {
        const item: PortForwardVaultEntry = parsed.entries[i];
        if (item !== null && typeof item === 'object' &&
          typeof item.ruleId === 'string' && item.ruleId.trim().length > 0 &&
          item.envelope !== null && typeof item.envelope === 'object' &&
          typeof item.envelope.nonce === 'string' &&
          typeof item.envelope.ct === 'string' &&
          typeof item.envelope.tag === 'string') {
          validEntries.push({
            ruleId: item.ruleId.trim(),
            envelope: item.envelope
          });
        }
      }
      return {
        version: VAULT_FILE_SCHEMA_VERSION,
        entries: validEntries
      };
    } catch (_err) {
      return empty;
    }
  }

  private static writeVaultFile(filesDir: string, file: PortForwardVaultFile): void {
    const written: boolean = AtomicFileStore.writeAtomic(
      PortForwardCredentialVault.vaultPath(filesDir),
      JSON.stringify(file)
    );
    if (!written) {
      throw new Error('vault_write_failed');
    }
  }

  // Vault updates are read-modify-write; run them one at a time so concurrent saves and deletes
  // cannot drop each other's entries.
  private static updateQueue: Promise<void> = Promise.resolve();

  private static serialize(update: () => Promise<void>): Promise<void> {
    const next: Promise<void> = PortForwardCredentialVault.updateQueue.then(update, update);
    PortForwardCredentialVault.updateQueue = next.catch((): void => {});
    return next;
  }

  private static sanitizeSecret(secret: PortForwardSshSecret): PortForwardSshSecret | null {
    const cleaned: PortForwardSshSecret = {};
    if (typeof secret.password === 'string' && secret.password.length > 0) {
      cleaned.password = secret.password;
    }
    if (typeof secret.privateKey === 'string' && secret.privateKey.trim().length > 0) {
      cleaned.privateKey = secret.privateKey.trim();
    }
    if (typeof secret.passphrase === 'string' && secret.passphrase.length > 0) {
      cleaned.passphrase = secret.passphrase;
    }
    if (cleaned.password === undefined && cleaned.privateKey === undefined && cleaned.passphrase === undefined) {
      return null;
    }
    return cleaned;
  }

  static hasSecret(filesDir: string, ruleId: string): boolean {
    const cleanId: string = ruleId.trim();
    if (cleanId.length === 0) {
      return false;
    }
    const vault: PortForwardVaultFile = PortForwardCredentialVault.readVaultFile(filesDir);
    return vault.entries.some((entry: PortForwardVaultEntry) =>
      entry.ruleId === cleanId && entry.envelope.ct.length > 0);
  }

  static listSavedRuleIds(filesDir: string): Set<string> {
    const vault: PortForwardVaultFile = PortForwardCredentialVault.readVaultFile(filesDir);
    const ids: Set<string> = new Set<string>();
    for (let i = 0; i < vault.entries.length; i++) {
      const entry: PortForwardVaultEntry = vault.entries[i];
      if (entry.envelope.ct.length > 0) {
        ids.add(entry.ruleId);
      }
    }
    return ids;
  }

  static async saveSecret(filesDir: string, ruleId: string, secret: PortForwardSshSecret): Promise<void> {
    const cleanId: string = ruleId.trim();
    if (cleanId.length === 0) {
      throw new Error('invalid_rule_id');
    }
    return PortForwardCredentialVault.serialize(async (): Promise<void> => {
      const normalized: PortForwardSshSecret | null = PortForwardCredentialVault.sanitizeSecret(secret);
      if (normalized === null) {
        PortForwardCredentialVault.removeEntry(filesDir, cleanId);
        return;
      }
      const payloadBytes: Uint8Array = AtomicFileStore.encodeUtf8(JSON.stringify(normalized));
      const envelope: PortForwardEncryptedEnvelope = await PortForwardCredentialVault.activeAdapter().encrypt(
        PortForwardCredentialVault.buildAad(cleanId),
        payloadBytes
      );
      payloadBytes.fill(0);

      const vault: PortForwardVaultFile = PortForwardCredentialVault.readVaultFile(filesDir);
      const nextEntry: PortForwardVaultEntry = { ruleId: cleanId, envelope: envelope };
      const idx: number = vault.entries.findIndex((entry: PortForwardVaultEntry) => entry.ruleId === cleanId);
      if (idx >= 0) {
        vault.entries[idx] = nextEntry;
      } else {
        vault.entries.push(nextEntry);
      }
      PortForwardCredentialVault.writeVaultFile(filesDir, vault);
    });
  }

  static async loadSecret(filesDir: string, ruleId: string): Promise<PortForwardSshSecret | null> {
    const cleanId: string = ruleId.trim();
    if (cleanId.length === 0) {
      return null;
    }
    const vault: PortForwardVaultFile = PortForwardCredentialVault.readVaultFile(filesDir);
    const matched: PortForwardVaultEntry | undefined = vault.entries.find(
      (entry: PortForwardVaultEntry) => entry.ruleId === cleanId
    );
    if (matched === undefined) {
      return null;
    }
    const plaintextBytes: Uint8Array = await PortForwardCredentialVault.activeAdapter().decrypt(
      PortForwardCredentialVault.buildAad(cleanId),
      matched.envelope
    );
    const jsonText: string = AtomicFileStore.decodeUtf8(plaintextBytes);
    plaintextBytes.fill(0);
    const parsed: PortForwardSshSecret = JSON.parse(jsonText) as PortForwardSshSecret;
    return PortForwardCredentialVault.sanitizeSecret(parsed);
  }

  static async deleteSecret(filesDir: string, ruleId: string): Promise<void> {
    const cleanId: string = ruleId.trim();
    if (cleanId.length === 0 || filesDir.trim().length === 0) {
      return;
    }
    return PortForwardCredentialVault.serialize(async (): Promise<void> => {
      PortForwardCredentialVault.removeEntry(filesDir, cleanId);
    });
  }

  private static removeEntry(filesDir: string, cleanId: string): void {
    const vault: PortForwardVaultFile = PortForwardCredentialVault.readVaultFile(filesDir);
    const nextEntries: PortForwardVaultEntry[] = vault.entries.filter(
      (entry: PortForwardVaultEntry) => entry.ruleId !== cleanId
    );
    if (nextEntries.length === vault.entries.length) {
      return;
    }
    vault.entries = nextEntries;
    PortForwardCredentialVault.writeVaultFile(filesDir, vault);
  }

  static async hydrateRulesForRuntime(
    filesDir: string,
    rules: PortForwardRule[]
  ): Promise<PortForwardRuntimeRule[]> {
    const runtimeRules: PortForwardRuntimeRule[] = [];
    for (let i = 0; i < rules.length; i++) {
      const rule: PortForwardRule = rules[i];
      const runtimeRule: PortForwardRuntimeRule = {
        id: rule.id,
        name: rule.name,
        mode: resolvePortForwardMode(rule.mode),
        protocol: rule.protocol,
        bindAddr: rule.bindAddr,
        localPort: rule.localPort,
        targetHost: rule.targetHost,
        targetPort: rule.targetPort,
        enabled: rule.enabled,
        sshHost: rule.sshHost,
        sshPort: rule.sshPort,
        sshUser: rule.sshUser,
        sshAuthType: rule.sshAuthType
      };
      if (runtimeRule.mode === 'ssh' && runtimeRule.enabled &&
        (runtimeRule.sshAuthType === 'key' || runtimeRule.sshAuthType === 'password')) {
        try {
          const secret: PortForwardSshSecret | null =
            await PortForwardCredentialVault.loadSecret(filesDir, runtimeRule.id);
          if (secret !== null) {
            if (runtimeRule.sshAuthType === 'password' && secret.password !== undefined) {
              runtimeRule.sshPassword = secret.password;
            } else if (runtimeRule.sshAuthType === 'key') {
              if (secret.privateKey !== undefined) {
                runtimeRule.sshPrivateKey = secret.privateKey;
              }
              if (secret.passphrase !== undefined) {
                runtimeRule.sshPassphrase = secret.passphrase;
              }
            }
          }
        } catch (_err) {
          // Leave secrets unset so the active engine reports the rule error without blocking others.
        }
      }
      runtimeRules.push(runtimeRule);
    }
    return runtimeRules;
  }
}
