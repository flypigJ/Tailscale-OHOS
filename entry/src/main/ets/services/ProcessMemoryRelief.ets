import {
  AbilityConstant,
  appMemoryOptimizer,
  common,
  Configuration,
  EnvironmentCallback
} from '@kit.AbilityKit';
import { BusinessError } from '@kit.BasicServicesKit';
import { fileIo } from '@kit.CoreFileKit';
import nativeBridge from 'libtailscale_ohos.so';
import { DiagnosticEventStore } from './DiagnosticEventStore';

const EVICT_COOLDOWN_MS: number = 15000;
const PRESSURE_DEDUP_MS: number = 1000;
const BACKGROUND_IDLE_TRIM_MS: number = 120000;
const VPN_STATUS_FRESH_MS: number = 15000;
const VPN_CONNECT_INTENT_GRACE_MS: number = 60000;
const UI_FOREGROUND_STATE_FILE: string = 'ui-foreground.txt';
const VPN_PROBE_STATUS_FILE: string = 'vpn-probe-status.txt';
const VPN_CONNECT_INTENT_FILE: string = 'vpn-connect-intent.json';
const EVICT_TARGETS: string[] = ['libtailscale_go.so', 'libtailscale_ohos.so'];

interface VpnConnectIntentSnapshot {
  desired?: boolean;
  requestedAtMs?: number;
}

/** Coordinates non-blocking Go heap trimming and cold native page eviction. */
export class ProcessMemoryRelief {
  private filesDir: string = '';
  private source: 'ui' | 'vpn' = 'ui';
  private callbackId: number = -1;
  private settleTimer: number = -1;
  private backgroundTrimTimer: number = -1;
  private lastEvictAtMs: number = 0;
  private lastPressureAtMs: number = 0;
  private lastPressureLevel: number = -1;
  private disposed: boolean = false;

  register(appContext: common.ApplicationContext | undefined, filesDir: string, source: 'ui' | 'vpn'): void {
    this.filesDir = filesDir;
    this.source = source;
    this.disposed = false;
    if (this.source === 'ui') {
      this.writeUiForegroundState(true);
    }
    if (appContext === undefined || typeof appContext.on !== 'function' || this.callbackId >= 0) {
      return;
    }
    const callback: EnvironmentCallback = {
      onConfigurationUpdated(_config: Configuration): void {},
      onMemoryLevel: (level: AbilityConstant.MemoryLevel): void => {
        this.onMemoryLevel(level);
      }
    };
    try {
      this.callbackId = appContext.on('environment', callback);
    } catch (_error) {
      this.callbackId = -1;
    }
  }

  unregister(appContext?: common.ApplicationContext): void {
    this.disposed = true;
    if (this.settleTimer >= 0) {
      clearTimeout(this.settleTimer);
      this.settleTimer = -1;
    }
    this.stopBackgroundTrimTimer();
    if (this.source === 'ui') {
      this.writeUiForegroundState(false);
    }
    if (this.callbackId >= 0 && appContext !== undefined && typeof appContext.off === 'function') {
      const id: number = this.callbackId;
      this.callbackId = -1;
      try {
        appContext.off('environment', id).catch((): void => {});
      } catch (_error) {
        // Best-effort teardown when the process context is already exiting.
      }
    } else {
      this.callbackId = -1;
    }
  }

  scheduleStartupSettle(delayMs: number = 20000): void {
    if (this.disposed) {
      return;
    }
    if (this.settleTimer >= 0) {
      clearTimeout(this.settleTimer);
      this.settleTimer = -1;
    }
    this.settleTimer = setTimeout((): void => {
      this.settleTimer = -1;
      if (!this.disposed) {
        this.relieve('settle', false, true);
      }
    }, delayMs);
  }

  onForeground(): void {
    if (this.disposed) {
      return;
    }
    this.stopBackgroundTrimTimer();
    if (this.source === 'ui') {
      this.writeUiForegroundState(true);
    }
  }

  onBackground(): void {
    if (this.disposed) {
      return;
    }
    if (this.source === 'ui') {
      this.writeUiForegroundState(false);
      if (this.isVpnActive()) {
        this.startBackgroundTrimTimer();
      } else {
        this.stopBackgroundTrimTimer();
      }
    }
    this.relieve('background', false, true);
  }

  private startBackgroundTrimTimer(): void {
    this.stopBackgroundTrimTimer();
    this.backgroundTrimTimer = setInterval((): void => {
      if (this.disposed || !this.isVpnActive()) {
        this.stopBackgroundTrimTimer();
        return;
      }
      this.relieve('background_idle', false, false);
    }, BACKGROUND_IDLE_TRIM_MS);
  }

  private stopBackgroundTrimTimer(): void {
    if (this.backgroundTrimTimer >= 0) {
      clearInterval(this.backgroundTrimTimer);
      this.backgroundTrimTimer = -1;
    }
  }

