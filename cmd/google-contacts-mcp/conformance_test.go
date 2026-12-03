package main

import (
	"net/http/httptest"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/mcpauth/conformance"
)

// TestConformanceGC runs the shared authorization suite against the server as
// serve wires it. Each case's upstream is replaced by the server's own Google
// sign-in against a fake Google, which signs every browser in as one Google
// account: the suite then covers the Google adapter too.
func TestConformanceGC(t *testing.T) {
	t.Parallel()

	conformance.Run(t, func(t *testing.T, _ mcpauth.Upstream, opts mcpauth.Config) *httptest.Server {
		t.Helper()

		return newTestApp(t, opts).srv
	})
}
