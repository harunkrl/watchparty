package ui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// panelDef describes one optional TUI pane that users can show/hide via
// /panel or the interactive F2 Panels overlay.
type panelDef struct {
	key     string
	label   string
	desc    string
	aliases []string
	getOff  func(*Model) bool
	setOff  func(*Model, bool)
}

var panelDefs = []panelDef{
	{
		key:     "now",
		label:   "Now Playing",
		desc:    "title, seek bar & playback stats",
		aliases: []string{"now", "playing", "nowplaying", "bar", "player"},
		getOff:  func(m *Model) bool { return m.nowOff },
		setOff:  func(m *Model, off bool) { m.nowOff = off },
	},
	{
		key:     "watchers",
		label:   "Watchers",
		desc:    "online & offline room roster",
		aliases: []string{"watchers", "watcher", "roster", "people", "peers"},
		getOff:  func(m *Model) bool { return m.watchOff },
		setOff:  func(m *Model, off bool) { m.watchOff = off },
	},
	{
		key:     "queue",
		label:   "Queue",
		desc:    "up-next playlist",
		aliases: []string{"queue", "q", "upnext"},
		getOff:  func(m *Model) bool { return m.queueOff },
		setOff:  func(m *Model, off bool) { m.queueOff = off },
	},
	{
		key:     "system",
		label:   "System",
		desc:    "engine & room event log (ctrl+g)",
		aliases: []string{"system", "sys", "log", "logs"},
		getOff:  func(m *Model) bool { return m.sysOff },
		setOff:  func(m *Model, off bool) { m.sysOff = off },
	},
	{
		key:     "eq",
		label:   "Equalizer",
		desc:    "animated playback visualizer",
		aliases: []string{"eq", "equalizer", "vibe", "visualizer"},
		getOff:  func(m *Model) bool { return m.eqOff },
		setOff:  func(m *Model, off bool) { m.eqOff = off },
	},
	{
		key:     "chat",
		label:   "Chat",
		desc:    "room conversation history",
		aliases: []string{"chat", "messages", "msgs"},
		getOff:  func(m *Model) bool { return m.chatOff },
		setOff:  func(m *Model, off bool) { m.chatOff = off },
	},
}

func findPanel(name string) *panelDef {
	n := strings.ToLower(strings.TrimSpace(name))
	for i := range panelDefs {
		for _, a := range panelDefs[i].aliases {
			if a == n {
				return &panelDefs[i]
			}
		}
	}
	return nil
}

func (m *Model) setAllPanelsOff(off bool) {
	for i := range panelDefs {
		panelDefs[i].setOff(m, off)
	}
}

// zenPanelNote is the honest refusal in movie mode: zen has no panes to
// toggle (one status line + chat + input), so the overlay never opens there.
const zenPanelNote = "panels: movie mode is one status line + chat + input — ctrl+z leaves movie mode first"

// openPanels opens the interactive F2 / bare-/panel toggle overlay.
func (m Model) openPanels() (Model, tea.Cmd) {
	if m.zen {
		return m.failf("%s", zenPanelNote)
	}
	m.compOpen = false
	m.mode = modePanels
	m.panelCursor = 0
	return m.syncLayout(), nil
}

// panelControls is the honest hotbar control line while modePanels is open.
func (m Model) panelControls() string {
	return "↑/↓ move · space/enter toggle · r reset all · F2/esc close · F1 keys"
}

// panelLines renders the interactive Panels overlay rows.
func (m Model) panelLines() []string {
	out := []string{
		title.Render("PANELS") + dim.Render("  space/enter toggle · r reset all · F2/esc close"),
		"",
	}
	for i, p := range panelDefs {
		mark := "[x]"
		if p.getOff(&m) {
			mark = "[ ]"
		}
		row := fmt.Sprintf("%s %-12s %s", mark, p.label, p.desc)
		if i == m.panelCursor {
			out = append(out, pickCur.Render(" ▸ "+row+" "))
		} else if p.getOff(&m) {
			out = append(out, dim.Render("   "+row))
		} else {
			out = append(out, "   "+row)
		}
	}
	return out
}

// panelKeys handles keyboard input while the interactive Panels overlay is open.
func (m Model) panelKeys(msg tea.KeyMsg) (Model, tea.Cmd) {
	switch msg.String() {
	case "f1":
		return m.openHelp()
	case "ctrl+c":
		return m, tea.Quit
	case "f2", "esc":
		m.mode = modeInput
		return m.syncLayout(), nil
	case "up", "k":
		m.panelCursor = max(0, m.panelCursor-1)
	case "down", "j":
		if m.panelCursor < len(panelDefs)-1 {
			m.panelCursor++
		}
	case " ", "space", "enter":
		if m.panelCursor >= 0 && m.panelCursor < len(panelDefs) {
			p := &panelDefs[m.panelCursor]
			nextOff := !p.getOff(&m)
			p.setOff(&m, nextOff)
			state := "shown"
			if nextOff {
				state = "hidden"
			}
			m = m.logf("> panel %s: %s", p.key, state)
			return m.syncLayout(), nil
		}
	case "r", "a":
		m.setAllPanelsOff(false)
		m = m.logf("> panels: all shown")
		return m.syncLayout(), nil
	}
	return m, nil
}

// runPanelCmd dispatches /panel (and aliases /pane, /panels, /view).
func (m Model) runPanelCmd(arg string) (Model, tea.Cmd) {
	if m.zen { // movie mode owns the whole screen: no pane to hide, say so
		return m.failf("%s", zenPanelNote)
	}
	fields := strings.Fields(arg)
	if len(fields) == 0 {
		return m.openPanels()
	}
	first := strings.ToLower(fields[0])
	switch first {
	case "reset", "all":
		m.setAllPanelsOff(false)
		m = m.logf("> panels: all shown")
		return m.syncLayout(), nil
	case "show", "on", "hide", "off":
		hide := first == "hide" || first == "off"
		if len(fields) < 2 {
			return m.failf("panel %s needs a pane name: now, watchers, queue, system, eq, chat (or all)", first)
		}
		target := strings.ToLower(fields[1])
		if target == "all" {
			m.setAllPanelsOff(hide)
			if hide {
				m = m.logf("> panels: all hidden (press F2 or /panel reset to restore)")
			} else {
				m = m.logf("> panels: all shown")
			}
			return m.syncLayout(), nil
		}
		p := findPanel(target)
		if p == nil {
			return m.failf("unknown panel %q — try: now, watchers, queue, system, eq, chat (or /panel)", fields[1])
		}
		p.setOff(&m, hide)
		state := "shown"
		if hide {
			state = "hidden"
		}
		m = m.logf("> panel %s: %s", p.key, state)
		return m.syncLayout(), nil
	}
	p := findPanel(first)
	if p == nil {
		return m.failf("unknown panel %q — try: now, watchers, queue, system, eq, chat (or /panel)", fields[0])
	}
	nextOff := !p.getOff(&m)
	p.setOff(&m, nextOff)
	state := "shown"
	if nextOff {
		state = "hidden"
	}
	m = m.logf("> panel %s: %s", p.key, state)
	return m.syncLayout(), nil
}
