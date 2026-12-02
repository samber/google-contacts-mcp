package mcpauth

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ory/fosite"
	_ "modernc.org/sqlite"
)

const (
	// testDSNPragmas mirror the app's database: enforced foreign keys and a
	// single connection, so the tests exercise the same locking.
	testDSNPragmas = "?_pragma=foreign_keys(1)&_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)&_txlock=immediate"
	testClientA    = "https://a.example.com/client.json"
	testClientB    = "https://b.example.com/client.json"
	testScope      = "contacts"
)

// testNow is a fixed clock so expiry assertions are exact.
var testNow = time.Unix(1_900_000_000, 0)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func openTestStore(t *testing.T) (*Store, *sql.DB, *testClock) {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "auth.db")+testDSNPragmas)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	clock := &testClock{t: testNow}
	s := OpenStore(db, clock.now)
	s.SetScope(testScope)

	return s, db, clock
}

func saveClient(t *testing.T, s *Store, id string) {
	t.Helper()

	if err := s.SaveClient(context.Background(), &Client{
		ID: id, Source: ClientSourceCIMD, Name: "c", RedirectURIs: []string{"https://x.example.com/cb"},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}
}

func newRequest(reqID, clientID, subject string) *fosite.Request {
	sess := &fosite.DefaultSession{Subject: subject}
	sess.SetExpiresAt(fosite.AuthorizeCode, testNow.Add(10*time.Minute))
	sess.SetExpiresAt(fosite.AccessToken, testNow.Add(time.Hour))
	sess.SetExpiresAt(fosite.RefreshToken, testNow.Add(24*time.Hour))

	r := fosite.NewRequest()
	r.ID = reqID
	r.RequestedAt = testNow
	r.Client = &Client{ID: clientID}
	r.Session = sess

	return r
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()

	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}

	return n
}

func TestStore_MigrationsNamespaced(t *testing.T) {
	t.Parallel()

	files := 0

	err := fs.WalkDir(Migrations(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		files++

		if !strings.HasPrefix(name, "mcpauth/") {
			t.Errorf("migration %q is not under mcpauth/", name)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if files == 0 {
		t.Fatal("no migration files")
	}
}

func TestMigrate_RecordsVersionsAndIsIdempotent(t *testing.T) {
	t.Parallel()

	_, db, _ := openTestStore(t)

	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	if n := count(t, db, `SELECT count(*) FROM schema_migrations WHERE version = 'mcpauth/001_init.sql'`); n != 1 {
		t.Fatalf("recorded versions = %d, want 1", n)
	}
}

func TestStore_JTIScopedPerClient(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	exp := clock.t.Add(5 * time.Minute)
	ctxA := WithAssertionClient(context.Background(), testClientA)
	ctxB := WithAssertionClient(context.Background(), testClientB)

	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := s.ClientAssertionJWTValid(ctx, "jti-1"); err != nil {
			t.Fatalf("fresh jti refused: %v", err)
		}

		if err := s.SetClientAssertionJWT(ctx, "jti-1", exp); err != nil {
			t.Fatalf("first use refused: %v", err)
		}
	}

	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := s.ClientAssertionJWTValid(ctx, "jti-1"); !errors.Is(err, fosite.ErrJTIKnown) {
			t.Fatalf("replay check = %v, want ErrJTIKnown", err)
		}

		if err := s.SetClientAssertionJWT(ctx, "jti-1", exp); !errors.Is(err, fosite.ErrJTIKnown) {
			t.Fatalf("replay = %v, want ErrJTIKnown", err)
		}
	}
}

// TestStore_JTIRefusesMissingClient checks that a jti never lands in a
// namespace shared by every client: without WithAssertionClient both calls
// fail, and neither reads as a replay.
func TestStore_JTIRefusesMissingClient(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)

	for name, ctx := range map[string]context.Context{
		"untagged": context.Background(),
		"empty id": WithAssertionClient(context.Background(), ""),
	} {
		if err := s.ClientAssertionJWTValid(ctx, "jti-1"); err == nil || errors.Is(err, fosite.ErrJTIKnown) {
			t.Errorf("%s: ClientAssertionJWTValid = %v, want a non-replay error", name, err)
		}

		if err := s.SetClientAssertionJWT(ctx, "jti-1", clock.t.Add(time.Minute)); err == nil || errors.Is(err, fosite.ErrJTIKnown) {
			t.Errorf("%s: SetClientAssertionJWT = %v, want a non-replay error", name, err)
		}
	}

	if n := count(t, db, `SELECT count(*) FROM auth_assertion_jtis`); n != 0 {
		t.Fatalf("stored jti rows = %d, want 0", n)
	}
}

