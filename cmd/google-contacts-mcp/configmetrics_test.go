package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/google-contacts-mcp/internal/obs"
)

func TestConfigSettings(t *testing.T) {
	t.Parallel()

	cfg := serveConfig(t, "--rate-limit-reads=11", "--rate-limit-writes=12", "--enable-dcr=false", "--allowed-domains=a.example,b.example", "--max-in-flight-streams=14", "--max-stream-lifetime=15m")

	reg := prometheus.NewRegistry()
	obs.RegisterConfig(reg, configSettings(cfg))

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	got := map[string]float64{}

	for _, f := range families {
		got[strings.TrimPrefix(f.GetName(), "google_contacts_mcp_config_")] = f.GetMetric()[0].GetGauge().GetValue()
	}

	want := map[string]float64{
		"rate_limit_reads_per_minute":  11,
		"rate_limit_writes_per_minute": 12,
		"dcr_enabled":                  0,
		"allowed_domains":              2,
		"max_in_flight_streams":        14,
		"max_stream_lifetime_seconds":  900,
	}

	if len(got) != len(want) {
		t.Fatalf("settings = %v, want %v", got, want)
	}

	for name, v := range want {
		if got[name] != v {
			t.Errorf("config_%s = %v, want %v", name, got[name], v)
		}
	}
}

// docConfigRow reads the first cell of a metrics table row naming a config_* gauge.
var docConfigRow = regexp.MustCompile("(?m)^\\|\\s*`config_([a-z_]+)`\\s*\\|")

// TestConfigSettingsDocumented keeps the config_* rows of the metrics table in
// docs/self-hosting.md equal to the gauges the binary registers.
func TestConfigSettingsDocumented(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../docs/self-hosting.md")
	if err != nil {
		t.Fatalf("read docs: %v", err)
	}

	var documented []string

	for _, m := range docConfigRow.FindAllStringSubmatch(string(raw), -1) {
		documented = append(documented, m[1])
	}

	var registered []string
	for _, s := range configSettings(serveConfig(t)) {
		registered = append(registered, s.Name)
	}

	slices.Sort(documented)
	slices.Sort(registered)

	if !slices.Equal(documented, registered) {
		t.Errorf("documented config gauges = %v, registered %v", documented, registered)
	}
}
