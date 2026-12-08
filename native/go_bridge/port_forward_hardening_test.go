package main

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

func TestPortForwardHalfClosedTCPStreamRefreshesIdleDeadlineDuringActiveTransfer(t *testing.T) {
	prevIdle := portForwardHalfCloseIdleTimeout
	portForwardHalfCloseIdleTimeout = 100 * time.Millisecond
	defer func() {
		portForwardHalfCloseIdleTimeout = prevIdle
	}()

	// Upstream server waits for client half-close (EOF), streams 10 chunks every 35ms (350ms total > 100ms),
	// and on a second connection stalls silent after 1 chunk so the 100ms idle timeout reaps it.
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstreamLn.Close()

	var connIndex atomic.Int32
	go func() {
		for {
			c, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			idx := connIndex.Add(1)
			go func(conn net.Conn, which int32) {
				defer conn.Close()
				req, readErr := io.ReadAll(conn)
				if readErr != nil || string(req) != "GET" {
					return
				}
				if which == 1 {
					for i := 0; i < 10; i++ {
						time.Sleep(35 * time.Millisecond)
						if _, wErr := conn.Write([]byte("chunk;")); wErr != nil {
							return
						}
					}
					return
				}
				_, _ = conn.Write([]byte("head;"))
				// Stall without closing so the proxy's half-close idle deadline must reap it.
				time.Sleep(500 * time.Millisecond)
			}(c, idx)
		}
	}()

	upstreamAddr := upstreamLn.Addr().(*net.TCPAddr)
	localPort := reserveFreeTCPPort(t)
	mgr := newPortForwardManager()
	defer mgr.stopAll()
	snap := mgr.sync([]portForwardRule{{
		ID: "half-close", Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: localPort, TargetHost: "127.0.0.1", TargetPort: upstreamAddr.Port, Enabled: true,
	}}, directDial)
	if snap.Rules[0].State != "listening" {
		t.Fatalf("listener not ready: %+v", snap)
	}

	// 1. Active stream after client half-close runs 3.5x longer than the idle timeout without cutoff.
	c1, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	defer c1.Close()
	if _, err := c1.Write([]byte("GET")); err != nil {
		t.Fatalf("write 1: %v", err)
	}
	if err := c1.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite 1: %v", err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	got1, err := io.ReadAll(c1)
	if err != nil {
		t.Fatalf("read active half-closed stream: %v", err)
	}
	want1 := strings.Repeat("chunk;", 10)
	if string(got1) != want1 {
		t.Fatalf("half-closed stream truncated: got %q (%d bytes), want %q (%d bytes)", string(got1), len(got1), want1, len(want1))
	}

	// 2. Truly idle half-closed stream terminates promptly around portForwardHalfCloseIdleTimeout.
	c2, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.Close()
	_, _ = c2.Write([]byte("GET"))
	_ = c2.(*net.TCPConn).CloseWrite()
	startIdle := time.Now()
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	got2, _ := io.ReadAll(c2)
	elapsed := time.Since(startIdle)
	if string(got2) != "head;" {
		t.Fatalf("idle half-closed stream payload = %q, want %q", string(got2), "head;")
	}
	if elapsed >= 450*time.Millisecond {
		t.Fatalf("idle half-closed stream took %v, expected idle reaper around 100ms", elapsed)
	}
}

