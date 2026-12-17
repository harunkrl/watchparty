package sync

import (
	"errors"
	"sync"
	"testing"
	"time"

	"watchparty/client-go/internal/mpv"
	"watchparty/client-go/internal/room"
)

// p0Clock is a race-free mutable Clock for tests that advance time while
// background workers (continueLoad / runSubAttach) read e.Clock.Now().
type p0Clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *p0Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *p0Clock) Since(t time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now.Sub(t)
}

func (c *p0Clock) set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

// P0-1: remote seek on a live follower must re-anchor e.snap (without touching
// snap.beat) so a poll landing before the next 2s heartbeat neither seeks the
// follower back to the pre-seek position nor opens a spurious resume episode.
func TestP0RemoteSeekUpdatesSnapNoSeekBack(t *testing.T) {
	e, pl, _ := newEngine(false)
	t0 := time.Unix(5000, 0)
	clk := &p0Clock{now: t0}
	e.Clock = clk
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	e.OnMpvp(mpv.State{Pos: ptr(100), Dur: 600, Pause: false})
	e.OnRoom(masterAt(100, false)) // snap.t=100, at=t0, beat=t0
	waitTells(t, e)

	// Forward seek +100s at t0+0.5s, poll at t0+1.0s before next heartbeat
	clk.set(t0.Add(500 * time.Millisecond))
	e.OnRoom(room.Event{Type: "seek", T: 200})
	waitTells(t, e)
	if seeks := pl.seeksSnapshot(); len(seeks) != 1 || seeks[0] != 200 {
		t.Fatalf("forward seek not applied: %v", seeks)
	}
	if !e.snap.beat.Equal(t0) {
		t.Fatalf("seek must not refresh snap.beat (staleness): got %v want %v", e.snap.beat, t0)
	}
	clk.set(t0.Add(time.Second))
	e.OnMpvp(mpv.State{Pos: ptr(200.5), Dur: 600, Pause: false})
	waitTells(t, e)
	if seeks := pl.seeksSnapshot(); len(seeks) != 1 {
		t.Fatalf("follower seeked back after forward remote seek: %v", seeks)
	}

	// Backward seek -150s (exceeds resumeJump=30s) at t0+1.5s, poll at t0+2.0s
	clk.set(t0.Add(1500 * time.Millisecond))
	e.OnRoom(room.Event{Type: "seek", T: 50})
	waitTells(t, e)
	clk.set(t0.Add(2 * time.Second))
	e.OnMpvp(mpv.State{Pos: ptr(50.5), Dur: 600, Pause: false})
	waitTells(t, e)
	if seeks := pl.seeksSnapshot(); len(seeks) != 2 || seeks[1] != 50 {
		t.Fatalf("follower seeked back after backward remote seek: %v", seeks)
	}
	if e.resumed || e.resumeSeen {
		t.Fatalf("backward remote seek opened a spurious resume episode: resumed=%v resumeSeen=%v", e.resumed, e.resumeSeen)
	}
}

// P0-1b: remote seek clamps to [0, dur-1] when dur>0, and does NOT park
// pendingPos when idle (loaded == "").
func TestP0RemoteSeekClampAndIdleGuard(t *testing.T) {
	// Idle lobby: no file loaded -> seek must not stash pendingPos
	idle, _, _ := newEngine(false)
	idle.OnRoom(room.Event{Type: "hello", Now: "a.mkv", Roster: []string{"me"}, Pos: ptr(10), P: false})
	idle.OnRoom(room.Event{Type: "seek", T: 250})
	if idle.pendingPos != nil {
		t.Fatalf("idle lobby stashed pendingPos=%v on remote seek", *idle.pendingPos)
	}

	// Live file with dur=600: seek past EOF clamps to 599, negative clamps to 0
	e, pl, _ := newEngine(false)
	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	e.OnMpvp(mpv.State{Pos: ptr(10), Dur: 600})
	e.OnRoom(room.Event{Type: "seek", T: 9999})
	e.OnRoom(room.Event{Type: "seek", T: -50})
	waitTells(t, e)
	seeks := pl.seeksSnapshot()
	if len(seeks) == 0 || seeks[len(seeks)-1] != 0 {
		// Check clamping individually so tell coalescing cannot hide 599
		t.Fatalf("negative seek did not clamp to 0: %v", seeks)
	}

	e2, pl2, _ := newEngine(false)
	e2.OnRoom(room.Event{Type: "load", Name: "a.mkv"})
	e2.OnMpvp(mpv.State{Pos: ptr(10), Dur: 600})
	e2.OnRoom(room.Event{Type: "seek", T: 9999})
	waitTells(t, e2)
	seeks2 := pl2.seeksSnapshot()
	if len(seeks2) != 1 || seeks2[0] != 599 {
		t.Fatalf("past-EOF remote seek = %v, want [599]", seeks2)
	}
}

