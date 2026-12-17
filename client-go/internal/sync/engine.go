// Package sync holds the master/follower sync engine: pure logic, no UI
// dependencies, Clock injected so tests simulate minutes instantly (E4).
package sync

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"watchparty/client-go/internal/mpv"
	"watchparty/client-go/internal/room"
)

const (
	PollSecs           = 2.0 // mpv poll period (master heartbeat cadence)
	Tolerance          = 1.0 // follower drift threshold before re-seek
	SeekScrubThreshold = 3.0 // |pos - last_pos - PollSecs| beyond this = scrub
	volStep            = 5.0 // F5 local volume nudge (ctrl+up/down), percent
)

// postQueueMax bounds the wire backlog (F6-A3): a wedged server must not
// grow the queue without end. Past the bound the oldest item dies — a
// queued position dies before any discrete event (the next heartbeat
// supersedes it anyway).
const postQueueMax = 64

// loadSettle bounds the off-lock half of a file change (F6-A1): how long
// continueLoad waits for mpv to take the file (mirrors mpv.loadWait).
const loadSettle = 5 * time.Second

// F1: the sidecar attach policy. The FAST phase tries every poll tick
// (one attempt each, ~6s in total); after that the SLOW phase keeps
// retrying every subsSlowRetry while the file stays loaded — a server
// restart or a temporary /subs failure must not cost the film its
// subtitles for good (the round's whole point: the sidecar never
// disappears silently). The failure log is rate-limited in the slow phase;
// the fast phase logs every attempt (three lines, bounded).
const (
	subsFastAttempts = 3
	subsSlowRetry    = 15 * time.Second
	subsLogEvery     = time.Minute
	subsAttachBudget = 10 * time.Second // the whole attach's deadline
)

// Smooth-sync band: inside (speedBand, Tolerance] the follower nudges mpv's
// speed instead of issuing a visible seek; the clamp keeps the tempo change
// inaudible (mpv audio-pitch-correction is on by default).
const (
	speedBand = 0.15
	speedAdj  = 0.05
)

// Dual-control gates (v1.4): followers also post discrete events; these
// keep remote-application echoes from re-posting (loop prevention).
const (
	// mpv delivers property-change echoes in ~50ms; 1s headroom covers
	// slow machines. shortcut: if mpv ever lags past 1s, user actions
	// right after remote ones could be swallowed — self-heals via poll.
	actuateQuiet = time.Second
	// master heartbeats land within one POLL_SECS tick; +1s network slack
	followerGrace = time.Duration(PollSecs+1.0) * time.Second
	seekSettle    = 150 * time.Millisecond // let time-pos reach the seek target
	loadQuiet     = 5 * time.Second        // no seek posts right after a load: mpv's head-of-file event is machinery, not a scrub
)

// Stall detection (R1): a follower persistently behind the live position
// is starving — typically a WAN link below the file's bitrate. A healthy
// player converges one tick after a catch-up seek; one that lands behind
// again on the very next tick is not playing at all. Two consecutive
// behind-live ticks trigger; mpv's paused-for-cache flag counts instantly
// but rarely fires while the seek loop keeps churning the cache (live
// measurement: .pi-state/wan-baseline.md).
const stallTicks = 2 // consecutive behind-live polls before a stall

// staleAge: a follower whose snapshot is older than this is no longer
// hearing the master's heartbeat — the room may be gone (or the master's
// SSE died). The UI says so instead of showing a confident drift.
const staleAge = 6 * time.Second

// Batch C (m2-S1, m2-S2): the stall detector may only fire against a
// LIVE master, and a resume is not a starvation.
//   - resumeJump: a drift this big means we were away (sleep, suspend, a
//     long outage), not that the room is starving. The follower re-seeks
//     once and never pauses the room for it.
//   - resumeBound: how long the resume episode may last. The episode
//     follows the CACHE (M2-b): while mpv is still filling there is no
//     seek storm and no room pause, and it ends as soon as the follower
//     converges. The bound is the honest backstop: a resume that never
//     converges must still reach the normal stall logic, or a broken link
//     would be pause-proof forever.
//     shortcut: a fixed 2 minutes — a refill slower than that is treated
//     as real starvation (raise it if the WAN baseline says otherwise).
const (
	resumeJump = 30.0
	// resumeBound: the honest backstop for a resume episode (M2-b).
	resumeBound = 120 * time.Second
	// endedRetry: how many polls between two 'ended' posts from a
	// follower whose master is dead. The server accepts the post only
	// for an ownerless room and releases the dead master's claim on its
	// own schedule (CLAIM_FRESH_MS) — the client learns of the death
	// earlier (staleAge) — so the post is repeated until the room takes
	// it. The episode ends when the room answers.
	endedRetry = 5
)

// Clock is the engine's time source; fake it in tests.
type Clock interface {
	Now() time.Time
	Since(time.Time) time.Duration
}

type RealClock struct{}

func (RealClock) Now() time.Time                  { return time.Now() }
func (RealClock) Since(t time.Time) time.Duration { return time.Since(t) }

// Player is the engine's view of mpv; *mpv.Player satisfies it.
type Player interface {
	// F6-A1: the load chain is split — StartLoad is the ONLY load step
	// allowed under the engine lock (a bounded tell); the wait for the file
	// to go live and the subtitle attach continue off it (guaranteed-signal
	// re-poll, never the drop-on-full events channel).
	StartLoad(name string) (string, error)
	WaitLive(name string, deadline time.Time) bool
	// F1: the attach REPORTS its failure (the /subs probe, a rejected
	// sub-add) and honours ONE deadline for the whole run.
	AttachSubs(name string, deadline time.Time) error
	// F10 C4 (A10 W2-03): the /sub attach rides the personal tell lane —
	// never a raw write on the caller's thread.
	AttachSub(name string) error
	SetPause(paused bool) error
	Seek(t float64) error
	Speed(f float64) error
	ShowText(text string, ms int) error
	Pos() (float64, bool)
	// F5 local audio keys: nudge volume / cycle mute. The engine never
	// posts these — audio belongs to the viewer's ears, not the room.
	SetVolume(delta float64) error
	ToggleMute() error
	// v1.8.0: LOCAL subtitle timing — same personal law as volume. The
	// nudge is mpv's relative add (read-add-set inside mpv), the set pins
	// the absolute value; both are tell-only. The hint is the template mpv
	// expands itself (F8: it rides the tell worker like every other write).
	AddSubDelay(delta float64) error
	SetSubDelay(v float64) error
	ShowSubDelayHint() error
}

// UiState feeds the M4 status bar (drift etc); non-blocking send, dropped
// when nobody consumes yet.
type UiState struct {
	Drift    float64  // follower pos - master expected, seconds
	Pos      *float64 // local playback position (master: own, follower: own)
	Dur      float64  // locally known media duration, seconds (0 = unknown)
	File     string   // currently loaded file name (pairs Dur with its film)
	Paused   bool
	Cache    float64 // seconds of read-ahead buffered (demuxer-cache-time)
	Volume   float64 // audio volume percent (display only)
	Muted    bool    // mpv mute flag (display only)
	Stale    bool    // follower: the master's heartbeat is older than staleAge
	PausedBy string  // who paused the room ("" = our own action or unknown)
	// Mechanical marks a pause the room did not ask for: a stall the
	// follower detected on its own link. It names no human (m2-S2).
	Mechanical bool
	Sub        string // language of the active subtitle track (personal only)
	Layout     string // audio channel layout ("stereo"; "" = unknown)
	// Room reports that a room snapshot exists (we are syncing to a
	// master). F9 R1: without it the drift chip would fabricate "+0.0s"
	// for a lone follower; the honest alone-indicator drives off it.
	Room bool
	// Lobby is the L1 last-watched state: non-nil while an idle room's
	// hello was held back instead of auto-loading (nil = no card).
	Lobby *Lobby
}

// Lobby is the file an idle room left behind (L1 §1): the engine held it
// back instead of auto-loading; the UI renders it as the resume card.
type Lobby struct {
	Now    string   // the room's file name (raw, as the server knows it)
	Pos    *float64 // the room's position (nil = the room had none — F9 CASE B)
	Paused bool     // the room's pause flag at hello time
}

type Engine struct {
	Master bool
	ID     string // our client id: a notice naming it demotes a second master
	Player Player
	Post   func(room.Event) error
	Clock  Clock
	Ui     chan<- UiState
	Logf   func(format string, args ...any) // nil = discard

	postOnce sync.Once                 // the post worker starts with the first event
	posts    *postQueue                // the events waiting for the network (ISSUE-6)
	postsPtr atomic.Pointer[postQueue] // atomic mirror for race-free Drain/Close

	tellOnce sync.Once                 // the tell worker starts with the first tell (F8)
	tells    atomic.Pointer[tellQueue] // the mpv writes waiting for the player (F8); atomic for lock-free TellsIdle

	scrubOnce sync.Once                  // the off-goroutine scrub worker starts on first user seek (A5)
	scrubs    atomic.Pointer[scrubQueue] // coalesced latest-wins scrub settle worker

	closeOnce sync.Once
	closed    atomic.Bool

	lastPos   *float64
	lastPause bool
	muted     bool     // last polled mpv mute flag: the mute log names the state we expect
	polledPos *float64 // last polled mpv position: SeekBy's target without an IPC round trip (F6-A2)
	// localPause is the follower-LOCAL pause truth (the poll mirror): a
	// lone follower's ctrl+space toggles against it, because lastPause
	// only tracks ROOM events and is frozen false when no master exists.
	localPause bool
	// F10 C1 (A10 W2-01+M2-09): a pause/unpause claimed inside the load's
	// machinery window, awaiting a poll that proves mpv's real state.
	// Match = a genuine user action, posted; mismatch = loadfile noise,
	// discarded. heldAt is WALL time (mpv.State.At is wall-stamped).
	heldPause *bool
	heldAt    time.Time
	wasActive bool
	pausedBy  string    // who paused the room (the relay's nick); "" = our own action
	snap      *snapshot // follower: latest master position heartbeat

	loaded      string    // file our mpv is playing ("" = none; set on successful load)
	loadedAt    time.Time // when mpv took the file: post-load seek posts are noise
	loadGen     uint64    // monotonic file-load generation: invalidates stale async loads/subs/scrubs
	loadRetried bool      // R9: one-shot retry guard for a failed load post on the current file
	behind      int       // follower: consecutive polls behind live (starvation signal)
	autoPaused  bool      // follower: WE paused the room over a stall
	resumed     bool      // follower: a resume episode is OPEN (the cache is refilling)
	resumeSeen  bool      // follower: a resume-sized jump is still unresolved (no NEW episode until it converges)
	resumeTil   time.Time // follower: the resume episode ends here (the honest bound)
	mechPause   bool      // the room is paused for a MECHANICAL reason (a stall), not a human's
	endedAt     time.Time // follower: when we last posted 'ended' for the current file

	lobby *Lobby // L1: the last-watched state while the room is idle (nil = no card)

	// F1: the sidecar attach claim. The engine owns the attach for the file
	// it loaded: the claim is taken under e.mu, the attach runs OFF the
	// lock, and the POLL is the backstop — a load that goes live late (a
	// slow link) still gets its subtitles.
	subsFor      string    // the file the claim belongs to ("" = no claim)
	subsDone     bool      // the sidecar is attached: no more tries for this file
	subsBusy     bool      // an attach is in flight for subsFor
	subsAttempts int       // the attempts spent for subsFor (the fast phase caps at subsFastAttempts)
	subsLastTry  time.Time // the last attempt (the slow phase's gate)
	subsLastLog  time.Time // the last SLOW-phase failure log (the rate limit)

	dur          float64  // the locally known media duration (0 = unknown yet)
	pendingPos   *float64 // a hello position waiting for the duration to clamp it
	pendingPause bool     // the paused flag that came with the pending position

	lastActuate  time.Time // last programmatic SetPause/Seek (echo gate)
	actuatePause *bool     // pause state that actuation set (nil = seek); an
	// mpv event is only an echo when it matches this — the user pressing
	// space right after a remote apply must never be swallowed
	actuatePending bool // F11 C3 (A11-F3): a pause actuation tell is IN FLIGHT —
	// set at enqueue, cleared when the tell worker completes it. The
	// reconcile skips while this is set: a poll racing a pending actuation
	// is not the true local state, whatever the clock says.
	retryTyp string // F11 C1 r2 (master-2 design): the failed direction —
	// the next press re-posts THIS, whatever the mirrors say
	lastPost time.Time // last follower discrete post (grace window)
	// postedPause is the pause state this follower posted and the room has
	// not confirmed yet. A heartbeat that was already in flight overwrites
	// the snapshot mirror (snap.paused), so this pending state is what
	// keeps a late echo of our own apply from posting the same state twice.
	postedPause *bool

	speedSet  bool    // a Speed value has been sent (0.0 is a valid speed)
	lastSpeed float64 // current tempo nudge; cache avoids IPC spam per tick

	seekEcho   bool      // one mpv seek event per programmatic seek is ours (echo)
	lastSeekAt time.Time // when the programmatic seek was issued (echo expiry)

	mu sync.Mutex // guards engine state: poll + mpv-event + SSE goroutines
}

