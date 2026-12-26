package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// The title publisher and the credit-rank projection already write the
	// canonical title key. The views expose that key to search without copying
	// the catalogue or rewriting these tables during a PostgreSQL upgrade.
	const component = "catalog_search_source_keys"
	store.RegisterAfter(component, "catalog", "catalog_person_title_rank_pg")
	store.Register(component, 1, `
CREATE VIEW catalog_search_titles AS
	SELECT t.*, t.key AS canonical_key FROM catalog_titles t;
CREATE VIEW catalog_search_credits AS
	SELECT r.person_tmdb,r.type,r.popularity,r.key AS canonical_key FROM catalog_person_title_rank r;
`)
}
