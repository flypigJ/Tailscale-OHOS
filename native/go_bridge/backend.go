package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"tailscale.com/util/mesharcdiag"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	_ "tailscale.com/feature/taildrop"
	"tailscale.com/hostinfo"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/logtail"
	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/types/key"
	"tailscale.com/util/dnsname"
	"tailscaleohos.local/go_bridge/vpnroute"
)

func init() {
	logtail.Disable()
}

// Lock hierarchy: lifecycleMu -> (taildriveWarmMu | peerHostinfoMu | mu).
// Never acquire lifecycleMu while holding mu, taildriveWarmMu, or peerHostinfoMu.
type backendController struct {
	lifecycleMu            sync.Mutex
	mu                     sync.Mutex
	loginMu                sync.Mutex
	authKeyMu              sync.Mutex
	taildropMu             sync.Mutex
	taildriveMu            sync.Mutex
	taildriveWarmMu        sync.Mutex
	taildriveWarmAt        map[string]time.Time
	taildriveDAVReadyAt    map[string]time.Time
	peerHostinfoMu         sync.Mutex
	peerHostinfoGen        uint64
	peerHostinfo           map[key.NodePublic]cachedPeerHostinfo
	whoIsLookup            func(context.Context, key.NodePublic) (*apitype.WhoIsResponse, error)
	nowFn                  func() time.Time
	onStopBeforeLeaseClose func()
	server                 *tsnet.Server
	engineLease            *engineStateLease
	client                 *local.Client
	starting               bool
	startErr               string
	phase                  string
	externalTun            bool
	tunDevice              *harmonyTunDevice
	stateDir               string
	subnetRoutes           int
	generation             uint64
	dnsObservation         dnsConfigObservation
	dnsInput               dnsStartupInput
	dnsRuntime             *harmonyDNSConfigurator
	dnsUpdateMu            sync.Mutex
	cancelStart            context.CancelFunc
	taildropStop           context.CancelFunc
	taildropTask           taildropTransferSnapshot
	taildropWatchStop      context.CancelFunc
	taildropIncoming       []taildropIncomingFile
	taildriveStop          context.CancelFunc
	taildriveTask          taildriveTransferSnapshot
	meshArcDeviceSyncStop  context.CancelFunc
	memoryTrimStop         context.CancelFunc
	meshArcDeviceRefreshMu sync.Mutex
	meshArcDeviceStatuses  map[string]meshArcDeviceStatus
	meshArcDeviceFailures  map[string]int
	meshArcDeviceSyncReady bool
	meshArcReceiverStatus  meshArcReceiverStatus
	osVersion              string
	loginStarted           bool
	loginGeneration        uint64
	portForwardsMu         sync.Mutex
	portForwards           *portForwardManager
}

type harmonyHostinfoMetadata struct {
	osVersion string
	model     string
}

type cachedPeerHostinfo struct {
	osName      string
	osVersion   string
	deviceModel string
	negative    bool
	expiresAt   time.Time
}

const maxPeerHostinfoCacheEntries = 512

var (
	harmonyBackend        backendController
	hostinfoModelOnce     sync.Once
	activeHarmonyHostinfo atomic.Pointer[harmonyHostinfoMetadata]

	peerHostinfoCacheTTL = 5 * time.Minute
	peerHostinfoErrorTTL = 15 * time.Second
)

func updateActiveHarmonyHostinfo(osVersion, deviceModel string) string {
	trimmedModel := stripHuaweiBrand(deviceModel)
	hostinfo.SetOSVersion(osVersion)
	activeHarmonyHostinfo.Store(&harmonyHostinfoMetadata{
		osVersion: osVersion,
		model:     trimmedModel,
	})
	hostinfoModelOnce.Do(func() {
		hostinfo.RegisterHostinfoNewHook(func(info *tailcfg.Hostinfo) {
			if meta := activeHarmonyHostinfo.Load(); meta != nil {
				applyHarmonyHostinfo(info, meta.osVersion, meta.model)
			}
		})
	})
	return trimmedModel
}

type exitNodeChoice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Online   bool   `json:"online"`
	Selected bool   `json:"selected"`
}

type peerSummary struct {
	Key             string              `json:"key"`
	Name            string              `json:"name"`
	OS              string              `json:"os"`
	OSVersion       string              `json:"osVersion"`
	DeviceModel     string              `json:"deviceModel"`
	DeviceType      string              `json:"deviceType"`
	Addresses       []string            `json:"addresses"`
	Online          bool                `json:"online"`
	ExitNode        bool                `json:"exitNode"`
	KeyExpired      bool                `json:"keyExpired"`
	KeyExpiryUnixMS int64               `json:"keyExpiryUnixMs"`
	LocalSend       meshArcDeviceStatus `json:"localSend"`
}

type peerConnectivityResult struct {
	State        string `json:"state"`
	Reason       string `json:"reason"`
	Sent         int    `json:"sent"`
	Received     int    `json:"received"`
	LossPercent  int    `json:"lossPercent"`
	MinLatencyMS int    `json:"minLatencyMs"`
	AvgLatencyMS int    `json:"avgLatencyMs"`
	MaxLatencyMS int    `json:"maxLatencyMs"`
	PathType     string `json:"pathType"`
	LatencyMS    int    `json:"latencyMs"`
	RelayRegion  string `json:"relayRegion"`
}

type mediaServiceResult struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Version   string `json:"version,omitempty"`
	LatencyMS int    `json:"latencyMs,omitempty"`
}

type mediaProbeResult struct {
	State        string               `json:"state"`
	CheckedAt    int64                `json:"checkedAt"`
	Services     []mediaServiceResult `json:"services"`
	ErrorMessage string               `json:"errorMessage,omitempty"`
}

type publicMediaSystemInfo struct {
	ServerName  string `json:"ServerName"`
	Version     string `json:"Version"`
	ProductName string `json:"ProductName"`
	ID          string `json:"Id"`
}

type plexIdentity struct {
	XMLName           xml.Name `xml:"MediaContainer"`
	MachineIdentifier string   `xml:"machineIdentifier,attr"`
	Version           string   `xml:"version,attr"`
}

type accountSummary struct {
	DisplayName     string   `json:"displayName"`
	LoginName       string   `json:"loginName"`
	ProfilePicURL   string   `json:"profilePicURL"`
	TailnetName     string   `json:"tailnetName"`
	DeviceName      string   `json:"deviceName"`
	Addresses       []string `json:"addresses"`
	NeedsApproval   bool     `json:"needsApproval"`
	KeyExpired      bool     `json:"keyExpired"`
	KeyExpiryUnixMS int64    `json:"keyExpiryUnixMs"`
}

func keyExpiryUnixMS(expiry *time.Time) int64 {
	if expiry == nil || expiry.IsZero() {
		return 0
	}
	return expiry.UnixMilli()
}

func displayAddresses(addresses []netip.Addr) []string {
	result := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if address.IsValid() {
			result = append(result, address.String())
		}
	}
	return result
}

type networkPreferences struct {
	RouteAll               bool `json:"routeAll"`
	ExitNodeAllowLANAccess bool `json:"exitNodeAllowLANAccess"`
}

type backendSnapshot struct {
	Status          string                `json:"status"`
	ExitNodes       []exitNodeChoice      `json:"exitNodes"`
	Peers           []peerSummary         `json:"peers"`
	NetworkSettings networkPreferences    `json:"networkSettings"`
	Account         accountSummary        `json:"account"`
	Taildrop        taildropSnapshot      `json:"taildrop"`
	Taildrive       taildriveSnapshot     `json:"taildrive"`
	MeshArcReceiver meshArcReceiverStatus `json:"meshArcReceiver"`
}

type taildropTargetSummary struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	OS          string `json:"os"`
	OSVersion   string `json:"osVersion"`
	DeviceModel string `json:"deviceModel"`
	DeviceType  string `json:"deviceType"`
	Online      bool   `json:"online"`
}

type taildropSnapshot struct {
	State         string                       `json:"state"`
	Reason        string                       `json:"reason"`
	Targets       []taildropTargetSummary      `json:"targets"`
	IncomingFiles []taildropIncomingFile       `json:"incomingFiles"`
	WaitingFiles  []taildropWaitingFileSummary `json:"waitingFiles"`
	InboxReason   string                       `json:"inboxReason"`
	Transfer      taildropTransferSnapshot     `json:"transfer"`
}

type taildropIncomingFile struct {
	Name         string `json:"name"`
	DeclaredSize int64  `json:"declaredSize"`
	Received     int64  `json:"received"`
	StartedAtMs  int64  `json:"startedAtMs"`
}

type taildropWaitingFileSummary struct {
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	ReceivedAtMs int64  `json:"receivedAtMs"`
}

type taildropTransferSnapshot struct {
	RequestID   int64  `json:"requestId"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	TargetKey   string `json:"targetKey"`
	TargetName  string `json:"targetName"`
	FileName    string `json:"fileName"`
	FileIndex   int    `json:"fileIndex"`
	FileCount   int    `json:"fileCount"`
	FileBytes   int64  `json:"fileBytes"`
	FileSize    int64  `json:"fileSize"`
	BytesSent   int64  `json:"bytesSent"`
	TotalBytes  int64  `json:"totalBytes"`
	CompletedAt int64  `json:"completedAtMs"`
}

type taildropSendFile struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type taildropSendRequest struct {
	RequestID  int64              `json:"requestId"`
	TargetKey  string             `json:"targetKey"`
	OutboxRoot string             `json:"outboxRoot"`
	Files      []taildropSendFile `json:"files"`
}

type taildropReceiveRequest struct {
	RequestID int64  `json:"requestId"`
	Action    string `json:"action"`
	Name      string `json:"name"`
	InboxRoot string `json:"inboxRoot"`
	Path      string `json:"path"`
}

type taildropReceiveResult struct {
	RequestID int64  `json:"requestId"`
	Action    string `json:"action"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Path      string `json:"path"`
}

type validatedTaildropFile struct {
	Path string
	Name string
	Size int64
}

const (
	taildropSendMaxAttempts = 3
	taildropMaxSendFiles    = 100
)

var taildropSendStallTimeout = 90 * time.Second

type taildropProgressReader struct {
	reader io.Reader
	onRead func(int)
}

func (r *taildropProgressReader) Read(buffer []byte) (int, error) {
	read, err := r.reader.Read(buffer)
	if read > 0 {
		r.onRead(read)
	}
	return read, err
}

func runWithStallWatchdog(
	parent context.Context,
	stallTimeout time.Duration,
	fn func(ctx context.Context, touch func()) error,
) error {
	if stallTimeout <= 0 {
		return fn(parent, func() {})
	}
	attemptCtx, attemptCancel := context.WithCancel(parent)
	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	var stalled atomic.Bool

	var timerMu sync.Mutex
	stopped := false
	var timer *time.Timer
	var onTimer func()
	onTimer = func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		elapsed := time.Duration(time.Now().UnixNano() - lastProgress.Load())
		if elapsed >= stallTimeout {
			stalled.Store(true)
			attemptCancel()
			return
		}
		timer.Reset(stallTimeout - elapsed)
	}
	timerMu.Lock()
	timer = time.AfterFunc(stallTimeout, onTimer)
	timerMu.Unlock()

	defer func() {
		timerMu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
		attemptCancel()
	}()

	touch := func() {
		lastProgress.Store(time.Now().UnixNano())
	}
	err := fn(attemptCtx, touch)
	if err != nil && stalled.Load() && parent.Err() == nil {
		return fmt.Errorf("taildrop send stalled: %w", context.DeadlineExceeded)
	}
	return err
}

func (b *backendController) clearWarmAndPeerCaches() {
	b.taildriveWarmMu.Lock()
	b.taildriveWarmAt = nil
	b.taildriveDAVReadyAt = nil
	b.taildriveWarmMu.Unlock()

	b.peerHostinfoMu.Lock()
	b.peerHostinfoGen = 0
	b.peerHostinfo = nil
	b.peerHostinfoMu.Unlock()
}

func (b *backendController) start(stateDir, deviceModel, osVersion, controlURL string) string {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.mu.Lock()
	b.osVersion = strings.TrimSpace(osVersion)
	b.mu.Unlock()
	b.clearWarmAndPeerCaches()
	return b.startWithDeviceLocked(stateDir, deviceModel, controlURL, nil)
}

func (b *backendController) stop() string {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	mesharcdiag.Stop()
	b.cancelTaildropTransfer("disconnected")
	b.cancelTaildriveTransfer("disconnected")
	b.clearWarmAndPeerCaches()
	b.mu.Lock()
	server := b.server
	engineLease := b.engineLease
	b.engineLease = nil
	cancelStart := b.cancelStart
	cancelTaildropWatch := b.taildropWatchStop
	cancelMeshArcDeviceSync := b.meshArcDeviceSyncStop
	cancelMemoryTrim := b.memoryTrimStop
	b.generation++
	retiredGeneration := b.generation
	b.server = nil
	b.dnsObservation = dnsConfigObservation{}
	b.dnsRuntime = nil
	b.dnsInput.staged = false
	b.dnsInput.enabled = false
	b.dnsInput.resolvers = nil
	b.dnsInput.tailnetEnabled = false
	b.dnsInput.customResolvers = nil
	b.dnsInput.searchDomains = nil
	b.client = nil
	b.starting = false
	b.startErr = ""
	b.phase = "stopped"
	b.externalTun = false
	b.tunDevice = nil
	b.subnetRoutes = 0
	b.cancelStart = nil
	b.taildropWatchStop = nil
	b.meshArcDeviceSyncStop = nil
	b.memoryTrimStop = nil
	b.meshArcDeviceStatuses = nil
	b.meshArcDeviceFailures = nil
	b.meshArcDeviceSyncReady = false
	b.meshArcReceiverStatus = meshArcReceiverStatus{State: "idle"}
	b.taildropIncoming = nil
	onBeforeLeaseClose := b.onStopBeforeLeaseClose
	b.mu.Unlock()
	if engineLease != nil {
		defer engineLease.Close()
	}
	if cancelStart != nil {
		cancelStart()
	}
	if cancelTaildropWatch != nil {
		cancelTaildropWatch()
	}
	if cancelMeshArcDeviceSync != nil {
		cancelMeshArcDeviceSync()
	}
	if cancelMemoryTrim != nil {
		cancelMemoryTrim()
	}
	b.stopPortForwards(retiredGeneration)
	if server != nil {
		server.Close()
	}
	if onBeforeLeaseClose != nil {
		onBeforeLeaseClose()
	}
	if engineLease != nil {
		_ = engineLease.Close()
	}
	if server != nil {
		go guardGoroutine("backend.stopMemoryTrim", nil, func() {
			harmonyMemoryTrimmer.trimNow(true)
		})
	}
	return "OK | backend stopped"
}

