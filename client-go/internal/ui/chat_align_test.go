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
// inferred from the display name) and the group shape — one "HH:MM nick"
// header row per group, the bodies below it between fixed rails:
//
//	left:   col 0 "▏" (speaker color), col 1 gap, text from col 2
//	right:  text up to col cw-3, col cw-2 gap, col cw-1 "▕"
//	header: starts at col 2 (left) / ends at col cw-3 (right) — aligned with the text
//
// Everything is measured on the RENDERED rows in display columns
// (lipgloss.Width), never in bytes.

var ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

var (
	stampRe   = regexp.MustCompile(`^\d\d:\d\d `)
	headerRe  = regexp.MustCompile(`^ *\d\d:\d\d \S.*$`) // a group header row, either side
	headerLRe = regexp.MustCompile(`^ {2}\d\d:\d\d \S.*$`)
)

func plain(s string) string { return ansiRe.ReplaceAllString(s, "") }

// bodyCol: the display column where a body word starts on a rendered row
// (-1 when the word is not on that row).
func bodyCol(line, word string) int {
	l := plain(line)
	i := strings.Index(l, word)
	if i < 0 {
		return -1
	}
	return lipgloss.Width(l[:i])
}

// rail is the mark a BODY row carries and its column: "▏" on the left side,
// "▕" on the right side; "" for a header row.
func rail(line string) (mark string, col int) {
	p := plain(line)
	switch {
	case strings.HasSuffix(p, "▕"):
		return "▕", lipgloss.Width(p) - 1
	case strings.HasPrefix(p, "▏"):
		return "▏", 0
	}
	return "", -1
}

// text is a row's body text without rails, gaps and padding.
func text(line string) string {
	p := plain(line)
	p = strings.TrimPrefix(p, "▏ ")
	if strings.HasSuffix(p, " ▕") {
		p = strings.TrimSuffix(p, " ▕")
	}
	return strings.TrimSpace(p)
}

// textEnd: the display column just past a row's text (a right-side row's
// padding and rail are not text).
func textEnd(line string) int { return lipgloss.Width(strings.TrimRight(plain(line), " ▕")) }

// say is the LOCAL echo path: typed into the input and submitted (the
// viewport is synced like Update does, so View-based checks see the row).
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

// shape splits rendered chat rows into header rows and body rows, failing
// the test on anything that is neither (a body on a header row, a stamp on
// a body row).
func shape(t *testing.T, lines []string) (heads, bodies []int) {
	t.Helper()
	for i, l := range lines {
		p := strings.TrimRight(plain(l), " ")
		switch {
		case headerRe.MatchString(p):
			heads = append(heads, i)
			if mark, _ := rail(l); mark != "" {
				t.Errorf("row %d mixes a rail into a header: %q", i, l)
			}
		case stampRe.MatchString(text(l)):
			t.Errorf("row %d repeats a timestamp on a body: %q", i, l)
		default:
			bodies = append(bodies, i)
			if mark, _ := rail(l); mark == "" {
				t.Errorf("row %d is a body without a rail: %q", i, l)
			}
		}
	}
	return heads, bodies
}

