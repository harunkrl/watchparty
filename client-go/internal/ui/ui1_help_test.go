package ui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

// UI-1 "controls match the screen": the F1 keys pane opens at its top,
// owns navigation while it is visible, keeps its own scroll state across
// idle ticks and resizes, and never lets a covered picker or the input
// confirm anything. Everything here is observed the way a user sees it:
// the rendered frame, the input draft, the picker cursor, the chat
// viewport's offset — never a widget's private state.

// ui1Sizes are the review's failing sizes: the stacked frame and the dashboard.
var ui1Sizes = [][2]int{{80, 24}, {100, 20}}

// sized resizes the way a terminal does: the first size applies, the
// settle tick re-syncs the layout.
func sized(t *testing.T, m Model, w, h int) Model {
	t.Helper()
	m = upd(t, m, tea.WindowSizeMsg{Width: w, Height: h})
	return upd(t, m, resizeSettleMsg{})
}

// updCmd is upd for keys that may return a command (a dispatched play).
func updCmd(t *testing.T, m Model, msg tea.Msg) (Model, tea.Cmd) {
	t.Helper()
	mm, c := m.Update(msg)
	mod, ok := mm.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want Model", mm)
	}
	return mod, c
}

func runes(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

// mentions returns the first log line that contains one of the words ("" when none).
func mentions(log []entry, words ...string) string {
	for _, e := range log {
		for _, w := range words {
			if strings.Contains(e.text, w) {
				return e.text
			}
		}
	}
	return ""
}

// mainPane is what the content pane shows — chat, picker or the keys
// sheet — without borders, in either layout: the stacked frame's content
// rows, or the dashboard CHAT box's rows.
func mainPane(m Model) string {
	rows := strings.Split(plain(m.View()), "\n")
	var out []string
	if !m.zen && m.dashOn() {
		start := -1
		for i, r := range rows {
			if strings.Contains(r, "╭─ CHAT") || strings.Contains(r, "╭─ KEYS") {
				start = i
				break
			}
		}
		if start < 0 {
			return ""
		}
		for _, r := range rows[start+1:] {
			j := strings.LastIndex(r, "│ ")
			if j < 0 {
				break
			}
			cell := r[j+len("│ "):]
			k := strings.LastIndex(cell, " │")
			if k < 0 {
				break // the box's bottom border
			}
			out = append(out, strings.TrimRight(cell[:k], " "))
		}
		return strings.Join(out, "\n")
	}
	first := 2 // zen: top border + one header row
	if !m.zen {
		first = 3 // top border + two header rows
	}
	if _, _, showBar, _, _ := m.layout(); showBar {
		first++
	}
	for _, r := range rows[first:] {
		if !strings.HasPrefix(r, "│ ") {
			break
		}
		cell := strings.TrimSuffix(strings.TrimPrefix(r, "│ "), " │")
		if strings.Contains(cell, "─ system") || strings.HasPrefix(cell, "queue ") || strings.Contains(cell, " › ") ||
			strings.HasPrefix(cell, "last watched:") || strings.HasPrefix(cell, "invite:") {
			break
		}
		out = append(out, strings.TrimRight(cell, " "))
	}
	return strings.Join(out, "\n")
}

func paneRows(m Model) []string { return strings.Split(mainPane(m), "\n") }

// sheetOnScreen: the pane shows at least one row of the keys sheet.
func sheetOnScreen(m Model) bool {
	pane := mainPane(m)
	for _, frag := range []string{"KEYS", "playback", "play/pause", "subtitles (local", "audio (local", "interface", "ctrl+p", "commands:", "picker:", "conhost"} {
		if strings.Contains(pane, frag) {
			return true
		}
	}
	return false
}

// The sheet opens at its TOP: the heading with the scroll/close hint is
// the pane's first row and the playback section is on the first frame —
// in both layouts, at every size the review probed.
func TestHelpOpensAtTopWithHint(t *testing.T) {
	for _, wh := range [][2]int{{60, 20}, {80, 24}, {100, 20}, {120, 35}, {160, 50}} {
		m := sized(t, New("ada", nil, nil, false, nil), wh[0], wh[1])
		m = upd(t, m, key(tea.KeyF1))
		if !m.helpOpen {
			t.Fatalf("%dx%d: F1 did not open the keys pane", wh[0], wh[1])
		}
		rows := paneRows(m)
		if len(rows) == 0 || !strings.Contains(rows[0], "KEYS") {
			t.Errorf("%dx%d: the KEYS heading is not the pane's first row: %q", wh[0], wh[1], rows)
			continue
		}
		for _, want := range []string{"pgup", "F1/esc"} {
			if !strings.Contains(rows[0], want) {
				t.Errorf("%dx%d: the first row lacks the scroll/close hint %q: %q", wh[0], wh[1], want, rows[0])
			}
		}
		if !strings.Contains(mainPane(m), "play/pause") {
			t.Errorf("%dx%d: the playback section is not on the first frame:\n%s", wh[0], wh[1], mainPane(m))
		}
	}
}

// The sheet keeps its OWN scroll state: Down/End/Home/PgDn and the wheel
// move it, idle ticks (equalizer, state sample, a chat line) do not, and
// the chat's offset behind it is never touched. Escape restores the chat
// exactly as it was.
func TestHelpScrollIsOwnAndStable(t *testing.T) {
	for _, wh := range ui1Sizes {
		m := sized(t, New("ada", nil, nil, false, nil), wh[0], wh[1])
		for i := 0; i < 30; i++ {
			m = hear(m, "bo", fmt.Sprintf("line-%02d", i))
		}
		m = upd(t, m, tea.KeyMsg{Type: tea.KeyPgUp}) // the chat is read further up, off the bottom
		chatOff, chatPane := m.vp.YOffset, mainPane(m)
		m = upd(t, m, key(tea.KeyF1))
		if m.vp.YOffset != chatOff {
			t.Errorf("%dx%d: opening the keys pane moved the chat offset %d -> %d", wh[0], wh[1], chatOff, m.vp.YOffset)
		}
		scroll := func(msg tea.Msg, wantHeading bool, what string) {
			t.Helper()
			m = upd(t, m, msg)
			if got := strings.Contains(mainPane(m), "KEYS"); got != wantHeading {
				t.Errorf("%dx%d: after %s the heading is visible=%v, want %v:\n%s", wh[0], wh[1], what, got, wantHeading, mainPane(m))
			}
			if m.vp.YOffset != chatOff {
				t.Errorf("%dx%d: %s moved the chat offset to %d", wh[0], wh[1], what, m.vp.YOffset)
			}
		}
		scroll(key(tea.KeyDown), false, "down")
		scroll(key(tea.KeyUp), true, "up")
		scroll(key(tea.KeyDown), false, "down")
		for i := 0; i < 3; i++ {
			scroll(key(tea.KeyDown), false, "down")
		}
		scrolled := mainPane(m)
		pos := 10.0
		for _, tick := range []tea.Msg{eqTickMsg{}, sync.UiState{Pos: &pos, Paused: false, Drift: 0},
			room.Event{Type: "chat", Nick: "bo", Text: "tick"}} {
			m = upd(t, m, tick)
			if mainPane(m) != scrolled {
				t.Errorf("%dx%d: %T moved the keys pane:\n%s\n--- became ---\n%s", wh[0], wh[1], tick, scrolled, mainPane(m))
			}
		}
		scroll(tea.KeyMsg{Type: tea.KeyEnd}, false, "end")
		if !strings.Contains(mainPane(m), "conhost") {
			t.Errorf("%dx%d: end must reach the bottom of the sheet:\n%s", wh[0], wh[1], mainPane(m))
		}
		scroll(tea.KeyMsg{Type: tea.KeyHome}, true, "home")
		scroll(tea.MouseMsg(tea.MouseEvent{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress}), false, "wheel down")
		scroll(tea.MouseMsg(tea.MouseEvent{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress}), true, "wheel up") // back up to the top
		scroll(tea.KeyMsg{Type: tea.KeyPgUp}, true, "pgup")                                                                  // already at the top
		scroll(tea.KeyMsg{Type: tea.KeyPgDown}, false, "pgdown")

		m = upd(t, m, key(tea.KeyEsc))
		if m.helpOpen || strings.Contains(mainPane(m), "KEYS") {
			t.Fatalf("%dx%d: escape did not close the keys pane:\n%s", wh[0], wh[1], mainPane(m))
		}
		if m.vp.YOffset != chatOff || mainPane(m) != chatPane {
			t.Errorf("%dx%d: closing the keys pane must restore the chat pane and its offset %d (now %d)", wh[0], wh[1], chatOff, m.vp.YOffset)
		}
	}
}

// scrollUntil presses Down until every fragment is on the pane (a pane
// shorter than the sheet must be walked to the row in question).
func scrollUntil(t *testing.T, m Model, want ...string) Model {
	t.Helper()
	for i := 0; i < 40; i++ {
		pane := mainPane(m)
		ok := true
		for _, w := range want {
			ok = ok && strings.Contains(pane, w)
		}
		if ok {
			return m
		}
		m = upd(t, m, key(tea.KeyDown))
	}
	t.Fatalf("the rows %q never came into the pane together:\n%s", want, mainPane(m))
	return m
}

// The sheet is folded to the pane's width in display columns, never cut:
// the long rows keep their last words, on the pane or on the next row.
func TestHelpWrapsToThePane(t *testing.T) {
	for _, wh := range ui1Sizes {
		m := sized(t, New("ada", nil, nil, false, nil), wh[0], wh[1])
		m = upd(t, m, key(tea.KeyF1))
		m = scrollUntil(t, m, "j / J", "one j turns them off")
		m = scrollUntil(t, m, "commands:", "/quit", "/help")
		m = upd(t, m, tea.KeyMsg{Type: tea.KeyEnd})
		bottom := mainPane(m)
		for _, tail := range []string{"cancel", "work"} {
			if !strings.Contains(bottom, tail) {
				t.Errorf("%dx%d: the sheet's bottom lost %q:\n%s", wh[0], wh[1], tail, bottom)
			}
		}
	}
}

// A resize keeps the sheet where it was (clamped when the pane shrinks or
// grows past it) and the frame keeps fitting.
func TestHelpSurvivesResize(t *testing.T) {
	m := sized(t, New("ada", nil, nil, false, nil), 120, 35)
	m = upd(t, m, key(tea.KeyF1))
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyEnd})
	if strings.Contains(mainPane(m), "KEYS") {
		t.Fatalf("precondition: the sheet fits without scrolling at 120x35:\n%s", mainPane(m))
	}
	m = sized(t, m, 120, 36)
	if strings.Contains(mainPane(m), "KEYS") || !strings.Contains(mainPane(m), "conhost") {
		t.Errorf("a one-row resize must keep the sheet at its bottom:\n%s", mainPane(m))
	}
	for _, wh := range [][2]int{{120, 60}, {120, 12}, {80, 24}, {100, 20}, {60, 20}, {160, 50}} {
		m = sized(t, m, wh[0], wh[1])
		v := plain(m.View())
		rows := strings.Split(v, "\n")
		if len(rows) > wh[1] {
			t.Errorf("%dx%d: the frame has %d rows", wh[0], wh[1], len(rows))
		}
		for i, r := range rows {
			if w := len([]rune(r)); w > wh[0] {
				t.Errorf("%dx%d: row %d is %d cols: %q", wh[0], wh[1], i, w, r)
				break
			}
		}
		if !m.helpOpen || !sheetOnScreen(m) {
			t.Errorf("%dx%d: the keys sheet vanished after the resize (open=%v):\n%s", wh[0], wh[1], m.helpOpen, mainPane(m))
		}
	}
}

