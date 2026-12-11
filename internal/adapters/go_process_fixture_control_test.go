//go:build (darwin && !ios) || (linux && !android)

package adapters

// Test-only control channel for fixture processes.
//
// A fixture connects to the test right after it starts and keeps the
// connection open until it exits. The test stops a fixture by sending it a
// cooperative "stop" message and observes the exit as EOF on that connection.
// No test cleanup signals a numeric pid or process group: a number can name a
// different process after pid reuse, while a held connection names exactly the
// process that opened it. A connection alone is not treated as identity: the
// test combines the launch record (direct-child handle or pidfile), the pid
// announced in the hello line, and the observed exit.
//
// If the test process dies, every fixture sees EOF and exits by itself.

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fixtureLink is one connected fixture.
type fixtureLink struct {
	role string
	pid  int
	pgid int
	conn net.Conn
	eof  chan struct{} // closed when the fixture's connection ended
	pong chan struct{} // one token per pong received
}

func (l *fixtureLink) exited() bool {
	select {
	case <-l.eof:
		return true
	default:
		return false
	}
}

// waitExit waits, within budget, for the observed exit of the fixture.
func (l *fixtureLink) waitExit(budget time.Duration) bool {
	select {
	case <-l.eof:
		return true
	case <-time.After(budget):
		return false
	}
}

// ping reports whether the fixture answers within the budget. A stopped
// (SIGSTOP) process keeps its connection and its locks but does not answer,
// so this is liveness evidence independent of any pidfile lock.
func (l *fixtureLink) ping(budget time.Duration) bool {
	select {
	case <-l.eof:
		return false
	default:
	}
	if _, err := fmt.Fprintln(l.conn, "ping"); err != nil {
		return false
	}
	select {
	case <-l.pong:
		return true
	case <-l.eof:
		return false
	case <-time.After(budget):
		return false
	}
}

// fixtureLaunch is the test's own record of a fixture it asked for.
type fixtureLaunch struct {
	role    string
	handle  *exec.Cmd // set when the test started the fixture itself
	pidfile string    // set when the product started the fixture
}

// fixtureHub is the test side of the control channel.
type fixtureHub struct {
	t        *testing.T
	path     string
	token    string
	ln       net.Listener
	mu       sync.Mutex
	links    map[string]*fixtureLink
	all      []*fixtureLink
	launches []fixtureLaunch
	rejected []string
}

// startFixtureHub listens on a short-lived unix socket. The socket path must
// stay short (macOS limits it to 104 bytes), so it is not placed under the
// test's TempDir.
func startFixtureHub(t *testing.T) *fixtureHub {
	t.Helper()
	dir, err := os.MkdirTemp("", "srctl-")
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	h := &fixtureHub{t: t, path: dir + "/c", token: hex.EncodeToString(raw), links: map[string]*fixtureLink{}}
	h.ln, err = net.Listen("unix", h.path)
	if err != nil {
		t.Fatal(err)
	}
	go h.accept()
	t.Cleanup(func() {
		h.close()
		os.Remove(h.path)
		os.Remove(dir)
	})
	return h
}

func (h *fixtureHub) accept() {
	for {
		conn, err := h.ln.Accept()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		go h.serve(conn)
	}
}

func (h *fixtureHub) serve(conn net.Conn) {
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		conn.Close()
		return
	}
	fields := strings.Fields(line)
	if len(fields) != 5 || fields[0] != "hello" || fields[1] != h.token {
		h.mu.Lock()
		h.rejected = append(h.rejected, strings.TrimSpace(line))
		h.mu.Unlock()
		conn.Close() // EOF makes the fixture exit; it is never registered
		return
	}
	pid, errPid := strconv.Atoi(fields[3])
	pgid, errPgid := strconv.Atoi(fields[4])
	if errPid != nil || errPgid != nil || pid <= 1 || pgid <= 1 {
		conn.Close()
		return
	}
	link := &fixtureLink{role: fields[2], pid: pid, pgid: pgid, conn: conn, eof: make(chan struct{}), pong: make(chan struct{}, 4)}
	h.mu.Lock()
	h.links[link.role] = link
	h.all = append(h.all, link)
	h.mu.Unlock()
	_ = conn.SetReadDeadline(time.Time{})
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			close(link.eof)
			return
		}
		switch strings.TrimSpace(line) {
		case "pong":
			select {
			case link.pong <- struct{}{}:
			default:
			}
		}
	}
}

