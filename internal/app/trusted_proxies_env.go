package app

import (
	"log/slog"

	"github.com/braedonsaunders/ether/internal/config"
)

// warnInvalidEnvTrustedProxies logs ETHER_TRUSTED_PROXIES entries that are not
// an IP address, CIDR range or host name. The console cannot correct them, so
// the log is the only place an owner learns that an entry is ignored.
func warnInvalidEnvTrustedProxies(log *slog.Logger) {
	_, invalid := config.EnvTrustedProxies()
	for _, position := range invalid {
		log.Warn("ignoring an invalid "+config.TrustedProxiesEnv+" entry", "position", position)
	}
}
