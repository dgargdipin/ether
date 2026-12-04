package app

import (
	"log/slog"

	"github.com/braedonsaunders/ether/internal/config"
)

// warnInvalidEnvMetadataEndpoints logs metadata base URL environment overrides
// whose values are invalid and therefore ignored in favor of the default URL.
// The raw value is intentionally never logged.
func warnInvalidEnvMetadataEndpoints(log *slog.Logger) {
	if log == nil {
		return
	}
	for _, item := range config.InvalidEnvMetadataEndpoints() {
		log.Warn("ignoring invalid "+item.Variable+"; using default endpoint", "reason", item.Err.Error())
	}
}
