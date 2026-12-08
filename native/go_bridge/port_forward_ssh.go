package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	defaultSSHPort             = 22
	defaultSSHKeepalivePeriod  = 25 * time.Second
	defaultSSHKeepaliveTimeout = 10 * time.Second
	defaultSSHHandshakeTimeout = 15 * time.Second
	sshKeyboardChallengeLimit  = 4

	portForwardHostKeyFileName = "port-forward-ssh-host-keys.json"
	maxHostKeyFileBytes        = 64 << 10
)

// sshHostKeyStore pins each SSH rule's server key on first use (trust on first use). A later
// mismatch is refused so a password or private key is never sent to an impostor. An empty path
// keeps pins in memory only.
type sshHostKeyStore struct {
	mu   sync.Mutex
	path string
	pins map[string]string
}

func newSSHHostKeyStore(path string) *sshHostKeyStore {
	store := &sshHostKeyStore{path: path, pins: make(map[string]string)}
	if path == "" {
		return store
	}
	if info, err := os.Stat(path); err == nil && info.Size() <= maxHostKeyFileBytes {
		if data, readErr := os.ReadFile(path); readErr == nil {
			var pins map[string]string
			if json.Unmarshal(data, &pins) == nil && pins != nil {
				store.pins = pins
			}
		}
	}
	return store
}

func sshHostKeyPin(rule portForwardRule) string {
	port := rule.SshPort
	if port <= 0 {
		port = defaultSSHPort
	}
	return rule.ID + "|" + net.JoinHostPort(rule.SshHost, strconv.Itoa(port))
}

func (s *sshHostKeyStore) callback(pin string) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		fingerprint := ssh.FingerprintSHA256(key)
		s.mu.Lock()
		defer s.mu.Unlock()
		if pinned, ok := s.pins[pin]; ok {
			if pinned == fingerprint {
				return nil
			}
			return &sshTunnelError{
				Code:    "ssh_host_key_changed",
				Message: "SSH host key changed; delete and re-create the rule to trust the new key",
			}
		}
		s.pins[pin] = fingerprint
		s.persistLocked()
		return nil
	}
}

// retain drops every pin not in keep.
func (s *sshHostKeyStore) retain(keep map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for pin := range s.pins {
		if _, ok := keep[pin]; !ok {
			delete(s.pins, pin)
			changed = true
		}
	}
	if changed {
		s.persistLocked()
	}
}

// persistLocked writes pins atomically; a failed write keeps the in-memory pin for this session.
func (s *sshHostKeyStore) persistLocked() {
	if s.path == "" {
		return
	}
	data, err := json.Marshal(s.pins)
	if err != nil {
		return
	}
	temporary := s.path + ".tmp"
	if os.WriteFile(temporary, data, 0o600) != nil {
		return
	}
	if os.Rename(temporary, s.path) != nil {
		_ = os.Remove(temporary)
	}
}

type sshTunnelError struct {
	Code    string
	Message string
	Err     error
}

func (e *sshTunnelError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func (e *sshTunnelError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func classifySSHTunnelError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	var tunnelErr *sshTunnelError
	if errors.As(err, &tunnelErr) && tunnelErr.Code != "" {
		return tunnelErr.Code, tunnelErr.Message
	}
	var openErr *ssh.OpenChannelError
	if errors.As(err, &openErr) {
		return "remote_refused", "remote target refused SSH channel"
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "unable to authenticate") ||
		strings.Contains(lower, "no supported methods remain") ||
		strings.Contains(lower, "permission denied") {
		return "ssh_auth_failed", "SSH authentication failed"
	}
	return "ssh_unreachable", "SSH server unreachable"
}

func parseSSHSigner(privateKeyPEM string, passphrase string) (ssh.Signer, error) {
	trimmed := strings.TrimSpace(privateKeyPEM)
	if trimmed == "" {
		return nil, &sshTunnelError{
			Code:    "ssh_key_invalid",
			Message: "SSH private key is required",
		}
	}
	keyBytes := []byte(trimmed)
	defer zeroBytes(keyBytes)

	var signer ssh.Signer
	var err error
	if passphrase != "" {
		passBytes := []byte(passphrase)
		signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, passBytes)
		zeroBytes(passBytes)
	} else {
		signer, err = ssh.ParsePrivateKey(keyBytes)
	}
	if err != nil {
		return nil, &sshTunnelError{
			Code:    "ssh_key_invalid",
			Message: "invalid SSH private key or passphrase",
			Err:     err,
		}
	}
	return signer, nil
}

