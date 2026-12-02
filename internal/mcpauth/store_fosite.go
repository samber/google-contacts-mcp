package mcpauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/go-jose/go-jose/v3"
	"github.com/ory/fosite"
	"github.com/ory/fosite/handler/oauth2"
	"github.com/ory/fosite/handler/pkce"
)

// Compile-time checks that Store is a complete fosite storage backend.
var (
	_ fosite.ClientManager          = (*Store)(nil)
	_ oauth2.CoreStorage            = (*Store)(nil)
	_ oauth2.TokenRevocationStorage = (*Store)(nil)
	_ pkce.PKCERequestStorage       = (*Store)(nil)
	_ fosite.Client                 = (*Client)(nil)
	_ fosite.OpenIDConnectClient    = (*Client)(nil)
)

const (
	// ClientSourceCIMD marks a client resolved from a Client ID Metadata Document.
	ClientSourceCIMD = "cimd"
	// ClientSourceDCR marks a client created by Dynamic Client Registration.
	ClientSourceDCR = "dcr"

	// AuthMethodNone is the token endpoint auth method of a public client.
	AuthMethodNone = "none"
	// AuthMethodPrivateKeyJWT authenticates a client with a signed client_assertion (RFC 7523).
	AuthMethodPrivateKeyJWT = "private_key_jwt"
	// maxAssertionLifetime caps how far ahead an assertion's exp may sit: the
	// replay row lives until exp, so an unbounded exp would pin it forever.
	// Real assertions live a few minutes.
	maxAssertionLifetime = time.Hour

	// grantAuthorizationCode and grantRefreshToken are the only grants a public MCP client needs.
	grantAuthorizationCode = "authorization_code"
	grantRefreshToken      = "refresh_token"
	// responseTypeCode is the only response type: implicit and hybrid flows are not offered.
	responseTypeCode = "code"
)

// Values of auth_tokens.kind.
const (
	kindCode    = "code"
	kindAccess  = "access"
	kindRefresh = "refresh"
	kindPKCE    = "pkce"
)

// Fallback lifespans, used only when fosite left the session expiry unset,
// so DeleteExpired never sees a zero expires_at and drops a live row.
const (
	// fallbackCodeTTL matches the 10 min authorization code lifespan.
	fallbackCodeTTL = 10 * time.Minute
	// fallbackAccessTTL matches the 1 h access token lifespan.
	fallbackAccessTTL = time.Hour
	// fallbackRefreshTTL is the longest refresh token lifetime a product sets.
	fallbackRefreshTTL = 180 * 24 * time.Hour
)

// storedFormKeys are the authorize-request parameters fosite reads back from
// storage. Everything else is dropped so codes, verifiers and refresh tokens
// in a token-request form never reach disk.
var storedFormKeys = []string{"redirect_uri", "code_challenge", "code_challenge_method", "scope", "resource"}

// assertionClientKey carries the authenticating client's id in the context
// fosite passes to ClientAssertionJWTValid and SetClientAssertionJWT, whose
// signatures name only the jti.
type assertionClientKey struct{}

// WithAssertionClient returns ctx tagged with the client whose assertion is
// being checked, so a jti is scoped per client.
func WithAssertionClient(ctx context.Context, clientID string) context.Context {
	return context.WithValue(ctx, assertionClientKey{}, clientID)
}

func assertionClient(ctx context.Context) string {
	id, _ := ctx.Value(assertionClientKey{}).(string)

	return id
}

// Client is an MCP client allowed to use this authorization server. A client
// is public (PKCE only) unless its metadata document declares private_key_jwt,
// in which case it also signs a client_assertion.
type Client struct {
	ID, Source, Name string
	RedirectURIs     []string
	// ExpiresAt is when cached metadata must be refreshed; zero when it never expires.
	ExpiresAt time.Time
	// Scope is the single scope the client may request; set from the store's scope.
	Scope string

	// AuthMethod is the token endpoint auth method; empty reads as AuthMethodNone.
	AuthMethod string
	// SigningAlg is the only algorithm accepted for the client's assertions;
	// set only with AuthMethodPrivateKeyJWT.
	SigningAlg string
	// JWKS holds the client's inline public keys; nullable, and exclusive with JWKSURI.
	JWKS *jose.JSONWebKeySet
	// JWKSURI locates the client's public keys; empty when JWKS is set.
	JWKSURI string
}

