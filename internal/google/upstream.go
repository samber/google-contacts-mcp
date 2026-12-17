// Package google talks to Google: the OAuth flow that grants the server access
// to a user's contacts, the per-user token source, and a contacts.People
// implementation backed by the People API v1.
package google

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	googleoauth "golang.org/x/oauth2/google"
	"golang.org/x/sync/singleflight"
	"google.golang.org/api/option"
	"google.golang.org/api/people/v1"

	"github.com/samber/google-contacts-mcp/internal/contacts"
	"github.com/samber/google-contacts-mcp/internal/store"
)

const (
	// DefaultPeopleBaseURL is the production People API root.
	DefaultPeopleBaseURL = "https://people.googleapis.com/"
	// DefaultRevokeURL is Google's OAuth token revocation endpoint.
	DefaultRevokeURL = "https://oauth2.googleapis.com/revoke"

	// ScopeContacts grants read and write access to the user's contacts.
	ScopeContacts = "https://www.googleapis.com/auth/contacts"
	// oauthErrInvalidGrant is the OAuth error Google returns for a revoked or
	// expired refresh token (RFC 6749 §5.2).
	oauthErrInvalidGrant = "invalid_grant"
	// refreshTimeout bounds one token refresh; it runs detached from the
	// caller's context because concurrent requests share its result. It is
	// well under the server's drain, so a refresh started before the stop
	// ends inside it.
	refreshTimeout = 30 * time.Second
	// defaultHTTPTimeout bounds any Google call when the caller gives no client.
	defaultHTTPTimeout = 30 * time.Second
	// revokeTokenParam is the form field carrying the token to revoke.
	revokeTokenParam = "token"
	// paramNonce is the OpenID Connect authorization parameter Google copies
	// into the ID token.
	paramNonce = "nonce"
	// formContentType is the body type the revoke endpoint expects.
	formContentType = "application/x-www-form-urlencoded"
	// tokenTypeBearer is the only token type Google issues.
	tokenTypeBearer = "Bearer"
	// maxRefreshAttempts allows one retry when a new consent replaced the
	// grant mid-refresh; a second change in the same instant is not worth
	// waiting for.
	maxRefreshAttempts = 2
	// maxForcedFlights allows one more refresh flight when a forced refresh
	// joined a flight started without the rejected token, which can hand
	// that same token back.
	maxForcedFlights = 2
	// reasonGoogleRevoked is the "user disconnected" log reason when Google
	// reports the grant revoked or expired.
	reasonGoogleRevoked = "google_revoked"
	// redacted replaces the client secret wherever the config is printed.
	redacted = "[redacted]"
)

// ErrShuttingDown refuses a token refresh asked once the server's stop has
// started. The tools word it as Google unreachable: retry later.
var ErrShuttingDown = errors.New("server shutting down: no new token refresh")

// Scopes are the Google scopes requested at consent: identity to map the user
// to a store row, plus full contacts access.
var Scopes = []string{"openid", "email", ScopeContacts}

// UpstreamConfig configures the Google side. Zero Endpoint, PeopleBaseURL and
// RevokeURL select the production Google endpoints; tests override them.
// Printing or logging it never shows ClientSecret.
type UpstreamConfig struct {
	ClientID, ClientSecret, RedirectURL string
	Endpoint                            oauth2.Endpoint
	PeopleBaseURL, RevokeURL            string
	// OnPeopleCall observes every People API call; nil disables it.
	OnPeopleCall CallHook
	// OnRefresh observes every Google token refresh with its result (the
	// Refresh* constants); nil disables it.
	OnRefresh func(result string)
	// UserAgent is sent on every call to Google: the binary and its version
	// ("google-contacts-mcp/v1.2.3"), never a user. Empty keeps Go's default.
	UserAgent string
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// Draining closes when the server's stop starts: no token refresh
	// starts after that. Nil (nullable) never refuses one.
	Draining <-chan struct{}
}

// String implements fmt.Stringer without the client secret, so %v and %+v
// of the config are safe to log.
func (c UpstreamConfig) String() string {
	return fmt.Sprintf("google.UpstreamConfig{ClientID:%q ClientSecret:%s RedirectURL:%q AuthURL:%q TokenURL:%q "+
		"PeopleBaseURL:%q RevokeURL:%q UserAgent:%q}",
		c.ClientID, redacted, c.RedirectURL, c.Endpoint.AuthURL, c.Endpoint.TokenURL,
		c.PeopleBaseURL, c.RevokeURL, c.UserAgent)
}

// GoString implements fmt.GoStringer without the client secret, for %#v.
func (c UpstreamConfig) GoString() string {
	return c.String()
}