// isValidSSHForwardTargetHost validates a remote -L destination resolved by the SSH server.
// Loopback hosts such as 127.0.0.1, ::1, and localhost are allowed alongside LAN/DNS names.
func isValidSSHForwardTargetHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") && len(trimmed) > 2 {
		inner := trimmed[1 : len(trimmed)-1]
		if addr, err := netip.ParseAddr(inner); err == nil {
			return !addr.IsUnspecified() && !addr.IsMulticast()
		}
		return false
	}
	return isValidForwardTargetHost(trimmed)
}

func sshCredentialDigest(rule portForwardRule) string {
	if rule.Mode != portForwardModeSSH {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(rule.SshAuthType))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rule.SshUser))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rule.SshPassword))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rule.SshPrivateKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rule.SshPassphrase))
	return hex.EncodeToString(h.Sum(nil))
}

type sshTunnelConfig struct {
	dialFn          portForwardDialFunc
	sshHost         string
	sshPort         int
	sshUser         string
	authType        string
	password        string
	signer          ssh.Signer
	keepalivePeriod time.Duration
	hostKeyCallback ssh.HostKeyCallback
}

func newSSHTunnelDialerForRule(
	rule portForwardRule, dialFn portForwardDialFunc, hostKeys *sshHostKeyStore,
) (*sshTunnelDialer, string, string) {
	if hostKeys == nil {
		hostKeys = newSSHHostKeyStore("")
	}
	var signer ssh.Signer
	if rule.SshAuthType == sshAuthKey {
		parsed, err := parseSSHSigner(rule.SshPrivateKey, rule.SshPassphrase)
		if err != nil {
			code, msg := classifySSHTunnelError(err)
			return nil, code, msg
		}
		signer = parsed
	}
	dialer, err := newSSHTunnelDialer(sshTunnelConfig{
		dialFn:   dialFn,
		sshHost:  rule.SshHost,
		sshPort:  rule.SshPort,
		sshUser:  rule.SshUser,
		authType: rule.SshAuthType,
		password: rule.SshPassword,
		signer:   signer,
		hostKeyCallback: hostKeys.callback(sshHostKeyPin(rule)),
	})
	if err != nil {
		code, msg := classifySSHTunnelError(err)
		return nil, code, msg
	}
	return dialer, "", ""
}

type sshTunnelDialer struct {
	dialFn          portForwardDialFunc
	sshAddr         string
	sshUser         string
	authType        string
	passwordBytes   []byte
	signer          ssh.Signer
	keepalivePeriod time.Duration
	hostKeyCallback ssh.HostKeyCallback

	mu         sync.Mutex
	closed     bool
	client     *ssh.Client
	clientDone chan struct{}
	connecting chan struct{}
}

func newSSHTunnelDialer(cfg sshTunnelConfig) (*sshTunnelDialer, error) {
	if cfg.dialFn == nil {
		return nil, &sshTunnelError{
			Code:    "ssh_unreachable",
			Message: "tailscale transport unavailable",
		}
	}
	port := cfg.sshPort
	if port <= 0 {
		port = defaultSSHPort
	}
	keepalive := cfg.keepalivePeriod
	if keepalive <= 0 {
		keepalive = defaultSSHKeepalivePeriod
	}
	var passwordCopy []byte
	if cfg.password != "" {
		passwordCopy = []byte(cfg.password)
	}
	sshAddr := net.JoinHostPort(strings.TrimSpace(cfg.sshHost), strconv.Itoa(port))
	hostKeyCallback := cfg.hostKeyCallback
	if hostKeyCallback == nil {
		hostKeyCallback = newSSHHostKeyStore("").callback(sshAddr)
	}
	return &sshTunnelDialer{
		dialFn:          cfg.dialFn,
		sshAddr:         sshAddr,
		sshUser:         strings.TrimSpace(cfg.sshUser),
		authType:        strings.ToLower(strings.TrimSpace(cfg.authType)),
		passwordBytes:   passwordCopy,
		signer:          cfg.signer,
		keepalivePeriod: keepalive,
		hostKeyCallback: hostKeyCallback,
	}, nil
}

func (d *sshTunnelDialer) dial(ctx context.Context, network string, targetAddr string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; attempt < 2; attempt++ {
		client, err := d.getOrConnect(ctx)
		if err != nil {
			return nil, err
		}
		conn, err := d.dialThroughClient(ctx, client, network, targetAddr)
		if err == nil {
			return conn, nil
		}
		var openErr *ssh.OpenChannelError
		if errors.As(err, &openErr) {
			return nil, &sshTunnelError{
				Code:    "remote_refused",
				Message: "remote target refused SSH channel",
				Err:     err,
			}
		}
		if ctx.Err() != nil {
			return nil, &sshTunnelError{
				Code:    "remote_refused",
				Message: "SSH dial cancelled or timed out",
				Err:     ctx.Err(),
			}
		}
		d.invalidateClient(client)
		if attempt == 0 {
			continue
		}
		code, msg := classifySSHTunnelError(err)
		return nil, &sshTunnelError{
			Code:    code,
			Message: msg,
			Err:     err,
		}
	}
	return nil, &sshTunnelError{
		Code:    "ssh_unreachable",
		Message: "SSH connection failed",
	}
}

