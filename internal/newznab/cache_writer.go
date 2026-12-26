package newznab

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	searchCacheRowLimit   = 128 << 10
	searchCacheQueueLimit = 16
	searchCacheBatchSize  = 4
)

type searchCacheWrite struct {
	client            *Client
	cfg               config.Indexer
	key               string
	results           []core.Release
	private           []string
	keys              []namedSecret
	expires           time.Time
	elapsedExpiry     time.Time
	indexer, identity string
}

// A manager owns one lazy writer for all of its indexers. A newer answer
// replaces a queued answer for the same key. The hot cache also keeps answers
// when the persistence queue is full or its transaction fails.
type searchCacheWriter struct {
	db       *sql.DB
	budget   sqliteBudgetWrites
	mu       sync.Mutex
	pending  map[string]*searchCacheWrite
	hot      *lru.Cache[string, *searchCacheWrite]
	nzbs     map[string]nzbCacheWrite
	nzbBytes int
	fetches  fetchLog
	idle     chan struct{}
	cancel   context.CancelFunc
	closed   bool
	keepers  *rejectedKeepers // the rejected keepers of the clients served
}

func (w *searchCacheWriter) put(job *searchCacheWrite) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.hot == nil {
		w.hot = lru.New(lru.Options[string, *searchCacheWrite]{
			MaxEntries: 64, MaxCost: 32 << 20,
			Cost: func(_ string, job *searchCacheWrite) int64 {
				cost := 256 + len(job.private)*64 + len(job.results)*1024
				for _, r := range job.results {
					cost += len(r.Name) + len(r.GUID) + len(r.NZBURL) + len(r.MagnetURL) + len(r.StreamURL)
					if r.Origin != nil {
						cost += len(r.Origin.ID) + len(r.Origin.Label)
					}
				}
				return int64(min(cost, 32<<20))
			},
		})
	}
	w.hot.Add(job.key, job)
	if len(w.pending) >= searchCacheQueueLimit && w.pending[job.key] == nil {
		var oldest *searchCacheWrite
		for _, pending := range w.pending {
			if oldest == nil || pending.elapsedExpiry.Before(oldest.elapsedExpiry) {
				oldest = pending
			}
		}
		delete(w.pending, oldest.key)
		pendingSearchWrites.CompareAndDelete(searchWriteKey{w.db, oldest.key}, oldest)
		job.client.log.Warn("newznab search cache queue full; replaced an older write")
	}
	if w.pending == nil {
		w.pending = make(map[string]*searchCacheWrite)
	}
	w.pending[job.key] = job
	pendingSearchWrites.Store(searchWriteKey{w.db, job.key}, job)
	w.startLocked()
}

func (w *searchCacheWriter) startLocked() {
	if w.idle == nil {
		w.idle = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		w.cancel = cancel
		go w.run(ctx)
	}
}

type nzbCacheWrite struct {
	client *Client
	rel    core.Release
	body   []byte
	queued time.Time
	record *fetchRecord
}

func (c *Client) nzbCacheKey(r core.Release) string {
	return c.indexerID() + "|" + searchIdentity(c.Config()) + "|" + nzbFlightKey(r)
}

func (c *Client) keepPlaybackNZB(ctx context.Context, r core.Release, body []byte) error {
	fetchRecordFrom(ctx).downloaded()
	// Plugin references and PostgreSQL's cross-node grab lock require the
	// descriptor to be durable before the flight releases it.
	if c.cacheWriter == nil || !c.playbackAccounting(ctx) || isPluginSearchNZB(r) || store.DialectOf(c.db) == store.Postgres {
		return c.keepNZB(ctx, r, body)
	}
	if c.vault == nil {
		return vault.ErrPayloadMissing
	}
	w := c.cacheWriter
	key := c.nzbCacheKey(r)
	copyBody := bytes.Clone(body)
	w.mu.Lock()
	defer w.mu.Unlock()
	for !w.closed && w.nzbs[key].body == nil && len(body) <= 64<<20 && (len(w.nzbs) >= 8 || w.nzbBytes+len(body) > 64<<20) {
		var oldest string
		for candidate, pending := range w.nzbs {
			if oldest == "" || pending.queued.Before(w.nzbs[oldest].queued) {
				oldest = candidate
			}
		}
		w.nzbBytes -= len(w.nzbs[oldest].body)
		delete(w.nzbs, oldest)
		c.log.Warn("newznab payload queue full; replaced an older write")
	}
	if !w.closed && len(body) <= 64<<20 && w.nzbs[key].body == nil {
		if w.nzbs == nil {
			w.nzbs = make(map[string]nzbCacheWrite)
		}
		w.nzbs[key] = nzbCacheWrite{client: c, rel: r, body: copyBody, queued: time.Now(), record: fetchRecordFrom(ctx)}
		w.nzbBytes += len(body)
		w.startLocked()
	}
	return nil
}

