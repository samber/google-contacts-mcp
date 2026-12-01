package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v3"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

const (
	// maxJWKSKeys bounds a client's key set: real ones hold one or two keys
	// (the current and the next, during rotation).
	maxJWKSKeys = 10
	// minRSAKeyBits is the smallest RSA modulus accepted for assertions (NIST SP 800-57).
	minRSAKeyBits = 2048
	// jwkUseSig is the JWK use of a signature key: fosite verifies assertions
	// only with keys that declare it.
	jwkUseSig = "sig"
	// mediaTypeJWKSet is the registered JWKS media type (RFC 7517 §8.5), also accepted next to plain JSON.
	mediaTypeJWKSet = "application/jwk-set+json"
	// jwksCacheTTL bounds how long a fetched key set is trusted: clients
	// rotate keys rarely, and an hour limits how long a withdrawn key keeps working.
	jwksCacheTTL = time.Hour
	// jwksMinRefreshInterval is the shortest gap between two forced refetches of one jwks_uri.
	jwksMinRefreshInterval = time.Minute
	// jwksFetchRate and jwksFetchBurst bound outbound jwks_uri fetches across
	// all clients. Anyone can publish a CIMD document naming any https URL, so
	// without a global budget the server could be pointed at a third-party host
	// in bulk. Real clients fetch once an hour.
	jwksFetchRate  rate.Limit = 5
	jwksFetchBurst int        = 20
	// maxJWKSCacheEntries bounds the cache: each entry stands for a client
	// document someone published, and those arrive at the CIMD fetch rate.
	maxJWKSCacheEntries = 256

	// Signing algorithms a client assertion may use: asymmetric only, one per
	// key family. HS* would need a shared secret, which public metadata cannot carry.
	algRS256 = "RS256"
	algPS256 = "PS256"
	algES256 = "ES256"
)

// ErrJWKSRateLimited reports that a client's keys needed a fetch while the
// global fetch budget was spent.
var ErrJWKSRateLimited = errors.New("oauth: too many jwks fetches, retry later")

// allowedSigningAlgs is the allow-list of token_endpoint_auth_signing_alg values.
var allowedSigningAlgs = []string{algRS256, algPS256, algES256}

// AllowedSigningAlgs returns a copy of the assertion algorithms the server
// accepts, for the authorization server metadata.
func AllowedSigningAlgs() []string { return slices.Clone(allowedSigningAlgs) }

// validateJWKSURI checks the shape of a jwks_uri: an https URL with a host and
// no userinfo or fragment. Reachability is checked when the keys are fetched.
func validateJWKSURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("oauth: client metadata: jwks_uri is not a URL: %w", err)
	}

	switch {
	case u.Scheme != schemeHTTPS:
		return errors.New("oauth: client metadata: jwks_uri must use https")
	case u.Hostname() == "":
		return errors.New("oauth: client metadata: jwks_uri has no host")
	case u.User != nil:
		return errors.New("oauth: client metadata: jwks_uri must not contain userinfo")
	// The Contains check catches an empty fragment ("...#"), which url.Parse drops.
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return errors.New("oauth: client metadata: jwks_uri must not contain a fragment")
	}

	return nil
}

// validateJWKSShape checks what holds for every key set whatever its
// algorithm: non-empty, bounded, and made of valid public keys, of which it
// keeps only the signature keys (keepSignatureKeys). It also guards key sets
// fetched from a jwks_uri, whose algorithm it does not know.
func validateJWKSShape(set *jose.JSONWebKeySet) error {
	if set == nil || len(set.Keys) == 0 {
		return errors.New("oauth: client metadata: jwks holds no keys")
	}

	if len(set.Keys) > maxJWKSKeys {
		return fmt.Errorf("oauth: client metadata: jwks holds more than %d keys", maxJWKSKeys)
	}

	for i := range set.Keys {
		k := &set.Keys[i]
		if !k.Valid() {
			return errors.New("oauth: client metadata: jwks holds an invalid key")
		}

		// A private member in public metadata means the client leaked its key:
		// refuse the document rather than quietly use it.
		if !k.IsPublic() {
			return errors.New("oauth: client metadata: jwks must hold public keys only")
		}
	}

	return keepSignatureKeys(set)
}

// keepSignatureKeys drops the keys of set meant for another use than
// signatures and rewrites an omitted use to "sig": RFC 7517 makes use
// optional, but fosite ignores every key whose use is not "sig". A set with
// no signature key left is refused.
func keepSignatureKeys(set *jose.JSONWebKeySet) error {
	kept := make([]jose.JSONWebKey, 0, len(set.Keys))

	for _, k := range set.Keys {
		if k.Use != "" && k.Use != jwkUseSig {
			continue
		}

		k.Use = jwkUseSig
		kept = append(kept, k)
	}

	if len(kept) == 0 {
		return errors.New("oauth: client metadata: jwks holds no signature key")
	}

	set.Keys = kept

	return nil
}

// validateJWKS checks that set is a usable key set for assertions signed with
// alg: the shape rules, plus each key of the type alg needs and consistent
// with the key's own declared alg.
func validateJWKS(set *jose.JSONWebKeySet, alg string) error {
	if err := validateJWKSShape(set); err != nil {
		return err
	}

	for i := range set.Keys {
		if err := validateJWKForAlg(&set.Keys[i], alg); err != nil {
			return err
		}
	}

	return nil
}

