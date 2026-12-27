// Package monitor periodically collects metrics from every server, keeps short-term history in memory
// and detects incidents (server unreachable, container stopped unexpectedly, thresholds exceeded).
package monitor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"serverdash/internal/hostinfo"
	"serverdash/internal/sshpool"
	"serverdash/internal/store"
)

const (
	activeInterval = 5 * time.Second  // window visible
	idleInterval   = 30 * time.Second // window minimized/hidden
	historyMax     = 360              // 30 minutes at 5s cycles
	collectTimeout = 25 * time.Second
	hysteresis     = 5.0 // a threshold alert resolves only once the value drops this many points below it
	maintEvery     = time.Hour
	restartsEvery  = time.Minute
	loopWindow     = 10 * time.Minute
	loopRestarts   = 3 // restarts within loopWindow that count as a restart loop
	maintRetry     = 10 * time.Minute
	rebootTimeout  = 15 * time.Minute       // a rebooting server that is not back by then raises an alert
	wakeGap        = time.Minute            // a polling pause this much longer than expected means the computer slept
	watchLease     = 4 * time.Minute        // a server stays monitored this long after its tab is closed
	idleClose      = time.Minute            // an unmonitored server's connection closes after this long without use
	connectStagger = 200 * time.Millisecond // between servers when many connect at once
	retrySoon      = 4 * time.Second        // second try after a single failed collection
)

type Point struct {
	T        int64    `json:"t"`
	CPU      *float64 `json:"cpu"`
	Mem      float64  `json:"mem"`
	RX       *float64 `json:"rx"`
	TX       *float64 `json:"tx"`
	User     *float64 `json:"user"`
	System   *float64 `json:"system"`
	IOWait   *float64 `json:"iowait"`
	Steal    *float64 `json:"steal"`
	Load1    float64  `json:"load1"`
	Load5    float64  `json:"load5"`
	Load15   float64  `json:"load15"`
	MemUsed  float64  `json:"memUsed"`
	MemCache float64  `json:"memCache"`
	IORead   *float64 `json:"ioRead"`
	IOWrite  *float64 `json:"ioWrite"`
	// Added for the pressure / swap / disk latency / TCP charts.
	SwapUsed    float64  `json:"swapUsed"`
	SwapIn      *float64 `json:"swapIn"`
	SwapOut     *float64 `json:"swapOut"`
	PSICPU      *float64 `json:"psiCpu"`
	PSIMem      *float64 `json:"psiMem"`
	PSIMemFull  *float64 `json:"psiMemFull"`
	PSIIO       *float64 `json:"psiIo"`
	PSIIOFull   *float64 `json:"psiIoFull"`
	IOUtil      *float64 `json:"ioUtil"`
	IOAwait     *float64 `json:"ioAwait"`
	TCPInUse    *float64 `json:"tcpInUse"`
	TCPTimeWait *float64 `json:"tcpTimeWait"`
}

// PointOf extracts the chart values of a snapshot.
func PointOf(s *Snapshot) Point {
	h := s.Host
	p := Point{
		T: s.UpdatedAt, CPU: h.CPU, Mem: h.Mem.Pct, RX: h.Net.RX, TX: h.Net.TX,
		Load1: h.Load[0], Load5: h.Load[1], Load15: h.Load[2],
		MemUsed: h.Mem.Used, MemCache: h.Mem.Cache, IORead: h.IORead, IOWrite: h.IOWrite,
	}
	if c := h.CPUSplit; c != nil {
		p.User, p.System, p.IOWait, p.Steal = &c.User, &c.System, &c.IOWait, &c.Steal
	}
	p.SwapUsed, p.SwapIn, p.SwapOut = h.Swap.Used, h.SwapIn, h.SwapOut
	if x := h.PSI; x != nil {
		p.PSICPU, p.PSIMem, p.PSIMemFull, p.PSIIO, p.PSIIOFull = x.CPU, x.Mem, x.MemFull, x.IO, x.IOFull
	}
	p.IOUtil, p.IOAwait = h.IOUtil, h.IOAwait
	if t := h.TCP; t != nil {
		p.TCPInUse, p.TCPTimeWait = &t.InUse, &t.TimeWait
	}
	return p
}