type snapshot struct {
	t      float64
	paused bool
	at     time.Time // when the snapshot was anchored (drift math; re-anchored on resume)
	beat   time.Time // when the last heartbeat arrived (the stale check uses this)
}

func (e *Engine) logf(format string, args ...any) {
	if e.Logf != nil {
		e.Logf(format, args...)
	}
}

// ResumeLobby resumes the file the lobby gate held back (L1 §3). The
// handoff rides the EXISTING machinery, no new mechanism:
//   - post load: other idle clients load through the existing load handler;
//   - post pause ONLY when the room was paused (ruling #86a): the server's
//     load handler resets state.paused (F10 S5) and nulls state.pos, so
//     the room must hear load->pause IN ORDER (postQueue FIFO) before
//     anyone adopts — or the next joiner plays into a paused film;
//   - startLoad(lobby.Now) clears the lobby (§4 choke point) and claims
//     loaded synchronously (a self-echo of our own load post would die on
//     ev.Name != e.loaded — and room.Stream drops own echoes anyway);
//   - adopt through the SAME hello block (adoptRoomState): dur==0 right
//     after startLoad, so the position rides the pendingPos flush (the F1
//     clamp) and a paused lobby re-pauses via CASE B;
//   - post seek(pos) IMMEDIATELY, in the wire order (L1b G3, #86c): the
//     G1 park makes it safe for a co-resident peer whose file is still
//     loading (the seek parks there and flushes when its duration
//     arrives), and our own echo never comes back (room.Stream drops
//     From==ID). The server's pos warms before anyone's file is live —
//     without the post the next joiner lands at 0:00. Uniform for master
//     and follower; no WaitLive deferral, no timeout log to overclaim
//     (G4a closed by removal).
//
// Returns false when there is no lobby — the caller refuses visibly.
func (e *Engine) ResumeLobby() bool {
	e.mu.Lock()
	lob := e.lobby
	if lob == nil {
		e.mu.Unlock()
		return false
	}
	e.post1(room.Event{Type: "load", Name: lob.Now})
	if lob.Paused {
		e.postDiscrete(room.Event{Type: "pause"}) // honest "> pause" log; the room hears OUR pause
	}
	if lob.Pos != nil {
		e.postDiscrete(room.Event{Type: "seek", T: *lob.Pos, File: lob.Now}) // see G3 above
	}
	e.startLoad(lob.Now)
	e.adoptRoomState(lob.Pos, lob.Paused)
	e.emitUi(mpv.State{Idle: true}, 0) // the card dies NOW, not at the next poll
	e.mu.Unlock()
	return true
}

// post1 hands the event to the post worker: the CALLER must never wait
// for the network. The UI thread called the engine synchronously, and a
// dead server froze the whole interface for the 5s POST timeout
// (ISSUE-6, F4). The worker keeps the order (one queue, one worker) and
// the room's state never waits for us.
func (e *Engine) post1(ev room.Event) error {
	if e.Post == nil || e.closed.Load() {
		return nil
	}
	e.postOnce.Do(func() {
		q := newPostQueue(e.logf)
		e.posts = q
		e.postsPtr.Store(q)
		if e.closed.Load() {
			q.close()
		}
		go e.postLoop(q)
	})
	e.postsPtr.Load().push(ev)
	return nil
}

// postLoop is the post worker: it owns the network for the engine.
func (e *Engine) postLoop(q *postQueue) {
	for {
		ev, ok := q.pop()
		if !ok {
			return
		}
		if err := e.Post(ev); err != nil {
			e.logf("post: %s", err)
			e.onPostFailed(ev, err)
		} else if ev.Type == "pause" || ev.Type == "play" {
			// F11 C1 / P1: any pause or play that reached the room supersedes
			// an earlier failed toggle's retry stamp (even opposite direction).
			e.mu.Lock()
			e.retryTyp = ""
			e.mu.Unlock()
		}
		q.done()
	}
}

// onPostFailed reacts to an event that did not land. The stall pause
// rides the same starving link that caused the stall — so a failure is
// the EXPECTED one there: re-arm, or the follower never seeks again and
// never pauses the room: it would stay behind forever while the room
// plays on (W3).
func (e *Engine) onPostFailed(ev room.Event, postErr error) {
	if ev.Type == "load" {
		// R9: a transient POST failure right after Play() would leave local
		// playback on the new film while the server stays on the old one.
		// Retry once if this file is still loaded; bounded by loadRetried
		// (reset on file change) so an outage never loops infinitely.
		e.mu.Lock()
		retry := ev.Name != "" && e.loaded == ev.Name && !e.loadRetried
		if retry {
			e.loadRetried = true
			e.post1(room.Event{Type: "load", Name: ev.Name})
		}
		e.mu.Unlock()
		if retry {
			e.logf("room: load %s failed (%v) — retrying once", ev.Name, postErr)
		} else {
			e.logf("room: load %s never reached the room (%v)", ev.Name, postErr)
		}
		return
	}
	if (ev.Type == "pause" || ev.Type == "play") && !ev.Mechanical {
		// F11 C1 (A11-F1, master-2's design): STAMP the failed direction —
		// the next press re-posts exactly that, whatever any mirror says.
		// Nothing is restored and nothing is actuated: v1.9.2-F11v1's restore
		// was itself a new mpv echo source (its echo past actuateQuiet posted
		// a stray play — probe-proven) and clobbered a concurrent room pause
		// by rewriting snap.paused with a pre-toggle value. The mpv keeps the
		// user's pressed state; a snapshot follower's self-heal converges it
		// to the room's truth within a tick, and the retry stamp carries the
		// intent to the room. (M2-05's stickiness is dead: the next press
		// always posts.)
		e.mu.Lock()
		e.retryTyp = ev.Type
		e.mu.Unlock()
		e.OSDShow(fmt.Sprintf("the %s didn't reach the room — try again", ev.Type), 3000)
		e.logf("room: the %s never reached the room (%v) — try again", ev.Type, postErr)
	}
	if ev.Type != "pause" || !ev.Mechanical {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.autoPaused {
		return // already re-armed or superseded: the state is not ours
	}
	if e.snap != nil && !e.snap.paused {
		return // the room moved on: do not clear a newer state
	}
	e.autoPaused = false
	if e.snap != nil {
		e.snap.paused = false
	}
	e.mechPause = false
}

// postQueue is a bounded FIFO of events waiting for the network. It
// never blocks its producer; when an outage piles more than postQueueMax
// events, the oldest PENDING item dies — loudly, since F10 (A10 W2-02):
// a silently lost pause/load is a room state the human never hears about.
type postQueue struct {
	mu      sync.Mutex
	items   []room.Event
	busy    bool // a post is in flight
	closed  bool
	sig     chan struct{}
	closeCh chan struct{}
	logf    func(format string, a ...any) // the engine's system pane (F10/W2-02)
}

func newPostQueue(logf func(format string, a ...any)) *postQueue {
	return &postQueue{
		sig:     make(chan struct{}, 1),
		closeCh: make(chan struct{}),
		logf:    logf,
	}
}

// push appends an event and wakes the worker.
// F6-A3: a queued position is superseded by any newer one — the heartbeat
// flood collapses to exactly the latest position, landed at the TAIL so
// the discrete events (seeks/pauses, which keep their order) execute
// first. A pure discrete flood clamps at postQueueMax: the oldest
// PENDING item dies (the IN-FLIGHT one is exempt — the worker already
// owns it), and a coalesced position therefore SURVIVES while a discrete
// is the casualty. F10 (A10 W2-02): the drop is logged, not silent.
func (q *postQueue) push(ev room.Event) {
	var dropNote string
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	if ev.Type == "position" {
		// F6-A3: the heartbeat flood collapses to the LATEST position,
		// landed at the tail (after the discrete events, which keep their
		// order)
		keep := q.items[:0]
		for _, it := range q.items {
			if it.Type != "position" {
				keep = append(keep, it)
			}
		}
		q.items = append(keep, ev)
	} else {
		q.items = append(q.items, ev)
	}
	for len(q.items) > postQueueMax {
		dropped := q.items[0]
		q.items = q.items[1:] // F6-A3: the oldest dies; the coalesced tail
		// position only reaches here once 64 newer events made it stale
		dropNote = fmt.Sprintf("post: queue overflow dropped the oldest %s (cap %d) — it may never reach the room", dropped.Type, postQueueMax)
	}
	q.mu.Unlock()
	// F11 C5 (A11-F7): the log leaves the critical section, DETACHED — the
	// headless logf is fmt.Printf and a full stdout pipe used to stall
	// e.mu through OnMpvEvent→postDiscrete→push while the write blocked.
	// Drops are bounded (≤1 per push), so the detached goroutines are too.
	if dropNote != "" && q.logf != nil {
		go q.logf("%s", dropNote)
	}
	select {
	case q.sig <- struct{}{}:
	default:
	}
}

// pop takes the next event, waiting for one to arrive or the queue to close.
func (q *postQueue) pop() (room.Event, bool) {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return room.Event{}, false
		}
		if len(q.items) > 0 {
			ev := q.items[0]
			q.items = q.items[1:]
			q.busy = true
			q.mu.Unlock()
			return ev, true
		}
		q.mu.Unlock()
		select {
		case <-q.sig:
		case <-q.closeCh:
			return room.Event{}, false
		}
	}
}

func (q *postQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.closeCh)
	}
	q.mu.Unlock()
}

// done marks the in-flight post as finished.
func (q *postQueue) done() {
	q.mu.Lock()
	q.busy = false
	q.mu.Unlock()
}

// idle reports that nothing is queued and nothing is in flight.
func (q *postQueue) idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) == 0 && !q.busy
}

// pending counts the events that are queued or in flight.
func (q *postQueue) pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := len(q.items)
	if q.busy {
		n++
	}
	return n
}

