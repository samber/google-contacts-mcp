package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/google-contacts-mcp/internal/contacts"
)

const (
	// toolGetContact, toolCreateContact and toolDeleteContact are the batched tools.
	toolGetContact    = "get_contacts"
	toolCreateContact = "create_contacts"
	toolDeleteContact = "delete_contacts"
	// testMissingResourceName is well formed and stored nowhere.
	testMissingResourceName = "people/c999"
	// testGivenGrace and testGivenCleo are the given names of fixture contacts.
	testGivenGrace = "Grace"
	testGivenCleo  = "Cleo"
	// testItemsOverLimit is one more item than a batched call accepts.
	testItemsOverLimit = maxBatchItems + 1
)

// storedNames puts n contacts in the fake and returns their resource names.
func storedNames(h *harness, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = h.people.put(contacts.Contact{GivenName: "Contact" + strconv.Itoa(i)}).ResourceName
	}

	return names
}

// itemsOf returns n create_contacts items.
func itemsOf(n int) []map[string]any {
	items := make([]map[string]any, n)
	for i := range items {
		items[i] = map[string]any{argGivenName: "New" + strconv.Itoa(i)}
	}

	return items
}

// rejects reports whether the server refuses the call, as a protocol error
// (input schema validation) or as a tool error.
func (h *harness) rejects(name string, args any) bool {
	h.t.Helper()

	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})

	return err != nil || res.IsError
}

func TestGetContact_OneResultPerNameInOrder(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	a := h.people.put(contacts.Contact{GivenName: testGivenGrace})
	b := h.people.put(contacts.Contact{GivenName: testGivenCleo})

	var out BatchOutput

	h.ok(toolGetContact, map[string]any{argResourceNames: []string{b.ResourceName, testMissingResourceName, a.ResourceName}}, &out)

	if n := h.people.callsOf("BatchGet"); n != 1 {
		t.Errorf("BatchGet calls = %d, want 1", n)
	}

	if n := h.people.callsOf("Get"); n != 0 {
		t.Errorf("Get calls = %d, want 0", n)
	}

	if len(out.Results) != 3 {
		t.Fatalf("results = %+v, want 3", out.Results)
	}

	checkGetResults(t, out.Results)

	if want := "2 found, 1 not found: item 1."; out.Summary != want {
		t.Errorf("summary = %q, want %q", out.Summary, want)
	}
}

// checkGetResults checks the three results of the get_contacts order test.
func checkGetResults(t *testing.T, results []BatchItem) {
	t.Helper()

	want := []struct {
		status, name string
	}{{itemFound, testGivenCleo}, {itemNotFound, ""}, {itemFound, testGivenGrace}}
	for i, w := range want {
		r := results[i]
		if r.Index != i || r.Status != w.status {
			t.Errorf("result %d = %+v, want index %d status %s", i, r, i, w.status)
		}

		if w.name != "" && (r.Contact == nil || r.Contact.GivenName != w.name) {
			t.Errorf("result %d contact = %+v, want %s", i, r.Contact, w.name)
		}
	}

	if r := results[1]; r.ResourceName != testMissingResourceName || r.Error != msgContactNotFound || r.Contact != nil {
		t.Errorf("missing result = %+v", r)
	}
}

func TestGetContact_ItemErrorsLeaveTheOthers(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	names := storedNames(h, 2)
	h.people.setItemErr(names[0], contacts.UpstreamStatusError{Op: "batch get", Status: 403})

	var out BatchOutput

	h.ok(toolGetContact, map[string]any{argResourceNames: names}, &out)

	if r := out.Results[0]; r.Status != itemFailed || r.Error != "people batch get: google returned HTTP 403" {
		t.Errorf("failed item = %+v", r)
	}

	if r := out.Results[1]; r.Status != itemFound {
		t.Errorf("other item = %+v, want found", r)
	}

	if want := "1 found, 1 failed: item 0."; out.Summary != want {
		t.Errorf("summary = %q, want %q", out.Summary, want)
	}
}

func TestBatchItemInternalErrorIsHiddenAndLogged(t *testing.T) {
	t.Parallel()

	h, buf := logHarness(t, slog.LevelInfo)
	names := storedNames(h, 1)
	h.people.setItemErr(names[0], errors.New("secret internal detail"))

	var out BatchOutput

	h.ok(toolGetContact, map[string]any{argResourceNames: names}, &out)

	if r := out.Results[0]; r.Status != itemFailed || r.Error != msgInternal {
		t.Errorf("item = %+v, want error %q", r, msgInternal)
	}

	lines := buf.lines(t, "tool item failed")
	if len(lines) != 1 || lines[0]["tool"] != toolGetContact || !strings.Contains(fmt.Sprint(lines[0]["error"]), "secret internal detail") {
		t.Errorf("item failure log = %v, want one line with the cause", lines)
	}
}

