package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// testStopTimeout and testStopReserve replace shutdownTimeout and
	// shutdownReserve in the tests that reach the drain deadline: short, so
	// they end quickly.
	testStopTimeout = 2 * time.Second
	testStopReserve = time.Second
	// testSlowRequest is how long the slow handler works: well inside the
	// drain bound.
	testSlowRequest = 300 * time.Millisecond
	// testSettle stands for the work a canceled handler does before it
	// returns (a tool call writing its outcome).
	testSettle = 100 * time.Millisecond
	// slowBody is what the slow handler answers once its work is done.
	slowBody = "done"
)

// shutdownServer is one server run by serveUntilDone under a short bound.
type shutdownServer struct {
	addr     string
	handlers *inFlight
	// stop starts the shutdown.
	stop context.CancelFunc
	// served receives what serveUntilDone returned.
	served chan error
}

// startShutdownServer serves h on a loopback port through serveUntilDone,
// as runServe does, with a stop bounded by timeout, of which reserve is kept
// after the drain. endStreams ends h's long-lived streams.
func startShutdownServer(t *testing.T, timeout, reserve time.Duration, h http.Handler, endStreams func()) *shutdownServer {
	t.Helper()

	log := slog.New(slog.DiscardHandler)

	reqCtx, stopRequests := context.WithCancel(context.Background())
	t.Cleanup(stopRequests)
	t.Cleanup(endStreams)

	handlers := newInFlight()
	srv := newHTTPServer(reqCtx, "127.0.0.1:0", handlers.track(h), log)

	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}

	serveCtx, stopServe := context.WithCancel(context.Background())
	t.Cleanup(stopServe)

	s := &shutdownServer{addr: ln.Addr().String(), handlers: handlers, stop: stopServe, served: make(chan error, 1)}
	plan := shutdownPlan{
		timeout: timeout, reserve: reserve,
		endStreams: endStreams, stopRequests: stopRequests, handlers: handlers,
	}

	go func() {
		_, err := serveUntilDone(serveCtx, log, []*http.Server{srv}, []net.Listener{ln}, plan)
		s.served <- err
	}()

	return s
}

// waitServed waits up to limit for serveUntilDone to return, and returns
// what it returned and how long it took since start.
func (s *shutdownServer) waitServed(t *testing.T, start time.Time, limit time.Duration) (time.Duration, error) {
	t.Helper()

	select {
	case err := <-s.served:
		return time.Since(start), err
	case <-time.After(limit):
		t.Fatalf("shutdown still running after %v", limit)
		return 0, nil
	}
}

// waitHandlers waits until n handlers run on s.
func (s *shutdownServer) waitHandlers(t *testing.T, n int) {
	t.Helper()

	deadline := time.Now().Add(serveWait)
	for s.handlers.count() != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d handlers running, want %d", s.handlers.count(), n)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// getAsync sends GET url in the background and delivers the body, or the
// error.
func getAsync(t *testing.T, url string) <-chan string {
	t.Helper()

	got := make(chan string, 1)

	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			got <- err.Error()
			return
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- err.Error()
			return
		}

		defer func() { _ = resp.Body.Close() }()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			got <- err.Error()
			return
		}

		got <- string(body)
	}()

	return got
}

// TestShutdownLetsSlowRequestFinish: a request in flight when the shutdown
// starts runs to its end, context intact, and the shutdown then ends at once
// without an error.
func TestShutdownLetsSlowRequestFinish(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})

	var canceled atomic.Bool

	_, endStreams := newDraining()
	s := startShutdownServer(t, serveWait, testStopReserve, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(testSlowRequest)
		canceled.Store(r.Context().Err() != nil)

		_, _ = io.WriteString(w, slowBody)
	}), endStreams)

	body := getAsync(t, "http://"+s.addr+"/")

	<-started

	start := time.Now()

	s.stop()

	took, err := s.waitServed(t, start, serveWait)
	if err != nil {
		t.Errorf("serveUntilDone = %v, want nil after a clean drain", err)
	}

	if took >= serveWait-testStopReserve {
		t.Errorf("shutdown took %v: it waited for the drain bound", took)
	}

	if got := <-body; got != slowBody {
		t.Errorf("response = %q, want %q", got, slowBody)
	}

	if canceled.Load() {
		t.Error("the slow request's context was canceled before it finished")
	}
}

// TestShutdownCancelsStuckRequestAtDeadline: a request still running at the
// drain deadline is canceled then, the shutdown waits for its handler to
// return before it ends, and it reports the deadline, so the process exits
// with a failure.
func TestShutdownCancelsStuckRequestAtDeadline(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})

	var canceledAt, returnedAt atomic.Int64

	_, endStreams := newDraining()
	s := startShutdownServer(t, testStopTimeout, testStopReserve, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		canceledAt.Store(time.Now().UnixNano())
		time.Sleep(testSettle)
		returnedAt.Store(time.Now().UnixNano())
	}), endStreams)

	_ = getAsync(t, "http://"+s.addr+"/")

	<-started

	start := time.Now()

	s.stop()

	took, err := s.waitServed(t, start, serveWait)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("serveUntilDone = %v, want context.DeadlineExceeded", err)
	}

	if bound := testStopTimeout - testStopReserve; took < bound {
		t.Errorf("shutdown took %v, want at least the drain bound %v", took, bound)
	}

	if took > testStopTimeout+time.Second {
		t.Errorf("shutdown took %v, want about the %v bound", took, testStopTimeout)
	}

	if at := time.Unix(0, canceledAt.Load()).Sub(start); canceledAt.Load() == 0 || at < testStopTimeout-testStopReserve {
		t.Errorf("handler canceled %v after the stop, want at the drain deadline %v", at, testStopTimeout-testStopReserve)
	}

	if returnedAt.Load() == 0 {
		t.Error("shutdown ended before the canceled handler returned")
	}
}

func TestWaitUntil(t *testing.T) {
	t.Parallel()

	var done sync.WaitGroup
	done.Go(func() {})

	if !waitUntil(&done, time.Now().Add(serveWait)) {
		t.Error("finished work: waitUntil = false, want true")
	}

	release := make(chan struct{})
	defer close(release)

	var stuck sync.WaitGroup
	stuck.Go(func() { <-release })

	start := time.Now()
	if waitUntil(&stuck, start.Add(testSlowRequest)) {
		t.Error("stuck work: waitUntil = true, want false")
	}

	if elapsed := time.Since(start); elapsed < testSlowRequest || elapsed > serveWait {
		t.Errorf("waitUntil returned after %v, want about %v", elapsed, testSlowRequest)
	}
}