// P0-2: master flushing pendingPos on the first Dur>0 poll queues seekTo(pos)
// asynchronously and must NOT broadcast the pre-seek s.Pos (~0) heartbeat on
// that tick, nor post a spurious scrub seek on the next tick once mpv lands.
func TestP0MasterPendingPosFlushSkipsPreSeekHeartbeat(t *testing.T) {
	e, pl, po := newEngine(true)
	t0 := time.Unix(5000, 0)
	clk := &p0Clock{now: t0}
	e.Clock = clk
	e.OnRoom(room.Event{Type: "hello", Now: "a.mkv", Roster: []string{"m", "f"}, Pos: ptr(300), P: false})
	waitTells(t, e)

	// First Dur>0 poll: mpv is still at 0.2s (pre-seek)
	clk.set(t0.Add(2 * time.Second))
	e.OnMpvp(mpv.State{Pos: ptr(0.2), Dur: 600, Pause: false})
	waitTells(t, e)

	if seeks := pl.seeksSnapshot(); len(seeks) != 1 || seeks[0] != 300 {
		t.Fatalf("pendingPos seek not queued: %v", seeks)
	}
	for _, ev := range po.all(t) {
		if ev.Type == "position" {
			t.Fatalf("master broadcast pre-seek position %+v before seek landed", ev)
		}
	}

	// Next poll: mpv landed at 300.5s -> normal heartbeat, NO spurious scrub seek
	clk.set(t0.Add(4 * time.Second))
	e.OnMpvp(mpv.State{Pos: ptr(300.5), Dur: 600, Pause: false})
	evs := po.all(t)
	if n := countType(t, evs, "seek"); n != 0 {
		t.Fatalf("master posted spurious scrub seek after pendingPos landing: %+v", evs)
	}
	if n := countType(t, evs, "position"); n != 1 {
		t.Fatalf("expected 1 post-seek heartbeat, got %+v", evs)
	}
	if evs[0].T != 300.5 || evs[0].File != "a.mkv" {
		t.Fatalf("post-seek heartbeat wrong: %+v", evs[0])
	}
}