// Drain waits until the queued events are on the wire, bounded by the
// timeout: a hung network must not lock the exit. It reports whether the
// queue drained; a lost event is logged — the human must know that the
// last action did not reach the room (the master ruling: DRAIN).
func (e *Engine) Drain(timeout time.Duration) bool {
	q := e.postsPtr.Load()
	if q == nil {
		return true
	}
	deadline := time.Now().Add(timeout)
	for {
		if q.idle() {
			return true
		}
		if time.Now().After(deadline) {
			e.logf("post: %d event(s) lost — the room did not answer", q.pending())
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Close shuts down the engine's internal worker goroutines (postLoop,
// tellLoop, scrubLoop). Safe to call multiple times or never.
func (e *Engine) Close() {
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		if q := e.postsPtr.Load(); q != nil {
			q.close()
		}
		if q := e.tells.Load(); q != nil {
			q.close()
		}
		if q := e.scrubs.Load(); q != nil {
			q.close()
		}
	})
}

// tellKind splits the mpv tells into the two F8 classes:
//   - room-synced (pause/seek/speed): coalesce to the LATEST, never drop
//     (a lost pause is a lost room state — the postQueue F6-A3 precedent)
//   - personal (volume/mute/subdelay/OSD): local-only surfaces, bounded
//     drop-oldest with a rate-limited log line; never posted to the room
type tellKind uint8

const (
	tellPause tellKind = iota
	tellSeek
	tellSpeed
	// F1: the automatic sidecar attach rides the SYNCED class: it is never
	// dropped (the personal drop-oldest cannot touch it) and it coalesces
	// to the latest (only the current file's attach matters).
	tellSubAttachAll
	tellVolume
	tellMute
	tellSubDelay
	tellOSDText
	tellOSDHint
	tellSubAttach // F10 C4: the /sub attach rides the personal lane (W2-03)
)

func (k tellKind) String() string {
	switch k {
	case tellPause:
		return "pause"
	case tellSeek:
		return "seek"
	case tellSpeed:
		return "speed"
	case tellSubAttachAll:
		return "sub-attach-all"
	case tellVolume:
		return "volume"
	case tellMute:
		return "mute"
	case tellSubDelay:
		return "subdelay"
	case tellOSDText:
		return "osd"
	case tellOSDHint:
		return "osd-hint"
	case tellSubAttach:
		return "sub-attach"
	}
	return "tell"
}

type tell struct {
	kind tellKind
	b    bool    // pause state
	f    float64 // seek target / speed / volume delta / subdelay value
	ms   int     // OSD show duration
	s    string  // OSD text
	add  bool    // subdelay: relative add (true) vs absolute set (false)
}

// tellQueue is the mpv side of the F8 contract: ONE writer goroutine owns
// every pipe write, so no interactive path (hotkey in the UI thread, room
// event in the dispatcher, self-heal in the poll tick) ever holds e.mu
// across a write (ISSUE-6 residual closed; measured: alt+up froze the TUI
// 4.02s on a wedged player — A8 worker2-raw B1.1).
const (
	tellPersonalCap = 8 // four keypresses × (action tell + OSD hint): a tighter
	// cap drops tells on the HEALTHY fast path (3 keys = 6 tells beat the
	// writer; vol+5 was dropped — F8 probe). A wedged writer still
	// overflows and drops oldest, logged.
	tellDropLogEvery = time.Second // the drop log rate limit (a held key must not spam)
)

type tellQueue struct {
	mu      sync.Mutex
	items   []tell
	sig     chan struct{}
	closeCh chan struct{}
	busy    bool // a tell is executing (the writer owns the pipe for it)
	closed  bool
	lastLog time.Time // last drop-log emission (rate limit)
}

func newTellQueue() *tellQueue {
	return &tellQueue{
		sig:     make(chan struct{}, 1),
		closeCh: make(chan struct{}),
	}
}

// push enqueues one tell. Returns true when a drop should be logged now
// (rate-limited inside: the caller's logf stays off the hot path).
func (q *tellQueue) push(t tell) bool {
	logDrop := false
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	switch t.kind {
	case tellPause, tellSeek, tellSpeed, tellSubAttachAll:
		// coalesce-to-latest, landed at the tail: the newest of the kind
		// wins, the other kinds keep their relative order (F6-A3 precedent)
		keep := q.items[:0]
		for _, it := range q.items {
			if it.kind != t.kind {
				keep = append(keep, it)
			}
		}
		q.items = append(keep, t)
	default:
		q.items = append(q.items, t)
		dropped := false
		for q.personalLocked() > tellPersonalCap {
			q.dropOldestPersonalLocked()
			dropped = true
		}
		if dropped && time.Since(q.lastLog) >= tellDropLogEvery {
			q.lastLog = time.Now()
			logDrop = true
		}
	}
	// no absolute-cap loop: the synced kinds coalesce to <=3 items and the
	// personal kinds cap at tellPersonalCap, so the queue can never hold
	// more than 11 items (3 synced + 8 personal) — a pause/seek can NEVER
	// be dropped from the head.
	q.mu.Unlock()
	select {
	case q.sig <- struct{}{}:
	default:
	}
	return logDrop
}

// hasKind reports whether a tell of this kind is still QUEUED (not yet
// popped). F11 C3: the pause gate recomputes its pending flag from this —
// the queue is the authority, so a coalesced pair cannot leak a counter.
func (q *tellQueue) hasKind(k tellKind) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range q.items {
		if it.kind == k {
			return true
		}
	}
	return false
}

func (q *tellQueue) personalLocked() int {
	n := 0
	for _, it := range q.items {
		if it.kind >= tellVolume {
			n++
		}
	}
	return n
}

func (q *tellQueue) dropOldestPersonalLocked() {
	for i, it := range q.items {
		if it.kind >= tellVolume {
			q.items = append(q.items[:i], q.items[i+1:]...)
			return
		}
	}
}

// pop takes the next tell, waiting for one to arrive or the queue to close.
// The busy flag is set for the execution window so idle() is a true drain signal.
func (q *tellQueue) pop() (tell, bool) {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return tell{}, false
		}
		if len(q.items) > 0 {
			t := q.items[0]
			q.items = q.items[1:]
			q.busy = true
			q.mu.Unlock()
			return t, true
		}
		q.mu.Unlock()
		select {
		case <-q.sig:
		case <-q.closeCh:
			return tell{}, false
		}
	}
}

func (q *tellQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.closeCh)
	}
	q.mu.Unlock()
}

// done marks the in-flight tell as finished.
func (q *tellQueue) done() {
	q.mu.Lock()
	q.busy = false
	q.mu.Unlock()
}

// idle reports that nothing is queued or executing. A test/exit sync
// point — the interactive paths NEVER wait here (the F8 contract).
func (q *tellQueue) idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) == 0 && !q.busy
}

// tell queues one mpv write for the single tell worker. NO caller waits
// on the pipe here: the hotkey paths run in the UI thread, the room
// dispatcher fans SSE out, the poll tick self-heals — none of them may
// hold e.mu across a write (the F8 law). Safe from any goroutine.
func (e *Engine) tell(t tell) {
	if e.closed.Load() {
		return
	}
	e.tellOnce.Do(func() {
		q := newTellQueue()
		e.tells.Store(q)
		if e.closed.Load() {
			q.close()
		}
		go e.tellLoop(q)
	})
	if e.tells.Load().push(t) {
		e.logf("mpv: %s tell dropped — the player stopped reading (personal, next keypress wins)", t.kind)
	}
}

// tellLoop is the single writer: it owns the pipe outside the engine lock
// and the UI thread. A wedged write costs the worker its 2s deadline
// (player.go writeLocked), never a keypress or the room.
func (e *Engine) tellLoop(q *tellQueue) {
	for {
		t, ok := q.pop()
		if !ok {
			return
		}
		e.execTell(q, t)
		q.done()
	}
}

// TellsIdle reports that the tell worker has executed everything queued
// so far. Test/exit sync point ONLY — a hotkey, a room event, or the poll
// tick must never wait on the writer (the F8 law); the UI thread in
// particular never touches this.
func (e *Engine) TellsIdle() bool {
	q := e.tells.Load()
	if q == nil {
		return true
	}
	return q.idle()
}

type scrubReq struct {
	master  bool
	hasSnap bool
	gen     uint64
}

// scrubQueue coalesces pushed mpv "seek" events onto a single off-goroutine
// worker (A5): OnMpvEvent returns immediately so seek storms never delay or
// drop space-bar pause events on player.Events(), and rapid scrubs coalesce
// to the latest request without spawning unbounded goroutines.
type scrubQueue struct {
	mu      sync.Mutex
	pending *scrubReq
	busy    bool
	closed  bool
	sig     chan struct{}
	closeCh chan struct{}
}

func newScrubQueue() *scrubQueue {
	return &scrubQueue{
		sig:     make(chan struct{}, 1),
		closeCh: make(chan struct{}),
	}
}

func (q *scrubQueue) push(req scrubReq) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	r := req
	q.pending = &r
	q.mu.Unlock()
	select {
	case q.sig <- struct{}{}:
	default:
	}
}

func (q *scrubQueue) pop() (scrubReq, bool) {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return scrubReq{}, false
		}
		if q.pending != nil {
			r := *q.pending
			q.pending = nil
			q.busy = true
			q.mu.Unlock()
			return r, true
		}
		q.mu.Unlock()
		select {
		case <-q.sig:
		case <-q.closeCh:
			return scrubReq{}, false
		}
	}
}

func (q *scrubQueue) takePending() (scrubReq, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		return scrubReq{}, false
	}
	r := *q.pending
	q.pending = nil
	return r, true
}

func (q *scrubQueue) done() {
	q.mu.Lock()
	q.busy = false
	q.mu.Unlock()
}

func (q *scrubQueue) idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pending == nil && !q.busy
}

func (q *scrubQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.closeCh)
	}
	q.mu.Unlock()
}

func (e *Engine) enqueueScrub(req scrubReq) {
	if e.closed.Load() {
		return
	}
	e.scrubOnce.Do(func() {
		q := newScrubQueue()
		e.scrubs.Store(q)
		if e.closed.Load() {
			q.close()
		}
		go e.scrubLoop(q)
	})
	e.scrubs.Load().push(req)
}

