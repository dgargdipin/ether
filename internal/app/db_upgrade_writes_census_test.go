package app

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// The upgrade-while-writing gate.
//
// An online backfill runs while clients write the tables it reads. Its
// chunks hold rows, and the triggers that keep each structure current share
// the backfill's gate with them (store.BackfillHold), so a client write may
// wait for a chunk, and a chunk gives way to a client rather than join a
// lock cycle (store/postgres_migration_chunks.go). This test re-owes the
// backfills that client writes reach on the route sweep's library, runs the
// upgrade while clients insert and change plays and watch history, and
// counts, by backfill: the chunks that gave way and the client writes that
// waited for the gate. Counts, not times. It fails if any client write
// failed or a backfill did not finish.

// writesCensusBackfills are the backfills the test owes again: each chunk
// replaces or adds only what it covers, so running one again over a filled
// structure leaves it as it was.
var writesCensusBackfills = []string{
	"stats_history_daily_backfill", "stats_source_play_backfill", "stats_live_home_backfill",
	"stats_history_labels_backfill", "state_completed_year_backfill",
	"catalog_episode_library_count_backfill", "catalog_owner_tag_counts_backfill",
}

// oweBackfillsAgain makes db owe writesCensusBackfills, as a database the
// upgrade has just installed them on.
func oweBackfillsAgain(t *testing.T) func(*sql.DB) {
	return func(db *sql.DB) {
		t.Helper()
		ctx := t.Context()
		for _, backfill := range writesCensusBackfills {
			if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component=?`, backfill); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,1,'pending')
 ON CONFLICT(component,version) DO UPDATE SET cursor=excluded.cursor`, backfill); err != nil {
				t.Fatal(err)
			}
		}
		// The label fill adds what it counts: it starts again from nothing.
		for _, q := range []string{`DELETE FROM stats_history_labels`, `UPDATE stats_history_labels_fill SET last=NULL, done=0`} {
			if _, err := db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// writesCensusClient writes as clients do while the upgrade runs, until
// stop: clients play and watch titles, while catalogue writers change
// episode dates and owner tags.
type writesCensusClient struct {
	db             *sql.DB
	user, key      int64
	writes, failed atomic.Int64
	mu             sync.Mutex
	firstFailures  []string
}

func (c *writesCensusClient) run(ctx context.Context, worker int, episode int64, ready chan<- struct{}, stop <-chan struct{}) {
	var historyID int64
	tag := fmt.Sprintf("census-%d", worker)
	for i := 0; ; i++ {
		select {
		case <-stop:
			return
		default:
		}
		var err error
		day := int64(i%90) * 86400
		switch i % 7 {
		case 0:
			channel, genres := "", ""
			if worker%2 == 0 {
				channel, genres = "census-channel", "news"
			}
			_, err = c.db.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,watched_ms,bytes,origin,channel_id,live_genres,pictured,completed)
 VALUES(?,?,?,'census','census','p','d','directplay',?,?,?,31000,10,'usenet',?,?,1,0)`,
				fmt.Sprintf("census-%d-%d", worker, i), c.user, c.key, 1_700_000_000-day, 1_700_000_000, 1_700_000_000, channel, genres)
		case 1:
			_, err = c.db.ExecContext(ctx, `UPDATE stats_plays SET watched_ms=watched_ms+1000 WHERE id=?`, fmt.Sprintf("census-%d-%d", worker, i-1))
		case 2:
			err = c.db.QueryRowContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at,completed) VALUES(?,?,?,0) RETURNING id`,
				c.user, c.key, 1_700_000_000-day).Scan(&historyID)
		case 3:
			_, err = c.db.ExecContext(ctx, `UPDATE state_history SET completed=1 WHERE id=?`, historyID)
		case 4:
			_, err = c.db.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=released_ts+1 WHERE key=?`, episode)
		case 5:
			_, err = c.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)`, c.key, tag)
		case 6:
			_, err = c.db.ExecContext(ctx, `DELETE FROM catalog_owner_tags WHERE key=? AND tag=?`, c.key, tag)
		}
		c.writes.Add(1)
		if err != nil {
			c.failed.Add(1)
			c.mu.Lock()
			if len(c.firstFailures) < 5 {
				c.firstFailures = append(c.firstFailures, err.Error())
			}
			c.mu.Unlock()
		}
		if i == 0 {
			ready <- struct{}{}
		}
	}
}

