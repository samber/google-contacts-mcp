package google

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/people/v1"

	"github.com/samber/google-contacts-mcp/internal/contacts"
)

const (
	// testNameC1 and testNameC2 are well-formed contact resource names.
	testNameC1 = "people/c1"
	testNameC2 = "people/c2"
	// testGivenGrace and testGivenCleo are the given names of created contacts.
	testGivenGrace = "Grace"
	testGivenCleo  = "Cleo"
)

// resourceNamesOf returns n distinct contact resource names.
func resourceNamesOf(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = "people/c" + strconv.Itoa(i+1)
	}

	return names
}

func TestBatchGet_OneCallAnswersEveryName(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	got, err := env.people(t).BatchGet(context.Background(), []string{testNameC1, missingResource, testNameC2})
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}

	if n := env.fake.count(routeBatchGet); n != 1 {
		t.Errorf("batchGet calls = %d, want 1", n)
	}

	query, _, _, _ := env.fake.last(routeBatchGet)

	v, err := url.ParseQuery(query)
	if err != nil {
		t.Fatalf("ParseQuery: %v", err)
	}

	if want := []string{testNameC1, missingResource, testNameC2}; strings.Join(v["resourceNames"], ",") != strings.Join(want, ",") {
		t.Errorf("resourceNames = %v, want %v", v["resourceNames"], want)
	}

	if v.Get("personFields") != personFields {
		t.Errorf("personFields = %q, want %q", v.Get("personFields"), personFields)
	}

	if len(got) != 3 {
		t.Fatalf("results = %d, want 3", len(got))
	}

	if got[0].Err != nil || got[0].Contact.ResourceName != testNameC1 || got[0].Contact.Etag != "e1" {
		t.Errorf("result 0 = %+v", got[0])
	}

	if !errors.Is(got[1].Err, contacts.ErrNotFound) {
		t.Errorf("result 1 err = %v, want ErrNotFound", got[1].Err)
	}

	if got[2].Err != nil || got[2].Contact.ResourceName != testNameC2 {
		t.Errorf("result 2 = %+v", got[2])
	}
}

func TestBatchGet_MatchesAnswersByRequestedName(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
		if rt != routeBatchGet {
			return false
		}

		// Answers come back in the reverse order of the request.
		env.fake.json(w, people.GetPeopleResponse{Responses: []*people.PersonResponse{
			{RequestedResourceName: testNameC2, Person: testPerson(testNameC2, "e1")},
			{RequestedResourceName: testNameC1, Person: testPerson(testNameC1, "e1")},
		}})

		return true
	}

	got, err := env.people(t).BatchGet(context.Background(), []string{testNameC1, testNameC2})
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}

	if got[0].Contact.ResourceName != testNameC1 || got[1].Contact.ResourceName != testNameC2 {
		t.Errorf("results = %q, %q; want people/c1, people/c2", got[0].Contact.ResourceName, got[1].Contact.ResourceName)
	}
}

func TestBatchGet_UnansweredNameIsIncomplete(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
		if rt != routeBatchGet {
			return false
		}

		env.fake.json(w, people.GetPeopleResponse{Responses: []*people.PersonResponse{
			{RequestedResourceName: testNameC1, Person: testPerson(testNameC1, "e1")},
		}})

		return true
	}

	got, err := env.people(t).BatchGet(context.Background(), []string{testNameC1, testNameC2})
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}

	if got[0].Err != nil || !errors.Is(got[1].Err, contacts.ErrIncompleteAnswer) {
		t.Errorf("errs = %v, %v; want nil, ErrIncompleteAnswer", got[0].Err, got[1].Err)
	}
}

func TestBatchGet_ItemStatuses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		resp *people.PersonResponse
		want error
	}{
		{"invalid argument", &people.PersonResponse{RequestedResourceName: testNameC1, Status: &people.Status{Code: rpcInvalidArgument}}, contacts.ErrInvalidArgument},
		{"permission denied", &people.PersonResponse{RequestedResourceName: testNameC1, HttpStatusCode: http.StatusForbidden, Status: &people.Status{Code: 7}}, contacts.UpstreamStatusError{Op: opBatchGet, Status: http.StatusForbidden}},
		{"http 404 without status", &people.PersonResponse{RequestedResourceName: testNameC1, HttpStatusCode: http.StatusNotFound}, contacts.ErrNotFound},
		{"no person and no status", &people.PersonResponse{RequestedResourceName: testNameC1}, contacts.ErrNotFound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newTestEnv(t)
			env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
				if rt != routeBatchGet {
					return false
				}

				env.fake.json(w, people.GetPeopleResponse{Responses: []*people.PersonResponse{tc.resp}})

				return true
			}

			got, err := env.people(t).BatchGet(context.Background(), []string{testNameC1})
			if err != nil {
				t.Fatalf("BatchGet: %v", err)
			}

			if !errors.Is(got[0].Err, tc.want) {
				t.Errorf("err = %v, want %v", got[0].Err, tc.want)
			}
		})
	}
}