func (e *Engine) scrubLoop(q *scrubQueue) {
	for {
		req, ok := q.pop()
		if !ok {
			return
		}
		// Coalesce/debounce during seekSettle: rapid seek storms absorb into
		// the latest request and reset the settle window so exactly one seek
		// posts once mpv settles on the final target.
		timer := time.NewTimer(seekSettle)
		for {
			select {
			case <-timer.C:
				// P1-E: if a newer scrub arrived concurrently with timer.C,
				// absorb it and re-arm the settle window (strictly latest-wins).
				if newer, ok := q.takePending(); ok {
					req = newer
					timer.Reset(seekSettle)
					continue
				}
				goto settled
			case <-q.sig:
				if newer, ok := q.takePending(); ok {
					req = newer
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(seekSettle)
			case <-q.closeCh:
				timer.Stop()
				q.done()
				return
			}
		}
	settled:
		e.postScrub(req)
		q.done()
	}
}

// ScrubIdle reports that no user scrub settle is queued or executing.
// Test sync point only (mirrors TellsIdle).
func (e *Engine) ScrubIdle() bool {
	q := e.scrubs.Load()
	if q == nil {
		return true
	}
	return q.idle()
}

func (e *Engine) execTell(q *tellQueue, t tell) {
	var err error
	switch t.kind {
	case tellPause:
		err = e.Player.SetPause(t.b)
	case tellSeek:
		err = e.Player.Seek(t.f)
	case tellSpeed:
		err = e.Player.Speed(t.f)
	case tellVolume:
		err = e.Player.SetVolume(t.f)
		// F10 C6 (A10 W2-06): the OSD rides the SAME tell as the action —
		// drop-oldest can no longer kill the action and keep an OSD that
		// claims a change that never happened. Only a successful change
		// is announced.
		if err == nil && t.s != "" {
			err = e.Player.ShowText(t.s, t.ms)
		}
	case tellMute:
		err = e.Player.ToggleMute()
	case tellSubDelay:
		if t.add {
			err = e.Player.AddSubDelay(t.f)
		} else {
			err = e.Player.SetSubDelay(t.f)
		}
	case tellOSDText:
		err = e.Player.ShowText(t.s, t.ms)
	case tellOSDHint:
		err = e.Player.ShowSubDelayHint()
	case tellSubAttachAll:
		// F1: the attach runs OFF the lane and OFF the lock: the tell only
		// carries the ORDER (never dropped, coalesced to the latest). The
		// /subs probe and the sub-add must never make the room's pause or
		// seek wait — the F8 law.
		e.issueSubAttach(t.s)
	case tellSubAttach:
		err = e.Player.AttachSub(t.s)
		if err == nil {
			// F11 C4 (A11-F6): the OSD rides the attach tell — success only.
			// v1.9.2 painted "sub X" at enqueue and buried a failing attach
			// in the system pane (the W2-06 class the volume fix closed).
			// The pane record is unconditional on the attach success (the
			// OSD is best-effort: a failed ShowText must not hide the record).
			e.logf("> sub %s attached (j switches tracks in the player window)", t.s)
			_ = e.Player.ShowText("sub "+t.s, 3000)
		}
	}
	if err != nil {
		e.logf("mpv: %s (%s tell)", err, t.kind)
	}
	if t.kind == tellPause {
		// F11 C3 (A11-F3, master-2's r2): the gate survives a SECOND in-flight
		// pause tell — the first completion RECOMPUTES from the queue's truth
		// instead of dropping a boolean (the v1 boolean dropped while tell #2
		// was still in flight and the A11-M2-02 race re-fired — probe-proven).
		// Only a PAUSE completion recomputes (condition d): a seek/volume
		// completion says nothing about pause actuations.
		e.mu.Lock()
		e.actuatePending = q.hasKind(tellPause)
		e.mu.Unlock()
	}
}

// OSDShow queues the movie-window hint (the movie window is often hidden
// behind the TUI): the UI thread called this directly and a wedged mpv
// froze Update for the write deadline. Personal class: never posted.
func (e *Engine) OSDShow(text string, ms int) {
	if e.Player == nil {
		return
	}
	e.tell(tell{kind: tellOSDText, s: text, ms: ms})
}

// OSDSubDelayHint queues the expand-properties hint (v1.8.0): the template
// is mpv's to expand, the value never enters the client. Personal class.
func (e *Engine) OSDSubDelayHint() {
	if e.Player == nil {
		return
	}
	e.tell(tell{kind: tellOSDHint})
}

// setPause/seekTo mark lastActuate so the mpv events they trigger are
// recognized as our own echoes and never re-posted. F8: the tells ride
// the tell worker — no caller (hotkey, room event, follower self-heal)
// holds e.mu across the pipe write anymore. The echo gates are stamped
// at ENQUEUE time; a late echo (queue delay past actuateQuiet) is still
// deduped by the mirrors — snap.paused/lastPause/postedPause — so it
// never double-posts (OnMpvEvent's own gates).
func (e *Engine) setPause(paused bool) {
	e.lastActuate = e.Clock.Now()
	p := paused
	e.actuatePause = &p
	e.actuatePending = true // F11 C3: the reconcile skips until the tell COMPLETES
	e.tell(tell{kind: tellPause, b: paused})
}

func (e *Engine) seekTo(t float64) {
	if t < 0 {
		t = 0 // the server rejects a negative target: never seek before the head
	}
	e.lastActuate = e.Clock.Now()
	e.actuatePause = nil // seek echo arrives as a "seek" mpv event
	e.lastSeekAt = e.lastActuate
	e.seekEcho = true // swallow exactly one echo (see OnMpvEvent)
	e.tell(tell{kind: tellSeek, f: t})
}

// setSpeedLocked applies a tempo nudge once per distinct value; repeated ticks
// with the same drift stay silent on the IPC. Caller holds e.mu.
func (e *Engine) setSpeedLocked(f float64) {
	if e.speedSet && f == e.lastSpeed {
		return
	}
	e.speedSet = true
	e.lastSpeed = f
	e.tell(tell{kind: tellSpeed, f: f})
}

// OnRoom feeds one SSE event through the engine (client.py on_event parity;
// position is stored, discrete events are applied to the player).
func (e *Engine) OnRoom(ev room.Event) {
	e.mu.Lock()
	e.onRoomLocked(ev)
	e.mu.Unlock()
}

// onRoomLocked is OnRoom under e.mu. F8: every player call here is a
// tell enqueue (non-blocking) — the OSD tells used to be deferred to
// after the unlock because ShowText blocked (F6-A1 condition 4); now
// nothing under the lock touches the pipe at all.
func (e *Engine) onRoomLocked(ev room.Event) {
	switch ev.Type {
	case "position":
		// R3/A4 + N1: a heartbeat stamped for a different file outside the lobby
		// (e.g. a demoted second master still on film A, or loaded=="" after a
		// failed startLoad) must NEVER overwrite e.snap with another film's
		// timestamps. For a follower (!e.Master), adopt the room's film once via
		// startLoad + adoptRoomState — EXCEPT within followerGrace of a local
		// load (Play/OwnLoad/load), where an in-flight master heartbeat for the
		// previous file must not flash the follower back while our load is still
		// reaching the server/master. An active master ignores mismatched heartbeats.
		if e.lobby == nil && ev.File != "" && ev.File != e.loaded {
			if !e.Master && (e.loaded == "" || e.loadedAt.IsZero() || e.Clock.Since(e.loadedAt) > followerGrace) {
				if e.startLoad(ev.File) {
					t := ev.T
					e.adoptRoomState(&t, ev.P)
					e.lastPause = ev.P
				}
			}
			return
		}
		now := e.Clock.Now()
		e.snap = &snapshot{t: ev.T, paused: ev.P, at: now, beat: now}
		// L1b F1 (#86c): a heartbeat while a lobby exists IS the "room went
		// live" signal — the card exists ONLY for idle rooms, and a stale
		// snapshot must never be imposed on a live room (the old resume
		// rewound the room to the card's position and its stale Paused=false
		// dropped a deliberate pause). AUTO-JOIN: clear the lobby (cleared
		// by swap, never mutated — the Ui reader may still hold it) and join
		// through the live path: load the room's file (the heartbeat's file
		// stamp names it; the faz-3 gate guarantees it IS the room's) and
		// adopt the heartbeat's t/p — it parks via the existing flush
		// machinery, dur is 0 right after startLoad. An idle room has no
		// heartbeat, so the card always survives there; an idle master
		// posts no positions (no self-trigger).
		if e.lobby != nil {
			guess := e.lobby.Now // a legacy heartbeat without a file stamp
			e.lobby = nil
			name := ev.File
			if name == "" {
				name = guess
			}
			e.startLoad(name)
			t := ev.T
			e.adoptRoomState(&t, ev.P)
			e.lastPause = ev.P // L1c F3 (M27): the C6 toggle baseline, mirrored from the hello path — a stale one posts the WRONG first toggle and a redundant pause naming us
		} else if e.pendingPos != nil {
			// L1-X1 (#86b): a heartbeat during the pendingPos park window (the
			// F1 duration wait on the load path) carries FRESHER room truth
			// than the parked hello position — UPDATE the pending value instead
			// of dropping it. Clearing it made a follower joining a PAUSED live
			// room land at 0:00 forever: a paused room never drift-corrects, so
			// the parked position was the only seek source. The window is
			// bounded by the first flush (dur known → pendingPos nil); after it
			// a scrub while paused stays untouched — no pending, no seek, no
			// paused-heartbeat seek loop.
			p := ev.T
			e.pendingPos, e.pendingPause = &p, ev.P
		}
	case "hello":
		// Resume-by-design: a reconnecting client (follower OR master)
		// reloads the room's file and seeks to the live position. For a
		// restarted master this rewinds followers to the crash-time position
		// — bounded, self-consistent (the master is the authority), and far
		// better than starting empty while the room still carries state.
		// End-to-end: tests/master_restart.mjs.
		// L1 §1: ONE discriminator — the hello roster. An IDLE room (unique
		// nicks ≤ 1; the single entry is always us, the server registers us
		// before writing hello) with a differing file holds the file back
		// as the lobby instead of auto-loading: seeding a pendingPos for a
		// never-loaded file would be a trap (the F1 clamp would wait for a
		// duration that never arrives, and could hijack a later same-file
		// pick). The UI surfaces the lobby as the resume card.
		gated := lobbyIdle(ev.Roster) && ev.Now != "" && ev.Now != e.loaded
		if gated {
			pos := ev.Pos // keep the room's position (nil = it had none) and pause for the card
			e.lobby = &Lobby{Now: ev.Now, Pos: pos, Paused: ev.P}
			// surface the card NOW: mpv sits idle, nothing else will emit
			e.emitUi(mpv.State{Idle: true}, 0)
		} else if ev.Now != "" && ev.Now != e.loaded {
			// only (re)load when the file actually differs from what our mpv is
			// already playing: an SSE blip must not restart a mid-film download (F3)
			e.startLoad(ev.Now)
		}
		// a reconnect is a fresh stall window: a behind-tick from before
		// the outage must not trip the stall counter on the first tick
		// after it (the room would be paused for a stall that is over)
		e.autoPaused = false
		// M2-a: the resume episode SURVIVES the reconnect. A sleep/resume
		// with an SSE drop (the common path — readIdle 25s) must not
		// replay the old stall: the hello-driven seek flushes the cache
		// and the refill is not starvation (m2-501). The episode ends when
		// the follower converges (M2-b), not because a hello arrived.
		// An UNRESOLVED resume keeps the behind-counter: the follower is
		// still behind, and a reconnect storm must not reset the counter
		// forever — the backstop would never fire (master-2 P2-1).
		if !e.resumeSeen {
			e.behind = 0 // a reconnect is a fresh stall window
		}
		// the room's position/pause adoption runs through ONE block shared
		// with ResumeLobby (L1 §3) — the gated leg above deliberately skips
		// it (§1: no adoption for a never-loaded file).
		if !gated {
			e.adoptRoomState(ev.Pos, ev.P)
		}
		// F10 C6 (A10 M2-06): the adopted room truth is also the master's
		// toggle baseline — without it the first toggle posted the WRONG
		// direction (the "> pause by M" signature: a master joins a paused
		// room, presses play, and the room hears pause).
		e.lastPause = ev.P
	case "load":
		if ev.Name != e.loaded {
			e.startLoad(ev.Name)
		}
	case "pause":
		if e.lobby != nil {
			// A live peer is actively driving playback: invalidate the stale
			// idle-room lobby snapshot so ResumeLobby cannot rewind/clobber it.
			e.lobby = nil
			e.emitUi(mpv.State{Idle: true}, 0)
		}
		e.autoPaused = false // P1: a remote pause supersedes our own in-flight stall pause
		e.setPause(true)
		e.retryTyp = ""      // F11 C1: the room's pause supersedes a failed post's stamp
		e.lastPause = true   // master dedup stays consistent with reality
		e.postedPause = nil  // the room's state supersedes our pending post
		e.pausedBy = ev.Nick // the relay names the actor ("" = unstamped)
		// L1b G1: the park window tracks the room's live pause truth —
		// the flush must not wipe a pause that landed after the park
		if e.pendingPos != nil {
			e.pendingPause = true
		}
		// m2-S2: a mechanical pause (a stall on the other side's link)
		// names no human: the chip must not blame someone for it.
		e.mechPause = ev.Mechanical
		if ev.Mechanical {
			e.pausedBy = ""
		}
		if e.snap != nil {
			e.snap.paused = true // discrete events are room truth; don't wait for the next heartbeat
		}
	case "play":
		if e.lobby != nil {
			// A live peer resumed playback: clear the stale lobby card.
			e.lobby = nil
			e.emitUi(mpv.State{Idle: true}, 0)
		}
		e.autoPaused = false // the room resumed: our stall-pause (if any) is spent
		e.behind = 0         // fresh stall window: resume-into-dry-cache must not re-pause instantly
		e.mechPause = false  // the room plays again: no mechanical pause any more
		e.setPause(false)
		e.retryTyp = "" // F11 C1: the room's play supersedes a failed post's stamp
		e.lastPause = false
		e.postedPause = nil // the room's state supersedes our pending post
		e.pausedBy = ""     // playing: nobody holds the pause
		// L1b G1: the park window tracks the room's live pause truth —
		// the flush must not resurrect a pause the room dropped
		if e.pendingPos != nil {
			e.pendingPause = false
		}
		if e.snap != nil {
			e.snap.paused = false
			// re-anchor: the snapshot's age spans the pause; aging it into
			// expected right after resume causes a spurious forward jump (F5)
			e.snap.at = e.Clock.Now()
		}
	case "seek":
		if e.lobby != nil {
			// A live peer scrubbed playback: clear the stale lobby card.
			e.lobby = nil
			e.emitUi(mpv.State{Idle: true}, 0)
		}
		// L1b G1 (#86c): a seek the file cannot act on yet — still loading,
		// no duration to clamp/apply against — PARKS in pendingPos and rides
		// the existing flush when the duration arrives, instead of firing a
		// tell mpv can lose at file head (the co-resident lobby peer's
		// handoff seek). The park dies with the next startLoad's clean-slate
		// clear: a stale seek must not hijack a later pick. A LIVE file
		// (duration known) acts immediately, unchanged — the F8 settle seam.
		t := ev.T
		if t < 0 {
			t = 0
		}
		if e.dur > 0 && t > e.dur-1 {
			t = max(0, e.dur-1)
		}
		if e.dur == 0 {
			// Guard against idle lobby: never park a position for a file
			// that was never loaded.
			if e.loaded != "" {
				p := t
				// the park carries the ROOM's pause truth (lastPause) and keeps
				// tracking it (the pause/play cases below flip the pending flag):
				// the flush must neither wipe a pause the peer actuated (L1-9) nor
				// resurrect one the room dropped before the flush (#86c addendum)
				e.pendingPos, e.pendingPause = &p, e.lastPause
			}
		} else {
			e.seekTo(t)
			e.lastPos = nil // the applied seek moved us: the scrub baseline is stale
			if e.snap != nil {
				// Discrete seek is room truth (mirroring pause/play above):
				// re-anchor snap so followerTick does not diff against the
				// pre-seek position before the next 2s heartbeat arrives.
				// snap.beat stays unchanged so master staleness stays honest.
				e.snap.t = t
				e.snap.at = e.Clock.Now()
			}
		}
	case "chat":
		// chat OSD over the video (client.py parity: 3s show-text) — F8: a
		// tell enqueue, nothing blocks (the pipe write belongs to the worker)
		osd := fmt.Sprintf("%s: %s", ev.Nick, ev.Text)
		e.tell(tell{kind: tellOSDText, s: osd, ms: 3000})
	case "notice":
		// room-level warning (server election, R7). If it names US, a second
		// --master is running: demote to follower instead of dueling — the
		// owner's heartbeats are already arriving, sync resumes within a tick.
		if ev.From != "" && ev.From == e.ID && e.Master {
			e.Master = false
			e.logf("> demoted to follower: another master owns the clock")
		}
		// OSD so both users see it even with the TUI window hidden — F8: a
		// tell enqueue, nothing blocks
		osd := ev.Text
		e.tell(tell{kind: tellOSDText, s: osd, ms: 4000})
	}
}

// lobbyIdle reports an idle room (L1 §1): the hello roster's unique
// nicks are EXACTLY us — the server registers us before writing hello,
// so the single entry is always ours and the engine needs no nick.
// An ABSENT roster (zero entries) is not an idle signal: a legacy or
// malformed hello keeps the live path (auto-load) — byte-compatible
// with the pre-L1 tree. ACCEPTED EDGE (§8): two members sharing one
// nick dedupe to a single roster entry — a false idle; the room then
// shows the card until a real load event arrives. Distinct nicks are
// the norm.
func lobbyIdle(roster []string) bool {
	seen := map[string]bool{}
	for _, n := range roster {
		seen[n] = true
	}
	return len(seen) == 1
}

// adoptRoomState adopts the room's position + pause: the hello case's
// snapshot block, extracted VERBATIM so L1's ResumeLobby adopts through
// the SAME machinery (§3) — the F1 clamp, the pendingPos wait and the
// CASE-B pause must not drift between the two entry points. Caller holds
// e.mu. pos may be nil (the room carries no position); paused is the
// room's pause flag.
func (e *Engine) adoptRoomState(pos *float64, paused bool) {
	// F11 C1 / P1: adopting room truth supersedes any prior failed toggle's
	// retry stamp regardless of whether the room is paused or playing.
	e.retryTyp = ""
	if !paused {
		e.mechPause = false
		e.pausedBy = ""
	}
	// Server may carry an age-adjusted media position + paused flag
	// from the room's live snapshot (set after every position relay,
	// cleared by load/ended/skip). When present, snap now and seek
	// before the first heartbeat would even arrive.
	if pos != nil {
		// F1: clamp the room's position to the file we actually have.
		// mpv reports the duration only after the file is loaded, so
		// the duration is often unknown here: seeking then could land
		// past the end of the film (EOF). Wait for the first sample
		// that knows the duration.
		if e.dur > 0 {
			// F8: the local position rides the last poll sample (polledPos,
			// ≤2s old here — the hello lands on the dispatcher, not the poll
			// tick). On a blip where mpv drifted 1-2s since that sample this
			// can issue a ≤2s corrective seek where a fresh Pos() would have
			// skipped — convergent, and the file identity (no reload) is
			// unaffected. The pre-F8 wiring paid two Pos() round trips under
			// e.mu instead (~10s wedged on join/reconnect, A8 master-2).
			e.applySnapshot(*pos, paused, e.polledPos)
		} else {
			p := *pos
			e.pendingPos, e.pendingPause = &p, paused
		}
		if paused {
			e.setPause(true)
			e.pausedBy = "" // the snapshot names no actor: honest empty
		}
	} else if paused {
		// F9 CASE B (client half): the room's pause state arrives
		// WITHOUT a position — adopt it. The setPause tell pauses the
		// player and the ACTUATION gate (:1166) eats the echo of our
		// own actuation; postedPause mirrors the adopted state — the
		// room already knows it, so nothing is posted.
		e.setPause(true)
		e.localPause = true
		p := true
		e.postedPause = &p
		e.pausedBy = "" // the snapshot names no actor: honest empty
	}
}

// resetForFileLocked resets all per-file engine state when switching to name.
// Shared by startLoad, OwnLoad, and Play so every load path obeys the same
// invariants (F11 C2 play-on-load, L1 lobby clear, clean resume/stall/retry/
// speed/subs/actor state). Caller holds e.mu.
func (e *Engine) resetForFileLocked(name string) {
	e.lobby = nil // L1 §4 choke point: any load clears the card
	e.behind, e.autoPaused = 0, false
	e.resumed = false         // a new file: the next jump is a new resume
	e.resumeSeen = false      // a new file: no unresolved jump
	e.resumeTil = time.Time{} // the resume episode must not outlive the file
	e.endedAt = time.Time{}   // the 'ended' post belongs to the old file
	e.mechPause = false       // the room plays a new file: no mechanical pause
	e.pausedBy = ""           // old film's pause actor is history
	e.wasActive = false       // the new file gets its own EOF: the old one is over
	// F6-A1: claimed SPECULATIVELY — the settle window must not let a hello
	// reload the very file mpv is already taking (OwnLoad parity). If the
	// load never goes live, the next load/hello re-syncs (logged there).
	e.loaded = name
	e.loadedAt = e.Clock.Now()
	e.loadGen++
	e.loadRetried = false
	e.lastPos = nil // a new file starts at the head: the old scrub baseline is stale
	e.dur = 0       // the new file's duration is unknown until mpv reports it
	// F1: a new file owns a new attach claim (the old one's verdict would
	// be stale). The in-flight flag stays: an attach for the PREVIOUS file
	// is still running and the lane stays busy until it finishes.
	e.subsFor, e.subsDone, e.subsAttempts = "", false, 0
	e.subsLastTry = time.Time{}
	e.subsLastLog = time.Time{}
	// the old snapshot describes the PREVIOUS file: keeping it would make
	// the follower chase a position that does not exist in this one (and
	// the room could be paused for a "stall" that is just the new head)
	e.snap = nil
	e.pendingPos = nil
	e.pendingPause = false // L1b G1: a stale parked pause must not tint a later seek park's flush
	e.heldPause = nil      // a new file's window starts clean: the old claim is stale
	// F11 C2 (A11-F2): a new file PLAYS — the server's S5 already reset the
	// room's pause, and carrying the old film's pause (localPause/lastPause)
	// into the new file either froze followers or made a paused master
	// re-pause the room on its first heartbeat. Reset mirrors and actuate
	// play + 1x speed locally: never a post.
	e.localPause = false
	e.lastPause = false
	e.postedPause = nil
	e.retryTyp = "" // the old film's retry stamp refers to a state that is gone
	if e.Player != nil {
		e.setPause(false)
		e.setSpeedLocked(1)
	}
}

// startLoad is the lock-held half of a file change (F6-A1): the
// bookkeeping and the loadfile tell — the ONLY blocking call allowed here
// (a bounded tell). The wait for the file to go live and the subtitle
// attach continue OFF the lock (continueLoad), so a wedged mpv cannot
// freeze the TUI for the whole load chain anymore (~25-35s before).
func (e *Engine) startLoad(name string) bool {
	// caller holds e.mu
	e.resetForFileLocked(name)
	gen := e.loadGen
	e.logf("> playing %s", name) // client.py Player.load parity (harness key)
	if _, err := e.Player.StartLoad(name); err != nil {
		e.logf("mpv: %s", err)
		// F10 C3 (A10 W2-05): the claim above was SPECULATIVE — a failed
		// load must not keep it, or a same-file hello can never reload
		// (ev.Now != e.loaded stays false) and the promised heal is dead.
		e.loaded = ""
		e.loadedAt = time.Time{}
		return false
	}
	go e.continueLoad(name, gen, time.Now().Add(loadSettle))
	return true
}

// Play loads name locally and announces it to the room via the engine's
// postQueue (covered by Drain). Holds e.mu across StartLoad + resetForFileLocked
// (matching startLoad) so no concurrent OnMpvp tick can pair the old e.loaded
// with the new file's sample; if StartLoad fails, no engine state is mutated
// and nothing is posted to the room.
func (e *Engine) Play(name string) error {
	e.mu.Lock()
	if e.Player == nil {
		e.mu.Unlock()
		return fmt.Errorf("no player")
	}
	if _, err := e.Player.StartLoad(name); err != nil {
		e.mu.Unlock()
		return err
	}
	e.resetForFileLocked(name)
	gen := e.loadGen
	e.logf("> playing %s", name)
	e.post1(room.Event{Type: "load", Name: name})
	e.emitUi(mpv.State{Idle: true}, 0)
	e.mu.Unlock()
	go e.continueLoad(name, gen, time.Now().Add(loadSettle))
	return nil
}

// continueLoad is the off-lock half of a file change (F6-A1): wait until
// the file is live behind a GUARANTEED signal (WaitLive's own re-poll —
// the mpv events channel DROPS under stall, so it can never be the
// trigger), then attach the subtitles if this load generation is still current.
// No e.mu is held across WaitLive.
func (e *Engine) continueLoad(name string, gen uint64, deadline time.Time) {
	if !e.Player.WaitLive(name, deadline) {
		e.mu.Lock()
		stale := e.loadGen != gen || e.loaded != name
		e.mu.Unlock()
		if stale {
			return
		}
		// F1: the honest line — the film is not subtitle-less FOREVER: the
		// poll backstop attaches the sidecar as soon as the file goes live.
		e.logf("mpv: load did not go live within %s: %s — subtitles attach when it does", loadSettle, name)
		return
	}
	e.mu.Lock()
	stale := e.loadGen != gen || e.loaded != name
	e.mu.Unlock()
	if stale {
		return // another load superseded this one while WaitLive was waiting
	}
	// F1: the attach rides the SAME claim and the SAME lane as the poll
	// backstop — one file, one attach (mpv's sub-add is not idempotent: a
	// second add would leave a DUPLICATE track).
	e.tell(tell{kind: tellSubAttachAll, s: name})
}

// maybeAttachSubs orders the sidecar attach when the loaded file is live
// and no attach is claimed (F1). The POLL is the backstop: a load that goes
// live at 7s (a slow link) gets its subtitles here, long after WaitLive
// gave up. The claim is taken at EXECUTION time (issueSubAttach), not
// here: a coalesce-to-latest drop must not leave a stuck claim behind —
// the next poll orders the attach again.
func (e *Engine) maybeAttachSubs(s mpv.State) {
	// caller holds e.mu
	if e.Player == nil || e.loaded == "" || e.subsDone || e.subsBusy {
		return
	}
	if s.Pos == nil || s.Dur <= 0 {
		return // the file is not live yet: no position, no duration
	}
	if e.subsAttempts >= subsFastAttempts {
		// the SLOW phase: one retry every subsSlowRetry while the file
		// stays loaded. The gate reads the engine clock (never time.Now):
		// the pins drive it with a fake clock.
		if !e.subsLastTry.IsZero() && e.Clock.Since(e.subsLastTry) < subsSlowRetry {
			return
		}
	}
	e.tell(tell{kind: tellSubAttachAll, s: e.loaded})
}

// issueSubAttach claims the sidecar attach for name and runs it OFF the
// lock. The claim is the single-attacher guarantee (F1): mpv's sub-add is
// not idempotent — a second add of the same file leaves a DUPLICATE track.
func (e *Engine) issueSubAttach(name string) {
	e.mu.Lock()
	if !e.claimSubAttach(name) {
		e.mu.Unlock()
		return
	}
	attempt := e.subsAttempts
	gen := e.loadGen
	e.mu.Unlock()
	go e.runSubAttach(name, gen, attempt)
}

// claimSubAttach takes the attach claim for name. The caller holds e.mu.
// It returns false when the attach must not run (already claimed, already
// done, or the slow phase has not waited its turn).
func (e *Engine) claimSubAttach(name string) bool {
	if name == "" || e.subsBusy || e.subsDone {
		return false
	}
	// F1: only the LOADED file may be attached. A STALE order (a tell
	// enqueued for the previous file) must never adopt its own name: A's
	// sidecar would land on film B (the mpv sub-add always hits whatever
	// is playing now).
	if name != e.loaded {
		return false
	}
	if e.subsFor != name {
		// a new file: the claim starts over (F1 R5)
		e.subsFor, e.subsDone, e.subsBusy, e.subsAttempts = name, false, false, 0
		e.subsLastTry = time.Time{}
	}
	if e.subsAttempts >= subsFastAttempts && !e.subsLastTry.IsZero() &&
		e.Clock.Since(e.subsLastTry) < subsSlowRetry {
		// the slow phase waits for its turn (the poll hook gates it too)
		return false
	}
	e.subsBusy = true
	e.subsAttempts++
	return true
}

// runSubAttach does the attach OFF the lock and reports the verdict: on
// failure the claim is released (the next poll retries) and the failure is
// VISIBLE (the F9 law — a silent no-subtitle is the defect this round
// closes); on success the claim is marked done.
func (e *Engine) runSubAttach(name string, gen uint64, attempt int) {
	// The deadline is a WALL-clock bound, never the engine clock (a fake
	// clock would freeze it in the past): the GATING around the attempt is
	// what the pins drive, the deadline only bounds the I/O.
	err := e.Player.AttachSubs(name, time.Now().Add(subsAttachBudget))
	e.mu.Lock()
	e.subsBusy = false
	if e.loadGen != gen || e.subsFor != name {
		// the file changed under us (including A -> B -> A): the verdict
		// belongs to a load generation we left
		e.mu.Unlock()
		return
	}
	e.subsLastTry = e.Clock.Now()
	if err == nil {
		e.subsDone = true
		e.mu.Unlock()
		return
	}
	// the fast phase logs every attempt (bounded at three lines); the slow
	// phase is rate-limited to one line a minute.
	fast := attempt <= subsFastAttempts
	if fast {
		e.logf("subs: %v (attempt %d/%d)", err, attempt, subsFastAttempts)
	} else if e.subsLastLog.IsZero() || e.Clock.Since(e.subsLastLog) >= subsLogEvery {
		// the slow phase: the pane must not become a ticker every 15s
		e.subsLastLog = e.Clock.Now()
		e.logf("subs: %v — retrying every %s", err, subsSlowRetry)
	}
	e.mu.Unlock()
}

// OwnLoad records a file the local user started outside the room-event
// path (TUI/headless /play drive mpv directly): without it, a later hello
// would reload the very file mpv is already playing (F3, master half).
// Shares resetForFileLocked with startLoad/Play so all per-file invariants
// (including local unpause and speed reset) stay identical.
func (e *Engine) OwnLoad(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resetForFileLocked(name)
}

// applySnapshot anchors the room's live position, clamped to the file we
// actually have: the room's position can be past the end of our file
// (a stale room snapshot), and seeking there would EOF the player.
// localPos is the freshest LOCAL position the caller already holds — the
// poll sample at the pendingPos flush, the last sample on the hello path.
// F8: the pre-F8 wiring read Pos() twice UNDER e.mu here (~10s of wedged
// IPC on join/reconnect, A8 master-2); nil means unknown → always seek.
// Returns true when a corrective seek was queued.
func (e *Engine) applySnapshot(pos float64, paused bool, localPos *float64) bool {
	if e.dur > 0 && pos > e.dur-1 {
		pos = max(0, e.dur-1)
	}
	now := e.Clock.Now()
	e.snap = &snapshot{t: pos, paused: paused, at: now, beat: now}
	// M2-a: a hello-driven jump that is resume-sized starts the resume
	// episode: the seek flushes the cache and the refill must not be
	// mistaken for starvation (m2-501). The deadline is seeded ONLY when
	// no episode is open AND the jump is unresolved: an open episode's
	// deadline must not be moved by a hello — a reconnect storm would
	// keep it alive forever and the room could never pause (master-2
	// P2-1). The unresolved jump is the per-file cap: no new episode
	// until the follower converges. Unknown local position: no seed.
	if localPos != nil && pos-*localPos > resumeJump && !e.resumed && !e.resumeSeen {
		e.resumed = true
		e.resumeSeen = true
		e.resumeTil = now.Add(resumeBound)
	}
	// skip the seek when already there: on an SSE blip this is a
	// sub-second rewind that would flash the same frame (F3). Unknown
	// local position: seek (the old !ok branch did the same).
	if localPos == nil || abs(*localPos-pos) > Tolerance {
		e.seekTo(pos)
		if e.Master {
			e.lastPos = nil // applied snapshot moved us: next poll is not a user scrub
		}
		return true
	}
	return false
}

// PauseToggle is the TUI hotkey equivalent of a space-bar press in the
// mpv window: apply locally AND post — the server never echoes a poster's
// own event back, so posting alone would leave this player unsynced.
func (e *Engine) PauseToggle() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.mechPause = false // a human pressed: the pause is not mechanical any more
	var want bool
	if e.retryTyp != "" {
		// F11 C1 r2 (master-2's design): the last toggle's post FAILED —
		// this press re-posts THAT direction, no matter what any mirror says
		// (the mirrors describe a room that never applied the failed post).
		// Consumed here; a failure re-stamps it (the "try again" invitation
		// is deliberate: every press while the stamp lives re-posts it).
		// P1: update the active mirrors consistently so masterTick / subsequent
		// toggles never observe a stale pre-retry mirror and double-post.
		want = e.retryTyp == "pause"
		e.retryTyp = ""
		if e.Master {
			e.lastPause = want
		} else if e.snap == nil {
			e.localPause = want
			p := want
			e.postedPause = &p
		} else {
			e.snap.paused = want
			p := want
			e.postedPause = &p
		}
	} else if e.Master {
		want = !e.lastPause
		e.lastPause = want
	} else if e.snap == nil {
		// F9 lone follower: v1.9.0 legitimized lone playback (the S3
		// local emit) — the key must work here too. Nothing loaded:
		// refuse VISIBLY (the /skip law — silent no-ops are bugs).
		if e.polledPos == nil {
			e.OSDShow("nothing is playing — start with /play or /pick", 3000)
			return
		}
		// our pending post is newer than any local sample: trust it
		paused := e.localPause
		if e.postedPause != nil && !e.lastPost.IsZero() && e.Clock.Since(e.lastPost) < followerGrace {
			paused = *e.postedPause
		}
		want = !paused
		e.localPause = want
		p := want
		e.postedPause = &p
		// no snap.paused mirror: there is no snapshot — postedPause
		// carries the echo gate (:1187 reads it when our own pause event
		// comes back); the common tail below fires the tell + the post
	} else {
		paused := e.snap.paused
		// our pending post is newer than the room's last heartbeat: trust it
		// over the snapshot, or the toggle repeats the state we just posted
		// (the room would never resume)
		if e.postedPause != nil && !e.lastPost.IsZero() && e.Clock.Since(e.lastPost) < followerGrace {
			paused = *e.postedPause
		}
		want = !paused
		e.snap.paused = want // mirror: the echo event must not re-post
		p := want
		e.postedPause = &p
	}
	e.setPause(want)
	e.lastPost = e.Clock.Now()
	e.pausedBy = "" // our own action: nobody else holds the pause
	typ := "play"
	if want {
		typ = "pause"
	}
	e.postDiscrete(room.Event{Type: typ})
}

