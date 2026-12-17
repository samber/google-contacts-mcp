package jobs

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/samber/google-contacts-mcp/internal/store"
)

// recorderLog is a Recorder that keeps what it receives.
type recorderLog struct {
	runs   map[string]int
	purged map[string]int
}

func newRecorderLog() *recorderLog {
	return &recorderLog{runs: map[string]int{}, purged: map[string]int{}}
}

func (r *recorderLog) JobRun(job, result string) { r.runs[job+"/"+result]++ }
func (r *recorderLog) Purged(kind string, n int) { r.purged[kind] += n }
func (*recorderLog) Census(store.Census)         {}

func TestPurge_RecordsRunAndPurgedRows(t *testing.T) {
	t.Parallel()

	f := newFixture(t, newFakeRevoke(t, http.StatusOK))
	rec := newRecorderLog()

	purge(context.Background(), f.st, f.auth, f.up, inactiveClock(), rec)

	if rec.runs["purge/ok"] != 1 {
		t.Errorf("runs = %v, want one purge/ok", rec.runs)
	}

	if rec.purged["user"] != 2 || rec.purged["client"] != 1 {
		t.Errorf("purged = %v, want 2 users and 1 client", rec.purged)
	}
}

func TestPurge_ActiveUsersRecordNothingPurged(t *testing.T) {
	t.Parallel()

	f := newFixture(t, newFakeRevoke(t, http.StatusOK))
	rec := newRecorderLog()

	purge(context.Background(), f.st, f.auth, f.up, time.Now, rec)

	if rec.runs["purge/ok"] != 1 || len(rec.purged) != 0 {
		t.Errorf("runs = %v, purged = %v; want one ok run and no purged row", rec.runs, rec.purged)
	}
}

func TestRunCleanup_RecordsRun(t *testing.T) {
	t.Parallel()

	f := newFixture(t, newFakeRevoke(t, http.StatusOK))
	rec := newRecorderLog()

	runCleanup(context.Background(), f.auth, time.Now, rec)

	if rec.runs["cleanup/ok"] != 1 {
		t.Errorf("runs = %v, want one cleanup/ok", rec.runs)
	}
}

func TestRunCleanup_CanceledRunNotCounted(t *testing.T) {
	t.Parallel()

	f := newFixture(t, newFakeRevoke(t, http.StatusOK))
	rec := newRecorderLog()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	runCleanup(ctx, f.auth, time.Now, rec)

	if rec.runs["cleanup/error"] != 0 {
		t.Errorf("runs = %v, want a canceled run not counted as an error", rec.runs)
	}
}
