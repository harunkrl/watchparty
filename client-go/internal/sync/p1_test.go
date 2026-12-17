package sync

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"watchparty/client-go/internal/mpv"
	"watchparty/client-go/internal/room"
)

// P1-1a/b: PauseToggle's retryTyp branch updates mirrors consistently (so
// masterTick never double-posts and follower toggles stay aligned), and ANY
// successful pause/play post clears retryTyp even in the opposite direction.
func TestP1RetryStampMirrorsAndOppositeSuccessClear(t *testing.T) {
	// Master: retryTyp="pause" while lastPause=false -> PauseToggle updates
	// lastPause=true so next OnMpvp(Pause:true) does NOT double-post "pause".
	em, _, pom := newEngine(true)
	defer em.Close()
	em.OnMpvp(mpv.State{Pos: ptr(10), Dur: 200, Pause: false})
	em.mu.Lock()
	em.retryTyp = "pause"
	em.lastPause = false
	em.mu.Unlock()

	em.PauseToggle()
	waitTells(t, em)
	em.OnMpvp(mpv.State{Pos: ptr(10), Dur: 200, Pause: true})
	if n := countType(t, pom.all(t), "pause"); n != 1 {
		t.Fatalf("master double-posted pause after retryTyp: got %d (%v)", n, evType(t, pom.all(t)))
	}

	// Snapshot follower: retryTyp="pause" while heartbeat flipped snap.paused=false ->
	// PauseToggle updates snap.paused=true & postedPause=&true, so next press plays.
	ef, _, pof := newEngine(false)
	defer ef.Close()
	ef.OnRoom(masterAt(10, false))
	ef.mu.Lock()
	ef.retryTyp = "pause"
	ef.snap.paused = false
	ef.postedPause = nil
	ef.mu.Unlock()

	ef.PauseToggle() // retries pause, mirrors snap.paused=true
	ef.PauseToggle() // must now resume (play), not repeat pause
	got := evType(t, pof.all(t))
	if len(got) != 2 || got[0] != "pause" || got[1] != "play" {
		t.Fatalf("follower retry mirrors wrong: posted %v, want [pause play]", got)
	}

	// Opposite-direction successful post clears retryTyp:
	// "pause" fails -> retryTyp="pause"; user posts "play" via mpv window and it
	// succeeds -> retryTyp must clear so next PauseToggle posts "pause" normally
	// (test reverse: "play" fails -> retryTyp="play", then "pause" succeeds -> cleared).
	eo, _, _ := newEngine(true)
	defer eo.Close()
	g := &f11Post{fail: true}
	eo.Post = g.post
	eo.OnMpvp(mpv.State{Pos: ptr(10), Dur: 200, Pause: false})
	eo.PauseToggle() // posts "pause", fails -> retryTyp="pause", lastPause=true
	waitRollbackF11(t, eo, g, 1)

	g.mu.Lock()
	g.fail = false
	g.mu.Unlock()
	// Opposite direction ("play") succeeds via mpv window
	eo.OnMpvEvent("unpause")
	waitF10(t, "opposite play clears retryTyp", func() bool {
		eo.mu.Lock()
		defer eo.mu.Unlock()
		return g.triedCount() >= 2 && eo.retryTyp == ""
	})
}

// P1-1c: adoptRoomState clears retryTyp even when adopting a PLAYING room
// (paused == false), and clears stale mechPause/pausedBy.
func TestP1AdoptRoomStateClearsRetryStampWhenPlaying(t *testing.T) {
	e, _, _ := newEngine(false)
	defer e.Close()
	e.OwnLoad("a.mkv")
	e.OnMpvp(mpv.State{Pos: ptr(10), Dur: 300, Pause: false})
	e.mu.Lock()
	e.retryTyp = "pause"
	e.mechPause = true
	e.pausedBy = "bob"
	e.mu.Unlock()

	// Same-file hello with P:false and Pos != nil
	e.OnRoom(room.Event{Type: "hello", Now: "a.mkv", Pos: ptr(15), P: false})
	e.mu.Lock()
	retry, mech, by := e.retryTyp, e.mechPause, e.pausedBy
	e.mu.Unlock()
	if retry != "" || mech || by != "" {
		t.Fatalf("adoptRoomState(P=false) left stale state: retry=%q mech=%v by=%q", retry, mech, by)
	}

	// Same-file hello with P:false and Pos == nil
	e.mu.Lock()
	e.retryTyp = "play"
	e.mu.Unlock()
	e.OnRoom(room.Event{Type: "hello", Now: "a.mkv", P: false})
	e.mu.Lock()
	retry = e.retryTyp
	e.mu.Unlock()
	if retry != "" {
		t.Fatalf("adoptRoomState(nil, P=false) did not clear retryTyp: %q", retry)
	}
}

