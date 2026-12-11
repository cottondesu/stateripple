//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ownFixture starts a fixture that this test holds as a direct child and
// records the launch with the hub. Its identity is the launch record plus
// the verified hello on the control channel, never a pid read from a file.
func ownFixture(t *testing.T, h *fixtureHub, mode, ready string) *exec.Cmd {
	t.Helper()
	cmd := processFixture(t, context.Background(), mode, ready)
	cmd.Env = append(cmd.Env, "STATERIPPLE_PROCESS_LIFETIME=60")
	cmd.Env = append(cmd.Env, h.env("worker")...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h.launch(fixtureLaunch{role: "worker", handle: cmd, pidfile: ready})
	return cmd
}

// TestFixtureControlReadyTimeoutStillEndsFixtures is the readiness-timeout
// path: the worker is started and connected, but its pidfile does not appear
// because a gate holds its readiness. The gate, not a sleeping time, decides
// when the worker becomes ready, so the case does not depend on machine
// load. The cleanup every test relies on must still end the worker and its
// child, and nothing may be reported as ended that did not confirm its exit.
func TestFixtureControlReadyTimeoutStillEndsFixtures(t *testing.T) {
	for _, mode := range []string{"tree-ready", "tree-ready-moved"} {
		t.Run(mode, func(t *testing.T) {
			h := startFixtureHub(t)
			dir := t.TempDir()
			ready := filepath.Join(dir, "worker")
			gate := filepath.Join(dir, "gate")
			h.track("worker", ready)
			h.track("child", ready+".child")
			var supervisor *rawSup
			// Registered before anything is started or awaited: whatever
			// fails below, the fixtures of this test are managed.
			t.Cleanup(func() { h.cleanup(t, supervisor, gate) })
			moveTarget := "1"
			if mode == "tree-ready-moved" {
				// The worker has to join a group the supervisor does not
				// own: the bystander's. Without a valid target the fixture
				// would exit before it ever reached its readiness gate.
				bystanderReady := filepath.Join(dir, "bystander")
				bystander := startFixtureBystander(t, h, bystanderReady)
				bypid, bygroup := readyProcess(t, bystanderReady)
				if bypid != bystander.Process.Pid || bygroup != bypid {
					t.Fatalf("bystander pid %d group %d, want the group leader started as pid %d", bypid, bygroup, bystander.Process.Pid)
				}
				moveTarget = strconv.Itoa(bygroup)
			}
			cfg := fixtureWorkerConfig(t, mode, ready)
			cfg.Env = append(cfg.Env, "STATERIPPLE_FIXTURE_READY_GATE="+gate, "STATERIPPLE_FIXTURE_DELAY_READY_POINT=before-pidfile", "STATERIPPLE_MOVE_TO_PGID="+moveTarget)
			cfg.Env = append(cfg.Env, h.env("worker")...)
			var stderr bytes.Buffer
			rs := startRawSupervisorOpt(t, cfg, nil, nil, &stderr)
			supervisor = rs
			// The harness cleanup runs first: it opens the gate before it
			// ends the supervisor, so the worker finishes on its own.
			rs.releaseOnTeardown(gate)
			rs.expectStatSeq(t, statReady, 1, reapBound)
			rs.sendCtrl(t, ctrlStart, false)
			started := rs.expectStatSeq(t, statStarted, 2, reapBound)
			link, ok := h.link("worker", reapBound)
			if !ok || link.exited() {
				t.Fatalf("the started worker did not connect to the control channel (connected=%t)", ok)
			}
			if int(started.Pid) != link.pid {
				t.Fatalf("the supervisor started pid %d, but the control channel was opened by pid %d", started.Pid, link.pid)
			}
			// A readiness wait that ends before the gate opens times out:
			// no pidfile yet, although the worker is started and connected.
			if _, err := os.Stat(ready); !os.IsNotExist(err) {
				t.Fatalf("the worker became ready although its readiness is gated: %v", err)
			}
			if mode == "tree-ready-moved" {
				if !awaitFile(ready+".moved", reapBound) {
					t.Fatal("the moved worker did not reach its readiness gate")
				}
			}
			childLink, ok := h.link("child", reapBound)
			if !ok || childLink.exited() {
				t.Fatalf("the worker's child did not connect to the control channel (connected=%t)", ok)
			}
			// The child itself is not gated: its pidfile appears, and only
			// the worker's own readiness is held.
			if !awaitFile(ready+".child", reapBound) {
				t.Fatal("the worker's child did not become ready")
			}
			if !h.pidfileMatches(childLink, ready+".child") {
				t.Fatalf("the child link pid %d does not match its pidfile", childLink.pid)
			}

			rec := &errorRecorder{TB: t}
			h.cleanup(rec, supervisor, gate)
			if len(rec.errs) != 0 {
				t.Fatalf("cleanup could not end a worker that was started but not ready:\n%s", strings.Join(rec.errs, "\n"))
			}
			if !link.exited() {
				t.Fatal("the worker never confirmed its exit on the control channel")
			}
			if residue := h.residue(); len(residue) != 0 {
				t.Fatalf("fixtures survived the readiness timeout:\n%s", strings.Join(residue, "\n"))
			}
			if code := rs.exitCodeWithin(t, overlayExitBound); code != 125 {
				t.Fatalf("supervisor exit code %d, want 125: control EOF is its stop-and-reap path", code)
			}
			if stderr.Len() != 0 {
				t.Fatalf("supervisor wrote to stderr: %q", stderr.String())
			}
		})
	}
}

// TestFixtureControlUnreachableChannelFailsClosed: without a control channel
// a fixture never becomes a worker that could be signalled later; it exits
// at once and leaves no pidfile behind.
func TestFixtureControlUnreachableChannelFailsClosed(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "worker")
	cmd := processFixture(t, context.Background(), "block", ready)
	cmd.Env = append(cmd.Env,
		"STATERIPPLE_FIXTURE_CONTROL="+filepath.Join(t.TempDir(), "missing", "c"),
		"STATERIPPLE_FIXTURE_ROLE=worker",
		"STATERIPPLE_FIXTURE_TOKEN=0000000000000000")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 71 {
		t.Fatalf("fixture ended with %v, want exit 71 without a control channel", err)
	}
	if _, serr := os.Stat(ready); !os.IsNotExist(serr) {
		t.Fatalf("a fixture without a control channel wrote its pidfile: %v", serr)
	}
}

