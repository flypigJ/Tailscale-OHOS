package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tailscale.com/tsnet"
)

func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free tcp port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func reserveFreeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free udp port: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port
}

func startTCPEchoServer(t *testing.T) (string, int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("start tcp echo server: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port, func() {
		_ = ln.Close()
		<-done
	}
}

func startUDPEchoServer(t *testing.T) (string, int, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("start udp echo server: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, from, readErr := pc.ReadFrom(buf)
			if readErr != nil {
				return
			}
			_, _ = pc.WriteTo(buf[:n], from)
		}
	}()
	addr := pc.LocalAddr().(*net.UDPAddr)
	return addr.IP.String(), addr.Port, func() {
		_ = pc.Close()
		<-done
	}
}

func TestPortForwardRuleValidationAndConflictDetection(t *testing.T) {
	mgr := newPortForwardManager()
	defer mgr.stopAll()

	tcpPort := reserveFreeTCPPort(t)
	udpPort := tcpPort
	if udpPort < 1024 {
		udpPort = reserveFreeUDPPort(t)
	}

	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}

	snap := mgr.sync([]portForwardRule{
		{ID: "", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: tcpPort, TargetHost: "100.64.0.2", TargetPort: 80, Enabled: true},
		{ID: "bad-proto", Protocol: "sctp", BindAddr: "127.0.0.1", LocalPort: tcpPort, TargetHost: "100.64.0.2", TargetPort: 80, Enabled: true},
		{ID: "bad-bind", Protocol: "tcp", BindAddr: "192.168.1.1", LocalPort: tcpPort, TargetHost: "100.64.0.2", TargetPort: 80, Enabled: true},
		{ID: "bad-local-port", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: 80, TargetHost: "100.64.0.2", TargetPort: 80, Enabled: true},
		{ID: "bad-target-port", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: tcpPort, TargetHost: "100.64.0.2", TargetPort: 70000, Enabled: true},
		{ID: "bad-host", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: tcpPort, TargetHost: "nas.ts.net:8080", TargetPort: 80, Enabled: true},
		{ID: "bad-unspec", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: tcpPort, TargetHost: "0.0.0.0", TargetPort: 80, Enabled: true},
		{ID: "ok-tcp", Protocol: "tcp", BindAddr: "127.0.0.1", LocalPort: tcpPort, TargetHost: "nas.tailnet.ts.net", TargetPort: 8080, Enabled: true},
		{ID: "dup-tcp", Protocol: "tcp", BindAddr: "0.0.0.0", LocalPort: tcpPort, TargetHost: "100.64.0.3", TargetPort: 9090, Enabled: true},
		{ID: "ok-udp-same-port", Protocol: "udp", BindAddr: "127.0.0.1", LocalPort: udpPort, TargetHost: "fd7a:115c:a1e0::1", TargetPort: 5353, Enabled: true},
	}, dial)

	if snap.State != "running" {
		t.Fatalf("snapshot state = %q, want running", snap.State)
	}
	wantCodes := map[string]string{
		"":                "invalid_id",
		"bad-proto":       "invalid_protocol",
		"bad-bind":        "invalid_bind_addr",
		"bad-local-port":  "invalid_local_port",
		"bad-target-port": "invalid_target_port",
		"bad-host":        "invalid_target_host",
		"bad-unspec":      "invalid_target_host",
		"dup-tcp":         "port_conflict",
	}
	byID := make(map[string]portForwardRuleStatus, len(snap.Rules))
	for _, st := range snap.Rules {
		byID[st.ID] = st
	}
	for id, wantErr := range wantCodes {
		st, ok := byID[id]
		if !ok {
			t.Fatalf("missing status for %q", id)
		}
		if st.State != "error" || st.ErrorCode != wantErr {
			t.Fatalf("rule %q = (%s, %s), want (error, %s)", id, st.State, st.ErrorCode, wantErr)
		}
	}
	if byID["ok-tcp"].State != "listening" {
		t.Fatalf("ok-tcp state = %q (%s), want listening", byID["ok-tcp"].State, byID["ok-tcp"].ErrorCode)
	}
	if byID["ok-udp-same-port"].State != "listening" {
		t.Fatalf("ok-udp-same-port state = %q (%s), want listening", byID["ok-udp-same-port"].State, byID["ok-udp-same-port"].ErrorCode)
	}

	tooMany := make([]portForwardRule, maxPortForwardRules+1)
	for i := range tooMany {
		tooMany[i] = portForwardRule{
			ID: "r-" + strconv.Itoa(i), Protocol: "tcp", BindAddr: "127.0.0.1",
			LocalPort: 20000 + i, TargetHost: "100.64.0.2", TargetPort: 80, Enabled: false,
		}
	}
	overSnap := mgr.sync(tooMany, dial)
	if overSnap.State != "error" || overSnap.ErrorMessage != "too_many_rules" {
		t.Fatalf("over limit snap = %+v, want error/too_many_rules", overSnap)
	}
}

