//go:build (darwin && !ios) || (linux && !android)

package adapters

// Test-only control channel for fixture processes.
//
// A fixture connects to the test right after it starts and keeps the
// connection open until it exits. The test stops a fixture by sending it a
// cooperative "stop" message and observes the exit as the end of that
// connection. No test cleanup signals a numeric pid or process group: a
// number can name a different process after pid reuse, while a held
// connection or a held process handle names exactly the process it belongs
// to.
//
// Neither is an identity on its own. The test combines the launch record
// (direct-child handle or pidfile) with the pid announced in the hello
// line, and an exit counts as confirmed only when the fixture's end of the
// connection closed, or when the Wait of a process handle the test holds
// returned. A connection the test closed itself confirms nothing.
//
// If the test process dies, every fixture sees EOF and exits by itself.

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// staleHubDirAge is how long a hub directory must have been untouched before
// a later hub removes it. A test binary that exits without running its
// cleanups cannot remove the directory of its own socket.
var staleHubDirAge = 6 * time.Hour

// writeWithin writes one line within the given deadline. A peer that does
// not read must never block the hub: a full socket buffer ends in a timeout.
func writeWithin(conn net.Conn, text string, deadline time.Time) error {
	_ = conn.SetWriteDeadline(deadline)
	_, err := fmt.Fprintln(conn, text)
	if err == nil {
		_ = conn.SetWriteDeadline(time.Time{})
	}
	return err
}

// fixtureLink is one connected fixture.
type fixtureLink struct {
	role string
	pid  int
	pgid int
	conn net.Conn
	eof  chan struct{} // closed when the fixture's end of the connection closed
	lost chan struct{} // closed when the test side closed or lost the connection
	pong chan struct{} // one token per pong received

	lostOnce sync.Once
	lostWhy  string      // the error that made this side give up the connection
	reset    atomic.Bool // the fixture's end closed with data still unread (Linux)
}

// errClosedByHub is recorded on every link when the hub closes its side.
var errClosedByHub = errors.New("closed by the test")

// exited reports the only observation that confirms the exit of a fixture
// that is not a direct child: its end of the connection closed.
func (l *fixtureLink) exited() bool {
	select {
	case <-l.eof:
		return true
	default:
		return false
	}
}

// connectionLost reports that the test side closed the connection or the
// connection failed; that says nothing about the fixture.
func (l *fixtureLink) connectionLost() bool {
	select {
	case <-l.lost:
		return true
	default:
		return false
	}
}

// LostReason returns why this side gave up the connection. It is
// meaningful only after connectionLost reports true.
func (l *fixtureLink) LostReason() string {
	return l.lostWhy
}

// markLost records that this side gave up the connection (the test closed
// it, or it failed). That says nothing about the fixture.
func (l *fixtureLink) markLost(err error) {
	l.lostOnce.Do(func() {
		if err != nil {
			l.lostWhy = err.Error()
		}
		close(l.lost)
	})
}

// closedWithUnread records that the fixture's end closed while data was
// still unread on its side.
func (l *fixtureLink) closedWithUnread() {
	l.reset.Store(true)
}

// closedUnread reports whether the last observed close of the fixture's
// end happened with unread data pending.
func (l *fixtureLink) closedUnread() bool {
	return l.reset.Load()
}

// waitExit waits, within budget, for the observed exit of the fixture.
func (l *fixtureLink) waitExit(budget time.Duration) bool {
	select {
	case <-l.eof:
		return true
	case <-l.lost:
		return false
	case <-time.After(budget):
		return false
	}
}

func (l *fixtureLink) drainPongs() {
	for {
		select {
		case <-l.pong:
			continue
		default:
			return
		}
	}
}

// ping reports whether the fixture answers within the budget. A stopped
// (SIGSTOP) process keeps its connection and its locks but does not answer,
// so this is liveness evidence independent of any pidfile lock.
func (l *fixtureLink) ping(budget time.Duration) bool {
	if l.exited() || l.connectionLost() {
		return false
	}
	if writeWithin(l.conn, "ping", time.Now().Add(budget)) != nil {
		return false
	}
	select {
	case <-l.pong:
		return true
	case <-l.eof:
		return false
	case <-l.lost:
		return false
	case <-time.After(budget):
		return false
	}
}

