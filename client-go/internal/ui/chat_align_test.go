package ui

import (
	"regexp"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"watchparty/client-go/internal/room"
)

// The two-person chat round: sides by ownership (own = the local echo, never
// inferred from the display name) and one stable body column for heads,
// grouped lines and wrapped rows. Everything is measured on the RENDERED
// lines in display columns (lipgloss.Width), never in bytes.

var ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

func plain(s string) string { return ansiRe.ReplaceAllString(s, "") }

// bodyCol: the display column where a body word starts on a rendered line
// (-1 when the word is not on that line).
func bodyCol(line, word string) int {
	l := plain(line)
	i := strings.Index(l, word)
	if i < 0 {
		return -1
	}
	return lipgloss.Width(l[:i])
}

// say is the LOCAL echo path: typed into the input and submitted (the
// viewport is synced like Update does, so View-based checks see the line).
func say(m Model, text string) Model {
	m.input.SetValue(text)
	m, _ = m.submit()
	return m.syncViewport()
}

// hear is the INBOUND path: an SSE chat event.
func hear(m Model, nick, text string) Model {
	m, _ = m.onEvent(room.Event{Type: "chat", Nick: nick, Text: text})
	return m.syncViewport()
}

func joined(m Model, nicks ...string) Model {
	for _, n := range nicks {
		m, _ = m.onEvent(room.Event{Type: "join", Nick: n})
	}
	return m.syncViewport()
}

// THE drift (ui.go renderEntry): the grouped continuation prefix was one
// column wider than the head's, and a wrapped row one more.
func TestChatOneBodyColumn(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	text := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu"
	m = hear(m, "bo", text)
	m = hear(m, "bo", "grouped")
	const cw = 40
	lines := m.renderChatLinesAt(cw)
	if len(lines) < 4 {
		t.Fatalf("want a wrapped head + a grouped line, got %q", lines)
	}
	head := bodyCol(lines[0], "alpha")
	wrap := lipgloss.Width(lines[1]) - lipgloss.Width(strings.TrimLeft(plain(lines[1]), " "))
	grouped := bodyCol(lines[len(lines)-1], "grouped")
	if head < 0 || grouped < 0 || head != wrap || head != grouped {
		t.Fatalf("body columns differ: head=%d wrapped=%d grouped=%d (lines %q)", head, wrap, grouped, lines)
	}
	for i, l := range lines {
		if w := lipgloss.Width(l); w > cw {
			t.Fatalf("line %d is %d cols (> %d): %q", i, w, cw, l)
		}
	}
}

// The width budget: wrapIndented's width is the WHOLE line (prefix included),
// so a word that fits the pane must not be cut.
func TestChatWordThatFitsIsWhole(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	const word = "supercalifragilisticexpialidocious" // 34 cols
	m = hear(m, "bo", word)
	lines := m.renderChatLinesAt(9 + 34) // the head prefix is 9 cols: the word exactly fits
	if len(lines) != 1 || !strings.HasSuffix(plain(lines[0]), word) || strings.Contains(plain(lines[0]), "…") {
		t.Fatalf("a word that fits the pane was wrapped or cut: %q", lines)
	}
}

// Two participants: the viewing client's OWN messages hug the right edge,
// the other participant's stay left — from both viewpoints, and regardless
// of which nickname is which.
func TestChatTwoPersonSides(t *testing.T) {
	for _, tc := range []struct{ me, peer string }{{"ada", "bo"}, {"bo", "ada"}, {"sen", "girlfriend"}} {
		m := joined(New(tc.me, nil, nil, false, nil), tc.peer)
		const cw = 50
		m = say(m, "hello there")
		m = hear(m, tc.peer, "hi "+tc.me)
		lines := m.renderChatLinesAt(cw)
		if len(lines) != 2 {
			t.Fatalf("%s/%s: want two lines, got %q", tc.me, tc.peer, lines)
		}
		own, other := lines[0], lines[1]
		if w := lipgloss.Width(own); w != cw {
			t.Errorf("%s: own line ends at col %d, want the right edge %d: %q", tc.me, w, cw, own)
		}
		if !strings.HasPrefix(own, " ") {
			t.Errorf("%s: own line is not pushed right: %q", tc.me, own)
		}
		if strings.Contains(plain(own), tc.peer) {
			t.Errorf("%s: own line carries the peer's name: %q", tc.me, own)
		}
		if !strings.HasPrefix(other, "1") && !strings.HasPrefix(other, "0") && !strings.HasPrefix(other, "2") {
			t.Errorf("%s: inbound line does not start at the left edge: %q", tc.me, other)
		}
		if c := bodyCol(other, "hi"); c != 5+1+lipgloss.Width(tc.peer)+1 {
			t.Errorf("%s: inbound body at col %d, want %d: %q", tc.me, c, 5+1+lipgloss.Width(tc.peer)+1, other)
		}
	}
}

