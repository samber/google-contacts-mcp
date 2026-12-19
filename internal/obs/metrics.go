// Package obs holds the Prometheus metrics of the server and the per-call
// recorder that carries the last Google HTTP status of a tool call to its log
// line. Metric labels never carry user or client identifiers (spec §12).
package obs

import (
	"context"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
)

const (
	// namespace prefixes every metric name, so they group under one prefix
	// in a shared Prometheus; each MCP server uses <product>_mcp.
	namespace = "google_contacts_mcp"

	// Label names; spec §12 forbids any user or client label.
	labelTool   = "tool"
	labelStatus = "status"
	labelMethod = "method"
	labelCode   = "code"
	labelKind   = "kind"
	labelResult = "result"
	labelReason = "reason"
	labelJob    = "task"

	// StreamServerCap is the reason of a listen stream refused because the
	// server-wide cap was reached.
	StreamServerCap = "server_cap"
	// StreamUserCap is the reason of a listen stream refused because the
	// account already holds its maximum.
	StreamUserCap = "user_cap"
)

// Values of the result label of health_checks_total: the database probe's
// state (ok, locked, timeout, error) or unauthorized for a request without the
// health credentials. The web package owns the strings; the command's tests
// keep them equal to this list.
const (
	HealthOK           = "ok"
	HealthLocked       = "locked"
	HealthTimeout      = "timeout"
	HealthError        = "error"
	HealthUnauthorized = "unauthorized"
)

// HealthResults lists the values of the result label of health_checks_total.
var HealthResults = []string{HealthOK, HealthLocked, HealthTimeout, HealthError, HealthUnauthorized}

// Metrics records tool calls, Google API calls, rate-limit rejections and
// the authorization server's outcomes (Auth). Every method is a no-op on a
// nil *Metrics, so metrics stay optional for callers.
type Metrics struct {
	toolCalls        *prometheus.CounterVec
	toolDuration     *prometheus.HistogramVec
	googleCalls      *prometheus.CounterVec
	googleDuration   *prometheus.HistogramVec
	rateLimited      *prometheus.CounterVec
	grants           *prometheus.CounterVec
	clientAuth       *prometheus.CounterVec
	keySetFetches    *prometheus.CounterVec
	documentsRefused *prometheus.CounterVec
	inFlight         prometheus.Gauge
	inFlightMax      prometheus.Gauge
	inFlightRefused  prometheus.Counter

	batchRefused    prometheus.Counter
	streams         prometheus.Gauge
	streamsRefused  *prometheus.CounterVec
	streamsExpired  prometheus.Counter
	healthChecks    *prometheus.CounterVec
	jobRuns         *prometheus.CounterVec
	purged          *prometheus.CounterVec
	googleRefreshes *prometheus.CounterVec
	batchItems      *prometheus.CounterVec

	// stats are the gauges the census job refreshes from the database.
	stats *stats
}