func TestPortForwardTCPEchoAndCounters(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()

	localPort := reserveFreeTCPPort(t)
	mgr := newPortForwardManager()
	defer mgr.stopAll()

	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
	snap := mgr.sync([]portForwardRule{{
		ID: "tcp-1", Name: "Echo", Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: localPort, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}, dial)
	if len(snap.Rules) != 1 || snap.Rules[0].State != "listening" {
		t.Fatalf("unexpected sync snapshot: %+v", snap)
	}

	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial local forwarder: %v", err)
	}

	payload := []byte("hello-tailscale-port-forward")
	if _, err := conn.Write(payload); err != nil {
		_ = conn.Close()
		t.Fatalf("write forwarded tcp: %v", err)
	}
	reply := make([]byte, len(payload))
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(conn, reply); err != nil {
		_ = conn.Close()
		t.Fatalf("read forwarded tcp: %v", err)
	}
	if !bytes.Equal(reply, payload) {
		_ = conn.Close()
		t.Fatalf("echo mismatch: got %q, want %q", reply, payload)
	}

	midStatus := mgr.status()
	if midStatus.Rules[0].ActiveConnections != 1 {
		_ = conn.Close()
		t.Fatalf("activeConnections = %d, want 1", midStatus.Rules[0].ActiveConnections)
	}
	_ = conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.status().Rules[0]
		if st.ActiveConnections == 0 && st.TxBytes == int64(len(payload)) && st.RxBytes == int64(len(payload)) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	finalSt := mgr.status().Rules[0]
	t.Fatalf("unexpected final counters: active=%d tx=%d rx=%d", finalSt.ActiveConnections, finalSt.TxBytes, finalSt.RxBytes)
}

func TestPortForwardUDPEchoAndSession(t *testing.T) {
	echoHost, echoPort, stopEcho := startUDPEchoServer(t)
	defer stopEcho()

	localPort := reserveFreeUDPPort(t)
	mgr := newPortForwardManager()
	defer mgr.stopAll()

	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
	snap := mgr.sync([]portForwardRule{{
		ID: "udp-1", Protocol: "udp", BindAddr: "127.0.0.1",
		LocalPort: localPort, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}, dial)
	if len(snap.Rules) != 1 || snap.Rules[0].State != "listening" {
		t.Fatalf("unexpected udp sync snapshot: %+v", snap)
	}

	conn, err := net.DialTimeout("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial udp forwarder: %v", err)
	}
	defer conn.Close()

	payload := []byte("udp-ping-payload")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write udp: %v", err)
	}
	buf := make([]byte, 128)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read udp reply: %v", err)
	}
	if !bytes.Equal(buf[:n], payload) {
		t.Fatalf("udp reply = %q, want %q", buf[:n], payload)
	}

	st := mgr.status().Rules[0]
	if st.ActiveConnections < 1 || st.TxBytes != int64(len(payload)) || st.RxBytes != int64(len(payload)) {
		t.Fatalf("unexpected udp counters: %+v", st)
	}
}

