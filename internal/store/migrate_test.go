package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
)

// Fixture rows of a database written before the switch to mcpauth.
const (
	legacyUserID       = "user-legacy"
	legacyGoogleSub    = "sub-legacy"
	legacyDCRClient    = "dcr-client-1"
	legacyDCRRedirect  = "https://claude.ai/api/mcp/auth_callback"
	legacyCIMDClient   = "https://client.example.com/metadata.json"
	legacyRefreshToken = "google-refresh-legacy"
	legacyAccessToken  = "google-access-legacy"
	// legacyCreatedAt and legacyLastUsedAt are the DCR client's dates, which the
	// copy keeps so the unused-client purge sees the client's real history.
	legacyCreatedAt  = 1_800_000_000
	legacyLastUsedAt = 1_800_000_500
	// lastLegacyMigration is the newest migration of the old OAuth tables.
	lastLegacyMigration = "002_client_assertions.sql"
	switchMigration     = "003_mcpauth_switch.sql"
)

// legacyTables are the OAuth tables migration 003 drops.
var legacyTables = []string{"oauth_clients", "oauth_tokens", "pending_authorizations", "oauth_client_assertions"}

// openLegacyDB writes a database at migration 002, as the last build before
// mcpauth left it: one user with a Google grant, one DCR client, one cached
// CIMD document, tokens, a pending sign-in and an assertion id.
func openLegacyDB(t *testing.T, path string) {
	t.Helper()

	ctx := context.Background()

	db, err := sql.Open(driverName, path+dsnPragmas)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close legacy db: %v", err)
		}
	}()

	exec := func(query string, args ...any) {
		t.Helper()

		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("legacy fixture: %v", err)
		}
	}

	exec(`CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT`)

	for _, name := range []string{"001_init.sql", lastLegacyMigration} {
		body, err := migrationsFS.ReadFile(migrationsDir + "/" + name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		exec(string(body))
		exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, name)
	}

	kr := mustKeyring(t, testKeyA)

	refreshCT, err := kr.Encrypt([]byte(legacyRefreshToken), []byte(legacyUserID))
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	accessCT, err := kr.Encrypt([]byte(legacyAccessToken), []byte(legacyUserID))
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	exec(`INSERT INTO users (id, google_sub, email, created_at, last_seen_at) VALUES (?, ?, 'a@example.com', 1, 1)`,
		legacyUserID, legacyGoogleSub)
	exec(`INSERT INTO google_tokens (user_id, refresh_ct, access_ct, expiry, key_id) VALUES (?, ?, ?, 0, 'A')`,
		legacyUserID, refreshCT, accessCT)
	exec(`INSERT INTO oauth_clients (id, kind, metadata, last_used_at, created_at) VALUES (?, 'dcr', ?, ?, ?)`,
		legacyDCRClient, `{"name":"Claude","redirect_uris":["`+legacyDCRRedirect+`"]}`, legacyLastUsedAt, legacyCreatedAt)
	exec(`INSERT INTO oauth_clients (id, kind, metadata, fetched_at, expires_at) VALUES (?, 'cimd', ?, 1, 2)`,
		legacyCIMDClient, `{"name":"Doc client","redirect_uris":["https://client.example.com/cb"]}`)

	for _, kind := range []string{"code", "pkce", "access", "refresh"} {
		exec(`INSERT INTO oauth_tokens (signature, kind, request_id, user_id, client_id, data, expires_at)
			VALUES (?, ?, 'req-1', ?, ?, x'7b7d', 4102444800)`, "sig-"+kind, kind, legacyUserID, legacyDCRClient)
	}

	exec(`INSERT INTO pending_authorizations (id, data, expires_at) VALUES ('pending-1', x'7b7d', 4102444800)`)
	exec(`INSERT INTO oauth_client_assertions (jti, expires_at) VALUES ('jti-1', 4102444800)`)
}

// TestMigration003KeepsDCRClients: opening a database written before mcpauth
// moves the DCR registrations into auth_clients and drops every other OAuth
// row, so each user signs in again once and no assistant registers again.
func TestMigration003KeepsDCRClients(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	openLegacyDB(t, path)

	s, err := Open(ctx, path, mustKeyring(t, testKeyA))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	assertDCRClientCopied(t, s)
	assertLegacyOAuthGone(t, s)
	assertUpstreamDataKept(t, s)
	assertSwitchRecorded(t, s)

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The mcpauth/ versions the first open recorded are known on the next one.
	reopened := openAt(t, path, testKeyA)
	if _, err := reopened.UserBySubOrEmail(ctx, legacyGoogleSub); err != nil {
		t.Errorf("user lost after reopen: %v", err)
	}
}

