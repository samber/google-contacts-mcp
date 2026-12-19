package tools

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/google-contacts-mcp/internal/contacts"
)

const (
	// exploitGroups and exploitEmails are the sizes that burned 42 s and 17 s
	// of CPU before the arrays were bounded (audit finding GC-3).
	exploitGroups = 170000
	exploitEmails = 40000
	// exploitBudget is how long our own code may take to refuse those calls.
	exploitBudget = time.Second
	// exploitEndToEndBudget is the same for the whole call through the MCP
	// client and go-sdk, which decodes and validates the body (linear in its
	// size, a few seconds under -race on a loaded machine) before our code
	// runs. Unbounded, these calls ran 42 s and 17 s without -race.
	exploitEndToEndBudget = 10 * time.Second
	// dedupeLinearN is large enough that a quadratic de-duplication takes seconds.
	dedupeLinearN      = 50000
	dedupeLinearBudget = time.Second

	toolUpdateContact = "update_contact"
	toolUpsertContact = "upsert_contact_by_email"
	toolModifyMembers = "modify_contact_group_members"
	argPhones         = "phones"
	argWebsites       = "websites"
	argAddresses      = "addresses"
	argEmails         = "emails"
	argRemove         = "remove"
	testTargetGroup   = "contactGroups/target"
	testGroupFamily   = "Family"
	testGroupFamRN    = "contactGroups/fam"
)

// boundCase is one bounded array: how to build n values of it, and the bound.
type boundCase struct {
	field string
	max   int
	// value builds the i-th value of the array.
	value func(i int) any
}

var (
	groupCase  = boundCase{argGroups, maxGroupsPerContact, func(i int) any { return "contactGroups/g" + strconv.Itoa(i) }}
	valueCases = []boundCase{
		{argEmails, maxValuesPerField, func(i int) any { return map[string]any{argValue: fmt.Sprintf("u%d@example.com", i)} }},
		{argPhones, maxValuesPerField, func(i int) any { return map[string]any{argValue: fmt.Sprintf("+3361%07d", i)} }},
		{argWebsites, maxValuesPerField, func(i int) any { return map[string]any{argValue: fmt.Sprintf("https://example.com/%d", i)} }},
		{argAddresses, maxValuesPerField, func(i int) any { return map[string]any{"formatted": fmt.Sprintf("%d Main St", i)} }},
	}
)

// values builds n values of the case.
func (c boundCase) values(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = c.value(i)
	}

	return out
}

func (h *harness) googleCalls() int {
	h.people.mu.Lock()
	defer h.people.mu.Unlock()

	return len(h.people.calls)
}

func TestBounds_UpdateContactWithHugeGroupsIsRefusedFast(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	c := h.people.put(contacts.Contact{GivenName: testGivenGrace})
	before := h.googleCalls()

	groups := groupCase.values(exploitGroups)

	start := time.Now()
	refused := h.rejects(toolUpdateContact, map[string]any{argResourceName: c.ResourceName, argGroups: groups})
	elapsed := time.Since(start)

	if !refused || elapsed > exploitEndToEndBudget || h.googleCalls() != before {
		t.Errorf("refused = %v in %v, Google calls %d -> %d; want refused in under %v with no call",
			refused, elapsed, before, h.googleCalls(), exploitEndToEndBudget)
	}

	// Our own guard, with the schema layer out of the way, is fast.
	in := UpdateInput{ResourceName: c.ResourceName, Groups: &[]string{}}
	*in.Groups = make([]string, exploitGroups)

	for i := range *in.Groups {
		(*in.Groups)[i] = "contactGroups/g" + strconv.Itoa(i)
	}

	start = time.Now()
	_, err := updateContact(context.Background(), h.people, in)
	elapsed = time.Since(start)

	if err == nil || elapsed > exploitBudget || h.googleCalls() != before {
		t.Errorf("handler: err = %v in %v, Google calls %d -> %d; want a refusal in under %v with no call",
			err, elapsed, before, h.googleCalls(), exploitBudget)
	}
}

