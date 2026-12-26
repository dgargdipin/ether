package core

import "time"

// Client diagnostics limits are shared by the recorder and frontend discovery.
const (
	ClientDiagnosticsMaxBytes    = 262144
	ClientDiagnosticsMinInterval = 60 * time.Second
)
