package catalog

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/store"
)

type browseBoundaryKey struct {
	second                           int64
	catalogue, gate, plugin          uint64
	includePlugins, disableMovieGate bool
	smallHostHome                    bool
	movieMode, showMode              string
	homeOffset, evidenceDays         int
}

type browseBoundaryMemo struct {
	key   browseBoundaryKey
	until time.Time
	ready bool
	reads flight.Group[browseBoundaryKey, time.Time]
}

// NextLineupBoundary finds the next possible clock-driven membership change.
// Each timestamp range returns only its first candidate. This is independent
// of viewer policy: a boundary may be irrelevant to a particular viewer.
func (c *Catalog) NextLineupBoundary(ctx context.Context, now time.Time, availability config.Availability) (time.Time, error) {
	return c.nextBrowseBoundary(ctx, now, c.lineupBoundaries(ctx, now, availability))
}

func (c *Catalog) lineupBoundaries(ctx context.Context, now time.Time, availability config.Availability) titleUnionBoundaries {
	b := titleUnionBoundaries{
		releaseIndex:      c.indexedBy(boundaryReleaseIndex),
		seekNativeRelease: store.DialectOf(c.db) == store.Postgres,
	}
	seek := func(query string, offset time.Duration, args ...any) {
		bind := append(append([]any(nil), args...), now.Add(-offset).Unix(), int64(offset/time.Second))
		b.add("SELECT ("+query+") + ? AS boundary", bind...)
	}
	for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode} {
		b.releases(string(kind), now.Unix(), 0)
	}

	const home = `SELECT MIN(earliest_ts) FROM catalog_home_release
		WHERE checked=1 AND earliest_ts<>0 AND earliest_ts>?`
	homeOffset := time.Duration(availability.HomeReleaseOffsetDays) * 24 * time.Hour
	movieWindow := time.Duration(availability.EffectiveMovieEvidenceDays()) * 24 * time.Hour
	mode := availability.ModeFor("movie")
	if mode == config.ModeDigital || c.config().ReleaseMode == config.ModeDigital {
		seek(home, homeOffset)
		// Seek upcoming fallback candidates in release order. Keep the
		// home check correlated so PostgreSQL probes the key for each
		// candidate instead of hashing the full home-release mirror.
		const fallbackFrom = `SELECT t.released_ts FROM catalog_titles t`
		const fallbackRange = `t.type='movie' AND t.adult=0 AND t.release_known=1 AND t.released_ts>?
			AND NOT EXISTS (SELECT 1 FROM catalog_home_release h WHERE h.key=t.key AND h.checked=1 AND h.earliest_ts<>0 LIMIT 1 OFFSET 0)
			ORDER BY t.released_ts LIMIT 1`
		switch {
		case b.releaseIndex == "":
			seek(fallbackFrom+" WHERE "+fallbackRange, homeReleaseAge+time.Second)
		case core.SmallHostHomeRead(ctx):
			// Any release in the range is a conservative expiry. Avoid
			// walking all candidates with a home-release record.
			b.releases(string(core.TypeMovie), now.Unix(), int64(homeReleaseAge/time.Second)+1)
		default:
			seek(fallbackFrom+b.releaseIndex+"WHERE "+fallbackRange, homeReleaseAge+time.Second)
		}
	}
	if c.config().ReleaseMode == config.ModeDigital && c.config().HomeReleaseOffsetDays != availability.HomeReleaseOffsetDays {
		seek(home, time.Duration(c.config().HomeReleaseOffsetDays)*24*time.Hour)
	}
	if mode == config.ModeDigital {
		seek(home, homeOffset+movieWindow)
	}
	if mode == config.ModePlayable && c.config().ShowUpcomingMovies {
		seek(home, 0)
	}
	if mode == config.ModePlayable && !availability.DisableMovieEvidenceGate {
		b.releases(string(core.TypeMovie), now.Unix(), int64(movieWindow/time.Second))
	}
	if availability.ModeFor("show") == config.ModePlayable {
		for _, kind := range []core.MediaType{core.TypeShow, core.TypeEpisode} {
			b.releases(string(kind), now.Unix(), 86400)
		}
	}
	return b
}

