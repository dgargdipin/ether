package catalog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// searchShowEvidence carries proofs from title and credit reads to subsequent
// projections under the same published gate revision and cutoff.
func (c *Catalog) searchShowEvidence(ctx context.Context, f core.Filter, generation uint64) *sync.Map {
	memo := core.SearchMemoFrom(ctx)
	if memo == nil || !core.PublishedAvailability(ctx) || f.GatePolicy == "" ||
		f.GateNow == 0 || f.ShowGateCutoff == 0 {
		return nil
	}
	key := fmt.Sprintf("catalog:search-show-gate:%p:%d:%s:%d:%d:%d:%d:%d:%t",
		c, generation, f.GatePolicy, f.GateRev, f.GateNow, f.ShowGateCutoff,
		f.EpisodeGateCutoff, f.GateSeedCutoff, f.GateShowAired)
	proofs := memo.LoadOrStore(key, new(sync.Map))
	return proofs.(*sync.Map)
}

func (c *Catalog) rememberSearchShowEvidence(ctx context.Context, generation uint64, titles []core.Title) {
	filter, ok := GateFilterFrom(ctx)
	if !ok {
		return
	}
	proofs := c.searchShowEvidence(ctx, filter, generation)
	if proofs != nil {
		for _, title := range titles {
			if title.Type == core.TypeShow {
				proofs.Store(title.Key, true)
			}
		}
	}
}

type gateFilterKey struct{}

// WithGateFilter attaches an availability SQL gate filter to ctx so Search
// evaluates the sticky release gate inside its SQL queries with no extra round
// trips or Go-side filtering of mirrored candidates.
func WithGateFilter(ctx context.Context, f core.Filter) context.Context {
	return context.WithValue(ctx, gateFilterKey{}, f)
}

// GateFilterFrom reads a GateFilter attached by WithGateFilter.
func GateFilterFrom(ctx context.Context) (core.Filter, bool) {
	f, ok := ctx.Value(gateFilterKey{}).(core.Filter)
	return f, ok
}

func minuteBound(ts int64) int64 {
	if ts == 0 {
		return 0
	}
	return ts / 60
}

func normalizeGateCacheFilter(f core.Filter) core.Filter {
	f.MovieGateCutoff = minuteBound(f.MovieGateCutoff)
	f.ShowGateCutoff = minuteBound(f.ShowGateCutoff)
	f.EpisodeGateCutoff = minuteBound(f.EpisodeGateCutoff)
	f.GateNow = minuteBound(f.GateNow)
	f.GateSeedCutoff = minuteBound(f.GateSeedCutoff)
	return f
}

func clearGateFields(f *core.Filter) {
	f.GatePolicy = ""
	f.MovieGateCutoff = 0
	f.ShowGateCutoff = 0
	f.GateShowAired = false
	f.EpisodeGateCutoff = 0
	f.GateNow = 0
	f.GateUpcomingMovies = false
	f.GateRev = 0
	f.SharedGateRevision = ""
	f.GateSeedCutoff = 0
}

func gateNowTS(f core.Filter, fallback int64) int64 {
	if f.GateNow != 0 {
		return f.GateNow
	}
	return fallback
}

// gateEvidenceSQL uses the indexed published gate, or provisional verified
// evidence until the seed's completion marker commits. key is catalogue SQL.
func gateEvidenceSQL(key string, f core.Filter) (string, []any) {
	if f.GatePolicy == withoutGateEvidence {
		return "1=0", nil
	}
	published := store.AvailabilityGateVisibleSQL(key)
	args := []any{f.GatePolicy}
	if f.GateSeedCutoff == 0 {
		return published, args
	}
	provisional := "NOT EXISTS (SELECT 1 FROM availability_gate_policy apc WHERE apc.policy=? LIMIT 1 OFFSET 0) AND EXISTS (SELECT 1 FROM availability_releases ap WHERE ap.rating_key=" +
		key + " AND ap.last_seen>=? AND ap.state='verified' LIMIT 1 OFFSET 0)"
	provisional += " AND " + store.AvailabilityGateNotClosedSQL(key)
	args = append(args, f.GatePolicy, f.GateSeedCutoff, f.GatePolicy)
	return "(" + published + " OR (" + provisional + "))", args
}

