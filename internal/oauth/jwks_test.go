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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
	"golang.org/x/time/rate"
)

// jwksHarness serves a mutable key set and counts requests to it.
type jwksHarness struct {
	srv  *httptest.Server
	hits atomic.Int32
	// keys is the key set served; swap it to simulate rotation.
	keys atomic.Pointer[[]jose.JSONWebKey]
	// clock is the fetcher's time, in Unix nanoseconds.
	clock atomic.Int64
	f     *jwksFetcher
}

func newJWKSHarness(t *testing.T, opts CIMDOptions) *jwksHarness {
	t.Helper()

	h := &jwksHarness{}
	h.clock.Store(fetchNow.UnixNano())

	first := []jose.JSONWebKey{pubKey(&newECKey(t, elliptic.P256()).PublicKey, "k1", algES256)}
	h.keys.Store(&first)

	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h.hits.Add(1)
		writeJSON(t, w, jwksJSON(t, *h.keys.Load()...))
	}))
	t.Cleanup(h.srv.Close)

	opts.AllowPrivate = true
	h.f = newJWKSFetcher(newTestFetcher(t, h.srv, opts), func() time.Time { return time.Unix(0, h.clock.Load()) })

	return h
}

func (h *jwksHarness) advance(d time.Duration) { h.clock.Add(int64(d)) }

func (h *jwksHarness) uri() string { return h.srv.URL + "/jwks.json" }

func kids(set *jose.JSONWebKeySet) string {
	ids := make([]string, len(set.Keys))
	for i, k := range set.Keys {
		ids[i] = k.KeyID
	}

	return strings.Join(ids, ",")
}

func TestJWKSFetcher_FetchesAndCaches(t *testing.T) {
	t.Parallel()

	h := newJWKSHarness(t, CIMDOptions{})

	for range 3 {
		set, err := h.f.Resolve(context.Background(), h.uri(), false)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}

		if got := kids(set); got != "k1" {
			t.Fatalf("kids = %q, want k1", got)
		}
	}

	if got := h.hits.Load(); got != 1 {
		t.Errorf("%d requests for 3 cached resolves, want 1", got)
	}
}

func TestJWKSFetcher_CacheExpiresAfterTTL(t *testing.T) {
	t.Parallel()

	h := newJWKSHarness(t, CIMDOptions{})
	if _, err := h.f.Resolve(context.Background(), h.uri(), false); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	h.advance(jwksCacheTTL - time.Second)

	if _, err := h.f.Resolve(context.Background(), h.uri(), false); err != nil {
		t.Fatalf("Resolve before ttl: %v", err)
	}

	if got := h.hits.Load(); got != 1 {
		t.Errorf("%d requests just before the TTL, want 1", got)
	}

	h.advance(2 * time.Second)

	if _, err := h.f.Resolve(context.Background(), h.uri(), false); err != nil {
		t.Fatalf("Resolve after ttl: %v", err)
	}

	if got := h.hits.Load(); got != 2 {
		t.Errorf("%d requests after the TTL, want 2", got)
	}
}

func TestJWKSFetcher_ForcedRefreshThrottled(t *testing.T) {
	t.Parallel()

	h := newJWKSHarness(t, CIMDOptions{})
	if _, err := h.f.Resolve(context.Background(), h.uri(), false); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	rotated := []jose.JSONWebKey{pubKey(&newECKey(t, elliptic.P256()).PublicKey, "k2", algES256)}
	h.keys.Store(&rotated)

	// Inside the interval a forced refresh serves the cache: a flood of bad
	// assertions must not become a flood of outbound requests.
	h.advance(jwksMinRefreshInterval - time.Second)

	for range 5 {
		set, err := h.f.Resolve(context.Background(), h.uri(), true)
		if err != nil {
			t.Fatalf("forced Resolve: %v", err)
		}

		if got := kids(set); got != "k1" {
			t.Fatalf("throttled refresh returned %q, want the cached k1", got)
		}
	}

	if got := h.hits.Load(); got != 1 {
		t.Fatalf("%d requests inside the refresh interval, want 1", got)
	}

	h.advance(2 * time.Second)

	set, err := h.f.Resolve(context.Background(), h.uri(), true)
	if err != nil {
		t.Fatalf("forced Resolve after interval: %v", err)
	}

	if got := kids(set); got != "k2" {
		t.Errorf("rotated key set = %q, want k2", got)
	}

	if got := h.hits.Load(); got != 2 {
		t.Errorf("%d requests after the interval, want 2", got)
	}
}

