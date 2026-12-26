package tmdb

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	defaultDiskCacheSlots    = 2048
	defaultDiskCacheMaxEntry = 256 << 10
	maxDiskResponseBytes     = 32 << 20
	diskCacheFilename        = "responses-v2.sqlite"
	diskBatchDelay           = 100 * time.Millisecond
	diskBatchEntries         = 32
	diskQueueBytes           = 64 << 20
)

// The response database is disposable and separate from Ether's durable store.
// Fixed slots bound the number of rows and the space used by compressed bodies.
// Keep expiry and validators on separate pages so revalidation need only touch
// metadata, even for a large response.
type diskCache struct {
	dir      string
	slots    int
	maxEntry int

	dbMu    sync.RWMutex
	db      *sql.DB
	rebuild atomic.Bool // readers flag the open database for the next writer
	// A bad payload is repaired on the next write to its slot.
	badSlots map[int][sha256.Size]byte

	legacyOnce     sync.Once
	testLegacyHook func(drop func())

	queueMu     sync.Mutex
	queued      map[int]diskWrite
	queuedBytes int
	idle        chan struct{}
	stopping    chan struct{}
	// legacyDone is closed when the lazy background removal of the released
	// cache format finishes. Only close waits on it.
	legacyDone chan struct{}
}

type diskWrite struct {
	digest [sha256.Size]byte
	entry  cacheEntry
	seed   bool
}

func newDiskCache(dir string, slots, maxEntry int) *diskCache {
	if dir == "" {
		return nil
	}
	if slots <= 0 {
		slots = defaultDiskCacheSlots
	}
	if maxEntry <= 0 {
		maxEntry = defaultDiskCacheMaxEntry
	}
	return &diskCache{dir: dir, slots: slots, maxEntry: maxEntry, stopping: make(chan struct{})}
}

func (d *diskCache) startLegacyCleanup() {
	d.queueMu.Lock()
	select {
	case <-d.stopping:
		d.queueMu.Unlock()
		return
	default:
	}
	done := make(chan struct{})
	d.legacyDone = done
	d.queueMu.Unlock()
	go func() {
		defer close(done)
		drop := func() { dropLegacyCache(d.dir, d.stopping) }
		if d.testLegacyHook != nil {
			d.testLegacyHook(drop)
			return
		}
		drop()
	}()
}

func cacheDigest(sanitizedURL string) [sha256.Size]byte {
	return sha256.Sum256([]byte(sanitizedURL))
}

func (d *diskCache) slot(digest [sha256.Size]byte) int {
	return int(binary.BigEndian.Uint32(digest[:4]) % uint32(d.slots))
}

// open requires the exclusive dbMu lock. Reads do not create a database or
// run schema writes.
func (d *diskCache) open(write bool) (*sql.DB, error) {
	if d.db != nil {
		return d.db, nil
	}
	path, err := filepath.Abs(filepath.Join(d.dir, diskCacheFilename))
	if err != nil {
		return nil, err
	}
	if write {
		if err := os.MkdirAll(d.dir, 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
		} else if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	} else if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	path = filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" && path[0] != '/' {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path}
	const pageSize = 4096
	maxPages := 16 + int64(d.slots)*(int64(d.maxEntry)+2*pageSize)/pageSize
	// An in-memory rollback journal and synchronous=OFF avoid fsync and
	// writing a second copy of the batch. A crash can discard this cache.
	db, err := sql.Open("sqlite", uri.String()+"?mode=rw&_txlock=immediate"+
		"&_pragma=synchronous(OFF)&_pragma=journal_mode(MEMORY)&_pragma=busy_timeout(50)"+
		fmt.Sprintf("&_pragma=page_size(%d)&_pragma=max_page_count(%d)", pageSize, maxPages))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	d.db = db
	return db, nil
}

func (d *diskCache) get(digest [sha256.Size]byte) (cacheEntry, bool) {
	if d == nil {
		return cacheEntry{}, false
	}
	d.legacyOnce.Do(d.startLegacyCleanup)
	d.dbMu.RLock()
	if d.db == nil && !d.rebuild.Load() {
		d.dbMu.RUnlock()
		d.openForRead()
		d.dbMu.RLock()
	}
	select {
	case <-d.stopping:
		d.dbMu.RUnlock()
		return cacheEntry{}, false
	default:
	}
	db := d.db
	if db == nil || d.rebuild.Load() {
		d.dbMu.RUnlock()
		return cacheEntry{}, false
	}
	var packed, hash []byte
	var expires int64
	var etag string
	slot := d.slot(digest)
	err := db.QueryRow(`SELECT b.body, m.hash, m.expires, m.etag
		FROM responses m JOIN bodies b USING (slot) WHERE m.slot=? AND m.digest=?`,
		slot, digest[:]).Scan(&packed, &hash, &expires, &etag)
	if diskCacheNeedsRebuild(err) {
		d.rebuild.Store(true)
	}
	d.dbMu.RUnlock()
	if err != nil {
		return cacheEntry{}, false
	}
	entry := cacheEntry{etag: etag, expires: time.Unix(0, expires)}
	if time.Since(entry.expires) > staleRetention || etag == "" && !time.Now().Before(entry.expires) {
		return cacheEntry{}, false
	}
	entry.body = unpackDiskBody(packed, hash, d.maxEntry)
	if entry.body == nil {
		d.dbMu.Lock()
		if d.db == db {
			if d.badSlots == nil {
				d.badSlots = make(map[int][sha256.Size]byte)
			}
			d.badSlots[slot] = digest
		}
		d.dbMu.Unlock()
		return cacheEntry{}, false
	}
	return entry, true
}

