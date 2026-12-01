package oauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	josev3 "github.com/go-jose/go-jose/v3"
	josev4 "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/samber/google-contacts-mcp/internal/store"
)

const (
	// pkjClientID is the client_id URL of the private_key_jwt client under test.
	pkjClientID = "https://chatgpt.example.com/client.json"
	// assertionTypeJWTBearer is the client_assertion_type of RFC 7523.
	assertionTypeJWTBearer = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" //nolint:gosec // G101: a URN, not a credential
	// paramCodeVerifier is the PKCE verifier parameter of a token request.
	paramCodeVerifier = "code_verifier"
	// testTokenURL is the audience an assertion must carry.
	testTokenURL = testBaseURL + "/oauth/token"
	// pkjAssertionLifetime is how long a test assertion lives, like a real client's.
	pkjAssertionLifetime = 5 * time.Minute
	// pkjClientTTL keeps the saved client's cached metadata fresh for the whole test.
	pkjClientTTL = 24 * time.Hour
	// pkjRaceWorkers is how many requests race to use one assertion.
	pkjRaceWorkers = 8
	// errInvalidClientCode is fosite's code for a failed client authentication.
	errInvalidClientCode = "invalid_client"
)

// pkjEnv is an env holding a private_key_jwt client with one inline ES256 key.
type pkjEnv struct {
	*env
	key *ecdsa.PrivateKey
}

func newPKJEnv(t *testing.T) *pkjEnv {
	t.Helper()

	e := newEnv(t)
	key := newECKey(t, elliptic.P256())

	e.savePKJClient(&store.OAuthClient{
		AuthMethod: store.AuthMethodPrivateKeyJWT, SigningAlg: algES256,
		JWKS: &josev3.JSONWebKeySet{Keys: []josev3.JSONWebKey{pubKey(&key.PublicKey, "k1", algES256)}},
	})

	return &pkjEnv{env: e, key: key}
}

// savePKJClient stores c as a fresh cached CIMD client, so no fetch is needed.
func (e *env) savePKJClient(c *store.OAuthClient) {
	e.t.Helper()

	c.ID, c.Kind, c.Name = pkjClientID, store.ClientKindCIMD, "ChatGPT"
	c.RedirectURIs = []string{testRedirect}
	c.ExpiresAt = time.Now().Add(pkjClientTTL)

	if err := e.st.SaveClient(e.t.Context(), c); err != nil {
		e.t.Fatalf("SaveClient: %v", err)
	}
}

// codeFor runs the browser part of the flow as clientID and returns the authorization code.
func (e *env) codeFor(clientID string, p pkce) string {
	e.t.Helper()

	params := authorizeParams(p)
	params.Set(paramClientID, clientID)
	cp := e.authorize(params)

	rec := e.callback(e.approve(cp), cp.cookie)
	if rec.Code != http.StatusSeeOther {
		e.t.Fatalf("callback status = %d, body %s", rec.Code, rec.Body)
	}

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		e.t.Fatalf("parse Location: %v", err)
	}

	return loc.Query().Get("code")
}

// goodClaims returns the claims of a valid assertion from clientID, with a fresh jti.
func goodClaims(t *testing.T, clientID string) map[string]any {
	t.Helper()

	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		t.Fatalf("rand: %v", err)
	}

	now := time.Now()

	return map[string]any{
		"iss": clientID, "sub": clientID, "aud": testTokenURL,
		"iat": now.Unix(), "exp": now.Add(pkjAssertionLifetime).Unix(),
		"jti": hex.EncodeToString(jti),
	}
}

// signAssertion signs claims with key under alg and kid.
func signAssertion(t *testing.T, alg josev4.SignatureAlgorithm, key any, kid string, claims map[string]any) string {
	t.Helper()

	signer, err := josev4.NewSigner(josev4.SigningKey{Algorithm: alg, Key: key},
		(&josev4.SignerOptions{}).WithType("JWT").WithHeader("kid", kid))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatalf("sign assertion: %v", err)
	}

	return raw
}

// assertion returns a valid ES256 assertion signed by the client's key.
func (e *pkjEnv) assertion() string {
	e.t.Helper()
	return signAssertion(e.t, josev4.ES256, e.key, "k1", goodClaims(e.t, pkjClientID))
}

func exchangeForm(clientID, code string, p pkce, assertion string) url.Values {
	form := url.Values{
		paramGrantType: {grantAuthorizationCode}, paramCode: {code}, paramRedirectURI: {testRedirect},
		paramClientID: {clientID}, paramCodeVerifier: {p.verifier},
	}
	if assertion != "" {
		form.Set("client_assertion_type", assertionTypeJWTBearer)
		form.Set("client_assertion", assertion)
	}

	return form
}

