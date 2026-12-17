package mpv

// v1.8.0: subCandidates is the one "what belongs to this video" rule —
// AttachSubs attaches from it and /sub lists from it, so the two surfaces
// can never disagree. The ordering contract: the plain <stem>.srt first
// (it is the selected default), then <stem>.ass, then the <stem>.* family
// in server order; anything outside the family stays out.
//
// The tell pins at the bottom assert the exact WIRE commands: mpv
// disables property expansion on the JSON array API by default, so the
// sub-delay hint's expand-properties prefix is a behaviour, not a detail.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSubCandidatesKeepsTheFamilyOrdered(t *testing.T) {
	subs := []string{ // server order (sorted): en < es < tr
		"b-movie.en.srt", "movie.ass", "movie.en.srt", "movie.es.srt", "movie.srt", "movie.tr.srt", "other.srt",
	}
	got := subCandidates(subs, "movie.mkv")
	want := []string{"movie.srt", "movie.ass", "movie.en.srt", "movie.es.srt", "movie.tr.srt"}
	if len(got) != len(want) {
		t.Fatalf("subCandidates: %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("subCandidates: %v, want %v", got, want)
		}
	}
	if got := subCandidates(subs, "nothing.mkv"); len(got) != 0 {
		t.Fatalf("a file without sidecars must list none: %v", got)
	}
}

// newRecordingPlayer is newFakePlayer plus a command recorder (a wedged
// mpv: tells never get answers, which is exactly what tells expect).
func newRecordingPlayer(t *testing.T) (*Player, *pipeIPC) {
	t.Helper()
	p, fake := newFakePlayer(t, nil)
	fake.tells = make(chan []any, 8)
	return p, fake
}

func waitTell(t *testing.T, fake *pipeIPC) []any {
	t.Helper()
	select {
	case cmd := <-fake.tells:
		return cmd
	case <-time.After(3 * time.Second):
		t.Fatal("the command never reached the wire")
		return nil
	}
}

// The sub-delay hint must ride the expand-properties prefix (the array
// API expands nothing by default — the user would see the literal
// ${sub-delay}), and the shared ShowText must stay prefix-free: it also
// renders other users' chat, and a chat line containing ${...} must
// never be expanded. The template carries no unit: mpv renders the delay
// in its own milliseconds format ("500 ms").
func TestSubDelayHintTellsExpandProperties(t *testing.T) {
	p, fake := newRecordingPlayer(t)
	if err := p.ShowSubDelayHint(); err != nil {
		t.Fatalf("the hint command failed: %v", err)
	}
	cmd := waitTell(t, fake)
	want := []any{"expand-properties", "show-text", "sub-delay ${sub-delay}", float64(1500)}
	if !reflect.DeepEqual(cmd, want) {
		t.Fatalf("hint command %v, want %v", cmd, want)
	}
	if err := p.ShowText("bo: hi ${filename}", 1500); err != nil { // chat shape
		t.Fatalf("ShowText failed: %v", err)
	}
	cmd = waitTell(t, fake)
	if len(cmd) > 0 && cmd[0] == "expand-properties" {
		t.Fatalf("the shared ShowText must not expand (chat could carry ${...}): %v", cmd)
	}
}

// The /sub attach is a sub-add command with the select flag — never a
// loadfile (the film must keep playing) — and reads mpv's reply so a
// rejection returns an error instead of false success.
func TestAttachSubTellsSubAddSelect(t *testing.T) {
	p, fake := newFakePlayer(t, map[string]any{"http://127.0.0.1:1/sub/movie.tr.srt": true})
	fake.tells = make(chan []any, 8)
	if err := p.AttachSub("movie.tr.srt"); err != nil {
		t.Fatalf("the attach command failed: %v", err)
	}
	cmd := waitTell(t, fake)
	want := []any{"sub-add", fmt.Sprintf("%s/sub/%s", p.base, url.PathEscape("movie.tr.srt")), "select"}
	if !reflect.DeepEqual(cmd, want) {
		t.Fatalf("attach command %v, want %v", cmd, want)
	}
}

