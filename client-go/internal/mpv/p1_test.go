package mpv

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// P1: findMPVIn must require executable permission on Unix and ignore
// foreign mpv.exe files on Unix.
func TestP1FindMPVInExecutableAndOSOrdering(t *testing.T) {
	if runtime.GOOS == "windows" {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "mpv"), []byte("unix"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "mpv.exe"), []byte("win"), 0o755)
		if got := findMPVIn(dir); got != filepath.Join(dir, "mpv.exe") {
			t.Fatalf("Windows findMPVIn = %q, want mpv.exe", got)
		}
		return
	}
	dir := t.TempDir()
	// Non-executable "mpv" and Windows "mpv.exe" must both be skipped on Unix.
	if err := os.WriteFile(filepath.Join(dir, "mpv"), []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mpv.exe"), []byte("windows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findMPVIn(dir); got != "" {
		t.Fatalf("Unix findMPVIn picked non-executable/foreign file: %q", got)
	}
	// Once chmod +x, "mpv" is found.
	if err := os.Chmod(filepath.Join(dir, "mpv"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findMPVIn(dir); got != filepath.Join(dir, "mpv") {
		t.Fatalf("Unix findMPVIn = %q, want executable mpv", got)
	}
}

// P1-A: findMPV must reject exec.ErrDot (CWD shadowing) from PATH=".";
// the bundled mpv next to the executable is handled by findMPVIn, while
// accepting arbitrary CWD binaries is a Windows PATH-hijack hazard.
func TestP1FindMPVRejectsErrDot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix PATH=. test")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "mpv")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ".")
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldDir)

	oldExe := mpvExeDir
	mpvExeDir = func() string { return t.TempDir() } // empty bundle dir
	defer func() { mpvExeDir = oldExe }()

	if got, err := findMPV(); err == nil {
		t.Fatalf("findMPV accepted CWD exec.ErrDot binary %q, want error", got)
	}
}

// P1: WaitLive must honor deadline via cmdUntil (no 2x cmdTimeout tail
// overshoot) and abort immediately when mpv exits or IPC dies.
func TestP1WaitLiveHonorsDeadlineAndAbortsOnExit(t *testing.T) {
	origCmd := cmdTimeout
	cmdTimeout = 5 * time.Second
	defer func() { cmdTimeout = origCmd }()

	// (1) Wedged mpv: WaitLive must finish near deadline (~200ms), never
	// overshoot into the 5s cmdTimeout.
	p, _ := newFakePlayer(t, nil)
	t0 := time.Now()
	live := p.WaitLive("movie.mkv", time.Now().Add(200*time.Millisecond))
	el := time.Since(t0)
	if live {
		t.Fatal("wedged mpv must not report live")
	}
	if el > 1200*time.Millisecond {
		t.Fatalf("WaitLive overshot 200ms deadline: took %v", el)
	}

	// (2) Dead IPC: WaitLive aborts immediately instead of spinning to deadline.
	p2, _ := newFakePlayer(t, map[string]any{"path": "other"})
	p2.exited = make(chan struct{})
	close(p2.exited)
	t1 := time.Now()
	if p2.WaitLive("movie.mkv", time.Now().Add(5*time.Second)) {
		t.Fatal("exited mpv must not report live")
	}
	if el := time.Since(t1); el > 500*time.Millisecond {
		t.Fatalf("WaitLive did not abort on exited channel: took %v", el)
	}
}

// P1: readLoop must log scanner errors (e.g. oversized line > 1 MiB) when
// IPC fails unexpectedly instead of silently discarding sc.Err().
func TestP1ReadLoopLogsScannerError(t *testing.T) {
	p, fake := newFakePlayer(t, nil)
	logged := make(chan string, 4)
	p.SetLogf(func(f string, a ...any) { logged <- fmt.Sprintf(f, a...) })

	// Send > 1 MiB without a newline to trigger bufio.ErrTooLong.
	huge := strings.Repeat("a", 1024*1024+128) + "\n"
	go func() { _, _ = fake.conn.Write([]byte(huge)) }()

	select {
	case line := <-logged:
		if !strings.Contains(line, "ipc read error") {
			t.Fatalf("unexpected log: %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readLoop did not log bufio.ErrTooLong")
	}
}

type partialWriteConn struct {
	net.Conn
	closed bool
}

func (c *partialWriteConn) Write(b []byte) (int, error) {
	if len(b) > 2 {
		return 2, errors.New("short write timeout")
	}
	return len(b), nil
}

func (c *partialWriteConn) Close() error {
	c.closed = true
	return c.Conn.Close()
}

// P1: a partial IPC write leaves a broken JSON fragment on the stream;
// writeLocked and batchGet must close the connection to prevent permanent
// protocol desync.
func TestP1PartialWriteClosesIPC(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	pw := &partialWriteConn{Conn: client}
	p := &Player{conn: pw, pend: map[int]chan ipcMsg{}}
	if err := p.tell("set_property", "pause", true); err == nil {
		t.Fatal("expected write error")
	}
	if !pw.closed {
		t.Fatal("partial write did not close IPC connection")
	}

	client2, server2 := net.Pipe()
	defer server2.Close()
	pw2 := &partialWriteConn{Conn: client2}
	p2 := &Player{conn: pw2, pend: map[int]chan ipcMsg{}}
	_, ok := p2.batchGet([]string{"pause", "time-pos"})
	if ok {
		t.Fatal("batchGet succeeded on partial write")
	}
	if !pw2.closed {
		t.Fatal("partial batchGet write did not close IPC connection")
	}
}

// P1: subClient disables keep-alives and subList caps response size.
func TestP1SubClientHardened(t *testing.T) {
	tr, ok := subClient.Transport.(*http.Transport)
	if !ok || !tr.DisableKeepAlives {
		t.Fatalf("subClient must disable keep-alives, got %#v", subClient.Transport)
	}
	// Oversized /subs body (>1 MiB) must fail cleanly instead of OOMing.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`["` + strings.Repeat("a", subListMaxBytes+1024) + `"]`))
	}))
	defer srv.Close()
	p := &Player{base: srv.URL}
	if _, err := p.subList(time.Now().Add(2 * time.Second)); err == nil {
		t.Fatal("oversized /subs response was not rejected by LimitReader")
	}
}

// P1: Linux sets Pdeathsig on mpv exec.Cmd so SIGKILL of watchparty cannot
// leave an orphaned mpv process.
func TestP1SetProcAttrsLinuxPdeathsig(t *testing.T) {
	cmd := exec.Command("true")
	setProcAttrs(cmd)
	if runtime.GOOS == "linux" {
		if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig == 0 {
			t.Fatalf("Linux setProcAttrs did not set Pdeathsig: %+v", cmd.SysProcAttr)
		}
	}
}