func (d *sshTunnelDialer) dialThroughClient(
	ctx context.Context, client *ssh.Client, network string, targetAddr string,
) (net.Conn, error) {
	type dialOutcome struct {
		conn net.Conn
		err  error
	}
	ch := make(chan dialOutcome, 1)
	go guardGoroutine("port_forward.ssh_channel_dial", func() {
		ch <- dialOutcome{err: errors.New("ssh channel dial panic")}
	}, func() {
		conn, err := client.Dial(network, targetAddr)
		if err == nil && conn != nil {
			conn = wrapSSHChannelConn(conn)
		}
		ch <- dialOutcome{conn: conn, err: err}
	})

	select {
	case res := <-ch:
		return res.conn, res.err
	case <-ctx.Done():
		go guardGoroutine("port_forward.ssh_channel_cleanup", func() {}, func() {
			res := <-ch
			if res.conn != nil {
				_ = res.conn.Close()
			}
		})
		return nil, ctx.Err()
	}
}

// sshDeadlineConn equips an x/crypto/ssh forwarded channel net.Conn (whose native SetReadDeadline
// is unsupported) with timer-backed read deadlines while preserving half-close (CloseWrite) and
// keeping deadline cancellation isolated to the individual channel rather than the shared client.
type sshDeadlineConn struct {
	net.Conn
	mu       sync.Mutex
	timer    *time.Timer
	timedOut atomic.Bool
	closed   bool
}

func wrapSSHChannelConn(conn net.Conn) net.Conn {
	if conn == nil {
		return nil
	}
	return &sshDeadlineConn{Conn: conn}
}

func (c *sshDeadlineConn) CloseWrite() error {
	type halfCloser interface {
		CloseWrite() error
	}
	if hc, ok := c.Conn.(halfCloser); ok {
		return hc.CloseWrite()
	}
	return nil
}

func (c *sshDeadlineConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if t.IsZero() {
		c.mu.Unlock()
		return nil
	}
	d := time.Until(t)
	if d <= 0 {
		c.closed = true
		c.timedOut.Store(true)
		c.mu.Unlock()
		_ = c.Conn.Close()
		return nil
	}
	var timer *time.Timer
	timer = time.AfterFunc(d, func() {
		c.mu.Lock()
		if c.closed || c.timer != timer {
			c.mu.Unlock()
			return
		}
		c.closed = true
		c.timer = nil
		c.timedOut.Store(true)
		c.mu.Unlock()
		_ = c.Conn.Close()
	})
	c.timer = timer
	c.mu.Unlock()
	return nil
}

func (c *sshDeadlineConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *sshDeadlineConn) Read(b []byte) (int, error) {
	if c.timedOut.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := c.Conn.Read(b)
	if err != nil && c.timedOut.Load() {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

func (c *sshDeadlineConn) Close() error {
	c.mu.Lock()
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

func (d *sshTunnelDialer) getOrConnect(ctx context.Context) (*ssh.Client, error) {
	for {
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			return nil, &sshTunnelError{
				Code:    "ssh_unreachable",
				Message: "SSH tunnel closed",
			}
		}
		if d.client != nil {
			c := d.client
			d.mu.Unlock()
			return c, nil
		}
		if d.connecting != nil {
			waitCh := d.connecting
			d.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, &sshTunnelError{
					Code:    "ssh_unreachable",
					Message: "SSH connect timed out",
					Err:     ctx.Err(),
				}
			}
		}
		doneCh := make(chan struct{})
		d.connecting = doneCh
		d.mu.Unlock()

		client, clientDone, err := d.connect(ctx)

		d.mu.Lock()
		d.connecting = nil
		close(doneCh)
		if err != nil {
			d.mu.Unlock()
			return nil, err
		}
		if d.closed {
			d.mu.Unlock()
			_ = client.Close()
			close(clientDone)
			return nil, &sshTunnelError{
				Code:    "ssh_unreachable",
				Message: "SSH tunnel closed",
			}
		}
		d.client = client
		d.clientDone = clientDone
		d.mu.Unlock()

		go guardGoroutine("port_forward.ssh_keepalive", func() {
			d.invalidateClient(client)
		}, func() {
			d.runKeepalive(client, clientDone)
		})

		return client, nil
	}
}

func (d *sshTunnelDialer) buildClientConfig() (*ssh.ClientConfig, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, &sshTunnelError{
			Code:    "ssh_unreachable",
			Message: "SSH tunnel closed",
		}
	}

	var authMethods []ssh.AuthMethod
	switch d.authType {
	case sshAuthTailscale:
		// Tailscale SSH authenticates the node identity over WireGuard ("none" auth).
		authMethods = nil
	case sshAuthKey:
		if d.signer == nil {
			return nil, &sshTunnelError{
				Code:    "ssh_key_invalid",
				Message: "SSH private key is missing",
			}
		}
		authMethods = []ssh.AuthMethod{ssh.PublicKeys(d.signer)}
	case sshAuthPassword:
		if len(d.passwordBytes) == 0 {
			return nil, &sshTunnelError{
				Code:    "ssh_auth_failed",
				Message: "SSH password is required",
			}
		}
		pwSnapshot := string(d.passwordBytes)
		authMethods = []ssh.AuthMethod{
			ssh.Password(pwSnapshot),
			ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
				if len(questions) == 0 {
					return []string{}, nil
				}
				if len(questions) > sshKeyboardChallengeLimit {
					return nil, errors.New("too many keyboard-interactive prompts")
				}
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = pwSnapshot
				}
				return answers, nil
			}),
		}
	default:
		return nil, &sshTunnelError{
			Code:    "ssh_auth_failed",
			Message: "unsupported SSH auth type",
		}
	}

	return &ssh.ClientConfig{
		User:            d.sshUser,
		Auth:            authMethods,
		HostKeyCallback: d.hostKeyCallback,
		Timeout:         defaultSSHHandshakeTimeout,
	}, nil
}

