package catalog

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

type titleUnionClock struct {
	at         int64
	native     []core.MediaType
	membership titleUnionBoundaries
	order      titleUnionBoundaries
}

type titleUnionBoundaries struct {
	releaseIndex      string
	seekNativeRelease bool
	parts             []string
	args              []any
	binds             [][]any
}

const boundaryReleaseIndex = titleReleasedIndex

func (b *titleUnionBoundaries) add(query string, args ...any) {
	for i, p := range b.parts {
		if p == query && reflect.DeepEqual(b.binds[i], args) {
			return
		}
	}
	b.parts = append(b.parts, query)
	b.binds = append(b.binds, args)
	b.args = append(b.args, args...)
}

type titleUnionGate struct {
	from  int64
	until int64
}

func titleUnionGateOffsets(f core.Filter, now int64) core.Filter {
	base := gateNowTS(f, now)
	if f.MovieGateCutoff != 0 {
		f.MovieGateCutoff -= base
	}
	if f.ShowGateCutoff != 0 {
		f.ShowGateCutoff -= base
	}
	if f.GateSeedCutoff != 0 {
		f.GateSeedCutoff -= base
	}
	f.GateNow = 0
	return f
}

func (c *Catalog) titleUnionFilterKey(f core.Filter, now int64) string {
	policy := c.evidencePolicy() + c.consoleGateKey(f)
	if hasConsoleGate(f) {
		if provider := c.consoleGateFilter.Load(); provider != nil {
			gate := titleUnionGateOffsets((*provider)(), now)
			policy += "|" + core.BrowseFilterKey(gate)
		} else if provider := c.consoleGatePolicies.Load(); provider != nil {
			movie, show := (*provider)()
			policy += "|" + movie + "|" + show
		}
	}
	return policy + "|" + core.BrowseFilterKey(titleUnionGateOffsets(c.policyKeyFilter(f), now))
}

// Track the next stored date that could change membership or ordering.
// Release check deadlines are tracked separately by the evidence dependency.
func (c *Catalog) titleUnionClock(ctx context.Context, filters []core.Filter, cfg config.Catalog, now time.Time, order core.SortOrder, native core.TitleBrowseRank) titleUnionClock {
	ts := now.Unix()
	clock := titleUnionClock{at: ts, membership: titleUnionBoundaries{releaseIndex: c.indexedBy(boundaryReleaseIndex)}}
	var hasMovies, hasShows bool
	for _, f := range filters {
		movie, show := f.Type != core.TypeShow, f.Type != core.TypeMovie
		hasMovies, hasShows = hasMovies || movie, hasShows || show
		if show && (f.AddedAfter != 0 || f.AddedBefore != 0) {
			clock.membership.releases("episode", ts, 0)
		}
		if !ownedLibrarySource(f) {
			c.addAvailabilityBoundaries(&clock.membership, f, movie, show, ts)
			// The catalogue gate and viewer discovery share one rule, so both
			// change at the same cinema-age and home-release boundaries.
			gate := movie && cfg.ReleaseMode == config.ModeDigital && !(f.DigitalDiscovery && f.HiddenMovieSeq != 0)
			discovery := movie && f.DigitalDiscovery && f.HiddenMovieSeq == 0
			if gate || discovery {
				cutoff := homeReleaseCutoff(now)
				// Only the small-host path uses every cinema date as a conservative deadline.
				if core.SmallHostHomeRead(ctx) && clock.membership.releaseIndex != "" {
					clock.membership.releases("movie", ts, ts-cutoff+1)
				} else {
					clock.membership.add("SELECT MIN(t.released_ts)+? AS boundary FROM catalog_titles t WHERE t.type='movie' AND t.release_known=1 AND t.adult=0 AND t.released_ts>=? AND NOT EXISTS (SELECT 1 FROM catalog_home_release h WHERE h.key=t.key AND h.checked=1 AND h.earliest_ts<>0 LIMIT 1 OFFSET 0)",
						ts-cutoff+1, cutoff)
				}
			}
			if gate {
				clock.membership.homeReleases(ts, cfg.HomeReleaseOffsetDays)
			}
			if discovery && (!gate || f.HomeReleaseOffsetDays != cfg.HomeReleaseOffsetDays) {
				clock.membership.homeReleases(ts, f.HomeReleaseOffsetDays)
			}
		}
		if hasConsoleGate(f) {
			if provider := c.consoleGateFilter.Load(); provider != nil {
				c.addAvailabilityBoundaries(&clock.membership, (*provider)(), movie, show, ts)
			}
		}
	}
	if hasMovies {
		clock.native = append(clock.native, core.TypeMovie)
	}
	if hasShows {
		clock.native = append(clock.native, core.TypeShow)
	}
	if order == core.SortAdded && native.MembershipSQL != "" {
		for _, source := range []struct {
			include bool
			typ     string
			key     string
		}{
			{hasMovies, "movie", "upcoming.key"},
			{hasShows, "show", "upcoming.key"},
			{hasShows, "episode", "upcoming.show_key"},
		} {
			if !source.include {
				continue
			}
			// Only already-admitted titles can change position without
			// triggering the separate membership boundary. In particular,
			// airAddedProjection uses all known episode air dates of a show.
			bind := append([]any{source.typ, ts}, native.MembershipArgs...)
			clock.order.add("SELECT MIN(upcoming.released_ts) AS boundary FROM catalog_titles upcoming "+
				"WHERE upcoming.type=? AND upcoming.release_known=1 AND upcoming.released_ts>? "+
				"AND EXISTS (SELECT 1 FROM ("+native.MembershipSQL+") visible WHERE visible.rating_key="+source.key+" LIMIT 1 OFFSET 0)", bind...)
		}
	}
	return clock
}

