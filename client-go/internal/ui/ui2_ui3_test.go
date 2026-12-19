package ui

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

func TestUI2LobbyLongTitlePreservesActionsAndUnknownPos(t *testing.T) {
	longTitle := "Very.Long.Film.Title.With.Lots.Of.Release.Tags.2026.1080p.WEB-DL.x264-GROUP.mkv"
	m := New("sen", nil, nil, true, nil)
	m.invite = "http://100.89.11.31:8090"
	m.inviteAlt = "http://192.168.1.181:8090"
	m.st = &sync.UiState{Lobby: &sync.Lobby{Now: longTitle, Pos: nil, Paused: true}}

	for _, w := range []int{60, 80, 100, 120, 160} {
		card := plain(strings.Join(m.lobbyLines(w), "\n"))
		if !strings.Contains(card, "enter resume") || !strings.Contains(card, "/play") {
			t.Fatalf("w=%d: lobby card clipped actions:\n%s", w, card)
		}
		if w >= 80 && !strings.Contains(card, "/play pick another") {
			t.Fatalf("w=%d: lobby card clipped /play pick another:\n%s", w, card)
		}
		if !strings.Contains(card, "unknown") || strings.Contains(card, "0:00") {
			t.Fatalf("w=%d: missing lobby position must say unknown (not 0:00):\n%s", w, card)
		}
		if strings.Contains(card, "192.168.1.181") {
			t.Fatalf("w=%d: lobby card should present only primary address:\n%s", w, card)
		}
	}

	// Idle-with-history distinguishes itself from truly empty, and empty chat
	// does not repeat the invite URL while the lobby card already shows it.
	m = upd(t, m, tea.WindowSizeMsg{Width: 100, Height: 24})
	m = upd(t, m, resizeSettleMsg{})
	v := plain(m.View())
	if !strings.Contains(v, "idle (last watched ready)") {
		t.Fatalf("lobby frame should distinguish idle-with-history:\n%s", v)
	}
	if n := strings.Count(v, "100.89.11.31:8090"); n != 1 {
		t.Fatalf("lobby frame repeated primary invite %d times, want 1:\n%s", n, v)
	}
}

func TestUI2SharedStatusHierarchyAcrossModes(t *testing.T) {
	pos := 42.0
	for _, tc := range []struct {
		name  string
		setup func(m Model) Model
		want  string
	}{
		{
			name: "stale",
			setup: func(m Model) Model {
				return upd(t, m, sync.UiState{Pos: &pos, Drift: 0.2, Cache: 12, Volume: 80, Sub: "en", Room: true, Stale: true})
			},
			want: "⚠ no room heartbeat",
		},
		{
			name: "reconnecting",
			setup: func(m Model) Model {
				m = upd(t, m, sync.UiState{Pos: &pos, Drift: 0.2, Room: true})
				return upd(t, m, ReconnectingMsg{Note: "> lost", Try: 2, Delay: 5})
			},
			want: "⚠ retry 2 (5s)",
		},
		{
			name: "lost",
			setup: func(m Model) Model {
				m = upd(t, m, sync.UiState{Pos: &pos, Drift: 0.2, Room: true})
				return upd(t, m, StreamClosedMsg{})
			},
			want: "⚠ lost",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Compact dashboard (100x20)
			md := New("bo", nil, nil, false, nil)
			md.now, md.duration = "movie.mkv", 600
			md = upd(t, md, tea.WindowSizeMsg{Width: 100, Height: 20})
			md = upd(t, md, resizeSettleMsg{})
			md = tc.setup(md)
			vd := plain(md.View())
			if !strings.Contains(vd, tc.want) {
				t.Fatalf("dashboard 100x20 missing %q:\n%s", tc.want, vd)
			}
			if strings.Contains(vd, "+0.2s") {
				t.Fatalf("dashboard showed stale drift +0.2s while %s:\n%s", tc.name, vd)
			}

			// 2. Stacked (80x24)
			ms := New("bo", nil, nil, false, nil)
			ms.now, ms.duration = "movie.mkv", 600
			ms = upd(t, ms, tea.WindowSizeMsg{Width: 80, Height: 24})
			ms = upd(t, ms, resizeSettleMsg{})
			ms = tc.setup(ms)
			vs := plain(ms.View())
			if !strings.Contains(vs, tc.want) {
				t.Fatalf("stacked 80x24 missing %q:\n%s", tc.want, vs)
			}
			if strings.Contains(vs, "+0.2s") {
				t.Fatalf("stacked showed stale drift +0.2s while %s:\n%s", tc.name, vs)
			}

			// 3. Movie mode (80x24 zen)
			mz := upd(t, ms, tea.KeyMsg{Type: tea.KeyCtrlZ})
			vz := plain(mz.View())
			if !strings.Contains(vz, tc.want) {
				t.Fatalf("movie mode 80x24 missing %q:\n%s", tc.want, vz)
			}
			if strings.Contains(vz, "+0.2s") {
				t.Fatalf("movie mode showed stale drift +0.2s while %s:\n%s", tc.name, vz)
			}
		})
	}
}