// movieGateSQL builds the sticky release-gate clause for a movie row aliased as
// alias. Unary + on released_ts and key prevents SQLite's OR-by-union planner
// from abandoning the outer sort/rank index scan, while the correlated EXISTS
// probes availability_gate by rating key only for
// recent movies inside the evidence window.
func movieGateSQL(alias string, f core.Filter, nowTS int64) (string, []any) {
	if f.GatePolicy == "" || f.MovieGateCutoff == 0 {
		return "", nil
	}
	gNow := gateNowTS(f, nowTS)
	localStart := int64(core.LocalKey(0))
	localEnd := localStart + 1_000_000_000_000_000
	var sb strings.Builder
	sb.WriteString("(+")
	sb.WriteString(alias)
	sb.WriteString(".released_ts<=? OR ")
	sb.WriteString(alias)
	sb.WriteString(".manual_type<>''")
	args := []any{f.MovieGateCutoff}
	if f.GateUpcomingMovies {
		sb.WriteString(" OR (+")
		sb.WriteString(alias)
		sb.WriteString(".released_ts>? AND NOT EXISTS (SELECT 1 FROM catalog_home_release uhr WHERE uhr.key=")
		sb.WriteString(alias)
		sb.WriteString(".key AND uhr.checked=1 AND uhr.earliest_ts>0 AND uhr.earliest_ts<=? LIMIT 1 OFFSET 0))")
		args = append(args, gNow, gNow)
	}
	sb.WriteString(" OR (+")
	sb.WriteString(alias)
	sb.WriteString(".key>=? AND +")
	sb.WriteString(alias)
	sb.WriteString(".key<?) OR ")
	evidence, evidenceArgs := gateEvidenceSQL(alias+".key", f)
	sb.WriteString(evidence)
	args = append(args, localStart, localEnd)
	args = append(args, evidenceArgs...)
	if f.DigitalDateEvidence {
		sb.WriteString(" OR EXISTS (SELECT 1 FROM catalog_home_release dh WHERE dh.key=")
		sb.WriteString(alias)
		sb.WriteString(".key AND dh.checked=1 AND dh.earliest_ts<>0 AND dh.earliest_ts<=? LIMIT 1 OFFSET 0)")
		args = append(args, homeReleaseDeadline(time.Unix(gNow, 0).UTC(), f.HomeReleaseOffsetDays))
	}
	if len(f.AvailabilityKeepKeys) > 0 {
		sb.WriteString(" OR +")
		sb.WriteString(alias)
		sb.WriteString(".key IN (")
		sb.WriteString(placeholders(len(f.AvailabilityKeepKeys)))
		sb.WriteString(")")
		for _, k := range f.AvailabilityKeepKeys {
			args = append(args, k)
		}
	}
	sb.WriteString(")")
	return sb.String(), args
}

func (c *Catalog) airedShowEpisodesSQL(alias string) string {
	return "SELECT 1 FROM catalog_titles ce" + c.indexedBy("catalog_episode_parent_airing") + " WHERE ce.show_key=" + alias + ".key AND ce.type='episode' AND ce.season>0 AND ce.release_known=1 AND ce.adult=0 AND ce.released_ts<=?"
}

// Sync can know a series has aired before any individual episode is mirrored.
// Use episode counts only when there are no regular child rows to judge.
func (c *Catalog) settledShowSummarySQL(alias string, cutoff, nowTS int64) (string, []any) {
	children := "SELECT 1 FROM catalog_titles cs" + c.indexedBy("catalog_titles_show") + " WHERE cs.show_key=" + alias + ".key AND cs.season>0"
	clause := "(+" + alias + ".released_ts<=? AND ((" + alias + ".last_air_ts<>0 AND " + alias + ".last_air_ts<=?) OR " +
		"EXISTS (" + children + " AND cs.type='season' AND cs.adult=0 AND cs.release_known=1 AND cs.released_ts<=? LIMIT 1 OFFSET 0) OR " +
		"(" + alias + ".leaf_count>0 AND " + alias + ".last_air_ts=0 AND NOT EXISTS (" + children + " AND cs.type IN ('season','episode') LIMIT 1 OFFSET 0))))"
	return clause, []any{cutoff, nowTS, nowTS}
}