// Ownership comes from the SOURCE (local echo vs inbound event), never from
// the display name: an inbound event that carries MY name is the other
// participant's (the roster is nick-unique; the room layer already drops my
// own echoes), so it stays left and never groups with my own lines — while
// my lines still group with each other, and so do inbound ones.
func TestChatOwnershipBySourceNotNick(t *testing.T) {
	m := joined(New("ada", nil, nil, false, nil), "bo")
	const cw = 50
	m = say(m, "mine")
	m = hear(m, "ada", "also ada?") // inbound, same display name
	m = say(m, "mine again")        // not consecutive with MY first line: a fresh head
	m = say(m, "and more")          // consecutive with the previous own line: it groups
	lines := m.renderChatLinesAt(cw)
	if len(lines) != 4 {
		t.Fatalf("want four lines, got %q", lines)
	}
	if !strings.Contains(plain(lines[1]), "ada") || strings.Contains(plain(lines[1]), "▏") {
		t.Errorf("the inbound same-name line must carry its own head, not the grouped anchor: %q", lines[1])
	}
	if w := lipgloss.Width(lines[1]); w == cw {
		t.Errorf("the inbound same-name line was pushed right as if it were mine: %q", lines[1])
	}
	for _, i := range []int{2, 3} {
		if w := lipgloss.Width(lines[i]); w != cw {
			t.Errorf("own line %d must end at the right edge (%d), got %d: %q", i, cw, w, lines[i])
		}
	}
	if strings.Contains(plain(lines[2]), "▏") || !strings.Contains(plain(lines[3]), "▏") {
		t.Errorf("own lines group with each other only: %q", lines[2:])
	}
	// the mirror: two inbound lines under my name group with each other, on the left
	m = hear(m, "ada", "remote one")
	m = hear(m, "ada", "remote two")
	lines = m.renderChatLinesAt(cw)
	if !strings.Contains(plain(lines[len(lines)-1]), "▏") || lipgloss.Width(lines[len(lines)-1]) == cw {
		t.Errorf("inbound same-name lines must group on the left: %q", lines[len(lines)-2:])
	}
}

// hugged: a line ends exactly at the pane's right edge (own, two-person).
func hugged(l string, cw int) bool { return lipgloss.Width(l) == cw }

// Fallback: with zero or more than one visible peer the default layout
// stands (everything left, nothing hugs the right edge).
func TestChatDefaultLayoutOutsideTwoPerson(t *testing.T) {
	for _, peers := range [][]string{nil, {"bo", "cy"}} {
		m := joined(New("ada", nil, nil, false, nil), peers...)
		m = say(m, "hello there")
		m = say(m, "grouped own") // an anchor line starts with spaces too: only the EDGE means "pushed right"
		for i, l := range m.renderChatLinesAt(50) {
			if hugged(l, 50) {
				t.Errorf("peers %v: line %d hugs the right edge outside a two-person room: %q", peers, i, l)
			}
		}
	}
	// a peer leaving the two-person room: the pane is a function of the room —
	// my earlier line hugged while we were two; once alone, nothing hugs
	m := joined(New("ada", nil, nil, false, nil), "bo")
	m = say(m, "right")
	if lines := m.renderChatLinesAt(50); len(lines) != 1 || !hugged(lines[0], 50) {
		t.Fatalf("own line must hug the right edge in a two-person room: %q", lines)
	}
	m, _ = m.onEvent(room.Event{Type: "bye", Nick: "bo"})
	m = say(m, "left again")
	for i, l := range m.renderChatLinesAt(50) {
		if hugged(l, 50) {
			t.Fatalf("line %d still hugs the right edge after the peer left: %q", i, l)
		}
	}
}

