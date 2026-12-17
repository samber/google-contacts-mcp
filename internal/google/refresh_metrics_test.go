package google

import (
	"context"
	"sync"
	"testing"
)

// refreshLog collects the results the OnRefresh hook reports.
type refreshLog struct {
	mu      sync.Mutex
	results []string
}

func (l *refreshLog) note(result string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.results = append(l.results, result)
}

func (l *refreshLog) got() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]string(nil), l.results...)
}

func wantResults(t *testing.T, l *refreshLog, want ...string) {
	t.Helper()

	got := l.got()
	if len(got) != len(want) {
		t.Fatalf("refresh results = %v, want %v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("refresh results = %v, want %v", got, want)
		}
	}
}

func TestOnRefresh_ReportsEachResult(t *testing.T) {
	t.Parallel()

	t.Run("ok", func(t *testing.T) {
		t.Parallel()

		env, l := newTestEnv(t), &refreshLog{}
		env.up.onRefresh = l.note
		env.expireToken(t)

		if _, err := env.people(t).Get(context.Background(), "people/c1"); err != nil {
			t.Fatalf("Get: %v", err)
		}

		wantResults(t, l, RefreshOK)
	})

	t.Run("revoked", func(t *testing.T) {
		t.Parallel()

		env, l := newTestEnv(t), &refreshLog{}
		env.up.onRefresh = l.note
		env.expireToken(t)
		env.fake.tokenError = oauthErrInvalidGrant

		_, _ = env.people(t).Get(context.Background(), "people/c1")

		wantResults(t, l, RefreshRevoked)
	})

	t.Run("error", func(t *testing.T) {
		t.Parallel()

		env, l := newTestEnv(t), &refreshLog{}
		env.up.onRefresh = l.note
		env.expireToken(t)
		env.fake.tokenError = "server_error"

		_, _ = env.people(t).Get(context.Background(), "people/c1")

		wantResults(t, l, RefreshError)
	})

	t.Run("shutting_down", func(t *testing.T) {
		t.Parallel()

		draining := make(chan struct{})
		close(draining)

		env, l := newDrainingTestEnv(t, draining), &refreshLog{}
		env.up.onRefresh = l.note
		env.expireToken(t)

		_, _ = env.people(t).Get(context.Background(), "people/c1")

		wantResults(t, l, RefreshShuttingDown)
	})

	t.Run("valid token, no refresh", func(t *testing.T) {
		t.Parallel()

		env, l := newTestEnv(t), &refreshLog{}
		env.up.onRefresh = l.note

		if _, err := env.people(t).Get(context.Background(), "people/c1"); err != nil {
			t.Fatalf("Get: %v", err)
		}

		wantResults(t, l)
	})
}
