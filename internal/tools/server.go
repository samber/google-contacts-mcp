// Package tools serves the MCP endpoint: the contact tools, their per-call
// middleware (user, rate limit, write lock, error mapping) and the bearer
// check in front of the stateless Streamable HTTP handler.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/google-contacts-mcp/internal/contacts"
	"github.com/samber/google-contacts-mcp/internal/limits"
	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/obs"
)

const (
	// serverName is the MCP implementation name advertised to clients.
	serverName = "google-contacts-mcp"
	// serverInstructions frames every tool for the client model: "contacts"
	// means the user's own address book, and the tools never send messages.
	serverInstructions = "Manages the user's personal address book stored in Google Contacts (people they know). " +
		"Does not send messages. Find a contact with search_contacts, then pass its resource_name (people/c123) " +
		"to get, update, delete or group tools. Groups are Google Contacts labels. get_contacts, create_contacts and " +
		"delete_contacts take lists of up to 100: send them in one call, not one call per contact."
	// Protocol versions served (spec §5.2). The two legacy ones keep clients
	// that open with initialize working (go-sdk PR #1345).
	protocolVersion20260728 = "2026-07-28"
	protocolVersion20251125 = "2025-11-25"
	protocolVersion20250618 = "2025-06-18"
	// methodSubscriptionsListen is the JSON-RPC method of a notification
	// stream (protocol 2026-07-28). Its handler returns only when its context
	// ends, so its HTTP request stays open until the client leaves.
	methodSubscriptionsListen = "subscriptions/listen"
	// methodToolsCall is the MCP method of a tool call.
	methodToolsCall = "tools/call"
)

// Tool error messages returned to the assistant (spec §8.2). They never carry
// tool arguments or results, since tool errors are logged at info.
const (
	msgContactNotFound = "contact not found"
	msgGroupNotFound   = "group not found"
	msgUpstreamAuth    = "Google access was revoked; reconnect this connector"
	msgNoUser          = "internal error: no authenticated user"
	msgInvalidArgument = "invalid argument"
	// msgUnreachable covers timeouts, refused connections and DNS failures.
	// After a timeout or a dropped connection Google may already have applied
	// a write, so callers must re-read before retrying one.
	msgUnreachable = "Google is unreachable, retry later"
	// msgCanceled answers a call the client canceled; it rarely reaches the
	// client, which stopped waiting.
	msgCanceled = "canceled"
	// msgInternal replaces any error whose text was not built to be shown;
	// the middleware logs the real cause.
	msgInternal = "internal error"
)

// Log messages of a finished call: msgToolCallLog is the one line each tool
// call writes, msgHandlerPanicLog the line of a panic that handle recovered
// after runTool returned.
const (
	msgToolCallLog     = "tool call"
	msgHandlerPanicLog = "tools: tool call handler panicked"
	// msgItemFailureLog is the line of one failed item of a batch.
	msgItemFailureLog = "tool item failed"
)

// Tool call statuses, in logs and in the tool_calls metric.
const (
	statusOK          = "ok"
	statusError       = "error"
	statusRateLimited = "rate_limited"
	statusCanceled    = "canceled"
)

// keyErrorClass is the log key of a failed call's error class: one of the
// errorClass* labels, never the raw error text, which may quote data.
const keyErrorClass = "error_class"

// keyTool is the log key naming the called tool.
const keyTool = "tool"

// Error classes of failed calls, in logs only.
const (
	// errorClassPanic is the error class of a call whose tool panicked.
	errorClassPanic = "panic"
	// errorClassInternal is an error whose text was not built for the assistant.
	errorClassInternal = "internal"
	// errorClassUnreachable is a Google that did not answer.
	errorClassUnreachable = "unreachable"
	// errorClassUpstreamStatus is Google answering with an unexpected status
	// (the status is on the line as google_status).
	errorClassUpstreamStatus = "upstream_status"
	// The classes below are expected outcomes, logged at info: the client got a
	// message telling it what to change, and nothing is wrong on the server.
	errorClassNotFound        = "not_found"
	errorClassInvalidArgument = "invalid_argument"
	errorClassUpstreamAuth    = "upstream_auth"
	errorClassRateLimited     = "rate_limited"
	errorClassConflict        = "conflict"
	errorClassGroup           = "group_error"
	errorClassCanceled        = "canceled"
	// errorClassClient labels an error built with a message and nothing else.
	errorClassClient = "client_error"
)