// P0-3: every seek and ended post must stamp File so server.js wrongFile
// protects the room against stale-file clients.
func TestP0SeekAndEndedStampFile(t *testing.T) {
	// 1. SeekBy, SeekTo, masterTick scrub, OnMpvEvent("seek"), and master ended
	e, pl, po := newEngine(true)
	e.Clock = anchorClock{now: time.Unix(1000, 0)}
	e.OwnLoad("film.mkv")
	e.mu.Lock()
	e.loadedAt = time.Unix(990, 0) // past loadQuiet
	e.mu.Unlock()
	e.OnMpvp(mpv.State{Pos: ptr(20), Dur: 600})
	e.SeekBy(10)
	e.SeekTo(55)
	// masterTick scrub
	e.OnMpvp(mpv.State{Pos: ptr(60), Dur: 600})
	e.OnMpvp(mpv.State{Pos: ptr(150), Dur: 600}) // jump > SeekScrubThreshold
	// OnMpvEvent("seek")
	pl.setPos(220)
	e.mu.Lock()
	e.seekEcho = false
	e.mu.Unlock()
	e.OnMpvEvent("seek")
	waitScrub(t, e)
	// master EOF ended
	e.OnMpvp(mpv.State{Idle: true})

	evs := po.all(t)
	seeks, endeds := 0, 0
	for _, ev := range evs {
		switch ev.Type {
		case "seek":
			seeks++
			if ev.File != "film.mkv" {
				t.Fatalf("seek missing File stamp: %+v", ev)
			}
		case "ended":
			endeds++
			if ev.File != "film.mkv" {
				t.Fatalf("ended missing File stamp: %+v", ev)
			}
		}
	}
	if seeks < 4 || endeds != 1 {
		t.Fatalf("expected >=4 seeks and 1 ended, got seeks=%d endeds=%d (%+v)", seeks, endeds, evs)
	}

	// 2. ResumeLobby seek carries File: lob.Now
	eLob, _, poLob, _ := lobbyEngine(false)
	eLob.OnRoom(idleHello()) // Now: "a.mkv", Pos: 120
	if !eLob.ResumeLobby() {
		t.Fatal("ResumeLobby failed")
	}
	foundLobbySeek := false
	for _, ev := range poLob.all(t) {
		if ev.Type == "seek" {
			foundLobbySeek = true
			if ev.File != "a.mkv" {
				t.Fatalf("ResumeLobby seek missing File stamp: %+v", ev)
			}
		}
	}
	if !foundLobbySeek {
		t.Fatal("ResumeLobby did not post seek")
	}

	// 3. Follower dead-master ended carries File
	ef, _, pof := newEngine(false)
	t0 := time.Unix(5000, 0)
	clkf := &p0Clock{now: t0}
	ef.Clock = clkf
	ef.OwnLoad("dead.mkv")
	ef.OnRoom(masterAt(100, false))
	clkf.set(t0.Add(10 * time.Second))
	ef.OnMpvp(mpv.State{Idle: true})
	foundFollowerEnded := false
	for _, ev := range pof.all(t) {
		if ev.Type == "ended" {
			foundFollowerEnded = true
			if ev.File != "dead.mkv" {
				t.Fatalf("follower ended missing File stamp: %+v", ev)
			}
		}
	}
	if !foundFollowerEnded {
		t.Fatal("follower did not post ended")
	}
}

