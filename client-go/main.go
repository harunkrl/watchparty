// watchparty go client — entry point.
// M4: reconnect backoff, drift status, picker. 4-channel wiring (E1).
package main

import (
	"bufio"
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"

	tea "github.com/charmbracelet/bubbletea"

	"watchparty/client-go/internal/mpv"
	"watchparty/client-go/internal/room"
	"watchparty/client-go/internal/sync"
	"watchparty/client-go/internal/ui"
)

const usage = "usage: watchparty [--name nick] [--master] [--headless] <server-url>   e.g. watchparty --name ada http://100.101.102.103:8090"

// backoff is the plan's frozen curve: min(30, 3 * 2^min(attempt,4)).
func backoff(attempt int) int {
	d := 3
	for i := 0; i < attempt && i < 4; i++ {
		d *= 2
	}
	if d > 30 {
		d = 30
	}
	return d
}

// maxBackoff is the plan's cap: the reconnect delay never grows past it.
const maxBackoff = 30 * time.Second

// drainBudget bounds the quit-time flush of the queued posts: the last
// pause/seek must reach the room, but a hung network must not keep the
// program alive (the master ruling: DRAIN).
const drainBudget = 2 * time.Second

// backoffDelay is the frozen curve plus a ±20% jitter (G2): when the
// server goes down, every client must not come back in the same second —
// a thundering herd re-runs the same request against the same server.
// The jitter never pushes the delay past the plan's cap, so the bound
// impact stays inside the frozen curve.
//
// shortcut: the jitter breaks the curve's monotonicity on purpose (a
// later step may be shorter than the one before). Revisit only if a
// strictly monotonic curve is ever needed.
func backoffDelay(attempt int, r *rand.Rand) time.Duration {
	d := time.Duration(backoff(attempt)) * time.Second
	span := d / 5 // ±20%
	d += time.Duration(r.Int63n(int64(2*span)+1)) - span
	if d > maxBackoff {
		d = maxBackoff
	}
	if d < time.Second {
		d = time.Second
	}
	return d
}