// GetID implements fosite.Client.
func (c *Client) GetID() string { return c.ID }

// GetHashedSecret implements fosite.Client; clients have no secret.
func (c *Client) GetHashedSecret() []byte { return nil }

// GetRedirectURIs implements fosite.Client.
func (c *Client) GetRedirectURIs() []string { return c.RedirectURIs }

// GetGrantTypes implements fosite.Client.
func (c *Client) GetGrantTypes() fosite.Arguments {
	return fosite.Arguments{grantAuthorizationCode, grantRefreshToken}
}

// GetResponseTypes implements fosite.Client.
func (c *Client) GetResponseTypes() fosite.Arguments {
	return fosite.Arguments{responseTypeCode}
}

// GetScopes implements fosite.Client.
func (c *Client) GetScopes() fosite.Arguments { return fosite.Arguments{c.Scope} }

// IsPublic implements fosite.Client. Only a private_key_jwt client is
// authenticated at the token endpoint.
func (c *Client) IsPublic() bool { return c.AuthMethod != AuthMethodPrivateKeyJWT }

// GetAudience implements fosite.Client; audience is not restricted per client.
func (c *Client) GetAudience() fosite.Arguments { return nil }

// GetRequestURIs implements fosite.OpenIDConnectClient; request objects are not supported.
func (c *Client) GetRequestURIs() []string { return nil }

// GetJSONWebKeys implements fosite.OpenIDConnectClient.
func (c *Client) GetJSONWebKeys() *jose.JSONWebKeySet { return c.JWKS }

// GetJSONWebKeysURI implements fosite.OpenIDConnectClient.
func (c *Client) GetJSONWebKeysURI() string { return c.JWKSURI }

// GetRequestObjectSigningAlgorithm implements fosite.OpenIDConnectClient; request objects are not supported.
func (c *Client) GetRequestObjectSigningAlgorithm() string { return "" }

// GetTokenEndpointAuthMethod implements fosite.OpenIDConnectClient.
func (c *Client) GetTokenEndpointAuthMethod() string {
	if c.AuthMethod == "" {
		return AuthMethodNone
	}

	return c.AuthMethod
}

// GetTokenEndpointAuthSigningAlgorithm implements fosite.OpenIDConnectClient.
func (c *Client) GetTokenEndpointAuthSigningAlgorithm() string { return c.SigningAlg }