// P1-2a: a remote human pause clears autoPaused so an in-flight failed
// mechanical stall pause cannot clobber e.snap.paused back to false.
func TestP1RemotePausePreventsFailedStallClobber(t *testing.T) {
	e, _, _ := newEngine(false)
	defer e.Close()
	gate := make(chan struct{})
	g := &f11Post{fail: true, gate: gate}
	e.Post = g.post
	t0 := time.Unix(5000, 0)
	clk := &p0Clock{now: t0}
	e.Clock = clk

	e.OnRoom(masterAt(100, false))
	clk.set(t0.Add(2 * time.Second))
	e.OnMpvp(mpv.State{Pos: ptr(95), Pause: false}) // behind 1
	e.OnMpvp(mpv.State{Pos: ptr(95), Pause: false}) // behind 2 -> stallBlock queues mechanical pause (blocked on gate)
	waitF10(t, "mechanical pause in flight", func() bool { return g.triedCount() == 1 })

	// Concurrent human pause arrives while mechanical pause is still in flight
	e.OnRoom(room.Event{Type: "pause", Nick: "alice", Mechanical: false})
	close(gate) // mechanical pause fails now
	time.Sleep(80 * time.Millisecond)

	e.mu.Lock()
	paused := e.snap != nil && e.snap.paused
	autoPaused := e.autoPaused
	e.mu.Unlock()
	if !paused {
		t.Fatal("failed mechanical pause clobbered concurrent human pause (snap.paused became false)")
	}
	if autoPaused {
		t.Fatal("autoPaused was not cleared by remote human pause")
	}
}

// P1-2b: heartbeat self-heal resuming playback (!e.snap.paused) resets
// autoPaused/mechPause/behind so a missed discrete "play" neither permanently
// disables stall detection nor leaves UiState.Mechanical stuck true.
func TestP1HeartbeatSelfHealResumeReArmsStall(t *testing.T) {
	e, pl, po := newEngine(false)
	defer e.Close()
	ui := make(chan UiState, 16)
	e.Ui = ui
	t0 := time.Unix(5000, 0)
	clk := &p0Clock{now: t0}
	e.Clock = clk

	// First stall -> mechanical pause #1
	e.OnRoom(masterAt(100, false))
	clk.set(t0.Add(2 * time.Second))
	e.OnMpvp(mpv.State{Pos: ptr(95), Pause: false})
	e.OnMpvp(mpv.State{Pos: ptr(95), Pause: false})
	if n := countType(t, po.all(t), "pause"); n != 1 {
		t.Fatalf("first stall pause missing: %v", evType(t, po.all(t)))
	}

	// Discrete "play" is LOST; room resumes via heartbeat P:false while local mpv is paused.
	// Advance past followerGrace so self-heal runs.
	clk.set(t0.Add(6 * time.Second))
	e.OnRoom(masterAt(104, false))
	for len(ui) > 0 {
		<-ui
	}
	e.OnMpvp(mpv.State{Pos: ptr(95), Pause: true}) // self-heal actuates SetPause(false)
	waitTells(t, e)

	pauses := pl.pausesSnapshot()
	if len(pauses) == 0 || pauses[len(pauses)-1] != false {
		t.Fatalf("self-heal did not resume mpv: %v", pauses)
	}
	st := <-ui
	if st.Mechanical {
		t.Fatalf("UiState.Mechanical stayed true after self-heal resume: %+v", st)
	}

	// Second stall after self-heal resume must still fire pause #2!
	clk.set(t0.Add(8 * time.Second))
	e.OnRoom(masterAt(106, false))
	e.OnMpvp(mpv.State{Pos: ptr(95), Pause: false}) // behind 1
	clk.set(t0.Add(10 * time.Second))
	e.OnRoom(masterAt(108, false))
	e.OnMpvp(mpv.State{Pos: ptr(95), Pause: false}) // behind 2 -> stall #2
	if n := countType(t, po.all(t), "pause"); n != 2 {
		t.Fatalf("second stall after self-heal resume did not pause room: got %d (%v)", n, evType(t, po.all(t)))
	}
}