func TestStore_JTIHashedAtRest(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)
	ctx := WithAssertionClient(context.Background(), testClientA)

	if err := s.SetClientAssertionJWT(ctx, "secret-jti", clock.t.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_assertion_jtis WHERE length(jti_hash) = 32 AND instr(jti_hash, 'secret-jti') = 0`); n != 1 {
		t.Fatalf("hashed rows = %d, want 1", n)
	}
}

func TestStore_JTIExpiredCanRecur(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	ctx := WithAssertionClient(context.Background(), testClientA)

	if err := s.SetClientAssertionJWT(ctx, "j", clock.t.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	clock.t = clock.t.Add(2 * time.Minute)

	if err := s.SetClientAssertionJWT(ctx, "j", clock.t.Add(time.Minute)); err != nil {
		t.Fatalf("recurring expired jti refused: %v", err)
	}

	if err := s.SetClientAssertionJWT(ctx, "far", clock.t.Add(2*time.Hour)); err == nil {
		t.Fatal("far-future exp accepted")
	}

	if err := s.SetClientAssertionJWT(ctx, "", clock.t.Add(time.Minute)); err == nil {
		t.Fatal("empty jti accepted")
	}
}

func TestStore_DeleteCachedDocumentKeepsTokens(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	if err := s.CreateRefreshTokenSession(ctx, "sig-r", "", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatalf("create refresh: %v", err)
	}

	if err := s.CreateAccessTokenSession(ctx, "sig-a", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatalf("create access: %v", err)
	}

	if err := s.DeleteCachedDocument(ctx, testClientA); err != nil {
		t.Fatalf("DeleteCachedDocument: %v", err)
	}

	if _, err := s.ClientByID(ctx, testClientA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("client after delete = %v, want ErrNotFound", err)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE client_id = ?`, testClientA); n != 2 {
		t.Fatalf("tokens after DeleteCachedDocument = %d, want 2", n)
	}
}

func TestStore_ClientRoundTrip(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()

	in := &Client{
		ID: testClientA, Source: ClientSourceCIMD, Name: "Named", RedirectURIs: []string{"https://x.example.com/cb"},
		AuthMethod: AuthMethodPrivateKeyJWT, SigningAlg: "ES256", JWKSURI: "https://a.example.com/jwks",
		ExpiresAt: testNow.Add(time.Hour),
	}
	if err := s.SaveClient(ctx, in); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	got, err := s.ClientByID(ctx, testClientA)
	if err != nil {
		t.Fatalf("ClientByID: %v", err)
	}

	if got.IsPublic() || got.SigningAlg != "ES256" || got.JWKSURI != in.JWKSURI || got.Name != "Named" ||
		!got.ExpiresAt.Equal(in.ExpiresAt) || got.GetScopes()[0] != testScope {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	if err := s.SaveClient(ctx, &Client{ID: "x", Source: "other"}); err == nil {
		t.Fatal("unknown source accepted")
	}
}

// deleteUserInTx runs DeleteUserRows in a transaction and reports how many of
// the user's rows the transaction itself sees afterwards, then ends it.
func deleteUserInTx(t *testing.T, s *Store, db *sql.DB, userID string, commit bool) int {
	t.Helper()

	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteUserRows(ctx, tx, userID); err != nil {
		t.Fatalf("DeleteUserRows: %v", err)
	}

	// The pool holds one connection and the tx owns it: read through the tx.
	var inTx int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM auth_tokens WHERE user_id = ?`, userID).Scan(&inTx); err != nil {
		t.Fatal(err)
	}

	end := tx.Rollback
	if commit {
		end = tx.Commit
	}

	if err := end(); err != nil {
		t.Fatal(err)
	}

	return inTx
}

func TestStore_DeleteUserRowsInCallerTx(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	for _, u := range []string{"u1", "u2"} {
		if err := s.CreateAccessTokenSession(ctx, "sig-"+u, newRequest("req-"+u, testClientA, u)); err != nil {
			t.Fatal(err)
		}
	}

	if n := deleteUserInTx(t, s, db, "u1", false); n != 0 {
		t.Fatalf("rows inside tx = %d, want 0", n)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE user_id = 'u1'`); n != 1 {
		t.Fatalf("rows after rollback = %d, want 1", n)
	}

	deleteUserInTx(t, s, db, "u1", true)

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE user_id = 'u1'`); n != 0 {
		t.Fatalf("u1 rows after commit = %d, want 0", n)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE user_id = 'u2'`); n != 1 {
		t.Fatalf("u2 rows = %d, want 1", n)
	}
}

