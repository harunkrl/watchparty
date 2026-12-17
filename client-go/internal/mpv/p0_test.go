package mpv

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// P0: when ctx is already cancelled (clean quit), Poll must never emit
// State{Exited: true} even if p.exited or p.dead is simultaneously closed.
func TestP0PollDoesNotEmitExitedAfterContextCancel(t *testing.T) {
	for i := 0; i < 50; i++ {
		p, _ := newFakePlayer(t, pipeValues())
		p.exited = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		out := make(chan State, 8)
		done := make(chan struct{})
		// Cancel BEFORE closing exited/dead so both select arms are ready.
		cancel()
		close(p.exited)
		go func() {
			p.Poll(ctx, 10*time.Millisecond, out)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Poll did not return after ctx cancel")
		}
		close(out)
		for st := range out {
			if st.Exited {
				t.Fatalf("iter %d: Poll emitted State{Exited: true} after ctx was cancelled", i)
			}
		}
	}
}

// P0: manual /sub (AttachSub) must read mpv's reply so a rejected sub-add
// returns an error instead of logging false success.
func TestP0AttachSubReportsRejection(t *testing.T) {
	// Rejecting fake: unknown sub-add URL returns an error reply.
	p, _ := newFakePlayer(t, map[string]any{})
	if err := p.AttachSub("missing.srt"); err == nil {
		t.Fatal("AttachSub returned nil when mpv rejected sub-add")
	}
	// Accepting fake: returns nil on success.
	p2, _ := newFakePlayer(t, map[string]any{"http://127.0.0.1:1/sub/ok.srt": true})
	if err := p2.AttachSub("ok.srt"); err != nil {
		t.Fatalf("AttachSub failed on accepted sub-add: %v", err)
	}
}

// R5: a wedged mpv must not stall AttachSub (and the single tellLoop) for
// the full 5s cmdTimeout — it must time out within the tight subAttachTimeout.
func TestP0AttachSubBoundedOnWedgedMPV(t *testing.T) {
	p, _ := newFakePlayer(t, nil) // wedged: never answers
	t0 := time.Now()
	err := p.AttachSub("slow.srt")
	elapsed := time.Since(t0)
	if err == nil {
		t.Fatal("AttachSub returned nil against wedged mpv")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("AttachSub stalled for %v (want < 2s bounded by subAttachTimeout)", elapsed)
	}
}

// P0: drainStderr must exit cleanly on Close() even when no Logf was ever
// installed (no goroutine leak / infinite 50ms spin).
func TestP0StderrDrainerExitsOnCloseWithoutLogf(t *testing.T) {
	p := &Player{
		exited:   make(chan struct{}),
		stderrCh: make(chan string, 8),
	}
	done := make(chan struct{})
	go func() {
		p.drainStderr()
		close(done)
	}()
	w := &stderrWriter{p: p}
	_, _ = w.Write([]byte("early diagnostic line\n"))
	time.Sleep(20 * time.Millisecond) // let drainStderr pull the line and enter logStderrNow
	p.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("drainStderr leaked after Close() with nil Logf")
	}
}

// P0: stderrWriter must buffer partial pipe chunks until newline so one
// diagnostic is not fragmented into multiple mangled log lines.
func TestP0StderrWriterLineBuffersSplitChunks(t *testing.T) {
	got := make(chan string, 4)
	p := &Player{
		Logf:     func(f string, a ...any) { got <- fmt.Sprintf(f, a...) },
		stderrCh: make(chan string, 8),
	}
	go p.drainStderr()
	defer p.Close()

	w := &stderrWriter{p: p}
	_, _ = w.Write([]byte("Failed to "))
	_, _ = w.Write([]byte("open foo.mp4\n"))
	select {
	case line := <-got:
		if line != "mpv: Failed to open foo.mp4" {
			t.Fatalf("split line was mangled: %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("line never arrived")
	}
}

// P0: if mpv exits immediately on startup (e.g. missing DLL / bad flag),
// Start must fail fast (not burn the 5s dial loop) and surface mpv's
// stderr diagnostic in the returned error.
func TestP0StartFailsFastOnEarlyExitAndSurfacesStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake mpv is unix-only")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "mpv")
	script := "#!/bin/sh\necho 'fatal: missing libfoo.so' >&2\nexit 1\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := mpvExeDir
	mpvExeDir = func() string { return dir }
	defer func() { mpvExeDir = old }()

	t0 := time.Now()
	p, err := Start("http://127.0.0.1:1", nil)
	elapsed := time.Since(t0)
	if p != nil {
		p.Close()
		t.Fatal("Start succeeded against a crashing fake mpv")
	}
	if err == nil {
		t.Fatal("expected error from crashing mpv")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Start waited %v instead of failing fast on mpv exit", elapsed)
	}
	if !strings.Contains(err.Error(), "fatal: missing libfoo.so") {
		t.Fatalf("Start error hid mpv stderr diagnostic: %v", err)
	}
}
