package google

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/samber/google-contacts-mcp/internal/contacts"
	"github.com/samber/google-contacts-mcp/internal/store"
)

func TestAuthCodeURL(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	verifier := oauth2.GenerateVerifier()
	raw := env.up.AuthCodeURL("state-1", verifier, "nonce-1")

	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	sum := sha256.Sum256([]byte(verifier))
	want := map[string]string{
		"client_id":             "client-id",
		"redirect_uri":          "https://mcp.example.com/oauth/google/callback",
		"response_type":         "code",
		"scope":                 "openid email https://www.googleapis.com/auth/contacts",
		"state":                 "state-1",
		"access_type":           "offline",
		"prompt":                "consent",
		"code_challenge_method": "S256",
		"code_challenge":        base64.RawURLEncoding.EncodeToString(sum[:]),
		"nonce":                 "nonce-1",
	}

	q := u.Query()
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}

	if !strings.HasPrefix(raw, env.fake.srv.URL+"/auth?") {
		t.Errorf("url = %q", raw)
	}
}

func TestExchange_SendsVerifier(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.fake.newRefresh = "refresh-new"

	tok, err := env.up.Exchange(context.Background(), "code-1", "verifier-1")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}

	if tok.AccessToken != testAccessTokenNew || tok.RefreshToken != "refresh-new" {
		t.Errorf("token = %+v", tok)
	}

	_, body, _, _ := env.fake.last(routeToken)

	form, err := url.ParseQuery(string(body))
	if err != nil {
		t.Fatalf("ParseQuery: %v", err)
	}

	if form.Get("code") != "code-1" || form.Get("code_verifier") != "verifier-1" || form.Get("grant_type") != "authorization_code" {
		t.Errorf("token form = %v", form)
	}

	env.fake.tokenError = oauthErrInvalidGrant

	_, err = env.up.Exchange(context.Background(), "code-2", "verifier-2")
	if err == nil || strings.Contains(err.Error(), "secret detail") {
		t.Errorf("err = %v, want an error without the response body", err)
	}
}

func TestTokenSource_RefreshPersists(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.expireToken(t)

	ctx := context.Background()
	if _, err := env.people(t).Get(ctx, "people/c1"); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token hits = %d, want 1", n)
	}

	if _, _, auth, _ := env.fake.last(routeGet); auth != "Bearer access-new" {
		t.Errorf("Authorization = %q", auth)
	}

	_, body, _, _ := env.fake.last(routeToken)
	if form, _ := url.ParseQuery(string(body)); form.Get("refresh_token") != testRefreshToken || form.Get("grant_type") != "refresh_token" {
		t.Errorf("token form = %s", body)
	}

	got, err := env.st.GoogleToken(ctx, env.userID)
	if err != nil {
		t.Fatalf("GoogleToken: %v", err)
	}
	// Google omitted refresh_token: the stored one is kept.
	if got.AccessToken != testAccessTokenNew || got.RefreshToken != testRefreshToken || !got.Expiry.After(time.Now()) {
		t.Errorf("stored token = access %q refresh %q expiry %v", got.AccessToken, got.RefreshToken, got.Expiry)
	}

	// A rotated refresh token replaces the stored one.
	env.expireToken(t)

	env.fake.newRefresh = "refresh-2"
	if _, err := env.people(t).Get(ctx, "people/c1"); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got, err := env.st.GoogleToken(ctx, env.userID); err != nil || got.RefreshToken != "refresh-2" {
		t.Errorf("stored refresh = %q, err %v; want refresh-2", got.RefreshToken, err)
	}
}

func TestTokenSource_ConcurrentRefreshOnce(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.expireToken(t)
	// The delay keeps the first refresh in flight while the others arrive.
	env.fake.tokenDelay = 100 * time.Millisecond

	const workers = 20

	var wg sync.WaitGroup

	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			p, err := env.up.People(context.Background(), env.userID)
			if err == nil {
				_, err = p.Get(context.Background(), "people/c1")
			}

			errs <- err
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("Get: %v", err)
		}
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token hits = %d, want 1", n)
	}
}