func TestJWKSFetcher_RefusesPrivateAddress(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, jwksJSON(t, pubKey(&newECKey(t, elliptic.P256()).PublicKey, "k1", algES256)))
	}))
	defer srv.Close()

	// No AllowPrivate: the loopback test server must be unreachable.
	f := newJWKSFetcher(newTestFetcher(t, srv, CIMDOptions{}), time.Now)

	_, err := f.Resolve(context.Background(), srv.URL+"/jwks.json", false)
	if !errors.Is(err, ErrForbiddenAddress) {
		t.Errorf("Resolve on loopback = %v, want ErrForbiddenAddress", err)
	}
}

func TestJWKSFetcher_RefusesBadLocation(t *testing.T) {
	t.Parallel()

	h := newJWKSHarness(t, CIMDOptions{})

	for _, loc := range []string{"http://client.example.com/jwks.json", "https:///jwks.json", "", "https://u:p@client.example.com/j"} {
		if _, err := h.f.Resolve(context.Background(), loc, false); err == nil {
			t.Errorf("Resolve(%q) succeeded", loc)
		}
	}

	if got := h.hits.Load(); got != 0 {
		t.Errorf("%d requests for refused locations, want 0", got)
	}
}

func TestJWKSFetcher_BadResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		handler func(t *testing.T, w http.ResponseWriter)
		opts    CIMDOptions
	}{
		{"server error", func(_ *testing.T, w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }, CIMDOptions{}},
		{"not found", func(_ *testing.T, w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }, CIMDOptions{}},
		{"malformed json", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			w.Header().Set("Content-Type", "application/json")

			if _, err := w.Write([]byte(`{"keys": [`)); err != nil {
				t.Errorf("write: %v", err)
			}
		}, CIMDOptions{}},
		{"wrong content type", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			w.Header().Set("Content-Type", "text/html")

			if _, err := w.Write([]byte(`{"keys": []}`)); err != nil {
				t.Errorf("write: %v", err)
			}
		}, CIMDOptions{}},
		{"no keys", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			writeJSON(t, w, map[string]any{"keys": []any{}})
		}, CIMDOptions{}},
		{"private key material", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			writeJSON(t, w, jwksJSON(t, pubKey(newECKey(t, elliptic.P256()), "k1", algES256)))
		}, CIMDOptions{}},
		{"too many keys", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()

			keys := make([]jose.JSONWebKey, maxJWKSKeys+1)
			for i := range keys {
				keys[i] = pubKey(&newECKey(t, elliptic.P256()).PublicKey, fmt.Sprintf("k%d", i), algES256)
			}

			writeJSON(t, w, jwksJSON(t, keys...))
		}, CIMDOptions{}},
		{"oversize body", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			writeJSON(t, w, jwksJSON(t, pubKey(&newECKey(t, elliptic.P256()).PublicKey, "k1", algES256)))
		}, CIMDOptions{MaxBytes: 32}},
		{
			"slow response", func(_ *testing.T, w http.ResponseWriter) {
				time.Sleep(300 * time.Millisecond)
				w.WriteHeader(http.StatusOK)
			},
			CIMDOptions{Timeout: 50 * time.Millisecond},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tt.handler(t, w) }))
			defer srv.Close()

			tt.opts.AllowPrivate = true
			f := newJWKSFetcher(newTestFetcher(t, srv, tt.opts), time.Now)

			if _, err := f.Resolve(context.Background(), srv.URL+"/jwks.json", false); err == nil {
				t.Fatal("bad jwks response accepted")
			}

			// A failure must not be cached: the next call goes out again.
			f.mu.Lock()
			n := len(f.cache)
			f.mu.Unlock()

			if n != 0 {
				t.Errorf("failed fetch left %d cache entries", n)
			}
		})
	}
}