func TestPortForwardSSHHalfClosedStreamRefreshesIdleDeadlineAndReapsStuckChannel(t *testing.T) {
	prevIdle := portForwardHalfCloseIdleTimeout
	portForwardHalfCloseIdleTimeout = 120 * time.Millisecond
	defer func() {
		portForwardHalfCloseIdleTimeout = prevIdle
	}()

	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstreamLn.Close()

	var connIndex atomic.Int32
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			c, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			idx := connIndex.Add(1)
			go func(conn net.Conn, which int32) {
				defer conn.Close()
				req, readErr := io.ReadAll(conn)
				if readErr != nil || string(req) != "GET" {
					return
				}
				if which == 1 {
					for i := 0; i < 8; i++ {
						time.Sleep(40 * time.Millisecond)
						if _, wErr := conn.Write([]byte("sshchunk;")); wErr != nil {
							return
						}
					}
					return
				}
				if which == 2 {
					_, _ = conn.Write([]byte("sshhead;"))
					// Stall silent after client half-close until test teardown; SSH channel read deadline must reap it.
					select {
					case <-done:
					case <-time.After(1500 * time.Millisecond):
					}
					return
				}
				_, _ = conn.Write([]byte("after-reap"))
			}(c, idx)
		}
	}()

	sshSrv := startTestSSHServer(t, sshAuthPassword, "alice", "pw", nil)
	defer sshSrv.closeFn()
	sshHost, sshPortText, err := net.SplitHostPort(sshSrv.addr)
	if err != nil {
		t.Fatalf("split ssh addr: %v", err)
	}
	sshPort, _ := strconv.Atoi(sshPortText)
	upstreamPort := upstreamLn.Addr().(*net.TCPAddr).Port
	localPort := reserveFreeTCPPort(t)

	mgr := newPortForwardManager()
	defer mgr.stopAll()
	snap := mgr.sync([]portForwardRule{{
		ID: "ssh-half-close", Mode: portForwardModeSSH, Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: localPort, TargetHost: "127.0.0.1", TargetPort: upstreamPort, Enabled: true,
		SshHost: sshHost, SshPort: sshPort, SshUser: "alice", SshAuthType: sshAuthPassword, SshPassword: "pw",
	}}, directDial)
	if snap.Rules[0].State != "listening" {
		t.Fatalf("ssh listener not ready: %+v", snap)
	}

	// 1. Active SSH stream after client half-close runs 320ms (> 120ms idle timeout) without truncation.
	c1, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	defer c1.Close()
	_, _ = c1.Write([]byte("GET"))
	_ = c1.(*net.TCPConn).CloseWrite()
	_ = c1.SetReadDeadline(time.Now().Add(3 * time.Second))
	got1, err := io.ReadAll(c1)
	if err != nil {
		t.Fatalf("read active ssh half-closed stream: %v", err)
	}
	want1 := strings.Repeat("sshchunk;", 8)
	if string(got1) != want1 {
		t.Fatalf("ssh active half-closed stream = %q, want %q", string(got1), want1)
	}

	// 2. Stuck half-closed SSH channel is reaped around ~120ms idle timeout (not left hanging for 1500ms),
	//    activeConnections returns to 0, and the shared SSH client continues serving new channels.
	c2, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.Close()
	_, _ = c2.Write([]byte("GET"))
	_ = c2.(*net.TCPConn).CloseWrite()
	startIdle := time.Now()
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	got2, _ := io.ReadAll(c2)
	elapsed := time.Since(startIdle)
	if string(got2) != "sshhead;" {
		t.Fatalf("stuck ssh half-closed payload = %q, want %q", string(got2), "sshhead;")
	}
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("stuck ssh half-closed channel took %v (SSH channel ignored SetReadDeadline!)", elapsed)
	}
	waitForRuleStatus(t, mgr, "ssh-half-close", func(st portForwardRuleStatus) bool {
		return st.ActiveConnections == 0
	})

	// 3. Subsequent connection reuses the healthy SSH tunnel cleanly.
	c3, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial 3: %v", err)
	}
	defer c3.Close()
	_, _ = c3.Write([]byte("GET"))
	_ = c3.(*net.TCPConn).CloseWrite()
	_ = c3.SetReadDeadline(time.Now().Add(2 * time.Second))
	got3, err := io.ReadAll(c3)
	if err != nil || string(got3) != "after-reap" {
		t.Fatalf("post-reap ssh connection = %q, err=%v", string(got3), err)
	}
}