func TestBounds_UpsertWithHugeEmailsIsRefusedFast(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	emails := valueCases[0].values(exploitEmails)

	start := time.Now()
	refused := h.rejects(toolUpsertContact, map[string]any{argEmail: "ada@example.com", argEmails: emails})
	elapsed := time.Since(start)

	if !refused || elapsed > exploitEndToEndBudget || h.googleCalls() != 0 {
		t.Errorf("refused = %v in %v, Google calls = %d; want refused in under %v with no call",
			refused, elapsed, h.googleCalls(), exploitEndToEndBudget)
	}

	// Our own guard, with the schema layer out of the way, is fast.
	in := UpsertInput{Email: "ada@example.com", Emails: make([]TypedValue, exploitEmails)}
	for i := range in.Emails {
		in.Emails[i] = TypedValue{Value: fmt.Sprintf("u%d@example.com", i)}
	}

	start = time.Now()
	_, err := upsertContact(context.Background(), h.people, in)
	elapsed = time.Since(start)

	if err == nil || elapsed > exploitBudget || h.googleCalls() != 0 {
		t.Errorf("handler: err = %v in %v, Google calls = %d; want a refusal in under %v with no call",
			err, elapsed, h.googleCalls(), exploitBudget)
	}
}

// TestBounds_SchemaLayer checks, through the MCP client, that every bounded
// array of a contact accepts exactly its limit and refuses one more, in every
// tool that takes one.
func TestBounds_SchemaLayer(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	c := h.people.put(contacts.Contact{GivenName: testGivenGrace})

	calls := []struct {
		tool string
		args func(field string, vals []any) map[string]any
	}{
		{toolUpdateContact, func(f string, v []any) map[string]any {
			return map[string]any{argResourceName: c.ResourceName, f: v}
		}},
		{toolUpsertContact, func(f string, v []any) map[string]any {
			if f == argGroups {
				return nil // upsert takes one group, not an array
			}

			return map[string]any{argEmail: "new@example.com", f: v}
		}},
		{toolCreateContact, func(f string, v []any) map[string]any {
			return map[string]any{argItems: []any{map[string]any{argGivenName: "A", f: v}}}
		}},
	}

	for _, cl := range calls {
		for _, bc := range append([]boundCase{groupCase}, valueCases...) {
			over := cl.args(bc.field, bc.values(bc.max+1))
			if over == nil {
				continue
			}

			t.Run(cl.tool+"/"+bc.field, func(t *testing.T) {
				t.Parallel()
				h.requireBound(t, cl.tool, bc.field, bc.max, over, cl.args(bc.field, bc.values(bc.max)))
			})
		}
	}
}

// TestBounds_SchemaLayerGroupMembers is TestBounds_SchemaLayer for add and
// remove of modify_contact_group_members.
func TestBounds_SchemaLayerGroupMembers(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	names := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = "people/c" + strconv.Itoa(i+1)
		}

		return out
	}

	for _, field := range []string{argAdd, argRemove} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			h.requireBound(t, toolModifyMembers, field, maxGroupMembersPerCall,
				map[string]any{argGroup: testTargetGroup, field: names(maxGroupMembersPerCall + 1)},
				map[string]any{argGroup: testTargetGroup, field: names(maxGroupMembersPerCall)})
		})
	}
}

// requireBound requires the schema to refuse over with a maxItems error, and
// not to refuse atLimit for its size (the call may still fail for another
// reason, such as a group that does not exist).
func (h *harness) requireBound(t *testing.T, tool, field string, limit int, over, atLimit map[string]any) {
	t.Helper()

	if text := h.schemaRefusal(tool, over); !strings.Contains(text, "maxItems") {
		t.Errorf("%d %s: answer %q, want a maxItems refusal", limit+1, field, text)
	}

	if text := h.schemaRefusal(tool, atLimit); strings.Contains(text, "maxItems") || strings.Contains(text, "at most") {
		t.Errorf("%d %s refused: %q", limit, field, text)
	}
}

