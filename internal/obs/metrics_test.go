package obs

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
)

const (
	// metricPrefix is the required prefix of every metric name.
	metricPrefix = "google_contacts_mcp_"
	// grantsMetric is the full name of the grants counter.
	grantsMetric = metricPrefix + "oauth_grants_total"
)

func exercise(m *Metrics) {
	m.ToolCall("search_contacts", "ok", 30*time.Millisecond)
	m.GoogleCall("search", 200, 20*time.Millisecond)
	m.RateLimited("write")

	auth := m.Auth()
	auth.Grant(mcpauth.GrantAuthorizationCode)
	auth.Grant(mcpauth.GrantRefreshToken)
	auth.Grant(mcpauth.GrantRefreshToken)
	auth.ClientAuth("document_unusable")
	auth.KeySetFetch("stale")
	auth.DocumentRefused("status_404")

	m.RequestStarted()
	m.RequestRefused()
	m.JobRun("purge", "ok")
	m.Purged("user", 2)
	m.GoogleRefresh("revoked")
	m.BatchItem("get_contacts", "found")
	m.BatchRefused()
	m.StreamStarted()
	m.StreamFinished()
	m.StreamRefused(StreamServerCap)
	m.StreamRefused(StreamUserCap)
	m.StreamExpired()
}

func TestMetrics_NoUserLabels(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	exercise(NewMetrics(reg))

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	if len(families) == 0 {
		t.Fatal("no metric gathered")
	}

	allowed := map[string]bool{
		"tool": true, "status": true, "method": true, "code": true, "kind": true, "result": true, "reason": true,
		// task names a background job; "job" is avoided because Prometheus
		// adds its own job label at scrape time.
		"task": true,
	}

	for _, f := range families {
		if !strings.HasPrefix(f.GetName(), metricPrefix) {
			t.Errorf("metric %q lacks prefix %q", f.GetName(), metricPrefix)
		}

		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				name := strings.ToLower(l.GetName())
				if strings.HasPrefix(name, "user") || strings.HasPrefix(name, "client") {
					t.Errorf("metric %q has identifying label %q", f.GetName(), l.GetName())
				}

				if !allowed[l.GetName()] {
					t.Errorf("metric %q has unexpected label %q", f.GetName(), l.GetName())
				}
			}
		}
	}
}

