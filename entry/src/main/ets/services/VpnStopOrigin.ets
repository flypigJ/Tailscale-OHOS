import { fileIo } from '@kit.CoreFileKit';

/** Written by the app right before it stops its own VPN extension. */
export const VPN_APP_STOP_FILE_NAME: string = 'vpn-app-stop.json';
/** Final status of an extension that the system or the user stopped outside the app. */
export const VPN_SYSTEM_STOP_STATUS: string = 'VPN extension destroyed | system stop';
const VPN_APP_STOP_FRESH_MS: number = 30000;
const VPN_APP_STOP_MAX_BYTES: number = 256;

interface VpnAppStopRecord {
  requestedAtMs: number;
}

/**
 * Tells an app-initiated VPN stop apart from one made outside the app (Settings, Control Center,
 * another VPN taking over). The app must not auto-reconnect after an outside stop. A killed
 * extension never reaches onDestroy, so it is not classified here and stays eligible for recovery.
 */
export class VpnStopOrigin {
  static appStopRecord(nowMs: number): string {
    const record: VpnAppStopRecord = { requestedAtMs: nowMs };
    return JSON.stringify(record);
  }

  /** True when the app asked for a stop within the freshness window. Unknown means outside. */
  static appStopRequested(filesDir: string, nowMs: number): boolean {
    try {
      const path: string = `${filesDir}/${VPN_APP_STOP_FILE_NAME}`;
      if (fileIo.statSync(path).size > VPN_APP_STOP_MAX_BYTES) {
        return false;
      }
      const record: VpnAppStopRecord = JSON.parse(fileIo.readTextSync(path)) as VpnAppStopRecord;
      const ageMs: number = nowMs - record.requestedAtMs;
      return Number.isSafeInteger(record.requestedAtMs) && ageMs >= 0 && ageMs <= VPN_APP_STOP_FRESH_MS;
    } catch (_error) {
      return false;
    }
  }

  static destroyedStatus(appInitiated: boolean): string {
    return appInitiated ? 'VPN extension destroyed' : VPN_SYSTEM_STOP_STATUS;
  }

  /** An outside stop of the session that the given intent token started. */
  static endsIntent(status: string, heartbeatMs: number, intentToken: number): boolean {
    return status.startsWith(VPN_SYSTEM_STOP_STATUS) && intentToken > 0 && heartbeatMs > intentToken;
  }
}
