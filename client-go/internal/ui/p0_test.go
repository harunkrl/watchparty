package ui

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

// P0: padCut must truncate styled strings ANSI-safely so escape sequences
// are never sliced mid-CSI and reverse/color styles never bleed across
// panel borders.
func TestP0PadCutPreservesANSISequencesAndResets(t *testing.T) {
	styled := pickCur.Render(" ▸ a-very-long-filename-that-exceeds-panel-width.mkv ") +
		dim.Render("  description text")
	got := padCut(styled, 18)
	if w := lipgloss.Width(got); w != 18 {
		t.Fatalf("padCut display width = %d, want 18 (%q)", w, got)
	}
	// Strip valid SGR sequences: no stray ESC or partial CSI fragment may remain.
	stripped := ansiSeq.ReplaceAllString(got, "")
	if strings.Contains(stripped, "\x1b") {
		t.Fatalf("padCut left broken ANSI escape sequence: %q", got)
	}
	// Styled truncation must close its SGR sequence so reverse video does not bleed.
	trimmed := strings.TrimRight(got, " ")
	if strings.Contains(trimmed, "\x1b[") && !strings.HasSuffix(trimmed, "\x1b[0m") && !strings.HasSuffix(trimmed, "\x1b[m") {
		t.Fatalf("padCut left unclosed ANSI style: %q", got)
	}
}

// P0: UiState.Dur populates m.duration and m.durCache so resuming a lobby
// after >10s (when fetchDuration has already timed out) still paints the
// progress bar and click-to-seek.
func TestP0UiStateDurPopulatesDurationAfterLobbyResume(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	m = upd(t, m, room.Event{Type: "hello", Now: "movie.mkv", Roster: []string{"ada"}})
	if m.duration != 0 {
		t.Fatalf("expected initial duration 0, got %v", m.duration)
	}
	pos := 42.0
	m = upd(t, m, sync.UiState{Pos: &pos, Dur: 540, File: "movie.mkv"})
	if m.duration != 540 {
		t.Fatalf("UiState.Dur did not update m.duration: got %v, want 540", m.duration)
	}
	if m.durCache["movie.mkv"] != 540 {
		t.Fatalf("UiState.Dur did not cache duration: %v", m.durCache)
	}
	if bar := m.progressBar(60); !strings.Contains(bar, "█") {
		t.Fatalf("progress bar did not render after UiState.Dur: %q", bar)
	}
}

// R7: a UiState carrying another file's duration (cross-file race during a
// switch) must pair durCache strictly with st.File and must not poison
// durCache[m.now] or overwrite m.duration.
func TestP0UiStateCrossFileDurDoesNotPoisonCache(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	m = upd(t, m, loadedMsg{name: "b.mp4"})
	pos := 10.0
	m = upd(t, m, sync.UiState{Pos: &pos, File: "a.mp4", Dur: 100})
	if m.duration != 0 {
		t.Fatalf("cross-file UiState overwrote m.duration: got %v, want 0", m.duration)
	}
	if _, poisoned := m.durCache["b.mp4"]; poisoned {
		t.Fatalf("cross-file UiState poisoned durCache[b.mp4]: %v", m.durCache)
	}
	if m.durCache["a.mp4"] != 100 {
		t.Fatalf("durCache[a.mp4] = %v, want 100", m.durCache["a.mp4"])
	}
	// An unpaired UiState{File: "", Dur: >0} must also never overwrite m.duration
	// or poison durCache[m.now].
	m = upd(t, m, sync.UiState{Pos: &pos, File: "", Dur: 250})
	if m.duration != 0 {
		t.Fatalf("unpaired UiState overwrote m.duration: got %v, want 0", m.duration)
	}
	if _, poisoned := m.durCache["b.mp4"]; poisoned {
		t.Fatalf("unpaired UiState poisoned durCache[b.mp4]: %v", m.durCache)
	}
}

// P0: a stale durationMsg for another film must not poison durCache for
// that film when the room has already moved on.
func TestP0StaleDurationMsgDoesNotPoisonDurCache(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	m = upd(t, m, loadedMsg{name: "b.mkv"})
	m = upd(t, m, durationMsg{name: "a.mkv", dur: 999})
	if m.duration != 0 {
		t.Fatalf("stale durationMsg overwrote active duration: %v", m.duration)
	}
	if _, ok := m.durCache["a.mkv"]; ok {
		t.Fatalf("stale durationMsg poisoned durCache: %v", m.durCache)
	}
}

// P0: zen mode must subtract lobbyCardH once (not twice in layoutCore + layout).
func TestP0ZenLobbyNoDoubleSubtraction(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = upd(t, m, resizeSettleMsg{})
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlZ})
	pos := 10.0
	m = upd(t, m, room.Event{Type: "hello", Now: "vid.mp4", Invite: "http://10.0.0.5:8090", Roster: []string{"ada"}})
	m = upd(t, m, sync.UiState{Lobby: &sync.Lobby{Now: "vid.mp4", Pos: &pos}})

	// inner = 24 - 2 = 22; header(1) + input(1) + lobby(2) = 4 -> vh must be 18.
	_, vh, _, _, _ := m.layout()
	if vh != 18 {
		t.Fatalf("zen lobby vh = %d, want 18 (lobbyCardH double-subtracted?)", vh)
	}
	if n := len(strings.Split(m.View(), "\n")); n != 24 {
		t.Fatalf("zen lobby rendered %d lines, want 24", n)
	}
}