// P0-4: Play(name), OwnLoad(name), and startLoad(name) all share
// resetForFileLocked — fixing A3 (/play while paused), C1 (load via postQueue
// + no mutation on StartLoad failure), and startLoad missing lastPause reset.
func TestP0PlayAndOwnLoadResetState(t *testing.T) {
	// 1. Play fails on StartLoad -> zero state mutation, zero posts
	eFail, plFail, poFail, chFail := lobbyEngine(true)
	eFail.OnRoom(idleHello())
	drainLobbyUi(t, chFail)
	plFail.startLoadErr = errors.New("ipc dead")
	if err := eFail.Play("b.mkv"); err == nil {
		t.Fatal("Play succeeded despite StartLoad error")
	}
	if eFail.lobby == nil || eFail.loaded != "" {
		t.Fatalf("failed Play mutated state: lobby=%+v loaded=%q", eFail.lobby, eFail.loaded)
	}
	if evs := poFail.all(t); len(evs) != 0 {
		t.Fatalf("failed Play posted to room: %+v", evs)
	}

	// 2. Paused master with dirty state calls Play("b.mkv") -> clean reset,
	// local unpause + 1x speed, load posted via postQueue, UiState emitted, subs attached
	e, pl, po, ch := lobbyEngine(true)
	e.OnRoom(masterAt(10, false))
	e.OnMpvp(mpv.State{Pos: ptr(10), Dur: 300, Pause: false})
	e.PauseToggle() // paused master: lastPause=true
	waitTells(t, e)
	e.mu.Lock()
	e.resumed = true
	e.resumeSeen = true
	e.resumeTil = time.Unix(9999, 0)
	e.mechPause = true
	e.pausedBy = "bob"
	e.retryTyp = "pause"
	e.speedSet = true
	e.lastSpeed = 1.05
	e.mu.Unlock()
	for len(ch) > 0 {
		<-ch
	}

	if err := e.Play("b.mkv"); err != nil {
		t.Fatalf("Play failed: %v", err)
	}
	waitTells(t, e)
	waitAttach(t, pl, 1)

	if e.loaded != "b.mkv" || e.dur != 0 || e.lastPause || e.localPause ||
		e.resumed || e.resumeSeen || !e.resumeTil.IsZero() ||
		e.mechPause || e.pausedBy != "" || e.retryTyp != "" || e.lobby != nil {
		t.Fatalf("Play did not reset per-file state cleanly: loaded=%q dur=%v lastPause=%v localPause=%v resumed=%v mech=%v by=%q retry=%q",
			e.loaded, e.dur, e.lastPause, e.localPause, e.resumed, e.mechPause, e.pausedBy, e.retryTyp)
	}
	pauses := pl.pausesSnapshot()
	if len(pauses) == 0 || pauses[len(pauses)-1] != false {
		t.Fatalf("Play did not unpause locally: %v", pauses)
	}
	speeds := pl.speedsSnapshot()
	if len(speeds) == 0 || speeds[len(speeds)-1] != 1 {
		t.Fatalf("Play did not reset speed to 1: %v", speeds)
	}
	st := drainLobbyUi(t, ch)
	if st.Lobby != nil || st.Dur != 0 {
		t.Fatalf("Play UiState = %+v, want Lobby=nil Dur=0", st)
	}
	evs := po.all(t)
	if evs[len(evs)-1].Type != "load" || evs[len(evs)-1].Name != "b.mkv" {
		t.Fatalf("Play did not post load via postQueue: %+v", evs)
	}

	// 3. OwnLoad also unpauses and clears lastPause/resumed/retryTyp/pausedBy
	eOwn, plOwn, _ := newEngine(true)
	eOwn.mu.Lock()
	eOwn.lastPause = true
	eOwn.localPause = true
	eOwn.resumed = true
	eOwn.resumeSeen = true
	eOwn.mechPause = true
	eOwn.pausedBy = "alice"
	eOwn.retryTyp = "pause"
	eOwn.mu.Unlock()
	eOwn.OwnLoad("c.mkv")
	waitTells(t, eOwn)
	if eOwn.lastPause || eOwn.localPause || eOwn.resumed || eOwn.resumeSeen || eOwn.mechPause || eOwn.pausedBy != "" || eOwn.retryTyp != "" {
		t.Fatalf("OwnLoad left stale per-file fields: lastPause=%v resumed=%v retry=%q by=%q", eOwn.lastPause, eOwn.resumed, eOwn.retryTyp, eOwn.pausedBy)
	}
	if ps := plOwn.pausesSnapshot(); len(ps) == 0 || ps[len(ps)-1] != false {
		t.Fatalf("OwnLoad did not unpause locally: %v", ps)
	}

	// 4. Remote load on a paused master resets lastPause -> next poll must NOT
	// post a spurious "play" event
	em, _, pom := newEngine(true)
	em.OnMpvp(mpv.State{Pos: ptr(10), Dur: 300, Pause: false})
	em.PauseToggle() // lastPause=true
	waitTells(t, em)
	em.OnRoom(room.Event{Type: "load", Name: "next.mkv"})
	waitTells(t, em)
	em.OnMpvp(mpv.State{Pos: ptr(0.5), Dur: 400, Pause: false})
	if n := countType(t, pom.all(t), "play"); n != 0 {
		t.Fatalf("remote load on paused master posted spurious play: %v", evType(t, pom.all(t)))
	}
}

