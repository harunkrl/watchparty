package ui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

func runSlash(t *testing.T, m Model, line string) Model {
	t.Helper()
	m.input.SetValue(line)
	return upd(t, m, tea.KeyMsg{Type: tea.KeyEnter})
}

// Default: all 6 panes start visible on New().
func TestPanelsDefaultAllVisible(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	if m.nowOff || m.watchOff || m.queueOff || m.sysOff || m.eqOff || m.chatOff {
		t.Fatalf("expected all panes visible by default, got now=%v watch=%v queue=%v sys=%v eq=%v chat=%v",
			m.nowOff, m.watchOff, m.queueOff, m.sysOff, m.eqOff, m.chatOff)
	}
}

// /panel <name>, /panel show|hide|on|off <name>, aliases, /panel reset,
// /pane, /panels, /view, and visible refusal on unknown pane names.
func TestPanelSlashCommandToggleShowHideResetAndRefusal(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 35})
	m = upd(t, m, resizeSettleMsg{})

	// Direct toggle + aliases
	m = runSlash(t, m, "/panel playing")
	if !m.nowOff {
		t.Fatal("/panel playing did not hide now")
	}
	m = runSlash(t, m, "/pane roster")
	if !m.watchOff {
		t.Fatal("/pane roster did not hide watchers")
	}
	m = runSlash(t, m, "/panels q")
	if !m.queueOff {
		t.Fatal("/panels q did not hide queue")
	}
	m = runSlash(t, m, "/view sys")
	if !m.sysOff {
		t.Fatal("/view sys did not hide system")
	}
	m = runSlash(t, m, "/panel vibe")
	if !m.eqOff {
		t.Fatal("/panel vibe did not hide eq")
	}
	m = runSlash(t, m, "/panel chat")
	if !m.chatOff {
		t.Fatal("/panel chat did not hide chat")
	}

	// Explicit show / on / hide / off
	m = runSlash(t, m, "/panel show now")
	if m.nowOff {
		t.Fatal("/panel show now did not restore now")
	}
	m = runSlash(t, m, "/panel on chat")
	if m.chatOff {
		t.Fatal("/panel on chat did not restore chat")
	}
	m = runSlash(t, m, "/panel hide eq")
	if !m.eqOff {
		t.Fatal("/panel hide eq did not hide eq")
	}
	m = runSlash(t, m, "/panel off now")
	if !m.nowOff {
		t.Fatal("/panel off now did not hide now")
	}

	// Reset restores all 6 panes
	m = runSlash(t, m, "/panel reset")
	if m.nowOff || m.watchOff || m.queueOff || m.sysOff || m.eqOff || m.chatOff {
		t.Fatal("/panel reset did not restore all panes")
	}

	// /panel hide all + /panel show all
	m = runSlash(t, m, "/panel hide all")
	if !m.nowOff || !m.watchOff || !m.queueOff || !m.sysOff || !m.eqOff || !m.chatOff {
		t.Fatal("/panel hide all did not hide all 6 panes")
	}
	m = runSlash(t, m, "/panel show all")
	if m.nowOff || m.watchOff || m.queueOff || m.sysOff || m.eqOff || m.chatOff {
		t.Fatal("/panel show all did not restore all 6 panes")
	}

	// Visible refusal on unknown pane / missing arg
	m = runSlash(t, m, "/panel bogus")
	if !strings.Contains(m.lastErr, "unknown panel") {
		t.Fatalf("expected visible refusal for unknown panel, got lastErr=%q", m.lastErr)
	}
	m = runSlash(t, m, "/panel hide")
	if !strings.Contains(m.lastErr, "needs a pane name") {
		t.Fatalf("expected visible refusal for missing pane name, got lastErr=%q", m.lastErr)
	}

	// Tab completion advertises /panel and its pane names
	items, _, _, _ := m.candidatesFor("/pan")
	if len(items) != 1 || items[0].text != "/panel" {
		t.Fatalf("candidatesFor(/pan) = %+v, want [/panel]", items)
	}
	argItems, isArg, _, _ := m.candidatesFor("/panel w")
	if !isArg || len(argItems) != 1 || argItems[0].text != "watchers" {
		t.Fatalf("candidatesFor(/panel w) = %+v (isArg=%v), want [watchers]", argItems, isArg)
	}
}