// showGateSQL applies the premiere window to series discovery. With a feed,
// older series bypass the episode check, and retained evidence can establish
// a premiere before the first episode is mirrored. The date fallback uses
// stored airing metadata for older series.
func (c *Catalog) showGateSQL(alias string, f core.Filter, nowTS int64) (string, []any) {
	if f.ShowGateCutoff == 0 || (f.GatePolicy == "" && !f.GateShowAired) {
		return "", nil
	}
	gNow := gateNowTS(f, nowTS)
	episodeEvidence, episodeArgs := gateEvidenceSQL("ce.key", f)
	airedEpisodes := c.airedShowEpisodesSQL(alias)
	if f.GateShowAired {
		// A settled series can use the summary that sync already mirrored.
		// During the premiere window an aired episode still needs evidence.
		if f.GatePolicy == "" {
			episodeEvidence = "EXISTS (SELECT 1 FROM availability_releases ar WHERE ar.rating_key=ce.key AND ar.state='verified' LIMIT 1 OFFSET 0)"
			episodeArgs = nil
		}
		summary, summaryArgs := c.settledShowSummarySQL(alias, f.ShowGateCutoff, gNow)
		clause := "(" + alias + ".manual_type<>'' OR " + summary + " OR EXISTS (" + airedEpisodes +
			" AND (+" + alias + ".released_ts<=? OR " + episodeEvidence + ") LIMIT 1 OFFSET 0))"
		return clause, append(append(summaryArgs, gNow, f.ShowGateCutoff), episodeArgs...)
	}
	epCutoff := f.EpisodeGateCutoff
	if epCutoff == 0 {
		epCutoff = f.ShowGateCutoff
	}
	synthKey := fmt.Sprintf("(%d+(%s.key-%d)*10000000)", int64(core.EpisodeKey(0, 1, 1)), alias, int64(core.ShowKey(0)))
	synthEvidence, synthArgs := gateEvidenceSQL(synthKey, f)
	clause := "(+" + alias + ".released_ts<=? OR +" + alias + ".released_ts>? OR " +
		"EXISTS (" + airedEpisodes + " AND (+ce.released_ts<=? OR " + episodeEvidence + ") LIMIT 1 OFFSET 0) OR " +
		"(NOT EXISTS (SELECT 1 FROM catalog_titles ce" + c.indexedBy("catalog_titles_show") + " WHERE ce.show_key=" + alias + ".key AND ce.type='episode' AND ce.season>0 LIMIT 1 OFFSET 0) AND " + synthEvidence + "))"
	args := append([]any{f.ShowGateCutoff, gNow, gNow, epCutoff}, episodeArgs...)
	args = append(args, synthArgs...)
	return clause, args
}

// A playback pin can provide premiere evidence for a show that has aired.
// Keep the requirement for prior airing outside the pin bypass in discovery.
func (c *Catalog) gateWithPlaybackPins(ctx context.Context, alias, predicate string, f core.Filter, nowTS int64, args []any) (string, []any) {
	gate := c.orPlaybackPin(ctx, alias, predicate)
	if gate != predicate && f.GateShowAired && (f.Type == "" || f.Type == core.TypeShow) {
		gNow := gateNowTS(f, nowTS)
		summary, summaryArgs := c.settledShowSummarySQL(alias, f.ShowGateCutoff, gNow)
		gate = "(" + gate + " AND (" + alias + ".type<>'show' OR " + alias + ".manual_type<>'' OR " + summary + " OR EXISTS (" +
			c.airedShowEpisodesSQL(alias) + " LIMIT 1 OFFSET 0)))"
		args = append(append(args, summaryArgs...), gNow)
	}
	return gate, args
}

// episodeGateSQL builds the sticky release-gate clause for an episode row.
func episodeGateSQL(alias string, f core.Filter, nowTS int64) (string, []any) {
	if f.GatePolicy == "" || f.EpisodeGateCutoff == 0 {
		return "", nil
	}
	gNow := gateNowTS(f, nowTS)
	evidence, evidenceArgs := gateEvidenceSQL(alias+".key", f)
	clause := "(+" + alias + ".released_ts<=? OR +" + alias + ".released_ts>? OR " + evidence
	args := append([]any{f.EpisodeGateCutoff, gNow}, evidenceArgs...)
	if len(f.AvailabilityKeepKeys) > 0 {
		clause += " OR +" + alias + ".key IN (" + placeholders(len(f.AvailabilityKeepKeys)) + ")"
		for _, k := range f.AvailabilityKeepKeys {
			args = append(args, k)
		}
	}
	clause += ")"
	return clause, args
}

