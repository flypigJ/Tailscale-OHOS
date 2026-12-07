package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func directDial(ctx context.Context, network, address string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

func waitForRuleStatus(t *testing.T, mgr *portForwardManager, id string, ok func(portForwardRuleStatus) bool) portForwardRuleStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last portForwardRuleStatus
	for time.Now().Before(deadline) {
		for _, st := range mgr.status().Rules {
			if st.ID == id {
				last = st
				if ok(st) {
					return st
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("rule %q never reached the expected status, last=%+v", id, last)
	return last
}

// A LAN-enabled rule must not also listen on IPv6 [::], where a cellular public address
// would expose an unauthenticated proxy into the tailnet.
func TestPortForwardLANBindIsIPv4Only(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	port := reserveFreeTCPPort(t)
	mgr := newPortForwardManager()
	defer mgr.stopAll()
	snap := mgr.sync([]portForwardRule{{
		ID: "lan", Protocol: "tcp", BindAddr: "0.0.0.0", LocalPort: port,
		TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}, directDial)
	if snap.Rules[0].State != "listening" {
		t.Fatalf("lan rule not listening: %+v", snap.Rules[0])
	}
	if conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second); err != nil {
		t.Fatalf("IPv4 clients must still connect: %v", err)
	} else {
		_ = conn.Close()
	}
	if conn, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)), time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("LAN rule accepted an IPv6 connection")
	}
}

func TestPortForwardLANPeerFilter(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": true, "192.168.1.20": true, "10.1.2.3": true, "172.16.0.9": true,
		"169.254.10.1": true, "100.101.102.103": true, "fd7a:115c:a1e0::1": true, "fe80::1": true,
		"8.8.8.8": false, "2001:db8::1": false, "203.0.113.7": false,
	} {
		ip := net.ParseIP(addr)
		if got := isPortForwardPeerAllowed(&net.TCPAddr{IP: ip, Port: 5000}); got != want {
			t.Errorf("TCP peer %s allowed=%v, want %v", addr, got, want)
		}
		if got := isPortForwardPeerAllowed(&net.UDPAddr{IP: ip, Port: 5000}); got != want {
			t.Errorf("UDP peer %s allowed=%v, want %v", addr, got, want)
		}
	}
}