func TestUI3PickerStatesRetryFilterAndSubCompletion(t *testing.T) {
	m := New("ada", nil, nil, false, nil)
	m = upd(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = upd(t, m, resizeSettleMsg{})

	// Loading state
	m, _ = updCmd(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if v := plain(m.View()); !strings.Contains(v, "loading files…") {
		t.Fatalf("picker did not show explicit loading state:\n%s", v)
	}

	// Error state + retry with 'r'
	m = upd(t, m, filesMsg{err: errors.New("connection refused")})
	if v := plain(m.View()); !strings.Contains(v, "could not load files: connection refused") || !strings.Contains(v, "press r to retry") {
		t.Fatalf("picker did not show error/retry state:\n%s", v)
	}
	m, cmdRetry := updCmd(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	if cmdRetry == nil || !m.pickLoading || m.pickErr != "" {
		t.Fatalf("r in picker did not retry (cmd=%v loading=%v err=%q)", cmdRetry != nil, m.pickLoading, m.pickErr)
	}

	// Empty state
	m = upd(t, m, filesMsg{files: nil})
	if v := plain(m.View()); !strings.Contains(v, "no videos on server") {
		t.Fatalf("picker did not show explicit empty state:\n%s", v)
	}

	// Ready + local filename filter
	m = upd(t, m, filesMsg{files: []string{"Alpha.mkv", "Fleabag.S01E01.mkv", "Fleabag.S01E02.mkv"}})
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	for _, r := range "s01e02" {
		m = upd(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if len(m.pickItems) != 1 || m.pickItems[0] != "Fleabag.S01E02.mkv" {
		t.Fatalf("picker filter failed: items=%v", m.pickItems)
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyEnter}) // confirm filter, stay in picker
	if m.mode != modePick || m.pickFiltering || len(m.pickItems) != 1 {
		t.Fatalf("enter in filter mode wrong: mode=%v filtering=%v items=%v", m.mode, m.pickFiltering, m.pickItems)
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyEsc}) // first esc clears filter
	if m.mode != modePick || len(m.pickItems) != 3 {
		t.Fatalf("esc did not clear filter: mode=%v items=%v", m.mode, m.pickItems)
	}
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyEsc}) // second esc closes picker
	if m.mode != modeInput {
		t.Fatalf("second esc did not close picker: mode=%v", m.mode)
	}

	// /inv completion includes /invite, and /sub completes cached subs
	m.input.SetValue("/inv")
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.input.Value() != "/invite " {
		t.Fatalf("/inv + Tab = %q, want \"/invite \"", m.input.Value())
	}
	m.now = "Fleabag.S01E01.mkv"
	m = upd(t, m, subMsg{video: "Fleabag.S01E01.mkv", subs: []string{"Fleabag.S01E01.en.srt"}})
	m.input.SetValue("/sub ")
	m = upd(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.input.Value() != "/sub Fleabag.S01E01.en.srt " {
		t.Fatalf("/sub + Tab = %q", m.input.Value())
	}
}

func TestUI3LosslessChatWrapAndUnicodeRails(t *testing.T) {
	const suffix = "UNIQUE_SUFFIX"
	longURL := "https://example.com/very/long/unbroken/path/segment/" + strings.Repeat("a", 60) + "/" + suffix
	unicodeToken := "日本語テスト" + strings.Repeat("あ", 30) + suffix

	m := joined(New("ada", nil, nil, false, nil), "bo")
	m = upd(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = upd(t, m, resizeSettleMsg{})
	m = hear(m, "bo", longURL)
	m = say(m, unicodeToken)

	lines := m.renderChatLinesAt(60)
	var rendered strings.Builder
	for i, l := range lines {
		if w := lipgloss.Width(l); w > 60 {
			t.Fatalf("row %d exceeds width 60 (%d): %q", i, w, l)
		}
		rendered.WriteString(text(l))
	}
	got := rendered.String()
	if !strings.Contains(got, longURL) {
		t.Fatalf("long URL lost characters in chat wrap:\nwant: %s\ngot:  %s", longURL, got)
	}
	if !strings.Contains(got, unicodeToken) {
		t.Fatalf("unicode token lost characters in chat wrap:\nwant: %s\ngot:  %s", unicodeToken, got)
	}
}

func TestUI3ActionFeedbackAndDuplicateEnqueueGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	api := room.New(srv.URL, "u1")
	m := New("ada", api, nil, true, nil)
	m.files = []string{"a.mkv"}

	// First /queue starts queuing and blocks duplicate while in-flight
	m.input.SetValue("/queue a.mkv")
	m, cmd1 := updCmd(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd1 == nil || !contains(logTexts(m.log), "> queuing a.mkv…") {
		t.Fatalf("first /queue did not enter pending state: log=%v", logTexts(m.log))
	}
	m.input.SetValue("/queue a.mkv")
	m, cmd2 := updCmd(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd2 != nil || !strings.Contains(m.lastErr, "already being queued") {
		t.Fatalf("duplicate in-flight /queue was not guarded: cmd=%v err=%q", cmd2 != nil, m.lastErr)
	}

	// Executing cmd1 surfaces failure and clears pending guard
	m = upd(t, m, cmd1())
	if !strings.Contains(m.lastErr, "queue a.mkv failed") || m.pendingQueue["a.mkv"] {
		t.Fatalf("enqueue failure not surfaced or guard stuck: err=%q pending=%v", m.lastErr, m.pendingQueue)
	}

	// Chat failure names the unsent message preview
	m.input.SetValue("hello world")
	m, chatCmd := updCmd(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	m = upd(t, m, chatCmd())
	if !strings.Contains(m.lastErr, `send "hello world" failed`) {
		t.Fatalf("chat failure did not name the unsent message: %q", m.lastErr)
	}
}
