package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"image"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func isNonCatalogArtworkKey(k core.RatingKey) bool {
	return k.IsPluginKey() || k.IsLocalPersonalKey()
}

func init() {
	store.Register("artwork_metadata", 1, `CREATE TABLE artwork_image_metadata (image_key TEXT PRIMARY KEY, width INTEGER NOT NULL, height INTEGER NOT NULL, blurhash TEXT NOT NULL);
CREATE TABLE artwork_image_metadata_claims (image_key TEXT PRIMARY KEY, token TEXT NOT NULL, expires_at INTEGER NOT NULL);`)
	store.Register("artwork_metadata", 2, `ALTER TABLE artwork_image_metadata ADD COLUMN thumbhash TEXT NOT NULL DEFAULT '';`)
}

// MetadataQueue joins stored width, height, and hash rows on the request.
// Missing descriptors are hashed by the background worker. A caller with a
// deadline may wait for a hash already in flight, and never longer than
// artworkInflightWait.
type MetadataQueue struct {
	RememberHashes func(context.Context, []byte, string, string)
	ctx            context.Context
	workers        sync.WaitGroup
	db             *sql.DB
	active         func(context.Context, int64) (*core.User, error)
	read           func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error)
	jobs           chan artworkMetadataJob
	visibility     *Source // optional availability prewarm, guarded by mu
	mu             sync.Mutex
	cache          map[string]artworkMetadata
	pending        map[string]*artworkMetadataCompletion
	// idle is open while metadata is pending (Idle).
	idle  chan struct{}
	retry *lru.Cache[string, artworkMetadataRetry] // guarded by mu
	// touches carries keys whose used_at is a day old (see touch).
	touches chan string
	// persist reports whether an item's metadata may be written; nil
	// writes everything. Titles with no stored row (search and list hits)
	// keep theirs in memory only: a search page must not write rows.
	persist      func(context.Context, core.RatingKey) bool
	persistBatch func(context.Context, []core.RatingKey) map[core.RatingKey]bool
	memory       *lru.Cache[string, artworkMetadata] // unpersisted hashes, guarded by mu
	misses       *lru.Cache[string, int64]           // unix deadline for recent DB misses, guarded by mu
}

// memoryMetadataEntries bounds the hashes kept for titles with no row
// (about 200 bytes each). metadataCacheMax matches it for persisted rows.
const (
	memoryMetadataEntries = 16 << 10
	metadataCacheMax      = 16 << 10
)

// PersistFor limits database writes to items persist accepts; the rest
// keep their hashes in a bounded memory cache. Call before serving.
func (q *MetadataQueue) PersistFor(persist func(context.Context, core.RatingKey) bool) {
	if q != nil {
		q.mu.Lock()
		q.persist = persist
		q.mu.Unlock()
	}
}

// PersistBatchFor supplies a batched counterpart to PersistFor so page reads
// check persistence in chunked queries rather than one SELECT per image.
func (q *MetadataQueue) PersistBatchFor(persistBatch func(context.Context, []core.RatingKey) map[core.RatingKey]bool) {
	if q != nil {
		q.mu.Lock()
		q.persistBatch = persistBatch
		q.mu.Unlock()
	}
}

type preloadedPersistKey struct{}
type preloadedMetadataKey struct{}

type artworkMetadataLookup struct {
	request frontend.ArtworkRequest
	image   frontend.Image
}

func (q *MetadataQueue) checkPersistBatch(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]bool {
	unique := make([]core.RatingKey, 0, len(keys))
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, k := range keys {
		if k == 0 || seen[k] {
			continue
		}
		seen[k] = true
		unique = append(unique, k)
	}
	if len(unique) == 0 {
		return nil
	}
	q.mu.Lock()
	persist := q.persist
	persistBatch := q.persistBatch
	q.mu.Unlock()
	if persistBatch != nil {
		return persistBatch(ctx, unique)
	}
	out := make(map[core.RatingKey]bool, len(unique))
	if persist == nil {
		for _, k := range unique {
			out[k] = true
		}
		return out
	}
	for _, k := range unique {
		out[k] = persist(ctx, k)
	}
	return out
}