// Equal-length own messages end at the same edge even when the second is a
// grouped line (anchor row, no timestamp) and the first a fresh head — and a
// long own message's wrapped rows end there too.
func TestChatOwnLinesShareRightEdge(t *testing.T) {
	m := joined(New("ada", nil, nil, false, nil), "bo")
	const cw = 60
	m = say(m, "first") // head: HH:MM + nick + body
	m = say(m, "again") // consecutive, same length: an anchor row
	m = say(m, "and a long one that surely wraps in a sixty column pane for sure yes indeed")
	lines := m.renderChatLinesAt(cw)
	if len(lines) < 4 {
		t.Fatalf("want two short rows and a wrapped message, got %d: %q", len(lines), lines)
	}
	for i, l := range lines {
		if w := lipgloss.Width(l); w != cw {
			t.Errorf("own row %d ends at %d, want %d: %q", i, w, cw, l)
		}
	}
	if p := plain(lines[0]); !strings.HasSuffix(p, " ada first") {
		t.Errorf("first own line must be a head (time + nick): %q", lines[0])
	}
	if p := plain(lines[1]); !strings.Contains(p, "▏") || !strings.HasSuffix(p, "again") {
		t.Errorf("second own line must be a grouped anchor row: %q", lines[1])
	}
	// the same body word sits in the same place relative to the edge on the head and the anchor
	if bodyCol(lines[0], "first") != bodyCol(lines[1], "again") {
		t.Errorf("head and anchor bodies must share a column: %q", lines[:2])
	}
	if !strings.Contains(plain(lines[len(lines)-1]), "indeed") || strings.Contains(plain(lines[len(lines)-1]), "▏") {
		t.Errorf("the long message must wrap onto plain indent rows: %q", lines[2:])
	}
}

// Narrow pane, long nick, wide runes: no line leaves the pane and the body
// keeps a column. "test"/"hey" stay whole at every width a real terminal has.
func TestChatNarrowLongNickUnicode(t *testing.T) {
	for _, cw := range []int{20, 24, 30, 40} {
		for _, nick := range []string{"bo", "ísticas", "小明明", "abcdefghijklmnopqrstuvwx"} {
			m := New("ada", nil, nil, false, nil)
			m = hear(m, nick, "test hey")
			m = hear(m, nick, "second message that is quite long and will wrap for sure at narrow widths")
			for i, l := range m.renderChatLinesAt(cw) {
				if w := lipgloss.Width(l); w > cw {
					t.Errorf("cw=%d nick=%q: line %d is %d cols: %q", cw, nick, i, w, l)
				}
			}
			if !strings.Contains(plain(m.renderChatLinesAt(cw)[0]), "test") {
				t.Errorf("cw=%d nick=%q: the body is pushed out of the pane: %q", cw, nick, m.renderChatLinesAt(cw))
			}
		}
	}
	// wide runes count as two columns: the body column follows the display width
	m := New("ada", nil, nil, false, nil)
	m = hear(m, "小明明", "wide")
	if c := bodyCol(m.renderChatLinesAt(40)[0], "wide"); c != 5+1+6+1 {
		t.Fatalf("body at col %d for a 6-col nick, want 13: %q", c, m.renderChatLinesAt(40))
	}
}

// The whole frame: dashboard (>= 100 cols) and stacked, zen on and off, with
// a two-person conversation — nothing leaves the terminal.
func TestChatTwoPersonViewFits(t *testing.T) {
	for _, wh := range [][2]int{{100, 30}, {160, 50}, {200, 50}, {99, 30}, {80, 30}, {60, 24}} {
		for _, zen := range []bool{false, true} {
			m := New("ada", nil, nil, false, nil)
			m = upd(t, m, tea.WindowSizeMsg{Width: wh[0], Height: wh[1]})
			m = joined(m, "bo")
			m = say(m, "hello there, a message long enough to wrap in a narrow pane for sure yes indeed")
			m = say(m, "and a grouped one")
			m = hear(m, "bo", "hi ada, an inbound message long enough to wrap in a narrow pane too")
			if zen {
				m = upd(t, m, tea.KeyMsg{Type: tea.KeyCtrlZ})
			}
			v := m.View()
			lines := strings.Split(v, "\n")
			if len(lines) > wh[1] {
				t.Errorf("%vx%v zen=%v: View has %d lines (> %v)", wh[0], wh[1], zen, len(lines), wh[1])
			}
			for i, l := range lines {
				if w := lipgloss.Width(l); w > wh[0] {
					t.Errorf("%vx%v zen=%v: line %d is %d cols (> %v): %q", wh[0], wh[1], zen, i, w, wh[0], l)
					break
				}
			}
			if !strings.Contains(plain(v), "grouped") {
				t.Errorf("%vx%v zen=%v: the grouped line is not on screen:\n%s", wh[0], wh[1], zen, plain(v))
			}
		}
	}
}

