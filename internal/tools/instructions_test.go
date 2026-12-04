package tools

import (
	"context"
	"regexp"
	"slices"
	"testing"
)

// toolNameInText matches the snake_case words of the server instructions
// that look like tool names: a known verb prefix, then at least one part.
var toolNameInText = regexp.MustCompile(`\b(?:create|delete|get|list|modify|rename|search|update|upsert)(?:_[a-z]+)+\b`)

// TestInstructionsNameOnlyRegisteredTools keeps the routing rules of the
// server instructions in step with the registry: a renamed or removed tool
// must fail here, not mislead an assistant.
func TestInstructionsNameOnlyRegisteredTools(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var names []string

	for tool, err := range h.session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}

		names = append(names, tool.Name)
	}

	found := toolNameInText.FindAllString(serverInstructions, -1)
	if len(found) == 0 {
		t.Fatal("instructions name no tool, want the routing rules to name at least one")
	}

	for _, name := range found {
		if !slices.Contains(names, name) {
			t.Errorf("instructions name %q, which is not a registered tool", name)
		}
	}
}
