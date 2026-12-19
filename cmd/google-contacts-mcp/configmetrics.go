package main

import (
	"github.com/samber/google-contacts-mcp/internal/config"
	"github.com/samber/google-contacts-mcp/internal/obs"
)

// configSettings lists the configured limits and switches the instance exposes
// as config_* gauges, so a dashboard can read them beside the live values.
// Only numbers and switches: never a secret, a URL, a domain or an identifier.
// The in-flight cap has its own gauge, requests_in_flight_max.
func configSettings(cfg config.Config) []obs.Setting {
	return []obs.Setting{
		{Name: "rate_limit_reads_per_minute", Help: "Reads per minute allowed to each user (--rate-limit-reads).", Value: float64(cfg.RateLimitReads)},
		{Name: "rate_limit_writes_per_minute", Help: "Writes per minute allowed to each user (--rate-limit-writes).", Value: float64(cfg.RateLimitWrites)},
		{Name: "max_in_flight_streams", Help: "Listen streams allowed open at once across all users (--max-in-flight-streams).", Value: float64(cfg.MaxInFlightStreams)},
		{Name: "max_stream_lifetime_seconds", Help: "Seconds after which a listen stream is ended (--max-stream-lifetime).", Value: cfg.MaxStreamLifetime.Seconds()},
		{Name: "dcr_enabled", Help: "1 when OAuth Dynamic Client Registration is on (--enable-dcr), else 0.", Value: obs.Flag(cfg.EnableDCR)},
		{Name: "allowed_domains", Help: "Account domains allowed to connect (--allowed-domains); 0 means every domain.", Value: float64(len(cfg.AllowedDomains))},
	}
}
