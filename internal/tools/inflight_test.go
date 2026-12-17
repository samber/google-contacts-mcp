package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/google-contacts-mcp/internal/obs"
)

const (
	metricInFlight = "google_contacts_mcp_requests_in_flight"
	metricRefused  = "google_contacts_mcp_requests_refused_total"
)

func TestLimitInFlight_RefusesOverCapAndFreesSlots(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := obs.NewMetrics(reg)
	entered, release := make(chan struct{}), make(chan struct{})

	h := limitInFlight(1, m, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}

		<-release
		w.WriteHeader(http.StatusOK)
	}))

	first := httptest.NewRecorder()
	done := make(chan struct{})

	go func() {
		defer close(done)

		h.ServeHTTP(first, mcpRequest(t))
	}()

	<-entered

	second := httptest.NewRecorder()
	h.ServeHTTP(second, mcpRequest(t))

	if second.Code != http.StatusServiceUnavailable || second.Header().Get("Retry-After") == "" {
		t.Fatalf("over cap: code %d, Retry-After %q", second.Code, second.Header().Get("Retry-After"))
	}

	if got := scalar(t, reg, metricInFlight); got != 1 {
		t.Errorf("requests_in_flight while one runs = %v, want 1", got)
	}

	if got := scalar(t, reg, metricRefused); got != 1 {
		t.Errorf("requests_refused_total = %v, want 1", got)
	}

	close(release)
	<-done

	if got := scalar(t, reg, metricInFlight); got != 0 {
		t.Errorf("requests_in_flight after the end = %v, want 0", got)
	}
}

func TestFinishCall_CountsBatchItemsByStatus(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	deps := Deps{Metrics: obs.NewMetrics(reg)}

	deps.finishCall(context.Background(), callRecord{
		tool: toolGetContact,
		out: BatchOutput{Results: []BatchItem{
			{Index: 0, Status: itemFound}, {Index: 1, Status: itemFound}, {Index: 2, Status: itemFailed},
		}},
	})

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	got := map[string]float64{}

	for _, f := range families {
		if f.GetName() != "google_contacts_mcp_batch_items_total" {
			continue
		}

		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "status" {
					got[l.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}

	if got[itemFound] != 2 || got[itemFailed] != 1 || len(got) != 2 {
		t.Errorf("batch items by status = %v, want found 2 and error 1", got)
	}
}

func TestLimitInFlight_NilMetrics(t *testing.T) {
	t.Parallel()

	h := limitInFlight(1, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, mcpRequest(t))

	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
}

// mcpRequest is a POST to the MCP endpoint.
func mcpRequest(t *testing.T) *http.Request {
	t.Helper()

	return httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp", nil)
}

// scalar returns the value of the unlabeled metric name in reg.
func scalar(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	for _, f := range families {
		if f.GetName() != name {
			continue
		}

		m := f.GetMetric()[0]
		if g := m.GetGauge(); g != nil {
			return g.GetValue()
		}

		return m.GetCounter().GetValue()
	}

	t.Fatalf("metric %s not found", name)

	return 0
}