// SeekBy is the TUI hotkey nudge (ctrl+arrow): seek locally and post the
// target — seekTo marks the echo so the resulting mpv event is consumed,
// never re-posted. F6-A2: the target comes from the polled position field,
// NOT a Pos() IPC round trip (a wedged mpv would hold e.mu for ≤5s per
// keypress).
// SeekBy reports whether the nudge was applied: false = nothing is
// loaded — the caller refuses visibly instead of faking an OSD (F9).
func (e *Engine) SeekBy(dt float64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.polledPos == nil {
		return false
	}
	t := max(0, *e.polledPos+dt)
	e.seekTo(t)
	e.lastPost = e.Clock.Now()
	e.postDiscrete(room.Event{Type: "seek", T: t, File: e.loaded})
	if e.Master {
		e.lastPos = nil // scrub-check restarts fresh (no double post)
	}
	return true
}

// SeekTo jumps to an absolute position: the local player moves AND the
// room is told. The clickable bar needs both halves — the server never
// echoes a poster's own event back, so a POST-only seek does nothing for
// the clicker (SeekBy parity).
func (e *Engine) SeekTo(t float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t = max(0, t)
	e.seekTo(t)
	e.lastPost = e.Clock.Now()
	e.postDiscrete(room.Event{Type: "seek", T: t, File: e.loaded})
	if e.Master {
		e.lastPos = nil // scrub-check restarts fresh (no double post)
	}
}