// P0-5 / R7: UiState.Dur propagates e.dur paired with UiState.File (e.loaded),
// and both update cleanly on file change.
func TestP0UiStateExposesDuration(t *testing.T) {
	e, _, _, ch := lobbyEngine(false)
	e.OwnLoad("a.mkv")
	e.OnMpvp(mpv.State{Pos: ptr(12), Dur: 540, Pause: false})
	st := drainLobbyUi(t, ch)
	if st.Dur != 540 || st.File != "a.mkv" {
		t.Fatalf("UiState = {Dur:%v File:%q}, want {Dur:540 File:\"a.mkv\"}", st.Dur, st.File)
	}
	if err := e.Play("b.mkv"); err != nil {
		t.Fatal(err)
	}
	st2 := drainLobbyUi(t, ch)
	if st2.Dur != 0 || st2.File != "b.mkv" {
		t.Fatalf("UiState after Play = {Dur:%v File:%q}, want {Dur:0 File:\"b.mkv\"}", st2.Dur, st2.File)
	}
}

// P0-6 / R3 (A4): mismatched-file heartbeats outside the lobby must never
// overwrite e.snap with another film's timestamps; a demoted follower adopts
// the room's film once via startLoad, a failed load leaves loaded=="" without
// garbage snap/pendingPos, and an active master does not auto-reload.
func TestP0MismatchedFilePositionOutsideLobby(t *testing.T) {
	// 1. Demoted 2nd master adopts filmB.mkv once and parks T=400 (does not seek filmA)
	e, pl, _ := newEngine(true)
	e.ID = "m2"
	t0 := time.Unix(5000, 0)
	clk := &p0Clock{now: t0}
	e.Clock = clk
	e.OwnLoad("filmA.mkv")
	e.OnMpvp(mpv.State{Pos: ptr(10), Dur: 600, Pause: false})
	e.OnRoom(room.Event{Type: "notice", From: "m2", Text: "two masters: m1 owns the clock"})
	if e.Master {
		t.Fatal("expected demotion")
	}

	clk.set(t0.Add(followerGrace + time.Second))
	e.OnRoom(room.Event{Type: "position", T: 400, P: false, File: "filmB.mkv"})
	if e.loaded != "filmB.mkv" {
		t.Fatalf("demoted follower did not adopt room film: loaded=%q", e.loaded)
	}
	if pl.startLoadCount() != 1 {
		t.Fatalf("expected 1 startLoad for filmB.mkv, got %d", pl.startLoadCount())
	}
	if e.snap != nil {
		t.Fatalf("snap must stay nil until filmB duration arrives: %+v", e.snap)
	}
	if e.pendingPos == nil || *e.pendingPos != 400 {
		t.Fatalf("pendingPos = %v, want 400", e.pendingPos)
	}
	// Repeat heartbeat for filmB.mkv must not reload again
	e.OnRoom(room.Event{Type: "position", T: 402, P: false, File: "filmB.mkv"})
	if pl.startLoadCount() != 1 {
		t.Fatalf("repeat heartbeat reloaded filmB.mkv: startLoads=%d", pl.startLoadCount())
	}

	// 2. Failed startLoad (loaded=="") must not overwrite e.snap or pendingPos
	ef, plf, _ := newEngine(false)
	plf.startLoadErr = errors.New("mpv wedged")
	ef.OnRoom(room.Event{Type: "position", T: 400, P: false, File: "filmB.mkv"})
	if ef.loaded != "" || ef.snap != nil || ef.pendingPos != nil {
		t.Fatalf("failed adopt left dirty state: loaded=%q snap=%+v pendingPos=%v", ef.loaded, ef.snap, ef.pendingPos)
	}

	// 3. Active master ignores mismatched-file heartbeat (no reload, no snap overwrite)
	em, plm, _ := newEngine(true)
	em.OwnLoad("filmA.mkv")
	em.OnRoom(room.Event{Type: "position", T: 400, P: false, File: "filmB.mkv"})
	if em.loaded != "filmA.mkv" || plm.startLoadCount() != 0 || em.snap != nil {
		t.Fatalf("active master reacted to mismatched heartbeat: loaded=%q loads=%d snap=%+v", em.loaded, plm.startLoadCount(), em.snap)
	}
}

