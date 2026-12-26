package catalog

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// catalog_show_episodes keeps, per series, how many of its stored episodes a
// whole-library listing can show once aired: non-adult with a known release
// (released_ts<>0, which release_known is generated from).
// Triggers keep it current, so a listing's total is a sum over the series its
// filter admits, less the few episodes not yet aired, instead of a join over
// every stored episode.
func init() {
	store.Register("catalog", 24, `
CREATE TABLE catalog_show_episodes(show_key INTEGER PRIMARY KEY, known INTEGER NOT NULL);
INSERT INTO catalog_show_episodes(show_key, known)
 SELECT show_key, COUNT(*) FROM catalog_titles WHERE type='episode' AND adult=0 AND released_ts<>0 AND show_key<>0 GROUP BY show_key;
`+sqliteShowEpisodeCountTriggers(""))
	store.RegisterDialect("catalog", 24, store.Postgres, `
CREATE TABLE catalog_show_episodes(show_key BIGINT PRIMARY KEY, known BIGINT NOT NULL);
INSERT INTO catalog_show_episodes(show_key, known)
 SELECT show_key, COUNT(*) FROM catalog_titles WHERE type='episode' AND adult=0 AND released_ts<>0 AND show_key<>0 GROUP BY show_key;
CREATE FUNCTION catalog_show_episodes_count() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP IN ('UPDATE','DELETE') AND OLD.type='episode' AND OLD.adult=0 AND OLD.released_ts<>0 AND OLD.show_key<>0 THEN
  UPDATE catalog_show_episodes SET known=known-1 WHERE show_key=OLD.show_key;
 END IF;
 IF TG_OP IN ('INSERT','UPDATE') AND NEW.type='episode' AND NEW.adult=0 AND NEW.released_ts<>0 AND NEW.show_key<>0 THEN
  INSERT INTO catalog_show_episodes(show_key, known) VALUES (NEW.show_key, 1)
   ON CONFLICT(show_key) DO UPDATE SET known=catalog_show_episodes.known+1;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_show_episodes_count AFTER INSERT OR DELETE OR UPDATE OF type, adult, released_ts, show_key ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_show_episodes_count();`)
}

func sqliteShowEpisodeCountTriggers(guard string) string {
	oldMember, newMember := episodeRatingsMember("old"), episodeRatingsMember("new")
	return `CREATE TRIGGER catalog_show_episodes_insert AFTER INSERT ON catalog_titles
WHEN ` + newMember + guard + ` BEGIN
 INSERT INTO catalog_show_episodes(show_key, known) VALUES (new.show_key, 1)
  ON CONFLICT(show_key) DO UPDATE SET known=known+1;
END;
CREATE TRIGGER catalog_show_episodes_delete AFTER DELETE ON catalog_titles
WHEN ` + oldMember + ` BEGIN
 UPDATE catalog_show_episodes SET known=known-1 WHERE show_key=old.show_key;
END;
CREATE TRIGGER catalog_show_episodes_update AFTER UPDATE OF type, adult, released_ts, show_key ON catalog_titles
WHEN (` + oldMember + `) IS NOT (` + newMember + `)
 OR old.show_key IS NOT new.show_key BEGIN
 UPDATE catalog_show_episodes SET known=known-1
  WHERE show_key=old.show_key AND old.type='episode' AND old.adult=0 AND old.released_ts<>0;
 INSERT INTO catalog_show_episodes(show_key, known)
  SELECT new.show_key, 1 WHERE ` + newMember + `
  ON CONFLICT(show_key) DO UPDATE SET known=known+1;
END;`
}