// expectedClasses are the classes of failures that need no action on the
// server. A failure of any other class logs at warn, or at error with its cause.
var expectedClasses = map[string]struct{}{
	errorClassNotFound: {}, errorClassInvalidArgument: {}, errorClassUpstreamAuth: {}, errorClassRateLimited: {},
	errorClassConflict: {}, errorClassGroup: {}, errorClassCanceled: {}, errorClassClient: {},
}

// Log keys of a failed call besides keyErrorClass: the Go type of the
// underlying panic value (bounded by the code, never data), and a panic's
// stack trace (code locations only).
const (
	keyErrorType = "error_type"
	keyStack     = "stack"
)

// Rate-limit kinds of the rate_limited metric: the local read and write
// buckets, and Google's own 429.
const (
	rateKindRead   = "read"
	rateKindWrite  = "write"
	rateKindGoogle = "google"
)

// PeopleFactory returns a People API client acting as one user;
// *google.Upstream implements it.
type PeopleFactory interface {
	People(ctx context.Context, userID string) (contacts.People, error)
}

// UserToucher records user activity; *store.Store implements it.
type UserToucher interface {
	TouchUser(ctx context.Context, id string) error
}

// Deps are the collaborators of the MCP endpoint.
type Deps struct {
	People  PeopleFactory
	Store   UserToucher
	Limiter *limits.Limiter
	// MaxInFlightRequests caps the MCP requests running at once, long-lived
	// streams included; zero or less means no cap.
	MaxInFlightRequests int
	// MaxInFlightStreams caps the subscriptions/listen streams open at once
	// across all users. Zero (nullable) means no server-wide cap; the
	// per-account cap always applies.
	MaxInFlightStreams int
	// MaxStreamLifetime ends a subscriptions/listen stream this long after it
	// opened, so a client that never leaves cannot hold a slot for ever. Zero
	// (nullable) means no bound.
	MaxStreamLifetime time.Duration
	// Verifier checks bearer tokens; (*mcpauth.Server).Verifier() in
	// production, whose user id mcpauth.UserID reads in each call.
	Verifier auth.TokenVerifier
	// ResourceMetadataURL goes into the WWW-Authenticate header of 401
	// answers; (*mcpauth.Server).ResourceMetadataURL() in production.
	ResourceMetadataURL string
	// Version is the server version advertised to clients.
	Version string
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// Metrics records tool calls and rate-limit refusals; nil disables them.
	Metrics *obs.Metrics
	// Draining closes when the server starts shutting down: every
	// subscriptions/listen stream then ends, so the HTTP drain does not wait
	// on it, while tool calls run on. Nil (nullable) keeps a stream open
	// until its client leaves.
	Draining <-chan struct{}
}

func (d Deps) logger() *slog.Logger {
	if d.Logger == nil {
		return slog.Default()
	}

	return d.Logger
}

// NewServer builds the MCP server with every contact tool registered.
func NewServer(deps Deps) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: deps.Version, Icons: serverIcons()}, &mcp.ServerOptions{
		Logger:       deps.logger(),
		Instructions: serverInstructions,
		// Advertise tools.listChanged explicitly so it holds even if the tool
		// set becomes dynamic or empty. This replaces the SDK default, which
		// advertises the deprecated MCP logging capability; the server logs
		// through slog only and never emits MCP log notifications.
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: true},
		},
		SupportedProtocolVersions: []string{
			protocolVersion20260728,
			protocolVersion20251125,
			protocolVersion20250618,
		},
	})
	srv.AddReceivingMiddleware(limitStreams(deps), endListenWhenDraining(deps.Draining), logRejectedInput(deps))
	registerTools(srv, deps)

	return srv
}

// endListenWhenDraining returns a middleware ending every
// subscriptions/listen call once draining is closed: go-sdk then answers it
// with its graceful end result and the HTTP request completes. Other methods
// pass through untouched.
func endListenWhenDraining(draining <-chan struct{}) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodSubscriptionsListen || draining == nil {
				return next(ctx, method, req)
			}

			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			go func() {
				select {
				case <-draining:
					cancel()
				case <-ctx.Done():
				}
			}()

			return next(ctx, method, req)
		}
	}
}

