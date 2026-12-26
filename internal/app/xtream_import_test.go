package app

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresConcurrentXtreamIDImports(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("requires PostgreSQL")
	}
	const writers, rangeSize, stride = 16, 300, 150
	const total = (writers-1)*stride + rangeSize
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	db, err := store.OpenTestPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(writers)
	db.SetMaxIdleConns(writers)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithStartupContext(ctx))
	if err != nil {
		t.Fatal(err)
	}

	cast := make([]core.Person, 20)
	for i := range cast {
		cast[i] = core.Person{TMDB: int64(i + 1), Name: fmt.Sprintf("Actor %d", i+1), Role: fmt.Sprintf("Role %d", i+1)}
	}
	titles := make([]core.Title, total)
	for i := range titles {
		id := int64(i + 1)
		titles[i] = core.Title{
			Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id},
			Title: fmt.Sprintf("Import movie %04d", id), Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			Cast: cast, Genres: []string{"Drama", "Comedy"},
		}
	}
	readID := func(key core.RatingKey) int64 {
		t.Helper()
		var id int64
		err := db.QueryRowContext(ctx, `SELECT id FROM frontend_compact_ids
 WHERE surface='xtream' AND kind='item' AND ref=?`, key.String()).Scan(&id)
		if err != nil {
			t.Fatalf("read Xtream ID for %v: %v", key, err)
		}
		return id
	}
	var seed []core.Title
	for i := range writers {
		seed = append(seed, titles[i*stride])
	}
	if err := c.UpsertDetailedTitles(ctx, seed); err != nil {
		t.Fatal(err)
	}
	existing := make(map[core.RatingKey]int64, len(seed))
	for _, title := range seed {
		existing[title.Key] = readID(title.Key)
	}

	start := make(chan struct{})
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			<-start
			first := i * stride
			errs[i] = c.UpsertDetailedTitles(ctx, titles[first:first+rangeSize])
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("importer %d returned %v", i, err)
		}
	}

	var stored, mapped, unique, valid int
	err = db.QueryRowContext(ctx, `SELECT count(*),count(i.id),count(DISTINCT i.id),
 count(*) FILTER (WHERE i.id BETWEEN 1 AND 2147483647)
 FROM catalog_titles t LEFT JOIN frontend_compact_ids i
 ON i.surface='xtream' AND i.kind='item' AND i.ref=t.key::text
 WHERE t.type='movie' AND t.key BETWEEN ? AND ?`,
		int64(titles[0].Key), int64(titles[total-1].Key)).Scan(&stored, &mapped, &unique, &valid)
	if err != nil {
		t.Fatal(err)
	}
	if stored != total || mapped != total || unique != total || valid != total {
		t.Errorf("stored=%d mapped=%d distinct IDs=%d valid IDs=%d, want %d each", stored, mapped, unique, valid, total)
	}
	for key, before := range existing {
		if after := readID(key); after != before {
			t.Errorf("title %v changed Xtream ID from %d to %d", key, before, after)
		}
	}
}

func TestPostgresCompactBatchDuringXtreamImport(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db, err := store.OpenTestPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithStartupContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	ids, err := compactids.New(db)
	if err != nil {
		t.Fatal(err)
	}

	// Pause the importer after it inserts the mapping and before it commits.
	// The batch misses the uncommitted row during lookup and must wait at INSERT.
	_, err = db.ExecContext(ctx, `CREATE FUNCTION pause_xtream_publish() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtext(current_schema()), hashtext('xtream publish test'));
 RETURN NULL;
END $$;
CREATE TRIGGER pause_xtream_publish AFTER INSERT ON frontend_compact_ids
 FOR EACH STATEMENT EXECUTE FUNCTION pause_xtream_publish();`)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	if _, err := gate.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(current_schema()), hashtext('xtream publish test'))`); err != nil {
		t.Fatal(err)
	}
	var gatePID int
	if err := gate.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID); err != nil {
		t.Fatal(err)
	}
	waitForBlockedBackend := func(blocker int) (int, string) {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				t.Fatalf("no backend waiting on PID %d: %v", blocker, ctx.Err())
			case <-ticker.C:
				var pid int
				var query string
				err := db.QueryRowContext(ctx, `SELECT pid, query FROM pg_stat_activity
 WHERE ?::integer = ANY(pg_blocking_pids(pid)) LIMIT 1`, blocker).Scan(&pid, &query)
				if err == sql.ErrNoRows {
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				return pid, query
			}
		}
	}

	title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Imported movie"}
	refs := []string{title.Key.String(), core.MovieKey(2).String()}
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	var importErr, batchErr error
	var batch map[string]int32
	wg.Go(func() { importErr = c.UpsertDetailedTitles(ctx, []core.Title{title}) })
	importPID, _ := waitForBlockedBackend(gatePID)
	wg.Go(func() { batch, batchErr = ids.CompactBatch(ctx, "xtream", "item", refs) })
	_, query := waitForBlockedBackend(importPID)
	if !strings.HasPrefix(query, "INSERT INTO frontend_compact_ids") {
		t.Fatalf("batch blocked before inserting mappings: %s", query)
	}
	if err := gate.Commit(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if importErr != nil || batchErr != nil {
		t.Fatalf("import error = %v, batch error = %v", importErr, batchErr)
	}
	if len(batch) != len(refs) || batch[refs[0]] == batch[refs[1]] {
		t.Fatalf("batch returned invalid mappings: %v", batch)
	}
	for _, ref := range refs {
		id := batch[ref]
		resolved, err := ids.Resolve(ctx, "xtream", "item", id)
		if err != nil || resolved != ref {
			t.Errorf("ID %d for %s resolved to %q: %v", id, ref, resolved, err)
		}
	}
}
