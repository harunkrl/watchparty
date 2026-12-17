package ui

import (
	"math"
	stdsync "sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

// recPlayer records what the engine asked mpv to do.
type recPlayer struct {
	mu       stdsync.Mutex // F11: restore actuations arrive from the tell worker AFTER a test's reads (a failed post can land late) — recorders must lock
	pauses   []bool
	seeks    []float64
	vols     []float64 // F5 local volume nudges
	mutes    int       // F5 mute toggles
	subAdds  []float64 // v1.8.0 local subtitle-timing nudges
	subSets  []float64 // v1.8.0 absolute sub-delay sets
	hints    int       // v1.8.0 sub-delay OSD hint asks (the template is mpv's to expand)
	pos      float64
	hasPos   bool
	subNames []string // F10 C4: /sub attach asks (the tell lane owns the write)
	mpvOsd   []string // F10 C6: OSD texts that rode an ACTION tell (volume)
}

func (p *recPlayer) Load(string) error { return nil }
func (p *recPlayer) SetPause(v bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pauses = append(p.pauses, v)
	return nil
}

// pausesSnapshot is the race-safe read for tests whose engine has a
// background post worker (a failed post's restore actuation lands late).
func (p *recPlayer) pausesSnapshot() []bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bool(nil), p.pauses...)
}
func (p *recPlayer) Seek(t float64) error { p.seeks = append(p.seeks, t); return nil }
func (p *recPlayer) Speed(float64) error  { return nil }
func (p *recPlayer) ShowText(s string, ms int) error {
	p.mpvOsd = append(p.mpvOsd, s)
	return nil
}
func (p *recPlayer) ShowSubDelayHint() error { p.hints++; return nil }
func (p *recPlayer) SetVolume(delta float64) error {
	p.vols = append(p.vols, delta)
	return nil
}
func (p *recPlayer) ToggleMute() error    { p.mutes++; return nil }
func (p *recPlayer) Pos() (float64, bool) { return p.pos, p.hasPos }

// waitTells waits for the engine's F8 tell worker to execute everything
// queued so far: the UI never waits on the pipe (the F8 law), so the
// tests asserting on the recPlayer call log are the ones that wait.
func waitTells(t *testing.T, e *sync.Engine) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !e.TellsIdle() {
		if time.Now().After(deadline) {
			t.Fatalf("tells never drained")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
func (p *recPlayer) StartLoad(string) (string, error)   { return "", nil }
func (p *recPlayer) WaitLive(string, time.Time) bool    { return true }
func (p *recPlayer) AttachSubs(string, time.Time) error { return nil }

// W1: on Windows bubbletea delivers ctrl+space as a NUL rune (KeyRunes),
// not as "ctrl+@" — the room play/pause hotkey must work for both, and
// the NUL must not land in the chat input.
func TestNulRuneTogglesPause(t *testing.T) {
	pl := &recPlayer{}
	e := &sync.Engine{
		Master: true, ID: "ada-1", Player: pl,
		Clock: sync.RealClock{},
		Post:  func(room.Event) error { return nil },
	}
	m := New("ada", nil, nil, true, e)
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{0}})
	waitTells(t, e)
	if len(pl.pauses) != 1 || !pl.pauses[0] {
		t.Fatalf("ctrl+space (NUL) did not toggle the room: pauses=%v", pl.pauses)
	}
	if v := m.input.Value(); v != "" {
		t.Fatalf("the NUL leaked into the chat input: %q", v)
	}
}

// G1: the clickable bar must move the CLICKER's own player too — the
// server never echoes a poster's own event back, so a POST-only click
// does nothing for the master and snaps back for a follower.
func TestBarClickSeeksTheLocalPlayer(t *testing.T) {
	pl := &recPlayer{}
	posted := make(chan room.Event, 4)
	e := &sync.Engine{
		Master: true, ID: "ada-1", Player: pl,
		Clock: sync.RealClock{},
		Post:  func(ev room.Event) error { posted <- ev; return nil },
	}
	m := New("ada", nil, nil, true, e)
	pos := 10.0
	m.duration = 100
	m.st = &sync.UiState{Pos: &pos}
	elapsed, total := clockStr(pos), clockStr(m.duration)
	left := 3 + lipgloss.Width(elapsed)
	barW := max(8, m.contentWidth()-lipgloss.Width(elapsed)-lipgloss.Width(total)-4)
	// the stacked layout draws the bar on row 3, starting after border+pad+elapsed+space
	m.barClick(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: left + barW/2, Y: 3})
	waitTells(t, e)
	if len(pl.seeks) != 1 {
		t.Fatalf("the click did not seek the local player: %v", pl.seeks)
	}
	if pl.seeks[0] < 49 || pl.seeks[0] > 51 {
		t.Fatalf("the click seeked to %v, want ~50 (half of 100s)", pl.seeks[0])
	}
	if ev := waitPost(t, posted); ev.Type != "seek" {
		t.Fatalf("the click did not tell the room: %+v", ev)
	}
}

// A5 W7: the dashboard bar click must land on the cell it points at. The
// bar starts after the elapsed label AND the space that follows it — the
// arithmetic was one column short (the comment claimed otherwise).
func TestDashBarClickMapsToTheClickedCell(t *testing.T) {
	pl := &recPlayer{}
	posted := make(chan room.Event, 4)
	e := &sync.Engine{
		Master: true, ID: "ada-1", Player: pl,
		Clock: sync.RealClock{},
		Post:  func(ev room.Event) error { posted <- ev; return nil },
	}
	m := New("ada", nil, nil, true, e)
	m.width, m.height = 120, 40 // the dashboard layout
	pos := 10.0
	m.duration = 100
	m.st = &sync.UiState{Pos: &pos}
	elapsed, total := clockStr(pos), clockStr(m.duration)
	left := 3 + lipgloss.Width(elapsed) // col 0 border + col 1 pad + elapsed + space
	barW := max(8, m.width-4-lipgloss.Width(elapsed)-lipgloss.Width(total)-4)
	x := left + barW/2
	m.dashBarClick(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: x, Y: 5})
	waitTells(t, e)
	if len(pl.seeks) != 1 {
		t.Fatalf("the click did not seek the local player: %v", pl.seeks)
	}
	want := float64(x-left) / float64(barW) * m.duration
	if math.Abs(pl.seeks[0]-want) > 0.5 {
		t.Fatalf("the click seeked to %v, want ~%v (the bar mapping is off by a column)", pl.seeks[0], want)
	}
}