// countStoredEpisodesBySeries counts what StoredEpisodesByKey pages for a
// filter that constrains the series, and the episodes only by the viewer's
// rating cap and share filter: the sum of each admitted series' known
// episodes (under a restriction, of its rating histogram rows the
// restriction admits), less those not yet aired. ok is false when the filter
// also constrains the episodes otherwise; the caller counts those directly.
func (c *Catalog) countStoredEpisodesBySeries(ctx context.Context, f core.Filter) (int, bool, error) {
	if f.IndexedSeasons != nil || ownedLibrarySource(f) || f.EpisodeSeasonKey != 0 {
		return 0, false, nil
	}
	show, childExclude := splitStoredFilter(f, core.KindEpisode)
	// Count held shows as excluded, then add any episodes that the active
	// sessions explicitly admit. The stored tally does not carry session IDs.
	show.StepAsideSessionKeys = nil
	if f.EpisodeShowKey != 0 {
		show.IncludeKeys = []core.RatingKey{f.EpisodeShowKey}
	}
	if !c.histogramVisible(f.ChildVisibility) {
		return 0, false, nil
	}
	// The restriction's episode conditions, re-checked on the few episodes
	// subtracted below.
	vis, visArgs := c.childVisibilityConds(f.ChildVisibility)
	// The availability hidden set is the one episode condition counted here:
	// it is few episodes (the evidence window), subtracted below, where a
	// direct count would join every stored episode.
	rest := f
	clearGateFields(&rest)
	rest.HiddenEpisodeSeq, rest.AvailabilityKeepKeys = 0, nil
	rest.StepAsideProtocol, rest.StepAsideSessionKeys = "", nil
	if conds, _ := c.childFilterConds(ctx, "e", rest, nil); len(conds) > 0 {
		return 0, false, nil
	}
	if f.Group != nil && !f.Group.ParentOnly {
		return 0, false, nil
	}
	where, args, err := c.browseWhere(ctx, show)
	if err != nil {
		return 0, false, err
	}
	if f.Group != nil {
		clause, vals, err := c.compileBrowseGroup(ctx, f.Group, "t", 0, core.TypeShow)
		if err != nil {
			return 0, false, err
		}
		where += " AND (" + clause + ")"
		args = append(args, vals...)
	}
	// Evaluate the histogram and its corrections in one statement. Each
	// term sees the same committed catalogue and availability snapshot.
	sum := func(table, alias, predicate string) string {
		from := table + " " + alias + c.episodeCountShowJoin(alias)
		if f.EpisodeShowKey != 0 {
			// Seek the requested series' tally before checking its parent policy.
			key := strconv.FormatInt(int64(f.EpisodeShowKey), 10)
			predicate = alias + ".show_key=" + key + " AND " + predicate
		}
		return "SELECT COALESCE(SUM(" + alias + ".known),0) FROM " + from + " WHERE " + predicate
	}
	known := sum("catalog_show_episodes", "a", where)
	bind := append([]any(nil), args...)
	if len(vis) > 0 {
		hist, histArgs := c.childVisibilityCondsOn(f.ChildVisibility, childCols{rating: "h.content_rating", rank: "h.rating_rank", collection: "h.collection_name"})
		known = sum("catalog_show_episode_ratings", "h", strings.Join(hist, " AND ")+" AND "+where)
		bind = append(histArgs, args...)
	}
	if len(vis) == 0 && f.Group == nil {
		if query, args, ok := c.episodeLibraryKnown(ctx, show, where, args); ok {
			known, bind = query, args
		}
	}
	query := "SELECT (" + known + ")"
	subtract := func(sql string, args ...any) {
		query += " - (" + sql + ")"
		bind = append(bind, args...)
	}
	now := c.now().Unix()
	// Episodes subtracted below must pass the restriction too. Keep the
	// show lookup correlated so the unaired and recent-gate subtractions
	// can seek catalog_titles_episode_release.
	probeCond := where
	episodeArgs := append([]any{}, args...)
	if len(vis) > 0 {
		probeCond += ` AND ` + strings.Join(vis, " AND ")
		episodeArgs = append(episodeArgs, visArgs...)
	}
	episodes := c.storedEpisodeShowProbe(probeCond)
	// Unaired episodes are few; catalog_titles_episode_release reads only them.
	const stored = ` AND e.type='episode' AND e.adult=0 AND e.show_key<>0 AND `
	releaseIndex := "catalog_titles_episode_release"
	releaseWhere := " WHERE e.release_known=1 AND e.released_ts>?"
	if f.EpisodeShowKey != 0 {
		releaseIndex = "catalog_latest_show_episode"
		releaseWhere += " AND e.show_key=" + strconv.FormatInt(int64(f.EpisodeShowKey), 10)
	}
	releaseCountPrefix := "SELECT COUNT(*) FROM catalog_titles e" + c.indexedBy(releaseIndex) + releaseWhere
	releaseCount := func(after int64) string {
		query := releaseCountPrefix
		if store.DialectOf(c.db) == store.Postgres {
			// A generic plan cannot estimate how few episodes fall after an
			// unknown cutoff. Expose a day-aligned lower bound to the planner
			// while the parameter still enforces the exact cutoff.
			dayStart := time.Unix(after, 0).UTC().Truncate(24 * time.Hour).Unix()
			query += " AND e.released_ts>=" + strconv.FormatInt(min(dayStart, after), 10)
		}
		return query
	}
	subtract(releaseCount(now)+stored+episodes,
		append([]any{now}, episodeArgs...)...)
	if len(childExclude) > 0 {
		membership, vals := c.keyMembership("e.key", false, childExclude)
		vals = append(vals, now)
		subtract(`SELECT COUNT(*) FROM catalog_titles e WHERE `+membership+
			` AND e.release_known=1 AND e.released_ts<=?`+stored+episodes,
			append(vals, episodeArgs...)...)
	}

	// Playback pins override the release and availability gates. The
	// histogram already includes aired pins, so add only unknown and
	// unaired pins, still subject to the same parent and child policy.
	if c.playbackPins.Load() != nil {
		if pins := c.pinSnapshot(ctx).keys; len(pins) > 0 {
			q := `SELECT COUNT(*) FROM catalog_titles e WHERE e.key IN (` + joinInts(pins) +
				`) AND (e.release_known<>1 OR e.released_ts>?)` + stored + episodes
			vals := append([]any{now}, episodeArgs...)
			if len(childExclude) > 0 {
				exclude, keys := c.keyMembership("e.key", true, childExclude)
				q += " AND " + exclude
				vals = append(vals, keys...)
			}
			query += " + (" + q + ")"
			bind = append(bind, vals...)
		}
	}

	gate, gateArgs := episodeGateSQL("e", f, now)
	if gate != "" {
		vals := []any{f.EpisodeGateCutoff, min(gateNowTS(f, now), now)}
		vals = append(vals, gateArgs...)
		q := releaseCount(f.EpisodeGateCutoff) + ` AND e.released_ts<=?
		AND NOT ` + c.orPlaybackPin(ctx, "e", gate) + stored + episodes
		vals = append(vals, episodeArgs...)
		if len(childExclude) > 0 {
			exclude, keys := c.keyMembership("e.key", true, childExclude)
			q += " AND " + exclude
			vals = append(vals, keys...)
		}
		subtract(q, vals...)
	}
	if f.HiddenEpisodeSeq != 0 {
		// Hidden episodes passing the sticky gate are the ones that have
		// not already been subtracted. Keeps and pins bypass both gates.
		vals := []any{f.HiddenEpisodeSeq, f.HiddenEpisodeSeq, now}
		q := `SELECT COUNT(*) FROM availability_hidden ah JOIN catalog_titles e ON e.key=ah.rating_key
		WHERE ah.kind='episode' AND ah.from_seq<=? AND ah.to_seq>? AND e.release_known=1 AND e.released_ts<=?` + stored + episodes +
			" AND NOT " + c.orPlaybackPin(ctx, "e", "(1=0)")
		vals = append(vals, episodeArgs...)
		if gate != "" {
			q += " AND " + gate
			vals = append(vals, gateArgs...)
		}
		for _, keys := range [][]core.RatingKey{f.AvailabilityKeepKeys, childExclude} {
			if len(keys) > 0 {
				exclude, args := c.keyMembership("e.key", true, keys)
				q += " AND " + exclude
				vals = append(vals, args...)
			}
		}
		subtract(q, vals...)
	}
	if f.StepAsideProtocol != "" && len(f.StepAsideSessionKeys) > 0 {
		where, args, err := c.storedEpisodesProbeWhere(ctx, f)
		if err != nil {
			return 0, false, err
		}
		member, keys := c.keyMembership("e.key", false, f.StepAsideSessionKeys)
		query += ` + (SELECT COUNT(*) FROM catalog_titles e WHERE ` + member + ` AND ` + where +
			` AND EXISTS (SELECT 1 FROM media_server_hidden msh WHERE msh.protocol=? AND msh.key=e.show_key))`
		bind = append(bind, keys...)
		bind = append(bind, args...)
		bind = append(bind, f.StepAsideProtocol)
	}

	var total int
	if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), query, bind, &total); err != nil {
		return 0, false, err
	}
	return max(total, 0), true, nil
}

func (c *Catalog) episodeCountShowJoin(tally string) string {
	if store.DialectOf(c.db) == store.Postgres {
		return " CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=" + tally + ".show_key LIMIT 1) t"
	}
	return " CROSS JOIN catalog_titles t NOT INDEXED ON t.key=" + tally + ".show_key"
}