// P0: nothing behind the sheet may be confirmed. Over a hidden picker the
// arrows, j/k, enter, q and tab leave the cursor, the log and the room
// untouched; escape reveals the picker exactly as it was, and only then
// does enter play the selection.
func TestHelpBlocksHiddenPicker(t *testing.T) {
	for _, wh := range ui1Sizes {
		m := sized(t, New("ada", nil, nil, false, nil), wh[0], wh[1])
		m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
		m = upd(t, m, filesMsg{files: []string{"Alpha.mkv", "Beta.mkv"}})
		m = upd(t, m, key(tea.KeyF1)) // the sheet covers the picker
		if !m.helpOpen || m.mode != modePick {
			t.Fatalf("%dx%d: precondition: the sheet over the picker", wh[0], wh[1])
		}
		if strings.Contains(mainPane(m), "Beta.mkv") {
			t.Errorf("%dx%d: the picker is visible under the sheet", wh[0], wh[1])
		}
		keys := []tea.KeyMsg{{Type: tea.KeyDown}, {Type: tea.KeyUp}, {Type: tea.KeyTab}, {Type: tea.KeyRunes, Runes: []rune{'j'}},
			{Type: tea.KeyRunes, Runes: []rune{'k'}}, {Type: tea.KeyRunes, Runes: []rune{'q'}}, {Type: tea.KeyEnter}}
		for _, k := range keys {
			m2, c := updCmd(t, m, k)
			if hit := mentions(m2.log, "opening", "playing", "queuing", "queued"); m2.mode != modePick || m2.pickCursor != 0 || !m2.helpOpen || c != nil || hit != "" {
				t.Errorf("%dx%d: %q reached the hidden picker (mode=%v cursor=%d help=%v cmd=%v log=%q)",
					wh[0], wh[1], k.String(), m2.mode == modePick, m2.pickCursor, m2.helpOpen, c != nil, hit)
			}
			m = m2
		}
		m = upd(t, m, key(tea.KeyEsc))
		if m.helpOpen || m.mode != modePick || m.pickCursor != 0 {
			t.Fatalf("%dx%d: escape must reveal the picker as it was (help=%v mode=%v cursor=%d)", wh[0], wh[1], m.helpOpen, m.mode == modePick, m.pickCursor)
		}
		if pane := mainPane(m); !strings.Contains(pane, "Alpha.mkv") || !strings.Contains(pane, "Beta.mkv") {
			t.Errorf("%dx%d: the picker is not visible after escape:\n%s", wh[0], wh[1], pane)
		}
		m2, c := updCmd(t, m, key(tea.KeyEnter)) // visible again: enter starts opening the selection
		if m2.mode != modeInput || c == nil || mentions(m2.log, "> opening Alpha.mkv…") == "" {
			t.Errorf("%dx%d: enter on the visible picker did not open Alpha.mkv (mode=%v cmd=%v)", wh[0], wh[1], m2.mode == modeInput, c != nil)
		}
	}
}

