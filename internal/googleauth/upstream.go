// Package googleauth is the Google sign-in of the shared authorization server
// (internal/mcpauth). Start sends the browser to Google's consent page with
// PKCE and an OpenID Connect nonce; Finish exchanges Google's code, checks the
// ID token, the granted scope and --allowed-domains, stores the user and
// their encrypted Google tokens, and returns the user id the server's tokens
// then carry.
package googleauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/samber/google-contacts-mcp/internal/config"
	"github.com/samber/google-contacts-mcp/internal/google"
	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/store"
)

const (
	// googleIssuer is the ID token issuer; go-oidc also accepts its scheme-less form.
	googleIssuer = "https://accounts.google.com"
	// googleJWKSURL publishes the keys signing Google ID tokens.
	googleJWKSURL = "https://www.googleapis.com/oauth2/v3/certs"
	// jwksFetchTimeout keeps a cold key fetch inside the callback's latency budget.
	jwksFetchTimeout = 10 * time.Second

	// paramCode is the callback parameter carrying Google's authorization code.
	paramCode = "code"
	// tokenExtraIDToken and tokenExtraScope are fields of Google's token response.
	tokenExtraIDToken = "id_token"
	tokenExtraScope   = "scope"

	// pageError is the adapter's page in the shared layout (templates/).
	pageError = "google_error.html"
	// templatesDir holds the adapter's pages, one *.html file each.
	templatesDir = "templates"
)

// googleConsumerDomains are the e-mail domains of Google consumer accounts.
// Google issues every address on them, so it is authoritative for them even
// without an hd claim.
var googleConsumerDomains = []string{"gmail.com", "googlemail.com"}

//go:embed templates/*.html
var templatesFS embed.FS

// PageTemplates returns the adapter's pages for mcpauth.Config.PageTemplates.
func PageTemplates() fs.FS {
	sub, err := fs.Sub(templatesFS, templatesDir)
	if err != nil {
		// The directory is embedded at build time; an error is a build defect.
		panic(fmt.Sprintf("googleauth: templates: %v", err))
	}

	return sub
}

// NewIDTokenVerifier checks Google ID tokens issued to clientID, with Google's
// published keys, fetched with userAgent as the User-Agent.
func NewIDTokenVerifier(clientID, userAgent string) *oidc.IDTokenVerifier {
	ctx := oidc.ClientContext(context.Background(), &http.Client{
		Timeout:       jwksFetchTimeout,
		Transport:     google.UserAgentTransport(nil, userAgent),
		CheckRedirect: google.NoRedirect,
	})

	return oidc.NewVerifier(googleIssuer, oidc.NewRemoteKeySet(ctx, googleJWKSURL), &oidc.Config{ClientID: clientID})
}

// Pages renders the adapter's pages in the shared layout; *mcpauth.Server
// implements it.
type Pages interface {
	RenderPage(w http.ResponseWriter, r *http.Request, status int, name string, data any)
}

// page is a refusal shown in the user's browser; Title and Message are what
// google_error.html reads. Message is template.HTML so a page can bold a word
// with <strong>: every message is a constant written here, never built from
// request or Google data.
type page struct {
	status  int
	Title   string
	Message template.HTML
	// RetryURL, when set, adds a button that replays the client's authorization
	// request, so the user lands on Google's consent page again.
	RetryURL string
	// RetryLabel is the button's text; read only when RetryURL is set.
	RetryLabel string
	// Domain is the refused account domain, shown after Message. It comes from
	// the ID token, so the template escapes it like any text.
	Domain string
}

// retryLabel names the button of a refusal the user can fix by authorizing again.
const retryLabel = "Authorize on Google again"

var (
	pageGoogleFailed = &page{
		status: http.StatusBadGateway, Title: "Google sign-in failed",
		Message: "Google did not complete the sign-in. Try again from your assistant.",
	}
	pageEmailUnverified = &page{
		status: http.StatusForbidden, Title: "E-mail not verified",
		Message: "Your Google account e-mail address is not verified. Verify it in your Google account, then " +
			"start again from your assistant.",
	}
	// pageContactsMissing is a template: contactsMissingPage copies it and sets
	// the retry URL of the sign-in it refuses.
	pageContactsMissing = &page{
		status: http.StatusForbidden, Title: "Permission missing on Google",
		Message: "Google did not grant the required permission: <strong>see, edit, download and " +
			"permanently delete your contacts</strong>. Nothing was connected. " +
			"Authorize again and tick it on Google's page.",
		RetryLabel: retryLabel,
	}
	pageInternal = &page{
		status: http.StatusInternalServerError, Title: "Something went wrong",
		Message: "The server could not complete the sign-in. Try again in a moment.",
	}
)