func TestJWKSFetcher_AcceptsJWKSetMediaType(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jwk-set+json")

		if err := json.NewEncoder(w).Encode(jwksJSON(t, pubKey(&newECKey(t, elliptic.P256()).PublicKey, "k1", algES256))); err != nil {
			t.Errorf("encode: %v", err)
		}
	}))
	defer srv.Close()

	f := newJWKSFetcher(newTestFetcher(t, srv, CIMDOptions{AllowPrivate: true}), time.Now)
	if _, err := f.Resolve(context.Background(), srv.URL+"/jwks.json", false); err != nil {
		t.Errorf("Resolve with application/jwk-set+json: %v", err)
	}
}

func TestJWKSFetcher_CacheIsBounded(t *testing.T) {
	t.Parallel()

	h := newJWKSHarness(t, CIMDOptions{})
	// The test resolves more distinct URLs than the global budget allows.
	h.f.limit = newBucket(rate.Inf, 1)

	for i := range maxJWKSCacheEntries + 20 {
		h.advance(time.Millisecond) // distinct fetch times, so "oldest" is well defined

		if _, err := h.f.Resolve(context.Background(), fmt.Sprintf("%s/jwks/%d.json", h.srv.URL, i), false); err != nil {
			t.Fatalf("Resolve %d: %v", i, err)
		}
	}

	h.f.mu.Lock()
	defer h.f.mu.Unlock()

	if got := len(h.f.cache); got != maxJWKSCacheEntries {
		t.Errorf("cache holds %d entries, want %d", got, maxJWKSCacheEntries)
	}
}

func TestJWKSFetcher_GlobalBudget(t *testing.T) {
	t.Parallel()

	h := newJWKSHarness(t, CIMDOptions{})
	// Two fetches, then a refill of one token per second.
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

func TestKeepSignatureKeys(t *testing.T) {
	t.Parallel()

	k1, k2 := newECKey(t, elliptic.P256()), newECKey(t, elliptic.P256())

	tests := []struct {
		name     string
		keys     []jose.JSONWebKey
		wantKIDs []string
		wantErr  bool
	}{
		{"use sig kept", []jose.JSONWebKey{{Key: &k1.PublicKey, KeyID: "k1", Use: jwkUseSig}}, []string{"k1"}, false},
		{"use omitted becomes sig", []jose.JSONWebKey{{Key: &k1.PublicKey, KeyID: "k1"}}, []string{"k1"}, false},
		{"encryption key dropped", []jose.JSONWebKey{
			{Key: &k1.PublicKey, KeyID: "k1", Use: "enc"},
			{Key: &k2.PublicKey, KeyID: "k2"},
		}, []string{"k2"}, false},
		{"no signature key left", []jose.JSONWebKey{{Key: &k1.PublicKey, KeyID: "k1", Use: "enc"}}, nil, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			set := &jose.JSONWebKeySet{Keys: tt.keys}

			err := keepSignatureKeys(set)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}

			if err != nil {
				return
			}

			if len(set.Keys) != len(tt.wantKIDs) {
				t.Fatalf("kept %d keys, want %v", len(set.Keys), tt.wantKIDs)
			}

			for i, k := range set.Keys {
				if k.KeyID != tt.wantKIDs[i] || k.Use != jwkUseSig {
					t.Errorf("key %d = kid %q use %q, want kid %q use %q", i, k.KeyID, k.Use, tt.wantKIDs[i], jwkUseSig)
				}
			}
		})
	}
}
