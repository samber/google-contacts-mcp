package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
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

const (
	// pluginPositiveCases and pluginNegativeCases are the counts OpenAI's
	// initial MCP review requires; the portal refuses a submission with others.
	pluginPositiveCases = 5
	pluginNegativeCases = 3
)

// pluginTestCase is one review test case of the plugin manifest.
type pluginTestCase struct {
	Description      string `json:"description"`
	Prompt           string `json:"prompt"`
	ToolsTriggered   string `json:"tools_triggered"`
	ExpectedBehavior string `json:"expected_behavior"`
}

// TestOpenAIPluginReviewTestCases pins the review test cases OpenAI requires
// in the manifest: exact counts, a prompt and description on every case, and
// expected tools and behavior on positive ones. Every expected tool must exist
// on the server, so renaming a tool breaks the build, not the review.
func TestOpenAIPluginReviewTestCases(t *testing.T) {
	t.Parallel()

	var manifest struct {
		Extensions struct {
			OpenAI struct {
				Review struct {
					TestCases struct {
						Positive []pluginTestCase `json:"positive"`
						Negative []pluginTestCase `json:"negative"`
					} `json:"test_cases"`
				} `json:"review"`
			} `json:"com.openai"`
		} `json:"extensions"`
	}

	raw, err := os.ReadFile(pluginManifestPath)
	if err != nil {
		t.Fatalf("read %s: %v", pluginManifestPath, err)
	}

	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("decode %s: %v", pluginManifestPath, err)
	}

	cases := manifest.Extensions.OpenAI.Review.TestCases

	if len(cases.Positive) != pluginPositiveCases {
		t.Errorf("positive test cases = %d, want %d", len(cases.Positive), pluginPositiveCases)
	}

	if len(cases.Negative) != pluginNegativeCases {
		t.Errorf("negative test cases = %d, want %d", len(cases.Negative), pluginNegativeCases)
	}

	for i, c := range append(append([]pluginTestCase{}, cases.Positive...), cases.Negative...) {
		if c.Description == "" || c.Prompt == "" {
			t.Errorf("case %d: description and prompt are required", i)
		}
	}

	checkPositiveCases(t, cases.Positive)
}

// checkPositiveCases checks the fields only positive cases carry, and that
// each expected tool exists on the server.
func checkPositiveCases(t *testing.T, positive []pluginTestCase) {
	t.Helper()

	res, err := newHarness(t).session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	known := map[string]bool{}
	for _, tool := range res.Tools {
		known[tool.Name] = true
	}

	for i, c := range positive {
		if c.ExpectedBehavior == "" || c.ToolsTriggered == "" {
			t.Errorf("positive case %d: tools_triggered and expected_behavior are required", i)
		}

		for name := range strings.SplitSeq(c.ToolsTriggered, ",") {
			if name = strings.TrimSpace(name); !known[name] {
				t.Errorf("positive case %d: tool %q does not exist on the server", i, name)
			}
		}
	}
}
