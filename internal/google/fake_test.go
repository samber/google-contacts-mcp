package google

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/people/v1"

	"github.com/samber/google-contacts-mcp/internal/crypto"
	"github.com/samber/google-contacts-mcp/internal/store"
)

// Shared test fixtures; each names a value reused across several test files.
const (
	// testAccessTokenNew is the access token the fake token endpoint issues on refresh.
	testAccessTokenNew = "access-new"
	// testRefreshToken is the refresh token seeded for the test user.
	testRefreshToken = "refresh-1"
	// testGroupFriendsClub is the display name of the user group most group tests use.
	testGroupFriendsClub = "Friends Club"
	// testGroupResourceName is the resource name of the testGroupFriendsClub group.
	testGroupResourceName = "contactGroups/1"
	// testGroupEtag is the etag the fake returns on a group read.
	testGroupEtag = "group-etag-1"
	// testContactA is a contact resource name used as a group member.
	testContactA = "people/a"
	// testURLErrOpGet is the Op value net/http sets on url.Error for GET requests.
	testURLErrOpGet = "Get"
	// testUserAgent is the User-Agent the test Upstream sends to Google.
	testUserAgent = "google-contacts-mcp/v9.9.9-test"
)

// Route keys used by fakeGoogle to count and override requests.
const (
	routeSearch      = "search"
	routeList        = "list"
	routeGet         = "get"
	routeCreate      = "create"
	routeUpdate      = "update"
	routeDelete      = "delete"
	routeBatchGet    = "batchGet"
	routeBatchCreate = "batchCreate"
	routeBatchDelete = "batchDelete"
	routeListGroups  = "listGroups"
	routeCreateGroup = "createGroup"
	routeGetGroup    = "getGroup"
	routeUpdateGroup = "updateGroup"
	routeDeleteGroup = "deleteGroup"
	routeModify      = "modify"
	routeToken       = "token"
	routeRevoke      = "revoke"
)

// fakeGoogle serves the People API, the OAuth token endpoint and the revoke
// endpoint on one httptest server.
type fakeGoogle struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	hits          map[string]int
	emptySearches int
	lastQuery     map[string]string // route -> raw query of the last request
	lastBody      map[string][]byte // route -> body of the last request
	lastAuth      map[string]string // route -> Authorization header of the last request
	lastUA        map[string]string // route -> User-Agent header of the last request
	lastPath      map[string]string // route -> path of the last request
	groups        []*people.ContactGroup

	tokenHits   atomic.Int32
	tokenDelay  time.Duration
	tokenError  string // OAuth error code returned by the token endpoint, "" for success
	newAccess   string // access token returned by refresh and code grants
	newRefresh  string // refresh token returned, "" to omit it
	revokeCode  int    // status returned by the revoke endpoint, 0 for 200
	revokedForm []string
	// onToken, when set, runs before the token endpoint answers.
	onToken func()

	// override, when set, may answer a request itself and return true.
	override func(w http.ResponseWriter, r *http.Request, route string) bool
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	f := &fakeGoogle{
		t:         t,
		hits:      map[string]int{},
		lastQuery: map[string]string{},
		lastBody:  map[string][]byte{},
		lastAuth:  map[string]string{},
		lastUA:    map[string]string{},
		lastPath:  map[string]string{},
		newAccess: testAccessTokenNew,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeGoogle) count(route string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.hits[route]
}

// userAgent returns the User-Agent header of the last request on route.
func (f *fakeGoogle) userAgent(route string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.lastUA[route]
}

func (f *fakeGoogle) last(route string) (query string, body []byte, auth, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.lastQuery[route], f.lastBody[route], f.lastAuth[route], f.lastPath[route]
}

// exactRoutes maps request paths served by a single route regardless of method.
var exactRoutes = map[string]string{
	"/token":                         routeToken,
	"/revoke":                        routeRevoke,
	"/v1/people:searchContacts":      routeSearch,
	"/v1/people:createContact":       routeCreate,
	"/v1/people:batchGet":            routeBatchGet,
	"/v1/people:batchCreateContacts": routeBatchCreate,
	"/v1/people:batchDeleteContacts": routeBatchDelete,
	"/v1/people/me/connections":      routeList,
}

