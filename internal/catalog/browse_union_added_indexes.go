package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_union_added_order"
	store.RegisterAfter(component, "catalog")
	const dateIndexes = `
CREATE INDEX catalog_titles_union_movie_added ON catalog_titles(released_ts DESC,key ASC) WHERE type='movie';
CREATE INDEX catalog_titles_union_movie_added_asc ON catalog_titles(released_ts ASC,key ASC) WHERE type='movie';
CREATE INDEX catalog_titles_union_show_added ON catalog_titles(show_added_ts DESC,key ASC) WHERE type='show';
CREATE INDEX catalog_titles_union_show_added_asc ON catalog_titles(show_added_ts ASC,key ASC) WHERE type='show';
CREATE INDEX catalog_titles_union_movie_unknown_added ON catalog_titles(key) WHERE type='movie' AND release_known=0;
CREATE INDEX catalog_order_episode_next_date ON catalog_order_episodes(air_date);
CREATE INDEX catalog_order_season_next_date ON catalog_order_seasons(air_date);
`
	store.Register(component, 1, dateIndexes)
	store.RegisterDialect(component, 1, store.Postgres, strings.ReplaceAll(dateIndexes, " DESC,", " DESC NULLS LAST,"))
	store.Register(component, 2, `
CREATE INDEX catalog_release_evidence_known_cache_expiry ON catalog_release_evidence(policy,cache_until,rating_key) WHERE cached>=0;
CREATE INDEX catalog_titles_union_year ON catalog_titles(year,key) WHERE type IN ('movie','show') AND adult=0;
CREATE INDEX catalog_titles_union_rating ON catalog_titles(content_rating_rank,key) WHERE type IN ('movie','show') AND adult=0;
`)
}