func main() {
	setConsoleUTF8() // the console must speak UTF-8 (Windows): box drawing, Turkish nicks
	name := flag.String("name", defaultNick(), "nickname shown to the room")
	master := flag.Bool("master", false, "run on the host side; this player is the clock authority")
	headless := flag.Bool("headless", false, "stdin/stdout mode (test harness)")
	ver := flag.Bool("version", false, "print build version (git commit) and exit")
	flag.Parse()
	if *ver {
		fmt.Println("watchparty", buildVersion())
		return
	}
	args := flag.Args()
	var base string
	// the friend flow runs in a console window that closes with the
	// process: its errors must be read, so they wait for a keypress.
	friendFlow := len(args) == 0 && flag.NFlag() == 0 && !*headless
	if friendFlow {
		// friend flow (plan section 0): unzip, double-click, answer, watch
		last := loadLastServer()
		base = askURL(last.URL)
		*name = askNick(*name, last.Nick)
		// the address is remembered only after it worked (see the hello)
	} else {
		if len(args) != 1 { // url-first ordering would silently drop later flags
			fmt.Fprintln(os.Stderr, usage)
			if usageExitHold(len(args), flag.NFlag(), *headless) {
				waitForEnter() // the console closes with the process: let the user read it
			}
			os.Exit(2)
		}
		base = args[0]
		if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(2)
		}
	}

	*name = sanitizeNick(*name)
	// higher-entropy client id: nick-<8hex> (B7) avoids 1/9000 birthday collisions
	id := newClientID(*name)
	api := room.New(base, id)
	player, err := mpv.Start(base, strings.Fields(os.Getenv("WATCHPARTY_MPV")))
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		if friendFlow {
			waitForEnter()
		}
		os.Exit(1)
	}

	chRoom := make(chan room.Event, 16) // SSE -> dispatcher/engine + ui
	chMpv := make(chan mpv.State, 8)    // mpv poller -> sync engine
	chUi := make(chan sync.UiState, 8)  // sync -> ui status bar
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The signal path is SEPARATE from the context. With
	// signal.NotifyContext the clean shutdown's cancel() looked like a
	// signal: the goroutine below woke up and its os.Exit(1) usually won
	// the race -> clean runs exited 1 and the friend-flow notice was
	// skipped (A5 W1). Now only a REAL signal reaches the goroutine, and
	// the exit gate keeps a late signal from stealing the clean exit.
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigc)
	gate := &exitGate{}
	var prog atomic.Pointer[tea.Program]
	var sigExited atomic.Bool
	// The engine exists before the signal goroutine: every exit path must
	// be able to flush the queued posts (the master ruling: DRAIN).
	engine := &sync.Engine{
		Master: *master,
		ID:     id,
		Player: player,
		Post:   func(ev room.Event) error { return api.Post(ev) },
		Clock:  sync.RealClock{},
		Ui:     chUi,
	}
	go func() { // SIGTERM while headless blocks in the stdin scanner:
		// without this the client dies and leaves its mpv orphaned (153 of
		// them piled up on the test box in one day)
		first := <-sigc
		if swallowSignal(gate.cleanOwnsExit(), first) {
			// The clean shutdown owns the exit: the friend-flow notice
			// must be printed and read. The first ctrl+c is swallowed, the
			// next signal wins.
			<-sigc
		}
		sigExited.Store(true)
		if tp := prog.Load(); tp != nil {
			// restore alt-screen / raw mode / mouse reporting before exiting
			tp.Kill()
			done := make(chan struct{})
			go func() {
				tp.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
				_ = tp.ReleaseTerminal()
			}
		}
		// F7: the signal path is an exit path too — the verdict goes to
		// stderr like the other two (the TUI frame dies with the process)
		reportPostLost(os.Stderr, engine.Drain(drainBudget)) // the last action must reach the room
		player.Close()
		engine.Close()
		os.Exit(1)
	}()

	var mpvExited atomic.Bool
	var p *tea.Program
	var headlessOut io.Writer
	if *headless {
		headlessOut = &syncWriter{w: os.Stdout}
		// A6: headless engine logs ride the same non-blocking logPump as the
		// TUI so a stalled stdout pipe can never block engine.mu.
		pump := newLogPump(func(line string) { fmt.Fprintln(headlessOut, line) })
		go pump.drain()
		engine.Logf = pump.logf
	} else {
		// engine logs must go through the program: writing to stderr while
		// the bubbletea renderer owns the screen corrupts the frame
		p = tea.NewProgram(ui.New(*name, api, player, *master, engine), // set before goroutines: they Send on it
			tea.WithAltScreen(),       // the dashboard owns the full viewport: the header can never scroll off
			tea.WithMouseCellMotion()) // wheel scrolls chat; clicks on the bar seek
		engine.Logf = programLogger(p)
	}
	// the player's diagnostics go the same way: stderr would corrupt the frame
	player.SetLogf(engine.Logf)

	go player.Poll(ctx, sync.PollSecs*time.Second, chMpv)
	go func() { // pushed mpv events -> instant discrete posts (master only)
		for ev := range player.Events() {
			engine.OnMpvEvent(ev.Name)
		}
	}()
	go func() {
		for {
			var st mpv.State
			select {
			case <-ctx.Done():
				return
			case st = <-chMpv:
			}
			if ctx.Err() != nil {
				return
			}
			if st.Exited {
				mpvExited.Store(true)
				if *headless {
					fmt.Fprintln(os.Stderr, "> mpv exited or stopped talking - restart the client")
					gate.beginClean() // this path owns the exit from here
					reportPostLost(os.Stderr, engine.Drain(drainBudget))
					cancel()
					player.Close()
					engine.Close()
					os.Exit(1)
				}
				p.Send(ui.MpvExitedMsg{})
				return
			}
			engine.OnMpvp(st)
		}
	}()

	go func() { // SSE with reconnect backoff (client.py sse_loop parity)
		attempt := 0
		rnd := rand.New(rand.NewSource(time.Now().UnixNano())) // G2: the jitter is seeded per run
		for {
			err := api.Stream(ctx, *name, chRoom, func() { attempt = 0 })
			if ctx.Err() != nil {
				break
			}
			delay := backoffDelay(attempt, rnd)
			attempt++
			secs := int(delay.Round(time.Second).Seconds())
			note := fmt.Sprintf("> [conn] lost (%v), retrying in %ds", err, secs)
			if *headless {
				fmt.Fprintln(headlessOut, note)
			} else {
				p.Send(ui.ReconnectingMsg{Note: note, Try: attempt, Delay: secs})
			}
			select {
			case <-ctx.Done():
			case <-time.After(delay):
			}
		}
		close(chRoom)
	}()

	if *headless {
		err := ui.Run(*name, api, player, engine, chRoom, os.Stdin, headlessOut)
		gate.beginClean()
		reportPostLost(os.Stderr, engine.Drain(drainBudget)) // the last action must reach the room
		cancel()
		player.Close()
		engine.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		if mpvExited.Load() {
			os.Exit(1)
		}
		return
	}

	go func() { // chUi -> status bar (drift)
		for {
			select {
			case <-ctx.Done():
				return
			case st := <-chUi:
				p.Send(st)
			}
		}
	}()
	go func() { // dispatcher: one chRoom consumer fans out to ui + engine
		saved := false
		for ev := range chRoom {
			p.Send(ev) // ui first: stays live while OnRoom blocks on loadfile (tea.Program.Send is goroutine-safe)
			engine.OnRoom(ev)
			if ev.Type == "hello" && !saved {
				// the server answered: the address works, remember it
				saved = true
				if err := saveLastServer(base, *name); err != nil {
					p.Send(ui.EngineLogMsg{Line: "> could not remember the server: " + err.Error()})
				}
			}
		}
		p.Send(ui.StreamClosedMsg{})
	}()

	prog.Store(p)
	if _, err := p.Run(); err != nil {
		if sigExited.Load() {
			// signal goroutine owns terminal restore, drain, reap and exit
			select {}
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		gate.beginClean() // this path owns the exit from here
		reportPostLost(os.Stderr, engine.Drain(drainBudget))
		cancel()
		player.Close()
		engine.Close()
		if friendFlow {
			waitForEnter()
		}
		os.Exit(1)
	}
	gate.beginClean()                                    // from here on the clean path owns the exit
	reportPostLost(os.Stderr, engine.Drain(drainBudget)) // the last action must reach the room
	cancel()                                             // risk H: cancel ctx first, ...
	player.Close()                                       // ...then reap mpv (TERM -> 2s -> Kill, risk C)
	engine.Close()
	if note := mpvExitNotice(friendFlow, mpvExited.Load()); note != "" {
		// the console closes with the process: the reason must be read
		fmt.Fprintln(os.Stderr, note)
		waitForEnter()
	}
	if mpvExited.Load() {
		os.Exit(1) // python parity: mpv-exited clients exit nonzero
	}
}