func TestGetContact_WholeCallFailure(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.people.setErr("BatchGet", contacts.UnreachableError{Op: "batch get", Err: errors.New("dial")})
	h.fail(toolGetContact, map[string]any{argResourceNames: []string{testResourceName}}, msgUnreachable)
}

func TestBatchTools_ValidateBeforeGoogle(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	for _, tool := range []string{toolGetContact, toolDeleteContact} {
		h.fail(tool, map[string]any{argResourceNames: []string{testResourceName, "people/c2", testResourceName}},
			"resource_names must not repeat a contact (items 0 and 2)")
		h.fail(tool, map[string]any{argResourceNames: []string{testResourceName, "people/x"}},
			`resource_names[1] must look like "people/c123"`)
	}

	for _, m := range []string{"BatchGet", "BatchDelete", "BatchCreate"} {
		if n := h.people.callsOf(m); n != 0 {
			t.Errorf("%s called %d times for an invalid request", m, n)
		}
	}
}

func TestBatchTools_SizeBounds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	over := make([]string, testItemsOverLimit)
	for i := range over {
		over[i] = "people/c" + strconv.Itoa(i+1)
	}

	calls := []struct {
		tool, field string
		args        func(n int) any
	}{
		{toolGetContact, argResourceNames, func(n int) any { return map[string]any{argResourceNames: over[:n]} }},
		{toolDeleteContact, argResourceNames, func(n int) any { return map[string]any{argResourceNames: over[:n]} }},
		{toolCreateContact, argItems, func(n int) any { return map[string]any{argItems: itemsOf(n)} }},
	}

	for _, c := range calls {
		t.Run(c.tool, func(t *testing.T) {
			t.Parallel()

			for _, n := range []int{0, testItemsOverLimit} {
				if !h.rejects(c.tool, c.args(n)) {
					t.Errorf("%s accepted %d items", c.tool, n)
				}
			}

			if h.rejects(c.tool, c.args(maxBatchItems)) {
				t.Errorf("%s refused %d items", c.tool, maxBatchItems)
			}
		})
	}
}

// TestBatchTools_SchemaBoundsItems checks the bounds clients see, which the
// model reads to size its batches.
func TestBatchTools_SchemaBoundsItems(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	res, err := h.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	fields := map[string]string{toolGetContact: argResourceNames, toolDeleteContact: argResourceNames, toolCreateContact: argItems}

	for _, tool := range res.Tools {
		field, ok := fields[tool.Name]
		if !ok {
			continue
		}

		delete(fields, tool.Name)

		schema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("%s: input schema is %T", tool.Name, tool.InputSchema)
		}

		prop, ok := schema["properties"].(map[string]any)[field].(map[string]any)
		if !ok {
			t.Fatalf("%s: no property %s in %v", tool.Name, field, schema)
		}

		if prop["minItems"] != float64(1) || prop["maxItems"] != float64(maxBatchItems) {
			t.Errorf("%s.%s bounds = %v..%v, want 1..%d", tool.Name, field, prop["minItems"], prop["maxItems"], maxBatchItems)
		}

		if req, _ := schema["required"].([]any); !slices.Contains(req, any(field)) {
			t.Errorf("%s: %s is not required: %v", tool.Name, field, schema["required"])
		}
	}

	if len(fields) != 0 {
		t.Errorf("tools missing from the list: %v", fields)
	}
}

func TestCreateContact_OneCallInOrder(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var out BatchOutput

	h.ok(toolCreateContact, map[string]any{argItems: itemsOf(3)}, &out)

	if n := h.people.callsOf("BatchCreate"); n != 1 {
		t.Errorf("BatchCreate calls = %d, want 1", n)
	}

	if n := h.people.callsOf("Create"); n != 0 {
		t.Errorf("Create calls = %d, want 0", n)
	}

	if len(out.Results) != 3 {
		t.Fatalf("results = %+v", out.Results)
	}

	for i, r := range out.Results {
		if r.Index != i || r.Status != itemCreated || r.Contact == nil || r.ResourceName != r.Contact.ResourceName {
			t.Errorf("result %d = %+v", i, r)
			continue
		}

		if got := h.people.stored(r.ResourceName).GivenName; got != "New"+strconv.Itoa(i) {
			t.Errorf("result %d points at %q, want New%d", i, got, i)
		}
	}

	if out.Summary != "3 created." {
		t.Errorf("summary = %q", out.Summary)
	}
}