// P0: stacked layout must subtract menuBudget() (capped so chat keeps >=4
// rows), not uncapped menuRows().
func TestP0StackedLayoutUsesMenuBudget(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	m = upd(t, m, resizeSettleMsg{})
	m.input.SetValue("/")
	m = m.openMenu() // 10 verbs; layoutCore vh=11 -> menuBudget=7 -> vh=4

	_, vh, _, _, _ := m.layout()
	if vh != 4 {
		t.Fatalf("stacked menu vh = %d, want 4 (subtracted uncapped menuRows?)", vh)
	}
	if n := len(strings.Split(m.View(), "\n")); n > 20 {
		t.Fatalf("stacked menu overflowed terminal height: %d > 20", n)
	}
}

// P0: when UiState shows the lobby card without a WindowSizeMsg, syncLayout
// must update m.vp.Height and keep follow-bottom pinned so the newest chat
// message stays visible.
func TestP0SyncLayoutRunsOnUiStateLobbyToggle(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 26})
	m = upd(t, m, resizeSettleMsg{})
	for i := 1; i <= 25; i++ {
		m = upd(t, m, room.Event{Type: "chat", Nick: "bo", Text: fmt.Sprintf("msg-%02d", i)})
	}
	pos := 12.0
	m = upd(t, m, room.Event{Type: "hello", Now: "vid.mp4", Invite: "http://10.0.0.5:8090", Roster: []string{"ada"}})
	m = upd(t, m, sync.UiState{Lobby: &sync.Lobby{Now: "vid.mp4", Pos: &pos}})

	_, wantVH, _, _, _ := m.layout()
	if m.vp.Height != wantVH {
		t.Fatalf("m.vp.Height = %d, want %d after UiState lobby appeared", m.vp.Height, wantVH)
	}
	if !strings.Contains(m.View(), "msg-25") {
		t.Fatalf("newest chat line was pushed below viewport when lobby card appeared:\n%s", m.View())
	}
}

type playStubPlayer struct {
	stubPlayer
	loaded []string
	err    error
}

func (p *playStubPlayer) StartLoad(name string) (string, error) {
	if p.err != nil {
		return "", p.err
	}
	p.loaded = append(p.loaded, name)
	return "http://127.0.0.1:1/v/" + name, nil
}

// P0: playFile routes through engine.Play (which rides postQueue/Drain and
// runs resetForFileLocked) and does not post load if StartLoad fails.
func TestP0PlayFileRoutesThroughEnginePlay(t *testing.T) {
	posted := make(chan room.Event, 4)
	pl := &playStubPlayer{}
	e := &sync.Engine{
		Master: true, ID: "ada-1", Player: pl, Clock: sync.RealClock{},
		Post: func(ev room.Event) error { posted <- ev; return nil },
	}
	msg := playFile(nil, nil, e, "b.mkv")()
	lm, ok := msg.(loadedMsg)
	if !ok || lm.name != "b.mkv" {
		t.Fatalf("playFile returned %T (%+v), want loadedMsg{b.mkv}", msg, msg)
	}
	if !e.Drain(2 * time.Second) {
		t.Fatal("engine.Drain timed out")
	}
	select {
	case ev := <-posted:
		if ev.Type != "load" || ev.Name != "b.mkv" {
			t.Fatalf("posted %+v, want load b.mkv", ev)
		}
	default:
		t.Fatal("engine.Play did not post load event")
	}

	// Failed StartLoad must return errMsg and post nothing.
	plFail := &playStubPlayer{err: errors.New("ipc dead")}
	eFail := &sync.Engine{
		Master: true, ID: "ada-2", Player: plFail, Clock: sync.RealClock{},
		Post: func(ev room.Event) error { posted <- ev; return nil },
	}
	msg2 := playFile(nil, nil, eFail, "c.mkv")()
	if _, ok := msg2.(errMsg); !ok {
		t.Fatalf("failed StartLoad returned %T, want errMsg", msg2)
	}
	select {
	case ev := <-posted:
		t.Fatalf("failed StartLoad still posted %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

// P0: headless `play` command routes through engine.Play for parity.
func TestP0HeadlessPlayRoutesThroughEnginePlay(t *testing.T) {
	posted := make(chan room.Event, 4)
	pl := &playStubPlayer{}
	e := &sync.Engine{
		Master: true, ID: "ada-1", Player: pl, Clock: sync.RealClock{},
		Post: func(ev room.Event) error { posted <- ev; return nil },
	}
	var out bytes.Buffer
	api := room.New("http://127.0.0.1:1", "ada-1")
	if err := Run("ada", api, nil, e, make(chan room.Event), strings.NewReader("play b.mkv\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !e.Drain(2 * time.Second) {
		t.Fatal("engine.Drain timed out")
	}
	select {
	case ev := <-posted:
		if ev.Type != "load" || ev.Name != "b.mkv" {
			t.Fatalf("headless play posted %+v, want load b.mkv", ev)
		}
	default:
		t.Fatal("headless play did not post load via engine.Play")
	}
}