// reportPostLost is the quit-time verdict for the human: after the TUI
// has ended, tea drops post-Run sends (measured 481ns — m2-01), so the
// logPump's "post: N event(s) lost" line never reaches the TUI user. The
// verdict goes to stderr, where the user still is, like the friend-flow
// notice. w is os.Stderr in production, a buffer in the pin.
func reportPostLost(w io.Writer, delivered bool) {
	if !delivered {
		fmt.Fprintln(w, "> post lost — the room did not answer")
	}
}

// mpvExitNotice is the reason the client is closing, in the friend flow.
// The console window closes with the process: a message that is not
// printed is lost, and "mpv exited" is the one the friend must read.
func mpvExitNotice(friendFlow, mpvExited bool) string {
	if !friendFlow || !mpvExited {
		return ""
	}
	return "mpv exited or stopped talking - restart the client"
}

// usageExitHold: a double-clicked console closes with the process, so
// the usage hint waits for a keypress there; terminal / --headless /
// flagged invocations must never block waiting for Enter.
func usageExitHold(argc, nflag int, headless bool) bool {
	return argc == 0 && nflag == 0 && !headless
}

// maxNickRunes matches server.js clean(nick, 32) so a long CLI --name
// cannot inflate /events id past the server's 128-char cap.
const maxNickRunes = 32

