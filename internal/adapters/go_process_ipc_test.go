//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestGoSupFrameRoundTrip(t *testing.T) {
	f := ctrlFrame{T: ctrlFinalize, S: 3, Stop: true}
	line, err := encodeSupFrame(&f)
	if err != nil {
		t.Fatal(err)
	}
	var got ctrlFrame
	if err := decodeSupFrame(line, &got); err != nil {
		t.Fatal(err)
	}
	if got != f {
		t.Fatalf("round trip: %+v != %+v", got, f)
	}

	s := statFrame{T: statComplete, S: 2, Pid: 4242, Code: 7, Exited: true, Reaped: true}
	line, err = encodeSupFrame(&s)
	if err != nil {
		t.Fatal(err)
	}
	var gs statFrame
	if err := decodeSupFrame(line, &gs); err != nil {
		t.Fatal(err)
	}
	if gs != s {
		t.Fatalf("stat round trip: %+v != %+v", gs, s)
	}
}

func TestGoSupFrameMaxEnforced(t *testing.T) {
	long := statFrame{T: statFatal, S: 1, Cause: strings.Repeat("x", goSupFrameMax)}
	if _, err := encodeSupFrame(&long); !errors.Is(err, errSupProtocol) {
		t.Fatalf("oversize frame encoded: %v", err)
	}
}

func TestGoSupDecodeRejects(t *testing.T) {
	valid, _ := encodeSupFrame(&ctrlFrame{T: ctrlStart, S: 1})

	// Unknown fields are permanently rejected.
	unknown := strings.TrimSuffix(string(valid), "\n") + `,"x":1}` + "\n"
	var c ctrlFrame
	if err := decodeSupFrame([]byte(unknown), &c); err == nil {
		t.Fatal("unknown field accepted")
	}

	// Trailing data after the JSON object is rejected.
	trailing := strings.TrimSuffix(string(valid), "\n") + ` trailing` + "\n"
	if err := decodeSupFrame([]byte(trailing), &c); err == nil {
		t.Fatal("trailing data accepted")
	}

	// Partial frames are rejected.
	if err := decodeSupFrame([]byte(`{"t":"sta`), &c); err == nil {
		t.Fatal("partial frame accepted")
	}

	// Well-formed but semantically wrong payloads are fine at the codec
	// layer (the state machine rejects them): decode must succeed so the
	// caller can classify the protocol violation by frame type.
	if err := decodeSupFrame(valid, &c); err != nil {
		t.Fatalf("valid frame rejected: %v", err)
	}
}

func TestGoSupSeqAccept(t *testing.T) {
	var q goSupSeq
	for want := 1; want <= 3; want++ {
		if err := q.accept(want); err != nil {
			t.Fatalf("accept %d: %v", want, err)
		}
	}
	if err := q.accept(3); err == nil {
		t.Fatal("duplicate sequence accepted")
	}
	if err := q.accept(9); err == nil {
		t.Fatal("skipped sequence accepted")
	}
	var q2 goSupSeq
	if err := q2.accept(2); err == nil {
		t.Fatal("first frame must be sequence 1")
	}
}

func TestGoSupConfigRoundTripAndMarkers(t *testing.T) {
	cfg := &goSupConfig{
		Path: "/usr/local/go/bin/go",
		Argv: []string{"go", "list", "-e", "-json"},
		Env:  []string{"PATH=/bin", "GOFLAGS="},
		Dir:  "/tmp/work",
	}
	data, err := encodeSupConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeSupConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != cfg.Path || len(got.Argv) != len(cfg.Argv) || got.Dir != cfg.Dir || len(got.Env) != len(cfg.Env) {
		t.Fatalf("config round trip: %+v", got)
	}

	// A config carrying supervisor role markers must be rejected: the
	// worker must never inherit role activation.
	bad := &goSupConfig{Path: "/bin/sh", Argv: []string{"sh"}, Env: []string{"PATH=/bin", goSupervisorRoleEnv + "=supervisor"}}
	if _, err := decodeSupConfig(mustJSON(t, bad)); err == nil {
		t.Fatal("marker-carrying config accepted")
	}
	badNonce := &goSupConfig{Path: "/bin/sh", Argv: []string{"sh"}, Env: []string{goSupervisorNonceEnv + "=abcd"}}
	if _, err := decodeSupConfig(mustJSON(t, badNonce)); err == nil {
		t.Fatal("nonce-carrying config accepted")
	}

	// Unknown fields rejected.
	raw := `{"Path":"/bin/sh","Argv":["sh"],"Env":[],"Dir":"","Extra":1}`
	if _, err := decodeSupConfig([]byte(raw)); err == nil {
		t.Fatal("unknown config field accepted")
	}

	// Empty path/argv rejected.
	empty := &goSupConfig{Env: []string{}}
	if _, err := decodeSupConfig(mustJSON(t, empty)); err == nil {
		t.Fatal("empty config accepted")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStripSupervisorRoleEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		goSupervisorRoleEnv + "=supervisor",
		goSupervisorNonceEnv + "=0123abcd",
		"HOME=/root",
	}
	out := stripSupervisorRoleEnv(in)
	if len(out) != 2 {
		t.Fatalf("strip left %d entries: %v", len(out), out)
	}
	for _, kv := range out {
		if strings.HasPrefix(kv, goSupervisorRoleEnv+"=") || strings.HasPrefix(kv, goSupervisorNonceEnv+"=") {
			t.Fatalf("marker survived: %v", out)
		}
	}
}