// handledKey carries, from logRejectedInput down to handle, a flag that handle
// sets once a tool call reaches it.
type handledKey struct{}

// logRejectedInput logs the tool calls that go-sdk refuses on the input schema
// (an array over its maxItems, a wrong type, a missing field). Those answer
// the client with an error result without ever reaching handle, so handle's
// call line never sees them. The line holds the tool and fixed labels only: the
// schema error may quote the arguments, so its text is never logged.
func logRejectedInput(deps Deps) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodToolsCall {
				return next(ctx, method, req)
			}

			var reached atomic.Bool

			res, err := next(context.WithValue(ctx, handledKey{}, &reached), method, req)

			if out, ok := res.(*mcp.CallToolResult); ok && err == nil && out != nil && out.IsError && !reached.Load() {
				call, _ := req.(*mcp.CallToolRequest)
				deps.logger().LogAttrs(ctx, slog.LevelInfo, msgInputRejectedLog,
					slog.String(keyTool, toolName(call)),
					slog.String(keyErrorClass, errorClassInvalidArgument))
			}

			return res, err
		}
	}
}

// markHandled tells logRejectedInput that the call reached its tool body.
func markHandled(ctx context.Context) {
	if reached, ok := ctx.Value(handledKey{}).(*atomic.Bool); ok {
		reached.Store(true)
	}
}

// NewHandler returns the /mcp handler: bearer check, then a stateless
// Streamable HTTP handler sharing one server across requests, which serves
// POST only.
func NewHandler(deps Deps) http.Handler {
	srv := NewServer(deps)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless: true,
		Logger:    deps.logger(),
		// Far below go-sdk's 4 MiB default: see maxRequestBodyBytes.
		MaxRequestBodyBytes: maxRequestBodyBytes,
	})

	bearer := auth.RequireBearerToken(deps.Verifier, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: deps.ResourceMetadataURL,
	})(refuseBatches(deps.Metrics, withRequestContext(h)))

	// Outermost, so a flood of unauthenticated requests counts against the
	// cap too.
	return limitInFlight(deps.MaxInFlightRequests, deps.Metrics, bearer)
}

// requestCtxKey is the context key holding the HTTP request context of a call.
type requestCtxKey struct{}

// withRequestContext stores the HTTP request context in the request's own
// values. go-sdk detaches tool handler contexts from the request's
// cancellation (it only keeps the values), so without this a tool call would
// keep running after the server started shutting down or the client hung up.
func withRequestContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestCtxKey{}, r.Context())))
	})
}

// callContext returns ctx, also canceled when the HTTP request carrying the
// call ends: the server shuts down (its base context is canceled) or the
// client disconnects. The call then ends as canceled. The returned cancel
// must be called.
func callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)

	httpCtx, ok := ctx.Value(requestCtxKey{}).(context.Context)
	if !ok {
		return ctx, cancel
	}

	stop := context.AfterFunc(httpCtx, cancel)

	return ctx, func() {
		stop()
		cancel()
	}
}

// toolFunc is a tool body: it runs with the caller's People client once the
// middleware has admitted the call.
type toolFunc[In, Out any] func(ctx context.Context, p contacts.People, in In) (out Out, err error)

// handle wraps a tool body with the per-call middleware, in order: resolve
// the user, touch it, take a rate-limit token, take the write lock for
// writes, run, then map errors to assistant-facing messages. Every call ends
// with one log line and one metric sample.
func handle[In, Out any](deps Deps, write bool, fn toolFunc[In, Out]) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (res *mcp.CallToolResult, out Out, err error) {
		// runTool recovers a panic in the call itself; this recover covers
		// the call log, the metrics and the error mapping after it.
		defer func() {
			if r := recover(); r != nil {
				var zero Out

				res, out, err = nil, zero, deps.recoverHandler(ctx, toolName(req), r)
			}
		}()

		markHandled(ctx)

		ctx, cancel := callContext(ctx)
		defer cancel()

		start := time.Now()
		ctx, googleStatus := obs.WithCallRecorder(ctx)
		userID, _ := mcpauth.UserID(ctx)
		res, out, err = runTool(ctx, deps, userID, write, fn, in)
		deps.finishCall(ctx, callRecord{
			tool:         toolName(req),
			userID:       userID,
			duration:     time.Since(start),
			googleStatus: googleStatus(),
			args:         in,
			out:          out,
			err:          err,
		})

		if err != nil {
			var zero Out
			return nil, zero, publicError(err)
		}

		return res, out, nil
	}
}