// NextBrowseBoundary supplies a conservative deadline for a whole rendered
// screen, including rows assembled by different catalogue readers.
func (c *Catalog) NextBrowseBoundary(ctx context.Context, now time.Time, availability config.Availability, pluginItems bool, pluginRevision ...uint64) (time.Time, error) {
	key := browseBoundaryKey{
		second: now.Unix(), catalogue: c.writeGen.Load(), gate: c.consoleGateGen.Load(),
		smallHostHome: core.SmallHostHomeRead(ctx), includePlugins: pluginItems, disableMovieGate: availability.DisableMovieEvidenceGate,
		movieMode: availability.ModeFor("movie"), showMode: availability.ModeFor("show"),
		homeOffset: availability.HomeReleaseOffsetDays, evidenceDays: availability.EffectiveMovieEvidenceDays(),
	}
	if len(pluginRevision) > 0 {
		key.plugin = pluginRevision[0]
	}
	load := func() (time.Time, bool) {
		c.cacheMu.RLock()
		defer c.cacheMu.RUnlock()
		return c.browseBoundary.until, c.browseBoundary.ready && c.browseBoundary.key == key
	}
	if until, ok := load(); ok {
		return until, nil
	}
	return c.browseBoundary.reads.Do(ctx, key, func(ctx context.Context) (time.Time, error) {
		if until, ok := load(); ok {
			return until, nil
		}
		until, err := c.readNextBrowseBoundary(ctx, now, availability, pluginItems)
		if err == nil {
			c.cacheMu.Lock()
			c.browseBoundary.key, c.browseBoundary.until, c.browseBoundary.ready = key, until, true
			c.cacheMu.Unlock()
		}
		return until, err
	})
}

func (c *Catalog) readNextBrowseBoundary(ctx context.Context, now time.Time, availability config.Availability, pluginItems bool) (time.Time, error) {
	b := c.lineupBoundaries(ctx, now, availability)
	ts := now.Unix()
	if provider := c.consoleGateFilter.Load(); provider != nil {
		c.addAvailabilityBoundaries(&b, (*provider)(), true, true, ts)
	}
	if pluginItems {
		// The release index starts with library_id. Each installed kind
		// supplies the equality prefix, including collection-only views.
		const releases = "SELECT MIN((SELECT MIN(p.released) FROM plugin_items p WHERE p.library_id=k.library_id AND p.released>?))"
		const kinds = " FROM plugin_kinds k WHERE k.library_id>0"
		b.add(releases+" AS boundary"+kinds, ts)
		if c.config().ReleaseMode == config.ModeDigital {
			lag := int64(homeReleaseAge/time.Second) + 1
			b.add(releases+"+? AS boundary"+kinds, ts-lag, lag)
		}
	}
	return c.nextBrowseBoundary(ctx, now, b)
}

func (c *Catalog) nextBrowseBoundary(ctx context.Context, now time.Time, b titleUnionBoundaries) (time.Time, error) {
	var stamp sql.NullInt64
	// Filter the aggregate's input so SQLite cannot push the cutoff into
	// the UNION ALL arms and evaluate their scalar seeks twice.
	query := "SELECT MIN(boundary) FILTER (WHERE boundary>?) FROM (" + strings.Join(b.parts, " UNION ALL ") + ") boundaries"
	if err := c.scanBrowseBoundary(ctx, query, append([]any{now.Unix()}, b.args...), &stamp); err != nil {
		return time.Time{}, err
	}
	var next time.Time
	if stamp.Valid {
		next = time.Unix(stamp.Int64, 0)
	}
	if c.canProjectAlternateOrders() {
		for _, table := range []string{"catalog_order_episodes", "catalog_order_seasons"} {
			var date sql.NullString
			if err := c.scanBrowseBoundary(ctx, "SELECT MIN(air_date) FROM "+table+" WHERE air_date>?", []any{now.UTC().Format(time.DateOnly)}, &date); err != nil {
				return time.Time{}, err
			}
			if date.Valid {
				if at, err := time.Parse(time.DateOnly, date.String); err == nil {
					if at.After(now) && (next.IsZero() || at.Before(next)) {
						next = at
					}
				}
			}
		}
	}
	return next, nil
}
