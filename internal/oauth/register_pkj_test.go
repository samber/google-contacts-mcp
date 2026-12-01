package oauth

import (
	"context"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	josev3 "github.com/go-jose/go-jose/v3"
	josev4 "github.com/go-jose/go-jose/v4"
	"golang.org/x/time/rate"

	"github.com/samber/google-contacts-mcp/internal/store"
)

// postJSON sends body as a JSON POST to target through the env's mux.
func (e *env) postJSON(target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(e.t.Context(), http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	return e.do(req)
}

// registerBody builds a DCR request body for a private_key_jwt client; mutate
// adjusts the fields before it is encoded.
func registerBody(t *testing.T, mutate func(m map[string]any)) string {
	t.Helper()

	m := map[string]any{
		"client_name":                "Agent",
		"redirect_uris":              []string{testRedirect},
		"token_endpoint_auth_method": store.AuthMethodPrivateKeyJWT,
	}
	mutate(m)

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	return string(raw)
}

func TestRegister_PrivateKeyJWTAccepted(t *testing.T) {
	t.Parallel()

	ec := newECKey(t, elliptic.P256())

	tests := []struct {
		name    string
		mutate  func(m map[string]any)
		wantURI string
	}{
		{"inline jwks", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algES256
			m["jwks"] = jwksJSON(t, pubKey(&ec.PublicKey, "k1", algES256))
		}, ""},
		{"jwks_uri", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algRS256
			m["jwks_uri"] = testJWKSURI
		}, testJWKSURI},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			st := openStore(t)
			r := NewClientResolver(st, NewCIMDFetcher(CIMDOptions{}))

			rec := postRegister(t, r, registerBody(t, tt.mutate))
			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
			}

			var resp struct {
				ClientID string `json:"client_id"`
				Method   string `json:"token_endpoint_auth_method"`
				Alg      string `json:"token_endpoint_auth_signing_alg"`
				JWKSURI  string `json:"jwks_uri"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}

			if resp.Method != store.AuthMethodPrivateKeyJWT || resp.Alg == "" || resp.JWKSURI != tt.wantURI {
				t.Errorf("response = %+v", resp)
			}

			c, err := st.ClientByID(context.Background(), resp.ClientID)
			if err != nil {
				t.Fatalf("ClientByID: %v", err)
			}

			if c.Kind != store.ClientKindDCR || c.IsPublic() || c.GetTokenEndpointAuthSigningAlgorithm() != resp.Alg ||
				c.GetJSONWebKeysURI() != tt.wantURI || (tt.wantURI == "") != (c.GetJSONWebKeys() != nil) {
				t.Errorf("stored client = %+v", c)
			}
		})
	}
}

func TestRegister_PrivateKeyJWTRejected(t *testing.T) {
	t.Parallel()

	ec := newECKey(t, elliptic.P256())
	weak := newRSAKey(t, rsaWeakBits)

	tests := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"no keys", func(m map[string]any) { m["token_endpoint_auth_signing_alg"] = algES256 }},
		{"no alg", func(m map[string]any) { m["jwks"] = jwksJSON(t, pubKey(&ec.PublicKey, "k1", algES256)) }},
		{"HS256", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algHS256
			m["jwks"] = jwksJSON(t, pubKey(&ec.PublicKey, "k1", algES256))
		}},
		{"jwks and jwks_uri", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algES256
			m["jwks"] = jwksJSON(t, pubKey(&ec.PublicKey, "k1", algES256))
			m["jwks_uri"] = testJWKSURI
		}},
		{"jwks_uri over http", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algES256
			m["jwks_uri"] = "http://client.example.com/jwks.json"
		}},
		{"private key material", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algES256
			m["jwks"] = jwksJSON(t, pubKey(ec, "k1", algES256))
		}},
		{"weak RSA key", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algRS256
			m["jwks"] = jwksJSON(t, pubKey(&weak.PublicKey, "k1", ""))
		}},
		{"too many keys", func(m map[string]any) {
			m["token_endpoint_auth_signing_alg"] = algES256

			keys := make([]josev3.JSONWebKey, maxJWKSKeys+1)
			for i := range keys {
				keys[i] = pubKey(&newECKey(t, elliptic.P256()).PublicKey, "", algES256)
			}

			m["jwks"] = jwksJSON(t, keys...)
		}},
		{"client_secret_basic", func(m map[string]any) { m["token_endpoint_auth_method"] = "client_secret_basic" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			st := openStore(t)
			r := NewClientResolver(st, NewCIMDFetcher(CIMDOptions{}))

			rec := postRegister(t, r, registerBody(t, tt.mutate))
			assertRegisterError(t, rec, "invalid_client_metadata")
		})
	}
}

// A public registration keeps ignoring key fields, so it can never be stored as confidential.
func TestRegister_PublicClientDropsKeyFields(t *testing.T) {
	t.Parallel()

	st := openStore(t)
	r := NewClientResolver(st, NewCIMDFetcher(CIMDOptions{}))

	rec := postRegister(t, r, registerBody(t, func(m map[string]any) {
		m["token_endpoint_auth_method"] = authMethodNone
		m["jwks_uri"] = testJWKSURI
		m["token_endpoint_auth_signing_alg"] = algES256
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}

	if strings.Contains(rec.Body.String(), "jwks_uri") {
		t.Errorf("public registration echoed key fields: %s", rec.Body)
	}
}

// A DCR-registered private_key_jwt client completes the whole flow, and its
// registered keys are what the assertion is checked against.
func TestPKJ_RegisteredThroughDCR(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	key := newECKey(t, elliptic.P256())

	rec := e.postJSON("/oauth/register", registerBody(t, func(m map[string]any) {
		m["token_endpoint_auth_signing_alg"] = algES256
		m["jwks"] = jwksJSON(t, pubKey(&key.PublicKey, "k1", algES256))
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: status %d, body %s", rec.Code, rec.Body)
	}

	var reg struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil {
		t.Fatalf("decode: %v", err)
	}

	sign := func(k any) string {
		return signAssertion(t, josev4.ES256, k, "k1", goodClaims(t, reg.ClientID))
	}

	p := newPKCE()
	code := e.codeFor(reg.ClientID, p)

	// The registered client id with someone else's key is refused.
	status, bad := e.token(exchangeForm(reg.ClientID, code, p, sign(newECKey(t, elliptic.P256()))))
	if status == http.StatusOK || bad.AccessToken != "" {
		t.Fatalf("assertion signed by an unregistered key accepted: status %d, %+v", status, bad)
	}

	status, tr := e.token(exchangeForm(reg.ClientID, code, p, sign(key)))
	if status != http.StatusOK || tr.AccessToken == "" || tr.RefreshToken == "" {
		t.Fatalf("exchange: status %d, %+v", status, tr)
	}

	status, none := e.token(refreshForm(reg.ClientID, tr.RefreshToken, ""))
	if status == http.StatusOK || none.Error != errInvalidClientCode {
		t.Errorf("refresh without assertion: status %d, error %q, want invalid_client", status, none.Error)
	}
}

func TestJWKSFetcher_GlobalBudget(t *testing.T) {
	t.Parallel()

	h := newJWKSHarness(t, CIMDOptions{})
	// Two fetches, no refill: a frozen clock never earns tokens back.
	h.f.limit = newBucket(rate.Limit(1), 2)

	loc := func(i int) string { return fmt.Sprintf("%s/jwks/%d.json", h.srv.URL, i) }

	for i := range 2 {
		if _, err := h.f.Resolve(context.Background(), loc(i), false); err != nil {
			t.Fatalf("Resolve %d inside the budget: %v", i, err)
		}
	}

	if _, err := h.f.Resolve(context.Background(), loc(2), false); !errors.Is(err, ErrJWKSRateLimited) {
		t.Errorf("Resolve past the budget = %v, want ErrJWKSRateLimited", err)
	}

	// A cached key set is still served once the budget is spent.
	if _, err := h.f.Resolve(context.Background(), loc(0), false); err != nil {
		t.Errorf("cached Resolve with a spent budget: %v", err)
	}

	if got := h.hits.Load(); got != 2 {
		t.Errorf("%d requests, want 2", got)
	}

	// Refilled by time, the budget serves new fetches again.
	h.advance(3 * time.Second)

	if _, err := h.f.Resolve(context.Background(), loc(2), false); err != nil {
		t.Errorf("Resolve after the budget refilled: %v", err)
	}
}