// One header per group, no body on a header row, and a fixed left rail:
// every body row of the left side carries "▏" at column 0 and starts its
// text at column 2 — across unequal lengths ("test" vs "1") and wraps — and
// the header starts at the same text column.
func TestChatGroupHeaderRows(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	long := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu"
	m = hear(m, "bo", long)
	m = hear(m, "bo", "grouped") // same group: a body row, no second header
	m = hear(m, "bo", "test")
	m = hear(m, "bo", "1")
	m = hear(m, "cy", "other") // a new group
	const cw = 40
	lines := m.renderChatLinesAt(cw)
	heads, bodies := shape(t, lines)
	if len(lines) != 8 || len(heads) != 2 || len(bodies) != 6 {
		t.Fatalf("want 2 headers + 6 body rows, got %d rows (heads %v bodies %v): %q", len(lines), heads, bodies, lines)
	}
	last := len(lines) - 1
	if heads[0] != 0 || heads[1] != last-1 {
		t.Fatalf("headers must sit above their group's first body: heads %v: %q", heads, lines)
	}
	if p := strings.TrimRight(plain(lines[0]), " "); !headerLRe.MatchString(p) || !strings.HasSuffix(p, " bo") {
		t.Errorf("the first group's header is not \"  HH:MM bo\" (text column 2): %q", lines[0])
	}
	if p := strings.TrimRight(plain(lines[last-1]), " "); !headerLRe.MatchString(p) || !strings.HasSuffix(p, " cy") {
		t.Errorf("the second group's header is not \"  HH:MM cy\": %q", lines[last-1])
	}
	var got []string
	for _, i := range bodies[:len(bodies)-1] {
		if mark, col := rail(lines[i]); mark != "▏" || col != 0 {
			t.Errorf("body row %d: rail %q at col %d, want \"▏\" at col 0: %q", i, mark, col, lines[i])
		}
		if words := strings.Fields(text(lines[i])); len(words) == 0 || bodyCol(lines[i], words[0]) != 2 {
			t.Errorf("body row %d must start its text at col 2: %q", i, lines[i])
		}
		got = append(got, text(lines[i]))
	}
	if strings.Join(got, " ") != long+" grouped test 1" {
		t.Errorf("the bodies lost or reordered the words: %q", got)
	}
	if text(lines[last]) != "other" {
		t.Errorf("the new group's body: %q", lines[last])
	}
	for i, l := range lines {
		if w := lipgloss.Width(l); w > cw {
			t.Errorf("row %d is %d cols (> %d): %q", i, w, cw, l)
		}
	}
}

// The width budget: the rails and the gap are reserved BEFORE wrapping, and
// a word that fits the budget must not be cut.
func TestChatWordThatFitsIsWhole(t *testing.T) {
	const word = "supercalifragilisticexpialidocious" // 34 cols
	m := New("ada", nil, nil, false, nil)
	m = hear(m, "bo", word)
	if lines := m.renderChatLinesAt(2 + 34); len(lines) != 2 || text(lines[1]) != word {
		t.Fatalf("a word that fits the pane (rail + gap + word) was wrapped or cut: %q", lines)
	}
	lines := m.renderChatLinesAt(2 + 34 - 1) // one column short: lossless soft-wrap across rails, never dropped or past the pane
	if len(lines) != 3 || text(lines[1])+text(lines[2]) != word || lipgloss.Width(lines[1]) > 35 || lipgloss.Width(lines[2]) > 35 {
		t.Fatalf("an over-wide word must soft-wrap losslessly inside the pane: %q", lines)
	}
}

// Two participants: the viewing client's OWN groups sit at the right rail,
// the other participant's at the left — from both viewpoints, and regardless
// of which nickname is which.
func TestChatTwoPersonSides(t *testing.T) {
	for _, tc := range []struct{ me, peer string }{{"ada", "bo"}, {"bo", "ada"}, {"sen", "girlfriend"}} {
		m := joined(New(tc.me, nil, nil, false, nil), tc.peer)
		const cw = 50
		m = say(m, "hello there")
		m = hear(m, tc.peer, "hi "+tc.me)
		lines := m.renderChatLinesAt(cw)
		heads, bodies := shape(t, lines)
		if len(lines) != 4 || len(heads) != 2 || len(bodies) != 2 {
			t.Fatalf("%s/%s: want a header + a body per side, got %q", tc.me, tc.peer, lines)
		}
		ownHead, own, otherHead, other := lines[0], lines[1], lines[2], lines[3]
		if p := strings.TrimRight(plain(ownHead), " "); lipgloss.Width(p) != cw-2 || !strings.HasSuffix(p, " "+tc.me) {
			t.Errorf("%s: own header must end at the right text edge (col %d): %q", tc.me, cw-3, ownHead)
		}
		if mark, col := rail(own); mark != "▕" || col != cw-1 || textEnd(own) != cw-2 || text(own) != "hello there" {
			t.Errorf("%s: own body %q (rail %q col %d, text ends %d, want \"▕\" col %d text end %d)", tc.me, own, mark, col, textEnd(own), cw-1, cw-2)
		}
		if p := strings.TrimRight(plain(otherHead), " "); !headerLRe.MatchString(p) || !strings.HasSuffix(p, " "+tc.peer) {
			t.Errorf("%s: the peer's header must start at the left text column: %q", tc.me, otherHead)
		}
		if mark, col := rail(other); mark != "▏" || col != 0 || bodyCol(other, "hi") != 2 || text(other) != "hi "+tc.me {
			t.Errorf("%s: the peer's body %q (rail %q col %d, want \"▏\" col 0 text col 2)", tc.me, other, mark, col)
		}
	}
}

