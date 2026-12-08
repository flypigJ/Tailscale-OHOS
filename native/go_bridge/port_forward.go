package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	portForwardSchemaVersion = 1
	maxPortForwardRules      = 32
	minLocalForwardPort      = 1024
	maxForwardPort           = 65535
	maxTCPConnsPerRule       = 64
	maxUDPSessionsPerRule    = 64
	portForwardDialTimeout   = 10 * time.Second
	udpSessionIdleTimeout    = 60 * time.Second
	udpPacketBufferBytes     = 65535

	portForwardModeDirect = "direct"
	portForwardModeSSH    = "ssh"

	portForwardAcceptBackoffMax = time.Second

	sshAuthTailscale = "tailscale"
	sshAuthKey       = "key"
	sshAuthPassword  = "password"
)

type portForwardDialFunc func(ctx context.Context, network, address string) (net.Conn, error)

type portForwardRule struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Protocol      string `json:"protocol"`
	BindAddr      string `json:"bindAddr"`
	LocalPort     int    `json:"localPort"`
	TargetHost    string `json:"targetHost"`
	TargetPort    int    `json:"targetPort"`
	Enabled       bool   `json:"enabled"`
	SshHost       string `json:"sshHost,omitempty"`
	SshPort       int    `json:"sshPort,omitempty"`
	SshUser       string `json:"sshUser,omitempty"`
	SshAuthType   string `json:"sshAuthType,omitempty"`
	SshPassword   string `json:"sshPassword,omitempty"`
	SshPrivateKey string `json:"sshPrivateKey,omitempty"`
	SshPassphrase string `json:"sshPassphrase,omitempty"`
}

type portForwardCommand struct {
	Operation string            `json:"operation"`
	Rules     []portForwardRule `json:"rules,omitempty"`
}

type portForwardRuleStatus struct {
	ID                string `json:"id"`
	Mode              string `json:"mode,omitempty"`
	Protocol          string `json:"protocol"`
	BindAddr          string `json:"bindAddr"`
	LocalPort         int    `json:"localPort"`
	TargetHost        string `json:"targetHost"`
	TargetPort        int    `json:"targetPort"`
	State             string `json:"state"`
	ActiveConnections int    `json:"activeConnections"`
	TxBytes           int64  `json:"txBytes"`
	RxBytes           int64  `json:"rxBytes"`
	ErrorCode         string `json:"errorCode,omitempty"`
	ErrorMessage      string `json:"errorMessage,omitempty"`
}

type portForwardSnapshot struct {
	SchemaVersion int                     `json:"schemaVersion"`
	State         string                  `json:"state"`
	Rules         []portForwardRuleStatus `json:"rules"`
	ErrorMessage  string                  `json:"errorMessage,omitempty"`
}

func marshalPortForwardSnapshot(snapshot portForwardSnapshot) string {
	if snapshot.SchemaVersion == 0 {
		snapshot.SchemaVersion = portForwardSchemaVersion
	}
	if snapshot.Rules == nil {
		snapshot.Rules = []portForwardRuleStatus{}
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return `{"schemaVersion":1,"state":"error","rules":[],"errorMessage":"marshal_failed"}`
	}
	return string(encoded)
}