// NewMetrics creates the metrics and registers them on reg. It panics when a
// metric is already registered on reg, which only a wiring bug can cause.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		stats: newStats(),
		toolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "tool_calls_total",
			Help:      "MCP tool calls by tool and status (ok, error, rate_limited).",
		}, []string{labelTool, labelStatus}),
		toolDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "tool_call_duration_seconds",
			Help:      "MCP tool call latency by tool.",
			// Default buckets (5 ms to 10 s) cover one to a few People API
			// round trips.
			Buckets: prometheus.DefBuckets,
		}, []string{labelTool}),
		googleCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "google_calls_total",
			Help:      "People API calls by method and HTTP status code (0 when no response was received).",
		}, []string{labelMethod, labelCode}),
		googleDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "google_call_duration_seconds",
			Help:      "People API call latency by method.",
			// Default buckets (5 ms to 10 s) match single Google round trips.
			Buckets: prometheus.DefBuckets,
		}, []string{labelMethod}),
		rateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "rate_limited_total",
			Help:      "Tool calls refused by a rate limit, by kind (read, write, google).",
		}, []string{labelKind}),
		grants: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_grants_total",
			Help:      "Access tokens issued to MCP clients, by grant type.",
		}, []string{labelKind}),
		clientAuth: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_client_auth_total",
			Help:      "Client authentications at the token and revocation endpoints, by result.",
		}, []string{labelResult}),
		keySetFetches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_key_set_fetches_total",
			Help:      "Fetches of private_key_jwt clients' key sets (jwks_uri), by result.",
		}, []string{labelResult}),
		batchRefused: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "batch_requests_refused_total",
			Help:      "MCP requests answered 400 because their body was a JSON-RPC batch.",
		}),
		streams: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "streams_in_flight",
			Help:      "subscriptions/listen streams open now, capped by --max-in-flight-streams.",
		}),
		streamsRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "streams_refused_total",
			Help:      "subscriptions/listen streams refused, by reason (server_cap, user_cap).",
		}, []string{labelReason}),
		streamsExpired: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "streams_expired_total",
			Help:      "subscriptions/listen streams ended by --max-stream-lifetime.",
		}),
		documentsRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_documents_refused_total",
			Help:      "Client ID Metadata Documents refused, by reason.",
		}, []string{labelReason}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "requests_in_flight",
			Help:      "MCP requests running now, capped by --max-in-flight-requests.",
		}),
		inFlightMax: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "requests_in_flight_max",
			Help:      "Most MCP requests served at once (--max-in-flight-requests).",
		}),
		healthChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "health_checks_total",
			Help:      "Requests to the health endpoint, by result (ok, locked, timeout, error, unauthorized).",
		}, []string{labelResult}),
		inFlightRefused: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "requests_refused_total",
			Help:      "MCP requests answered 503 because --max-in-flight-requests were already running.",
		}),
		jobRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "job_runs_total",
			Help:      "Background job runs by task (flush, cleanup, purge, census) and result (ok, error).",
		}, []string{labelJob, labelResult}),
		purged: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "purged_total",
			Help:      "Rows removed by the inactivity purge, by kind (user, client).",
		}, []string{labelKind}),
		googleRefreshes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "google_token_refreshes_total",
			Help:      "Google access token refreshes by result (ok, revoked, error, shutting_down).",
		}, []string{labelResult}),
		batchItems: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "batch_items_total",
			Help:      "Items of batched tool calls by tool and item status (found, created, deleted, not_found, error).",
		}, []string{labelTool, labelStatus}),
	}
	reg.MustRegister(m.toolCalls, m.toolDuration, m.googleCalls, m.googleDuration, m.rateLimited,
		m.grants, m.clientAuth, m.keySetFetches, m.documentsRefused,
		m.inFlight, m.inFlightMax, m.inFlightRefused, m.healthChecks, m.jobRuns, m.purged, m.googleRefreshes, m.batchItems,
		m.batchRefused, m.streams, m.streamsRefused, m.streamsExpired)
	reg.MustRegister(m.stats.collectors()...)

	return m
}

// ToolCall records one finished tool call.
func (m *Metrics) ToolCall(tool, status string, d time.Duration) {
	if m == nil {
		return
	}

	m.toolCalls.WithLabelValues(tool, status).Inc()
	m.toolDuration.WithLabelValues(tool).Observe(d.Seconds())
}

// GoogleCall records one People API call; code is 0 without a response.
func (m *Metrics) GoogleCall(method string, code int, d time.Duration) {
	if m == nil {
		return
	}

	m.googleCalls.WithLabelValues(method, strconv.Itoa(code)).Inc()
	m.googleDuration.WithLabelValues(method).Observe(d.Seconds())
}

// RateLimited records one rate-limit refusal.
func (m *Metrics) RateLimited(kind string) {
	if m == nil {
		return
	}

	m.rateLimited.WithLabelValues(kind).Inc()
}

// RequestStarted records one MCP request starting.
func (m *Metrics) RequestStarted() {
	if m == nil {
		return
	}

	m.inFlight.Inc()
}

// RequestFinished records one admitted MCP request ending.
func (m *Metrics) RequestFinished() {
	if m == nil {
		return
	}

	m.inFlight.Dec()
}

// SetMaxInFlight records the configured in-flight cap, so a dashboard can
// show saturation as requests_in_flight / requests_in_flight_max.
func (m *Metrics) SetMaxInFlight(limit int) {
	if m == nil {
		return
	}

	m.inFlightMax.Set(float64(limit))
}

// RequestRefused records one MCP request refused by the in-flight cap.
func (m *Metrics) RequestRefused() {
	if m == nil {
		return
	}

	m.inFlightRefused.Inc()
}

// HealthCheck records one request to the health endpoint, by result.
func (m *Metrics) HealthCheck(result string) {
	if m == nil {
		return
	}

	m.healthChecks.WithLabelValues(result).Inc()
}

// JobRun records one background job run; result is "ok" or "error".
func (m *Metrics) JobRun(job, result string) {
	if m == nil {
		return
	}

	m.jobRuns.WithLabelValues(job, result).Inc()
}

