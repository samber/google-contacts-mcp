package store

import (
	"context"
	"testing"
	"time"
)

func TestUserLabel_FollowsSignInAndDeletion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	if _, ok := s.UserLabel("nobody"); ok {
		t.Fatal("unknown id has a label")
	}

	u, err := s.UpsertUser(ctx, "sub-1", " Ada@Example.COM ")
	if err != nil {
		t.Fatal(err)
	}

	if got, ok := s.UserLabel(u.ID); !ok || got != "ada@example.com" {
		t.Fatalf("label = %q, %v", got, ok)
	}

	now := time.Now()
	s.now = func() time.Time { return now }

	if err := s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}

	if _, ok := s.UserLabel(u.ID); !ok {
		t.Fatal("label gone at once: the disconnect log line would lose it")
	}

	now = now.Add(labelGrace + time.Second)

	if _, err := s.UpsertUser(ctx, "sub-2", "b@example.com"); err != nil {
		t.Fatal(err)
	}

	if _, ok := s.UserLabel(u.ID); ok {
		t.Fatal("label of a deleted user kept past the grace period")
	}
}

func TestUserLabel_LoadedAtOpen(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u, err := s.UpsertUser(ctx, "sub-1", "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}

	s.labels = userLabels{m: map[string]labelEntry{}}

	if err := s.loadLabels(ctx); err != nil {
		t.Fatal(err)
	}

	if got, _ := s.UserLabel(u.ID); got != "ada@example.com" {
		t.Fatalf("label = %q", got)
	}
}