// TestFixtureControlStoppedFixtureIsReportedNotAssumed: a fixture that keeps
// its pidfile lock but no longer answers is not alive-and-manageable. It is
// reported as residue by the cooperative stop and never signalled by number.
// That the fixture stopped is observed on the channel, not assumed from the
// return of the stop signal.
func TestFixtureControlStoppedFixtureIsReportedNotAssumed(t *testing.T) {
	h := startFixtureHub(t)
	ready := filepath.Join(t.TempDir(), "worker")
	cmd := ownFixture(t, h, "block", ready)
	link, ok := h.link("worker", reapBound)
	if !ok {
		t.Fatal("the fixture did not connect to the control channel")
	}
	readyProcess(t, ready)
	if !link.ping(time.Second) {
		t.Fatal("the fixture did not answer before it was stopped")
	}
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if !link.silentWithin(time.Second, 5*time.Second) {
		t.Fatal("the fixture kept answering after it was stopped")
	}
	alive, known := fixtureAlive(ready)
	if !known || !alive {
		t.Fatalf("a stopped fixture still holds its pidfile lock: alive=%t known=%t", alive, known)
	}
	residue := h.stopAll(time.Second)
	if len(residue) == 0 {
		t.Fatal("a fixture that could not be stopped cooperatively was not reported as residue")
	}
	// Resume through the handle this test holds; the queued stop ends it.
	if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if !link.waitExit(reapBound) {
		t.Fatal("the fixture did not close its control connection after it resumed")
	}
	if code, ok := h.waitOwn("worker", reapBound); !ok || code != 70 {
		t.Fatalf("fixture exit code %d (returned=%t), want 70 after the stop message", code, ok)
	}
	if residue := h.residue(); len(residue) != 0 {
		t.Fatalf("fixtures survived the scenario:\n%s", strings.Join(residue, "\n"))
	}
}

