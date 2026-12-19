// Package ui renders the Bubble Tea control surface: a two-line header
// (identity/connection, now-playing clock), a full-width progress bar, a
// fixed chat viewport (engine chatter renders dim and collapses while
// consecutive), a queue-preview footer and a pinned input line. Framed
// with lipgloss; 256-color safe; single render path from 80x24 up.
package ui

import (
	"fmt"
	"math"
	"math/rand"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"watchparty/client-go/internal/cmd"
	"watchparty/client-go/internal/mpv"
	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

const (
	logCap       = 500
	histCap      = 100
	durProbes    = 20   // duration fetch retries after a load (500ms apart)
	dashMin      = 100  // two-column dashboard needs this many columns
	dashMinH     = 20   // ... and this many rows; narrower falls back to the stacked layout
	seekStep     = 5.0  // ctrl+arrow nudge, seconds
	seekStepBig  = 30.0 // ctrl+shift+arrow nudge: the whole-movie cadence (F5)
	volStepUI    = 5.0  // F5 local volume nudge, percent (the OSD hint)
	subDelayStep = 0.5  // v1.8.0 local subtitle-timing nudge, seconds

	resizeSettle = 100 * time.Millisecond // A4: the resize-storm debounce window
	sysRows      = 30                     // system tail lines in the dashboard
	eqBars       = 40                     // vibe equalizer column budget (widest terminal)
	eqPeriod     = 150 * time.Millisecond
	zenDimAfter  = 15 * time.Minute // zen only: messages older than this fade out
	wrapFloor    = 12               // wrapIndented's minimum line width; a chat prefix leaves it for the body
)

// resizeSettleMsg closes the A4 debounce window: the layout re-syncs once
// after the storm instead of per event.
type resizeSettleMsg struct{}

type mode int

const (
	modeInput mode = iota
	modePick
	modePanels
)

// pickAction is what the picker's enter key does: play the file or add
// it to the room queue. Bare /play opens the picker in play mode, bare
// /queue in queue mode (F4): the queue action must be reachable without
// knowing the hidden q shortcut.
type pickAction int

const (
	pickActPlay pickAction = iota
	pickActQueue
)

// entryKind separates human messages from machine chatter: chat renders
// bright, engine/event lines render dim and collapse while consecutive.
type entryKind int

const (
	entChat entryKind = iota
	entEngine
	entEvent
)

type entry struct {
	kind entryKind
	nick string // chat only
	own  bool   // chat only: the LOCAL echo (typed here). An inbound event never sets it, whatever the display name
	text string
	at   time.Time // chat only: timestamp gutter + same-nick grouping
}

var (
	frame   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1)
	dim     = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	statLbl = lipgloss.NewStyle().Foreground(lipgloss.Color("245")) // stat labels: readable, never competes with values
	title   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))

	roleStyle = map[string]lipgloss.Style{
		"master":   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3")),
		"follower": lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6")),
	}
	connStyle = map[string]lipgloss.Style{
		"connected":    lipgloss.NewStyle().Foreground(lipgloss.Color("2")),
		"reconnecting": lipgloss.NewStyle().Foreground(lipgloss.Color("1")),
		"lost":         lipgloss.NewStyle().Foreground(lipgloss.Color("1")),
		"connecting":   dim,
	}
	playingStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	pausedStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	errStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	joinStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	leftStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	noticeStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	seekStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	loadStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	nickColors   = []lipgloss.Color{"205", "45", "214", "84", "117", "212"}
	pickCur      = lipgloss.NewStyle().Bold(true).Reverse(true)
	timeStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("243"))
	gutStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	keyStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15"))
	// per-box border colors: each panel reads at a glance
	bordPlay      = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	bordPause     = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	bordIdle      = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	bordWatch     = lipgloss.NewStyle().Foreground(lipgloss.Color("141"))
	bordQueue     = lipgloss.NewStyle().Foreground(lipgloss.Color("205"))
	bordQueueIdle = lipgloss.NewStyle().Foreground(lipgloss.Color("168")) // muted orchid: same family, quieter
	bordSys       = lipgloss.NewStyle().Foreground(lipgloss.Color("208"))
	bordChat      = lipgloss.NewStyle().Foreground(lipgloss.Color("75"))
	bordMsg       = lipgloss.NewStyle().Foreground(lipgloss.Color("179"))
	bordVibe      = lipgloss.NewStyle().Foreground(lipgloss.Color("84"))
)

// nudgeRe matches speed-nudge log lines ("[1.050]"): pure chatter whose
// live value is already visible as the footer drift chip.
var nudgeRe = regexp.MustCompile(`^\[\d+\.\d+\]$`)

// usageTUI is the slash-style command reference shown in the TUI; the
// bare-verb syntax stays in cmd.Usage for the headless test harness.
const usageTUI = "commands: /list · /pick · /play [file] · /queue [file] · /sub [sub] · /subdelay <±sec> · /skip · /invite · /panel [pane] · /chat <msg> · /quit · /help — plain text is chat · enter on empty input resumes the last-watched lobby · tab completes · ctrl+space play/pause · ctrl+←/→ ±5s · ctrl+shift+←/→ ±30s · alt+p play/pause · alt+←/→ ±5s · ctrl+↑/↓ volume · alt+↑/↓ sub-delay ±0.5s · alt+m mute · ctrl+p files · F1 keys · F2 panels · ctrl+z movie mode · ctrl+g system pane"

func nickStyle(nick string) lipgloss.Style {
	h := 0
	for _, r := range nick {
		h += int(r)
	}
	return lipgloss.NewStyle().Bold(true).Foreground(nickColors[h%len(nickColors)])
}

type Model struct {
	nick          string
	master        bool
	api           *room.Client
	player        *mpv.Player
	osdHook       func(string) // test seam for the OSD hint (nil = the mpv window)
	engine        *sync.Engine
	input         textinput.Model
	spin          spinner.Model  // connecting screen (pre-WindowSizeMsg)
	vp            viewport.Model // chat pane
	sysVp         viewport.Model // system tail: events + engine lines
	lastErr       string         // input-row feedback until the next keystroke
	log           []entry
	peers         map[string]bool
	now           string
	invite        string   // address to invite people to (server hello "invite")
	inviteAlt     string   // second invite address (server hello "inviteAlt")
	queue         []string // server queue state (hello/queue events)
	pickerLatched bool     // L1 §7: the master auto-picker fired once (first hello)
	files         []string // last known video list (typo guard, any filesMsg)
	st            *sync.UiState
	conn          string // connecting | connected | reconnecting | lost
	connSince     time.Time
	retry         int // reconnect attempts since the last connect
	retryDelay    int // current backoff in seconds
	duration      float64
	durCache      map[string]float64 // known file durations: a reload paints the bar instantly
	lostAt        time.Time          // when the connection dropped (reconnect delta)
	mode          mode
	pickRaw       []string // unfiltered server files for the open picker
	pickItems     []string // visible (filtered) files in the picker
	pickCursor    int
	pickAct       pickAction      // what enter does in the picker: play or enqueue
	pickLoading   bool            // true while fetchFiles is in flight for the picker
	pickErr       string          // non-empty when the picker's file load failed
	pickFilter    string          // local filename filter query inside the picker
	pickFiltering bool            // true while typing the picker's / filter
	panelCursor   int             // cursor row inside the F2 / /panel overlay
	subsFor       string          // video name subsCache belongs to
	subsCache     []string        // last fetched sidecar subtitles for /sub completion
	pendingQueue  map[string]bool // in-flight enqueue requests (prevents duplicate posts)
	hist          []string        // input history, newest last
	histIdx       int             // -1 = live editing
	draft         string          // saved while browsing history
	zen           bool            // movie-night mode: one status line + input only
	nowOff        bool            // /panel now: Now Playing band/header+bar hidden
	watchOff      bool            // /panel watchers: Watchers panel hidden
	queueOff      bool            // /panel queue: Queue panel / footer hidden
	sysOff        bool            // ctrl+g / /panel system: system pane hidden
	eqOff         bool            // /panel eq: equalizer panel hidden
	chatOff       bool            // /panel chat: chat history pane hidden
	helpOpen      bool            // F1: the keys pane is up (UI-1) — it owns navigation and confirmation until F1/esc closes it
	helpVp        viewport.Model  // the keys pane's own viewport: its scroll state is neither the chat's nor the picker's
	helpW         int             // the width helpVp's rows were folded for (re-folded only when it changes)
	subInFlight   map[subKey]bool // /sub probes still answering: duplicate guard
	lastCSIHint   time.Time       // unknown-key-sequence hint rate limit (F9)
	resizing      bool            // A4: a resize storm is in flight (the settle re-syncs)
	gone          []string        // departed nicks, shown offline (cap 5)
	eq            []float64       // vibe equalizer bar heights 0..1
	eqArmed       bool            // an eqTick timer is currently in flight
	compOpen      bool            // Tab menu of command/file completions
	compItems     []compItem
	compCursor    int
	compFile      bool // completing a file argument (vs a verb)
	compVerb      string
	compWord      string
	width         int
	height        int
}

// compItem is one row of the Tab completion menu.
type compItem struct {
	text string
	desc string
}

func New(nick string, api *room.Client, player *mpv.Player, master bool, engine *sync.Engine) Model {
	in := textinput.New()
	in.Placeholder = "type to chat · /pick /list /help"
	in.Focus()
	// sane defaults so the first frame renders before WindowSizeMsg arrives
	// (and in size-less ptys used by the test harness)
	m := Model{
		nick: nick, master: master, api: api, player: player, engine: engine,
		input: in, peers: map[string]bool{}, conn: "connecting",
		durCache: map[string]float64{},
		spin:     spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(dim)),
		histIdx:  -1, width: 80, height: 24,
		vp: viewport.New(76, 14), sysVp: viewport.New(76, 2),
		helpVp: viewport.New(76, 14),
	}
	return m.syncLayout()
}

func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{textinput.Blink}
	if m.height == 0 {
		cmds = append(cmds, m.spin.Tick)
	}
	if m.eqLive() {
		cmds = append(cmds, tea.Tick(eqPeriod, eqTick))
	}
	return tea.Batch(cmds...)
}

// eqLive reports whether the decorative equalizer is visible and animating.
func (m Model) eqLive() bool {
	return !m.zen && !m.eqOff && m.dashOn() && m.vibeH() > 0 &&
		m.st != nil && m.st.Pos != nil && !m.roomPaused()
}

// maybeArmEq arms at most one eqTick timer when entering a live equalizer
// state; idle, paused, zen, and stacked modes incur zero equalizer ticks.
func (m Model) maybeArmEq(c tea.Cmd) (Model, tea.Cmd) {
	if m.eqLive() && !m.eqArmed {
		m.eqArmed = true
		if c == nil {
			return m, tea.Tick(eqPeriod, eqTick)
		}
		return m, tea.Batch(c, tea.Tick(eqPeriod, eqTick))
	}
	return m, c
}

// eqTick drives the vibe equalizer animation.
func eqTick(time.Time) tea.Msg { return eqTickMsg{} }

type eqTickMsg struct{}

type StreamClosedMsg struct{}
type MpvExitedMsg struct{}
type ReconnectingMsg struct {
	Note  string
	Delay int // current backoff seconds
	Try   int // reconnect attempt number (1-based)
}
type EngineLogMsg struct{ Line string } // engine log line (stderr writes would corrupt the frame)
type errMsg struct {
	action string
	err    error
}
type enqueuedMsg struct {
	name string
	err  error
}
type filesMsg struct {
	files []string
	err   error
}
type loadedMsg struct{ name string } // own load finished (server never echoes it back)
type durationMsg struct {            // mpv duration for the file named below
	name string
	dur  float64
}

func postEvent(api *room.Client, ev room.Event) tea.Cmd {
	return func() tea.Msg {
		if err := api.Post(ev); err != nil {
			return errMsg{err: err}
		}
		return nil
	}
}

func postChat(api *room.Client, nick, text string) tea.Cmd {
	preview := fitWidth(sanitizeText(text), 24)
	return func() tea.Msg {
		if err := api.Post(room.Event{Type: "chat", Nick: nick, Text: text}); err != nil {
			return errMsg{action: fmt.Sprintf("send %q", preview), err: err}
		}
		return nil
	}
}

func enqueueFile(api *room.Client, name string) tea.Cmd {
	return func() tea.Msg {
		return enqueuedMsg{name: name, err: api.Post(room.Event{Type: "enqueue", Name: name})}
	}
}

// playFile mirrors client.py's play: route through engine.Play when an
// engine with a player is wired so the load shares resetForFileLocked and
// rides postQueue/Drain (eliminating stale-paused loads and failed-POST
// wrong-file lockouts). Falls back to direct StartLoad + Post when tests
// run without an engine player.
func playFile(pl *mpv.Player, api *room.Client, engine *sync.Engine, name string) tea.Cmd {
	return func() tea.Msg {
		if engine != nil && engine.Player != nil {
			if err := engine.Play(name); err != nil {
				return errMsg{action: "play " + name, err: err}
			}
			return loadedMsg{name}
		}
		if _, err := pl.StartLoad(name); err != nil {
			return errMsg{action: "play " + name, err: err}
		}
		if engine != nil {
			engine.OwnLoad(name)
		}
		if err := api.Post(room.Event{Type: "load", Name: name}); err != nil {
			return errMsg{action: "play " + name, err: err}
		}
		return loadedMsg{name}
	}
}

func fetchFiles(api *room.Client) tea.Cmd {
	return func() tea.Msg {
		files, err := api.Files()
		return filesMsg{files, err}
	}
}

