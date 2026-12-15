package config

import (
	"net/url"
	"strings"
)

// TelemetryEnabledEnv fixes telemetry.enabled (true or false, 1 or 0, on or off).
const TelemetryEnabledEnv = "ETHER_OTEL"

// TelemetryEndpointEnv fixes telemetry.endpoint. It is the standard
// OpenTelemetry variable, so a collector set up for other services works
// unchanged.
const TelemetryEndpointEnv = "OTEL_EXPORTER_OTLP_ENDPOINT"

// Telemetry exports OpenTelemetry traces and metrics over OTLP/HTTP. It is
// off by default, and Ether reads it at startup, so a change takes effect
// after a restart.
type Telemetry struct {
	Enabled bool `json:"enabled"`
	// Endpoint is the collector's OTLP/HTTP base URL; /v1/traces and
	// /v1/metrics are appended. Empty means http://localhost:4318.
	Endpoint string `json:"endpoint,omitempty"`
}

// TelemetryEndpointValid reports whether s is an http(s) URL with a host and
// no user info, query or fragment. Collector credentials belong in
// OTEL_EXPORTER_OTLP_HEADERS.
func TelemetryEndpointValid(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	return err == nil && u.Hostname() != "" && u.User == nil && !u.ForceQuery && !strings.ContainsAny(s, "?#") && (u.Scheme == "http" || u.Scheme == "https")
}
