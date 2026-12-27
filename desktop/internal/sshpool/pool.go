// Package sshpool keeps one long-lived SSH connection per server; every command runs on
// a session of that connection (OpenSSH allows 10 sessions per connection by default).
package sshpool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"serverdash/internal/store"
)

// DockerBin returns the docker command, with sudo when the user is not in the docker group.
func DockerBin(s store.Server) string {
	if s.UseSudo {
		return "sudo -n docker"
	}
	return "docker"
}

type Result struct {
	Stdout string
	Stderr string
	Code   int
}

type Conn struct {
	mu       sync.Mutex
	srv      store.Server
	client   *ssh.Client
	onHost   func(fingerprint string)
	via      Via   // jump host, nil for a direct connection
	link     *link // the network side of client
	lastErr  error
	lastFail time.Time
	failures int // failed attempts in a row, for the retry delay
	closed   bool

	busy      int       // sessions and forwarded connections open now
	lastUse   time.Time // last time something used the connection
	seenBytes int64     // link traffic at the last idle check

	sftp   *sftp.Client
	sftpOf *ssh.Client // the connection the SFTP client runs on
}

// Via returns the SSH connection of the jump host (bastion) a server is reached through.
type Via func() (*ssh.Client, error)

// retryAfter: after a failed connection, wait before retrying so the server is not hammered.
const retryAfter = 10 * time.Second

// handshakeTimeout bounds the SSH handshake and sign-in once the TCP connection is up. Slow servers (reverse
// DNS, PAM) can need several seconds; without a limit a server that accepts and stays silent would hang forever.
var handshakeTimeout = 25 * time.Second

// ErrSessionLimit: the server refused one more session on a connection that otherwise works (sshd MaxSessions).
var ErrSessionLimit = errors.New("the server refused another session on this connection (MaxSessions): close a terminal or log and try again")

func authMethods(c store.Credentials) ([]ssh.AuthMethod, func(), error) {
	noop := func() {}
	switch c.AuthType {
	case "password":
		pw := c.PlainPassword
		return []ssh.AuthMethod{
			ssh.Password(pw),
			// Many Debian servers only allow password login via keyboard-interactive.
			ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range ans {
					ans[i] = pw
				}
				return ans, nil
			}),
		}, noop, nil
	case "key", "keyPath":
		var signer ssh.Signer
		var err error
		if c.PlainPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(c.PlainPrivateKey, []byte(c.PlainPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(c.PlainPrivateKey)
		}
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return nil, noop, errors.New("the private key is protected, enter its passphrase")
		}
		if err != nil {
			return nil, noop, fmt.Errorf("invalid private key: %w", err)
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, noop, nil
	case "agent":
		ag, closeFn, err := dialAgent()
		if err != nil {
			return nil, noop, fmt.Errorf("cannot connect to SSH agent: %w", err)
		}
		return []ssh.AuthMethod{ssh.PublicKeysCallback(ag.Signers)}, closeFn, nil
	}
	return nil, noop, errors.New("invalid authentication type")
}

func dial(srv store.Server, onHost func(string), via Via) (*ssh.Client, *link, error) {
	creds, err := store.Decrypt(srv)
	if err != nil {
		return nil, nil, err
	}
	auth, cleanup, err := authMethods(creds)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()

	var hostErr error
	cfg := &ssh.ClientConfig{
		User:    srv.Username,
		Auth:    auth,
		Timeout: 10 * time.Second,
		// Trust-on-first-use: remember the fingerprint the first time, require a match afterwards (prevents MITM).
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			fp := ssh.FingerprintSHA256(key)
			if srv.HostKey == "" {
				onHost(fp)
				return nil
			}
			if srv.HostKey != fp {
				hostErr = fmt.Errorf("host key has changed (%s). If you just reinstalled the server, click \"Reset host key\"", fp)
				return hostErr
			}
			return nil
		},
	}
	addr := net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port))
	nc, err := dialTCP(via, addr, cfg.Timeout)
	if err != nil {
		return nil, nil, err
	}
	l := &link{Conn: nc}
	// A timer rather than a deadline: a channel through a jump host has no deadlines.
	timer := time.AfterFunc(handshakeTimeout, func() { _ = nc.Close() })
	c, chans, reqs, err := ssh.NewClientConn(l, addr, cfg)
	inTime := timer.Stop()
	if hostErr != nil {
		_ = nc.Close()
		return nil, nil, hostErr
	}
	if err != nil || !inTime {
		_ = nc.Close()
		if !inTime {
			return nil, nil, fmt.Errorf("the server accepted the connection but did not finish the SSH sign-in within %d s", int(handshakeTimeout.Seconds()))
		}
		return nil, nil, friendly(err)
	}
	return ssh.NewClient(c, chans, reqs), l, nil
}

