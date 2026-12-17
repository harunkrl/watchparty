package main

import (
	"bufio"
	"bytes"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	tea "github.com/charmbracelet/bubbletea"
)

// G2: the reconnect steps get a ±20% jitter, and the jitter never
// leaves the plan's cap (the delay stays inside the frozen curve).
func TestBackoffJitterStaysInBounds(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for attempt := 0; attempt < 8; attempt++ {
		base := time.Duration(backoff(attempt)) * time.Second
		for i := 0; i < 200; i++ {
			d := backoffDelay(attempt, r)
			if d < base*4/5 || d > base*6/5 {
				t.Fatalf("attempt %d: delay %v is outside ±20%% of %v", attempt, d, base)
			}
			if d > maxBackoff {
				t.Fatalf("attempt %d: delay %v is past the cap", attempt, d)
			}
			if d < time.Second {
				t.Fatalf("attempt %d: delay %v is under a second", attempt, d)
			}
		}
	}
}

// The jitter must really spread the reconnects (a server that dies must
// not get every client back in the same second) and it must be
// reproducible from its seed (the tests need determinism).
func TestBackoffJitterIsSeededAndSpread(t *testing.T) {
	first := jittered(rand.New(rand.NewSource(1)))
	again := jittered(rand.New(rand.NewSource(1)))
	other := jittered(rand.New(rand.NewSource(2)))
	if !reflect.DeepEqual(first, again) {
		t.Fatalf("the same seed must produce the same delays: %v vs %v", first, again)
	}
	if reflect.DeepEqual(first, other) {
		t.Fatalf("different seeds must spread the delays: %v", first)
	}
}

func jittered(r *rand.Rand) []time.Duration {
	out := make([]time.Duration, 0, 20)
	for i := 0; i < 20; i++ {
		out = append(out, backoffDelay(2, r))
	}
	return out
}