// Ownership comes from the SOURCE (local echo vs inbound event), never from
// the display name: an inbound event that carries MY name is the other
// participant's (the roster is nick-unique; the room layer already drops my
// own echoes), so it gets a LEFT group of its own and never groups with my
// lines — while my lines group under one header, and so do inbound ones.
func TestChatOwnershipBySourceNotNick(t *testing.T) {
	m := joined(New("ada", nil, nil, false, nil), "bo")
	const cw = 50
	m = say(m, "mine")
	m = hear(m, "ada", "also ada?") // inbound, same display name: its own group, on the left
	m = say(m, "mine again")        // not consecutive with my first line: a new own group
	m = say(m, "and more")          // consecutive with it: the same group, no new header
	lines := m.renderChatLinesAt(cw)
	heads, bodies := shape(t, lines)
	if len(lines) != 7 || len(heads) != 3 || len(bodies) != 4 {
		t.Fatalf("want 3 headers + 4 body rows, got %q", lines)
	}
	for _, i := range []int{0, 4} { // own groups: right rail, header at the right text edge
		if p := strings.TrimRight(plain(lines[i]), " "); lipgloss.Width(p) != cw-2 {
			t.Errorf("own header %d must end at the right text edge: %q", i, lines[i])
		}
	}
	if !headerLRe.MatchString(strings.TrimRight(plain(lines[2]), " ")) || !strings.HasSuffix(plain(lines[2]), "ada") {
		t.Errorf("the inbound same-name line must carry a LEFT header of its own: %q", lines[2])
	}
	for _, i := range []int{1, 5, 6} {
		if mark, _ := rail(lines[i]); mark != "▕" {
			t.Errorf("own body row %d must sit at the right rail: %q", i, lines[i])
		}
	}
	if mark, _ := rail(lines[3]); mark != "▏" || text(lines[3]) != "also ada?" {
		t.Errorf("the inbound same-name body must sit at the left rail: %q", lines[3])
	}
	if texts := []string{text(lines[5]), text(lines[6])}; texts[0] != "mine again" || texts[1] != "and more" {
		t.Errorf("own lines group under one header in order: %v", texts)
	}
	// the mirror: two inbound lines under my name group with each other, on the left
	m = hear(m, "ada", "remote one")
	m = hear(m, "ada", "remote two")
	lines = m.renderChatLinesAt(cw)
	heads, bodies = shape(t, lines)
	if len(lines) != 10 || len(heads) != 4 || len(bodies) != 6 {
		t.Fatalf("after two inbound lines: want 4 headers + 6 body rows, got %q", lines)
	}
	for _, i := range bodies[len(bodies)-2:] {
		if mark, col := rail(lines[i]); mark != "▏" || col != 0 {
			t.Errorf("inbound same-name body row %d must group at the left rail: %q", i, lines[i])
		}
	}
}

// hugged: a right-side body row — "▕" at the pane's last column.
func hugged(l string, cw int) bool { mark, col := rail(l); return mark == "▕" && col == cw-1 }