// dialTCP reaches the server directly, or through a TCP channel of the jump host's connection (like ssh -J).
func dialTCP(via Via, addr string, timeout time.Duration) (net.Conn, error) {
	if via == nil {
		nc, err := net.DialTimeout("tcp", addr, timeout)
		if err != nil {
			return nil, friendly(err)
		}
		return nc, nil
	}
	jump, err := via()
	if err != nil {
		return nil, fmt.Errorf("jump host: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	nc, err := jump.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("jump host cannot reach %s: %w", addr, err)
	}
	return nc, nil
}

// link counts the traffic of a connection. Data coming in proves that it is alive, even when a busy or
// saturated connection is late to answer a keepalive.
type link struct {
	net.Conn
	lastRead atomic.Int64 // unix nanoseconds
	bytes    atomic.Int64
}

func (l *link) Read(p []byte) (int, error) {
	n, err := l.Conn.Read(p)
	if n > 0 {
		l.lastRead.Store(time.Now().UnixNano())
		l.bytes.Add(int64(n))
	}
	return n, err
}

func (l *link) Write(p []byte) (int, error) {
	n, err := l.Conn.Write(p)
	l.bytes.Add(int64(n))
	return n, err
}

// heardSince tells whether anything arrived from the server after t.
func (l *link) heardSince(t time.Time) bool { return l != nil && l.lastRead.Load() > t.UnixNano() }

func friendly(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unable to authenticate"):
		return errors.New("authentication failed: wrong user, password or key")
	case strings.Contains(msg, "i/o timeout"):
		return errors.New("connection timed out (10s): check IP, port and firewall")
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "actively refused"):
		return errors.New("connection refused: SSH is not running or wrong port")
	case strings.Contains(msg, "handshake failed") && (strings.Contains(msg, "EOF") || strings.Contains(msg, "reset by peer") || strings.Contains(msg, "forcibly closed")):
		return errors.New("the server closed the connection before sign-in: too many connections at once (MaxStartups), or this computer's address is blocked (fail2ban)")
	case strings.Contains(msg, "no such host"):
		return errors.New("cannot resolve host name")
	}
	return err
}

func (c *Conn) get() (*ssh.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("connection closed")
	}
	c.lastUse = time.Now()
	if c.client != nil {
		return c.client, nil
	}
	if c.lastErr != nil && time.Since(c.lastFail) < min(retryAfter, retryDelay(c.lastErr, c.failures)) {
		return nil, c.lastErr
	}
	client, l, err := dial(c.srv, func(fp string) {
		c.srv.HostKey = fp
		c.onHost(fp)
	}, c.via)
	if err != nil {
		c.lastErr, c.lastFail = err, time.Now()
		c.failures++
		return nil, err
	}
	c.client, c.link, c.lastErr, c.failures = client, l, nil, 0
	c.lastUse, c.seenBytes = time.Now(), 0
	go c.keepalive(client, l)
	return client, nil
}

// retryDelay is how long automatic polling waits after n failed attempts in a row. A refused sign-in is repeated
// rarely: more attempts cannot succeed, and tools like fail2ban block the address after a few of them.
func retryDelay(err error, n int) time.Duration {
	delays := []time.Duration{3 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute}
	if msg := err.Error(); strings.Contains(msg, "authentication failed") || strings.Contains(msg, "host key has changed") {
		delays = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
	}
	return delays[min(max(n, 1), len(delays))-1]
}

// Waiting tells the monitor to leave a server alone for now: its last attempts failed and the next one is not due.
func (c *Conn) Waiting() bool {
	if !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	return c.client == nil && c.lastErr != nil && time.Since(c.lastFail) < retryDelay(c.lastErr, c.failures)
}

// use marks the connection as in use until the returned function is called (more than once is fine).
func (c *Conn) use() func() {
	c.mu.Lock()
	c.busy++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.busy--
			c.lastUse = time.Now()
			c.mu.Unlock()
		})
	}
}

// idleTraffic: less than this between two idle checks is only keepalives.
const idleTraffic = 4096

