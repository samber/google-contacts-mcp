package tools

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/google-contacts-mcp/internal/obs"
)

const (
	secondToken  = "second-token"
	secondUserID = "user-2"

	// listenBody opens a stateless subscriptions/listen stream (protocol 2026-07-28).
	listenBody = `{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"notifications":{"toolsListChanged":true}}}`

	// streamOpen is the outcome of openListen for an accepted stream.
	streamOpen = "open"

	streamWait = 10 * time.Second
	// shortLifetime keeps lifetime tests fast; Deps accepts any positive value.
	shortLifetime = 300 * time.Millisecond
)

// limitHarness is a harness whose metrics registry and JSON log sink the test reads.
type limitHarness struct {
	*harness

	reg  *prometheus.Registry
	logs *syncBuffer
}

// newLimitHarness builds a harness with metrics and an info-level JSON logger.
func newLimitHarness(t *testing.T, opts ...harnessOption) *limitHarness {
	t.Helper()

	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))

	opts = append([]harnessOption{func(d *Deps) {
		d.Metrics = obs.NewMetrics(reg)
		d.Logger = logger
	}}, opts...)

	return &limitHarness{harness: newHarness(t, opts...), reg: reg, logs: logs}
}

// twoUsers accepts testToken (user-1) and secondToken (user-2).
func twoUsers(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
	if token == secondToken {
		ti, err := fakeVerifier(ctx, testToken, r)
		if err != nil {
			return nil, err
		}

		ti.UserID = secondUserID
		ti.Extra = map[string]any{mcpauthUserIDKey: secondUserID}

		return ti, nil
	}

	return fakeVerifier(ctx, token, r)
}

// stream is one open raw subscriptions/listen request.
type stream struct {
	resp   *http.Response
	cancel context.CancelFunc
	lines  chan string
	done   chan struct{}
	mu     sync.Mutex
	all    strings.Builder
}

// openListen opens a listen stream and waits for its first answer: the
// acknowledgement (accepted) or a JSON-RPC error (refused).
func openListen(t *testing.T, h *limitHarness, token string) (*stream, string) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL, strings.NewReader(listenBody))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", methodSubscriptionsListen)

	resp, err := http.DefaultClient.Do(req) //nolint:bodyclose // closed by the t.Cleanup below
	if err != nil {
		cancel()
		t.Fatal(err)
	}

	s := &stream{resp: resp, cancel: cancel, lines: make(chan string, 64), done: make(chan struct{})}

	go func() {
		defer close(s.done)
		defer close(s.lines)

		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			s.mu.Lock()
			s.all.WriteString(sc.Text() + "\n")
			s.mu.Unlock()

			s.lines <- sc.Text()
		}
	}()

	t.Cleanup(func() { cancel(); _ = resp.Body.Close() })

	// A plain JSON error answer has no SSE frame, and a stream that ends
	// before any frame is closed.
	deadline := time.After(streamWait)

	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				return s, "closed"
			}

			switch {
			case strings.Contains(line, "subscriptions/acknowledged"):
				return s, streamOpen
			case strings.Contains(line, `"error"`):
				return s, line
			}
		case <-deadline:
			t.Fatalf("no answer to the listen request within %v", streamWait)
		}
	}
}

// text returns everything read so far.
func (s *stream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.all.String()
}

// waitEnded fails unless the stream ends by itself within streamWait.
func (s *stream) waitEnded(t *testing.T) {
	t.Helper()

	select {
	case <-s.done:
	case <-time.After(streamWait):
		t.Fatal("stream still open")
	}
}

// eventually polls cond until it holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(streamWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func streamsInFlight(t *testing.T, h *limitHarness) float64 {
	t.Helper()

	return scalar(t, h.reg, "google_contacts_mcp_streams_in_flight")
}

func TestStreams_ServerCap(t *testing.T) {
	t.Parallel()

	h := newLimitHarness(t, func(d *Deps) { d.MaxInFlightStreams = 2 })

	first, got := openListen(t, h, testToken)
	if got != streamOpen {
		t.Fatalf("first stream = %q, want %s", got, streamOpen)
	}

	if _, got := openListen(t, h, testToken); got != streamOpen {
		t.Fatalf("second stream = %q, want %s", got, streamOpen)
	}

	_, got = openListen(t, h, testToken)
	if !strings.Contains(got, msgStreamsServerFull) {
		t.Fatalf("third stream = %q, want a refusal saying %q", got, msgStreamsServerFull)
	}

	if v := metricValue(t, h.reg, "google_contacts_mcp_streams_refused_total", map[string]string{"reason": "server_cap"}); v != 1 {
		t.Errorf("streams_refused_total{server_cap} = %v, want 1", v)
	}

	if v := streamsInFlight(t, h); v != 2 {
		t.Errorf("streams_in_flight = %v, want 2", v)
	}

	first.cancel()
	eventually(t, "the slot of the closed stream", func() bool { return streamsInFlight(t, h) == 1 })

	if _, got := openListen(t, h, testToken); got != streamOpen {
		t.Errorf("stream after one closed = %q, want %s", got, streamOpen)
	}
}

