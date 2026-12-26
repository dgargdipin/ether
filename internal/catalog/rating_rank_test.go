package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRatingProjectionMigrationResumesCommittedBatches(t *testing.T) {
	t.Setenv(store.TestPostgresEnv, "")
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	lastKey := ratingRankBatchSize + 1
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	checkRank := func(key, want int) {
		t.Helper()
		var rank int
		if err := c.db.QueryRowContext(ctx, `SELECT content_rating_rank FROM catalog_titles WHERE key=?`, key).Scan(&rank); err != nil || rank != want {
			t.Fatalf("rank for key %d = %d, %v, want %d", key, rank, err, want)
		}
	}
	exec(`WITH RECURSIVE keys(key) AS (SELECT 1 UNION ALL SELECT key+1 FROM keys WHERE key<?)
		INSERT INTO catalog_titles(key,type,content_rating,enforcement_rating,content_rating_rank)
		SELECT key,'movie','PG','R',0 FROM keys`, lastKey)
	exec(`UPDATE catalog_titles SET content_rating='',enforcement_rating='',content_rating_rank=9 WHERE key=2`)
	if err := c.setMeta(ctx, ratingRankedKey, "previous"); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM schema_migrations WHERE component='catalog_child_rating_projection'`)
	exec(`CREATE TRIGGER abort_later_rank BEFORE UPDATE OF content_rating_rank ON catalog_titles
		WHEN OLD.key=(SELECT MAX(key) FROM catalog_titles)
		BEGIN SELECT RAISE(ABORT, 'later batch failed'); END`)

	if err := store.Migrate(ctx, c.db); err == nil {
		t.Fatal("expected the later batch to fail")
	}
	wantRank := int(contentrating.Mature)
	checkRank(1, wantRank)
	checkRank(2, 0)
	checkRank(lastKey, 0)
	if got := c.getMeta(ctx, ratingRankedKey); got != "previous" {
		t.Fatalf("level after failed batch = %q, want previous", got)
	}

	exec(`DROP TRIGGER abort_later_rank`)
	exec(`CREATE TRIGGER abort_unchanged_rank BEFORE UPDATE OF content_rating_rank ON catalog_titles
		WHEN OLD.content_rating_rank=NEW.content_rating_rank
		BEGIN SELECT RAISE(ABORT, 'unchanged rank rewritten'); END`)
	if err := store.Migrate(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	checkRank(lastKey, wantRank)
	if got := c.getMeta(ctx, ratingRankedKey); got != ratingLevels {
		t.Fatalf("level after retry = %q, want %q", got, ratingLevels)
	}

	// A restart on the same level leaves title ranks alone.
	exec(`UPDATE catalog_titles SET content_rating_rank=0 WHERE key=?`, lastKey)
	if err := store.Migrate(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	checkRank(lastKey, 0)
}
