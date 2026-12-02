package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/google-contacts-mcp/internal/config"
	"github.com/samber/google-contacts-mcp/internal/crypto"
	"github.com/samber/google-contacts-mcp/internal/googleauth/googletest"
	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/mcpauth/conformance"
	"github.com/samber/google-contacts-mcp/internal/obs"
	"github.com/samber/google-contacts-mcp/internal/store"
)

const (
	testKeys = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	// fakeGooglePrefix is where the fake Google is served, on the app's own
	// origin: the conformance browser follows redirects on that origin only,
	// and Google's sign-in is one more redirect in the flow.
	fakeGooglePrefix = "/fake-google"
	// testRateLimit is generous: no test here exercises the limits.
	testRateLimit = 1000
	// testClientRedirect is the redirect URI of the client the tests register.
	testClientRedirect = "https://client.example.com/callback"
)

// testApp is the server as serve wires it, with Google faked.
type testApp struct {
	srv    *httptest.Server
	google *googletest.Server
	st     *store.Store
}

// newTestApp builds the server serve builds, at a new httptest URL, with the
// fake Google behind its Google sign-in. opts goes to mcpauth.New as given,
// apart from Issuer and Resource, which name the test server.
func newTestApp(t *testing.T, opts mcpauth.Config) *testApp {
	t.Helper()

	outer := http.NewServeMux()
	srv := httptest.NewServer(outer)
	t.Cleanup(srv.Close)

	opts.Issuer = srv.URL
	opts.Resource = srv.URL + "/mcp"

	fake := googletest.New(t, srv.URL+fakeGooglePrefix)
	outer.Handle(fakeGooglePrefix+"/", http.StripPrefix(fakeGooglePrefix, fake.Handler()))

	st := openTestStore(t)

	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	a, err := newApp(appDeps{
		cfg: config.Config{
			BaseURL: base, GoogleClientID: googletest.ClientID, GoogleClientSecret: googletest.ClientSecret,
			EnableDCR: opts.EnableDCR, RateLimitReads: testRateLimit, RateLimitWrites: testRateLimit,
		},
		auth:      opts,
		st:        st,
		authStore: st.AuthStore(opts.Now),
		google:    fake.UpstreamConfig(""),
		idTokens:  fake.Verifier(),
		log:       log,
		metrics:   obs.NewMetrics(prometheus.NewRegistry()),
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}

	outer.Handle("/", a.handler)

	return &testApp{srv: srv, google: fake, st: st}
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "db.sqlite"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	return st
}

// servedAuthConfig is the authorization config serve builds.
func servedAuthConfig(t *testing.T, log *slog.Logger) mcpauth.Config {
	t.Helper()

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	cfg := config.Config{BaseURL: &url.URL{Scheme: "https", Host: "contacts.example.com"}, EnableDCR: true}

	return authConfig(cfg, kr, log, obs.NewMetrics(prometheus.NewRegistry()))
}

// connectClient runs an MCP client's whole sign-in against a and returns its
// access token: registration, consent, Google, code exchange.
func connectClient(t *testing.T, a *testApp) string {
	t.Helper()

	clientID := registerClient(t, a.srv.URL)

	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {testClientRedirect},
		"state": {"client-state-1"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"}, "resource": {a.srv.URL + "/mcp"},
	}

	b := conformance.NewBrowser(t, a.srv.URL)
	back := b.Follow(b.Consent(b.Get("/oauth/authorize?"+q.Encode()), conformance.ActionApprove))

	loc := back.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), testClientRedirect) || loc.Query().Get("code") == "" {
		t.Fatalf("sign-in ended with %d %v, want a code for the client: %s", back.Status, loc, back.Body)
	}

	tok := postForm(t, a.srv.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "redirect_uri": {testClientRedirect},
		"client_id": {clientID}, "code_verifier": {verifier}, "resource": {a.srv.URL + "/mcp"},
	})

	access, ok := tok["access_token"].(string)
	if !ok || access == "" {
		t.Fatalf("token response without an access token: %v", tok)
	}

	return access
}

func registerClient(t *testing.T, base string) string {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"client_name": "Test client", "redirect_uris": []string{testClientRedirect}, "token_endpoint_auth_method": "none",
	})
	if err != nil {
		t.Fatalf("marshal registration: %v", err)
	}

	doc := send(t, http.MethodPost, base+"/oauth/register", "application/json", string(body), http.StatusCreated)

	id, ok := doc["client_id"].(string)
	if !ok || id == "" {
		t.Fatalf("registration without a client_id: %v", doc)
	}

	return id
}

func postForm(t *testing.T, target string, form url.Values) map[string]any {
	t.Helper()

	return send(t, http.MethodPost, target, "application/x-www-form-urlencoded", form.Encode(), http.StatusOK)
}

func send(t *testing.T, method, target, contentType, body string, want int) map[string]any {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", contentType)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", target, err)
	}

	if resp.StatusCode != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, target, resp.StatusCode, want, raw)
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode %s: %v", target, err)
	}

	return doc
}

// bearer adds an access token to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)

	return http.DefaultTransport.RoundTrip(r)
}

// TestApp_UserIDReachesTools: the user id Google's sign-in returned travels
// in the access token to the tool handler, which calls Google as that user.
func TestApp_UserIDReachesTools(t *testing.T) {
	t.Parallel()

	logs := conformance.NewLogRecorder()
	a := newTestApp(t, servedAuthConfig(t, logs.Logger()))
	token := connectClient(t, a)

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)

	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: a.srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token: token}},
		MaxRetries: -1, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	t.Cleanup(func() { _ = cs.Close() })

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_contact_groups", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("list_contact_groups = %+v, err %v", res, err)
	}

	user, err := a.st.UserBySubOrEmail(context.Background(), googletest.DefaultSub)
	if err != nil {
		t.Fatalf("signed-in user not stored: %v", err)
	}

	if got := a.google.PeopleAuthorizations(); !slices.Equal(got, []string{"Bearer " + googletest.AccessToken}) {
		t.Errorf("People API calls carried %v, want the user's Google access token once", got)
	}

	var logged []string

	for _, r := range logs.Records() {
		if r.Message == "tool call" {
			logged = append(logged, r.Attrs["user_id"])
		}
	}

	if !slices.Equal(logged, []string{user.ID}) {
		t.Errorf("tool call logged user ids %v, want [%s]", logged, user.ID)
	}
}

// TestApp_MCPChallengeOnEveryMethod: an unauthenticated request to /mcp gets
// the RFC 9728 challenge whatever its method, so a client that opens with GET
// still discovers the authorization server.
func TestApp_MCPChallengeOnEveryMethod(t *testing.T) {
	t.Parallel()

	a := newTestApp(t, servedAuthConfig(t, nil))

	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		req, err := http.NewRequestWithContext(t.Context(), method, a.srv.URL+"/mcp", nil)
		if err != nil {
			t.Fatalf("request: %v", err)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /mcp: %v", method, err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
			t.Errorf("%s /mcp = %d %q, want 401 with resource_metadata", method, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
}