// disconnectIdle closes the connection when nothing has used it for idle. The Conn stays usable: the next call
// connects again. A connection that is being opened right now counts as in use.
func (c *Conn) disconnectIdle(idle time.Duration) bool {
	if !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	if c.client == nil {
		return false
	}
	// Transfers over SFTP share one long session, so they show as traffic.
	if n := c.link.bytes.Load(); n-c.seenBytes > idleTraffic {
		c.seenBytes, c.lastUse = n, time.Now()
	} else {
		c.seenBytes = n
	}
	if c.busy > 0 || time.Since(c.lastUse) < idle {
		return false
	}
	client, files := c.client, c.sftp
	c.client, c.link, c.sftp, c.sftpOf = nil, nil, nil, nil
	go func() {
		if files != nil {
			_ = files.Close()
		}
		_ = client.Close()
	}()
	return true
}

func (c *Conn) connected() bool {
	if !c.mu.TryLock() {
		return true // being opened
	}
	defer c.mu.Unlock()
	return c.client != nil
}

// keepalive detects dead connections (network drop, server reboot) so the next call reconnects.
func (c *Conn) keepalive(client *ssh.Client, l *link) {
	done := make(chan struct{})
	go func() {
		_ = client.Wait()
		close(done)
	}()
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	fails := 0
	for {
		select {
		case <-done:
			c.drop(client)
			return
		case <-t.C:
			asked := time.Now()
			errc := make(chan error, 1)
			go func() {
				_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
				errc <- err
			}()
			select {
			case err := <-errc:
				if err != nil {
					fails++
				} else {
					fails = 0
				}
			case <-time.After(10 * time.Second):
				// Busy, not dead, as long as data keeps coming in.
				if l.heardSince(asked) {
					fails = 0
				} else {
					fails++
				}
			}
			if fails >= 3 {
				_ = client.Close()
			}
		}
	}
}

// alive asks the server to answer a keepalive within timeout; a connection that does not is closed.
// After a sleep or a network change a connection often still looks open but never answers again.
func alive(client *ssh.Client, l *link, timeout time.Duration) bool {
	asked := time.Now()
	errc := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		errc <- err
	}()
	select {
	case err := <-errc:
		if err == nil {
			return true
		}
	case <-time.After(timeout):
		if l.heardSince(asked) {
			return true
		}
	}
	_ = client.Close()
	return false
}

// probeTimeout: how long a live connection may take to answer when it is checked on demand.
const probeTimeout = 5 * time.Second

// check drops the connection when it no longer answers and forgets the last failure,
// so the next call connects right away instead of waiting out retryAfter.
func (c *Conn) check() {
	c.mu.Lock()
	client, l := c.client, c.link
	c.lastErr, c.failures = nil, 0
	c.mu.Unlock()
	if client != nil && !alive(client, l, probeTimeout) {
		c.drop(client)
	}
}

func (c *Conn) drop(client *ssh.Client) {
	c.mu.Lock()
	if c.client == client {
		c.client = nil
	}
	c.mu.Unlock()
}

func (c *Conn) Close() {
	c.mu.Lock()
	c.closed = true
	if c.sftp != nil {
		_ = c.sftp.Close()
		c.sftp = nil
	}
	if c.client != nil {
		_ = c.client.Close()
		c.client = nil
	}
	c.mu.Unlock()
}

// Client returns the live SSH connection (connecting when needed). Used to reach other servers through it.
func (c *Conn) Client() (*ssh.Client, error) { return c.get() }

// Dial opens a TCP connection from the server's side (port forwarding).
func (c *Conn) Dial(addr string) (net.Conn, error) {
	client, err := c.get()
	if err != nil {
		return nil, err
	}
	done := c.use()
	nc, err := client.Dial("tcp", addr)
	if err != nil {
		done()
		return nil, err
	}
	return &usedConn{nc, done}, nil
}

// usedConn keeps the SSH connection marked as in use until the forwarded connection is closed.
type usedConn struct {
	net.Conn
	done func()
}

func (u *usedConn) Close() error {
	defer u.done()
	return u.Conn.Close()
}