func (c *Catalog) addBrowseEvidenceBoundaries(ctx context.Context, b *titleUnionBoundaries, f core.Filter, cfg config.Catalog, scopeAt, now int64) error {
	if f.Playable == "no" || f.DebridCached == "no" {
		return nil
	}
	quality := len(f.Qualities)+len(f.EvidenceResolutions)+len(f.EvidenceHDR) != 0
	verified := f.Playable == "unknown" || quality || (f.Playable == "yes" && len(f.EvidenceAudioLanguages) == 0)
	cached := f.DebridCached != ""
	audio := len(f.EvidenceAudioLanguages) != 0
	if !verified && !cached && !audio {
		return nil
	}
	// Keep library membership, viewer restrictions and metadata filters.
	// Only remove the time-dependent evidence selectors: a title hidden
	// by Playable=unknown today can become eligible when evidence expires.
	scope := f
	scope.Playable, scope.DebridCached = "", ""
	scope.Qualities, scope.EvidenceResolutions, scope.EvidenceHDR, scope.EvidenceAudioLanguages = nil, nil, nil, nil
	where, args, err := c.browseWhereTier(ctx, scope, false, browseAllTiers, cfg, scopeAt)
	if err != nil {
		return err
	}
	match := " AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=ev.rating_key AND (" + where + ") LIMIT 1 OFFSET 0)"
	policy := c.evidencePolicy()
	if verified {
		b.add("SELECT MIN(ev.verified_until) AS boundary FROM catalog_release_evidence ev WHERE ev.policy=? AND ev.verified_until>?"+match,
			append([]any{policy, now}, args...)...)
	}
	if cached {
		status := "ev.cached=1"
		if f.DebridCached == "unknown" {
			status = "ev.cached>=0"
		}
		b.add("SELECT MIN(ev.cache_until) AS boundary FROM catalog_release_evidence ev WHERE ev.policy=? AND "+status+" AND ev.cache_until>?"+match,
			append([]any{policy, now}, args...)...)
	}
	if audio {
		langs := make([]any, 0, len(f.EvidenceAudioLanguages))
		for _, raw := range f.EvidenceAudioLanguages {
			if lang := normalizeEvidenceAudioLanguage(raw); lang != "" {
				langs = append(langs, lang)
			}
		}
		if len(langs) > 0 {
			bind := append(append([]any{policy, now}, langs...), args...)
			b.add("SELECT MIN(ev.verified_until) AS boundary FROM catalog_release_audio_langs ev WHERE ev.policy=? AND ev.verified_until>? AND ev.lang IN ("+
				placeholders(len(langs))+")"+match, bind...)
		}
	}
	return nil
}

func (b *titleUnionBoundaries) releases(typ string, now, lag int64) {
	if b.releaseIndex != "" {
		b.add("SELECT (SELECT released_ts FROM catalog_titles"+b.releaseIndex+
			"WHERE type=? AND adult=0 AND release_known=1 AND released_ts>? ORDER BY released_ts LIMIT 1)+? AS boundary",
			typ, now-lag, lag)
		return
	}
	if b.seekNativeRelease {
		switch typ {
		case "movie", "show", "season", "episode":
			// Constant types let PostgreSQL use the release indexes for
			// individual media types even with a generic plan. Each range
			// only needs its first qualifying date.
			b.add("SELECT (SELECT released_ts FROM catalog_titles WHERE type='"+typ+
				"' AND release_known=1 AND adult=0 AND released_ts>? ORDER BY released_ts LIMIT 1)+? AS boundary",
				now-lag, lag)
			return
		}
	}
	b.add("SELECT MIN(released_ts)+? AS boundary FROM catalog_titles WHERE type=? AND release_known=1 AND adult=0 AND released_ts>?", lag, typ, now-lag)
}

