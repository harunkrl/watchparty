package sync

// F1: the sidecar never disappears silently.
//
// The defect (verified twice): the attach was gated on WaitLive's 5s
// budget, so a load that went live later played WITHOUT subtitles — no
// sub-add was ever sent, nothing retried, and the picker/headless paths
// logged NOTHING. The engine now owns the attach: the POLL is the
// backstop (a late file gets its subtitles at the next tick), the claim
// keeps it to ONE attach per file (mpv's sub-add is not idempotent), and
// a failure is visible and retried (fast phase, then a slow phase).

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"watchparty/client-go/internal/mpv"
	"watchparty/client-go/internal/room"
)

// f1Sink is a thread-safe log sink: the attach verdict arrives on its own
// goroutine, so the sink and every read of the lines share a mutex.
type f1Sink struct {
	mu    sync.Mutex
	lines []string
}

func (s *f1Sink) logf(f string, a ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, fmt.Sprintf(f, a...))
}

// count counts the lines that contain want.
func (s *f1Sink) count(want string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, l := range s.lines {
		if strings.Contains(l, want) {
			n++
		}
	}
	return n
}

// wait waits for a line that contains want (the attach logs asynchronously).
func (s *f1Sink) wait(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.count(want) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Fatalf("the line %q never came: %v", want, s.lines)
}

// f1Clock is a MUTABLE fake clock: the slow-phase gate and the log rate
// limit read the ENGINE clock (never time.Now), so the pins drive them.
type f1Clock struct {
	mu    sync.Mutex
	now   time.Time
	since time.Duration
}

func (c *f1Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *f1Clock) Since(time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.since
}

func (c *f1Clock) set(since time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.since = since
}

// waitAttach waits until the fake player recorded want attaches.
func waitAttach(t *testing.T, pl *fakePlayer, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, _ := pl.attachSnapshot(); n >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	n, _ := pl.attachSnapshot()
	t.Fatalf("the attach never landed: %d (want %d)", n, want)
}

// live is a poll sample that says "the file is live": a position and a
// duration (the F1 backstop's condition).
func live(pos float64) mpv.State {
	return mpv.State{Pos: ptr(pos), Dur: 900, At: time.Now()}
}

// U1: the slow-link case. WaitLive gives up (the file opens later), and
// the POLL attaches the sidecar when the file goes live — exactly one
// attach, no matter how many polls arrive.
func TestF1U1LateLiveFileStillGetsItsSubtitles(t *testing.T) {
	e, pl, _ := newEngine(true)
	pl.neverLive = true // the file opens LATE: WaitLive's budget runs out
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	// the file goes live later: a poll sample with a position and a duration
	e.OnMpvp(live(3))
	waitAttach(t, pl, 1)
	e.OnMpvp(live(5))
	e.OnMpvp(live(7))
	time.Sleep(150 * time.Millisecond)
	n, names := pl.attachSnapshot()
	if n != 1 || names[0] != "a.mkv" {
		t.Fatalf("the late file must get exactly ONE attach: %d %v", n, names)
	}
}

// U2: one file, one attach. The WaitLive continuation and the poll
// backstop share the claim: mpv's sub-add is not idempotent, a second add
// would leave a DUPLICATE track.
func TestF1U2OneAttachPerFile(t *testing.T) {
	e, pl, _ := newEngine(true)
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"}) // WaitLive wins -> the continuation attaches
	waitAttach(t, pl, 1)
	for i := 0; i < 5; i++ {
		e.OnMpvp(live(3))
	}
	time.Sleep(150 * time.Millisecond)
	n, names := pl.attachSnapshot()
	if n != 1 || names[0] != "a.mkv" {
		t.Fatalf("one file, one attach: %d %v", n, names)
	}
}

// U3: the picker path. The ui.go/headless private continuations are gone:
// OwnLoad plus the poll hook must still land the sidecar.
func TestF1U3OwnLoadPathStillGetsItsSubtitles(t *testing.T) {
	e, pl, _ := newEngine(true)
	e.OwnLoad("a.mkv") // the picker's own play (ui.go playFile / headless)
	e.OnMpvp(live(3))
	waitAttach(t, pl, 1)
	e.OnMpvp(live(4))
	time.Sleep(150 * time.Millisecond)
	n, names := pl.attachSnapshot()
	if n != 1 || names[0] != "a.mkv" {
		t.Fatalf("the picker path must attach exactly once: %d %v", n, names)
	}
}

// U4: a failed attach is VISIBLE and the claim is released: the pane names
// the file and the reason, and the next poll retries.
func TestF1U4AttachFailureIsVisibleAndRetried(t *testing.T) {
	sink := &f1Sink{}
	e, pl, _ := newEngine(true)
	e.Logf = sink.logf
	pl.subsErr = errors.New("/subs listing failed: connection refused")
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	waitAttach(t, pl, 1)
	sink.wait(t, "subs: /subs listing failed: connection refused (attempt 1/3)")
	if !strings.Contains(sink.lines[len(sink.lines)-1], "a.mkv") && sink.count("a.mkv") == 0 {
		t.Fatalf("the failure must name the file: %v", sink.lines)
	}
	// the claim is released: the next poll retries
	e.OnMpvp(live(3))
	waitAttach(t, pl, 2)
	sink.wait(t, "(attempt 2/3)")
}

