// Package sshtest is a small SSH server for tests: it counts connections and can limit sessions like sshd does.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

const Password = "secret"

type Server struct {
	Port        int
	MaxSessions int32                   // 0 = no limit
	Reply       func(cmd string) string // output of a command; "hold" runs until the session is closed

	Logins  atomic.Int32 // connections accepted, successful or not
	Open    atomic.Int32 // signed-in connections open now
	mu      sync.Mutex
	clients []net.Conn
}

// Start runs a server on a free local port until the test ends.
func Start(t *testing.T) *Server {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if string(pw) != Password {
			return nil, io.EOF
		}
		return nil, nil
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Port: ln.Addr().(*net.TCPAddr).Port}
	t.Cleanup(func() { _ = ln.Close(); s.Cut() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			s.Logins.Add(1)
			s.mu.Lock()
			s.clients = append(s.clients, nc)
			s.mu.Unlock()
			go s.serve(nc, cfg)
		}
	}()
	return s
}

// Cut drops every connection, like a network failure.
func (s *Server) Cut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.clients {
		_ = c.Close()
	}
	s.clients = nil
}

func (s *Server) serve(nc net.Conn, cfg *ssh.ServerConfig) {
	defer nc.Close()
	_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	s.Open.Add(1)
	defer s.Open.Add(-1)
	go ssh.DiscardRequests(reqs) // answers keepalives
	var sessions atomic.Int32
	for ch := range chans {
		switch ch.ChannelType() {
		case "session":
			if n := sessions.Add(1); s.MaxSessions > 0 && n > s.MaxSessions {
				sessions.Add(-1)
				_ = ch.Reject(ssh.ConnectionFailed, "open failed") // what sshd answers over MaxSessions
				continue
			}
			c, rq, err := ch.Accept()
			if err != nil {
				return
			}
			go func() { s.session(c, rq); sessions.Add(-1) }()
		case "direct-tcpip":
			var to struct {
				Host  string
				Port  uint32
				From  string
				FPort uint32
			}
			_ = ssh.Unmarshal(ch.ExtraData(), &to)
			out, err := net.Dial("tcp", net.JoinHostPort(to.Host, strconv.Itoa(int(to.Port))))
			if err != nil {
				_ = ch.Reject(ssh.ConnectionFailed, err.Error())
				continue
			}
			c, rq, err := ch.Accept()
			if err != nil {
				return
			}
			go ssh.DiscardRequests(rq)
			go func() { _, _ = io.Copy(out, c); _ = out.Close() }()
			go func() { _, _ = io.Copy(c, out); _ = c.Close() }()
		default:
			_ = ch.Reject(ssh.UnknownChannelType, "")
		}
	}
}

func (s *Server) session(c ssh.Channel, reqs <-chan *ssh.Request) {
	defer c.Close()
	for r := range reqs {
		if r.Type != "exec" {
			_ = r.Reply(false, nil)
			continue
		}
		var p struct{ Cmd string }
		_ = ssh.Unmarshal(r.Payload, &p)
		_ = r.Reply(true, nil)
		if p.Cmd == "hold" {
			for range reqs { // until the client closes the session
			}
			return
		}
		if s.Reply != nil {
			_, _ = io.WriteString(c, s.Reply(p.Cmd))
		}
		_, _ = c.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
		return
	}
}