func (d *sshTunnelDialer) connect(ctx context.Context) (*ssh.Client, chan struct{}, error) {
	cfg, err := d.buildClientConfig()
	if err != nil {
		return nil, nil, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, defaultSSHHandshakeTimeout)
	defer cancel()

	rawConn, err := d.dialFn(dialCtx, "tcp", d.sshAddr)
	if err != nil {
		return nil, nil, &sshTunnelError{
			Code:    "ssh_unreachable",
			Message: "failed to reach SSH server",
			Err:     err,
		}
	}

	_ = rawConn.SetDeadline(time.Now().Add(defaultSSHHandshakeTimeout))
	sshConn, chans, reqs, err := ssh.NewClientConn(rawConn, d.sshAddr, cfg)
	if err != nil {
		_ = rawConn.Close()
		code, msg := classifySSHTunnelError(err)
		return nil, nil, &sshTunnelError{
			Code:    code,
			Message: msg,
			Err:     err,
		}
	}
	_ = rawConn.SetDeadline(time.Time{})

	client := ssh.NewClient(sshConn, chans, reqs)
	clientDone := make(chan struct{})
	go guardGoroutine("port_forward.ssh_wait", func() {
		d.invalidateClient(client)
	}, func() {
		_ = client.Wait()
		d.invalidateClient(client)
	})
	return client, clientDone, nil
}

func (d *sshTunnelDialer) runKeepalive(client *ssh.Client, clientDone chan struct{}) {
	ticker := time.NewTicker(d.keepalivePeriod)
	defer ticker.Stop()

	for {
		select {
		case <-clientDone:
			return
		case <-ticker.C:
			reqErr := d.sendKeepaliveWithTimeout(client, clientDone)
			if reqErr != nil {
				d.invalidateClient(client)
				return
			}
		}
	}
}

func (d *sshTunnelDialer) sendKeepaliveWithTimeout(client *ssh.Client, clientDone chan struct{}) error {
	errCh := make(chan error, 1)
	go guardGoroutine("port_forward.ssh_keepalive_req", func() {
		errCh <- errors.New("keepalive panic")
	}, func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		errCh <- err
	})

	timer := time.NewTimer(defaultSSHKeepaliveTimeout)
	defer timer.Stop()

	select {
	case err := <-errCh:
		return err
	case <-clientDone:
		return io.EOF
	case <-timer.C:
		return errors.New("SSH keepalive timeout")
	}
}

func (d *sshTunnelDialer) invalidateClient(target *ssh.Client) {
	if target == nil {
		return
	}
	d.mu.Lock()
	if d.client != target {
		d.mu.Unlock()
		return
	}
	doneCh := d.clientDone
	d.client = nil
	d.clientDone = nil
	d.mu.Unlock()

	if doneCh != nil {
		close(doneCh)
	}
	_ = target.Close()
}

func (d *sshTunnelDialer) close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	client := d.client
	doneCh := d.clientDone
	d.client = nil
	d.clientDone = nil
	zeroBytes(d.passwordBytes)
	d.passwordBytes = nil
	d.signer = nil
	d.mu.Unlock()

	if doneCh != nil {
		close(doneCh)
	}
	if client != nil {
		_ = client.Close()
	}
}

func zeroBytes(buf []byte) {
	for i := range buf {
		buf[i] = 0
	}
}