// Ctrl+P with the sheet up reveals the picker before anything may be
// confirmed: over the chat it opens the picker, over a hidden picker it
// uncovers it without resetting the selection.
func TestHelpCtrlPRevealsPicker(t *testing.T) {
	m := sized(t, New("ada", nil, nil, false, nil), 100, 20)
	m = upd(t, m, key(tea.KeyF1))
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if m.helpOpen || m.mode != modePick || !strings.Contains(mainPane(m), "pick a film") {
		t.Fatalf("ctrl+p must open the picker IN FRONT of the sheet (help=%v mode=%v):\n%s", m.helpOpen, m.mode == modePick, mainPane(m))
	}
	m = upd(t, m, filesMsg{files: []string{"Alpha.mkv", "Beta.mkv"}})
	m = upd(t, m, key(tea.KeyDown))
	m = upd(t, m, key(tea.KeyF1))
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if m.helpOpen || m.mode != modePick || m.pickCursor != 1 || len(m.pickItems) != 2 {
		t.Errorf("ctrl+p must uncover the open picker without resetting it (help=%v mode=%v cursor=%d items=%d)",
			m.helpOpen, m.mode == modePick, m.pickCursor, len(m.pickItems))
	}
	if !strings.Contains(mainPane(m), "Beta.mkv") {
		t.Errorf("the uncovered picker is not visible:\n%s", mainPane(m))
	}
}

