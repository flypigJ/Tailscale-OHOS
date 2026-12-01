import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import vm from 'node:vm';
import test from 'node:test';

const readRepo = rel => readFileSync(new URL('../' + rel, import.meta.url), 'utf8').replace(/\r\n/g, '\n');

function stripEts(text) {
  return stripTypeScriptTypes(
    text
      .replace(/^import\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
      .replace(/^import\s+(?:type\s+)?[\s\S]*?\bfrom\s+['"][^'"]+['"]\s*;?[ \t]*\r?$/gm, '')
      .replace(/^export\s+default\s+/gm, '')
      .replace(/^export\s+/gm, ''),
    { mode: 'transform' }
  );
}

test('module manifests declare phone, tablet, and 2in1 plus freeform window modes and min limits', () => {
  const entryModule = JSON.parse(readRepo('entry/src/main/module.json5')).module;
  const commonModule = JSON.parse(readRepo('common/src/main/module.json5')).module;
  assert.deepEqual(entryModule.deviceTypes, ['phone', 'tablet', '2in1']);
  assert.deepEqual(commonModule.deviceTypes, ['phone', 'tablet', '2in1']);
  const ability = entryModule.abilities.find(item => item.name === 'EntryAbility');
  assert.ok(ability);
  assert.deepEqual(ability.supportWindowMode, ['fullscreen', 'split', 'floating']);
  assert.equal(ability.minWindowWidth, 360);
  assert.equal(ability.minWindowHeight, 540);
});

test('CMakeLists prioritizes OHOS_ARCH native bridge headers with arm64-v8a fallback', () => {
  const cmake = readRepo('entry/src/main/cpp/CMakeLists.txt');
  const archLine = cmake.indexOf('native/go_bridge/dist/${OHOS_ARCH}');
  const arm64Line = cmake.indexOf('native/go_bridge/dist/arm64-v8a');
  assert.ok(archLine > 0 && arm64Line > archLine);
});

test('WindowEnvironment adapts edge-to-edge policy for freeform windows and dynamic mode changes', () => {
  const ctx = vm.createContext({
    window: { AvoidAreaType: { TYPE_SYSTEM: 0, TYPE_NAVIGATION_INDICATOR: 1 } },
    uiObserver: { on() {}, off() {} },
    hilog: { info() {}, warn() {}, error() {} }
  });
  vm.runInContext(
    `${stripEts(readRepo('entry/src/main/ets/services/DiagnosticPrivacy.ets'))}\n` +
    `${stripEts(readRepo('entry/src/main/ets/services/WindowEnvironment.ets'))}\n` +
    `globalThis.WindowEnvironment = WindowEnvironment;`,
    ctx
  );

  // Backward-compatible zero-arg check
  assert.deepEqual(
    {
      edgeToEdge: ctx.WindowEnvironment.shellWindowPolicy().edgeToEdge,
      systemBarsVisible: ctx.WindowEnvironment.shellWindowPolicy().systemBarsVisible
    },
    { edgeToEdge: true, systemBarsVisible: true }
  );

  let freeMode = true;
  let decorHeight = 40;
  const listeners = new Map();
  const mockWindow = {
    getUIContext: () => ({}),
    getWindowProperties: () => ({ windowRect: { left: 0, top: 0, width: 1280, height: 800 } }),
    getWindowAvoidArea: () => ({
      leftRect: { left: 0, top: 0, width: 0, height: 0 },
      topRect: { left: 0, top: 0, width: 0, height: 0 },
      rightRect: { left: 0, top: 0, width: 0, height: 0 },
      bottomRect: { left: 0, top: 0, width: 0, height: 0 }
    }),
    getWindowDensityInfo: () => ({ systemDensity: 1.5, defaultDensity: 1.5, customDensity: 0 }),
    isInFreeWindowMode: () => freeMode,
    getWindowDecorHeight: () => decorHeight,
    on: (type, cb) => { listeners.set(type, cb); },
    off: (type) => { listeners.delete(type); }
  };

  assert.equal(ctx.WindowEnvironment.shellWindowPolicy(mockWindow).edgeToEdge, false);
  assert.equal(ctx.WindowEnvironment.shellWindowPolicy(mockWindow).systemBarsVisible, false);

  let policyUpdates = 0;
  const env = new ctx.WindowEnvironment();
  env.attach(mockWindow, { colorMode: 0, direction: 0 }, () => { policyUpdates++; });
  let obs = env.getObservation();
  assert.equal(obs.freeWindowMode, true);
  assert.equal(obs.windowDecorHeight, 40);
  assert.equal(obs.listenerCount, 3);
  assert.ok(listeners.has('freeWindowModeChange'));

  freeMode = false;
  decorHeight = 0;
  listeners.get('freeWindowModeChange')(false);
  obs = env.getObservation();
  assert.equal(obs.freeWindowMode, false);
  assert.equal(obs.windowDecorHeight, 0);
  assert.equal(policyUpdates, 1);
  assert.equal(ctx.WindowEnvironment.shellWindowPolicy(mockWindow).edgeToEdge, true);

  env.detach();
  assert.equal(listeners.has('freeWindowModeChange'), false);
});

test('ResponsiveLayout computes tablet, 2-in-1, and PC breakpoints cleanly', () => {
  const ctx = vm.createContext({});
  vm.runInContext(
    `${stripEts(readRepo('entry/src/main/ets/components/ResponsiveLayout.ets'))}\n` +
    `globalThis.ResponsiveLayout = ResponsiveLayout;\nglobalThis.ResponsiveNavigationMode = ResponsiveNavigationMode;\n` +
    `globalThis.HomeContentLayout = HomeContentLayout;\nglobalThis.TransferContentLayout = TransferContentLayout;\n` +
    `globalThis.SettingsContentLayout = SettingsContentLayout;`,
    ctx
  );
  const R = ctx.ResponsiveLayout;

  // Phone portrait (360x780)
  assert.equal(R.homeNavigationMode(360, 780), ctx.ResponsiveNavigationMode.BOTTOM);
  assert.equal(R.pageBottomInset(360, 780, 30), 120);
  assert.equal(R.preferCenteredSheet(360), false);
  assert.equal(R.homeContentLayout(360), ctx.HomeContentLayout.SINGLE_COLUMN);
  assert.equal(R.taildriveGridColumns(360), 4);
  assert.equal(R.taildriveGridTemplate(360), '1fr 1fr 1fr 1fr');
  assert.equal(R.taildriveToolbarMaxWidth(360), 0);

  // Tablet portrait (680x960)
  assert.equal(R.homeNavigationMode(680, 960), ctx.ResponsiveNavigationMode.BOTTOM);
  assert.equal(R.pageBottomInset(680, 960, 30), 120);
  assert.equal(R.preferCenteredSheet(680), true);
  assert.equal(R.homeContentLayout(680), ctx.HomeContentLayout.SINGLE_COLUMN);
  assert.equal(R.taildriveGridColumns(680), 5);
  assert.equal(R.taildriveToolbarMaxWidth(680), 520);

  // Tablet landscape (1024x768) & 2-in-1 (1280x853)
  assert.equal(R.homeNavigationMode(1024, 768), ctx.ResponsiveNavigationMode.SIDE);
  assert.equal(R.pageBottomInset(1024, 768, 30), 24);
  assert.equal(R.preferCenteredSheet(1024), true);
  assert.equal(R.homeContentLayout(1024), ctx.HomeContentLayout.MASTER_DETAIL);
  assert.equal(R.transferContentLayout(1024), ctx.TransferContentLayout.SPLIT);
  assert.equal(R.settingsContentLayout(1024), ctx.SettingsContentLayout.TWO_COLUMN);
  assert.equal(R.taildriveGridColumns(1024), 6);
  assert.equal(R.taildriveGridColumns(1280), 8);

  // PC wide window (1600x1000)
  assert.equal(R.homeNavigationMode(1600, 1000), ctx.ResponsiveNavigationMode.SIDE);
  assert.equal(R.taildriveGridColumns(1600), 8);
  assert.equal(R.taildriveGridTemplate(1600), '1fr 1fr 1fr 1fr 1fr 1fr 1fr 1fr');
  assert.equal(R.SIDE_NAV_WIDTH, 96);
  assert.equal(R.DEFAULT_TWO_COLUMN_SETTINGS_PAGE, 'network');
  assert.equal(R.contentPaneWidth(360, 780), 360);
  assert.equal(R.contentPaneWidth(1600, 1000), 1504);
  assert.equal(R.centeredContentInset(1000, 1240, 40), 40);
  assert.equal(R.centeredContentInset(1504, 1240, 40), 172);
  assert.equal(R.useWideHomeHeader(839), false);
  assert.equal(R.useWideHomeHeader(840), true);
});

test('BridgeStatus wires WideTabs, Master-Detail, two-column Settings, centered sheets, hover, right-click, and safe shortcuts', () => {
  const bridge = readRepo('entry/src/main/ets/components/BridgeStatus.ets');
  assert.match(bridge, /if \(this\.isWideNavigation\(\)\) \{\s*this\.WideTabs\(\)\s*\} else \{\s*this\.MobileTabs\(\)\s*\}/);
  const wideTabs = bridge.slice(bridge.indexOf('  private WideTabs()'), bridge.indexOf('  @Builder\n  private UpdateChangelogContent()'));
  assert.match(wideTabs, /ForEach\(this\.visibleNavigationTabs\(\)/);
  assert.match(wideTabs, /\.barWidth\(ResponsiveLayout\.SIDE_NAV_WIDTH\)/);
  assert.match(wideTabs, /side_nav_translucent/);
  assert.match(wideTabs, /\.onSelected\(/);
  assert.match(wideTabs, /\.onChange\(/);
  assert.match(wideTabs, /ensureTwoColumnSettingsSelection/);

  const devicesPanel = bridge.slice(bridge.indexOf('  private DevicesPanel()'), bridge.indexOf('  @Builder\n  private ColorModeSettingsPanel()'));
  assert.match(devicesPanel, /this\.isExpandedLayout\(\) && this\.homePeers\(\)\.length > 0/);
  assert.match(devicesPanel, /ResponsiveLayout\.MASTER_PANEL_WIDTH/);
  assert.match(devicesPanel, /this\.ExpandedPeerDetailPane\(\)/);

  const settingsPage = bridge.slice(bridge.indexOf('  private SettingsPage()'), bridge.indexOf('  @Builder\n  private TransferPage()'));
  assert.match(settingsPage, /\.mode\(this\.isSettingsTwoColumnLayout\(\) \? NavigationMode\.Auto : NavigationMode\.Stack\)/);
  assert.match(settingsPage, /\.navBarWidthRange\(\{ minWidth: 300, maxWidth: 420 \}\)/);

  const sheets = bridge.slice(bridge.indexOf('  private RootSheetHosts()'), bridge.indexOf('  @Builder\n  private AppBackgroundImage('));
  assert.equal((sheets.match(/preferType:\s*this\.preferredSheetType\(\)/g) || []).length, 7);
  assert.doesNotMatch(sheets, /preferType:\s*SheetType\.BOTTOM/);

  const peerRow = bridge.slice(bridge.indexOf('  private PeerDeviceRow('), bridge.indexOf('  @Builder\n  private PeerSelectionRow('));
  assert.match(peerRow, /\.onHover\(/);
  assert.match(peerRow, /\.bindContextMenu\(this\.PeerContextMenu\(peer\),\s*ResponseType\.RightClick/);

  const shortcuts = bridge.slice(bridge.indexOf('  private KeyboardShortcutsHost()'), bridge.indexOf('\n  build()'));
  assert.match(shortcuts, /\.keyboardShortcut\('1', \[ModifierKey\.CTRL\]/);
  assert.match(shortcuts, /\.keyboardShortcut\('4', \[ModifierKey\.CTRL\]/);
  assert.match(shortcuts, /\.keyboardShortcut\(FunctionKey\.F5, \[\]/);
  assert.match(shortcuts, /\.keyboardShortcut\('r', \[ModifierKey\.CTRL\]/);
  assert.match(shortcuts, /\.keyboardShortcut\(',', \[ModifierKey\.CTRL\]/);
  assert.doesNotMatch(shortcuts, /\.keyboardShortcut\(['"][acvxACVX]['"]/);
});

test('Wide-screen Scroll alignment, Master-Detail selection, Two-Column Settings, and Headers adapt cleanly', () => {
  const bridge = readRepo('entry/src/main/ets/components/BridgeStatus.ets');
  const compactHeader = readRepo('entry/src/main/ets/components/CompactConnectedHomeHeader.ets');
  const legacyHeader = readRepo('entry/src/main/ets/components/LegacyConnectedHomeHeader.ets');
  const detailSheet = readRepo('entry/src/main/ets/components/DeviceDetailSheet.ets');
  const bgSettings = readRepo('entry/src/main/ets/components/BackgroundRunningSettings.ets');
  const featureGuide = readRepo('entry/src/main/ets/components/FeatureSetupGuide.ets');

  for (const name of ['HomeContent', 'TransferContent', 'SettingsContent',
    'SettingsAccountDetailContent', 'SettingsNetworkDetailContent',
    'SettingsAppearanceDetailContent', 'SettingsStorageDetailContent',
    'SettingsSecurityDetailContent', 'SettingsAboutDetailContent']) {
    const start = bridge.indexOf('  private ' + name + '()');
    const nextBuilder = bridge.indexOf('\n  @Builder', start + 1);
    const block = bridge.slice(start, nextBuilder > start ? nextBuilder : undefined);
    assert.match(block, /\.align\(Alignment\.Top\)/, name + ' Scroll horizontally centered');
    assert.doesNotMatch(block, /\.align\(Alignment\.TopStart\)/, name + ' must not pin left on wide displays');
  }
  assert.match(bgSettings, /\.align\(Alignment\.Top\)/);
  assert.doesNotMatch(bgSettings, /\.align\(Alignment\.TopStart\)/);
  assert.match(featureGuide, /\.align\(Alignment\.Top\)/);

  const expandedPane = bridge.slice(bridge.indexOf('  private ExpandedPeerDetailPane()'),
    bridge.indexOf('  @Builder\n  private DevicesPanel()'));
  assert.match(expandedPane, /embedded:\s*true/);
  assert.doesNotMatch(expandedPane, /\.height\(Math\.max\(480/);

  const applyPeersBlock = bridge.slice(bridge.indexOf('  private applyPeers('),
    bridge.indexOf('  aboutToAppear(): void'));
  assert.match(applyPeersBlock, /ensureExpandedSelectedPeer\(\)/);
  assert.match(bridge, /private orderedHomePeers\(\):[\s\S]*?homeOnlinePeers\(\)\.concat\(this\.homeOfflinePeers\(\)\)/);

  assert.match(bridge, /private ensureTwoColumnSettingsSelection\(\): void/);
  const openDetail = bridge.slice(bridge.indexOf('  private openSettingsDetail('),
    bridge.indexOf('  private settingsStorageTotalBytes('));
  assert.match(openDetail, /replacePath\(\{\s*name:\s*pageName\s*\},\s*false\)/);
  const categoryRow = bridge.slice(bridge.indexOf('  private SettingsCategoryRow('),
    bridge.indexOf('  @Builder\n  private SecuritySettingsPanel()'));
  assert.match(categoryRow, /surface_selected_subtle/);
  assert.match(categoryRow, /surface_hover/);
  assert.match(categoryRow, /\.onHover\(/);

  assert.match(compactHeader, /@Prop\s+wideLayout:\s*boolean\s*=\s*false/);
  assert.match(legacyHeader, /@Prop\s+wideLayout:\s*boolean\s*=\s*false/);
  assert.match(detailSheet, /@Prop\s+embedded:\s*boolean\s*=\s*false/);
  assert.match(bridge, /this\.isTransferSplitLayout\(\) \? 50 : 0/);
});

test('TaildriveBrowser wires responsive grids, toolbar width, centered sheets, right-click, hover, and file shortcuts', () => {
  const browser = readRepo('entry/src/main/ets/components/TaildriveBrowser.ets');
  const sheets = browser.slice(browser.indexOf('  private SheetHosts()'), browser.indexOf('  @Builder\n  private SelectionSearchSummary()'));
  assert.equal((sheets.match(/preferType:\s*this\.preferredSheetType\(\)/g) || []).length, 5);
  assert.doesNotMatch(sheets, /preferType:\s*SheetType\.BOTTOM/);

  assert.match(browser, /@Prop\s+wideNavigation:\s*boolean\s*=\s*false/);
  assert.match(browser, /\.padding\(\{\s*top:\s*this\.wideNavigation \? 0 : 16\s*\}\)/);
  assert.match(browser, /private contentHorizontalInset\(\): number/);
  assert.match(browser, /\.columnsTemplate\(ResponsiveLayout\.taildriveGridTemplate\(this\.browserWidth\)\)/);
  assert.match(browser, /\.columnEnd\(ResponsiveLayout\.taildriveGridColumns\(this\.browserWidth\) - 1\)/);
  assert.match(browser, /columns:\s*\{\s*xs:\s*2,\s*sm:\s*4,\s*md:\s*5,\s*lg:\s*6\s*\}/);

  const fileListRow = browser.slice(browser.indexOf('  private FileListRow('), browser.indexOf('  @Builder\n  private FileGridCell('));
  const fileGridCell = browser.slice(browser.indexOf('  private FileGridCell('), browser.indexOf('  @Builder\n  private EntryGroups('));
  for (const rowOrCell of [fileListRow, fileGridCell]) {
    assert.match(rowOrCell, /\.onHover\(/);
    assert.match(rowOrCell, /ResponseType\.LongPress/);
    assert.match(rowOrCell, /ResponseType\.RightClick/);
  }
  assert.doesNotMatch(fileGridCell, /\.border\(/);

  assert.match(browser, /ResponsiveLayout\.taildriveToolbarMaxWidth\(this\.browserWidth\)/);
  assert.match(browser, /\.keyboardShortcut\('f', \[ModifierKey\.CTRL\]/);
  assert.match(browser, /\.keyboardShortcut\(FunctionKey\.ESC, \[\]/);
  assert.match(browser, /\.keyboardShortcut\(FunctionKey\.DPAD_UP, \[ModifierKey\.ALT\]/);
  assert.match(browser, /@StorageLink\('taildriveRefreshRequest'\)/);
});
