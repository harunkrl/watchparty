package ui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"watchparty/client-go/internal/cmd"
	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

// P1: untrusted peer chat, nicks, and filenames must have ANSI CSI/OSC and
// control characters stripped before rendering.
func TestP1SanitizesUntrustedANSIAndControlChars(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
	m = upd(t, m, resizeSettleMsg{})
	evilNick := "bo\x1b[2J\x1b]52;c;evil\x07"
	evilText := "hi\x1b[31mred\x1b[0m\r\n\x07world"
	evilFile := "film\x1b[2J.mkv"

	m = upd(t, m, room.Event{Type: "hello", Now: evilFile, Queue: []string{evilFile}, Roster: []string{"ada", evilNick}})
	m = upd(t, m, room.Event{Type: "chat", Nick: evilNick, Text: evilText})

	// Rendered event and chat log must not carry the injected ESC/OSC/BEL sequences.
	rendered := RenderEvent(room.Event{Type: "chat", Nick: evilNick, Text: evilText}, "ada")
	if strings.ContainsAny(rendered, "\x1b\x07\r\n") {
		t.Fatalf("RenderEvent leaked escape/control chars: %q", rendered)
	}
	v := m.View()
	if strings.Contains(v, "\x1b[2J") || strings.Contains(v, "\x1b]52;") || strings.ContainsRune(v, '\x07') {
		t.Fatalf("View leaked untrusted terminal escape sequences: %q", v)
	}
	if !strings.Contains(plain(v), "hi") || !strings.Contains(plain(v), "world") {
		t.Fatalf("sanitization lost legitimate chat content:\n%s", plain(v))
	}
}

// P1: idle TUI must not run continuous 16Hz spinner + equalizer ticks;
// spinner stops once height > 0, and equalizer ticks only while live in
// dashboard mode (re-arming automatically when playback starts).
func TestP1IdleStopsSpinnerAndEqTicksAndRearmsWhenLive(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 35})
	m = upd(t, m, resizeSettleMsg{})

	// Spinner tick must stop when height > 0.
	mm, sc := m.Update(spinner.TickMsg{})
	m = mm.(Model)
	if sc != nil {
		t.Fatal("spinner.TickMsg rescheduled when m.height > 0")
	}

	// Equalizer tick must stop while idle.
	mm, ec := m.Update(eqTickMsg{})
	m = mm.(Model)
	if ec != nil {
		t.Fatal("eqTickMsg rescheduled while idle")
	}
	if m.eqArmed {
		t.Fatal("eqArmed remained true after idle eqTickMsg")
	}

	// Entering live playback in dashboard mode must re-arm eqTickMsg.
	pos := 15.0
	mm, liveCmd := m.Update(sync.UiState{Pos: &pos, Paused: false})
	m = mm.(Model)
	if liveCmd == nil || !m.eqArmed {
		t.Fatal("entering live dashboard playback did not arm eqTickMsg")
	}

	// While live, eqTickMsg continues ticking.
	mm, contCmd := m.Update(eqTickMsg{})
	m = mm.(Model)
	if contCmd == nil {
		t.Fatal("eqTickMsg did not continue while live in dashboard")
	}

	// Switching to zen mode must stop eqTickMsg on next tick.
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlZ})
	mm, zenCmd := m.Update(eqTickMsg{})
	m = mm.(Model)
	if zenCmd != nil || m.eqArmed {
		t.Fatal("eqTickMsg kept ticking in zen mode")
	}
}

// P1: barClick (stacked) and dashBarClick (dashboard) must align with the
// ACTUAL rendered bar cells (█ / ░) in View(), not off-by-one or ignoring
// the elapsed/total labels.
func TestP1BarClickMatchesRenderedBarCells(t *testing.T) {
	cases := []struct {
		name string
		w, h int
		rowY int
	}{
		{"stacked", 80, 24, 3},
		{"dashboard", 120, 40, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pl := &recPlayer{}
			e := &sync.Engine{
				Master: true, ID: "ada-1", Player: pl, Clock: sync.RealClock{},
				Post: func(room.Event) error { return nil },
			}
			m := New("ada", nil, nil, true, e)
			m = upd(t, m, tea.WindowSizeMsg{Width: tc.w, Height: tc.h})
			m = upd(t, m, resizeSettleMsg{})
			pos := 10.0
			m.now = "movie.mkv"
			m.duration = 100
			m = upd(t, m, sync.UiState{Pos: &pos, File: "movie.mkv", Dur: 100})

			rows := strings.Split(plain(m.View()), "\n")
			barRow := rows[tc.rowY]
			firstCell := -1
			lastCell := -1
			col := 0
			for _, r := range barRow {
				w := lipgloss.Width(string(r))
				if r == '█' || r == '░' {
					if firstCell < 0 {
						firstCell = col
					}
					lastCell = col
				}
				col += w
			}
			if firstCell < 0 {
				t.Fatalf("could not find progress bar cells on row %d: %q", tc.rowY, barRow)
			}
			// Clicking the very first bar cell must seek to 0s.
			m.barClick(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: firstCell, Y: tc.rowY})
			waitTells(t, e)
			if len(pl.seeks) != 1 || pl.seeks[0] > 0.5 {
				t.Fatalf("click on first bar cell (x=%d) seeked to %v, want ~0", firstCell, pl.seeks)
			}
			// Clicking just left of the first bar cell (the space after elapsed) must NOT seek.
			m.barClick(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: firstCell - 1, Y: tc.rowY})
			waitTells(t, e)
			if len(pl.seeks) != 1 {
				t.Fatalf("click left of bar (x=%d) spuriously seeked: %v", firstCell-1, pl.seeks)
			}
			// Clicking the midpoint of the rendered bar must seek to ~50s.
			mid := (firstCell + lastCell + 1) / 2
			m.barClick(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: mid, Y: tc.rowY})
			waitTells(t, e)
			if len(pl.seeks) != 2 || pl.seeks[1] < 48 || pl.seeks[1] > 52 {
				t.Fatalf("click on bar midpoint (x=%d) seeked to %v, want ~50", mid, pl.seeks)
			}
		})
	}
}