// P1-3a/b: OnMpvEvent("seek") runs settle+Pos off the caller goroutine (A5) so
// seek storms neither block/drop pause events nor spawn unbounded goroutines,
// and a film switch during seekSettle drops stale scrubs via loadGen.
func TestP1OffGoroutineScrubCoalescesAndDropsOnLoadGen(t *testing.T) {
	// 1. Non-blocking even when Player.Pos() is wedged, and pause runs immediately
	pl := &fakePlayer{pos: ptr(45), posBlock: make(chan struct{})}
	po := &fakePost{}
	e := &Engine{
		Master: true,
		Player: pl,
		Post:   po.post,
		Clock:  fakeClock{now: time.Unix(1000, 0), since: 10 * time.Second},
	}
	defer e.Close()
	e.OwnLoad("a.mkv")

	start := time.Now()
	e.OnMpvEvent("seek")
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("OnMpvEvent(seek) blocked caller for %v (A5 regression)", d)
	}
	// Space-bar pause on the same goroutine runs immediately without waiting for seekSettle/Pos
	pStart := time.Now()
	e.OnMpvEvent("pause")
	if d := time.Since(pStart); d > 50*time.Millisecond {
		t.Fatalf("OnMpvEvent(pause) delayed behind seek by %v", d)
	}
	close(pl.posBlock)
	waitScrub(t, e)
	if n := countType(t, po.all(t), "pause"); n != 1 {
		t.Fatalf("pause lost behind wedged scrub: %v", evType(t, po.all(t)))
	}

	// 2. Rapid seek storm coalesces to latest position
	pl2 := &fakePlayer{pos: ptr(10)}
	po2 := &fakePost{}
	e2 := &Engine{
		Master: true,
		Player: pl2,
		Post:   po2.post,
		Clock:  fakeClock{now: time.Unix(1000, 0), since: 10 * time.Second},
	}
	defer e2.Close()
	e2.OwnLoad("a.mkv")
	for i := 1; i <= 10; i++ {
		pl2.setPos(float64(i * 10))
		e2.OnMpvEvent("seek")
	}
	waitScrub(t, e2)
	seeks := 0
	var lastT float64
	for _, ev := range po2.all(t) {
		if ev.Type == "seek" {
			seeks++
			lastT = ev.T
		}
	}
	if seeks != 1 || lastT != 100 {
		t.Fatalf("seek storm did not coalesce to latest (100): count=%d lastT=%v", seeks, lastT)
	}

	// 3. Film switch A -> B -> A during seekSettle increments loadGen and drops stale scrub
	pl3 := &fakePlayer{pos: ptr(80)}
	po3 := &fakePost{}
	e3 := &Engine{
		Master: true,
		Player: pl3,
		Post:   po3.post,
		Clock:  fakeClock{now: time.Unix(1000, 0), since: 10 * time.Second},
	}
	defer e3.Close()
	e3.OwnLoad("a.mkv")
	e3.OnMpvEvent("seek") // gen 1
	e3.OwnLoad("b.mkv")   // gen 2
	e3.OwnLoad("a.mkv")   // gen 3 (same name, newer loadGen!)
	waitScrub(t, e3)
	if n := countType(t, po3.all(t), "seek"); n != 0 {
		t.Fatalf("stale scrub survived A->B->A loadGen change: %+v", po3.all(t))
	}
}

