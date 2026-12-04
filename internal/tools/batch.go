package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/samber/google-contacts-mcp/internal/contacts"
)

const (
	// maxBatchItems caps the items of one get_contacts, create_contacts or
	// delete_contacts call. It sits under every People API batch limit (200
	// contacts to read or create, 500 to delete) and keeps a call, which waits
	// for Google, well inside a client's request timeout.
	maxBatchItems = 100

	// Names of the array properties bounded to 1..maxBatchItems items.
	fieldResourceNames = "resource_names"
	fieldItems         = "items"

	// Statuses of one batch item, in the result of get_contacts, create_contacts
	// and delete_contacts.
	itemFound       = "found"
	itemCreated     = "created"
	itemDeleted     = "deleted"
	itemWouldDelete = "would_delete"
	itemNotFound    = "not_found"
	itemFailed      = "error"

	// msgDryRunNext ends the summary of a dry run, so the caller knows how to
	// delete for real.
	msgDryRunNext = "Send dry_run false to delete."
)

// itemStatusLabel is how the summary line names a status.
var itemStatusLabel = map[string]string{
	itemFound:       "found",
	itemCreated:     "created",
	itemDeleted:     "deleted",
	itemWouldDelete: "would delete",
	itemNotFound:    "not found",
	itemFailed:      "failed",
}

// itemStatusOrder is the order of the groups in the summary line: successes
// first, then the statuses that list their item numbers.
var itemStatusOrder = []string{itemFound, itemCreated, itemDeleted, itemWouldDelete, itemNotFound, itemFailed}

// GetContactsInput is the get_contacts input.
type GetContactsInput struct {
	ResourceNames []string `json:"resource_names" jsonschema:"contact ids to read, e.g. people/c123, 1 to 100 of them"`
}

// CreateContactsInput is the create_contacts input.
type CreateContactsInput struct {
	Items []CreateInput `json:"items" jsonschema:"the people to add, 1 to 100; send one item for a single person"`
}

// DeleteContactsInput is the delete_contacts input.
type DeleteContactsInput struct {
	ResourceNames []string `json:"resource_names" jsonschema:"contact ids to delete, e.g. people/c123, 1 to 100 of them"`
	DryRun        *bool    `json:"dry_run,omitempty" jsonschema:"default true: delete nothing and report which contacts would be deleted; send false to delete"`
}

// BatchItem is the result of one item of a batched call.
type BatchItem struct {
	Index        int            `json:"index" jsonschema:"position of the item in the request, from 0"`
	Status       string         `json:"status" jsonschema:"found, created, deleted, would_delete, not_found or error"`
	ResourceName string         `json:"resource_name,omitempty" jsonschema:"contact id: the one asked for, or the one created"`
	Contact      *ContactOutput `json:"contact,omitempty" jsonschema:"the contact, for found, created and would_delete"`
	Error        string         `json:"error,omitempty" jsonschema:"what went wrong, for not_found and error"`
}

// BatchOutput is the output of get_contacts, create_contacts and delete_contacts.
// Google documents no atomicity for these calls, so each item reports its own
// status.
type BatchOutput struct {
	Summary string      `json:"summary" jsonschema:"one line: how many items had each status, and which items failed"`
	DryRun  bool        `json:"dry_run,omitempty" jsonschema:"true when delete_contacts only reported what it would delete"`
	Results []BatchItem `json:"results" jsonschema:"one result per request item, in request order"`

	// count feeds result_count of the tool log line; it is set by the tool.
	count int
}

func (o BatchOutput) resultCount() int { return o.count }

// batchSchema infers the input schema of In and bounds its array property
// field to 1..maxBatchItems items, which struct tags cannot express.
func batchSchema[In any](field string) *jsonschema.Schema {
	var zero In

	s, err := jsonschema.For[In](nil)
	if err != nil {
		// Same outcome as mcp.AddTool on a bad schema: a registration bug.
		panic(fmt.Sprintf("tools: input schema of %T: %v", zero, err))
	}

	prop, ok := s.Properties[field]
	if !ok {
		panic(fmt.Sprintf("tools: input schema of %T has no property %q", zero, field))
	}

	minItems, maxItems := 1, maxBatchItems
	prop.MinItems, prop.MaxItems = &minItems, &maxItems

	return s
}

