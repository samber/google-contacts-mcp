package tools

import (
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	// maxGroupsPerContact caps the groups of one contact. A real contact sits
	// in a handful of labels; Google itself allows far fewer than this.
	maxGroupsPerContact = 50
	// maxValuesPerField caps the e-mails, phones, websites or addresses of
	// one contact. Google stops a contact at 500 values in all; 100 per field
	// is far above any real address book entry.
	maxValuesPerField = 100
	// maxGroupMembersPerCall caps the contacts added to, and the contacts
	// removed from, a group in one modify_contact_group_members call. It is
	// the limit Google documents for ModifyContactGroupMembers.
	maxGroupMembersPerCall = 1000

	// Names of the array properties bounded by this file, as clients send them.
	fieldGroups    = "groups"
	fieldEmails    = "emails"
	fieldPhones    = "phones"
	fieldWebsites  = "websites"
	fieldAddresses = "addresses"
	fieldAdd       = "add"
	fieldRemove    = "remove"

	// schemaItemsStep in a schemaBound path descends into the items of an array.
	schemaItemsStep = "[]"
)

// arrayLen is the size of one array argument and the bound it must respect,
// with the valid example that its refusal shows.
type arrayLen struct {
	field   string
	n, max  int
	example string
}

// checkArrayLens refuses the first array longer than its bound. It runs
// before any loop over the arrays and before any Google call, and it never
// echoes a value: the message holds the field, the limit and a valid example.
func checkArrayLens(lens ...arrayLen) error {
	for _, l := range lens {
		if l.n > l.max {
			return newToolError(fmt.Sprintf("%s must hold at most %d items, got %d; send fewer, e.g. %s", l.field, l.max, l.n, l.example))
		}
	}

	return nil
}

// Examples of valid arrays, shown in refusals.
const (
	exampleGroups    = `"groups": ["Family", "contactGroups/abc"]`
	exampleEmails    = `"emails": [{"value": "ada@example.com", "type": "work"}]`
	examplePhones    = `"phones": [{"value": "+33612345678", "type": "mobile"}]`
	exampleWebsites  = `"websites": [{"value": "https://example.com", "type": "work"}]`
	exampleAddresses = `"addresses": [{"formatted": "1 Main St, Paris", "type": "home"}]`
	exampleAdd       = `"add": ["people/c123", "people/c456"]`
	exampleRemove    = `"remove": ["people/c123"]`
)

// contactArrayLens lists the bounded arrays of one contact, by the field name
// prefix (empty for a top-level contact, "items[3]." inside a batch item).
func contactArrayLens(prefix string, groups, emails, phones, websites, addresses int) []arrayLen {
	return []arrayLen{
		{prefix + fieldGroups, groups, maxGroupsPerContact, exampleGroups},
		{prefix + fieldEmails, emails, maxValuesPerField, exampleEmails},
		{prefix + fieldPhones, phones, maxValuesPerField, examplePhones},
		{prefix + fieldWebsites, websites, maxValuesPerField, exampleWebsites},
		{prefix + fieldAddresses, addresses, maxValuesPerField, exampleAddresses},
	}
}

// ptrLen is the length of an optional list: zero when it is absent.
func ptrLen[T any](p *[]T) int {
	if p == nil {
		return 0
	}

	return len(*p)
}

// schemaBound is the maxItems of the array property at path in a tool input
// schema. A path step is a property name, or schemaItemsStep to enter the
// items of the array reached so far.
type schemaBound struct {
	path []string
	max  int
}

// applySchemaBounds sets maxItems on the array properties named by bounds.
// Struct tags cannot express it. A bad path is a registration bug and panics,
// as mcp.AddTool does on a bad schema.
func applySchemaBounds(s *jsonschema.Schema, bounds ...schemaBound) *jsonschema.Schema {
	for _, b := range bounds {
		cur := s

		for _, step := range b.path {
			if step == schemaItemsStep {
				cur = cur.Items
			} else {
				cur = cur.Properties[step]
			}

			if cur == nil {
				panic(fmt.Sprintf("tools: input schema has no %v", b.path))
			}
		}

		maxItems := b.max
		cur.MaxItems = &maxItems
	}

	return s
}

// contactSchemaBounds are the bounds of the five arrays of a contact whose
// properties sit under prefix.
func contactSchemaBounds(prefix ...string) []schemaBound {
	groups := schemaBound{append(append([]string{}, prefix...), fieldGroups), maxGroupsPerContact}

	return append([]schemaBound{groups}, valueSchemaBounds(prefix...)...)
}

// valueSchemaBounds are the bounds of the four multi-valued fields of a
// contact whose properties sit under prefix.
func valueSchemaBounds(prefix ...string) []schemaBound {
	at := func(field string) []string { return append(append([]string{}, prefix...), field) }

	return []schemaBound{
		{at(fieldEmails), maxValuesPerField},
		{at(fieldPhones), maxValuesPerField},
		{at(fieldWebsites), maxValuesPerField},
		{at(fieldAddresses), maxValuesPerField},
	}
}

// inputSchema infers the input schema of In and applies bounds.
func inputSchema[In any](bounds ...schemaBound) *jsonschema.Schema {
	var zero In

	s, err := jsonschema.For[In](nil)
	if err != nil {
		panic(fmt.Sprintf("tools: input schema of %T: %v", zero, err))
	}

	return applySchemaBounds(s, bounds...)
}

// msgInputRejectedLog is the log line of a call that the input schema refused
// before any tool code ran.
const msgInputRejectedLog = "tool input rejected"