// U5: the fast phase is BOUNDED (one attempt per poll, three attempts),
// then the slow phase takes over — a permanent give-up is not allowed
// (that would reopen the very hole this round closes).
func TestF1U5AttachFailureFastPhaseIsBounded(t *testing.T) {
	sink := &f1Sink{}
	e, pl, _ := newEngine(true)
	e.Logf = sink.logf
	pl.subsErr = errors.New("sub-add a.srt failed: mpv: timeout")
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	waitAttach(t, pl, 1)
	for i := 2; i <= subsFastAttempts; i++ {
		e.OnMpvp(live(3))
		waitAttach(t, pl, i)
	}
	sink.wait(t, "(attempt 3/3)")
	// the fast phase is over: the slow phase waits for its turn (the fake
	// clock says two seconds since the last attempt)
	e.OnMpvp(live(4))
	time.Sleep(150 * time.Millisecond)
	if n, _ := pl.attachSnapshot(); n != subsFastAttempts {
		t.Fatalf("the fast phase must stop at %d attempts: %d", subsFastAttempts, n)
	}
}

// U6: the claim belongs to the file. A new file gets its own attach, and a
// FAILED loadfile leaves no claim behind (a later same-file hello can
// still load).
func TestF1U6FileChangeResetsTheClaim(t *testing.T) {
	e, pl, _ := newEngine(true)
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	waitAttach(t, pl, 1)
	e.OnRoom(room.Event{Type: "load", Name: "b.mkv"})
	waitAttach(t, pl, 2)
	n, names := pl.attachSnapshot()
	if n != 2 || names[1] != "b.mkv" {
		t.Fatalf("the new file must get its own attach: %d %v", n, names)
	}
	// a failed loadfile leaves no claim
	pl.startLoadErr = errors.New("loadfile failed")
	e.OnRoom(room.Event{Type: "load", Name: "c.mkv"})
	if e.loaded != "" || e.subsFor != "" {
		t.Fatalf("a failed load must leave no claim: loaded=%q claim=%q", e.loaded, e.subsFor)
	}
	// ...and a later hello for the same file can still load it
	pl.startLoadErr = nil
	e.OnRoom(room.Event{Type: "hello", Now: "c.mkv", Roster: []string{"ada-1", "bob"}})
	waitAttach(t, pl, 3)
	if n, names := pl.attachSnapshot(); n != 3 || names[2] != "c.mkv" {
		t.Fatalf("the reloaded file must get its attach: %d %v", n, names)
	}
}

// U8: the slow phase. After the three fast attempts the attach keeps
// trying — every subsSlowRetry, not every poll — and the pane speaks once
// a minute, not once per retry.
func TestF1U8SlowPhaseRetriesEvery15s(t *testing.T) {
	sink := &f1Sink{}
	clock := &f1Clock{now: time.Unix(1000, 0)}
	pl := &fakePlayer{subsErr: errors.New("/subs listing failed: connection refused")}
	e := &Engine{
		Master: true, ID: "ada-1", Player: pl, Clock: clock,
		Post: func(room.Event) error { return nil },
		Logf: sink.logf,
	}
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	waitAttach(t, pl, 1)
	for i := 2; i <= subsFastAttempts; i++ {
		e.OnMpvp(live(3))
		waitAttach(t, pl, i)
	}
	// the slow phase waits for its turn: 14s since the last attempt is not
	// enough
	clock.set(14 * time.Second)
	e.OnMpvp(live(4))
	time.Sleep(150 * time.Millisecond)
	if n, _ := pl.attachSnapshot(); n != subsFastAttempts {
		t.Fatalf("the slow phase must wait for its turn: %d", n)
	}
	// 15s later: the retry lands and the pane says it keeps trying
	clock.set(15 * time.Second)
	e.OnMpvp(live(5))
	waitAttach(t, pl, subsFastAttempts+1)
	sink.wait(t, "retrying every")
	// the next retry (20s since the last attempt) does NOT tick the pane
	clock.set(20 * time.Second)
	e.OnMpvp(live(6))
	waitAttach(t, pl, subsFastAttempts+2)
	if n := sink.count("retrying every"); n != 1 {
		t.Fatalf("the slow log must be rate-limited to a line a minute: %d", n)
	}
	// a minute later it speaks again
	clock.set(90 * time.Second)
	e.OnMpvp(live(7))
	waitAttach(t, pl, subsFastAttempts+3)
	if n := sink.count("retrying every"); n != 2 {
		t.Fatalf("a minute later the slow log must speak again: %d", n)
	}
}

// U9: a STALE order must never attach the wrong film. continueLoad(A)
// enqueues its attach when A's WaitLive answers; if the room loads B in
// the meantime, A's order is STALE — attaching it would put A's sidecar
// on film B. The claim only ever accepts the LOADED file.
func TestF1U9StaleAttachOrderIsRefused(t *testing.T) {
	wedge := map[string]chan struct{}{
		"a.mkv": make(chan struct{}),
		"b.mkv": make(chan struct{}),
	}
	pl := &fakePlayer{wedgeWaitBy: wedge}
	e := &Engine{
		Master: true, ID: "ada-1", Player: pl, Clock: RealClock{},
		Post: func(room.Event) error { return nil },
	}
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"}) // A's WaitLive blocks
	e.OnRoom(room.Event{Type: "load", Name: "b.mkv"}) // B's WaitLive blocks too
	close(wedge["a.mkv"])                             // A answers FIRST — its order is STALE
	time.Sleep(150 * time.Millisecond)                // ... and is executed
	close(wedge["b.mkv"])                             // B answers now
	waitAttach(t, pl, 1)
	// the stale order lands a moment later: watch for it
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		n, names := pl.attachSnapshot()
		for _, nm := range names {
			if nm == "a.mkv" {
				t.Fatalf("the stale order attached the OLD film: %d %v", n, names)
			}
		}
		if n > 1 {
			t.Fatalf("the stale order attached twice: %d %v", n, names)
		}
		time.Sleep(20 * time.Millisecond)
	}
	n, names := pl.attachSnapshot()
	if n != 1 || names[0] != "b.mkv" {
		t.Fatalf("B must get exactly one attach: %d %v", n, names)
	}
}