// TestUpgradeBackfillWhileWriting is the upgrade-while-writing gate.
func TestUpgradeBackfillWhileWriting(t *testing.T) {
	backend := censusBackend(t)
	ctx := t.Context()
	dir := t.TempDir()
	prepareCensusDataDir(t, dir, backend, censusScales[0], oweBackfillsAgain(t))
	options := serverStoreOptions(true)
	options.DataDir, options.Logger = dir, quietLog()
	if backend == "postgres" {
		cfg, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		options.URL = cfg.Get().Database.URL
		cfg.Close()
	}
	db, _, err := store.OpenWith(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	client := &writesCensusClient{db: db, user: 1, key: 1_000_000_000_000_001}
	// A viewer and a title of the library, so the writes reach the
	// projections as a client's do.
	if err := db.QueryRowContext(ctx, `SELECT user_id,rating_key FROM state_history ORDER BY id LIMIT 1`).Scan(&client.user, &client.key); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	const workers = 4
	var episodes [workers]int64
	for i := range episodes {
		if err := db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE type='episode' AND season>0 AND released_ts>0 ORDER BY key LIMIT 1 OFFSET ?`, i).Scan(&episodes[i]); err != nil {
			t.Fatal(err)
		}
	}
	census := store.StartCensus()
	defer census.Stop()

	ready, stop := make(chan struct{}, workers), make(chan struct{})
	var writers sync.WaitGroup
	for worker, episode := range episodes {
		writers.Add(1)
		go func() {
			defer writers.Done()
			client.run(ctx, worker, episode, ready, stop)
		}()
	}
	duringUpgrade := func() int64 {
		defer func() {
			close(stop)
			writers.Wait()
		}()
		for range workers {
			<-ready
		}
		before := client.writes.Load()
		if backend == "postgres" {
			runDeferredPostgres(t, db)
		} else if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
		return client.writes.Load() - before
	}()
	census.Stop()

	var report bytes.Buffer
	var failures []string
	fmt.Fprintf(&report, "Upgrade while writing (%s %s): %d client writes, %d failed.\n\n", backend, censusScales[0].name, client.writes.Load(), client.failed.Load())
	fmt.Fprintf(&report, "| Backfill | Chunks that gave way | Client writes that waited for the gate | Failed writes after a gate wait |\n|---|---|---|---|\n")
	names := append([]string(nil), writesCensusBackfills...)
	sort.Strings(names)
	for _, backfill := range names {
		migration := backfill + "/1"
		counts := census.Backfill(migration)
		fmt.Fprintf(&report, "| %s | %d | %d | %d |\n", migration, counts.ChunkYields, counts.GateWaits, counts.FailedWrites)
		done, err := store.Applied(ctx, db, backfill, 1)
		if err != nil || !done {
			failures = append(failures, fmt.Sprintf("%s: the backfill did not finish (%v)", backfill, err))
		}
	}
	if n := client.failed.Load(); n > 0 {
		failures = append(failures, fmt.Sprintf("%d client writes failed during the upgrade: %s", n, strings.Join(client.firstFailures, "; ")))
	}
	if duringUpgrade == 0 {
		failures = append(failures, "no client wrote during the upgrade")
	}
	if failed := store.UpgradeProgress(ctx, db).Failed; len(failed) != 0 {
		failures = append(failures, fmt.Sprintf("the online upgrade failed: %v", failed))
	}
	writeCensusFindings(&report, censusFindings{failures: failures})
	t.Log("\n" + report.String())
	if path := os.Getenv(dbCensusReportEnv); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.Write(report.Bytes())
			f.Close()
		}
		if err != nil {
			t.Error(err)
		}
	}
	for _, f := range failures {
		t.Error(f)
	}
}