func validatePortForwardRule(rule portForwardRule) (portForwardRule, string, string) {
	mode := strings.ToLower(strings.TrimSpace(rule.Mode))
	if mode == "" {
		mode = portForwardModeDirect
	}
	normalized := portForwardRule{
		ID:            strings.TrimSpace(rule.ID),
		Name:          strings.TrimSpace(rule.Name),
		Mode:          mode,
		Protocol:      strings.ToLower(strings.TrimSpace(rule.Protocol)),
		BindAddr:      strings.TrimSpace(rule.BindAddr),
		LocalPort:     rule.LocalPort,
		TargetHost:    unbracketIPv6Host(strings.TrimSpace(rule.TargetHost)),
		TargetPort:    rule.TargetPort,
		Enabled:       rule.Enabled,
		SshHost:       unbracketIPv6Host(strings.TrimSpace(rule.SshHost)),
		SshPort:       rule.SshPort,
		SshUser:       strings.TrimSpace(rule.SshUser),
		SshAuthType:   strings.ToLower(strings.TrimSpace(rule.SshAuthType)),
		SshPassword:   rule.SshPassword,
		SshPrivateKey: strings.TrimSpace(rule.SshPrivateKey),
		SshPassphrase: rule.SshPassphrase,
	}
	if normalized.ID == "" || len(normalized.ID) > 64 || hasControlOrSpace(normalized.ID) {
		return normalized, "invalid_id", "invalid rule id"
	}
	if normalized.Mode != portForwardModeDirect && normalized.Mode != portForwardModeSSH {
		return normalized, "invalid_mode", "mode must be direct or ssh"
	}
	if normalized.Protocol != "tcp" && normalized.Protocol != "udp" {
		return normalized, "invalid_protocol", "protocol must be tcp or udp"
	}
	if normalized.BindAddr != "127.0.0.1" && normalized.BindAddr != "0.0.0.0" {
		return normalized, "invalid_bind_addr", "bind address must be 127.0.0.1 or 0.0.0.0"
	}
	if normalized.LocalPort < minLocalForwardPort || normalized.LocalPort > maxForwardPort {
		return normalized, "invalid_local_port", "local port must be between 1024 and 65535"
	}
	if normalized.TargetPort < 1 || normalized.TargetPort > maxForwardPort {
		return normalized, "invalid_target_port", "target port must be between 1 and 65535"
	}
	if normalized.Mode == portForwardModeDirect {
		normalized.SshHost = ""
		normalized.SshPort = 0
		normalized.SshUser = ""
		normalized.SshAuthType = ""
		normalized = stripPortForwardSecrets(normalized)
		if !isValidForwardTargetHost(normalized.TargetHost) {
			return normalized, "invalid_target_host", "invalid target host"
		}
		return normalized, "", ""
	}

	if normalized.Protocol != "tcp" {
		return normalized, "ssh_requires_tcp", "SSH port forwarding only supports TCP"
	}
	if !isValidSSHForwardTargetHost(normalized.TargetHost) {
		return normalized, "invalid_target_host", "invalid target host"
	}
	if normalized.SshPort == 0 {
		normalized.SshPort = defaultSSHPort
	}
	if normalized.SshPort < 1 || normalized.SshPort > maxForwardPort {
		return normalized, "invalid_ssh_port", "SSH port must be between 1 and 65535"
	}
	if !isValidForwardTargetHost(normalized.SshHost) {
		return normalized, "invalid_ssh_host", "invalid SSH host"
	}
	if normalized.SshUser == "" || len(normalized.SshUser) > 128 || hasControlOrSpace(normalized.SshUser) {
		return normalized, "invalid_ssh_user", "invalid SSH username"
	}
	if normalized.SshAuthType != sshAuthTailscale &&
		normalized.SshAuthType != sshAuthKey &&
		normalized.SshAuthType != sshAuthPassword {
		return normalized, "invalid_ssh_auth_type", "unsupported SSH authentication method"
	}
	if normalized.Enabled {
		if normalized.SshAuthType == sshAuthKey && normalized.SshPrivateKey == "" {
			return normalized, "ssh_key_invalid", "SSH private key is required"
		}
		if normalized.SshAuthType == sshAuthPassword && normalized.SshPassword == "" {
			return normalized, "ssh_auth_failed", "SSH password is required"
		}
	}
	return normalized, "", ""
}

func stripPortForwardSecrets(rule portForwardRule) portForwardRule {
	rule.SshPassword = ""
	rule.SshPrivateKey = ""
	rule.SshPassphrase = ""
	return rule
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return true
		}
	}
	return false
}

// unbracketIPv6Host accepts "[v6]" from the UI; net.JoinHostPort adds the brackets back when dialing.
func unbracketIPv6Host(host string) string {
	if len(host) > 2 && host[0] == '[' && host[len(host)-1] == ']' {
		if addr, err := netip.ParseAddr(host[1 : len(host)-1]); err == nil && addr.Is6() {
			return host[1 : len(host)-1]
		}
	}
	return host
}

var portForwardCGNATPrefix = netip.MustParsePrefix("100.64.0.0/10")

// isPortForwardPeerAllowed limits LAN-enabled rules to loopback, private, link-local and tailnet
// (CGNAT) peers. The forwarder has no authentication of its own, so it must never serve the Internet.
func isPortForwardPeerAllowed(addr net.Addr) bool {
	var ip net.IP
	switch peer := addr.(type) {
	case *net.TCPAddr:
		ip = peer.IP
	case *net.UDPAddr:
		ip = peer.IP
	default:
		return false
	}
	parsed, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	parsed = parsed.Unmap()
	return parsed.IsLoopback() || parsed.IsPrivate() || parsed.IsLinkLocalUnicast() ||
		portForwardCGNATPrefix.Contains(parsed)
}

// isTemporaryAcceptError reports resource exhaustion that clears on its own; the listener stays usable.
func isTemporaryAcceptError(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM)
}

func isValidForwardTargetHost(host string) bool {
	if host == "" || len(host) > 253 || hasControlOrSpace(host) || strings.Contains(host, "/") || strings.Contains(host, "\\") {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return !addr.IsUnspecified() && !addr.IsMulticast()
	}
	if strings.Contains(host, ":") {
		return false
	}
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" || len(trimmed) > 253 {
		return false
	}
	labels := strings.Split(trimmed, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
			if !isAlphaNum && ch != '-' {
				return false
			}
		}
	}
	return true
}

func portForwardKey(rule portForwardRule) string {
	return fmt.Sprintf("%s|%s|%s|%s|%d|%s|%d|%s|%d|%s|%s|%s",
		rule.ID, rule.Mode, rule.Protocol, rule.BindAddr, rule.LocalPort, rule.TargetHost, rule.TargetPort,
		rule.SshHost, rule.SshPort, rule.SshUser, rule.SshAuthType, sshCredentialDigest(rule))
}

