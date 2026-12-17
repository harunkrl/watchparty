package room

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// P0: a server that accepts TCP and stalls before writing HTTP response
// headers must not hang Stream forever — ResponseHeaderTimeout honors readIdle.
func TestP0StreamHeaderTimeout(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer srv.Close()

	orig := readIdle
	readIdle = 250 * time.Millisecond
	defer func() { readIdle = orig }()

	c := New(srv.URL, "alice-1234")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	out := make(chan Event, 4)
	start := time.Now()
	err := c.Stream(ctx, "alice", out)
	if err == nil {
		t.Fatal("Stream returned nil when server stalled before response headers")
	}
	if ctx.Err() != nil {
		t.Fatalf("Stream hung until outer context expired (%v); ResponseHeaderTimeout did not fire", time.Since(start))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Stream took %v to time out waiting for headers (readIdle=%v)", elapsed, readIdle)
	}
}

// P0: Stream must reject non-200 HTTP responses with a descriptive error
// instead of silently scanning an error page to nil EOF.
func TestP0StreamRejectsNon200(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("status-%d", code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "nope", code)
			}))
			defer srv.Close()

			c := New(srv.URL, "alice-1234")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			err := c.Stream(ctx, "alice", make(chan Event, 4))
			if err == nil {
				t.Fatalf("Stream returned nil for HTTP %d", code)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("%d", code)) {
				t.Fatalf("error %q does not mention HTTP %d", err, code)
			}
		})
	}
}

// P0: a clean server EOF while ctx is still live must return io.ErrUnexpectedEOF
// (never nil, which logged `lost (<nil>)`).
func TestP0StreamCleanEOFReturnsUnexpectedEOF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"type\":\"hello\",\"now\":\"\"}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// return immediately: clean HTTP EOF
	}))
	defer srv.Close()

	c := New(srv.URL, "alice-1234")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out := make(chan Event, 4)
	err := c.Stream(ctx, "alice", out)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Stream err = %v, want io.ErrUnexpectedEOF", err)
	}
	select {
	case ev := <-out:
		if ev.Type != "hello" {
			t.Fatalf("got event %+v, want hello", ev)
		}
	default:
		t.Fatal("hello event was not delivered before EOF")
	}
}

// Sanity check: cancelling ctx still returns ctx.Err(), not ErrUnexpectedEOF.
func TestP0StreamCancelledCtxReturnsCtxErr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"type\":\"hello\",\"now\":\"\"}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := New(srv.URL, "alice-1234")
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan Event, 4)
	errc := make(chan error, 1)
	go func() { errc <- c.Stream(ctx, "alice", out) }()

	<-out
	cancel()
	err := <-errc
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Stream err on cancel = %v, want context.Canceled", err)
	}
}

type customRoundTripper struct{}

func (customRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("custom transport should not be used directly")
}

// R10: if http.DefaultTransport is replaced by a non-*http.Transport
// RoundTripper, Stream must fall back cleanly without panicking and still
// enforce ResponseHeaderTimeout.
func TestP0StreamNonTransportDefaultFallback(t *testing.T) {
	origTransport := http.DefaultTransport
	http.DefaultTransport = customRoundTripper{}
	defer func() { http.DefaultTransport = origTransport }()

	// 1. Happy path: receives hello without panicking
	helloSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"type\":\"hello\",\"now\":\"\"}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer helloSrv.Close()

	c := New(helloSrv.URL, "alice-1234")
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan Event, 4)
	errc := make(chan error, 1)
	go func() { errc <- c.Stream(ctx, "alice", out) }()

	select {
	case ev := <-out:
		if ev.Type != "hello" {
			t.Fatalf("got %+v, want hello", ev)
		}
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for hello with non-*http.Transport DefaultTransport")
	}
	cancel()
	<-errc

	// 2. Header timeout still works on fallback transport
	unblock := make(chan struct{})
	defer close(unblock)
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer stallSrv.Close()

	origIdle := readIdle
	readIdle = 250 * time.Millisecond
	defer func() { readIdle = origIdle }()

	c2 := New(stallSrv.URL, "alice-1234")
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	if err := c2.Stream(ctx2, "alice", make(chan Event, 4)); err == nil || ctx2.Err() != nil {
		t.Fatalf("fallback transport did not enforce header timeout: err=%v ctxErr=%v", err, ctx2.Err())
	}
}

// P1: Client.ReadIdle configures per-client header and idle-body timeouts
// without mutating package-level readIdle.
func TestP1ClientReadIdleOverridesGlobal(t *testing.T) {
	// 1. Header timeout via Client.ReadIdle (package readIdle stays 25s)
	unblock := make(chan struct{})
	defer close(unblock)
	headerStall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer headerStall.Close()

	c := New(headerStall.URL, "alice-1234")
	c.ReadIdle = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Stream(ctx, "alice", make(chan Event, 4)); err == nil || ctx.Err() != nil {
		t.Fatalf("Client.ReadIdle did not time out stalled headers: err=%v ctxErr=%v", err, ctx.Err())
	}

	// 2. Idle body timeout via Client.ReadIdle
	bodyStall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"type\":\"hello\",\"now\":\"\"}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer bodyStall.Close()

	c2 := New(bodyStall.URL, "alice-1234")
	c2.ReadIdle = 200 * time.Millisecond
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	if err := c2.Stream(ctx2, "alice", make(chan Event, 4)); err == nil || ctx2.Err() != nil {
		t.Fatalf("Client.ReadIdle did not time out silent SSE body: err=%v ctxErr=%v", err, ctx2.Err())
	}
}