func validateJWKForAlg(k *jose.JSONWebKey, alg string) error {
	if k.Algorithm != "" && k.Algorithm != alg {
		return fmt.Errorf("oauth: client metadata: jwks key alg %q does not match %q", k.Algorithm, alg)
	}

	switch alg {
	case algRS256, algPS256:
		pub, ok := k.Key.(*rsa.PublicKey)
		if !ok {
			return fmt.Errorf("oauth: client metadata: %s needs an RSA key", alg)
		}

		if pub.N.BitLen() < minRSAKeyBits {
			return fmt.Errorf("oauth: client metadata: RSA key shorter than %d bits", minRSAKeyBits)
		}
	case algES256:
		pub, ok := k.Key.(*ecdsa.PublicKey)
		if !ok || pub.Curve != elliptic.P256() {
			return errors.New("oauth: client metadata: ES256 needs a P-256 key")
		}
	default:
		return fmt.Errorf("oauth: client metadata: unsupported signing alg %q", alg)
	}

	return nil
}

// fetchJWKS downloads the key set at rawURL through the fetcher's SSRF-guarded
// client, with the same timeout, redirect and size limits as a metadata document.
func (f *CIMDFetcher) fetchJWKS(ctx context.Context, rawURL string) (*jose.JSONWebKeySet, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("oauth: jwks_uri: %w", err)
	}

	if err := f.checkLiteralHost(u); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("oauth: jwks: %w", err)
	}

	req.Header.Set("Accept", mediaTypeJSON)

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauth: fetch jwks: %w", err)
	}

	defer func() { _ = resp.Body.Close() }() // read-only body; a close error changes nothing

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oauth: fetch jwks: status %d", resp.StatusCode)
	}

	body, err := readJSONBody(resp, f.opts.MaxBytes, mediaTypeJSON, mediaTypeJWKSet)
	if err != nil {
		return nil, err
	}

	var set jose.JSONWebKeySet
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("oauth: decode jwks: %w", err)
	}

	if err := validateJWKSShape(&set); err != nil {
		return nil, err
	}

	return &set, nil
}

// jwksEntry is one cached key set.
type jwksEntry struct {
	set       *jose.JSONWebKeySet
	fetchedAt time.Time
}

// jwksFetcher implements fosite.JWKSFetcherStrategy. It resolves a client's
// jwks_uri through the SSRF-guarded fetcher, caches the key set, and bounds
// how often a failed signature check can trigger a new outbound fetch.
type jwksFetcher struct {
	f      *CIMDFetcher
	now    func() time.Time
	flight singleflight.Group
	// limit is the global budget of outbound fetches.
	limit *bucket

	mu    sync.Mutex
	cache map[string]jwksEntry
}

func newJWKSFetcher(f *CIMDFetcher, now func() time.Time) *jwksFetcher {
	return &jwksFetcher{
		f: f, now: now, limit: newBucket(jwksFetchRate, jwksFetchBurst),
		cache: make(map[string]jwksEntry),
	}
}

// Resolve implements fosite.JWKSFetcherStrategy. fosite calls it again with
// ignoreCache set when no cached key matches an assertion's kid, which is how
// a rotated key is picked up; a forced refetch younger than
// jwksMinRefreshInterval serves the cached set instead, so a caller replaying
// bad assertions cannot make this server hit the client's host on every request.
func (j *jwksFetcher) Resolve(ctx context.Context, location string, ignoreCache bool) (*jose.JSONWebKeySet, error) {
	if err := validateJWKSURI(location); err != nil {
		return nil, err
	}

	if set, ok := j.cached(location, ignoreCache); ok {
		return set, nil
	}

	// The shared fetch must not die with whichever caller started it; the
	// fetcher's own timeout still bounds it.
	v, err, _ := j.flight.Do(location, func() (any, error) {
		if ok, _ := j.limit.take(j.now()); !ok {
			return nil, ErrJWKSRateLimited
		}

		set, ferr := j.f.fetchJWKS(context.WithoutCancel(ctx), location)
		if ferr != nil {
			return nil, ferr
		}

		j.put(location, set)

		return set, nil
	})
	if err != nil {
		return nil, err
	}

	set, ok := v.(*jose.JSONWebKeySet)
	if !ok {
		return nil, fmt.Errorf("oauth: resolve jwks %q: unexpected %T", location, v)
	}

	return set, nil
}

// cached returns the cached key set for location when it is young enough.
func (j *jwksFetcher) cached(location string, ignoreCache bool) (*jose.JSONWebKeySet, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()

	e, ok := j.cache[location]
	if !ok {
		return nil, false
	}

	maxAge := jwksCacheTTL
	if ignoreCache {
		maxAge = jwksMinRefreshInterval
	}

	return e.set, j.now().Sub(e.fetchedAt) < maxAge
}

// put caches set, first dropping expired entries and, when the cache is still
// full, the oldest one, so distinct jwks_uri values cannot grow it without bound.
func (j *jwksFetcher) put(location string, set *jose.JSONWebKeySet) {
	j.mu.Lock()
	defer j.mu.Unlock()

	now := j.now()

	if _, exists := j.cache[location]; !exists && len(j.cache) >= maxJWKSCacheEntries {
		var (
			oldest   string
			oldestAt time.Time
		)

		for loc, e := range j.cache {
			if now.Sub(e.fetchedAt) >= jwksCacheTTL {
				delete(j.cache, loc)
				continue
			}

			if oldest == "" || e.fetchedAt.Before(oldestAt) {
				oldest, oldestAt = loc, e.fetchedAt
			}
		}

		if len(j.cache) >= maxJWKSCacheEntries {
			delete(j.cache, oldest)
		}
	}

	j.cache[location] = jwksEntry{set: set, fetchedAt: now}
}