// sanitizeNick strips ASCII control chars (incl. CR/LF/ESC/BEL), trims
// surrounding whitespace, and caps length to maxNickRunes so a CLI --name
// cannot corrupt last-server.txt, inject escapes, or trip /events id limits.
func sanitizeNick(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	trimmed := strings.TrimSpace(b.String())
	if runes := []rune(trimmed); len(runes) > maxNickRunes {
		return string(runes[:maxNickRunes])
	}
	return trimmed
}

// newClientID builds a high-entropy client id ("<nick>-<8hex>") using
// crypto/rand, falling back to math/rand if crypto/rand fails.
func newClientID(nick string) string {
	var b [4]byte
	if _, err := crand.Read(b[:]); err == nil {
		return fmt.Sprintf("%s-%s", nick, hex.EncodeToString(b[:]))
	}
	return fmt.Sprintf("%s-%08x", nick, rand.Uint32())
}

// syncWriter serializes concurrent writes to headless stdout across the
// input loop, room-event printer, reconnect loop, and logPump drainer.
type syncWriter struct {
	mu stdsync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func defaultNick() string {
	if n := os.Getenv("USER"); n != "" {
		return n
	}
	return os.Getenv("USERNAME")
}

// stdinReader is shared across all friend-flow prompts (askLine /
// waitForEnter) so buffered or pasted multi-line input is never lost.
var stdinReader = bufio.NewReader(os.Stdin)

// readPromptLine prints a prompt and reads one line from r.
func readPromptLine(r *bufio.Reader, out io.Writer, prompt string) (string, bool) {
	fmt.Fprint(out, prompt)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return "", false
	}
	return strings.TrimSpace(line), true
}

// askLine prints a prompt and reads one stdin line (friend onboarding).
func askLine(prompt string) string {
	line, ok := readPromptLine(stdinReader, os.Stdout, prompt)
	if !ok {
		fmt.Fprintln(os.Stderr, "\nno input — exiting")
		waitForEnter()
		os.Exit(2)
	}
	return line
}

// resolveFriendNick picks the nickname for the friend flow: a remembered
// nick overrides defaultNick as the prompt default, and pressing Enter
// accepts that prompted default instead of falling back to defaultNick.
func resolveFriendNick(defaultName, lastNick, typed string) string {
	def := defaultName
	if lastNick != "" {
		def = lastNick
	}
	if typed != "" {
		return typed
	}
	return def
}

// askNick prompts for a nickname using lastNick (or defaultName) as default.
func askNick(defaultName, lastNick string) string {
	def := resolveFriendNick(defaultName, lastNick, "")
	return resolveFriendNick(defaultName, lastNick, askLine(fmt.Sprintf("your name [%s]: ", def)))
}

// urlPrompt is the friend-flow prompt: the bare address form. The
// scheme is added by the client, so the prompt must not teach it —
// and the remembered address is shown the way a friend types it.
func urlPrompt(def string) string {
	if def == "" {
		return "server address (e.g. 192.168.1.181:8090): "
	}
	return fmt.Sprintf("server URL [%s]: ", bareAddr(def))
}

// bareAddr strips the scheme from an address.
func bareAddr(s string) string {
	return strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
}

// waitForEnter keeps the console window open until the user has read
// the error: the friend flow's console closes with the process, so an
// error would vanish unread. A closed stdin returns at once.
func waitForEnter() {
	fmt.Fprintln(os.Stderr, "press Enter to close")
	_, _ = stdinReader.ReadString('\n')
}