func TestStreams_PerUserCap(t *testing.T) {
	t.Parallel()

	h := newLimitHarness(t, func(d *Deps) {
		d.Verifier = twoUsers
		d.MaxInFlightStreams = 100
	})

	for i := range maxStreamsPerUser {
		if _, got := openListen(t, h, testToken); got != streamOpen {
			t.Fatalf("stream %d of user-1 = %q, want %s", i+1, got, streamOpen)
		}
	}

	_, got := openListen(t, h, testToken)
	if !strings.Contains(got, msgStreamsUserFull) {
		t.Fatalf("stream %d of user-1 = %q, want a refusal saying %q", maxStreamsPerUser+1, got, msgStreamsUserFull)
	}

	if _, got := openListen(t, h, secondToken); got != streamOpen {
		t.Errorf("first stream of user-2 = %q, want %s", got, streamOpen)
	}

	if v := metricValue(t, h.reg, "google_contacts_mcp_streams_refused_total", map[string]string{"reason": "user_cap"}); v != 1 {
		t.Errorf("streams_refused_total{user_cap} = %v, want 1", v)
	}

	// Fixed labels and the internal user id only, never the token or an error text.
	lines := h.logs.lines(t, "stream refused")
	if len(lines) != 1 {
		t.Fatalf("%d stream refused lines, want 1", len(lines))
	}

	if lines[0]["reason"] != "user_cap" || lines[0]["user_id"] != testUserID {
		t.Errorf("stream refused line = %v, want reason user_cap and user_id %s", lines[0], testUserID)
	}

	if strings.Contains(fmt.Sprint(lines[0]), testToken) {
		t.Errorf("stream refused line holds the token: %v", lines[0])
	}
}

func TestStreams_LifetimeEndsGracefully(t *testing.T) {
	t.Parallel()

	h := newLimitHarness(t, func(d *Deps) { d.MaxStreamLifetime = shortLifetime })

	s, got := openListen(t, h, testToken)
	if got != streamOpen {
		t.Fatalf("stream = %q, want %s", got, streamOpen)
	}

	s.waitEnded(t)

	body := s.text()
	if !strings.Contains(body, `"result"`) || strings.Contains(body, `"error"`) {
		t.Errorf("stream ended with %q, want the graceful result and no error", body)
	}

	eventually(t, "streams_in_flight back to 0", func() bool { return streamsInFlight(t, h) == 0 })

	if v := scalar(t, h.reg, "google_contacts_mcp_streams_expired_total"); v != 1 {
		t.Errorf("streams_expired_total = %v, want 1", v)
	}
}

func TestStreams_DrainingStillEndsStreams(t *testing.T) {
	t.Parallel()

	draining := make(chan struct{})
	h := newLimitHarness(t, func(d *Deps) {
		d.Draining = draining
		d.MaxStreamLifetime = time.Hour
	})

	s, got := openListen(t, h, testToken)
	if got != streamOpen {
		t.Fatalf("stream = %q, want %s", got, streamOpen)
	}

	close(draining)
	s.waitEnded(t)

	if body := s.text(); !strings.Contains(body, `"result"`) || strings.Contains(body, `"error"`) {
		t.Errorf("stream ended with %q, want the graceful result", body)
	}

	eventually(t, "streams_in_flight back to 0", func() bool { return streamsInFlight(t, h) == 0 })

	if v := scalar(t, h.reg, "google_contacts_mcp_streams_expired_total"); v != 0 {
		t.Errorf("streams_expired_total = %v after a drain, want 0", v)
	}
}

func TestStreams_ClientDisconnectReleases(t *testing.T) {
	t.Parallel()

	h := newLimitHarness(t, func(d *Deps) { d.MaxStreamLifetime = time.Hour })

	s, got := openListen(t, h, testToken)
	if got != streamOpen {
		t.Fatalf("stream = %q, want %s", got, streamOpen)
	}

	if v := streamsInFlight(t, h); v != 1 {
		t.Fatalf("streams_in_flight = %v, want 1", v)
	}

	s.cancel()
	_, _ = io.Copy(io.Discard, s.resp.Body)

	eventually(t, "streams_in_flight back to 0", func() bool { return streamsInFlight(t, h) == 0 })

	if v := scalar(t, h.reg, "google_contacts_mcp_streams_expired_total"); v != 0 {
		t.Errorf("streams_expired_total = %v after a disconnect, want 0", v)
	}
}

func TestStreams_ZeroDepsDisableTheBounds(t *testing.T) {
	t.Parallel()

	h := newLimitHarness(t)

	for i := range maxStreamsPerUser {
		if _, got := openListen(t, h, testToken); got != streamOpen {
			t.Fatalf("stream %d = %q, want %s", i+1, got, streamOpen)
		}
	}

	// The per-user cap is not a Deps setting: it applies whenever the
	// middleware runs.
	if _, got := openListen(t, h, testToken); !strings.Contains(got, msgStreamsUserFull) {
		t.Errorf("stream over the per-user cap = %q, want a refusal", got)
	}
}

func TestStreamRegistry(t *testing.T) {
	t.Parallel()

	r := newStreamRegistry()

	rel1, reason := r.acquire("a", 3, 2)
	if reason != "" {
		t.Fatalf("first acquire refused: %s", reason)
	}

	rel2, _ := r.acquire("a", 3, 2)

	if _, reason := r.acquire("a", 3, 2); reason != reasonUserCap {
		t.Errorf("third stream of a = %q, want %s", reason, reasonUserCap)
	}

	rel3, _ := r.acquire("b", 3, 2)

	if _, reason := r.acquire("c", 3, 2); reason != reasonServerCap {
		t.Errorf("fourth stream = %q, want %s", reason, reasonServerCap)
	}

	rel1()
	rel2()
	rel3()
	rel3() // a second release must not go negative

	if r.total != 0 || len(r.perUser) != 0 {
		t.Errorf("registry after every release: total %d, perUser %v, want empty", r.total, r.perUser)
	}
}
