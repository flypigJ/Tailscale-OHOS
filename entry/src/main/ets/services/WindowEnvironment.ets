import { window, uiObserver, UIContext } from '@kit.ArkUI';
import { Configuration } from '@kit.AbilityKit';
import { BusinessError } from '@kit.BasicServicesKit';
import { hilog } from '@kit.PerformanceAnalysisKit';
import { DiagnosticPrivacy } from './DiagnosticPrivacy';

const DOMAIN = 0x0000;
const TAG = 'TailscaleOHOS';

export interface WindowEnvironmentRect {
  left: number;
  top: number;
  width: number;
  height: number;
}

export interface WindowEnvironmentAvoidArea {
  left: WindowEnvironmentRect;
  top: WindowEnvironmentRect;
  right: WindowEnvironmentRect;
  bottom: WindowEnvironmentRect;
}

/**
 * M12D keeps the three window responsibilities explicit. The policy is pure;
 * WindowEnvironment still owns the live window listeners and snapshots.
 */
export enum WindowShellResponsibility {
  EDGE_TO_EDGE_WINDOW = 'edge-to-edge-window',
  HDS_NAVIGATION_SAFE_AREA = 'hds-navigation-safe-area',
  SYSTEM_TITLE_AREA = 'system-title-area'
}

export interface ShellWindowPolicy {
  edgeToEdge: boolean;
  systemBarsVisible: boolean;
  freeformTitleAreaVisible: boolean;
  contentSafeAreaOwner: WindowShellResponsibility;
  titleAreaOwner: WindowShellResponsibility;
}

interface DensityUpdateObservation {
  density: number;
}

/**
 * Window inputs for responsive layout. WindowEnvironment remains a passive
 * snapshot owner; the Shell consumes only layout/safe-area responsibilities,
 * never page or business state.
 */
export interface WindowEnvironmentObservation {
  generation: number;
  listenerCount: number;
  windowRect: WindowEnvironmentRect;
  systemAvoidArea: WindowEnvironmentAvoidArea;
  navigationIndicatorAvoidArea: WindowEnvironmentAvoidArea;
  density: number;
  systemDensity: number;
  defaultDensity: number;
  customDensity: number;
  colorMode: number;
  direction: number;
  freeWindowMode: boolean;
  windowDecorHeight: number;
}

const EMPTY_RECT: WindowEnvironmentRect = { left: 0, top: 0, width: 0, height: 0 };
function copyRect(rect: window.Rect): WindowEnvironmentRect {
  return { left: rect.left, top: rect.top, width: rect.width, height: rect.height };
}

function copyAvoidArea(area: window.AvoidArea): WindowEnvironmentAvoidArea {
  return {
    left: copyRect(area.leftRect),
    top: copyRect(area.topRect),
    right: copyRect(area.rightRect),
    bottom: copyRect(area.bottomRect)
  };
}

function emptyAvoidArea(): WindowEnvironmentAvoidArea {
  return {
    left: copyEmptyRect(),
    top: copyEmptyRect(),
    right: copyEmptyRect(),
    bottom: copyEmptyRect()
  };
}

function copyEmptyRect(): WindowEnvironmentRect {
  return { left: EMPTY_RECT.left, top: EMPTY_RECT.top, width: EMPTY_RECT.width, height: EMPTY_RECT.height };
}

function copyEnvironmentRect(rect: WindowEnvironmentRect): WindowEnvironmentRect {
  return { left: rect.left, top: rect.top, width: rect.width, height: rect.height };
}

/**
 * The sole owner of Window/UIContext listeners. Its callbacks only copy the
 * values delivered by their own API; they do not query another API, perform
 * I/O, update AppStorage, or invoke feature/business code.
 */