func route(r *http.Request) string {
	p := r.URL.Path
	if rt, ok := exactRoutes[p]; ok {
		return rt
	}

	if strings.HasPrefix(p, groupsPath) {
		return groupRoute(p, r.Method)
	}

	switch {
	case strings.HasSuffix(p, ":updateContact"):
		return routeUpdate
	case strings.HasSuffix(p, ":deleteContact"):
		return routeDelete
	case strings.HasPrefix(p, "/v1/people/"):
		return routeGet
	}

	return ""
}

// groupsPath is the collection path of contact groups; every group route
// starts with it.
const groupsPath = "/v1/contactGroups"

// groupRoute maps a contact group request to its route.
func groupRoute(p, method string) string {
	switch {
	case strings.HasSuffix(p, "/members:modify"):
		return routeModify
	case p == groupsPath && method == http.MethodGet:
		return routeListGroups
	case p == groupsPath && method == http.MethodPost:
		return routeCreateGroup
	case p != groupsPath && method == http.MethodGet:
		return routeGetGroup
	case p != groupsPath && method == http.MethodPut:
		return routeUpdateGroup
	case p != groupsPath && method == http.MethodDelete:
		return routeDeleteGroup
	}

	return ""
}

// record stores the request for later assertions and returns the current override.
func (f *fakeGoogle) record(rt string, r *http.Request, body []byte) func(http.ResponseWriter, *http.Request, string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.hits[rt]++
	f.lastQuery[rt] = r.URL.RawQuery
	f.lastBody[rt] = body
	f.lastAuth[rt] = r.Header.Get("Authorization")
	f.lastUA[rt] = r.Header.Get("User-Agent")
	f.lastPath[rt] = r.URL.Path

	if rt == routeSearch && r.URL.Query().Get("query") == "" {
		f.emptySearches++
	}

	return f.override
}

