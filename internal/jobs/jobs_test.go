package jobs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/samber/google-contacts-mcp/internal/crypto"
	"github.com/samber/google-contacts-mcp/internal/google"
	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/store"
)

const (
	testKey = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	// waitTimeout bounds every poll and shutdown wait in these tests.
	waitTimeout = 5 * time.Second
	pollEvery   = 10 * time.Millisecond
)

// fakeRevoke is Google's revoke endpoint; it records every revoked token.
type fakeRevoke struct {
	mu     sync.Mutex
	tokens []string
	status int
	srv    *httptest.Server
}

func newFakeRevoke(t *testing.T, status int) *fakeRevoke {
	t.Helper()

	f := &fakeRevoke{status: status}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		f.mu.Lock()
		f.tokens = append(f.tokens, r.PostForm.Get("token"))
		f.mu.Unlock()
		w.WriteHeader(f.status)
	}))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeRevoke) revoked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.tokens)
}

type fixture struct {
	st   *store.Store
	auth *mcpauth.Store
	up   *google.Upstream
	// withToken has a stored Google grant, withoutToken has none.
	withToken, withoutToken store.User
}

func newFixture(t *testing.T, rv *fakeRevoke) *fixture {
	t.Helper()

	ctx := context.Background()

	kr, err := crypto.ParseKeyring(testKey)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db.sqlite"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	a, err := st.UpsertUser(ctx, "sub-a", "a@example.com")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := st.SaveGoogleToken(ctx, a.ID, store.GoogleToken{RefreshToken: "refresh-a", AccessToken: "access-a"}); err != nil {
		t.Fatalf("SaveGoogleToken: %v", err)
	}

	b, err := st.UpsertUser(ctx, "sub-b", "b@example.com")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	auth := st.AuthStore(nil)
	if err := auth.SaveClient(ctx, &mcpauth.Client{
		ID: "client-1", Source: mcpauth.ClientSourceDCR, Name: "Old", RedirectURIs: []string{"https://app.example.com/cb"},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	up := google.NewUpstream(google.UpstreamConfig{RevokeURL: rv.srv.URL}, st, rv.srv.Client())

	return &fixture{st: st, auth: auth, up: up, withToken: a, withoutToken: b}
}

// inactiveClock is past the purge window for users and clients created now.
func inactiveClock() func() time.Time {
	at := time.Now().Add(inactivityWindow + 24*time.Hour)
	return func() time.Time { return at }
}

// startRun runs Run in the background and returns a stop function that
// cancels it and fails the test if Run does not return.
func startRun(t *testing.T, f *fixture, now func() time.Time) (stop func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)

		Run(ctx, f.st, f.auth, f.up, now)
	}()

	return func() {
		cancel()

		select {
		case <-done:
		case <-time.After(waitTimeout):
			t.Fatal("Run did not stop after cancel")
		}
	}
}

// waitDeleted polls until every user is gone.
func waitDeleted(t *testing.T, st *store.Store, users ...store.User) {
	t.Helper()

	deadline := time.Now().Add(waitTimeout)

	for {
		remaining := 0

		for _, u := range users {
			_, err := st.UserBySubOrEmail(context.Background(), u.GoogleSub)
			switch {
			case errors.Is(err, store.ErrNotFound):
			case err != nil:
				t.Fatalf("UserBySubOrEmail: %v", err)
			default:
				remaining++
			}
		}

		if remaining == 0 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("%d users still present", remaining)
		}

		time.Sleep(pollEvery)
	}
}

// waitFor polls cond until it holds, failing the test after waitTimeout.
// Run purges users first, then revokes their grants, then purges clients:
// stopping the run loop before the last step of interest lets its cancelled
// context abort that step.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(waitTimeout)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(pollEvery)
	}
}

// waitClientGone polls until the client no longer exists.
// waitClientDeleted polls until the client is gone. purge deletes clients
// after users, so users being gone does not mean the client pass ran.
func waitClientDeleted(t *testing.T, auth *mcpauth.Store, clientID string) {
	t.Helper()

	deadline := time.Now().Add(waitTimeout)

	for {
		_, err := auth.ClientByID(context.Background(), clientID)
		switch {
		case errors.Is(err, mcpauth.ErrNotFound):
			return
		case err != nil:
			t.Fatalf("ClientByID: %v", err)
		case time.Now().After(deadline):
			t.Fatalf("client %s still present", clientID)
		}

		time.Sleep(pollEvery)
	}
}

func TestJobs_PurgesInactiveAndRevokes(t *testing.T) {
	t.Parallel()

	rv := newFakeRevoke(t, http.StatusOK)
	f := newFixture(t, rv)
	stop := startRun(t, f, inactiveClock())
	waitDeleted(t, f.st, f.withToken, f.withoutToken)
	waitClientDeleted(t, f.auth, "client-1")
	stop()

	if got := rv.revoked(); !slices.Equal(got, []string{"refresh-a"}) {
		t.Errorf("revoked = %q, want exactly [refresh-a]", got)
	}

	if _, err := f.st.GoogleToken(context.Background(), f.withToken.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GoogleToken after purge: err = %v, want ErrNotFound", err)
	}
}

