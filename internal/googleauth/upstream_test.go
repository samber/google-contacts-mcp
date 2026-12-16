package googleauth_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samber/google-contacts-mcp/internal/config"
	"github.com/samber/google-contacts-mcp/internal/crypto"
	"github.com/samber/google-contacts-mcp/internal/google"
	"github.com/samber/google-contacts-mcp/internal/googleauth"
	"github.com/samber/google-contacts-mcp/internal/googleauth/googletest"
	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/store"
)

const (
	// testCorpDomain is a Google Workspace domain of the domain cases.
	testCorpDomain = "corp.example"

	testKey      = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	testIssuer   = "https://mcp.example.com"
	testCallback = "/oauth/google/callback"
	testSecret   = "0123456789abcdef0123456789abcdef"
	// testPendingID is the sign-in id, sent to Google as the state.
	testPendingID = "pending-1"
)

// env is the adapter wired to a fake Google, a temporary store and a real
// mcpauth server that renders its pages.
type env struct {
	t      *testing.T
	google *googletest.Server
	st     *store.Store
	up     *googleauth.Upstream
	logs   *bytes.Buffer
}

func newEnv(t *testing.T, allowedDomains ...string) *env {
	t.Helper()

	kr, err := crypto.ParseKeyring(testKey)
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

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	fake := googletest.New(t, srv.URL)
	mux.Handle("/", fake.Handler())

	logs := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	gup := google.NewUpstream(fake.UpstreamConfig(testIssuer+testCallback), st, srv.Client())
	up := googleauth.New(config.Config{AllowedDomains: allowedDomains}, st, gup, fake.Verifier(), log)

	pages, err := mcpauth.New(mcpauth.Config{
		Issuer:        testIssuer,
		Scope:         "contacts",
		RefreshTTL:    time.Hour,
		CallbackPath:  testCallback,
		Secret:        []byte(testSecret),
		PageTemplates: googleauth.PageTemplates(),
		Logger:        log,
	}, st.AuthStore(nil), up)
	if err != nil {
		t.Fatalf("mcpauth.New: %v", err)
	}

	up.UsePages(pages)

	return &env{t: t, google: fake, st: st, up: up, logs: logs}
}

// start runs Start for a new MCP sign-in and returns it with the URL it
// sends the browser to.
func (e *env) start() (*mcpauth.Pending, *url.URL) {
	e.t.Helper()

	p := &mcpauth.Pending{ID: testPendingID, Kind: mcpauth.KindMCP}
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(e.t.Context(), http.MethodPost, testIssuer+"/oauth/consent", nil)

	if err := e.up.Start(rec, req, p); err != nil {
		e.t.Fatalf("Start: %v", err)
	}

	if rec.Code != http.StatusSeeOther {
		e.t.Fatalf("Start status = %d, want 303", rec.Code)
	}

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		e.t.Fatalf("parse Location: %v", err)
	}

	return p, loc
}

// callback follows Google's sign-in for p and returns the callback request
// Google sends the browser back with.
func (e *env) callback(authURL *url.URL) *http.Request {
	e.t.Helper()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodGet, authURL.String(), nil)
	if err != nil {
		e.t.Fatalf("request: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatalf("GET auth: %v", err)
	}

	if err := resp.Body.Close(); err != nil {
		e.t.Fatalf("close: %v", err)
	}

	if resp.StatusCode != http.StatusFound {
		e.t.Fatalf("fake Google answered %d", resp.StatusCode)
	}

	return httptest.NewRequestWithContext(e.t.Context(), http.MethodGet, resp.Header.Get("Location"), nil)
}

// signIn runs a whole sign-in and returns Finish's result, what it wrote and
// its error.
func (e *env) signIn() (mcpauth.FinishResult, *httptest.ResponseRecorder, error) {
	e.t.Helper()

	p, authURL := e.start()
	rec := httptest.NewRecorder()
	res, err := e.up.Finish(rec, e.callback(authURL), p)

	return res, rec, err
}

// wantConnected checks a sign-in that stored the user and their Google grant.
func (e *env) wantConnected(res mcpauth.FinishResult, err error, sub string) {
	e.t.Helper()

	if err != nil {
		e.t.Fatalf("Finish: %v", err)
	}

	u, err := e.st.UserBySubOrEmail(context.Background(), sub)
	if err != nil {
		e.t.Fatalf("user not stored: %v", err)
	}

	if res.UserID != u.ID || res.AppStep {
		e.t.Errorf("result = %+v, want user %s", res, u.ID)
	}

	tok, err := e.st.GoogleToken(context.Background(), u.ID)
	if err != nil || tok.RefreshToken != googletest.RefreshToken || tok.AccessToken != googletest.AccessToken {
		e.t.Errorf("google token = %+v, err %v; want the exchanged pair", tok, err)
	}
}

