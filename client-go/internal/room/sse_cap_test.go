package room_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"watchparty/client-go/internal/room"
)

// An oversized SSE line (hostile or buggy peer) must not kill the stream:
// it is skipped and the events after it still arrive. Before, a line over
// the 1 MiB scanner cap ended Stream with "token too long" and the outer
// backoff re-dialled forever, deaf to every later event.
func TestStreamSkipsOversizedLineAndKeepsBigOnes(t *testing.T) {
	for _, tc := range []struct {
		name string
		big  int
		want bool // the big chat itself arrives (under the cap) or is skipped
	}{
		{"9MiB line is skipped", 9 << 20, false},
		{"2MiB line is delivered", 2 << 20, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				fl := w.(http.Flusher)
				line := func(s string) { fmt.Fprintf(w, "data: %s\n\n", s); fl.Flush() }
				line(`{"type":"hello","now":null,"queue":[]}`)
				line(`{"type":"chat","nick":"a","text":"before"}`)
				line(`{"type":"chat","nick":"a","text":"` + strings.Repeat("x", tc.big) + `"}`)
				line(`{"type":"chat","nick":"a","text":"after"}`)
				<-r.Context().Done() // hold the stream open until the client cancels
			}))
			defer srv.Close()

			c := room.New(srv.URL, "me-1")
			out := make(chan room.Event, 16)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errc := make(chan error, 1)
			go func() { errc <- c.Stream(ctx, "me", out) }()

			got := map[string]bool{"before": false, "after": false, "big": false}
			deadline := time.After(15 * time.Second)
			for !got["before"] || !got["after"] || got["big"] != tc.want {
				select {
				case ev := <-out:
					if ev.Type != "chat" {
						continue
					}
					switch {
					case ev.Text == "before", ev.Text == "after":
						got[ev.Text] = true
					case len(ev.Text) == tc.big:
						got["big"] = true
					}
				case err := <-errc:
					t.Fatalf("Stream ended early (%v) with events %v", err, got)
				case <-deadline:
					t.Fatalf("events around the big line did not arrive in time: %v", got)
				}
			}
			cancel()
			select {
			case err := <-errc:
				if err != context.Canceled {
					t.Fatalf("Stream returned %v, want context.Canceled", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Stream did not return after cancel")
			}
		})
	}
}
