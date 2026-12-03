package googletest_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/googleauth/googletest"
)

const (
	// testBase is where the fake is said to be served; these tests call its
	// handler directly.
	testBase = "https://google.example"
	// testRedirect is the redirect URI the tests register.
	testRedirect = "https://mcp.example.com/oauth/google/callback"
	// testState is the state the authorization requests carry.
	testState = "state-1"
)

// authorize sends the fake's authorization page a valid request whose
// redirect_uri is redirectURI.
func authorize(t *testing.T, fake *googletest.Server, redirectURI string) *httptest.ResponseRecorder {
	t.Helper()

	q := url.Values{
		"client_id":             {googletest.ClientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"state":                 {testState},
		"code_challenge":        {"challenge"},
		"code_challenge_method": {"S256"},
	}

	rec := httptest.NewRecorder()
	fake.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, testBase+"/auth?"+q.Encode(), nil))

	return rec
}

// TestServer_AuthRedirectsToRegisteredURI: the registered redirect URI gets
// the browser back with the state and a code.
func TestServer_AuthRedirectsToRegisteredURI(t *testing.T) {
	t.Parallel()

	fake := googletest.New(t, testBase)
	fake.UpstreamConfig(testRedirect)

	rec := authorize(t, fake, testRedirect)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302: %s", rec.Code, rec.Body)
	}

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}

	if got := loc.Scheme + "://" + loc.Host + loc.Path; got != testRedirect {
		t.Errorf("redirected to %q, want %q", got, testRedirect)
	}

	if loc.Query().Get("state") != testState || loc.Query().Get("code") == "" {
		t.Errorf("redirect query = %q, want the state and a code", loc.RawQuery)
	}
}

// TestServer_AuthRefusesUnregisteredRedirectURI: like Google, the fake
// answers 400 to any redirect URI other than the registered one, so it never
// sends the browser where the request says.
func TestServer_AuthRefusesUnregisteredRedirectURI(t *testing.T) {
	t.Parallel()

	for name, redirectURI := range map[string]string{
		"other host":        "https://attacker.example/oauth/google/callback",
		"other path":        "https://mcp.example.com/oauth/other/callback",
		"extra query":       testRedirect + "?next=https://attacker.example",
		"trailing slash":    testRedirect + "/",
		"none":              "",
		"relative":          "/oauth/google/callback",
		"scheme downgraded": "http://mcp.example.com/oauth/google/callback",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := googletest.New(t, testBase)
			fake.UpstreamConfig(testRedirect)

			rec := authorize(t, fake, redirectURI)
			if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
				t.Errorf("status = %d, Location = %q, want 400 and no redirect", rec.Code, rec.Header().Get("Location"))
			}
		})
	}
}

// TestServer_AuthRefusesBeforeRegistration: a fake whose UpstreamConfig was
// never called has no registered redirect URI and refuses every one.
func TestServer_AuthRefusesBeforeRegistration(t *testing.T) {
	t.Parallel()

	rec := authorize(t, googletest.New(t, testBase), testRedirect)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Errorf("status = %d, Location = %q, want 400 and no redirect", rec.Code, rec.Header().Get("Location"))
	}
}