func TestCreateContact_GroupFailureIsPerItem(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.people.setGroups([]contacts.Group{{ResourceName: testGroupResourceName, Name: testGroupName, Type: contacts.GroupTypeUser}})

	var out BatchOutput

	h.ok(toolCreateContact, map[string]any{argItems: []map[string]any{
		{argGivenName: "A", argGroups: []string{testGroupNameLower}},
		{argGivenName: "B", argGroups: []string{"friends"}},
		{argGivenName: "C", argGroups: []string{testGroupName}},
		{argGivenName: "D", argGroups: []string{testBadGroupResourceName}},
	}}, &out)

	statuses := make([]string, len(out.Results))
	for i, r := range out.Results {
		statuses[i] = r.Status
	}

	if want := []string{itemCreated, itemFailed, itemCreated, itemFailed}; !slices.Equal(statuses, want) {
		t.Fatalf("statuses = %v, want %v", statuses, want)
	}

	if got := out.Results[1].Error; got != `group "friends" not found` {
		t.Errorf("item 1 error = %q", got)
	}

	if got := out.Results[3].Error; got != `group resource name must look like "contactGroups/abc"` {
		t.Errorf("item 3 error = %q", got)
	}

	batches := h.people.createdBatches()
	if len(batches) != 1 || len(batches[0]) != 2 || batches[0][0].GivenName != "A" || batches[0][1].GivenName != "C" {
		t.Errorf("created batches = %+v, want one holding A and C", batches)
	}

	if n := h.people.callsOf("ListGroups"); n != 1 {
		t.Errorf("ListGroups calls = %d, want 1 for the whole batch", n)
	}

	if want := "2 created, 2 failed: items 1, 3."; out.Summary != want {
		t.Errorf("summary = %q, want %q", out.Summary, want)
	}
}

func TestCreateContact_AllItemsFailedCreatesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var out BatchOutput

	h.ok(toolCreateContact, map[string]any{argItems: []map[string]any{{argGivenName: "A", argGroups: []string{"nope"}}}}, &out)

	if out.Results[0].Status != itemFailed || h.people.callsOf("BatchCreate") != 0 {
		t.Errorf("out = %+v, BatchCreate calls = %d; want a failed item and no call", out, h.people.callsOf("BatchCreate"))
	}
}

func TestCreateContact_ListGroupsFailureFailsTheCall(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.people.setErr("ListGroups", contacts.UnreachableError{Op: "list groups", Err: errors.New("dial")})
	h.fail(toolCreateContact, map[string]any{argItems: []map[string]any{{argGivenName: "A", argGroups: []string{"Family"}}}}, msgUnreachable)
}

func TestCreateContact_WholeCallFailureIsNotRetried(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.people.setErr("BatchCreate", contacts.UnreachableError{Op: "batch create", Err: errors.New("dial")})
	h.fail(toolCreateContact, map[string]any{argItems: itemsOf(2)}, msgUnreachable)

	if n := h.people.callsOf("BatchCreate") + h.people.callsOf("Create"); n != 1 {
		t.Errorf("create calls = %d, want 1: the batch may have been applied", n)
	}
}

func TestCreateContact_IncompleteAnswerAsksToSearch(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.people.setErr("BatchCreate", fmt.Errorf("people batch create: %w", contacts.ErrIncompleteAnswer))
	h.fail(toolCreateContact, map[string]any{argItems: itemsOf(1)}, contacts.ErrIncompleteAnswer.Error())
}

func TestDeleteContact_DryRunIsTheDefault(t *testing.T) {
	t.Parallel()

	for name, args := range map[string]func(names []string) map[string]any{
		"omitted":  func(names []string) map[string]any { return map[string]any{argResourceNames: names} },
		"explicit": func(names []string) map[string]any { return map[string]any{argResourceNames: names, argDryRun: true} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			names := storedNames(h, 2)

			var out BatchOutput

			h.ok(toolDeleteContact, args(append(names, testMissingResourceName)), &out)

			if n := h.people.callsOf("BatchDelete"); n != 0 {
				t.Errorf("BatchDelete calls = %d, want 0 on a dry run", n)
			}

			for _, rn := range names {
				if _, ok := h.people.lookup(rn); !ok {
					t.Errorf("%s was deleted by a dry run", rn)
				}
			}

			if !out.DryRun {
				t.Error("dry_run = false in the output")
			}

			statuses := []string{out.Results[0].Status, out.Results[1].Status, out.Results[2].Status}
			if want := []string{itemWouldDelete, itemWouldDelete, itemNotFound}; !slices.Equal(statuses, want) {
				t.Errorf("statuses = %v, want %v", statuses, want)
			}

			if c := out.Results[0].Contact; c == nil || c.GivenName != "Contact0" {
				t.Errorf("would_delete result shows %+v, want the contact so the user can confirm", c)
			}

			wantSummary := "Dry run, nothing deleted. 2 would delete, 1 not found: item 2. " + msgDryRunNext
			if out.Summary != wantSummary {
				t.Errorf("summary = %q, want %q", out.Summary, wantSummary)
			}
		})
	}
}