// fetchDuration polls mpv for the duration of the current file; loadfile is
// async so a fresh load needs a few probes before the property exists.
func (m Model) fetchDuration(name string) tea.Cmd {
	pl := m.player
	if pl == nil {
		return func() tea.Msg { return nil } // no player (tests): nothing to probe
	}
	wantSuffix := "/v/" + url.PathEscape(name)
	return func() tea.Msg {
		for i := 0; i < durProbes; i++ {
			if p, err := pl.Get("path"); err == nil {
				if ps, ok := p.(string); ok && ps != "" && !strings.HasSuffix(ps, wantSuffix) {
					return nil // mpv moved on to another file: do not poison durCache
				}
			}
			if v, err := pl.Get("duration"); err == nil && v != nil {
				if d, ok := v.(float64); ok && d > 0 {
					return durationMsg{name, d}
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		return nil
	}
}

// setFile points the UI at a file: a duration we already measured paints
// the bar instantly (no mpv re-probe), an unknown one is probed in the
// background.
func (m Model) setFile(name string) (Model, tea.Cmd) {
	m.now = name
	// F10 C5 (A10 tiebreak): the old film's clock must not paint under the
	// new name — no UiState exists for this file yet, so every frame in the
	// gap renders the honest "no position yet" until the engine's first
	// sample lands.
	m.st = nil
	if d, ok := m.durCache[name]; ok {
		// known duration: the bar renders instantly, but the file behind
		// the name may have been replaced (a new cut of the same film) —
		// one background probe corrects it
		m.duration = d
		return m, m.fetchDuration(name)
	}
	m.duration = 0
	return m, m.fetchDuration(name)
}

func (m Model) addEntry(e entry) Model {
	m.log = append(m.log, e)
	if len(m.log) > logCap {
		m.log = m.log[len(m.log)-logCap:]
	}
	return m
}

// sanitizeText strips ANSI escape sequences (CSI/OSC/DCS/etc.) and C0/DEL
// control characters from untrusted peer/server text before rendering.
func sanitizeText(s string) string {
	s = ansi.Strip(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' {
			b.WriteByte(' ')
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// logChat records an INBOUND chat line (SSE event): never ours, even when
// the display name matches — the room layer already drops our own echoes by
// sender id, and the roster is nick-unique.
func (m Model) logChat(nick, text string) Model {
	return m.addEntry(entry{kind: entChat, nick: sanitizeText(nick), text: sanitizeText(text), at: time.Now()})
}

// logOwn records the local echo of a line typed here (the server never
// reflects our own chat back). Ownership comes from this call site, never
// from the nickname: it decides the side in a two-person room.
func (m Model) logOwn(text string) Model {
	return m.addEntry(entry{kind: entChat, nick: sanitizeText(m.nick), own: true, text: sanitizeText(text), at: time.Now()})
}

func (m Model) logEvent(text string) Model {
	return m.addEntry(entry{kind: entEvent, text: text})
}

func (m Model) logEngine(text string) Model {
	if nudgeRe.MatchString(strings.TrimSpace(text)) {
		return m // speed-nudge chatter: the footer drift chip shows it live
	}
	return m.addEntry(entry{kind: entEngine, text: text})
}

func (m Model) logf(format string, args ...any) Model {
	return m.logEngine(fmt.Sprintf(format, args...))
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m, c := m.update(msg)
	m, c = m.maybeArmEq(c)
	return m.syncViewport(), c
}

func (m Model) update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		// A4: a terminal drag fires dozens of resizes per second; the layout
		// join is not free. The FIRST resize applies (feedback is instant),
		// the rest of the storm only updates the dims, and a settle tick
		// re-runs the layout once the storm passes.
		m.width, m.height = msg.Width, msg.Height
		if m.resizing {
			return m, nil
		}
		m.resizing = true
		return m.syncLayout(), tea.Tick(resizeSettle, func(time.Time) tea.Msg { return resizeSettleMsg{} })
	case resizeSettleMsg:
		m.resizing = false
		return m.syncLayout(), nil
	case tea.MouseMsg: // wheel scrolls chat; a click on the bar seeks
		if c := m.barClick(msg); c != nil {
			return m, c
		}
		var c tea.Cmd
		if m.helpOpen { // the keys pane owns the wheel (it has nothing to click through)
			m.helpVp, c = m.helpVp.Update(msg)
		} else {
			m.vp, c = m.vp.Update(msg)
		}
		return m, c
	case tea.KeyMsg:
		if m.helpOpen { // the visible keys pane owns navigation and confirmation first (UI-1)
			hm, c, owned := m.helpKeys(msg)
			if owned {
				return hm, c
			}
		}
		if m.mode == modePick {
			return m.pickKeys(msg)
		}
		if m.mode == modePanels {
			return m.panelKeys(msg)
		}
		return m.inputKeys(msg)
	default:
		// shortcut: tea.unknownCSISequenceMsg is unexported upstream
		// (bubbletea v1.3.10), so the match is by type NAME; revisit when
		// the module exports the type.
		if fmt.Sprintf("%T", msg) == "tea.unknownCSISequenceMsg" {
			m = m.csiHint(fmt.Sprintf("%v", msg))
		}
	case spinner.TickMsg:
		if m.height > 0 {
			return m, nil // connecting screen is gone; stop idle ticks
		}
		var sc tea.Cmd
		m.spin, sc = m.spin.Update(msg)
		return m, sc
	case eqTickMsg:
		m = m.stepEq()
		if !m.eqLive() {
			m.eqArmed = false
			return m, nil
		}
		m.eqArmed = true
		return m, tea.Tick(eqPeriod, eqTick)
	case room.Event:
		m, c := m.onEvent(msg)
		return m.syncLayout(), c
	case sync.UiState:
		st := msg
		m.st = &st
		if st.Dur > 0 && st.File != "" {
			if m.durCache == nil {
				m.durCache = map[string]float64{}
			}
			m.durCache[st.File] = st.Dur
			if m.now == "" || st.File == m.now {
				m.duration = st.Dur
			}
		}
		return m.syncLayout(), nil
	case subMsg: // the /sub probe answered (off the update thread)
		delete(m.subInFlight, msg.key) // the guard clears on answer AND cancel
		if msg.err != nil {
			// F1: a failed listing says so — "no sidecar subtitles for X"
			// would be a lie about a server we never reached.
			return m.failf("subs: could not list (%v)", msg.err)
		}
		if msg.video != m.now { // the room moved on while the probe ran
			if msg.name == "" {
				return m, nil // a stale list is noise
			}
			return m.failf("the room moved to %s — /sub %s cancelled", m.now, msg.name)
		}
		if msg.name == "" {
			m.subsFor = msg.video
			m.subsCache = append([]string(nil), msg.subs...)
			if len(msg.subs) == 0 {
				return m.logf("> no sidecar subtitles for %s", msg.video), nil
			}
			m = m.logf("> subtitles for %s (attach with /sub <name>):", msg.video)
			for _, s := range msg.subs {
				m = m.logf("  %s", s)
			}
			return m, nil
		}
		m.subsFor = msg.video
		m.subsCache = append([]string(nil), msg.subs...)
		if !slices.Contains(msg.subs, msg.name) {
			return m.failf("no such subtitle for %s (try bare /sub)", msg.video)
		}
		// F10 C4 (A10 W2-03): the attach rides the personal tell lane — a
		// wedged mpv can no longer hold the Update thread for the 2s write
		// deadline. F11 C4 (A11-F6): the OSD/pane line moved INSIDE the tell
		// (shown only on attach success) — the enqueue no longer claims a
		// change that has not happened.
		if m.engine != nil {
			m.engine.SubAttach(msg.name)
			return m, nil
		} else if err := m.player.AttachSub(msg.name); err != nil {
			return m.failf("sub attach failed: %v", err)
		}
		return m.logf("> sub %s attached (j switches tracks in the player window)", msg.name), nil
	case filesMsg:
		m.pickLoading = false
		if msg.err != nil {
			m.lastErr = msg.err.Error()
			if m.mode == modePick {
				m.pickErr = msg.err.Error()
				return m.logf("> files: %s", msg.err), nil
			}
			return m.logf("> err: %s", msg.err), nil
		}
		m.pickErr = ""
		m.files = msg.files // cache even outside pick mode (typo guard)
		if m.mode == modePick {
			m.pickRaw = msg.files
			return m.applyPickFilter(), nil
		}
		for _, f := range msg.files {
			m = m.logf("  %s", f)
		}
	case enqueuedMsg:
		delete(m.pendingQueue, msg.name)
		if msg.err != nil {
			return m.failf("queue %s failed: %v", msg.name, msg.err)
		}
		return m.logf("> queued %s", msg.name), nil
	case errMsg:
		if msg.action != "" {
			return m.failf("%s failed: %v", msg.action, msg.err)
		}
		m.lastErr = msg.err.Error()
		return m.logf("> err: %s", msg.err), nil
	case ReconnectingMsg:
		m.conn = "reconnecting"
		m.retry, m.retryDelay = msg.Try, msg.Delay
		if m.lostAt.IsZero() {
			m.lostAt = time.Now() // the outage starts now (C4)
		}
		return m.logEngine(msg.Note), nil
	case EngineLogMsg:
		return m.logEngine(msg.Line), nil
	case StreamClosedMsg:
		m.conn = "lost"
		m.connSince = time.Time{}
		if m.lostAt.IsZero() {
			m.lostAt = time.Now()
		}
		return m.logEngine("> connection closed"), nil
	case MpvExitedMsg:
		return m.logEngine("> mpv exited or stopped talking - restart the client"), tea.Quit
	case loadedMsg: // the server never echoes our own load back to us
		if m.engine == nil || m.engine.Player == nil {
			// When engine.Play ran with a player, engine already logged "> playing <name>"
			// on StartLoad success; log here on completion for fallback/test paths.
			m = m.logf("> playing %s", msg.name)
		}
		if msg.name != m.now {
			var c tea.Cmd
			m, c = m.setFile(msg.name)
			return m.syncLayout(), c
		}
	case durationMsg:
		if msg.dur > 0 && (msg.name == m.now || m.now == "") {
			if m.durCache == nil {
				m.durCache = map[string]float64{}
			}
			m.durCache[msg.name] = msg.dur
			if msg.name == m.now {
				m.duration = msg.dur
				return m.syncLayout(), nil
			}
		}
	}
	return m, nil
}

// inputKeys handles typing plus history browsing and viewport scrolling.
// osd shows a short hint in the mpv window: the movie window is often
// hidden behind the TUI, so the log line alone is invisible feedback.
// LOCAL ONLY — the OSD never touches the room (F6 D3). F8: the hint rides
// the engine's tell worker — Update never waits on the pipe.
func (m Model) osd(text string) {
	if m.osdHook != nil {
		m.osdHook(text)
		return
	}
	if m.engine != nil {
		m.engine.OSDShow(text, 1500)
		return
	}
	if m.player == nil {
		return
	}
	_ = m.player.ShowText(text, 1500)
}

func (m Model) inputKeys(msg tea.KeyMsg) (Model, tea.Cmd) {
	if m.compOpen { // the completion menu owns the keys while open
		switch msg.String() {
		case "enter":
			m.acceptMenu()
			return m.syncLayout(), nil
		case "up":
			m.compCursor = max(0, m.compCursor-1)
			return m, nil
		case "down", "tab":
			if m.compCursor < len(m.compItems)-1 {
				m.compCursor++
			}
			return m, nil
		case "esc":
			m.compOpen = false
			return m.syncLayout(), nil
		}
	}
	switch msg.String() {
	case "enter":
		m.compOpen = false
		m, c := m.submit()
		return m.syncLayout(), c
	case "ctrl+c":
		return m, tea.Quit
	case "tab":
		m, c := m.complete()
		return m.syncLayout(), c
	case "ctrl+@", "\x00": // ctrl+space sends NUL: play/pause without leaving the chat
		// (on Windows bubbletea delivers ctrl+space as a NUL rune, not as
		// "ctrl+@" — both spellings must toggle)
		if m.engine != nil {
			m.engine.PauseToggle()
		}
		return m, nil
	case "ctrl+left", "ctrl+right":
		if m.engine != nil {
			dt := -seekStep
			if msg.String() == "ctrl+right" {
				dt = seekStep
			}
			if !m.engine.SeekBy(dt) {
				return m.failf("nothing is playing — nothing to seek (use /play or /pick)")
			}
			m.osd(fmt.Sprintf("%+.0fs", dt)) // F6 D3: the mpv window shows the nudge
		}
		return m, nil
	case "ctrl+shift+left", "ctrl+shift+right",
		"shift+left", "shift+right",
		"alt+shift+left", "alt+shift+right": // F5 cadence; F9 aliases for
		// terminals that collapse or eat the ctrl+shift chord
		if m.engine != nil {
			dt := -seekStepBig
			if s := msg.String(); s == "ctrl+shift+right" || s == "shift+right" || s == "alt+shift+right" {
				dt = seekStepBig
			}
			if !m.engine.SeekBy(dt) {
				return m.failf("nothing is playing — nothing to seek (use /play or /pick)")
			}
			m.osd(fmt.Sprintf("%+.0fs", dt))
		}
		return m, nil
	case "alt+p": // conhost-proof alias: same toggle as ctrl+space
		if m.engine != nil {
			m.engine.PauseToggle()
		}
		return m, nil
	case "alt+left", "alt+right": // conhost-proof alias: same nudges as ctrl+arrows
		if m.engine != nil {
			dt := -seekStep
			if msg.String() == "alt+right" {
				dt = seekStep
			}
			if !m.engine.SeekBy(dt) {
				return m.failf("nothing is playing — nothing to seek (use /play or /pick)")
			}
			m.osd(fmt.Sprintf("%+.0fs", dt))
		}
		return m, nil
	case "ctrl+up", "ctrl+down": // F5: LOCAL volume — never posted to the room
		if m.engine != nil {
			// F10 C6 (A10 W2-06): the OSD text rides the SAME tell as the
			// action (volumeNudge carries it) — a dropped action can no
			// longer leave an OSD claiming a change that never happened.
			if msg.String() == "ctrl+up" {
				m.engine.VolumeUp()
			} else {
				m.engine.VolumeDown()
			}
		}
		return m, nil
	case "alt+m": // mute. NOT ctrl+m: terminals send CR for it (== enter),
		// so ctrl+m is a dead key by physics — alt carries the mute key instead
		if m.engine != nil {
			m.engine.VolumeMute()
			// the polled flag is the pre-toggle state: name the state we
			// EXPECT (the next poll corrects it if mpv refused)
			if m.st != nil && m.st.Muted {
				m.osd("unmuted")
			} else {
				m.osd("muted")
			}
		}
		return m, nil
	case "alt+up", "alt+down": // v1.8.0: LOCAL subtitle timing — never posted
		if m.engine != nil {
			d := -subDelayStep
			if msg.String() == "alt+up" {
				d = subDelayStep
			}
			m.engine.SubDelayBy(d)
			m.osdSubDelay()
		}
		return m, nil
	case "ctrl+z": // movie-night mode: one status line + chat + input
		m.zen = !m.zen
		return m.syncLayout(), nil
	case "ctrl+g": // system pane toggle: hide the machine chatter
		m.sysOff = !m.sysOff
		return m.syncLayout(), nil
	case "f1": // the keys pane (UI-1): it owns navigation while it is up
		return m.openHelp()
	case "f2": // interactive Panels toggle overlay
		return m.openPanels()
	case "esc":
		m.input.SetValue("")
		m.vp.GotoBottom()
	case "up":
		if len(m.hist) > 0 {
			if m.histIdx == -1 {
				m.draft, m.histIdx = m.input.Value(), len(m.hist)-1
			} else if m.histIdx > 0 {
				m.histIdx--
			}
			m.input.SetValue(m.hist[m.histIdx])
		}
	case "down":
		if m.histIdx != -1 {
			if m.histIdx < len(m.hist)-1 {
				m.histIdx++
				m.input.SetValue(m.hist[m.histIdx])
			} else {
				m.histIdx = -1
				m.input.SetValue(m.draft)
			}
		}
	case "pgup":
		m.vp.ScrollUp(m.vp.Height)
	case "pgdown":
		m.vp.ScrollDown(m.vp.Height)
	case "home":
		m.vp.GotoTop()
	case "end":
		m.vp.GotoBottom()
	case "ctrl+p":
		return m.openPicker(pickActPlay)
	default:
		m.lastErr = "" // fresh keystroke: the old feedback is obsolete
		var c tea.Cmd
		m.input, c = m.input.Update(msg)
		if m.compOpen { // live refilter while the menu is up
			m = m.openMenu()
		}
		return m.syncLayout(), c
	}
	return m, nil
}

// openPicker opens the file browser: enter plays the file in play mode
// and enqueues it in queue mode (F4).
func (m Model) openPicker(act pickAction) (Model, tea.Cmd) {
	m.mode = modePick
	m.pickAct = act
	m.pickCursor = 0
	m.pickRaw = nil
	m.pickItems = nil
	m.pickLoading = true
	m.pickErr = ""
	m.pickFilter = ""
	m.pickFiltering = false
	return m, fetchFiles(m.api)
}

func (m Model) applyPickFilter() Model {
	base := m.pickRaw
	if base == nil && m.pickFilter == "" {
		base = m.pickItems
	}
	if m.pickFilter == "" {
		m.pickItems = append([]string(nil), base...)
	} else {
		q := strings.ToLower(m.pickFilter)
		var out []string
		for _, f := range base {
			if strings.Contains(strings.ToLower(f), q) {
				out = append(out, f)
			}
		}
		m.pickItems = out
	}
	if m.pickCursor >= len(m.pickItems) {
		m.pickCursor = max(0, len(m.pickItems)-1)
	}
	return m
}

// pickKeys handles the cursor list: arrows/j/k move, enter does what the
// picker was opened for (play or queue), / filters, r refreshes, esc backs.
// F1 opens the keys pane over it: while that pane is up helpKeys owns every
// key (esc closes the pane first — the picker stays open, untouched).
func (m Model) pickKeys(msg tea.KeyMsg) (Model, tea.Cmd) {
	if m.pickFiltering {
		switch msg.String() {
		case "ctrl+c":
			return m, tea.Quit
		case "f1":
			return m.openHelp()
		case "f2":
			return m.openPanels()
		case "esc":
			m.pickFiltering = false
			m.pickFilter = ""
			return m.applyPickFilter(), nil
		case "enter":
			m.pickFiltering = false
			return m, nil
		case "up":
			m.pickCursor = max(0, m.pickCursor-1)
			return m, nil
		case "down":
			if m.pickCursor < len(m.pickItems)-1 {
				m.pickCursor++
			}
			return m, nil
		case "backspace", "ctrl+h":
			if r := []rune(m.pickFilter); len(r) > 0 {
				m.pickFilter = string(r[:len(r)-1])
				return m.applyPickFilter(), nil
			}
			return m, nil
		default:
			if msg.Type == tea.KeyRunes || msg.Type == tea.KeySpace {
				if m.pickRaw == nil && len(m.pickItems) > 0 {
					m.pickRaw = append([]string(nil), m.pickItems...)
				}
				m.pickFilter += string(msg.Runes)
				if msg.Type == tea.KeySpace && len(msg.Runes) == 0 {
					m.pickFilter += " "
				}
				return m.applyPickFilter(), nil
			}
		}
		return m, nil
	}
	switch msg.String() {
	case "f1":
		return m.openHelp()
	case "f2":
		return m.openPanels()
	case "ctrl+c": // the picker owns the keys, but ctrl+c must always quit
		return m, tea.Quit
	case "/":
		if m.pickRaw == nil && len(m.pickItems) > 0 {
			m.pickRaw = append([]string(nil), m.pickItems...)
		}
		m.pickFiltering = true
	case "r":
		return m.openPicker(m.pickAct)
	case "up", "k":
		m.pickCursor = max(0, m.pickCursor-1)
	case "down", "j":
		if m.pickCursor < len(m.pickItems)-1 {
			m.pickCursor++
		}
	case "enter":
		if m.pickCursor < len(m.pickItems) {
			name := m.pickItems[m.pickCursor]
			m.mode = modeInput
			if m.pickAct == pickActQueue {
				return m.enqueue(name)
			}
			m = m.logf("> opening %s…", name)
			return m, playFile(m.player, m.api, m.engine, name)
		}
	case "q": // the queue shortcut: it enqueues in both modes
		if m.pickCursor < len(m.pickItems) {
			m.mode = modeInput
			return m.enqueue(m.pickItems[m.pickCursor])
		}
	case "esc":
		if m.pickFilter != "" {
			m.pickFilter = ""
			return m.applyPickFilter(), nil
		}
		m.mode = modeInput
	}
	return m, nil
}

// openHelp shows the keys pane at its top (UI-1): from here on it owns
// navigation and confirmation until F1 or esc closes it. The chat and the
// picker keep their own state underneath, exactly as they were.
func (m Model) openHelp() (Model, tea.Cmd) {
	m.helpOpen = true
	m.helpVp.GotoTop()
	return m.syncLayout(), nil
}

// helpKeys is the keys pane's keyboard ownership while it is visible
// (UI-1): navigation and confirmation belong to the pane. Over the chat
// input the direct playback hotkeys and draft typing keep working (the F5
// passivity pins); over the picker NOTHING reaches the picker until it is
// visible again — a room event may have opened it under the pane. owned
// tells whether the key was consumed here.
func (m Model) helpKeys(msg tea.KeyMsg) (Model, tea.Cmd, bool) {
	switch msg.String() {
	case "f1", "esc":
		m.helpOpen = false
		return m.syncLayout(), nil, true
	case "ctrl+c":
		return m, tea.Quit, true
	case "ctrl+p": // the picker must be visible before it accepts anything
		m.helpOpen = false
		if m.mode != modePick {
			var c tea.Cmd
			m, c = m.openPicker(pickActPlay)
			return m, c, true
		}
		return m.syncLayout(), nil, true
	case "f2": // the panels overlay must be visible before it accepts anything
		m.helpOpen = false
		if m.mode != modePanels {
			m, c := m.openPanels()
			return m, c, true
		}
		return m.syncLayout(), nil, true
	case "up":
		m.helpVp.ScrollUp(1)
		return m, nil, true
	case "down":
		m.helpVp.ScrollDown(1)
		return m, nil, true
	case "pgup":
		m.helpVp.ScrollUp(m.helpVp.Height)
		return m, nil, true
	case "pgdown":
		m.helpVp.ScrollDown(m.helpVp.Height)
		return m, nil, true
	case "home":
		m.helpVp.GotoTop()
		return m, nil, true
	case "end":
		m.helpVp.GotoBottom()
		return m, nil, true
	case "enter", "tab": // sending and completion wait until the pane closes
		return m, nil, true
	}
	return m, nil, m.mode == modePick || m.mode == modePanels // a covered overlay owns no key at all
}

// syncHelp keeps the keys pane's viewport current, from the layout the
// frame will actually draw: UI state can change the pane's height with no
// resize (the last-watched card, the completion menu), so the size is read
// on every sync. The rows are folded only when the width changes — a status
// tick never rebuilds the sheet, so it never re-scrolls it — and the offset
// is clamped to the pane as drawn (End/PgDn must reach the last visible row).
func (m *Model) syncHelp() {
	cw, vh, _, _, _ := m.layout()
	m.helpVp.Width, m.helpVp.Height = cw, vh
	if m.helpW != cw {
		m.helpVp.SetContent(strings.Join(m.helpRows(cw), "\n"))
		m.helpW = cw
	}
	m.helpVp.SetYOffset(m.helpVp.YOffset)
}

// helpHint is the keys pane's own control line: the dashboard hotbar shows
// it while the pane is up (the hotbar's shortcuts are not what the keys
// do there).
func (m Model) helpHint() string {
	return "keys: ↑/↓ · pgup/pgdn · home/end scroll · enter/tab wait · [F1] or esc closes · ctrl+p files"
}

// verbs is the tab-completion candidate set (the TUI dispatches these;
// sub/subdelay/panel are TUI-local and never reach the headless verb parser).
var verbs = []string{"pick", "play", "queue", "sub", "subdelay", "skip", "invite", "panel", "chat", "list", "help", "quit"}

// verbDescs feeds the Tab menu.
var verbDescs = map[string]string{
	"pick":     "browse and play/queue",
	"play":     "start a file for everyone",
	"queue":    "append to the shared queue",
	"sub":      "attach a sidecar subtitle",
	"subdelay": "shift your subtitle timing",
	"skip":     "jump to the next file",
	"invite":   "show the room invite address",
	"panel":    "show/hide TUI panes (F2)",
	"chat":     "send a message",
	"list":     "list videos on the server",
	"help":     "show commands",
	"quit":     "exit",
}

// candidatesFor returns the completion matches for the current input:
// slash verbs while typing the first word, file names for /play and
// /queue arguments.
func (m Model) candidatesFor(v string) (items []compItem, isFile bool, verb, word string) {
	if v == "" {
		// an empty input + Tab shows the whole command menu: the verbs
		// must be discoverable without knowing the slash
		for _, c := range verbs {
			items = append(items, compItem{text: "/" + c, desc: verbDescs[c]})
		}
		return items, false, "", ""
	}
	if !strings.HasPrefix(v, "/") {
		return nil, false, "", ""
	}
	verbPart, rest, hasArg := strings.Cut(strings.TrimPrefix(v, "/"), " ")
	word = strings.TrimLeft(rest, " ")
	if !hasArg {
		for _, c := range verbs {
			if strings.HasPrefix(c, verbPart) {
				items = append(items, compItem{text: "/" + c, desc: verbDescs[c]})
			}
		}
		return items, false, "", verbPart
	}
	if verbPart == "play" || verbPart == "queue" {
		for _, f := range m.files {
			if strings.HasPrefix(f, word) {
				items = append(items, compItem{text: f})
			}
		}
		return items, true, verbPart, word
	}
	if verbPart == "sub" && m.now != "" && m.subsFor == m.now {
		for _, s := range m.subsCache {
			if strings.HasPrefix(s, word) {
				items = append(items, compItem{text: s})
			}
		}
		return items, true, verbPart, word
	}
	if verbPart == "panel" || verbPart == "pane" || verbPart == "panels" || verbPart == "view" {
		for _, opt := range []string{"now", "watchers", "queue", "system", "eq", "chat", "show", "hide", "reset", "all"} {
			if strings.HasPrefix(opt, strings.ToLower(word)) {
				items = append(items, compItem{text: opt})
			}
		}
		return items, true, verbPart, word
	}
	return nil, false, verbPart, word
}

// openMenu shows the completion menu (multiple matches); typing refilters,
// enter accepts, esc closes. On terminals too short to spare a single row
// it stays closed (Tab still inline-completes unique matches).
func (m Model) openMenu() Model {
	items, isFile, verb, word := m.candidatesFor(m.input.Value())
	if len(items) == 0 {
		m.compOpen = false
		return m
	}
	m.compOpen, m.compItems, m.compCursor = true, items, 0
	m.compFile, m.compVerb, m.compWord = isFile, verb, word
	if m.menuBudget() <= 0 {
		m.compOpen = false
	}
	return m
}

// acceptMenu fills the input from the selected row.
func (m *Model) acceptMenu() {
	if !m.compOpen || m.compCursor >= len(m.compItems) {
		return
	}
	it := m.compItems[m.compCursor]
	if m.compFile {
		m.input.SetValue("/" + m.compVerb + " " + it.text + " ")
	} else {
		m.input.SetValue(it.text + " ")
	}
	m.input.CursorEnd()
	m.compOpen = false
}

// complete implements Tab: a single match fills inline; several open the
// arrow-navigable menu.
func (m Model) complete() (Model, tea.Cmd) {
	items, _, _, _ := m.candidatesFor(m.input.Value())
	if len(items) == 1 {
		it := items[0]
		if it.desc != "" { // verb
			m.input.SetValue(it.text + " ")
		} else { // file
			v, _, _ := strings.Cut(strings.TrimPrefix(m.input.Value(), "/"), " ")
			m.input.SetValue("/" + v + " " + it.text + " ")
		}
		m.input.CursorEnd()
		return m, nil
	}
	return m.openMenu(), nil
}

// barClick turns a left click on the progress bar into a room seek.
// The stacked layout draws the bar on screen row 3 (border + two header
// lines) and starts at column frame-left + 1; the dashboard draws it
// inside the now-playing band (row 5). The click's column maps
// linearly to time.
func (m Model) barClick(msg tea.MouseMsg) tea.Cmd {
	if m.nowOff || msg.Button != tea.MouseButtonLeft || msg.Action != tea.MouseActionPress ||
		m.duration <= 0 || m.st == nil || m.st.Pos == nil {
		return nil
	}
	if m.dashOn() && !m.zen {
		return m.dashBarClick(msg)
	}
	_, _, showBar, _, _ := m.layout()
	if !showBar || m.zen || m.mode == modePick || m.mode == modePanels {
		return nil
	}
	if msg.Y != frame.GetVerticalFrameSize()/2+2 { // top border (1) + two header rows = row 3
		return nil
	}
	cw := m.contentWidth()
	elapsed, total := clockStr(*m.st.Pos), clockStr(m.duration)
	// frame left border (col 0) + padding (col 1) + elapsed + space = bar start
	left := 3 + lipgloss.Width(elapsed)
	barW := max(8, cw-lipgloss.Width(elapsed)-lipgloss.Width(total)-4)
	if msg.X < left || msg.X > left+barW {
		return nil
	}
	frac := min(max(float64(msg.X-left)/float64(barW), 0), 1)
	t := frac * m.duration
	return m.seekRoom(t)
}

// dashBarClick maps a click on the dashboard band's progress bar to a
// room seek. The band spans the whole screen: its content starts after
// the box border and padding, the bar itself after the elapsed label.
func (m Model) dashBarClick(msg tea.MouseMsg) tea.Cmd {
	if m.nowOff || m.mode == modePick || m.mode == modePanels {
		return nil
	}
	if msg.Y != 5 { // header, gap, band border, name, blank — then the bar
		return nil
	}
	cw := m.width - 4 // the band's content width
	elapsed, total := clockStr(*m.st.Pos), clockStr(m.duration)
	// box border (col 0) + padding (col 1) + elapsed + space = bar start
	left := 3 + lipgloss.Width(elapsed)
	barW := max(8, cw-lipgloss.Width(elapsed)-lipgloss.Width(total)-4)
	if msg.X < left || msg.X > left+barW {
		return nil
	}
	frac := min(max(float64(msg.X-left)/float64(barW), 0), 1)
	return m.seekRoom(frac * m.duration)
}

// seekRoom moves our own player AND tells the room: the server never
// echoes a poster's own event back, so a POST-only seek does nothing for
// the clicker (the master would not move at all, a follower would snap
// back on the next heartbeat).
func (m Model) seekRoom(t float64) tea.Cmd {
	if m.engine != nil {
		m.engine.SeekTo(t)
	}
	return nil
}

// enqueue mirrors the server's enqueue conditions for instant feedback;
// on success enqueuedMsg and the room's queue broadcast confirm it.
func (m Model) enqueue(name string) (Model, tea.Cmd) {
	if name == m.now {
		return m.failf("%s is already playing", name)
	}
	for _, q := range m.queue {
		if q == name {
			return m.failf("%s is already queued", name)
		}
	}
	if m.pendingQueue[name] {
		return m.failf("%s is already being queued", name)
	}
	if !m.knownFile(name) {
		return m.failf("no such file: %s (try /list)", name)
	}
	if m.pendingQueue == nil {
		m.pendingQueue = map[string]bool{}
	}
	m.pendingQueue[name] = true
	m = m.logf("> queuing %s…", name)
	return m, enqueueFile(m.api, name)
}

// failf reports a rejected input: red on the input row (where the user
// is looking) plus the full line in the system log.
// csiHint records an undecodable terminal sequence (F9 key honesty): the
// line is the field self-diagnosis tool — the human reads off WHAT their
// terminal sends. Rate limited: a stuck keyboard fires the same sequence
// per keypress; one hint suffices.
func (m Model) csiHint(seq string) Model {
	if time.Since(m.lastCSIHint) < time.Second {
		return m
	}
	m.lastCSIHint = time.Now()
	return m.logf("unknown key sequence %s — if this was a key you pressed, tell us your terminal", seq)
}

func (m Model) failf(format string, args ...any) (Model, tea.Cmd) {
	m.lastErr = fmt.Sprintf(format, args...)
	return m.logf("> %s", m.lastErr), nil
}

// submit stores history and splits the line: "/..." dispatches a command,
// everything else goes to the room as chat. Chat intent is the default —
// no bare word can ever trigger a command.
func (m Model) submit() (Model, tea.Cmd) {
	line := strings.TrimSpace(m.input.Value())
	m.input.SetValue("")
	m.histIdx, m.draft = -1, ""
	if line == "" {
		// L1 §5: enter on an empty input resumes the last-watched lobby —
		// the key was an unbound silent no-op before. Without a lobby it
		// refuses visibly (F9 yardstick); it never sends an empty chat.
		if m.engine != nil {
			if m.engine.ResumeLobby() {
				return m, nil // startLoad already logged "> playing <file>"
			}
			return m.failf("nothing to resume (no last-watched lobby)")
		}
		return m, nil
	}
	m.hist = append(m.hist, line)
	if len(m.hist) > histCap {
		m.hist = m.hist[len(m.hist)-histCap:]
	}
	if !strings.HasPrefix(line, "/") {
		if utf8.RuneCountInString(line) > cmd.ChatMaxLen {
			return m.failf("chat too long (max %d chars)", cmd.ChatMaxLen)
		}
		// local echo: the server never reflects our own chat back
		m = m.logOwn(line)
		return m, postChat(m.api, m.nick, line)
	}
	return m.dispatch(line)
}

// dispatch runs one slash command. "//text" escapes to chat with a literal
// slash; a lone "/" shows the command reference.
func (m Model) dispatch(line string) (Model, tea.Cmd) {
	body := strings.TrimPrefix(line, "/")
	if body == "" {
		return m.logf("> %s", usageTUI), nil
	}
	if strings.HasPrefix(body, "/") {
		if utf8.RuneCountInString(body) > cmd.ChatMaxLen {
			return m.failf("chat too long (max %d chars)", cmd.ChatMaxLen)
		}
		m = m.logOwn(body)
		return m, postChat(m.api, m.nick, body)
	}
	// Bare /play and bare /queue open the picker in the matching mode
	// (F4): the queue action must be discoverable without knowing the
	// hidden q shortcut. With an argument they keep their direct
	// behaviour (play it / enqueue it).
	verb, arg, _ := strings.Cut(body, " ")
	switch verb {
	case cmd.Play:
		if strings.TrimSpace(arg) == "" {
			return m.openPicker(pickActPlay)
		}
	case cmd.Queue:
		if strings.TrimSpace(arg) == "" {
			return m.openPicker(pickActQueue)
		}
	case "sub", "subdelay": // v1.8.0: LOCAL subtitle surfaces, never posted
		if verb == "sub" {
			return m.requestSub(strings.TrimSpace(arg))
		}
		return m.setSubDelay(strings.TrimSpace(arg))
	case "panel", "pane", "panels", "view": // TUI-local pane visibility
		return m.runPanelCmd(strings.TrimSpace(arg))
	}
	c, err := cmd.Parse(body)
	if err != nil {
		return m.failf("%s", firstLine(err))
	}
	switch c.Kind {
	case cmd.Quit:
		return m, tea.Quit
	case cmd.Help:
		return m.logf("> %s", usageTUI), nil
	case cmd.Chat:
		// local echo: the server never reflects our own chat back
		m = m.logOwn(c.Arg)
		return m, postChat(m.api, m.nick, c.Arg)
	case cmd.List, cmd.Pick: // /list opens the picker too: a 2-line system strip is no place for a file dump
		return m.openPicker(pickActPlay)
	case cmd.Invite: // L1 §6: re-print the hello's stored address (visible refusal when none)
		if line := inviteLine(m.invite, m.inviteAlt); line != "" {
			m = m.logf("> %s", line)
			if m.inviteAlt != "" {
				l1, l2 := inviteLabel(m.invite), inviteLabel(m.inviteAlt)
				if l1 != "" || l2 != "" {
					m = m.logf("  primary: %s %s · alt: %s %s", sanitizeText(m.invite), l1, sanitizeText(m.inviteAlt), l2)
				}
			}
			return m, nil
		}
		return m.failf("no invite address yet — waiting for the server hello")
	case cmd.Play:
		if !m.knownFile(c.Arg) {
			return m.failf("no such file: %s (try /list)", c.Arg)
		}
		m = m.logf("> opening %s…", c.Arg) // local; completion logs/updates on loadedMsg
		return m, playFile(m.player, m.api, m.engine, c.Arg)
	case cmd.Queue:
		return m.enqueue(c.Arg)
	case cmd.Skip:
		if len(m.queue) == 0 { // nothing to skip to: say so instead of no-op
			return m.failf("queue is empty — nothing to skip to (use /pick)")
		}
		return m, postEvent(m.api, room.Event{Type: "skip"})
	}
	return m, nil
}

// firstLine strips the usage trailer cmd.Parse appends to argument errors —
// the full reference is one /help away, the input row has one line only.
func firstLine(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return line
}

// subDelayHint asks the mpv window to show the REAL current delay: the
// hint is a template mpv expands (Player.ShowSubDelayHint rides the
// expand-properties prefix — the IPC array API expands nothing by
// default), so the client never guesses the value and even z/Z pressed
// in the player window cannot make the hint lie. The hook seam records
// the ask; the wire form is pinned in the mpv package. F8: queued via
// the engine's tell worker when one exists — Update never touches the pipe.
func (m Model) osdSubDelay() {
	if m.osdHook != nil {
		m.osdHook("sub-delay ${sub-delay}")
		return
	}
	if m.engine != nil {
		m.engine.OSDSubDelayHint()
		return
	}
	if m.player != nil {
		_ = m.player.ShowSubDelayHint()
	}
}

// setSubDelay runs /subdelay <±N.N|0>: pin the subtitle timing to an
// absolute value (0 = back in sync). Personal: no room post.
func (m Model) setSubDelay(arg string) (Model, tea.Cmd) {
	v, err := strconv.ParseFloat(arg, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return m.failf("subdelay needs a number like +0.35 or 0 (got %q)", arg)
	}
	if m.engine != nil {
		m.engine.SubDelaySet(v)
	}
	m.osdSubDelay()
	return m, nil
}

// subKey identifies one in-flight /sub probe: the video it probes and the
// requested name ("" = listing). Keyed — refusing a second /sub of a
// DIFFERENT request would block a legitimate one (master-2 refinement);
// mpv's sub-add is not idempotent, so a true duplicate would create a
// second, identical subtitle track.
type subKey struct {
	video string
	name  string
}

// subMsg is the /sub probe answer. The /subs HTTP probe rides a tea.Cmd
// (the playFile precedent): a slow or unreachable server must never
// freeze the update loop; the attach itself is a tell and fires when the
// answer arrives.
type subMsg struct {
	key   subKey   // which probe this answers (clears the in-flight guard)
	video string   // the file the probe ran for
	name  string   // the requested sub ("" = listing)
	subs  []string // the candidates for video
	err   error    // F1: the listing FAILED — "no sidecar subtitles" must never stand in for it
}

// requestSub runs /sub: bare, it lists the sidecar candidates for the
// current file; with a name it attaches that one track — no reload, and
// no room post (subtitle choice is personal, like the timing). A probe
// for the SAME video+name that is still answering is refused: attaching
// twice would duplicate the track in mpv.
func (m Model) requestSub(name string) (Model, tea.Cmd) {
	// the duplicate guard runs FIRST: a second /sub of the SAME video+name
	// is refused even before the player check — mpv's sub-add is not
	// idempotent and attaching twice would create a second, identical
	// subtitle track (master-2 refinement: keyed, so a different request
	// stays allowed)
	key := subKey{m.now, name}
	if m.subInFlight[key] {
		suffix := ""
		if name != "" {
			suffix = " " + name
		}
		return m.logf("> /sub%s is already being looked up", suffix), nil
	}
	if m.now == "" || m.player == nil {
		return m.failf("no file playing — /sub attaches to the current video")
	}
	if m.subInFlight == nil {
		m.subInFlight = map[subKey]bool{}
	}
	m.subInFlight[key] = true
	pl, video := m.player, m.now
	return m, func() tea.Msg {
		subs, err := pl.SubCandidates(video)
		return subMsg{key: key, video: video, name: name, subs: subs, err: err}
	}
}

func (m Model) onEvent(ev room.Event) (Model, tea.Cmd) {
	var c tea.Cmd
	if ev.Type == "chat" {
		m = m.logChat(ev.Nick, ev.Text)
	} else if line := RenderEvent(ev, m.nick); line != "" {
		m = m.logEvent(line)
	}
	switch ev.Type {
	case "hello":
		m.conn = "connected"
		m.retry, m.retryDelay = 0, 0
		m.connSince = time.Now()
		if !m.lostAt.IsZero() { // the outage is over: say how long it lasted
			m = m.logEvent(fmt.Sprintf("> reconnected after %s", humanDur(time.Since(m.lostAt))))
			m.lostAt = time.Time{}
		}
		if ev.Now != m.now { // joining mid-film or reconnecting: probe the file mpv is loading
			m, c = m.setFile(ev.Now)
		}
		m.queue = ev.Queue
		m.invite = ev.Invite       // the server knows its own reachable address
		m.inviteAlt = ev.InviteAlt // ...and a second one (tailnet + LAN)
		// L1 §6: the invite rides EVERY hello — a reconnect re-prints it
		// (the address can change across server restarts).
		if line := inviteLine(m.invite, m.inviteAlt); line != "" {
			m = m.logf("> %s", line)
		}
		// roster replaces guesswork: a late joiner sees everyone already in
		// the room, not only the joins that happened after them
		m.peers = map[string]bool{}
		m.gone = nil // the roster is current truth: offline tags reset
		for _, n := range ev.Roster {
			if n != "" && n != m.nick {
				m.peers[n] = true
			}
		}
		// L1 §7: the master's FIRST hello into an empty room opens the
		// picker once (latch) — launching into an idle room asks "what do
		// we watch" instead of staring at an empty chat. A follower never
		// auto-opens; later hellos never re-open (the latch is permanent).
		if !m.pickerLatched {
			m.pickerLatched = true
			if m.master && ev.Now == "" {
				var pc tea.Cmd
				m, pc = m.openPicker(pickActPlay)
				if c != nil {
					pc = tea.Batch(c, pc)
				}
				return m, pc
			}
		}
	case "join":
		m.peers[ev.Nick] = true
		for i, g := range m.gone { // a returning nick sheds its offline tag
			if g == ev.Nick {
				m.gone = append(m.gone[:i], m.gone[i+1:]...)
				break
			}
		}
	case "bye":
		delete(m.peers, ev.Nick)
		m.gone = append(m.gone, ev.Nick)
		if len(m.gone) > 5 {
			m.gone = m.gone[len(m.gone)-5:]
		}
	case "load": // auto-advance and other people's plays (own loads arrive as loadedMsg)
		if ev.Name != m.now {
			m, c = m.setFile(ev.Name)
		}
	case "queue":
		m.queue = ev.Queue
	case "notice":
		// the engine demoted ITSELF when the room named us as the second
		// master: the UI must follow, or it keeps showing the master clock
		// and hides the drift of a client that now follows the other one
		if ev.From != "" && m.master && m.engine != nil && ev.From == m.engine.ID {
			m.master = false
		}
	}
	// position heartbeats are deliberately not logged (client.py parity)
	return m, c
}

// RenderEvent formats one room event as a log line shared by the TUI and
// the headless adapter (client.py log parity). Empty = not rendered.
// self is our own nick: an event the room stamped with someone else's
// nick names its actor, our own (or an unstamped) event keeps the bare
// format.
func RenderEvent(ev room.Event, self string) string {
	nick := sanitizeText(ev.Nick)
	switch ev.Type {
	case "hello":
		return fmt.Sprintf("> room: now=%s queue=%s", orDash(sanitizeText(ev.Now)), queueStr(ev.Queue))
	case "join":
		return fmt.Sprintf("> %s joined", nick)
	case "bye":
		return fmt.Sprintf("> %s left", nick)
	case "chat":
		return fmt.Sprintf("[%s] %s", nick, sanitizeText(ev.Text))
	case "queue":
		return fmt.Sprintf("> queue: %s", queueStr(ev.Queue)) + actor(nick, self)
	case "load":
		return fmt.Sprintf("> load %s", sanitizeText(ev.Name)) + actor(nick, self)
	case "play", "pause":
		if ev.Mechanical {
			// a stall on the other side's link: nobody pressed anything, so
			// the log must not blame a human either (m2-S2, A5 W4)
			return "> " + ev.Type + " " + stallMark
		}
		return "> " + ev.Type + actor(nick, self)
	case "notice":
		return "> " + sanitizeText(ev.Text)
	case "seek":
		return fmt.Sprintf("> seek @%.1fs%s", ev.T, actor(nick, self))
	}
	return ""
}

// stallMark marks a mechanical pause in the log: the room paused itself
// (a stall on somebody's link), nobody pressed anything.
const stallMark = "(stall)"

// actor names who changed the state (" by bo") when the room stamped
// someone else's nick on the event.
func actor(nick, self string) string {
	if nick == "" || nick == self {
		return ""
	}
	return " by " + nick
}

// syncLayout applies the derived geometry (viewport size, input width) to
// the widgets; layout() below is the single source of the math.
func (m Model) syncLayout() Model {
	wasAtBottom := m.vp.AtBottom()
	cw, vh, _, _, _ := m.layout()
	m.vp.Width, m.vp.Height = cw, vh
	if wasAtBottom {
		m.vp.GotoBottom()
	}
	m.sysVp.Width, m.sysVp.Height = cw, 2
	m.input.Prompt = m.prompt()
	m.input.Width = max(10, cw-lipgloss.Width(m.prompt())-1)
	return m
}

// syncViewport rebuilds the viewport content (chat or picker) while keeping
// follow-bottom: fresh lines stick only when the user is at the bottom.
func (m Model) syncViewport() Model {
	// the keys pane lives in its own viewport; the chat/picker viewport
	// underneath keeps updating, so closing the pane reveals it current
	if m.helpOpen {
		m.syncHelp()
	}
	if m.mode == modePick {
		m.vp.SetContent(strings.Join(m.pickLines(), "\n"))
		curRow := 1 + m.pickCursor
		if m.pickFiltering || m.pickFilter != "" {
			curRow++
		}
		if curRow < m.vp.YOffset {
			m.vp.SetYOffset(curRow)
		} else if curRow >= m.vp.YOffset+m.vp.Height {
			m.vp.SetYOffset(curRow - m.vp.Height + 1)
		}
	} else if m.mode == modePanels {
		m.vp.SetContent(strings.Join(m.panelLines(), "\n"))
		curRow := m.panelCursor + 2 // header + blank row above items
		if curRow < m.vp.YOffset {
			m.vp.SetYOffset(curRow)
		} else if curRow >= m.vp.YOffset+m.vp.Height {
			m.vp.SetYOffset(curRow - m.vp.Height + 1)
		}
	} else {
		atBottom := m.vp.AtBottom()
		content := ""
		if !m.hasChat() {
			content = m.inviteLines() // empty room: show what to send the other side
		} else {
			content = m.padChatBottom(strings.Join(m.renderChatLines(), "\n"))
		}
		m.vp.SetContent(content)
		if atBottom {
			m.vp.GotoBottom()
		}
	}
	// the system pane is a glanceable tail, never a reading surface: always
	// pinned to the newest line
	m.sysVp.SetContent(strings.Join(m.renderSysLines(), "\n"))
	m.sysVp.GotoBottom()
	return m
}

// mainPaneShown reports whether the chat/overlay pane is visible: chat can
// be hidden via /panel chat, while active overlays (F1 keys, file picker,
// F2 panels) always surface so the user can never lock themselves out.
func (m Model) mainPaneShown() bool {
	return !m.chatOff || m.helpOpen || m.mode == modePick || m.mode == modePanels
}

// leftColShown reports whether any left-column dashboard panel is enabled.
func (m Model) leftColShown() bool {
	return !m.watchOff || !m.queueOff || !m.sysOff
}

// nowBandH returns the height of the top NOW PLAYING band in dashboard mode.
func (m Model) nowBandH() int {
	if m.nowOff {
		return 0
	}
	return 7
}

// colBudget returns the vertical rows available to the left/right dashboard
// columns below header, gap, optional NOW PLAYING band, and above hotbar.
func (m Model) colBudget() int {
	return max(3, m.height-3-m.nowBandH())
}

// layout derives the content geometry from the terminal size: inner width,
// chat viewport height and which optional rows fit. Below ~20 rows the
// optional rows degrade first (bar, system strip, footer); chat survives
// longest — the layout never splits horizontally.
// layoutCore derives the geometry WITHOUT the completion menu: the chat
// height the frame can afford before the menu borrows rows from it.
func (m Model) layoutCore() (cw, vh int, showBar, showSys, showFooter bool) {
	if !m.zen && m.dashOn() { // dashboard: the chat box owns the right column
		return m.chatWidth(), m.chatBase(), false, false, false
	}
	cw = m.contentWidth()
	inner := m.height - frame.GetVerticalFrameSize()
	if inner < 3 {
		inner = 3
	}
	if m.zen { // movie-night mode: one header row + chat + lobby + input, nothing else
		return cw, max(1, inner-2-m.lobbyCardH()), false, false, false
	}
	fixed := 2 + m.lobbyCardH() // header l1 + input + L1 lobby card
	if !m.nowOff {
		fixed++ // header l2 (now playing + clock)
	}
	minRoomBar := 6
	minRoomSys := 6
	minRoomFoot := 3
	if !m.mainPaneShown() {
		minRoomBar, minRoomSys, minRoomFoot = 2, 3, 1
	}
	showBar = !m.nowOff && m.duration > 0 && m.st != nil && m.st.Pos != nil && inner-fixed >= minRoomBar
	if showBar {
		fixed++
	}
	showSys = !m.sysOff && inner-fixed >= minRoomSys // ctrl+g / /panel system hides the system strip
	if showSys {
		fixed += 3
	}
	// the footer row is also the sync gauge's only home (drift chip / "N
	// listening" / "alone"): /panel queue blanks the preview half, never the row
	showFooter = inner-fixed >= minRoomFoot
	if showFooter {
		fixed++
	}
	if !m.mainPaneShown() {
		return cw, max(0, inner-fixed), showBar, showSys, showFooter
	}
	return cw, max(1, inner-fixed), showBar, showSys, showFooter
}

// layout is layoutCore minus the rows the open completion menu borrows:
// the menu floats above the input, its rows come out of the chat, or
// the frame grows past the terminal and the header scrolls off
// (A3-UI5 follow-up). lobbyCardH is already accounted for in layoutCore.
func (m Model) layout() (cw, vh int, showBar, showSys, showFooter bool) {
	if !m.zen && m.dashOn() { // dashboard: the chat box lives in the column
		return m.chatWidth(), m.chatBoxH(), false, false, false
	}
	cw, vh, showBar, showSys, showFooter = m.layoutCore()
	if !m.zen && !m.mainPaneShown() {
		return cw, 0, showBar, showSys, showFooter
	}
	return cw, max(1, vh-m.menuBudget()), showBar, showSys, showFooter
}

// contentWidth is the usable width inside the frame.
func (m Model) contentWidth() int {
	w := m.width - frame.GetHorizontalFrameSize()
	if w < 20 {
		w = 20
	}
	return w
}

func (m Model) prompt() string {
	nick := sanitizeText(m.nick)
	// the prompt must leave room for the input (10 cols minimum): a long
	// nickname would otherwise grow the row past the frame
	if budget := m.contentWidth() - 12; budget > 0 && lipgloss.Width(nick) > budget {
		nick = fitWidth(nick, budget)
	}
	return nickStyle(nick).Render(nick) + " › "
}

// fitWidth cuts a string to at most w visible columns, with an ellipsis.
func fitWidth(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r)+"…") > w {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

func (m Model) hasChat() bool {
	for _, e := range m.log {
		if e.kind == entChat {
			return true
		}
	}
	return false
}

// padChatBottom pads a short conversation with empty lines ABOVE the
// content: sparse chat used to sit at the top of the viewport, far from
// the input row. The viewport still follows the bottom.
func (m Model) padChatBottom(content string) string {
	lines := strings.Split(content, "\n")
	if len(lines) >= m.vp.Height {
		return content
	}
	return strings.Repeat("\n", m.vp.Height-len(lines)) + content
}

// inviteLine formats the invite line (L1 §6) — ONE format shared by the
// hello print, the /invite re-print and the lobby card. Empty when the
// server has not offered an address yet (no hello yet / hello failed).
func inviteLine(invite, alt string) string {
	invite, alt = sanitizeText(invite), sanitizeText(alt)
	if invite == "" {
		return ""
	}
	if alt != "" {
		return fmt.Sprintf("invite: %s or %s", invite, alt)
	}
	return "invite: " + invite
}

// inviteLines is the empty-chat placeholder: the one thing a first-time
// host needs is the address to send the other side. When a lobby card is
// already showing the invite below, avoid repeating the same URL here;
// otherwise show the server's address(es), labeled by network when two exist.
func (m Model) inviteLines() string {
	if m.st != nil && m.st.Lobby != nil && m.invite != "" {
		return dim.Render("no messages yet — resume below or /invite for addresses") + "\n" +
			dim.Render("(everything you type here goes to the room as chat)")
	}
	var addrs []string
	if m.invite != "" {
		addrs = append(addrs, m.invite)
	}
	if m.inviteAlt != "" {
		addrs = append(addrs, m.inviteAlt)
	}
	if len(addrs) == 0 {
		if m.api != nil && m.api.Base != "" {
			addrs = append(addrs, m.api.Base)
		} else {
			addrs = append(addrs, "http://<server>")
		}
	}
	out := dim.Render("no messages yet — invite them:")
	for _, a := range addrs {
		sa := sanitizeText(a)
		line := title.Render("  " + sa)
		if len(addrs) > 1 {
			if label := inviteLabel(sa); label != "" {
				line += " " + dim.Render(label)
			}
		}
		out += "\n" + line
	}
	return out + "\n" +
		dim.Render("(everything you type here goes to the room as chat)")
}

// lobbyCardH is the rows the L1 card borrows above the input row: one
// card line, plus the invite line when the server has offered an address.
func (m Model) lobbyCardH() int {
	if m.st == nil || m.st.Lobby == nil {
		return 0
	}
	n := 1
	if m.invite != "" {
		n++
	}
	return n
}

// lobbyLines is the last-watched card (L1 §5): rendered while the
// engine holds a lobby, directly above the input row — the chat stays
// fully live and scrollable, the card never covers it (chat-first law).
// REAL DATA ONLY: the file name as the server knows it, the lobby's
// position (or "unknown" when missing) and pause flag, and the primary
// invite address. Action hints are reserved BEFORE fitting the title so
// long filenames can never push enter-resume / /play off screen (UI-2).
func (m Model) lobbyLines(w int) []string {
	if m.st == nil || m.st.Lobby == nil {
		return nil
	}
	lob := m.st.Lobby
	pos := "unknown"
	if lob.Pos != nil {
		pos = clockStr(*lob.Pos)
	}
	pause := ""
	if lob.Paused {
		pause = " ⏸"
	}
	prefix := "last watched: "
	meta := " · " + pos + pause
	actions := " — enter resume · /play pick another"
	nameBudget := w - lipgloss.Width(prefix) - lipgloss.Width(meta) - lipgloss.Width(actions)
	if nameBudget < 6 {
		actions = " — enter resume · /play"
		nameBudget = w - lipgloss.Width(prefix) - lipgloss.Width(meta) - lipgloss.Width(actions)
	}
	name := sanitizeText(lob.Now)
	if nameBudget > 0 {
		name = fitWidth(name, nameBudget)
	} else {
		name = ""
	}
	line := fitWidth(prefix+name+meta+actions, w)
	out := []string{title.Render(line)}
	if inv := inviteLine(m.invite, ""); inv != "" {
		if label := inviteLabel(m.invite); label != "" && lipgloss.Width(inv)+1+lipgloss.Width(label) <= w {
			inv += " " + label
		}
		out = append(out, dim.Render(fitWidth(inv, w)))
	}
	return out
}

// inviteLabel names an invite address by its network: the tailnet
// (100.64/10) or a real home LAN address. Anything else (a public IP, a
// hostname, the docker range) stays unlabelled — "local lan" would be a
// lie there (m2-S5).
func inviteLabel(addr string) string {
	ip := net.ParseIP(inviteHost(addr))
	if ip == nil {
		return "" // a hostname: no network claim
	}
	if isTailnetIP(ip) {
		return "(tailscale)"
	}
	if isLocalLANIP(ip) {
		return "(local lan)"
	}
	return "" // a public address: no claim
}

// isLocalLANIP is a real home LAN address: 10/8, 192.168/16 or
// loopback. 172.16/12 is deliberately NOT here: it is the docker range
// (net.IP.IsPrivate would claim it as a private LAN).
func isLocalLANIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return ip.IsLoopback() // ::1
	}
	switch {
	case v4[0] == 10:
		return true
	case v4[0] == 192 && v4[1] == 168:
		return true
	case v4[0] == 127:
		return true
	}
	return false
}

// inviteHost is the host part of an invite address (no scheme, no port).
func inviteHost(addr string) string {
	host := addr
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}
	if net.ParseIP(host) != nil {
		return host // bare IPv6 literal without port (e.g. ::1)
	}
	if i := strings.Index(host, ":"); i >= 0 {
		host = host[:i]
	}
	return host
}