// checkBatchLen refuses an empty request or one over maxBatchItems.
func checkBatchLen(field string, n int) error {
	if n == 0 || n > maxBatchItems {
		return newToolError(fmt.Sprintf("%s must hold 1 to %d items; send several calls for more", field, maxBatchItems))
	}

	return nil
}

// checkResourceNames validates a batch of contact resource names: its size,
// the shape of each name, and that no contact appears twice, which would make
// the second occurrence of a delete fail. Messages name items by index, never
// by value.
func checkResourceNames(field string, names []string) error {
	if err := checkBatchLen(field, len(names)); err != nil {
		return err
	}

	seen := make(map[string]int, len(names))

	for i, rn := range names {
		if !contactResourceRe.MatchString(rn) {
			return newToolError(fmt.Sprintf("%s[%d] must look like %q", field, i, contactExample))
		}

		if first, dup := seen[rn]; dup {
			return newToolError(fmt.Sprintf("%s must not repeat a contact (items %d and %d)", field, first, i))
		}

		seen[rn] = i
	}

	return nil
}

// itemFailure turns the error of one item into its status and the message the
// assistant sees. A missing contact is itemNotFound; everything else is
// itemFailed, with the cause of an internal error logged here because the
// call itself succeeds and the middleware never sees it.
func itemFailure(ctx context.Context, log *slog.Logger, tool string, err error) (status, msg string) {
	if errors.Is(err, contacts.ErrNotFound) {
		return itemNotFound, msgContactNotFound
	}

	te, ok := errors.AsType[*toolError](mapError(err, msgContactNotFound))
	if !ok {
		return itemFailed, msgInternal
	}

	if te.cause != nil {
		log.ErrorContext(ctx, "tool item failed", slog.String("tool", tool), slog.Any("error", te.cause))
	}

	return itemFailed, te.msg
}

// summarize is the one-line summary of a batch: the count per status, and for
// not_found and error the numbers of the items concerned.
func summarize(items []BatchItem, suffix string) string {
	byStatus := make(map[string][]int, len(itemStatusOrder))
	for _, it := range items {
		byStatus[it.Status] = append(byStatus[it.Status], it.Index)
	}

	var groups []string

	for _, status := range itemStatusOrder {
		idx := byStatus[status]
		if len(idx) == 0 {
			continue
		}

		group := strconv.Itoa(len(idx)) + " " + itemStatusLabel[status]
		if status == itemNotFound || status == itemFailed {
			group += ": " + itemNumbers(idx)
		}

		groups = append(groups, group)
	}

	out := strings.Join(groups, ", ") + "."
	if suffix != "" {
		out += " " + suffix
	}

	return out
}

// itemNumbers lists item indexes as "item 3" or "items 7, 31".
func itemNumbers(idx []int) string {
	parts := make([]string, len(idx))
	for i, n := range idx {
		parts[i] = strconv.Itoa(n)
	}

	if len(idx) == 1 {
		return "item " + parts[0]
	}

	return "items " + strings.Join(parts, ", ")
}

// contactItem is the result of an item that names an existing contact.
func contactItem(index int, status string, c contacts.Contact) BatchItem {
	out := toOutput(c)

	return BatchItem{Index: index, Status: status, ResourceName: c.ResourceName, Contact: &out}
}

// failedItem is the result of an item that failed with err.
func (d Deps) failedItem(ctx context.Context, tool string, index int, resourceName string, err error) BatchItem {
	status, msg := itemFailure(ctx, d.logger(), tool, err)

	return BatchItem{Index: index, Status: status, ResourceName: resourceName, Error: msg}
}

// countStatus is how many items have the given status.
func countStatus(items []BatchItem, status string) int {
	n := 0

	for _, it := range items {
		if it.Status == status {
			n++
		}
	}

	return n
}