func refreshForm(clientID, refreshToken, assertion string) url.Values {
	form := url.Values{paramGrantType: {grantRefreshToken}, grantRefreshToken: {refreshToken}, paramClientID: {clientID}}
	if assertion != "" {
		form.Set("client_assertion_type", assertionTypeJWTBearer)
		form.Set("client_assertion", assertion)
	}

	return form
}

// mustExchange exchanges a fresh code with a valid assertion.
func (e *pkjEnv) mustExchange() tokenResponse {
	e.t.Helper()

	p := newPKCE()

	code, tr := e.token(exchangeForm(pkjClientID, e.codeFor(pkjClientID, p), p, e.assertion()))
	if code != http.StatusOK || tr.AccessToken == "" || tr.RefreshToken == "" {
		e.t.Fatalf("exchange: status %d, %+v", code, tr)
	}

	return tr
}

func TestPKJ_FullFlow(t *testing.T) {
	t.Parallel()

	e := newPKJEnv(t)
	tr := e.mustExchange()

	if _, err := e.verify(e.srv, tr.AccessToken); err != nil {
		t.Errorf("issued access token does not verify: %v", err)
	}

	status, next := e.token(refreshForm(pkjClientID, tr.RefreshToken, e.assertion()))
	if status != http.StatusOK || next.RefreshToken == "" || next.RefreshToken == tr.RefreshToken {
		t.Fatalf("refresh with assertion: status %d, %+v", status, next)
	}

	status, bare := e.token(refreshForm(pkjClientID, next.RefreshToken, ""))
	if status == http.StatusOK || bare.Error != errInvalidClientCode {
		t.Errorf("refresh without assertion: status %d, error %q, want invalid_client", status, bare.Error)
	}
}

func TestPKJ_MissingAssertionRefused(t *testing.T) {
	t.Parallel()

	e := newPKJEnv(t)
	p := newPKCE()

	status, tr := e.token(exchangeForm(pkjClientID, e.codeFor(pkjClientID, p), p, ""))
	if status == http.StatusOK || tr.AccessToken != "" || tr.Error != errInvalidClientCode {
		t.Errorf("exchange without assertion: status %d, %+v", status, tr)
	}
}

func TestPKJ_ReplayRefused(t *testing.T) {
	t.Parallel()

	e := newPKJEnv(t)
	p := newPKCE()
	used := e.assertion()

	status, tr := e.token(exchangeForm(pkjClientID, e.codeFor(pkjClientID, p), p, used))
	if status != http.StatusOK {
		t.Fatalf("first use: status %d, %+v", status, tr)
	}

	status, replay := e.token(refreshForm(pkjClientID, tr.RefreshToken, used))
	if status == http.StatusOK || replay.AccessToken != "" {
		t.Fatalf("replayed assertion accepted: status %d, %+v", status, replay)
	}

	// The refresh token survives the refused request: only the assertion was bad.
	status, ok := e.token(refreshForm(pkjClientID, tr.RefreshToken, e.assertion()))
	if status != http.StatusOK || ok.AccessToken == "" {
		t.Errorf("refresh with a fresh assertion after a replay: status %d, %+v", status, ok)
	}
}

func TestPKJ_ConcurrentReplay(t *testing.T) {
	t.Parallel()

	e := newPKJEnv(t)
	tr := e.mustExchange()
	shared := e.assertion()

	var (
		wg   sync.WaitGroup
		wins atomic.Int32
	)

	for range pkjRaceWorkers {
		wg.Go(func() {
			rec := e.postForm("/oauth/token", refreshForm(pkjClientID, tr.RefreshToken, shared))
			if rec.Code == http.StatusOK {
				wins.Add(1)
			}
		})
	}

	wg.Wait()

	if got := wins.Load(); got > 1 {
		t.Errorf("%d concurrent requests succeeded with one assertion, want at most 1", got)
	}
}

