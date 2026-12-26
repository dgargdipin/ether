package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// Released indexes, all retired since (title_indexes.go).
	store.RegisterAfter("catalog_client_sort", "catalog")
	store.Register("catalog_client_sort", 1, `
CREATE INDEX catalog_client_sort_year_asc ON catalog_titles(type,adult,year ASC,key ASC);
CREATE INDEX catalog_client_sort_year_desc ON catalog_titles(type,adult,year DESC,key ASC);
CREATE INDEX catalog_client_sort_rating_asc ON catalog_titles(type,adult,rating ASC,key ASC);
CREATE INDEX catalog_client_sort_rating_desc ON catalog_titles(type,adult,rating DESC,key ASC);
CREATE INDEX catalog_client_sort_runtime_sec_asc ON catalog_titles(type,adult,runtime_sec ASC,key ASC);
CREATE INDEX catalog_client_sort_runtime_sec_desc ON catalog_titles(type,adult,runtime_sec DESC,key ASC);
CREATE INDEX catalog_client_sort_fetched_at_asc ON catalog_titles(type,adult,fetched_at ASC,key ASC);
CREATE INDEX catalog_client_sort_fetched_at_desc ON catalog_titles(type,adult,fetched_at DESC,key ASC);
`)
}
