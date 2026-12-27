package monitor

import (
	"context"
	"sync"
	"testing"
	"time"

	"serverdash/internal/sshpool"
	"serverdash/internal/sshtest"
	"serverdash/internal/store"
)

// Only servers with an open tab, or set to be always monitored, are connected.
func TestConnectsOnDemand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	add := func(name string, always bool) (*sshtest.Server, string) {
		srv := sshtest.Start(t)
		s, err := st.Save(store.Input{Name: name, Host: "127.0.0.1", Port: srv.Port, Username: "u", AuthType: "password", Password: sshtest.Password, AlwaysMonitor: always})
		if err != nil {
			t.Fatal(err)
		}
		return srv, s.ID
	}
	always, alwaysID := add("always", true)
	closed, closedID := add("closed", false)
	opened, openedID := add("opened", false)

	pool := sshpool.New(st)
	defer pool.CloseAll()
	m := New(st, pool)
	var mu sync.Mutex
	status := map[string][]string{}
	m.OnSnapshot = func(s *Snapshot) { mu.Lock(); status[s.ID] = append(status[s.ID], s.Status); mu.Unlock() }
	m.OnAlert = func(a Alert) { t.Errorf("unexpected alert: %+v", a) }
	last := func(id string) string {
		mu.Lock()
		defer mu.Unlock()
		if l := status[id]; len(l) > 0 {
			return l[len(l)-1]
		}
		return ""
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if ok() {
				return
			}
		}
		t.Fatalf("timed out: %s (%v)", what, status)
	}
	if got := m.All().Snapshots; got[0].Status != "connecting" || got[1].Status != "idle" {
		t.Fatalf("at start: %s, %s", got[0].Status, got[1].Status)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	wait("always monitored server connects", func() bool { return last(alwaysID) == "online" })
	if opened.Logins.Load() != 0 || closed.Logins.Load() != 0 {
		t.Fatal("connected to servers nobody opened")
	}

	m.SetOpen(2, []string{openedID})
	m.SetOpen(1, []string{closedID}) // overtaken by the call above
	wait("opened server connects", func() bool { return last(openedID) == "online" })

	// A short drop is retried before the server is called offline.
	opened.Cut()
	wait("reconnects", func() bool { return opened.Logins.Load() == 2 })

	m.SetOpen(3, nil)
	m.releaseUnwanted()
	if last(openedID) != "online" {
		t.Fatal("a server stays monitored for a while after its tab is closed")
	}
	m.mu.Lock()
	m.lease[openedID] = time.Now()
	m.mu.Unlock()
	m.releaseUnwanted()
	if last(openedID) != "idle" {
		t.Fatalf("after the lease: %s", last(openedID))
	}
	pool.CloseIdle(0, m.wanted)
	wait("connection closed", func() bool { return opened.Open.Load() == 0 })
	if always.Open.Load() != 1 || closed.Logins.Load() != 0 {
		t.Error("the other servers changed")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, s := range status[openedID] {
		if s == "offline" {
			t.Errorf("shown offline: %v", status[openedID])
		}
	}
}
