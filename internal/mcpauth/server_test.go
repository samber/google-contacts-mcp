package mcpauth_test

import (
	"strings"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/mcpauth/conformance"
)

func TestNewValidation(t *testing.T) {
	t.Parallel()

	good := mcpauth.Config{
		Issuer: "https://mcp.example.com", Scope: "s", Secret: []byte(strings.Repeat("k", 32)),
		CallbackPath: "/oauth/google/callback",
	}

	cases := map[string]func(*mcpauth.Config){
		"http non-loopback issuer": func(c *mcpauth.Config) { c.Issuer = "http://mcp.example.com" },
		"trailing slash":           func(c *mcpauth.Config) { c.Issuer += "/" },
		"empty scope":              func(c *mcpauth.Config) { c.Scope = "" },
		"short secret":             func(c *mcpauth.Config) { c.Secret = []byte("short") },
		"no callback path":         func(c *mcpauth.Config) { c.CallbackPath = "" },
		"callback outside /oauth/": func(c *mcpauth.Config) { c.CallbackPath = "/google/callback" },
		"callback on /oauth/":      func(c *mcpauth.Config) { c.CallbackPath = "/oauth/" },
		"callback not clean":       func(c *mcpauth.Config) { c.CallbackPath = "/oauth/../callback" },
		"callback with a wildcard": func(c *mcpauth.Config) { c.CallbackPath = "/oauth/{name}/callback" },
		"callback with a query":    func(c *mcpauth.Config) { c.CallbackPath = "/oauth/callback?x=1" },
		"callback on authorize":    func(c *mcpauth.Config) { c.CallbackPath = "/oauth/authorize" },
		"callback on consent":      func(c *mcpauth.Config) { c.CallbackPath = "/oauth/consent" },
		"callback on token":        func(c *mcpauth.Config) { c.CallbackPath = "/oauth/token" },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := good
			mutate(&cfg)

			if _, err := mcpauth.New(cfg, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u")); err == nil {
				t.Fatal("New succeeded, want error")
			}
		})
	}

	if _, err := mcpauth.New(good, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u")); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
}