// logout invalidates this node's current Tailscale login. The UI keeps this
// behind a destructive-action confirmation and only calls it while the system
// VPN is stopped, so the active LocalClient belongs to this process.
func (b *backendController) logout() string {
	b.mu.Lock()
	client := b.client
	stateDir := b.stateDir
	starting := b.starting
	generation := b.generation
	b.mu.Unlock()
	if client == nil || starting {
		return "FAILED | logout | backend not ready"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Logout(ctx); err != nil {
		return "FAILED | logout | request failed"
	}
	// An exit-node choice is account-specific and must not leak into a later
	// login, even if the new tailnet happens to contain the same stable node ID.
	if stateDir != "" {
		if err := os.Remove(filepath.Join(stateDir, exitNodeChoiceFile)); err != nil && !os.IsNotExist(err) {
			return "OK | logged out | local preference cleanup pending"
		}
	}
	b.clearInteractiveLoginStart(generation)
	return "OK | logged out"
}

func (b *backendController) startWithDevice(stateDir, deviceModel, controlURL string, device *harmonyTunDevice) string {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	return b.startWithDeviceLocked(stateDir, deviceModel, controlURL, device)
}

func (b *backendController) startWithDeviceLocked(
	stateDir, deviceModel, controlURL string, device *harmonyTunDevice,
) string {
	// This method consumes the adapted TUN, even when no server accepts it.
	// The original platform descriptor is owned by the caller, not this duplicate.
	normalizedControlURL, err := normalizeControlURL(controlURL)
	if err != nil {
		if device != nil {
			_ = device.Close()
		}
		return "FAILED | backend start | invalid control server"
	}
	profileStateDir := controlServerStateDir(stateDir, normalizedControlURL)
	b.mu.Lock()
	if b.server != nil || b.starting {
		b.mu.Unlock()
		if device != nil {
			_ = device.Close()
		}
		return b.status()
	}
	b.startErr = ""
	osVersion := b.osVersion
	b.mu.Unlock()

	// Run private state upgrade / fsync outside b.mu while serialized by lifecycleMu
	// so status() and snapshot() never stall on filesystem I/O.
	engineLease, err := prepareEngineStateUpgrade(profileStateDir)
	if err != nil {
		if device != nil {
			_ = device.Close()
		}
		return "FAILED | backend start | private state upgrade"
	}

	// The OpenHarmony Go port intentionally matches Linux build tags, but an
	// application process cannot use tailscaled's Linux socket marks/network
	// namespace bypass. Use the ordinary system dialer for control traffic.
	netns.SetEnabled(false)
	logtail.Disable()
	trimmedModel := updateActiveHarmonyHostinfo(osVersion, deviceModel)

	b.mu.Lock()
	if b.server != nil || b.starting {
		b.mu.Unlock()
		_ = engineLease.Close()
		if device != nil {
			_ = device.Close()
		}
		return b.status()
	}
	b.engineLease = engineLease
	b.generation++
	generation := b.generation
	b.resetDNSLocked()
	startContext, cancelStart := context.WithCancel(context.Background())
	server := &tsnet.Server{
		Port:       41641,
		Dir:        profileStateDir,
		Hostname:   harmonyHostname(trimmedModel),
		ControlURL: normalizedControlURL,
		Ephemeral:  false,
		UserLogf:   b.userLogf,
		Logf:       b.backendLogf,
	}
	b.dnsRuntime = nil
	if b.dnsInput.enabled {
		adapter := &harmonyDNSConfigurator{}
		var dnsErr error
		if len(b.dnsInput.customResolvers) > 0 {
			adapter.customResolvers = slices.Clone(b.dnsInput.customResolvers)
			adapter.customSearchDomains, dnsErr = validatedCustomSearchDomains(b.dnsInput.searchDomains)
		} else {
			dnsErr = adapter.replaceBase(b.dnsInput.resolvers)
		}
		if dnsErr != nil {
			b.engineLease = nil
			cancelStart()
			b.mu.Unlock()
			_ = engineLease.Close()
			if device != nil {
				_ = device.Close()
			}
			return "FAILED | backend start | DNS base unavailable"
		}
		b.dnsRuntime = adapter
		server.DNSOSConfigurator = adapter
	}
	// Assigning a nil *harmonyTunDevice directly to the tun.Device interface
	// creates a non-nil interface containing a nil pointer. wireguard-go then
	// starts its reader and calls Read on that nil receiver. Leave the interface
	// itself nil until a real HarmonyOS VPN descriptor or pending TUN has been created.
	if device == nil && b.dnsInput.staged {
		device = newPendingHarmonyTunDevice(1280)
	}
	if device != nil {
		server.Tun = device
	}
	b.server = server
	b.starting = true
	b.startErr = ""
	b.phase = "netns-disabled"
	b.externalTun = device != nil && device.isAttached()
	b.tunDevice = device
	b.stateDir = profileStateDir
	b.cancelStart = cancelStart
	b.meshArcReceiverStatus = meshArcReceiverStatus{State: "idle"}
	b.mu.Unlock()

	b.peerHostinfoMu.Lock()
	b.peerHostinfoGen = generation
	b.peerHostinfo = nil
	b.peerHostinfoMu.Unlock()

	go b.startAsync(server, profileStateDir, generation, startContext)
	if device != nil && device.isAttached() {
		return "OK | VPN backend starting | persistent private state"
	}
	return "OK | backend starting | persistent private state"
}

func (b *backendController) restartWithTun(
	stateDir, deviceModel, osVersion, controlURL string, fd int,
) string {
	tunFile, err := openHarmonyTunFile(fd)
	if err != nil {
		return "FAILED | VPN backend | TUN descriptor adaptation"
	}

	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.cancelTaildriveTransfer("vpn_restart")
	b.clearWarmAndPeerCaches()

	normalizedControlURL, urlErr := normalizeControlURL(controlURL)
	if urlErr == nil {
		profileStateDir := controlServerStateDir(stateDir, normalizedControlURL)
		b.mu.Lock()
		if b.server != nil && b.startErr == "" && b.stateDir == profileStateDir &&
			b.server.ControlURL == normalizedControlURL && b.tunDevice != nil && !b.tunDevice.isAttached() {
			if attachErr := b.tunDevice.attachFile(tunFile); attachErr == nil {
				b.osVersion = strings.TrimSpace(osVersion)
				updateActiveHarmonyHostinfo(b.osVersion, deviceModel)
				b.externalTun = true
				b.resetDNSLocked()
				starting := b.starting
				gen := b.generation
				b.mu.Unlock()
				b.peerHostinfoMu.Lock()
				b.peerHostinfoGen = gen
				b.peerHostinfo = nil
				b.peerHostinfoMu.Unlock()
				if starting {
					return "OK | VPN backend starting | persistent private state"
				}
				return b.status()
			}
		}
		b.mu.Unlock()
	}

	device := newHarmonyTunDeviceFromFile(tunFile, 1280)
	b.mu.Lock()
	b.osVersion = strings.TrimSpace(osVersion)
	oldServer := b.server
	oldEngineLease := b.engineLease
	b.engineLease = nil
	cancelStart := b.cancelStart
	cancelTaildropWatch := b.taildropWatchStop
	cancelMeshArcDeviceSync := b.meshArcDeviceSyncStop
	cancelMemoryTrim := b.memoryTrimStop
	b.generation++
	retiredGeneration := b.generation
	b.server = nil
	b.dnsObservation = dnsConfigObservation{}
	b.dnsRuntime = nil
	b.client = nil
	b.starting = false
	b.startErr = ""
	b.phase = "vpn-restart"
	b.externalTun = false
	b.tunDevice = nil
	b.cancelStart = nil
	b.taildropWatchStop = nil
	b.meshArcDeviceSyncStop = nil
	b.memoryTrimStop = nil
	b.meshArcDeviceStatuses = nil
	b.meshArcDeviceFailures = nil
	b.meshArcDeviceSyncReady = false
	b.meshArcReceiverStatus = meshArcReceiverStatus{State: "idle"}
	b.taildropIncoming = nil
	b.mu.Unlock()
	if oldEngineLease != nil {
		defer oldEngineLease.Close()
	}
	if cancelStart != nil {
		cancelStart()
	}
	if cancelTaildropWatch != nil {
		cancelTaildropWatch()
	}
	if cancelMeshArcDeviceSync != nil {
		cancelMeshArcDeviceSync()
	}
	if cancelMemoryTrim != nil {
		cancelMemoryTrim()
	}
	b.stopPortForwards(retiredGeneration)
	if oldServer != nil {
		oldServer.Close()
	}
	if oldEngineLease != nil {
		_ = oldEngineLease.Close()
	}
	if oldServer != nil {
		go guardGoroutine("backend.restartMemoryTrim", nil, func() {
			harmonyMemoryTrimmer.trimNow(false)
		})
	}
	return b.startWithDeviceLocked(stateDir, deviceModel, controlURL, device)
}

func normalizeControlURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || len(trimmed) > 2048 {
		return "", errors.New("empty control server")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("invalid control server")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed.String(), nil
}

func controlServerStateDir(baseDir, controlURL string) string {
	sum := sha256.Sum256([]byte(controlURL))
	return filepath.Join(baseDir, "control-"+hex.EncodeToString(sum[:8]))
}

func harmonyHostname(deviceModel string) string {
	hostname := dnsname.SanitizeHostname(stripHuaweiBrand(deviceModel))
	if hostname == "" || hostname == "default" {
		return "harmonyos-next"
	}
	return hostname
}

func stripHuaweiBrand(deviceName string) string {
	trimmed := strings.TrimSpace(deviceName)
	const brand = "huawei"
	if strings.EqualFold(trimmed, brand) {
		return ""
	}
	if len(trimmed) <= len(brand) || !strings.EqualFold(trimmed[:len(brand)], brand) {
		return trimmed
	}
	remainder := strings.TrimLeft(trimmed[len(brand):], " _-")
	if remainder == trimmed[len(brand):] || remainder == "" {
		return trimmed
	}
	return remainder
}

// vpnConfig returns the assigned node addresses and currently selected routes
// for in-process transfer to VpnExtensionAbility. Callers must not display or
// log this value.
func (b *backendController) vpnConfig() string {
	b.mu.Lock()
	server := b.server
	client := b.client
	starting := b.starting
	stateDir := b.stateDir
	generation := b.generation
	acceptDNS := b.dnsInput.tailnetEnabled
	b.mu.Unlock()
	if client == nil || starting {
		return "FAILED | VPN config | backend not ready"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := client.Status(ctx)
	if err != nil || status.BackendState != "Running" {
		return "FAILED | VPN config | backend not running"
	}
	prefs, err := client.GetPrefs(ctx)
	if err != nil || prefs == nil {
		return "FAILED | VPN config | preferences unavailable"
	}
	persistedExitNodeID, _ := readExitNodeChoice(stateDir)
	if persistedExitNodeID != "" && prefs.ExitNodeID != tailcfg.StableNodeID(persistedExitNodeID) {
		restoredPrefs, ok := b.trySyncPersistedExitNode(
			server, generation, client, stateDir, acceptDNS, status, persistedExitNodeID,
		)
		if !ok {
			return "FAILED | VPN config | exit node restore pending"
		}
		prefs = restoredPrefs
	}
	var v4, v6 netip.Addr
	for _, addr := range status.TailscaleIPs {
		if addr.Is4() {
			v4 = addr
		} else if addr.Is6() {
			v6 = addr
		}
	}
	if !v4.IsValid() {
		return "FAILED | VPN config | IPv4 address unavailable"
	}
	v6Text := ""
	if v6.IsValid() {
		v6Text = v6.String()
	}

	routes, subnetRoutes := vpnroute.Build(status, prefs)
	if persistedExitNodeID != "" && !vpnroute.Contains(routes, "0.0.0.0/0") {
		return "FAILED | VPN config | exit route unavailable"
	}
	b.mu.Lock()
	b.subnetRoutes = subnetRoutes
	b.mu.Unlock()
	return fmt.Sprintf("%s|%s|%s", v4.String(), v6Text, strings.Join(routes, ","))
}

// trySyncPersistedExitNode opportunistically reapplies a persisted exit-node
// selection when startup's bounded restore window expired before the exit node
// appeared in netmap status.
func (b *backendController) trySyncPersistedExitNode(
	server *tsnet.Server, generation uint64, client *local.Client,
	stateDir string, acceptDNS bool, status *ipnstate.Status, persistedExitNodeID string,
) (*ipn.Prefs, bool) {
	if status == nil || client == nil || persistedExitNodeID == "" {
		return nil, false
	}
	selectedID := tailcfg.StableNodeID(persistedExitNodeID)
	peerAvailable := false
	for _, peer := range status.Peer {
		if peer.ID == selectedID && peer.ExitNodeOption {
			peerAvailable = true
			break
		}
	}
	if !peerAvailable {
		return nil, false
	}
	b.mu.Lock()
	sameGeneration := b.server == server && b.generation == generation && b.client == client
	b.mu.Unlock()
	if !sameGeneration {
		return nil, false
	}
	settings, err := readNetworkPreferences(stateDir)
	if err != nil {
		settings = defaultNetworkPreferences()
	}
	maskedPrefs := &ipn.MaskedPrefs{
		Prefs: ipn.Prefs{
			RouteAll:               settings.RouteAll,
			CorpDNS:                acceptDNS,
			ExitNodeAllowLANAccess: settings.ExitNodeAllowLANAccess,
			ExitNodeID:             selectedID,
		},
		RouteAllSet:               true,
		CorpDNSSet:                true,
		ExitNodeAllowLANAccessSet: true,
		ExitNodeIDSet:             true,
	}
	requestContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	updatedPrefs, prefsErr := client.EditPrefs(requestContext, maskedPrefs)
	cancel()
	if prefsErr != nil || updatedPrefs == nil || updatedPrefs.ExitNodeID != selectedID {
		return nil, false
	}
	_ = writeNetworkPreferences(stateDir, settings)
	return updatedPrefs, true
}

// exitNodes returns the exit-node choices intended for direct rendering in the
// app UI. This contains tailnet identities, so callers must never log it.
func (b *backendController) exitNodes() string {
	b.mu.Lock()
	client := b.client
	stateDir := b.stateDir
	b.mu.Unlock()
	if client == nil {
		return "[]"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := client.Status(ctx)
	if err != nil || status.BackendState != "Running" {
		return "[]"
	}
	persistedID, _ := readExitNodeChoice(stateDir)
	choices := make([]exitNodeChoice, 0)
	for _, peer := range status.Peer {
		if !peer.ExitNodeOption {
			continue
		}
		name := strings.TrimSpace(peer.HostName)
		if name == "" {
			name = "Unnamed exit node"
		}
		if persistedID == "" && peer.ExitNode {
			if writeExitNodeChoice(stateDir, string(peer.ID)) == nil {
				persistedID = string(peer.ID)
			}
		}
		choices = append(choices, exitNodeChoice{
			ID:       string(peer.ID),
			Name:     name,
			Online:   peer.Online,
			Selected: peer.ExitNode || (persistedID != "" && string(peer.ID) == persistedID),
		})
	}
	sort.Slice(choices, func(i, j int) bool {
		return choices[i].Name < choices[j].Name
	})
	encoded, err := json.Marshal(choices)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

// peers returns display-only peer metadata and the Tailscale addresses the user
// explicitly sees in the device list. Keys, user identities, and control-plane
// details remain excluded.
func (b *backendController) peers() string {
	b.mu.Lock()
	client := b.client
	generation := b.generation
	localSendStatuses := b.meshArcDeviceStatusesSnapshotLocked()
	localSendStatusReady := b.meshArcDeviceSyncReady
	b.mu.Unlock()
	if client == nil {
		return "[]"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := client.Status(ctx)
	if err != nil || status.BackendState != "Running" {
		return "[]"
	}
	peers := b.buildPeerSummariesCached(ctx, generation, client, status, localSendStatuses, localSendStatusReady)
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].Online != peers[j].Online {
			return peers[i].Online
		}
		return peers[i].Name < peers[j].Name
	})
	encoded, err := json.Marshal(peers)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func peerStableKey(id tailcfg.StableNodeID) string {
	digest := sha256.Sum256([]byte(id))
	return fmt.Sprintf("peer-%x", digest[:8])
}

func classifyPeerDevice(osName, deviceModel string) string {
	osValue := strings.ToLower(strings.TrimSpace(osName))
	model := strings.ToLower(strings.TrimSpace(deviceModel))

	if containsAny(model, "mate x", "pocket", "magic v", "galaxy z fold", "galaxy z flip", "pixel fold", "foldable") {
		return "foldable"
	}
	// Match known laptop names before the generic "pad " tablet token (ThinkPad X1).
	if containsAny(model, "matebook", "macbook", "thinkpad", "notebook", "laptop", "chromebook") {
		return "laptop"
	}
	if containsAny(model, "ipad", "tablet", "matepad", "mediapad", "galaxy tab", "surface go", "surface pro", "pad ") ||
		strings.HasSuffix(model, " pad") {
		return "tablet"
	}
	if containsAny(model, "desktop", "imac", "mac mini", "mac studio", "workstation") {
		return "desktop"
	}

	if containsAny(osValue, "ios", "android", "harmony", "ohos") {
		return "phone"
	}
	if containsAny(osValue, "windows", "macos", "linux", "freebsd", "openbsd", "chromeos") {
		return "computer"
	}
	return "computer"
}

func containsAny(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.Contains(value, candidate) {
			return true
		}
	}
	return false
}

func applyHarmonyHostinfo(info *tailcfg.Hostinfo, osVersion, deviceModel string) {
	if info == nil {
		return
	}
	info.OS = "HarmonyOS"
	if trimmedVersion := strings.TrimSpace(osVersion); trimmedVersion != "" {
		info.OSVersion = trimmedVersion
	}
	if trimmedModel := strings.TrimSpace(deviceModel); trimmedModel != "" && trimmedModel != "default" {
		info.DeviceModel = trimmedModel
	}
}

// account returns the current user's display profile, human-readable device and
// tailnet names, and this node's Tailscale addresses. Stable IDs, node keys, and
// control-plane metadata are deliberately not exposed to the UI.
func (b *backendController) account() string {
	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if client == nil {
		return "{}"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := client.Status(ctx)
	if err != nil || status.BackendState != "Running" || status.Self == nil {
		return "{}"
	}

	account := buildAccountSummary(status)
	encoded, err := json.Marshal(account)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func (b *backendController) snapshot() string {
	return b.snapshotForDisplay(true)
}

// peerSnapshot excludes file-service queries so device discovery can publish
// independently of Taildrop targets, metadata and inbox timeouts.
func (b *backendController) peerSnapshot() string {
	return b.snapshotForDisplay(false)
}

func (b *backendController) snapshotForDisplay(includeFileServices bool) string {
	b.mu.Lock()
	client := b.client
	generation := b.generation
	starting := b.starting
	startErr := b.startErr
	phase := b.phase
	serverPresent := b.server != nil
	stateDir := b.stateDir
	localSendStatuses := b.meshArcDeviceStatusesSnapshotLocked()
	localSendStatusReady := b.meshArcDeviceSyncReady
	meshArcReceiver := b.meshArcReceiverStatus
	b.mu.Unlock()

	settings, err := readNetworkPreferences(stateDir)
	if err != nil {
		settings = defaultNetworkPreferences()
	}
	snapshot := backendSnapshot{
		ExitNodes:       []exitNodeChoice{},
		Peers:           []peerSummary{},
		NetworkSettings: settings,
		Account:         accountSummary{Addresses: []string{}},
		Taildrop: taildropSnapshot{
			State: "loading", Targets: []taildropTargetSummary{},
			IncomingFiles: b.taildropIncomingSnapshot(),
			WaitingFiles:  []taildropWaitingFileSummary{}, Transfer: b.taildropTransferSnapshot(),
		},
		Taildrive:       taildriveSnapshot{State: "loading", Transfer: b.taildriveTransferSnapshot()},
		MeshArcReceiver: meshArcReceiver,
	}
	switch {
	case startErr != "":
		snapshot.Status = fmt.Sprintf("FAILED | backend start | %s", startErr)
	case starting:
		snapshot.Status = fmt.Sprintf("OK | backend starting | phase=%s", phase)
	case client == nil && serverPresent:
		snapshot.Status = "OK | backend initialized | LocalClient pending"
	case client == nil:
		snapshot.Status = "STOPPED | backend not started"
	}
	if snapshot.Status != "" {
		return marshalBackendSnapshot(snapshot)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, statusErr := client.Status(ctx)
	if statusErr != nil {
		snapshot.Status = fmt.Sprintf("FAILED | backend status | %v", statusErr)
		return marshalBackendSnapshot(snapshot)
	}
	prefs, prefsErr := client.GetPrefs(ctx)
	snapshot.Status = b.formatRunningStatus(status, prefs, prefsErr)
	snapshot.Account = buildAccountSummary(status)
	if status.BackendState != "Running" {
		snapshot.Taildrop.State = "disconnected"
		snapshot.Taildrive.State = "disconnected"
		return marshalBackendSnapshot(snapshot)
	}

	snapshot.ExitNodes = buildExitNodeChoices(status, stateDir)
	metadataCtx, metadataCancel := context.WithTimeout(context.Background(), 2*time.Second)
	snapshot.Peers = b.buildPeerSummariesCached(metadataCtx, generation, client, status, localSendStatuses,
		localSendStatusReady)
	metadataCancel()
	if includeFileServices {
		snapshot.Taildrop = b.buildTaildropSnapshotCached(generation, client, b.taildropTransferSnapshot(), b.taildropIncomingSnapshot())
	}
	snapshot.Taildrive = taildriveSnapshot{State: "ready", Transfer: b.taildriveTransferSnapshot()}
	if prefsErr == nil && prefs != nil {
		snapshot.NetworkSettings = networkPreferences{
			RouteAll:               prefs.RouteAll,
			ExitNodeAllowLANAccess: prefs.ExitNodeAllowLANAccess,
		}
	}
	return marshalBackendSnapshot(snapshot)
}

func buildTaildropSnapshot(
	client *local.Client, transfer taildropTransferSnapshot, incoming []taildropIncomingFile,
) taildropSnapshot {
	return buildTaildropSnapshotWithResolver(client, transfer, incoming, func(
		ctx context.Context, peerKey key.NodePublic, osName, osVersion, deviceModel string,
	) (string, string, string) {
		return mergePeerHostinfo(ctx, client, peerKey, osName, osVersion, deviceModel)
	})
}

func (b *backendController) buildTaildropSnapshotCached(
	generation uint64, client *local.Client, transfer taildropTransferSnapshot, incoming []taildropIncomingFile,
) taildropSnapshot {
	return buildTaildropSnapshotWithResolver(client, transfer, incoming, func(
		ctx context.Context, peerKey key.NodePublic, osName, osVersion, deviceModel string,
	) (string, string, string) {
		return b.resolvePeerHostinfo(ctx, generation, client, peerKey, osName, osVersion, deviceModel)
	})
}

func buildTaildropSnapshotWithResolver(
	client *local.Client,
	transfer taildropTransferSnapshot,
	incoming []taildropIncomingFile,
	resolveHostinfo peerHostinfoResolverFunc,
) taildropSnapshot {
	snapshot := taildropSnapshot{
		State: "ready", Targets: []taildropTargetSummary{},
		IncomingFiles: incoming, WaitingFiles: []taildropWaitingFileSummary{}, Transfer: transfer,
	}
	targetCtx, targetCancel := context.WithTimeout(context.Background(), 2*time.Second)
	targets, err := client.FileTargets(targetCtx)
	targetCancel()
	if err != nil {
		snapshot.State = "unavailable"
		if strings.Contains(strings.ToLower(err.Error()), "file sharing not enabled") {
			snapshot.State = "disabled"
			snapshot.Reason = "admin_disabled"
		} else {
			snapshot.Reason = "query_failed"
		}
		return snapshot
	}
	metadataCtx, metadataCancel := context.WithTimeout(context.Background(), 2*time.Second)
	snapshot.Targets = summarizeTaildropTargetsWithResolver(metadataCtx, targets, resolveHostinfo)
	metadataCancel()
	inboxCtx, inboxCancel := context.WithTimeout(context.Background(), 2*time.Second)
	waitingFiles, err := client.WaitingFiles(inboxCtx)
	inboxCancel()
	if err != nil {
		snapshot.InboxReason = "query_failed"
		return snapshot
	}
	snapshot.WaitingFiles = summarizeTaildropWaitingFiles(waitingFiles)
	return snapshot
}

func summarizeTaildropWaitingFiles(files []apitype.WaitingFile) []taildropWaitingFileSummary {
	summaries := make([]taildropWaitingFileSummary, 0, len(files))
	for _, file := range files {
		if !validTaildropBaseName(file.Name) || file.Size < 0 {
			continue
		}
		summaries = append(summaries, taildropWaitingFileSummary{
			Name: file.Name, Size: file.Size, ReceivedAtMs: file.ReceivedAtMs,
		})
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].ReceivedAtMs != summaries[j].ReceivedAtMs {
			return summaries[i].ReceivedAtMs > summaries[j].ReceivedAtMs
		}
		return strings.ToLower(summaries[i].Name) < strings.ToLower(summaries[j].Name)
	})
	return summaries
}

type peerHostinfoResolverFunc func(
	ctx context.Context, peerKey key.NodePublic, osName, osVersion, deviceModel string,
) (string, string, string)

func summarizeTaildropTargets(
	ctx context.Context, client *local.Client, targets []apitype.FileTarget,
) []taildropTargetSummary {
	return summarizeTaildropTargetsWithResolver(ctx, targets, func(
		callCtx context.Context, peerKey key.NodePublic, osName, osVersion, deviceModel string,
	) (string, string, string) {
		return mergePeerHostinfo(callCtx, client, peerKey, osName, osVersion, deviceModel)
	})
}

func summarizeTaildropTargetsWithResolver(
	ctx context.Context, targets []apitype.FileTarget, resolveHostinfo peerHostinfoResolverFunc,
) []taildropTargetSummary {
	summaries := make([]taildropTargetSummary, 0, len(targets))
	for _, target := range targets {
		if target.Node == nil || target.Node.StableID.IsZero() {
			continue
		}
		name := strings.TrimSuffix(target.Node.DisplayName(true), ".")
		if name == "" {
			name = strings.TrimSuffix(target.Node.Name, ".")
		}
		if name == "" {
			name = "Unnamed device"
		}
		online := target.Node.Online != nil && *target.Node.Online
		osName, osVersion, deviceModel := resolveHostinfo(
			ctx, target.Node.Key, target.Node.Hostinfo.OS(),
			target.Node.Hostinfo.OSVersion(), target.Node.Hostinfo.DeviceModel())
		summaries = append(summaries, taildropTargetSummary{
			Key:         peerStableKey(target.Node.StableID),
			Name:        name,
			OS:          osName,
			OSVersion:   osVersion,
			DeviceModel: deviceModel,
			DeviceType:  classifyPeerDevice(osName, deviceModel),
			Online:      online,
		})
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].Online != summaries[j].Online {
			return summaries[i].Online
		}
		return summaries[i].Name < summaries[j].Name
	})
	return summaries
}

func (b *backendController) taildropTransferSnapshot() taildropTransferSnapshot {
	b.taildropMu.Lock()
	defer b.taildropMu.Unlock()
	snapshot := b.taildropTask
	if snapshot.State == "" {
		snapshot.State = "idle"
	}
	return snapshot
}

func (b *backendController) taildropIncomingSnapshot() []taildropIncomingFile {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]taildropIncomingFile{}, b.taildropIncoming...)
}

