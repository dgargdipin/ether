package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

const sqlitePersonJoined = `substr(search_terms,1,instr(search_terms,' ')-1)`
const postgresPersonJoined = `(split_part(search_terms,' ',1) COLLATE "C")`
const postgresPersonLexemes = `array_to_tsvector(array_remove(string_to_array(search_terms,' '),''))`

func init() {
	store.RegisterLocalTable("catalog_person_search_fold") // SQLite's derived Unicode mapping.
	const sqliteColumns = `
CREATE TABLE catalog_person_search_fold(lo INTEGER PRIMARY KEY, hi INTEGER NOT NULL, value TEXT);
ALTER TABLE catalog_person_names ADD COLUMN search_terms TEXT NOT NULL DEFAULT '';
`
	store.Register("catalog_bulk", 3, sqliteColumns)
	store.RegisterSQLiteApply("catalog_bulk", 3, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, sqliteColumns); err != nil {
			return err
		}
		if err := namematch.SeedSQLiteFold(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_person_names SET search_terms=`+namematch.SQLiteIndexExpression("name")); err != nil {
			return err
		}
		fold := namematch.SQLiteIndexExpression("new.name")
		_, err := tx.ExecContext(ctx, `
CREATE INDEX catalog_person_names_search_joined ON catalog_person_names (`+sqlitePersonJoined+`, credits DESC, person_tmdb) WHERE credits>0;
DROP TRIGGER catalog_person_names_fts_insert;
DROP TRIGGER catalog_person_names_fts_delete;
DROP TRIGGER catalog_person_names_fts_update;
DROP TABLE catalog_person_names_fts;
CREATE VIRTUAL TABLE catalog_person_names_fts USING fts5(search_terms, content='catalog_person_names', content_rowid='person_tmdb',
 tokenize='unicode61 remove_diacritics 0', prefix='1 2 3', detail=none, columnsize=0);
INSERT INTO catalog_person_names_fts(catalog_person_names_fts) VALUES('rebuild');

CREATE TRIGGER catalog_person_names_fts_insert AFTER INSERT ON catalog_person_names WHEN NOT EXISTS (SELECT 1 FROM catalog_fts_bulk) BEGIN
 UPDATE catalog_person_names SET search_terms=`+fold+` WHERE person_tmdb=new.person_tmdb;
 INSERT INTO catalog_person_names_fts(rowid, search_terms) SELECT person_tmdb,search_terms FROM catalog_person_names WHERE person_tmdb=new.person_tmdb;
END;
CREATE TRIGGER catalog_person_names_fts_delete AFTER DELETE ON catalog_person_names BEGIN
 INSERT INTO catalog_person_names_fts(catalog_person_names_fts, rowid, search_terms) VALUES ('delete', old.person_tmdb, old.search_terms);
END;
CREATE TRIGGER catalog_person_names_fts_update AFTER UPDATE OF name ON catalog_person_names WHEN old.name IS NOT new.name BEGIN
 INSERT INTO catalog_person_names_fts(catalog_person_names_fts, rowid, search_terms) VALUES ('delete', old.person_tmdb, old.search_terms);
 UPDATE catalog_person_names SET search_terms=`+fold+` WHERE person_tmdb=new.person_tmdb;
 INSERT INTO catalog_person_names_fts(rowid, search_terms) SELECT person_tmdb,search_terms FROM catalog_person_names WHERE person_tmdb=new.person_tmdb;
END;`)
		return err
	})
	store.RegisterDialect("catalog_bulk", 3, store.Postgres, namematch.PostgresIndexFunction()+`
ALTER TABLE catalog_person_names ADD COLUMN search_terms TEXT
 GENERATED ALWAYS AS (catalog_person_index_text(name)) STORED;
CREATE INDEX catalog_person_names_search_joined ON catalog_person_names (`+postgresPersonJoined+`, credits DESC, person_tmdb) WHERE credits>0;
CREATE INDEX catalog_person_names_search_tokens ON catalog_person_names USING gin ((`+postgresPersonLexemes+`)) WHERE credits>0;`)
	store.Register("catalog_bulk", 4, "SELECT 1;")
	store.RegisterDialect("catalog_bulk", 4, store.Postgres, namematch.PostgresFastIndexFunction())
}
