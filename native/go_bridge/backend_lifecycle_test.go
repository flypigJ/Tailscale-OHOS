package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"tailscale.com/client/local"
	"tailscale.com/hostinfo"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/net/memnet"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func TestStopReleasesProductionStateLease(t *testing.T) {
	root := privateUpgradeTestDirectory(t)
	lease, err := prepareEngineStateUpgrade(root)
	if err != nil {
		t.Fatal(err)
	}
	controller := &backendController{engineLease: lease}
	if _, err := acquireEngineStateLease(root); err == nil {
		t.Fatal("active identity lease was not exclusive")
	}
	controller.stop()
	reopened, err := acquireEngineStateLease(root)
	if err != nil {
		t.Fatalf("stop retained the identity lease: %v", err)
	}
	defer reopened.Close()
	if controller.engineLease != nil {
		t.Fatal("stopped controller retains lease")
	}
}

func TestRejectedStateUpgradeClosesTunAndPreservesState(t *testing.T) {
	base := t.TempDir()
	profile := controlServerStateDir(base, "https://controlplane.tailscale.com")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(profile, engineUpgradeMarker)
	if err := os.WriteFile(marker, []byte("invalid-existing-marker"), 0600); err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	device, err := newHarmonyTunDevice(int(reader.Fd()), 1280)
	if err != nil {
		t.Fatal(err)
	}
	fd := int(device.File().Fd())
	controller := &backendController{}
	result := controller.startWithDevice(base, "test", "https://controlplane.tailscale.com", device)
	if result != "FAILED | backend start | private state upgrade" || controller.server != nil || controller.engineLease != nil {
		t.Fatal("unverified state reached server startup")
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != unix.EBADF {
		t.Fatal("rejected duplicate TUN retained")
	}
	if bytes, err := os.ReadFile(marker); err != nil || string(bytes) != "invalid-existing-marker" {
		t.Fatal("existing state marker overwritten")
	}
	lease, err := acquireEngineStateLease(profile)
	if err != nil {
		t.Fatal("failed upgrade leaked identity lock")
	}
	lease.Close()
}

func TestRejectedStartClosesUnclaimedTun(t *testing.T) {
	for _, scenario := range []string{"invalid-control", "already-starting"} {
		t.Run(scenario, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			device, err := newHarmonyTunDevice(int(reader.Fd()), 1280)
			if err != nil {
				t.Fatal(err)
			}
			defer device.Close()
			fd := int(device.File().Fd())
			controller := &backendController{}
			control := "not-a-url"
			if scenario == "already-starting" {
				controller.starting = true
				control = "https://controlplane.tailscale.com"
			}
			result := controller.startWithDevice(t.TempDir(), "test", control, device)
			if scenario == "invalid-control" && !strings.HasPrefix(result, "FAILED") {
				t.Fatal(result)
			}
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != unix.EBADF {
				t.Fatalf("unclaimed duplicate still open: %v", err)
			}
			if _, err := reader.Stat(); err != nil {
				t.Fatalf("caller descriptor was closed: %v", err)
			}
		})
	}
}