// W3: a friend types the host, not a URL.
func TestNormalizeServerURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"host", "http://host:8090"},
		{"host:9000", "http://host:9000"},
		{"100.101.102.103", "http://100.101.102.103:8090"},
		{"  10.0.0.9  ", "http://10.0.0.9:8090"},
		{"http://100.1.2.3:8090", "http://100.1.2.3:8090"},
		{"https://example.com", "https://example.com"},
		{"http://example.com/", "http://example.com"},
		{"", ""},
		{"not a host", ""},
		// W11: a friend types a trailing slash or an upper-case scheme
		{"192.168.1.181:8090/", "http://192.168.1.181:8090"},
		{"HTTP://192.168.1.181:8090", "http://192.168.1.181:8090"},
		{"ftp://192.168.1.181", ""},
		{"http://", ""},
	}
	for _, c := range cases {
		if got := normalizeServerURL(c.in); got != c.want {
			t.Errorf("normalizeServerURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// W4: the server and the nick are remembered for the next start.
func TestLastServerIsRemembered(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-server.txt")
	old := lastServerPath
	lastServerPath = func() string { return path }
	defer func() { lastServerPath = old }()

	if got := loadLastServer(); got.URL != "" || got.Nick != "" {
		t.Fatalf("nothing was remembered yet, got %+v", got)
	}
	saveLastServer("http://10.0.0.5:8090", "ada")
	got := loadLastServer()
	if got.URL != "http://10.0.0.5:8090" || got.Nick != "ada" {
		t.Fatalf("remembered %+v", got)
	}
	saveLastServer("http://10.0.0.6:8090", "bob")
	got = loadLastServer()
	if got.URL != "http://10.0.0.6:8090" || got.Nick != "bob" {
		t.Fatalf("remembered %+v after the update", got)
	}
}

// W10: a UTF-8 BOM (older Notepad writes one) must not end up in the
// remembered URL — the client would try a bogus address.
func TestLastServerStripsBOM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-server.txt")
	if err := os.WriteFile(path, []byte("\ufeffhttp://10.0.0.5:8090\r\nada\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := lastServerPath
	lastServerPath = func() string { return path }
	defer func() { lastServerPath = old }()

	got := loadLastServer()
	if got.URL != "http://10.0.0.5:8090" {
		t.Fatalf("BOM leaked into the remembered URL: %q", got.URL)
	}
	if got.Nick != "ada" {
		t.Fatalf("CRLF/BOM broke the remembered nick: %q", got.Nick)
	}
}

// W10: a read-only folder must not break the run: the save fails and
// the caller warns and continues.
func TestSaveLastServerReportsFailure(t *testing.T) {
	old := lastServerPath
	lastServerPath = func() string { return filepath.Join(t.TempDir(), "missing", "last-server.txt") }
	defer func() { lastServerPath = old }()

	if err := saveLastServer("http://10.0.0.5:8090", "ada"); err == nil {
		t.Fatal("an unwritable path must be reported")
	}
}

// W5: the prompt teaches the bare address form — the scheme never
// appears in it.
func TestURLPromptTeachesTheBareForm(t *testing.T) {
	p := urlPrompt("")
	if strings.Contains(p, "http://") {
		t.Fatalf("the prompt must not teach the scheme: %q", p)
	}
	if !strings.Contains(p, "192.168.1.181:8090") {
		t.Fatalf("the prompt must show the bare example: %q", p)
	}
	// the remembered address is shown the way a friend types it
	d := urlPrompt("http://192.168.1.181:8090")
	if strings.Contains(d, "http://") {
		t.Fatalf("the default must not show the scheme: %q", d)
	}
	if !strings.Contains(d, "192.168.1.181:8090") {
		t.Fatalf("the default must show the address: %q", d)
	}
}

// W4: in the friend flow the console closes with the process: the
// "mpv exited" reason must be printed (and waited for) instead of
// vanishing with the window.
func TestMpvExitNoticeIsHeldForTheFriend(t *testing.T) {
	if got := mpvExitNotice(true, true); got == "" {
		t.Fatal("the friend flow must get a readable notice")
	}
	if got := mpvExitNotice(false, true); got != "" {
		t.Fatalf("a terminal user must not get the notice: %q", got)
	}
	if got := mpvExitNotice(true, false); got != "" {
		t.Fatalf("a normal exit must not print the notice: %q", got)
	}
}

// W14 + P1: a double-clicked console closes with the process, so the usage
// hint holds only when no args, no flags, and not --headless; terminal/CLI
// invocations with flags or --headless must never hang on waitForEnter().
func TestUsageHintIsHeldWithoutArgs(t *testing.T) {
	if !usageExitHold(0, 0, false) {
		t.Fatal("no args, no flags (double-click) must hold the usage hint")
	}
	if usageExitHold(1, 0, false) {
		t.Fatal("a terminal user with args must not be held")
	}
	if usageExitHold(0, 1, false) {
		t.Fatal("a CLI invocation with flags must not be held")
	}
	if usageExitHold(0, 0, true) || usageExitHold(0, 1, true) {
		t.Fatal("--headless must never block waiting for Enter")
	}
}

// W2: the console code page fix must be safe to call everywhere (a
// build without a console has no code page at all).
func TestSetConsoleUTF8IsSafe(t *testing.T) {
	setConsoleUTF8()
}

// A5 W1: the clean shutdown owns the process exit. A late signal must
// not steal it — that race made clean runs exit 1 and skipped the
// friend-flow notice.
func TestExitGateKeepsTheCleanPath(t *testing.T) {
	g := &exitGate{}
	if g.cleanOwnsExit() {
		t.Fatal("before the clean shutdown the signal path owns the exit")
	}
	g.beginClean()
	if !g.cleanOwnsExit() {
		t.Fatal("the clean shutdown must own the exit once it started")
	}
}

// A5 W1 (master-2 P3-a): during the friend-flow wait a ctrl+c must not
// be swallowed forever — the next signal wins. A SIGTERM (the console
// window closed) always wins.
func TestSwallowSignal(t *testing.T) {
	if !swallowSignal(true, os.Interrupt) {
		t.Fatal("a ctrl+c during the clean shutdown must be swallowed once")
	}
	if swallowSignal(true, syscall.SIGTERM) {
		t.Fatal("a closed console (SIGTERM) must always win")
	}
	if swallowSignal(false, os.Interrupt) {
		t.Fatal("outside the clean shutdown a ctrl+c must win at once")
	}
}

// A5 W1: a clean quit must leave with 0. The signal goroutine used to
// win the race with the clean path and exit 1 (python parity: only an
// mpv exit is nonzero).
func TestCleanQuitExitsZero(t *testing.T) {
	if _, err := exec.LookPath("mpv"); err != nil {
		t.Skip("no mpv in PATH")
	}
	bin := buildClient(t)
	// headless + an immediate EOF on stdin: the clean path, no server needed
	cmd := exec.Command(bin, "--headless", "--name", "tester", "http://127.0.0.1:1")
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a clean quit must exit 0, got %v:\n%s", err, out)
	}
}

// buildClient compiles the client: the exit code is a property of the
// process, it cannot be observed from inside it.
func buildClient(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "watchparty")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// A5 W11: an older Notepad saves the remembered file as UTF-16: the BOM
// must be decoded, not read as garbage (the friend would start with a
// nonsense default address).
func TestLastServerReadsUTF16(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "last-server.txt")
	var b []byte
	b = append(b, 0xff, 0xfe) // UTF-16 LE, BOM
	for _, u := range utf16.Encode([]rune("http://10.0.0.5:8090\r\nada\r\n")) {
		b = append(b, byte(u), byte(u>>8))
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	old := lastServerPath
	lastServerPath = func() string { return path }
	defer func() { lastServerPath = old }()

	got := loadLastServer()
	if got.URL != "http://10.0.0.5:8090" {
		t.Fatalf("the UTF-16 file was not decoded: %q", got.URL)
	}
	if got.Nick != "ada" {
		t.Fatalf("the UTF-16 nick was not decoded: %q", got.Nick)
	}
}

// A5 W11: the write is atomic: the temp file must not survive and the
// target must hold the whole address (a half-written file would leave
// the next start with a truncated address).
func TestSaveLastServerLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "last-server.txt")
	old := lastServerPath
	lastServerPath = func() string { return path }
	defer func() { lastServerPath = old }()

	if err := saveLastServer("http://10.0.0.5:8090", "ada"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "last-server.txt" {
		t.Fatalf("the atomic write left something behind: %v", entries)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "http://10.0.0.5:8090\nada\n" {
		t.Fatalf("the remembered file is not complete: %q", string(b))
	}
}

// --- FREEZE-2: a log must never block the event loop --------------------

// The TUI froze because a log was sent to the program from INSIDE the
// event loop: bubbletea's message channel is unbuffered, so p.Send from
// within Update waits for a loop that is itself waiting for the Send.
// The log path must ride a channel and a drainer goroutine.
func TestTheProgramSurvivesALogInsideUpdate(t *testing.T) {
	inR, inW := io.Pipe() // the input stays open: the program must not quit on EOF
	defer inW.Close()
	p := tea.NewProgram(&freezeModel{}, tea.WithInput(inR), tea.WithOutput(io.Discard))
	done := make(chan error, 1)
	go func() { _, err := p.Run(); done <- err }()
	logger := programLogger(p) // the production log path
	p.Send(logMsg{log: logger})
	go p.Quit() // in a goroutine: a frozen program must not hang the test
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the program froze: a log inside Update blocked the event loop")
	}
}

// A full log channel drops the line instead of blocking the caller.
func TestLogPumpDropsInsteadOfBlocking(t *testing.T) {
	pump := newLogPump(func(string) { t.Error("the drainer must not run") })
	for i := 0; i < logPumpSize+10; i++ {
		pump.logf("> line %d", i)
	}
	if len(pump.ch) != logPumpSize {
		t.Fatalf("the pump holds %d lines, want %d", len(pump.ch), logPumpSize)
	}
}

// The drainer delivers the queued lines to the program, in order.
func TestLogPumpDrainsToTheProgram(t *testing.T) {
	got := make(chan string, 8)
	pump := newLogPump(func(line string) { got <- line })
	go pump.drain()
	pump.logf("> first")
	pump.logf("> second")
	for _, want := range []string{"> first", "> second"} {
		select {
		case line := <-got:
			if line != want {
				t.Fatalf("the program got %q, want %q", line, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("the program never got %q", want)
		}
	}
}

// logMsg carries the logger into the event loop: the model logs from
// inside Update, like the engine does on ctrl+space.
type logMsg struct{ log func(string, ...any) }

// freezeModel is a program that logs from inside its Update.
type freezeModel struct{}

func (m *freezeModel) Init() tea.Cmd { return nil }
func (m *freezeModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if lm, ok := msg.(logMsg); ok {
		lm.log("> pause") // the path that froze the TUI
	}
	return m, nil
}
func (m *freezeModel) View() string { return "freeze" }

// m2-01: the quit-time "post lost" verdict must reach the HUMAN. After
// the TUI has ended, tea drops post-Run sends (measured 481ns), so the
// logPump line never appears; stderr is where the user still is.
func TestReportPostLost(t *testing.T) {
	var buf bytes.Buffer
	reportPostLost(&buf, false)
	if !strings.Contains(buf.String(), "> post lost — the room did not answer") {
		t.Fatalf("a lost flush must print the verdict: %q", buf.String())
	}
	buf.Reset()
	reportPostLost(&buf, true)
	if buf.Len() != 0 {
		t.Fatalf("a delivered flush must print nothing: %q", buf.String())
	}
}

// P0: pressing Enter at the friend-flow nick prompt must accept the
// remembered last.Nick shown in the prompt, not fall back to $USER.
func TestFriendFlowRememberedNickKeptOnEnter(t *testing.T) {
	if got := resolveFriendNick("osuser", "ada", ""); got != "ada" {
		t.Fatalf("Enter on remembered nick = %q, want %q", got, "ada")
	}
	if got := resolveFriendNick("osuser", "ada", "bob"); got != "bob" {
		t.Fatalf("explicit nick override = %q, want %q", got, "bob")
	}
	if got := resolveFriendNick("osuser", "", ""); got != "osuser" {
		t.Fatalf("fallback to defaultNick = %q, want %q", got, "osuser")
	}
}

// P0: pressing Enter on a remembered bare address (e.g. edited in Notepad
// without http://) must normalize it instead of passing a schemeless URL.
func TestResolveServerInputNormalizesRememberedBareURL(t *testing.T) {
	if got := resolveServerInput("", "192.168.1.181:8090"); got != "http://192.168.1.181:8090" {
		t.Fatalf("bare remembered URL = %q, want http://192.168.1.181:8090", got)
	}
	if got := resolveServerInput("", "http://10.0.0.5:8090"); got != "http://10.0.0.5:8090" {
		t.Fatalf("full remembered URL = %q, want http://10.0.0.5:8090", got)
	}
	if got := resolveServerInput("", "not a host"); got != "" {
		t.Fatalf("invalid remembered URL = %q, want empty", got)
	}
}

// P0: sharing one bufio.Reader across prompts preserves pasted/piped
// multi-line input instead of discarding the second line.
func TestSharedPromptReaderPreservesMultiLineInput(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("192.168.1.5:8090\nada\n"))
	var out bytes.Buffer
	line1, ok1 := readPromptLine(r, &out, "url: ")
	line2, ok2 := readPromptLine(r, &out, "nick: ")
	if !ok1 || line1 != "192.168.1.5:8090" {
		t.Fatalf("first line = (%q, %v), want (192.168.1.5:8090, true)", line1, ok1)
	}
	if !ok2 || line2 != "ada" {
		t.Fatalf("second line = (%q, %v), want (ada, true)", line2, ok2)
	}
}

// P0: buildVersion revision formatting must not panic on short revisions.
func TestFormatRevShortAndLong(t *testing.T) {
	if got := formatRev("abc", ""); got != "abc" {
		t.Fatalf("short rev = %q, want abc", got)
	}
	if got := formatRev("0123456789abcdef", "-dirty"); got != "01234567-dirty" {
		t.Fatalf("long rev = %q, want 01234567-dirty", got)
	}
}

// P1 (B7): client IDs must use 8 hex chars from crypto/rand (4.29B space,
// replacing the 1/9000 birthday-collision space).
func TestNewClientIDFormatAndEntropy(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		id := newClientID("ada")
		if !strings.HasPrefix(id, "ada-") {
			t.Fatalf("id missing nick prefix: %q", id)
		}
		suf := strings.TrimPrefix(id, "ada-")
		if len(suf) != 8 {
			t.Fatalf("id suffix len = %d (%q), want 8 hex chars", len(suf), id)
		}
		for _, c := range suf {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				t.Fatalf("id suffix not lowercase hex: %q", id)
			}
		}
		if seen[id] {
			t.Fatalf("duplicate client ID in 64 draws: %q", id)
		}
		seen[id] = true
	}
}

// P1: sanitizeNick strips newlines/control chars and caps to 32 runes
// (matching server.js clean(nick, 32)) so CLI --name cannot corrupt
// last-server.txt, inject escapes, or exceed /events id length limits.
func TestSanitizeNickAndSaveLastServer(t *testing.T) {
	if got := sanitizeNick("  ada\n\r\x1b\x07bob  "); got != "adabob" {
		t.Fatalf("sanitizeNick = %q, want adabob", got)
	}
	longNick := strings.Repeat("ş", 50)
	gotLong := sanitizeNick(longNick)
	if len([]rune(gotLong)) != maxNickRunes {
		t.Fatalf("sanitizeNick long rune count = %d, want %d", len([]rune(gotLong)), maxNickRunes)
	}
	if id := newClientID(gotLong); len(id) > 128 {
		t.Fatalf("newClientID(%q) len=%d exceeds server 128-char cap", gotLong, len(id))
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "last-server.txt")
	old := lastServerPath
	lastServerPath = func() string { return path }
	defer func() { lastServerPath = old }()

	// Concurrent saves must not race on a single fixed .tmp path.
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			errs <- saveLastServer("http://10.0.0.5:8090", "ada\nbad")
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent saveLastServer failed: %v", err)
		}
	}
	got := loadLastServer()
	if got.URL != "http://10.0.0.5:8090" || got.Nick != "adabad" {
		t.Fatalf("loaded %+v after sanitized concurrent save", got)
	}
}