// P1-3c: loadGen guards continueLoad and runSubAttach across A -> B -> A
// reloads so an older generation's late WaitLive or AttachSubs verdict cannot
// touch the newer generation.
func TestP1LoadGenGuardsContinueLoadAndSubAttach(t *testing.T) {
	// continueLoad: gen 1 WaitLive blocks while room loads B then reloads A (gen 3)
	pl := &fakePlayer{wedgeWaitBy: map[string]chan struct{}{
		"a.mkv": make(chan struct{}),
		"b.mkv": make(chan struct{}),
	}}
	e := &Engine{
		Master: true,
		Player: pl,
		Post:   func(room.Event) error { return nil },
		Clock:  RealClock{},
	}
	defer e.Close()

	e.OnRoom(room.Event{Type: "load", Name: "a.mkv"}) // gen 1 (blocked on a.mkv channel)
	e.OnRoom(room.Event{Type: "load", Name: "b.mkv"}) // gen 2 (blocked on b.mkv channel)
	// Swap a.mkv wedge to a separate channel for gen 3? Simpler: OwnLoad("a.mkv")
	// bumps loadGen to 3 without spawning a WaitLive, then releasing gen 1's WaitLive
	// must NOT attach subtitles for gen 3.
	e.OwnLoad("a.mkv") // gen 3
	close(pl.wedgeWaitBy["a.mkv"])
	close(pl.wedgeWaitBy["b.mkv"])
	time.Sleep(100 * time.Millisecond)
	if n, names := pl.attachSnapshot(); n != 0 {
		t.Fatalf("stale gen-1 continueLoad attached subtitles on gen-3 A: %d %v", n, names)
	}

	// runSubAttach: gen 1 AttachSubs blocks and fails while room reloads A->B->A (gen 3);
	// gen 1's stale verdict must NOT stamp subsLastTry or subsDone on gen 3.
	subPl := &blockingAttachPlayer{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		err:     errors.New("stale /subs error"),
	}
	e2 := &Engine{
		Master: true,
		Player: subPl,
		Post:   func(room.Event) error { return nil },
		Clock:  RealClock{},
	}
	defer e2.Close()
	e2.OwnLoad("a.mkv") // gen 1
	e2.OnMpvp(live(3))  // triggers runSubAttach("a.mkv", gen=1)
	<-subPl.entered
	e2.OwnLoad("b.mkv") // gen 2
	e2.OwnLoad("a.mkv") // gen 3 (same name!)
	close(subPl.release)
	waitF10(t, "stale runSubAttach finished", func() bool {
		e2.mu.Lock()
		defer e2.mu.Unlock()
		return !e2.subsBusy
	})
	e2.mu.Lock()
	done, lastTry := e2.subsDone, e2.subsLastTry
	e2.mu.Unlock()
	if done || !lastTry.IsZero() {
		t.Fatalf("stale gen-1 runSubAttach poisoned gen-3 state: done=%v lastTry=%v", done, lastTry)
	}
}

type blockingAttachPlayer struct {
	fakePlayer
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	err     error
}

func (p *blockingAttachPlayer) AttachSubs(name string, deadline time.Time) error {
	p.once.Do(func() { close(p.entered) })
	<-p.release
	return p.err
}

// P1-3d: heldAt uses e.Clock.Now() instead of raw wall time.Now().
func TestP1HeldAtUsesEngineClock(t *testing.T) {
	e, _, po := newEngine(false)
	defer e.Close()
	t0 := time.Unix(5000, 0)
	clk := &p0Clock{now: t0}
	e.Clock = clk
	e.OwnLoad("f.mkv") // loadedAt = t0, actuates play (3s stale box)
	waitTells(t, e)

	clk.set(t0.Add(time.Second))
	e.OnMpvEvent("pause") // inside loadQuiet -> heldAt = t0+1s
	e.mu.Lock()
	heldAt := e.heldAt
	e.mu.Unlock()
	if !heldAt.Equal(t0.Add(time.Second)) {
		t.Fatalf("heldAt = %v, want engine clock %v", heldAt, t0.Add(time.Second))
	}

	// Sample at t0+4s (past 3s actuation box, on fake clock well in the past vs wall time)
	// reconciles cleanly against engine-clock heldAt (t0+1s).
	clk.set(t0.Add(4 * time.Second))
	e.OnMpvp(mpv.State{Pos: ptr(10), Pause: true, Dur: 120, At: t0.Add(4 * time.Second)})
	if got := evType(t, po.all(t)); len(got) != 1 || got[0] != "pause" {
		t.Fatalf("held pause did not reconcile against engine-clock sample: %v", got)
	}
}