// LogValue implements slog.LogValuer without the client secret.
func (c UpstreamConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("client_id", c.ClientID),
		slog.String("client_secret", redacted),
		slog.String("redirect_url", c.RedirectURL),
		slog.String("auth_url", c.Endpoint.AuthURL),
		slog.String("token_url", c.Endpoint.TokenURL),
		slog.String("people_base_url", c.PeopleBaseURL),
		slog.String("revoke_url", c.RevokeURL),
		slog.String("user_agent", c.UserAgent),
	)
}

// Upstream owns the Google OAuth client and every user's Google token source.
type Upstream struct {
	oauth     *oauth2.Config
	peopleURL string
	revokeURL string
	st        *store.Store
	http      *http.Client
	onCall    CallHook
	// onRefresh is nullable: nil reports no refresh result.
	onRefresh func(result string)
	log       *slog.Logger

	// refreshes allows one in-flight refresh per user id.
	refreshes singleflight.Group
	// flights counts refreshes still running, so the stop can wait for their
	// saves before the store closes.
	flights flightTracker
	// draining closes when the stop starts: no token refresh starts after
	// that. Nil (nullable) never closes.
	draining <-chan struct{}
	// warmed holds the user ids whose search cache was warmed in this process.
	warmed sync.Map
}

// NewUpstream returns an Upstream. A nil httpClient gets a client with a
// default timeout. The Upstream uses a copy of the client that never follows
// redirects and, with cfg.UserAgent set, sends it; the caller's client is
// left as is.
func NewUpstream(cfg UpstreamConfig, st *store.Store, httpClient *http.Client) *Upstream {
	if cfg.Endpoint == (oauth2.Endpoint{}) {
		cfg.Endpoint = googleoauth.Endpoint
	}

	if cfg.PeopleBaseURL == "" {
		cfg.PeopleBaseURL = DefaultPeopleBaseURL
	}

	if cfg.RevokeURL == "" {
		cfg.RevokeURL = DefaultRevokeURL
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}

	own := *httpClient
	// A redirect answer comes back as is and fails as any non-2xx answer:
	// oauth2.Transport would put the user's bearer on the next hop, and a 307
	// from the token endpoint would resend the client secret.
	own.CheckRedirect = NoRedirect

	if cfg.UserAgent != "" {
		own.Transport = UserAgentTransport(httpClient.Transport, cfg.UserAgent)
	}

	httpClient = &own

	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	return &Upstream{
		oauth: &oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
			Endpoint:     cfg.Endpoint,
			Scopes:       Scopes,
		},
		peopleURL: cfg.PeopleBaseURL,
		revokeURL: cfg.RevokeURL,
		st:        st,
		http:      httpClient,
		onCall:    cfg.OnPeopleCall,
		onRefresh: cfg.OnRefresh,
		log:       cfg.Logger,
		draining:  cfg.Draining,
	}
}

// flightTracker counts running refreshes. Unlike sync.WaitGroup, it allows a
// flight to start from zero while wait is blocked: a request still draining at
// shutdown may start one.
type flightTracker struct {
	mu     sync.Mutex
	active int
	// idle is closed when active drops to zero; nil while nobody waits.
	idle chan struct{}
}

func (f *flightTracker) start() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.active++
}

func (f *flightTracker) done() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.active--
	if f.active == 0 && f.idle != nil {
		close(f.idle)
		f.idle = nil
	}
}

func (f *flightTracker) wait(ctx context.Context) error {
	for {
		f.mu.Lock()
		if f.active == 0 {
			f.mu.Unlock()
			return nil
		}

		if f.idle == nil {
			f.idle = make(chan struct{})
		}

		idle := f.idle
		f.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-idle:
		}
	}
}

// Wait blocks until every running token refresh has finished, or until ctx
// is done. Call it once the servers stopped and before closing the store, so
// no refresh saves into a closed store.
func (u *Upstream) Wait(ctx context.Context) error {
	return u.flights.wait(ctx)
}

// isDraining reports whether the server's stop has started.
func (u *Upstream) isDraining() bool {
	select {
	case <-u.draining:
		return true
	default:
		return false
	}
}

// AuthCodeURL returns the Google consent URL. prompt=consent with offline
// access makes Google return a refresh token on every consent. Google copies
// nonce into the ID token, which ties that token to this sign-in.
func (u *Upstream) AuthCodeURL(state, codeVerifier, nonce string) string {
	return u.oauth.AuthCodeURL(state,
		oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(codeVerifier),
		oauth2.SetAuthURLParam(paramNonce, nonce))
}

// Exchange trades an authorization code for Google tokens.
func (u *Upstream) Exchange(ctx context.Context, code, codeVerifier string) (*oauth2.Token, error) {
	tok, err := u.oauth.Exchange(u.oauthContext(ctx), code, oauth2.VerifierOption(codeVerifier))
	if err != nil {
		return nil, fmt.Errorf("google code exchange: %w", sanitizeTokenError(err))
	}

	return tok, nil
}