// SFTP returns an SFTP client on the existing connection (no new login); recreated after a reconnect.
func (c *Conn) SFTP() (*sftp.Client, error) {
	client, err := c.get()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sftp != nil && c.sftpOf == client {
		return c.sftp, nil
	}
	if c.sftp != nil {
		_ = c.sftp.Close()
	}
	s, err := sftp.NewClient(client)
	if err != nil {
		return nil, fmt.Errorf("SFTP is not available on this server: %w", err)
	}
	c.sftp, c.sftpOf = s, client
	return s, nil
}

// sessionTimeout: a healthy connection opens a session at once; one that takes this long is dead.
const sessionTimeout = 15 * time.Second

// sessionWait: how long to wait for a free session when the server is at its limit. The app's own
// commands are short, so one usually ends within that time.
const sessionWait = 4 * time.Second

// Session opens a session on the server's connection; call done when it has ended.
func (c *Conn) Session() (sess *ssh.Session, done func(), err error) {
	client, err := c.get()
	if err != nil {
		return nil, nil, err
	}
	return c.newSession(client)
}

// newSession opens a session, dropping the connection only when it is really dead: closing it also ends every
// terminal, log and transfer running on it. A server that refuses one more session (MaxSessions) is not dead.
func (c *Conn) newSession(client *ssh.Client) (*ssh.Session, func(), error) {
	done := c.use()
	start := time.Now()
	for {
		sess, err := c.openSession(client)
		if err == nil {
			return sess, done, nil
		}
		var refused *ssh.OpenChannelError
		if !errors.As(err, &refused) {
			done()
			return nil, nil, err
		}
		if refused.Reason == ssh.Prohibited {
			done()
			return nil, nil, fmt.Errorf("cannot open SSH session: %w", err)
		}
		if time.Since(start) > sessionWait {
			done()
			return nil, nil, ErrSessionLimit
		}
		time.Sleep(400 * time.Millisecond)
	}
}

// openSession makes one attempt. Without the time limit, a connection that died silently would hang every
// command until keepalive notices.
func (c *Conn) openSession(client *ssh.Client) (*ssh.Session, error) {
	type opened struct {
		sess *ssh.Session
		err  error
	}
	c.mu.Lock()
	l := c.link
	c.mu.Unlock()
	asked := time.Now()
	ch := make(chan opened, 1)
	go func() {
		s, err := client.NewSession()
		ch <- opened{s, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			var refused *ssh.OpenChannelError
			if errors.As(r.err, &refused) {
				return nil, r.err
			}
			_ = client.Close()
			c.drop(client)
			return nil, fmt.Errorf("cannot open SSH session: %w", r.err)
		}
		return r.sess, nil
	case <-time.After(sessionTimeout):
		go func() {
			if r := <-ch; r.sess != nil {
				_ = r.sess.Close()
			}
		}()
		if l.heardSince(asked) {
			return nil, errors.New("the server is too busy to open another session")
		}
		_ = client.Close()
		c.drop(client)
		return nil, errors.New("the connection stopped answering; reconnecting")
	}
}

// Exec runs a command and waits for its result, up to timeout.
func (c *Conn) Exec(ctx context.Context, cmd string, timeout time.Duration) (Result, error) {
	sess, release, err := c.Session()
	if err != nil {
		return Result{}, err
	}
	defer release()
	defer sess.Close()
	var stdout, stderr bytes.Buffer
	sess.Stdout, sess.Stderr = &stdout, &stderr
	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err = <-done:
	case <-timer.C:
		_ = sess.Close()
		return Result{}, fmt.Errorf("command timed out after %v", timeout)
	case <-ctx.Done():
		_ = sess.Close()
		return Result{}, ctx.Err()
	}
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		res.Code = exitErr.ExitStatus()
		return res, nil
	}
	return res, err
}

// Stream runs a long-running command (docker logs -f) and returns a stdout+stderr reader.
type Stream struct {
	sess *ssh.Session
	done func()
	io.Reader
}

func (s *Stream) Stop() {
	defer s.done()
	_ = s.sess.Signal(ssh.SIGTERM)
	_ = s.sess.Close()
}

func (s *Stream) Wait() error {
	defer s.done()
	return s.sess.Wait()
}

func (c *Conn) Stream(cmd string) (*Stream, error) {
	sess, release, err := c.Session()
	if err != nil {
		return nil, err
	}
	fail := func(err error) error {
		_ = sess.Close()
		release()
		return err
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		return nil, fail(err)
	}
	if err := sess.Start(cmd); err != nil {
		return nil, fail(err)
	}
	return &Stream{sess: sess, done: release, Reader: out}, nil
}