// Interactive F2 / bare /panel overlay: navigation, Space/Enter live toggles,
// r/a reset, F2/Esc close, and works even when chat pane was hidden!
func TestPanelsInteractiveOverlayAndF2(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 35})
	m = upd(t, m, resizeSettleMsg{})

	// Hide chat first, then press F2 — the Panels overlay MUST still appear!
	m = runSlash(t, m, "/panel hide chat")
	if !m.chatOff {
		t.Fatal("chat was not hidden")
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyF2})
	if m.mode != modePanels {
		t.Fatalf("F2 did not open modePanels: mode=%v", m.mode)
	}
	v := plain(m.View())
	if !strings.Contains(v, "PANELS") || !strings.Contains(v, "[ ] Chat") || !strings.Contains(v, "[x] Now Playing") {
		t.Fatalf("F2 overlay missing expected checkboxes:\n%s", v)
	}

	// Toggle row 0 (Now Playing) with Space — stays open in modePanels!
	m = upd(t, m, tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	if m.mode != modePanels || !m.nowOff {
		t.Fatalf("Space did not toggle Now Playing live (mode=%v nowOff=%v)", m.mode, m.nowOff)
	}

	// Move down to row 1 (Watchers) and toggle with Enter
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != modePanels || !m.watchOff {
		t.Fatalf("Enter did not toggle Watchers live (mode=%v watchOff=%v)", m.mode, m.watchOff)
	}

	// Press 'r' to reset all panes ON
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	if m.nowOff || m.watchOff || m.chatOff {
		t.Fatal("'r' in Panels overlay did not reset all panes ON")
	}

	// Esc closes overlay back to modeInput
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.mode != modeInput {
		t.Fatalf("Esc did not close modePanels: mode=%v", m.mode)
	}

	// Bare /panel also opens modePanels, and F2 closes it
	m = runSlash(t, m, "/panel")
	if m.mode != modePanels {
		t.Fatalf("bare /panel did not open modePanels: mode=%v", m.mode)
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyF2})
	if m.mode != modeInput {
		t.Fatalf("second F2 did not close modePanels: mode=%v", m.mode)
	}
}

// ctrl+g stays unified with /panel system.
func TestCtrlGUnifiedWithPanelSystem(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 35})
	m = upd(t, m, resizeSettleMsg{})

	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	if !m.sysOff {
		t.Fatal("ctrl+g did not hide system pane")
	}
	if strings.Contains(plain(m.View()), "╭─ SYSTEM") {
		t.Fatal("SYSTEM box still rendered when hidden via ctrl+g")
	}
	m = runSlash(t, m, "/panel show system")
	if m.sysOff {
		t.Fatal("/panel show system did not restore ctrl+g-hidden system pane")
	}
	if !strings.Contains(plain(m.View()), "╭─ SYSTEM") {
		t.Fatal("SYSTEM box did not reappear after /panel show system")
	}
}