// A room event may open the picker UNDER the sheet (the master's first
// hello in an empty room): nothing is confirmed until it is visible.
func TestHelpAsyncPickerStaysBlocked(t *testing.T) {
	m := sized(t, New("ada", nil, nil, true, nil), 80, 24)
	m = upd(t, m, key(tea.KeyF1))
	m = upd(t, m, room.Event{Type: "hello"})
	if !m.helpOpen || m.mode != modePick {
		t.Fatalf("precondition: the hello opened the picker under the sheet (help=%v mode=%v)", m.helpOpen, m.mode == modePick)
	}
	m = upd(t, m, filesMsg{files: []string{"Alpha.mkv", "Beta.mkv"}})
	m2, c := updCmd(t, m, key(tea.KeyEnter))
	if m2.mode != modePick || c != nil || mentions(m2.log, "playing") != "" {
		t.Errorf("enter reached the picker that opened under the sheet (mode=%v cmd=%v)", m2.mode == modePick, c != nil)
	}
	m = upd(t, m, key(tea.KeyF1)) // F1 closes too
	if m.helpOpen || m.mode != modePick || !strings.Contains(mainPane(m), "Alpha.mkv") {
		t.Errorf("F1 must reveal the picker (help=%v mode=%v):\n%s", m.helpOpen, m.mode == modePick, mainPane(m))
	}
}

