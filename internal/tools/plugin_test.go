package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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
	pluginIconPath = "../../plugin/assets/icon.png"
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

const (
	// repoRoot is the repository root, relative to this package.
	repoRoot = "../.."
	// claudePluginDir is the Claude directory plugin folder, relative to this package.
	claudePluginDir = "../../plugin/claude"
	// claudeAuthMetadataPath is the RFC 8414 authorization server metadata
	// path the server serves, which the bundle's authServerMetadataUrl names.
	claudeAuthMetadataPath = "/.well-known/oauth-authorization-server"
	// claudeMinReadmeWords is the README length the directory's validation
	// requires (words inside code blocks excluded); shorter blocks submission.
	claudeMinReadmeWords = 40
	// claudeMaxNameLen is the directory's limit on a plugin name.
	claudeMaxNameLen = 64
)

// claudePluginNamePattern is the directory's plugin name rule: lowercase
// letters, digits and hyphens, starting and ending with a letter or digit.
var claudePluginNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// TestClaudePluginPackage pins the rules the Claude directory's validation
// applies to plugin/claude: manifest fields, a remote https MCP server that
// matches the OpenAI package, a README of enough words and a manifest license.
func TestClaudePluginPackage(t *testing.T) {
	t.Parallel()

	var manifest struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		Version     string `json:"version"`
		Description string `json:"description"`
		License     string `json:"license"`
		Author      struct {
			Name string `json:"name"`
		} `json:"author"`
	}

	readJSON(t, filepath.Join(claudePluginDir, ".claude-plugin/plugin.json"), &manifest)

	if len(manifest.Name) > claudeMaxNameLen || !claudePluginNamePattern.MatchString(manifest.Name) {
		t.Errorf("plugin name %q breaks the directory's name rule", manifest.Name)
	}

	if manifest.DisplayName == "" || manifest.Version == "" || manifest.Description == "" || manifest.Author.Name == "" || manifest.License == "" {
		t.Errorf("version, description, author.name and license are required, got %+v", manifest)
	}

	checkClaudeMCP(t)
	checkClaudeReadme(t)
}

// checkClaudeReadme checks the README length the directory requires: it
// becomes the listing description, and a shorter one blocks submission.
func checkClaudeReadme(t *testing.T) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(claudePluginDir, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}

	if words := len(strings.Fields(string(raw))); words < claudeMinReadmeWords {
		t.Errorf("README has %d words, the directory requires at least %d", words, claudeMinReadmeWords)
	}
}

// checkClaudeMCP checks the bundle's one remote server and that it matches
// the OpenAI package's.
func checkClaudeMCP(t *testing.T) {
	t.Helper()

	type server struct {
		Type  string `json:"type"`
		URL   string `json:"url"`
		OAuth struct {
			AuthServerMetadataURL string `json:"authServerMetadataUrl"`
			Scopes                string `json:"scopes"`
		} `json:"oauth"`
		Extensions struct {
			OpenAI struct {
				Auth struct {
					AuthorizationURL string   `json:"authorizationUrl"`
					BaseScopes       []string `json:"baseScopes"`
				} `json:"auth"`
			} `json:"com.openai"`
		} `json:"extensions"`
	}

	type mcpFile struct {
		MCPServers map[string]server `json:"mcpServers"`
	}

	var claudeMCP, openaiMCP mcpFile

	readJSON(t, filepath.Join(claudePluginDir, ".mcp.json"), &claudeMCP)
	readJSON(t, pluginMCPPath, &openaiMCP)

	if len(claudeMCP.MCPServers) != 1 {
		t.Fatalf("claude .mcp.json declares %d servers, want 1", len(claudeMCP.MCPServers))
	}

	for name, server := range claudeMCP.MCPServers {
		if server.Type != "http" || !strings.HasPrefix(server.URL, "https://") {
			t.Errorf("server %q: type=%q url=%q, want type http and an https URL", name, server.Type, server.URL)
		}

		other := openaiMCP.MCPServers[name]

		if server.URL != other.URL {
			t.Errorf("server %q url = %q, the OpenAI package uses %q: keep both in step", name, server.URL, other.URL)
		}

		// The OpenAI package names the authorization endpoint and the scope;
		// Claude takes the metadata URL and the scope, which must agree.
		openaiAuth := other.Extensions.OpenAI.Auth
		wantMetadata := strings.TrimSuffix(openaiAuth.AuthorizationURL, "/oauth/authorize") + claudeAuthMetadataPath

		if server.OAuth.AuthServerMetadataURL != wantMetadata {
			t.Errorf("server %q authServerMetadataUrl = %q, want %q (host of the OpenAI authorizationUrl)", name, server.OAuth.AuthServerMetadataURL, wantMetadata)
		}

		if want := strings.Join(openaiAuth.BaseScopes, " "); server.OAuth.Scopes != want {
			t.Errorf("server %q oauth.scopes = %q, the OpenAI baseScopes are %q", name, server.OAuth.Scopes, want)
		}
	}
}

// readJSON decodes the JSON file at path into v.
func readJSON(t *testing.T, path string, v any) {
	t.Helper()

	// fs.ReadFile on the repository root, not os.ReadFile on a variable path
	// (gosec G304): paths are repository-relative.
	raw, err := fs.ReadFile(os.DirFS(repoRoot), strings.TrimPrefix(filepath.ToSlash(path), repoRoot+"/"))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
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
