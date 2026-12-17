package tools

import (
	"net/http"
	"strconv"
	"sync/atomic"

	"github.com/samber/google-contacts-mcp/internal/obs"
)

const (
	// maxLiveSessions caps the MCP requests in flight at once. The endpoint
	// is stateless, so a live session is one open request. 1000 stays far
	// above normal traffic (tool calls last a few seconds) yet bounds memory
	// and goroutines when a client floods the endpoint.
	maxLiveSessions = 1000

	// liveRetryAfterSeconds tells a refused client when to retry: a tool call
	// ends within seconds, so a slot frees up quickly.
	liveRetryAfterSeconds = 1
)

// limitLive refuses a request with 503 while limit requests are in flight, and
// reports the live count and the refusals to m (nil disables metrics).
func limitLive(limit int64, m *obs.Metrics, next http.Handler) http.Handler {
	var live atomic.Int64

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Increment first, then check: two requests racing for the last slot
		// cannot both pass, and the refused one gives its slot back.
		if live.Add(1) > limit {
			live.Add(-1)
			m.SessionRefused()
			w.Header().Set("Retry-After", strconv.Itoa(liveRetryAfterSeconds))
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)

			return
		}

		m.SessionOpened()

		defer func() {
			live.Add(-1)
			m.SessionClosed()
		}()

		next.ServeHTTP(w, r)
	})
}