// recoverHandler answers a call whose handler panicked after runTool returned:
// in the call log, the metrics or the error mapping. go-sdk runs handlers in
// goroutines without a recover, so the panic would otherwise crash the server
// for every user. Only the panic's type and stack are logged, never its value,
// which could embed arguments or results.
func (d Deps) recoverHandler(ctx context.Context, tool string, r any) error {
	d.logHandlerPanic(ctx, tool, r)

	return &toolError{msg: msgInternal}
}

// logHandlerPanic logs a panic recovered in handle. The logger may be what
// panicked: a panic while logging is dropped, as nothing is left to report it.
func (d Deps) logHandlerPanic(ctx context.Context, tool string, r any) {
	defer func() { _ = recover() }()

	d.logger().ErrorContext(ctx, msgHandlerPanicLog, slog.String("tool", tool),
		slog.String("panic_type", fmt.Sprintf("%T", r)), slog.String("stack", string(debug.Stack())))
}

// runTool is the body of handle. Its errors are mapped by mapError but may
// still carry an internal cause and a stack, which handle logs and strips.
//
// A panicking tool becomes msgInternal. go-sdk runs handlers on its own
// goroutine and never recovers, so without this one nil dereference in any
// tool would crash the instance for every user. The recover is deferred
// first, so it runs last: the write lock is already released when it runs.
func runTool[In, Out any](ctx context.Context, deps Deps, userID string, write bool, fn toolFunc[In, Out], in In) (res *mcp.CallToolResult, out Out, err error) {
	defer func() {
		if r := recover(); r != nil {
			var zero Out

			// Only the value's type is kept: its text may quote arguments
			// or results.
			res, out, err = nil, zero, &toolError{
				msg:     msgInternal,
				cause:   errPanic,
				class:   errorClassPanic,
				errType: fmt.Sprintf("%T", r),
				stack:   string(debug.Stack()),
			}
		}
	}()

	var zero Out
	if userID == "" {
		// Unreachable behind RequireBearerToken with our verifier.
		return nil, zero, &toolError{msg: msgNoUser, cause: errNoUser}
	}

	if err := deps.Store.TouchUser(ctx, userID); err != nil {
		// last_seen only drives retention; a failed update must not
		// block the user's call.
		deps.logger().WarnContext(ctx, "tools: touch user", slog.Any("error", err))
	}
	// Rate limit before the write lock, so a refused write never waits.
	if allowed, retry := deps.Limiter.Allow(userID, write); !allowed {
		kind := rateKindRead
		if write {
			kind = rateKindWrite
		}

		return nil, zero, &toolError{msg: contacts.RateLimitedError{RetryAfter: retry}.Error(), rateKind: kind}
	}

	if write {
		unlock := deps.Limiter.WriteLock(userID)
		defer unlock()
	}

	p, err := deps.People.People(ctx, userID)
	if err != nil {
		return nil, zero, mapError(err, msgContactNotFound)
	}

	out, err = fn(ctx, p, in)
	if err != nil {
		return nil, zero, mapError(err, msgContactNotFound)
	}

	// Clients such as claude.ai hand only `content` to the model and drop
	// `structuredContent`, so the serialized output must travel in a text
	// block too (MCP 2025-06-18: a tool returning structured content SHOULD
	// also return its serialized JSON in a TextContent block). Setting
	// Content here keeps the result independent of the SDK's default
	// fallback, which only applies while Content is nil.
	data, err := json.Marshal(out)
	if err != nil {
		return nil, zero, &toolError{msg: msgInternal, cause: err}
	}

	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, out, nil
}

// errNoUser is the logged cause of a call that reached a tool without an
// authenticated user.
var errNoUser = errors.New("tools: call without authenticated user")

// errPanic is the logged cause of a call whose tool panicked; the panic value
// itself is never logged, its text may quote arguments or results.
var errPanic = errors.New("tools: tool panicked")

// callRecord is everything logged about one finished tool call.
type callRecord struct {
	tool, userID string
	duration     time.Duration
	googleStatus int
	args, out    any
	err          error
}