// isTailnetIP is the Tailscale CGNAT range 100.64.0.0/10.
func isTailnetIP(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

// dashOn reports whether the two-column dashboard fits.
func (m Model) dashOn() bool { return m.width >= dashMin && m.height >= dashMinH }

// dashGeom returns the two column widths (left: fixed-ish panels, right:
// chat + input) with a single space between them. When all left panels are
// hidden, the left column collapses completely and right gets full width.
func (m Model) dashGeom() (leftW, rightW int) {
	if !m.leftColShown() {
		return 0, m.width
	}
	leftW = min(40, m.width/3)
	return leftW, m.width - leftW - 1
}

// chatWidth is where conversation wraps and the ONE source of the chat
// pane's width: the CHAT box's inner width in dashboard mode (box() pads one
// column inside each border, as the SYSTEM box does), the frame's content
// width otherwise. Layout, viewport and wrapping all read it here.
func (m Model) chatWidth() int {
	if !m.zen && m.dashOn() {
		_, r := m.dashGeom()
		return r - 4
	}
	return m.contentWidth()
}

// sysWidth is where system lines wrap: the left column's box in dashboard
// mode, the frame width otherwise.
func (m Model) sysWidth() int {
	if !m.zen && m.dashOn() {
		l, _ := m.dashGeom()
		if l > 4 {
			return l - 4
		}
	}
	return m.contentWidth()
}

// padCut pads a (possibly styled) string to exactly w visible columns,
// ANSI-safely truncating from the right when over-wide so escape sequences
// are never sliced mid-sequence or left unclosed across box borders.
func padCut(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) > w {
		s = ansi.Truncate(s, w, "")
		if strings.Contains(s, "\x1b[") && !strings.HasSuffix(s, "\x1b[0m") && !strings.HasSuffix(s, "\x1b[m") {
			s += "\x1b[0m"
		}
	}
	return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s)))
}

