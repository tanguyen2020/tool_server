package sshpool

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"serverdash/internal/sshtest"
	"serverdash/internal/store"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AppData", dir) // where os.UserConfigDir looks, per system
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func input(port int) store.Input {
	return store.Input{Name: "web", Host: "127.0.0.1", Port: port, Username: "u", AuthType: "password", Password: sshtest.Password}
}

func add(t *testing.T, st *store.Store, in store.Input) store.Server {
	t.Helper()
	s, err := st.Save(in)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func run(t *testing.T, c *Conn) {
	t.Helper()
	if _, err := c.Exec(context.Background(), "true", 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

// Reaching MaxSessions must not close the connection: that would end every terminal and log on it.
func TestSessionLimitKeepsConnection(t *testing.T) {
	t.Parallel()
	srv := sshtest.Start(t)
	srv.MaxSessions = 2
	c := &Conn{srv: store.Server{Host: "127.0.0.1", Port: srv.Port, Username: "u", AuthType: "password", Password: sshtest.Password}, onHost: func(string) {}}
	defer c.Close()
	var held []*Stream
	for range 2 {
		s, err := c.Stream("hold")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, s)
	}
	if _, err := c.Exec(context.Background(), "true", 5*time.Second); !errors.Is(err, ErrSessionLimit) {
		t.Fatalf("want ErrSessionLimit, got %v", err)
	}
	if srv.Open.Load() != 1 || srv.Logins.Load() != 1 {
		t.Fatalf("connection was dropped: open=%d logins=%d", srv.Open.Load(), srv.Logins.Load())
	}
	// A session that ends while waiting is used.
	time.AfterFunc(500*time.Millisecond, held[0].Stop)
	run(t, c)
	held[1].Stop()
}

func TestEditKeepsConnectionUnlessLoginChanges(t *testing.T) {
	srv := sshtest.Start(t)
	st := newStore(t)
	p := New(st)
	defer p.CloseAll()
	s := add(t, st, input(srv.Port))
	c, _ := p.Get(s.ID)
	run(t, c)

	in := input(srv.Port)
	in.ID, in.Name, in.Password, in.AlwaysMonitor = s.ID, "renamed", "", true
	add(t, st, in)
	if err := st.SetAlwaysMonitor(s.ID, false); err != nil {
		t.Fatal(err)
	}
	if same, _ := p.Get(s.ID); same != c || !c.connected() {
		t.Fatal("renaming or changing monitoring dropped the connection")
	}
	in.Username = "other"
	add(t, st, in)
	if next, _ := p.Get(s.ID); next == c {
		t.Fatal("a new user must open a new connection")
	}
}

func TestCloseIdle(t *testing.T) {
	jumpSrv, appSrv := sshtest.Start(t), sshtest.Start(t)
	st := newStore(t)
	p := New(st)
	defer p.CloseAll()
	jump := add(t, st, input(jumpSrv.Port))
	in := input(appSrv.Port)
	in.JumpID = jump.ID
	app := add(t, st, in)
	c, _ := p.Get(app.ID)
	never := func(string) bool { return false }

	held, err := c.Stream("hold")
	if err != nil {
		t.Fatal(err)
	}
	p.CloseIdle(0, never)
	p.CloseIdle(0, never)
	if !c.connected() || jumpSrv.Open.Load() != 1 {
		t.Fatal("a connection in use, or its jump host, was closed")
	}
	held.Stop()
	p.CloseIdle(time.Hour, never)
	p.CloseIdle(0, func(string) bool { return true })
	if !c.connected() {
		t.Fatal("closed too early")
	}
	p.CloseIdle(0, never)
	waitFor(t, "app connection closed", func() bool { return appSrv.Open.Load() == 0 })
	p.CloseIdle(0, never)
	waitFor(t, "jump connection closed", func() bool { return jumpSrv.Open.Load() == 0 })
	run(t, c) // connects again by itself
	if appSrv.Logins.Load() != 2 {
		t.Fatalf("logins = %d", appSrv.Logins.Load())
	}
}

func TestRefusedSignInIsNotRepeated(t *testing.T) {
	t.Parallel()
	srv := sshtest.Start(t)
	c := &Conn{srv: store.Server{Host: "127.0.0.1", Port: srv.Port, Username: "u", AuthType: "password", Password: "wrong"}, onHost: func(string) {}}
	_, err := c.Client()
	if err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("got %v", err)
	}
	if !c.Waiting() || retryDelay(err, 1) != time.Minute || retryDelay(err, 9) != 15*time.Minute {
		t.Error("a refused sign-in must wait before the next attempt")
	}
	if d := retryDelay(errors.New("connection timed out"), 1); d != 3*time.Second {
		t.Errorf("network failure: first retry after %v", d)
	}
	c.check() // the Reconnect button
	if c.Waiting() {
		t.Error("Reconnect must not wait")
	}
}

// A server that accepts the TCP connection and then stays silent used to block the server for good.
func TestSilentServerTimesOut(t *testing.T) {
	old := handshakeTimeout
	handshakeTimeout = 300 * time.Millisecond
	defer func() { handshakeTimeout = old }()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c := &Conn{srv: store.Server{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Username: "u", AuthType: "password", Password: "x"}, onHost: func(string) {}}
	if _, err := c.Client(); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("got %v", err)
	}
}

func TestReconnectsAfterCut(t *testing.T) {
	t.Parallel()
	srv := sshtest.Start(t)
	c := &Conn{srv: store.Server{Host: "127.0.0.1", Port: srv.Port, Username: "u", AuthType: "password", Password: sshtest.Password}, onHost: func(string) {}}
	defer c.Close()
	run(t, c)
	srv.Cut()
	waitFor(t, "drop noticed", func() bool { return !c.connected() })
	run(t, c)
}