func TestConcurrentStopAndRestartSerializeLeaseWithoutBlockingStatus(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	const controlURL = "http://127.0.0.1:1"
	profile := controlServerStateDir(base, controlURL)
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profile, 0700); err != nil {
		t.Fatal(err)
	}
	lease, err := prepareEngineStateUpgrade(profile)
	if err != nil {
		t.Fatal(err)
	}

	inTeardown := make(chan struct{})
	allowLeaseClose := make(chan struct{})
	controller := &backendController{
		engineLease: lease,
		onStopBeforeLeaseClose: func() {
			close(inTeardown)
			<-allowLeaseClose
		},
	}
	defer controller.stop()

	stopDone := make(chan string, 1)
	go func() {
		stopDone <- controller.stop()
	}()

	select {
	case <-inTeardown:
	case <-time.After(3 * time.Second):
		t.Fatal("stop() did not reach teardown hook")
	}

	// b.mu must NOT be held during server/lease teardown, so status() stays non-blocking.
	statusDone := make(chan string, 1)
	go func() {
		statusDone <- controller.status()
	}()
	select {
	case gotStatus := <-statusDone:
		if gotStatus != "STOPPED | backend not started" {
			t.Fatalf("status() during teardown = %q, want STOPPED | backend not started", gotStatus)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("status() blocked on lifecycle teardown")
	}

	// Clear hook before restart's subsequent cleanup.
	controller.mu.Lock()
	controller.onStopBeforeLeaseClose = nil
	controller.mu.Unlock()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	restartDone := make(chan string, 1)
	go func() {
		restartDone <- controller.restartWithTun(base, "HUAWEI Mate 60", "5.0.0", controlURL, int(reader.Fd()))
	}()

	// Give restartWithTun time to contend on lifecycleMu while lease is still held.
	time.Sleep(25 * time.Millisecond)
	close(allowLeaseClose)

	select {
	case stopRes := <-stopDone:
		if stopRes != "OK | backend stopped" {
			t.Fatalf("stop() = %q", stopRes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop() timed out")
	}

	select {
	case restartRes := <-restartDone:
		if restartRes != "OK | VPN backend starting | persistent private state" {
			t.Fatalf("concurrent restartWithTun() = %q, want OK | VPN backend starting | persistent private state", restartRes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restartWithTun() timed out waiting on lifecycleMu")
	}
}

func TestRestartWithTunClearsWarmCachesAndRefreshesHostinfo(t *testing.T) {
	updateActiveHarmonyHostinfo("5.0.0", "HUAWEI Mate 60 Pro")
	firstInfo := hostinfo.New()
	if firstInfo.OS != "HarmonyOS" || firstInfo.OSVersion != "5.0.0" || firstInfo.DeviceModel != "Mate 60 Pro" {
		t.Fatalf("first hostinfo.New() = %+v", firstInfo)
	}

	updateActiveHarmonyHostinfo("6.0.0", "HUAWEI Pura 80 Ultra")
	secondInfo := hostinfo.New()
	if secondInfo.OS != "HarmonyOS" || secondInfo.OSVersion != "6.0.0" || secondInfo.DeviceModel != "Pura 80 Ultra" {
		t.Fatalf("second hostinfo.New() remained stale: %+v", secondInfo)
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	peerKey := key.NewNode().Public()
	controller := &backendController{
		taildriveWarmAt:     map[string]time.Time{"nas": time.Now()},
		taildriveDAVReadyAt: map[string]time.Time{"nas": time.Now()},
		peerHostinfoGen:     1,
		peerHostinfo: map[key.NodePublic]cachedPeerHostinfo{
			peerKey: {osName: "linux", osVersion: "6.12", expiresAt: time.Now().Add(time.Minute)},
		},
	}

	res := controller.restartWithTun(t.TempDir(), "HUAWEI Pura 80 Ultra", "6.0.0", "not-a-url", int(reader.Fd()))
	if res != "FAILED | backend start | invalid control server" {
		t.Fatalf("restartWithTun with invalid control = %q", res)
	}
	if controller.taildriveWarmAt != nil || controller.taildriveDAVReadyAt != nil {
		t.Fatal("restartWithTun did not clear Taildrive warm caches")
	}
	if controller.peerHostinfo != nil || controller.peerHostinfoGen != 0 {
		t.Fatal("restartWithTun did not clear peerHostinfo cache")
	}
}

func TestRestartWithTunAttachesInPlaceToPendingServerAndRotatesDnsSession(t *testing.T) {
	base := t.TempDir()
	const controlURL = "https://controlplane.tailscale.com"
	profile := controlServerStateDir(base, controlURL)
	pendingTun := newPendingHarmonyTunDevice(1280)
	defer pendingTun.Close()

	server := &tsnet.Server{ControlURL: controlURL}
	dnsAdapter := &harmonyDNSConfigurator{}
	initialSession := "initial-session-token"
	controller := &backendController{
		server:     server,
		stateDir:   profile,
		starting:   true,
		phase:      "ready",
		tunDevice:  pendingTun,
		dnsRuntime: dnsAdapter,
		dnsObservation: dnsConfigObservation{
			session: initialSession,
		},
	}

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])

	res := controller.restartWithTun(base, "HUAWEI Pura 80 Pro", "6.0.0", controlURL, fds[0])
	if res != "OK | VPN backend starting | persistent private state" {
		t.Fatalf("restartWithTun in-place result = %q", res)
	}
	if controller.server != server {
		t.Fatal("restartWithTun replaced existing tsnet.Server instead of attaching in place")
	}
	if controller.dnsRuntime != dnsAdapter {
		t.Fatal("restartWithTun cleared dnsRuntime on in-place attach")
	}
	if !pendingTun.isAttached() || !controller.externalTun {
		t.Fatal("restartWithTun did not mark pending TUN as attached")
	}
	if controller.dnsObservation.session == "" || controller.dnsObservation.session == initialSession {
		t.Fatalf("restartWithTun did not rotate DNS observation session: got %q", controller.dnsObservation.session)
	}
}

func TestRestartWithTunFallsBackWithLiveDescriptorWhenPendingTunClosed(t *testing.T) {
	base := t.TempDir()
	const controlURL = "https://controlplane.tailscale.com"
	profile := controlServerStateDir(base, controlURL)
	pendingTun := newPendingHarmonyTunDevice(1280)
	if err := pendingTun.Close(); err != nil {
		t.Fatal(err)
	}

	controller := &backendController{
		server:    &tsnet.Server{ControlURL: controlURL},
		stateDir:  profile,
		tunDevice: pendingTun,
	}
	defer controller.stop()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])

	res := controller.restartWithTun(base, "HUAWEI Pura 80 Pro", "6.0.0", controlURL, fds[0])
	if res != "OK | VPN backend starting | persistent private state" {
		t.Fatalf("restartWithTun fallback result = %q", res)
	}
	if controller.tunDevice == nil || controller.tunDevice == pendingTun {
		t.Fatal("restartWithTun did not allocate a fresh fallback TUN device")
	}
	fallbackFile := controller.tunDevice.File()
	if fallbackFile == nil {
		t.Fatal("fallback TUN device has nil file")
	}
	if _, fdErr := unix.FcntlInt(fallbackFile.Fd(), unix.F_GETFD, 0); fdErr != nil {
		t.Fatalf("fallback TUN descriptor was already closed: %v", fdErr)
	}
}

func TestSetStartErrorForReleasesServerAndLeaseAllowingRetry(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	const controlURL = "https://controlplane.tailscale.com"
	profile := controlServerStateDir(base, controlURL)
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profile, 0700); err != nil {
		t.Fatal(err)
	}
	lease, err := prepareEngineStateUpgrade(profile)
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	device, err := newHarmonyTunDevice(int(reader.Fd()), 1280)
	if err != nil {
		t.Fatal(err)
	}
	fd := int(device.File().Fd())
	server := &tsnet.Server{ControlURL: controlURL}
	controller := &backendController{
		server:      server,
		engineLease: lease,
		tunDevice:   device,
		starting:    true,
		generation:  1,
		stateDir:    profile,
		dnsInput: dnsStartupInput{
			sequence:       2,
			staged:         true,
			enabled:        true,
			tailnetEnabled: true,
			resolvers:      []string{"192.0.2.53"},
		},
	}

	controller.setStartErrorFor(server, 1, errors.New("boom"))
	if got := controller.status(); got != "FAILED | backend start | boom" {
		t.Fatalf("status() after setStartErrorFor = %q", got)
	}
	if controller.server != nil || controller.engineLease != nil || controller.tunDevice != nil || controller.starting {
		t.Fatalf("setStartErrorFor retained resources: server=%v lease=%v tun=%v starting=%v",
			controller.server != nil, controller.engineLease != nil, controller.tunDevice != nil, controller.starting)
	}
	if controller.dnsInput.staged || controller.dnsInput.enabled || controller.dnsInput.tailnetEnabled ||
		controller.dnsInput.resolvers != nil || controller.dnsInput.sequence != 2 {
		t.Fatalf("setStartErrorFor left dirty dnsInput or clobbered sequence: %+v", controller.dnsInput)
	}
	if _, fdErr := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); fdErr != unix.EBADF {
		t.Fatalf("failed startup TUN descriptor was not closed: %v", fdErr)
	}
	reopened, err := acquireEngineStateLease(profile)
	if err != nil {
		t.Fatalf("setStartErrorFor leaked engine state lock: %v", err)
	}
	reopened.Close()

	// Subsequent retry must not be swallowed by a stale server guard.
	retryResult := controller.startWithDevice(base, "test", "not-a-url", nil)
	if retryResult != "FAILED | backend start | invalid control server" {
		t.Fatalf("retry startWithDevice = %q, want invalid control server", retryResult)
	}
}