// wantRefused checks a sign-in refused with a page of status naming every
// want, that stored no user.
func (e *env) wantRefused(err error, rec *httptest.ResponseRecorder, status int, want ...string) {
	e.t.Helper()

	if err == nil {
		e.t.Fatal("Finish accepted the sign-in")
	}

	if rec.Code != status {
		e.t.Errorf("status = %d, want %d: %s", rec.Code, status, rec.Body)
	}

	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		e.t.Errorf("page lacks the pages' security headers: %v", rec.Header())
	}

	for _, w := range want {
		if !strings.Contains(rec.Body.String(), w) {
			e.t.Errorf("page lacks %q: %s", w, rec.Body)
		}
	}

	if _, err := e.st.UserBySubOrEmail(context.Background(), googletest.DefaultSub); !errors.Is(err, store.ErrNotFound) {
		e.t.Errorf("refused user stored: %v", err)
	}
}

func TestGoogleUpstream_StartRedirectsWithPKCEAndNonce(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	p, loc := e.start()

	q := loc.Query()
	for key, want := range map[string]string{
		"state":                 testPendingID,
		"client_id":             googletest.ClientID,
		"redirect_uri":          testIssuer + testCallback,
		"code_challenge_method": "S256",
		"access_type":           "offline",
		"prompt":                "consent",
	} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	if q.Get("code_challenge") == "" || q.Get("nonce") == "" {
		t.Errorf("auth URL lacks a PKCE challenge or a nonce: %s", loc)
	}

	if len(p.AppData()) == 0 {
		t.Error("Start kept no data for Finish")
	}

	// A second sign-in gets its own verifier and nonce.
	_, again := e.start()
	if again.Query().Get("nonce") == q.Get("nonce") || again.Query().Get("code_challenge") == q.Get("code_challenge") {
		t.Error("two sign-ins share a nonce or a PKCE challenge")
	}
}

func TestGoogleUpstream_FinishStoresUserAndGoogleGrant(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	res, _, err := e.signIn()
	e.wantConnected(res, err, googletest.DefaultSub)

	for _, secret := range []string{googletest.AccessToken, googletest.RefreshToken} {
		if strings.Contains(e.logs.String(), secret) {
			t.Errorf("logs hold a Google token: %s", e.logs)
		}
	}
}

// TestGoogleUpstream_AllowedDomains: --allowed-domains admits a Workspace
// account by its hd claim, and a bare e-mail domain only for the domains
// Google issues addresses on.
func TestGoogleUpstream_AllowedDomains(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		allowed []string
		email   string
		hd      string
		// refused is the domain the refusal page names; empty when admitted.
		refused string
	}{
		{name: "empty list admits everyone", email: "ada@example.com"},
		{name: "empty list admits a workspace account", email: "ada@" + testCorpDomain, hd: testCorpDomain},
		{name: "hd listed", allowed: []string{testCorpDomain}, email: "alice@" + testCorpDomain, hd: "Corp.Example"},
		{name: "hd listed whatever the e-mail", allowed: []string{testCorpDomain}, email: "alice@elsewhere.example", hd: testCorpDomain},
		{name: "hd not listed", allowed: []string{testCorpDomain}, email: "alice@" + testCorpDomain, hd: "other.example", refused: "other.example"},
		{name: "consumer account on a listed company address", allowed: []string{testCorpDomain}, email: "alice@" + testCorpDomain, refused: testCorpDomain},
		{name: "gmail listed", allowed: []string{"gmail.com"}, email: "Alice@Gmail.com"},
		{name: "googlemail not listed", allowed: []string{"gmail.com"}, email: "alice@googlemail.com", refused: "googlemail.com"},
		{name: "consumer domain not listed", allowed: []string{"example.org"}, email: "Ada@Example.com", refused: "example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := newEnv(t, tt.allowed...)
			e.google.Configure(func(b *googletest.Behavior) { b.Email, b.HD = tt.email, tt.hd })

			res, rec, err := e.signIn()
			if tt.refused == "" {
				e.wantConnected(res, err, googletest.DefaultSub)
				return
			}

			e.wantRefused(err, rec, http.StatusForbidden, "Account not allowed", tt.refused, "not allowed on this server")
		})
	}
}