// Hiding eq stops eqTickMsg and reclaims vertical height for chat; re-showing re-arms eqTickMsg.
func TestHidingEqStopsTicksAndReclaimsHeight(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 35})
	m = upd(t, m, resizeSettleMsg{})
	pos := 10.0
	mm, liveCmd := m.Update(sync.UiState{Pos: &pos, Paused: false})
	m = mm.(Model)
	if liveCmd == nil || !m.eqArmed {
		t.Fatal("expected eqTickMsg armed while playing in dashboard")
	}
	chatHWithEq := m.chatBoxH()

	// Hide eq -> chat height grows by 10 rows, EQUALIZER disappears, eqTickMsg stops!
	m = runSlash(t, m, "/panel hide eq")
	if m.chatBoxH() != chatHWithEq+10 {
		t.Fatalf("hiding eq did not reclaim 10 rows for chat: got %d, want %d", m.chatBoxH(), chatHWithEq+10)
	}
	if strings.Contains(plain(m.View()), "EQUALIZER") {
		t.Fatal("EQUALIZER box still rendered after /panel hide eq")
	}
	mm, tickCmd := m.Update(eqTickMsg{})
	m = mm.(Model)
	if tickCmd != nil || m.eqArmed {
		t.Fatal("eqTickMsg kept ticking after /panel hide eq")
	}

	// Re-show eq -> re-arms eqTickMsg immediately.
	m.input.SetValue("/panel show eq")
	mm, rearmCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = mm.(Model)
	if rearmCmd == nil || !m.eqArmed {
		t.Fatal("re-showing eq while playing did not re-arm eqTickMsg")
	}
}

// Hiding now collapses the 7-row band, reclaims height, and disables barClick / dashBarClick.
func TestHidingNowDisablesBarClickAndReclaimsHeight(t *testing.T) {
	for _, tc := range []struct {
		name string
		w, h int
		rowY int
	}{
		{"stacked", 80, 24, 3},
		{"dashboard", 120, 35, 5},
	} {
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
			m.now, m.duration = "movie.mkv", 100
			m = upd(t, m, sync.UiState{Pos: &pos, File: "movie.mkv", Dur: 100})

			_, vhBefore, _, _, _ := m.layout()
			m = runSlash(t, m, "/panel hide now")
			_, vhAfter, showBar, _, _ := m.layout()
			if showBar {
				t.Fatal("showBar stayed true when now pane is hidden")
			}
			if vhAfter <= vhBefore {
				t.Fatalf("hiding now did not reclaim height: before=%d after=%d", vhBefore, vhAfter)
			}
			if strings.Contains(plain(m.View()), "NOW PLAYING") {
				t.Fatal("NOW PLAYING band still rendered when hidden")
			}
			// Clicking where the bar used to be must NOT seek.
			m.barClick(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: 30, Y: tc.rowY})
			waitTells(t, e)
			if len(pl.seeks) != 0 {
				t.Fatalf("barClick seeked while now pane was hidden: %v", pl.seeks)
			}
		})
	}
}

// Collapsing all 3 left panels gives the right column full terminal width;
// hiding all 6 panes keeps header + input + hotbar clean and usable.
func TestLeftCollapseFullWidthAndAllHiddenUsable(t *testing.T) {
	m := New("ada", nil, nil, true, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 35})
	m = upd(t, m, resizeSettleMsg{})

	m = runSlash(t, m, "/panel hide watchers")
	m = runSlash(t, m, "/panel hide queue")
	m = runSlash(t, m, "/panel hide system")

	leftW, rightW := m.dashGeom()
	if leftW != 0 || rightW != 120 {
		t.Fatalf("all left panes hidden: dashGeom = (%d, %d), want (0, 120)", leftW, rightW)
	}
	if m.chatWidth() != 116 {
		t.Fatalf("chatWidth = %d, want 116 (full width - 4)", m.chatWidth())
	}
	v := m.View()
	for i, l := range strings.Split(v, "\n") {
		if w := lipgloss.Width(l); w > 120 {
			t.Fatalf("line %d overflowed width 120 (%d): %q", i, w, l)
		}
	}

	// Hide all 6 panes: header + MESSAGE input + hotbar must stay rendered and fit!
	m = runSlash(t, m, "/panel hide all")
	vAll := m.View()
	plainAll := plain(vAll)
	if !strings.Contains(plainAll, "WATCHPARTY") || !strings.Contains(plainAll, "MESSAGE") || !strings.Contains(plainAll, "[F2 panes]") {
		t.Fatalf("all-hidden dashboard lost essential chrome:\n%s", plainAll)
	}
	if strings.Contains(plainAll, "╭─ CHAT") || strings.Contains(plainAll, "NOW PLAYING") || strings.Contains(plainAll, "EQUALIZER") {
		t.Fatalf("all-hidden dashboard still drew hidden panels:\n%s", plainAll)
	}
	lines := strings.Split(vAll, "\n")
	if len(lines) > 35 {
		t.Fatalf("all-hidden dashboard overflowed height 35: %d", len(lines))
	}

	// Zen stays orthogonal: entering and exiting zen restores pane visibility.
	m = runSlash(t, m, "/panel show chat")
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlZ})
	if !m.zen {
		t.Fatal("ctrl+z did not enter zen")
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlZ})
	if m.zen || m.chatOff || !m.nowOff || !m.watchOff {
		t.Fatalf("exiting zen did not restore pane preferences: zen=%v chatOff=%v nowOff=%v watchOff=%v",
			m.zen, m.chatOff, m.nowOff, m.watchOff)
	}
}