// Proc is a command with its input and output open, to pipe data between servers (docker save | docker load).
type Proc struct {
	sess   *ssh.Session
	done   func()
	Stdin  io.WriteCloser
	Stdout io.Reader
	stderr *bytes.Buffer
}

// Start runs cmd with its stdin and stdout as pipes; stderr is kept for the error message.
func (c *Conn) Start(cmd string) (*Proc, error) {
	sess, release, err := c.Session()
	if err != nil {
		return nil, err
	}
	fail := func(err error) error {
		_ = sess.Close()
		release()
		return err
	}
	p := &Proc{sess: sess, done: release, stderr: &bytes.Buffer{}}
	sess.Stderr = p.stderr
	if p.Stdin, err = sess.StdinPipe(); err == nil {
		p.Stdout, err = sess.StdoutPipe()
	}
	if err == nil {
		err = sess.Start(cmd)
	}
	if err != nil {
		return nil, fail(err)
	}
	return p, nil
}

// Wait waits for the command; a failure carries what it wrote to stderr.
func (p *Proc) Wait() error {
	defer p.done()
	err := p.sess.Wait()
	if err != nil {
		if msg := strings.TrimSpace(p.stderr.String()); msg != "" {
			return errors.New(msg)
		}
	}
	return err
}

// Stderr is what the command wrote to stderr so far.
func (p *Proc) Stderr() string { return p.stderr.String() }

func (p *Proc) Close() {
	defer p.done()
	_ = p.sess.Close()
}

type Pool struct {
	mu    sync.Mutex
	st    *store.Store
	conns map[string]*Conn
}

func New(st *store.Store) *Pool {
	p := &Pool{st: st, conns: map[string]*Conn{}}
	st.OnChange(p.serverChanged)
	return p
}

// serverChanged drops the connection of a removed server, or of one that is now reached or signed in to
// differently. A new name, group or option leaves it (and the terminals on it) alone.
func (p *Pool) serverChanged(id string) {
	p.mu.Lock()
	c := p.conns[id]
	p.mu.Unlock()
	if c == nil {
		return
	}
	now, ok := p.st.Get(id)
	if old := &c.srv; ok && old.Host == now.Host && old.Port == now.Port && old.Username == now.Username && old.JumpID == now.JumpID &&
		old.AuthType == now.AuthType && old.PrivateKeyPath == now.PrivateKeyPath &&
		old.Password == now.Password && old.PrivateKey == now.PrivateKey && old.Passphrase == now.Passphrase {
		return
	}
	p.Drop(id)
}

// CloseIdle disconnects the servers nothing has used for idle, except those keep returns true for and the jump
// hosts of servers still connected. They connect again on the next use.
func (p *Pool) CloseIdle(idle time.Duration, keep func(id string) bool) {
	p.mu.Lock()
	conns := maps.Clone(p.conns)
	p.mu.Unlock()
	jumps := map[string]bool{}
	for _, c := range conns {
		if c.srv.JumpID != "" && c.connected() {
			jumps[c.srv.JumpID] = true
		}
	}
	for id, c := range conns {
		if !jumps[id] && !keep(id) {
			c.disconnectIdle(idle)
		}
	}
}

func (p *Pool) Get(id string) (*Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.conns[id]; ok {
		return c, nil
	}
	srv, ok := p.st.Get(id)
	if !ok {
		return nil, errors.New("server not found")
	}
	c := &Conn{srv: srv, onHost: func(fp string) { p.st.SetHostKey(id, fp) }, via: p.via(srv.JumpID)}
	p.conns[id] = c
	return c, nil
}

// via returns how to reach the jump host, or nil for a direct connection.
func (p *Pool) via(jumpID string) Via {
	if jumpID == "" {
		return nil
	}
	return func() (*ssh.Client, error) {
		jc, err := p.Get(jumpID)
		if err != nil {
			return nil, err
		}
		return jc.get()
	}
}

// Via is exported for testing an unsaved server that goes through a jump host.
func (p *Pool) Via(jumpID string) Via { return p.via(jumpID) }

// Drop closes a server's connection and the ones that go through it (it may be their jump host).
func (p *Pool) Drop(id string) {
	p.mu.Lock()
	c := p.conns[id]
	delete(p.conns, id)
	var through []string
	for k, x := range p.conns {
		if x.srv.JumpID == id {
			through = append(through, k)
		}
	}
	p.mu.Unlock()
	if c != nil {
		c.Close()
	}
	for _, k := range through {
		p.Drop(k)
	}
}