// Alert is a notification for the UI and Windows. Critical alerts are shown as errors.
type Alert struct {
	Title    string
	Body     string
	Critical bool
}

// ActiveAlert is a threshold alert that is currently firing.
type ActiveAlert struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Since  int64  `json:"since"`
}

type alertState struct {
	since  time.Time
	firing bool
}

type Monitor struct {
	st   *store.Store
	pool *sshpool.Pool

	OnSnapshot func(*Snapshot)
	OnRemoved  func(id string)
	OnAlert    func(Alert)
	OnEvents   func(serverID string, events []Event)

	mu       sync.Mutex
	snaps    map[string]*Snapshot
	prev     map[string]*raw
	history  map[string][]Point
	inFlight map[string]bool
	again    map[string]bool // a collection was asked for while one was running: run it once that one ends
	fails    map[string]int
	expected map[string]time.Time              // containers stopped by the user -> no alert
	alerts   map[string]map[string]*alertState // server -> alert key -> state
	maint    map[string]*hostinfo.Maintenance
	maintAt  map[string]time.Time // last attempt
	maintRun map[string]bool
	reboots  map[string]*rebootState // servers rebooted from the app, until they are up again
	certWarn *certNotes              // certificate expiries already announced (kept on disk)

	restarts   map[string]map[string]int         // server -> container id -> restart count
	restartsAt map[string]time.Time              // last time restart counts were fetched
	restartLog map[string]map[string][]time.Time // server -> container name -> recent restart times
	inspect    map[string]map[string]inspectInfo // server -> container id -> PID / network mode
	evSince    map[string]int64                  // server -> next docker events --since (server clock)

	// Which servers are monitored (see wantedLocked). The others have no SSH connection and show as "idle".
	open    map[string]bool      // their tab is open
	openSeq int64                // newest SetOpen call applied
	lease   map[string]time.Time // monitored until then: tab just closed, or used by the Clone page

	visible bool
	wake    chan struct{}
}

func New(st *store.Store, pool *sshpool.Pool) *Monitor {
	m := &Monitor{
		st: st, pool: pool, visible: true, wake: make(chan struct{}, 1),
		snaps: map[string]*Snapshot{}, prev: map[string]*raw{}, history: map[string][]Point{},
		inFlight: map[string]bool{}, again: map[string]bool{}, fails: map[string]int{}, expected: map[string]time.Time{},
		alerts: map[string]map[string]*alertState{},
		maint:  map[string]*hostinfo.Maintenance{}, maintAt: map[string]time.Time{}, maintRun: map[string]bool{}, reboots: map[string]*rebootState{}, certWarn: loadCertNotes(st.Dir()),
		restarts: map[string]map[string]int{}, restartsAt: map[string]time.Time{}, restartLog: map[string]map[string][]time.Time{},
		inspect: map[string]map[string]inspectInfo{}, evSince: map[string]int64{},
		open: map[string]bool{}, lease: map[string]time.Time{},
	}
	st.OnChange(m.onServerChange)
	return m
}

func (m *Monitor) onServerChange(id string) {
	m.mu.Lock()
	delete(m.prev, id)
	_, exists := m.st.Get(id)
	if !exists {
		delete(m.snaps, id)
		delete(m.history, id)
		delete(m.fails, id)
		delete(m.alerts, id)
		delete(m.maint, id)
		delete(m.maintAt, id)
		delete(m.restarts, id)
		delete(m.restartsAt, id)
		delete(m.restartLog, id)
		delete(m.inspect, id)
		delete(m.evSince, id)
		delete(m.open, id)
		delete(m.lease, id)
	}
	m.mu.Unlock()
	if !exists {
		m.OnRemoved(id)
		return
	}
	go m.Collect(id)
}

// wantedLocked tells whether a server is monitored: always (its own setting), while its tab is open and a few
// minutes after, and until a reboot asked from the app has ended.
func (m *Monitor) wantedLocked(srv store.Server) bool {
	return srv.AlwaysMonitor || m.open[srv.ID] || m.reboots[srv.ID] != nil || time.Now().Before(m.lease[srv.ID])
}