func (d *diskCache) openForRead() {
	d.dbMu.Lock()
	defer d.dbMu.Unlock()
	select {
	case <-d.stopping:
		return
	default:
	}
	if !d.rebuild.Load() {
		if _, err := d.open(false); diskCacheNeedsRebuild(err) {
			d.rebuild.Store(true)
		}
	}
}

func diskCacheNeedsRebuild(err error) bool {
	var dbErr *sqlite.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &dbErr) {
		return false
	}
	switch dbErr.Code() & 0xff {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_INTERRUPT:
		return false
	default:
		return true
	}
}

func unpackDiskBody(packed, hash []byte, maxEntry int) []byte {
	if len(packed) > maxEntry {
		return nil
	}
	z, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil
	}
	defer z.Close()
	body, err := io.ReadAll(io.LimitReader(z, maxDiskResponseBytes+1))
	sum := sha256.Sum256(body)
	if err != nil || len(body) == 0 || len(body) > maxDiskResponseBytes || !bytes.Equal(sum[:], hash) {
		return nil
	}
	return body
}

func (d *diskCache) queuePut(digest [sha256.Size]byte, e cacheEntry, seed bool) {
	if d == nil || len(e.body) == 0 || len(e.body) > maxDiskResponseBytes {
		return
	}
	d.legacyOnce.Do(d.startLegacyCleanup)
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	select {
	case <-d.stopping:
		return
	default:
	}
	slot := d.slot(digest)
	prior, queued := d.queued[slot]
	if queued && e.expires.Before(prior.entry.expires) ||
		queued && seed && !prior.seed && prior.digest == digest && bytes.Equal(e.body, prior.entry.body) ||
		!queued && len(d.queued) >= diskBatchEntries ||
		d.queuedBytes-len(prior.entry.body)+len(e.body) > diskQueueBytes {
		return
	}
	if d.queued == nil {
		d.queued = make(map[int]diskWrite)
	}
	d.queued[slot] = diskWrite{digest, e, seed}
	d.queuedBytes += len(e.body) - len(prior.entry.body)
	if d.idle == nil {
		d.idle = make(chan struct{})
		go d.drain()
	}
}

func (d *diskCache) drain() {
	for {
		timer := time.NewTimer(diskBatchDelay)
		select {
		case <-timer.C:
		case <-d.stopping:
			timer.Stop()
		}
		d.queueMu.Lock()
		batch := d.queued
		d.queued = nil
		d.queuedBytes = 0
		d.queueMu.Unlock()
		d.writeBatch(batch)

		d.queueMu.Lock()
		if len(d.queued) == 0 {
			close(d.idle)
			d.idle = nil
			d.queueMu.Unlock()
			return
		}
		d.queueMu.Unlock()
	}
}

func (d *diskCache) writeBatch(batch map[int]diskWrite) {
	d.dbMu.Lock()
	defer d.dbMu.Unlock()
	// Reads only flag the database. The writer holds the exclusive lock
	// through close, removal and reopen, including on Windows.
	alreadyRebuilding := d.rebuild.Load()
	if alreadyRebuilding && !d.discardDB() {
		return
	}
	write := func() error {
		db, err := d.open(true)
		if err != nil {
			return err
		}
		return d.commitBatch(db, batch, d.badSlots)
	}
	err := write()
	if diskCacheNeedsRebuild(err) {
		d.rebuild.Store(true)
		if !alreadyRebuilding && d.discardDB() {
			err = write()
			d.rebuild.Store(diskCacheNeedsRebuild(err))
		}
	}
	if err == nil {
		for slot := range batch {
			delete(d.badSlots, slot)
		}
	}
}