func (w *searchCacheWriter) pendingNZB(key string) []byte {
	w.mu.Lock()
	body := w.nzbs[key].body
	w.mu.Unlock()
	return bytes.Clone(body)
}

// Managers attached to the same DB pool see outstanding writes during a
// handoff. Entries live here only until their bounded flush finishes.
type searchWriteKey struct {
	db  *sql.DB
	key string
}

var pendingSearchWrites sync.Map

func (w *searchCacheWriter) lookup(key string, now time.Time) *searchCacheWrite {
	if value, ok := pendingSearchWrites.Load(searchWriteKey{w.db, key}); ok {
		if job := value.(*searchCacheWrite); now.Before(job.expires) {
			return job
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hot != nil {
		if job, ok := w.hot.Get(key); ok && now.Before(job.expires) {
			return job
		}
	}
	return nil
}

func (w *searchCacheWriter) recentSearches(now time.Time, indexer string, limit int) []*searchCacheWrite {
	w.mu.Lock()
	defer w.mu.Unlock()
	var jobs []*searchCacheWrite
	if w.hot != nil {
		for _, job := range w.hot.All() {
			if now.Before(job.expires) && (indexer == "" || job.indexer == indexer) {
				jobs = append(jobs, job)
				if len(jobs) == limit {
					break
				}
			}
		}
	}
	return jobs
}

// close shuts the writer down in producer order: queued searches and
// playback payloads first (a payload may hand an unplayable document to the
// rejected keepers), then the keepers, then what their writes settle into:
// the fetch record and the budget writes.
func (w *searchCacheWriter) close() {
	w.drain()
	if w.keepers != nil {
		w.keepers.closeWithin(5 * time.Second)
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	w.fetches.close(deadline.C)
	w.budget.close()
}

// drain stops taking writes and flushes the queued ones, cancelling them
// after 5 seconds.
func (w *searchCacheWriter) drain() {
	w.mu.Lock()
	w.closed = true
	idle, stop := w.idle, w.cancel
	w.mu.Unlock()
	if idle != nil {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-idle:
		case <-timer.C:
			stop()
			<-idle
		}
		stop()
	}
}

func (w *searchCacheWriter) run(ctx context.Context) {
	for {
		w.mu.Lock()
		if ctx.Err() != nil || len(w.pending) == 0 && len(w.nzbs) == 0 {
			if ctx.Err() != nil {
				slog.Warn("newznab cache closed with pending writes", "searches", len(w.pending), "payloads", len(w.nzbs))
				for _, job := range w.pending {
					pendingSearchWrites.CompareAndDelete(searchWriteKey{w.db, job.key}, job)
				}
			}
			w.pending = nil
			w.nzbs, w.nzbBytes = nil, 0
			close(w.idle)
			w.idle = nil
			w.mu.Unlock()
			return
		}
		batch := make([]*searchCacheWrite, 0, searchCacheBatchSize)
		for _, job := range w.pending {
			batch = append(batch, job)
			if len(batch) == searchCacheBatchSize {
				break
			}
		}
		var nzbKey string
		var nzbWrite nzbCacheWrite
		for nzbKey, nzbWrite = range w.nzbs {
			break
		}
		w.mu.Unlock()

		w.flush(ctx, batch)
		if nzbKey != "" && ctx.Err() == nil {
			// Preserve the original indexer binding across reload.
			if nzbKey == nzbWrite.client.nzbCacheKey(nzbWrite.rel) {
				if err := store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
					return nzbWrite.client.persistPlaybackNZB(withFetchRecord(attempt, nzbWrite.record), nzbWrite.rel, nzbWrite.body)
				}); err != nil {
					nzbWrite.client.log.Warn("newznab playback payload write unfinished", "outcome", logredact.ErrorKind(err))
				}
			}
		}

		w.mu.Lock()
		if nzbKey != "" && w.nzbs[nzbKey].queued == nzbWrite.queued {
			delete(w.nzbs, nzbKey)
			w.nzbBytes -= len(nzbWrite.body)
		}
		for _, job := range batch {
			pendingSearchWrites.CompareAndDelete(searchWriteKey{w.db, job.key}, job)
			if w.pending[job.key] == job {
				delete(w.pending, job.key)
			}
		}
		w.mu.Unlock()
	}
}

