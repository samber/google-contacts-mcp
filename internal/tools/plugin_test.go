package tools

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

const (
	// pluginManifestPath is the OpenAI plugin manifest, relative to this package.
	pluginManifestPath = "../../plugin/openai/.agent-plugin/plugin.json"
	// pluginMCPPath is the plugin's MCP server list, relative to this package.
	pluginMCPPath = "../../plugin/openai/.mcp.json"
	// pluginMCPRef is how the manifest names the MCP server list, relative to
	// the package root.
	pluginMCPRef = "./.mcp.json"
	// pluginMCPServersKey is the only top-level key the portal accepts in .mcp.json.
	pluginMCPServersKey = "mcpServers"
	// pluginIconPath is the plugin's listing icon, relative to this package.
	pluginIconPath = "../../plugin/openai/assets/icon.png"
	// siteIconPath is the website's 512 px icon, which the listing icon copies.
	siteIconPath = "../../site/public/web-app-manifest-512x512.png"
)

// TestOpenAIPluginPackage pins two upload rules of OpenAI's plugin portal: a
// manifest that does not name .mcp.json shows "No MCPs connected", and any
// top-level key of .mcp.json but mcpServers ($schema included) fails with
// "Extra inputs are not permitted".
func TestOpenAIPluginPackage(t *testing.T) {
	t.Parallel()

	var manifest struct {
		MCPServers string `json:"mcpServers"`
	}

	manifestJSON, err := os.ReadFile(pluginManifestPath)
	if err != nil {
		t.Fatalf("read %s: %v", pluginManifestPath, err)
	}

	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		t.Fatalf("decode %s: %v", pluginManifestPath, err)
	}

	if manifest.MCPServers != pluginMCPRef {
		t.Errorf("plugin.json mcpServers = %q, want %q", manifest.MCPServers, pluginMCPRef)
	}

	var servers map[string]json.RawMessage

	serversJSON, err := os.ReadFile(pluginMCPPath)
	if err != nil {
		t.Fatalf("read %s: %v", pluginMCPPath, err)
	}

	if err := json.Unmarshal(serversJSON, &servers); err != nil {
		t.Fatalf("decode %s: %v", pluginMCPPath, err)
	}

	if _, ok := servers[pluginMCPServersKey]; !ok {
		t.Errorf(".mcp.json has no %s", pluginMCPServersKey)
	}

	for key := range servers {
		if key != pluginMCPServersKey {
			t.Errorf(".mcp.json has top-level key %q, the portal accepts only %s", key, pluginMCPServersKey)
		}
	}
}

// TestOpenAIPluginDeclaresOAuthEndpoints pins a portal rule: an OAuth block
// without both authorizationUrl and tokenUrl is refused with "Declare both
// authorizationUrl and tokenUrl for OAuth".
func TestOpenAIPluginDeclaresOAuthEndpoints(t *testing.T) {
	t.Parallel()

	var cfg struct {
		MCPServers map[string]struct {
			Extensions struct {
				OpenAI struct {
					Auth struct {
						AuthorizationURL string `json:"authorizationUrl"`
						TokenURL         string `json:"tokenUrl"`
					} `json:"auth"`
				} `json:"com.openai"`
			} `json:"extensions"`
		} `json:"mcpServers"`
	}

	raw, err := os.ReadFile(pluginMCPPath)
	if err != nil {
		t.Fatalf("read %s: %v", pluginMCPPath, err)
	}

	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("decode %s: %v", pluginMCPPath, err)
	}

	if len(cfg.MCPServers) == 0 {
		t.Fatalf("%s declares no MCP server", pluginMCPPath)
	}

	for name, server := range cfg.MCPServers {
		auth := server.Extensions.OpenAI.Auth
		if auth.AuthorizationURL == "" || auth.TokenURL == "" {
			t.Errorf("server %q: authorizationUrl=%q tokenUrl=%q, both must be set", name, auth.AuthorizationURL, auth.TokenURL)
		}
	}
}

// TestOpenAIPluginIconMatchesSiteIcon keeps the listing icon a byte-for-byte
// copy of the website icon, so a logo change cannot ship a stale icon in the
// package.
func TestOpenAIPluginIconMatchesSiteIcon(t *testing.T) {
	t.Parallel()

	pluginIcon, err := os.ReadFile(pluginIconPath)
	if err != nil {
		t.Fatalf("read %s: %v", pluginIconPath, err)
	}

	siteIcon, err := os.ReadFile(siteIconPath)
	if err != nil {
		t.Fatalf("read %s: %v", siteIconPath, err)
	}

	if !bytes.Equal(pluginIcon, siteIcon) {
		t.Errorf("%s differs from %s: copy the site icon into the package and bump its version", pluginIconPath, siteIconPath)
	}
}