func assertDCRClientCopied(t *testing.T, s *Store) {
	t.Helper()

	ctx := context.Background()

	c, err := mcpauth.OpenStore(s.db, nil).ClientByID(ctx, legacyDCRClient)
	if err != nil {
		t.Fatalf("DCR client not in auth_clients: %v", err)
	}

	if c.Source != mcpauth.ClientSourceDCR || c.Name != "Claude" || !slices.Equal(c.RedirectURIs, []string{legacyDCRRedirect}) ||
		c.GetTokenEndpointAuthMethod() != mcpauth.AuthMethodNone || !c.IsPublic() {
		t.Errorf("copied client = %+v, want the public DCR client Claude", c)
	}

	var lastUsed, created int64
	if err := s.db.QueryRowContext(ctx, `SELECT last_used_at, created_at FROM auth_clients WHERE id = ?`, legacyDCRClient).
		Scan(&lastUsed, &created); err != nil {
		t.Fatalf("read client dates: %v", err)
	}

	if lastUsed != legacyLastUsedAt || created != legacyCreatedAt {
		t.Errorf("client dates = %d, %d; want %d, %d", lastUsed, created, legacyLastUsedAt, legacyCreatedAt)
	}

	if _, err := mcpauth.OpenStore(s.db, nil).ClientByID(ctx, legacyCIMDClient); !errors.Is(err, mcpauth.ErrNotFound) {
		t.Errorf("cached CIMD document copied: err = %v, want ErrNotFound", err)
	}
}

func assertLegacyOAuthGone(t *testing.T, s *Store) {
	t.Helper()

	ctx := context.Background()

	for _, table := range legacyTables {
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil {
			t.Fatalf("look up %s: %v", table, err)
		}

		if n != 0 {
			t.Errorf("table %s still exists", table)
		}
	}

	for _, q := range []string{
		`SELECT count(*) FROM auth_tokens`,
		`SELECT count(*) FROM auth_pending`,
		`SELECT count(*) FROM auth_assertion_jtis`,
	} {
		var n int
		if err := s.db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}

		if n != 0 {
			t.Errorf("%s = %d, want 0", q, n)
		}
	}
}

func assertUpstreamDataKept(t *testing.T, s *Store) {
	t.Helper()

	ctx := context.Background()

	u, err := s.UserBySubOrEmail(ctx, legacyGoogleSub)
	if err != nil || u.ID != legacyUserID {
		t.Fatalf("user = %+v, err %v; want %s", u, err, legacyUserID)
	}

	tok, err := s.GoogleToken(ctx, legacyUserID)
	if err != nil {
		t.Fatalf("GoogleToken: %v", err)
	}

	if tok.RefreshToken != legacyRefreshToken || tok.AccessToken != legacyAccessToken {
		t.Errorf("google token = %+v, want the stored pair", tok)
	}
}

func assertSwitchRecorded(t *testing.T, s *Store) {
	t.Helper()

	applied, err := s.appliedVersions(context.Background())
	if err != nil {
		t.Fatalf("appliedVersions: %v", err)
	}

	for _, want := range []string{switchMigration, "mcpauth/001_init.sql"} {
		if !slices.Contains(applied, want) {
			t.Errorf("schema_migrations = %v, want %s recorded", applied, want)
		}
	}
}

// TestOpen_RejectsUnknownAuthMigration: a database recording an mcpauth/
// migration this binary does not embed is refused like an app one.
func TestOpen_RejectsUnknownAuthMigration(t *testing.T) {
	t.Parallel()

	const newerMigration = "mcpauth/999_from_a_newer_build.sql"

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s := openAt(t, path, testKeyA)

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, newerMigration); err != nil {
		t.Fatalf("record migration: %v", err)
	}

	_, err := Open(ctx, path, mustKeyring(t, testKeyA))
	if !errors.Is(err, ErrUnknownMigration) || !strings.Contains(err.Error(), newerMigration) {
		t.Fatalf("err = %v, want ErrUnknownMigration naming %s", err, newerMigration)
	}
}

// TestOpen_UnknownMigrationRefusedBeforeAnyMigration: a database at the last
// migration before the switch that records an unknown mcpauth/ version is
// refused before mcpauth.Migrate runs, so the refused file gains no auth_
// table and no mcpauth/ version.
func TestOpen_UnknownMigrationRefusedBeforeAnyMigration(t *testing.T) {
	t.Parallel()

	const (
		// authVersionPrefix starts every version mcpauth.Migrate records.
		authVersionPrefix = "mcpauth/"
		// futureAuthMigration stands for a version only a newer build embeds.
		futureAuthMigration = authVersionPrefix + "999_future.sql"
	)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	openLegacyDB(t, path)

	raw, err := sql.Open(driverName, path+dsnPragmas)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close raw: %v", err)
		}
	})

	if _, err := raw.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, futureAuthMigration); err != nil {
		t.Fatalf("record migration: %v", err)
	}

	if _, err := Open(ctx, path, mustKeyring(t, testKeyA)); !errors.Is(err, ErrUnknownMigration) {
		t.Fatalf("err = %v, want ErrUnknownMigration", err)
	}

	var authTables int
	if err := raw.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'auth\_%' ESCAPE '\'`).Scan(&authTables); err != nil {
		t.Fatalf("count auth tables: %v", err)
	}

	if authTables != 0 {
		t.Errorf("refused database holds %d auth_ tables, want 0", authTables)
	}

	// appliedVersions reads only the store's db, here the raw connection.
	applied, err := (&Store{db: raw}).appliedVersions(ctx)
	if err != nil {
		t.Fatalf("appliedVersions: %v", err)
	}

	var authVersions []string

	for _, v := range applied {
		if strings.HasPrefix(v, authVersionPrefix) {
			authVersions = append(authVersions, v)
		}
	}

	if !slices.Equal(authVersions, []string{futureAuthMigration}) {
		t.Errorf("mcpauth/ versions = %v, want only %s", authVersions, futureAuthMigration)
	}
}
