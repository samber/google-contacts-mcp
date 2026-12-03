package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

const (
	// testBound is the shutdown bound injected in place of shutdownTimeout.
	testBound = 500 * time.Millisecond
	// testSlowFor is how long the slow handler works: well inside testBound.
	testSlowFor = 100 * time.Millisecond
	// testStopSlack absorbs scheduling delays when timing a stop.
	testStopSlack = 2 * time.Second
)

// shutdownFixture serves /slow, which answers after testSlowFor, and /stuck,
// which only returns once its request context is cancelled.
type shutdownFixture struct {
	srv            *http.Server
	base           string
	cancelRequests context.CancelFunc
	started        chan string
	stuckErr       chan error
}

func newShutdownFixture(t *testing.T) *shutdownFixture {
	t.Helper()

	requests, cancelRequests := context.WithCancel(context.Background())
	t.Cleanup(cancelRequests)

	f := &shutdownFixture{cancelRequests: cancelRequests, started: make(chan string, 2), stuckErr: make(chan error, 1)}

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		f.started <- "slow"

		time.Sleep(testSlowFor)

		_, _ = io.WriteString(w, "done")
	})
	mux.HandleFunc("/stuck", func(_ http.ResponseWriter, r *http.Request) {
		f.started <- "stuck"

		<-r.Context().Done()

		f.stuckErr <- r.Context().Err()
	})

	f.srv = newHTTPServer(requests, "127.0.0.1:0", mux, slog.New(slog.DiscardHandler))

	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", f.srv.Addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	go func() { _ = f.srv.Serve(ln) }()

	t.Cleanup(func() { _ = f.srv.Close() })

	f.base = "http://" + ln.Addr().String()

	return f
}

// get starts a GET of path and returns the channel its body (or error) lands on.
func (f *shutdownFixture) get(t *testing.T, path string) <-chan string {
	t.Helper()

	out := make(chan string, 1)

	go func() {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, f.base+path, nil)
		if err != nil {
			out <- "error: " + err.Error()
			return
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- "error: " + err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			out <- "error: " + err.Error()
			return
		}

		out <- string(body)
	}()

	return out
}

func (f *shutdownFixture) waitStarted(t *testing.T, n int) {
	t.Helper()

	for range n {
		select {
		case <-f.started:
		case <-time.After(testStopSlack):
			t.Fatal("handler did not start")
		}
	}
}

func TestStopServers_SlowRequestFinishesBeforeTheBound(t *testing.T) {
	t.Parallel()

	f := newShutdownFixture(t)
	slow := f.get(t, "/slow")
	f.waitStarted(t, 1)

	start := time.Now()
	if err := stopServers(slog.New(slog.DiscardHandler), []*http.Server{f.srv}, start.Add(testBound), f.cancelRequests); err != nil {
		t.Errorf("stopServers: %v", err)
	}

	if elapsed := time.Since(start); elapsed >= testBound {
		t.Errorf("stop took %v, want it to end with the slow request, before %v", elapsed, testBound)
	}

	if got := <-slow; got != "done" {
		t.Errorf("slow response = %q, want done", got)
	}
}

func TestStopServers_StuckRequestCancelledAtTheBound(t *testing.T) {
	t.Parallel()

	f := newShutdownFixture(t)
	slow := f.get(t, "/slow")
	stuck := f.get(t, "/stuck")
	f.waitStarted(t, 2)

	start := time.Now()
	err := stopServers(slog.New(slog.DiscardHandler), []*http.Server{f.srv}, start.Add(testBound), f.cancelRequests)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stopServers = %v, want the deadline error", err)
	}

	if elapsed < testBound || elapsed > testBound+testStopSlack {
		t.Errorf("stop took %v, want about %v", elapsed, testBound)
	}

	if got := <-slow; got != "done" {
		t.Errorf("slow response = %q, want done", got)
	}

	select {
	case err := <-f.stuckErr:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("stuck request context = %v, want canceled", err)
		}
	case <-time.After(testStopSlack):
		t.Error("stuck request was never cancelled")
	}

	<-stuck
}

func TestWaitUntil(t *testing.T) {
	t.Parallel()

	var done sync.WaitGroup
	done.Go(func() {})

	if !waitUntil(&done, time.Now().Add(testBound)) {
		t.Error("finished work: waitUntil = false, want true")
	}

	release := make(chan struct{})
	defer close(release)

	var stuck sync.WaitGroup
	stuck.Go(func() { <-release })

	start := time.Now()
	if waitUntil(&stuck, start.Add(testBound)) {
		t.Error("stuck work: waitUntil = true, want false")
	}

	if elapsed := time.Since(start); elapsed < testBound || elapsed > testBound+testStopSlack {
		t.Errorf("waitUntil returned after %v, want about %v", elapsed, testBound)
	}
}