// resolveServerInput resolves one URL prompt answer against def: Enter
// accepts def (normalized, so a bare address edited into last-server.txt
// still gets its http:// scheme).
func resolveServerInput(s, def string) string {
	if s == "" && def != "" {
		return normalizeServerURL(def)
	}
	return normalizeServerURL(s)
}

// askURL asks until the answer is a usable server address (3 tries).
// def is the remembered server: Enter takes it.
func askURL(def string) string {
	for i := 0; i < 3; i++ {
		s := askLine(urlPrompt(def))
		if u := resolveServerInput(s, def); u != "" {
			return u
		}
		fmt.Println("that is not a server address — ask the host for it")
	}
	waitForEnter() // the console closes with the process: let the user read it
	os.Exit(2)
	return ""
}

// normalizeServerURL turns what a friend types into a server URL:
// "host" becomes "http://host:8090", "host:port" becomes
// "http://host:port", a full http(s) URL is kept as it is. "" when the
// input cannot be an address.
func normalizeServerURL(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "://"); i >= 0 {
		scheme := strings.ToLower(s[:i])
		if i == 0 || (scheme != "http" && scheme != "https") {
			return "" // not an address we can talk to
		}
		rest := strings.TrimRight(s[i+3:], "/")
		if rest == "" {
			return "" // "http://" alone is not an address
		}
		return scheme + "://" + rest
	}
	if strings.ContainsAny(s, " \t") {
		return "" // a host has no spaces
	}
	s = strings.TrimRight(s, "/") // "1.2.3.4:8090/" is still an address
	host, port := s, ""
	if h, p, err := net.SplitHostPort(s); err == nil {
		host, port = h, p
	}
	if port == "" {
		port = defaultServerPort
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]" // a bare IPv6 address
	}
	return "http://" + host + ":" + port
}

// defaultServerPort is the port the room server listens on.
const defaultServerPort = "8090"

// lastServerPath is where the remembered server and nick live (next to
// the executable). A var so the tests can point it elsewhere.
var lastServerPath = defaultLastServerPath

func defaultLastServerPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "last-server.txt")
}

// lastServer is the remembered server URL and nick.
type lastServer struct{ URL, Nick string }

// logPumpSize is the log backlog the program can hold: past that the
// lines are dropped (the logs are diagnostics, the UI must stay alive).
const logPumpSize = 256

// logPump hands the engine's logs to the program from its own goroutine.
// p.Send from inside Update deadlocks when the program's message buffer
// is full: the event loop waits for the Send to return, the Send waits
// for the loop to consume (FREEZE-2).
type logPump struct {
	ch   chan string
	send func(string)
}

func newLogPump(send func(string)) *logPump {
	return &logPump{ch: make(chan string, logPumpSize), send: send}
}

// logf never blocks: a full channel drops the line.
func (l *logPump) logf(f string, a ...any) {
	select {
	case l.ch <- fmt.Sprintf(f, a...):
	default:
	}
}

// drain delivers the queued lines to the program (its own goroutine).
// shortcut: the channel is never closed, so up to logPumpSize lines queued
// at quit are lost (incl. the "post: N event(s) lost" notice, which rides
// this pump too); acceptable — logs are diagnostics and p.Send after the
// program exits returns immediately, so the goroutine cannot hang shutdown.
func (l *logPump) drain() {
	for line := range l.ch {
		l.send(line)
	}
}

// programLogger returns the engine's logger for the TUI: the logs ride a
// channel and a drainer goroutine does the Send, so no log can ever block
// the event loop (FREEZE-2).
func programLogger(p *tea.Program) func(string, ...any) {
	pump := newLogPump(func(line string) { p.Send(ui.EngineLogMsg{Line: line}) })
	go pump.drain()
	return pump.logf
}

// exitGate decides who owns the process exit. The clean shutdown marks
// itself first: after that a late signal must not steal the exit — the
// friend-flow notice still has to be printed and the exit code must stay
// 0 (A5 W1). Before the gate the signal goroutine's os.Exit(1) usually
// won the race with the clean path.
type exitGate struct{ clean atomic.Bool }