// box renders a mock-style titled panel with a colored border:
// `╭─ TITLE ─╮` top, `│` sides. An optional right label is aligned to
// the right of the top border: `╭─ TITLE ──── right ─╮`.
func box(w int, title, right string, lines []string, border lipgloss.Style) []string {
	t := "╭─ " + title + " "
	fill := w - lipgloss.Width(t) - 1
	top := t + strings.Repeat("─", max(1, fill))
	if right != "" {
		r := " " + right + " ─"
		if fill-lipgloss.Width(r) >= 1 {
			top = t + strings.Repeat("─", fill-lipgloss.Width(r)) + r
		}
		// no room for the label: drop it — a border wider than the box
		// would break every layout that uses it
	}
	out := []string{border.Render(top + "╮")}
	for _, l := range lines {
		out = append(out, border.Render("│")+" "+padCut(l, w-4)+" "+border.Render("│"))
	}
	return append(out, border.Render("╰"+strings.Repeat("─", max(1, w-2))+"╯"))
}

// stepEq advances the vibe equalizer: a lively walk while the room plays,
// frozen while paused (a decaying spectrum would claim the room is still
// playing), flat when nothing is loaded.
func (m Model) stepEq() Model {
	if len(m.eq) == 0 {
		m.eq = make([]float64, eqBars)
		for i := range m.eq {
			m.eq[i] = 0.1
		}
	}
	live := m.st != nil && m.st.Pos != nil && !m.st.Paused
	for i := range m.eq {
		switch {
		case live:
			m.eq[i] = min(1, max(0.08, m.eq[i]+(rand.Float64()-0.5)*0.55))
		case m.st != nil && m.st.Pos != nil: // paused: the bars freeze
		default: // nothing playing: flatline
			m.eq[i] = 0.04
		}
	}
	return m
}