// taildropIncomingSnapshotJSON reads only the in-memory IPN-bus state. It is
// intentionally separate from snapshot(), whose target and inbox calls may
// wait on the network for several seconds.
func (b *backendController) taildropIncomingSnapshotJSON() string {
	encoded, err := json.Marshal(b.taildropIncomingSnapshot())
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func (b *backendController) startTaildropIncomingWatch(
	server *tsnet.Server, generation uint64, client *local.Client,
) {
	watchContext, cancel := context.WithCancel(context.Background())
	b.mu.Lock()
	if b.server != server || b.generation != generation {
		b.mu.Unlock()
		cancel()
		return
	}
	previousCancel := b.taildropWatchStop
	b.taildropWatchStop = cancel
	b.taildropIncoming = []taildropIncomingFile{}
	b.mu.Unlock()
	if previousCancel != nil {
		previousCancel()
	}

	go func() {
		guardGoroutine("backend.watchTaildropIncomingFiles", nil, func() {
			b.watchTaildropIncomingFiles(watchContext, server, generation, client)
		})
	}()
}

func (b *backendController) watchTaildropIncomingFiles(
	watchContext context.Context, server *tsnet.Server, generation uint64, client *local.Client,
) {
	for watchContext.Err() == nil {
		watcher, err := client.WatchIPNBus(watchContext,
			ipn.NotifyInitialState|ipn.NotifyNoPrivateKeys)
		if err != nil {
			if !waitForTaildropRetry(watchContext, time.Second) {
				return
			}
			continue
		}
		for watchContext.Err() == nil {
			notify, nextErr := watcher.Next()
			if nextErr != nil {
				break
			}
			if notify.IncomingFiles != nil {
				b.updateTaildropIncomingFiles(server, generation, notify.IncomingFiles)
			}
		}
		_ = watcher.Close()
		if !waitForTaildropRetry(watchContext, 250*time.Millisecond) {
			return
		}
	}
}

func (b *backendController) updateTaildropIncomingFiles(
	server *tsnet.Server, generation uint64, files []ipn.PartialFile,
) {
	summaries := make([]taildropIncomingFile, 0, len(files))
	for _, file := range files {
		if !validTaildropBaseName(file.Name) || file.DeclaredSize < -1 || file.Received < 0 {
			continue
		}
		summaries = append(summaries, taildropIncomingFile{
			Name:         file.Name,
			DeclaredSize: file.DeclaredSize,
			Received:     file.Received,
			StartedAtMs:  file.Started.UnixMilli(),
		})
	}
	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].StartedAtMs < summaries[j].StartedAtMs
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.server != server || b.generation != generation {
		return
	}
	b.taildropIncoming = summaries
}

