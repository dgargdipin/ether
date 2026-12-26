package networkindex

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const facetSchema = `
CREATE TABLE network_index_facets (
 key BIGINT NOT NULL, scope TEXT NOT NULL, studio TEXT NOT NULL,
 genre TEXT NOT NULL, year BIGINT NOT NULL, rating_rank BIGINT NOT NULL,
 PRIMARY KEY(key,scope,studio,genre)
);
CREATE INDEX network_index_facets_year ON network_index_facets(scope,studio,genre,year,rating_rank,key);
CREATE INDEX network_index_facets_rating ON network_index_facets(scope,studio,genre,rating_rank,year,key);
`

const facetInsert = "INSERT INTO network_index_facets(key,scope,studio,genre,year,rating_rank) "
const facetInsertTail = " ON CONFLICT(key,scope,studio,genre) DO NOTHING;"
const facetGenreDelete = "DELETE FROM network_index_facets WHERE key=OLD.key AND genre<>'' AND genre="

func facetMembers(input, fold string) string {
	return facetInsert + facetMemberRows(input, fold) + facetInsertTail
}

func facetMemberRows(input, fold string) string {
	// One empty-genre row covers year and rating rules irrespective of genre.
	from := " FROM " + input + " JOIN catalog_titles t ON t.key=m.key"
	return "SELECT m.key,m.scope,m.studio,'',t.year,m.rating_rank" + from +
		" UNION ALL SELECT m.key,m.scope,m.studio," + fold + "(g.genre),t.year,m.rating_rank" + from +
		" JOIN catalog_genres g ON g.key=m.key WHERE g.genre<>''"
}

func facetGenreAdded(fold string) string {
	return facetInsert + "SELECT m.key,m.scope,m.studio," + fold + "(NEW.genre),t.year,m.rating_rank" +
		" FROM network_index_members m JOIN catalog_titles t ON t.key=m.key WHERE m.key=NEW.key AND NEW.genre<>''" + facetInsertTail
}

func facetGenreRemoved(fold string) string {
	return facetGenreDelete + fold + "(OLD.genre)" +
		" AND NOT EXISTS (SELECT 1 FROM catalog_genres g WHERE g.key=OLD.key AND " + fold + "(g.genre)=" + fold + "(OLD.genre));"
}

func sqliteFacetTriggers() string {
	const fold = "LOWER"
	addSQLite := facetGenreAdded(fold) + sqliteBumpChangedPresence
	delSQLite := facetGenreRemoved(fold) + sqliteBumpChangedPresence
	const updateYear = "UPDATE network_index_facets SET year=NEW.year WHERE key=NEW.key;"
	return "CREATE TRIGGER IF NOT EXISTS network_facet_member_add AFTER INSERT ON network_index_members WHEN NOT " + membershipBatchActive + " BEGIN " +
		facetMembers("(SELECT NEW.key AS key,NEW.scope AS scope,NEW.studio AS studio,NEW.rating_rank AS rating_rank) m", "LOWER") + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_facet_member_remove AFTER DELETE ON network_index_members WHEN NOT " + membershipBatchActive + " BEGIN " +
		"DELETE FROM network_index_facets WHERE key=OLD.key AND scope=OLD.scope AND studio=OLD.studio; END;" +
		"CREATE TRIGGER IF NOT EXISTS a_network_facet_genre_add AFTER INSERT ON catalog_genres WHEN NOT " + titleBatchSQLite + " BEGIN " + addSQLite + " END;" +
		"CREATE TRIGGER IF NOT EXISTS a_network_facet_genre_remove AFTER DELETE ON catalog_genres WHEN NOT " + titleBatchSQLite + " BEGIN " + delSQLite + " END;" +
		"CREATE TRIGGER IF NOT EXISTS a_network_facet_genre_update AFTER UPDATE OF key,genre ON catalog_genres " +
		"WHEN NOT " + titleBatchSQLite + " AND (OLD.key IS NOT NEW.key OR OLD.genre IS NOT NEW.genre) BEGIN " + delSQLite + addSQLite + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_facet_year AFTER UPDATE OF year ON catalog_titles " +
		"WHEN NOT " + titleBatchSQLite + " AND NEW.type='show' AND OLD.year IS NOT NEW.year BEGIN " + updateYear + " END;"
}

func postgresFacetTriggers() string {
	const updateYear = "UPDATE network_index_facets SET year=NEW.year WHERE key=NEW.key;"
	return "CREATE FUNCTION network_facet_member_add() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
		facetMembers("changed m", "LOWER") + " RETURN NULL; END $$;" +
		"CREATE OR REPLACE TRIGGER network_facet_member_add AFTER INSERT ON network_index_members REFERENCING NEW TABLE AS changed " +
		"FOR EACH STATEMENT EXECUTE FUNCTION network_facet_member_add();" +
		"CREATE FUNCTION network_facet_member_remove() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
		"DELETE FROM network_index_facets f USING changed m WHERE f.key=m.key AND f.scope=m.scope AND f.studio=m.studio; RETURN NULL; END $$;" +
		"CREATE OR REPLACE TRIGGER network_facet_member_remove AFTER DELETE ON network_index_members REFERENCING OLD TABLE AS changed " +
		"FOR EACH STATEMENT EXECUTE FUNCTION network_facet_member_remove();" +
		"CREATE FUNCTION network_facet_genre() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
		"IF TG_OP<>'INSERT' THEN PERFORM 1 FROM catalog_titles WHERE key=OLD.key AND type='show' FOR NO KEY UPDATE; " +
		"IF FOUND THEN " + facetGenreRemoved("LOWER") + pgBumpChangedPresence + " END IF; END IF;" +
		"IF TG_OP<>'DELETE' THEN PERFORM 1 FROM catalog_titles WHERE key=NEW.key AND type='show' FOR NO KEY UPDATE; " +
		"IF FOUND THEN " + facetGenreAdded("LOWER") + pgBumpChangedPresence + " END IF; END IF;" +
		"RETURN NULL; END $$;" +
		"CREATE OR REPLACE TRIGGER a_network_facet_genre AFTER INSERT OR DELETE ON catalog_genres " +
		"FOR EACH ROW EXECUTE FUNCTION network_facet_genre();" +
		"CREATE OR REPLACE TRIGGER a_network_facet_genre_update AFTER UPDATE OF key,genre ON catalog_genres " +
		"FOR EACH ROW WHEN (OLD.key IS DISTINCT FROM NEW.key OR OLD.genre IS DISTINCT FROM NEW.genre) EXECUTE FUNCTION network_facet_genre();" +
		"CREATE FUNCTION network_facet_year() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
		updateYear + " RETURN NULL; END $$;" +
		"CREATE OR REPLACE TRIGGER network_facet_year AFTER UPDATE OF year ON catalog_titles " +
		"FOR EACH ROW WHEN (NEW.type='show' AND OLD.year IS DISTINCT FROM NEW.year) EXECUTE FUNCTION network_facet_year();"
}

func init() {
	store.RegisterLocalTable("network_index_facets")
	store.RegisterRestore("network_index_zzz_facets", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return store.RebuildPostgresRestoreTables(ctx, tx, []string{"network_index_facets"},
					"TRUNCATE network_index_facets", facetMembers("network_index_members m", "LOWER"))
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM network_index_facets"); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, facetMembers("network_index_members m", "LOWER"))
			return err
		}, nil
	}, "network_index_facets")
}