// SaveClient inserts or replaces a client. CIMD rows also record the fetch
// time. The authentication fields are kept only for private_key_jwt clients.
func (s *Store) SaveClient(ctx context.Context, c *Client) error {
	if c == nil || c.ID == "" {
		return errors.New("mcpauth: save client: empty id")
	}

	if c.Source != ClientSourceCIMD && c.Source != ClientSourceDCR {
		return fmt.Errorf("mcpauth: save client: unknown source %q", c.Source)
	}

	if c.AuthMethod != "" && c.AuthMethod != AuthMethodNone && c.AuthMethod != AuthMethodPrivateKeyJWT {
		return fmt.Errorf("mcpauth: save client: unknown auth method %q", c.AuthMethod)
	}

	method, alg, jwksURI, jwks, err := authColumns(c)
	if err != nil {
		return err
	}

	uris := c.RedirectURIs
	if uris == nil {
		uris = []string{}
	}

	redirects, err := json.Marshal(uris)
	if err != nil {
		return fmt.Errorf("mcpauth: save client: encode redirect uris: %w", err)
	}

	now := s.now().Unix()

	var fetchedAt sql.NullInt64
	if c.Source == ClientSourceCIMD {
		fetchedAt = sql.NullInt64{Int64: now, Valid: true}
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO auth_clients (id, source, name, redirect_uris, token_endpoint_auth_method,
			signing_alg, jwks, jwks_uri, fetched_at, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			source = excluded.source, name = excluded.name, redirect_uris = excluded.redirect_uris,
			token_endpoint_auth_method = excluded.token_endpoint_auth_method,
			signing_alg = excluded.signing_alg, jwks = excluded.jwks, jwks_uri = excluded.jwks_uri,
			fetched_at = excluded.fetched_at, expires_at = excluded.expires_at`,
		c.ID, c.Source, c.Name, string(redirects), method, alg, jwks, jwksURI,
		fetchedAt, nullUnix(c.ExpiresAt), now); err != nil {
		return fmt.Errorf("mcpauth: save client: %w", err)
	}

	return nil
}

// authColumns derives the authentication columns of a client; they are kept
// only for private_key_jwt clients.
func authColumns(c *Client) (method, alg, jwksURI string, jwks sql.NullString, err error) {
	method = AuthMethodNone

	if c.AuthMethod != AuthMethodPrivateKeyJWT {
		return method, "", "", jwks, nil
	}

	if c.JWKS != nil {
		b, err := json.Marshal(c.JWKS)
		if err != nil {
			return "", "", "", jwks, fmt.Errorf("mcpauth: save client: encode jwks: %w", err)
		}

		jwks = sql.NullString{String: string(b), Valid: true}
	}

	return c.AuthMethod, c.SigningAlg, c.JWKSURI, jwks, nil
}

// ClientByID returns a stored client, or ErrNotFound.
func (s *Store) ClientByID(ctx context.Context, id string) (*Client, error) {
	var (
		c         = &Client{ID: id, Scope: s.scope}
		redirects string
		jwks      sql.NullString
		expiresAt sql.NullInt64
	)

	err := s.db.QueryRowContext(ctx, `
		SELECT source, name, redirect_uris, token_endpoint_auth_method, signing_alg, jwks, jwks_uri, expires_at
		FROM auth_clients WHERE id = ?`, id).
		Scan(&c.Source, &c.Name, &redirects, &c.AuthMethod, &c.SigningAlg, &jwks, &c.JWKSURI, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("mcpauth: client by id: %w", err)
	}

	if err := json.Unmarshal([]byte(redirects), &c.RedirectURIs); err != nil {
		return nil, fmt.Errorf("mcpauth: client by id: decode redirect uris: %w", err)
	}

	if jwks.Valid {
		c.JWKS = new(jose.JSONWebKeySet)
		if err := json.Unmarshal([]byte(jwks.String), c.JWKS); err != nil {
			return nil, fmt.Errorf("mcpauth: client by id: decode jwks: %w", err)
		}
	}

	if expiresAt.Valid {
		c.ExpiresAt = time.Unix(expiresAt.Int64, 0)
	}

	return c, nil
}

// DeleteCachedDocument removes a client row so its metadata document is
// fetched again. It never touches tokens: a client row without tokens is only
// a cache, and tokens that outlive it stay valid until their own expiry.
func (s *Store) DeleteCachedDocument(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM auth_clients WHERE id = ?`, id); err != nil {
		return fmt.Errorf("mcpauth: delete cached document: %w", err)
	}

	return nil
}

// GetClient implements fosite.ClientManager with the stored row alone. The
// server's fosite storage resolves clients through the ClientResolver instead,
// token lookups included.
func (s *Store) GetClient(ctx context.Context, id string) (fosite.Client, error) {
	c, err := s.ClientByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, fosite.ErrNotFound
	}

	if err != nil {
		return nil, err
	}

	return c, nil
}

// ClientAssertionJWTValid implements fosite.ClientManager. It returns
// fosite.ErrJTIKnown while a row for the jti of the client named by
// WithAssertionClient is live: a row expiring exactly now still counts,
// because the assertion's own exp check is inclusive. An empty jti, or a
// context without a client, is refused.
func (s *Store) ClientAssertionJWTValid(ctx context.Context, jti string) error {
	client, err := assertionKey(ctx, jti)
	if err != nil {
		return err
	}

	var one int

	err = s.db.QueryRowContext(ctx,
		`SELECT 1 FROM auth_assertion_jtis WHERE jti_hash = ? AND expires_at >= ?`,
		assertionHash(client, jti), s.now().Unix()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("mcpauth: check client assertion: %w", err)
	}

	return fosite.ErrJTIKnown
}

var (
	// errEmptyJTI refuses an assertion without a jti: an empty value would
	// make every such assertion of one client a replay of the others.
	errEmptyJTI = errors.New("mcpauth: empty client assertion jti")
	// errNoAssertionClient refuses a jti whose context names no client: the
	// client authentication always tags it, so this is a wiring defect, and it
	// must fail loudly rather than spend the jti in a namespace every client
	// shares.
	errNoAssertionClient = errors.New("mcpauth: client assertion jti without a client id in context")
)

