package localmedia

import (
	"context"
	"database/sql"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// The initial bulk publication must produce the same pairs as the view
// used by the ongoing per-file triggers, including alternate catalogue IDs.
func TestBulkPublishCatalogueParts(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
 CREATE TABLE local_files (id INTEGER PRIMARY KEY, title_key INT, tmdb INT, imdb TEXT, tvdb INT, match_state TEXT, match_kind TEXT);
 CREATE TABLE catalog_titles (key INTEGER PRIMARY KEY, type TEXT, tmdb_id INT, imdb TEXT, tvdb INT, show_key INT, season INT, episode INT);
 CREATE TABLE local_file_episodes (file_id INT, season INT, episode INT);
 CREATE TABLE local_file_plex_releases (file_id INTEGER PRIMARY KEY,release_id TEXT);
 CREATE TABLE plex_release_parts (rating_key INT,release_id TEXT,UNIQUE(rating_key,release_id));
 INSERT INTO local_files VALUES (1,10,100,'tt1',0,'matched','movie'),(2,0,0,'',200,'matched','episode'),
 (3,0,0,'tt1',0,'matched','movie'),(4,10,100,'tt1',0,'personal','movie'),(5,0,100,'',0,'matched','movie');
 INSERT INTO catalog_titles VALUES (10,'movie',100,'tt1',0,0,0,0),(20,'show',0,'',200,0,0,0),
 (21,'episode',0,'',0,20,1,2),(22,'episode',0,'',0,20,1,3),(30,'movie',0,'',0,0,0,0);
 INSERT INTO local_file_episodes VALUES(2,1,2);
 INSERT INTO local_file_plex_releases VALUES(1,'a'),(2,'b'),(3,'c'),(4,'d'),(5,'e');
 INSERT INTO plex_release_parts VALUES(10,'a');`)
	if err != nil {
		t.Fatal(err)
	}
	if err := installCataloguePartPublication(ctx, tx, store.SQLite); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := bulkPublishCatalogueParts(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	var count, missing int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM plex_release_parts").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (
 SELECT t.rating_key,r.release_id FROM local_file_plex_targets t JOIN local_file_plex_releases r ON r.file_id=t.file_id
 EXCEPT SELECT rating_key,release_id FROM plex_release_parts)`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if count != 4 || missing != 0 {
		t.Fatalf("published %d pairs, missing %d", count, missing)
	}
}