// A sync that captured the server before a backend restart must not bind listeners after the
// restart retired that server; otherwise ports stay "listening" with a dead dialer.
func TestPortForwardRetiredGenerationCannotBindListeners(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	port := reserveFreeTCPPort(t)
	rules := []portForwardRule{{
		ID: "gen", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: port,
		TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}
	mgr := newPortForwardManager()
	defer mgr.stopAll()

	mgr.retire(2)
	stale := mgr.syncGeneration(rules, directDial, 1)
	if stale.ErrorMessage != "stale_backend" {
		t.Fatalf("stale sync = %+v, want stale_backend", stale)
	}
	if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err != nil {
		t.Fatalf("stale sync bound the port: %v", err)
	} else {
		_ = ln.Close()
	}

	var oldDials, newDials atomic.Int32
	oldDial := func(ctx context.Context, network, address string) (net.Conn, error) {
		oldDials.Add(1)
		return directDial(ctx, network, address)
	}
	newDial := func(ctx context.Context, network, address string) (net.Conn, error) {
		newDials.Add(1)
		return directDial(ctx, network, address)
	}
	if snap := mgr.syncGeneration(rules, oldDial, 2); snap.Rules[0].State != "listening" {
		t.Fatalf("current generation sync failed: %+v", snap)
	}
	if snap := mgr.syncGeneration(rules, newDial, 3); snap.Rules[0].State != "listening" {
		t.Fatalf("newer generation sync failed: %+v", snap)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial forwarder: %v", err)
	}
	_, _ = conn.Write([]byte("x"))
	buf := make([]byte, 1)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Read(buf)
	_ = conn.Close()
	if newDials.Load() != 1 || oldDials.Load() != 0 {
		t.Fatalf("a newer backend must rebuild listeners with its own dialer: old=%d new=%d", oldDials.Load(), newDials.Load())
	}
}

func TestPortForwardBackendStopRetiresItsGeneration(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	port := reserveFreeTCPPort(t)
	rules := []portForwardRule{{
		ID: "ctl", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: port,
		TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}
	var controller backendController
	controller.generation = 5
	mgr := controller.portForwardMgr()
	if snap := mgr.syncGeneration(rules, directDial, 5); snap.Rules[0].State != "listening" {
		t.Fatalf("sync failed: %+v", snap)
	}
	if res := controller.stop(); res != "OK | backend stopped" {
		t.Fatalf("stop() = %q", res)
	}
	if snap := mgr.syncGeneration(rules, directDial, 5); snap.ErrorMessage != "stale_backend" {
		t.Fatalf("sync from the stopped backend = %+v, want stale_backend", snap)
	}
}

func TestPortForwardListenerFailureIsReported(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	port := reserveFreeTCPPort(t)
	mgr := newPortForwardManager()
	defer mgr.stopAll()
	mgr.sync([]portForwardRule{{
		ID: "dead", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: port,
		TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}, directDial)
	mgr.mu.Lock()
	af := mgr.active["dead"]
	af.mu.Lock()
	listeners := append([]net.Listener(nil), af.listeners...)
	af.mu.Unlock()
	mgr.mu.Unlock()
	for _, ln := range listeners {
		_ = ln.Close()
	}
	st := waitForRuleStatus(t, mgr, "dead", func(st portForwardRuleStatus) bool { return st.ErrorCode == "listener_failed" })
	if st.State != "error" {
		t.Fatalf("a rule without a working listener must not report listening: %+v", st)
	}
}

func TestPortForwardBracketedIPv6HostsAreNormalized(t *testing.T) {
	direct, code, _ := validatePortForwardRule(portForwardRule{
		ID: "v6", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: 20001,
		TargetHost: "[fd7a:115c:a1e0::1]", TargetPort: 80, Enabled: true,
	})
	if code != "" || direct.TargetHost != "fd7a:115c:a1e0::1" {
		t.Fatalf("direct bracketed IPv6 = (%q, %q)", direct.TargetHost, code)
	}
	viaSSH, code, _ := validatePortForwardRule(portForwardRule{
		ID: "v6s", Mode: portForwardModeSSH, Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: 20002,
		TargetHost: "[::1]", TargetPort: 80, Enabled: true,
		SshHost: "[fd7a:115c:a1e0::2]", SshUser: "u", SshAuthType: sshAuthTailscale,
	})
	if code != "" || viaSSH.TargetHost != "::1" || viaSSH.SshHost != "fd7a:115c:a1e0::2" {
		t.Fatalf("ssh bracketed IPv6 = (%q, %q, %q)", viaSSH.TargetHost, viaSSH.SshHost, code)
	}
}

// The first SSH connection pins the host key; a different key on a later connection must be
// refused instead of sending the password or key to an impostor.
func TestPortForwardSSHHostKeyPinnedOnFirstUse(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	srvA := startTestSSHServer(t, sshAuthPassword, "alice", "pw", nil)
	defer srvA.closeFn()
	srvB := startTestSSHServer(t, sshAuthPassword, "alice", "pw", nil)
	defer srvB.closeFn()
	var target atomic.Value
	target.Store(srvA.addr)
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "ssh.test:22" {
			address = target.Load().(string)
		}
		return directDial(ctx, network, address)
	}
	pinFile := filepath.Join(t.TempDir(), "port-forward-ssh-host-keys.json")
	port := reserveFreeTCPPort(t)
	rule := portForwardRule{
		ID: "pin", Mode: portForwardModeSSH, Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: port,
		TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
		SshHost: "ssh.test", SshPort: 22, SshUser: "alice", SshAuthType: sshAuthPassword, SshPassword: "pw",
	}
	roundTrip := func() error {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("ping")); err != nil {
			return err
		}
		buf := make([]byte, 4)
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err = conn.Read(buf)
		return err
	}

	mgr := newPortForwardManager()
	mgr.setHostKeyFile(pinFile)
	mgr.sync([]portForwardRule{rule}, dial)
	if err := roundTrip(); err != nil {
		t.Fatalf("first SSH connection should pin and succeed: %v", err)
	}
	mgr.stopAll()
	if _, err := os.Stat(pinFile); err != nil {
		t.Fatalf("pin was not persisted: %v", err)
	}

	// A new manager (app restart) talks to a server with a different host key.
	target.Store(srvB.addr)
	restarted := newPortForwardManager()
	defer restarted.stopAll()
	restarted.setHostKeyFile(pinFile)
	restarted.sync([]portForwardRule{rule}, dial)
	_ = roundTrip()
	st := waitForRuleStatus(t, restarted, "pin", func(st portForwardRuleStatus) bool { return st.ErrorCode != "" })
	if st.ErrorCode != "ssh_host_key_changed" {
		t.Fatalf("changed host key error = %q, want ssh_host_key_changed", st.ErrorCode)
	}
	if srvB.sessionCount.Load() != 0 {
		t.Fatalf("authenticated to a server with an unpinned host key")
	}

	// Deleting the rule forgets its pin, so a re-created rule can trust the new key.
	restarted.sync(nil, dial)
	restarted.sync([]portForwardRule{rule}, dial)
	if err := roundTrip(); err != nil {
		t.Fatalf("a rule re-created after deletion should pin the new key: %v", err)
	}
}

func TestPortForwardStaleStoppedSyncAndStatusDoNotKillNewerGeneration(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	port := reserveFreeTCPPort(t)
	pinA := filepath.Join(t.TempDir(), "profile-a-pins.json")
	pinB := filepath.Join(t.TempDir(), "profile-b-pins.json")
	if err := os.WriteFile(pinB, []byte(`{"ssh-rule|100.64.0.9:22":"SHA256:keepme"}`), 0o600); err != nil {
		t.Fatalf("seed pinB: %v", err)
	}
	rules := []portForwardRule{
		{
			ID: "gen2", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: port,
			TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
		},
		{
			ID: "ssh-rule", Mode: portForwardModeSSH, Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: port + 1,
			TargetHost: "127.0.0.1", TargetPort: 80, Enabled: false,
			SshHost: "100.64.0.9", SshPort: 22, SshUser: "ops", SshAuthType: sshAuthTailscale,
		},
	}

	mgr := newPortForwardManager()
	defer mgr.stopAll()
	snap := mgr.syncGenerationWithHostKeys(rules, directDial, 2, pinB)
	if snap.Rules[0].State != "listening" {
		t.Fatalf("gen2 not listening: %+v", snap)
	}

	// Delayed "status" and stopped "sync" from older generation 1 must not tear down generation 2
	// or switch m.hostKeys back to profile A.
	stFromOldStatus := mgr.statusOrStopIfAtMost(1)
	if stFromOldStatus.Rules[0].State != "listening" {
		t.Fatalf("old status call stopped generation 2: %+v", stFromOldStatus)
	}
	staleStoppedSync := mgr.syncGenerationWithHostKeys(nil, nil, 1, pinA)
	if staleStoppedSync.ErrorMessage != "stale_backend" {
		t.Fatalf("stale stopped sync = %+v, want stale_backend", staleStoppedSync)
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second); err != nil {
		t.Fatalf("generation 2 listener was killed by stale call: %v", err)
	} else {
		_ = conn.Close()
	}
	mgr.mu.Lock()
	gotPath := mgr.hostKeys.path
	mgr.mu.Unlock()
	if gotPath != pinB {
		t.Fatalf("hostKeys.path = %q, want %q", gotPath, pinB)
	}

	// A stopped sync at the current generation stops listeners without wiping persisted pins on disk.
	mgr.syncGenerationWithHostKeys(nil, nil, 2, pinB)
	rawPinB, err := os.ReadFile(pinB)
	if err != nil || string(rawPinB) != `{"ssh-rule|100.64.0.9:22":"SHA256:keepme"}` {
		t.Fatalf("stopped sync modified persisted host-key pins: %q, err=%v", string(rawPinB), err)
	}
}

func TestPortForwardUDPStopResetsActiveConnectionsAndClosedSnapshot(t *testing.T) {
	echoHost, echoPort, stopEcho := startUDPEchoServer(t)
	defer stopEcho()
	localPort := reserveFreeUDPPort(t)
	mgr := newPortForwardManager()
	defer mgr.stopAll()
	mgr.sync([]portForwardRule{{
		ID: "u1", Protocol: "udp", BindAddr: "127.0.0.1",
		LocalPort: localPort, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}, directDial)

	conn, err := net.DialTimeout("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("hi"))
	buf := make([]byte, 16)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Read(buf)

	mgr.mu.Lock()
	af := mgr.active["u1"]
	mgr.mu.Unlock()
	if af.activeConns.Load() < 1 {
		t.Fatalf("expected active UDP session before stop")
	}
	af.stop()
	if got := af.activeConns.Load(); got != 0 {
		t.Fatalf("activeConns after stop() = %d, want 0", got)
	}
	if st := af.snapshotStatus(); st.State != "stopped" {
		t.Fatalf("snapshotStatus after stop() = %q, want stopped", st.State)
	}
}