func (m *Monitor) wanted(id string) bool {
	srv, ok := m.st.Get(id)
	if !ok {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wantedLocked(srv)
}

// SetOpen sets the servers whose tab is open: new ones connect now, closed ones stay monitored for watchLease.
// Calls can arrive out of order: one with an older seq is ignored.
func (m *Monitor) SetOpen(seq int64, ids []string) {
	m.mu.Lock()
	if seq < m.openSeq {
		m.mu.Unlock()
		return
	}
	m.openSeq = seq
	next := map[string]bool{}
	var opened []string
	for _, id := range ids {
		next[id] = true
		if !m.open[id] {
			opened = append(opened, id)
		}
	}
	for id := range m.open {
		if !next[id] {
			m.lease[id] = time.Now().Add(watchLease)
		}
	}
	m.open = next
	m.mu.Unlock()
	for _, id := range opened {
		go m.Reconnect(id)
	}
}

// Watch monitors a server for the next few minutes without a tab (the Clone page lists its containers).
func (m *Monitor) Watch(id string) {
	was := m.wanted(id)
	m.mu.Lock()
	m.lease[id] = time.Now().Add(watchLease)
	m.mu.Unlock()
	if !was {
		m.Reconnect(id)
	}
}

// releaseUnwanted turns servers that are no longer monitored idle and closes connections nothing uses.
func (m *Monitor) releaseUnwanted() {
	var idle []*Snapshot
	for _, srv := range m.st.List() {
		m.mu.Lock()
		if last := m.snaps[srv.ID]; last != nil && last.Status != "idle" && !m.wantedLocked(srv) {
			snap := &Snapshot{ID: srv.ID, Name: srv.Name, Status: "idle", UpdatedAt: time.Now().UnixMilli()}
			m.snaps[srv.ID] = snap
			// Start afresh next time: rates, alerts and restart counts must not span the pause.
			delete(m.prev, srv.ID)
			delete(m.fails, srv.ID)
			delete(m.alerts, srv.ID)
			delete(m.restarts, srv.ID)
			delete(m.restartsAt, srv.ID)
			delete(m.restartLog, srv.ID)
			delete(m.inspect, srv.ID)
			delete(m.evSince, srv.ID)
			delete(m.lease, srv.ID)
			idle = append(idle, snap)
		}
		m.mu.Unlock()
	}
	for _, snap := range idle {
		m.OnSnapshot(snap)
	}
	m.pool.CloseIdle(idleClose, m.wanted)
}

// collectWanted collects every monitored server. Servers that are not connected yet start one after another,
// so that many logins do not hit the network (or a shared jump host) at the same moment.
func (m *Monitor) collectWanted(run func(id string), stagger func(last *Snapshot) bool) {
	var delay time.Duration
	for _, srv := range m.st.List() {
		m.mu.Lock()
		wanted, last := m.wantedLocked(srv), m.snaps[srv.ID]
		m.mu.Unlock()
		if !wanted {
			continue
		}
		id := srv.ID
		if !stagger(last) {
			go run(id)
			continue
		}
		time.AfterFunc(delay, func() { run(id) })
		delay += connectStagger
	}
}

// Run loops until ctx is cancelled. Each server is collected independently,
// so a slow or hung server never delays the others.
func (m *Monitor) Run(ctx context.Context) {
	var last time.Time
	for {
		// The wall clock jumped well past the polling interval: the computer slept. Its SSH connections
		// usually died meanwhile without being closed, so check them before collecting.
		now := time.Now()
		if !last.IsZero() && now.Round(0).Sub(last.Round(0)) > idleInterval+wakeGap {
			m.pool.CheckAll()
		}
		last = now
		m.releaseUnwanted()
		m.collectWanted(m.Collect, func(last *Snapshot) bool { return last == nil || last.Status == "idle" })
		m.mu.Lock()
		interval := idleInterval
		if m.visible {
			interval = activeInterval
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		case <-m.wake:
		}
	}
}

// SetVisible lowers the polling rate while the window is hidden to save resources.
func (m *Monitor) SetVisible(v bool) {
	m.mu.Lock()
	wasHidden := !m.visible
	m.visible = v
	m.mu.Unlock()
	if v && wasHidden {
		select {
		case m.wake <- struct{}{}:
		default:
		}
	}
}

// Expect marks a container that the user is about to stop/restart.
func (m *Monitor) Expect(serverID, container string) {
	m.mu.Lock()
	m.expected[serverID+"/"+container] = time.Now()
	m.mu.Unlock()
}

type rebootState struct {
	at      time.Time
	running []string // containers running when the reboot was requested
}

// ExpectReboot marks a server that the user is rebooting: it shows as "rebooting" instead of offline,
// raises no unreachable/stopped-container alerts, and reports once it is up again.
func (m *Monitor) ExpectReboot(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := &rebootState{at: time.Now()}
	if s := m.snaps[id]; s != nil && s.Docker != nil {
		for _, c := range s.Docker.Containers {
			if c.State == "running" {
				st.running = append(st.running, c.Name)
			}
		}
	}
	m.reboots[id] = st
}

// CancelReboot forgets a reboot that could not be started.
func (m *Monitor) CancelReboot(id string) {
	m.mu.Lock()
	delete(m.reboots, id)
	m.mu.Unlock()
}

// rebootLocked follows a reboot: the server is back once it answers with an uptime shorter than the time
// since the request. Returns whether the reboot is still in progress, and the alerts to raise.
func (m *Monitor) rebootLocked(srv store.Server, snap *Snapshot, ok bool) (bool, []Alert) {
	st := m.reboots[srv.ID]
	if st == nil {
		return false, nil
	}
	since := time.Since(st.at)
	if ok && snap.Host != nil && snap.Host.Uptime > 0 && snap.Host.Uptime < since.Seconds() {
		delete(m.reboots, srv.ID)
		m.fails[srv.ID] = 0             // no separate "back online" alert
		m.maintAt[srv.ID] = time.Time{} // re-check "reboot required" now
		body := "Back online after " + since.Round(time.Second).String()
		running := map[string]bool{}
		if snap.Docker != nil {
			for _, c := range snap.Docker.Containers {
				running[c.Name] = c.State == "running"
			}
		}
		var down []string
		for _, name := range st.running {
			if !running[name] {
				down = append(down, name)
			}
		}
		if len(down) > 0 {
			return false, []Alert{{"Server rebooted: " + srv.Name, fmt.Sprintf("%s · not running again: %s", body, strings.Join(down, ", ")), true}}
		}
		return false, []Alert{{"Server rebooted: " + srv.Name, body, false}}
	}
	if since > rebootTimeout {
		delete(m.reboots, srv.ID)
		return false, []Alert{{"Server not back after reboot: " + srv.Name, fmt.Sprintf("No answer %d minutes after the reboot", int(rebootTimeout.Minutes())), true}}
	}
	snap.Status = "rebooting"
	snap.RebootingSince = st.at.UnixMilli()
	return true, nil
}

// Reconnect connects to a server again right away (instead of waiting out the retry delay) and
// collects as soon as it can. A connection that still answers is kept.
func (m *Monitor) Reconnect(id string) {
	m.pool.Reconnect(id)
	m.collect(id, true)
}

// ReconnectAll is for when the network is back or the computer wakes up: drops the connections that
// died meanwhile, clears the retry delays and collects every monitored server.
func (m *Monitor) ReconnectAll() {
	m.pool.CheckAll()
	m.collectWanted(func(id string) { m.collect(id, true) }, func(*Snapshot) bool { return true })
}

// Collect refreshes a monitored server now (does nothing for the others: they stay disconnected).
func (m *Monitor) Collect(id string) { m.collect(id, false) }

// collect fetches one server's snapshot. When one is already running, queue runs another right after it
// (an explicit request must not be lost behind a collection that is stuck on a dead connection).
func (m *Monitor) collect(id string, queue bool) {
	srv, ok := m.st.Get(id)
	if !ok {
		return
	}
	m.mu.Lock()
	if !m.wantedLocked(srv) {
		m.mu.Unlock()
		return
	}
	if m.inFlight[id] {
		if queue {
			m.again[id] = true
		}
		m.mu.Unlock()
		return
	}
	m.inFlight[id] = true
	var connecting *Snapshot
	if s := m.snaps[id]; s == nil || s.Status == "idle" {
		connecting = &Snapshot{ID: id, Name: srv.Name, Status: "connecting", UpdatedAt: time.Now().UnixMilli()}
		m.snaps[id] = connecting
	}
	offline := m.snaps[id].Status == "offline"
	prev := m.prev[id]
	opts := scriptOpts{
		inspect:     time.Since(m.restartsAt[id]) >= restartsEvery,
		eventsSince: m.evSince[id],
		netPIDs:     map[string]int{},
	}
	backfill := m.evSince[id] == 0 // the first events fetch covers the last hour: show it, don't alert on it
	// Exact network counters need the container's PID; host-network containers would report the whole host.
	for cid, info := range m.inspect[id] {
		if info.pid > 0 && info.netMode != "host" && !strings.HasPrefix(info.netMode, "container:") {
			opts.netPIDs[cid] = info.pid
		}
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.inFlight, id)
		again := m.again[id]
		delete(m.again, id)
		m.mu.Unlock()
		if again {
			go m.collect(id, false)
		}
	}()

	if connecting != nil {
		m.OnSnapshot(connecting)
	}
	var snap *Snapshot
	var cur *raw
	var events []Event
	conn, err := m.pool.Get(id)
	if err == nil {
		if offline && conn.Waiting() {
			return // already shown as unreachable, and the next attempt is not due yet
		}
		var res sshpool.Result
		res, err = conn.Exec(context.Background(), script(sshpool.DockerBin(srv), opts), collectTimeout)
		if err == nil {
			snap, cur = parse(id, srv.Name, res.Stdout, prev)
		}
	}
	m.mu.Lock()
	if now, still := m.st.Get(id); !still || !m.wantedLocked(now) {
		m.mu.Unlock()
		return
	}
	last := m.snaps[id]
	if err != nil {
		wasOnline := last != nil && last.Status == "online"
		if wasOnline && errors.Is(err, sshpool.ErrSessionLimit) {
			m.mu.Unlock() // connected, only no session free for the metrics: try again next time
			return
		}
		delete(m.prev, id)
		m.fails[id]++
		// One failure is often a short network drop or a busy moment: try again before calling the server offline.
		if wasOnline && m.fails[id] == 1 && m.reboots[id] == nil {
			m.mu.Unlock()
			time.AfterFunc(retrySoon, func() { m.Collect(id) })
			return
		}
		snap = &Snapshot{ID: id, Name: srv.Name, Status: "offline", Error: err.Error(), UpdatedAt: time.Now().UnixMilli()}
		if last != nil {
			snap.Host, snap.Docker = last.Host, last.Docker
		}
	} else {
		m.prev[id] = cur
		var fresh map[string]int
		if cur.inspect != nil {
			fresh = map[string]int{}
			for cid, info := range cur.inspect {
				fresh[cid] = info.restarts
			}
			m.inspect[id] = cur.inspect
			if cur.eventsUntil > 0 {
				m.evSince[id] = cur.eventsUntil
			}
			events = cur.events
		}
		m.applyRestartsLocked(id, snap, fresh)
		// Host-network containers share the host's interfaces: per-container network numbers are meaningless.
		if snap.Docker != nil {
			for i := range snap.Docker.Containers {
				c := &snap.Docker.Containers[i]
				if info, ok := m.inspect[id][c.ID]; ok && info.netMode == "host" {
					c.NetRx, c.NetTx = nil, nil
				}
			}
		}
		if snap.Host.CPU != nil {
			h := append(m.history[id], PointOf(snap))
			if len(h) > historyMax {
				h = h[len(h)-historyMax:]
			}
			m.history[id] = h
		}
	}
	rebooting, alerts := m.rebootLocked(srv, snap, err == nil)
	if !rebooting && alerts == nil {
		alerts = m.detectLocked(srv, last, snap)
	}
	if err == nil {
		m.fails[id] = 0
		alerts = append(alerts, m.thresholdsLocked(srv, last, snap)...)
	}
	snap.Maintenance = m.maint[id]
	// Maintenance status changes slowly: check hourly (sooner after a failure) in the background.
	dueMaint := err == nil && !m.maintRun[id] && time.Since(m.maintAt[id]) >= maintEvery
	m.snaps[id] = snap
	m.mu.Unlock()
	if dueMaint {
		go func() { _ = m.CheckMaintenance(id) }()
	}

	if !backfill {
		for _, e := range events {
			if e.Action == "oom" {
				alerts = append(alerts, Alert{"Container out of memory: " + e.Container, srv.Name + " · the kernel killed a process inside it", true})
			}
		}
	}
	if len(events) > 0 && m.OnEvents != nil {
		m.OnEvents(id, events)
	}
	m.OnSnapshot(snap)
	for _, a := range alerts {
		m.OnAlert(a)
	}
}