// assertionKey returns the client whose jti namespace ctx names, refusing an
// empty jti or a context without a client.
func assertionKey(ctx context.Context, jti string) (string, error) {
	if jti == "" {
		return "", errEmptyJTI
	}

	client := assertionClient(ctx)
	if client == "" {
		return "", errNoAssertionClient
	}

	return client, nil
}

// SetClientAssertionJWT implements fosite.ClientManager. The insert is the
// atomic claim: of concurrent uses of one jti exactly one inserts, the rest
// get fosite.ErrJTIKnown. An expired row is replaced, so a jti may recur after
// its assertion died. An exp beyond maxAssertionLifetime is refused so a
// signed assertion cannot pin a row indefinitely. An empty jti, or a context
// without a client, is refused.
func (s *Store) SetClientAssertionJWT(ctx context.Context, jti string, exp time.Time) error {
	client, err := assertionKey(ctx, jti)
	if err != nil {
		return err
	}

	now := s.now()
	if exp.After(now.Add(maxAssertionLifetime)) {
		return fosite.ErrInvalidClient.WithHint("The client_assertion expires too far in the future.")
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO auth_assertion_jtis (jti_hash, expires_at, created_at) VALUES (?, ?, ?)
		ON CONFLICT (jti_hash) DO UPDATE SET expires_at = excluded.expires_at
		WHERE auth_assertion_jtis.expires_at < ?`,
		assertionHash(client, jti), exp.Unix(), now.Unix(), now.Unix())
	if err != nil {
		return fmt.Errorf("mcpauth: record client assertion: %w", err)
	}

	n, err := rowsAffected(res, "record client assertion")
	if err != nil {
		return err
	}

	if n == 0 {
		return fosite.ErrJTIKnown
	}

	return nil
}

// PurgeUnusedClients deletes clients last used before usedBefore, and clients
// never used at all and created before neverUsedBefore, keeping any client
// that still holds a live token so its refresh tokens keep resolving. The
// shorter never-used window bounds the rows that unauthenticated DCR
// registrations and CIMD lookups can leave behind.
func (s *Store) PurgeUnusedClients(ctx context.Context, usedBefore, neverUsedBefore time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM auth_clients
		WHERE (coalesce(last_used_at, created_at) < ?
		       OR (last_used_at IS NULL AND created_at < ?))
		  AND NOT EXISTS (
			SELECT 1 FROM auth_tokens t
			WHERE t.client_id = auth_clients.id AND t.active = 1 AND t.expires_at >= ?)`,
		usedBefore.Unix(), neverUsedBefore.Unix(), s.now().Unix())
	if err != nil {
		return 0, fmt.Errorf("mcpauth: purge clients: %w", err)
	}

	return rowsAffected(res, "purge clients")
}

