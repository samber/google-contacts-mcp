package mcpauth

import (
	"crypto/x509"
	"log/slog"
	"time"
)

// Config holds the per-product settings of the authorization server.
type Config struct {
	// Issuer is the public origin: https, or http on a loopback host, with
	// no path, query or fragment.
	Issuer string
	// Resource is the protected resource identifier and the audience of
	// every token: Issuer + "/mcp", the only value New accepts. Empty selects it.
	Resource string
	// Scope is the single scope the product grants.
	Scope string
	// ScopeSentence is the plain sentence the consent page shows for Scope.
	ScopeSentence string
	// RefreshTTL is how long a refresh token stays valid. Each refresh
	// issues a new one valid as long again, so a user who connects at least
	// once per RefreshTTL stays signed in. Required: New refuses zero or less.
	RefreshTTL time.Duration
	// EnableDCR turns on POST /oauth/register.
	EnableDCR bool
	// CallbackPath is the path of the upstream callback, such as
	// /oauth/google/callback. It must sit under /oauth/, where the sign-in
	// cookie is sent.
	CallbackPath string
	// Branding styles the consent and error pages.
	Branding Branding
	// Secret is the key material for signed cookies and state; at least MinSecretBytes.
	Secret []byte
	// Logger receives structured logs; nil selects slog.Default.
	Logger *slog.Logger
	// Metrics records client-auth, key-set and document outcomes; nil selects a no-op.
	Metrics Metrics
	// Now is the clock; nil selects time.Now.
	Now func() time.Time
	// InsecureAllowLoopbackFetch lets the CIMD and key-set fetchers reach loopback
	// hosts. It exists for tests only: New refuses it outside a test binary.
	InsecureAllowLoopbackFetch bool
	// InsecureFetchRootCAs replaces the system roots the CIMD and key-set
	// fetchers trust, so a test can serve documents over TLS from a local
	// host. It exists for tests only: New refuses it outside a test binary.
	InsecureFetchRootCAs *x509.CertPool
}

// Branding carries the product identity shown on the consent and error pages.
type Branding struct {
	ProductName string
	SiteURL     string
	PrivacyURL  string
	TermsURL    string
	// TokensCSS is the site's design tokens, embedded byte-identical.
	TokensCSS []byte
	// FontWOFF2 is the site's text font, served by the authorization server itself.
	FontWOFF2 []byte
	// LogoSVG is the site's logo.
	LogoSVG []byte
}

// Metrics is the recorder the package reports to; the app maps it onto its own registry.
type Metrics interface {
	ClientAuth(result string)
	KeySetFetch(result string)
	DocumentRefused(reason string)
	Grant()
}

// noopMetrics is the default recorder.
type noopMetrics struct{}

func (noopMetrics) ClientAuth(string)      {}
func (noopMetrics) KeySetFetch(string)     {}
func (noopMetrics) DocumentRefused(string) {}
func (noopMetrics) Grant()                 {}