// finishCall logs the call and records its metrics. The info line holds
// only metadata; arguments and results, which are personal data, are added
// only when the logger is enabled at debug (spec §12).
func (d Deps) finishCall(ctx context.Context, rec callRecord) {
	log := d.logger()
	status, count := statusOK, resultCount(rec.out)

	var te *toolError

	isToolError := errors.As(rec.err, &te)
	switch {
	case isToolError && te.rateKind != "":
		status, count = statusRateLimited, 0

		d.Metrics.RateLimited(te.rateKind)
	case isToolError && te.canceled:
		status, count = statusCanceled, 0
	case rec.err != nil:
		status, count = statusError, 0
	}

	if isToolError && te.cause != nil {
		d.logCause(ctx, rec, te)
	}

	attrs := []slog.Attr{
		slog.String("tool", rec.tool),
		slog.String("user_id", rec.userID),
		slog.Int64("duration_ms", rec.duration.Milliseconds()),
		slog.String("status", status),
		slog.Int("google_status", rec.googleStatus),
		slog.Int("result_count", count),
	}
	if log.Enabled(ctx, slog.LevelDebug) {
		attrs = append(attrs, slog.Any("args", rec.args))
		if rec.err != nil {
			attrs = append(attrs, slog.String("error", publicError(rec.err).Error()))
		} else {
			attrs = append(attrs, slog.Any("result", rec.out))
		}
	}

	level, failure := callFailure(rec.err)
	attrs = append(attrs, failure...)

	log.LogAttrs(ctx, level, msgToolCallLog, attrs...)
	d.Metrics.ToolCall(rec.tool, status, rec.duration)

	if out, ok := rec.out.(BatchOutput); ok {
		for _, it := range out.Results {
			d.Metrics.BatchItem(rec.tool, it.Status)
		}
	}
}

// logCause logs the internal cause of a failed call on its own line. The cause
// comes from our code or Google's status, never from the tool arguments or a
// token. An unreachable Google is an outage to watch, not a bug in this server.
func (d Deps) logCause(ctx context.Context, rec callRecord, te *toolError) {
	level := slog.LevelError
	if te.unreachable {
		level = slog.LevelWarn
	}

	d.logger().LogAttrs(ctx, level, "tool call failed", failureAttrs(rec, te)...)
}

// callFailure is the level of a call's log line and the attributes saying why it
// failed: none for a success; the error class for every failure, with the Go
// type of an error that is not a toolError. Never the text of an error.
func callFailure(err error) (slog.Level, []slog.Attr) {
	if err == nil {
		return slog.LevelInfo, nil
	}

	te, ok := errors.AsType[*toolError](err)
	if !ok {
		return slog.LevelError, []slog.Attr{slog.String(keyErrorClass, errorClassInternal), slog.String(keyErrorType, fmt.Sprintf("%T", err))}
	}

	return te.level(), []slog.Attr{slog.String(keyErrorClass, te.logClass())}
}

// failureAttrs are the attributes of a failed call's cause line: the tool,
// the user and the cause, then the error class, the Go type of the panic value
// and the stack when set.
func failureAttrs(rec callRecord, te *toolError) []slog.Attr {
	attrs := []slog.Attr{
		slog.String("tool", rec.tool),
		slog.String("user_id", rec.userID),
		slog.Any("error", te.cause),
	}

	if te.class != "" {
		attrs = append(attrs, slog.String(keyErrorClass, te.class))
	}

	if te.errType != "" {
		attrs = append(attrs, slog.String(keyErrorType, te.errType))
	}

	if te.stack != "" {
		attrs = append(attrs, slog.String(keyStack, te.stack))
	}

	return attrs
}

// toolName is the called tool's name, "" when the SDK gives no request.
func toolName(req *mcp.CallToolRequest) string {
	if req == nil || req.Params == nil {
		return ""
	}

	return req.Params.Name
}

// resultCounter is implemented by tool outputs that report how many contacts
// or groups they return.
type resultCounter interface{ resultCount() int }

// resultCount is the number of contacts or groups in a tool output, 0 for
// outputs that return none.
func resultCount(out any) int {
	if rc, ok := out.(resultCounter); ok {
		return rc.resultCount()
	}

	return 0
}

