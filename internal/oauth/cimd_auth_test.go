package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-jose/go-jose/v3"

	"github.com/samber/google-contacts-mcp/internal/store"
)

const (
	// testJWKSURI is a well-formed jwks_uri that the document tests never fetch.
	testJWKSURI = "https://client.example.com/jwks.json"
	// rsaTestBits is the smallest RSA size the server accepts.
	rsaTestBits = 2048
	// rsaWeakBits is below the accepted minimum.
	rsaWeakBits = 1024
	// algNone is the unsigned JWS algorithm, which a client must never be allowed to use.
	algNone = "none"
	// algHS256 is a symmetric algorithm: it needs a shared secret, which public metadata cannot carry.
	algHS256 = "HS256"
)

func newECKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()

	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("generate ec key: %v", err)
	}

	return k
}

func newRSAKey(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()

	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}

	return k
}

// jwksJSON returns a JWKS document holding keys, as a decoded JSON value.
func jwksJSON(t *testing.T, keys ...jose.JSONWebKey) any {
	t.Helper()

	raw, err := json.Marshal(jose.JSONWebKeySet{Keys: keys})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}

	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal jwks: %v", err)
	}

	return v
}

func pubKey(key any, kid, alg string) jose.JSONWebKey {
	return jose.JSONWebKey{Key: key, KeyID: kid, Algorithm: alg, Use: "sig"}
}

// fetchWith serves a document mutated by mutate and fetches it.
func fetchWith(t *testing.T, mutate func(d map[string]any)) (*store.OAuthClient, error) {
	t.Helper()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc := docFor(r)
		mutate(doc)
		writeJSON(t, w, doc)
	}))
	t.Cleanup(srv.Close)

	f := newTestFetcher(t, srv, CIMDOptions{AllowPrivate: true})
	c, _, err := f.Fetch(context.Background(), srv.URL+testDocPath)

	return c, err
}

func TestFetch_PrivateKeyJWTAccepted(t *testing.T) {
	t.Parallel()

	ec := newECKey(t, elliptic.P256())
	rs := newRSAKey(t, rsaTestBits)

	tests := []struct {
		name    string
		alg     string
		mutate  func(d map[string]any)
		wantURI string
	}{
		{"inline ES256", algES256, func(d map[string]any) {
			d["jwks"] = jwksJSON(t, pubKey(&ec.PublicKey, "k1", algES256))
		}, ""},
		{"inline RS256", algRS256, func(d map[string]any) {
			d["jwks"] = jwksJSON(t, pubKey(&rs.PublicKey, "k1", algRS256))
		}, ""},
		{"inline PS256", algPS256, func(d map[string]any) {
			d["jwks"] = jwksJSON(t, pubKey(&rs.PublicKey, "k1", algPS256))
		}, ""},
		{"key without alg or use", algES256, func(d map[string]any) {
			d["jwks"] = jwksJSON(t, jose.JSONWebKey{Key: &ec.PublicKey, KeyID: "k1"})
		}, ""},
		{"jwks_uri", algRS256, func(d map[string]any) {
			d["jwks_uri"] = testJWKSURI
		}, testJWKSURI},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, err := fetchWith(t, func(d map[string]any) {
				d["token_endpoint_auth_method"] = store.AuthMethodPrivateKeyJWT
				d["token_endpoint_auth_signing_alg"] = tt.alg
				tt.mutate(d)
			})
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}

			if c.AuthMethod != store.AuthMethodPrivateKeyJWT || c.SigningAlg != tt.alg || c.JWKSURI != tt.wantURI {
				t.Errorf("client = method %q alg %q uri %q", c.AuthMethod, c.SigningAlg, c.JWKSURI)
			}

			if (tt.wantURI == "") != (c.JWKS != nil && len(c.JWKS.Keys) == 1) {
				t.Errorf("JWKS = %v for uri %q", c.JWKS, tt.wantURI)
			}

			if c.IsPublic() {
				t.Error("private_key_jwt client reports IsPublic() = true")
			}
		})
	}
}

