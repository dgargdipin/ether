package catalog

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func admissionCatalog(t *testing.T) *Catalog {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A slow optional detail write must roll back its entire group, admit a
// competing viewer write, and retry the primary titles with fresh budgets.
func TestDetailAdmissionRollsBackAndYields(t *testing.T) {
	c := admissionCatalog(t)
	ctx := context.Background()
	if _, err := c.db.Exec(`CREATE TABLE admission_probe (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var once sync.Once
	slow := &detailExtra{after: func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO admission_probe VALUES (1)`); err != nil {
			return err
		}
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}}
	var batch []detailWrite
	for i := int64(1); i <= 2; i++ {
		batch = append(batch, detailWrite{ctx: ctx, item: upsertItem{t: core.Title{Key: core.MovieKey(i), Type: core.TypeMovie, Title: "detail"}, o: upsertOpts{detail: true}}, extra: slow, done: make(chan error, 1)})
	}
	finished := make(chan struct{})
	go func() { defer close(finished); c.flushDetailsBudget(batch, 100*time.Millisecond) }()
	<-started
	viewerCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := c.db.BeginTx(viewerCtx, nil)
	if err == nil {
		_, err = tx.ExecContext(viewerCtx, `INSERT INTO admission_probe VALUES (2)`)
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	<-finished
	if err != nil {
		t.Fatalf("viewer write rejected: %v", err)
	}
	for _, w := range batch {
		if err := <-w.done; err != nil {
			t.Fatalf("primary retry: %v", err)
		}
	}
	var probe, titles int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM admission_probe WHERE id=1`).Scan(&probe); err != nil {
		t.Fatal(err)
	}
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles`).Scan(&titles); err != nil {
		t.Fatal(err)
	}
	if probe != 0 || titles != 2 {
		t.Fatalf("rolled back extras=%d, committed primary titles=%d", probe, titles)
	}
}

// Fail after copying rows but before advancing the cursor. The original
// catalogue and prior progress must survive, and the same batch must resume.
func TestTierCopyFailureKeepsCanonicalAndResumes(t *testing.T) {
	c := admissionCatalog(t)
	ctx := context.Background()
	item := upsertItem{t: core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "touched"}, o: upsertOpts{detail: false}}
	if err := c.upsertItems(ctx, []upsertItem{item}); err != nil {
		t.Fatal(err)
	}
	if err := c.tierPrepareCopy(ctx); err != nil {
		t.Fatal(err)
	}
	tables, err := existingTables(ctx, c.db, store.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := titleColumns(ctx, c.db, "catalog_titles")
	if err != nil {
		t.Fatal(err)
	}
	before := c.getMeta(ctx, tierMetaCursor)
	if _, err := c.db.Exec(`CREATE TRIGGER fail_copy_cursor BEFORE UPDATE ON catalog_meta WHEN NEW.k='` + tierMetaCursor + `' BEGIN SELECT RAISE(ABORT,'injected copy failure'); END`); err != nil {
		t.Fatal(err)
	}
	p := TierMigration{}
	touched := newTierTouched()
	touched.add(item.t.Key)
	if _, _, err := c.tierCopyBatch(ctx, tables, cols, 10, touched, &p); err == nil {
		t.Fatal("expected rollback")
	}
	var old, kept int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles_keep`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if old != 1 || kept != 0 || c.getMeta(ctx, tierMetaCursor) != before || p.Removed != 0 {
		t.Fatalf("rollback old=%d keep=%d cursor=%s progress=%+v", old, kept, c.getMeta(ctx, tierMetaCursor), p)
	}
	if _, err := c.db.Exec(`DROP TRIGGER fail_copy_cursor`); err != nil {
		t.Fatal(err)
	}
	if n, more, err := c.tierCopyBatch(ctx, tables, cols, 10, touched, &p); err != nil || n != 1 || !more {
		t.Fatalf("resume n=%d more=%v err=%v", n, more, err)
	}
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles_keep WHERE key=?`, int64(item.t.Key)).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Fatal(errors.New("successful touch lost on resume"))
	}
}