// contactsMissingPage returns pageContactsMissing with the button that replays
// the client's authorization request of p.
func contactsMissingPage(p *mcpauth.Pending) *page {
	pg := *pageContactsMissing
	pg.RetryURL = p.AuthorizeURL()

	return &pg
}

// domainRefusedPage names the refused account domain.
func domainRefusedPage(domain string) *page {
	return &page{
		status: http.StatusForbidden, Title: "Account not allowed",
		Message: "Google accounts from this domain are not allowed on this server:",
		Domain:  domain,
	}
}

// errRefused ends a sign-in the adapter refused; its page says why.
var errRefused = errors.New("googleauth: sign-in refused")

// Upstream signs users in with Google; it implements mcpauth.Upstream.
type Upstream struct {
	google         *google.Upstream
	st             *store.Store
	idTokens       *oidc.IDTokenVerifier
	allowedDomains []string
	log            *slog.Logger
	// pages renders refusals; nil writes nothing and leaves the server's
	// generic page.
	pages Pages
}

var _ mcpauth.Upstream = (*Upstream)(nil)

// New returns the Google sign-in. cfg brings --allowed-domains; v checks
// Google's ID tokens (NewIDTokenVerifier in production); a nil log selects
// slog.Default. Call UsePages once the server exists.
func New(cfg config.Config, st *store.Store, up *google.Upstream, v *oidc.IDTokenVerifier, log *slog.Logger) *Upstream {
	if log == nil {
		log = slog.Default()
	}

	return &Upstream{google: up, st: st, idTokens: v, allowedDomains: slices.Clone(cfg.AllowedDomains), log: log}
}

// UsePages sets the renderer of the adapter's pages, the server built with
// PageTemplates. Call it before serving.
func (u *Upstream) UsePages(p Pages) { u.pages = p }

// signIn is what Start keeps in the pending sign-in for Finish. The PKCE
// verifier is useless without Google's code, which only the user's browser
// receives, and the sign-in row lives 10 minutes at most.
type signIn struct {
	Verifier string `json:"verifier"`
	Nonce    string `json:"nonce"`
}

// Start implements mcpauth.Upstream: it sends the browser to Google with
// p.ID as the state, a fresh PKCE challenge and a fresh nonce.
func (u *Upstream) Start(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) error {
	s := signIn{Verifier: oauth2.GenerateVerifier(), Nonce: rand.Text()}

	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("googleauth: encode sign-in: %w", err)
	}

	p.SetAppData(data)
	http.Redirect(w, r, u.google.AuthCodeURL(p.ID, s.Verifier, s.Nonce), http.StatusSeeOther)

	return nil
}

// Finish implements mcpauth.Upstream: it ends Google's sign-in and stores the
// user and their Google grant. A refused sign-in gets the adapter's page and
// stores nothing.
func (u *Upstream) Finish(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
	ctx := r.Context()

	var s signIn
	if err := json.Unmarshal(p.AppData(), &s); err != nil || s.Verifier == "" || s.Nonce == "" {
		u.log.ErrorContext(ctx, "googleauth: sign-in data missing", slog.String("kind", p.Kind))
		return u.refuse(w, r, pageInternal)
	}

	tok, err := u.google.Exchange(ctx, r.URL.Query().Get(paramCode), s.Verifier)
	if err != nil {
		// Exchange drops Google's response body from its error.
		u.log.WarnContext(ctx, "googleauth: google code exchange failed", slog.Any("error", err))
		return u.refuse(w, r, pageGoogleFailed)
	}

	sub, claims, pg := u.verifyIDToken(ctx, tok, s.Nonce)
	if pg != nil {
		return u.refuse(w, r, pg)
	}

	if pg := u.checkGrant(ctx, tok, claims, p); pg != nil {
		return u.refuse(w, r, pg)
	}

	user, err := u.st.UpsertUser(ctx, sub, claims.Email)
	if err != nil {
		u.log.ErrorContext(ctx, "googleauth: upsert user", slog.Any("error", err))
		return u.refuse(w, r, pageInternal)
	}
	// A new consent always replaces the stored grant (spec §7).
	if err := u.st.SaveGoogleToken(ctx, user.ID, store.GoogleToken{
		RefreshToken: tok.RefreshToken, AccessToken: tok.AccessToken, Expiry: tok.Expiry,
	}); err != nil {
		u.log.ErrorContext(ctx, "googleauth: save google token", slog.String("user_id", user.ID), slog.Any("error", err))
		return u.refuse(w, r, pageInternal)
	}

	return mcpauth.FinishResult{UserID: user.ID}, nil
}