// env returns the environment that makes a fixture join the channel with the
// given role.
func (h *fixtureHub) env(role string) []string {
	return []string{"STATERIPPLE_FIXTURE_CONTROL=" + h.path, "STATERIPPLE_FIXTURE_ROLE=" + role, "STATERIPPLE_FIXTURE_TOKEN=" + h.token}
}

// launch records what the test asked for, before the fixture can report in.
func (h *fixtureHub) launch(record fixtureLaunch) {
	h.mu.Lock()
	h.launches = append(h.launches, record)
	h.mu.Unlock()
}

func (h *fixtureHub) launchFor(role string) *fixtureLaunch {
	for i := range h.launches {
		if h.launches[i].role == role {
			return &h.launches[i]
		}
	}
	return nil
}

// link waits, within budget, for the fixture's connection and checks it
// against the launch record. A fixture the test started itself must announce
// the pid of the test's own process handle; a fixture without a launch record
// is never accepted.
func (h *fixtureHub) link(role string, budget time.Duration) (*fixtureLink, bool) {
	deadline := time.Now().Add(budget)
	for {
		h.mu.Lock()
		link := h.links[role]
		launch := h.launchFor(role)
		h.mu.Unlock()
		if link != nil && launch != nil {
			if launch.handle != nil && (launch.handle.Process == nil || link.pid != launch.handle.Process.Pid) {
				return nil, false
			}
			return link, true
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// pidfileMatches compares the announced pid with a lock-held pidfile.
func (h *fixtureHub) pidfileMatches(link *fixtureLink, pidfile string) bool {
	pid, _, err := readPidfile(pidfile)
	return err == nil && pid == link.pid
}

// stopAll asks every live fixture to exit and waits, within the budget, for
// each observed exit. It returns the residue: fixtures that did not exit, and
// launched fixtures that never connected while their pidfile lock is still
// held (those cannot be stopped safely, so nothing is signalled).
func (h *fixtureHub) stopAll(budget time.Duration) []string {
	h.mu.Lock()
	links := append([]*fixtureLink(nil), h.all...)
	h.mu.Unlock()
	for _, link := range links {
		if !link.exited() {
			fmt.Fprintln(link.conn, "stop")
		}
	}
	deadline := time.Now().Add(budget)
	for _, link := range links {
		if remaining := time.Until(deadline); remaining > 0 {
			link.waitExit(remaining)
		}
	}
	return h.residue()
}

func (h *fixtureHub) residue() []string {
	h.mu.Lock()
	links := append([]*fixtureLink(nil), h.all...)
	launches := append([]fixtureLaunch(nil), h.launches...)
	h.mu.Unlock()
	var out []string
	for _, link := range links {
		if !link.exited() {
			out = append(out, fmt.Sprintf("%s pid %d pgid %d: control connection still open (did not confirm its exit)", link.role, link.pid, link.pgid))
		}
	}
	for _, launch := range launches {
		connected := false
		for _, link := range links {
			connected = connected || link.role == launch.role
		}
		if connected {
			continue
		}
		if alive, known := fixtureAlive(launch.pidfile); known && alive {
			out = append(out, fmt.Sprintf("%s: no control channel and its pidfile lock is held; cannot stop it safely (no signal sent)", launch.role))
		}
		if launch.handle != nil && launch.handle.Process != nil && launch.handle.ProcessState == nil {
			out = append(out, fmt.Sprintf("%s pid %d: never connected to the control channel; its exit is unconfirmed (no signal sent)", launch.role, launch.handle.Process.Pid))
		}
	}
	return out
}

// track records an indirect fixture, started by the product rather than by
// this test, that is expected to connect under the given role and to write
// the given pidfile.
func (h *fixtureHub) track(role, pidfile string) {
	h.launch(fixtureLaunch{role: role, pidfile: pidfile})
}

// cleanup ends every fixture this hub knows about and reports what could not
// be ended. It never sends a signal to a process id or a process group: the
// supervisor is ended through the control pipe this test holds and, as a last
// resort, through its own process handle; every other fixture is asked to
// exit over its control connection. Anything whose exit stays unconfirmed is
// reported, so a leftover fixture fails the test instead of being hidden.
func (h *fixtureHub) cleanup(t testing.TB, supervisor *rawSup, release string) {
	t.Helper()
	if release != "" {
		_ = os.WriteFile(release, []byte("1"), 0o600)
	}
	if supervisor != nil {
		supervisor.teardown()
	}
	// stopAll already returns the residue at that point; the residue is
	// computed once more below, after the own handles, so its result here is
	// not collected twice.
	_ = h.stopAll(5 * time.Second)
	residue := h.endOwnHandles(5 * time.Second)
	residue = append(residue, h.residue()...)
	if len(residue) != 0 {
		t.Errorf("cleanup: fixtures could not be ended safely; no signal was sent:\n%s", strings.Join(residue, "\n"))
	}
}

// endOwnHandles terminates the direct children of this test through the
// handles this test holds. A handle is the proof of ownership: it refers to
// the process this test started, whatever its process id is now, and no
// process id is ever resolved again from a file or a announcement.
func (h *fixtureHub) endOwnHandles(budget time.Duration) []string {
	h.mu.Lock()
	launches := append([]fixtureLaunch(nil), h.launches...)
	h.mu.Unlock()
	var out []string
	for _, launch := range launches {
		handle := launch.handle
		if handle == nil || handle.Process == nil || handle.ProcessState != nil {
			continue
		}
		_ = handle.Process.Kill()
		done := make(chan struct{})
		go func() {
			_ = handle.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(budget):
			out = append(out, fmt.Sprintf("%s pid %d: its own process handle did not return from Wait within the bound", launch.role, handle.Process.Pid))
		}
	}
	return out
}

// close ends the listener and every connection.
func (h *fixtureHub) close() {
	h.ln.Close()
	h.mu.Lock()
	links := append([]*fixtureLink(nil), h.all...)
	h.mu.Unlock()
	for _, link := range links {
		link.conn.Close()
	}
}

// fixtureControlConn keeps the fixture's connection open for the process
// lifetime; fixtureChild is the child the fixture started itself.
var (
	fixtureControlConn net.Conn
	// fixtureChild is written by the fixture's main goroutine after it
	// starts its child and read by the control reader goroutine, so it is
	// accessed atomically.
	fixtureChild atomic.Pointer[exec.Cmd]
)

// fixtureServeControl runs in every fixture started with a control channel.
// Without a reachable channel the fixture exits: it never falls back to
// running unobserved.
func fixtureServeControl() {
	path := os.Getenv("STATERIPPLE_FIXTURE_CONTROL")
	if path == "" {
		return
	}
	role := os.Getenv("STATERIPPLE_FIXTURE_ROLE")
	conn, err := net.Dial("unix", path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stateripple fixture %s: control channel unreachable: %v\n", role, err)
		os.Exit(71)
	}
	fixtureControlConn = conn
	// Go sockets are created close-on-exec; this is an explicit redundant
	// guard so that a fixture's own children never inherit the connection.
	if file, err := conn.(*net.UnixConn).File(); err == nil {
		syscall.CloseOnExec(int(file.Fd()))
		file.Close()
	}
	pgid, err := syscall.Getpgid(os.Getpid())
	if err != nil {
		os.Exit(71)
	}
	fmt.Fprintf(conn, "hello %s %s %d %d\n", os.Getenv("STATERIPPLE_FIXTURE_TOKEN"), role, os.Getpid(), pgid)
	go func() {
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				fixtureStopSelf("control channel closed")
			}
			switch strings.TrimSpace(line) {
			case "stop":
				fixtureStopSelf("stop")
			case "ping":
				fmt.Fprintln(conn, "pong")
			}
		}
	}()
}

// fixtureStopSelf ends the fixture's own child through the process handle the
// fixture holds (never by number), then exits.
func fixtureStopSelf(reason string) {
	if child := fixtureChild.Load(); child != nil && child.Process != nil {
		_ = child.Process.Kill()
		done := make(chan error, 1)
		go func() { done <- child.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			fmt.Fprintf(os.Stderr, "stateripple fixture: own child did not exit after %s\n", reason)
		}
	}
	fmt.Fprintf(os.Stderr, "stateripple fixture: exit on control channel (%s)\n", reason)
	os.Exit(70)
}