// Revoke revokes a Google token, which also revokes the whole grant.
func (u *Upstream) Revoke(ctx context.Context, token string) error {
	form := url.Values{revokeTokenParam: {token}}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("google revoke: %w", err)
	}

	req.Header.Set("Content-Type", formContentType)

	resp, err := u.http.Do(req)
	if err != nil {
		return fmt.Errorf("google revoke: %w", err)
	}
	// The body is drained so the connection can be reused, never read for content.
	_, drainErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()

	var statusErr error
	if resp.StatusCode != http.StatusOK {
		statusErr = fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	if err := errors.Join(statusErr, drainErr, closeErr); err != nil {
		return fmt.Errorf("google revoke: %w", err)
	}

	return nil
}

// People returns a People API client acting as userID. It fails with
// contacts.ErrUpstreamAuth when the user has no stored Google grant.
func (u *Upstream) People(ctx context.Context, userID string) (contacts.People, error) {
	tok, err := u.loadToken(ctx, userID)
	if err != nil {
		return nil, err
	}

	src := &clientTokenSource{
		tok:  tok,
		base: &userTokenSource{up: u, userID: userID, ctx: context.WithoutCancel(ctx)},
	}

	base := u.http.Transport
	if base == nil {
		base = http.DefaultTransport
	}

	client := &http.Client{
		Transport:     &oauth2.Transport{Source: src, Base: base},
		CheckRedirect: u.http.CheckRedirect,
		Timeout:       u.http.Timeout,
	}

	svc, err := people.NewService(ctx, option.WithEndpoint(u.peopleURL), option.WithHTTPClient(client))
	if err != nil {
		return nil, fmt.Errorf("google people client: %w", err)
	}

	return &peopleClient{svc: svc, userID: userID, warmed: &u.warmed, onCall: u.onCall, tokens: src}, nil
}

// oauthContext makes the oauth2 package use u.http for token requests.
func (u *Upstream) oauthContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, u.http)
}

// loadToken reads the stored Google token of userID.
func (u *Upstream) loadToken(ctx context.Context, userID string) (*oauth2.Token, error) {
	t, err := u.st.GoogleToken(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, contacts.ErrUpstreamAuth
	}

	if err != nil {
		return nil, err
	}

	return &oauth2.Token{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, Expiry: t.Expiry, TokenType: tokenTypeBearer}, nil
}

// refresh refreshes userID's access token and stores the result. A non-empty
// rejected names an access token Google refused: a stored token equal to it
// is refreshed even though it has not expired. Each attempt
// re-reads the store first: a refresh or a new consent that finished just
// before already left a valid token there. The store is only changed while
// it still holds the refresh token this attempt used, so a new consent that
// lands mid-refresh is never overwritten or deleted; the next attempt then
// picks up the newer grant.
func (u *Upstream) refresh(ctx context.Context, userID, rejected string) (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()

	for range maxRefreshAttempts {
		tok, done, err := u.refreshOnce(ctx, userID, rejected)
		if err != nil || done {
			return tok, err
		}
	}

	return nil, errors.New("google token refresh: grant changed during every attempt")
}

// refreshOnce runs one refresh attempt. done is false when the stored grant
// changed during the attempt and the caller should try again.
func (u *Upstream) refreshOnce(ctx context.Context, userID, rejected string) (tok *oauth2.Token, done bool, err error) {
	stored, err := u.loadToken(ctx, userID)
	if err != nil {
		return nil, true, err
	}

	if stored.Valid() && (rejected == "" || stored.AccessToken != rejected) {
		return stored, true, nil
	}

	// Once the stop has started, no token refresh starts: a refresh still
	// running then began before it and ends within refreshTimeout.
	if u.isDraining() {
		u.noteRefresh(RefreshShuttingDown)
		return nil, true, ErrShuttingDown
	}

	fresh, err := u.oauth.TokenSource(u.oauthContext(ctx), &oauth2.Token{RefreshToken: stored.RefreshToken}).Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if !errors.As(err, &re) || re.ErrorCode != oauthErrInvalidGrant {
			u.noteRefresh(RefreshError)
			return nil, true, fmt.Errorf("google token refresh: %w", sanitizeTokenError(err))
		}
		// The user revoked access or the grant expired: forget them so the
		// MCP client restarts the OAuth flow (spec §7), unless a new consent
		// replaced the failing grant meanwhile.
		deleted, delErr := u.st.DeleteUserIfRefresh(ctx, userID, stored.RefreshToken)
		u.noteRefresh(RefreshRevoked)

		if delErr != nil {
			return nil, true, errors.Join(contacts.ErrUpstreamAuth, delErr)
		}

		if deleted {
			u.log.InfoContext(ctx, "user disconnected",
				slog.String("user_id", userID), slog.String("reason", reasonGoogleRevoked))

			return nil, true, contacts.ErrUpstreamAuth
		}

		return nil, false, nil
	}

	if fresh.RefreshToken == "" {
		fresh.RefreshToken = stored.RefreshToken
	}

	saved, err := u.st.SaveGoogleTokenIf(ctx, userID, stored.RefreshToken, store.GoogleToken{
		RefreshToken: fresh.RefreshToken, AccessToken: fresh.AccessToken, Expiry: fresh.Expiry,
	})
	if err != nil {
		u.noteRefresh(RefreshError)
		return nil, true, err
	}

	u.noteRefresh(RefreshOK)

	return fresh, saved, nil
}