func (b *backendController) taildropSend(requestText string) string {
	var request taildropSendRequest
	if err := json.Unmarshal([]byte(requestText), &request); err != nil {
		return marshalTaildropTransfer(taildropTransferSnapshot{State: "failed", Reason: "invalid_request"})
	}
	files, totalBytes, err := validateTaildropSendRequest(request)
	if err != nil {
		failed := taildropTransferSnapshot{
			RequestID: request.RequestID, State: "failed", Reason: "invalid_request",
			TargetKey: request.TargetKey, FileCount: len(request.Files), CompletedAt: time.Now().UnixMilli(),
		}
		b.replaceTaildropTransfer(failed)
		return marshalTaildropTransfer(failed)
	}

	b.mu.Lock()
	client := b.client
	starting := b.starting
	b.mu.Unlock()
	if client == nil || starting {
		failed := taildropTransferSnapshot{
			RequestID: request.RequestID, State: "failed", Reason: "backend_unavailable",
			TargetKey: request.TargetKey, FileCount: len(files), TotalBytes: totalBytes,
			CompletedAt: time.Now().UnixMilli(),
		}
		b.replaceTaildropTransfer(failed)
		return marshalTaildropTransfer(failed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queued := taildropTransferSnapshot{
		RequestID: request.RequestID, State: "queued", TargetKey: request.TargetKey,
		FileCount: len(files), TotalBytes: totalBytes,
	}
	b.taildropMu.Lock()
	if b.taildropTask.State == "queued" || b.taildropTask.State == "sending" {
		b.taildropMu.Unlock()
		cancel()
		queued.State = "failed"
		queued.Reason = "busy"
		queued.CompletedAt = time.Now().UnixMilli()
		return marshalTaildropTransfer(queued)
	}
	b.taildropTask = queued
	b.taildropStop = cancel
	b.taildropMu.Unlock()

	lookupCtx, lookupCancel := context.WithTimeout(ctx, 5*time.Second)
	targetID, targetName, lookupErr := resolveTaildropTarget(lookupCtx, client, request.TargetKey)
	lookupCancel()
	if lookupErr != nil {
		return marshalTaildropTransfer(b.finishTaildropTransfer(
			request.RequestID, "failed", classifyTaildropSendError(lookupErr)))
	}
	b.updateTaildropTransfer(request.RequestID, func(snapshot *taildropTransferSnapshot) {
		snapshot.TargetName = targetName
	})
	var completedBytes int64
	for index, file := range files {
		if err := ctx.Err(); err != nil {
			return marshalTaildropTransfer(b.finishTaildropTransfer(
				request.RequestID, "failed", classifyTaildropSendError(err)))
		}
		var pushErr error
		for attempt := 1; attempt <= taildropSendMaxAttempts; attempt++ {
			if attempt > 1 {
				if !waitForTaildropRetry(ctx, time.Duration(attempt-1)*500*time.Millisecond) {
					pushErr = ctx.Err()
					break
				}
			}

			handle, openErr := os.Open(file.Path)
			if openErr != nil {
				return marshalTaildropTransfer(b.finishTaildropTransfer(
					request.RequestID, "failed", "file_unavailable"))
			}
			info, statErr := handle.Stat()
			if statErr != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
				handle.Close()
				return marshalTaildropTransfer(b.finishTaildropTransfer(
					request.RequestID, "failed", "file_changed"))
			}

			b.updateTaildropTransfer(request.RequestID, func(snapshot *taildropTransferSnapshot) {
				snapshot.State = "sending"
				snapshot.FileName = file.Name
				snapshot.FileIndex = index + 1
				snapshot.FileBytes = 0
				snapshot.FileSize = file.Size
				snapshot.BytesSent = completedBytes
			})
			pushErr = runWithStallWatchdog(ctx, taildropSendStallTimeout, func(attemptCtx context.Context, touch func()) error {
				progressReader := &taildropProgressReader{
					reader: handle,
					onRead: func(read int) {
						touch()
						b.updateTaildropTransfer(request.RequestID, func(snapshot *taildropTransferSnapshot) {
							snapshot.FileBytes += int64(read)
							snapshot.BytesSent = completedBytes + snapshot.FileBytes
						})
					},
				}
				return client.PushFile(attemptCtx, targetID, file.Size, file.Name, progressReader)
			})
			closeErr := handle.Close()
			if pushErr == nil && closeErr != nil {
				pushErr = closeErr
			}
			if pushErr == nil || !isTransientTaildropSendError(pushErr) {
				break
			}
		}
		if pushErr != nil {
			return marshalTaildropTransfer(b.finishTaildropTransfer(
				request.RequestID, "failed", classifyTaildropSendError(pushErr)))
		}
		completedBytes += file.Size
		b.updateTaildropTransfer(request.RequestID, func(snapshot *taildropTransferSnapshot) {
			snapshot.FileBytes = file.Size
			snapshot.BytesSent = completedBytes
		})
	}

	return marshalTaildropTransfer(b.finishTaildropTransfer(request.RequestID, "completed", ""))
}

func (b *backendController) taildropCancel() string {
	b.cancelTaildropTransfer("cancelled")
	return marshalTaildropTransfer(b.taildropTransferSnapshot())
}

func (b *backendController) taildropReceive(requestText string) string {
	var request taildropReceiveRequest
	if err := json.Unmarshal([]byte(requestText), &request); err != nil {
		return marshalTaildropReceive(taildropReceiveResult{State: "failed", Reason: "invalid_request"})
	}
	result := taildropReceiveResult{
		RequestID: request.RequestID, Action: request.Action, State: "failed", Name: request.Name,
	}
	if err := validateTaildropReceiveRequest(request); err != nil {
		result.Reason = "invalid_request"
		return marshalTaildropReceive(result)
	}

	b.mu.Lock()
	client := b.client
	starting := b.starting
	b.mu.Unlock()
	if client == nil || starting {
		result.Reason = "backend_unavailable"
		return marshalTaildropReceive(result)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if request.Action == "clear" {
		listCtx, listCancel := context.WithTimeout(ctx, 10*time.Second)
		waitingFiles, err := client.WaitingFiles(listCtx)
		listCancel()
		if err != nil {
			result.Reason = classifyTaildropReceiveError(err)
			return marshalTaildropReceive(result)
		}
		for _, file := range waitingFiles {
			deleteCtx, deleteCancel := context.WithTimeout(ctx, 10*time.Second)
			err = client.DeleteWaitingFile(deleteCtx, file.Name)
			deleteCancel()
			if err != nil {
				result.Reason = classifyTaildropReceiveError(err)
				return marshalTaildropReceive(result)
			}
		}
		result.State = "completed"
		result.Size = int64(len(waitingFiles))
		return marshalTaildropReceive(result)
	}
	if request.Action == "delete" {
		deleteCtx, deleteCancel := context.WithTimeout(ctx, 10*time.Second)
		err := client.DeleteWaitingFile(deleteCtx, request.Name)
		deleteCancel()
		if err != nil {
			result.Reason = classifyTaildropReceiveError(err)
			return marshalTaildropReceive(result)
		}
		result.State = "completed"
		return marshalTaildropReceive(result)
	}

	reader, size, err := client.GetWaitingFile(ctx, request.Name)
	if err != nil {
		result.Reason = classifyTaildropReceiveError(err)
		return marshalTaildropReceive(result)
	}
	defer reader.Close()
	if size < 0 {
		result.Reason = "invalid_result"
		return marshalTaildropReceive(result)
	}
	if err := stageTaildropWaitingFile(reader, size, request.InboxRoot, request.Path); err != nil {
		result.Reason = classifyTaildropReceiveError(err)
		b.schedulePostTransferMemoryTrim()
		return marshalTaildropReceive(result)
	}
	result.State = "staged"
	result.Size = size
	result.Path = request.Path
	b.schedulePostTransferMemoryTrim()
	return marshalTaildropReceive(result)
}

func validateTaildropReceiveRequest(request taildropReceiveRequest) error {
	if request.RequestID <= 0 ||
		(request.Action != "stage" && request.Action != "delete" && request.Action != "clear") {
		return errors.New("invalid receive request metadata")
	}
	if request.Action == "clear" {
		if request.Name != "" || request.InboxRoot != "" || request.Path != "" {
			return errors.New("clear request contains file metadata")
		}
		return nil
	}
	if !validTaildropBaseName(request.Name) {
		return errors.New("invalid receive file name")
	}
	if request.Action == "delete" {
		if request.InboxRoot != "" || request.Path != "" {
			return errors.New("delete request contains a staging path")
		}
		return nil
	}
	if !filepath.IsAbs(request.InboxRoot) || !filepath.IsAbs(request.Path) {
		return errors.New("staging path is not absolute")
	}
	wantPath := filepath.Join(filepath.Clean(request.InboxRoot), fmt.Sprintf("%d.taildrop", request.RequestID))
	if filepath.Clean(request.Path) != wantPath {
		return errors.New("unexpected staging path")
	}
	return nil
}

func validTaildropBaseName(name string) bool {
	return name != "" && len(name) <= 255 && name == filepath.Base(name) && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\\") && !strings.ContainsRune(name, '\x00')
}

func stageTaildropWaitingFile(reader io.Reader, size int64, rootPath, destinationPath string) (returnErr error) {
	root, err := filepath.EvalSymlinks(filepath.Clean(rootPath))
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(filepath.Clean(destinationPath)))
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, parent)
	if err != nil || (relative != "." && (relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)))) {
		return errors.New("staging file outside inbox")
	}
	if _, err := os.Lstat(destinationPath); err == nil || !errors.Is(err, os.ErrNotExist) {
		return errors.New("staging file already exists")
	}
	temporaryPath := destinationPath + ".tmp"
	file, err := os.OpenFile(temporaryPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			if closeErr := file.Close(); returnErr == nil && closeErr != nil {
				returnErr = closeErr
			}
		}
		if returnErr != nil {
			_ = os.Remove(temporaryPath)
		}
	}()
	written, err := io.Copy(file, reader)
	if err != nil {
		return err
	}
	if written != size {
		return fmt.Errorf("received size mismatch: got %d, want %d", written, size)
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	closed = true
	if err := os.Rename(temporaryPath, destinationPath); err != nil {
		return err
	}
	return nil
}

func validateTaildropSendRequest(request taildropSendRequest) ([]validatedTaildropFile, int64, error) {
	if request.RequestID <= 0 || !validPeerKey(request.TargetKey) ||
		len(request.Files) == 0 || len(request.Files) > taildropMaxSendFiles || !filepath.IsAbs(request.OutboxRoot) {
		return nil, 0, errors.New("invalid request metadata")
	}
	root, err := filepath.EvalSymlinks(filepath.Clean(request.OutboxRoot))
	if err != nil {
		return nil, 0, err
	}
	validated := make([]validatedTaildropFile, 0, len(request.Files))
	var totalBytes int64
	for _, file := range request.Files {
		if file.Name == "" || len(file.Name) > 255 || file.Name != filepath.Base(file.Name) ||
			file.Name == "." || file.Name == ".." || strings.ContainsRune(file.Name, '\x00') {
			return nil, 0, errors.New("invalid file name")
		}
		cleanPath := filepath.Clean(file.Path)
		resolvedPath, resolveErr := filepath.EvalSymlinks(cleanPath)
		if resolveErr != nil {
			return nil, 0, resolveErr
		}
		relative, relErr := filepath.Rel(root, resolvedPath)
		if relErr != nil || relative == "." || relative == ".." ||
			strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil, 0, errors.New("file outside outbox")
		}
		info, statErr := os.Stat(resolvedPath)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() != file.Size {
			return nil, 0, errors.New("invalid file")
		}
		if info.Size() > (1<<63-1)-totalBytes {
			return nil, 0, errors.New("transfer too large")
		}
		totalBytes += info.Size()
		validated = append(validated, validatedTaildropFile{
			Path: resolvedPath, Name: file.Name, Size: info.Size(),
		})
	}
	return validated, totalBytes, nil
}