// F1: the sidecar attach must REPORT its failure. The old AttachSubs
// returned nothing: a failed /subs probe and a rejected sub-add were
// swallowed, so the client could neither say so nor retry — the sidecar
// simply never appeared, in silence.
//
// The pin reaches the method through an interface assertion so it
// COMPILES on the old tree (where the method has no error return) and
// fails there: the red is a behaviour, not a build break.
func TestF1U7AttachSubsReportsTheFailures(t *testing.T) {
	type reporter interface {
		AttachSubs(name string, deadline time.Time) error
	}
	// (1) the /subs probe fails -> the error must name it
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer dead.Close()
	p, _ := newFakePlayer(t, map[string]any{})
	p.base = dead.URL
	rep, ok := any(p).(reporter)
	if !ok {
		t.Fatal("AttachSubs must report its failure (an error return)")
	}
	err := rep.AttachSubs("movie.mkv", time.Now().Add(2*time.Second))
	if err == nil || !strings.Contains(err.Error(), "/subs listing failed") {
		t.Fatalf("a failed listing must be reported: %v", err)
	}
	// (2) the listing works, the sub-add is refused -> the error must name it
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		fmt.Fprint(w, `["movie.srt"]`)
	}))
	defer live.Close()
	p2, _ := newFakePlayer(t, map[string]any{}) // the sub-add URL is unknown: the fake refuses it
	p2.base = live.URL
	rep2, ok := any(p2).(reporter)
	if !ok {
		t.Fatal("AttachSubs must report its failure (an error return)")
	}
	err = rep2.AttachSubs("movie.mkv", time.Now().Add(2*time.Second))
	if err == nil || !strings.Contains(err.Error(), "sub-add movie.srt failed") {
		t.Fatalf("a rejected sub-add must be reported: %v", err)
	}
	// (3) a successful add reports success (the reply is read)
	p3, _ := newFakePlayer(t, map[string]any{live.URL + "/sub/movie.srt": true})
	p3.base = live.URL
	rep3, ok := any(p3).(reporter)
	if !ok {
		t.Fatal("AttachSubs must report its failure (an error return)")
	}
	if err := rep3.AttachSubs("movie.mkv", time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("a successful add must report success: %v", err)
	}
	// (4) ONE deadline for the whole attach: a wedged mpv must not cost one
	// timeout per sidecar
	wedged, _ := newFakePlayer(t, nil) // the fake never answers
	wedged.base = live.URL
	rep4, ok := any(wedged).(reporter)
	if !ok {
		t.Fatal("AttachSubs must report its failure (an error return)")
	}
	t0 := time.Now()
	err = rep4.AttachSubs("movie.mkv", time.Now().Add(400*time.Millisecond))
	if err == nil {
		t.Fatal("a wedged mpv must be reported, not waited out")
	}
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("the attach must honour ONE deadline, not a timeout per step: %v", d)
	}
}

// F1: a SIBLING that fails must not fail the whole attach. The default
// track is already in: an error would release the claim, the engine would
// retry, and the retry would add the DEFAULT A SECOND TIME — a duplicate
// track (measured). The sibling failure is said out loud and the attach
// carries on.
func TestF1U10SiblingFailureDoesNotDuplicateTheDefault(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		fmt.Fprint(w, `["movie.srt","movie.tr.srt"]`)
	}))
	defer live.Close()
	// the fake answers ONLY the first sub-add: the sibling is refused
	p, fake := newFakePlayer(t, map[string]any{live.URL + "/sub/movie.srt": true})
	fake.tells = make(chan []any, 8)
	p.base = live.URL
	var logged []string
	p.SetLogf(func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) })
	type reporter interface {
		AttachSubs(name string, deadline time.Time) error
	}
	rep, ok := any(p).(reporter)
	if !ok {
		t.Fatal("AttachSubs must report its failure (an error return)")
	}
	if err := rep.AttachSubs("movie.mkv", time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("a failed SIBLING must not fail the attach: %v", err)
	}
	// the wire: both candidates were tried, the DEFAULT exactly once
	defaults, total := 0, 0
	for len(fake.tells) > 0 {
		cmd := <-fake.tells
		if len(cmd) > 1 && cmd[0] == "sub-add" {
			total++
			if s, _ := cmd[1].(string); strings.HasSuffix(s, "/sub/movie.srt") {
				defaults++
			}
		}
	}
	if total != 2 || defaults != 1 {
		t.Fatalf("the default must be added once, both candidates tried: %d adds, %d defaults", total, defaults)
	}
	// the failure was said out loud
	if !strings.Contains(strings.Join(logged, "\n"), "movie.tr.srt not added") {
		t.Fatalf("the sibling failure must be visible: %v", logged)
	}
	// the DEFAULT failing IS an error: nothing was added
	p2, _ := newFakePlayer(t, map[string]any{}) // the fake refuses every sub-add
	p2.base = live.URL
	rep2, ok := any(p2).(reporter)
	if !ok {
		t.Fatal("AttachSubs must report its failure (an error return)")
	}
	if err := rep2.AttachSubs("movie.mkv", time.Now().Add(2*time.Second)); err == nil {
		t.Fatal("a failed DEFAULT must be reported")
	}
}
