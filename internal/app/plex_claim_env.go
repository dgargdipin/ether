package app

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func (a *App) claimFromEnvironment(ctx context.Context) {
	code := strings.TrimSpace(os.Getenv(config.PlexClaimEnv))
	p := a.cfg.Read().Plex
	if code == "" || a.registrar == nil || p.Claimed || p.OwnerPlexID != 0 || p.Token != "" {
		return
	}
	if _, err := a.users.Owner(ctx); !errors.Is(err, core.ErrNotFound) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := a.registrar.ClaimWithCode(ctx, code, true); err != nil {
		a.log.Warn("Plex claim from environment did not complete", "variable", config.PlexClaimEnv)
		return
	}
	a.log.Info("Plex claimed from environment", "variable", config.PlexClaimEnv)
}