func TestGoogleUpstream_ContactsScopeNotGranted(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.google.Configure(func(b *googletest.Behavior) { b.Scope = "openid email" })

	_, rec, err := e.signIn()
	e.wantRefused(err, rec, http.StatusForbidden, "Permission missing on Google",
		"<strong>see, edit, download and permanently delete your contacts</strong>")

	// A Pending built by hand has no authorization request to replay: no button.
	if strings.Contains(rec.Body.String(), "Authorize on Google again") {
		t.Errorf("page offers a retry for a sign-in with no authorization request: %s", rec.Body)
	}
}

func TestGoogleUpstream_EmailNotVerified(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.google.Configure(func(b *googletest.Behavior) { b.EmailVerified = false })

	_, rec, err := e.signIn()
	e.wantRefused(err, rec, http.StatusForbidden, "E-mail not verified", "Verify it in your Google account")
}

func TestGoogleUpstream_NonceMismatchRefused(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.google.Configure(func(b *googletest.Behavior) { b.Nonce = "nonce-of-another-sign-in" })

	_, rec, err := e.signIn()
	e.wantRefused(err, rec, http.StatusBadGateway, "Google sign-in failed")
}

// TestGoogleUpstream_IDTokenRefused: a token response without an ID token,
// or with one issued to another client or by another issuer, ends in the
// failed-sign-in page and stores no user. The log names the ID token check.
func TestGoogleUpstream_IDTokenRefused(t *testing.T) {
	t.Parallel()

	const (
		logMissing  = "google returned no id token"
		logRejected = "google id token rejected"
	)

	cases := map[string]struct {
		configure func(b *googletest.Behavior)
		log       string
	}{
		"no id token": {func(b *googletest.Behavior) { b.NoIDToken = true }, logMissing},
		"foreign audience": {
			func(b *googletest.Behavior) { b.Audience = "other-client.apps.googleusercontent.com" }, logRejected,
		},
		"foreign issuer": {func(b *googletest.Behavior) { b.Issuer = "https://accounts.example.com" }, logRejected},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e := newEnv(t)
			e.google.Configure(tc.configure)

			_, rec, err := e.signIn()
			e.wantRefused(err, rec, http.StatusBadGateway, "Google sign-in failed")

			if !strings.Contains(e.logs.String(), tc.log) {
				t.Errorf("logs lack %q: %s", tc.log, e.logs)
			}
		})
	}
}

func TestGoogleUpstream_NoRefreshTokenRefused(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.google.Configure(func(b *googletest.Behavior) { b.NoRefreshToken = true })

	_, rec, err := e.signIn()
	e.wantRefused(err, rec, http.StatusBadGateway, "Google sign-in failed")
}

// TestGoogleUpstream_ExchangeNeedsStartsVerifier: the code exchange sends the
// PKCE verifier Start kept, so a code replayed into another sign-in fails, and
// the logs never hold the code.
func TestGoogleUpstream_ExchangeNeedsStartsVerifier(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	_, authURL := e.start()
	callback := e.callback(authURL)
	other, _ := e.start()

	rec := httptest.NewRecorder()
	_, err := e.up.Finish(rec, callback, other)
	e.wantRefused(err, rec, http.StatusBadGateway, "Google sign-in failed")

	if code := callback.URL.Query().Get("code"); strings.Contains(e.logs.String(), code) {
		t.Errorf("logs hold the Google code: %s", e.logs)
	}
}

func TestGoogleUpstream_FinishWithoutStartDataFails(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	_, authURL := e.start()

	rec := httptest.NewRecorder()
	_, err := e.up.Finish(rec, e.callback(authURL), &mcpauth.Pending{ID: testPendingID, Kind: mcpauth.KindMCP})
	e.wantRefused(err, rec, http.StatusInternalServerError, "Something went wrong")
}

// TestGoogleUpstream_NoPagesWritesNothing: without a renderer, Finish writes
// nothing, so the server shows its generic page.
func TestGoogleUpstream_NoPagesWritesNothing(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.up.UsePages(nil)
	e.google.Configure(func(b *googletest.Behavior) { b.EmailVerified = false })

	_, rec, err := e.signIn()
	if err == nil || rec.Code != http.StatusOK || rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Errorf("Finish = %v, wrote %d %v %q; want an error and nothing written", err, rec.Code, rec.Header(), rec.Body)
	}
}