// VolumeUp/VolumeDown/VolumeMute are LOCAL audio keys: the volume belongs
// to the viewer's own machine and ears — the room is never told (F5 "keys
// for a whole movie": syncing personal audio would fight every other
// viewer's volume). The fire-and-forget player calls keep the hotkey
// instant; the next poll names the real value in the stats bar.
func (e *Engine) VolumeUp()   { e.volumeNudge(volStep) }
func (e *Engine) VolumeDown() { e.volumeNudge(-volStep) }

func (e *Engine) volumeNudge(delta float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Player == nil {
		return
	}
	// F8: the write rides the tell worker — the log names the EXPECTED
	// value (the next poll names the real one; a worker-side error is
	// logged there as "mpv: ... (volume tell)").
	// F10 C6 (A10 W2-06): the OSD text rides the SAME tell (execTell
	// shows it only when the volume actually changed).
	text := fmt.Sprintf("vol %+.0f%%", delta)
	e.tell(tell{kind: tellVolume, f: delta, s: text, ms: 1500})
	e.logf("> vol %+.0f", delta)
}

// VolumeMute cycles mpv's mute: the log names the state we EXPECT (the
// last poll's flag flipped); the next poll corrects any staleness.
func (e *Engine) VolumeMute() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Player == nil {
		return
	}
	e.tell(tell{kind: tellMute})
	e.muted = !e.muted
	if e.muted {
		e.logf("> muted")
	} else {
		e.logf("> unmuted")
	}
}

// SubDelayBy/SubDelaySet are LOCAL subtitle-timing keys (v1.8.0): timing
// is personal, the room is never told — the F5 volume law again. Lock
// discipline (F8): both take e.mu for the bookkeeping and ENQUEUE the
// tell — the single writer owns the pipe, so neither the UI thread nor
// e.mu ever waits on a wedged mpv (the old "tell-only, no round trip"
// comment was half-true: a tell still WRITES, and the write had the 2s
// deadline — measured alt+up 4.02s frozen, A8 worker2-raw B1.1). No
// engine field holds the value (mpv owns it; the nudge is mpv's relative
// add), so there is no cross-goroutine state to race.
func (e *Engine) SubDelayBy(delta float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Player == nil {
		return
	}
	e.tell(tell{kind: tellSubDelay, f: delta, add: true})
	e.logf("> subdelay %+.1f", delta)
}

func (e *Engine) SubDelaySet(v float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Player == nil {
		return
	}
	e.tell(tell{kind: tellSubDelay, f: v})
	e.logf("> subdelay %.1f", v)
}

