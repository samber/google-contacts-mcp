package store

import (
	"context"
	"testing"
	"time"
)

// censusClock is the fixed instant the census tests read at.
var censusClock = time.Unix(1_800_000_000, 0)

func insertClient(t *testing.T, s *Store, id, source string) {
	t.Helper()

	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO auth_clients (id, source, name, redirect_uris, token_endpoint_auth_method, signing_alg, jwks_uri, created_at)
		 VALUES (?, ?, 'c', '[]', 'none', '', '', ?)`, id, source, censusClock.Unix()); err != nil {
		t.Fatalf("insert client: %v", err)
	}
}

// insertToken stores one auth_tokens row; a nil user means not bound yet.
func insertToken(t *testing.T, s *Store, sig, kind string, user *string, client string, expires time.Time, active int) {
	t.Helper()

	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO auth_tokens (signature, kind, request_id, user_id, client_id, data, expires_at, active, created_at)
		 VALUES (?, ?, 'r', ?, ?, x'00', ?, ?, ?)`,
		sig, kind, user, client, expires.Unix(), active, censusClock.Unix()); err != nil {
		t.Fatalf("insert token: %v", err)
	}
}

func TestCensus_Empty(t *testing.T) {
	t.Parallel()

	got, err := openTemp(t).Census(context.Background(), censusClock)
	if err != nil {
		t.Fatalf("Census: %v", err)
	}

	if got != (Census{}) {
		t.Errorf("Census = %+v, want zero", got)
	}
}

func TestCensus_Counts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	alice, err := s.UpsertUser(ctx, "1001", "alice@example.com")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	bob, err := s.UpsertUser(ctx, "1002", "bob@example.com")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	// alice was seen 30 minutes ago, bob 3 hours ago.
	for id, ago := range map[string]time.Duration{alice.ID: 30 * time.Minute, bob.ID: 3 * time.Hour} {
		if _, err := s.db.ExecContext(ctx, `UPDATE users SET last_seen_at = ? WHERE id = ?`,
			censusClock.Add(-ago).Unix(), id); err != nil {
			t.Fatalf("set last_seen_at: %v", err)
		}
	}

	insertClient(t, s, "https://claude.example/c1", "cimd")
	insertClient(t, s, "https://chatgpt.example/c2", "cimd")
	insertClient(t, s, "dcr-1", "dcr")

	live := censusClock.Add(time.Hour)

	// alice holds two refresh tokens of one client (a rotation leaves one
	// active, a second row of the pair must still count once) and one of
	// another client; bob's only refresh token is revoked.
	insertToken(t, s, "a1", "refresh", &alice.ID, "https://claude.example/c1", live, 1)
	insertToken(t, s, "a2", "refresh", &alice.ID, "https://claude.example/c1", live, 1)
	insertToken(t, s, "a3", "refresh", &alice.ID, "dcr-1", live, 1)
	insertToken(t, s, "b1", "refresh", &bob.ID, "https://claude.example/c1", live, 0)
	// Expired, access-kind and unbound rows never count.
	insertToken(t, s, "e1", "refresh", &bob.ID, "dcr-1", censusClock.Add(-time.Second), 1)
	insertToken(t, s, "x1", "access", &bob.ID, "dcr-1", live, 1)
	insertToken(t, s, "n1", "refresh", nil, "dcr-1", live, 1)

	got, err := s.Census(ctx, censusClock)
	if err != nil {
		t.Fatalf("Census: %v", err)
	}

	want := Census{Users: 2, ClientsCIMD: 2, ClientsDCR: 1, Connections: 2, ActiveHour: 1, ActiveDay: 2}
	if got != want {
		t.Errorf("Census = %+v, want %+v", got, want)
	}
}

func TestCensus_ClosedStore(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := s.Census(context.Background(), censusClock); err == nil {
		t.Error("Census on a closed store: err = nil, want an error")
	}
}
