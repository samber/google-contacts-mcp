package mcpauth

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// minRetryAfter is the smallest wait take reports: Retry-After counts whole
// seconds and 0 would invite an immediate retry.
const minRetryAfter = time.Second

// bucket is a global token bucket shared by every caller.
type bucket struct {
	// mu makes each reserve-then-cancel pair atomic: rate.Limiter's CancelAt
	// only restores a token when no later reservation exists, so two
	// interleaved refusals would leave the bucket in debt.
	mu  sync.Mutex
	lim *rate.Limiter
}

func newBucket(r rate.Limit, burst int) *bucket {
	return &bucket{lim: rate.NewLimiter(r, burst)}
}

// take spends one token at now. When none is available it spends nothing and
// returns how long until one is.
func (b *bucket) take(now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()

	res := b.lim.ReserveN(now, 1)
	if !res.OK() {
		return false, minRetryAfter
	}

	if d := res.DelayFrom(now); d > 0 {
		res.CancelAt(now)

		return false, max(d, minRetryAfter)
	}

	return true, 0
}
