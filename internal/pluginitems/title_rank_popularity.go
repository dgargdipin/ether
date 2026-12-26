package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	titleRankPopularityMigration = "pluginitems_title_rank_popularity"
	titleRankPopularityVersion   = 2
	titleRankPopularityFunction  = "plugin_title_rank_popularity"
)

func init() {
	store.RegisterAfterVersion(titleRankPopularityMigration, 1, "pluginitems", 1)
	store.Register(titleRankPopularityMigration, 1, "SELECT 1;")
	// Keep the function as a planner expression so it matches the index.
	// Its SQL shares the original rank's NUMERIC parsing and precision.
	store.RegisterDialect(titleRankPopularityMigration, 1, store.Postgres,
		"CREATE FUNCTION "+titleRankPopularityFunction+"(fields text) RETURNS numeric "+
			"LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SET search_path = pg_catalog AS $$\n"+
			"SELECT "+titleRankPopularitySQL(true, "fields")+"\n$$;")

	// Index-only migrations build after listening on both engines. The
	// expression indexes rank existing rows and follow edits to fields.
	store.Register(titleRankPopularityMigration, titleRankPopularityVersion, titleRankPopularityDDL(false))
	store.RegisterDialect(titleRankPopularityMigration, titleRankPopularityVersion, store.Postgres, titleRankPopularityDDL(true))
}

func titleRankPopularitySQL(postgres bool, document string) string {
	return positiveRankFieldSQL(postgres, document, []string{"popularity", "fans", "listeners"}, false)
}

func titleRankPopularityIndex(desc bool) string {
	if desc {
		return "plugin_items_union_popularity_desc"
	}
	return "plugin_items_union_popularity_asc"
}

func titleRankPopularityDDL(postgres bool) string {
	value := "(" + titleRankPopularitySQL(false, "fields") + ")"
	if postgres {
		value = titleRankPopularityFunction + "(fields)"
	}
	var ddl strings.Builder
	for _, desc := range []bool{false, true} {
		direction := " ASC"
		if desc {
			direction = " DESC"
		}
		if postgres {
			direction += " NULLS LAST"
		}
		ddl.WriteString("CREATE INDEX IF NOT EXISTS " + titleRankPopularityIndex(desc) +
			" ON plugin_items(library_id," + value + direction + ",(" + pluginRatingKeySQL("seq") + "));")
	}
	return ddl.String()
}