// Results of a token refresh, as OnRefresh reports them.
const (
	// RefreshOK: Google issued a new access token.
	RefreshOK = "ok"
	// RefreshRevoked: Google rejected the grant (revoked or expired).
	RefreshRevoked = "revoked"
	// RefreshError: any other failure of the refresh.
	RefreshError = "error"
	// RefreshShuttingDown: refused because the server is stopping.
	RefreshShuttingDown = "shutting_down"
)

// noteRefresh reports a refresh result to the OnRefresh hook, if any.
func (u *Upstream) noteRefresh(result string) {
	if u.onRefresh != nil {
		u.onRefresh(result)
	}
}

// sanitizeTokenError drops the token endpoint's response body, which
// oauth2.RetrieveError prints in full.
func sanitizeTokenError(err error) error {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) {
		return err
	}

	status := 0
	if re.Response != nil {
		status = re.Response.StatusCode
	}

	return fmt.Errorf("token endpoint returned HTTP %d (%s)", status, re.ErrorCode)
}

// userTokenSource yields a valid access token for one user, refreshing it
// through the store so every process-local client shares one refresh.
type userTokenSource struct {
	up     *Upstream
	userID string
	// ctx is detached from cancellation: the token source outlives the
	// request that created it and its refresh is shared by other callers.
	ctx context.Context //nolint:containedctx // oauth2.TokenSource.Token() takes no context, so the detached one must live on the struct
}

// Token implements oauth2.TokenSource.
func (s *userTokenSource) Token() (*oauth2.Token, error) {
	tok, err := s.up.loadToken(s.ctx, s.userID)
	if err != nil {
		return nil, err
	}

	if tok.Valid() {
		return tok, nil
	}

	return s.shared("")
}

// forceRefresh returns a token other than rejected, the access token Google
// just refused, refreshing it when the store still holds it. A refresh that
// finds the grant revoked deletes the user and returns
// contacts.ErrUpstreamAuth.
func (s *userTokenSource) forceRefresh(rejected string) (*oauth2.Token, error) {
	for range maxForcedFlights {
		tok, err := s.shared(rejected)
		if err != nil {
			return nil, err
		}

		if tok.AccessToken != rejected {
			return tok, nil
		}
	}

	return nil, contacts.ErrUpstreamAuth
}

// shared runs the refresh in the user's single flight, so concurrent callers
// in this process share one call to Google.
func (s *userTokenSource) shared(rejected string) (*oauth2.Token, error) {
	v, err, _ := s.up.refreshes.Do(s.userID, func() (any, error) {
		// Counted before refreshOnce checks draining, so Wait, which runs
		// after draining closed, sees every flight that may call Google.
		s.up.flights.start()
		defer s.up.flights.done()

		return s.up.refresh(s.ctx, s.userID, rejected)
	})
	if err != nil {
		return nil, err
	}

	shared, ok := v.(*oauth2.Token)
	if !ok {
		return nil, fmt.Errorf("google token refresh: unexpected result %T", v)
	}
	// Every caller of the flight gets the same pointer; each gets a copy so
	// no caller can change another's token.
	cp := *shared

	return &cp, nil
}

// clientTokenSource caches the token of one People client and replaces it
// when Google rejects it. It stands in for oauth2.ReuseTokenSource, which
// cannot drop a token before its expiry.
type clientTokenSource struct {
	mu   sync.Mutex
	tok  *oauth2.Token
	base *userTokenSource
}

// Token implements oauth2.TokenSource.
func (c *clientTokenSource) Token() (*oauth2.Token, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.tok.Valid() {
		tok, err := c.base.Token()
		if err != nil {
			return nil, err
		}

		c.tok = tok
	}

	cp := *c.tok

	return &cp, nil
}

// forceRefresh replaces the cached token after Google answered 401 to it.
func (c *clientTokenSource) forceRefresh() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	rejected := ""
	if c.tok != nil {
		rejected = c.tok.AccessToken
	}

	tok, err := c.base.forceRefresh(rejected)
	if err != nil {
		// Drop the rejected token so later Token calls ask the store again.
		c.tok = nil

		return err
	}

	c.tok = tok

	return nil
}