// applyRestartsLocked attaches restart counts (fresh or cached) to the containers and flags restart loops.
func (m *Monitor) applyRestartsLocked(id string, snap *Snapshot, fresh map[string]int) {
	if snap.Docker == nil {
		return
	}
	now := time.Now()
	old := m.restarts[id]
	if fresh != nil {
		m.restarts[id] = fresh
		m.restartsAt[id] = now
	}
	counts := m.restarts[id]
	log := m.restartLog[id]
	if log == nil {
		log = map[string][]time.Time{}
		m.restartLog[id] = log
	}
	for i := range snap.Docker.Containers {
		c := &snap.Docker.Containers[i]
		n, ok := counts[c.ID]
		if !ok {
			continue
		}
		c.RestartCount = &n
		if fresh != nil && old != nil {
			if before, seen := old[c.ID]; seen && n > before {
				for k := 0; k < n-before && k < loopRestarts; k++ {
					log[c.Name] = append(log[c.Name], now)
				}
			}
		}
		recent := log[c.Name][:0]
		for _, t := range log[c.Name] {
			if now.Sub(t) < loopWindow {
				recent = append(recent, t)
			}
		}
		log[c.Name] = recent
		c.Looping = len(recent) >= loopRestarts
	}
}

func (m *Monitor) detectLocked(srv store.Server, last, cur *Snapshot) []Alert {
	var out []Alert
	// Only report unreachable after 2 consecutive failures to avoid false alarms on flaky networks.
	if cur.Status == "offline" && m.fails[srv.ID] == 2 {
		out = append(out, Alert{"Server unreachable: " + srv.Name, cur.Error, true})
	}
	if cur.Status == "online" && m.fails[srv.ID] >= 2 {
		out = append(out, Alert{"Server back online: " + srv.Name, "The server is responding again", false})
	}
	if last == nil || last.Docker == nil || cur.Docker == nil || cur.Status != "online" {
		return out
	}
	before := map[string]Container{}
	for _, c := range last.Docker.Containers {
		before[c.Name] = c
	}
	for _, c := range cur.Docker.Containers {
		prevC, seen := before[c.Name]
		if seen && c.Health == "unhealthy" && prevC.Health != "unhealthy" {
			out = append(out, Alert{"Container unhealthy: " + c.Name, srv.Name + " · its healthcheck is failing", true})
		}
		if seen && prevC.Health == "unhealthy" && c.Health == "healthy" {
			out = append(out, Alert{"Container healthy again: " + c.Name, srv.Name, false})
		}
		if seen && c.Looping && !prevC.Looping {
			out = append(out, Alert{"Container restarting repeatedly: " + c.Name, fmt.Sprintf("%s · %d+ restarts in the last %d minutes", srv.Name, loopRestarts, int(loopWindow.Minutes())), true})
		}
		if prevC.State != "running" || c.State == "running" {
			continue
		}
		key := srv.ID + "/" + c.Name
		if t, ok := m.expected[key]; ok && time.Since(t) < 2*time.Minute {
			continue
		}
		out = append(out, Alert{fmt.Sprintf("Container stopped: %s", c.Name), fmt.Sprintf("%s · %s", srv.Name, c.Status), true})
	}
	for k, t := range m.expected {
		if time.Since(t) > 2*time.Minute {
			delete(m.expected, k)
		}
	}
	return out
}