// TestBounds_SchemaAdvertisesBounds checks the maxItems clients read in tools/list.
func TestBounds_SchemaAdvertisesBounds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	res, err := h.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	maxOf := func(schema any, path ...string) any {
		cur := schema
		for _, p := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil
			}

			if p == schemaItemsStep {
				cur = m["items"]
			} else {
				props, _ := m["properties"].(map[string]any)
				cur = props[p]
			}
		}

		m, _ := cur.(map[string]any)

		return m["maxItems"]
	}

	want := map[string]map[string]int{
		toolUpdateContact: {argGroups: maxGroupsPerContact, argEmails: maxValuesPerField, argPhones: maxValuesPerField, argWebsites: maxValuesPerField, argAddresses: maxValuesPerField},
		toolUpsertContact: {argEmails: maxValuesPerField, argPhones: maxValuesPerField, argWebsites: maxValuesPerField, argAddresses: maxValuesPerField},
		toolModifyMembers: {argAdd: maxGroupMembersPerCall, argRemove: maxGroupMembersPerCall},
	}

	seen := map[string]bool{}

	for _, tool := range res.Tools {
		for field, n := range want[tool.Name] {
			seen[tool.Name+"."+field] = true

			if got := maxOf(tool.InputSchema, field); got != float64(n) {
				t.Errorf("%s.%s maxItems = %v, want %d", tool.Name, field, got, n)
			}
		}

		if tool.Name != toolCreateContact {
			continue
		}

		for _, f := range []string{argGroups, argEmails, argPhones, argWebsites, argAddresses} {
			seen[tool.Name+"."+f] = true

			n := maxValuesPerField
			if f == argGroups {
				n = maxGroupsPerContact
			}

			if got := maxOf(tool.InputSchema, argItems, schemaItemsStep, f); got != float64(n) {
				t.Errorf("create_contacts items[].%s maxItems = %v, want %d", f, got, n)
			}
		}
	}

	if len(seen) != 5+4+2+5 {
		t.Errorf("checked %d bounded fields, want 16: %v", len(seen), seen)
	}
}

// handlerBoundCase is one bounded array, reached by calling its handler.
type handlerBoundCase struct {
	name  string
	field string
	max   int
	run   func(h *harness, rn string, n int) error
}

// handlerBoundCases lists every bounded array with the call that fills it with
// n distinct values.
func handlerBoundCases() []handlerBoundCase {
	typed := func(n int) []TypedValue {
		out := make([]TypedValue, n)
		for i := range out {
			out[i] = TypedValue{Value: fmt.Sprintf("secret%d@example.com", i)}
		}

		return out
	}
	addrs := func(n int) []AddressValue {
		out := make([]AddressValue, n)
		for i := range out {
			out[i] = AddressValue{Formatted: fmt.Sprintf("secret street %d", i)}
		}

		return out
	}
	groups := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "contactGroups/secret" + strconv.Itoa(i)
		}

		return out
	}
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "people/c" + strconv.Itoa(i+1)
		}

		return out
	}

	type run = func(h *harness, rn string, n int) error

	upd := func(fill func(in *UpdateInput, n int)) run {
		return func(h *harness, rn string, n int) error {
			in := UpdateInput{ResourceName: rn}
			fill(&in, n)
			_, err := updateContact(context.Background(), h.people, in)

			return err
		}
	}
	ups := func(fill func(in *UpsertInput, n int)) run {
		return func(h *harness, _ string, n int) error {
			in := UpsertInput{Email: "new@example.com"}
			fill(&in, n)
			_, err := upsertContact(context.Background(), h.people, in)

			return err
		}
	}
	cre := func(fill func(in *CreateInput, n int)) run {
		return func(h *harness, _ string, n int) error {
			item := CreateInput{GivenName: "A"}
			fill(&item, n)
			_, err := createContacts(Deps{})(context.Background(), h.people, CreateContactsInput{Items: []CreateInput{{GivenName: "ok"}, item}})

			return err
		}
	}
	mod := func(fill func(in *ModifyMembersInput, n int)) run {
		return func(h *harness, _ string, n int) error {
			in := ModifyMembersInput{Group: testTargetGroup}
			fill(&in, n)
			_, err := modifyMembers(context.Background(), h.people, in)

			return err
		}
	}

	return []handlerBoundCase{
		{"update groups", argGroups, maxGroupsPerContact, upd(func(in *UpdateInput, n int) { g := groups(n); in.Groups = &g })},
		{"update emails", argEmails, maxValuesPerField, upd(func(in *UpdateInput, n int) { v := typed(n); in.Emails = &v })},
		{"update phones", argPhones, maxValuesPerField, upd(func(in *UpdateInput, n int) { v := typed(n); in.Phones = &v })},
		{"update websites", argWebsites, maxValuesPerField, upd(func(in *UpdateInput, n int) { v := typed(n); in.Websites = &v })},
		{"update addresses", argAddresses, maxValuesPerField, upd(func(in *UpdateInput, n int) { v := addrs(n); in.Addresses = &v })},
		{"upsert emails", argEmails, maxValuesPerField, ups(func(in *UpsertInput, n int) { in.Emails = typed(n) })},
		{"upsert phones", argPhones, maxValuesPerField, ups(func(in *UpsertInput, n int) { in.Phones = typed(n) })},
		{"upsert websites", argWebsites, maxValuesPerField, ups(func(in *UpsertInput, n int) { in.Websites = typed(n) })},
		{"upsert addresses", argAddresses, maxValuesPerField, ups(func(in *UpsertInput, n int) { in.Addresses = addrs(n) })},
		{"create groups", "items[1]." + argGroups, maxGroupsPerContact, cre(func(in *CreateInput, n int) { in.Groups = groups(n) })},
		{"create emails", "items[1]." + argEmails, maxValuesPerField, cre(func(in *CreateInput, n int) { in.Emails = typed(n) })},
		{"create phones", "items[1]." + argPhones, maxValuesPerField, cre(func(in *CreateInput, n int) { in.Phones = typed(n) })},
		{"create websites", "items[1]." + argWebsites, maxValuesPerField, cre(func(in *CreateInput, n int) { in.Websites = typed(n) })},
		{"create addresses", "items[1]." + argAddresses, maxValuesPerField, cre(func(in *CreateInput, n int) { in.Addresses = addrs(n) })},
		{"modify add", argAdd, maxGroupMembersPerCall, mod(func(in *ModifyMembersInput, n int) { in.Add = names(n) })},
		{"modify remove", argRemove, maxGroupMembersPerCall, mod(func(in *ModifyMembersInput, n int) { in.Remove = names(n) })},
	}
}