func TestPKJ_BadAssertionsRefused(t *testing.T) {
	t.Parallel()

	other := newECKey(t, elliptic.P256())
	rsaKey := newRSAKey(t, rsaTestBits)

	b64 := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}

		return base64.RawURLEncoding.EncodeToString(raw)
	}

	tests := []struct {
		name string
		make func(t *testing.T, e *pkjEnv) string
	}{
		{"signed by another key", func(t *testing.T, _ *pkjEnv) string {
			t.Helper()
			return signAssertion(t, josev4.ES256, other, "k1", goodClaims(t, pkjClientID))
		}},
		{"unknown kid", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			return signAssertion(t, josev4.ES256, e.key, "nope", goodClaims(t, pkjClientID))
		}},
		{"RS256 while ES256 is declared", func(t *testing.T, _ *pkjEnv) string {
			t.Helper()
			return signAssertion(t, josev4.RS256, rsaKey, "k1", goodClaims(t, pkjClientID))
		}},
		{"HS256 with a guessed secret", func(t *testing.T, _ *pkjEnv) string {
			t.Helper()
			return signAssertion(t, josev4.HS256, []byte("0123456789abcdef0123456789abcdef"), "k1", goodClaims(t, pkjClientID))
		}},
		{"alg none", func(t *testing.T, _ *pkjEnv) string {
			t.Helper()
			return b64(map[string]any{"alg": algNone, "typ": "JWT"}) + "." + b64(goodClaims(t, pkjClientID)) + "."
		}},
		{"expired", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			c := goodClaims(t, pkjClientID)
			c["exp"] = time.Now().Add(-time.Minute).Unix()

			return signAssertion(t, josev4.ES256, e.key, "k1", c)
		}},
		{"exp too far ahead", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			c := goodClaims(t, pkjClientID)
			c["exp"] = time.Now().Add(2 * time.Hour).Unix()

			return signAssertion(t, josev4.ES256, e.key, "k1", c)
		}},
		{"audience is the issuer", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			c := goodClaims(t, pkjClientID)
			c["aud"] = testBaseURL

			return signAssertion(t, josev4.ES256, e.key, "k1", c)
		}},
		{"audience is another server", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			c := goodClaims(t, pkjClientID)
			c["aud"] = "https://other.example.com/oauth/token"

			return signAssertion(t, josev4.ES256, e.key, "k1", c)
		}},
		{"iss is another client", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			c := goodClaims(t, pkjClientID)
			c["iss"] = "https://evil.example.com/client.json"

			return signAssertion(t, josev4.ES256, e.key, "k1", c)
		}},
		{"sub is another client", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			c := goodClaims(t, pkjClientID)
			c["sub"] = "https://evil.example.com/client.json"

			return signAssertion(t, josev4.ES256, e.key, "k1", c)
		}},
		{"no jti", func(t *testing.T, e *pkjEnv) string {
			t.Helper()
			c := goodClaims(t, pkjClientID)
			delete(c, "jti")

			return signAssertion(t, josev4.ES256, e.key, "k1", c)
		}},
		{"garbage", func(*testing.T, *pkjEnv) string { return "not.a.jwt" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := newPKJEnv(t)
			p := newPKCE()

			status, tr := e.token(exchangeForm(pkjClientID, e.codeFor(pkjClientID, p), p, tt.make(t, e)))
			if status == http.StatusOK || tr.AccessToken != "" || tr.RefreshToken != "" {
				t.Errorf("bad assertion accepted: status %d, %+v", status, tr)
			}
		})
	}
}

func TestPKJ_PublicClientSendingAssertionRefused(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	p := newPKCE()
	key := newECKey(t, elliptic.P256())

	form := exchangeForm(testClientID, e.authCode(p), p,
		signAssertion(t, josev4.ES256, key, "k1", goodClaims(t, testClientID)))

	status, tr := e.token(form)
	if status == http.StatusOK || tr.AccessToken != "" || tr.Error != errInvalidClientCode {
		t.Errorf("public client with an assertion: status %d, %+v, want invalid_client", status, tr)
	}
}

func TestPKJ_Revocation(t *testing.T) {
	t.Parallel()

	e := newPKJEnv(t)
	tr := e.mustExchange()

	revoke := func(assertion string) int {
		form := url.Values{"token": {tr.RefreshToken}, "token_type_hint": {grantRefreshToken}, paramClientID: {pkjClientID}}
		if assertion != "" {
			form.Set("client_assertion_type", assertionTypeJWTBearer)
			form.Set("client_assertion", assertion)
		}

		return e.postForm("/oauth/revoke", form).Code
	}

	if code := revoke(""); code == http.StatusOK {
		t.Fatalf("revocation without assertion: status %d, want a refusal", code)
	}

	status, kept := e.token(refreshForm(pkjClientID, tr.RefreshToken, e.assertion()))
	if status != http.StatusOK {
		t.Fatalf("refresh after a refused revocation: status %d, want 200 (token must survive)", status)
	}

	// The refresh above rotated the token; revoke the new one with a valid assertion.
	tr = kept

	if code := revoke(e.assertion()); code != http.StatusOK {
		t.Fatalf("revocation with assertion: status %d, want 200", code)
	}

	if status, _ := e.token(refreshForm(pkjClientID, tr.RefreshToken, e.assertion())); status == http.StatusOK {
		t.Error("refresh token still works after an authenticated revocation")
	}
}