// Over the chat input the sheet pauses confirmation and completion ONLY:
// enter and tab wait, up/down scroll the sheet instead of browsing the
// history, while typing and the playback hotkeys keep working (F5), and
// everything resumes once the sheet is gone.
func TestHelpPausesEnterAndTabOnly(t *testing.T) {
	m, pl := f5Model(t)
	m = sized(t, m, 80, 24)
	m = upd(t, m, runes("first"))
	m = upd(t, m, key(tea.KeyEnter))
	m = upd(t, m, key(tea.KeyF1))
	m = upd(t, m, runes("/he"))
	m = upd(t, m, key(tea.KeyTab))
	if v := m.input.Value(); v != "/he" {
		t.Errorf("tab completed behind the keys pane: %q", v)
	}
	m2, c := updCmd(t, m, key(tea.KeyEnter))
	if v := m2.input.Value(); v != "/he" || c != nil {
		t.Errorf("enter submitted behind the keys pane: draft %q cmd=%v", v, c != nil)
	}
	m = upd(t, m, key(tea.KeyUp))
	if v := m.input.Value(); v != "/he" || m.histIdx != -1 {
		t.Errorf("up browsed the history behind the keys pane: draft %q histIdx %d", v, m.histIdx)
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{0}}) // ctrl+space: the room's play/pause
	waitTells(t, m.engine)
	if len(pl.pauses) != 1 || !m.helpOpen {
		t.Errorf("ctrl+space must keep toggling the room under the keys pane: pauses=%v help=%v", pl.pauses, m.helpOpen)
	}
	m = upd(t, m, key(tea.KeyEsc))
	m = upd(t, m, key(tea.KeyTab))
	if v := m.input.Value(); v != "/help " {
		t.Errorf("tab must complete again once the sheet is closed: %q", v)
	}
	m = upd(t, m, key(tea.KeyUp))
	if v := m.input.Value(); v != "first" {
		t.Errorf("up must recall the history again once the sheet is closed: %q", v)
	}
}

// UI state can change the pane's height with no resize (the last-watched
// card appears and takes rows from the pane): the sheet must follow the
// height the frame draws, so End and PgDn still reach its last visible row.
func TestHelpFollowsPaneHeightChanges(t *testing.T) {
	for _, wh := range ui1Sizes {
		m := sized(t, New("ada", nil, nil, false, nil), wh[0], wh[1])
		m = upd(t, m, key(tea.KeyF1))
		_, before, _, _, _ := m.layout()
		pos := 13.0
		m = upd(t, m, sync.UiState{Lobby: &sync.Lobby{Now: "Alpha.mkv", Pos: &pos}})
		_, after, _, _, _ := m.layout()
		if before == after {
			t.Fatalf("%dx%d: the fixture did not change the pane height", wh[0], wh[1])
		}
		m = upd(t, m, tea.KeyMsg{Type: tea.KeyEnd})
		rows := paneRows(m)
		if last := rows[len(rows)-1]; !strings.Contains(last, "F1 still work") {
			t.Errorf("%dx%d: End does not reach the sheet's last row after the pane shrank %d -> %d; last visible row %q", wh[0], wh[1], before, after, last)
		}
		m = upd(t, m, tea.KeyMsg{Type: tea.KeyHome})
		for i := 0; i < 12 && !strings.Contains(mainPane(m), "F1 still work"); i++ {
			m = upd(t, m, tea.KeyMsg{Type: tea.KeyPgDown})
		}
		if last := paneRows(m); !strings.Contains(last[len(last)-1], "F1 still work") {
			t.Errorf("%dx%d: PgDn cannot reach the sheet's last row after the pane shrank %d -> %d:\n%s", wh[0], wh[1], before, after, mainPane(m))
		}
		// a taller pane again (the card goes): the offset must stay inside it
		m = upd(t, m, sync.UiState{Lobby: nil})
		if _, taller, _, _, _ := m.layout(); taller > after && !sheetOnScreen(m) {
			t.Errorf("%dx%d: the sheet left the pane when it grew back", wh[0], wh[1])
		}
	}
}