// Reconnect makes the next call to a server connect right away instead of waiting out the retry delay.
// The server's connection and those of its jump hosts are dropped only when they no longer answer,
// so work still running on a working connection (a transfer, a backup, a terminal) is not cut.
func (p *Pool) Reconnect(id string) {
	seen := map[string]bool{}
	for id != "" && !seen[id] {
		seen[id] = true
		c, err := p.Get(id)
		if err != nil {
			return
		}
		c.check()
		id = c.srv.JumpID
	}
}

// CheckAll drops every connection that no longer answers and clears the retry delays, in parallel.
// Used when the network comes back or the computer wakes up; connections that still work
// (open terminals, running transfers) are left alone.
func (p *Pool) CheckAll() {
	p.mu.Lock()
	conns := make([]*Conn, 0, len(p.conns))
	for _, c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c *Conn) {
			defer wg.Done()
			c.check()
		}(c)
	}
	wg.Wait()
}

func (p *Pool) CloseAll() {
	p.mu.Lock()
	conns := p.conns
	p.conns = map[string]*Conn{}
	p.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

type TestResult struct {
	Hostname string `json:"hostname"`
	Docker   string `json:"docker"`
	HostKey  string `json:"hostKey"`
}

// Test tries a connection with an unsaved config (the "Add server" form).
func Test(ctx context.Context, srv store.Server, via Via) (TestResult, error) {
	c := &Conn{srv: srv, onHost: func(string) {}, via: via}
	defer c.Close()
	res, err := c.Exec(ctx, "hostname; "+DockerBin(srv)+" version --format '{{.Server.Version}}' 2>&1 | head -1", 15*time.Second)
	if err != nil {
		return TestResult{}, err
	}
	lines := strings.SplitN(strings.TrimSpace(res.Stdout), "\n", 2)
	out := TestResult{Hostname: lines[0], HostKey: c.srv.HostKey}
	if len(lines) > 1 {
		out.Docker = strings.TrimSpace(lines[1])
	}
	return out, nil
}

// Term is an interactive shell with a pseudo-terminal, opened on the server's existing connection.
type Term struct {
	sess  *ssh.Session
	done  func()
	stdin io.WriteCloser
	out   io.Reader
}

func (t *Term) Read(p []byte) (int, error)  { return t.out.Read(p) }
func (t *Term) Write(p []byte) (int, error) { return t.stdin.Write(p) }
func (t *Term) Resize(cols, rows int) error { return t.sess.WindowChange(rows, cols) }

func (t *Term) Wait() error {
	defer t.done()
	return t.sess.Wait()
}

func (t *Term) Close() {
	defer t.done()
	_ = t.sess.Close()
}

// Terminal opens a new session with a PTY: the login shell when command is empty, otherwise command.
// No new SSH connection or login is needed — it reuses the one the dashboard already holds.
func (c *Conn) Terminal(cols, rows int, command string) (*Term, error) {
	sess, release, err := c.Session()
	if err != nil {
		return nil, err
	}
	fail := func(err error) error {
		_ = sess.Close()
		release()
		return err
	}
	modes := ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 14400, ssh.TTY_OP_OSPEED: 14400}
	if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		return nil, fail(fmt.Errorf("cannot allocate a terminal: %w", err))
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		return nil, fail(err)
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		return nil, fail(err)
	}
	if command == "" {
		err = sess.Shell()
	} else {
		err = sess.Start(command)
	}
	if err != nil {
		return nil, fail(err)
	}
	return &Term{sess: sess, done: release, stdin: stdin, out: out}, nil
}

// KeyFingerprint is the SHA256 fingerprint of the server's private key (key sign-in only), "" otherwise.
func KeyFingerprint(srv store.Server) string {
	if srv.AuthType != "key" && srv.AuthType != "keyPath" {
		return ""
	}
	c, err := store.Decrypt(srv)
	if err != nil {
		return ""
	}
	var signer ssh.Signer
	if c.PlainPassphrase != "" {
		signer, err = ssh.ParsePrivateKeyWithPassphrase(c.PlainPrivateKey, []byte(c.PlainPassphrase))
	} else {
		signer, err = ssh.ParsePrivateKey(c.PlainPrivateKey)
	}
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(signer.PublicKey())
}