// Preload resolves stored artwork metadata and stale-row persistence checks for
// a batch of images in chunked queries so page listing never issues a query per
// image or per title.
func (q *MetadataQueue) Preload(ctx context.Context, items []artworkMetadataLookup) context.Context {
	if q == nil || q.db == nil || q.active == nil || q.read == nil || q.ctx.Err() != nil || len(items) == 0 {
		return ctx
	}
	now := time.Now().Unix()
	storedOnly := frontend.StoredArtwork(ctx)
	touchWindow := int64(metadataTouchEvery / time.Second)
	type staleEntry struct {
		key string
		req frontend.ArtworkRequest
		md  artworkMetadata
	}
	type missEntry struct {
		key string
		req frontend.ArtworkRequest
	}
	var staleCached []staleEntry
	var misses []missEntry
	seen := make(map[string]bool, len(items))

	q.mu.Lock()
	for _, item := range items {
		if item.request.Viewer == nil {
			continue
		}
		key := artworkMetadataKey(item.request, item.image)
		if seen[key] {
			continue
		}
		seen[key] = true
		if cached, ok := q.cache[key]; ok && cached.complete() {
			if !storedOnly && now-cached.usedAt >= touchWindow {
				staleCached = append(staleCached, staleEntry{key: key, req: item.request, md: cached})
			}
			continue
		}
		if _, ok := q.memory.Get(key); ok {
			continue
		}
		misses = append(misses, missEntry{key: key, req: item.request})
	}
	q.mu.Unlock()

	if len(staleCached) == 0 && len(misses) == 0 {
		return ctx
	}

	persistMap := map[core.RatingKey]bool{}
	preloaded := map[string]artworkMetadata{}

	var pluginKeys []core.RatingKey
	for _, m := range misses {
		if isNonCatalogArtworkKey(m.req.Item) {
			pluginKeys = append(pluginKeys, m.req.Item)
		}
	}
	if len(pluginKeys) > 0 {
		checkCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		for k, v := range q.checkPersistBatch(checkCtx, pluginKeys) {
			persistMap[k] = v
		}
		cancel()
	}

	var dbMisses []missEntry
	for _, m := range misses {
		if isNonCatalogArtworkKey(m.req.Item) {
			if p, known := persistMap[m.req.Item]; known && !p {
				preloaded[m.key] = artworkMetadata{}
				continue
			}
		}
		dbMisses = append(dbMisses, m)
	}

	var loaded []staleEntry
	var missedKeys []string
	if len(dbMisses) > 0 {
		loadCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		keys := make([]string, len(dbMisses))
		for i, m := range dbMisses {
			keys[i] = m.key
		}
		query, payload, err := store.TextKeyLookup(store.DialectOf(q.db), keys, "artwork_image_metadata", "image_key", "image_key,width,height,blurhash,thumbhash,used_at")
		var rows *sql.Rows
		if err == nil {
			rows, err = q.db.QueryContext(loadCtx, query, payload)
		}
		// Keep the batch authoritative for this page even if its read expires.
		// Retrying each cold key separately turns a busy database into one
		// timeout per image. A later page can retry the batch.
		for _, m := range dbMisses {
			preloaded[m.key] = artworkMetadata{}
		}

		if err == nil {
			found := make(map[string]artworkMetadata, len(dbMisses))
			for rows.Next() {
				var k string
				var md artworkMetadata
				if err := rows.Scan(&k, &md.width, &md.height, &md.blurhash, &md.thumbhash, &md.usedAt); err == nil {
					found[k] = md
				}
			}
			rowsErr := rows.Err()
			rows.Close()
			if rowsErr == nil {
				for _, m := range dbMisses {
					if md, ok := found[m.key]; ok && md.usable() {
						loaded = append(loaded, staleEntry{key: m.key, req: m.req, md: md})
						preloaded[m.key] = md
					} else {
						preloaded[m.key] = artworkMetadata{}
						missedKeys = append(missedKeys, m.key)
					}
				}
			} else {
				// Avoid falling through to per-key SELECTs on a partial batch failure.
				for _, m := range dbMisses {
					preloaded[m.key] = artworkMetadata{}
				}
			}
		} else {
			// Batch query timed out or failed: suppress per-key N+1 fallback for
			// this request only (without caching negative misses across requests).
			for _, m := range dbMisses {
				preloaded[m.key] = artworkMetadata{}
			}
		}
		cancel()
	}
	if storedOnly {
		return context.WithValue(ctx, preloadedMetadataKey{}, preloaded)
	}

	var needPersist []core.RatingKey
	for _, sc := range staleCached {
		if sc.req.Item != 0 {
			if _, known := persistMap[sc.req.Item]; !known {
				needPersist = append(needPersist, sc.req.Item)
			}
		}
	}
	for _, ld := range loaded {
		if ld.req.Item != 0 && now-ld.md.usedAt >= touchWindow {
			if _, known := persistMap[ld.req.Item]; !known {
				needPersist = append(needPersist, ld.req.Item)
			}
		}
	}
	if len(needPersist) > 0 {
		checkCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		for k, v := range q.checkPersistBatch(checkCtx, needPersist) {
			persistMap[k] = v
		}
		cancel()
	}

	q.mu.Lock()
	if q.misses != nil {
		missUntil := now + 30
		for _, k := range missedKeys {
			q.misses.Add(k, missUntil)
		}
		for _, ld := range loaded {
			q.misses.Remove(ld.key)
		}
	}
	for _, sc := range staleCached {
		if sc.req.Item != 0 {
			p, known := persistMap[sc.req.Item]
			if !known {
				continue
			}
			if !p {
				delete(q.cache, sc.key)
				q.memory.Add(sc.key, sc.md)
				continue
			}
		}
		md := sc.md
		if cached, ok := q.cache[sc.key]; ok && cached.usedAt > md.usedAt {
			md.usedAt = cached.usedAt
		}
		q.touch(sc.key, &md)
		q.cache[sc.key] = md
	}
	for _, ld := range loaded {
		if ld.req.Item != 0 && now-ld.md.usedAt >= touchWindow {
			p, known := persistMap[ld.req.Item]
			if !known {
				continue
			}
			if !p {
				md := q.preferCached(ld.key, ld.md)
				delete(q.cache, ld.key)
				q.memory.Add(ld.key, md)
				continue
			}
		}
		md := q.preferCached(ld.key, ld.md)
		preloaded[ld.key] = md
		q.touch(ld.key, &md)
		if len(q.cache) >= metadataCacheMax {
			q.cache = map[string]artworkMetadata{}
		}
		q.cache[ld.key] = md
	}
	q.mu.Unlock()

	if len(persistMap) > 0 {
		ctx = context.WithValue(ctx, preloadedPersistKey{}, persistMap)
	}
	if len(preloaded) > 0 {
		ctx = context.WithValue(ctx, preloadedMetadataKey{}, preloaded)
	}
	return ctx
}