// SubAttach queues one /sub attach on the personal tell lane. F10 C4
// (A10 W2-03): the UI thread used to raw-write the sub-add command — a
// wedged mpv held the whole TUI for the 2s write deadline. Enqueue-only,
// personal (never posted to the room), errors logged by the worker.
func (e *Engine) SubAttach(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Player == nil {
		return
	}
	e.tell(tell{kind: tellSubAttach, s: name})
	e.logf("> sub %s queued to the player", name)
}

// OnMpvp is the poll tick (POLL_SECS cadence), client.py poll_loop parity.
func (e *Engine) OnMpvp(s mpv.State) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// SYNC2: a sample taken BEFORE the last load describes the previous
	// file. The poll samples in its own goroutine, so it can hand us an
	// old sample after the room already moved on: posting it would carry
	// the old position and duration into the new film's heartbeat.
	if !e.loadedAt.IsZero() && !s.At.IsZero() && s.At.Before(e.loadedAt) {
		return
	}
	if s.Dur > 0 {
		e.dur = s.Dur // the locally known media duration (F1 clamp)
	}
	// F1: the attach backstop. The loaded file is live (a sample with a
	// position and a duration) and no attach is claimed -> order one. A load
	// that goes live at 7s (a slow link) gets its subtitles here.
	e.maybeAttachSubs(s)
	e.muted = s.Muted // the mute log names the state we expect (F5)
	if s.Pos != nil { // F6-A2: SeekBy spends this, not an IPC round trip
		p := *s.Pos
		e.polledPos = &p
	} else {
		e.polledPos = nil
	}
	// F9: the lone-follower pause mirror. A sample taken while a fresh
	// actuation was still landing is PRE-actuation (R-out1b): the
	// actuation's own event handler owns the mirror then.
	stale := e.actuatePause != nil && *e.actuatePause != s.Pause &&
		e.Clock.Since(e.lastActuate) < 3*time.Second
	if !stale {
		e.localPause = s.Pause
	}
	// F10 C1: reconcile a held window claim against mpv's REAL sampled
	// state. Match = a genuine user pause/unpause: post it through the
	// follower rules. Mismatch = loadfile noise (the claimed state never
	// happened): discard. A sample older than the claim is pre-change —
	// keep the hold for the next poll. A PRE-ACTUATION sample (master-2's
	// race: the sample disagrees with a pending SetPause) is not the true
	// state — proving the claim against it matched "playing" and posted
	// play to a paused room; skip and keep the hold for the post-actuation
	// poll.
	// F11 C3 (A11-F3): the actuatePending completion signal is the gate —
	// the 3s enqueue-stamped time box it replaced expired under two wedged
	// tells and re-opened this race (probe-confirmed). `stale` stays as the
	// F9 mirror gate.
	if !stale && !e.actuatePending && e.heldPause != nil && (s.At.IsZero() || !s.At.Before(e.heldAt)) {
		held := *e.heldPause
		e.heldPause = nil
		if held == s.Pause {
			e.postFollowerPauseLocked(held)
		}
	}
	// EOF transition (either role): at idle mpv keeps pause=false and drops
	// time-pos, so without this the UI sits on a stale ▶ forever. Ended
	// reads as paused until the next load.
	if s.Idle && e.wasActive {
		e.wasActive = false
		e.emitUi(mpv.State{Pause: true, Muted: s.Muted}, 0)
		if e.Master {
			e.post1(room.Event{Type: "ended", File: e.loaded}) // server auto-advances the queue
		}
	} else if !s.Idle && s.Pos != nil {
		e.wasActive = true
	}
	// M1-A: our file is over and the room's master is really dead (its
	// heartbeat went stale — with M1-B a parked master keeps heartbeating,
	// so a stale snapshot means dead, not parked). Nobody else will ever
	// advance the queue, so we do it. The server accepts a follower's
	// 'ended' only for an ownerless room and releases the dead master's
	// claim on its own schedule — the client learns of the death earlier —
	// so the post is repeated until the room takes it. The episode ends
	// when the room answers (a new file resets the stamp).
	if !e.Master && s.Idle && e.loaded != "" && e.snap != nil && e.Clock.Since(e.snap.beat) > staleAge {
		if e.endedAt.IsZero() || e.Clock.Since(e.endedAt) >= time.Duration(endedRetry)*PollSecs*time.Second {
			e.endedAt = e.Clock.Now()
			e.post1(room.Event{Type: "ended", File: e.loaded})
		}
	}
	// F1: the hello position waited for the duration — now it can be
	// clamped and applied.
	var seekedFromPending bool
	if e.pendingPos != nil && e.dur > 0 {
		pos := *e.pendingPos
		e.pendingPos = nil
		// F8: the poll sample IS the freshest local position — no Pos() round trip
		seekedFromPending = e.applySnapshot(pos, e.pendingPause, s.Pos)
	}
	if e.Master {
		if seekedFromPending {
			// A pendingPos seek was just queued onto tellLoop; s.Pos is still
			// pre-seek (~0s). Skip posting a heartbeat this tick so we do not
			// overwrite server state.pos with ~0s and yank followers back.
			e.lastPos = nil
			e.emitUi(s, 0)
			return
		}
		e.masterTick(s)
		return
	}
	if s.Pos != nil && e.snap != nil {
		e.followerTick(s)
		return
	}
	// F8 (A8 B2 root cause 1): no room snapshot — a queue advance cleared
	// it (S2: every loadfile until the next heartbeat) or the master is
	// silent before/at a film boundary (S3). The UI still needs a LOCAL
	// sample: our own pause flag + position, drift 0 (unknowable without
	// the room), never stale (no beat age to judge). Without this the TUI
	// sat on the last pre-gap sample — a stale "⏸ paused" while the video
	// visibly played.
	if s.Pos != nil {
		e.emitUi(s, 0)
	}
}

// OnMpvEvent reacts to pushed mpv events (pause/unpause/seek). The master
// posts discrete transitions instantly (plan Q1). Followers post their own
// user actions too (v1.4 dual control): the master applies them via OnRoom
// and its heartbeat re-asserts a consistent room state. Events that merely
// echo the engine's own programmatic actuation are gated so applying
// remote state never re-posts it (loop prevention). The seek settle sleep
// sits on the POST path only: echoes return above it, so a stalled
// consumer can no longer back the event queue up and drop user seeks
// (soak flake, 2026-10-27).
func (e *Engine) OnMpvEvent(name string) {
	if e.Player == nil {
		return
	}
	e.mu.Lock()
	e.onMpvEventLocked(name)
	e.mu.Unlock()
}

// onMpvEventLocked is OnMpvEvent under e.mu. User scrubs enqueue onto the
// single coalesced off-goroutine scrub worker (A5), so OnMpvEvent never sleeps
// or blocks on Player.Pos() on the player.Events() consumer goroutine.
func (e *Engine) onMpvEventLocked(name string) {
	if name == "seek" {
		if !e.lastSeekAt.IsZero() && e.Clock.Since(e.lastSeekAt) > 5*time.Second {
			e.seekEcho = false // the echo never came (or is ancient): never eat a user scrub
		}
		if e.seekEcho {
			// exactly one echo per programmatic seek; the NEXT seek inside the
			// window is a user scrub and must post. Target matching read a
			// stale time-pos on a loaded machine and ate real scrubs (soak
			// regression, 2026-10-27)
			e.seekEcho = false
			return
		}
	}
	if !e.lastActuate.IsZero() && e.Clock.Since(e.lastActuate) < actuateQuiet {
		// seeks are echo-gated one-shot by seekEcho above; a time window
		// here would also eat a user scrub landing soon after a remote apply
		// (the residual soak flake). Only pause echoes are direction-matched.
		if e.actuatePause != nil && *e.actuatePause == (name == "pause") {
			return // our own SetPause echoing back as an mpv event
		}
		// opposite-direction event inside the window: the user acted — post it
	}
	switch name {
	case "pause", "unpause":
		wantPause := name == "pause"
		typ := "pause" // wire types are play/pause, mpv says pause/unpause
		if !wantPause {
			typ = "play"
		}
		if e.Master {
			if wantPause != e.lastPause {
				e.postDiscrete(room.Event{Type: typ})
				e.lastPause = wantPause
			}
			return
		}
		// F10 C1 (A10 W2-01+M2-09): the observer-registration initial event
		// at ENGINE START names no file — pure machinery, discard — but ONLY
		// with no room snapshot: a snapshot + no file means the room's own
		// truth is live and a pause event is a genuine action (the
		// simultaneous-pause pin).
		if e.snap == nil && e.loadedAt.IsZero() {
			e.localPause = wantPause
			return
		}
		// F10 C1: the machinery window — mpv's loadfile/observer noise AND
		// a genuine window-key pause both land here before the file's first
		// position. HOLD the claim: the next poll proves it against mpv's
		// real state (match = post, mismatch = noise, discarded). The old
		// flat 5s swallow ate genuine pauses forever (W2-01) while the
		// snap!=nil side posted machinery "play" at a paused room (M2-09).
		// No file (loadedAt zero) is handled above / never a window.
		if !e.loadedAt.IsZero() && e.Clock.Since(e.loadedAt) < loadQuiet {
			e.localPause = wantPause
			p := wantPause
			e.heldPause = &p
			e.heldAt = e.Clock.Now()
			return
		}
		e.postFollowerPauseLocked(wantPause)
	case "seek":
		if !e.loadedAt.IsZero() && e.Clock.Since(e.loadedAt) < loadQuiet {
			// a fresh loadfile makes mpv emit a seek at the file head;
			// posting it would rewind the room to ~0 (late-join race, a
			// demoted impostor's own /play). shortcut: user scrubs inside
			// the window self-heal via the master heartbeat
			// F10 C6 (A10 W2-04): the swallow is now LOGGED — a silent
			// no-op explains nothing (the lone-scrub skip logs the same way)
			e.logf("scrub stays local — the file is still settling (loadQuiet)")
			return
		}
		if !e.Master && e.snap == nil {
			// F9: lone follower with no room snapshot — the local seek already
			// moved mpv; log honestly without waiting on a scrub worker.
			e.logf("scrub stays local — no master to tell yet")
			return
		}
		if e.Master {
			// Clear scrub baseline now so a poll arriving during the 150ms
			// settle window cannot double-post a poll-detected seek.
			e.lastPos = nil
		}
		// A5: settle + Pos() run on the coalesced off-goroutine scrub worker.
		e.enqueueScrub(scrubReq{master: e.Master, hasSnap: e.snap != nil, gen: e.loadGen})
	}
}

// postFollowerPauseLocked applies the follower's pause-post rules for a
// pause/unpause mpv event or a reconciled hold: the value+recency dedup
// eats the echo of our own actuation (same value inside the grace), a
// matching snapshot means the room already knows, everything else posts.
// Extracted by F10 C1 — the machinery window and the reconciliation both
// funnel here. Caller holds e.mu.
func (e *Engine) postFollowerPauseLocked(wantPause bool) {
	typ := "pause" // wire types are play/pause, mpv says pause/unpause
	if !wantPause {
		typ = "play"
	}
	if e.snap == nil {
		if e.postedPause != nil && *e.postedPause == wantPause &&
			!e.lastPost.IsZero() && e.Clock.Since(e.lastPost) < followerGrace {
			e.localPause = wantPause
			return
		}
		e.localPause = wantPause
		p := wantPause
		e.postedPause = &p
		e.lastPost = e.Clock.Now()
		e.postDiscrete(room.Event{Type: typ})
		return
	}
	if e.snap.paused == wantPause {
		return
	}
	// our own post is still pending: a heartbeat that was in flight
	// overwrote the snapshot mirror, and the late echo of our own
	// apply must not post the same state again (the room would
	// apply it twice)
	if e.postedPause != nil && *e.postedPause == wantPause &&
		!e.lastPost.IsZero() && e.Clock.Since(e.lastPost) < followerGrace {
		return
	}
	e.lastPost = e.Clock.Now()
	// mirror our post into the snapshot: the next heartbeat still carries
	// the pre-post state, and without the mirror a quick opposite-direction
	// user move is swallowed by the check above (python room_pause parity)
	e.snap.paused = wantPause
	p := wantPause
	e.postedPause = &p
	e.postDiscrete(room.Event{Type: typ})
}