func validPeerKey(key string) bool {
	if len(key) != len("peer-")+16 || !strings.HasPrefix(key, "peer-") {
		return false
	}
	for _, digit := range key[len("peer-"):] {
		if !strings.ContainsRune("0123456789abcdef", digit) {
			return false
		}
	}
	return true
}

func resolveTaildropTarget(
	ctx context.Context, client *local.Client, targetKey string,
) (tailcfg.StableNodeID, string, error) {
	targets, err := client.FileTargets(ctx)
	if err != nil {
		return "", "", err
	}
	for _, target := range targets {
		if target.Node == nil || target.Node.StableID.IsZero() || peerStableKey(target.Node.StableID) != targetKey {
			continue
		}
		name := strings.TrimSuffix(target.Node.DisplayName(true), ".")
		if name == "" {
			name = strings.TrimSuffix(target.Node.Name, ".")
		}
		return target.Node.StableID, name, nil
	}
	return "", "", errors.New("target not found")
}

func waitForTaildropRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (b *backendController) replaceTaildropTransfer(snapshot taildropTransferSnapshot) {
	b.taildropMu.Lock()
	b.taildropTask = snapshot
	b.taildropMu.Unlock()
}

func (b *backendController) updateTaildropTransfer(
	requestID int64, update func(*taildropTransferSnapshot),
) {
	b.taildropMu.Lock()
	defer b.taildropMu.Unlock()
	if b.taildropTask.RequestID != requestID ||
		(b.taildropTask.State != "queued" && b.taildropTask.State != "sending") {
		return
	}
	update(&b.taildropTask)
}

func (b *backendController) finishTaildropTransfer(
	requestID int64, state, reason string,
) taildropTransferSnapshot {
	b.taildropMu.Lock()
	if b.taildropTask.RequestID != requestID ||
		(b.taildropTask.State != "queued" && b.taildropTask.State != "sending") {
		snapshot := b.taildropTask
		b.taildropMu.Unlock()
		return snapshot
	}
	b.taildropTask.State = state
	b.taildropTask.Reason = reason
	b.taildropTask.CompletedAt = time.Now().UnixMilli()
	b.taildropStop = nil
	snapshot := b.taildropTask
	b.taildropMu.Unlock()
	b.schedulePostTransferMemoryTrim()
	return snapshot
}

func (b *backendController) hasActiveFileTransfer() bool {
	b.taildropMu.Lock()
	active := b.taildropTask.State == "queued" || b.taildropTask.State == "sending"
	b.taildropMu.Unlock()
	if active {
		return true
	}
	b.taildriveMu.Lock()
	active = b.taildriveTask.State == "queued" || b.taildriveTask.State == "transferring"
	b.taildriveMu.Unlock()
	return active
}

func (b *backendController) startMemoryTrimLoop(server *tsnet.Server, generation uint64) {
	trimCtx, cancel := context.WithCancel(context.Background())
	b.mu.Lock()
	if b.server != server || b.generation != generation {
		b.mu.Unlock()
		cancel()
		return
	}
	previousCancel := b.memoryTrimStop
	b.memoryTrimStop = cancel
	b.mu.Unlock()
	if previousCancel != nil {
		previousCancel()
	}
	go guardGoroutine("backend.memoryTrimLoop", nil, func() {
		settleTimer := time.NewTimer(startupMemorySettleDelay)
		select {
		case <-trimCtx.Done():
			settleTimer.Stop()
			return
		case <-settleTimer.C:
		}
		if !b.hasActiveFileTransfer() {
			harmonyMemoryTrimmer.trimNow(false)
		}
		ticker := time.NewTicker(idleTrimCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-trimCtx.Done():
				return
			case <-ticker.C:
				if !b.hasActiveFileTransfer() {
					harmonyMemoryTrimmer.trimNow(false)
				}
			}
		}
	})
}

func (b *backendController) schedulePostTransferMemoryTrim() {
	go guardGoroutine("backend.transferMemoryTrim", nil, func() {
		if !b.hasActiveFileTransfer() {
			harmonyMemoryTrimmer.trimNow(false)
		}
	})
}

func (b *backendController) cancelTaildropTransfer(reason string) {
	b.taildropMu.Lock()
	cancel := b.taildropStop
	if b.taildropTask.State == "queued" || b.taildropTask.State == "sending" {
		b.taildropTask.State = "failed"
		b.taildropTask.Reason = reason
		b.taildropTask.CompletedAt = time.Now().UnixMilli()
	}
	b.taildropStop = nil
	b.taildropMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func classifyTaildropSendError(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "deadline exceeded"), strings.Contains(message, "i/o timeout"),
		strings.Contains(message, "timed out"):
		return "timeout"
	case strings.Contains(message, "target not found"), strings.Contains(message, "node not found"):
		return "target_unavailable"
	case strings.Contains(message, "file sharing not enabled"):
		return "admin_disabled"
	case strings.Contains(message, "permission denied"):
		return "permission_denied"
	case strings.Contains(message, "no space"):
		return "no_space"
	case strings.Contains(message, "offline"), strings.Contains(message, "no route"),
		strings.Contains(message, "connection refused"), strings.Contains(message, "connection reset"):
		return "target_offline"
	case strings.Contains(message, "unexpected eof"), strings.Contains(message, "broken pipe"),
		strings.Contains(message, "closed network connection"), strings.Contains(message, "connection closed"),
		strings.Contains(message, "bad gateway"), strings.Contains(message, "stream error"):
		return "network_interrupted"
	default:
		return "send_failed"
	}
}

func isTransientTaildropSendError(err error) bool {
	switch classifyTaildropSendError(err) {
	case "timeout", "target_offline", "network_interrupted", "send_failed":
		return true
	default:
		return false
	}
}

func classifyTaildropReceiveError(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, os.ErrNotExist):
		return "file_unavailable"
	case errors.Is(err, os.ErrPermission):
		return "permission_denied"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "not found"), strings.Contains(message, "no such file"):
		return "file_unavailable"
	case strings.Contains(message, "no space"):
		return "no_space"
	case strings.Contains(message, "permission denied"):
		return "permission_denied"
	default:
		return "receive_failed"
	}
}

func marshalTaildropTransfer(snapshot taildropTransferSnapshot) string {
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return `{"state":"failed","reason":"invalid_result"}`
	}
	return string(encoded)
}

func marshalTaildropReceive(result taildropReceiveResult) string {
	encoded, err := json.Marshal(result)
	if err != nil {
		return `{"state":"failed","reason":"invalid_result"}`
	}
	return string(encoded)
}

func marshalBackendSnapshot(snapshot backendSnapshot) string {
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return `{"status":"FAILED | backend snapshot | encoding"}`
	}
	return string(encoded)
}

func buildExitNodeChoices(status *ipnstate.Status, stateDir string) []exitNodeChoice {
	persistedID, _ := readExitNodeChoice(stateDir)
	choices := make([]exitNodeChoice, 0)
	for _, peer := range status.Peer {
		if !peer.ExitNodeOption {
			continue
		}
		name := strings.TrimSpace(peer.HostName)
		if name == "" {
			name = "Unnamed exit node"
		}
		if persistedID == "" && peer.ExitNode {
			if writeExitNodeChoice(stateDir, string(peer.ID)) == nil {
				persistedID = string(peer.ID)
			}
		}
		choices = append(choices, exitNodeChoice{
			ID:       string(peer.ID),
			Name:     name,
			Online:   peer.Online,
			Selected: peer.ExitNode || (persistedID != "" && string(peer.ID) == persistedID),
		})
	}
	sort.Slice(choices, func(i, j int) bool { return choices[i].Name < choices[j].Name })
	return choices
}

func buildPeerSummaries(status *ipnstate.Status) []peerSummary {
	return buildPeerSummariesWithClient(context.Background(), nil, status)
}

func buildPeerSummariesWithClient(
	ctx context.Context, client *local.Client, status *ipnstate.Status,
) []peerSummary {
	return buildPeerSummariesWithLocalSend(ctx, client, status, nil, false)
}

func buildPeerSummariesWithLocalSend(
	ctx context.Context, client *local.Client, status *ipnstate.Status,
	localSendStatuses map[string]meshArcDeviceStatus, localSendStatusReady bool,
) []peerSummary {
	return buildPeerSummariesWithResolver(ctx, status, localSendStatuses, localSendStatusReady, func(
		callCtx context.Context, peerKey key.NodePublic, osName, osVersion, deviceModel string,
	) (string, string, string) {
		return mergePeerHostinfo(callCtx, client, peerKey, osName, osVersion, deviceModel)
	})
}

func (b *backendController) buildPeerSummariesCached(
	ctx context.Context, generation uint64, client *local.Client, status *ipnstate.Status,
	localSendStatuses map[string]meshArcDeviceStatus, localSendStatusReady bool,
) []peerSummary {
	return buildPeerSummariesWithResolver(ctx, status, localSendStatuses, localSendStatusReady, func(
		callCtx context.Context, peerKey key.NodePublic, osName, osVersion, deviceModel string,
	) (string, string, string) {
		return b.resolvePeerHostinfo(callCtx, generation, client, peerKey, osName, osVersion, deviceModel)
	})
}

func buildPeerSummariesWithResolver(
	ctx context.Context, status *ipnstate.Status,
	localSendStatuses map[string]meshArcDeviceStatus, localSendStatusReady bool,
	resolveHostinfo peerHostinfoResolverFunc,
) []peerSummary {
	peers := make([]peerSummary, 0, len(status.Peer))
	for peerKey, peer := range status.Peer {
		if peer == nil {
			continue
		}
		name := strings.TrimSuffix(peer.DNSName, ".")
		if name == "" {
			name = peer.HostName
		}
		if name == "" {
			name = "Unnamed device"
		}
		key := peerStableKey(peer.ID)
		localSend := meshArcDeviceStatus{State: "unknown"}
		if peer.Online {
			localSend = localSendStatuses[key]
			if localSend.State == "" {
				localSend.State = "checking"
				if localSendStatusReady {
					localSend.State = "unavailable"
				}
			}
		} else {
			localSend.State = "offline"
		}
		osName, osVersion, deviceModel := resolveHostinfo(
			ctx, peerKey, peer.OS, peer.OSVersion, peer.DeviceModel)
		peers = append(peers, peerSummary{
			Key:             key,
			Name:            name,
			OS:              osName,
			OSVersion:       osVersion,
			DeviceModel:     deviceModel,
			DeviceType:      classifyPeerDevice(osName, deviceModel),
			Addresses:       displayAddresses(peer.TailscaleIPs),
			Online:          peer.Online,
			ExitNode:        peer.ExitNodeOption,
			KeyExpired:      peer.Expired,
			KeyExpiryUnixMS: keyExpiryUnixMS(peer.KeyExpiry),
			LocalSend:       localSend,
		})
	}
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].Online != peers[j].Online {
			return peers[i].Online
		}
		return peers[i].Name < peers[j].Name
	})
	return peers
}

func (b *backendController) resolvePeerHostinfo(
	ctx context.Context, generation uint64, client *local.Client, peerKey key.NodePublic,
	osName, osVersion, deviceModel string,
) (string, string, string) {
	if peerKey.IsZero() || (client == nil && b.whoIsLookup == nil) ||
		(strings.TrimSpace(osName) != "" && strings.TrimSpace(osVersion) != "" &&
			strings.TrimSpace(deviceModel) != "") {
		return osName, osVersion, deviceModel
	}

	now := time.Now()
	if b.nowFn != nil {
		now = b.nowFn()
	}

	b.peerHostinfoMu.Lock()
	if b.peerHostinfoGen != generation {
		b.peerHostinfoGen = generation
		b.peerHostinfo = nil
	}
	if entry, ok := b.peerHostinfo[peerKey]; ok && now.Before(entry.expiresAt) {
		b.peerHostinfoMu.Unlock()
		if entry.negative {
			return osName, osVersion, deviceModel
		}
		return mergeCachedHostinfoValues(osName, osVersion, deviceModel, entry)
	}
	b.peerHostinfoMu.Unlock()

	lookup := b.whoIsLookup
	if lookup == nil {
		lookup = client.WhoIsNodeKey
	}
	whoIs, err := lookup(ctx, peerKey)

	var newEntry cachedPeerHostinfo
	if err != nil || whoIs == nil || whoIs.Node == nil || !whoIs.Node.Hostinfo.Valid() {
		newEntry = cachedPeerHostinfo{
			negative:  true,
			expiresAt: now.Add(peerHostinfoErrorTTL),
		}
	} else {
		hi := whoIs.Node.Hostinfo
		newEntry = cachedPeerHostinfo{
			osName:      hi.OS(),
			osVersion:   hi.OSVersion(),
			deviceModel: hi.DeviceModel(),
			expiresAt:   now.Add(peerHostinfoCacheTTL),
		}
	}

	b.peerHostinfoMu.Lock()
	if b.peerHostinfoGen == generation {
		if b.peerHostinfo == nil {
			b.peerHostinfo = make(map[key.NodePublic]cachedPeerHostinfo)
		}
		if _, exists := b.peerHostinfo[peerKey]; !exists && len(b.peerHostinfo) >= maxPeerHostinfoCacheEntries {
			evictPeerHostinfoLocked(b.peerHostinfo, now)
		}
		b.peerHostinfo[peerKey] = newEntry
	}
	b.peerHostinfoMu.Unlock()

	if newEntry.negative {
		return osName, osVersion, deviceModel
	}
	return mergeCachedHostinfoValues(osName, osVersion, deviceModel, newEntry)
}

