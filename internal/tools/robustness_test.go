package tools

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/google-contacts-mcp/internal/contacts"
	"github.com/samber/google-contacts-mcp/internal/limits"
	"github.com/samber/google-contacts-mcp/internal/obs"
)

const (
	// panicSecret must never reach the client or the logs.
	panicSecret = "PANIC-SECRET-VALUE"
	// panicCalls is how many panicking calls the test makes before a good one.
	panicCalls = 3
	// panicCallTimeout fails the test instead of hanging when a panic left
	// the write lock held.
	panicCallTimeout = 5 * time.Second
	// panicReadBudget keeps reads out of the way: the test spends only writes.
	panicReadBudget = 1000
	// panicWriteRate is the per-minute write rate whose burst (limits.New
	// bursts a sixth of the rate) is panicCalls panics plus one good call.
	// Its refill, one token every 2.5 s, is far slower than the test's calls.
	panicWriteRate = (panicCalls + 1) * 6
	// msgRateLimitedPrefix starts the message of a call a rate limit refused.
	msgRateLimitedPrefix = "rate limited"
	// msgToolCallFailedLog is the message of a failed call's cause line.
	msgToolCallFailedLog = "tool call failed"
	// keyTool is the log key and metric label naming the called tool.
	keyTool = "tool"
	// Group names that make panicPeople panic, one per kind of panic value.
	panicWithString = "panic-string"
	panicWithError  = "panic-error"
	panicWithNil    = "panic-nil"
)

type panicTarget struct{ name string }

// panicPeople panics in CreateGroup the way the group name asks; any other
// name creates the group.
type panicPeople struct {
	*fakePeople
}

func (p panicPeople) CreateGroup(ctx context.Context, name string) (contacts.Group, error) {
	switch name {
	case panicWithString:
		panic(panicSecret)
	case panicWithError:
		panic(errors.New(panicSecret))
	case panicWithNil:
		var t *panicTarget

		return contacts.Group{Name: t.name}, nil
	}

	return p.fakePeople.CreateGroup(ctx, name)
}

type panicFactory struct{ people panicPeople }

func (f panicFactory) People(context.Context, string) (contacts.People, error) { return f.people, nil }

func TestHandlerPanicReturnsInternalError(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	buf := &syncBuffer{}

	// panicCalls panics plus one good call spend the whole write budget: the
	// next call is refused only if every panicking call was charged.
	h := newHarness(t, func(d *Deps) {
		d.Logger = slog.New(slog.NewJSONHandler(buf, nil))
		d.Limiter = limits.New(panicReadBudget, panicWriteRate)
		d.Metrics = obs.NewMetrics(reg)

		base, ok := d.People.(*fakeFactory)
		if !ok {
			t.Fatalf("default people factory is %T, want *fakeFactory", d.People)
		}

		d.People = panicFactory{people: panicPeople{fakePeople: base.people}}
	})

	for _, mode := range []string{panicWithString, panicWithError, panicWithNil} {
		res := callWithTimeout(t, h, toolCreateContactGroup, map[string]any{argName: mode})
		if !res.IsError || resultText(res) != msgInternal {
			t.Fatalf("panic %s: result = %q (isError %v), want %q", mode, resultText(res), res.IsError, msgInternal)
		}
	}

	// The server keeps serving, and the write lock was released.
	if res := callWithTimeout(t, h, toolCreateContactGroup, map[string]any{argName: "friends"}); res.IsError {
		t.Fatalf("call after panics = %q, want success", resultText(res))
	}

	res := callWithTimeout(t, h, toolCreateContactGroup, map[string]any{argName: "family"})
	if !res.IsError || !strings.HasPrefix(resultText(res), msgRateLimitedPrefix) {
		t.Fatalf("call over budget = %q, want rate limited: panicking calls must be charged", resultText(res))
	}

	checkPanicLogs(t, buf)

	if got := metricValue(t, reg, "google_contacts_mcp_tool_calls_total", map[string]string{keyTool: toolCreateContactGroup, keyStatus: statusError}); got != panicCalls {
		t.Errorf("tool_calls{error} = %v, want %d", got, panicCalls)
	}
}