// TestFixtureControlPeerDisconnectEndsFixture: when the test side goes away,
// every fixture sees EOF and ends by itself. A connection the test closed
// itself says nothing about the fixture: only the Wait on the handle this
// test holds confirms its end.
func TestFixtureControlPeerDisconnectEndsFixture(t *testing.T) {
	h := startFixtureHub(t)
	ready := filepath.Join(t.TempDir(), "worker")
	_ = ownFixture(t, h, "block", ready)
	link, ok := h.link("worker", reapBound)
	if !ok {
		t.Fatal("the fixture did not connect to the control channel")
	}
	readyProcess(t, ready)
	if !link.ping(time.Second) {
		t.Fatal("the fixture did not answer before the test side went away")
	}
	// The test side goes away while the fixture is alive and well.
	h.close()
	if !link.connectionLost() {
		t.Fatal("a connection closed by the test was not recorded as lost")
	}
	if link.exited() {
		t.Fatal("a connection the test closed itself was taken as the fixture's exit")
	}
	if residue := h.residue(); len(residue) == 0 {
		t.Fatal("a fixture whose connection the test closed was reported as ended")
	}
	// The fixture ends on EOF; the Wait on the handle this test holds is
	// what confirms it.
	code, ok := h.waitOwn("worker", reapBound)
	if !ok || code != 70 {
		t.Fatalf("fixture exit code %d (returned=%t), want 70 after the control channel closed", code, ok)
	}
	if residue := h.residue(); len(residue) != 0 {
		t.Fatalf("fixtures survived the scenario:\n%s", strings.Join(residue, "\n"))
	}
}