// TestBounds_HandlerLayer calls each handler directly, schema validation out of
// the way: limit + 1 is refused before any Google call, with a message naming
// the field and the limit but none of the values; the limit itself passes.
func TestBounds_HandlerLayer(t *testing.T) {
	t.Parallel()

	cases := handlerBoundCases()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			rn := h.people.put(contacts.Contact{GivenName: testGivenGrace}).ResourceName
			before := h.googleCalls()

			err := tc.run(h, rn, tc.max+1)
			if err == nil {
				t.Fatalf("%d values accepted, want refused", tc.max+1)
			}

			msg := err.Error()
			for _, want := range []string{tc.field, "at most " + strconv.Itoa(tc.max), ", e.g. "} {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q lacks %q", msg, want)
				}
			}

			if strings.Contains(msg, "secret") {
				t.Errorf("message echoes a value: %q", msg)
			}

			if n := h.googleCalls(); n != before {
				t.Errorf("Google calls %d -> %d, want none", before, n)
			}

			if err := tc.run(h, rn, tc.max); err != nil && strings.Contains(err.Error(), "at most") {
				t.Errorf("%d values refused: %v", tc.max, err)
			}
		})
	}
}

// TestBounds_OversizedItemRefusesTheWholeCreateCall documents the decision for
// batches: one item over a bound refuses the whole call, before any Google
// call, and names the item. Nothing is half created.
func TestBounds_OversizedItemRefusesTheWholeCreateCall(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	big := valueCases[0].values(maxValuesPerField + 1)

	_, err := createContacts(Deps{})(context.Background(), h.people, CreateContactsInput{Items: []CreateInput{
		{GivenName: "fine"},
		{GivenName: "big", Emails: make([]TypedValue, len(big))},
	}})
	if err == nil || !strings.Contains(err.Error(), "items[1].emails") {
		t.Fatalf("err = %v, want it to name items[1].emails", err)
	}

	if n := h.googleCalls(); n != 0 {
		t.Errorf("Google calls = %d, want 0", n)
	}

	if !h.rejects(toolCreateContact, map[string]any{argItems: []any{
		map[string]any{argGivenName: "fine"},
		map[string]any{argGivenName: "big", argEmails: big},
	}}) {
		t.Error("schema layer accepted an oversized item")
	}

	if n := h.googleCalls(); n != 0 {
		t.Errorf("Google calls after the client call = %d, want 0", n)
	}
}