func portConflictKey(rule portForwardRule) string {
	return fmt.Sprintf("%s:%d", rule.Protocol, rule.LocalPort)
}

func isAddrInUseError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.EADDRINUSE) || strings.Contains(strings.ToLower(err.Error()), "address already in use")
}

func classifyPortForwardBindError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	if isAddrInUseError(err) {
		return "port_in_use", "local port already in use"
	}
	return "bind_failed", "failed to bind local port"
}

type udpForwardSession struct {
	remoteConn     net.Conn
	clientAddr     net.Addr
	lastActiveNano atomic.Int64
}

type activePortForward struct {
	key         string
	rule        portForwardRule
	ctx         context.Context
	cancel      context.CancelFunc
	dialFn      portForwardDialFunc
	sshDialer   *sshTunnelDialer
	txBytes     atomic.Int64
	rxBytes     atomic.Int64
	activeConns atomic.Int32

	mu             sync.Mutex
	closed         bool
	listeners      []net.Listener
	packetConns    []net.PacketConn
	conns          map[io.Closer]struct{}
	udpSessions    map[string]*udpForwardSession
	pendingDials   map[string]struct{}
	lastErrCode    string
	lastErrMessage string
}

func startActivePortForward(
	rule portForwardRule, dialFn portForwardDialFunc, hostKeys *sshHostKeyStore,
) (*activePortForward, string, string) {
	var sshDialer *sshTunnelDialer
	if rule.Mode == portForwardModeSSH {
		var errCode, errMsg string
		sshDialer, errCode, errMsg = newSSHTunnelDialerForRule(rule, dialFn, hostKeys)
		if errCode != "" {
			return nil, errCode, errMsg
		}
	}

	sanitizedRule := stripPortForwardSecrets(rule)
	ctx, cancel := context.WithCancel(context.Background())
	af := &activePortForward{
		key:          portForwardKey(rule),
		rule:         sanitizedRule,
		ctx:          ctx,
		cancel:       cancel,
		dialFn:       dialFn,
		sshDialer:    sshDialer,
		conns:        make(map[io.Closer]struct{}),
		udpSessions:  make(map[string]*udpForwardSession),
		pendingDials: make(map[string]struct{}),
	}
	portStr := strconv.Itoa(rule.LocalPort)
	if rule.Protocol == "tcp" {
		listeners, errCode, errMsg := listenDualStackTCP(rule.BindAddr, portStr)
		if errCode != "" {
			if sshDialer != nil {
				sshDialer.close()
			}
			cancel()
			return nil, errCode, errMsg
		}
		af.listeners = listeners
		for _, ln := range listeners {
			listener := ln
			go guardGoroutine("port_forward.tcp_accept", func() {
				af.stop()
			}, func() {
				af.acceptTCPLoop(listener)
			})
		}
		return af, "", ""
	}

	packetConns, errCode, errMsg := listenDualStackUDP(rule.BindAddr, portStr)
	if errCode != "" {
		if sshDialer != nil {
			sshDialer.close()
		}
		cancel()
		return nil, errCode, errMsg
	}
	af.packetConns = packetConns
	for _, pc := range packetConns {
		packetConn := pc
		go guardGoroutine("port_forward.udp_read", func() {
			af.stop()
		}, func() {
			af.readUDPLoop(packetConn)
		})
	}
	return af, "", ""
}

func listenDualStackTCP(bindAddr string, portStr string) ([]net.Listener, string, string) {
	if bindAddr != "127.0.0.1" {
		// LAN access is IPv4 only: a dual-stack wildcard would also listen on a public cellular IPv6 address.
		ln, err := net.Listen("tcp4", net.JoinHostPort(bindAddr, portStr))
		if err != nil {
			code, msg := classifyPortForwardBindError(err)
			return nil, code, msg
		}
		return []net.Listener{ln}, "", ""
	}

	ln4, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", portStr))
	if err != nil {
		code, msg := classifyPortForwardBindError(err)
		return nil, code, msg
	}
	listeners := []net.Listener{ln4}
	ln6, err6 := net.Listen("tcp6", net.JoinHostPort("::1", portStr))
	if err6 == nil {
		return append(listeners, ln6), "", ""
	}
	if isAddrInUseError(err6) {
		_ = ln4.Close()
		code, msg := classifyPortForwardBindError(err6)
		return nil, code, msg
	}
	return listeners, "", ""
}

func listenDualStackUDP(bindAddr string, portStr string) ([]net.PacketConn, string, string) {
	if bindAddr != "127.0.0.1" {
		pc, err := net.ListenPacket("udp4", net.JoinHostPort(bindAddr, portStr))
		if err != nil {
			code, msg := classifyPortForwardBindError(err)
			return nil, code, msg
		}
		return []net.PacketConn{pc}, "", ""
	}

	pc4, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", portStr))
	if err != nil {
		code, msg := classifyPortForwardBindError(err)
		return nil, code, msg
	}
	packetConns := []net.PacketConn{pc4}
	pc6, err6 := net.ListenPacket("udp6", net.JoinHostPort("::1", portStr))
	if err6 == nil {
		return append(packetConns, pc6), "", ""
	}
	if isAddrInUseError(err6) {
		_ = pc4.Close()
		code, msg := classifyPortForwardBindError(err6)
		return nil, code, msg
	}
	return packetConns, "", ""
}