// vibeLabel labels the equalizer with real state only: the local volume
// and the channel layout while playing, the frozen state while paused,
// nothing when idle (no state = no claim). The layout is only named when
// mpv told us ("stereo"); an unknown layout stays unsaid.
func (m Model) vibeLabel() string {
	if m.st == nil || m.st.Pos == nil {
		return ""
	}
	if m.st.Paused {
		return "⏸ paused"
	}
	if m.st.Volume <= 0 {
		return ""
	}
	label := fmt.Sprintf("♪ vol %.0f%%", m.st.Volume)
	if m.st.Layout != "" {
		label += " · " + m.st.Layout
	}
	return label
}

// vibePanel renders the spectrum-style equalizer: paired-width columns,
// eight rows tall, one rainbow hue per column (decorative — never a state
// signal). Live while playing (stepEq walk).
func (m Model) vibePanel(w int) []string {
	if len(m.eq) == 0 {
		m = m.stepEq()
	}
	const rows = 8
	cols := max(4, (w+1)/3)                              // "██ " per column
	pad := strings.Repeat(" ", max(0, (w-(cols*3-1))/2)) // center: no dead gap on the right
	heights := make([]int, cols)
	for i := range heights {
		v := 0.04
		if i < len(m.eq) {
			v = m.eq[i]
		}
		heights[i] = max(1, int(v*float64(rows)*0.99)) // never an empty column: a flatline must still be visible
	}
	paused := m.st != nil && m.st.Pos != nil && m.st.Paused
	lines := make([]string, rows) // top row first
	for lvl := rows; lvl >= 1; lvl-- {
		var b strings.Builder
		for _, h := range heights {
			col := "2"  // the progress bar's green: one playback color, not two
			tip := "10" // bright tips on the top two rows
			if paused {
				col, tip = "3", "11" // amber: the pause color of the project
			}
			if lvl >= 7 {
				col = tip
			}
			if h >= lvl {
				b.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(col)).Render("██"))
			} else {
				b.WriteString("  ")
			}
			b.WriteString(" ")
		}
		lines[rows-lvl] = pad + strings.TrimRight(b.String(), " ")
	}
	return lines
}

// unhealthy reports whether the room sync clock is currently unavailable
// (lost/reconnecting SSE stream or stale master heartbeat); live drift must
// not be shown while unhealthy (UI-2).
func (m Model) unhealthy() bool {
	return m.conn == "lost" || m.conn == "reconnecting" || (m.st != nil && m.st.Stale)
}

// syncHealthText returns the primary connection/clock warning and its style
// using neutral wording that never guesses which side's link failed.
func (m Model) syncHealthText() (string, lipgloss.Style) {
	switch {
	case m.conn == "lost":
		return "⚠ lost", errStyle
	case m.conn == "reconnecting":
		return fmt.Sprintf("⚠ retry %d (%ds)", m.retry, m.retryDelay), errStyle
	case m.st != nil && m.st.Stale:
		return "⚠ no room heartbeat", pausedStyle
	default:
		return "", dim
	}
}

