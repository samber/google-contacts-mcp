package tools

import (
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/contacts"
)

// Log level names as the JSON handler writes them.
const (
	levelNameInfo  = "INFO"
	levelNameWarn  = "WARN"
	levelNameError = "ERROR"
)

// opSearch is the People operation the status error names.
const opSearch = "search"

// Every failed call says why in its log line: before, only an internal error or
// an unreachable Google was classified, so a Google 5xx logged one info line.
func TestFailureLogs_EveryFailureHasAClass(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		err   error
		want  string
		class string
		level string
	}{
		{"google status", contacts.UpstreamStatusError{Op: opSearch, Status: 503}, contacts.UpstreamStatusError{Op: opSearch, Status: 503}.Error(), errorClassUpstreamStatus, levelNameWarn},
		{"not found", contacts.ErrNotFound, msgContactNotFound, errorClassNotFound, levelNameInfo},
		{"invalid argument", fmt.Errorf("people: %w", contacts.ErrInvalidArgument), msgInvalidArgument, errorClassInvalidArgument, levelNameInfo},
		{"upstream auth", contacts.ErrUpstreamAuth, msgUpstreamAuth, errorClassUpstreamAuth, levelNameInfo},
		{"conflict", contacts.ErrConflict, contacts.ErrConflict.Error(), errorClassConflict, levelNameInfo},
		{"internal", errors.New("boom"), msgInternal, errorClassInternal, levelNameError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, buf := logHarness(t, slog.LevelInfo)
			h.people.setErr("Search", tc.err)
			h.fail(toolSearchContacts, map[string]any{argQuery: "q"}, tc.want)

			rec := toolLine(t, buf, toolSearchContacts)
			if rec[keyErrorClass] != tc.class || rec["level"] != tc.level || rec[keyStatus] != statusError {
				t.Errorf("line = %v, want class %q at %s", rec, tc.class, tc.level)
			}
		})
	}
}

// A failed batch item is logged with its index and class, whatever the cause;
// only a missing contact is left out, as a normal outcome counted in metrics.
func TestFailureLogs_BatchItemsAreLogged(t *testing.T) {
	t.Parallel()

	h, buf := logHarness(t, slog.LevelInfo)
	names := storedNames(h, 2)
	h.people.setItemErr(names[0], contacts.UpstreamStatusError{Op: "batch get", Status: 500})
	h.people.setItemErr(names[1], contacts.ErrNotFound)

	var out BatchOutput

	h.ok(toolGetContact, map[string]any{argResourceNames: names}, &out)

	lines := buf.lines(t, msgItemFailureLog)
	if len(lines) != 1 {
		t.Fatalf("item failure lines = %v, want 1 (the not found item is not logged)", lines)
	}

	if lines[0]["item"] != float64(0) || lines[0][keyErrorClass] != errorClassUpstreamStatus || lines[0]["level"] != levelNameWarn {
		t.Errorf("item failure line = %v", lines[0])
	}
}