func (f *fakeGoogle) serve(w http.ResponseWriter, r *http.Request) {
	rt := route(r)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read body: %v", err)
	}

	override := f.record(rt, r, body)

	if override != nil && override(w, r, rt) {
		return
	}

	resource := strings.TrimPrefix(r.URL.Path, "/v1/")

	switch rt {
	case routeToken:
		f.serveToken(w)
	case routeRevoke:
		f.serveRevoke(w, body)
	case routeSearch:
		f.json(w, people.SearchResponse{Results: []*people.SearchResult{{Person: testPerson("people/c1", "e1")}}})
	case routeList:
		f.serveList(w, r)
	case routeGet:
		f.json(w, testPerson(resource, "e1"))
	case routeCreate, routeUpdate:
		f.servePersonWrite(w, rt, resource, body)
	case routeDelete, routeModify, routeBatchDelete:
		f.json(w, struct{}{})
	case routeBatchGet, routeBatchCreate:
		f.serveBatch(w, r, rt, body)
	case routeListGroups, routeCreateGroup, routeGetGroup, routeUpdateGroup, routeDeleteGroup:
		f.serveGroup(w, rt, resource, body)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// serveGroup answers the contact group routes other than members:modify.
func (f *fakeGoogle) serveGroup(w http.ResponseWriter, rt, resource string, body []byte) {
	switch rt {
	case routeListGroups:
		f.mu.Lock()
		groups := f.groups
		f.mu.Unlock()
		f.json(w, people.ListContactGroupsResponse{ContactGroups: groups})
	case routeCreateGroup:
		f.serveCreateGroup(w, body)
	case routeGetGroup:
		f.serveGetGroup(w, resource)
	case routeUpdateGroup:
		f.serveUpdateGroup(w, body)
	case routeDeleteGroup:
		f.json(w, struct{}{})
	}
}

// serveRevoke records the revoke form and answers with the configured status code.
func (f *fakeGoogle) serveRevoke(w http.ResponseWriter, body []byte) {
	f.mu.Lock()
	f.revokedForm = append(f.revokedForm, string(body))
	code := f.revokeCode
	f.mu.Unlock()

	if code == 0 {
		code = http.StatusOK
	}

	w.WriteHeader(code)
}

// serveList answers a connections page; the first page advertises a second one.
func (f *fakeGoogle) serveList(w http.ResponseWriter, r *http.Request) {
	next := "page-2"
	if r.URL.Query().Get("pageToken") != "" {
		next = ""
	}

	f.json(w, people.ListConnectionsResponse{Connections: []*people.Person{testPerson("people/c1", "e1")}, NextPageToken: next})
}

// servePersonWrite echoes the posted person with a fresh CONTACT etag.
func (f *fakeGoogle) servePersonWrite(w http.ResponseWriter, rt, resource string, body []byte) {
	var p people.Person
	if err := json.Unmarshal(body, &p); err != nil {
		f.t.Errorf("decode person: %v", err)
	}

	p.ResourceName = strings.TrimSuffix(resource, ":updateContact")
	if rt == routeCreate {
		p.ResourceName = "people/new"
	}

	p.Metadata = &people.PersonMetadata{Sources: []*people.Source{{Type: "CONTACT", Id: "c", Etag: "e2"}}}
	f.json(w, p)
}

// sourceTypeContact is the source type of a contact the user owns.
const sourceTypeContact = "CONTACT"

// missingResource is the resource name the fake reports as not found in
// batchGet and deleteContact answers.
const missingResource = "people/missing"

// serveBatch answers batchGet and batchCreateContacts.
func (f *fakeGoogle) serveBatch(w http.ResponseWriter, r *http.Request, rt string, body []byte) {
	if rt == routeBatchGet {
		f.serveBatchGet(w, r)
		return
	}

	f.serveBatchCreate(w, body)
}

// serveBatchGet answers every requested name with testPerson, except
// missingResource, which gets a NOT_FOUND status.
func (f *fakeGoogle) serveBatchGet(w http.ResponseWriter, r *http.Request) {
	var resp people.GetPeopleResponse

	for _, name := range r.URL.Query()["resourceNames"] {
		if name == missingResource {
			resp.Responses = append(resp.Responses, &people.PersonResponse{
				RequestedResourceName: name, HttpStatusCode: http.StatusNotFound, Status: &people.Status{Code: rpcNotFound},
			})

			continue
		}

		resp.Responses = append(resp.Responses, &people.PersonResponse{RequestedResourceName: name, Person: testPerson(name, "e1")})
	}

	f.json(w, resp)
}

// serveBatchCreate echoes the posted contacts as people/new1, people/new2...
func (f *fakeGoogle) serveBatchCreate(w http.ResponseWriter, body []byte) {
	var req people.BatchCreateContactsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("decode batch create: %v", err)
	}

	var resp people.BatchCreateContactsResponse

	for i, c := range req.Contacts {
		p := *c.ContactPerson
		p.ResourceName = "people/new" + strconv.Itoa(i+1)
		p.Metadata = &people.PersonMetadata{Sources: []*people.Source{{Type: sourceTypeContact, Id: "c", Etag: "e2"}}}
		resp.CreatedPeople = append(resp.CreatedPeople, &people.PersonResponse{Person: &p})
	}

	f.json(w, resp)
}

// serveCreateGroup echoes the requested group as a newly created user group.
func (f *fakeGoogle) serveCreateGroup(w http.ResponseWriter, body []byte) {
	var req people.CreateContactGroupRequest
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("decode group: %v", err)
	}

	f.json(w, people.ContactGroup{ResourceName: "contactGroups/new", Name: req.ContactGroup.Name, FormattedName: req.ContactGroup.Name, GroupType: googleGroupUser})
}

// serveGetGroup answers one of f.groups with testGroupEtag, or 404.
func (f *fakeGoogle) serveGetGroup(w http.ResponseWriter, resource string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, g := range f.groups {
		if g.ResourceName == resource {
			found := *g
			found.Etag = testGroupEtag
			f.json(w, found)

			return
		}
	}

	w.WriteHeader(http.StatusNotFound)
}