func TestPortForwardDiffReconcilePreservesUnchanged(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()

	portA := reserveFreeTCPPort(t)
	portB := reserveFreeTCPPort(t)
	portC := reserveFreeTCPPort(t)
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen busy port: %v", err)
	}
	defer busyLn.Close()
	busyPort := busyLn.Addr().(*net.TCPAddr).Port

	mgr := newPortForwardManager()
	defer mgr.stopAll()
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}

	ruleA := portForwardRule{
		ID: "a", Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: portA, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}
	ruleB := portForwardRule{
		ID: "b", Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: portB, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}
	snap1 := mgr.sync([]portForwardRule{ruleA, ruleB}, dial)
	if snap1.Rules[0].State != "listening" || snap1.Rules[1].State != "listening" {
		t.Fatalf("initial sync failed: %+v", snap1)
	}

	connA, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(portA)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial A: %v", err)
	}
	defer connA.Close()

	ruleC := portForwardRule{
		ID: "c", Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: portC, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}
	ruleBusy := portForwardRule{
		ID: "busy", Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: busyPort, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}
	snap2 := mgr.sync([]portForwardRule{ruleA, ruleC, ruleBusy}, dial)
	if len(snap2.Rules) != 3 {
		t.Fatalf("snap2 rules len = %d, want 3", len(snap2.Rules))
	}
	if snap2.Rules[0].State != "listening" || snap2.Rules[1].State != "listening" {
		t.Fatalf("expected ruleA & ruleC listening, got %+v", snap2.Rules)
	}
	if snap2.Rules[2].State != "error" || snap2.Rules[2].ErrorCode != "port_in_use" {
		t.Fatalf("expected busy port_in_use error, got %+v", snap2.Rules[2])
	}

	// Verify existing connection on ruleA remained intact across diff sync.
	msg := []byte("still-alive")
	if _, err := connA.Write(msg); err != nil {
		t.Fatalf("write existing connA after sync: %v", err)
	}
	got := make([]byte, len(msg))
	_ = connA.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(connA, got); err != nil {
		t.Fatalf("read existing connA after sync: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("connA echo = %q, want %q", got, msg)
	}

	// Verify ruleB was stopped and its port is reusable.
	rebindB, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(portB)))
	if err != nil {
		t.Fatalf("expected portB released after removal, got %v", err)
	}
	_ = rebindB.Close()
}

func TestPortForwardStopAllAndBackendControllerLifecycle(t *testing.T) {
	var controller backendController

	badResp := controller.portForwardCommand("{not-json")
	var parsed portForwardSnapshot
	if err := json.Unmarshal([]byte(badResp), &parsed); err != nil || parsed.State != "error" || parsed.ErrorMessage != "invalid_command" {
		t.Fatalf("unexpected invalid command response: %s", badResp)
	}

	port := reserveFreeTCPPort(t)
	syncWhenStopped := controller.portForwardCommand(`{"operation":"sync","rules":[{"id":"r1","protocol":"tcp","bindAddr":"127.0.0.1","localPort":` +
		strconv.Itoa(port) + `,"targetHost":"100.64.0.2","targetPort":80,"enabled":true}]}`)
	if err := json.Unmarshal([]byte(syncWhenStopped), &parsed); err != nil || parsed.State != "stopped" || parsed.ErrorMessage != "backend_not_running" {
		t.Fatalf("unexpected sync-when-stopped response: %s", syncWhenStopped)
	}

	// Simulate an active port forwarder alongside a live server pointer, then stop backendController.
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	mgr := controller.portForwardMgr()
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
	snap := mgr.sync([]portForwardRule{{
		ID: "live", Protocol: "tcp", BindAddr: "127.0.0.1",
		LocalPort: port, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
	}}, dial)
	if snap.Rules[0].State != "listening" {
		t.Fatalf("expected listening before stop, got %+v", snap)
	}

	// Ensure stop() stops port forwarders even without a real control server.
	controller.mu.Lock()
	controller.server = &tsnet.Server{}
	controller.mu.Unlock()
	// Replace server with nil before server.Close() panics on zero-value tsnet.Server?
	// Check: instead call stopPortForwards via stop() when server == nil!
	controller.mu.Lock()
	controller.server = nil
	controller.mu.Unlock()
	if res := controller.stop(); res != "OK | backend stopped" {
		t.Fatalf("stop() = %q", res)
	}

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("expected port released by backendController.stop(), got %v", err)
	}
	_ = ln.Close()
}

type sshDirectTCPIPReq struct {
	DestAddr string
	DestPort uint32
	OrigAddr string
	OrigPort uint32
}

type testSSHServer struct {
	addr         string
	sessionCount atomic.Int32
	closeFn      func()
}