func TestFetch_PrivateKeyJWTRejected(t *testing.T) {
	t.Parallel()

	ec := newECKey(t, elliptic.P256())
	ec384 := newECKey(t, elliptic.P384())
	rs := newRSAKey(t, rsaTestBits)
	weak := newRSAKey(t, rsaWeakBits)

	okJWKS := func() any { return jwksJSON(t, pubKey(&ec.PublicKey, "k1", algES256)) }

	tests := []struct {
		name   string
		mutate func(d map[string]any)
	}{
		{"both jwks and jwks_uri", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = okJWKS()
			d["jwks_uri"] = testJWKSURI
		}},
		{"neither jwks nor jwks_uri", func(d map[string]any) { d["token_endpoint_auth_signing_alg"] = algES256 }},
		{"missing alg", func(d map[string]any) { d["jwks"] = okJWKS() }},
		{"alg none", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algNone
			d["jwks"] = okJWKS()
		}},
		{"alg HS256", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algHS256
			d["jwks"] = okJWKS()
		}},
		{"alg RS512 outside allow-list", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = "RS512"
			d["jwks"] = jwksJSON(t, pubKey(&rs.PublicKey, "k1", ""))
		}},
		{"ES256 with RSA key", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = jwksJSON(t, pubKey(&rs.PublicKey, "k1", ""))
		}},
		{"RS256 with EC key", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algRS256
			d["jwks"] = okJWKS()
		}},
		{"ES256 with P-384 key", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = jwksJSON(t, pubKey(&ec384.PublicKey, "k1", ""))
		}},
		{"RSA key below minimum size", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algRS256
			d["jwks"] = jwksJSON(t, pubKey(&weak.PublicKey, "k1", ""))
		}},
		{"key declares another alg", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = jwksJSON(t, pubKey(&ec.PublicKey, "k1", algRS256))
		}},
		{"key for encryption", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = jwksJSON(t, jose.JSONWebKey{Key: &ec.PublicKey, KeyID: "k1", Use: "enc"})
		}},
		{"private key material", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = jwksJSON(t, pubKey(ec, "k1", algES256))
		}},
		{"empty key set", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = map[string]any{"keys": []any{}}
		}},
		{"too many keys", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256

			keys := make([]jose.JSONWebKey, maxJWKSKeys+1)
			for i := range keys {
				keys[i] = pubKey(&newECKey(t, elliptic.P256()).PublicKey, "", algES256)
			}

			d["jwks"] = jwksJSON(t, keys...)
		}},
		{"jwks is not a key set", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks"] = "keys"
		}},
		{"jwks_uri over http", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks_uri"] = "http://client.example.com/jwks.json"
		}},
		{"jwks_uri with userinfo", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks_uri"] = "https://user:pw@client.example.com/jwks.json"
		}},
		{"jwks_uri with fragment", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks_uri"] = "https://client.example.com/jwks.json#k"
		}},
		{"jwks_uri without host", func(d map[string]any) {
			d["token_endpoint_auth_signing_alg"] = algES256
			d["jwks_uri"] = "https:///jwks.json"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := fetchWith(t, func(d map[string]any) {
				d["token_endpoint_auth_method"] = store.AuthMethodPrivateKeyJWT
				tt.mutate(d)
			})
			if err == nil {
				t.Fatal("bad private_key_jwt document accepted")
			}
		})
	}
}

// A public client's document may carry key fields; the server stores none of
// them, so a public client can never be treated as authenticated.
func TestFetch_PublicClientDropsKeyFields(t *testing.T) {
	t.Parallel()

	ec := newECKey(t, elliptic.P256())

	c, err := fetchWith(t, func(d map[string]any) {
		d["jwks"] = jwksJSON(t, pubKey(&ec.PublicKey, "k1", algES256))
		d["jwks_uri"] = testJWKSURI
		d["token_endpoint_auth_signing_alg"] = algES256
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if !c.IsPublic() || c.JWKS != nil || c.JWKSURI != "" || c.SigningAlg != "" {
		t.Errorf("public client kept key fields: %+v", c)
	}
}

func TestAllowedSigningAlgs(t *testing.T) {
	t.Parallel()

	got := AllowedSigningAlgs()
	if len(got) != 3 {
		t.Fatalf("AllowedSigningAlgs() = %v, want RS256, PS256, ES256", got)
	}

	got[0] = "HS256"

	if AllowedSigningAlgs()[0] == "HS256" {
		t.Error("AllowedSigningAlgs() returns the shared slice, callers can mutate the allow-list")
	}
}
