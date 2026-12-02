package conformance

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
)

// FakeUpstream is an Upstream that signs every user in as one fixed user.
type FakeUpstream struct {
	userID string
}

// NewFakeUpstream returns an upstream whose sign-in always yields userID.
func NewFakeUpstream(userID string) *FakeUpstream {
	return &FakeUpstream{userID: userID}
}

// Start implements mcpauth.Upstream; the fake has no provider page to visit.
func (f *FakeUpstream) Start(http.ResponseWriter, *http.Request, *mcpauth.Pending) error {
	return nil
}

// Finish implements mcpauth.Upstream.
func (f *FakeUpstream) Finish(http.ResponseWriter, *http.Request, *mcpauth.Pending) (mcpauth.FinishResult, error) {
	return mcpauth.FinishResult{UserID: f.userID}, nil
}

// ClientHost is a TLS server that serves the documents a case edits: CIMD
// documents and key sets, by path.
type ClientHost struct {
	// Server is the TLS server; its URL is the base of every document URL.
	Server *httptest.Server

	mu   sync.Mutex
	docs map[string][]byte
}

// NewFakeClientHost starts the TLS host and stops it when the test ends.
func NewFakeClientHost(t *testing.T) *ClientHost {
	t.Helper()

	h := &ClientHost{docs: map[string][]byte{}}
	h.Server = httptest.NewUnstartedServer(http.HandlerFunc(h.serve))
	h.Server.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	h.Server.StartTLS()
	t.Cleanup(h.Server.Close)

	return h
}

// Set publishes body at path as JSON, replacing any earlier document.
func (h *ClientHost) Set(path string, body []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.docs[path] = body
}

// Remove makes path answer 404.
func (h *ClientHost) Remove(path string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.docs, path)
}

func (h *ClientHost) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	body, ok := h.docs[r.URL.Path]
	h.mu.Unlock()

	if !ok {
		http.NotFound(w, r)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