func startTestSSHServer(
	t *testing.T,
	authMode string,
	expectedUser string,
	expectedPassword string,
	allowedPubKey ssh.PublicKey,
) *testSSHServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host ed25519 key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("new host signer: %v", err)
	}

	cfg := &ssh.ServerConfig{}
	switch authMode {
	case sshAuthTailscale:
		cfg.NoClientAuth = true
		cfg.NoClientAuthCallback = func(cm ssh.ConnMetadata) (*ssh.Permissions, error) {
			if expectedUser != "" && cm.User() != expectedUser {
				return nil, errors.New("unexpected user")
			}
			return nil, nil
		}
	case sshAuthPassword:
		cfg.PasswordCallback = func(cm ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if cm.User() != expectedUser || string(pass) != expectedPassword {
				return nil, errors.New("invalid password")
			}
			return nil, nil
		}
	case sshAuthKey:
		cfg.PublicKeyCallback = func(cm ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if cm.User() != expectedUser || allowedPubKey == nil {
				return nil, errors.New("unauthorized")
			}
			if bytes.Equal(key.Marshal(), allowedPubKey.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("key mismatch")
		}
	default:
		t.Fatalf("unsupported test auth mode %q", authMode)
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen test ssh server: %v", err)
	}
	srv := &testSSHServer{addr: ln.Addr().String()}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			tcpConn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				sshConn, chans, reqs, hsErr := ssh.NewServerConn(c, cfg)
				if hsErr != nil {
					_ = c.Close()
					return
				}
				srv.sessionCount.Add(1)
				defer sshConn.Close()
				go ssh.DiscardRequests(reqs)

				for newChan := range chans {
					if newChan.ChannelType() != "direct-tcpip" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unknown channel type")
						continue
					}
					var req sshDirectTCPIPReq
					if err := ssh.Unmarshal(newChan.ExtraData(), &req); err != nil {
						_ = newChan.Reject(ssh.Prohibited, "bad payload")
						continue
					}
					targetConn, dialErr := net.DialTimeout("tcp", net.JoinHostPort(req.DestAddr, strconv.Itoa(int(req.DestPort))), 2*time.Second)
					if dialErr != nil {
						_ = newChan.Reject(ssh.ConnectionFailed, dialErr.Error())
						continue
					}
					ch, chReqs, acceptChanErr := newChan.Accept()
					if acceptChanErr != nil {
						_ = targetConn.Close()
						continue
					}
					go ssh.DiscardRequests(chReqs)
					go func(sshStream ssh.Channel, remote net.Conn) {
						var pipeWg sync.WaitGroup
						pipeWg.Add(2)
						go func() {
							defer pipeWg.Done()
							_, _ = io.Copy(remote, sshStream)
							if cw, ok := remote.(interface{ CloseWrite() error }); ok {
								_ = cw.CloseWrite()
							}
						}()
						go func() {
							defer pipeWg.Done()
							_, _ = io.Copy(sshStream, remote)
							_ = sshStream.CloseWrite()
						}()
						pipeWg.Wait()
						_ = sshStream.Close()
						_ = remote.Close()
					}(ch, targetConn)
				}
			}(tcpConn)
		}
	}()
	srv.closeFn = func() {
		_ = ln.Close()
		wg.Wait()
	}
	return srv
}