func (w *searchCacheWriter) flush(ctx context.Context, batch []*searchCacheWrite) {
	var values []string
	var args []any
	var keys []any
	overflow := make(map[string]string)
	for _, job := range batch {
		if ctx.Err() != nil || !job.elapsedExpiry.IsZero() && !time.Now().Before(job.elapsedExpiry) {
			continue
		}
		raw, ok := encodeCached(job.cfg, job.results, job.private, job.keys...)
		if !ok {
			continue
		}
		packed := packSearchCache(raw)
		if len(packed) > searchCacheRowLimit {
			overflow[job.key], packed = packed, searchCachePartsMarker
		}
		values = append(values, "(?,?,?,?)")
		args = append(args, job.key, job.indexer, packed, job.expires.Unix())
		keys = append(keys, job.key)
	}
	if len(values) == 0 {
		return
	}
	if err := store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
		return w.persist(attempt, values, args, keys, overflow)
	}); err != nil {
		batch[0].client.log.Warn("newznab cache write unfinished", "outcome", logredact.ErrorKind(err))
	}
}

func (w *searchCacheWriter) persist(ctx context.Context, values []string, args, keys []any, overflow map[string]string) error {
	done, err := store.BackgroundWrite(ctx, w.db)
	if err != nil {
		return err
	}
	defer done()
	tx, finish, err := store.BeginJoinedTx(ctx, w.db)
	if err != nil {
		return err
	}
	defer finish()
	if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_cache(cache_key,indexer_id,results,expires_at) VALUES `+strings.Join(values, ",")+
		` ON CONFLICT(cache_key) DO UPDATE SET results=excluded.results, expires_at=excluded.expires_at`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM newznab_cache_parts WHERE cache_key IN (`+
		strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")+`)`, keys...); err != nil {
		return err
	}
	for key, packed := range overflow {
		if err := insertSearchCacheParts(ctx, tx, key, packed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Cache serialization owns a copy of the search result list. Drop all
// non-serialized bulk data before handing the snapshot to the worker.
func searchCacheSnapshot(results []core.Release) []core.Release {
	results = slices.Clone(results)
	for i := range results {
		r := &results[i]
		r.Fallbacks, r.TorrentFiles = nil, nil
		r.UseTorrentSource(nil)
		r.Info.Seasons = slices.Clone(r.Info.Seasons)
		r.Info.Episodes = slices.Clone(r.Info.Episodes)
		r.Info.AbsoluteEpisodes = slices.Clone(r.Info.AbsoluteEpisodes)
		r.Info.Languages = slices.Clone(r.Info.Languages)
		r.Info.SubtitleLanguages = slices.Clone(r.Info.SubtitleLanguages)
		r.StreamHeaders = maps.Clone(r.StreamHeaders)
		r.AddonSubtitles = slices.Clone(r.AddonSubtitles)
		r.IndexerSubtitles = slices.Clone(r.IndexerSubtitles)
		r.IndexerAudioLanguages = slices.Clone(r.IndexerAudioLanguages)
		r.DebridCached = slices.Clone(r.DebridCached)
		r.DebridUncached = slices.Clone(r.DebridUncached)
	}
	return results
}

func cacheableSearch(results []core.Release) bool {
	for _, r := range results {
		if r.Private && r.TorrentSource() != nil {
			return false
		}
		for _, link := range releaseLinks(&r) {
			if cacheUnsafe(*link) {
				return false
			}
		}
		for _, value := range r.StreamHeaders {
			if cacheUnsafe(value) {
				return false
			}
		}
	}
	return true
}
