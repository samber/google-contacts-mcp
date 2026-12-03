package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/google-contacts-mcp/internal/contacts"
)

// streamWait bounds how long a test waits for a listen stream to open or end.
const streamWait = 5 * time.Second

// listenCounter wraps the handler and counts the subscriptions/listen
// requests still being served.
type listenCounter struct {
	next   http.Handler
	active atomic.Int32
}

func (c *listenCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	r.Body = io.NopCloser(bytes.NewReader(body))

	var msg struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &msg) == nil && msg.Method == methodSubscriptionsListen {
		c.active.Add(1)
		defer c.active.Add(-1)
	}

	c.next.ServeHTTP(w, r)
}

// waitActive waits until n listen requests are being served.
func (c *listenCounter) waitActive(t *testing.T, n int32) {
	t.Helper()

	deadline := time.Now().Add(streamWait)
	for c.active.Load() != n {
		if time.Now().After(deadline) {
			t.Fatalf("listen requests in flight = %d, want %d", c.active.Load(), n)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// TestStopping_EndsListenStreamsOnly checks that closing Deps.Stopping ends an
// open subscriptions/listen stream, which never ends on its own and would
// hold the shutdown drain, while ordinary tool calls keep working.
func TestStopping_EndsListenStreamsOnly(t *testing.T) {
	t.Parallel()

	stopping := make(chan struct{})
	counter := &listenCounter{}
	h := newHarnessWrapped(t, func(next http.Handler) http.Handler {
		counter.next = next
		return counter
	}, func(d *Deps) { d.Stopping = stopping })
	h.people.put(contacts.Contact{GivenName: testGivenName})

	// A client with a tools/list_changed handler opens a listen stream at
	// connect under the 2026-07-28 protocol, as assistants do.
	client := mcp.NewClient(&mcp.Implementation{Name: "listening-client", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {},
	})

	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             h.srv.URL,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: testToken}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2026-07-28"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	t.Cleanup(func() { _ = cs.Close() })

	counter.waitActive(t, 1)

	var before SearchOutput
	h.ok(toolSearchContacts, map[string]any{argQuery: testGivenName}, &before)

	close(stopping)
	counter.waitActive(t, 0)

	var after SearchOutput
	h.ok(toolSearchContacts, map[string]any{argQuery: testGivenName}, &after)

	if len(after.Contacts) != 1 {
		t.Errorf("tool call after stopping: contacts = %+v, want 1", after.Contacts)
	}
}

// TestEndStreamsWhenStopping_BodyReachesNextIntact checks that recognizing a
// listen request leaves the body whole for the MCP handler, whatever its size.
func TestEndStreamsWhenStopping_BodyReachesNextIntact(t *testing.T) {
	t.Parallel()

	listen := `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{}}`
	big := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"pad":"` +
		string(bytes.Repeat([]byte("x"), 2*maxListenPeek)) + `"}}`

	for name, body := range map[string]string{"listen": listen, "larger than the peek": big} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var got []byte

			h := endStreamsWhenStopping(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				var err error
				if got, err = io.ReadAll(r.Body); err != nil {
					t.Errorf("read body: %v", err)
				}
			}), make(chan struct{}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(body))
			h.ServeHTTP(httptest.NewRecorder(), req)

			if string(got) != body {
				t.Errorf("next read %d bytes, want the %d sent", len(got), len(body))
			}
		})
	}
}