// silentWithin reports whether the fixture stopped answering for a whole
// quiet period before the budget elapsed. A signal that stops a process
// takes effect asynchronously, so "stopped" is an observation made here,
// never assumed from the return of the signal call. A fixture that keeps
// answering, or that exited, gives false.
func (l *fixtureLink) silentWithin(quiet, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	lastAnswer := time.Now()
	for time.Now().Before(deadline) {
		if l.exited() || l.connectionLost() {
			return false
		}
		l.drainPongs()
		if !l.ping(quiet) {
			return time.Since(lastAnswer) >= quiet && !l.exited() && !l.connectionLost()
		}
		lastAnswer = time.Now()
	}
	return false
}

// fixtureLaunch is the test's own record of a fixture it asked for.
type fixtureLaunch struct {
	role    string
	handle  *exec.Cmd // set when the test started the fixture itself
	pidfile string    // set when the product started the fixture

	// waitStarted and waitReturned describe the Wait the hub itself runs on
	// the handle; the hub mutex guards them.
	waitStarted  bool
	waitReturned bool
}

// fixtureHub is the test side of the control channel.
type fixtureHub struct {
	t        testing.TB
	path     string
	token    string
	ln       net.Listener
	mu       sync.Mutex
	links    map[string]*fixtureLink
	all      []*fixtureLink
	pending  map[net.Conn]struct{} // accepted, hello not read yet
	launches []fixtureLaunch
	rejected []string
	closed   bool
}

// sweepStaleHubDirs removes hub directories that an earlier test binary left
// behind when it exited without running its cleanups. Only directories with
// the hub prefix, owned by the current user, older than staleHubDirAge and
// holding nothing but the hub socket are removed; anything else is left
// alone, and a directory of a running test is always younger than that.
func sweepStaleHubDirs(now time.Time) int {
	parent := os.TempDir()
	entries, err := os.ReadDir(parent)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "srctl-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.IsDir() || now.Sub(info.ModTime()) < staleHubDirAge {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
			continue
		}
		dir := filepath.Join(parent, entry.Name())
		children, err := os.ReadDir(dir)
		if err != nil || len(children) != 1 || children[0].Name() != "c" {
			continue
		}
		if os.Remove(filepath.Join(dir, "c")) == nil && os.Remove(dir) == nil {
			removed++
		}
	}
	return removed
}

// startFixtureHub listens on a short-lived unix socket. The socket path must
// stay short (macOS limits it to 104 bytes), so it is not placed under the
// test's TempDir. The cleanup installed here is the safety net for every
// test that uses the hub: see finish.
func startFixtureHub(t testing.TB) *fixtureHub {
	t.Helper()
	sweepStaleHubDirs(time.Now())
	dir, err := os.MkdirTemp("", "srctl-")
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	h := &fixtureHub{t: t, path: dir + "/c", token: hex.EncodeToString(raw), links: map[string]*fixtureLink{}, pending: map[net.Conn]struct{}{}}
	h.ln, err = net.Listen("unix", h.path)
	if err != nil {
		t.Fatal(err)
	}
	go h.accept()
	t.Cleanup(h.finish)
	return h
}

func (h *fixtureHub) accept() {
	for {
		conn, err := h.ln.Accept()
		if err != nil {
			return
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			conn.Close()
			return
		}
		h.pending[conn] = struct{}{}
		h.mu.Unlock()
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		go h.serve(conn)
	}
}