func TestStore_DeleteExpiredRemovesPendingAppData(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)
	ctx := context.Background()
	rec := PendingRecord{Kind: "app-step", Data: []byte("state"), AppData: []byte("app secret")}

	if err := s.SavePending(ctx, "p1", rec, 10*time.Minute); err != nil {
		t.Fatalf("SavePending: %v", err)
	}

	if n, err := s.DeleteExpired(ctx, clock.t.Add(9*time.Minute)); err != nil || n != 0 {
		t.Fatalf("early DeleteExpired = %d, %v; want 0", n, err)
	}

	clock.t = clock.t.Add(10*time.Minute + time.Second)

	n, err := s.DeleteExpired(ctx, clock.t)
	if err != nil || n != 1 {
		t.Fatalf("DeleteExpired = %d, %v; want 1", n, err)
	}

	if c := count(t, db, `SELECT count(*) FROM auth_pending WHERE app_data IS NOT NULL`); c != 0 {
		t.Fatalf("abandoned app data rows = %d, want 0", c)
	}

	if _, err := s.TakePending(ctx, "p1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TakePending after expiry = %v, want ErrNotFound", err)
	}
}

func TestStore_TakePendingOnce(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()
	want := PendingRecord{Kind: "k", Data: []byte("d"), AppData: []byte("a")}

	if err := s.SavePending(ctx, "p", want, time.Minute); err != nil {
		t.Fatal(err)
	}

	got, err := s.TakePending(ctx, "p")
	if err != nil || got.Kind != "k" || string(got.Data) != "d" || string(got.AppData) != "a" {
		t.Fatalf("TakePending = %+v, %v", got, err)
	}

	if _, err := s.TakePending(ctx, "p"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replay = %v, want ErrNotFound", err)
	}
}

func TestStore_RefreshRotationAndCodeReuse(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	if err := s.CreateRefreshTokenSession(ctx, "r1", "", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatal(err)
	}

	if err := s.RotateRefreshToken(ctx, "req-1", "r1"); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	if err := s.RotateRefreshToken(ctx, "req-1", "r1"); !errors.Is(err, fosite.ErrSerializationFailure) {
		t.Fatalf("second rotate = %v, want ErrSerializationFailure", err)
	}

	if _, err := s.GetRefreshTokenSession(ctx, "r1", nil); !errors.Is(err, fosite.ErrInactiveToken) {
		t.Fatalf("get rotated = %v, want ErrInactiveToken", err)
	}

	if err := s.CreateAuthorizeCodeSession(ctx, "c1", newRequest("req-2", testClientA, "u1")); err != nil {
		t.Fatal(err)
	}

	if err := s.InvalidateAuthorizeCodeSession(ctx, "c1"); err != nil {
		t.Fatal(err)
	}

	if err := s.InvalidateAuthorizeCodeSession(ctx, "c1"); !errors.Is(err, fosite.ErrInvalidatedAuthorizeCode) {
		t.Fatalf("second invalidate = %v", err)
	}

	if _, err := s.GetAuthorizeCodeSession(ctx, "c1", nil); !errors.Is(err, fosite.ErrInvalidatedAuthorizeCode) {
		t.Fatalf("get invalidated code = %v", err)
	}
}

func TestStore_PurgeUnusedClientsKeepsLiveTokens(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)
	saveClient(t, s, testClientB)

	if err := s.CreateRefreshTokenSession(ctx, "r1", "", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatal(err)
	}

	clock.t = clock.t.Add(2 * time.Hour)
	cutoff := clock.t.Add(-time.Hour)

	n, err := s.PurgeUnusedClients(ctx, cutoff, cutoff)
	if err != nil || n != 1 {
		t.Fatalf("PurgeUnusedClients = %d, %v; want 1", n, err)
	}

	if _, err := s.ClientByID(ctx, testClientB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unused client kept: %v", err)
	}
}

// TestStore_ClientHoldsTokens checks the lookup that tells a client whose
// document is refused while it holds tokens from an unknown one: an active
// token counts, a revoked one or another client's does not, and the lookup
// runs on an index, since unauthenticated requests reach it.
func TestStore_ClientHoldsTokens(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	if err := s.CreateRefreshTokenSession(ctx, "sig-a", "", newRequest("req-a", testClientA, "user-1")); err != nil {
		t.Fatalf("CreateRefreshTokenSession: %v", err)
	}

	for client, want := range map[string]bool{testClientA: true, testClientB: false} {
		if held, err := s.clientHoldsTokens(ctx, client); err != nil || held != want {
			t.Fatalf("clientHoldsTokens(%s) = %v, %v, want %v", client, held, err, want)
		}
	}

	if err := s.RevokeRefreshToken(ctx, "req-a"); err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}

	if held, err := s.clientHoldsTokens(ctx, testClientA); err != nil || held {
		t.Fatalf("clientHoldsTokens after revocation = %v, %v, want false", held, err)
	}

	if n := count(t, db, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'auth_tokens_client_id'`); n != 1 {
		t.Fatalf("auth_tokens has %d client_id index, want 1", n)
	}
}
