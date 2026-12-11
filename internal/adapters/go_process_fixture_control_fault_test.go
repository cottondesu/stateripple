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
// path: the worker is started and connected, but its pidfile never appears
// in time. The cleanup every test relies on must still end it, and nothing
// may be reported as ended that did not confirm its exit.
func TestFixtureControlReadyTimeoutStillEndsFixtures(t *testing.T) {
	for _, mode := range []string{"tree-ready", "tree-ready-moved"} {
		t.Run(mode, func(t *testing.T) {
			h := startFixtureHub(t)
			ready := filepath.Join(t.TempDir(), "worker")
			h.track("worker", ready)
			h.track("child", ready+".child")
			var supervisor *rawSup
			t.Cleanup(func() { h.cleanup(t, supervisor, "") })
			cfg := fixtureWorkerConfig(t, mode, ready)
			cfg.Env = append(cfg.Env, "STATERIPPLE_FIXTURE_DELAY_READY_MS=8000", "STATERIPPLE_FIXTURE_DELAY_READY_POINT=before-pidfile", "STATERIPPLE_MOVE_TO_PGID=1")
			cfg.Env = append(cfg.Env, h.env("worker")...)
			var stderr bytes.Buffer
			rs := startRawSupervisorOpt(t, cfg, nil, nil, &stderr)
			supervisor = rs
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
			// A short readiness wait times out: no pidfile yet, although the
			// worker and its child are started and connected.
			if _, err := os.Stat(ready); !os.IsNotExist(err) {
				t.Fatalf("the worker became ready although its readiness is delayed: %v", err)
			}
			childLink, ok := h.link("child", reapBound)
			if !ok || childLink.exited() {
				t.Fatalf("the worker's child did not connect to the control channel (connected=%t)", ok)
			}
			// The child itself is not delayed: its pidfile appears, and only
			// the worker's own readiness is late.
			if !awaitFile(ready+".child", reapBound) {
				t.Fatal("the worker's child did not become ready")
			}
			if !h.pidfileMatches(childLink, ready+".child") {
				t.Fatalf("the child link pid %d does not match its pidfile", childLink.pid)
			}

			rec := &errorRecorder{TB: t}
			h.cleanup(rec, supervisor, "")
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
func TestFixtureControlStoppedFixtureIsReportedNotAssumed(t *testing.T) {
	h := startFixtureHub(t)
	ready := filepath.Join(t.TempDir(), "worker")
	cmd := ownFixture(t, h, "block", ready)
	link, ok := h.link("worker", reapBound)
	if !ok {
		t.Fatal("the fixture did not connect to the control channel")
	}
	readyProcess(t, ready)
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	alive, known := fixtureAlive(ready)
	if !known || !alive {
		t.Fatalf("a stopped fixture still holds its pidfile lock: alive=%t known=%t", alive, known)
	}
	if link.ping(time.Second) {
		t.Fatal("a stopped fixture answered on the control channel")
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
	if code := exitCodeOf(t, cmd.Wait()); code != 70 {
		t.Fatalf("fixture exit code %d, want 70 after the stop message", code)
	}
	if residue := h.residue(); len(residue) != 0 {
		t.Fatalf("fixtures survived the scenario:\n%s", strings.Join(residue, "\n"))
	}
}

// TestFixtureControlPeerDisconnectEndsFixture: when the test side disappears,
// every fixture sees EOF and exits by itself. The direct child's Wait, not
// the closed socket alone, is what confirms the end.
func TestFixtureControlPeerDisconnectEndsFixture(t *testing.T) {
	h := startFixtureHub(t)
	ready := filepath.Join(t.TempDir(), "worker")
	cmd := ownFixture(t, h, "block", ready)
	link, ok := h.link("worker", reapBound)
	if !ok {
		t.Fatal("the fixture did not connect to the control channel")
	}
	readyProcess(t, ready)
	h.close()
	if !link.waitExit(reapBound) {
		t.Fatal("the fixture kept its control connection after the peer closed it")
	}
	if code := exitCodeOf(t, cmd.Wait()); code != 70 {
		t.Fatalf("fixture exit code %d, want 70 after the control channel closed", code)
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