func (af *activePortForward) isClosed() bool {
	af.mu.Lock()
	defer af.mu.Unlock()
	return af.closed || af.ctx.Err() != nil
}

func (af *activePortForward) stop() {
	af.cancel()
	af.mu.Lock()
	if af.closed {
		af.mu.Unlock()
		return
	}
	af.closed = true
	listeners := af.listeners
	packetConns := af.packetConns
	sshDialer := af.sshDialer
	af.listeners = nil
	af.packetConns = nil
	af.sshDialer = nil
	closers := make([]io.Closer, 0, len(af.conns)+len(af.udpSessions))
	for c := range af.conns {
		closers = append(closers, c)
	}
	clear(af.conns)
	udpCount := int32(len(af.udpSessions))
	for _, session := range af.udpSessions {
		if session != nil && session.remoteConn != nil {
			closers = append(closers, session.remoteConn)
		}
	}
	clear(af.udpSessions)
	clear(af.pendingDials)
	af.mu.Unlock()
	if udpCount > 0 {
		af.activeConns.Add(-udpCount)
	}

	if sshDialer != nil {
		sshDialer.close()
	}
	for _, ln := range listeners {
		if ln != nil {
			_ = ln.Close()
		}
	}
	for _, pc := range packetConns {
		if pc != nil {
			_ = pc.Close()
		}
	}
	for _, c := range closers {
		_ = c.Close()
	}
}

func (af *activePortForward) trackConn(c io.Closer) bool {
	af.mu.Lock()
	defer af.mu.Unlock()
	if af.closed {
		return false
	}
	af.conns[c] = struct{}{}
	return true
}

func (af *activePortForward) untrackConn(c io.Closer) {
	af.mu.Lock()
	delete(af.conns, c)
	af.mu.Unlock()
}

func (af *activePortForward) setRuntimeError(code string, msg string) {
	af.mu.Lock()
	af.lastErrCode = code
	af.lastErrMessage = msg
	af.mu.Unlock()
}

func (af *activePortForward) clearRuntimeError() {
	af.mu.Lock()
	if af.lastErrCode != "listener_failed" {
		af.lastErrCode = ""
		af.lastErrMessage = ""
	}
	af.mu.Unlock()
}

// failListener records that a listener stopped for good, so the rule no longer reports listening.
func (af *activePortForward) failListener(closer io.Closer) {
	af.setRuntimeError("listener_failed", "local listener stopped")
	if closer != nil {
		_ = closer.Close()
	}
}