func TestDeleteContact_DeletesWhenDryRunIsFalse(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	names := storedNames(h, 2)

	var out BatchOutput

	h.ok(toolDeleteContact, map[string]any{argResourceNames: []string{names[0], testMissingResourceName, names[1]}, argDryRun: false}, &out)

	if n := h.people.callsOf("BatchDelete"); n != 1 {
		t.Errorf("BatchDelete calls = %d, want 1", n)
	}

	if n := h.people.callsOf("BatchGet") + h.people.callsOf("Delete"); n != 0 {
		t.Errorf("BatchGet and Delete calls = %d, want 0", n)
	}

	statuses := []string{out.Results[0].Status, out.Results[1].Status, out.Results[2].Status}
	if want := []string{itemDeleted, itemNotFound, itemDeleted}; !slices.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}

	for _, rn := range names {
		if _, ok := h.people.lookup(rn); ok {
			t.Errorf("%s still stored", rn)
		}
	}

	if out.DryRun || out.Summary != "2 deleted, 1 not found: item 1." {
		t.Errorf("dry_run = %v, summary = %q", out.DryRun, out.Summary)
	}
}

func TestDeleteContact_ItemErrorsAndWholeCallFailure(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	names := storedNames(h, 2)
	h.people.setItemErr(names[0], contacts.RateLimitedError{RetryAfter: 3 * time.Second})

	var out BatchOutput

	h.ok(toolDeleteContact, map[string]any{argResourceNames: names, argDryRun: false}, &out)

	if r := out.Results[0]; r.Status != itemFailed || r.Error != "rate limited, retry after 3s" {
		t.Errorf("failed item = %+v", r)
	}

	if r := out.Results[1]; r.Status != itemDeleted {
		t.Errorf("other item = %+v, want deleted", r)
	}

	h.people.setErr("BatchDelete", contacts.ErrUpstreamAuth)
	h.fail(toolDeleteContact, map[string]any{argResourceNames: names, argDryRun: false}, msgUpstreamAuth)
}

func TestBatchTools_ResultCountsFeedTheLog(t *testing.T) {
	t.Parallel()

	h, buf := logHarness(t, slog.LevelInfo)
	names := storedNames(h, 3)

	h.ok(toolGetContact, map[string]any{argResourceNames: append(slices.Clone(names), testMissingResourceName)}, nil)
	h.ok(toolCreateContact, map[string]any{argItems: itemsOf(2)}, nil)

	for tool, want := range map[string]float64{toolGetContact: 3, toolCreateContact: 2} {
		if got := toolLine(t, buf, tool)["result_count"]; got != want {
			t.Errorf("%s result_count = %v, want %v", tool, got, want)
		}
	}
}

// TestBatchTools_RefuseEmptyAndOversizedRequests calls the tool bodies
// directly: the input schema stops these requests first on the wire, and the
// bodies must hold on their own for any caller that skips it.
func TestBatchTools_RefuseEmptyAndOversizedRequests(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p := newFakePeople()
	names := make([]string, testItemsOverLimit)

	for i := range names {
		names[i] = "people/c" + strconv.Itoa(i+1)
	}

	bodies := map[string]func(n int) error{
		toolGetContact: func(n int) error {
			_, err := getContacts(Deps{})(ctx, p, GetContactsInput{ResourceNames: names[:n]})
			return err
		},
		toolDeleteContact: func(n int) error {
			_, err := deleteContacts(Deps{})(ctx, p, DeleteContactsInput{ResourceNames: names[:n]})
			return err
		},
		toolCreateContact: func(n int) error {
			_, err := createContacts(Deps{})(ctx, p, CreateContactsInput{Items: make([]CreateInput, n)})
			return err
		},
	}

	want := fmt.Sprintf("must hold 1 to %d items; send several calls for more", maxBatchItems)

	for tool, call := range bodies {
		for _, n := range []int{0, testItemsOverLimit} {
			if err := call(n); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s with %d items: err = %v, want %q", tool, n, err, want)
			}
		}
	}

	if n := p.callsOf("BatchGet") + p.callsOf("BatchDelete") + p.callsOf("BatchCreate"); n != 0 {
		t.Errorf("Google calls = %d, want 0", n)
	}
}