// toolError is an error whose message is final and safe for the assistant.
type toolError struct {
	msg string
	// cause is the internal error behind msgInternal: logged, never shown.
	cause error
	// class labels a failure by kind in logs (errorClass*); set for a panic.
	class string
	// errType is the Go type of a panic value.
	errType string
	// stack is a panic's stack trace.
	stack string
	// rateKind is set when a rate limit refused the call.
	rateKind string
	// unreachable marks a call that got no answer from Google.
	unreachable bool
	// canceled marks a call whose context the client canceled.
	canceled bool
}

func (e *toolError) Error() string { return e.msg }

// logClass is the class a failure is logged under: the class set where the
// error was built, else one derived from its flags, so no failure goes to the
// log without one.
func (e *toolError) logClass() string {
	switch {
	case e.class != "":
		return e.class
	case e.rateKind != "":
		return errorClassRateLimited
	case e.canceled:
		return errorClassCanceled
	case e.unreachable:
		return errorClassUnreachable
	case e.cause != nil:
		return errorClassInternal
	}

	return errorClassClient
}

// level is the log level of the call line of a failure: info for an expected
// outcome, warn when Google is unreachable or answered unexpectedly, error for
// an internal failure.
func (e *toolError) level() slog.Level {
	class := e.logClass()

	switch {
	case e.unreachable:
		return slog.LevelWarn
	case class == errorClassInternal || class == errorClassPanic:
		return slog.LevelError
	}

	if _, expected := expectedClasses[class]; expected {
		return slog.LevelInfo
	}

	return slog.LevelWarn
}

func newToolError(msg string) error { return &toolError{msg: msg} }

// publicError is err as the assistant sees it: a toolError without its
// cause, or err itself.
func publicError(err error) error {
	if te, ok := errors.AsType[*toolError](err); ok {
		return newToolError(te.msg)
	}

	return err
}

// publicSentinels are the contacts errors whose own text is written for the
// assistant and shown as is.
var publicSentinels = []error{
	contacts.ErrConflict, contacts.ErrIncompleteAnswer, contacts.ErrSystemGroup, contacts.ErrGroupNameTaken,
}

// isPublicSentinel reports whether err is one of publicSentinels.
func isPublicSentinel(err error) bool {
	return slices.ContainsFunc(publicSentinels, func(s error) bool { return errors.Is(err, s) })
}

// publicSentinelText is the text of the first of publicSentinels that err is.
func publicSentinelText(err error) string {
	for _, s := range publicSentinels {
		if errors.Is(err, s) {
			return s.Error()
		}
	}

	return msgInternal
}

// mapError turns a contacts or People error into the message the assistant
// sees. notFound is the wording for a bare contacts.ErrNotFound. Errors whose
// text was not built for the assistant become msgInternal, keeping the
// original as cause for the log.
func mapError(err error, notFound string) error {
	var (
		te *toolError
		rl contacts.RateLimitedError
		us contacts.UpstreamStatusError
		ge contacts.GroupError
		ue contacts.UnreachableError
	)
	switch {
	case errors.As(err, &te):
		return te
	case errors.Is(err, context.Canceled):
		return &toolError{msg: msgCanceled, canceled: true, class: errorClassCanceled}
	case errors.As(err, &ue):
		return &toolError{msg: msgUnreachable, cause: ue, unreachable: true, class: errorClassUnreachable}
	case errors.As(err, &rl):
		return &toolError{msg: rl.Error(), rateKind: rateKindGoogle, class: errorClassRateLimited}
	case errors.Is(err, contacts.ErrUpstreamAuth):
		return &toolError{msg: msgUpstreamAuth, class: errorClassUpstreamAuth}
	case isPublicSentinel(err):
		return &toolError{msg: publicSentinelText(err), class: errorClassConflict}
	case errors.Is(err, contacts.ErrNotFound):
		return &toolError{msg: notFound, class: errorClassNotFound}
	case errors.Is(err, contacts.ErrInvalidArgument):
		return &toolError{msg: msgInvalidArgument, class: errorClassInvalidArgument}
	case errors.As(err, &us):
		// Op name and HTTP status only.
		return &toolError{msg: us.Error(), class: errorClassUpstreamStatus}
	case errors.As(err, &ge):
		// Names only the group the caller gave.
		return &toolError{msg: ge.Error(), class: errorClassGroup}
	}

	return &toolError{msg: msgInternal, cause: err, class: errorClassInternal}
}