// refuse ends the sign-in with pg, when a renderer is set.
func (u *Upstream) refuse(w http.ResponseWriter, r *http.Request, pg *page) (mcpauth.FinishResult, error) {
	if u.pages != nil {
		u.pages.RenderPage(w, r, pg.status, pageError, pg)
	}

	return mcpauth.FinishResult{}, fmt.Errorf("%w: %s", errRefused, pg.Title)
}

// idClaims are the Google ID token claims read besides sub.
type idClaims struct {
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	// HD is the Google Workspace domain; empty for consumer accounts.
	HD string `json:"hd"`
}

// verifyIDToken checks the ID token in Google's token response: signature,
// issuer, audience (our Google client id), expiry, the nonce Start sent, and
// a verified e-mail. It returns the Google sub and the claims, or the page
// refusing the sign-in.
func (u *Upstream) verifyIDToken(ctx context.Context, tok *oauth2.Token, nonce string) (string, idClaims, *page) {
	raw, ok := tok.Extra(tokenExtraIDToken).(string)
	if !ok || raw == "" {
		u.log.WarnContext(ctx, "googleauth: google returned no id token")
		return "", idClaims{}, pageGoogleFailed
	}

	idt, err := u.idTokens.Verify(ctx, raw)
	if err != nil {
		u.log.WarnContext(ctx, "googleauth: google id token rejected", slog.Any("error", err))
		return "", idClaims{}, pageGoogleFailed
	}

	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 {
		u.log.WarnContext(ctx, "googleauth: google id token nonce does not match the sign-in")
		return "", idClaims{}, pageGoogleFailed
	}

	var c idClaims
	if err := idt.Claims(&c); err != nil {
		u.log.WarnContext(ctx, "googleauth: decode id token claims", slog.Any("error", err))
		return "", idClaims{}, pageGoogleFailed
	}

	if !c.EmailVerified || c.Email == "" || idt.Subject == "" {
		u.log.InfoContext(ctx, "googleauth: google account e-mail not verified")
		return "", idClaims{}, pageEmailUnverified
	}

	return idt.Subject, c, nil
}

// checkGrant returns the page refusing a Google grant the server cannot use:
// contacts scope not granted, account domain refused, or no refresh token.
// It returns nil when the grant is acceptable.
func (u *Upstream) checkGrant(ctx context.Context, tok *oauth2.Token, claims idClaims, p *mcpauth.Pending) *page {
	if !grantedContacts(tok) {
		u.log.InfoContext(ctx, "googleauth: contacts scope not granted")
		return contactsMissingPage(p)
	}

	if domain, ok := u.domainAllowed(claims); !ok {
		u.log.InfoContext(ctx, "googleauth: account domain refused", slog.String("domain", domain))
		return domainRefusedPage(domain)
	}

	if tok.RefreshToken == "" {
		u.log.WarnContext(ctx, "googleauth: google returned no refresh token")
		return pageGoogleFailed
	}

	return nil
}

// grantedContacts reports whether the user ticked the contacts permission:
// Google's granular consent can grant fewer scopes than requested.
func grantedContacts(tok *oauth2.Token) bool {
	scope, _ := tok.Extra(tokenExtraScope).(string)
	return slices.Contains(strings.Fields(scope), google.ScopeContacts)
}

// domainAllowed checks --allowed-domains (spec §6.3). The hd claim is the
// only proof of a Workspace domain: anyone can create a consumer Google
// account on any e-mail address, so a bare e-mail domain counts only for
// domains Google itself issues addresses on. It returns the domain to name
// in a refusal.
func (u *Upstream) domainAllowed(c idClaims) (string, bool) {
	emailDomain := ""
	if at := strings.LastIndex(c.Email, "@"); at >= 0 {
		emailDomain = strings.ToLower(c.Email[at+1:])
	}

	if hd := strings.ToLower(c.HD); hd != "" {
		return hd, len(u.allowedDomains) == 0 || slices.Contains(u.allowedDomains, hd)
	}

	if len(u.allowedDomains) == 0 {
		return emailDomain, true
	}

	return emailDomain, slices.Contains(googleConsumerDomains, emailDomain) && slices.Contains(u.allowedDomains, emailDomain)
}