func (b *titleUnionBoundaries) homeReleases(now int64, days int) {
	lag := int64(days) * 86400
	b.add("SELECT MIN(earliest_ts)+? AS boundary FROM catalog_home_release WHERE checked=1 AND earliest_ts<>0 AND earliest_ts>?", lag, now-lag)
}

func (c *Catalog) addAvailabilityBoundaries(b *titleUnionBoundaries, f core.Filter, movie, show bool, now int64) {
	gNow := gateNowTS(f, now)
	movieGate := movie && f.GatePolicy != "" && f.MovieGateCutoff != 0
	showGate := show && f.ShowGateCutoff != 0 && (f.GatePolicy != "" || f.GateShowAired)
	if movieGate {
		b.releases("movie", now, gNow-f.MovieGateCutoff)
		if f.DigitalDateEvidence {
			b.homeReleases(now, f.HomeReleaseOffsetDays)
		}
		if f.GateUpcomingMovies {
			b.homeReleases(now, 0)
		}
	}
	if showGate {
		b.releases("show", now, gNow-f.ShowGateCutoff)
		b.releases("episode", now, 0)
		if f.GateShowAired {
			b.releases("season", now, 0)
			b.add("SELECT MIN(last_air_ts) AS boundary FROM catalog_titles"+c.indexedBy("catalog_titles_show_last_air")+" WHERE type='show' AND adult=0 AND last_air_ts<>0 AND last_air_ts>?", now)
		}
	}
	if (movieGate || showGate) && f.GateSeedCutoff != 0 {
		// Only provisional admissions can expire here. A published opening
		// survives renewal, and an older observation cannot expire a title
		// that still has a more recent observation.
		b.add(`SELECT MIN(seen)+? AS boundary FROM (
			SELECT MAX(ap.last_seen) AS seen FROM availability_releases ap
			WHERE ap.last_seen>=? AND ap.state='verified'
			AND NOT EXISTS (SELECT 1 FROM availability_gate_policy WHERE policy=?)
			AND NOT `+store.AvailabilityGateVisibleSQL("ap.rating_key")+
			" AND "+store.AvailabilityGateNotClosedSQL("ap.rating_key")+" GROUP BY ap.rating_key) provisional",
			now-f.GateSeedCutoff+1, f.GateSeedCutoff, f.GatePolicy, f.GatePolicy, f.GatePolicy)
	}
}

func (c *Catalog) titleUnionBoundary(ctx context.Context, key titleUnionCountKey, at int64, b titleUnionBoundaries, sources []titleUnionSource) (int64, error) {
	c.cacheMu.Lock()
	if c.titleUnionGates == nil {
		c.titleUnionGates = lru.New(lru.Options[titleUnionCountKey, titleUnionGate]{MaxEntries: 1024})
	}
	gate, ok := c.titleUnionGates.Get(key)
	c.cacheMu.Unlock()
	if ok && gate.from <= at && (gate.until == 0 || at < gate.until) {
		return gate.until, nil
	}
	for _, source := range sources {
		if source.BoundarySQL != "" {
			b.add("SELECT ("+source.BoundarySQL+") AS boundary", source.BoundaryArgs...)
		}
	}
	if len(b.parts) == 0 {
		return 0, nil
	}
	// Each probe uses its own query snapshot time. Keep a boundary that
	// passed during request setup so this request cannot publish past it.
	next, err := c.readBrowseBoundaries(ctx, b)
	if err != nil {
		return 0, err
	}
	c.cacheMu.Lock()
	c.titleUnionGates.Add(key, titleUnionGate{from: at, until: next})
	c.cacheMu.Unlock()
	return next, nil
}

func (c *Catalog) readBrowseBoundaries(ctx context.Context, b titleUnionBoundaries) (int64, error) {
	var next sql.NullInt64
	err := c.scanBrowseBoundary(ctx, "SELECT MIN(boundary) FROM ("+strings.Join(b.parts, " UNION ALL ")+") gates", b.args, &next)
	return next.Int64, err
}

func (c *Catalog) scanBrowseBoundary(ctx context.Context, query string, args []any, dest any) error {
	if core.SmallHostHomeRead(ctx) {
		return store.ScanRead(ctx, c.metadataReader(ctx), query, args, dest)
	}
	return c.db.QueryRowContext(ctx, query, args...).Scan(dest)
}