func TestBatchGet_SizeBounds(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	p := env.people(t)

	for _, n := range []int{0, maxBatchGet + 1} {
		if _, err := p.BatchGet(context.Background(), resourceNamesOf(n)); !errors.Is(err, contacts.ErrInvalidArgument) {
			t.Errorf("BatchGet(%d names) err = %v, want ErrInvalidArgument", n, err)
		}
	}

	if hits := env.fake.count(routeBatchGet); hits != 0 {
		t.Errorf("batchGet calls = %d, want 0 for out-of-range sizes", hits)
	}

	got, err := p.BatchGet(context.Background(), resourceNamesOf(maxBatchGet))
	if err != nil || len(got) != maxBatchGet {
		t.Errorf("BatchGet(%d names) = %d results, err %v; want all answered", maxBatchGet, len(got), err)
	}
}

func TestBatchGet_RateLimitFailsTheCall(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
		if rt != routeBatchGet {
			return false
		}

		w.Header().Set("Retry-After", "7")
		googleError(w, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED")

		return true
	}

	_, err := env.people(t).BatchGet(context.Background(), []string{testNameC1})

	var rl contacts.RateLimitedError
	if !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
		t.Errorf("err = %v, want RateLimitedError after 7s", err)
	}
}

func TestBatchCreate_SendsEveryContactWithReadMask(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	in := []contacts.Contact{
		{GivenName: testGivenGrace, FamilyName: "Lovelace", Emails: []contacts.Typed{{Value: "ada@example.com"}}},
		{GivenName: testGivenCleo},
	}

	got, err := env.people(t).BatchCreate(context.Background(), in)
	if err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}

	if n := env.fake.count(routeBatchCreate); n != 1 {
		t.Errorf("batchCreate calls = %d, want 1", n)
	}

	_, body, _, _ := env.fake.last(routeBatchCreate)

	var req people.BatchCreateContactsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}

	if req.ReadMask != personFields || len(req.Contacts) != 2 {
		t.Fatalf("request = readMask %q, %d contacts", req.ReadMask, len(req.Contacts))
	}

	if n := req.Contacts[0].ContactPerson.Names[0]; n.GivenName != testGivenGrace || n.FamilyName != "Lovelace" {
		t.Errorf("contact 0 name = %+v", n)
	}

	if req.Contacts[1].ContactPerson.Names[0].GivenName != testGivenCleo {
		t.Errorf("contact 1 = %+v", req.Contacts[1].ContactPerson)
	}

	if len(got) != 2 || got[0].ResourceName != "people/new1" || got[1].ResourceName != "people/new2" || got[0].Etag != "e2" {
		t.Errorf("created = %+v", got)
	}
}

func TestBatchCreate_IncompleteAnswer(t *testing.T) {
	t.Parallel()

	cases := map[string]people.BatchCreateContactsResponse{
		"fewer people than sent": {CreatedPeople: []*people.PersonResponse{{Person: testPerson("people/new1", "e1")}}},
		"more people than sent":  {CreatedPeople: []*people.PersonResponse{{Person: testPerson("people/new1", "e1")}, {Person: testPerson("people/new2", "e1")}, {Person: testPerson("people/new3", "e1")}}},
		"nil person":             {CreatedPeople: []*people.PersonResponse{{Person: testPerson("people/new1", "e1")}, {}}},
		"empty answer":           {},
	}

	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newTestEnv(t)
			env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
				if rt != routeBatchCreate {
					return false
				}

				env.fake.json(w, resp)

				return true
			}

			_, err := env.people(t).BatchCreate(context.Background(), []contacts.Contact{{GivenName: "A"}, {GivenName: "B"}})
			if !errors.Is(err, contacts.ErrIncompleteAnswer) {
				t.Errorf("err = %v, want ErrIncompleteAnswer", err)
			}
		})
	}
}

func TestBatchCreate_RejectedBatchIsNeverRetried(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
		if rt != routeBatchCreate {
			return false
		}

		googleError(w, http.StatusBadRequest, "INVALID_ARGUMENT")

		return true
	}

	_, err := env.people(t).BatchCreate(context.Background(), []contacts.Contact{{GivenName: "A"}})
	if !errors.Is(err, contacts.ErrInvalidArgument) {
		t.Errorf("err = %v, want ErrInvalidArgument", err)
	}

	// A create must not fall back to single creates: the batch may have been
	// applied, and a second attempt would duplicate contacts.
	if n := env.fake.count(routeBatchCreate) + env.fake.count(routeCreate); n != 1 {
		t.Errorf("create calls = %d, want 1", n)
	}
}

