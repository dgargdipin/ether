package catalog

import "strconv"

type seasonProjection struct {
	premiere string
	added    string
	eligible string
	listable string
}

func seasonEpisodes(alias string) string {
	return seasonEpisodeRows(alias, "")
}

func seasonEpisodeRows(alias, hint string) string {
	return " FROM catalog_titles air_ep" + hint + " WHERE air_ep.type='episode' AND air_ep.show_key=" + alias + ".show_key AND air_ep.season=" + alias + ".season"
}

func seasonAddedDateSQL(alias, asOf string) string {
	return "COALESCE(" + nullableSeasonAddedDateSQL(alias, asOf) + ",0)"
}

func nullableSeasonAddedDateSQL(alias, asOf string) string {
	return nullableSeasonAddedDateFrom(alias, asOf, seasonEpisodes(alias))
}

func nullableSeasonAddedDateFrom(alias, asOf, episodes string) string {
	return "COALESCE((SELECT air_ep.released_ts" + episodes +
		" AND air_ep.release_known=1 AND air_ep.released_ts<=" + asOf + " ORDER BY air_ep.released_ts DESC LIMIT 1)," +
		" CASE WHEN " + alias + ".release_known=1 AND " + alias + ".released_ts<=" + asOf + " THEN " + alias + ".released_ts END)"
}

// seasonDates shares the indexed episode ranges between membership, ordering
// and hydration. Membership probes for one eligible episode, while hydration
// counts the eligible episodes for the seasons it returns.
func seasonDates(alias string, now int64, episodeHint, airedHint, scope string) seasonProjection {
	asOf := strconv.FormatInt(now, 10)
	episodes := seasonEpisodeRows(alias, episodeHint) + scope
	dated := seasonEpisodeRows(alias, airedHint) + scope
	if airedHint != "" {
		// Match the covering index predicate. Adult is non-null, including
		// for the added-date projection, which counts all known releases.
		dated += " AND air_ep.adult IS NOT NULL"
	}
	aired := dated + " AND air_ep.adult=0 AND air_ep.release_known=1 AND air_ep.released_ts<=" + asOf
	premiered := alias + ".release_known=1 AND " + alias + ".released_ts<=" + asOf
	hasAired := "EXISTS (SELECT 1" + aired + " LIMIT 1 OFFSET 0)"
	noMirror := "NOT EXISTS (SELECT 1" + episodes + " LIMIT 1 OFFSET 0)"
	fallback := "(" + alias + ".child_count>0 AND " + noMirror + ")"
	premiere := "COALESCE(CASE WHEN " + alias + ".release_known=1 THEN " + alias + ".released_ts END, (SELECT air_ep.released_ts" + aired + " ORDER BY air_ep.released_ts ASC LIMIT 1))"
	return seasonProjection{
		premiere: premiere,
		added:    nullableSeasonAddedDateFrom(alias, asOf, dated),
		eligible: "CASE WHEN " + noMirror + " THEN CASE WHEN " + premiered + " THEN " + alias + ".child_count ELSE 0 END" +
			" WHEN " + alias + ".release_known=0 OR (" + premiered + ") THEN (SELECT COUNT(*)" + aired + ") ELSE 0 END",
		listable: "((" + premiered + ") AND (" + hasAired + " OR " + fallback + " OR " + alias + ".manual_type='season'))" +
			" OR (" + alias + ".season=0 AND " + alias + ".release_known=0 AND (" + hasAired + " OR " + alias + ".manual_type='season'))",
	}
}

func (c *Catalog) seasonDates(alias string, now int64) seasonProjection {
	return seasonDates(alias, now, c.indexedBy("catalog_titles_show"), c.indexedBy("catalog_titles_episode_counts"), "")
}
