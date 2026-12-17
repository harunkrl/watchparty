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
// stdin EOF). Concurrent writes to out are serialized and the room-event
// goroutine is joined before Run returns.
func Run(nick string, api *room.Client, player *mpv.Player, engine *sync.Engine, roomCh <-chan room.Event, in io.Reader, out io.Writer) error {
	w := &lockedWriter{w: out}
	fmt.Fprintln(w, cmd.Usage)
	st := &headlessState{} // L1b G4 + bare queue listing
	stop := make(chan struct{})
	roomDone := make(chan struct{})
	handleRoom := func(ev room.Event) {
		switch ev.Type {
		case "hello":
			st.setInvite(ev.Invite, ev.InviteAlt) // stored before the line prints (§6 parity)
			st.setQueue(ev.Queue)
			if line := st.inviteLine(); line != "" {
				fmt.Fprintln(w, ">", line)
			}
		case "queue":
			st.setQueue(ev.Queue)
		}
		if line := RenderEvent(ev, nick); line != "" {
			fmt.Fprintln(w, line)
		}
		engine.OnRoom(ev)
	}
	go func() { // room events -> log + engine (TUI dispatcher parity)
		defer close(roomDone)
		for {
			select {
			case ev, ok := <-roomCh:
				if !ok {
					return
				}
				handleRoom(ev)
			case <-stop:
				// drain any already-buffered events before stopping so
				// short-lived / closed-stdin runs do not drop queued prints
				for {
					select {
					case ev, ok := <-roomCh:
						if !ok {
							return
						}
						handleRoom(ev)
					default:
						return
					}
				}
			}
		}
	}()
	defer func() {
		close(stop)
		<-roomDone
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
				fmt.Fprintf(w, "> chat too long (max %d chars)\n", cmd.ChatMaxLen)
				continue
			}
			fmt.Fprintf(w, "[%s] %s\n", nick, line) // local echo
			report(w, api.Post(room.Event{Type: "chat", Nick: nick, Text: line}))
			continue
		}
		c, err := cmd.Parse(line)
		if err != nil {
			fmt.Fprintln(w, ">", err)
			continue
		}
		switch c.Kind {
		case cmd.Quit:
			return nil
		case cmd.Help:
			fmt.Fprintln(w, ">", cmd.Usage)
		case cmd.Chat:
			fmt.Fprintf(w, "[%s] %s\n", nick, c.Arg) // local echo
			report(w, api.Post(room.Event{Type: "chat", Nick: nick, Text: c.Arg}))
		case cmd.List, cmd.Pick: // headless has no cursor UI; pick falls back to list
			files, err := api.Files()
			if err != nil {
				fmt.Fprintln(w, "> err:", err)
				continue
			}
			for _, f := range files {
				fmt.Fprintln(w, "  "+f)
			}
		case cmd.Play:
			fmt.Fprintf(w, "> playing %s\n", c.Arg) // client.py parity
			if engine != nil && engine.Player != nil {
				if err := engine.Play(c.Arg); err != nil {
					fmt.Fprintln(w, "> err:", err)
				}
				continue
			}
			if _, err := player.StartLoad(c.Arg); err != nil {
				fmt.Fprintln(w, "> err:", err)
				continue
			}
			if engine != nil {
				engine.OwnLoad(c.Arg)
			}
			report(w, api.Post(room.Event{Type: "load", Name: c.Arg}))
		case cmd.Queue:
			if c.Arg == "" {
				fmt.Fprintf(w, "> queue: %s\n", queueStr(st.queue()))
				continue
			}
			report(w, api.Post(room.Event{Type: "enqueue", Name: c.Arg}))
		case cmd.Skip:
			report(w, api.Post(room.Event{Type: "skip"}))
		case cmd.Invite: // L1b G4 (#86c): honest output — the visible refusal
			// law applies to the harness too; never a silent no-op
			if line := st.inviteLine(); line != "" {
				fmt.Fprintln(w, ">", line)
			} else {
				fmt.Fprintln(w, "> no invite address yet — waiting for the server hello")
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

// lockedWriter serializes concurrent writes from the stdin loop and the
// room-event goroutine so plain io.Writers (and os.Stdout) never race or
// interleave mid-line.
type lockedWriter struct {
	mu stdsync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// headlessState holds the room metadata shared between the room-event
// goroutine and the stdin command loop (invite address + queue snapshot).
type headlessState struct {
	mu   stdsync.Mutex
	main string
	alt  string
	q    []string
}

func (s *headlessState) setInvite(main, alt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.main, s.alt = main, alt
}

func (s *headlessState) inviteLine() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return inviteLine(s.main, s.alt)
}

func (s *headlessState) setQueue(q []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.q = append([]string(nil), q...)
}

func (s *headlessState) queue() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.q...)
}