func evictPeerHostinfoLocked(cache map[key.NodePublic]cachedPeerHostinfo, now time.Time) {
	for k, v := range cache {
		if !now.Before(v.expiresAt) {
			delete(cache, k)
		}
	}
	if len(cache) < maxPeerHostinfoCacheEntries {
		return
	}
	var oldestKey key.NodePublic
	var oldestTime time.Time
	hasOldest := false
	for k, v := range cache {
		if !hasOldest || v.expiresAt.Before(oldestTime) {
			oldestKey = k
			oldestTime = v.expiresAt
			hasOldest = true
		}
	}
	if hasOldest {
		delete(cache, oldestKey)
	}
}

func mergeCachedHostinfoValues(
	osName, osVersion, deviceModel string, cached cachedPeerHostinfo,
) (string, string, string) {
	if strings.TrimSpace(osName) == "" {
		osName = cached.osName
	}
	if strings.TrimSpace(osVersion) == "" {
		osVersion = cached.osVersion
	}
	if strings.TrimSpace(deviceModel) == "" {
		deviceModel = cached.deviceModel
	}
	return osName, osVersion, deviceModel
}

// mergePeerHostinfo supplements the local Status peer projection with the
// control-plane Node.Hostinfo projection. The web console reads the latter,
// and older/local status snapshots may omit OSVersion even when Hostinfo has
// it. Only display metadata is copied; the full WhoIs response is discarded.
func mergePeerHostinfo(
	ctx context.Context, client *local.Client, peerKey key.NodePublic,
	osName, osVersion, deviceModel string,
) (string, string, string) {
	if client == nil || peerKey.IsZero() ||
		(strings.TrimSpace(osName) != "" && strings.TrimSpace(osVersion) != "" &&
			strings.TrimSpace(deviceModel) != "") {
		return osName, osVersion, deviceModel
	}
	whoIs, err := client.WhoIsNodeKey(ctx, peerKey)
	if err != nil || whoIs == nil || whoIs.Node == nil || !whoIs.Node.Hostinfo.Valid() {
		return osName, osVersion, deviceModel
	}
	return mergeHostinfoValues(osName, osVersion, deviceModel, whoIs.Node)
}

func mergeHostinfoValues(
	osName, osVersion, deviceModel string, node *tailcfg.Node,
) (string, string, string) {
	if node == nil || !node.Hostinfo.Valid() {
		return osName, osVersion, deviceModel
	}
	hostinfo := node.Hostinfo
	if strings.TrimSpace(osName) == "" {
		osName = hostinfo.OS()
	}
	if strings.TrimSpace(osVersion) == "" {
		osVersion = hostinfo.OSVersion()
	}
	if strings.TrimSpace(deviceModel) == "" {
		deviceModel = hostinfo.DeviceModel()
	}
	return osName, osVersion, deviceModel
}

func buildAccountSummary(status *ipnstate.Status) accountSummary {
	account := accountSummary{Addresses: []string{}}
	account.NeedsApproval = status.BackendState == "NeedsMachineAuth"
	if status.Self == nil {
		return account
	}
	account.KeyExpired = status.Self.Expired
	account.KeyExpiryUnixMS = keyExpiryUnixMS(status.Self.KeyExpiry)
	if profile, ok := status.User[status.Self.UserID]; ok {
		account.DisplayName = strings.TrimSpace(profile.DisplayName)
		account.LoginName = strings.TrimSpace(profile.LoginName)
		account.ProfilePicURL = strings.TrimSpace(profile.ProfilePicURL)
	}
	account.DeviceName = stripHuaweiBrand(strings.TrimSuffix(status.Self.DNSName, "."))
	if account.DeviceName == "" {
		account.DeviceName = stripHuaweiBrand(status.Self.HostName)
	}
	account.Addresses = displayAddresses(status.TailscaleIPs)
	if status.CurrentTailnet != nil {
		account.TailnetName = strings.TrimSpace(status.CurrentTailnet.Name)
	}
	if account.DisplayName == "" {
		account.DisplayName = account.LoginName
	}
	return account
}

// setExitNode validates the requested stable ID against the current netmap,
// then stores the choice in the same persistent preferences used by Tailscale.
// An empty ID disables exit-node use.
func (b *backendController) setExitNode(id string) string {
	b.mu.Lock()
	client := b.client
	stateDir := b.stateDir
	b.mu.Unlock()
	if client == nil {
		return "FAILED | exit node | backend not ready"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	status, err := client.Status(ctx)
	if err != nil || status.BackendState != "Running" {
		return "FAILED | exit node | status unavailable"
	}
	selectedID := tailcfg.StableNodeID(id)
	if id != "" {
		validChoice := false
		for _, peer := range status.Peer {
			if peer.ID == selectedID && peer.ExitNodeOption {
				validChoice = true
				break
			}
		}
		if !validChoice {
			return "FAILED | exit node | invalid selection"
		}
	}
	_, err = client.EditPrefs(ctx, &ipn.MaskedPrefs{
		Prefs: ipn.Prefs{
			ExitNodeID: selectedID,
		},
		ExitNodeIDSet: true,
	})
	if err != nil {
		return "FAILED | exit node | preference update"
	}
	if err := writeExitNodeChoice(stateDir, id); err != nil {
		return "FAILED | exit node | persistence update"
	}
	if id == "" {
		return "OK | exit node disabled"
	}
	return "OK | exit node selected"
}

// networkSettings returns only non-sensitive, user-editable network
// preferences. Tailnet policy, peer identities, and addresses are excluded.
func (b *backendController) networkSettings() string {
	b.mu.Lock()
	client := b.client
	stateDir := b.stateDir
	b.mu.Unlock()

	settings, err := readNetworkPreferences(stateDir)
	if err != nil {
		settings = defaultNetworkPreferences()
	}
	if client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		prefs, prefsErr := client.GetPrefs(ctx)
		cancel()
		if prefsErr == nil && prefs != nil {
			settings.RouteAll = prefs.RouteAll
			settings.ExitNodeAllowLANAccess = prefs.ExitNodeAllowLANAccess
		}
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// setNetworkSetting validates a fixed preference key, applies it to the live
// LocalBackend, and persists the app-level choice for the VPN Extension
// process. The UI only exposes this while the system VPN is disconnected.
func (b *backendController) setNetworkSetting(key string, enabled bool) string {
	b.mu.Lock()
	client := b.client
	stateDir := b.stateDir
	starting := b.starting
	b.mu.Unlock()
	if client == nil || starting {
		return "FAILED | network setting | backend not ready"
	}

	settings, err := readNetworkPreferences(stateDir)
	if err != nil {
		return "FAILED | network setting | persistence read"
	}
	masked := &ipn.MaskedPrefs{}
	switch key {
	case "routeAll":
		settings.RouteAll = enabled
		masked.Prefs.RouteAll = enabled
		masked.RouteAllSet = true
	case "exitNodeAllowLANAccess":
		settings.ExitNodeAllowLANAccess = enabled
		masked.Prefs.ExitNodeAllowLANAccess = enabled
		masked.ExitNodeAllowLANAccessSet = true
	default:
		return "FAILED | network setting | unsupported key"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, err = client.EditPrefs(ctx, masked)
	cancel()
	if err != nil {
		return "FAILED | network setting | preference update"
	}
	if err := writeNetworkPreferences(stateDir, settings); err != nil {
		return "FAILED | network setting | persistence update"
	}
	return "OK | network setting updated"
}

const exitNodeChoiceFile = "exit-node-choice"
const networkPreferencesFile = "network-preferences.json"

func defaultNetworkPreferences() networkPreferences {
	return networkPreferences{
		RouteAll:               true,
		ExitNodeAllowLANAccess: false,
	}
}

func readNetworkPreferences(stateDir string) (networkPreferences, error) {
	settings := defaultNetworkPreferences()
	if stateDir == "" {
		return settings, fmt.Errorf("missing state directory")
	}
	value, err := os.ReadFile(filepath.Join(stateDir, networkPreferencesFile))
	if os.IsNotExist(err) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	if err := json.Unmarshal(value, &settings); err != nil {
		return defaultNetworkPreferences(), err
	}
	return settings, nil
}

func writeNetworkPreferences(stateDir string, settings networkPreferences) error {
	if stateDir == "" {
		return fmt.Errorf("missing state directory")
	}
	value, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	path := filepath.Join(stateDir, networkPreferencesFile)
	temporaryPath := path + ".tmp"
	if err := os.WriteFile(temporaryPath, value, 0600); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	return nil
}

func readExitNodeChoice(stateDir string) (string, error) {
	if stateDir == "" {
		return "", os.ErrNotExist
	}
	value, err := os.ReadFile(filepath.Join(stateDir, exitNodeChoiceFile))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(value)), nil
}

func writeExitNodeChoice(stateDir, id string) error {
	if stateDir == "" {
		return fmt.Errorf("missing state directory")
	}
	path := filepath.Join(stateDir, exitNodeChoiceFile)
	temporaryPath := path + ".tmp"
	if err := os.WriteFile(temporaryPath, []byte(id), 0600); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	return nil
}

// restoreBackendPreferences applies the app-level network and exit-node choices
// in one LocalBackend transaction. Applying them separately forces tsnet to
// process two preference changes during every UI/VPN process handoff and keeps
// callers in the "starting" state longer than necessary.
func restoreBackendPreferences(ctx context.Context, client *local.Client, stateDir string, acceptDNS bool) {
	settings, err := readNetworkPreferences(stateDir)
	if err != nil {
		settings = defaultNetworkPreferences()
	}
	exitNodeID, exitNodeErr := readExitNodeChoice(stateDir)
	if exitNodeErr != nil {
		exitNodeID = ""
	}
	selectedID := tailcfg.StableNodeID(exitNodeID)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		readyToApply := selectedID == ""
		if selectedID != "" {
			requestContext, cancel := context.WithTimeout(ctx, 2*time.Second)
			status, statusErr := client.Status(requestContext)
			cancel()
			if statusErr == nil && status.BackendState == "Running" {
				for _, peer := range status.Peer {
					if peer.ID == selectedID && peer.ExitNodeOption {
						readyToApply = true
						break
					}
				}
			}
		}
		if readyToApply {
			maskedPrefs := &ipn.MaskedPrefs{
				Prefs: ipn.Prefs{
					RouteAll:               settings.RouteAll,
					CorpDNS:                acceptDNS,
					ExitNodeAllowLANAccess: settings.ExitNodeAllowLANAccess,
					ExitNodeID:             selectedID,
				},
				RouteAllSet:               true,
				CorpDNSSet:                true,
				ExitNodeAllowLANAccessSet: true,
				ExitNodeIDSet:             selectedID != "",
			}
			requestContext, cancel := context.WithTimeout(ctx, 3*time.Second)
			updatedPrefs, prefsErr := client.EditPrefs(requestContext, maskedPrefs)
			cancel()
			if prefsErr == nil && (selectedID == "" ||
				(updatedPrefs != nil && updatedPrefs.ExitNodeID == selectedID)) {
				_ = writeNetworkPreferences(stateDir, settings)
				return
			}
		}
		if !waitForBackendRetry(ctx) {
			return
		}
	}
}

func waitForBackendRetry(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(250 * time.Millisecond):
		return true
	}
}