func TestTokenSource_InvalidGrantDeletesUser(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.expireToken(t)
	env.fake.tokenError = oauthErrInvalidGrant

	var logs bytes.Buffer

	env.up.log = slog.New(slog.NewJSONHandler(&logs, nil))
	ctx := context.Background()

	_, err := env.people(t).Get(ctx, "people/c1")
	if !errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Fatalf("err = %v, want ErrUpstreamAuth", err)
	}

	var line struct {
		Level  string `json:"level"`
		Msg    string `json:"msg"`
		UserID string `json:"user_id"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("log = %q: %v", logs.String(), err)
	}

	if line.Level != "INFO" || line.Msg != "user disconnected" || line.UserID != env.userID || line.Reason != reasonGoogleRevoked {
		t.Errorf("log = %s, want an info \"user disconnected\" line with user_id and reason %s", logs.String(), reasonGoogleRevoked)
	}

	if strings.Contains(logs.String(), "@") {
		t.Errorf("log names an e-mail: %s", logs.String())
	}

	if strings.Contains(err.Error(), "secret detail") {
		t.Errorf("error leaks the token response body: %v", err)
	}

	if n := env.fake.count(routeGet); n != 0 {
		t.Errorf("people calls = %d, want 0", n)
	}

	if _, err := env.st.UserBySubOrEmail(ctx, "sub-1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UserBySubOrEmail err = %v, want ErrNotFound", err)
	}

	if _, err := env.up.People(ctx, env.userID); !errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Errorf("People after delete err = %v, want ErrUpstreamAuth", err)
	}
}

func TestTokenSource_OtherRefreshErrorKeepsUser(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.expireToken(t)
	env.fake.tokenError = "server_error"
	ctx := context.Background()

	_, err := env.people(t).Get(ctx, "people/c1")
	if err == nil || errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Fatalf("err = %v, want a plain error", err)
	}

	if strings.Contains(err.Error(), "secret detail") {
		t.Errorf("error leaks the token response body: %v", err)
	}

	if _, err := env.st.UserBySubOrEmail(ctx, "sub-1"); err != nil {
		t.Errorf("UserBySubOrEmail: %v, want the user kept", err)
	}
}

func TestRevoke(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	ctx := context.Background()
	if err := env.up.Revoke(ctx, testRefreshToken); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	env.fake.mu.Lock()
	forms := append([]string(nil), env.fake.revokedForm...)
	env.fake.mu.Unlock()

	if len(forms) != 1 {
		t.Fatalf("revoke calls = %d, want 1", len(forms))
	}

	if form, _ := url.ParseQuery(forms[0]); form.Get("token") != testRefreshToken {
		t.Errorf("revoke form = %q", forms[0])
	}

	env.fake.revokeCode = 400

	err := env.up.Revoke(ctx, testRefreshToken)
	if err == nil || strings.Contains(err.Error(), testRefreshToken) {
		t.Errorf("err = %v, want an error without the token", err)
	}
}

// reconsent stores a fresh grant, as the OAuth callback does when the user
// connects again while an old refresh is in flight.
func (e *testEnv) reconsent(t *testing.T) {
	t.Helper()

	if err := e.st.SaveGoogleToken(context.Background(), e.userID, store.GoogleToken{
		RefreshToken: "refresh-reconsent", AccessToken: "access-reconsent", Expiry: time.Now().Add(time.Hour),
	}); err != nil {
		t.Errorf("SaveGoogleToken: %v", err)
	}
}

func TestTokenSource_RefreshDoesNotOverwriteNewerGrant(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.expireToken(t)
	env.fake.onToken = func() { env.reconsent(t) }

	ctx := context.Background()
	if _, err := env.people(t).Get(ctx, "people/c1"); err != nil {
		t.Fatalf("Get: %v", err)
	}

	got, err := env.st.GoogleToken(ctx, env.userID)
	if err != nil {
		t.Fatalf("GoogleToken: %v", err)
	}

	if got.RefreshToken != "refresh-reconsent" || got.AccessToken != "access-reconsent" {
		t.Errorf("stored = refresh %q access %q; want the re-consent grant kept", got.RefreshToken, got.AccessToken)
	}

	if _, _, auth, _ := env.fake.last(routeGet); auth != "Bearer access-reconsent" {
		t.Errorf("Authorization = %q, want the newer grant's token", auth)
	}
}

func TestTokenSource_InvalidGrantKeepsUserWhoReconsented(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.expireToken(t)
	env.fake.tokenError = oauthErrInvalidGrant
	env.fake.onToken = func() { env.reconsent(t) }

	ctx := context.Background()
	if _, err := env.people(t).Get(ctx, "people/c1"); err != nil {
		t.Fatalf("Get: %v, want the newer grant used", err)
	}

	if _, err := env.st.UserBySubOrEmail(ctx, "sub-1"); err != nil {
		t.Fatalf("user deleted despite re-consent: %v", err)
	}

	if _, _, auth, _ := env.fake.last(routeGet); auth != "Bearer access-reconsent" {
		t.Errorf("Authorization = %q, want the newer grant's token", auth)
	}
}

// unauthorized makes the fake answer 401 to the first n requests on rt.
func (e *testEnv) unauthorized(rt string, n int32) {
	var served atomic.Int32

	e.fake.override = func(w http.ResponseWriter, _ *http.Request, got string) bool {
		if got != rt || served.Add(1) > n {
			return false
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		e.fake.write(w, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)

		return true
	}
}

func TestPeople401_RefreshInvalidGrantDeletesUser(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	// The stored access token is still valid: only Google knows it was revoked.
	env.unauthorized(routeGet, 1)
	env.fake.tokenError = oauthErrInvalidGrant
	ctx := context.Background()

	_, err := env.people(t).Get(ctx, "people/c1")
	if !errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Fatalf("err = %v, want ErrUpstreamAuth", err)
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token hits = %d, want 1", n)
	}

	if n := env.fake.count(routeGet); n != 1 {
		t.Errorf("people calls = %d, want 1", n)
	}

	if _, err := env.st.UserBySubOrEmail(ctx, "sub-1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UserBySubOrEmail err = %v, want ErrNotFound", err)
	}
}

func TestPeople401_RefreshOKRetriesOnce(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.unauthorized(routeGet, 1)

	ctx := context.Background()

	got, err := env.people(t).Get(ctx, "people/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.ResourceName != "people/c1" {
		t.Errorf("contact = %+v", got)
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token hits = %d, want 1", n)
	}

	if n := env.fake.count(routeGet); n != 2 {
		t.Errorf("people calls = %d, want 2", n)
	}

	if _, _, auth, _ := env.fake.last(routeGet); auth != "Bearer access-new" {
		t.Errorf("retry Authorization = %q, want the refreshed token", auth)
	}

	if tok, err := env.st.GoogleToken(ctx, env.userID); err != nil || tok.AccessToken != testAccessTokenNew {
		t.Errorf("stored access = %q, err %v; want access-new", tok.AccessToken, err)
	}
}

func TestPeople401_Twice_NoDelete(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.unauthorized(routeGet, 2)

	ctx := context.Background()

	_, err := env.people(t).Get(ctx, "people/c1")
	if !errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Fatalf("err = %v, want ErrUpstreamAuth", err)
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token hits = %d, want 1", n)
	}

	if n := env.fake.count(routeGet); n != 2 {
		t.Errorf("people calls = %d, want 2", n)
	}

	if _, err := env.st.UserBySubOrEmail(ctx, "sub-1"); err != nil {
		t.Errorf("UserBySubOrEmail: %v, want the user kept", err)
	}
}

func TestPeople401_WriteRetriedOnce(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.unauthorized(routeCreate, 1)

	ctx := context.Background()

	got, err := env.people(t).Create(ctx, contacts.Contact{GivenName: "Ada"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got.ResourceName != "people/new" {
		t.Errorf("contact = %+v", got)
	}

	if n := env.fake.count(routeCreate); n != 2 {
		t.Errorf("create calls = %d, want 2", n)
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token hits = %d, want 1", n)
	}
}

func TestPeople401_OtherRefreshErrorKeepsUser(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.unauthorized(routeGet, 1)
	env.fake.tokenError = "server_error"
	ctx := context.Background()

	_, err := env.people(t).Get(ctx, "people/c1")
	if err == nil || errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Fatalf("err = %v, want a plain refresh error", err)
	}

	if strings.Contains(err.Error(), "secret detail") {
		t.Errorf("error leaks the token response body: %v", err)
	}

	if n := env.fake.count(routeGet); n != 1 {
		t.Errorf("people calls = %d, want 1", n)
	}

	if _, err := env.st.UserBySubOrEmail(ctx, "sub-1"); err != nil {
		t.Errorf("UserBySubOrEmail: %v, want the user kept", err)
	}
}

// TestForceRefreshFailureDropsRejectedToken: Google rejected the cached,
// unexpired access token and the grant is revoked, so the forced refresh
// fails. The rejected token must not be handed out again.
func TestForceRefreshFailureDropsRejectedToken(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.fake.tokenError = oauthErrInvalidGrant

	p, ok := env.people(t).(*peopleClient)
	if !ok {
		t.Fatal("People did not return a *peopleClient")
	}

	if err := p.tokens.forceRefresh(); !errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Fatalf("forceRefresh err = %v, want ErrUpstreamAuth", err)
	}

	if tok, err := p.tokens.Token(); !errors.Is(err, contacts.ErrUpstreamAuth) {
		t.Errorf("Token = %+v, %v; want ErrUpstreamAuth", tok, err)
	}
}

// TestUserAgent_OnEveryGoogleCall checks that the code exchange, a token
// refresh, a People API call and a revoke all send the configured
// User-Agent, the People API one included although its client library sets
// its own.
func TestUserAgent_OnEveryGoogleCall(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	env := newTestEnv(t)

	if _, err := env.up.Exchange(ctx, "code-1", "verifier-1"); err != nil {
		t.Fatalf("Exchange: %v", err)
	}

	if got := env.fake.userAgent(routeToken); got != testUserAgent {
		t.Errorf("code exchange User-Agent = %q, want %q", got, testUserAgent)
	}

	env.expireToken(t)

	if _, err := env.people(t).Search(ctx, "ada", 10); err != nil {
		t.Fatalf("Search: %v", err)
	}

	for _, rt := range []string{routeToken, routeSearch} {
		if got := env.fake.userAgent(rt); got != testUserAgent {
			t.Errorf("%s User-Agent = %q, want %q", rt, got, testUserAgent)
		}
	}

	if err := env.up.Revoke(ctx, testRefreshToken); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	if got := env.fake.userAgent(routeRevoke); got != testUserAgent {
		t.Errorf("revoke User-Agent = %q, want %q", got, testUserAgent)
	}
}

// TestNewUpstream_KeepsCallerClient checks that adding the User-Agent leaves
// the caller's client untouched.
func TestNewUpstream_KeepsCallerClient(t *testing.T) {
	t.Parallel()

	base := &http.Client{Timeout: time.Second}
	NewUpstream(UpstreamConfig{UserAgent: testUserAgent}, nil, base)

	if base.Transport != nil || base.CheckRedirect != nil {
		t.Errorf("caller's client = %+v, want it unchanged", base)
	}
}

// TestNoRedirect_GoogleCallsNeverFollowed checks that a redirect from any
// Google endpoint comes back as an error and is never followed: oauth2 would
// put the bearer on the next hop, and a 307 would resend the client secret.
func TestNoRedirect_GoogleCallsNeverFollowed(t *testing.T) {
	t.Parallel()

	var elsewhere atomic.Int32

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)

		if r.Header.Get("Authorization") != "" {
			t.Errorf("redirect target got an Authorization header")
		}

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)

	ctx := context.Background()
	env := newTestEnv(t)
	env.fake.override = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
		w.Header().Set("Location", other.URL+"/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)

		return true
	}

	if _, err := env.people(t).Search(ctx, "ada", 10); err == nil {
		t.Error("Search through a redirect: err = nil, want an error")
	}

	if _, err := env.up.Exchange(ctx, "code-1", "verifier-1"); err == nil {
		t.Error("Exchange through a redirect: err = nil, want an error")
	}

	if err := env.up.Revoke(ctx, testRefreshToken); err == nil {
		t.Error("Revoke through a redirect: err = nil, want an error")
	}

	if n := elsewhere.Load(); n != 0 {
		t.Errorf("redirect target got %d requests, want 0", n)
	}
}

// testSecretBody is planted in Google's answers to prove it never reaches an error.
const testSecretBody = "SECRET-BODY-eyJhbGciOiJIUzI1NiJ9" //nolint:gosec // G101: a fake token planted to prove it never leaks

func TestTokenErrorsNeverContainBody(t *testing.T) {
	t.Parallel()

	cases := map[string]func(w http.ResponseWriter){
		"invalid_client": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"`+testSecretBody+`"}`)
		},
		"invalid_request": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_request","error_description":"`+testSecretBody+`"}`)
		},
		"plain 500": func(w http.ResponseWriter) {
			http.Error(w, testSecretBody+" "+testRefreshToken, http.StatusInternalServerError)
		},
		"200 without access token": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"refresh_token":"`+testSecretBody+`"}`)
		},
	}

	secrets := []string{testSecretBody, testRefreshToken, "client-secret", "code-secret", "verifier-secret"}

	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newTestEnv(t)
			env.expireToken(t)
			env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
				if rt != routeToken {
					return false
				}

				answer(w)

				return true
			}

			src := &userTokenSource{up: env.up, userID: env.userID, ctx: context.Background()}
			_, refreshErr := src.Token()
			_, exchangeErr := env.up.Exchange(context.Background(), "code-secret", "verifier-secret")

			for _, err := range []error{refreshErr, exchangeErr} {
				if err == nil {
					t.Fatal("want error")
				}

				for _, s := range secrets {
					if strings.Contains(err.Error(), s) {
						t.Errorf("error %q leaks %q", err, s)
					}
				}
			}
		})
	}
}

func TestCanceledCallerDoesNotAbortSharedRefresh(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.expireToken(t)
	env.up.warmed.Store(env.userID, true)

	entered := make(chan struct{})
	release := make(chan struct{})

	var once sync.Once

	env.fake.onToken = func() {
		once.Do(func() { close(entered) })
		<-release
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	errA := make(chan error, 1)

	// A tool call builds its People client on the request context, so caller
	// A's client carries ctxA.
	pA, err := env.up.People(ctxA, env.userID)
	if err != nil {
		t.Fatalf("People: %v", err)
	}

	go func() {
		_, err := pA.Search(ctxA, "ada", 10)
		errA <- err
	}()

	<-entered

	errB := make(chan error, 1)

	go func() {
		_, err := env.people(t).Search(context.Background(), "ada", 10)
		errB <- err
	}()

	cancelA()
	close(release)

	if err := <-errA; !errors.Is(err, context.Canceled) {
		t.Errorf("caller A err = %v, want context.Canceled", err)
	}

	if err := <-errB; err != nil {
		t.Errorf("caller B err = %v, want the search to succeed", err)
	}

	tok, err := env.st.GoogleToken(context.Background(), env.userID)
	if err != nil || tok.AccessToken != testAccessTokenNew {
		t.Errorf("stored token = %+v, %v; want the refreshed access token", tok, err)
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1", n)
	}
}

const (
	// drainHeld is how long a test watches Wait stay blocked on a refresh in
	// flight: long enough for a Wait that ignored the flight to return.
	drainHeld = 100 * time.Millisecond
	// drainBound bounds each wait of the draining tests, so a hang fails
	// the test instead of reaching go test's own timeout.
	drainBound = 10 * time.Second
)

// TestDrainingRefusesNewRefresh: once the stop started, a call whose token
// needs a refresh fails at once as Google unreachable (retry later), and no
// token request reaches Google. The stored grant stays for the next process.
func TestDrainingRefusesNewRefresh(t *testing.T) {
	t.Parallel()

	draining := make(chan struct{})
	close(draining)

	env := newDrainingTestEnv(t, draining)
	env.expireToken(t)

	_, err := env.people(t).Get(context.Background(), "people/c1")

	var ue contacts.UnreachableError
	if !errors.As(err, &ue) || !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Get err = %v, want contacts.UnreachableError wrapping ErrShuttingDown", err)
	}

	if n := env.fake.tokenHits.Load(); n != 0 {
		t.Errorf("token requests = %d, want 0", n)
	}

	if n := env.fake.count(routeGet); n != 0 {
		t.Errorf("People requests = %d, want 0", n)
	}

	tok, err := env.st.GoogleToken(context.Background(), env.userID)
	if err != nil || tok.RefreshToken != testRefreshToken {
		t.Errorf("stored token = %+v, %v; want the grant kept", tok, err)
	}
}

// TestDrainingSavesRefreshInFlight: a refresh already running when the stop
// starts runs to its end and saves its token; Wait returns only after that
// save, so the store, closed after Wait, never closes under it.
func TestDrainingSavesRefreshInFlight(t *testing.T) {
	t.Parallel()

	draining := make(chan struct{})
	env := newDrainingTestEnv(t, draining)
	env.expireToken(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseToken := sync.OnceFunc(func() { close(release) })
	// Registered after the fake Google's cleanup, so it runs first: a failed
	// test never leaves the token request holding the fake's Close.
	t.Cleanup(releaseToken)

	var once sync.Once

	env.fake.onToken = func() {
		once.Do(func() { close(entered) })
		<-release
	}

	p := env.people(t)
	called := make(chan error, 1)

	go func() {
		_, err := p.Get(context.Background(), "people/c1")
		called <- err
	}()

	select {
	case <-entered:
	case <-time.After(drainBound):
		t.Fatal("the refresh never reached Google")
	}

	close(draining)

	waitCtx, cancel := context.WithTimeout(context.Background(), drainBound)
	defer cancel()

	waited := make(chan error, 1)

	go func() { waited <- env.up.Wait(waitCtx) }()

	select {
	case err := <-waited:
		t.Fatalf("Wait = %v while the refresh was still running", err)
	case <-time.After(drainHeld):
	}

	releaseToken()

	if err := <-waited; err != nil {
		t.Fatalf("Wait: %v", err)
	}

	tok, err := env.st.GoogleToken(context.Background(), env.userID)
	if err != nil || tok.AccessToken != testAccessTokenNew {
		t.Errorf("stored token = %+v, %v; want the refreshed access token saved before Wait returned", tok, err)
	}

	if err := <-called; err != nil {
		t.Errorf("the call whose refresh was in flight: %v", err)
	}

	if n := env.fake.tokenHits.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1", n)
	}
}

// TestConfigPrintingRedactsSecret: printing or logging the config, or the
// Upstream built from it, never shows the client secret and still shows the
// other fields.
func TestConfigPrintingRedactsSecret(t *testing.T) {
	t.Parallel()

	const secret = "printed-client-secret-0123456789"

	cfg := UpstreamConfig{
		ClientID:     "printed-client-id",
		ClientSecret: secret,
		RedirectURL:  "https://mcp.example.com/oauth/google/callback",
		Endpoint: oauth2.Endpoint{ //nolint:gosec // G101: fake endpoint URLs, no credential
			AuthURL:  "https://accounts.example.com/auth",
			TokenURL: "https://accounts.example.com/token",
		},
		PeopleBaseURL: "https://people.example.com/",
		RevokeURL:     "https://accounts.example.com/revoke",
		UserAgent:     testUserAgent,
	}
	visible := []string{
		cfg.ClientID, cfg.RedirectURL, cfg.Endpoint.AuthURL, cfg.Endpoint.TokenURL,
		cfg.PeopleBaseURL, cfg.RevokeURL, cfg.UserAgent,
	}

	var logs bytes.Buffer

	slog.New(slog.NewJSONHandler(&logs, nil)).Info("config", slog.Any("cfg", cfg))

	outputs := map[string]string{
		"%v":   fmt.Sprintf("%v", cfg),
		"%+v":  fmt.Sprintf("%+v", cfg),
		"%#v":  fmt.Sprintf("%#v", cfg),
		"&%+v": fmt.Sprintf("%+v", &cfg),
		"&%#v": fmt.Sprintf("%#v", &cfg),
		"slog": logs.String(),
	}
	for name, out := range outputs {
		if strings.Contains(out, secret) {
			t.Errorf("%s leaks the client secret: %s", name, out)
		}

		for _, want := range visible {
			if !strings.Contains(out, want) {
				t.Errorf("%s lacks %q: %s", name, want, out)
			}
		}
	}

	up := NewUpstream(cfg, nil, nil)
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		if out := fmt.Sprintf(verb, up); strings.Contains(out, secret) {
			t.Errorf("Upstream %s leaks the client secret: %s", verb, out)
		}
	}
}