// clientHoldsTokens reports whether clientID holds an active token. Expiry is
// not checked: an expired row stays until DeleteExpired, and a client that
// held it is known all the same.
func (s *Store) clientHoldsTokens(ctx context.Context, clientID string) (bool, error) {
	var one int

	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM auth_tokens WHERE client_id = ? AND active = 1 LIMIT 1`, clientID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("mcpauth: client tokens: %w", err)
	}

	return true, nil
}

// storedRequest is the JSON form of a fosite.Requester in auth_tokens.data.
// The client is stored as auth_tokens.client_id and resolved on read.
type storedRequest struct {
	ID                string          `json:"id"`
	RequestedAt       time.Time       `json:"requested_at"`
	RequestedScope    []string        `json:"requested_scope"`
	GrantedScope      []string        `json:"granted_scope"`
	RequestedAudience []string        `json:"requested_audience"`
	GrantedAudience   []string        `json:"granted_audience"`
	Form              url.Values      `json:"form"`
	Session           json.RawMessage `json:"session"`
}

func filterForm(form url.Values) url.Values {
	out := url.Values{}

	for _, k := range storedFormKeys {
		if v, ok := form[k]; ok {
			out[k] = v
		}
	}

	return out
}

// tokenKindExpiry names the session expiry fosite sets for a token kind and
// the lifetime used when the session carries none.
type tokenKindExpiry struct {
	tokenType fosite.TokenType
	fallback  time.Duration
}

// tokenExpiry maps a row kind to its tokenKindExpiry.
var tokenExpiry = map[string]tokenKindExpiry{
	kindCode:    {fosite.AuthorizeCode, fallbackCodeTTL},
	kindPKCE:    {fosite.AuthorizeCode, fallbackCodeTTL},
	kindAccess:  {fosite.AccessToken, fallbackAccessTTL},
	kindRefresh: {fosite.RefreshToken, fallbackRefreshTTL},
}

// tokenExpiryAndOwner derives the expiry and owning user of a token from its
// session. A missing session or zero expiry falls back to now plus the kind's
// default lifetime; an empty subject leaves the owner NULL.
func tokenExpiryAndOwner(sess fosite.Session, exp tokenKindExpiry, now time.Time) (time.Time, sql.NullString) {
	var (
		expiresAt time.Time
		userID    sql.NullString
	)

	if sess != nil {
		expiresAt = sess.GetExpiresAt(exp.tokenType)
		if sub := sess.GetSubject(); sub != "" {
			userID = sql.NullString{String: sub, Valid: true}
		}
	}

	if expiresAt.IsZero() {
		expiresAt = now.Add(exp.fallback)
	}

	return expiresAt, userID
}

// createToken stores req under (kind, signature). The session subject becomes
// user_id so DeleteUserRows finds the row. Issuing a code or refresh token also
// marks the client as used, which PurgeUnusedClients relies on.
func (s *Store) createToken(ctx context.Context, kind, signature string, req fosite.Requester) (err error) {
	client := req.GetClient()
	if client == nil {
		return fmt.Errorf("mcpauth: create %s token: request has no client", kind)
	}

	sess := req.GetSession()

	sessJSON, err := json.Marshal(sess)
	if err != nil {
		return fmt.Errorf("mcpauth: create %s token: encode session: %w", kind, err)
	}

	data, err := json.Marshal(storedRequest{
		ID:                req.GetID(),
		RequestedAt:       req.GetRequestedAt(),
		RequestedScope:    req.GetRequestedScopes(),
		GrantedScope:      req.GetGrantedScopes(),
		RequestedAudience: req.GetRequestedAudience(),
		GrantedAudience:   req.GetGrantedAudience(),
		Form:              filterForm(req.GetRequestForm()),
		Session:           sessJSON,
	})
	if err != nil {
		return fmt.Errorf("mcpauth: create %s token: encode request: %w", kind, err)
	}

	now := s.now()
	expiresAt, userID := tokenExpiryAndOwner(sess, tokenExpiry[kind], now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mcpauth: create %s token: begin: %w", kind, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO auth_tokens (signature, kind, request_id, user_id, client_id, data, expires_at, active, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		signature, kind, req.GetID(), userID, client.GetID(), data, expiresAt.Unix(), now.Unix()); err != nil {
		return fmt.Errorf("mcpauth: create %s token: %w", kind, err)
	}

	if kind == kindCode || kind == kindRefresh {
		if _, err := tx.ExecContext(ctx,
			`UPDATE auth_clients SET last_used_at = ? WHERE id = ?`, now.Unix(), client.GetID()); err != nil {
			return fmt.Errorf("mcpauth: create %s token: mark client used: %w", kind, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mcpauth: create %s token: commit: %w", kind, err)
	}

	return nil
}

// clientLookup resolves the client id stored with a token.
type clientLookup func(ctx context.Context, id string) (fosite.Client, error)

// getToken loads the request stored under (kind, signature) and reports
// whether the row is still active. A missing row is fosite.ErrNotFound. The
// session is decoded into session when non-nil, else into a new
// DefaultSession, and the client is resolved with lookup.
func (s *Store) getToken(ctx context.Context, kind, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, bool, error) {
	var (
		clientID string
		data     []byte
		active   bool
	)

	err := s.db.QueryRowContext(ctx,
		`SELECT client_id, data, active FROM auth_tokens WHERE kind = ? AND signature = ?`, kind, signature).
		Scan(&clientID, &data, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, fosite.ErrNotFound
	}

	if err != nil {
		return nil, false, fmt.Errorf("mcpauth: get %s token: %w", kind, err)
	}

	var sr storedRequest
	if err := json.Unmarshal(data, &sr); err != nil {
		return nil, false, fmt.Errorf("mcpauth: get %s token: decode request: %w", kind, err)
	}

	if session == nil {
		session = new(fosite.DefaultSession)
	}

	if err := json.Unmarshal(sr.Session, session); err != nil {
		return nil, false, fmt.Errorf("mcpauth: get %s token: decode session: %w", kind, err)
	}

	client, err := lookup(ctx, clientID)
	if err != nil {
		return nil, false, err
	}

	return &fosite.Request{
		ID:                sr.ID,
		RequestedAt:       sr.RequestedAt,
		Client:            client,
		RequestedScope:    sr.RequestedScope,
		GrantedScope:      sr.GrantedScope,
		RequestedAudience: sr.RequestedAudience,
		GrantedAudience:   sr.GrantedAudience,
		Form:              sr.Form,
		Session:           session,
	}, active, nil
}

func (s *Store) deleteToken(ctx context.Context, kind, signature string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM auth_tokens WHERE kind = ? AND signature = ?`, kind, signature); err != nil {
		return fmt.Errorf("mcpauth: delete %s token: %w", kind, err)
	}

	return nil
}

