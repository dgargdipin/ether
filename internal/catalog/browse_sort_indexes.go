package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	const component = "catalog_browse_sort"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX catalog_episode_title_index ON catalog_titles(sort_title,episode,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_season_title_index ON catalog_titles(sort_title,season,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_episode_number_asc ON catalog_titles(episode,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_number_desc ON catalog_titles(episode DESC,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_season_number_asc ON catalog_titles(season,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_number_desc ON catalog_titles(season DESC,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_browse_mixed_year ON catalog_titles(type,adult,year,sort_title,key);
`)
	// Revision 2 was shipped to the verification branch. Its index competed
	// with primary-key lookups in unrelated reads.
	store.Register(component, 2, "SELECT 1;")
	store.Register(component, 3, "DROP INDEX IF EXISTS catalog_titles_rating_key_page;")
	store.Register(component, 4, "SELECT 1;")
	// The positive rating-key expression belongs to this page query alone.
	// A key equality or range in another query cannot imply the cast
	// predicate, so these indexes cannot compete with its point lookups.
	store.RegisterDialect(component, 4, store.Postgres, `
CREATE INDEX catalog_titles_plex_key_type ON catalog_titles(type,key)
    INCLUDE (browsable,release_known,released_ts,show_key,season,child_count,manual_type)
    WHERE adult=0 AND CAST(key AS NUMERIC)>0;
CREATE INDEX catalog_titles_plex_key_roots ON catalog_titles(key)
    INCLUDE (type,browsable,release_known,released_ts)
    WHERE adult=0 AND CAST(key AS NUMERIC)>0 AND type IN ('movie','show');
`)
}