// A nick the server sends may be empty or zero-width (a lone joiner or
// combining mark): the line must render with a visible placeholder — the
// head is never blank and the grouped anchor keeps its column — instead of
// panicking on the anchor prefix (regression: Repeat(…, w-1) with w=0).
func TestChatBlankNickRendersPlaceholder(t *testing.T) {
	head := regexp.MustCompile(`^\d\d:\d\d \? one$`)
	anchor := regexp.MustCompile(`^ {6}▏ two$`)
	for _, nick := range []string{"", "\u200d", "\u0301"} {
		for _, cw := range []int{20, 40, 100} {
			m := New("ada", nil, nil, false, nil)
			m = hear(m, nick, "one")
			m = hear(m, nick, "two") // consecutive, same nick: the grouped anchor path
			lines := m.renderChatLinesAt(cw)
			if len(lines) != 2 || !head.MatchString(plain(lines[0])) || !anchor.MatchString(plain(lines[1])) {
				t.Errorf("nick=%q cw=%d: want a placeholder head and its anchor, got %q", nick, cw, lines)
			}
			for i, l := range lines {
				if w := lipgloss.Width(l); w > cw {
					t.Errorf("nick=%q cw=%d: line %d is %d cols: %q", nick, cw, i, w, l)
				}
			}
		}
	}
	// the same placeholder on our own side, right-aligned in a two-person room
	m := joined(New("", nil, nil, false, nil), "bo")
	m = say(m, "mine")
	m = say(m, "more")
	lines := m.renderChatLinesAt(30)
	if len(lines) != 2 || !strings.HasSuffix(plain(lines[0]), " ? mine") || !strings.HasSuffix(plain(lines[1]), "▏ more") {
		t.Fatalf("own lines with a blank nick: %q", lines)
	}
	for i, l := range lines {
		if w := lipgloss.Width(l); w != 30 {
			t.Errorf("own row %d ends at %d, want 30: %q", i, w, l)
		}
	}
}

// "test" and "hey" render as the EXACT bodies at every pane width the
// layouts produce — the renderer never splits a word (the reported
// "tes"/"he" is not a truncation: not reproduced here): the own line is the
// whole "HH:MM ada test" ending at the pane's right edge, the peer's the
// whole "HH:MM bo hey" at the left.
func TestChatShortWordsStayWhole(t *testing.T) {
	stamp := regexp.MustCompile(`^\d\d:\d\d `)
	for _, w := range []int{60, 80, 99, 100, 110, 120, 160, 200} {
		m := New("ada", nil, nil, false, nil)
		m = upd(t, m, tea.WindowSizeMsg{Width: w, Height: 30})
		m = joined(m, "bo")
		m = say(m, "test")
		m = hear(m, "bo", "hey")
		v := plain(m.View())
		var own, peer bool
		for _, l := range strings.Split(v, "\n") {
			// the chat pane's content: after its left border + padding, before its right border + padding
			i := strings.LastIndex(l, "│ ")
			if i < 0 {
				continue
			}
			row := strings.TrimRight(strings.TrimSuffix(l[i+len("│ "):], "│"), " ")
			body := stamp.ReplaceAllString(strings.TrimSpace(row), "")
			switch {
			case body == "ada test" && strings.HasPrefix(row, " "):
				own = true // the whole own row, pushed to the right edge
			case body == "bo hey" && !strings.HasPrefix(row, " "):
				peer = true // the whole peer row, at the left
			}
		}
		if !own || !peer {
			t.Errorf("w=%d: want the whole own row at the right edge and the whole peer row at the left (own=%v peer=%v):\n%s", w, own, peer, v)
		}
	}
}