// thresholdsLocked evaluates the threshold alerts and records the firing ones on the snapshot.
func (m *Monitor) thresholdsLocked(srv store.Server, last, cur *Snapshot) []Alert {
	h := cur.Host
	th := m.st.Settings().Alerts
	sustain := time.Duration(th.SustainMinutes * float64(time.Minute))
	states := m.alerts[srv.ID]
	if states == nil {
		states = map[string]*alertState{}
		m.alerts[srv.ID] = states
	}
	now := time.Now()
	var out []Alert
	cur.Alerts = []ActiveAlert{}
	seen := map[string]bool{}

	check := func(key, label string, value *float64, limit float64, wait time.Duration) {
		seen[key] = true
		st := states[key]
		if st == nil {
			st = &alertState{}
			states[key] = st
		}
		if value == nil {
			return
		}
		v := *value
		switch {
		case v >= limit:
			if st.since.IsZero() {
				st.since = now
			}
			if !st.firing && now.Sub(st.since) >= wait {
				st.firing = true
				dur := ""
				if wait > 0 {
					dur = fmt.Sprintf(" for %g min", wait.Minutes())
				}
				out = append(out, Alert{fmt.Sprintf("%s: %s", label, srv.Name), fmt.Sprintf("%.0f%%%s (threshold %.0f%%)", v, dur, limit), true})
			}
		case !st.firing:
			st.since = time.Time{}
		case v < limit-hysteresis:
			st.since, st.firing = time.Time{}, false
			out = append(out, Alert{fmt.Sprintf("Resolved: %s on %s", strings.ToLower(label[:1])+label[1:], srv.Name), fmt.Sprintf("Now %.0f%%", v), false})
		}
		if st.firing {
			cur.Alerts = append(cur.Alerts, ActiveAlert{Key: key, Title: label, Detail: fmt.Sprintf("%.0f%%", v), Since: st.since.UnixMilli()})
		}
	}

	check("cpu", "High CPU", h.CPU, th.CPU, sustain)
	check("memory", "High memory", &h.Mem.Pct, th.Memory, sustain)
	if h.CPUSplit != nil {
		check("iowait", "High I/O wait", &h.CPUSplit.IOWait, th.IOWait, sustain)
	} else {
		check("iowait", "High I/O wait", nil, th.IOWait, sustain)
	}
	for _, d := range h.Disks {
		check("disk:"+d.Mount, "Disk "+d.Mount+" almost full", &d.Pct, th.Disk, 0)
		check("inode:"+d.Mount, "Inodes on "+d.Mount+" almost exhausted", d.InodePct, th.Disk, 0)
	}
	// Forget state of mounts that disappeared.
	for key := range states {
		if !seen[key] {
			delete(states, key)
		}
	}
	// The kernel killed processes for lack of memory since the previous sample.
	if last != nil && last.Host != nil && last.Status == "online" && h.OOMKills > last.Host.OOMKills {
		n := h.OOMKills - last.Host.OOMKills
		out = append(out, Alert{"Out of memory: " + srv.Name, fmt.Sprintf("The kernel killed %.0f process(es) to free memory", n), true})
	}
	return out
}

