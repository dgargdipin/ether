package app

import (
	"log/slog"

	"github.com/braedonsaunders/ether/internal/config"
)

// warnInvalidEnvAIDefault logs misconfigured ETHER_AI_* environment variables
// at startup so an operator can see why the built-in default AI provider was
// not applied. It never logs API key contents.
func warnInvalidEnvAIDefault(log *slog.Logger) {
	if _, err := config.EnvAIDefault(); err != nil {
		log.Warn("ignoring invalid default AI environment settings", "err", err)
	}
}