// playStateText returns the shared playback state label and style used across
// dashboard, stacked, and movie modes (UI-2).
func (m Model) playStateText() (string, lipgloss.Style) {
	if m.st == nil || m.st.Pos == nil {
		switch {
		case m.now != "":
			return "⧗ opening", dim
		case m.st != nil && m.st.Lobby != nil:
			return "⏸ lobby", pausedStyle
		default:
			return "— idle", dim
		}
	}
	if m.roomPaused() {
		chip := "⏸ paused"
		switch {
		case m.st.Mechanical:
			chip += " " + stallMark
		case m.st.PausedBy != "":
			chip += " by " + sanitizeText(m.st.PausedBy)
		}
		return chip, pausedStyle
	}
	return "▶ playing", playingStyle
}

func (m Model) nowPlayingLines(w int) []string {
	name := sanitizeText(m.now)
	if name == "" {
		if m.st != nil && m.st.Lobby != nil {
			name = "— idle (last watched ready)"
		} else {
			name = "— nothing playing"
		}
	}
	icon, style := "▶", playingStyle
	if m.roomPaused() {
		icon, style = "⏸", pausedStyle
	}
	bar := m.progressBar(w)
	if bar == "" {
		bar = dim.Render("no position yet")
	}
	// Shared status hierarchy (UI-2): connection/stale warning first, then
	// playback state, then clock/drift (only when healthy), then diagnostics.
	var stats []string
	if hText, hStyle := m.syncHealthText(); hText != "" {
		stats = append(stats, hStyle.Render(hText))
	}
	if m.st != nil && m.st.Pos != nil {
		pText, pStyle := m.playStateText()
		stats = append(stats, pStyle.Render(pText))
		if !m.unhealthy() {
			if m.master {
				clk := lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
				stats = append(stats, clk.Render("◷ clock: master (reference)"))
			} else if m.st.Room {
				ds := lipgloss.NewStyle().Foreground(lipgloss.Color(driftColor(m.st.Drift)))
				stats = append(stats, ds.Render(driftChip(m.st.Drift)))
			} else {
				as := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
				stats = append(stats, as.Render("alone — no room"))
			}
		}
		if m.st.Cache > 0 {
			bs := lipgloss.NewStyle().Foreground(lipgloss.Color("39"))
			if m.st.Cache < 2 {
				bs = pausedStyle // starved: warn amber
			}
			stats = append(stats, bs.Render(fmt.Sprintf("≡ buf %.1fs", m.st.Cache)))
		}
		if m.st.Volume > 0 {
			vs := lipgloss.NewStyle().Foreground(lipgloss.Color("205"))
			stats = append(stats, vs.Render(fmt.Sprintf("♪ you: vol %.0f%%", m.st.Volume)))
		}
		if m.st.Muted { // mpv reports the mute flag: the volume number alone would lie
			stats = append(stats, pausedStyle.Render("♪ muted"))
		}
		if m.st.Sub != "" {
			// PERSONAL: the subtitle track is local (never posted, never
			// synced) — it only tells the viewer what is on screen
			ss := lipgloss.NewStyle().Foreground(lipgloss.Color("45"))
			stats = append(stats, ss.Render(fmt.Sprintf("⊞ you: sub %s [j in mpv]", sanitizeText(m.st.Sub))))
		}
	} else if m.now != "" || (m.st != nil && m.st.Lobby != nil) {
		pText, pStyle := m.playStateText()
		stats = append(stats, pStyle.Render(pText))
	}
	// a blank row above and below the bar: the position reads calmer
	return []string{style.Render(icon) + " " + name, "", bar, "", strings.Join(stats, statLbl.Render(" · "))}
}

// roomPaused: what the state chip shows. m.st.Paused is the LOCAL mpv
// pause flag as of the last UiState: for the master that IS the room's
// state; a follower's own player self-heals to the room within a tick and
// every engine branch emits local truth — so the chip honestly follows
// OUR player, and the ⚠ stale chip covers a diverged or dead room (the
// old comment claimed ROOM-following; the data never did — F8 item 2,
// A8 B2-RC3 honesty fix: align the comment, keep the local truth).
func (m Model) roomPaused() bool {
	return m.st != nil && (m.st.Paused || m.st.Mechanical)
}

func (m Model) watcherLines() []string {
	role := "you"
	if m.master {
		role = "you · master"
	}
	self := sanitizeText(m.nick)
	out := []string{"• " + nickStyle(self).Render(self) + dim.Render(" ("+role+")")}
	if len(m.peers) == 0 {
		out = append(out, dim.Render("○ waiting for follower…"))
	}
	for _, p := range m.sortedPeers() {
		sp := sanitizeText(p)
		out = append(out, "• "+nickStyle(sp).Render(sp))
	}
	for _, g := range m.gone {
		out = append(out, dim.Render("• "+sanitizeText(g)+" (offline)"))
	}
	return out
}

