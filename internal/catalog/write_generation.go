package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// catalogueWriteGeneration is the stamp shared by local and distributed
// catalogue caches. Reading it never changes the stamp.
type catalogueWriteGeneration struct {
	atomic.Uint64
	connected  atomic.Pointer[func() bool]
	revisionMu sync.Mutex
	revision   int64
	// folds wakes the library tally fold (foldLibraryTalliesLoop).
	folds chan struct{}
}

// Add moves the stamp after a catalogue write, here or, through the bus,
// on another node, and wakes the library tally fold: every write a reader
// must see moves it, and the tallies' deltas come from such writes.
func (g *catalogueWriteGeneration) Add(delta uint64) uint64 {
	n := g.Uint64.Add(delta)
	select {
	case g.folds <- struct{}{}:
	default:
	}
	return n
}

func (g *catalogueWriteGeneration) following() bool {
	connected := g.connected.Load()
	return connected != nil && (*connected)()
}

// FollowCatalogueChanges starts post-commit folding on every PostgreSQL
// node. A shared listener also invalidates caches after writes and reconnects.
// Standalone nodes pass a nil bus.
func (c *Catalog) FollowCatalogueChanges(bus clusterbus.Bus, connected func() bool) func() {
	catalogueWake := make(chan struct{}, 1)
	policyWake := make(chan struct{}, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	queueFold := func(wake chan<- struct{}) {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	postgres := c.db != nil && store.DialectOf(c.db) == store.Postgres
	var counterFolds []counterFold
	if postgres {
		counterFolds = c.counterFolds()
	}
	catalogueCommitted := func() {
		queueFold(catalogueWake)
		for _, fold := range counterFolds {
			queueFold(fold.wake)
		}
	}
	stopLocal := store.FollowPostgresMarkerCommits(c.db,
		catalogueCommitted,
		func() { queueFold(policyWake) },
	)
	var unsubscribers []func()
	if bus != nil {
		invalidate := func([]byte) { c.writeGen.Add(1) }
		committed := func(payload []byte) {
			invalidate(payload)
			catalogueCommitted()
		}
		unsubscribers = append(unsubscribers,
			bus.Subscribe("catalog-tallies", committed),
			bus.Subscribe(clusterbus.TopicResync, invalidate),
			bus.Subscribe(clusterbus.TopicDisconnected, invalidate),
		)
		c.writeGen.Add(1)
		c.writeGen.connected.Store(&connected)
	}
	var folds sync.WaitGroup
	if postgres {
		// Only the independent post-commit workers get background names.
		// Synchronous readers and explicit folds retain the caller's origin.
		go c.foldCommitMarkers(ctx, catalogueWake, policyWake, done)
		for _, fold := range counterFolds {
			folds.Go(func() { c.runCounterFold(ctx, fold) })
		}
	} else {
		close(done)
	}
	return func() {
		stopLocal()
		for _, unsubscribe := range unsubscribers {
			unsubscribe()
		}
		c.writeGen.connected.Store(nil)
		cancel()
		<-done
		folds.Wait()
	}
}

// counterFold moves one queue of committed changes into the rows readers
// share (#1729). Writers only append to the queue, so two writers never
// meet on a counter row; readers add what is queued, so they never wait
// for the fold. Each fold has its own goroutine: one waiting on a lock
// (collections_release_lock, held by a collection writer) delays no other.
type counterFold struct {
	name string
	wake chan struct{}
	// run moves at most batch queued rows in one transaction and reports
	// how many it moved, and false when this database has no such queue.
	run   func(context.Context, *sql.DB) (int, bool, error)
	batch int
}

func (c *Catalog) counterFolds() []counterFold {
	installed := func(fold func(context.Context, *sql.DB) (int, error)) func(context.Context, *sql.DB) (int, bool, error) {
		return func(ctx context.Context, db *sql.DB) (int, bool, error) {
			n, err := fold(ctx, db)
			return n, true, err
		}
	}
	folds := []counterFold{
		{name: "section hub revisions", run: installed(foldSectionHubRevisions), batch: sectionHubFoldBatch},
		{name: "search term counts", run: installed(foldSearchFrequency), batch: searchFrequencyFoldBatch},
		{name: "collection release counts", run: foldCollectionReleases, batch: collectionReleaseFoldBatch},
		{name: "episode library total", run: installed(foldEpisodeLibraryTotal), batch: episodeLibraryFoldBatch},
		{name: "network presence epoch", run: networkindex.FoldPresenceMarkers, batch: networkindex.PresenceFoldBatch},
		{name: "Emby facet numbers", run: compactids.FoldEmbyFacets, batch: compactids.EmbyFacetFoldBatch},
		{name: "network bucket counts", run: networkindex.FoldBucketCounts, batch: networkindex.CountFoldBatch},
		{name: "network keyword genre counts", run: networkindex.FoldKeywordGenreCounts, batch: networkindex.CountFoldBatch},
	}
	for i := range folds {
		folds[i].wake = make(chan struct{}, 1)
	}
	return folds
}

// runCounterFold catches up what an earlier process left queued, then
// folds only when a writer's commit (here or, through the bus, on another
// node) wakes it. There is no timer: an idle server never polls.
func (c *Catalog) runCounterFold(ctx context.Context, fold counterFold) {
	ctx = perftrace.WithOrigin(ctx, "catalog fold "+fold.name)
	db := store.BackgroundDB(c.db)
	drain := func() bool {
		for ctx.Err() == nil {
			n, installed, err := fold.run(ctx, db)
			if err != nil {
				if ctx.Err() == nil {
					c.log.Warn("catalog: fold "+fold.name, "err", err)
				}
				return true
			}
			if !installed {
				return false
			}
			if n < fold.batch {
				return true
			}
		}
		return true
	}
	if !drain() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-fold.wake:
			drain()
		}
	}
}