// serveUpdateGroup echoes the renamed group as a user group.
func (f *fakeGoogle) serveUpdateGroup(w http.ResponseWriter, body []byte) {
	var req people.UpdateContactGroupRequest
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("decode group update: %v", err)
	}

	g := req.ContactGroup
	f.json(w, people.ContactGroup{ResourceName: g.ResourceName, Name: g.Name, FormattedName: g.Name, GroupType: googleGroupUser})
}

func (f *fakeGoogle) serveToken(w http.ResponseWriter) {
	f.tokenHits.Add(1)

	if f.tokenDelay > 0 {
		time.Sleep(f.tokenDelay)
	}

	f.mu.Lock()
	tokErr, access, refresh, hook := f.tokenError, f.newAccess, f.newRefresh, f.onToken
	f.mu.Unlock()

	if hook != nil {
		hook()
	}

	if tokErr != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		f.write(w, `{"error":"`+tokErr+`","error_description":"secret detail"}`)

		return
	}

	resp := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600}
	if refresh != "" {
		resp["refresh_token"] = refresh
	}

	f.json(w, resp)
}

func (f *fakeGoogle) json(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(v); err != nil {
		f.t.Errorf("encode: %v", err)
	}
}

func (f *fakeGoogle) write(w http.ResponseWriter, s string) {
	if _, err := io.WriteString(w, s); err != nil {
		f.t.Errorf("write: %v", err)
	}
}

// testPerson returns a person carrying a CONTACT source with etag.
func testPerson(resourceName, etag string) *people.Person {
	return &people.Person{
		ResourceName:   resourceName,
		Etag:           "person-etag",
		Metadata:       &people.PersonMetadata{Sources: []*people.Source{{Type: "CONTACT", Id: "c1", Etag: etag}}},
		Names:          []*people.Name{{GivenName: "Ada", FamilyName: "Lovelace", DisplayName: "Ada Lovelace", UnstructuredName: "Ada Lovelace"}},
		EmailAddresses: []*people.EmailAddress{{Value: "ada@example.com", Type: "work"}},
	}
}

// testEnv is an Upstream wired to a fakeGoogle and a temp store holding one
// user with a valid access token.
type testEnv struct {
	up     *Upstream
	fake   *fakeGoogle
	st     *store.Store
	userID string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	return newDrainingTestEnv(t, nil)
}

// newDrainingTestEnv is newTestEnv with an Upstream that starts no token
// refresh once draining is closed.
func newDrainingTestEnv(t *testing.T, draining <-chan struct{}) *testEnv {
	t.Helper()

	ctx := context.Background()
	f := newFakeGoogle(t)

	keys, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	kr, err := crypto.ParseKeyring(keys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db.sqlite"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	u, err := st.UpsertUser(ctx, "sub-1", "user@example.com")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := st.SaveGoogleToken(ctx, u.ID, store.GoogleToken{
		RefreshToken: testRefreshToken, AccessToken: "access-1", Expiry: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveGoogleToken: %v", err)
	}

	up := NewUpstream(UpstreamConfig{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		RedirectURL:  "https://mcp.example.com/oauth/google/callback",
		Endpoint: oauth2.Endpoint{
			AuthURL:   f.srv.URL + "/auth",
			TokenURL:  f.srv.URL + "/token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
		PeopleBaseURL: f.srv.URL + "/",
		RevokeURL:     f.srv.URL + "/revoke",
		UserAgent:     testUserAgent,
		Draining:      draining,
	}, st, f.srv.Client())

	return &testEnv{up: up, fake: f, st: st, userID: u.ID}
}

// expireToken replaces the stored token with an expired one.
func (e *testEnv) expireToken(t *testing.T) {
	t.Helper()

	if err := e.st.SaveGoogleToken(context.Background(), e.userID, store.GoogleToken{
		RefreshToken: testRefreshToken, AccessToken: "access-old", Expiry: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveGoogleToken: %v", err)
	}
}