// postScrub reads the settled scrub position OFF the engine lock (invoked by
// scrubLoop after seekSettle) and posts if the load generation still matches.
func (e *Engine) postScrub(req scrubReq) {
	t, ok := e.Player.Pos()
	if !ok {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.loadGen != req.gen {
		return // file changed during settle: scrub belongs to the previous load
	}
	if req.master {
		e.postDiscrete(room.Event{Type: "seek", T: t, File: e.loaded})
		e.lastPos = nil // poll scrub-check restarts fresh (no double post)
		return
	}
	if e.snap == nil && !req.hasSnap {
		// F9: the scrub itself already moved the local film — only the
		// post was skipped; say so instead of a silent divergence.
		e.logf("scrub stays local — no master to tell yet")
		return
	}
	e.lastPost = e.Clock.Now()
	e.postDiscrete(room.Event{Type: "seek", T: t, File: e.loaded})
}

// postDiscrete posts one discrete event and mirrors it in the local log:
// own SSE events are echo-filtered, so without this the actor's own
// terminal would never show their pause/play/seek.
func (e *Engine) postDiscrete(ev room.Event) error {
	err := e.post1(ev)
	switch ev.Type {
	case "pause":
		// our own pause: nobody else holds it. Without this the actor of
		// an earlier remote pause stayed stale and our own pause was
		// rendered as "paused by <them>" (the mpv window's space bar
		// posts through here).
		e.pausedBy = ""
		e.logf("> %s", ev.Type)
	case "play":
		// no reset needed: emitUi drops the actor when we are playing
		e.logf("> %s", ev.Type)
	case "seek":
		e.logf("> seek @%.1fs", ev.T)
	}
	return err
}

func (e *Engine) masterTick(s mpv.State) {
	if s.Partial {
		// MPV1: the property batch was truncated (mpv wedged mid-way).
		// The values are incomplete, so no heartbeat goes out: the room's
		// clock must not jump on a partial read.
		e.logf("> mpv sample truncated: no heartbeat this tick")
		return
	}
	if s.Pos == nil && !s.Idle {
		return // nothing loaded yet
	}
	if s.Pause != e.lastPause && !s.Idle {
		// a poll sampled while a remote pause was still landing can carry the
		// pre-pause state; posting it flaps play->pause room-wide (R-out1b).
		// Push events own transitions; the poll path is only a fallback for
		// missed events, so samples contradicting a fresh actuation are stale.
		if e.actuatePause != nil && *e.actuatePause != s.Pause && e.Clock.Since(e.lastActuate) < 3*time.Second {
			return
		}
		typ := "play"
		if s.Pause {
			typ = "pause"
		}
		e.postDiscrete(room.Event{Type: typ})
		e.lastPause = s.Pause
	}
	if s.Pos != nil {
		if e.lastPos != nil && abs(*s.Pos-*e.lastPos-PollSecs) > SeekScrubThreshold {
			e.postDiscrete(room.Event{Type: "seek", T: *s.Pos, File: e.loaded}) // user scrubbed
		}
		// S3: the heartbeat carries the media duration, so the server can
		// clamp a long-downtime join before EOF. Dur stays off the wire
		// while unknown (omitempty): an old server ignores it, and the
		// server keeps its last known value.
		e.post1(room.Event{Type: "position", T: *s.Pos, P: s.Pause, Dur: s.Dur, File: e.loaded})
		e.lastPos = s.Pos
		e.emitUi(s, 0) // master: no drift, but the status bar wants pos/paused
		return
	}
	// M1-B: the master is parked at EOF (the film ended, the queue may be
	// empty). It must keep heartbeating: these posts HOLD the room's
	// clock claim — a parked master used to lose it after 45s, and a
	// second --master could then steal the clock silently (M1-B) — and
	// they keep the followers from showing a false "stale" chip. The room
	// is at the end (p=true), so the server ages the position no further.
	if e.lastPos != nil {
		e.post1(room.Event{Type: "position", T: *e.lastPos, P: true, Dur: e.dur, File: e.loaded})
	}
}

func (e *Engine) followerTick(s mpv.State) {
	if !e.lastPost.IsZero() && e.Clock.Since(e.lastPost) < followerGrace {
		// we just acted (dual control): give the master's heartbeat time
		// to reflect it before self-correcting back
		e.emitUi(s, 0)
		return
	}
	if e.snap.paused != s.Pause {
		// self-heal: converge to the master's playback state even if the
		// discrete play/pause event never arrived. Emit with the TARGET state:
		// s.Pause is pre-actuation and the next poll is 2s away — without this
		// the follower UI sits on a stale ▶/⏸ while mpv is already there.
		// This runs BEFORE the stale gate on purpose: converging to the
		// room's pause is local and reversible (setPause posts nothing) —
		// the gate exists to stop WIRE actions, not to keep the follower
		// playing in a paused room.
		e.setPause(e.snap.paused)
		e.retryTyp = "" // F11 C1: the self-heal adoption supersedes a failed post's stamp
		if !e.snap.paused {
			// P1: heartbeat self-heal resumed playback (a discrete "play" was
			// missed) — reset stall state so future stalls still fire and
			// UiState.Mechanical does not stay stuck true.
			e.autoPaused = false
			e.mechPause = false
			e.behind = 0
		}
		e.emitUi(mpv.State{Pos: s.Pos, Pause: e.snap.paused, Cache: s.Cache, Volume: s.Volume, Muted: s.Muted, Sub: s.Sub, Layout: s.Layout}, 0)
		return
	}
	if e.snap.paused {
		e.setSpeedLocked(1) // paused: clear any tempo nudge for a clean resume
		e.emitUi(s, 0)      // both paused: hold position — the UI still tracks mpv
		return
	}
	// m2-S1: only a LIVE master can starve us. A silent heartbeat means
	// the room's clock is unknown: pausing it would punish the follower
	// for the master's silence, and chasing the stale snapshot would
	// flush the cache for nothing. The UI shows the stale chip instead.
	if e.Clock.Since(e.snap.beat) > staleAge {
		e.behind = 0
		e.emitUi(s, 0)
		return
	}
	// age must not grow while the master stands still
	expected := e.snap.t + e.Clock.Since(e.snap.at).Seconds()
	drift := *s.Pos - expected
	// m2-S2: a resume (sleep, suspend, a long outage) is a jump, not
	// starvation: re-seek once, give the cache time to refill, and never
	// pause the room for it.
	if drift < -resumeJump && !e.resumeSeen {
		e.resumed = true
		e.resumeSeen = true
		e.behind = 0
		e.resumeTil = e.Clock.Now().Add(resumeBound)
		e.seekTo(expected)
		e.emitUi(s, drift)
		return
	}
	// M2-b: the resume episode follows the CACHE, not the clock. While
	// mpv is still filling there is no seek storm and no room pause (a
	// slow link needs more than the old fixed 30s — W5); the episode ends
	// as soon as the follower converges. The bound is the honest backstop:
	// a resume that never converges must still reach the normal stall
	// logic (a broken link must not be pause-proof forever).
	if e.resumed {
		switch {
		case !e.Clock.Now().Before(e.resumeTil):
			// the bound expired: the episode is over (the flag is cleared —
			// P3-3) but the jump stays unresolved, so the SAME jump is not
			// mistaken for a new resume (which would move the deadline
			// forever — master-2 P2-1)
			e.resumed = false
			e.resumeTil = time.Time{}
		case !s.Buffering && abs(drift) <= Tolerance:
			e.resumed = false // converged: the episode is over
			e.resumeSeen = false
			e.resumeTil = time.Time{}
		default:
			e.behind = 0
			e.emitUi(s, drift)
			return
		}
	}
	if s.Buffering {
		// mpv says the cache is dry. Feed the same stall counter as the
		// behind-live detector: the play event resets it, so a resume into a
		// still-dry cache re-pauses only after the full runway (no 2 s
		// duplicate), and we never seek while the cache is dry (F2).
		e.behind++
		if e.behind >= stallTicks {
			e.stallBlock(s)
			return
		}
		e.setSpeedLocked(1)
		e.emitUi(s, drift)
		return
	}
	e.emitUi(s, drift)
	switch {
	case drift < -Tolerance:
		// behind live. A healthy player converges one tick after the seek
		// below; one that lands behind again is starving (WAN link below the
		// file's bitrate) — chasing it with seeks would flush the filling
		// cache every 2s (seek-storm, F2), so stall after stallTicks.
		e.behind++
		if e.behind >= stallTicks {
			e.stallBlock(s)
			return
		}
		e.seekTo(expected) // probe seek: one chance to converge before stalling
	case abs(drift) > Tolerance:
		e.behind = 0
		e.resumed = false // we caught up: the next jump is a new resume
		e.resumeSeen = false
		e.seekTo(expected) // ahead of live: clock jump or a lagging master
	case abs(drift) > speedBand:
		e.behind = 0
		e.resumed = false
		e.resumeSeen = false
		// smooth converge: a small tempo nudge instead of a visible seek
		e.setSpeedLocked(1 + clamp(-drift*0.1, -speedAdj, speedAdj))
	default:
		e.behind = 0
		e.resumed = false
		e.resumeSeen = false
		e.setSpeedLocked(1) // inside the dead zone: plain 1x
	}
}

// stallBlock: the follower is starving while the room plays — typically a
// WAN link below the file's bitrate. Never hard-seek: the seek would
// flush the cache that is filling, re-stall and repeat every tick
// (seek-storm, F2). The true backlog shows as drift; the room is paused
// once so the cache can refill. No auto-resume: a wire pause carries no
// owner, auto-resuming could fight a deliberate pause — humans press play.
func (e *Engine) stallBlock(s mpv.State) {
	e.setSpeedLocked(1)
	expected := e.snap.t + e.Clock.Since(e.snap.at).Seconds()
	if !e.autoPaused {
		e.autoPaused = true
		e.snap.paused = true // mirror our post: heartbeats carry the pre-post state briefly
		e.pausedBy = ""      // our own stall pause: no actor
		e.lastPost = e.Clock.Now()
		// the marker travels on the wire: the other side must not blame a
		// human for a pause the room asked for by itself (m2-S2)
		// W3: the post rides the same starving link that caused the stall
		// — so a failure is the EXPECTED one there. The re-arm happens in
		// onPostFailed (the post is asynchronous: the caller must not wait
		// for the network, ISSUE-6).
		e.postDiscrete(room.Event{Type: "pause", Mechanical: true})
		e.mechPause = true // mechanical: nobody pressed anything (m2-S2)
		// F8: the OSD rides the tell queue — no direct player call under e.mu
		e.tell(tell{kind: tellOSDText, s: "buffering - room paused; press play when ready", ms: 4000})
	}
	e.emitUi(s, *s.Pos-expected)
}

func (e *Engine) emitUi(s mpv.State, drift float64) {
	if e.Ui == nil {
		return
	}
	roomHasSnap := e.snap != nil // F9: honest has-snapshot (drift/alone chips)
	// follower only: a heartbeat older than staleAge means the master's
	// heartbeats stopped — the drift number below is then meaningless.
	// The heartbeat age is measured on its own stamp (snap.beat): the
	// snapshot's anchor (snap.at) is re-anchored by a discrete play event
	// (R5), which would hide a dead master.
	// F6 D1: an IDLE local player means the film ENDED — the master's
	// heartbeats stop with the file (m2-S1's rule: only a LIVE master can
	// starve us). An ended film is not a missing master, so the flag must
	// not fire there (M1 semantics: EOF != a lost master).
	stale := !e.Master && e.snap != nil && !s.Idle && e.Clock.Since(e.snap.beat) > staleAge
	by := e.pausedBy
	if !s.Pause {
		by = "" // playing: the chip is not shown, the actor is moot
	}
	select {
	case e.Ui <- UiState{Drift: drift, Pos: s.Pos, Dur: e.dur, File: e.loaded, Paused: s.Pause, Cache: s.Cache, Volume: s.Volume, Muted: s.Muted, Stale: stale, PausedBy: by, Mechanical: e.mechPause, Sub: s.Sub, Layout: s.Layout, Room: roomHasSnap, Lobby: e.lobby}:
	default:
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func clamp(f, lo, hi float64) float64 {
	if f < lo {
		return lo
	}
	if f > hi {
		return hi
	}
	return f
}