// paneProbes builds a model with something playing and n peers joined.
func paneProbes(t *testing.T, master bool, w, h, peers int) Model {
	t.Helper()
	m := New("ada", nil, nil, master, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: w, Height: h})
	m = upd(t, m, resizeSettleMsg{})
	pos := 12.0
	m.now, m.duration = "vid.mp4", 64
	m = upd(t, m, sync.UiState{Pos: &pos, Drift: 0.2, Cache: 12, Volume: 85, Room: true})
	for i := 0; i < peers; i++ {
		m = upd(t, m, room.Event{Type: "join", Nick: fmt.Sprintf("p%d", i)})
	}
	return m
}

// leftColumnInk counts rendered rows that put something in the left column.
func leftColumnInk(v string, leftW int) int {
	n := 0
	for _, l := range strings.Split(v, "\n") {
		r := []rune(plain(l))
		if len(r) >= leftW && strings.TrimSpace(string(r[:leftW])) != "" {
			n++
		}
	}
	return n
}

// overflowTail: a fitting roster is untouched, the tail yields to a dim
// "+N more" row, a one-row budget keeps the first row itself.
func TestOverflowTail(t *testing.T) {
	in := []string{"a", "b", "c", "d", "e"}
	if got := overflowTail(in, 5); len(got) != 5 || got[4] != "e" {
		t.Fatalf("fitting roster altered: %v", got)
	}
	got := overflowTail(in, 3)
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || plain(got[2]) != "… +3 more" {
		t.Fatalf("overflowTail(3) = %q", got)
	}
	if got := overflowTail(in, 1); len(got) != 1 || got[0] != "a" {
		t.Fatalf("one-row budget must keep the first row: %v", got)
	}
	if got := overflowTail(in, 0); len(got) != 5 {
		t.Fatalf("n<1 must leave the roster alone: %v", got)
	}
}

// A roster taller than the column is truncated with an overflow hint: the
// WATCHERS box never vanishes and the left column never sits empty while
// its panes are enabled (the truncation used to be unreachable code).
func TestWatchersRosterTruncatesInsteadOfVanishing(t *testing.T) {
	// watchers alone in the column: 10 peers do not fit a 20-row terminal
	m := paneProbes(t, true, 120, 20, 10)
	m.queueOff, m.sysOff = true, true
	m = m.syncLayout()
	v := plain(m.View())
	leftW, _ := m.dashGeom()
	if leftW == 0 {
		t.Fatal("watchers enabled must keep the left column")
	}
	if !strings.Contains(v, "WATCHERS (11)") || !strings.Contains(v, "ada") || !strings.Contains(v, "… +4 more") {
		t.Fatalf("WATCHERS box vanished, lost the self row, or miscounted the tail:\n%s", v)
	}
	if leftColumnInk(v, leftW) == 0 {
		t.Fatal("left column reserved 40 cols and rendered nothing")
	}
	// default panes, 8 peers: watchers AND queue both survive h=20
	m = paneProbes(t, true, 120, 20, 8)
	v = plain(m.View())
	if !strings.Contains(v, "WATCHERS (9)") || !strings.Contains(v, "… +6 more") || !strings.Contains(v, "QUEUE (0)") {
		t.Fatalf("default panes at h=20 lost WATCHERS, its hint, or QUEUE:\n%s", v)
	}
	if lines := strings.Split(m.View(), "\n"); len(lines) > 20 {
		t.Fatalf("view overflowed h=20: %d lines", len(lines))
	}
	// a roster that fits is never touched
	m = paneProbes(t, true, 120, 35, 2)
	v = plain(m.View())
	if strings.Contains(v, "… +") || !strings.Contains(v, "p1") {
		t.Fatalf("a fitting roster was altered:\n%s", v)
	}
}