// Without a transaction execution budget, a real detail transaction blocks a
// queued viewer even though the viewer only needs a single short write.
func TestDetailUnbudgetedTransactionRejectsViewer(t *testing.T) {
	c := admissionCatalog(t)
	viewer, err := c.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	if _, err := viewer.ExecContext(context.Background(), "PRAGMA busy_timeout=50"); err != nil {
		t.Fatal(err)
	}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- c.upsertItems(context.Background(), nil, func(ctx context.Context, tx *sql.Tx) error {
			close(started)
			<-release
			return errors.New("rollback controlled hold")
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	tx, err := viewer.BeginTx(ctx, nil)
	if err == nil {
		_ = tx.Rollback()
	}
	cancel()
	close(release)
	if holdErr := <-finished; holdErr == nil {
		t.Fatal("expected held transaction rollback")
	}
	if !store.IsWriteContention(err) {
		t.Fatalf("expected viewer admission timeout, got %v", err)
	}
}

// Exercise the real SQLite gate and the admission policy fence. Delay the
// first attempt after the catalogue has written its rows, as if its final
// statement ran slowly. A retry must preserve every title and commit the
// final write exactly once.
func TestSummaryUpsertYieldsToPlaybackWrites(t *testing.T) {
	c := admissionCatalog(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	users, err := auth.New(ctx, c.db, auth.Options{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := users.BootstrapOwner(ctx, config.Plex{OwnerPlexID: 7, OwnerUsername: "owner", Token: "server-token"}); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Authenticate(ctx, "server-token")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := safety.New(ctx, c.db)
	if err != nil {
		t.Fatal(err)
	}
	watch := state.New(c.db, state.Options{})
	t.Cleanup(func() { _ = watch.Close(context.Background()) })
	if _, err := c.db.ExecContext(ctx, "CREATE TABLE admission_probe (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	// A preceding fast batch has grown the adaptive size.
	const batchSize = 64
	c.holds.summary.n = batchSize
	items := make([]upsertItem, batchSize)
	for i := range items {
		items[i] = upsertItem{t: core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: "catalogue title"}}
	}
	started, finished := make(chan struct{}), make(chan struct{})
	var first sync.Once
	var upsertErr error
	go func() {
		defer close(finished)
		upsertErr = c.upsertSummaryChunks(ctx, items, 0, func(work context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(work, "INSERT INTO admission_probe VALUES (1)"); err != nil {
				return err
			}
			first.Do(func() {
				close(started)
				<-work.Done()
			})
			return work.Err()
		})
	}()
	defer func() { cancel(); <-finished }()
	select {
	case <-started:
	case <-finished:
		t.Fatalf("upsert exited before the slow write: %v", upsertErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	viewerCtx, cancelViewer := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancelViewer()
	results := make(chan error, 2)
	go func() {
		_, err := policy.ConfirmAdmission(viewerCtx, owner, false, time.Now())
		results <- err
	}()
	go func() {
		results <- watch.ApplyWatchMutation(viewerCtx, owner.ID, items[0].t.Key, frontend.WatchMutation{
			Kind: "resume", Offset: 2 * time.Minute, Duration: time.Hour, ReportedState: "playing",
		})
	}()
	for range 2 {
		if err := <-results; err != nil {
			t.Errorf("playback write missed its budget: %v", err)
		}
	}
	if t.Failed() {
		return
	}
	<-finished
	if upsertErr != nil {
		t.Fatal(upsertErr)
	}
	var titles, writes int
	if err := c.db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM catalog_titles), (SELECT COUNT(*) FROM admission_probe)").Scan(&titles, &writes); err != nil {
		t.Fatal(err)
	}
	if titles != batchSize || writes != 1 {
		t.Fatalf("committed titles=%d, final writes=%d", titles, writes)
	}
	got, err := watch.Get(ctx, owner.ID, items[0].t.Key)
	if err != nil || got.ViewOffset != 2*time.Minute {
		t.Fatalf("resume offset=%s, err=%v", got.ViewOffset, err)
	}
}
