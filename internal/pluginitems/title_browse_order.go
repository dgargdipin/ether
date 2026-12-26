package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const version = 73
	for _, d := range []store.Dialect{store.SQLite, store.Postgres} {
		var ddl strings.Builder
		ddl.WriteString("CREATE INDEX IF NOT EXISTS plugin_collection_union_parts ON plugin_collection_items(collection_id,library_id,rating_key) WHERE live=1 AND part_key>0;")
		for _, collection := range []bool{false, true} {
			table, scope, key, filter := "plugin_items", "library_id", "("+pluginRatingKeySQL("seq")+")", ""
			if collection {
				table, scope, key, filter = "plugin_collection_items", "collection_id,library_id", "rating_key", " WHERE live=1"
			}
			for _, sort := range []core.SortOrder{core.SortTitle, core.SortAdded} {
				for _, desc := range []bool{false, true} {
					name, value := titleRankIndex(collection, sort, desc)
					direction := " ASC"
					if desc {
						direction = " DESC"
					}
					if d == store.Postgres {
						direction += " NULLS LAST"
					}
					ddl.WriteString("CREATE INDEX IF NOT EXISTS " + name + " ON " + table +
						"(" + scope + ",(" + value + ")" + direction + "," + key + ")" + filter + ";")
				}
			}
		}
		store.RegisterDialect("pluginitems", version, d, ddl.String())
	}
	store.Register("pluginitems", version, "SELECT 1;")
}

func titleRankIndex(collection bool, sort core.SortOrder, desc bool) (string, string) {
	prefix := "plugin_items_union_"
	if collection {
		prefix = "plugin_collection_union_"
	}
	name, value := "title", "sort_title"
	if sort == core.SortAdded {
		name, value = "added", "NULLIF(added_at,0)"
	}
	direction := "_asc"
	if desc {
		direction = "_desc"
	}
	return prefix + name + direction, value
}

func titleRankIndexSource(postgres, collection bool, sort core.SortOrder, desc bool, from string) string {
	if postgres || (sort != core.SortTitle && sort != core.SortAdded) {
		return from
	}
	// Whole-library SQLite ranks retain the ascending index. Collection
	// ranks keep their own indexes and existing order.
	name, _ := titleRankIndex(collection, sort, collection && desc)
	if collection {
		return collectionEntryJoin(false, "plugin_collection_items r INDEXED BY "+name)
	}
	return from + " INDEXED BY " + name
}