func TestBatchCreate_SizeBounds(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	p := env.people(t)

	for _, n := range []int{0, maxBatchCreate + 1} {
		if _, err := p.BatchCreate(context.Background(), make([]contacts.Contact, n)); !errors.Is(err, contacts.ErrInvalidArgument) {
			t.Errorf("BatchCreate(%d contacts) err = %v, want ErrInvalidArgument", n, err)
		}
	}

	if hits := env.fake.count(routeBatchCreate); hits != 0 {
		t.Errorf("batchCreate calls = %d, want 0 for out-of-range sizes", hits)
	}

	got, err := p.BatchCreate(context.Background(), make([]contacts.Contact, maxBatchCreate))
	if err != nil || len(got) != maxBatchCreate {
		t.Errorf("BatchCreate(%d contacts) = %d created, err %v", maxBatchCreate, len(got), err)
	}
}

func TestBatchDelete_OneCall(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	errs, err := env.people(t).BatchDelete(context.Background(), []string{testNameC1, testNameC2})
	if err != nil {
		t.Fatalf("BatchDelete: %v", err)
	}

	if len(errs) != 2 || errs[0] != nil || errs[1] != nil {
		t.Errorf("errs = %v, want two nil", errs)
	}

	if n := env.fake.count(routeBatchDelete); n != 1 {
		t.Errorf("batchDelete calls = %d, want 1", n)
	}

	if n := env.fake.count(routeDelete); n != 0 {
		t.Errorf("single delete calls = %d, want 0", n)
	}

	_, body, _, _ := env.fake.last(routeBatchDelete)

	var req people.BatchDeleteContactsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}

	if strings.Join(req.ResourceNames, ",") != "people/c1,people/c2" {
		t.Errorf("resourceNames = %v", req.ResourceNames)
	}
}

func TestBatchDelete_RejectedBatchFallsBackPerContact(t *testing.T) {
	t.Parallel()

	for _, code := range []int{http.StatusNotFound, http.StatusBadRequest} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()

			env := newTestEnv(t)
			env.fake.override = func(w http.ResponseWriter, r *http.Request, rt string) bool {
				switch {
				case rt == routeBatchDelete:
					googleError(w, code, "NOT_FOUND")
				case rt == routeDelete && strings.Contains(r.URL.Path, missingResource):
					googleError(w, http.StatusNotFound, "NOT_FOUND")
				default:
					return false
				}

				return true
			}

			errs, err := env.people(t).BatchDelete(context.Background(), []string{testNameC1, missingResource, testNameC2})
			if err != nil {
				t.Fatalf("BatchDelete: %v", err)
			}

			if errs[0] != nil || errs[2] != nil || !errors.Is(errs[1], contacts.ErrNotFound) {
				t.Errorf("errs = %v, want nil, ErrNotFound, nil", errs)
			}

			if n := env.fake.count(routeDelete); n != 3 {
				t.Errorf("single delete calls = %d, want 3", n)
			}
		})
	}
}

func TestBatchDelete_OtherFailuresFailTheCall(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		code   int
		status string
	}{
		{"rate limited", http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"},
		{"server error", http.StatusInternalServerError, "INTERNAL"},
		{"permission denied", http.StatusForbidden, "PERMISSION_DENIED"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newTestEnv(t)
			env.fake.override = func(w http.ResponseWriter, _ *http.Request, rt string) bool {
				if rt != routeBatchDelete {
					return false
				}

				googleError(w, tc.code, tc.status)

				return true
			}

			errs, err := env.people(t).BatchDelete(context.Background(), []string{testNameC1})
			if err == nil || errs != nil {
				t.Errorf("errs = %v, err = %v; want a failed call", errs, err)
			}

			if n := env.fake.count(routeDelete); n != 0 {
				t.Errorf("single delete calls = %d, want 0: a deleted-or-not question is not settled by retrying", n)
			}
		})
	}
}

func TestBatchDelete_SizeBounds(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	p := env.people(t)

	for _, n := range []int{0, maxBatchDelete + 1} {
		if _, err := p.BatchDelete(context.Background(), resourceNamesOf(n)); !errors.Is(err, contacts.ErrInvalidArgument) {
			t.Errorf("BatchDelete(%d names) err = %v, want ErrInvalidArgument", n, err)
		}
	}

	if hits := env.fake.count(routeBatchDelete); hits != 0 {
		t.Errorf("batchDelete calls = %d, want 0 for out-of-range sizes", hits)
	}

	if errs, err := p.BatchDelete(context.Background(), resourceNamesOf(maxBatchDelete)); err != nil || len(errs) != maxBatchDelete {
		t.Errorf("BatchDelete(%d names) = %d results, err %v", maxBatchDelete, len(errs), err)
	}
}