// browseGateConds returns the sticky availability_gate SQL predicates for
// browseWhere on table alias "t".
func (c *Catalog) browseGateConds(f core.Filter, nowTS int64) ([]string, []any) {
	if f.GatePolicy == "" && !f.GateShowAired {
		return nil, nil
	}
	var conds []string
	var args []any
	if f.Type == "" || f.Type == core.TypeMovie {
		if mc, ma := movieGateSQL("t", f, nowTS); mc != "" {
			if f.Type == core.TypeMovie {
				conds = append(conds, mc)
			} else {
				conds = append(conds, "(t.type<>'movie' OR "+mc+")")
			}
			args = append(args, ma...)
		}
	}
	if f.Type == "" || f.Type == core.TypeShow {
		if sc, sa := c.showGateSQL("t", f, nowTS); sc != "" {
			if f.Type == core.TypeShow {
				conds = append(conds, sc)
			} else {
				conds = append(conds, "(t.type<>'show' OR "+sc+")")
			}
			args = append(args, sa...)
		}
	}
	if (f.Type == core.TypeEpisode || f.Type == core.TypeSeason) && f.ShowGateCutoff != 0 {
		if sc, sa := c.showGateSQL("gsh", f, nowTS); sc != "" {
			conds = append(conds, "EXISTS (SELECT 1 FROM catalog_titles gsh WHERE gsh.key=t.show_key AND "+sc+" LIMIT 1 OFFSET 0)")
			args = append(args, sa...)
		}
	}
	if (f.Type == "" || f.Type == core.TypeEpisode) && f.EpisodeGateCutoff != 0 {
		if ec, ea := episodeGateSQL("t", f, nowTS); ec != "" {
			if f.Type == "" {
				ec = "(t.type<>'episode' OR " + ec + ")"
			}
			conds = append(conds, ec)
			args = append(args, ea...)
		}
	}
	return conds, args
}

