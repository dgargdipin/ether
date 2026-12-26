package catalog

import "github.com/braedonsaunders/ether/internal/store"

// canonicalEpisodeMembership admits provider episodes under a known season
// header. Legacy mirrors may have just a few headers, or none at all: only a
// detailed TMDB show with all its regular season summaries can exclude a
// headerless regular episode. The episode remains directly addressable by key.
// Alternate order projections, local/manual children and Specials retain their
// own membership.
func (c *Catalog) canonicalEpisodeMembership(alias, showKey string) string {
	ep := alias + "."
	parentLimit := ""
	if store.DialectOf(c.db) == store.Postgres {
		// Keep the parent check correlated with this show's season. An
		// unbounded EXISTS can become a hash of the whole season index.
		parentLimit = " LIMIT 1 OFFSET 0"
	}
	return `(CASE WHEN EXISTS (
		SELECT 1 FROM catalog_titles parent` + c.indexedBy("catalog_titles_show_seasons") + `
		WHERE parent.show_key=` + ep + `show_key AND parent.type='season' AND parent.season=` + ep + `season
		  AND parent.key<3900000000000000` + parentLimit + `
	) THEN TRUE ELSE ` + c.canonicalHeaderlessEpisodeMembership(alias, showKey) + ` END)`
}

// The caller can bind showKey once per show so the header count is not
// correlated with each of its episode rows.
func (c *Catalog) canonicalHeaderlessEpisodeMembership(alias, showKey string) string {
	ep := alias + "."
	return `(CASE
		WHEN ` + ep + `season=0 OR ` + ep + `key>=5000000000000000 OR ` + ep + `manual_type<>'' OR ` + ep + `attached_source<>0 THEN TRUE
		ELSE NOT EXISTS (
			SELECT 1 FROM catalog_titles show WHERE show.key=` + showKey + ` AND show.type='show'
			  AND show.detail=1 AND show.tmdb_id>0 AND show.manual_type='' AND show.child_count>0
			  AND show.child_count=(
				SELECT COUNT(*) FROM catalog_titles summary` + c.indexedBy("catalog_titles_show_seasons") + `
				WHERE summary.show_key=show.key AND summary.type='season' AND summary.season>0
				  AND summary.key<3900000000000000 AND summary.tmdb_id>0 AND summary.manual_type=''
			  )
		)
	END)`
}