// N1: when a follower calls Play("x.mp4"), an in-flight master heartbeat for
// the previous film "y.mp4" arriving within followerGrace must NOT flash the
// follower back to "y.mp4" (nor overwrite e.snap). Once >followerGrace elapses
// (or when loaded==""), a mismatched heartbeat DOES adopt "y.mp4".
func TestP0FollowerPlayNotRevertedByInFlightOldHeartbeat(t *testing.T) {
	e, pl, _ := newEngine(false)
	t0 := time.Unix(5000, 0)
	clk := &p0Clock{now: t0}
	e.Clock = clk

	if err := e.Play("x.mp4"); err != nil {
		t.Fatalf("Play failed: %v", err)
	}
	if pl.startLoadCount() != 1 || e.loaded != "x.mp4" {
		t.Fatalf("precondition failed: loads=%d loaded=%q", pl.startLoadCount(), e.loaded)
	}

	// 1s later (within followerGrace=3s): master's in-flight heartbeat for old film y.mp4
	clk.set(t0.Add(time.Second))
	e.OnRoom(room.Event{Type: "position", T: 50, P: false, File: "y.mp4"})
	if pl.startLoadCount() != 1 || e.loaded != "x.mp4" || e.snap != nil || e.pendingPos != nil {
		t.Fatalf("in-flight old heartbeat reverted follower Play: loads=%d loaded=%q snap=%+v pendingPos=%v",
			pl.startLoadCount(), e.loaded, e.snap, e.pendingPos)
	}

	// Past followerGrace (4s > 3s): room really is on y.mp4 -> follower adopts y.mp4
	clk.set(t0.Add(followerGrace + time.Second))
	e.OnRoom(room.Event{Type: "position", T: 55, P: false, File: "y.mp4"})
	if pl.startLoadCount() != 2 || e.loaded != "y.mp4" {
		t.Fatalf("follower did not adopt y.mp4 after followerGrace: loads=%d loaded=%q", pl.startLoadCount(), e.loaded)
	}
	if e.pendingPos == nil || *e.pendingPos != 55 {
		t.Fatalf("adopted pendingPos = %v, want 55", e.pendingPos)
	}

	// Fresh follower with loaded=="" adopts immediately without waiting for followerGrace
	eEmpty, plEmpty, _ := newEngine(false)
	eEmpty.Clock = &p0Clock{now: t0}
	eEmpty.OnRoom(room.Event{Type: "position", T: 70, P: false, File: "y.mp4"})
	if plEmpty.startLoadCount() != 1 || eEmpty.loaded != "y.mp4" {
		t.Fatalf("empty follower did not adopt y.mp4 immediately: loads=%d loaded=%q", plEmpty.startLoadCount(), eEmpty.loaded)
	}
}

type gatingStartLoadPlayer struct {
	fakePlayer
	entered chan struct{}
	release chan struct{}
}

func (p *gatingStartLoadPlayer) StartLoad(name string) (string, error) {
	close(p.entered)
	<-p.release
	return p.fakePlayer.StartLoad(name)
}