// deactivate marks inactive every row of the given kinds issued for requestID.
func (s *Store) deactivate(ctx context.Context, requestID string, kinds ...string) error {
	return deactivate(ctx, s.db, requestID, kinds...)
}

// execer is satisfied by *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func deactivate(ctx context.Context, db execer, requestID string, kinds ...string) error {
	for _, kind := range kinds {
		if _, err := db.ExecContext(ctx,
			`UPDATE auth_tokens SET active = 0 WHERE request_id = ? AND kind = ?`, requestID, kind); err != nil {
			return fmt.Errorf("mcpauth: revoke %s tokens: %w", kind, err)
		}
	}

	return nil
}

// CreateAuthorizeCodeSession implements oauth2.AuthorizeCodeStorage.
func (s *Store) CreateAuthorizeCodeSession(ctx context.Context, signature string, req fosite.Requester) error {
	return s.createToken(ctx, kindCode, signature, req)
}

// GetAuthorizeCodeSession implements oauth2.AuthorizeCodeStorage. An
// invalidated code returns the request with fosite.ErrInvalidatedAuthorizeCode,
// which fosite needs to revoke the tokens issued from a reused code.
func (s *Store) GetAuthorizeCodeSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getCode(ctx, signature, session, s.GetClient)
}

func (s *Store) getCode(ctx context.Context, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, error) {
	req, active, err := s.getToken(ctx, kindCode, signature, session, lookup)
	if err != nil {
		return nil, err
	}

	if !active {
		return req, fosite.ErrInvalidatedAuthorizeCode
	}

	return req, nil
}

// InvalidateAuthorizeCodeSession implements oauth2.AuthorizeCodeStorage.
// Only an active code is flipped, so of two concurrent exchanges of one code
// exactly one succeeds; the other gets fosite.ErrInvalidatedAuthorizeCode,
// which fosite turns into a rejected token request before storing any token.
func (s *Store) InvalidateAuthorizeCodeSession(ctx context.Context, signature string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE auth_tokens SET active = 0 WHERE kind = ? AND signature = ? AND active = 1`, kindCode, signature)
	if err != nil {
		return fmt.Errorf("mcpauth: invalidate code: %w", err)
	}

	n, err := rowsAffected(res, "invalidate code")
	if err != nil {
		return err
	}

	if n > 0 {
		return nil
	}

	var exists int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM auth_tokens WHERE kind = ? AND signature = ?`, kindCode, signature).Scan(&exists); err != nil {
		return fmt.Errorf("mcpauth: invalidate code: %w", err)
	}

	if exists == 0 {
		return fosite.ErrNotFound
	}

	return fosite.ErrInvalidatedAuthorizeCode
}

// CreateAccessTokenSession implements oauth2.AccessTokenStorage.
func (s *Store) CreateAccessTokenSession(ctx context.Context, signature string, req fosite.Requester) error {
	return s.createToken(ctx, kindAccess, signature, req)
}