func (q *MetadataQueue) persistable(ctx context.Context, req frontend.ArtworkRequest) bool {
	if req.Item == 0 {
		return true
	}
	if preloaded, ok := ctx.Value(preloadedPersistKey{}).(map[core.RatingKey]bool); ok {
		if v, found := preloaded[req.Item]; found {
			return v
		}
	}
	q.mu.Lock()
	persist := q.persist
	q.mu.Unlock()
	if persist == nil {
		return true
	}
	if reqmemo.Active(ctx) {
		v, _ := reqmemo.Do(ctx, "artwork:persist:"+req.Item.String(), func() (bool, error) {
			return persist(ctx, req.Item), nil
		})
		return v
	}
	return persist(ctx, req.Item)
}

type artworkMetadata struct {
	width, height int
	blurhash      string
	thumbhash     string
	// usedAt is the row's used_at as last read or touched (Unix seconds).
	usedAt int64
}

func (m artworkMetadata) usable() bool {
	return m.blurhash != "" || m.thumbhash != ""
}

func (m artworkMetadata) hasBlurHash() bool {
	return m.width > 0 && m.height > 0 && m.blurhash != ""
}

func (m artworkMetadata) complete() bool {
	return m.hasBlurHash() && m.thumbhash != ""
}

var errTemporaryArtwork = errors.New("temporary artwork")

