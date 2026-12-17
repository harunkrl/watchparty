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

// C-A: the QUEUE box must stay inside its row budget. queueLines() used to
// return every queued file and padLines only grew the box, so a long queue
// pushed the whole dashboard past the terminal height: the header and the
// hotbar scrolled off the screen.
func TestQueueOverflowKeepsDashboardHeight(t *testing.T) {
	m := New("sen", nil, nil, true, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	q := make([]string, 25)
	for i := range q {
		q[i] = fmt.Sprintf("video-%02d.mkv", i)
	}
	m = upd(t, m, room.Event{Type: "queue", Queue: q})
	v := m.View()
	lines := strings.Split(v, "\n")
	if len(lines) > 40 {
		t.Fatalf("queue overflow: View has %d lines (> terminal 40)\noverflow near: %q",
			len(lines), clip(lines[len(lines)-1]))
	}
	if !strings.Contains(v, "more") {
		t.Fatalf("the truncated queue must say how many files are hidden:\n%s", clip(v))
	}
}

func TestViewFitsTerminal(t *testing.T) {
	// the stacked layout (< 100 columns) is checked too: it has no boxes
	// to truncate a long title, so the header and the input row must
	// fit the frame themselves (A3-UI2/A3-UI3).
	for _, h := range []int{20, 21, 24, 26, 27, 28, 29, 30, 36, 40, 44, 50} {
		for _, w := range []int{60, 80, 99, 100, 110, 118, 130, 160} {
			for _, tc := range []string{
				"connecting", "playing", "menu", "picker", "sysoff", "zen", "menu-playing", "lobby", "lobby-menu", "lobby-zen",
				"hide-now", "hide-watchers", "hide-queue", "hide-eq", "hide-chat",
				"left-all-hidden", "right-all-hidden", "all-hidden", "all-hidden-menu", "panels-overlay",
			} {
				m := New("sen", nil, nil, true, nil)
				mm, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
				m = mm.(Model)
				send := func(msg tea.Msg) {
					x, _ := m.Update(msg)
					m = x.(Model)
				}
				pos := 12.0
				switch tc {
				case "playing", "menu-playing",
					"hide-now", "hide-watchers", "hide-queue", "hide-eq", "hide-chat",
					"left-all-hidden", "right-all-hidden", "all-hidden", "all-hidden-menu", "panels-overlay":
					send(sync.UiState{Pos: &pos, Drift: 0.2, Cache: 12, Volume: 85})
					m.now, m.duration = "vid.mp4", 64
					send(room.Event{Type: "join", Nick: "o"})
					send(room.Event{Type: "chat", Nick: "o", Text: "selam"})
				case "lobby", "lobby-menu", "lobby-zen":
					send(room.Event{Type: "hello", Now: "vid.mp4", Invite: "http://10.0.0.5:8090", Roster: []string{"sen"}})
					send(sync.UiState{Lobby: &sync.Lobby{Now: "vid.mp4", Pos: &pos, Paused: true}})
				}
				switch tc {
				case "menu", "menu-playing", "lobby-menu":
					m.input.SetValue("/")
					m = m.openMenu()
				case "picker":
					send(tea.KeyMsg{Type: tea.KeyCtrlP})
				case "sysoff":
					send(tea.KeyMsg{Type: tea.KeyCtrlG})
				case "zen", "lobby-zen":
					send(tea.KeyMsg{Type: tea.KeyCtrlZ})
				case "hide-now":
					m.nowOff = true
					m = m.syncLayout()
				case "hide-watchers":
					m.watchOff = true
					m = m.syncLayout()
				case "hide-queue":
					m.queueOff = true
					m = m.syncLayout()
				case "hide-eq":
					m.eqOff = true
					m = m.syncLayout()
				case "hide-chat":
					m.chatOff = true
					m = m.syncLayout()
				case "left-all-hidden":
					m.watchOff, m.queueOff, m.sysOff = true, true, true
					m = m.syncLayout()
				case "right-all-hidden":
					m.eqOff, m.chatOff = true, true
					m = m.syncLayout()
				case "all-hidden":
					m.setAllPanelsOff(true)
					m = m.syncLayout()
				case "all-hidden-menu":
					m.setAllPanelsOff(true)
					m = m.syncLayout()
					m.input.SetValue("/")
					m = m.openMenu()
				case "panels-overlay":
					send(tea.KeyMsg{Type: tea.KeyF2})
				}
				m = m.stepEq()
				v := m.View()
				lines := strings.Split(v, "\n")
				if n := len(lines); n > h {
					t.Errorf("%s w=%d h=%d: View has %d lines (> terminal %d)\nfirst overflow near: %q",
						tc, w, h, n, h, clip(lines[h-1]))
				}
				for i, l := range lines {
					if lw := lipgloss.Width(l); lw > w {
						t.Errorf("%s w=%d h=%d: line %d is %d cols (> %d): %q", tc, w, h, i, lw, w, clip(l))
						break
					}
				}
			}
		}
	}
}

func clip(s string) string {
	if len(s) > 70 {
		return s[:70]
	}
	return s
}