// TestFixtureControlRejectsUnverifiedPeer: a connection whose token cannot be
// verified is closed and never registered as a fixture, so a stale pidfile
// cannot be paired with an unrelated connection.
func TestFixtureControlRejectsUnverifiedPeer(t *testing.T) {
	h := startFixtureHub(t)
	ready := filepath.Join(t.TempDir(), "worker")
	h.track("worker", ready)
	conn, err := net.Dial("unix", h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	pgid, err := syscall.Getpgid(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "hello %s worker %d %d\n", "not-the-token", os.Getpid(), pgid)
	if err := conn.SetReadDeadline(time.Now().Add(reapBound)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("a connection with an unverified token was not closed: %v", err)
	}
	h.mu.Lock()
	rejected := len(h.rejected)
	h.mu.Unlock()
	if rejected == 0 {
		t.Fatal("the hub did not record the rejected connection")
	}
	if link, ok := h.link("worker", 200*time.Millisecond); ok {
		_ = link
		t.Fatal("the hub registered a fixture whose token it could not verify")
	}
}

// TestFixtureControlLateHelloIsNotRegisteredAfterClose: a connection whose
// hello is still incomplete when the hub closes must not register afterwards.
// A link that appears after the test ended would be a fixture nobody tracks.
func TestFixtureControlLateHelloIsNotRegisteredAfterClose(t *testing.T) {
	h := startFixtureHub(t)
	h.track("worker", filepath.Join(t.TempDir(), "missing"))
	conn, err := net.DialTimeout("unix", h.path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "hello %s ", h.token); err != nil {
		t.Fatal(err)
	}
	// The connection is accepted and its hello is being awaited.
	deadline := time.Now().Add(time.Second)
	for {
		h.mu.Lock()
		pending := len(h.pending)
		h.mu.Unlock()
		if pending == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.close()
	// The connection is gone: a hello completed now reaches nothing.
	_, _ = fmt.Fprintln(conn, "worker 12345 12345")
	h.mu.Lock()
	registered, closed := len(h.all), h.closed
	h.mu.Unlock()
	if registered != 0 || !closed {
		t.Fatalf("after close: registered links %d, closed %t", registered, closed)
	}
	if link, ok := h.link("worker", 200*time.Millisecond); ok {
		_ = link
		t.Fatal("a connection with an unfinished hello registered itself after the hub closed")
	}
}

// TestFixtureControlUntrackedPeerIsNeverStopped: a connection with the right
// token but no launch record is not a fixture this test asked for. It is
// never sent a stop, and its end is never assumed.
func TestFixtureControlUntrackedPeerIsNeverStopped(t *testing.T) {
	h := startFixtureHub(t)
	conn, err := net.DialTimeout("unix", h.path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "hello %s untracked 12345 12345\n", h.token); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		h.mu.Lock()
		registered := len(h.all)
		h.mu.Unlock()
		if registered == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	go h.stopAll(200 * time.Millisecond)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if n, err := io.ReadFull(conn, buf); err == nil && string(buf[:n]) == "stop\n" {
		t.Fatal("a peer without a launch record received stop")
	}
}

// TestFixtureControlStopAllSurvivesAFullSocket: a peer that stopped reading
// fills its socket buffer. The cooperative stop must not block on it beyond
// its budget.
func TestFixtureControlStopAllSurvivesAFullSocket(t *testing.T) {
	h := startFixtureHub(t)
	h.track("worker", "")
	conn, err := net.DialTimeout("unix", h.path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "hello %s worker 12345 12345\n", h.token); err != nil {
		t.Fatal(err)
	}
	link, ok := h.link("worker", time.Second)
	if !ok {
		t.Fatal("the peer was not registered")
	}
	if err := link.conn.(*net.UnixConn).SetWriteBuffer(1024); err != nil {
		t.Fatal(err)
	}
	if err := link.conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := link.conn.Write([]byte(strings.Repeat("x", 4096))); err != nil {
			break
		}
	}
	if err := link.conn.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		h.stopAll(50 * time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		conn.Close()
		t.Fatal("stopAll(50ms) was still blocked after 3s on a full socket")
	}
}

// TestFixtureControlPeerCloseWithUnreadDataIsObserved: a peer that closes
// its end while data is still unread on its side must be observed as the
// fixture's end closing, never as a connection the test lost. Linux reports
// such a close as a reset on the hub side; macOS reports it as EOF.
func TestFixtureControlPeerCloseWithUnreadDataIsObserved(t *testing.T) {
	h := startFixtureHub(t)
	h.track("worker", "")
	conn, err := net.DialTimeout("unix", h.path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "hello %s worker 12345 12346\n", h.token); err != nil {
		t.Fatal(err)
	}
	link, ok := h.link("worker", time.Second)
	if !ok {
		t.Fatal("the peer was not registered")
	}
	if err := link.conn.(*net.UnixConn).SetWriteBuffer(1024); err != nil {
		t.Fatal(err)
	}
	if err := link.conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	written := 0
	for {
		n, werr := link.conn.Write([]byte(strings.Repeat("x", 4096)))
		written += n
		if werr != nil {
			break
		}
	}
	if err := link.conn.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if written == 0 {
		t.Fatal("the socket accepted nothing; the unread-data case would be vacuous")
	}
	// The peer closes with `written` bytes unread on its side.
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if link.connectionLost() {
		t.Fatalf("a close of the fixture's end was recorded as a connection the test lost (%s)", link.LostReason())
	}
	if !link.waitExit(reapBound) {
		t.Fatal("the close of the fixture's end was not observed")
	}
	if residue := h.residue(); len(residue) != 0 {
		t.Fatalf("a peer that closed its end was reported as alive:\n%s", strings.Join(residue, "\n"))
	}
	t.Logf("observed with %d bytes unread; reported as a reset: %t", written, link.closedUnread())
}

// TestFixtureControlMovedWorkerWaitsForItsChildOnce: in the moved-worker mode
// the fixture's main goroutine waits for its child, and a stop makes its
// control reader wait for the same child. exec.Cmd.Wait must still run once.
func TestFixtureControlMovedWorkerWaitsForItsChildOnce(t *testing.T) {
	h := startFixtureHub(t)
	dir := t.TempDir()
	t.Cleanup(func() { h.cleanup(t, nil, "") })
	bystander := startFixtureBystander(t, h, filepath.Join(dir, "bystander"))
	readyProcess(t, filepath.Join(dir, "bystander"))
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(dir, "worker")
	cmd := exec.Command(bin, "-test.run=^TestGoProcessFixture$")
	cmd.Env = append(os.Environ(),
		"STATERIPPLE_PROCESS_FIXTURE=tree-ready-moved",
		"STATERIPPLE_PROCESS_READY="+ready,
		fmt.Sprintf("STATERIPPLE_MOVE_TO_PGID=%d", bystander.Process.Pid),
		// Under the race detector a report is written to a file instead of
		// only to the fixture's stderr.
		"GORACE=atexit_sleep_ms=0 log_path="+filepath.Join(dir, "race"))
	cmd.Env = append(cmd.Env, h.env("worker")...)
	h.track("child", ready+".child")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h.launch(fixtureLaunch{role: "worker", handle: cmd, pidfile: ready})
	readyProcess(t, ready)
	link, ok := h.link("worker", reapBound)
	if !ok {
		t.Fatal("the worker did not connect to the control channel")
	}
	if _, err := fmt.Fprintln(link.conn, "stop"); err != nil {
		t.Fatal(err)
	}
	if !link.waitExit(reapBound) {
		t.Fatal("the worker did not exit on the stop message")
	}
	err = cmd.Wait()
	reports, _ := filepath.Glob(filepath.Join(dir, "race.*"))
	for _, report := range reports {
		data, _ := os.ReadFile(report)
		t.Logf("%s", data)
	}
	if len(reports) != 0 {
		t.Fatalf("the fixture raced while its main goroutine and its control reader both waited for its child: %v", err)
	}
	if code := exitCodeOf(t, err); code != 0 && code != 70 {
		t.Fatalf("the worker exited with %d while processing the stop", code)
	}
}

// TestFixtureControlHarnessReleasesAHeldSupervisorFirst: when a test returns
// while an overlaid supervisor still holds before its FATAL, the harness
// cleanup, which runs before the hub cleanup, must release the hold instead
// of ending the supervisor through its process handle.
func TestFixtureControlHarnessReleasesAHeldSupervisorFirst(t *testing.T) {
	var rs *rawSup
	passed := t.Run("hold-unreleased-on-return", func(t *testing.T) {
		trial, _, state, problems, _ := wrongPgidScenario(t)
		if state != holdReached || len(problems) != 0 {
			t.Fatalf("setup: state %v, problems %v", state, problems)
		}
		rs = trial
	})
	if !passed || rs == nil {
		t.Fatal("the scenario with an unreleased hold did not end cleanly")
	}
	var ee *exec.ExitError
	if errors.As(rs.waitErr, &ee) && ee.ProcessState.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL {
		t.Fatal("the harness ended a held supervisor through its process handle instead of releasing it first")
	}
	if code := exitCodeOf(t, rs.waitErr); code != 126 {
		t.Fatalf("supervisor exit code %d, want 126: its own FATAL path after the release", code)
	}
}

// TestFixtureControlStoppedDirectChildIsEndedWhenTheTestEnds: a test that
// stops a direct child and returns without any cleanup of its own leaves a
// fixture that cannot act on a cooperative stop. The hub itself must then end
// it through the process handle the test holds, and report that it had to.
func TestFixtureControlStoppedDirectChildIsEndedWhenTheTestEnds(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "worker")
	var cmd *exec.Cmd
	var rec *errorRecorder
	t.Run("stopped-without-cleanup", func(t *testing.T) {
		rec = &errorRecorder{TB: t}
		h := startFixtureHub(rec)
		cmd = ownFixture(t, h, "block", ready)
		readyProcess(t, ready)
		if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
	})
	// The subtest's cleanups, the hub's own included, have run.
	if cmd == nil || cmd.ProcessState == nil {
		t.Fatal("a stopped direct child outlived the test: the Wait on its handle never returned")
	}
	if alive, known := fixtureAlive(ready); alive && known {
		t.Fatal("a stopped direct child still held its pidfile lock after the test ended")
	}
	if rec == nil || len(rec.errs) == 0 {
		t.Fatal("the hub ended a fixture without reporting that the test had left it alive")
	}
}