// TestBounds_SchemaRefusalIsLogged: a call the schema refuses never reaches
// handle, so it has its own log line, with fixed labels and no value.
func TestBounds_SchemaRefusalIsLogged(t *testing.T) {
	t.Parallel()

	h, buf := logHarness(t, slog.LevelInfo)
	groups := make([]any, maxGroupsPerContact+1)

	for i := range groups {
		groups[i] = "contactGroups/leaky" + strconv.Itoa(i)
	}

	c := h.people.put(contacts.Contact{GivenName: testGivenGrace})
	if !h.rejects(toolUpdateContact, map[string]any{argResourceName: c.ResourceName, argGroups: groups}) {
		t.Fatal("oversized groups accepted")
	}

	lines := buf.lines(t, msgInputRejectedLog)
	if len(lines) != 1 {
		t.Fatalf("%q lines = %v, want 1\n%s", msgInputRejectedLog, lines, buf.String())
	}

	rec := lines[0]
	if rec[keyTool] != toolUpdateContact || rec[keyErrorClass] != errorClassInvalidArgument || rec["level"] != levelNameInfo {
		t.Errorf("line = %v", rec)
	}

	if strings.Contains(buf.String(), "leaky") {
		t.Error("log holds a value of the refused call")
	}
}

// TestResolveGroups_DuplicatesAndOrder pins the behaviour on duplicates: the
// first occurrence wins, whatever the way it is named, and order is kept.
func TestResolveGroups_DuplicatesAndOrder(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.people.groups = []contacts.Group{
		{ResourceName: testGroupFamRN, Name: testGroupFamily, Type: contacts.GroupTypeUser},
		{ResourceName: "contactGroups/biz", Name: "Business", Type: contacts.GroupTypeUser},
	}

	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"empty", nil, []string{}},
		{"by name and by resource name", []string{"family", testGroupFamRN, "Family"}, []string{testGroupFamRN}},
		{
			"order kept",
			[]string{"contactGroups/z", "Business", "contactGroups/a", "contactGroups/z", "business", testGroupFamily},
			[]string{"contactGroups/z", "contactGroups/biz", "contactGroups/a", testGroupFamRN},
		},
		{"resource names are case sensitive", []string{"contactGroups/abc", "contactGroups/ABC"}, []string{"contactGroups/abc", "contactGroups/ABC"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveGroups(context.Background(), h.people, tc.in)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("resolveGroups(%v) = %v, %v; want %v", tc.in, got, err, tc.want)
			}
		})
	}
}

// TestResolveGroups_LinearTime resolves many names, half of them duplicates,
// far past the call bound (the helper must stay safe on its own).
func TestResolveGroups_LinearTime(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	in := make([]string, 0, 2*dedupeLinearN)

	for i := range dedupeLinearN {
		n := "contactGroups/g" + strconv.Itoa(i)
		in = append(in, n, n)
	}

	start := time.Now()
	got, err := resolveGroups(context.Background(), h.people, in)
	elapsed := time.Since(start)

	if err != nil || len(got) != dedupeLinearN {
		t.Fatalf("got %d groups, err %v; want %d", len(got), err, dedupeLinearN)
	}

	if elapsed > dedupeLinearBudget {
		t.Errorf("resolving %d names took %v, want under %v", len(in), elapsed, dedupeLinearBudget)
	}
}

// toolCallParams builds the parameters of a tool call.
func toolCallParams(name string, args any) *mcp.CallToolParams {
	return &mcp.CallToolParams{Name: name, Arguments: args}
}

// schemaRefusal calls the tool and returns the text of its error answer, ""
// when the call was not refused.
func (h *harness) schemaRefusal(name string, args any) string {
	h.t.Helper()

	res, err := h.session.CallTool(context.Background(), toolCallParams(name, args))
	if err != nil {
		return err.Error()
	}

	if !res.IsError {
		return ""
	}

	return resultText(res)
}