type artworkMetadataJob struct {
	key     string
	request frontend.ArtworkRequest
	image   frontend.Image
	// evidence carries the viewer's visibility evidence, read once for the
	// whole batch the job arrived in (warmMetadataVisibility); nil reads its own.
	evidence context.Context
}

// result is published before done closes and is immutable afterwards.
type artworkMetadataCompletion struct {
	done   chan struct{}
	result artworkMetadata
}

func NewMetadataQueue(ctx context.Context, db *sql.DB, active func(context.Context, int64) (*core.User, error), read func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error)) *MetadataQueue {
	ctx = perftrace.WithOrigin(ctx, "artwork metadata")
	q := &MetadataQueue{ctx: ctx, db: db, active: active, read: read, jobs: make(chan artworkMetadataJob, 128), cache: map[string]artworkMetadata{}, pending: map[string]*artworkMetadataCompletion{}, retry: lru.New(lru.Options[string, artworkMetadataRetry]{MaxEntries: metadataCacheMax}), touches: make(chan string, 2048),
		memory: lru.New(lru.Options[string, artworkMetadata]{MaxEntries: memoryMetadataEntries}),
		misses: lru.New(lru.Options[string, int64]{MaxEntries: 4096})}
	ready := make(chan artworkMetadataJob)
	writes := make(chan artworkMetadataResult, cap(q.jobs))
	if !store.HasBookkeeping(db) {
		q.workers.Add(1)
		go q.runWrites(writes)
	}
	q.workers.Add(1)
	go q.prepareJobs(ready)
	for i := 0; i < 2; i++ {
		q.workers.Add(1)
		go q.run(ready, writes)
	}
	if !store.HasBookkeeping(db) {
		q.workers.Add(1)
		go q.runTouches()
	}
	return q
}