export class WindowEnvironment {
  private mainWindow?: window.Window;
  private uiContext?: UIContext;
  private active: boolean = false;
  private generation: number = 0;
  private listenerCount: number = 0;
  private privacyModeApplied?: boolean = undefined;
  private windowSizeListenerRegistered: boolean = false;
  private avoidAreaListenerRegistered: boolean = false;
  private densityListenerRegistered: boolean = false;
  private freeWindowListenerRegistered: boolean = false;
  private policyChangeCallback?: () => void;
  private observation: WindowEnvironmentObservation = {
    generation: 0,
    listenerCount: 0,
    windowRect: copyEmptyRect(),
    systemAvoidArea: emptyAvoidArea(),
    navigationIndicatorAvoidArea: emptyAvoidArea(),
    density: 0,
    systemDensity: 0,
    defaultDensity: 0,
    customDensity: 0,
    colorMode: 0,
    direction: 0,
    freeWindowMode: false,
    windowDecorHeight: 0
  };

  static shellWindowPolicy(mainWindow?: window.Window): ShellWindowPolicy {
    let freeWindow: boolean = false;
    try {
      if (mainWindow !== undefined && typeof mainWindow.isInFreeWindowMode === 'function') {
        freeWindow = mainWindow.isInFreeWindowMode() === true;
      }
    } catch (_error) {
      freeWindow = false;
    }
    return {
      edgeToEdge: !freeWindow,
      systemBarsVisible: !freeWindow,
      freeformTitleAreaVisible: true,
      contentSafeAreaOwner: WindowShellResponsibility.HDS_NAVIGATION_SAFE_AREA,
      titleAreaOwner: WindowShellResponsibility.SYSTEM_TITLE_AREA
    };
  }

  private readonly onFreeWindowModeChange = (freeWindowMode: boolean): void => {
    if (!this.active) {
      return;
    }
    this.observation.freeWindowMode = freeWindowMode;
    this.observation.windowDecorHeight = this.readWindowDecorHeight(this.mainWindow);
    if (this.policyChangeCallback !== undefined) {
      this.policyChangeCallback();
    }
  };

  private readonly onWindowSizeChange = (size: window.Size): void => {
    if (!this.active) {
      return;
    }
    this.observation.windowRect = {
      left: this.observation.windowRect.left,
      top: this.observation.windowRect.top,
      width: size.width,
      height: size.height
    };
  };

  private readonly onAvoidAreaChange = (options: window.AvoidAreaOptions): void => {
    if (!this.active) {
      return;
    }
    if (options.type === window.AvoidAreaType.TYPE_SYSTEM) {
      this.observation.systemAvoidArea = copyAvoidArea(options.area);
    }
    if (options.type === window.AvoidAreaType.TYPE_NAVIGATION_INDICATOR) {
      this.observation.navigationIndicatorAvoidArea = copyAvoidArea(options.area);
    }
  };

  private readonly onDensityUpdate = (densityInfo: DensityUpdateObservation): void => {
    if (!this.active) {
      return;
    }
    this.observation.density = densityInfo.density;
  };

  attach(mainWindow: window.Window, configuration: Configuration, onPolicyChange?: () => void): void {
    if (this.active && this.mainWindow === mainWindow) {
      this.policyChangeCallback = onPolicyChange;
      this.updateConfiguration(configuration);
      return;
    }
    this.detach();
    let uiContext: UIContext;
    try {
      uiContext = mainWindow.getUIContext();
    } catch (error) {
      hilog.warn(DOMAIN, TAG, 'WindowEnvironment UI context unavailable. %{public}s',
        DiagnosticPrivacy.formatLogError(error as BusinessError));
      return;
    }
    this.mainWindow = mainWindow;
    this.uiContext = uiContext;
    this.policyChangeCallback = onPolicyChange;
    this.privacyModeApplied = undefined;
    this.active = true;
    this.generation += 1;
    this.observation.generation = this.generation;
    this.updateConfiguration(configuration);
    this.readInitialObservation(mainWindow);
    this.registerListeners(mainWindow, this.uiContext);
    this.logInitialObservation();
  }