func TestMetrics_Values(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	exercise(m)
	m.GoogleCall("search", 0, time.Millisecond)

	if got := testutil.ToFloat64(m.toolCalls.WithLabelValues("search_contacts", "ok")); got != 1 {
		t.Errorf("tool calls = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.googleCalls.WithLabelValues("search", "200")); got != 1 {
		t.Errorf("google calls 200 = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.googleCalls.WithLabelValues("search", "0")); got != 1 {
		t.Errorf("google calls 0 = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.rateLimited.WithLabelValues("write")); got != 1 {
		t.Errorf("rate limited = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.clientAuth.WithLabelValues("document_unusable")); got != 1 {
		t.Errorf("client auth document_unusable = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.keySetFetches.WithLabelValues("stale")); got != 1 {
		t.Errorf("key set fetches stale = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.documentsRefused.WithLabelValues("status_404")); got != 1 {
		t.Errorf("documents refused status_404 = %v, want 1", got)
	}
}

// TestMetrics_GrantKind: the grants counter carries the grant type of each
// token response in its kind label.
func TestMetrics_GrantKind(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	exercise(NewMetrics(reg))

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	got := map[string]float64{}

	for _, f := range families {
		if f.GetName() != grantsMetric {
			continue
		}

		for _, metric := range f.GetMetric() {
			kind := "(none)"

			for _, l := range metric.GetLabel() {
				if l.GetName() == "kind" {
					kind = l.GetValue()
				}
			}

			got[kind] += metric.GetCounter().GetValue()
		}
	}

	want := map[string]float64{mcpauth.GrantAuthorizationCode: 1, mcpauth.GrantRefreshToken: 2}
	if !maps.Equal(got, want) {
		t.Errorf("%s by kind = %v, want %v", grantsMetric, got, want)
	}
}

func TestMetrics_NilIsNoop(t *testing.T) {
	t.Parallel()

	var m *Metrics
	exercise(m)

	ctx, status := WithCallRecorder(context.Background())
	m.GoogleHook()(ctx, "get", 404, time.Millisecond)

	if got := status(); got != 404 {
		t.Fatalf("status = %d, want 404 recorded without metrics", got)
	}
}

func TestCallRecorder(t *testing.T) {
	t.Parallel()

	// Outside a tool call, recording must not panic.
	RecordGoogleStatus(context.Background(), 500)

	ctx, status := WithCallRecorder(context.Background())
	if got := status(); got != 0 {
		t.Fatalf("status before any call = %d, want 0", got)
	}

	reg := prometheus.NewRegistry()
	hook := NewMetrics(reg).GoogleHook()
	hook(ctx, "search warmup", 200, time.Millisecond)
	hook(ctx, "search", 429, time.Millisecond)

	if got := status(); got != 429 {
		t.Fatalf("status = %d, want the last one, 429", got)
	}
}

// TestMetrics_SessionsJobsRefreshesAndBatchItems covers the gauge and the
// counters added beside the tool and Google metrics.
func TestMetrics_SessionsJobsRefreshesAndBatchItems(t *testing.T) {
	t.Parallel()

	m := NewMetrics(prometheus.NewRegistry())
	exercise(m)
	m.RequestStarted()
	m.RequestStarted()
	m.RequestFinished()
	m.SetMaxInFlight(1000)
	m.Purged("client", 0)
	m.Purged("client", -3)

	checks := map[string]float64{
		"requests in flight":  testutil.ToFloat64(m.inFlight),
		"in flight max":       testutil.ToFloat64(m.inFlightMax),
		"requests refused":    testutil.ToFloat64(m.inFlightRefused),
		"job runs":            testutil.ToFloat64(m.jobRuns.WithLabelValues("purge", "ok")),
		"purged users":        testutil.ToFloat64(m.purged.WithLabelValues("user")),
		"purged clients":      testutil.ToFloat64(m.purged.WithLabelValues("client")),
		"refresh revoked":     testutil.ToFloat64(m.googleRefreshes.WithLabelValues("revoked")),
		"batch items found":   testutil.ToFloat64(m.batchItems.WithLabelValues("get_contacts", "found")),
		"batch items missing": testutil.ToFloat64(m.batchItems.WithLabelValues("get_contacts", "not_found")),
	}

	want := map[string]float64{
		"requests in flight": 2, "in flight max": 1000, "requests refused": 1, "job runs": 1, "purged users": 2,
		"purged clients": 0, "refresh revoked": 1, "batch items found": 1, "batch items missing": 0,
	}

	for name, got := range checks {
		if got != want[name] {
			t.Errorf("%s = %v, want %v", name, got, want[name])
		}
	}
}

func TestMetrics_HealthCheck(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)

	for _, result := range HealthResults {
		m.HealthCheck(result)
	}

	m.HealthCheck(HealthLocked)

	for _, result := range HealthResults {
		want := 1.0
		if result == HealthLocked {
			want = 2
		}

		if got := testutil.ToFloat64(m.healthChecks.WithLabelValues(result)); got != want {
			t.Errorf("health_checks_total{result=%q} = %v, want %v", result, got, want)
		}
	}

	(*Metrics)(nil).HealthCheck(HealthOK)
}

func TestMetrics_StreamsAndBatches(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)

	m.StreamStarted()
	m.StreamStarted()
	m.StreamFinished()
	m.StreamRefused(StreamServerCap)
	m.StreamRefused(StreamUserCap)
	m.StreamRefused(StreamUserCap)
	m.StreamExpired()
	m.BatchRefused()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	got := map[string]float64{}

	for _, f := range families {
		for _, metric := range f.GetMetric() {
			var key strings.Builder

			key.WriteString(f.GetName())

			for _, l := range metric.GetLabel() {
				fmt.Fprintf(&key, "{%s=%s}", l.GetName(), l.GetValue())
			}

			if g := metric.GetGauge(); g != nil {
				got[key.String()] = g.GetValue()
			} else if c := metric.GetCounter(); c != nil {
				got[key.String()] = c.GetValue()
			}
		}
	}

	want := map[string]float64{
		metricPrefix + "streams_in_flight":                        1,
		metricPrefix + "streams_refused_total{reason=server_cap}": 1,
		metricPrefix + "streams_refused_total{reason=user_cap}":   2,
		metricPrefix + "streams_expired_total":                    1,
		metricPrefix + "batch_requests_refused_total":             1,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}

	// A nil Metrics (tests that skip metrics) must not panic.
	var none *Metrics
	none.BatchRefused()
	none.StreamStarted()
	none.StreamFinished()
	none.StreamRefused(StreamUserCap)
	none.StreamExpired()
}