// Fallback: with zero or more than one visible peer the default layout
// stands (every group at the left rail, no right rail anywhere).
func TestChatDefaultLayoutOutsideTwoPerson(t *testing.T) {
	for _, peers := range [][]string{nil, {"bo", "cy"}} {
		m := joined(New("ada", nil, nil, false, nil), peers...)
		m = say(m, "hello there")
		m = say(m, "grouped own")
		lines := m.renderChatLinesAt(50)
		heads, bodies := shape(t, lines)
		if len(lines) != 3 || len(heads) != 1 || len(bodies) != 2 {
			t.Fatalf("peers %v: want one header + two body rows, got %q", peers, lines)
		}
		for _, i := range bodies {
			if mark, col := rail(lines[i]); mark != "▏" || col != 0 {
				t.Errorf("peers %v: body row %d sits at %q col %d outside a two-person room: %q", peers, i, mark, col, lines[i])
			}
		}
	}
	// a peer leaving the two-person room: the pane is a function of the room —
	// my line sat at the right rail while we were two; once alone, it does not
	m := joined(New("ada", nil, nil, false, nil), "bo")
	m = say(m, "right")
	if lines := m.renderChatLinesAt(50); len(lines) != 2 || !hugged(lines[1], 50) {
		t.Fatalf("own body must sit at the right rail in a two-person room: %q", lines)
	}
	m, _ = m.onEvent(room.Event{Type: "bye", Nick: "bo"})
	m = say(m, "left again")
	for i, l := range m.renderChatLinesAt(50) {
		if mark, _ := rail(l); mark == "▕" {
			t.Fatalf("row %d still sits at the right rail after the peer left: %q", i, l)
		}
	}
}

// Own side: the rail is FIXED — messages of unequal length ("test", "1")
// and every wrapped row of a long one end at the same text edge, just
// before the gap and "▕", and the header ends there too.
func TestChatOwnLinesShareRightEdge(t *testing.T) {
	m := joined(New("ada", nil, nil, false, nil), "bo")
	const cw = 60
	m = say(m, "test")
	m = say(m, "1")
	m = say(m, "and a long one that surely wraps in a sixty column pane for sure yes indeed")
	lines := m.renderChatLinesAt(cw)
	heads, bodies := shape(t, lines)
	if len(lines) < 5 || len(heads) != 1 || len(bodies) != len(lines)-1 {
		t.Fatalf("want one header and the bodies below it, got %q", lines)
	}
	if p := strings.TrimRight(plain(lines[0]), " "); lipgloss.Width(p) != cw-2 || !strings.HasSuffix(p, " ada") {
		t.Errorf("the own header must end at the right text edge (col %d): %q", cw-3, lines[0])
	}
	if text(lines[1]) != "test" || text(lines[2]) != "1" {
		t.Errorf("short messages must render literally: %q", lines[1:3])
	}
	for _, i := range bodies {
		l := lines[i]
		if w := lipgloss.Width(l); w != cw || !hugged(l, cw) || textEnd(l) != cw-2 {
			t.Errorf("body row %d: width %d, rail/text-end %d/%d, want %d/▕@%d/text<%d: %q", i, w, cw-1, textEnd(l), cw, cw-1, cw-2, l)
		}
	}
	if !strings.HasSuffix(text(lines[len(lines)-1]), "indeed") {
		t.Errorf("the long message's last wrapped row: %q", lines[len(lines)-1])
	}
}

