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

const (
	// repoRoot is the repository root, relative to this package.
	repoRoot = "../.."
	// claudePluginDir is the Claude directory plugin folder, relative to this package.
	claudePluginDir = "../../plugin/claude"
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
// matches the OpenAI package, a README of enough words, a license and an icon
// that copies the website icon.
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
	checkClaudeAssets(t)
}

// checkClaudeMCP checks the bundle's one remote server and that it matches
// the OpenAI package's.
func checkClaudeMCP(t *testing.T) {
	t.Helper()

	type mcpFile struct {
		MCPServers map[string]struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"mcpServers"`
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

		if want := openaiMCP.MCPServers[name].URL; server.URL != want {
			t.Errorf("server %q url = %q, the OpenAI package uses %q: keep both in step", name, server.URL, want)
		}
	}
}

// checkClaudeAssets checks the README, license and icon files.
func checkClaudeAssets(t *testing.T) {
	t.Helper()

	checkClaudeReadme(t)

	if _, err := os.Stat(filepath.Join(claudePluginDir, "LICENSE")); err != nil {
		t.Errorf("LICENSE: %v", err)
	}

	icon, err := os.ReadFile(filepath.Join(claudePluginDir, "assets/icon.png"))
	if err != nil {
		t.Fatalf("read icon: %v", err)
	}

	siteIcon, err := os.ReadFile(siteIconPath)
	if err != nil {
		t.Fatalf("read %s: %v", siteIconPath, err)
	}

	if !bytes.Equal(icon, siteIcon) {
		t.Errorf("plugin/claude/assets/icon.png differs from %s", siteIconPath)
	}
}

// checkClaudeReadme checks the README length rule and that every tool the
// README names exists on the server, so renaming a tool breaks the build.
func checkClaudeReadme(t *testing.T) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(claudePluginDir, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}

	readme := string(raw)

	// The directory ignores words inside code blocks; tool names sit in
	// inline code spans, which still count, so only fenced blocks are removed.
	prose := regexp.MustCompile("(?s)```.*?```").ReplaceAllString(readme, "")
	if words := len(strings.Fields(prose)); words < claudeMinReadmeWords {
		t.Errorf("README has %d words outside code blocks, want at least %d", words, claudeMinReadmeWords)
	}

	res, err := newHarness(t).session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	for _, tool := range res.Tools {
		if !strings.Contains(readme, "`"+tool.Name+"`") {
			t.Errorf("README does not list tool %q", tool.Name)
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