func TestPKJ_JWKSURIAndRotation(t *testing.T) {
	t.Parallel()

	k1, k2 := newECKey(t, elliptic.P256()), newECKey(t, elliptic.P256())
	served := atomic.Pointer[josev3.JSONWebKey]{}
	first := pubKey(&k1.PublicKey, "k1", algES256)
	served.Store(&first)

	var hits atomic.Int32

	jwks := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writeJSON(t, w, jwksJSON(t, *served.Load()))
	}))
	defer jwks.Close()

	e := newEnv(t)
	e.fetcher = newTestFetcher(t, jwks, CIMDOptions{AllowPrivate: true})
	e.srv, e.mux = e.newServer(testBaseURL)
	e.savePKJClient(&store.OAuthClient{
		AuthMethod: store.AuthMethodPrivateKeyJWT, SigningAlg: algES256, JWKSURI: jwks.URL + "/jwks.json",
	})

	pe := &pkjEnv{env: e, key: k1}
	tr := pe.mustExchange()

	// The client rotates to k2. Inside the refresh interval the cached k1 set is
	// served, so the new key is refused rather than triggering another fetch.
	rotated := pubKey(&k2.PublicKey, "k2", algES256)
	served.Store(&rotated)

	k2Assertion := func() string { return signAssertion(t, josev4.ES256, k2, "k2", goodClaims(t, pkjClientID)) }

	status, early := e.token(refreshForm(pkjClientID, tr.RefreshToken, k2Assertion()))
	if status == http.StatusOK || early.AccessToken != "" {
		t.Fatalf("rotated key accepted inside the refresh interval: status %d, %+v", status, early)
	}

	if got := hits.Load(); got != 1 {
		t.Fatalf("%d jwks requests inside the refresh interval, want 1", got)
	}

	e.advance(jwksMinRefreshInterval + time.Second)

	status, late := e.token(refreshForm(pkjClientID, tr.RefreshToken, k2Assertion()))
	if status != http.StatusOK || late.AccessToken == "" {
		t.Errorf("rotated key refused after the refresh interval: status %d, %+v", status, late)
	}
}

func TestPKJ_JWKSURIOnPrivateAddressRefused(t *testing.T) {
	t.Parallel()

	key := newECKey(t, elliptic.P256())

	var hits atomic.Int32

	jwks := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writeJSON(t, w, jwksJSON(t, pubKey(&key.PublicKey, "k1", algES256)))
	}))
	defer jwks.Close()

	// The default fetcher has the SSRF guard on: the loopback jwks_uri must stay unreachable.
	e := newEnv(t)
	e.savePKJClient(&store.OAuthClient{
		AuthMethod: store.AuthMethodPrivateKeyJWT, SigningAlg: algES256, JWKSURI: jwks.URL + "/jwks.json",
	})

	p := newPKCE()
	assertion := signAssertion(t, josev4.ES256, key, "k1", goodClaims(t, pkjClientID))

	status, tr := e.token(exchangeForm(pkjClientID, e.codeFor(pkjClientID, p), p, assertion))
	if status == http.StatusOK || tr.AccessToken != "" {
		t.Errorf("assertion verified through a private jwks_uri: status %d, %+v", status, tr)
	}

	if got := hits.Load(); got != 0 {
		t.Errorf("the guarded fetcher reached the loopback jwks server %d times", got)
	}
}

// TestPrivateKeyJWT_KeyWithoutUse signs in a client whose key omits "use",
// which RFC 7517 allows, published inline and behind a jwks_uri.
func TestPrivateKeyJWT_KeyWithoutUse(t *testing.T) {
	t.Parallel()

	const keysPath = "/jwks.json"

	for _, inline := range []bool{true, false} {
		name := "jwks_uri"
		if inline {
			name = "inline jwks"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			key := newECKey(t, elliptic.P256())
			noUse := josev3.JSONWebKey{Key: &key.PublicKey, KeyID: "k1", Algorithm: algES256}

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == keysPath {
					writeJSON(t, w, jwksJSON(t, noUse))
					return
				}

				doc := docFor(r)
				doc["redirect_uris"] = []string{testRedirect}
				doc["token_endpoint_auth_method"] = store.AuthMethodPrivateKeyJWT
				doc["token_endpoint_auth_signing_alg"] = algES256

				if inline {
					doc["jwks"] = jwksJSON(t, noUse)
				} else {
					doc["jwks_uri"] = "https://" + r.Host + keysPath
				}

				writeJSON(t, w, doc)
			}))
			defer srv.Close()

			e := newEnv(t)
			e.fetcher = newTestFetcher(t, srv, CIMDOptions{AllowPrivate: true})
			e.srv, e.mux = e.newServer(testBaseURL)

			clientID := srv.URL + testDocPath
			p := newPKCE()
			assertion := signAssertion(t, josev4.ES256, key, "k1", goodClaims(t, clientID))

			status, tr := e.token(exchangeForm(clientID, e.codeFor(clientID, p), p, assertion))
			if status != http.StatusOK || tr.AccessToken == "" {
				t.Errorf("exchange: status %d, %+v", status, tr)
			}
		})
	}
}