func TestSupervisorRoleEnvValues(t *testing.T) {
	nonce, err := newSupervisorNonce()
	if err != nil {
		t.Fatal(err)
	}
	if len(nonce) != 64 || !validSupervisorNonce(nonce) {
		t.Fatalf("nonce generation: %q", nonce)
	}
	if validSupervisorNonce("short") || validSupervisorNonce("") || validSupervisorNonce(strings.Repeat("g", 64)) {
		t.Fatal("invalid nonce accepted")
	}
	// supervisorRoleEnv merges the caller's GORACE options with the
	// atexit-sleep override instead of replacing them (F03-IR-07): with no
	// caller GORACE set, the override is the only option.
	t.Setenv("GORACE", "")
	env := supervisorRoleEnv(nonce)
	if len(env) != 3 || env[0] != goSupervisorRoleEnv+"="+goSupervisorRoleName || env[1] != goSupervisorNonceEnv+"="+nonce || env[2] != "GORACE=atexit_sleep_ms=0" {
		t.Fatalf("supervisor env = %v", env)
	}
	// A caller configuration must survive the merge (only the sleep is
	// overridden); this is the configuration an evidence run depends on.
	t.Setenv("GORACE", "halt_on_error=1 log_path=/tmp/sr-race.log")
	env = supervisorRoleEnv(nonce)
	if env[2] != "GORACE=halt_on_error=1 log_path=/tmp/sr-race.log atexit_sleep_ms=0" {
		t.Fatalf("supervisor GORACE merge = %q", env[2])
	}
	// A caller-supplied atexit_sleep_ms is replaced, not duplicated.
	t.Setenv("GORACE", "atexit_sleep_ms=500 halt_on_error=1")
	env = supervisorRoleEnv(nonce)
	if env[2] != "GORACE=halt_on_error=1 atexit_sleep_ms=0" {
		t.Fatalf("supervisor GORACE override = %q", env[2])
	}
	// The worker-env variant merges the same way.
	merged := overrideChildRaceExitEnv([]string{"PATH=/bin", "GORACE=halt_on_error=1 log_path=/tmp/x"})
	if len(merged) != 2 || merged[0] != "PATH=/bin" || merged[1] != "GORACE=halt_on_error=1 log_path=/tmp/x atexit_sleep_ms=0" {
		t.Fatalf("overrideChildRaceExitEnv merge = %v", merged)
	}
	bare := overrideChildRaceExitEnv([]string{"PATH=/bin"})
	if len(bare) != 2 || bare[1] != "GORACE=atexit_sleep_ms=0" {
		t.Fatalf("overrideChildRaceExitEnv bare = %v", bare)
	}
	t.Setenv(goSupervisorRoleEnv, goSupervisorRoleName)
	t.Setenv(goSupervisorNonceEnv, nonce)
	if !HasSupervisorRole() {
		t.Fatal("HasSupervisorRole false with markers")
	}
}

func TestReconstructSupervisorCause(t *testing.T) {
	obs := reconstructSupervisorCause(goCauseObserver, int(syscall.EIO))
	var se *os.SyscallError
	if !errors.As(obs, &se) || se.Syscall != "observe Go exit" {
		t.Fatalf("observer cause: %v", obs)
	}
	ech := reconstructSupervisorCause(goCauseECHILD, 0)
	if !errors.Is(ech, syscall.ECHILD) {
		t.Fatalf("echild cause: %v", ech)
	}
	unk := reconstructSupervisorCause("mystery", 0)
	if !errors.Is(unk, errSupProtocol) {
		t.Fatalf("unknown cause: %v", unk)
	}
	// Unknown causes must be protocol-fatal, never observer identities.
	if errors.As(unk, &se) {
		t.Fatal("unknown cause masquerading as observer error")
	}
}

func TestGoSupLineReaderBehavior(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	lr := newGoSupLineReader(r, 500*time.Millisecond)

	// No data: idle budget elapses with an error.
	start := time.Now()
	if line, err := lr.next(); line != nil || err == nil {
		t.Fatalf("idle read returned %v %v", line, err)
	}
	if elapsed := time.Since(start); elapsed < 400*time.Millisecond {
		t.Fatalf("idle budget too short: %v", elapsed)
	}

	// Data resets the idle budget; partial lines wait for the newline.
	// A fresh reader is required: the previous one exhausted its budget.
	go func() {
		w.WriteString(`{"t":"ready","s":1`)
		time.Sleep(300 * time.Millisecond)
		w.WriteString("}\n")
	}()
	lr = newGoSupLineReader(r, 500*time.Millisecond)
	line, err := lr.next()
	if err != nil {
		t.Fatalf("split line: %v", err)
	}
	var f statFrame
	if err := decodeSupFrame(line, &f); err != nil {
		t.Fatalf("decode split line: %v", err)
	}

	// EOF after writer close.
	w.Close()
	if line, err := lr.next(); line != nil || err != nil {
		t.Fatalf("eof read returned %v %v", line, err)
	}
	// EOF is sticky.
	if line, err := lr.next(); line != nil || err != nil {
		t.Fatalf("sticky eof returned %v %v", line, err)
	}
}

func TestWriteSupFrameTimeoutAndClose(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Fill the pipe and never read: the bounded write must fail, not hang.
	w.Write(make([]byte, 64*1024))
	f := ctrlFrame{T: ctrlCancel, S: 1}
	if err := writeSupFrame(w, &f, 100*time.Millisecond); err == nil {
		t.Fatal("blocked write succeeded")
	}
	w.Close()
	if err := writeSupFrame(w, &f, 100*time.Millisecond); err == nil {
		t.Fatal("write on closed pipe succeeded")
	}
}