func (m Model) sortedPeers() []string {
	out := make([]string, 0, len(m.peers))
	for p := range m.peers {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// queueLines renders the queue box contents, at most n rows: a long queue
// is truncated and the last row says how many files are hidden (the box
// must never grow past its row budget — the whole dashboard would scroll
// the header off the terminal). At least one file name always survives:
// the overflow hint is not worth an empty box.
func (m Model) queueLines(n int) []string {
	if n <= 0 {
		return nil
	}
	if len(m.queue) == 0 {
		return []string{dim.Render("empty — ") + keyStyle.Render("/queue <file>") + dim.Render(" to add")}
	}
	shown := len(m.queue)
	if shown > n {
		shown = max(1, n-1) // the last row carries the overflow hint
	}
	out := make([]string, 0, n)
	for i := 0; i < shown; i++ {
		out = append(out, fmt.Sprintf("%d. %s", i+1, sanitizeText(m.queue[i])))
	}
	if shown < len(m.queue) {
		out = append(out, dim.Render(fmt.Sprintf("… +%d more", len(m.queue)-shown)))
	}
	return out
}

// padLines grows a slice with empty rows so its box has a stable height.
func padLines(lines []string, n int) []string {
	for len(lines) < n {
		lines = append(lines, "")
	}
	return lines
}

// dashView assembles the two-column dashboard: a full-width NOW PLAYING
// band under the header, then WATCHERS/QUEUE/SYSTEM on the left and the
// conversation with the input box on the right. A hotkey bar closes.
// chatBase is the dashboard chat box height without the menu: the rows
// the right column leaves to the conversation.
func (m Model) chatBase() int {
	if !m.mainPaneShown() {
		return 0
	}
	// the L1 lobby card rides above the MESSAGE input in the dashboard:
	// its rows come out of the chat viewport, the frame never overflows
	return max(1, m.colBudget()-m.vibeH()-3-2-m.lobbyCardH())
}

// chatBoxH is the dashboard chat box height: the base minus the rows
// the open menu borrows (menuBudget caps borrowing so chat never drops
// below 4 rows because of the menu).
func (m Model) chatBoxH() int {
	if !m.mainPaneShown() {
		return 0
	}
	return max(1, m.chatBase()-m.menuBudget())
}

func (m Model) dashView() string {
	leftW, rightW := m.dashGeom()
	budget := m.colBudget() // column rows below header+gap+optional band and above hotbar
	chatH := m.chatBoxH()
	vp := m.vp
	if m.helpOpen {
		vp = m.helpVp
	}
	if m.mainPaneShown() {
		vp.Width, vp.Height = m.chatWidth(), chatH // the CHAT box's inner width: a line that ends here is never cut by box()
	}

	var band []string
	if !m.nowOff {
		// the band's border breathes with playback: green, amber, idle grey
		bord := bordIdle
		if m.st != nil && m.st.Pos != nil {
			if m.roomPaused() {
				bord = bordPause
			} else {
				bord = bordPlay
			}
		}
		bandTitle := "NOW PLAYING"
		if m.st != nil && m.st.Pos != nil && m.roomPaused() {
			bandTitle += " · PAUSED"
		}
		bandHint := ""
		if m.duration > 0 && m.st != nil && m.st.Pos != nil && m.mode != modePick && m.mode != modePanels {
			// overlays own the keys: the bar cannot be clicked and the
			// ctrl nudge is dead there, so the hint must not promise them (F4)
			bandHint = "click bar or ctrl+←/→ to seek" // there is a bar to click
		}
		band = box(m.width, bandTitle, bandHint, m.nowPlayingLines(m.width-4), bord)
	}

	var left []string
	if leftW > 0 {
		showWatch := !m.watchOff
		showQueue := !m.queueOff
		showSys := !m.sysOff
		// the roster never outgrows the column: its tail (offline, late
		// joiners) yields first, with an overflow hint like the queue's
		roster := m.watcherLines()
		watLines, watH := roster, 0
		queueFloor := 0
		if showQueue {
			queueFloor = min(4, budget)
		}
		if showWatch {
			watLines = overflowTail(roster, budget-2)
			watH = 2 + len(watLines)
		}
		sysH := 0
		if showSys {
			if !showWatch && !showQueue {
				sysH = budget
			} else if n := min(sysRows, budget-watH-2-queueFloor); n > 0 {
				sysH = n + 2
			}
		}
		if showWatch && budget-watH-sysH < queueFloor {
			// cramped: the roster shrinks to what the system tail and the
			// queue floor leave; a one-row roster survives, an empty one
			// does not (the box title still carries the count)
			if keep := budget - sysH - queueFloor - 2; keep >= 1 {
				watLines = overflowTail(roster, keep)
				watH = 2 + len(watLines)
			} else {
				watLines, watH = nil, 0
			}
		}
		queueH := 0
		if showQueue {
			// the queue stretches over the rest, never below its floor
			queueH = max(queueFloor, budget-watH-sysH)
		} else if showSys {
			// queue hidden: system reclaims the leftover left-column rows
			sysH = max(sysH, budget-watH)
		}

		if watH > 2 {
			left = append(left, box(leftW, fmt.Sprintf("WATCHERS (%d)", len(m.peers)+1), "", watLines, bordWatch)...)
		}
		if queueH >= 3 {
			qBord := bordQueue // vivid pink: content
			if len(m.queue) == 0 {
				qBord = bordQueueIdle // muted orchid: same family, quieter than grey
			}
			queueTitle := fmt.Sprintf("QUEUE (%d)", len(m.queue))
			if len(m.queue) > 0 {
				queueTitle += " · /skip next" // the hint lives in the title, not in the rows
			}
			left = append(left, box(leftW, queueTitle, "", padLines(m.queueLines(queueH-2), queueH-2), qBord)...)
		}
		if sysH >= 3 {
			sys := m.renderSysLinesAt(leftW - 4)
			shown := len(sys)
			if shown > sysH-2 {
				sys = sys[shown-(sysH-2):] // a glanceable tail, never a reading surface
				shown = sysH - 2
			}
			for len(sys) < sysH-2 {
				sys = append(sys, "")
			}
			left = append(left, box(leftW, "SYSTEM", fmt.Sprintf("%d-line tail", shown), sys, bordSys)...)
		}
	}

	in := strings.TrimRight(m.input.View(), " ")
	hint := ""
	if m.lastErr != "" {
		hint = errStyle.Render(m.lastErr)
	}
	msg := []string{joinLR(in, hint, rightW-4)}
	// L1 §5: the card rides above the MESSAGE input here too — the
	// dashboard is the layout a real terminal shows. chatBase pays the
	// card's rows out of the CHAT viewport, so nothing overflows.
	msg = append(m.lobbyLines(rightW-4), msg...)
	msg = append(msg, m.menuLines(rightW-4)...) // Tab completion menu, when open

	var right []string
	if m.vibeH() > 0 {
		// the equalizer border follows the state, like the band's: the
		// paused amber is the same one the bars wear
		vBord := bordIdle
		if m.st != nil && m.st.Pos != nil {
			if m.st.Paused {
				vBord = bordPause
			} else {
				vBord = bordVibe
			}
		}
		right = append(right, box(rightW, "EQUALIZER", m.vibeLabel(), m.vibePanel(rightW-4), vBord)...)
	}
	if m.mainPaneShown() {
		paneTitle := "CHAT"
		switch {
		case m.helpOpen:
			paneTitle = "KEYS" // the pane shows what it is (UI-1)
		case m.mode == modePanels:
			paneTitle = "PANELS"
		}
		right = append(right, box(rightW, paneTitle, "", strings.Split(vp.View(), "\n"), bordChat)...)
	}
	right = append(right, box(rightW, "MESSAGE", "", msg, bordMsg)...)

	role := "follower"
	if m.master {
		role = "master"
	}
	header := joinLR(title.Render("▷ WATCHPARTY ")+roleStyle[role].Render(strings.ToUpper(role)), m.connChip(), m.width)
	// the hotbar echoes the panel hues: each shortcut wears the color of
	// what it controls (green=playback, cyan=seek, purple=menu, amber=movie,
	// orange=system pane)
	hue := func(c string) lipgloss.Style { return lipgloss.NewStyle().Foreground(lipgloss.Color(c)) }
	verb := "pause" // contextual: the key does what the room needs now
	if m.st != nil && m.st.Paused {
		verb = "play"
	}
	hotbar :=
		keyStyle.Render("[ctrl+space]") + hue("2").Render(" "+verb+" · ") +
			keyStyle.Render("[ctrl+←/→]") + hue("6").Render(fmt.Sprintf(" ±%.0fs · ", seekStep)) +
			keyStyle.Render("[ctrl+shift+←/→]") + hue("6").Render(fmt.Sprintf(" ±%.0fs · ", seekStepBig)) +
			keyStyle.Render("[ctrl+p]") + hue("141").Render(" files · ") +
			keyStyle.Render("[F1 keys]") + " " +
			keyStyle.Render("[F2 panes]")
	if m.helpOpen {
		// the keys pane owns the keys: the row must say what they do there
		hotbar = dim.Render(m.helpHint())
	} else if m.mode == modePick {
		// the picker owns the keys: the hotbar's shortcuts are dead
		// there, so the row must tell the truth instead (F4)
		hotbar = dim.Render(m.pickControls())
	} else if m.mode == modePanels {
		hotbar = dim.Render(m.panelControls())
	}

	var b strings.Builder
	b.WriteString(header + "\n\n") // gap row: the header reads calmer off the band
	for _, l := range band {       // the now-playing band spans both columns
		b.WriteString(l + "\n")
	}
	rows := max(len(left), len(right))
	for i := 0; i < rows; i++ {
		if leftW == 0 {
			b.WriteString(padCut(right[i], rightW) + "\n")
			continue
		}
		l, r := "", ""
		if i < len(left) {
			l = left[i]
		} else if i < len(right) {
			// left column spent: keep the right column in its lane
			l = strings.Repeat(" ", leftW)
		}
		if i < len(right) {
			r = right[i]
		}
		b.WriteString(l + " " + padCut(r, rightW) + "\n")
	}
	b.WriteString(hotbar) // no trailing \n: it would render one row past the viewport and scroll the header off
	return b.String()
}

// menuLines renders the open completion menu: selected row reversed,
// descriptions dim, windowed to menuMax rows around the cursor so the
// box never grows past the terminal. Empty when closed.
const menuMax = 16

func (m Model) menuLines(w int) []string {
	budget := m.menuBudget()
	if !m.compOpen || len(m.compItems) == 0 || budget <= 0 {
		return nil
	}
	lo := max(0, min(m.compCursor-(budget-1)/2, len(m.compItems)-budget))
	hi := min(len(m.compItems), lo+budget)
	out := make([]string, 0, budget)
	for i := lo; i < hi; i++ {
		it := m.compItems[i]
		row := "   " + it.text
		if i == m.compCursor {
			row = pickCur.Render(" ▸ " + it.text + " ")
		}
		if it.desc != "" {
			row += dim.Render("  " + it.desc)
		}
		out = append(out, padCut(row, w))
	}
	if hi < len(m.compItems) && len(out) > 0 { // indicator stays inside the budget
		out[len(out)-1] = dim.Render(padCut(fmt.Sprintf("   … +%d more (↓)", len(m.compItems)-hi+1), w))
	}
	return out
}

// vibeH: the equalizer drops out when hidden (/panel eq), in zen mode, or
// on short screens (incl. when the L1 lobby card needs the rows) — chat
// survives first and the frame never overflows.
func (m Model) vibeH() int {
	if m.zen || m.eqOff {
		return 0
	}
	if m.mainPaneShown() {
		if m.colBudget()-10-5-m.lobbyCardH() < 4 {
			return 0
		}
		return 10
	}
	if m.colBudget()-10-3-m.lobbyCardH() < 0 {
		return 0
	}
	return 10
}

// menuRows is the raw height the open menu wants (the more-indicator
// replaces the last window row when truncated, so it needs no extra row).
func (m Model) menuRows() int {
	if !m.compOpen {
		return 0
	}
	return min(len(m.compItems), menuMax)
}

// menuBudget caps what the menu may borrow: when chat is visible it never
// drops below 4 rows; when chat is hidden the menu uses available space.
func (m Model) menuBudget() int {
	if !m.zen && !m.mainPaneShown() {
		if m.dashOn() {
			avail := max(0, m.colBudget()-m.vibeH()-3-m.lobbyCardH())
			return min(m.menuRows(), avail)
		}
		_, avail, _, _, _ := m.layoutCore()
		return min(m.menuRows(), max(0, avail))
	}
	_, vh, _, _, _ := m.layoutCore()
	return min(m.menuRows(), max(0, vh-4))
}

func (m Model) View() string {
	if m.height == 0 {
		return m.spin.View() + " connecting…\n"
	}
	if !m.zen && m.dashOn() {
		return m.dashView()
	}
	cw, vh, showBar, showSys, showFooter := m.layout()
	vp := m.vp // sized copies: View must not depend on Update having run first
	if m.helpOpen {
		vp = m.helpVp
	}
	vp.Width, vp.Height = cw, vh
	sysVp := m.sysVp
	sysVp.Width, sysVp.Height = cw, 2

	var b strings.Builder
	l1, l2 := m.headerLines(cw)
	b.WriteString(l1 + "\n")
	if !m.zen && !m.nowOff {
		b.WriteString(l2 + "\n")
		if showBar {
			b.WriteString(m.progressBar(cw) + "\n")
		}
	}
	if m.zen || m.mainPaneShown() {
		b.WriteString(vp.View() + "\n")
	}
	for _, l := range m.menuLines(cw) { // stacked layout: the menu floats above the input
		b.WriteString(l + "\n")
	}
	for _, l := range m.lobbyLines(cw) { // L1 §5: the last-watched card rides above the input
		b.WriteString(l + "\n")
	}
	if !m.zen {
		if showSys {
			b.WriteString(m.sysDivider(cw) + "\n")
			b.WriteString(sysVp.View() + "\n")
		}
		if showFooter {
			b.WriteString(m.footerLine(cw) + "\n")
		}
	}
	// textinput pads its view to the full input width; the padding would
	// eat the whole gap in joinLR, so measure and render without it
	in := strings.TrimRight(m.input.View(), " ")
	b.WriteString(joinLR(in, m.inputSideHint(vp), cw))
	return frame.Render(b.String())
}

// sysDivider separates the chat pane from the system tail.
func (m Model) sysDivider(cw int) string {
	label := dim.Render("─ system ")
	return label + dim.Render(strings.Repeat("─", max(0, cw-lipgloss.Width(label))))
}

// inputSideHint picks the right-hand input row hint: the last error wins
// (red, truncated to fit), then the scrollback marker. The used width is
// computed from the actual content: textinput.View() pads to its full
// Width, which would leave no room for the hint.
func (m Model) inputSideHint(vp viewport.Model) string {
	if m.lastErr != "" {
		used := lipgloss.Width(m.prompt()) + lipgloss.Width(m.input.Value())
		if m.input.Value() == "" {
			used += lipgloss.Width(m.input.Placeholder)
		}
		gap := m.contentWidth() - used - 2
		if gap < 8 {
			return "" // no room: the error stays in the system log
		}
		s, cut := m.lastErr, false
		for lipgloss.Width(s) > gap {
			_, sz := utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-sz]
			cut = true
		}
		if cut {
			s += "…"
		}
		return errStyle.Render(s)
	}
	if !vp.AtBottom() {
		return dim.Render("↑ more")
	}
	return ""
}

// renderChatLines renders the human conversation: bright, word-wrapped,
// never mixed with machine output. Consecutive messages from the same
// nick AND the same side within five minutes form a group under ONE
// "HH:MM nick" header row (an inbound line never groups with our own, even
// under our name); the bodies follow below it, each between the side's
// fixed rail and the pane.
// In a two-person room (exactly one visible peer) our own groups sit at the
// right rail and the other participant's at the left one — the side is
// decided here, from ownership, never from master/follower or the nickname.
func (m Model) renderChatLines() []string { return m.renderChatLinesAt(m.chatWidth()) }

// Chat row geometry: a body row's colored rail and the gap before its text.
// Left side:  rail, gap, text from column chatIndent to the pane's edge.
// Right side: text up to column cw-chatIndent-1, gap, rail at the pane's last
// column. A group header sits in the same text columns (it starts at
// chatIndent on the left, ends at cw-chatIndent-1 on the right) — aligned
// with the bodies, not with the pane border.
const (
	chatGapW   = 1            // between a rail and the text
	chatIndent = 1 + chatGapW // the text column: rail + gap
	railLeft   = "▏"
	railRight  = "▕"
)

// twoPerson: the room holds us and exactly one visible peer.
func (m Model) twoPerson() bool { return len(m.peers) == 1 }

// hugRight pads a rendered line on the LEFT so it ends at column w
// (display columns; a line already there is returned as is).
func hugRight(line string, w int) string {
	if p := w - lipgloss.Width(line); p > 0 {
		return strings.Repeat(" ", p) + line
	}
	return line
}

func (m Model) renderChatLinesAt(cw int) []string {
	var out []string
	prevIdx := -1
	faded := false // the group's head decides: a continuation inherits it
	for i, e := range m.log {
		if e.kind != entChat {
			continue
		}
		prev := entry{}
		if prevIdx >= 0 {
			prev = m.log[prevIdx]
		}
		cont := prevIdx >= 0 && prev.nick == e.nick && prev.own == e.own &&
			e.at.Sub(prev.at) < 5*time.Minute
		if !cont {
			faded = m.zen && time.Since(e.at) > zenDimAfter
		}
		out = append(out, m.renderEntry(e, cw, cont, faded)...)
		prevIdx = i
	}
	return out
}

// renderSysLines renders events and engine lines dim; consecutive same-type
// engine lines collapse to their last line plus a hidden count, so sync
// chatter stays a compact tail instead of burying the conversation.
func (m Model) renderSysLines() []string { return m.renderSysLinesAt(m.sysWidth()) }

func (m Model) renderSysLinesAt(cw int) []string {
	var out []string
	for i := 0; i < len(m.log); i++ {
		e := m.log[i]
		if e.kind == entChat {
			continue // not system noise, but still breaks an engine run
		}
		if e.kind != entEngine {
			out = append(out, m.renderEntry(e, cw, false, false)...)
			continue
		}
		j := i
		for j+1 < len(m.log) && m.log[j+1].kind == entEngine &&
			engineKind(m.log[j+1].text) == engineKind(e.text) {
			j++
		}
		lines := m.renderEntry(m.log[j], cw, false, false)
		if j > i {
			lines[len(lines)-1] += dim.Render(fmt.Sprintf("  (%d)", j-i))
		}
		out = append(out, lines...)
		i = j
	}
	for k, l := range out { // thin gutter: system reads as a sidebar, chat pops
		out[k] = gutStyle.Render("▏") + l
	}
	return out
}

// sysIcon maps a system-line's first token to an icon + color, shared by
// engine lines and room events: the tail reads at a glance.
func sysIcon(body string) (string, lipgloss.Style) {
	tok := body
	if i := strings.IndexAny(tok, " 	"); i >= 0 {
		tok = tok[:i]
	}
	switch {
	case tok == "playing" || tok == "load":
		return "▶ ", loadStyle
	case tok == "pause":
		return "⏸ ", pausedStyle
	case tok == "play":
		return "▶ ", playingStyle
	case tok == "seek":
		return "⇄ ", seekStyle
	case tok == "err:":
		return "✗ ", errStyle
	case tok == "queued":
		return "+ ", bordQueue
	case tok == "queue:":
		return "≡ ", bordQueue
	case strings.HasSuffix(body, " joined"):
		return "→ ", joinStyle
	case strings.HasSuffix(body, " left"):
		return "← ", leftStyle
	case strings.HasPrefix(body, "two masters"):
		return "! ", noticeStyle
	case strings.HasPrefix(body, "[conn]"):
		return "⌁ ", noticeStyle
	case tok == "room:":
		return "⌂ ", dim
	}
	return "· ", dim
}

// chatLabel is the nickname a group header shows: cut to what the header
// row can afford (display columns), and never blank — the server sends what
// it sends, so an empty or zero-width nick gets a visible placeholder.
func chatLabel(nick string, maxW int) string {
	if lipgloss.Width(nick) == 0 {
		nick = "?"
	}
	return fitWidth(nick, maxW) // 1..maxW columns wide
}

// chatHeader is a group's "HH:MM nick" row: dim time + speaker-colored
// nick, placed in the side's text columns. zen only: a faded group's whole
// row is dimmed, so it carries no other color (an inner reset would end the
// dim mid-row).
func chatHeader(e entry, cw int, right, faded bool) string {
	nick := sanitizeText(e.nick)
	label := chatLabel(nick, max(1, cw-2*chatIndent-6)) // "HH:MM " + label must fit the text columns
	var head string
	if faded { // no inner color: a reset would end the dim mid-row
		head = e.at.Format("15:04") + " " + label
	} else {
		head = timeStyle.Render(e.at.Format("15:04")) + " " + nickStyle(nick).Render(label) // the color follows the real nick, also when it is cut
	}
	if right {
		head = hugRight(head, cw-chatIndent)
	} else {
		head = strings.Repeat(" ", chatIndent) + head
	}
	if faded {
		head = dim.Render(head)
	}
	return head
}

// wrapChat wraps chat text to width without dropping runes on oversized words
// (e.g. long URLs or unbroken tokens): words exceeding width break across lines
// at display-width rune boundaries instead of truncating with an ellipsis.
func wrapChat(text string, width int) []string {
	if width < wrapFloor {
		width = wrapFloor
	}
	var out []string
	line, lw := "", 0
	flush := func() {
		out = append(out, strings.TrimRight(line, " "))
		line, lw = "", 0
	}
	for _, word := range strings.Fields(text) {
		ww := lipgloss.Width(word)
		if lw > 0 && lw+1+ww <= width {
			line += " " + word
			lw += 1 + ww
			continue
		}
		if lw > 0 {
			flush()
		}
		for lipgloss.Width(word) > width {
			var chunk strings.Builder
			cw := 0
			cutBytes := 0
			for i, r := range word {
				rw := lipgloss.Width(string(r))
				if cutBytes > 0 && cw+rw > width {
					break
				}
				chunk.WriteRune(r)
				cw += rw
				cutBytes = i + utf8.RuneLen(r)
			}
			out = append(out, chunk.String())
			word = word[cutBytes:]
		}
		line, lw = word, lipgloss.Width(word)
	}
	if line != "" || len(out) == 0 {
		out = append(out, strings.TrimRight(line, " "))
	}
	return out
}

// chatBodies wraps one message into body rows of a side. The rail and its
// gap are reserved BEFORE wrapping, so every row of the side carries its
// rail at the same column — whatever the message's length — and a right-side
// row's text ends just before the gap.
func chatBodies(e entry, cw int, right, faded bool) []string {
	nick := sanitizeText(e.nick)
	rows := wrapChat(sanitizeText(e.text), cw-chatIndent)
	for i, r := range rows {
		switch {
		case faded && right:
			rows[i] = dim.Render(hugRight(r, cw-chatIndent) + " " + railRight)
		case faded:
			rows[i] = dim.Render(railLeft + " " + r)
		case right:
			rows[i] = hugRight(r, cw-chatIndent) + " " + nickStyle(nick).Render(railRight)
		default:
			rows[i] = nickStyle(nick).Render(railLeft) + " " + r
		}
	}
	return rows
}

func (m Model) renderEntry(e entry, cw int, cont, faded bool) []string {
	switch e.kind {
	case entChat:
		// zen only: a message older than zenDimAfter fades into the calm
		// surface (the group head decides, a continuation inherits it).
		right := m.twoPerson() && e.own
		var lines []string
		if !cont { // a group's first message opens with its header row
			lines = append(lines, chatHeader(e, cw, right, faded))
		}
		return append(lines, chatBodies(e, cw, right, faded)...)
	case entEngine:
		body := strings.TrimPrefix(e.text, "> ")
		icon, style := sysIcon(body)
		lines := wrapIndented(icon+body, cw, lipgloss.Width(icon), "")
		for i, l := range lines {
			lines[i] = style.Render(l)
		}
		return lines
	default: // entEvent: icon-prefixed, colored by kind
		body := strings.TrimPrefix(e.text, "> ")
		icon, style := sysIcon(body)
		lines := wrapIndented(icon+body, cw, lipgloss.Width(icon), "")
		for i, l := range lines {
			lines[i] = style.Render(l)
		}
		return lines
	}
}

// engineKind is the collapse key: the first token after the ">" prompt, so
// "> pause" and "> play" never merge (the last real state must stay visible)
// while repeats like "> seek @1.0s", "> seek @2.0s" collapse to the newest.
// An actor is part of the fact: "pause by bo" must not collapse into "pause".
func engineKind(text string) string {
	t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), ">"))
	f := strings.Fields(t)
	if len(f) == 0 {
		return ""
	}
	if len(f) >= 2 && f[1] == stallMark {
		return f[0] + " " + stallMark // a stall pause is its own fact
	}
	if len(f) >= 3 && f[1] == "by" {
		return f[0] + " by " + f[2]
	}
	return f[0]
}

// wrapIndented word-wraps plain text to width; continuation lines get
// indent spaces. A single word wider than the line is hard-cut with an
// ellipsis (display-width aware, never overflows the frame).
func wrapIndented(text string, width, indent int, first string) []string {
	if width < wrapFloor {
		width = wrapFloor
	}
	empty := lipgloss.Width(first)
	line, lw := first, empty
	var out []string
	flush := func() {
		out = append(out, strings.TrimRight(line, " "))
		line, lw, empty = strings.Repeat(" ", indent), indent, indent
	}
	for _, word := range strings.Fields(text) {
		for {
			need := lipgloss.Width(word)
			if lw > empty {
				need++ // separating space
			}
			if lw+need <= width || lw == empty {
				break // fits, or the line is fresh and must take the word
			}
			flush()
		}
		if lw == empty && lw+lipgloss.Width(word) > width { // wider than a whole line
			fit := width - lw - 1
			cut := word
			for lipgloss.Width(cut) > fit && len(cut) > 0 {
				_, sz := utf8.DecodeLastRuneInString(cut)
				cut = cut[:len(cut)-sz]
			}
			out = append(out, strings.TrimRight(line+cut, " ")+"…")
			line, lw, empty = strings.Repeat(" ", indent), indent, indent // fresh line, nothing to flush
			continue
		}
		sep := ""
		if lw > empty {
			sep = " "
		}
		line += sep + word
		lw += len(sep) + lipgloss.Width(word)
	}
	if line != "" || len(out) == 0 {
		out = append(out, strings.TrimRight(line, " "))
	}
	return out
}