// Narrow pane, long nick, wide runes: no row leaves the pane, the body
// text keeps its column and "test hey" stays whole at every width; the
// header's label is cut (display columns) when the pane cannot afford it.
func TestChatNarrowLongNickUnicode(t *testing.T) {
	for _, cw := range []int{20, 24, 30, 40} {
		for _, nick := range []string{"bo", "ísticas", "小明明", "abcdefghijklmnopqrstuvwx"} {
			m := New("ada", nil, nil, false, nil)
			m = hear(m, nick, "test hey")
			m = hear(m, nick, "second message that is quite long and will wrap for sure at narrow widths")
			lines := m.renderChatLinesAt(cw)
			heads, bodies := shape(t, lines)
			if len(heads) != 1 || len(bodies) < 2 {
				t.Errorf("cw=%d nick=%q: want one header and the bodies, got %q", cw, nick, lines)
				continue
			}
			if p := strings.TrimRight(plain(lines[0]), " "); !headerLRe.MatchString(p) {
				t.Errorf("cw=%d nick=%q: the header must start at the left text column: %q", cw, nick, lines[0])
			}
			for i, l := range lines {
				if w := lipgloss.Width(l); w > cw {
					t.Errorf("cw=%d nick=%q: row %d is %d cols (> %d): %q", cw, nick, i, w, cw, l)
				}
			}
			for _, i := range bodies {
				if mark, col := rail(lines[i]); mark != "▏" || col != 0 || bodyCol(lines[i], strings.Fields(text(lines[i]))[0]) != 2 {
					t.Errorf("cw=%d nick=%q: body row %d must start its text at col 2: %q", cw, nick, i, lines[i])
				}
			}
			if text(lines[1]) != "test hey" {
				t.Errorf("cw=%d nick=%q: \"test hey\" must render whole: %q", cw, nick, lines[1])
			}
		}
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
// combining mark): the group header must show a visible placeholder instead
// of a blank — on both sides — and the bodies keep their rails.
func TestChatBlankNickRendersPlaceholder(t *testing.T) {
	head := regexp.MustCompile(`^ {2}\d\d:\d\d \?$`)
	for _, nick := range []string{"", "\u200d", "\u0301"} {
		for _, cw := range []int{20, 40, 100} {
			m := New("ada", nil, nil, false, nil)
			m = hear(m, nick, "one")
			m = hear(m, nick, "two") // consecutive, same nick: the same group
			lines := m.renderChatLinesAt(cw)
			if len(lines) != 3 || !head.MatchString(strings.TrimRight(plain(lines[0]), " ")) ||
				text(lines[1]) != "one" || text(lines[2]) != "two" {
				t.Errorf("nick=%q cw=%d: want one \"  HH:MM ?\" header and two bodies, got %q", nick, cw, lines)
			}
			for i, l := range lines {
				if w := lipgloss.Width(l); w > cw {
					t.Errorf("nick=%q cw=%d: row %d is %d cols: %q", nick, cw, i, w, l)
				}
			}
		}
	}
	// the same placeholder on our own side, at the right rail in a two-person room
	m := joined(New("", nil, nil, false, nil), "bo")
	m = say(m, "mine")
	m = say(m, "more")
	lines := m.renderChatLinesAt(30)
	if len(lines) != 3 || !strings.HasSuffix(strings.TrimRight(plain(lines[0]), " "), " ?") || lipgloss.Width(lines[0]) != 28 {
		t.Fatalf("own header with a blank nick must end at the right text edge with \"?\": %q", lines[0])
	}
	for _, i := range []int{1, 2} {
		if w := lipgloss.Width(lines[i]); w != 30 || !hugged(lines[i], 30) {
			t.Errorf("own row %d is %d cols, want the right rail at col 29: %q", i, w, lines[i])
		}
	}
}

// "test" and "hey" render as the EXACT bodies at every pane width the
// layouts produce — the renderer never splits a word (the reported
// "tes"/"he" is not a truncation: not reproduced here): in the whole frame
// the peer's pane row is `▏ hey` and our own pane row is `test ▕` at the
// right rail.
func TestChatShortWordsStayWhole(t *testing.T) {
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
			switch {
			case strings.TrimLeft(row, " ") == "test ▕" && strings.HasPrefix(row, " "):
				own = true // the whole own body, pushed to the right rail
			case strings.HasPrefix(row, "▏ hey"):
				peer = true // the whole peer body, at the left rail
			}
		}
		if !own || !peer {
			t.Errorf("w=%d: want the whole own body at the right rail and the whole peer body at the left (own=%v peer=%v):\n%s", w, own, peer, v)
		}
	}
}