// peerProbe performs an identity-redacted TSMP data-plane check against the
// first online IPv4 peer. It never returns a peer name, key, or address.
func (b *backendController) peerProbe() string {
	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if client == nil {
		return "FAILED | peer TSMP probe | backend not ready"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := client.Status(ctx)
	if err != nil {
		return "FAILED | peer TSMP probe | status unavailable"
	}
	foundOnline := false
	for _, peer := range status.Peer {
		if !peer.Online {
			continue
		}
		foundOnline = true
		for _, addr := range peer.TailscaleIPs {
			if !addr.Is4() {
				continue
			}
			result, err := client.Ping(ctx, addr, tailcfg.PingTSMP)
			if err == nil && result != nil && result.Err == "" {
				return "OK | peer TSMP data plane reachable"
			}
			return "FAILED | peer TSMP probe | no response"
		}
	}
	if !foundOnline {
		return "SKIPPED | peer TSMP probe | no online peer"
	}
	return "SKIPPED | peer TSMP probe | no IPv4 peer"
}

func (b *backendController) networkChanged(interfaceName string) string {
	b.mu.Lock()
	server, ready := b.server, !b.starting && b.externalTun
	b.mu.Unlock()
	if server == nil || !ready {
		return "FAILED | network change | backend unavailable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.NotifyNetworkChange(ctx, interfaceName); err != nil {
		return "FAILED | network change | refresh unavailable"
	}
	return "OK | network change | refreshed"
}

// peerConnectivity performs bounded path discovery against a UI-selected peer. The
// UI passes only the stable hashed peer key and the result contains aggregate
// reachability metrics, never the peer address, name, endpoint, or key.
func (b *backendController) peerConnectivity(peerKey string) string {
	result := peerConnectivityResult{State: "failed", Reason: "backend_unavailable"}
	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if client == nil {
		return marshalPeerConnectivity(result)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statusCtx, statusCancel := context.WithTimeout(ctx, 2*time.Second)
	status, err := client.Status(statusCtx)
	statusCancel()
	if err != nil {
		result.Reason = "status_unavailable"
		return marshalPeerConnectivity(result)
	}
	var target netip.Addr
	peerFound := false
	peerOnline := false
	for _, peer := range status.Peer {
		if peerStableKey(peer.ID) != peerKey {
			continue
		}
		peerFound = true
		peerOnline = peer.Online
		for _, addr := range peer.TailscaleIPs {
			if addr.Is4() {
				target = addr
				break
			}
			if !target.IsValid() {
				target = addr
			}
		}
		break
	}
	if !peerFound {
		result.Reason = "peer_not_found"
		return marshalPeerConnectivity(result)
	}
	if !peerOnline {
		result.State = "skipped"
		result.Reason = "peer_offline"
		return marshalPeerConnectivity(result)
	}
	if !target.IsValid() {
		result.State = "skipped"
		result.Reason = "no_address"
		return marshalPeerConnectivity(result)
	}

	// PingDisco is Tailscale's path-discovery primitive. Unlike TSMP it reports
	// direct endpoints, peer relays, and DERP regions without guessing from RTT.
	const attempts = 6
	latencies := make([]int, 0, attempts)
	pathType := "unknown"
	relayRegion := ""
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			break
		}
		result.Sent++
		pingCtx, pingCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		pingResult, pingErr := client.Ping(pingCtx, target, tailcfg.PingDisco)
		pingCancel()
		if pingErr == nil && pingResult != nil && pingResult.Err == "" {
			latencyMS := int(math.Round(pingResult.LatencySeconds * 1000))
			latencies = append(latencies, max(0, latencyMS))
			if pingResult.Endpoint != "" {
				pathType = "direct"
				relayRegion = ""
				// A DERP response often arrives before UDP hole punching completes.
				// Stop only once a direct endpoint has actually answered.
				break
			} else if pathType != "direct" && pingResult.PeerRelay != "" {
				pathType = "peerRelay"
				relayRegion = ""
			} else if pathType != "direct" && pathType != "peerRelay" && pingResult.DERPRegionID != 0 {
				pathType = "derp"
				relayRegion = pingResult.DERPRegionCode
			}
		}
		if attempt+1 < attempts {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	result.Received = len(latencies)
	if result.Sent > 0 {
		result.LossPercent = (result.Sent - result.Received) * 100 / result.Sent
	}
	if result.Received == 0 {
		result.Reason = "no_response"
		return marshalPeerConnectivity(result)
	}
	result.State = "reachable"
	result.Reason = ""
	if result.Received < result.Sent {
		result.State = "degraded"
	}
	result.MinLatencyMS = latencies[0]
	result.MaxLatencyMS = latencies[0]
	totalLatencyMS := 0
	for _, latencyMS := range latencies {
		result.MinLatencyMS = min(result.MinLatencyMS, latencyMS)
		result.MaxLatencyMS = max(result.MaxLatencyMS, latencyMS)
		totalLatencyMS += latencyMS
	}
	result.AvgLatencyMS = totalLatencyMS / result.Received
	// Label the selected path with its most recent response, rather than
	// averaging an initial DERP hop into the eventual direct-path latency.
	result.LatencyMS = latencies[len(latencies)-1]
	result.PathType = pathType
	result.RelayRegion = relayRegion
	return marshalPeerConnectivity(result)
}

// sunshineProbe discovers GameStream through the encrypted Tailscale path.
func (b *backendController) sunshineProbe(peerKey string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2800*time.Millisecond)
	defer cancel()
	result := sunshineProbeResult{State: "error", CheckedAt: time.Now().UnixMilli()}
	b.mu.Lock()
	client := b.client
	server := b.server
	b.mu.Unlock()
	if client == nil || server == nil {
		result.ErrorMessage = "backend_unavailable"
		return marshalSunshineProbe(result)
	}
	statusCtx, statusCancel := context.WithTimeout(ctx, 2*time.Second)
	status, err := client.Status(statusCtx)
	statusCancel()
	if err != nil {
		result.ErrorMessage = "status_unavailable"
		return marshalSunshineProbe(result)
	}
	var target netip.Addr
	for _, peer := range status.Peer {
		if peerStableKey(peer.ID) != peerKey {
			continue
		}
		if !peer.Online {
			result.ErrorMessage = "peer_offline"
			return marshalSunshineProbe(result)
		}
		for _, addr := range peer.TailscaleIPs {
			if addr.Is4() {
				target = addr
				break
			}
		}
		break
	}
	if !target.IsValid() {
		result.ErrorMessage = "no_ipv4_address"
		return marshalSunshineProbe(result)
	}

	return marshalSunshineProbe(probeGameStream(ctx, target.String(), server.Dial))
}

// mediaServiceProbe checks only the default ports for three supported media
// servers. A successful TCP connection is never enough: Jellyfin/Emby must
// return a typed PublicSystemInfo payload and Plex must return its identity
// MediaContainer. The probes run concurrently under one short deadline.
func (b *backendController) mediaServiceProbe(peerKey string) string {
	result := mediaProbeResult{
		State:     "error",
		CheckedAt: time.Now().UnixMilli(),
		Services:  []mediaServiceResult{},
	}
	b.mu.Lock()
	client := b.client
	server := b.server
	b.mu.Unlock()
	if client == nil || server == nil {
		result.ErrorMessage = "backend_unavailable"
		return marshalMediaProbe(result)
	}
	statusCtx, statusCancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	status, err := client.Status(statusCtx)
	statusCancel()
	if err != nil {
		result.ErrorMessage = "status_unavailable"
		return marshalMediaProbe(result)
	}
	var target netip.Addr
	for _, peer := range status.Peer {
		if peerStableKey(peer.ID) != peerKey {
			continue
		}
		if !peer.Online {
			result.State = "unavailable"
			result.ErrorMessage = "peer_offline"
			return marshalMediaProbe(result)
		}
		for _, address := range peer.TailscaleIPs {
			if address.Is4() {
				target = address
				break
			}
		}
		break
	}
	if !target.IsValid() {
		result.State = "unavailable"
		result.ErrorMessage = "no_ipv4_address"
		return marshalMediaProbe(result)
	}

	probeCtx, probeCancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer probeCancel()
	type mediaProbeTarget struct {
		baseURL string
		kind    string
	}
	targetHost := target.String()
	probeTargets := []mediaProbeTarget{
		{baseURL: "http://" + targetHost + ":8096", kind: "system"},
		{baseURL: "https://" + targetHost + ":8920", kind: "system"},
		{baseURL: "http://" + targetHost + ":32400", kind: "plex"},
	}
	serviceChannel := make(chan *mediaServiceResult, len(probeTargets))
	var probes sync.WaitGroup
	for _, probeTarget := range probeTargets {
		probes.Add(1)
		go func(item mediaProbeTarget) {
			defer probes.Done()
			guardGoroutine("backend.mediaServiceProbe", nil, func() {
				if item.kind == "plex" {
					serviceChannel <- probePlexService(probeCtx, server, item.baseURL)
					return
				}
				serviceChannel <- probeSystemMediaService(probeCtx, server, item.baseURL)
			})
		}(probeTarget)
	}
	probes.Wait()
	close(serviceChannel)
	discovered := make([]mediaServiceResult, 0, len(probeTargets))
	for service := range serviceChannel {
		if service != nil {
			discovered = append(discovered, *service)
		}
	}
	sort.Slice(discovered, func(left, right int) bool {
		if discovered[left].Type != discovered[right].Type {
			return discovered[left].Type < discovered[right].Type
		}
		// Tailnet traffic is already encrypted, so prefer the conventional HTTP
		// endpoint over a self-signed HTTPS endpoint when both identify one server.
		leftHTTPS := strings.HasPrefix(discovered[left].URL, "https://")
		rightHTTPS := strings.HasPrefix(discovered[right].URL, "https://")
		if leftHTTPS != rightHTTPS {
			return !leftHTTPS
		}
		return discovered[left].URL < discovered[right].URL
	})
	seenTypes := make(map[string]bool)
	for _, service := range discovered {
		if seenTypes[service.Type] {
			continue
		}
		seenTypes[service.Type] = true
		result.Services = append(result.Services, service)
	}
	if len(result.Services) > 0 {
		result.State = "available"
		return marshalMediaProbe(result)
	}
	result.State = "unavailable"
	result.ErrorMessage = "no_supported_service"
	if probeCtx.Err() == context.DeadlineExceeded {
		result.ErrorMessage = "probe_deadline"
	}
	return marshalMediaProbe(result)
}

func probeSystemMediaService(ctx context.Context, server *tsnet.Server, baseURL string) *mediaServiceResult {
	for _, path := range []string{"/System/Info/Public", "/emby/System/Info/Public"} {
		startedAt := time.Now()
		body, ok := fetchMediaProbeBody(ctx, server, baseURL+path)
		if !ok {
			continue
		}
		service, recognized := classifySystemMediaResponse(body, baseURL, path)
		if recognized {
			service.LatencyMS = int(time.Since(startedAt).Milliseconds())
			return &service
		}
	}
	return nil
}

func probePlexService(ctx context.Context, server *tsnet.Server, baseURL string) *mediaServiceResult {
	startedAt := time.Now()
	body, ok := fetchMediaProbeBody(ctx, server, baseURL+"/identity")
	if !ok {
		return nil
	}
	service, recognized := classifyPlexIdentity(body, baseURL)
	if !recognized {
		return nil
	}
	service.LatencyMS = int(time.Since(startedAt).Milliseconds())
	return &service
}

func fetchMediaProbeBody(ctx context.Context, server *tsnet.Server, requestURL string) ([]byte, bool) {
	transport := &http.Transport{
		DialContext: server.Dial,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // #nosec G402 -- local media servers commonly use self-signed certificates.
		},
	}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, false
	}
	request.Header.Set("Accept", "application/json, application/xml, text/xml")
	request.Header.Set("User-Agent", "MeshArc-MediaDiscovery/1")
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 128*1024))
	return body, err == nil && len(body) > 0
}

func classifySystemMediaResponse(body []byte, baseURL, path string) (mediaServiceResult, bool) {
	var info publicMediaSystemInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return mediaServiceResult{}, false
	}
	product := strings.ToLower(strings.TrimSpace(info.ProductName))
	serviceType := ""
	displayName := ""
	switch {
	case strings.Contains(product, "jellyfin"):
		serviceType = "jellyfin"
		displayName = "Jellyfin"
	case strings.Contains(product, "emby"):
		serviceType = "emby"
		displayName = "Emby"
	default:
		return mediaServiceResult{}, false
	}
	serverName := strings.TrimSpace(info.ServerName)
	if serverName == "" {
		serverName = displayName
	}
	serverURL := baseURL
	if serviceType == "emby" && strings.HasPrefix(path, "/emby/") {
		serverURL += "/emby"
	}
	return mediaServiceResult{
		Type:    serviceType,
		Name:    serverName,
		URL:     serverURL,
		Version: strings.TrimSpace(info.Version),
	}, true
}

func classifyPlexIdentity(body []byte, baseURL string) (mediaServiceResult, bool) {
	var identity plexIdentity
	if err := xml.Unmarshal(body, &identity); err != nil ||
		identity.XMLName.Local != "MediaContainer" ||
		strings.TrimSpace(identity.MachineIdentifier) == "" ||
		strings.TrimSpace(identity.Version) == "" {
		return mediaServiceResult{}, false
	}
	return mediaServiceResult{
		Type:    "plex",
		Name:    "Plex Media Server",
		URL:     baseURL,
		Version: strings.TrimSpace(identity.Version),
	}, true
}

func mediaProbeSelfTest() string {
	jellyfinBody := []byte(`{"ServerName":"Fixture NAS","Version":"10.10.7","ProductName":"Jellyfin Server","Id":"fixture"}`)
	embyBody := []byte(`{"ServerName":"Fixture Emby","Version":"4.8.11","ProductName":"Emby Server","Id":"fixture"}`)
	unknownBody := []byte(`{"ServerName":"Web Server","Version":"1.0","ProductName":"Unknown"}`)
	plexBody := []byte(`<MediaContainer size="0" machineIdentifier="fixture" version="1.41.4.9463"/>`)
	jellyfin, jellyfinOK := classifySystemMediaResponse(jellyfinBody, "http://100.64.0.10:8096",
		"/System/Info/Public")
	emby, embyOK := classifySystemMediaResponse(embyBody, "http://100.64.0.10:8096",
		"/emby/System/Info/Public")
	_, unknownOK := classifySystemMediaResponse(unknownBody, "http://100.64.0.10:8096",
		"/System/Info/Public")
	plex, plexOK := classifyPlexIdentity(plexBody, "http://100.64.0.10:32400")
	passed := jellyfinOK && jellyfin.Type == "jellyfin" &&
		embyOK && emby.Type == "emby" && emby.URL == "http://100.64.0.10:8096/emby" &&
		!unknownOK && plexOK && plex.Type == "plex"
	state := "failed"
	if passed {
		state = "passed"
	}
	encoded, err := json.Marshal(map[string]any{
		"state": state,
		"cases": 4,
	})
	if err != nil {
		return `{"state":"failed","cases":0,"errorMessage":"encoding_failed"}`
	}
	return string(encoded)
}

func marshalPeerConnectivity(result peerConnectivityResult) string {
	encoded, err := json.Marshal(result)
	if err != nil {
		return `{"state":"failed","reason":"encoding_failed","sent":0,"received":0,"lossPercent":0,"minLatencyMs":0,"avgLatencyMs":0,"maxLatencyMs":0}`
	}
	return string(encoded)
}

func marshalSunshineProbe(result sunshineProbeResult) string {
	encoded, err := json.Marshal(result)
	if err != nil {
		return `{"state":"error","checkedAt":0,"errorMessage":"encoding_failed"}`
	}
	return string(encoded)
}

func marshalMediaProbe(result mediaProbeResult) string {
	encoded, err := json.Marshal(result)
	if err != nil {
		return `{"state":"error","checkedAt":0,"services":[],"errorMessage":"encoding_failed"}`
	}
	return string(encoded)
}

// userLogf records only coarse progress markers. In particular, it never
// stores the formatted log arguments because those can contain an auth URL.
func (b *backendController) userLogf(format string, _ ...any) {
	switch {
	case strings.Contains(format, "To start this tsnet server"):
		b.setPhase("login-url-ready")
	case strings.Contains(format, "StartLoginInteractive"):
		b.setPhase("login-requested")
	case strings.Contains(format, "AuthLoop"):
		b.setPhase("auth-loop-finished")
	}
}