// Closing with F1 (not only escape) hands back what the sheet covered:
// the draft and the picker's cursor and list.
func TestHelpFCloseRestoresDraftAndCursor(t *testing.T) {
	m := sized(t, New("ada", nil, nil, false, nil), 80, 24)
	m = upd(t, m, runes("hel"))
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
	m = upd(t, m, filesMsg{files: []string{"Alpha.mkv", "Beta.mkv"}})
	m = upd(t, m, key(tea.KeyDown))
	m = upd(t, m, key(tea.KeyF1))
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyPgDown})
	m = upd(t, m, key(tea.KeyF1))
	if m.helpOpen || m.mode != modePick || m.pickCursor != 1 || len(m.pickItems) != 2 || m.input.Value() != "hel" {
		t.Errorf("F1 must close the sheet and hand the picker back (help=%v mode=%v cursor=%d items=%d draft=%q)",
			m.helpOpen, m.mode == modePick, m.pickCursor, len(m.pickItems), m.input.Value())
	}
}

// The pointer follows the same ownership: the wheel scrolls the sheet,
// never the chat behind it; a click cannot seek through a covered picker,
// while the band's bar in front of the sheet over the chat still seeks.
func TestHelpMouseOwnership(t *testing.T) {
	m, pl := f5Model(t)
	m = sized(t, m, 100, 20)
	pos := 10.0
	m = upd(t, m, sync.UiState{Pos: &pos, Paused: false, Drift: 0})
	m.now = "f"
	m = upd(t, m, durationMsg{name: "f", dur: 100})
	click := func(mm Model, y int) {
		mm.Update(tea.MouseMsg(tea.MouseEvent{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: 50, Y: y}))
		waitTells(t, mm.engine)
	}
	barRow := -1
	for y := 0; y < m.height && barRow < 0; y++ {
		click(m, y)
		if len(pl.seeks) > 0 {
			barRow = y
		}
	}
	if barRow < 0 {
		t.Skip("no clickable bar row in the dashboard at this size")
	}
	n := len(pl.seeks)
	for i := 0; i < 40; i++ {
		m = hear(m, "bo", fmt.Sprintf("line-%02d", i))
	}
	m = upd(t, m, key(tea.KeyF1))
	m = upd(t, m, key(tea.KeyDown))
	chatOff := m.vp.YOffset
	m = upd(t, m, tea.MouseMsg(tea.MouseEvent{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress}))
	if strings.Contains(mainPane(m), "KEYS") || m.vp.YOffset != chatOff {
		t.Errorf("the wheel must scroll the sheet, not the chat (chat offset %d -> %d)", chatOff, m.vp.YOffset)
	}
	click(m, barRow)
	if len(pl.seeks) != n+1 {
		t.Errorf("the visible bar in front of the sheet must still seek: seeks=%v", pl.seeks)
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlP}) // the picker comes to the front...
	m = upd(t, m, key(tea.KeyF1))                 // ...and the sheet covers it
	click(m, barRow)
	if len(pl.seeks) != n+1 {
		t.Errorf("a click sought through the sheet into the covered picker: seeks=%v", pl.seeks)
	}
}