func artworkMetadataKey(req frontend.ArtworkRequest, img frontend.Image) string {
	h := sha256.New()
	viewer := int64(0)
	if req.Viewer != nil {
		viewer = req.Viewer.ID
	}
	// Personalized overlays can render differently for the same underlying
	// descriptor, so keep the viewer scope even for other artwork providers.
	// Variant/language selection must be represented by the descriptor tag;
	// identical descriptors share metadata across a viewer's devices.
	for _, part := range []string{"blurhash-v1", strconv.FormatInt(viewer, 10), req.Item.String(), req.Channel,
		img.Kind, img.Path, img.Tag, img.Subject} {
		// Length prefix prevents ambiguous identities even for unusual strings.
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

const artworkInflightWait = 100 * time.Millisecond

func (q *MetadataQueue) Get(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image) frontend.Image {
	if q == nil || q.db == nil || q.active == nil || q.read == nil || req.Viewer == nil || q.ctx.Err() != nil {
		return img
	}
	key := artworkMetadataKey(req, img)
	stored, have := q.stored(ctx, req, key)
	if have {
		img = applyArtworkMetadata(img, stored)
	}
	if stored.complete() || frontend.StoredArtwork(ctx) {
		return img
	}
	// A listing never starts hashing: it waits briefly only for a hash a
	// client's own image read already started (Observe).
	pending, ready := q.inflight(key)
	if ready.complete() {
		return applyArtworkMetadata(img, ready)
	}
	if pending == nil || (frontend.SynchronousArtworkBlurHashOnly(ctx) && stored.hasBlurHash()) {
		return img
	}
	wait, ok := synchronousArtworkWait(ctx)
	if !ok {
		return img
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-pending.done:
		if pending.result.complete() {
			return applyArtworkMetadata(img, pending.result)
		}
	case <-ctx.Done():
	case <-q.ctx.Done():
	case <-timer.C:
	}
	return img
}

// Observe is told when a client was served img: it is the one use that
// hashes an image, so a listing never computes metadata for artwork nobody
// loaded. A stored or already computed result queues nothing.
func (q *MetadataQueue) Observe(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image) {
	if q == nil || q.db == nil || q.active == nil || q.read == nil || req.Viewer == nil || q.ctx.Err() != nil || metadataRead(ctx) {
		return
	}
	key := artworkMetadataKey(req, img)
	if stored, _ := q.stored(ctx, req, key); stored.complete() {
		return
	}
	q.enqueue(req, img, key)
}

// inflight returns a hash that is computed or being computed for key,
// starting none.
func (q *MetadataQueue) inflight(key string) (*artworkMetadataCompletion, artworkMetadata) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if cached := q.cache[key]; cached.complete() {
		return nil, cached
	}
	if held, ok := q.memory.Get(key); ok && held.complete() {
		return nil, held
	}
	return q.pending[key], artworkMetadata{}
}

type metadataReadKey struct{}

// metadataRead marks the hashing worker's own image read: it is not a
// client's use of the image (Observe) and needs no keep decision (Source.Read).
func metadataRead(ctx context.Context) bool {
	return ctx.Value(metadataReadKey{}) != nil
}

func applyArtworkMetadata(img frontend.Image, metadata artworkMetadata) frontend.Image {
	img.Width, img.Height, img.BlurHash, img.ThumbHash = metadata.width, metadata.height, metadata.blurhash, metadata.thumbhash
	return img
}

func (q *MetadataQueue) stored(ctx context.Context, req frontend.ArtworkRequest, key string) (artworkMetadata, bool) {
	q.mu.Lock()
	if cached, ok := q.cache[key]; ok && cached.complete() {
		q.mu.Unlock()
		if !frontend.StoredArtwork(ctx) && time.Now().Unix()-cached.usedAt >= int64(metadataTouchEvery/time.Second) {
			cached = q.remember(ctx, req, key, cached)
		}
		return cached, true
	}
	if held, ok := q.memory.Get(key); ok {
		q.mu.Unlock()
		return held, true
	}
	if q.misses != nil {
		if until, ok := q.misses.Get(key); ok && time.Now().Unix() < until {
			q.mu.Unlock()
			return artworkMetadata{}, false
		}
	}
	q.mu.Unlock()
	if preloaded, ok := ctx.Value(preloadedMetadataKey{}).(map[string]artworkMetadata); ok {
		if m, found := preloaded[key]; found {
			return m, m.usable()
		}
	}
	if isNonCatalogArtworkKey(req.Item) && !q.persistable(ctx, req) {
		return artworkMetadata{}, false
	}
	// A free lookup is a cheap join. A locked database must not hold the page.
	loadCtx, cancel := context.WithTimeout(ctx, 8*time.Millisecond)
	metadata, err := q.load(loadCtx, key)
	cancel()
	if err != nil || !metadata.usable() {
		if err == sql.ErrNoRows && q.misses != nil {
			q.mu.Lock()
			q.misses.Add(key, time.Now().Unix()+30)
			q.mu.Unlock()
		}
		return artworkMetadata{}, false
	}
	if q.misses != nil {
		q.mu.Lock()
		q.misses.Remove(key)
		q.mu.Unlock()
	}
	if frontend.StoredArtwork(ctx) {
		return metadata, true
	}
	return q.remember(ctx, req, key, metadata), true
}

func (q *MetadataQueue) remember(ctx context.Context, req frontend.ArtworkRequest, key string, metadata artworkMetadata) artworkMetadata {
	// Metadata can outlive a title removed from the library by tier cleanup.
	// Check current persistence before refreshing that row, outside the mutex.
	// Fresh cache hits and memory-only hashes require no additional lookup.
	if time.Now().Unix()-metadata.usedAt >= int64(metadataTouchEvery/time.Second) {
		checkCtx, cancel := context.WithTimeout(ctx, 8*time.Millisecond)
		persist := q.persistable(checkCtx, req)
		cancel()
		if !persist {
			q.mu.Lock()
			metadata = q.preferCached(key, metadata)
			delete(q.cache, key)
			q.memory.Add(key, metadata)
			q.mu.Unlock()
			return metadata
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	metadata = q.preferCached(key, metadata)
	q.touch(key, &metadata)
	if len(q.cache) >= metadataCacheMax {
		q.cache = map[string]artworkMetadata{}
	}
	q.cache[key] = metadata
	return metadata
}

// preferCached keeps a complete result published while a storage read was in flight.
// The caller holds q.mu.
func (q *MetadataQueue) preferCached(key string, metadata artworkMetadata) artworkMetadata {
	cached := q.cache[key]
	if cached.complete() {
		return cached
	}
	metadata.usedAt = max(metadata.usedAt, cached.usedAt)
	return metadata
}

func (q *MetadataQueue) enqueue(req frontend.ArtworkRequest, img frontend.Image, key string) (*artworkMetadataCompletion, artworkMetadata) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if cached := q.cache[key]; cached.complete() {
		return nil, cached
	}
	if held, ok := q.memory.Get(key); ok && held.complete() {
		return nil, held
	}
	if pending := q.pending[key]; pending != nil {
		return pending, artworkMetadata{}
	}
	retry, _ := q.retry.Get(key)
	if q.ctx.Err() != nil || time.Now().Unix() < retry.until || len(q.pending) >= cap(q.jobs) {
		return nil, artworkMetadata{}
	}
	pending := &artworkMetadataCompletion{done: make(chan struct{})}
	// Only the ID is retained. Current membership and policy are checked by
	// the worker before any bytes are fetched.
	req.Viewer = &core.User{ID: req.Viewer.ID}
	select {
	case q.jobs <- artworkMetadataJob{key: key, request: req, image: img}:
		q.pending[key] = pending
		if q.idle == nil {
			q.idle = make(chan struct{})
		}
		return pending, artworkMetadata{}
	default:
		return nil, artworkMetadata{}
	}
}

// WaitIdle blocks until queued hashes have been stored or ctx ends.
func (q *MetadataQueue) WaitIdle(ctx context.Context) error {
	if q == nil {
		return nil
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		q.mu.Lock()
		n := len(q.pending)
		q.mu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func synchronousArtworkWait(ctx context.Context) (time.Duration, bool) {
	deadline, ok := frontend.SynchronousArtworkDeadline(ctx)
	if !ok {
		return 0, false
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0, false
	}
	if remaining > artworkInflightWait {
		remaining = artworkInflightWait
	}
	return remaining, true
}

func (q *MetadataQueue) run(ready <-chan artworkMetadataJob, writes chan<- artworkMetadataResult) {
	defer q.workers.Done()
	for {
		select {
		case <-q.ctx.Done():
			return
		case job := <-ready:
			ctx, cancel := q.jobContext(job)
			result := q.compute(ctx, job)
			cancel()
			if !result.write {
				q.complete(result)
				continue
			}
			if store.HasBookkeeping(q.db) {
				saved := result
				if !store.QueueBookkeeping(q.db, store.BookkeepingKey{Kind: "artwork metadata result", ID: result.key}, store.BookkeepingWrite{
					ObservedAt: result.attemptedAt,
					Apply: func(ctx context.Context, tx *sql.Tx) error {
						return saveArtworkMetadataResult(ctx, tx, &saved)
					},
				}) {
					result.persist = false
				}
				// The image hash can be returned as soon as the worker computes it.
				q.complete(result)
				continue
			}
			select {
			case <-q.ctx.Done():
				return
			case writes <- result:
			}
		}
	}
}

// jobContext bounds one job. A job carrying its batch's visibility evidence
// keeps those values and the queue's cancellation, not the batch's deadline.
func (q *MetadataQueue) jobContext(job artworkMetadataJob) (context.Context, context.CancelFunc) {
	if job.evidence == nil {
		return context.WithTimeout(q.ctx, 30*time.Second)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(job.evidence), 30*time.Second)
	stop := context.AfterFunc(q.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (q *MetadataQueue) complete(result artworkMetadataResult) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := result.key
	if result.retry.until != 0 {
		q.retry.Add(key, result.retry)
	} else {
		q.retry.Remove(key)
	}
	if result.metadata.complete() {
		if result.persist {
			if len(q.cache) >= metadataCacheMax {
				q.cache = map[string]artworkMetadata{}
			}
			q.cache[key] = result.metadata
		} else {
			q.memory.Add(key, result.metadata)
		}
	}
	pending := q.pending[key]
	pending.result = result.metadata
	close(pending.done)
	delete(q.pending, key)
	if len(q.pending) == 0 && q.idle != nil {
		close(q.idle)
		q.idle = nil
	}
}

// Idle returns nil when no image's metadata is queued or being computed,
// or a signal closed when the last one completes.
func (q *MetadataQueue) Idle() <-chan struct{} {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.idle
}

func (q *MetadataQueue) load(ctx context.Context, key string) (artworkMetadata, error) {
	var m artworkMetadata
	err := q.db.QueryRowContext(ctx, `SELECT width,height,blurhash,thumbhash,used_at FROM artwork_image_metadata WHERE image_key=?`, key).Scan(&m.width, &m.height, &m.blurhash, &m.thumbhash, &m.usedAt)
	return m, err
}

// compute runs with the per-image claim held in pending until complete publishes
// the result. Shared databases may see concurrent work from different processes.
func (q *MetadataQueue) compute(ctx context.Context, job artworkMetadataJob) artworkMetadataResult {
	result := artworkMetadataResult{key: job.key, persist: q.persistable(ctx, job.request)}
	viewer, err := q.active(ctx, job.request.Viewer.ID)
	if err != nil || viewer == nil || viewer.ID != job.request.Viewer.ID {
		// Viewer lookup failures are local to this queue and may recover.
		result.retry = nextArtworkMetadataRetry(artworkMetadataRetry{}, core.ErrUnauthorized)
		return result
	}
	job.request.Viewer = viewer
	now := time.Now().Unix()
	var prior artworkMetadataRetry
	if result.persist {
		metadata, err := q.load(ctx, job.key)
		if err == nil && metadata.complete() {
			result.metadata = metadata
			return result
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			result.retry = nextArtworkMetadataRetry(prior, err)
			return result
		}
		prior, err = q.loadRetry(ctx, job.key)
		if err != nil {
			result.retry = nextArtworkMetadataRetry(prior, err)
			return result
		}
	} else {
		q.mu.Lock()
		prior, _ = q.retry.Get(job.key)
		q.mu.Unlock()
	}
	if now < prior.until {
		result.retry = prior
		return result
	}

	result.attemptedAt = now
	metadata, err := q.hashImage(ctx, job)
	if err != nil {
		if q.ctx.Err() == nil {
			result.retry = nextArtworkMetadataRetry(prior, err)
			result.write = result.persist
		}
		return result
	}
	metadata.usedAt = time.Now().Unix()
	result.metadata = metadata
	result.write = result.persist
	result.clearRetry = prior.failures != 0
	return result
}

func (q *MetadataQueue) hashImage(ctx context.Context, job artworkMetadataJob) (artworkMetadata, error) {
	ctx = kitimages.TrackCachePolicy(context.WithValue(ctx, metadataReadKey{}, true))
	data, _, err := q.read(ctx, job.request, job.image, frontend.ArtworkTransform{})
	if err != nil {
		return artworkMetadata{}, err
	}
	if kitimages.NoStore(ctx) {
		return artworkMetadata{}, errTemporaryArtwork
	}
	if len(data) == 0 || len(data) > 15<<20 {
		return artworkMetadata{}, core.ErrNotAvailable
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4000 || cfg.Height > 4000 || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return artworkMetadata{}, core.ErrNotAvailable
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return artworkMetadata{}, err
	}
	hash, err := artwork.BlurHash(decoded, 4, 3)
	if err != nil {
		return artworkMetadata{}, err
	}
	thumb, err := artwork.ThumbHash(decoded)
	if err != nil {
		return artworkMetadata{}, err
	}
	thumbhash := base64.StdEncoding.EncodeToString(thumb)
	if q.RememberHashes != nil && !job.request.Item.IsPluginKey() {
		q.RememberHashes(ctx, data, hash, thumbhash)
	}
	return artworkMetadata{width: decoded.Bounds().Dx(), height: decoded.Bounds().Dy(), blurhash: hash, thumbhash: thumbhash}, nil
}

// Wait joins workers after the owning context is cancelled.
func (q *MetadataQueue) Wait() { q.workers.Wait() }
