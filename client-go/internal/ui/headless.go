// Headless adapter: the same engine wiring as the TUI with plain
// stdin/stdout I/O — pause_sync.mjs drives this (client.py parity).
package ui

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	stdsync "sync"
	"unicode/utf8"

	"watchparty/client-go/internal/cmd"
	"watchparty/client-go/internal/mpv"
	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
)

// Run reads commands from in until EOF (Ctrl+D) or "quit", printing room
// events to out while feeding the sync engine (plan H: headless exits on
// stdin EOF).
func Run(nick string, api *room.Client, player *mpv.Player, engine *sync.Engine, roomCh <-chan room.Event, in io.Reader, out io.Writer) error {
	fmt.Fprintln(out, cmd.Usage)
	inv := &inviteStore{} // L1b G4: /invite must answer honestly, never silent
	go func() {           // room events -> log + engine (TUI dispatcher parity)
		for ev := range roomCh {
			if ev.Type == "hello" {
				inv.set(ev.Invite, ev.InviteAlt) // stored before the line prints (§6 parity)
				if line := inv.line(); line != "" {
					fmt.Fprintln(out, ">", line)
				}
			}
			if line := RenderEvent(ev, nick); line != "" {
				fmt.Fprintln(out, line)
			}
			engine.OnRoom(ev)
		}
	}()
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if !cmd.IsCommand(line) {
			// bare text is chat: the headless adapter is verb-first, so
			// anything that is not a known verb goes to the room as chat
			if utf8.RuneCountInString(line) > cmd.ChatMaxLen {
				fmt.Fprintf(out, "> chat too long (max %d chars)\n", cmd.ChatMaxLen)
				continue
			}
			fmt.Fprintf(out, "[%s] %s\n", nick, line) // local echo
			report(out, api.Post(room.Event{Type: "chat", Nick: nick, Text: line}))
			continue
		}
		c, err := cmd.Parse(line)
		if err != nil {
			fmt.Fprintln(out, ">", err)
			continue
		}
		switch c.Kind {
		case cmd.Quit:
			return nil
		case cmd.Help:
			fmt.Fprintln(out, ">", cmd.Usage)
		case cmd.Chat:
			fmt.Fprintf(out, "[%s] %s\n", nick, c.Arg) // local echo
			report(out, api.Post(room.Event{Type: "chat", Nick: nick, Text: c.Arg}))
		case cmd.List, cmd.Pick: // headless has no cursor UI; pick falls back to list
			files, err := api.Files()
			if err != nil {
				fmt.Fprintln(out, "> err:", err)
				continue
			}
			for _, f := range files {
				fmt.Fprintln(out, "  "+f)
			}
		case cmd.Play:
			fmt.Fprintf(out, "> playing %s\n", c.Arg) // client.py parity
			if _, err := player.StartLoad(c.Arg); err != nil {
				fmt.Fprintln(out, "> err:", err)
				continue
			}
			// F1: the sidecar attach is the ENGINE's job (the poll hook
			// attaches it as soon as the file is live) — the headless
			// private WaitLive+AttachSubs goroutine is gone: it attached
			// nothing when the file went live late, and it could attach
			// twice.
			engine.OwnLoad(c.Arg) // our own load never echoes back; the engine must know (F3)
			report(out, api.Post(room.Event{Type: "load", Name: c.Arg}))
		case cmd.Queue:
			report(out, api.Post(room.Event{Type: "enqueue", Name: c.Arg}))
		case cmd.Skip:
			report(out, api.Post(room.Event{Type: "skip"}))
		case cmd.Invite: // L1b G4 (#86c): honest output — the visible refusal
			// law applies to the harness too; never a silent no-op
			if line := inv.line(); line != "" {
				fmt.Fprintln(out, ">", line)
			} else {
				fmt.Fprintln(out, "> no invite address yet — waiting for the server hello")
			}
		}
	}
	return sc.Err() // nil on EOF: clean exit like client.py's for-loop end
}

func report(out io.Writer, err error) {
	if err != nil {
		fmt.Fprintln(out, "> err:", err)
	}
}

// inviteStore is the headless invite holder (L1b G4): the room-event
// goroutine writes on hello, the input loop reads for /invite.
type inviteStore struct {
	mu   stdsync.Mutex
	main string
	alt  string
}

func (s *inviteStore) set(main, alt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.main, s.alt = main, alt
}

func (s *inviteStore) line() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return inviteLine(s.main, s.alt)
}