// In the stacked layout the footer row is the sync gauge's only home:
// /panel queue blanks the queue preview, the gauge stays.
func TestStackedQueueHiddenKeepsSyncGauge(t *testing.T) {
	for _, master := range []bool{false, true} {
		m := paneProbes(t, master, 80, 24, 1)
		m.queue = []string{"a.mkv", "b.mkv"}
		gauge := plain(driftChip(0.2))
		if master {
			gauge = "1 listening"
		}
		before := plain(m.View())
		if !strings.Contains(before, gauge) || !strings.Contains(before, "next ") {
			t.Fatalf("master=%v: precondition failed, footer lacks %q or the preview:\n%s", master, gauge, before)
		}
		after := plain(runSlash(t, m, "/panel hide queue").View())
		if !strings.Contains(after, gauge) {
			t.Fatalf("master=%v: /panel hide queue also hid the sync gauge %q:\n%s", master, gauge, after)
		}
		if strings.Contains(after, "next ") {
			t.Fatalf("master=%v: queue preview still drawn after /panel hide queue:\n%s", master, after)
		}
		m = runSlash(t, m, "/panel show queue")
		if v := plain(m.View()); !strings.Contains(v, "next ") {
			t.Fatalf("master=%v: /panel show queue did not restore the preview", master)
		}
	}
}

// Movie mode has no panes: F2 and /panel refuse honestly instead of
// logging "hidden" over a screen that never changes.
func TestZenRefusesPanelTogglesHonestly(t *testing.T) {
	m := paneProbes(t, true, 120, 35, 1)
	m = upd(t, m, room.Event{Type: "chat", Nick: "bob", Text: "hello world"})
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlZ})

	m = upd(t, m, tea.KeyMsg{Type: tea.KeyF2})
	if m.mode == modePanels || m.lastErr == "" {
		t.Fatalf("F2 in zen opened the overlay (mode=%v lastErr=%q)", m.mode, m.lastErr)
	}
	for _, line := range []string{"/panel", "/panel hide chat", "/panel hide all", "/panel now", "/panel reset"} {
		m.lastErr = ""
		m = runSlash(t, m, line)
		if m.mode == modePanels || m.nowOff || m.watchOff || m.queueOff || m.sysOff || m.eqOff || m.chatOff {
			t.Fatalf("%s in zen changed panes (mode=%v off=%v/%v/%v/%v/%v/%v)", line, m.mode,
				m.nowOff, m.watchOff, m.queueOff, m.sysOff, m.eqOff, m.chatOff)
		}
		if !strings.Contains(m.lastErr, "movie mode") {
			t.Fatalf("%s in zen: expected the movie-mode refusal, got lastErr=%q", line, m.lastErr)
		}
	}
	if v := plain(m.View()); !strings.Contains(v, "hello world") {
		t.Fatal("zen chat disappeared after refused /panel commands")
	}
	// leaving movie mode brings the overlay back
	m.lastErr = ""
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlZ})
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyF2})
	if m.mode != modePanels {
		t.Fatal("F2 did not open the overlay after leaving movie mode")
	}
}