func TestVpnConfigOpportunisticallyRestoresPersistedExitNodeAfterTimeout(t *testing.T) {
	stateDir := t.TempDir()
	if err := writeExitNodeChoice(stateDir, "peer-exit"); err != nil {
		t.Fatal(err)
	}
	if err := writeNetworkPreferences(stateDir, networkPreferences{
		RouteAll:               false,
		ExitNodeAllowLANAccess: true,
	}); err != nil {
		t.Fatal(err)
	}

	allowedIPs := views.SliceOf([]netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/0"),
		netip.MustParsePrefix("::/0"),
	})
	var mu sync.Mutex
	currentPrefs := ipn.Prefs{RouteAll: true, ExitNodeID: ""}
	patchCalls := 0
	listener := memnet.Listen("local-tailscaled.sock:80")
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/localapi/v0/status":
			status := ipnstate.Status{
				BackendState: "Running",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.9")},
				Peer: map[key.NodePublic]*ipnstate.PeerStatus{
					key.NewNode().Public(): {
						ID:             tailcfg.StableNodeID("peer-exit"),
						HostName:       "exit-node",
						ExitNodeOption: true,
						AllowedIPs:     &allowedIPs,
					},
				},
			}
			json.NewEncoder(w).Encode(status)
		case "/localapi/v0/prefs":
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodPatch {
				var mp ipn.MaskedPrefs
				if err := json.NewDecoder(r.Body).Decode(&mp); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				patchCalls++
				if mp.RouteAllSet {
					currentPrefs.RouteAll = mp.RouteAll
				}
				if mp.CorpDNSSet {
					currentPrefs.CorpDNS = mp.CorpDNS
				}
				if mp.ExitNodeAllowLANAccessSet {
					currentPrefs.ExitNodeAllowLANAccess = mp.ExitNodeAllowLANAccess
				}
				if mp.ExitNodeIDSet {
					currentPrefs.ExitNodeID = mp.ExitNodeID
				}
			}
			json.NewEncoder(w).Encode(currentPrefs)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go srv.Serve(listener)
	defer srv.Close()

	server := &tsnet.Server{ControlURL: "https://controlplane.tailscale.com"}
	client := &local.Client{OmitAuth: true, Dial: listener.Dial}
	controller := &backendController{
		server:     server,
		client:     client,
		stateDir:   stateDir,
		generation: 1,
		dnsInput:   dnsStartupInput{tailnetEnabled: true},
	}

	got := controller.vpnConfig()
	if got != "100.64.0.9||0.0.0.0/0,::/0" {
		t.Fatalf("vpnConfig() = %q, want 100.64.0.9||0.0.0.0/0,::/0", got)
	}
	if patchCalls != 1 {
		t.Fatalf("EditPrefs patchCalls = %d, want 1", patchCalls)
	}
	mu.Lock()
	if currentPrefs.ExitNodeID != tailcfg.StableNodeID("peer-exit") || currentPrefs.RouteAll || !currentPrefs.ExitNodeAllowLANAccess || !currentPrefs.CorpDNS {
		t.Fatalf("restored prefs = %+v", currentPrefs)
	}
	mu.Unlock()

	// Unknown/unavailable exit node must remain fail-closed without patching prefs.
	if err := writeExitNodeChoice(stateDir, "missing-exit"); err != nil {
		t.Fatal(err)
	}
	gotMissing := controller.vpnConfig()
	if gotMissing != "FAILED | VPN config | exit node restore pending" {
		t.Fatalf("vpnConfig() with missing exit node = %q", gotMissing)
	}
	if patchCalls != 1 {
		t.Fatalf("missing exit node unexpectedly patched prefs: patchCalls=%d", patchCalls)
	}
}