// R6: Play holds e.mu across StartLoad + resetForFileLocked so a concurrent
// OnMpvp cannot observe the old e.loaded paired with the new file's sample.
func TestP0PlayHoldsLockAcrossStartLoad(t *testing.T) {
	pl := &gatingStartLoadPlayer{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	po := &fakePost{}
	e := &Engine{
		Master: true,
		Player: pl,
		Post:   po.post,
		Clock:  RealClock{},
	}
	e.OwnLoad("old.mkv")

	playDone := make(chan error, 1)
	go func() { playDone <- e.Play("new.mkv") }()
	<-pl.entered // inside StartLoad while Play holds e.mu

	pollDone := make(chan struct{})
	go func() {
		// Stamped in the future so SYNC2 does not drop it after resetForFileLocked;
		// if OnMpvp ran before resetForFileLocked, it would post position with File:"old.mkv".
		e.OnMpvp(mpv.State{Pos: ptr(1.0), Dur: 200, At: time.Now().Add(time.Second)})
		close(pollDone)
	}()

	select {
	case <-pollDone:
		t.Fatal("OnMpvp completed while Play was mid-StartLoad (race window open)")
	case <-time.After(80 * time.Millisecond):
	}

	close(pl.release)
	if err := <-playDone; err != nil {
		t.Fatalf("Play failed: %v", err)
	}
	<-pollDone

	for _, ev := range po.all(t) {
		if ev.Type == "position" && ev.File == "old.mkv" {
			t.Fatalf("concurrent OnMpvp posted new sample stamped with old.mkv: %+v", ev)
		}
	}
}

// R9: a failed load post from Play retries once if the file is still loaded,
// stays bounded under persistent outage, and does not retry after a file change.
func TestP0PlayFailedLoadPostRetriesOnce(t *testing.T) {
	// 1. Transient failure: fails once, retry succeeds -> 2 attempts
	var mu sync.Mutex
	var attempts []string
	failRemaining := 1
	e, _, _ := newEngine(true)
	e.Post = func(ev room.Event) error {
		mu.Lock()
		defer mu.Unlock()
		if ev.Type == "load" {
			attempts = append(attempts, ev.Name)
			if failRemaining > 0 {
				failRemaining--
				return errors.New("transient net blip")
			}
		}
		return nil
	}
	if err := e.Play("b.mkv"); err != nil {
		t.Fatal(err)
	}
	waitF10(t, "one-shot load retry", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(attempts) == 2
	})
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	got1 := append([]string(nil), attempts...)
	mu.Unlock()
	if len(got1) != 2 || got1[0] != "b.mkv" || got1[1] != "b.mkv" {
		t.Fatalf("transient retry attempts = %v, want [b.mkv b.mkv]", got1)
	}

	// 2. Persistent outage: bounded at 2 attempts (1 initial + 1 retry), never loops
	mu.Lock()
	attempts = nil
	failRemaining = 100
	mu.Unlock()
	if err := e.Play("c.mkv"); err != nil {
		t.Fatal(err)
	}
	waitF10(t, "bounded load retry", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(attempts) >= 2
	})
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	got2 := append([]string(nil), attempts...)
	mu.Unlock()
	if len(got2) != 2 || got2[0] != "c.mkv" || got2[1] != "c.mkv" {
		t.Fatalf("persistent failure retry not bounded at 2: %v", got2)
	}

	// 3. Stale load failure after switching files does NOT retry the old file
	gate := make(chan struct{})
	mu.Lock()
	attempts = nil
	mu.Unlock()
	e2, _, _ := newEngine(true)
	e2.Post = func(ev room.Event) error {
		if ev.Type == "load" && ev.Name == "old.mkv" {
			<-gate
			mu.Lock()
			attempts = append(attempts, ev.Name)
			mu.Unlock()
			return errors.New("net down")
		}
		mu.Lock()
		attempts = append(attempts, ev.Name)
		mu.Unlock()
		return nil
	}
	if err := e2.Play("old.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := e2.Play("fresh.mkv"); err != nil {
		t.Fatal(err)
	}
	close(gate)
	waitF10(t, "stale load settled", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(attempts) >= 2
	})
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	got3 := append([]string(nil), attempts...)
	mu.Unlock()
	oldCount := 0
	for _, n := range got3 {
		if n == "old.mkv" {
			oldCount++
		}
	}
	if oldCount != 1 {
		t.Fatalf("stale old.mkv load was retried after switching to fresh.mkv: %v", got3)
	}
}

// P0-7: TellsIdle() must not race with lazy tellQueue creation on first tell().
func TestP0TellsIdleConcurrentWithFirstTellRace(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		e, _, _ := newEngine(true)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_ = e.TellsIdle()
			}
		}()
		go func() {
			defer wg.Done()
			e.VolumeUp()
		}()
		wg.Wait()
		waitTells(t, e)
	}
}
