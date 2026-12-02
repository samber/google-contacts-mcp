package mcpauth

import (
	"database/sql"
	"time"
)

// Store persists the package's own tables, prefixed auth_, on the app's database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// OpenStore wraps the app's database; a nil now selects time.Now.
func OpenStore(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}

	return &Store{db: db, now: now}
}