func TestPortForwardSSHTunnelPasswordAndMultiplexing(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()

	const sshPass = "super-secret-password-987"
	sshSrv := startTestSSHServer(t, sshAuthPassword, "alice", sshPass, nil)
	defer sshSrv.closeFn()
	sshHost, sshPortStr, _ := net.SplitHostPort(sshSrv.addr)
	sshPort, _ := strconv.Atoi(sshPortStr)

	localPort := reserveFreeTCPPort(t)
	mgr := newPortForwardManager()
	defer mgr.stopAll()

	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}

	snap := mgr.sync([]portForwardRule{{
		ID:          "ssh-pw-1",
		Name:        "API Tunnel",
		Mode:        portForwardModeSSH,
		Protocol:    "tcp",
		BindAddr:    "127.0.0.1",
		LocalPort:   localPort,
		TargetHost:  echoHost,
		TargetPort:  echoPort,
		Enabled:     true,
		SshHost:     sshHost,
		SshPort:     sshPort,
		SshUser:     "alice",
		SshAuthType: sshAuthPassword,
		SshPassword: sshPass,
	}}, dial)
	if len(snap.Rules) != 1 || snap.Rules[0].State != "listening" {
		t.Fatalf("unexpected sync snap: %+v", snap)
	}

	// Send 3 sequential/concurrent connections and confirm 1 pooled SSH session handles all of them.
	for i := 0; i < 3; i++ {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
		if err != nil {
			t.Fatalf("conn %d dial failed: %v", i, err)
		}
		payload := []byte("ssh-tunnel-msg-" + strconv.Itoa(i))
		if _, err := conn.Write(payload); err != nil {
			_ = conn.Close()
			t.Fatalf("conn %d write failed: %v", i, err)
		}
		reply := make([]byte, len(payload))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(conn, reply); err != nil {
			_ = conn.Close()
			t.Fatalf("conn %d read failed: %v", i, err)
		}
		_ = conn.Close()
		if !bytes.Equal(reply, payload) {
			t.Fatalf("conn %d reply=%q want=%q", i, reply, payload)
		}
	}

	if sessions := sshSrv.sessionCount.Load(); sessions != 1 {
		t.Fatalf("expected 1 pooled SSH session for 3 forwarded connections, got %d", sessions)
	}
	snapJSON := marshalPortForwardSnapshot(mgr.status())
	if strings.Contains(snapJSON, sshPass) {
		t.Fatalf("status snapshot leaked password: %s", snapJSON)
	}

	// Verify wrong password reports ssh_auth_failed on dial attempt.
	badPort := reserveFreeTCPPort(t)
	mgr.sync([]portForwardRule{{
		ID:          "ssh-pw-bad",
		Mode:        portForwardModeSSH,
		Protocol:    "tcp",
		BindAddr:    "127.0.0.1",
		LocalPort:   badPort,
		TargetHost:  echoHost,
		TargetPort:  echoPort,
		Enabled:     true,
		SshHost:     sshHost,
		SshPort:     sshPort,
		SshUser:     "alice",
		SshAuthType: sshAuthPassword,
		SshPassword: "wrong-password",
	}}, dial)
	badConn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(badPort)), 2*time.Second)
	if err == nil {
		buf := make([]byte, 8)
		_ = badConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = badConn.Read(buf)
		_ = badConn.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	gotAuthFail := false
	for time.Now().Before(deadline) {
		st := mgr.status()
		if len(st.Rules) == 1 && st.Rules[0].ErrorCode == "ssh_auth_failed" {
			gotAuthFail = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !gotAuthFail {
		t.Fatalf("expected ssh_auth_failed error code, got %+v", mgr.status())
	}
}

func TestPortForwardSSHTunnelPrivateKeyAndTailscaleAuth(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()

	pubEd, privEd, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client ed25519 key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pubEd)
	if err != nil {
		t.Fatalf("new ssh public key: %v", err)
	}
	const keyPassphrase = "key-passphrase-42"
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(privEd, "test", []byte(keyPassphrase))
	if err != nil {
		t.Fatalf("marshal encrypted private key: %v", err)
	}
	encPEM := string(pem.EncodeToMemory(encBlock))

	keySrv := startTestSSHServer(t, sshAuthKey, "deploy", "", sshPub)
	defer keySrv.closeFn()
	keyHost, keyPortStr, _ := net.SplitHostPort(keySrv.addr)
	keyPort, _ := strconv.Atoi(keyPortStr)

	tsSrv := startTestSSHServer(t, sshAuthTailscale, "root", "", nil)
	defer tsSrv.closeFn()
	tsHost, tsPortStr, _ := net.SplitHostPort(tsSrv.addr)
	tsPort, _ := strconv.Atoi(tsPortStr)

	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}

	mgr := newPortForwardManager()
	defer mgr.stopAll()

	keyLocalPort := reserveFreeTCPPort(t)
	tsLocalPort := reserveFreeTCPPort(t)
	badKeyPort := reserveFreeTCPPort(t)

	snap := mgr.sync([]portForwardRule{
		{
			ID:            "ssh-key-ok",
			Mode:          portForwardModeSSH,
			Protocol:      "tcp",
			BindAddr:      "127.0.0.1",
			LocalPort:     keyLocalPort,
			TargetHost:    echoHost,
			TargetPort:    echoPort,
			Enabled:       true,
			SshHost:       keyHost,
			SshPort:       keyPort,
			SshUser:       "deploy",
			SshAuthType:   sshAuthKey,
			SshPrivateKey: encPEM,
			SshPassphrase: keyPassphrase,
		},
		{
			ID:          "ssh-ts-ok",
			Mode:        portForwardModeSSH,
			Protocol:    "tcp",
			BindAddr:    "127.0.0.1",
			LocalPort:   tsLocalPort,
			TargetHost:  echoHost,
			TargetPort:  echoPort,
			Enabled:     true,
			SshHost:     tsHost,
			SshPort:     tsPort,
			SshUser:     "root",
			SshAuthType: sshAuthTailscale,
		},
		{
			ID:            "ssh-key-bad",
			Mode:          portForwardModeSSH,
			Protocol:      "tcp",
			BindAddr:      "127.0.0.1",
			LocalPort:     badKeyPort,
			TargetHost:    echoHost,
			TargetPort:    echoPort,
			Enabled:       true,
			SshHost:       keyHost,
			SshPort:       keyPort,
			SshUser:       "deploy",
			SshAuthType:   sshAuthKey,
			SshPrivateKey: encPEM,
			SshPassphrase: "wrong-passphrase",
		},
	}, dial)

	if len(snap.Rules) != 3 {
		t.Fatalf("expected 3 rules in snapshot, got %d", len(snap.Rules))
	}
	if snap.Rules[0].State != "listening" || snap.Rules[1].State != "listening" {
		t.Fatalf("expected key and tailscale rules listening, got %+v", snap.Rules)
	}
	if snap.Rules[2].State != "error" || snap.Rules[2].ErrorCode != "ssh_key_invalid" {
		t.Fatalf("expected bad passphrase to fail with ssh_key_invalid, got %+v", snap.Rules[2])
	}

	for _, tc := range []struct {
		name string
		port int
		msg  string
	}{
		{name: "key-auth", port: keyLocalPort, msg: "hello-ssh-key"},
		{name: "tailscale-auth", port: tsLocalPort, msg: "hello-tailscale-ssh"},
	} {
		conn, dialErr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(tc.port)), 2*time.Second)
		if dialErr != nil {
			t.Fatalf("%s dial failed: %v", tc.name, dialErr)
		}
		if _, err := conn.Write([]byte(tc.msg)); err != nil {
			_ = conn.Close()
			t.Fatalf("%s write failed: %v", tc.name, err)
		}
		reply := make([]byte, len(tc.msg))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(conn, reply); err != nil {
			_ = conn.Close()
			t.Fatalf("%s read failed: %v", tc.name, err)
		}
		_ = conn.Close()
		if string(reply) != tc.msg {
			t.Fatalf("%s echo mismatch: got %q want %q", tc.name, string(reply), tc.msg)
		}
	}

	// Verify closed remote target port reports remote_refused cleanly.
	closedPort := reserveFreeTCPPort(t)
	refusedLocalPort := reserveFreeTCPPort(t)
	mgr.sync([]portForwardRule{{
		ID:          "ssh-remote-refused",
		Mode:        portForwardModeSSH,
		Protocol:    "tcp",
		BindAddr:    "127.0.0.1",
		LocalPort:   refusedLocalPort,
		TargetHost:  "127.0.0.1",
		TargetPort:  closedPort,
		Enabled:     true,
		SshHost:     tsHost,
		SshPort:     tsPort,
		SshUser:     "root",
		SshAuthType: sshAuthTailscale,
	}}, dial)
	c, dialErr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(refusedLocalPort)), 2*time.Second)
	if dialErr == nil {
		buf := make([]byte, 8)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Read(buf)
		_ = c.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	gotRefused := false
	for time.Now().Before(deadline) {
		st := mgr.status()
		if len(st.Rules) == 1 && st.Rules[0].ErrorCode == "remote_refused" {
			gotRefused = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !gotRefused {
		t.Fatalf("expected remote_refused error code, got %+v", mgr.status())
	}
}

func TestPortForwardDualStackLoopback(t *testing.T) {
	echoHost, echoPort, stopEcho := startTCPEchoServer(t)
	defer stopEcho()
	udpHost, udpEchoPort, stopUDPEcho := startUDPEchoServer(t)
	defer stopUDPEcho()

	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}

	// Probe whether IPv6 loopback [::1] is supported on this host.
	ipv6Supported := false
	if ln6, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		ipv6Supported = true
		_ = ln6.Close()
	}

	// Choose a TCP port free on both 127.0.0.1 and (when supported) [::1].
	var localTCPPort int
	for attempt := 0; attempt < 20; attempt++ {
		candidate := reserveFreeTCPPort(t)
		if candidate < minLocalForwardPort {
			continue
		}
		if !ipv6Supported {
			localTCPPort = candidate
			break
		}
		if ln6, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(candidate))); err == nil {
			_ = ln6.Close()
			localTCPPort = candidate
			break
		}
	}
	if localTCPPort == 0 {
		t.Fatalf("failed to find free dual-stack TCP port")
	}

	var localUDPPort int
	for attempt := 0; attempt < 20; attempt++ {
		candidate := reserveFreeUDPPort(t)
		if candidate < minLocalForwardPort {
			continue
		}
		if !ipv6Supported {
			localUDPPort = candidate
			break
		}
		if pc6, err := net.ListenPacket("udp6", net.JoinHostPort("::1", strconv.Itoa(candidate))); err == nil {
			_ = pc6.Close()
			localUDPPort = candidate
			break
		}
	}
	if localUDPPort == 0 {
		t.Fatalf("failed to find free dual-stack UDP port")
	}

	mgr := newPortForwardManager()
	defer mgr.stopAll()

	snap := mgr.sync([]portForwardRule{
		{
			ID: "dual-tcp", Protocol: "tcp", BindAddr: "127.0.0.1",
			LocalPort: localTCPPort, TargetHost: echoHost, TargetPort: echoPort, Enabled: true,
		},
		{
			ID: "dual-udp", Protocol: "udp", BindAddr: "127.0.0.1",
			LocalPort: localUDPPort, TargetHost: udpHost, TargetPort: udpEchoPort, Enabled: true,
		},
	}, dial)
	if len(snap.Rules) != 2 || snap.Rules[0].State != "listening" || snap.Rules[1].State != "listening" {
		t.Fatalf("unexpected dual-stack snap: %+v", snap)
	}

	tcpHosts := []string{"127.0.0.1"}
	if ipv6Supported {
		tcpHosts = append(tcpHosts, "::1")
	}
	for _, host := range tcpHosts {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(localTCPPort)), 2*time.Second)
		if err != nil {
			t.Fatalf("dial dual-stack tcp %s failed: %v", host, err)
		}
		msg := []byte("dual-tcp-" + host)
		if _, err := conn.Write(msg); err != nil {
			_ = conn.Close()
			t.Fatalf("write dual-stack tcp %s failed: %v", host, err)
		}
		reply := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(conn, reply); err != nil {
			_ = conn.Close()
			t.Fatalf("read dual-stack tcp %s failed: %v", host, err)
		}
		_ = conn.Close()
		if !bytes.Equal(reply, msg) {
			t.Fatalf("dual-stack tcp %s mismatch: %q vs %q", host, reply, msg)
		}
	}

	udpHosts := []string{"127.0.0.1"}
	if ipv6Supported {
		if pc6, err := net.ListenPacket("udp6", "[::1]:0"); err == nil {
			_ = pc6.Close()
			udpHosts = append(udpHosts, "::1")
		}
	}
	for _, host := range udpHosts {
		conn, err := net.DialTimeout("udp", net.JoinHostPort(host, strconv.Itoa(localUDPPort)), 2*time.Second)
		if err != nil {
			t.Fatalf("dial dual-stack udp %s failed: %v", host, err)
		}
		msg := []byte("dual-udp-" + host)
		if _, err := conn.Write(msg); err != nil {
			_ = conn.Close()
			t.Fatalf("write dual-stack udp %s failed: %v", host, err)
		}
		reply := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := conn.Read(reply)
		_ = conn.Close()
		if err != nil || !bytes.Equal(reply[:n], msg) {
			t.Fatalf("dual-stack udp %s mismatch: err=%v reply=%q", host, err, reply[:n])
		}
	}
}
