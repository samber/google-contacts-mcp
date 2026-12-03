package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// pathFakeGroups is the People API contactGroups list on the fake Google,
// which list_contact_groups calls.
const pathFakeGroups = fakeGooglePrefix + "/people/v1/contactGroups"

// blockingGroups is the People API contactGroups list, held until its
// request is canceled or the test ends.
type blockingGroups struct {
	started, release chan struct{}
	// markStarted closes started once, whatever the number of requests.
	markStarted func()
	// canceled receives true when the request was canceled.
	canceled chan bool
}

func newBlockingGroups(t *testing.T) *blockingGroups {
	t.Helper()

	b := &blockingGroups{started: make(chan struct{}), release: make(chan struct{}), canceled: make(chan bool, 1)}
	b.markStarted = sync.OnceFunc(func() { close(b.started) })

	t.Cleanup(func() { close(b.release) })

	return b
}

func (b *blockingGroups) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.markStarted()

	canceled := false

	select {
	case <-r.Context().Done():
		canceled = true
	case <-b.release:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"contactGroups":[]}`)
	}

	select {
	case b.canceled <- canceled:
	default:
	}
}

// TestShutdownEndsListenStreamAtStart: a subscriptions/listen stream never
// ends on its own; the shutdown ends it at once instead of holding the drain
// until its deadline, and ends without an error. waitServed's bound, far
// below the drain deadline, catches a stream that held it.
func TestShutdownEndsListenStreamAtStart(t *testing.T) {
	t.Parallel()

	a := newTestApp(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)))
	token := connectClient(t, a).access

	s := startShutdownServer(t, shutdownTimeout, shutdownReserve, *a.app.Load(), a.endStreams)

	// A handler for tools/list_changed makes the client open a listen stream.
	client := mcp.NewClient(&mcp.Implementation{Name: "listen-client", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {},
	})

	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + s.addr + "/mcp", HTTPClient: &http.Client{Transport: bearer{token: token}}, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect the listening client: %v", err)
	}

	t.Cleanup(func() { _ = cs.Close() })

	s.waitHandlers(t, 1)

	start := time.Now()

	s.stop()

	if _, err := s.waitServed(t, start, serveWait); err != nil {
		t.Errorf("serveUntilDone = %v, want nil: the listen stream held the drain", err)
	}

	if n := s.handlers.count(); n != 0 {
		t.Errorf("%d handlers still running after the shutdown", n)
	}
}

// TestShutdownCancelsInFlightToolCall: a tool call blocked on Google when
// the server stops keeps running until the drain deadline, is canceled then
// (its Google request too), and returns before the shutdown ends, so the
// store never closes under it.
func TestShutdownCancelsInFlightToolCall(t *testing.T) {
	t.Parallel()

	a := newTestApp(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)))
	token := connectClient(t, a).access

	groups := newBlockingGroups(t)
	a.outer.Handle("GET "+pathFakeGroups, groups)

	s := startShutdownServer(t, testStopTimeout, testStopReserve, *a.app.Load(), a.endStreams)

	go func() { _ = listContactGroupsAt(t, "http://"+s.addr+"/mcp", token) }()

	select {
	case <-groups.started:
	case <-time.After(serveWait):
		t.Fatal("the tool call never reached Google")
	}

	start := time.Now()

	s.stop()

	took, err := s.waitServed(t, start, serveWait)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("serveUntilDone = %v, want context.DeadlineExceeded", err)
	}

	if bound := testStopTimeout - testStopReserve; took < bound {
		t.Errorf("shutdown took %v: the tool call was canceled before the drain deadline %v", took, bound)
	}

	if took >= testStopTimeout {
		t.Errorf("shutdown took %v: the canceled tool call never returned", took)
	}

	if n := s.handlers.count(); n != 0 {
		t.Errorf("%d handlers still running after the shutdown", n)
	}

	select {
	case canceled := <-groups.canceled:
		if !canceled {
			t.Error("the Google request was answered, want it canceled")
		}
	case <-time.After(serveWait):
		t.Error("the Google request was never canceled")
	}
}