// discardDB requires the exclusive dbMu lock. Leave the rebuild flag set
// after a failed removal so the next batch can try again.
func (d *diskCache) discardDB() bool {
	if d.db != nil {
		_ = d.db.Close()
		d.db = nil
	}
	if err := os.Remove(filepath.Join(d.dir, diskCacheFilename)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	clear(d.badSlots)
	d.rebuild.Store(false)
	return true
}

// The cache is optional, so I/O failures never fail a TMDB request.
func (d *diskCache) commitBatch(db *sql.DB, batch map[int]diskWrite, badSlots map[int][sha256.Size]byte) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS responses (
		slot INTEGER PRIMARY KEY, digest BLOB NOT NULL, hash BLOB NOT NULL,
		expires INTEGER NOT NULL, etag TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS bodies (
		slot INTEGER PRIMARY KEY, body BLOB NOT NULL
	);`); err != nil {
		return err
	}
	z, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	if err != nil {
		return err
	}
	for slot, w := range batch {
		badDigest, bad := badSlots[slot]
		if err := d.writeEntry(tx, z, slot, w, bad && badDigest == w.digest); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *diskCache) writeEntry(tx *sql.Tx, z *gzip.Writer, slot int, w diskWrite, repair bool) error {
	var digest, hash []byte
	var expires int64
	var etag string
	err := tx.QueryRow(`SELECT digest, hash, expires, etag FROM responses WHERE slot=?`, slot).
		Scan(&digest, &hash, &expires, &etag)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	entry := w.entry
	expiry := entry.expires.UnixNano()
	if expiry < expires {
		return nil
	}
	sum := sha256.Sum256(entry.body)
	sameBody := !repair && bytes.Equal(sum[:], hash)
	if sameBody && bytes.Equal(w.digest[:], digest) {
		fresh := time.Now().UnixNano() < expires
		// An artwork seed can renew an expired derived row. If TMDB
		// supplied a validator for this payload, let its endpoint revalidate.
		if w.seed && etag != "" || fresh && (w.seed || entry.etag == etag) {
			return nil
		}
	}
	if !sameBody {
		var buf bytes.Buffer
		z.Reset(&buf)
		_, err = z.Write(entry.body)
		if closeErr := z.Close(); err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
		if buf.Len() > d.maxEntry {
			return nil
		}
		if _, err := tx.Exec(`INSERT INTO bodies(slot,body) VALUES (?,?)
			ON CONFLICT(slot) DO UPDATE SET body=excluded.body`, slot, buf.Bytes()); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`INSERT INTO responses(slot,digest,hash,expires,etag) VALUES (?,?,?,?,?)
		ON CONFLICT(slot) DO UPDATE SET digest=excluded.digest, hash=excluded.hash,
		expires=excluded.expires, etag=excluded.etag`, slot, w.digest[:], sum[:], expiry, entry.etag)
	return err
}

func (d *diskCache) close() {
	d.queueMu.Lock()
	select {
	case <-d.stopping:
	default:
		close(d.stopping)
	}
	idle := d.idle
	legacyDone := d.legacyDone
	d.queueMu.Unlock()
	if idle != nil {
		<-idle
	}
	if legacyDone != nil {
		<-legacyDone
	}
	d.dbMu.Lock()
	defer d.dbMu.Unlock()
	if d.db != nil {
		_ = d.db.Close()
		d.db = nil
	}
}

// legacyBatchNames is how many names one directory read returns.
const legacyBatchNames = 256

// The released format had eight shards, each with 256 fixed slots. Remove
// those files and any interrupted writes in bounded reads without recursing
// or following symlinks. The top-level directory may itself be a mount point.
// A stop signal ends the work promptly.
func dropLegacyCache(dir string, stop <-chan struct{}) {
	for shard := range defaultDiskCacheSlots / 256 {
		select {
		case <-stop:
			return
		default:
		}
		path := filepath.Join(dir, fmt.Sprintf("%02x", shard))
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			continue
		}
		dropLegacyShard(path, stop)
	}
}

// dropLegacyShard removes one shard's legacy files and then the directory.
func dropLegacyShard(path string, stop <-chan struct{}) {
	for {
		removed, finished := dropLegacyNames(path, stop)
		if !finished {
			return
		}
		// Removal fails while the shard still holds files, including any
		// that are not part of the released format.
		if os.Remove(path) == nil || removed == 0 {
			return
		}
		// Some systems skip names removed during a read, so read a shard
		// again while the last full read still found legacy files.
	}
}

// dropLegacyNames reads one shard once. It returns how many legacy files it
// removed and whether it read the whole directory.
func dropLegacyNames(path string, stop <-chan struct{}) (removed int, finished bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	for {
		select {
		case <-stop:
			return removed, false
		default:
		}
		names, err := f.Readdirnames(legacyBatchNames)
		for _, name := range names {
			select {
			case <-stop:
				return removed, false
			default:
			}
			if legacyCacheFile(name) && os.Remove(filepath.Join(path, name)) == nil {
				removed++
			}
		}
		if err != nil {
			return removed, true
		}
	}
}

func legacyCacheFile(name string) bool {
	if len(name) >= 14 && name[0] == '.' && filepath.Ext(name) == ".tmp" && name[3:12] == ".json.gz." {
		name = name[1:11]
	}
	if len(name) != 10 || name[2:] != ".json.gz" {
		return false
	}
	for _, c := range name[:2] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