// getContacts reads the contacts with one batchGet call.
func getContacts(deps Deps) toolFunc[GetContactsInput, BatchOutput] {
	return func(ctx context.Context, p contacts.People, in GetContactsInput) (BatchOutput, error) {
		if err := checkResourceNames(fieldResourceNames, in.ResourceNames); err != nil {
			return BatchOutput{}, err
		}

		found, err := p.BatchGet(ctx, in.ResourceNames)
		if err != nil {
			return BatchOutput{}, err
		}

		results := make([]BatchItem, len(in.ResourceNames))

		for i, rn := range in.ResourceNames {
			if found[i].Err != nil {
				results[i] = deps.failedItem(ctx, "get_contacts", i, rn, found[i].Err)
				continue
			}

			results[i] = contactItem(i, itemFound, found[i].Contact)
		}

		out := BatchOutput{Results: results, Summary: summarize(results, ""), count: countStatus(results, itemFound)}

		return out, nil
	}
}

// createContacts creates the contacts with one batchCreateContacts call. An
// item whose groups cannot be resolved fails alone; the others are created.
func createContacts(deps Deps) toolFunc[CreateContactsInput, BatchOutput] {
	return func(ctx context.Context, p contacts.People, in CreateContactsInput) (BatchOutput, error) {
		if err := checkBatchLen(fieldItems, len(in.Items)); err != nil {
			return BatchOutput{}, err
		}

		results := make([]BatchItem, len(in.Items))
		cache := &groupCache{p: p}

		var (
			toCreate []contacts.Contact
			position []int // position[j] is the request index of toCreate[j]
		)

		for i, item := range in.Items {
			groups, err := resolveGroupsWith(ctx, cache, item.Groups)
			if err != nil {
				if !isGroupInputError(err) {
					return BatchOutput{}, err
				}

				results[i] = deps.failedItem(ctx, "create_contacts", i, "", err)

				continue
			}

			toCreate = append(toCreate, newContact(item, groups))
			position = append(position, i)
		}

		if len(toCreate) > 0 {
			created, err := p.BatchCreate(ctx, toCreate)
			if err != nil {
				return BatchOutput{}, err
			}

			for j, c := range created {
				results[position[j]] = contactItem(position[j], itemCreated, c)
			}
		}

		out := BatchOutput{Results: results, Summary: summarize(results, ""), count: countStatus(results, itemCreated)}

		return out, nil
	}
}

// deleteContacts deletes the contacts with one batchDeleteContacts call, or,
// by default, only reads them to report what a deletion would remove.
func deleteContacts(deps Deps) toolFunc[DeleteContactsInput, BatchOutput] {
	return func(ctx context.Context, p contacts.People, in DeleteContactsInput) (BatchOutput, error) {
		if err := checkResourceNames(fieldResourceNames, in.ResourceNames); err != nil {
			return BatchOutput{}, err
		}

		if in.DryRun == nil || *in.DryRun {
			return dryRunDelete(ctx, deps, p, in.ResourceNames)
		}

		errs, err := p.BatchDelete(ctx, in.ResourceNames)
		if err != nil {
			return BatchOutput{}, err
		}

		results := make([]BatchItem, len(in.ResourceNames))

		for i, rn := range in.ResourceNames {
			if errs[i] != nil {
				results[i] = deps.failedItem(ctx, "delete_contacts", i, rn, errs[i])
				continue
			}

			results[i] = BatchItem{Index: i, Status: itemDeleted, ResourceName: rn}
		}

		return BatchOutput{Results: results, Summary: summarize(results, "")}, nil
	}
}

// dryRunDelete reads the contacts a delete_contacts call would remove.
func dryRunDelete(ctx context.Context, deps Deps, p contacts.People, names []string) (BatchOutput, error) {
	found, err := p.BatchGet(ctx, names)
	if err != nil {
		return BatchOutput{}, err
	}

	results := make([]BatchItem, len(names))

	for i, rn := range names {
		if found[i].Err != nil {
			results[i] = deps.failedItem(ctx, "delete_contacts", i, rn, found[i].Err)
			continue
		}

		results[i] = contactItem(i, itemWouldDelete, found[i].Contact)
	}

	out := BatchOutput{Results: results, DryRun: true, Summary: "Dry run, nothing deleted. " + summarize(results, msgDryRunNext)}

	return out, nil
}

// isGroupInputError reports whether err is the caller's fault on a group:
// a malformed resource name or a name matching no group or several. Any other
// error is a failure to read the groups, which fails the whole call.
func isGroupInputError(err error) bool {
	var (
		te *toolError
		ge contacts.GroupError
	)

	return errors.As(err, &te) || errors.As(err, &ge)
}