// Purged records n rows of the given kind removed by the purge.
func (m *Metrics) Purged(kind string, n int) {
	if m == nil || n <= 0 {
		return
	}

	m.purged.WithLabelValues(kind).Add(float64(n))
}

// GoogleRefresh records one Google token refresh by result.
func (m *Metrics) GoogleRefresh(result string) {
	if m == nil {
		return
	}

	m.googleRefreshes.WithLabelValues(result).Inc()
}

// BatchItem records the status of one item of a batched tool call.
func (m *Metrics) BatchItem(tool, status string) {
	if m == nil {
		return
	}

	m.batchItems.WithLabelValues(tool, status).Inc()
}

// Auth returns the recorder the shared authorization server reports to,
// mapped onto these metrics. On a nil *Metrics it records nothing.
func (m *Metrics) Auth() mcpauth.Metrics { return authMetrics{m: m} }

// authMetrics is the mcpauth.Metrics view of Metrics. The label values are
// the package's own fixed sets, listed in docs/self-hosting.md.
type authMetrics struct{ m *Metrics }

var _ mcpauth.Metrics = authMetrics{}

// ClientAuth implements mcpauth.Metrics.
func (a authMetrics) ClientAuth(result string) {
	if a.m == nil {
		return
	}

	a.m.clientAuth.WithLabelValues(result).Inc()
}

// KeySetFetch implements mcpauth.Metrics.
func (a authMetrics) KeySetFetch(result string) {
	if a.m == nil {
		return
	}

	a.m.keySetFetches.WithLabelValues(result).Inc()
}

// DocumentRefused implements mcpauth.Metrics.
func (a authMetrics) DocumentRefused(reason string) {
	if a.m == nil {
		return
	}

	a.m.documentsRefused.WithLabelValues(reason).Inc()
}

// Grant implements mcpauth.Metrics; kind is the grant type,
// mcpauth.GrantAuthorizationCode or mcpauth.GrantRefreshToken.
func (a authMetrics) Grant(kind string) {
	if a.m == nil {
		return
	}

	a.m.grants.WithLabelValues(kind).Inc()
}

// GoogleHook returns the People API call hook: it counts the call and
// records its status for the enclosing tool call's log line. It works on a
// nil *Metrics too, so the log line keeps its Google status without metrics.
func (m *Metrics) GoogleHook() func(ctx context.Context, method string, code int, d time.Duration) {
	return func(ctx context.Context, method string, code int, d time.Duration) {
		m.GoogleCall(method, code, d)
		RecordGoogleStatus(ctx, code)
	}
}

// callRecorderKey keys the per-call recorder in a context.
type callRecorderKey struct{}

// callRecorder holds the HTTP status of the last Google call of one tool
// call. Atomic because a tool may call Google from several goroutines.
type callRecorder struct{ status atomic.Int64 }

// WithCallRecorder returns a context that records Google statuses, and a
// function reading the last recorded one (0 when Google was not called).
func WithCallRecorder(ctx context.Context) (context.Context, func() int) {
	rec := &callRecorder{}
	return context.WithValue(ctx, callRecorderKey{}, rec), func() int { return int(rec.status.Load()) }
}

// RecordGoogleStatus stores code as the last Google status of the tool call
// in ctx; it does nothing outside a tool call.
func RecordGoogleStatus(ctx context.Context, code int) {
	if rec, ok := ctx.Value(callRecorderKey{}).(*callRecorder); ok {
		rec.status.Store(int64(code))
	}
}

// BatchRefused records one request refused because its body was a JSON-RPC batch.
func (m *Metrics) BatchRefused() {
	if m == nil {
		return
	}

	m.batchRefused.Inc()
}

// StreamStarted records one subscriptions/listen stream admitted.
func (m *Metrics) StreamStarted() {
	if m == nil {
		return
	}

	m.streams.Inc()
}

// StreamFinished records one admitted stream ending, whatever the cause.
func (m *Metrics) StreamFinished() {
	if m == nil {
		return
	}

	m.streams.Dec()
}

// StreamRefused records one stream refused; reason is StreamServerCap or StreamUserCap.
func (m *Metrics) StreamRefused(reason string) {
	if m == nil {
		return
	}

	m.streamsRefused.WithLabelValues(reason).Inc()
}

// StreamExpired records one stream ended by the maximum stream lifetime.
func (m *Metrics) StreamExpired() {
	if m == nil {
		return
	}

	m.streamsExpired.Inc()
}