// TestFixtureControlLocalCloseConfirmsNothing: a connection the test closed
// itself says nothing about the fixture. A stopped fixture keeps running
// after the hub closes its connection; that must not pass as an observed
// exit.
func TestFixtureControlLocalCloseConfirmsNothing(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "worker")
	var cmd *exec.Cmd
	var rec *errorRecorder
	t.Run("closed-by-the-test", func(t *testing.T) {
		rec = &errorRecorder{TB: t}
		h := startFixtureHub(rec)
		cmd = ownFixture(t, h, "block", ready)
		link, ok := h.link("worker", reapBound)
		if !ok {
			t.Fatal("the fixture did not connect to the control channel")
		}
		readyProcess(t, ready)
		if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		if !link.silentWithin(time.Second, 5*time.Second) {
			t.Fatal("the fixture kept answering after it was stopped")
		}
		h.close()
		if link.waitExit(500 * time.Millisecond) {
			t.Fatal("the hub reported the exit of a fixture whose connection it had closed itself")
		}
		if residue := h.residue(); len(residue) == 0 {
			t.Fatal("a fixture whose connection the test closed was not reported with an unconfirmed exit")
		}
	})
	if cmd == nil || cmd.ProcessState == nil {
		t.Fatal("the stopped fixture outlived the test: the Wait on its handle never returned")
	}
	if rec == nil || len(rec.errs) == 0 {
		t.Fatal("the hub did not report a fixture whose exit was never confirmed")
	}
}