// serve reads one connection. A connection registers only after a complete
// hello with the hub token, and only while the hub is open: a hello that
// completes after close is never registered.
func (h *fixtureHub) serve(conn net.Conn) {
	defer func() {
		h.mu.Lock()
		delete(h.pending, conn)
		h.mu.Unlock()
		conn.Close()
	}()
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	fields := strings.Fields(line)
	if len(fields) != 5 || fields[0] != "hello" || fields[1] != h.token {
		h.mu.Lock()
		h.rejected = append(h.rejected, strings.TrimSpace(line))
		h.mu.Unlock()
		return // closing the connection makes the fixture exit; it is never registered
	}
	pid, errPid := strconv.Atoi(fields[3])
	pgid, errPgid := strconv.Atoi(fields[4])
	if errPid != nil || errPgid != nil || pid <= 1 || pgid <= 1 {
		return
	}
	link := &fixtureLink{role: fields[2], pid: pid, pgid: pgid, conn: conn, eof: make(chan struct{}), lost: make(chan struct{}), pong: make(chan struct{}, 4)}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.links[link.role] = link
	h.all = append(h.all, link)
	h.mu.Unlock()
	_ = conn.SetReadDeadline(time.Time{})
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			// Only the fixture's own end of the connection closing
			// confirms its exit. A connection this test closed, or
			// lost, leaves the exit unconfirmed.
			switch {
			case errors.Is(err, io.EOF):
				close(link.eof)
			case errors.Is(err, syscall.ECONNRESET):
				// Linux reports the close of a Unix socket that still
				// holds unread data as a reset on this side. It is the
				// fixture's own end that closed (macOS reports the same
				// close as EOF), so it confirms the exit all the same.
				link.closedWithUnread()
				close(link.eof)
			default:
				link.markLost(err)
			}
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

// launchFor returns the launch record of a role. The hub mutex must be held.
func (h *fixtureHub) launchFor(role string) *fixtureLaunch {
	for i := range h.launches {
		if h.launches[i].role == role {
			return &h.launches[i]
		}
	}
	return nil
}

// trackedLocked reports whether a link is backed by a launch record of the
// same role and, for a direct child, by the pid of the test's own process
// handle. Only a tracked link is ever sent a message. The hub mutex must be
// held.
func (h *fixtureHub) trackedLocked(link *fixtureLink) bool {
	launch := h.launchFor(link.role)
	if launch == nil {
		return false
	}
	if launch.handle != nil && (launch.handle.Process == nil || link.pid != launch.handle.Process.Pid) {
		return false
	}
	return true
}

// handleWaitedLocked reports whether the Wait the hub runs on the handle of
// a direct child has returned. The hub mutex must be held.
func (h *fixtureHub) handleWaitedLocked(link *fixtureLink) bool {
	launch := h.launchFor(link.role)
	return launch != nil && launch.waitReturned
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
		tracked := link != nil && h.trackedLocked(link)
		h.mu.Unlock()
		if tracked {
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

// stopAll asks every tracked, live fixture to exit and waits, within the
// budget, for each observed exit. A peer that does not read cannot block
// it: the writes share the budget with the waits. It returns the residue:
// fixtures that did not confirm their exit, and launched fixtures that never
// connected while their pidfile lock is still held (those cannot be stopped
// safely, so nothing is signalled).
func (h *fixtureHub) stopAll(budget time.Duration) []string {
	h.mu.Lock()
	links := append([]*fixtureLink(nil), h.all...)
	tracked := make([]bool, len(links))
	for i, link := range links {
		tracked[i] = h.trackedLocked(link)
	}
	h.mu.Unlock()
	deadline := time.Now().Add(budget)
	for i, link := range links {
		if tracked[i] && !link.exited() && !link.connectionLost() {
			_ = writeWithin(link.conn, "stop", deadline)
		}
	}
	for _, link := range links {
		if remaining := time.Until(deadline); remaining > 0 {
			link.waitExit(remaining)
		}
	}
	return h.residue()
}

// waitSettled waits, within the budget, until every link either confirmed
// its exit or belongs to a handle whose Wait returned. It only gives the
// hub goroutines time to observe an end that already happened.
func (h *fixtureHub) waitSettled(budget time.Duration) {
	deadline := time.Now().Add(budget)
	for {
		h.mu.Lock()
		open := 0
		for _, link := range h.all {
			if !link.exited() && !h.handleWaitedLocked(link) {
				open++
			}
		}
		h.mu.Unlock()
		if open == 0 || time.Now().After(deadline) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// residue lists what is not confirmed ended: fixtures whose connection is
// still open or was closed by the test without a confirmed exit, and
// launched fixtures that never connected.
func (h *fixtureHub) residue() []string {
	h.mu.Lock()
	links := append([]*fixtureLink(nil), h.all...)
	launches := make([]fixtureLaunch, len(h.launches))
	copy(launches, h.launches)
	confirmed := make([]bool, len(links))
	for i, link := range links {
		confirmed[i] = link.exited() || h.handleWaitedLocked(link)
	}
	h.mu.Unlock()
	var out []string
	for i, link := range links {
		if confirmed[i] {
			continue
		}
		if link.connectionLost() {
			out = append(out, fmt.Sprintf("%s pid %d pgid %d: its control connection was closed or failed on the test side (%s); the fixture's exit is unconfirmed", link.role, link.pid, link.pgid, link.lostWhy))
		} else {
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
		if launch.handle != nil && launch.handle.Process != nil && !launch.waitStarted && launch.handle.ProcessState == nil {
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

// cleanup ends every fixture this hub knows about and reports what did not
// confirm a cooperative exit. It never signals a process id or a process
// group: the supervisor is ended through the control pipe this test holds
// and, as a last resort, through its own process handle; every other
// fixture is asked to exit over its control connection, and a direct child
// of this test that does not is ended through its own process handle. What
// could not be ended is reported, so a leftover fixture fails the test
// instead of being hidden.
func (h *fixtureHub) cleanup(t testing.TB, supervisor *rawSup, release string) {
	t.Helper()
	if release != "" {
		_ = os.WriteFile(release, []byte("1"), 0o600)
	}
	if supervisor != nil {
		supervisor.teardown()
	}
	residue := h.stopAll(5 * time.Second)
	residue = append(residue, h.endOwnHandles(5*time.Second)...)
	h.waitSettled(time.Second)
	residue = append(residue, h.residue()...)
	if len(residue) != 0 {
		t.Errorf("cleanup: fixtures did not confirm a cooperative exit (a direct child was then ended through its own process handle; nothing was signalled by number):\n%s", strings.Join(residue, "\n"))
	}
}

// endOwnHandles terminates the direct children of this test through the
// handles this test holds. A handle is the proof of ownership: it refers to
// the process this test started, whatever its process id is now, and no
// process id is ever resolved again from a file or an announcement.
func (h *fixtureHub) endOwnHandles(budget time.Duration) []string {
	type ending struct {
		// index identifies the launch record inside h.launches, which a
		// later launch may reallocate.
		index int
		pid   int
		done  chan struct{}
	}
	h.mu.Lock()
	var started []ending
	for i := range h.launches {
		launch := &h.launches[i]
		handle := launch.handle
		if handle == nil || handle.Process == nil || launch.waitStarted || handle.ProcessState != nil {
			continue
		}
		_ = handle.Process.Kill()
		launch.waitStarted = true
		item := ending{index: i, pid: handle.Process.Pid, done: make(chan struct{})}
		started = append(started, item)
		go func(handle *exec.Cmd, item ending) {
			_ = handle.Wait()
			h.mu.Lock()
			h.launches[item.index].waitReturned = true
			h.mu.Unlock()
			close(item.done)
		}(handle, item)
	}
	h.mu.Unlock()
	var out []string
	for _, item := range started {
		select {
		case <-item.done:
		case <-time.After(budget):
			h.mu.Lock()
			role := h.launches[item.index].role
			h.mu.Unlock()
			out = append(out, fmt.Sprintf("%s pid %d: its own process handle did not return from Wait within the bound", role, item.pid))
		}
	}
	return out
}

// awaitOwnHandle runs the one Wait on the handle of a direct child and
// records that it returned. It is started by waitOwn or endOwnHandles, never
// twice for the same launch record.
func (h *fixtureHub) awaitOwnHandle(index int, handle *exec.Cmd) {
	_ = handle.Wait()
	h.mu.Lock()
	h.launches[index].waitReturned = true
	h.mu.Unlock()
}

// waitOwn returns the exit code of a direct child this test started, once
// the Wait on its own handle has returned. Exactly one Wait runs per handle:
// this one or the one endOwnHandles starts. A child that has not returned
// within budget is ended through that same handle, never by its number.
func (h *fixtureHub) waitOwn(role string, budget time.Duration) (int, bool) {
	deadline := time.Now().Add(budget)
	h.mu.Lock()
	index := -1
	for i := range h.launches {
		if h.launches[i].role == role {
			index = i
		}
	}
	if index < 0 {
		h.mu.Unlock()
		return -1, false
	}
	handle := h.launches[index].handle
	if handle == nil || handle.Process == nil {
		h.mu.Unlock()
		return -1, false
	}
	owner := !h.launches[index].waitStarted
	if owner {
		if state := handle.ProcessState; state != nil {
			h.mu.Unlock()
			return state.ExitCode(), true
		}
		h.launches[index].waitStarted = true
		go h.awaitOwnHandle(index, handle)
	}
	h.mu.Unlock()
	returned := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return index < len(h.launches) && h.launches[index].waitReturned
	}
	for !returned() {
		if !time.Now().After(deadline) {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if !owner {
			return -1, false
		}
		_ = handle.Process.Kill()
		deadline = time.Now().Add(5 * time.Second)
		for !returned() {
			if time.Now().After(deadline) {
				return -1, false
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if handle.ProcessState == nil {
		return -1, false
	}
	return handle.ProcessState.ExitCode(), true
}

// close ends the listener and every connection, including a connection
// whose hello has not been read yet. No connection registers after close.
func (h *fixtureHub) close() {
	h.ln.Close()
	h.mu.Lock()
	h.closed = true
	links := append([]*fixtureLink(nil), h.all...)
	pending := make([]net.Conn, 0, len(h.pending))
	for conn := range h.pending {
		pending = append(pending, conn)
	}
	h.mu.Unlock()
	for _, conn := range pending {
		conn.Close()
	}
	for _, link := range links {
		// The test side closes here. A link that has not confirmed its
		// exit yet can never confirm it afterwards, so it is recorded as
		// lost at once rather than when the reader goroutine gets to its
		// error.
		if !link.exited() {
			link.markLost(errClosedByHub)
		}
		link.conn.Close()
	}
}

// finish is the safety net every hub installs, whatever the test registered
// on its own. A fixture still alive when the test ends is reported; a direct
// child is then ended through its own process handle, and nothing is ever
// signalled by number.
func (h *fixtureHub) finish() {
	h.t.Helper()
	h.waitSettled(500 * time.Millisecond)
	stillAlive := h.residue()
	notEnded := h.endOwnHandles(5 * time.Second)
	h.close()
	_ = os.Remove(h.path)
	_ = os.Remove(filepath.Dir(h.path))
	residue := append(stillAlive, notEnded...)
	if len(residue) != 0 {
		h.t.Errorf("fixture hub: fixtures were alive when the test ended. Direct children were ended through their own process handles; nothing was signalled by number:\n%s", strings.Join(residue, "\n"))
	}
}

// fixtureControlConn keeps the fixture's connection open for the process
// lifetime. fixtureChild is the child the fixture started itself.
var (
	fixtureControlConn net.Conn
	fixtureChild       atomic.Pointer[fixtureOwnedChild]
)

// fixtureOwnedChild is the child a fixture started, with the single goroutine
// that waits for it. exec.Cmd.Wait must run once per command, and two
// goroutines of a fixture both need that wait: the main goroutine, which
// waits for the child in the moved-worker mode, and the control reader,
// which ends the fixture when the test asks for it.
type fixtureOwnedChild struct {
	cmd      *exec.Cmd
	done     chan struct{} // closed when the child's Wait returned
	stopping atomic.Bool   // set by the control reader before it ends the fixture
}

// fixtureOwnChild starts the one Wait for a child the fixture just started.
// Only a fixture on a control channel needs it: a fixture without a channel
// has no second goroutine and keeps its original behaviour.
func fixtureOwnChild(child *exec.Cmd) {
	if fixtureControlConn == nil {
		return
	}
	owned := &fixtureOwnedChild{cmd: child, done: make(chan struct{})}
	go func() {
		_ = child.Wait()
		close(owned.done)
	}()
	fixtureChild.Store(owned)
}

// fixtureAwaitChild blocks until the fixture's child has exited and been
// waited for. When a stop is being processed, the control reader is the one
// that exits the fixture, so the main goroutine leaves the exit to it.
func fixtureAwaitChild() {
	owned := fixtureChild.Load()
	if owned == nil {
		return
	}
	<-owned.done
	for owned.stopping.Load() {
		time.Sleep(time.Millisecond)
	}
}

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
				_ = writeWithin(conn, "pong", time.Now().Add(2*time.Second))
			}
		}
	}()
}

// fixtureStopSelf ends the fixture's own child through the process handle the
// fixture holds (never by number), then exits.
func fixtureStopSelf(reason string) {
	if owned := fixtureChild.Load(); owned != nil {
		owned.stopping.Store(true)
		if owned.cmd.Process != nil {
			_ = owned.cmd.Process.Kill()
		}
		select {
		case <-owned.done:
		case <-time.After(5 * time.Second):
			fmt.Fprintf(os.Stderr, "stateripple fixture: own child did not exit after %s\n", reason)
		}
	}
	fmt.Fprintf(os.Stderr, "stateripple fixture: exit on control channel (%s)\n", reason)
	os.Exit(70)
}