// backendLogf deliberately classifies errors without retaining their text or
// arguments, which may include network identifiers or credentials.
func (b *backendController) backendLogf(format string, args ...any) {
	lowerFormat := strings.ToLower(format)
	phase := ""
	switch {
	case strings.Contains(lowerFormat, "direct.trylogin"):
		phase = "direct-try-login"
	case strings.Contains(lowerFormat, "logininteractive"):
		phase = "interactive-key-regen"
	case strings.Contains(lowerFormat, "dologin("):
		phase = "do-login"
	case strings.Contains(lowerFormat, "control server key"):
		phase = "control-key-loaded"
	case strings.Contains(lowerFormat, "registerreq"):
		phase = "register-request-built"
	case strings.Contains(lowerFormat, "trylogin"):
		phase = "try-login-returned"
	case strings.Contains(lowerFormat, "awaiting unpause"):
		phase = "auth-awaiting-unpause"
	}
	if phase != "" {
		b.setPhase(phase)
	}
	if !strings.Contains(lowerFormat, "controlhttp") &&
		!strings.Contains(lowerFormat, "noise dial") {
		return
	}

	// Inspect error arguments only to assign a fixed category. Never retain or
	// display the arguments themselves because they may contain addresses.
	detail := strings.ToLower(fmt.Sprint(args...))
	switch {
	case strings.Contains(detail, "operation not permitted"),
		strings.Contains(detail, "permission denied"):
		b.setPhase("network-permission-denied")
	case strings.Contains(detail, "network is unreachable"),
		strings.Contains(detail, "no route to host"):
		b.setPhase("network-unreachable")
	case strings.Contains(detail, "no such host"),
		strings.Contains(detail, "name resolution"),
		strings.Contains(detail, "lookup "):
		b.setPhase("dns-error")
	case strings.Contains(detail, "certificate"),
		strings.Contains(detail, "x509"),
		strings.Contains(detail, "tls"):
		b.setPhase("tls-error")
	case strings.Contains(detail, "deadline exceeded"),
		strings.Contains(detail, "timed out"),
		strings.Contains(detail, "timeout"):
		b.setPhase("network-timeout")
	case strings.Contains(detail, "connection refused"),
		strings.Contains(detail, "connection reset"):
		b.setPhase("connection-error")
	case strings.Contains(detail, "not supported"):
		b.setPhase("socket-unsupported")
	case strings.Contains(lowerFormat, "failed"):
		b.setPhase("control-error-observed")
	}
}

func (b *backendController) setPhase(phase string) {
	b.mu.Lock()
	b.phase = phase
	b.mu.Unlock()
}

func (b *backendController) claimInteractiveLoginStart(generation uint64) bool {
	b.loginMu.Lock()
	defer b.loginMu.Unlock()
	if b.loginGeneration == generation && b.loginStarted {
		return false
	}
	b.loginGeneration = generation
	b.loginStarted = true
	return true
}

func (b *backendController) clearInteractiveLoginStart(generation uint64) {
	b.loginMu.Lock()
	if b.loginGeneration == generation {
		b.loginStarted = false
	}
	b.loginMu.Unlock()
}

func (b *backendController) startAsync(
	server *tsnet.Server, stateDir string, generation uint64, startContext context.Context,
) {
	guardGoroutine("backend.startAsync", func() {
		b.setStartErrorFor(server, generation, errors.New("backend startup internal panic"))
	}, func() {
		if err := server.Start(); err != nil {
			b.setStartErrorFor(server, generation, err)
			return
		}
		client, err := server.LocalClient()
		if err != nil {
			b.setStartErrorFor(server, generation, err)
			return
		}

		b.mu.Lock()
		if b.server != server || b.generation != generation || startContext.Err() != nil {
			b.mu.Unlock()
			return
		}
		b.client = client
		b.mu.Unlock()
		b.startTaildropIncomingWatch(server, generation, client)
		b.startMeshArcDeviceSync(server, generation, client)

		b.setPhase("restoring-preferences")
		b.mu.Lock()
		acceptDNS := b.server == server && b.generation == generation && b.dnsInput.tailnetEnabled
		b.mu.Unlock()
		restoreBackendPreferences(startContext, client, stateDir, acceptDNS)

		b.mu.Lock()
		if b.server != server || b.generation != generation || startContext.Err() != nil {
			b.mu.Unlock()
			return
		}
		b.starting = false
		b.cancelStart = nil
		b.phase = "ready"
		b.mu.Unlock()
		b.startMemoryTrimLoop(server, generation)
	})
}

func (b *backendController) setStartErrorFor(server *tsnet.Server, generation uint64, err error) {
	b.mu.Lock()
	if b.server != server || b.generation != generation {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()

	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()

	b.mu.Lock()
	if b.server != server || b.generation != generation {
		b.mu.Unlock()
		return
	}
	engineLease := b.engineLease
	b.engineLease = nil
	tunDevice := b.tunDevice
	b.tunDevice = nil
	cancelStart := b.cancelStart
	b.cancelStart = nil
	cancelTaildropWatch := b.taildropWatchStop
	b.taildropWatchStop = nil
	cancelMeshArcDeviceSync := b.meshArcDeviceSyncStop
	b.meshArcDeviceSyncStop = nil
	cancelMemoryTrim := b.memoryTrimStop
	b.memoryTrimStop = nil
	b.generation++
	retiredGeneration := b.generation
	b.server = nil
	b.client = nil
	b.starting = false
	errMsg := "startup failed"
	if err != nil && strings.TrimSpace(err.Error()) != "" {
		errMsg = err.Error()
	}
	b.startErr = errMsg
	b.phase = "failed"
	b.externalTun = false
	b.dnsObservation = dnsConfigObservation{}
	b.dnsRuntime = nil
	b.dnsInput.staged = false
	b.dnsInput.enabled = false
	b.dnsInput.resolvers = nil
	b.dnsInput.tailnetEnabled = false
	b.dnsInput.customResolvers = nil
	b.dnsInput.searchDomains = nil
	b.mu.Unlock()

	if cancelStart != nil {
		cancelStart()
	}
	if cancelTaildropWatch != nil {
		cancelTaildropWatch()
	}
	if cancelMeshArcDeviceSync != nil {
		cancelMeshArcDeviceSync()
	}
	if cancelMemoryTrim != nil {
		cancelMemoryTrim()
	}
	b.stopPortForwards(retiredGeneration)
	if server != nil {
		server.Close()
	}
	if tunDevice != nil {
		_ = tunDevice.Close()
	}
	if engineLease != nil {
		_ = engineLease.Close()
	}
}

func (b *backendController) status() string {
	b.mu.Lock()
	client := b.client
	starting := b.starting
	startErr := b.startErr
	phase := b.phase
	serverPresent := b.server != nil
	b.mu.Unlock()

	switch {
	case startErr != "":
		return fmt.Sprintf("FAILED | backend start | %s", startErr)
	case starting:
		return fmt.Sprintf("OK | backend starting | phase=%s", phase)
	case client == nil && serverPresent:
		return "OK | backend initialized | LocalClient pending"
	case client == nil:
		return "STOPPED | backend not started"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := client.StatusWithoutPeers(ctx)
	if err != nil {
		return fmt.Sprintf("FAILED | backend status | %v", err)
	}
	prefs, prefsErr := client.GetPrefs(ctx)
	return b.formatRunningStatus(status, prefs, prefsErr)
}

func (b *backendController) formatRunningStatus(
	status *ipnstate.Status, prefs *ipn.Prefs, prefsErr error,
) string {
	b.mu.Lock()
	externalTun := b.externalTun
	tunDevice := b.tunDevice
	subnetRoutes := b.subnetRoutes
	phase := b.phase
	server := b.server
	b.mu.Unlock()
	networkDiagnostics := "netCheck=unavailable"
	if server != nil {
		networkDiagnostics = server.NetworkDiagnostics()
	}
	exitNodeSelected := prefsErr == nil && prefs != nil &&
		(!prefs.ExitNodeID.IsZero() || prefs.ExitNodeIP.IsValid())
	subnetRoutesEnabled := prefsErr == nil && prefs != nil && prefs.RouteAll
	exitNodeLANEnabled := prefsErr == nil && prefs != nil && prefs.ExitNodeAllowLANAccess
	var tunRead, tunWritten, txBytes, rxBytes, trafficSession uint64
	var tunReadErrors, tunWriteErrors uint64
	var dnsQueries, dnsResponses, dnsAnswers uint64
	tunActive := status.TUN || externalTun
	if tunDevice != nil {
		tunActive = tunDevice.isAttached()
		tunRead, tunWritten = tunDevice.packetCounts()
		txBytes, rxBytes, trafficSession = tunDevice.trafficCounts()
		tunReadErrors, tunWriteErrors = tunDevice.errorCounts()
		dnsQueries, dnsResponses, dnsAnswers = tunDevice.dnsCounts()
	}
	return fmt.Sprintf(
		"OK | state=%s | loginURLReady=%t | tailscaleIPs=%d | tun=%t | exitNode=%t | routeAll=%t | exitNodeLAN=%t | subnetRoutes=%d | tunRead=%d | tunWrite=%d | tunReadErrors=%d | tunWriteErrors=%d | trafficSession=%d | txBytes=%d | rxBytes=%d | dnsQ=%d | dnsR=%d | dnsA=%d | netUp=unknown | %s | phase=%s",
		status.BackendState,
		status.AuthURL != "",
		len(status.TailscaleIPs),
		tunActive,
		exitNodeSelected,
		subnetRoutesEnabled,
		exitNodeLANEnabled,
		subnetRoutes,
		tunRead,
		tunWritten,
		tunReadErrors,
		tunWriteErrors,
		trafficSession,
		txBytes,
		rxBytes,
		dnsQueries,
		dnsResponses,
		dnsAnswers,
		networkDiagnostics,
		phase,
	)
}

func (b *backendController) authURL() string {
	if !b.authKeyMu.TryLock() {
		return "PENDING | login URL | key authentication in progress"
	}
	defer b.authKeyMu.Unlock()
	b.mu.Lock()
	client := b.client
	starting := b.starting
	serverPresent := b.server != nil
	generation := b.generation
	b.mu.Unlock()
	if client == nil {
		if starting || serverPresent {
			return "PENDING | login URL | backend starting"
		}
		return "FAILED | login URL | backend not ready"
	}

	statusCtx, statusCancel := context.WithTimeout(context.Background(), 2*time.Second)
	status, err := client.StatusWithoutPeers(statusCtx)
	statusCancel()
	if err != nil {
		return "FAILED | login URL | status unavailable"
	}
	if status.AuthURL == "" {
		// The control plane publishes the URL asynchronously. The ArkUI side
		// polls this bounded PENDING state, so this request must be issued only
		// once for the current backend generation; repeated polls otherwise
		// restart the interactive flow and can invalidate the browser handoff.
		if !b.claimInteractiveLoginStart(generation) {
			return "PENDING | login URL | requested"
		}
		loginCtx, loginCancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := client.StartLoginInteractive(loginCtx)
		loginCancel()
		if err != nil {
			b.clearInteractiveLoginStart(generation)
			return "FAILED | login URL | interactive login request"
		}
		return "PENDING | login URL | requested"
	}
	parsed, err := url.Parse(status.AuthURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") ||
		parsed.Host == "" || parsed.User != nil {
		return "FAILED | login URL | rejected unexpected origin"
	}
	return status.AuthURL
}

func (b *backendController) loginWithAuthKey(value string) string {
	if !b.authKeyMu.TryLock() {
		return "FAILED | auth key | busy"
	}
	defer b.authKeyMu.Unlock()
	b.mu.Lock()
	client, server, starting, generation := b.client, b.server, b.starting, b.generation
	b.mu.Unlock()
	if client == nil || server == nil || starting {
		return "FAILED | auth key | backend_not_ready"
	}
	authKey, reason := normalizeDeviceAuthKey(value, server.ControlURL != "https://controlplane.tailscale.com")
	if reason != "" {
		return "FAILED | auth key | " + reason
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	result := authenticateDeviceWithKey(ctx, client, authKey, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.client == client && b.generation == generation
	})
	// No changes to persisted identity or preferences, including on failure.
	b.clearInteractiveLoginStart(generation)
	return result
}

func (b *backendController) portForwardMgr() *portForwardManager {
	b.portForwardsMu.Lock()
	defer b.portForwardsMu.Unlock()
	if b.portForwards == nil {
		b.portForwards = newPortForwardManager()
	}
	return b.portForwards
}

// stopPortForwards closes every forward of the retired backend and refuses late syncs that still
// hold its dialer.
func (b *backendController) stopPortForwards(retiredGeneration uint64) {
	b.portForwardsMu.Lock()
	mgr := b.portForwards
	b.portForwardsMu.Unlock()
	if mgr != nil {
		mgr.retire(retiredGeneration)
	}
}

func (b *backendController) portForwardCommand(raw string) string {
	var cmd portForwardCommand
	if json.Unmarshal([]byte(raw), &cmd) != nil {
		return marshalPortForwardSnapshot(portForwardSnapshot{
			SchemaVersion: portForwardSchemaVersion,
			State:         "error",
			Rules:         []portForwardRuleStatus{},
			ErrorMessage:  "invalid_command",
		})
	}
	mgr := b.portForwardMgr()
	switch strings.TrimSpace(cmd.Operation) {
	case "stop_all":
		return marshalPortForwardSnapshot(mgr.stopAll())
	case "status":
		b.mu.Lock()
		server, generation := b.server, b.generation
		b.mu.Unlock()
		if server == nil {
			return marshalPortForwardSnapshot(mgr.statusOrStopIfAtMost(generation))
		}
		return marshalPortForwardSnapshot(mgr.status())
	case "sync":
		b.mu.Lock()
		server, generation, stateDir := b.server, b.generation, b.stateDir
		b.mu.Unlock()
		if server == nil {
			snapshot := mgr.syncGenerationWithHostKeys(cmd.Rules, nil, generation, "")
			if snapshot.ErrorMessage == "" {
				snapshot.State = "stopped"
				snapshot.ErrorMessage = "backend_not_running"
			}
			return marshalPortForwardSnapshot(snapshot)
		}
		hostKeyPath := ""
		if stateDir != "" {
			hostKeyPath = filepath.Join(stateDir, portForwardHostKeyFileName)
		}
		return marshalPortForwardSnapshot(mgr.syncGenerationWithHostKeys(cmd.Rules, server.Dial, generation, hostKeyPath))
	default:
		return marshalPortForwardSnapshot(portForwardSnapshot{
			SchemaVersion: portForwardSchemaVersion,
			State:         "error",
			Rules:         []portForwardRuleStatus{},
			ErrorMessage:  "invalid_operation",
		})
	}
}
