package oauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/go-jose/go-jose/v3"
)

const (
	// maxJWKSKeys bounds a client's key set: real ones hold one or two keys
	// (the current and the next, during rotation).
	maxJWKSKeys = 10
	// minRSAKeyBits is the smallest RSA modulus accepted for assertions (NIST SP 800-57).
	minRSAKeyBits = 2048
	// jwkUseSig is the only key use a client key may declare.
	jwkUseSig = "sig"

	// Signing algorithms a client assertion may use: asymmetric only, one per
	// key family. HS* would need a shared secret, which public metadata cannot carry.
	algRS256 = "RS256"
	algPS256 = "PS256"
	algES256 = "ES256"
)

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

// validateJWKS checks that set is a usable key set for assertions signed with
// alg: bounded, public keys only, each of the type alg needs and consistent
// with the key's own declared alg and use.
func validateJWKS(set *jose.JSONWebKeySet, alg string) error {
	if set == nil || len(set.Keys) == 0 {
		return errors.New("oauth: client metadata: jwks holds no keys")
	}

	if len(set.Keys) > maxJWKSKeys {
		return fmt.Errorf("oauth: client metadata: jwks holds more than %d keys", maxJWKSKeys)
	}

	for i := range set.Keys {
		if err := validateJWK(&set.Keys[i], alg); err != nil {
			return err
		}
	}

	return nil
}

func validateJWK(k *jose.JSONWebKey, alg string) error {
	if !k.Valid() {
		return errors.New("oauth: client metadata: jwks holds an invalid key")
	}

	// A private member in public metadata means the client leaked its key:
	// refuse the document rather than quietly use it.
	if !k.IsPublic() {
		return errors.New("oauth: client metadata: jwks must hold public keys only")
	}

	if k.Use != "" && k.Use != jwkUseSig {
		return fmt.Errorf("oauth: client metadata: jwks key use %q is not %q", k.Use, jwkUseSig)
	}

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
