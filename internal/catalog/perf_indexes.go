package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// Partial artwork lookup indexes for restricted-viewer CDN checks (issue #598),
	// and a non-adult episode release index covering show_key so upcoming/recent
	// episode counts and shelves seek episodes first and probe shows by PK.
	store.Register("catalog", 62, `
CREATE INDEX IF NOT EXISTS catalog_titles_artwork_poster ON catalog_titles(poster, key) WHERE adult=0 AND poster<>'';
CREATE INDEX IF NOT EXISTS catalog_titles_artwork_backdrop ON catalog_titles(backdrop, key) WHERE adult=0 AND backdrop<>'';
CREATE INDEX IF NOT EXISTS catalog_titles_artwork_still ON catalog_titles(still, key) WHERE adult=0 AND still<>'';
CREATE INDEX IF NOT EXISTS catalog_titles_artwork_logo ON catalog_titles(logo, key) WHERE adult=0 AND logo<>'';
CREATE INDEX IF NOT EXISTS catalog_titles_episode_release ON catalog_titles(released_ts DESC, key ASC, show_key) WHERE type='episode' AND release_known=1 AND adult=0;`)
	// Keep the recorded version for beta.7 upgrades. Version 109 builds
	// the final covering index directly on installations that skipped 106.
	store.Register("catalog", 106, "")
	// Episode listings and gated counts both require a parent. Make that
	// condition part of the ordered PostgreSQL index predicate, so it need
	// not be applied after the date seek. Cover the enforcement rating read
	// by restricted episode pages and counts. The general recent index still
	// covers release reads that don't require a parent.
	store.Register("catalog", 109, "")
	store.RegisterDialect("catalog", 109, store.Postgres, `
DROP INDEX IF EXISTS catalog_titles_episode_release;
CREATE INDEX catalog_titles_episode_release ON catalog_titles(released_ts DESC, key ASC)
INCLUDE (show_key, content_rating, content_rating_rank, enforcement_rating)
WHERE type='episode' AND release_known=1 AND adult=0 AND show_key<>0;`)
	store.Register("catalog", 91, `
CREATE INDEX catalog_titles_episode_name_asc ON catalog_titles(sort_title, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_titles_episode_name_desc ON catalog_titles(sort_title DESC, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_titles_episode_date_asc ON catalog_titles(released_ts, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_titles_episode_date_desc ON catalog_titles(released_ts DESC, key) WHERE type='episode' AND adult=0;`)
	store.RegisterAfter("catalog_season_read_index", "catalog")
	store.Register("catalog_season_read_index", 1, `
CREATE INDEX catalog_titles_season_aired_count ON catalog_titles(show_key, season, released_ts)
WHERE type='episode' AND adult=0 AND release_known=1 AND key<5000000000000000;`)
}