// P1-4a: active room events (play/pause/seek) clear a stale idle lobby card
// without mutating the previously published *Lobby, while chatter (chat/notice)
// leaves the lobby intact.
func TestP1LobbyClearedOnActiveRoomEventsNotChatter(t *testing.T) {
	for _, ev := range []room.Event{
		{Type: "play"},
		{Type: "pause", Nick: "bob"},
		{Type: "seek", T: 200},
	} {
		t.Run(ev.Type, func(t *testing.T) {
			e, _, _, ch := lobbyEngine(false)
			defer e.Close()
			e.OnRoom(idleHello())
			pub := drainLobbyUi(t, ch).Lobby
			if pub == nil {
				t.Fatal("precondition: no lobby")
			}

			// Chatter must NOT clear the lobby
			e.OnRoom(room.Event{Type: "chat", Nick: "bob", Text: "hi"})
			e.OnRoom(room.Event{Type: "notice", Text: "info"})
			if e.lobby == nil {
				t.Fatalf("chatter cleared lobby before %s", ev.Type)
			}

			// Active playback event clears the stale lobby card and notifies UI
			e.OnRoom(ev)
			if e.lobby != nil {
				t.Fatalf("remote %s left stale lobby up: %+v", ev.Type, e.lobby)
			}
			st := drainLobbyUi(t, ch)
			if st.Lobby != nil {
				t.Fatalf("clearing lobby on %s did not emit Lobby=nil: %+v", ev.Type, st)
			}
			// Immutable-pointer law: previously published *Lobby untouched
			if pub.Now != "a.mkv" || pub.Pos == nil || *pub.Pos != 120 || !pub.Paused {
				t.Fatalf("published Lobby was mutated: %+v", pub)
			}
		})
	}
}

// P1-4b: postQueue drop log passes "%s" safely (no fmt verb interpretation) and
// Engine.Close() is idempotent and safe before/after worker startup.
func TestP1DropLogFormatSafeAndEngineCloseIdempotent(t *testing.T) {
	logs := &logCap{}
	q := newPostQueue(logs.add)
	for i := 0; i < postQueueMax+2; i++ {
		q.push(room.Event{Type: "weird%s%d"})
	}
	waitF10(t, "format-safe drop log", func() bool {
		return logs.count("weird%s%d") > 0
	})
	logs.mu.Lock()
	for _, ln := range logs.lines {
		if strings.Contains(ln, "MISSING") {
			logs.mu.Unlock()
			t.Fatalf("dropNote was interpreted as a format string: %q", ln)
		}
	}
	logs.mu.Unlock()

	// Close on fresh engine (never spawned workers) + repeated Close
	fresh, _, _ := newEngine(true)
	fresh.Close()
	fresh.Close()

	// Close on active engine with all 3 workers started, then post/tell/scrub are safe no-ops
	active, pl, _ := newEngine(true)
	active.Clock = fakeClock{now: time.Unix(1000, 0), since: 10 * time.Second}
	active.OwnLoad("a.mkv")
	pl.setPos(20)
	active.PauseToggle()
	active.OnMpvEvent("seek")
	waitTells(t, active)
	waitScrub(t, active)
	active.Close()
	active.Close()
	active.PauseToggle()
	active.OnMpvEvent("seek")
	active.VolumeUp()
	if !active.Drain(200 * time.Millisecond) {
		t.Fatal("Drain failed after Close")
	}
}