// checkPanicLogs requires one ERROR line with a stack per panicking call and
// no trace of the panic value anywhere in the logs.
func checkPanicLogs(t *testing.T, buf *syncBuffer) {
	t.Helper()

	panics := 0

	for _, rec := range buf.lines(t, msgToolCallFailedLog) {
		if rec[keyErrorClass] == errorClassPanic {
			panics++

			if rec["level"] != "ERROR" || rec[keyTool] != toolCreateContactGroup {
				t.Errorf("panic line = %v, want ERROR for %s", rec, toolCreateContactGroup)
			}

			if stack, ok := rec[keyStack].(string); !ok || !strings.Contains(stack, "panicPeople") {
				t.Errorf("panic line has no stack of the tool: %v", rec)
			}
		}
	}

	if panics != panicCalls {
		t.Errorf("panic lines = %d, want %d:\n%s", panics, panicCalls, buf.String())
	}

	if strings.Contains(buf.String(), panicSecret) {
		t.Errorf("logs contain the panic value:\n%s", buf.String())
	}
}

func callWithTimeout(t *testing.T, h *harness, name string, args any) *mcp.CallToolResult {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), panicCallTimeout)
	defer cancel()

	res, err := h.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}

	return res
}

// panickingLogHandler panics with panicSecret on the call log line while
// onCallLog is set and on the handler panic line while onPanicLog is set;
// every other record reaches Handler.
type panickingLogHandler struct {
	slog.Handler

	onCallLog, onPanicLog *atomic.Bool
}

func (p panickingLogHandler) Handle(ctx context.Context, rec slog.Record) error {
	if (rec.Message == msgToolCallLog && p.onCallLog.Load()) || (rec.Message == msgHandlerPanicLog && p.onPanicLog.Load()) {
		panic(panicSecret)
	}

	return p.Handler.Handle(ctx, rec)
}

// TestFinishCallPanicKeepsServing checks that a panic after runTool returned,
// here in the call log line, answers the internal error instead of crashing
// the server: the panic is logged with its type and stack, never its value,
// and a logger that also panics on that line still gets the call answered.
func TestFinishCallPanicKeepsServing(t *testing.T) {
	t.Parallel()

	const tool = "list_contact_groups"

	args := map[string]any{}

	var onCallLog, onPanicLog atomic.Bool

	onCallLog.Store(true)

	buf := &syncBuffer{}
	h := newHarness(t, func(d *Deps) {
		d.Logger = slog.New(panickingLogHandler{Handler: slog.NewJSONHandler(buf, nil), onCallLog: &onCallLog, onPanicLog: &onPanicLog})
	})
	h.fail(tool, args, msgInternal)

	lines := buf.lines(t, msgHandlerPanicLog)
	if len(lines) != 1 {
		t.Fatalf("panic lines = %d, want 1:\n%s", len(lines), buf.String())
	}

	if lines[0]["level"] != slog.LevelError.String() || lines[0]["tool"] != tool || lines[0]["panic_type"] != "string" {
		t.Errorf("panic line = %v, want ERROR for %s with panic_type string", lines[0], tool)
	}

	if stack, ok := lines[0]["stack"].(string); !ok || !strings.Contains(stack, "panickingLogHandler") {
		t.Errorf("panic line has no stack of the panic: %v", lines[0])
	}

	if strings.Contains(buf.String(), panicSecret) {
		t.Errorf("logs contain the panic value:\n%s", buf.String())
	}

	// The recovery survives a logger that panics on its own line too.
	onPanicLog.Store(true)
	h.fail(tool, args, msgInternal)

	onCallLog.Store(false)
	onPanicLog.Store(false)
	h.ok(tool, args, nil)
}
