package tools

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/obs"
)

const (
	// maxStreamsPerUser caps the listen streams one account holds open: a
	// client needs one, and a few more cover reconnects and several devices.
	maxStreamsPerUser = 5
	// reasonServerCap and reasonUserCap are the fixed `reason` labels of a refusal.
	reasonServerCap = obs.StreamServerCap
	reasonUserCap   = obs.StreamUserCap
	// msgStreamsServerFull answers a stream refused by --max-in-flight-streams.
	msgStreamsServerFull = "too many open streams, retry later"
	// msgStreamsUserFull answers a stream refused by the per-account cap.
	msgStreamsUserFull = "too many open streams for this account: close one first"
	// codeStreamRefused is a JSON-RPC server error (the -32000 range is
	// reserved for implementation-defined errors).
	codeStreamRefused = -32000
	// logStreamRefused is the message of the line logged for each refusal.
	logStreamRefused = "stream refused"
)

// streamRegistry counts the open listen streams, in total and per user.
type streamRegistry struct {
	mu      sync.Mutex
	total   int
	perUser map[string]int
}

func newStreamRegistry() *streamRegistry {
	return &streamRegistry{perUser: map[string]int{}}
}

// acquire reserves a stream for userID. It returns a release func, or a
// reason (reasonServerCap or reasonUserCap) when a cap is reached. A
// serverCap of zero or less disables the server-wide cap.
func (r *streamRegistry) acquire(userID string, serverCap, userCap int) (release func(), reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if serverCap > 0 && r.total >= serverCap {
		return nil, reasonServerCap
	}

	if r.perUser[userID] >= userCap {
		return nil, reasonUserCap
	}

	r.total++
	r.perUser[userID]++

	var once sync.Once

	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.total--

			if r.perUser[userID]--; r.perUser[userID] <= 0 {
				delete(r.perUser, userID)
			}
		})
	}, ""
}

// limitStreams returns a middleware bounding subscriptions/listen calls: at
// most deps.MaxInFlightStreams in all and maxStreamsPerUser per account, each
// ended after deps.MaxStreamLifetime. A zero value disables its bound (the
// per-user cap always applies). Other methods pass through untouched.
//
// A call over a cap gets a JSON-RPC error and one log line holding the
// reason and the internal user id. An admitted call holds its slot until the
// handler returns, whatever the cause: lifetime, shutdown or client gone. The
// lifetime ends the call the way shutdown does, by canceling its context, so
// go-sdk answers with its graceful end result.
func limitStreams(deps Deps) mcp.Middleware {
	registry := newStreamRegistry()
	log := deps.logger()

	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodSubscriptionsListen {
				return next(ctx, method, req)
			}

			userID, _ := mcpauth.UserID(ctx)

			release, reason := registry.acquire(userID, deps.MaxInFlightStreams, maxStreamsPerUser)
			if reason != "" {
				deps.Metrics.StreamRefused(reason)
				log.LogAttrs(ctx, slog.LevelInfo, logStreamRefused, slog.String("reason", reason), slog.String("user_id", userID))

				msg := msgStreamsUserFull
				if reason == reasonServerCap {
					msg = msgStreamsServerFull
				}

				return nil, &jsonrpc.Error{Code: codeStreamRefused, Message: msg}
			}

			deps.Metrics.StreamStarted()

			defer func() {
				release()
				deps.Metrics.StreamFinished()
			}()

			if deps.MaxStreamLifetime > 0 {
				var cancel context.CancelFunc

				ctx, cancel = context.WithCancel(ctx)
				defer cancel()

				timer := time.AfterFunc(deps.MaxStreamLifetime, func() {
					deps.Metrics.StreamExpired()
					cancel()
				})
				defer timer.Stop()
			}

			return next(ctx, method, req)
		}
	}
}