  setPrivacyMode(enabled: boolean): void {
    const targetWindow = this.mainWindow;
    if (targetWindow === undefined || typeof targetWindow.setWindowPrivacyMode !== 'function') {
      return;
    }
    if (this.privacyModeApplied === enabled) {
      return;
    }
    this.privacyModeApplied = enabled;
    try {
      const pending = targetWindow.setWindowPrivacyMode(enabled);
      if (pending !== undefined && typeof pending.catch === 'function') {
        pending.catch((error: BusinessError) => {
          if (this.mainWindow === targetWindow && this.privacyModeApplied === enabled) {
            this.privacyModeApplied = undefined;
          }
          hilog.warn(DOMAIN, TAG, 'WindowEnvironment privacy mode update failed. %{public}s',
            DiagnosticPrivacy.formatLogError(error));
        });
      }
    } catch (error) {
      this.privacyModeApplied = undefined;
      hilog.warn(DOMAIN, TAG, 'WindowEnvironment privacy mode unavailable. %{public}s',
        DiagnosticPrivacy.formatLogError(error as BusinessError));
    }
  }

  updateConfiguration(configuration: Configuration): void {
    if (!this.active) {
      return;
    }
    this.observation.colorMode = configuration.colorMode ?? 0;
    this.observation.direction = configuration.direction ?? 0;
  }

  detach(): void {
    const registeredWindow = this.mainWindow;
    const registeredContext = this.uiContext;
    this.active = false;
    this.mainWindow = undefined;
    this.uiContext = undefined;
    this.policyChangeCallback = undefined;
    this.privacyModeApplied = undefined;
    if (registeredWindow !== undefined) {
      this.unregisterListeners(registeredWindow, registeredContext);
    }
    this.listenerCount = 0;
    this.observation.listenerCount = 0;
  }

  getObservation(): WindowEnvironmentObservation {
    return {
      generation: this.observation.generation,
      listenerCount: this.observation.listenerCount,
      windowRect: copyEnvironmentRect(this.observation.windowRect),
      systemAvoidArea: this.copyObservationAvoidArea(this.observation.systemAvoidArea),
      navigationIndicatorAvoidArea: this.copyObservationAvoidArea(this.observation.navigationIndicatorAvoidArea),
      density: this.observation.density,
      systemDensity: this.observation.systemDensity,
      defaultDensity: this.observation.defaultDensity,
      customDensity: this.observation.customDensity,
      colorMode: this.observation.colorMode,
      direction: this.observation.direction,
      freeWindowMode: this.observation.freeWindowMode,
      windowDecorHeight: this.observation.windowDecorHeight
    };
  }

  private readWindowDecorHeight(mainWindow?: window.Window): number {
    try {
      if (mainWindow !== undefined && typeof mainWindow.getWindowDecorHeight === 'function') {
        const height: number = mainWindow.getWindowDecorHeight();
        return Number.isFinite(height) && height > 0 ? height : 0;
      }
    } catch (_error) {
      // Decor height is unavailable before window decoration or on non-freeform windows.
    }
    return 0;
  }

  private readInitialObservation(mainWindow: window.Window): void {
    try {
      this.observation.windowRect = copyRect(mainWindow.getWindowProperties().windowRect);
      this.observation.systemAvoidArea = copyAvoidArea(
        mainWindow.getWindowAvoidArea(window.AvoidAreaType.TYPE_SYSTEM));
      this.observation.navigationIndicatorAvoidArea = copyAvoidArea(
        mainWindow.getWindowAvoidArea(window.AvoidAreaType.TYPE_NAVIGATION_INDICATOR));
      const densityInfo = mainWindow.getWindowDensityInfo();
      this.observation.systemDensity = densityInfo.systemDensity;
      this.observation.defaultDensity = densityInfo.defaultDensity;
      this.observation.customDensity = densityInfo.customDensity;
      this.observation.density = densityInfo.customDensity > 0
        ? densityInfo.customDensity : densityInfo.defaultDensity;
    } catch (error) {
      hilog.warn(DOMAIN, TAG, 'WindowEnvironment initial observation unavailable. %{public}s',
        DiagnosticPrivacy.formatLogError(error as BusinessError));
    }
    try {
      this.observation.freeWindowMode = typeof mainWindow.isInFreeWindowMode === 'function' &&
        mainWindow.isInFreeWindowMode() === true;
    } catch (_error) {
      this.observation.freeWindowMode = false;
    }
    this.observation.windowDecorHeight = this.readWindowDecorHeight(mainWindow);
  }