// beginClean: the clean shutdown has started — it owns the exit now.
func (g *exitGate) beginClean() { g.clean.Store(true) }

// cleanOwnsExit: the clean shutdown owns the exit (a late signal must
// not steal it).
func (g *exitGate) cleanOwnsExit() bool { return g.clean.Load() }

// swallowSignal: the clean shutdown owns the exit, so a ctrl+c there is
// swallowed once — the friend may still be reading the notice. The NEXT
// signal wins. A SIGTERM (the console window closed) always wins: there
// is no console left to read anything.
func swallowSignal(cleanOwnsExit bool, first os.Signal) bool {
	return cleanOwnsExit && first == os.Interrupt
}

// loadLastServer reads the remembered server file (empty when there is
// none or it cannot be read).
func loadLastServer() lastServer {
	path := lastServerPath()
	if path == "" {
		return lastServer{}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return lastServer{}
	}
	lines := strings.Split(strings.ReplaceAll(decodeRemembered(b), "\r\n", "\n"), "\n")
	ls := lastServer{}
	if len(lines) > 0 {
		// a UTF-8 BOM (older Notepad writes one) must not end up in the URL
		ls.URL = strings.TrimSpace(strings.TrimPrefix(lines[0], "\ufeff"))
	}
	if len(lines) > 1 {
		ls.Nick = strings.TrimSpace(strings.TrimPrefix(lines[1], "\ufeff"))
	}
	return ls
}

// decodeRemembered decodes the remembered file: the client writes UTF-8,
// but an older Notepad saves UTF-16 (the BOM says which endianness) —
// read as UTF-8 the URL would be garbage and the friend would start with
// a nonsense default address (A5 W11).
func decodeRemembered(b []byte) string {
	switch {
	case len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe:
		return decodeUTF16(b[2:], binary.LittleEndian)
	case len(b) >= 2 && b[0] == 0xfe && b[1] == 0xff:
		return decodeUTF16(b[2:], binary.BigEndian)
	}
	return string(b)
}

// decodeUTF16 turns UTF-16 code units into a Go string.
func decodeUTF16(b []byte, order binary.ByteOrder) string {
	units := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		units = append(units, order.Uint16(b[i:i+2]))
	}
	return string(utf16.Decode(units))
}

// saveLastServer remembers the server and the nick for the next start
// (best effort: a read-only folder must not break the run — the caller
// warns and continues). The write is atomic via a unique temp file in the
// same directory + rename so concurrent local clients never race on one
// fixed .tmp path and a half-written file cannot truncate the address.
func saveLastServer(url, nick string) error {
	path := lastServerPath()
	if path == "" {
		return nil
	}
	nick = sanitizeNick(nick)
	f, err := os.CreateTemp(filepath.Dir(path), "last-server-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.WriteString(url + "\n" + nick + "\n"); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	// On Windows, concurrent MoveFileExW(MOVEFILE_REPLACE_EXISTING) calls onto
	// the same destination can fail transiently with ERROR_ACCESS_DENIED; retry
	// briefly before giving up while keeping Unix atomic rename intact.
	var renameErr error
	for i := 0; i < 8; i++ {
		if renameErr = os.Rename(tmp, path); renameErr == nil {
			return nil
		}
		if i < 7 { // no sleep after the last attempt
			time.Sleep(time.Duration(5*(i+1)) * time.Millisecond)
		}
	}
	os.Remove(tmp)
	return renameErr
}

// buildVersion reports the git commit this binary was built from
// (stamped by go build's VCS info) — the "am I on the new build?" check.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "(unknown: no build info)"
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	return formatRev(rev, dirty)
}

func formatRev(rev, dirty string) string {
	if rev == "" {
		return "(unknown: not built from a git checkout)"
	}
	if len(rev) > 8 {
		rev = rev[:8]
	}
	return rev + dirty
}