// pickControls is the picker's honest control line: what the keys DO in
// the current mode (F4). The dashboard hotbar shows it while the picker
// is open — the hotbar's shortcuts are dead there.
func (m Model) pickControls() string {
	if m.pickFiltering {
		return "type to filter · ↑/↓ move · enter done · esc clear"
	}
	enter := "enter play"
	if m.pickAct == pickActQueue {
		enter = "enter enqueue"
	}
	return "↑/↓ move · " + enter + " · q queue · / filter · r retry · esc cancel · F1 keys"
}

// helpLines is the F1 keys sheet: every global key (the F5 ones
// included) plus the picker's controls. While the sheet is up it owns
// navigation and confirmation; the playback hotkeys and typing keep
// working over the chat input.
func (m Model) helpLines() []string {
	out := []string{
		title.Render("KEYS") + dim.Render("  ↑/↓ pgup/pgdn home/end scroll · F1/esc closes"),
		"",
		title.Render("playback"),
		"ctrl+space or alt+p  play/pause (the room hears it)",
		"ctrl+←/→            seek ±5s",
		"ctrl+shift+←/→      seek ±30s",
		"alt+←/→             seek ±5s (terminal-proof alias)",
		title.Render("subtitles (local — the room never hears it)"),
		"alt+↑/↓             sub-delay ±0.5s",
		"/sub [name]         attach a sidecar sub · bare /sub lists them",
		"/subdelay <±sec>    set the timing precisely · 0 resets",
		"j / J (mpv window)  cycle the tracks: sidecar → off → embedded → sidecar (one j turns them off)",
		title.Render("audio (local — the room never hears it)"),
		"ctrl+↑/↓            volume ±5",
		"alt+m               mute",
		title.Render("interface"),
		"ctrl+p              file browser (pick / queue)",
		"F2 or /panel        show/hide TUI panes (now, watchers, queue, system, eq, chat)",
		"ctrl+z              movie mode · ctrl+g system pane",
		"enter send · up/down history · pgup/pgdn scroll · tab complete",
		"enter on empty input  resume the last-watched lobby (visible refusal when none)",
		"",
		"commands: /list /pick /play [file] /queue [file] /sub [sub] /subdelay <±sec> /skip /invite /panel [pane] /help /quit",
		"picker: up/down move · enter play/enqueue · q queue · esc cancel",
		dim.Render("legacy conhost: ctrl+z / ctrl+g are dead there — alt keys and F1 still work"),
	}
	return out
}

// ansiSeq matches an SGR escape: a styled sheet row is folded as plain
// text and re-styled per resulting row.
var ansiSeq = regexp.MustCompile("\x1b\\[[0-9;:?]*m")

// helpRows is the keys sheet folded to the pane's width in display columns:
// a row that would be cut at the pane edge continues on the next row,
// aligned under its description column, and a styled row keeps its style.
func (m Model) helpRows(w int) []string {
	out := make([]string, 0, 40)
	for _, l := range m.helpLines() {
		text := ansiSeq.ReplaceAllString(l, "")
		if lipgloss.Width(text) <= w {
			out = append(out, l)
			continue
		}
		col := helpHang(text) // byte offset of the description column (0 for a single-column row)
		st := rowStyle(l)
		// a single-column row folds under a short indent; multi-byte arrow
		// glyphs in the key column use display width, not byte length
		indent := max(2, lipgloss.Width(text[:col]))
		for _, r := range wrapIndented(text[col:], w, indent, text[:col]) {
			out = append(out, st.Render(r))
		}
	}
	return out
}

// helpHang is a sheet row's description column: the text after its key
// column (the first run of two or more spaces); 0 for a single-column row.
func helpHang(s string) int {
	i := strings.Index(s, "  ")
	if i < 4 {
		return 0
	}
	return len(s) - len(strings.TrimLeft(s[i:], " "))
}

// rowStyle is the one style a styled sheet row wears (title or dim), read
// from its SGR prefix; a plain row gets no style.
func rowStyle(l string) lipgloss.Style {
	head := func(s string) string {
		if strings.HasPrefix(s, "\x1b[") {
			if i := strings.Index(s, "m"); i > 0 {
				return s[:i+1]
			}
		}
		return ""
	}
	switch head(l) {
	case head(dim.Render("x")):
		return dim
	case head(title.Render("x")):
		return title
	}
	return lipgloss.NewStyle()
}

func (m Model) pickLines() []string {
	// The footer must say what the keys DO in this mode: the picker is
	// honest about its controls (F4).
	head := "pick a film"
	if m.pickAct == pickActQueue {
		head = "queue a film"
	}
	out := []string{title.Render(head) + dim.Render("  "+m.pickControls())}
	if m.pickFiltering || m.pickFilter != "" {
		cursor := ""
		if m.pickFiltering {
			cursor = "_"
		}
		out = append(out, dim.Render("filter: ")+title.Render(sanitizeText(m.pickFilter)+cursor))
	}
	switch {
	case m.pickLoading:
		out = append(out, dim.Render("loading files…"))
	case m.pickErr != "":
		out = append(out, errStyle.Render("could not load files: "+sanitizeText(m.pickErr)))
		out = append(out, dim.Render("press r to retry · esc cancel"))
	case len(m.pickItems) == 0:
		if m.pickFilter != "" {
			out = append(out, dim.Render("(no matches for filter — esc to clear)"))
		} else {
			out = append(out, dim.Render("(no videos on server — press r to refresh)"))
		}
	default:
		for i, f := range m.pickItems {
			sf := sanitizeText(f)
			if i == m.pickCursor {
				out = append(out, pickCur.Render(" ▸ "+sf+" "))
			} else {
				out = append(out, "   "+sf)
			}
		}
	}
	return out
}

// knownFile guards typos when we have a cached list; with no cache yet
// the server stays the judge (it silently no-ops unknown enqueues).
func (m Model) knownFile(name string) bool {
	if len(m.files) == 0 {
		return true
	}
	for _, f := range m.files {
		if f == name {
			return true
		}
	}
	return false
}

// headerLines renders the two header rows: identity + connection, then
// now-playing + clock. Movie-night mode collapses them into one row.
func (m Model) headerLines(cw int) (string, string) {
	role := "follower"
	if m.master {
		role = "master"
	}
	if m.zen {
		z := m.zenSyncChip()
		return joinLR(m.nowChip(max(8, cw-lipgloss.Width(z)-1)), z, cw), ""
	}
	l1 := joinLR(roleStyle[role].Render("watchparty "+role), m.connChip(), cw)
	l2 := joinLR(m.nowChip(cw-lipgloss.Width(m.clockChip())-1), m.clockChip(), cw)
	return l1, l2
}

func (m Model) connChip() string {
	switch m.conn {
	case "connected":
		// the count includes yourself: "alone" must never read as "someone is here"
		w := "alone"
		if n := len(m.peers); n > 0 {
			w = fmt.Sprintf("you + %d", n)
		}
		up := ""
		if !m.connSince.IsZero() {
			up = " · up " + humanDur(time.Since(m.connSince))
		}
		return connStyle["connected"].Render("● connected · "+w) + dim.Render(up)
	case "reconnecting":
		return connStyle["reconnecting"].Render(fmt.Sprintf("○ retry %d · backoff %ds", m.retry, m.retryDelay))
	case "lost":
		return connStyle["lost"].Render("● lost")
	default:
		return dim.Render("○ connecting")
	}
}

func (m Model) nowChip(budget int) string {
	if m.now == "" {
		if m.st != nil && m.st.Pos != nil {
			return dim.Render("—") // playing, but the title is not known yet
		}
		if m.st != nil && m.st.Lobby != nil {
			return dim.Render(fitWidth("— idle (last watched ready)", budget))
		}
		return dim.Render(fitWidth("— nothing playing", budget))
	}
	icon, style := "▶", playingStyle
	if m.roomPaused() {
		icon, style = "⏸", pausedStyle
	}
	// the title must never grow the row past the frame: a long file name
	// would push the header off the terminal
	return style.Render(icon) + " " + fitWidth(sanitizeText(m.now), budget-2)
}

func (m Model) clockChip() string {
	if m.st == nil || m.st.Pos == nil {
		return ""
	}
	clock := clockStr(*m.st.Pos)
	if m.duration > 0 {
		clock += " / " + clockStr(m.duration)
	}
	return dim.Render(clock)
}

// zenSyncChip is the movie-night header's right side using the shared status
// hierarchy (UI-2): connection/stale warning first, then paused/opening state,
// then remaining time, then clock/drift (only when healthy), then local sub.
func (m Model) zenSyncChip() string {
	var parts []string
	if hText, hStyle := m.syncHealthText(); hText != "" {
		parts = append(parts, hStyle.Render(hText))
	}
	if m.st == nil || m.st.Pos == nil {
		if m.now != "" || (m.st != nil && m.st.Lobby != nil) {
			pText, pStyle := m.playStateText()
			parts = append(parts, pStyle.Render(pText))
		}
		return strings.Join(parts, dim.Render(" · "))
	}
	if m.roomPaused() {
		pText, pStyle := m.playStateText()
		parts = append(parts, pStyle.Render(pText))
	}
	if m.duration > 0 {
		parts = append(parts, dim.Render("-"+clockStr(max(0, m.duration-*m.st.Pos))+" left"))
	}
	if m.st.Sub != "" { // personal: the local subtitle track
		parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color("45")).Render("⊞ "+sanitizeText(m.st.Sub)))
	}
	if !m.unhealthy() {
		if m.master {
			parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Render("◷ master clock"))
		} else if m.st.Room {
			parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color(driftColor(m.st.Drift))).
				Render(driftChip(m.st.Drift)))
		} else { // F9 R1: alone — the drift chip would be fabricated data
			parts = append(parts, dim.Render("alone — no room"))
		}
	}
	return strings.Join(parts, dim.Render(" · "))
}

// progressBar renders the seek bar with a position head and time labels
// at both ends; green while playing, amber while paused so the state reads
// even in the corner of an eye.
func (m Model) progressBar(cw int) string {
	if m.duration <= 0 || m.st == nil || m.st.Pos == nil {
		return ""
	}
	frac := *m.st.Pos / m.duration
	frac = min(max(frac, 0), 1)
	elapsed, total := clockStr(*m.st.Pos), clockStr(m.duration)
	bw := cw - lipgloss.Width(elapsed) - lipgloss.Width(total) - 4
	bw = max(bw, 8)
	fill := int(frac * float64(bw))
	col := lipgloss.Color("2")
	if m.st.Paused {
		col = lipgloss.Color("3")
	}
	head := lipgloss.NewStyle().Foreground(col)
	rest := lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	bar := head.Render(strings.Repeat("█", fill)) +
		rest.Render(strings.Repeat("░", bw-fill))
	return timeStyle.Render(elapsed) + " " + bar + " " + timeStyle.Render(total)
}

// driftChip is the movie-mode sync strip's drift string: a heads-up
// triangle plus the signed seconds. The band color stays with driftColor.
func driftChip(d float64) string {
	return fmt.Sprintf("▸ %+.1fs", d)
}

// driftColor bands drift for the footer and the dashboard stat row, so the
// classic and dashboard layouts never disagree about what "bad" means.
func driftColor(d float64) string {
	switch {
	case d > 1 || d < -1:
		return "1" // hard re-seek territory
	case d > 0.15 || d < -0.15:
		return "3" // tempo-nudge territory
	default:
		return "2" // inside the smooth-sync band
	}
}

// footerLine: queue preview on the left, the live sync/health gauge on the right.
func (m Model) footerLine(cw int) string {
	right := ""
	if hText, hStyle := m.syncHealthText(); hText != "" {
		right = hStyle.Render(hText)
	} else if m.master {
		right = dim.Render(fmt.Sprintf("%d listening", len(m.peers)))
	} else if m.st != nil && m.st.Pos != nil && m.st.Room {
		right = lipgloss.NewStyle().Foreground(lipgloss.Color(driftColor(m.st.Drift))).
			Render(driftChip(m.st.Drift))
	} else if m.st != nil && m.st.Pos != nil {
		right = dim.Render("alone — no room")
	}
	preview := m.queuePreview()
	if m.queueOff { // /panel queue hides the preview half; the gauge stays
		preview = ""
	}
	if right != "" && preview != "" {
		avail := cw - lipgloss.Width(right) - 1
		if avail < 6 {
			preview = ""
		} else if lipgloss.Width(preview) > avail {
			preview = dim.Render(fitWidth(ansiSeq.ReplaceAllString(preview, ""), avail))
		}
	}
	return joinLR(preview, right, cw)
}

// overflowTail keeps the first n roster rows and replaces the rest with a
// dim "+N more" hint (queueLines parity); a one-row budget keeps the first
// row itself — the box title already carries the count.
func overflowTail(lines []string, n int) []string {
	if n < 1 || len(lines) <= n {
		return lines
	}
	if n == 1 {
		return lines[:1]
	}
	out := append([]string(nil), lines[:n-1]...)
	return append(out, dim.Render(fmt.Sprintf("… +%d more", len(lines)-(n-1))))
}

func (m Model) queuePreview() string {
	if len(m.queue) == 0 {
		return dim.Render("queue empty")
	}
	parts := make([]string, 0, min(2, len(m.queue)))
	for i, q := range m.queue {
		if i == 2 {
			break
		}
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, sanitizeText(q)))
	}
	s := dim.Render("next ") + strings.Join(parts, " · ")
	if len(m.queue) > 2 {
		s += dim.Render(fmt.Sprintf(" (+%d)", len(m.queue)-2))
	}
	return s
}

// joinLR puts left and right on one line, right-aligned; drops the right
// side when they would collide (never cuts styled strings mid-escape).
func joinLR(l, r string, w int) string {
	if r == "" {
		return l
	}
	gap := w - lipgloss.Width(l) - lipgloss.Width(r)
	if gap < 1 {
		return l
	}
	return l + strings.Repeat(" ", gap) + r
}

// clockStr formats seconds as m:ss below an hour, h:mm:ss above.
func clockStr(sec float64) string {
	s := int(sec)
	if s < 0 {
		s = 0
	}
	if s < 3600 {
		return fmt.Sprintf("%d:%02d", s/60, s%60)
	}
	return fmt.Sprintf("%d:%02d:%02d", s/3600, s%3600/60, s%60)
}

// humanDur renders "42s", "12m" or "1h 3m" for the connection age.
func humanDur(d time.Duration) string {
	if d < 0 {
		d = 0 // a backwards clock step must not print a negative duration
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// queueStr renders a queue list for a log line: the first three names
// plus a count. A 25-file queue would otherwise wrap over a dozen lines
// and swallow the whole system tail.
func queueStr(q []string) string {
	clean := make([]string, 0, min(3, len(q)))
	for i := 0; i < len(q) && i < 3; i++ {
		clean = append(clean, sanitizeText(q[i]))
	}
	if len(q) <= 3 {
		return "[" + strings.Join(clean, ", ") + "]"
	}
	return "[" + strings.Join(clean, ", ") + fmt.Sprintf(" (+%d)", len(q)-3) + "]"
}