// CheckMaintenance refreshes the reboot / pending updates status of a server now.
func (m *Monitor) CheckMaintenance(id string) error {
	m.mu.Lock()
	if m.maintRun[id] {
		m.mu.Unlock()
		return nil
	}
	m.maintRun[id] = true
	m.maintAt[id] = time.Now()
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.maintRun, id)
		m.mu.Unlock()
	}()
	conn, err := m.pool.Get(id)
	var info *hostinfo.Maintenance
	if err == nil {
		info, err = hostinfo.CheckMaintenance(context.Background(), conn)
	}
	m.mu.Lock()
	if err != nil {
		// Retry sooner than the normal hourly cycle.
		m.maintAt[id] = time.Now().Add(maintRetry - maintEvery)
	}
	srv, known := m.st.Get(id)
	var alerts []Alert
	if err == nil && known {
		m.maint[id] = info
		alerts = m.certAlertsLocked(srv, info)
	}
	m.mu.Unlock()
	for _, a := range alerts {
		m.OnAlert(a)
	}
	if err == nil {
		go m.Collect(id) // publish the new status right away
	}
	return err
}

type InitData struct {
	Snapshots []*Snapshot        `json:"snapshots"`
	History   map[string][]Point `json:"history"`
}

func (m *Monitor) All() InitData {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := InitData{Snapshots: []*Snapshot{}, History: map[string][]Point{}}
	for _, s := range m.st.List() {
		snap := m.snaps[s.ID]
		if snap == nil {
			snap = &Snapshot{ID: s.ID, Name: s.Name, Status: "idle"}
			if m.wantedLocked(s) {
				snap.Status = "connecting"
			}
		}
		out.Snapshots = append(out.Snapshots, snap)
		out.History[s.ID] = append([]Point(nil), m.history[s.ID]...)
	}
	return out
}
