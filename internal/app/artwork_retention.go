package app

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
)

func (a *App) pruneArtworkCache(ctx context.Context) (int64, error) {
	days := a.cfg.Read().Cache.RetentionDays
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	base := filepath.Join(a.opts.DataDir, "cache")
	renderedKey := func(key string) bool {
		return len(key) == 24 && strings.Trim(key, "0123456789abcdef") == ""
	}
	personalKey := func(key string) bool {
		id, stamp, ok := strings.Cut(key, "-")
		if !ok {
			return false
		}
		fileID, idErr := strconv.ParseInt(id, 10, 64)
		_, stampErr := strconv.ParseInt(stamp, 10, 64)
		return idErr == nil && fileID > 0 && (stampErr == nil || renderedKey(stamp))
	}

	var count int64
	var failures []error
	for _, cache := range []struct {
		dir      string
		validKey func(string) bool
	}{
		{"posters", renderedKey},
		{"title-posters", renderedKey},
		{"personal-posters", personalKey},
	} {
		n, err := artwork.PruneCachedJPEGs(ctx, filepath.Join(base, cache.dir), cutoff, cache.validKey)
		count += n
		failures = append(failures, err)
		if ctx.Err() != nil {
			return count, errors.Join(failures...)
		}
	}
	// Legacy images are cleared by vault migration. Library collages have
	// hash-only URLs whose reads cannot recreate a missing JPEG.
	if a.overlays != nil {
		n, err := a.overlays.PruneCache(ctx, cutoff)
		count += n
		failures = append(failures, err)
	}
	return count, errors.Join(failures...)
}