  private registerListeners(mainWindow: window.Window, uiContext: UIContext): void {
    try {
      mainWindow.on('windowSizeChange', this.onWindowSizeChange);
      this.windowSizeListenerRegistered = true;
      mainWindow.on('avoidAreaChange', this.onAvoidAreaChange);
      this.avoidAreaListenerRegistered = true;
      uiObserver.on('densityUpdate', uiContext, this.onDensityUpdate);
      this.densityListenerRegistered = true;
      this.listenerCount = 3;
      this.observation.listenerCount = this.listenerCount;
    } catch (error) {
      hilog.warn(DOMAIN, TAG, 'WindowEnvironment listener registration unavailable. %{public}s',
        DiagnosticPrivacy.formatLogError(error as BusinessError));
      this.unregisterListeners(mainWindow, uiContext);
      return;
    }
    try {
      mainWindow.on('freeWindowModeChange', this.onFreeWindowModeChange);
      this.freeWindowListenerRegistered = true;
    } catch (_error) {
      this.freeWindowListenerRegistered = false;
    }
  }

  private unregisterListeners(mainWindow: window.Window, uiContext?: UIContext): void {
    if (this.windowSizeListenerRegistered) {
      try {
        mainWindow.off('windowSizeChange', this.onWindowSizeChange);
      } catch (error) {
        this.logListenerCleanupError('windowSizeChange', error as BusinessError);
      }
      this.windowSizeListenerRegistered = false;
    }
    if (this.avoidAreaListenerRegistered) {
      try {
        mainWindow.off('avoidAreaChange', this.onAvoidAreaChange);
      } catch (error) {
        this.logListenerCleanupError('avoidAreaChange', error as BusinessError);
      }
      this.avoidAreaListenerRegistered = false;
    }
    if (this.densityListenerRegistered) {
      try {
        if (uiContext !== undefined) {
          uiObserver.off('densityUpdate', uiContext, this.onDensityUpdate);
        }
      } catch (error) {
        this.logListenerCleanupError('densityUpdate', error as BusinessError);
      }
      this.densityListenerRegistered = false;
    }
    if (this.freeWindowListenerRegistered) {
      try {
        mainWindow.off('freeWindowModeChange', this.onFreeWindowModeChange);
      } catch (error) {
        this.logListenerCleanupError('freeWindowModeChange', error as BusinessError);
      }
      this.freeWindowListenerRegistered = false;
    }
    this.listenerCount = 0;
    this.observation.listenerCount = 0;
  }

  private logListenerCleanupError(event: string, error: BusinessError): void {
    hilog.warn(DOMAIN, TAG, 'WindowEnvironment %{public}s listener cleanup unavailable. %{public}s',
      event, DiagnosticPrivacy.formatLogError(error));
  }

  private logInitialObservation(): void {
    const value = this.observation;
    hilog.info(DOMAIN, TAG,
      'WindowEnvironment active generation=%{public}d listeners=%{public}d rect=%{public}d,%{public}d,%{public}d,%{public}d systemTop=%{public}d navBottom=%{public}d density=%{public}.3f',
      value.generation, value.listenerCount, value.windowRect.left, value.windowRect.top,
      value.windowRect.width, value.windowRect.height, value.systemAvoidArea.top.height,
      value.navigationIndicatorAvoidArea.bottom.height, value.density);
  }

  private copyObservationAvoidArea(area: WindowEnvironmentAvoidArea): WindowEnvironmentAvoidArea {
    return {
      left: copyEnvironmentRect(area.left),
      top: copyEnvironmentRect(area.top),
      right: copyEnvironmentRect(area.right),
      bottom: copyEnvironmentRect(area.bottom)
    };
  }
}