// searchGateConds builds the SQL availability predicate across movie, show,
// season, and episode rows for Search queries when WithGateFilter is set on ctx.
func (c *Catalog) searchGateConds(ctx context.Context, alias string) (string, []any) {
	f, ok := GateFilterFrom(ctx)
	if !ok {
		return "", nil
	}
	nowTS := c.now().Unix()
	var parts []string
	var args []any
	if f.GatePolicy != "" || f.GateShowAired {
		if mc, ma := movieGateSQL(alias, f, nowTS); mc != "" {
			parts = append(parts, "("+alias+".type<>'movie' OR "+mc+")")
			args = append(args, ma...)
		}
		if sc, sa := c.showGateSQL(alias, f, nowTS); sc != "" {
			parts = append(parts, "("+alias+".type<>'show' OR "+sc+")")
			args = append(args, sa...)
		}
		if f.ShowGateCutoff != 0 {
			if sc, sa := c.showGateSQL("gsh", f, nowTS); sc != "" {
				parts = append(parts, "("+alias+".type NOT IN ('season','episode') OR EXISTS (SELECT 1 FROM catalog_titles gsh WHERE gsh.key="+alias+".show_key AND "+sc+" LIMIT 1 OFFSET 0))")
				args = append(args, sa...)
			}
		}
		if ec, ea := episodeGateSQL(alias, f, nowTS); ec != "" {
			parts = append(parts, "("+alias+".type<>'episode' OR "+ec+")")
			args = append(args, ea...)
		}
	}
	if f.DigitalDiscovery && f.HiddenMovieSeq == 0 {
		digital, digitalArgs := c.digitalDiscoverySQL(alias, f, c.now(), nowTS)
		parts = append(parts, digital)
		args = append(args, digitalArgs...)
	}
	for _, hidden := range []struct {
		kind string
		seq  int64
	}{
		{"movie", f.HiddenMovieSeq},
		{"show", f.HiddenShowSeq},
		{"episode", f.HiddenEpisodeSeq},
	} {
		if hidden.seq != 0 {
			parts = append(parts, "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind=? AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key="+alias+".key LIMIT 1 OFFSET 0)")
			args = append(args, hidden.kind, hidden.seq, hidden.seq)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return c.gateWithPlaybackPins(ctx, alias, "("+strings.Join(parts, " AND ")+")", f, nowTS, args)
}

// publishedShowRows probes the requested keys before evaluating the shared
// paging gate. This keeps either engine from driving the query by release
// date or scanning other shows for a small response.
func (c *Catalog) publishedShowRows(ctx context.Context, keys []core.RatingKey, f core.Filter, columns string) (string, []any) {
	gate, gateArgs := c.publishedShowCondition(ctx, "t", f)
	return keyedTitleRows(c.db, columns, "", gate) + " /* published discovery shows */", append([]any{ratingKeyJSON(keys)}, gateArgs...)
}

func (c *Catalog) publishedShowCondition(ctx context.Context, alias string, f core.Filter) (string, []any) {
	now := c.now().Unix()
	gate, gateArgs := c.showGateSQL(alias, f, now)
	if f.GateShowAired {
		gate, gateArgs = c.gateWithPlaybackPins(ctx, alias, gate, f, now, gateArgs)
	}
	return gate, gateArgs
}

// PublishedDiscoveryEvidence checks show and release evidence for one batch.
func (c *Catalog) PublishedDiscoveryEvidence(ctx context.Context, shows, releases []core.RatingKey, f core.Filter) (map[core.RatingKey]core.PublishedDiscoveryEvidence, error) {
	evidence := make(map[core.RatingKey]core.PublishedDiscoveryEvidence)
	if proofs := c.searchShowEvidence(ctx, f, c.writeGen.Load()); proofs != nil && len(shows) > 0 {
		var unresolved []core.RatingKey
		for _, key := range shows {
			if admitted, known := proofs.Load(key); known {
				evidence[key] = core.PublishedDiscoveryEvidence{Admitted: admitted.(bool)}
			} else {
				unresolved = append(unresolved, key)
			}
		}
		shows = unresolved
	}
	if len(releases) == 0 {
		visible, err := c.PublishedDiscoveryShows(ctx, shows, f)
		if err != nil {
			return nil, err
		}
		for key := range visible {
			evidence[key] = core.PublishedDiscoveryEvidence{Admitted: true}
		}
		return evidence, nil
	}
	var queries []string
	var args []any
	if len(shows) > 0 {
		query, showArgs := c.publishedShowRows(ctx, shows, f, "t.key,TRUE,FALSE,CAST(0 AS BIGINT),FALSE")
		queries = append(queries, query)
		args = append(args, showArgs...)
	}
	if len(releases) > 0 && f.GatePolicy != "" {
		source := "SELECT CAST(value AS BIGINT) AS key FROM json_each(?)"
		if store.DialectOf(c.db) == store.Postgres {
			source = "SELECT CAST(value AS BIGINT) AS key FROM json_array_elements_text(CAST(? AS JSON))"
		}
		gate, gateArgs := gateEvidenceSQL("requested.key", f)
		// Start from the requested keys so admissions for unmirrored releases
		// (including provisional observations) still count.
		admitted, home := "TRUE", "FALSE,CAST(0 AS BIGINT),FALSE"
		join := ""
		where := " WHERE " + gate
		if f.DigitalDateEvidence || f.DigitalDiscovery {
			admitted = gate
			args = append(args, gateArgs...)
			home = "h.key IS NOT NULL,COALESCE(h.earliest_ts,0),EXISTS (SELECT 1 FROM catalog_home_release_sources hsrc WHERE hsrc.key=requested.key LIMIT 1 OFFSET 0)"
			join = " LEFT JOIN catalog_home_release h ON h.key=requested.key AND h.checked=1"
			where = ""
		}
		queries = append(queries, "SELECT requested.key,"+admitted+","+home+" FROM ("+source+") requested"+join+where)
		args = append(args, ratingKeyJSON(releases))
		if where != "" {
			args = append(args, gateArgs...)
		}
	}
	if len(queries) == 0 {
		return evidence, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), strings.Join(queries, " UNION ALL "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var row core.PublishedDiscoveryEvidence
		var home int64
		if err := rows.Scan(&key, &row.Admitted, &row.HomeChecked, &home, &row.HomeObserved); err != nil {
			return nil, err
		}
		if home != 0 {
			row.HomeReleased = time.Unix(home, 0).UTC()
		}
		evidence[key] = row
	}
	return evidence, rows.Err()
}

// PublishedDiscoveryShows checks series keys with the catalogue paging predicate.
func (c *Catalog) PublishedDiscoveryShows(ctx context.Context, keys []core.RatingKey, f core.Filter) (map[core.RatingKey]bool, error) {
	visible := make(map[core.RatingKey]bool, len(keys))
	if len(keys) == 0 {
		return visible, nil
	}
	query, args := c.publishedShowRows(ctx, keys, f, "t.key")
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		visible[key] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return visible, nil
}