// FoldCommittedCounters moves every queued counter change now. Tests and
// tools that write without FollowCatalogueChanges use it to observe the
// folded tables; readers never need it.
func (c *Catalog) FoldCommittedCounters(ctx context.Context) error {
	if c.db == nil || store.DialectOf(c.db) != store.Postgres {
		return nil
	}
	for _, fold := range c.counterFolds() {
		for {
			n, installed, err := fold.run(ctx, c.db)
			if err != nil {
				return fmt.Errorf("catalog: fold %s: %w", fold.name, err)
			}
			if !installed || n < fold.batch {
				break
			}
		}
	}
	return nil
}

// PrepareCatalogueRequest reads the shared commit revision before a request
// can consult local catalogue caches, only when the listener is disconnected.
func (c *Catalog) PrepareCatalogueRequest(ctx context.Context) (context.Context, error) {
	if c.writeGen.connected.Load() == nil || c.writeGen.following() {
		return ctx, nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	err := c.writeGen.refreshRevision(ctx, func() (int64, error) {
		var revision int64
		err := c.db.QueryRowContext(ctx, catalogueCommitRevisionSQL).Scan(&revision)
		return revision, err
	})
	return ctx, err
}

func (g *catalogueWriteGeneration) refreshRevision(ctx context.Context, read func() (int64, error)) error {
	_, err := reqmemo.Snapshot(reqmemo.WithPageSnapshot(ctx), "catalogue-commit-revision", func() (int64, error) {
		revision, err := read()
		if err != nil {
			return 0, err
		}
		g.revisionMu.Lock()
		defer g.revisionMu.Unlock()
		// Concurrent requests may finish their reads in reverse order.
		if revision > g.revision {
			g.Add(1)
			g.revision = revision
		}
		return revision, nil
	})
	return err
}

// The counter and pending markers are read in one MVCC snapshot. Moving
// markers into the counter does not change the observed revision, and
// readers see committed writes even if every listener is disconnected.
const catalogueCommitRevisionSQL = `SELECT revision + (SELECT COUNT(*) FROM catalog_commit_pending)
	FROM catalog_commit_revision WHERE id=1`

const foldCatalogueCommitSQL = `
WITH claimed AS (
	SELECT xid FROM catalog_commit_pending ORDER BY xid LIMIT ? FOR UPDATE SKIP LOCKED
), drained AS (
	DELETE FROM catalog_commit_pending p USING claimed c WHERE p.xid=c.xid RETURNING p.xid
), batch AS (
	SELECT COUNT(*) AS n FROM drained
), bumped AS (
	UPDATE catalog_commit_revision SET revision=revision+batch.n
	FROM batch WHERE id=1 AND batch.n>0 RETURNING batch.n
)
SELECT COALESCE((SELECT n FROM bumped),0)`

// foldCommitMarkers catches up committed markers at startup, then runs each
// fold only on its matching commit signal.
func (c *Catalog) foldCommitMarkers(ctx context.Context, catalogueWake, policyWake <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ctx = perftrace.WithOrigin(ctx, "catalog commit markers")
	const batchLimit = 512
	db := store.BackgroundDB(c.db)
	fold := func(message string, batch func() (int, error)) {
		for ctx.Err() == nil {
			count, err := batch()
			if err != nil && ctx.Err() == nil {
				c.log.Warn(message, "err", err)
			}
			if err != nil || count < batchLimit {
				return
			}
		}
	}
	foldCatalogue := func() {
		fold("catalog: fold commit revisions", func() (int, error) {
			var count int
			err := db.QueryRowContext(ctx, foldCatalogueCommitSQL, batchLimit).Scan(&count)
			return count, err
		})
	}
	foldPolicy := func() {
		fold("catalog: fold viewer policy commits", func() (int, error) {
			return viewerpolicy.FoldPendingCommits(ctx, db, batchLimit)
		})
	}

	var cataloguePending, policyPending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_commit_pending),
		EXISTS (SELECT 1 FROM viewer_policy_pending)`).Scan(&cataloguePending, &policyPending)
	if err != nil && ctx.Err() == nil {
		c.log.Warn("catalog: check pending commit markers", "err", err)
	}
	if cataloguePending {
		foldCatalogue()
	}
	if policyPending {
		foldPolicy()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-catalogueWake:
			foldCatalogue()
		case <-policyWake:
			foldPolicy()
		}
	}
}
