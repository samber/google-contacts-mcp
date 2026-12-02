package mcpauth_test

import (
	"strings"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/mcpauth/conformance"
)

func TestNewValidation(t *testing.T) {
	t.Parallel()

	good := mcpauth.Config{Issuer: "https://mcp.example.com", Scope: "s", Secret: []byte(strings.Repeat("k", 32))}

	cases := map[string]func(*mcpauth.Config){
		"http non-loopback issuer": func(c *mcpauth.Config) { c.Issuer = "http://mcp.example.com" },
		"trailing slash":           func(c *mcpauth.Config) { c.Issuer += "/" },
		"empty scope":              func(c *mcpauth.Config) { c.Scope = "" },
		"short secret":             func(c *mcpauth.Config) { c.Secret = []byte("short") },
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