// GetAccessTokenSession implements oauth2.AccessTokenStorage. A revoked token
// returns the request with fosite.ErrInactiveToken.
func (s *Store) GetAccessTokenSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getActive(ctx, kindAccess, signature, session, s.GetClient)
}

// DeleteAccessTokenSession implements oauth2.AccessTokenStorage.
func (s *Store) DeleteAccessTokenSession(ctx context.Context, signature string) error {
	return s.deleteToken(ctx, kindAccess, signature)
}

// CreateRefreshTokenSession implements oauth2.RefreshTokenStorage. The access
// token signature is not needed: revocation works per request id.
func (s *Store) CreateRefreshTokenSession(ctx context.Context, signature, _ string, req fosite.Requester) error {
	return s.createToken(ctx, kindRefresh, signature, req)
}

// GetRefreshTokenSession implements oauth2.RefreshTokenStorage. A revoked or
// rotated token returns the request with fosite.ErrInactiveToken, which fosite
// treats as reuse and answers by revoking the whole family.
func (s *Store) GetRefreshTokenSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getActive(ctx, kindRefresh, signature, session, s.GetClient)
}

func (s *Store) getActive(ctx context.Context, kind, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, error) {
	req, active, err := s.getToken(ctx, kind, signature, session, lookup)
	if err != nil {
		return nil, err
	}

	if !active {
		return req, fosite.ErrInactiveToken
	}

	return req, nil
}

// DeleteRefreshTokenSession implements oauth2.RefreshTokenStorage.
func (s *Store) DeleteRefreshTokenSession(ctx context.Context, signature string) error {
	return s.deleteToken(ctx, kindRefresh, signature)
}

// RotateRefreshToken implements oauth2.RefreshTokenStorage with no grace
// period: the used refresh token and every token of its family are revoked
// at once, and fosite then stores the new pair under the same request id.
// The used token is claimed first with an active = 1 guard, in the same
// transaction, so of two concurrent refreshes with one token exactly one
// rotates; the other gets fosite.ErrSerializationFailure, which fosite
// reports as concurrent use of the same token.
func (s *Store) RotateRefreshToken(ctx context.Context, requestID, signature string) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mcpauth: rotate refresh token: begin: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	res, err := tx.ExecContext(ctx,
		`UPDATE auth_tokens SET active = 0 WHERE kind = ? AND signature = ? AND request_id = ? AND active = 1`,
		kindRefresh, signature, requestID)
	if err != nil {
		return fmt.Errorf("mcpauth: rotate refresh token: %w", err)
	}

	n, err := rowsAffected(res, "rotate refresh token")
	if err != nil {
		return err
	}

	if n == 0 {
		return fosite.ErrSerializationFailure
	}

	if err := deactivate(ctx, tx, requestID, kindRefresh, kindAccess); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mcpauth: rotate refresh token: commit: %w", err)
	}

	return nil
}

// RevokeRefreshToken implements oauth2.TokenRevocationStorage: every refresh
// token issued for requestID becomes inactive.
func (s *Store) RevokeRefreshToken(ctx context.Context, requestID string) error {
	return s.deactivate(ctx, requestID, kindRefresh)
}

// RevokeAccessToken implements oauth2.TokenRevocationStorage: every access
// token issued for requestID becomes inactive.
func (s *Store) RevokeAccessToken(ctx context.Context, requestID string) error {
	return s.deactivate(ctx, requestID, kindAccess)
}

// CreatePKCERequestSession implements pkce.PKCERequestStorage.
func (s *Store) CreatePKCERequestSession(ctx context.Context, signature string, req fosite.Requester) error {
	return s.createToken(ctx, kindPKCE, signature, req)
}

// GetPKCERequestSession implements pkce.PKCERequestStorage.
func (s *Store) GetPKCERequestSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getPKCE(ctx, signature, session, s.GetClient)
}

func (s *Store) getPKCE(ctx context.Context, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, error) {
	req, _, err := s.getToken(ctx, kindPKCE, signature, session, lookup)
	if err != nil {
		return nil, err
	}

	return req, nil
}

// DeletePKCERequestSession implements pkce.PKCERequestStorage.
func (s *Store) DeletePKCERequestSession(ctx context.Context, signature string) error {
	return s.deleteToken(ctx, kindPKCE, signature)
}