func TestJobs_RevokeFailureStillDeletes(t *testing.T) {
	t.Parallel()

	rv := newFakeRevoke(t, http.StatusInternalServerError)
	f := newFixture(t, rv)
	stop := startRun(t, f, inactiveClock())
	waitDeleted(t, f.st, f.withToken, f.withoutToken)
	stop()

	if got := rv.revoked(); len(got) != 1 {
		t.Errorf("revoke calls = %d, want 1", len(got))
	}
}

func TestJobs_ActiveUsersKept(t *testing.T) {
	t.Parallel()

	rv := newFakeRevoke(t, http.StatusOK)
	f := newFixture(t, rv)
	stop := startRun(t, f, time.Now)
	// Run's first pass is synchronous before its loop; give it time, then
	// stop and check nothing was touched.
	time.Sleep(100 * time.Millisecond)
	stop()

	for _, u := range []store.User{f.withToken, f.withoutToken} {
		if _, err := f.st.UserBySubOrEmail(context.Background(), u.GoogleSub); err != nil {
			t.Errorf("active user %s: %v", u.ID, err)
		}
	}

	if got := rv.revoked(); len(got) != 0 {
		t.Errorf("revoked = %q, want none", got)
	}

	if _, err := f.auth.ClientByID(context.Background(), "client-1"); err != nil {
		t.Errorf("recent client purged: %v", err)
	}
}

// censusRecorder is a Recorder that keeps the last census it received.
type censusRecorder struct {
	mu   sync.Mutex
	last *store.Census
}

func (*censusRecorder) JobRun(string, string) {}
func (*censusRecorder) Purged(string, int)    {}

func (c *censusRecorder) Census(v store.Census) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.last = &v
}

func (c *censusRecorder) get() *store.Census {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.last
}

func TestJobs_CensusAtStart(t *testing.T) {
	t.Parallel()

	rv := newFakeRevoke(t, http.StatusOK)
	f := newFixture(t, rv)
	rec := &censusRecorder{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		RunWithMetrics(ctx, f.st, f.auth, f.up, time.Now, rec)
	}()

	waitFor(t, "census", func() bool { return rec.get() != nil })
	cancel()
	<-done

	// The fixture holds two users just created (so active) and one DCR
	// client, no live refresh token.
	want := store.Census{Users: 2, ClientsDCR: 1, ActiveHour: 2, ActiveDay: 2}
	if got := *rec.get(); got != want {
		t.Errorf("census = %+v, want %+v", got, want)
	}
}

func TestJobs_StopsOnCancel(t *testing.T) {
	t.Parallel()

	rv := newFakeRevoke(t, http.StatusOK)
	f := newFixture(t, rv)
	stop := startRun(t, f, time.Now)
	stop()
}

// TestPurgeUser_ReconnectedMeanwhileKept covers a user listed as inactive who
// reconnects before purgeUser runs: their last_seen_at is now past the cutoff.
func TestPurgeUser_ReconnectedMeanwhileKept(t *testing.T) {
	t.Parallel()

	rv := newFakeRevoke(t, http.StatusOK)
	f := newFixture(t, rv)

	cutoff := time.Now().Add(-time.Hour)
	for _, u := range []store.User{f.withToken, f.withoutToken} {
		purgeUser(context.Background(), f.st, f.up, u.ID, cutoff)

		if _, err := f.st.UserBySubOrEmail(context.Background(), u.GoogleSub); err != nil {
			t.Errorf("reconnected user %s deleted: %v", u.ID, err)
		}
	}

	if got := rv.revoked(); len(got) != 0 {
		t.Errorf("revoked = %q, want none for a reconnected user", got)
	}

	tok, err := f.st.GoogleToken(context.Background(), f.withToken.ID)
	if err != nil || tok.RefreshToken != "refresh-a" {
		t.Errorf("GoogleToken = %+v, %v; want the grant kept", tok, err)
	}
}

// TestCleanup_DeletesExpiredAuthRows: the hourly pass removes the
// authorization server's sign-ins in progress once they expire.
func TestCleanup_DeletesExpiredAuthRows(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, newFakeRevoke(t, http.StatusOK))

	if err := f.auth.SavePending(ctx, "pending-1", mcpauth.PendingRecord{Kind: mcpauth.KindMCP, Data: []byte("{}")},
		time.Minute); err != nil {
		t.Fatalf("SavePending: %v", err)
	}

	cleanup(ctx, f.auth, time.Now)

	if _, err := f.auth.TakePending(ctx, "pending-1"); err != nil {
		t.Fatalf("live sign-in deleted: %v", err)
	}

	if err := f.auth.SavePending(ctx, "pending-2", mcpauth.PendingRecord{Kind: mcpauth.KindMCP, Data: []byte("{}")},
		time.Minute); err != nil {
		t.Fatalf("SavePending: %v", err)
	}

	later := func() time.Time { return time.Now().Add(time.Hour) }
	cleanup(ctx, f.auth, later)

	if n, err := f.auth.DeleteExpired(ctx, later()); err != nil || n != 0 {
		t.Errorf("rows left after cleanup = %d, err %v; want 0", n, err)
	}
}