// TestFixtureControlStaleHubDirectoryIsSwept: a test binary that exits
// without running its cleanups leaves its socket directory behind. The next
// hub removes such a directory once it is stale; a fresh one is never
// touched.
func TestFixtureControlStaleHubDirectoryIsSwept(t *testing.T) {
	const record = "SR_TEST_HUB_RECORD"
	if path := os.Getenv(record); path != "" {
		h := startFixtureHub(t)
		if err := os.WriteFile(path, []byte(h.path), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Exit(29)
	}
	recordPath := filepath.Join(t.TempDir(), "socket-name")
	cmd := exec.Command(os.Args[0], "-test.run=^TestFixtureControlStaleHubDirectoryIsSwept$")
	cmd.Env = append(os.Environ(), record+"="+recordPath)
	if code := exitCodeOf(t, cmd.Run()); code != 29 {
		t.Fatalf("the child test process exited with %d, want 29", code)
	}
	socket, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(string(socket))
	defer func() {
		_ = os.Remove(string(socket))
		_ = os.Remove(dir)
	}()
	if _, err := os.Lstat(dir); err != nil {
		return // nothing was left behind
	}
	// A fresh directory is younger than the stale threshold and stays.
	_ = startFixtureHub(t)
	if _, err := os.Lstat(dir); err != nil {
		t.Fatal("a hub removed a directory that is not stale")
	}
	saved := staleHubDirAge
	staleHubDirAge = 0
	startFixtureHub(t)
	staleHubDirAge = saved
	if _, err := os.Lstat(dir); err == nil {
		t.Fatalf("a stale hub directory survived the next hub start: %s", dir)
	}
}