// waitAcceptBackoff sleeps before retrying a temporary accept error and reports false once stopped.
func (af *activePortForward) waitAcceptBackoff(delay *time.Duration) bool {
	if *delay <= 0 {
		*delay = 5 * time.Millisecond
	} else if *delay *= 2; *delay > portForwardAcceptBackoffMax {
		*delay = portForwardAcceptBackoffMax
	}
	timer := time.NewTimer(*delay)
	defer timer.Stop()
	select {
	case <-af.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (af *activePortForward) snapshotStatus() portForwardRuleStatus {
	af.mu.Lock()
	closed := af.closed
	errCode := af.lastErrCode
	errMsg := af.lastErrMessage
	af.mu.Unlock()
	state := "listening"
	if errCode == "listener_failed" {
		state = "error"
	} else if closed {
		state = "stopped"
	}
	return portForwardRuleStatus{
		ID:                af.rule.ID,
		Mode:              af.rule.Mode,
		Protocol:          af.rule.Protocol,
		BindAddr:          af.rule.BindAddr,
		LocalPort:         af.rule.LocalPort,
		TargetHost:        af.rule.TargetHost,
		TargetPort:        af.rule.TargetPort,
		State:             state,
		ActiveConnections: int(af.activeConns.Load()),
		TxBytes:           af.txBytes.Load(),
		RxBytes:           af.rxBytes.Load(),
		ErrorCode:         errCode,
		ErrorMessage:      errMsg,
	}
}

func (af *activePortForward) acceptTCPLoop(ln net.Listener) {
	if ln == nil {
		return
	}
	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if af.isClosed() {
				return
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			if isTemporaryAcceptError(err) {
				if af.waitAcceptBackoff(&backoff) {
					continue
				}
				return
			}
			af.failListener(ln)
			return
		}
		backoff = 0
		if af.rule.BindAddr != "127.0.0.1" && !isPortForwardPeerAllowed(conn.RemoteAddr()) {
			_ = conn.Close()
			continue
		}
		if af.activeConns.Load() >= maxTCPConnsPerRule {
			_ = conn.Close()
			continue
		}
		if !af.trackConn(conn) {
			_ = conn.Close()
			return
		}
		af.activeConns.Add(1)
		go guardGoroutine("port_forward.tcp_conn", func() {
			_ = conn.Close()
			af.untrackConn(conn)
			af.activeConns.Add(-1)
		}, func() {
			af.handleTCPConn(conn)
		})
	}
}

func (af *activePortForward) dialTarget(ctx context.Context, network string, targetAddr string) (net.Conn, error) {
	if af.sshDialer != nil {
		return af.sshDialer.dial(ctx, network, targetAddr)
	}
	return af.dialFn(ctx, network, targetAddr)
}

func (af *activePortForward) handleTCPConn(localConn net.Conn) {
	defer func() {
		_ = localConn.Close()
		af.untrackConn(localConn)
		af.activeConns.Add(-1)
	}()

	targetAddr := net.JoinHostPort(af.rule.TargetHost, strconv.Itoa(af.rule.TargetPort))
	dialCtx, dialCancel := context.WithTimeout(af.ctx, portForwardDialTimeout)
	remoteConn, err := af.dialTarget(dialCtx, "tcp", targetAddr)
	dialCancel()
	if err != nil || remoteConn == nil {
		if af.sshDialer != nil && err != nil {
			code, msg := classifySSHTunnelError(err)
			af.setRuntimeError(code, msg)
		}
		return
	}
	if af.sshDialer != nil {
		af.clearRuntimeError()
	}
	if !af.trackConn(remoteConn) {
		_ = remoteConn.Close()
		return
	}
	defer func() {
		_ = remoteConn.Close()
		af.untrackConn(remoteConn)
	}()

	var peerHalfClosed atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go guardGoroutine("port_forward.tcp_pipe", func() {
		_ = localConn.Close()
		_ = remoteConn.Close()
		wg.Done()
	}, func() {
		defer wg.Done()
		writeFailed := copyStreamWithCounter(localConn, remoteConn, &af.rxBytes, &peerHalfClosed)
		closeWriteIfSupported(localConn)
		if writeFailed {
			_ = remoteConn.SetReadDeadline(time.Now().Add(portForwardBrokenPipeDrainTimeout))
			_ = localConn.Close()
		} else {
			peerHalfClosed.Store(true)
			_ = localConn.SetReadDeadline(time.Now().Add(portForwardHalfCloseIdleTimeout))
		}
	})

	writeFailed := copyStreamWithCounter(remoteConn, localConn, &af.txBytes, &peerHalfClosed)
	closeWriteIfSupported(remoteConn)
	if writeFailed {
		_ = localConn.SetReadDeadline(time.Now().Add(portForwardBrokenPipeDrainTimeout))
		_ = remoteConn.Close()
	} else {
		peerHalfClosed.Store(true)
		_ = remoteConn.SetReadDeadline(time.Now().Add(portForwardHalfCloseIdleTimeout))
	}
	wg.Wait()
}

const portForwardBrokenPipeDrainTimeout = 5 * time.Second

// portForwardHalfCloseIdleTimeout bounds how long a half-closed TCP stream may stay completely idle
// while allowing active streaming downloads/responses of arbitrary duration to continue unhindered.
var portForwardHalfCloseIdleTimeout = 2 * time.Minute

func copyStreamWithCounter(dst io.Writer, src net.Conn, counter *atomic.Int64, peerHalfClosed *atomic.Bool) bool {
	buf := make([]byte, 32*1024)
	for {
		if peerHalfClosed != nil && peerHalfClosed.Load() {
			_ = src.SetReadDeadline(time.Now().Add(portForwardHalfCloseIdleTimeout))
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			written, writeErr := dst.Write(buf[:n])
			if written > 0 {
				counter.Add(int64(written))
			}
			if writeErr != nil {
				return true
			}
		}
		if readErr != nil {
			return false
		}
	}
}

func closeWriteIfSupported(conn net.Conn) {
	type halfCloser interface {
		CloseWrite() error
	}
	if hc, ok := conn.(halfCloser); ok {
		_ = hc.CloseWrite()
	}
}

func (af *activePortForward) readUDPLoop(pc net.PacketConn) {
	if pc == nil {
		return
	}
	buf := make([]byte, udpPacketBufferBytes)
	var backoff time.Duration
	for {
		n, clientAddr, err := pc.ReadFrom(buf)
		if err != nil {
			if af.isClosed() {
				return
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			if isTemporaryAcceptError(err) {
				if af.waitAcceptBackoff(&backoff) {
					continue
				}
				return
			}
			af.failListener(pc)
			return
		}
		backoff = 0
		if n <= 0 || clientAddr == nil {
			continue
		}
		if af.rule.BindAddr != "127.0.0.1" && !isPortForwardPeerAllowed(clientAddr) {
			continue
		}
		payload := make([]byte, n)
		copy(payload, buf[:n])
		af.dispatchUDPDatagram(pc, clientAddr, payload)
	}
}

func (af *activePortForward) dispatchUDPDatagram(pc net.PacketConn, clientAddr net.Addr, payload []byte) {
	clientKey := clientAddr.String()

	af.mu.Lock()
	if af.closed {
		af.mu.Unlock()
		return
	}
	session := af.udpSessions[clientKey]
	if session != nil {
		remoteConn := session.remoteConn
		af.mu.Unlock()
		af.writeUDPUpstream(clientKey, session, remoteConn, payload)
		return
	}
	if _, dialing := af.pendingDials[clientKey]; dialing {
		af.mu.Unlock()
		return
	}
	if len(af.udpSessions)+len(af.pendingDials) >= maxUDPSessionsPerRule {
		af.mu.Unlock()
		return
	}
	af.pendingDials[clientKey] = struct{}{}
	af.mu.Unlock()

	go guardGoroutine("port_forward.udp_dial", func() {
		af.mu.Lock()
		delete(af.pendingDials, clientKey)
		af.mu.Unlock()
	}, func() {
		targetAddr := net.JoinHostPort(af.rule.TargetHost, strconv.Itoa(af.rule.TargetPort))
		dialCtx, dialCancel := context.WithTimeout(af.ctx, portForwardDialTimeout)
		remoteConn, err := af.dialFn(dialCtx, "udp", targetAddr)
		dialCancel()

		af.mu.Lock()
		delete(af.pendingDials, clientKey)
		if err != nil || remoteConn == nil || af.closed {
			af.mu.Unlock()
			if remoteConn != nil {
				_ = remoteConn.Close()
			}
			return
		}
		session = &udpForwardSession{
			remoteConn: remoteConn,
			clientAddr: clientAddr,
		}
		session.lastActiveNano.Store(time.Now().UnixNano())
		af.udpSessions[clientKey] = session
		af.activeConns.Add(1)
		af.mu.Unlock()

		go guardGoroutine("port_forward.udp_reply", func() {
			af.removeUDPSession(clientKey, session)
		}, func() {
			af.readUDPReplyLoop(pc, clientKey, session)
		})

		af.writeUDPUpstream(clientKey, session, remoteConn, payload)
	})
}

func (af *activePortForward) writeUDPUpstream(
	clientKey string, session *udpForwardSession, remoteConn net.Conn, payload []byte,
) {
	now := time.Now()
	_ = remoteConn.SetWriteDeadline(now.Add(5 * time.Second))
	written, err := remoteConn.Write(payload)
	if written > 0 {
		af.txBytes.Add(int64(written))
		session.lastActiveNano.Store(now.UnixNano())
	}
	if err != nil {
		af.removeUDPSession(clientKey, session)
	}
}

func (af *activePortForward) readUDPReplyLoop(pc net.PacketConn, clientKey string, session *udpForwardSession) {
	defer af.removeUDPSession(clientKey, session)
	buf := make([]byte, udpPacketBufferBytes)
	for {
		_ = session.remoteConn.SetReadDeadline(time.Now().Add(udpSessionIdleTimeout))
		n, err := session.remoteConn.Read(buf)
		if n > 0 {
			session.lastActiveNano.Store(time.Now().UnixNano())
			written, writeErr := pc.WriteTo(buf[:n], session.clientAddr)
			if written > 0 {
				af.rxBytes.Add(int64(written))
			}
			if writeErr != nil && af.isClosed() {
				return
			}
		}
		if err != nil {
			var netErr net.Error
			if !af.isClosed() && errors.As(err, &netErr) && netErr.Timeout() {
				lastNano := session.lastActiveNano.Load()
				if lastNano > 0 && time.Since(time.Unix(0, lastNano)) < udpSessionIdleTimeout {
					continue
				}
			}
			return
		}
	}
}

func (af *activePortForward) removeUDPSession(clientKey string, session *udpForwardSession) {
	af.mu.Lock()
	current := af.udpSessions[clientKey]
	removed := current == session
	if removed {
		delete(af.udpSessions, clientKey)
	}
	af.mu.Unlock()
	if removed {
		af.activeConns.Add(-1)
		if session.remoteConn != nil {
			_ = session.remoteConn.Close()
		}
	}
}

type portForwardManager struct {
	mu             sync.Mutex
	orderedRules   []portForwardRule
	active         map[string]*activePortForward
	staticStatuses map[string]portForwardRuleStatus
	running        bool
	// generation is the newest backend generation seen. A sync that captured an older backend's
	// dialer is refused, so a restart can never leave listeners bound to a closed server.
	generation uint64
	hostKeys   *sshHostKeyStore
}

func newPortForwardManager() *portForwardManager {
	return &portForwardManager{
		active:         make(map[string]*activePortForward),
		staticStatuses: make(map[string]portForwardRuleStatus),
		hostKeys:       newSSHHostKeyStore(""),
	}
}

// setHostKeyFile switches SSH host key pins to the active profile's private state file.
func (m *portForwardManager) setHostKeyFile(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hostKeys == nil || m.hostKeys.path != path {
		m.hostKeys = newSSHHostKeyStore(path)
	}
}

// retire stops every forward and refuses later syncs from backends older than generation.
func (m *portForwardManager) retire(generation uint64) portForwardSnapshot {
	m.mu.Lock()
	if generation > m.generation {
		m.generation = generation
	}
	m.hostKeys = newSSHHostKeyStore("")
	m.mu.Unlock()
	return m.stopAll()
}

// statusOrStopIfAtMost stops active forwards when no server is running at generation, without
// disturbing a newer backend generation that started concurrently.
func (m *portForwardManager) statusOrStopIfAtMost(generation uint64) portForwardSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	if generation != 0 && generation < m.generation {
		return m.snapshotLocked()
	}
	m.stopAllLocked()
	m.running = false
	for i := range m.orderedRules {
		r := m.orderedRules[i]
		if st, ok := m.staticStatuses[r.ID]; ok && st.State == "error" && st.ErrorCode != "" &&
			st.ErrorCode != "port_in_use" && st.ErrorCode != "bind_failed" {
			continue
		}
		m.staticStatuses[r.ID] = portForwardRuleStatus{
			ID:         r.ID,
			Mode:       r.Mode,
			Protocol:   r.Protocol,
			BindAddr:   r.BindAddr,
			LocalPort:  r.LocalPort,
			TargetHost: r.TargetHost,
			TargetPort: r.TargetPort,
			State:      "stopped",
		}
	}
	snapshot := m.snapshotLocked()
	snapshot.State = "stopped"
	return snapshot
}

func (m *portForwardManager) sync(rules []portForwardRule, dialFn portForwardDialFunc) portForwardSnapshot {
	return m.syncGenerationWithHostKeys(rules, dialFn, 0, "")
}

// syncGeneration applies rules with the dialer of backend generation; 0 skips the generation check.
func (m *portForwardManager) syncGeneration(
	rules []portForwardRule, dialFn portForwardDialFunc, generation uint64,
) portForwardSnapshot {
	return m.syncGenerationWithHostKeys(rules, dialFn, generation, "")
}

// syncGenerationWithHostKeys applies rules for backend generation and binds SSH host-key pins to
// hostKeyPath atomically under m.mu so stale syncs cannot overwrite active profile pins or listeners.
func (m *portForwardManager) syncGenerationWithHostKeys(
	rules []portForwardRule, dialFn portForwardDialFunc, generation uint64, hostKeyPath string,
) portForwardSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(rules) > maxPortForwardRules {
		return portForwardSnapshot{
			SchemaVersion: portForwardSchemaVersion,
			State:         "error",
			Rules:         []portForwardRuleStatus{},
			ErrorMessage:  "too_many_rules",
		}
	}
	if generation != 0 && generation < m.generation {
		snapshot := m.snapshotLocked()
		snapshot.ErrorMessage = "stale_backend"
		return snapshot
	}

	if dialFn == nil {
		m.stopAllLocked()
		m.running = false
		m.orderedRules = make([]portForwardRule, 0, len(rules))
		m.staticStatuses = make(map[string]portForwardRuleStatus, len(rules))
		for _, raw := range rules {
			norm, _, _ := validatePortForwardRule(raw)
			sanitized := stripPortForwardSecrets(norm)
			m.orderedRules = append(m.orderedRules, sanitized)
			m.staticStatuses[norm.ID] = portForwardRuleStatus{
				ID:         norm.ID,
				Mode:       norm.Mode,
				Protocol:   norm.Protocol,
				BindAddr:   norm.BindAddr,
				LocalPort:  norm.LocalPort,
				TargetHost: norm.TargetHost,
				TargetPort: norm.TargetPort,
				State:      "stopped",
			}
		}
		return m.snapshotLocked()
	}

	if generation > m.generation {
		m.stopAllLocked()
		m.generation = generation
	}
	if hostKeyPath != "" && (m.hostKeys == nil || m.hostKeys.path != hostKeyPath) {
		m.stopAllLocked()
		m.hostKeys = newSSHHostKeyStore(hostKeyPath)
	}
	m.retainHostKeysLocked(rules)

	seenIDs := make(map[string]struct{}, len(rules))
	seenPorts := make(map[string]struct{}, len(rules))
	desiredValid := make(map[string]portForwardRule, len(rules))
	ordered := make([]portForwardRule, 0, len(rules))
	nextStatic := make(map[string]portForwardRuleStatus, len(rules))

	for _, raw := range rules {
		norm, errCode, errMsg := validatePortForwardRule(raw)
		ordered = append(ordered, stripPortForwardSecrets(norm))
		if errCode != "" {
			nextStatic[norm.ID] = portForwardRuleStatus{
				ID:           norm.ID,
				Mode:         norm.Mode,
				Protocol:     norm.Protocol,
				BindAddr:     norm.BindAddr,
				LocalPort:    norm.LocalPort,
				TargetHost:   norm.TargetHost,
				TargetPort:   norm.TargetPort,
				State:        "error",
				ErrorCode:    errCode,
				ErrorMessage: errMsg,
			}
			continue
		}
		if _, dupID := seenIDs[norm.ID]; dupID {
			continue
		}
		seenIDs[norm.ID] = struct{}{}
		if !norm.Enabled {
			nextStatic[norm.ID] = portForwardRuleStatus{
				ID:         norm.ID,
				Mode:       norm.Mode,
				Protocol:   norm.Protocol,
				BindAddr:   norm.BindAddr,
				LocalPort:  norm.LocalPort,
				TargetHost: norm.TargetHost,
				TargetPort: norm.TargetPort,
				State:      "stopped",
			}
			continue
		}
		cKey := portConflictKey(norm)
		if _, dupPort := seenPorts[cKey]; dupPort {
			nextStatic[norm.ID] = portForwardRuleStatus{
				ID:           norm.ID,
				Mode:         norm.Mode,
				Protocol:     norm.Protocol,
				BindAddr:     norm.BindAddr,
				LocalPort:    norm.LocalPort,
				TargetHost:   norm.TargetHost,
				TargetPort:   norm.TargetPort,
				State:        "error",
				ErrorCode:    "port_conflict",
				ErrorMessage: "duplicate local protocol and port",
			}
			continue
		}
		seenPorts[cKey] = struct{}{}
		desiredValid[norm.ID] = norm
	}

	// Stop removed, disabled, invalid, or modified active rules before starting replacements
	// so any reused local ports are freed first.
	for id, af := range m.active {
		desired, ok := desiredValid[id]
		if !ok || af.key != portForwardKey(desired) {
			af.stop()
			delete(m.active, id)
		}
	}

	for _, rule := range ordered {
		desired, ok := desiredValid[rule.ID]
		if !ok {
			continue
		}
		if _, alreadyActive := m.active[desired.ID]; alreadyActive {
			continue
		}
		af, errCode, errMsg := startActivePortForward(desired, dialFn, m.hostKeys)
		if errCode != "" {
			nextStatic[desired.ID] = portForwardRuleStatus{
				ID:           desired.ID,
				Mode:         desired.Mode,
				Protocol:     desired.Protocol,
				BindAddr:     desired.BindAddr,
				LocalPort:    desired.LocalPort,
				TargetHost:   desired.TargetHost,
				TargetPort:   desired.TargetPort,
				State:        "error",
				ErrorCode:    errCode,
				ErrorMessage: errMsg,
			}
			continue
		}
		m.active[desired.ID] = af
	}

	m.orderedRules = ordered
	m.staticStatuses = nextStatic
	m.running = true
	return m.snapshotLocked()
}