// P1: /invite must be in Tab completion verbs, // escape must enforce
// ChatMaxLen, inviteHost must handle portless IPv6, and helpRows must
// align multi-byte arrow rows by display width rather than byte offset.
func TestP1SecondaryUIFixes(t *testing.T) {
	// (1) /invite in Tab completion.
	m := New("ada", nil, nil, false, nil)
	items, _, _, _ := m.candidatesFor("/inv")
	if len(items) != 1 || items[0].text != "/invite" {
		t.Fatalf("candidatesFor(/inv) = %+v, want [/invite]", items)
	}

	// (2) // chat escape enforces ChatMaxLen.
	m.input.SetValue("//" + strings.Repeat("x", cmd.ChatMaxLen+5))
	m2, c := m.submit()
	if c != nil {
		t.Fatal("// chat exceeding ChatMaxLen must not post")
	}
	if !strings.Contains(m2.lastErr, "chat too long") {
		t.Fatalf("expected chat-too-long error, got %q", m2.lastErr)
	}

	// (3) inviteHost handles portless IPv6 ([::1], ::1) so inviteLabel works.
	for _, addr := range []string{"http://[::1]", "[::1]", "::1", "http://[::1]:8090"} {
		if got := inviteHost(addr); got != "::1" {
			t.Fatalf("inviteHost(%q) = %q, want ::1", addr, got)
		}
		if got := inviteLabel(addr); got != "(local lan)" {
			t.Fatalf("inviteLabel(%q) = %q, want (local lan)", addr, got)
		}
	}

	// (4) helpRows aligns continuation lines of multi-byte arrow rows to the
	// description's display column, not its UTF-8 byte offset.
	folded := m.helpRows(36)
	checkedWrap := false
	for i, row := range folded {
		p := plain(row)
		if strings.HasPrefix(p, "alt+←/→") && i+1 < len(folded) {
			next := plain(folded[i+1])
			descStart := lipgloss.Width(p[:strings.Index(p, "seek")])
			nextLead := len(next) - len(strings.TrimLeft(next, " "))
			if nextLead != descStart {
				t.Fatalf("wrapped arrow row misaligned: desc starts at col %d, continuation indented %d:\n%q\n%q",
					descStart, nextLead, p, next)
			}
			checkedWrap = true
		}
	}
	if !checkedWrap {
		t.Fatalf("did not find wrapped alt+←/→ row in helpRows(36): %v", folded)
	}
}

// P1: headless bare `queue` lists the current queue instead of posting an
// empty enqueue, serializes writes safely onto a plain bytes.Buffer, and
// joins its room-event goroutine cleanly before Run() returns even when
// roomCh is never closed.
func TestP1HeadlessBareQueueListsAndJoinsSafely(t *testing.T) {
	posted := make(chan room.Event, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev room.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err == nil {
			posted <- ev
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	api := room.New(srv.URL, "ada-1")
	e := &sync.Engine{
		Player: stubPlayer{},
		Post:   func(ev room.Event) error { return api.Post(ev) },
		Clock:  sync.RealClock{},
	}
	// Plain bytes.Buffer (NOT syncBuffer): Run must synchronize writes internally
	// and join the room goroutine before returning so subsequent out.String() is race-free.
	var out bytes.Buffer
	ch := make(chan room.Event, 4) // deliberately never closed
	ch <- room.Event{Type: "hello", Queue: []string{"a.mkv", "b.mkv"}}

	// Pause briefly via a chat post so the room goroutine processes hello before `queue`.
	in := strings.NewReader("chat hi\nqueue\nqueue c.mkv\nquit\n")
	if err := Run("ada", api, nil, e, ch, in, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "> queue: [a.mkv, b.mkv]") {
		t.Fatalf("bare queue did not list stored queue:\n%s", got)
	}
	// Only chat + non-empty enqueue("c.mkv") should have been posted; NEVER empty enqueue.
	close(posted)
	enqueues := 0
	for ev := range posted {
		if ev.Type == "enqueue" {
			enqueues++
			if ev.Name == "" {
				t.Fatalf("bare queue posted empty enqueue: %+v", ev)
			}
		}
	}
	if enqueues != 1 {
		t.Fatalf("expected 1 non-empty enqueue post, got %d", enqueues)
	}
}