  private isVpnActive(): boolean {
    if (this.filesDir.length === 0) {
      return false;
    }
    const now: number = Date.now();
    try {
      const status: string = fileIo.readTextSync(`${this.filesDir}/${VPN_PROBE_STATUS_FILE}`);
      const hbMatch: RegExpMatchArray | null = status.match(/(?:^|[\s|])heartbeatMs=(\d+)(?=[\s|]|$)/);
      if (hbMatch !== null) {
        const heartbeatMs: number = Number(hbMatch[1]);
        const ageMs: number = now - heartbeatMs;
        const normalized: string = status.toLowerCase();
        if (Number.isSafeInteger(heartbeatMs) && ageMs >= 0 && ageMs <= VPN_STATUS_FRESH_MS &&
          /(?:^|[\s|])state=running(?=[\s|]|$)/.test(normalized) &&
          /(?:^|[\s|])tun=true(?=[\s|]|$)/.test(normalized)) {
          return true;
        }
      }
    } catch (_error) {
      // Missing or transiently replaced status file falls back to connect intent.
    }
    try {
      const intent = JSON.parse(
        fileIo.readTextSync(`${this.filesDir}/${VPN_CONNECT_INTENT_FILE}`)) as VpnConnectIntentSnapshot;
      if (intent.desired === true && typeof intent.requestedAtMs === 'number' &&
        Number.isSafeInteger(intent.requestedAtMs)) {
        const ageMs: number = now - intent.requestedAtMs;
        if (ageMs >= 0 && ageMs <= VPN_CONNECT_INTENT_GRACE_MS) {
          return true;
        }
      }
    } catch (_error) {
      // Absent or invalid connect intent means no active VPN session.
    }
    return false;
  }

  private writeUiForegroundState(foreground: boolean): void {
    if (this.filesDir.length === 0) {
      return;
    }
    let file: fileIo.File | undefined = undefined;
    try {
      file = fileIo.openSync(`${this.filesDir}/${UI_FOREGROUND_STATE_FILE}`,
        fileIo.OpenMode.CREATE | fileIo.OpenMode.WRITE_ONLY | fileIo.OpenMode.TRUNC);
      fileIo.writeSync(file.fd, foreground ? '1' : '0');
    } catch (_error) {
      // Foreground throttling is best-effort and must never interrupt lifecycle transitions.
    } finally {
      if (file !== undefined) {
        try {
          fileIo.closeSync(file);
        } catch (_closeError) {}
      }
    }
  }

  onMemoryLevel(level: AbilityConstant.MemoryLevel): void {
    if (this.disposed) {
      return;
    }
    const now: number = Date.now();
    if (now >= this.lastPressureAtMs && now - this.lastPressureAtMs < PRESSURE_DEDUP_MS &&
      level <= this.lastPressureLevel) {
      return;
    }
    this.lastPressureAtMs = now;
    this.lastPressureLevel = level;
    if (this.source === 'vpn') {
      this.record('vpn_memory_level', 'memory', level);
    }
    this.relieve('pressure', true, true);
  }

  private relieve(phase: string, forceTrim: boolean, evictFiles: boolean): void {
    if (typeof nativeBridge?.backendTrimMemoryAsync === 'function') {
      try {
        nativeBridge.backendTrimMemoryAsync(forceTrim).then((result: string): void => {
          this.record(`${this.source}_memory_trim`, phase, result.includes('trimmed') ? 1 : 0);
        }).catch((): void => {
          this.record(`${this.source}_memory_trim`, phase, -1);
        });
      } catch (_error) {
        this.record(`${this.source}_memory_trim`, phase, -1);
      }
    }
    if (!evictFiles) {
      return;
    }
    const now: number = Date.now();
    if (now >= this.lastEvictAtMs && now - this.lastEvictAtMs < EVICT_COOLDOWN_MS) {
      return;
    }
    if (typeof appMemoryOptimizer?.evictFilePages !== 'function') {
      return;
    }
    this.lastEvictAtMs = now;
    try {
      appMemoryOptimizer.evictFilePages(EVICT_TARGETS).then((): void => {
        this.record(`${this.source}_memory_evict`, phase, 0);
      }).catch((error: BusinessError): void => {
        this.record(`${this.source}_memory_evict`, phase, error.code ?? -1);
      });
    } catch (error) {
      this.record(`${this.source}_memory_evict`, phase, (error as BusinessError).code ?? -1);
    }
  }

  private record(event: string, phase: string, code: number): void {
    if (this.filesDir.length === 0) {
      return;
    }
    try {
      DiagnosticEventStore.record(this.filesDir, this.source, event, phase, code);
    } catch (_error) {
      // Diagnostic recording must never break memory-pressure recovery.
    }
  }
}