func (m *portForwardManager) status() portForwardSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

func (m *portForwardManager) stopAll() portForwardSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopAllLocked()
	m.running = false
	for i := range m.orderedRules {
		r := m.orderedRules[i]
		if st, ok := m.staticStatuses[r.ID]; ok && st.State == "error" && st.ErrorCode != "" &&
			st.ErrorCode != "port_in_use" && st.ErrorCode != "bind_failed" {
			continue
		}
		m.staticStatuses[r.ID] = portForwardRuleStatus{
			ID:         r.ID,
			Mode:       r.Mode,
			Protocol:   r.Protocol,
			BindAddr:   r.BindAddr,
			LocalPort:  r.LocalPort,
			TargetHost: r.TargetHost,
			TargetPort: r.TargetPort,
			State:      "stopped",
		}
	}
	return m.snapshotLocked()
}

func (m *portForwardManager) stopAllLocked() {
	for id, af := range m.active {
		af.stop()
		delete(m.active, id)
	}
}

// retainHostKeysLocked forgets pins of deleted SSH rules or of rules whose SSH server changed,
// so the user can trust a legitimately replaced host key by re-creating the rule.
func (m *portForwardManager) retainHostKeysLocked(rules []portForwardRule) {
	if m.hostKeys == nil {
		return
	}
	keep := make(map[string]struct{}, len(rules))
	for _, raw := range rules {
		norm, _, _ := validatePortForwardRule(raw)
		if norm.Mode == portForwardModeSSH && norm.ID != "" && norm.SshHost != "" {
			keep[sshHostKeyPin(norm)] = struct{}{}
		}
	}
	m.hostKeys.retain(keep)
}

func (m *portForwardManager) snapshotLocked() portForwardSnapshot {
	state := "stopped"
	if m.running {
		state = "running"
	}
	statuses := make([]portForwardRuleStatus, 0, len(m.orderedRules))
	seen := make(map[string]struct{}, len(m.orderedRules))
	for _, rule := range m.orderedRules {
		if _, dup := seen[rule.ID]; dup && rule.ID != "" {
			continue
		}
		seen[rule.ID] = struct{}{}
		if af, ok := m.active[rule.ID]; ok {
			statuses = append(statuses, af.snapshotStatus())
			continue
		}
		if st, ok := m.staticStatuses[rule.ID]; ok {
			statuses = append(statuses, st)
			continue
		}
		statuses = append(statuses, portForwardRuleStatus{
			ID:         rule.ID,
			Mode:       rule.Mode,
			Protocol:   rule.Protocol,
			BindAddr:   rule.BindAddr,
			LocalPort:  rule.LocalPort,
			TargetHost: rule.TargetHost,
			TargetPort: rule.TargetPort,
			State:      "stopped",
		})
	}
	return portForwardSnapshot{
		SchemaVersion: portForwardSchemaVersion,
		State:         state,
		Rules:         statuses,
	}
}
