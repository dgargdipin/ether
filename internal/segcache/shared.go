package segcache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("segcache", 1, `
CREATE TABLE segcache_pool (id INTEGER PRIMARY KEY CHECK(id=1), token TEXT NOT NULL, used INTEGER NOT NULL DEFAULT 0);
CREATE TABLE segcache_segments (release_id TEXT NOT NULL, segment INTEGER NOT NULL, file TEXT NOT NULL, size INTEGER NOT NULL, touched INTEGER NOT NULL, PRIMARY KEY(release_id,segment));
CREATE INDEX segcache_segments_age ON segcache_segments(touched);
CREATE TABLE segcache_releases (release_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL DEFAULT 0, plays INTEGER NOT NULL DEFAULT 0, played INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL DEFAULT 0, segments INTEGER NOT NULL DEFAULT 0, touched INTEGER NOT NULL DEFAULT 0);
CREATE TABLE segcache_pins (release_id TEXT NOT NULL, reason TEXT NOT NULL, owner TEXT NOT NULL, expires INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(release_id,reason,owner));
CREATE TABLE segcache_files (file TEXT PRIMARY KEY, created INTEGER NOT NULL);
`)
	store.Register("segcache", 2, `
ALTER TABLE segcache_releases ADD COLUMN file TEXT NOT NULL DEFAULT '';
ALTER TABLE segcache_releases ADD COLUMN provenance TEXT NOT NULL DEFAULT '';
`)
	// Retention and the heartbeat orphan scan. The partial index holds only
	// releases with no cached segments, so segment writes never maintain it.
	store.Register("segcache", 3, `
CREATE INDEX segcache_releases_empty ON segcache_releases(touched) WHERE segments=0;
CREATE INDEX segcache_segments_file ON segcache_segments(file);
CREATE INDEX segcache_files_created ON segcache_files(created);
`)
	// Keep the paths of files detached by a blocked-release cleanup until the
	// unlink succeeds. They can be retried by release after a crash.
	store.Register("segcache", 4, `
ALTER TABLE segcache_files ADD COLUMN blocked_release TEXT NOT NULL DEFAULT '';
CREATE INDEX segcache_files_blocked_release ON segcache_files(blocked_release,file) WHERE blocked_release<>'';
`)
	store.Register("segcache", 5, `CREATE TABLE segcache_pool_intents (token TEXT PRIMARY KEY);`)

	// In-flight segment writes share the pool budget with retained media.
	store.Register("segcache_admission", 1, `CREATE TABLE segcache_writes(id TEXT PRIMARY KEY, bytes INTEGER NOT NULL, expires INTEGER NOT NULL);`)
	store.Register("segcache_admission", 2, `ALTER TABLE segcache_segments ADD COLUMN touched_nanos INTEGER NOT NULL DEFAULT 0;`)

	store.Register("segcache_admission", 3, `
ALTER TABLE segcache_pool ADD COLUMN disk_removed BIGINT NOT NULL DEFAULT 0;
`)

	// Evicted bytes whose files are still being unlinked (one row per
	// eviction pass), so free-space measurements on any node count them as
	// free. Its own component keeps the segcache numbering independent.
	store.Register("segcache_reclaim", 1, `CREATE TABLE segcache_reclaim(id TEXT PRIMARY KEY, node TEXT NOT NULL, bytes INTEGER NOT NULL, at INTEGER NOT NULL);`)
}

// reclaimStale is how long an unfinished reclaim record counts: a node that
// died mid-unlink must not hold the floor open for ever.
const reclaimStale = 10 * 60 // seconds

type sharedCache struct {
	smbSpaceMu            sync.Mutex
	smbSpace              smbDiskSample
	localFileBudgetCharge atomic.Int64 // NAS usage sampled before entering the node-local file lock
	beforeUnlink          func()       // tests: runs between an eviction's commit and its unlinks

	db       *sql.DB
	node     string
	token    string // published by ready after initialization
	ready    atomic.Bool
	files    fileStore
	smb      *smbFiles
	fallback *Cache
	root     string
	c        *Cache
	// WAL pools update transient pins locally and serialize their database
	// changes in the outbox. Cluster pools serialize them through commit.
	pinMu        sync.Mutex
	active       map[string]map[string]bool
	touches      map[sharedTouch]time.Time // pending recency updates, guarded by c.mu
	liveSegments map[string]bool           // live pins with a successful segment read or write, guarded by c.mu
	writes       *store.Outbox[sharedWriteKey, func(context.Context) error]
	writeID      atomic.Uint64
}

type sharedWriteKey struct {
	id, purpose string
	sequence    uint64
}

type sharedTouch struct {
	id      string
	segment int
	file    string
}

// OpenShared opens a NAS pool. The directory must already exist and be mounted.
// The server database owns the index, pins and accounting: local SQLite for a
// standalone server, shared PostgreSQL for a cluster. Media files have immutable,
// random names. No SQLite database is placed on the NAS.
// Each mount must expose the same marker created by the first pool member.
func OpenShared(dir string, budget int64, db *sql.DB, node string, logger *slog.Logger) (*Cache, error) {
	return openShared(dir, dir, budget, db, node, logger, nil)
}

// OpenNAS keeps the pool dormant if the NAS is offline at startup. Its local
// fallback is used until the background worker verifies and opens the pool.
func OpenNAS(dir string, nas NAS, budget int64, db *sql.DB, node string, logger *slog.Logger) (*Cache, error, error) {
	files, err := newSMBFiles(nas)
	if err != nil {
		return nil, nil, err
	}
	c, err := openShared(dir, ".", budget, db, node, logger, files)
	if c == nil {
		files.Close()
		return nil, nil, err
	}
	return c, err, nil
}

func openShared(dir, root string, budget int64, db *sql.DB, node string, logger *slog.Logger, smb *smbFiles) (*Cache, error) {
	if db == nil || node == "" {
		return nil, errors.New("shared cache requires a database and node identity")
	}
	if smb == nil && !filepath.IsAbs(dir) {
		return nil, errors.New("shared cache requires an absolute mounted directory")
	}
	if logger == nil {
		logger = slog.Default()
	}
	c := &Cache{dir: dir, dataDir: filepath.Join(root, "shared-data"), logger: logger.With("component", "shared-cache"), budget: max(budget, 0), now: time.Now, protectTTL: defaultProtectTTL}
	s := &sharedCache{db: db, node: node, c: c, active: map[string]map[string]bool{}, root: root, files: localFiles{}, smb: smb}
	c.shared = s
	c.publishRoomLocked()
	if smb != nil {
		s.files = smb
	}
	ctx, cancel := s.context()
	defer cancel()
	wal, err := store.SQLiteWAL(ctx, db)
	if err != nil {
		return nil, err
	}
	if wal {
		s.writes = store.NewOutbox(store.OutboxOptions[sharedWriteKey, func(context.Context) error]{
			SQLiteDB: db,
			Name:     "shared cache playback", Logger: c.logger, Cap: 4096, MaxBackoff: 4 * time.Second,
			Apply: func(ctx context.Context, _ sharedWriteKey, write func(context.Context) error) error {
				return write(ctx)
			},
		})
	}
	err = s.initialize(ctx)
	if err != nil && smb == nil {
		if s.writes != nil {
			closeCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			_ = s.writes.Close(closeCtx)
			stop()
		}
		return nil, err
	}
	if err != nil {
		s.fallback, _ = Open(dir, budget, logger)
		if s.fallback == nil {
			s.fallback = OpenPassThrough(dir, logger)
		}
	}
	c.initEvictWorker(false)
	return c, err
}

const sharedMarker = ".ether-shared-cache"

func (s *sharedCache) initialize(ctx context.Context) error {
	if err := checkPoolFolder(ctx, s.files, s.root); err != nil {
		return err
	}
	if err := writePoolProbe(ctx, s.files, s.root); err != nil {
		return err
	}
	if err := s.openPool(ctx); err != nil {
		return err
	}
	if err := s.files.MkdirAll(ctx, s.c.dataDir, 0755); err != nil {
		return err
	}
	s.ready.Store(true)
	return nil
}

func (c *Cache) NASDiskUsage() DiskUsageFunc {
	if c.shared != nil && c.shared.smb != nil {
		return c.shared.smb.diskUsage
	}
	return nil
}

func (s *sharedCache) localFallback() *Cache {
	if s.ready.Load() {
		return nil
	}
	return s.fallback
}

func (s *sharedCache) openPool(ctx context.Context) error {
	query := `SELECT token FROM segcache_pool WHERE id=1`
	var token string
	err := s.db.QueryRowContext(ctx, query).Scan(&token)
	if !errors.Is(err, sql.ErrNoRows) {
		if err != nil {
			return err
		}
		if err := s.checkMarker(ctx, token); err != nil {
			return err
		}
		s.token = token
		return nil
	}

	marker := filepath.Join(s.root, sharedMarker)
	var reserved string
	if err := s.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, query).Scan(&token)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = s.files.Lstat(ctx, marker); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Never adopt a directory belonging to a local cache.
		if s.smb == nil {
			if _, err = os.Stat(filepath.Join(s.root, "data")); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				return errors.New("choose an empty directory for the shared cache")
			}
		} else {
			entries, e := s.files.ReadDir(ctx, s.root)
			if e != nil {
				return e
			}
			if len(entries) != 0 {
				return errors.New("Choose an empty folder for the shared cache.")
			}
		}
		// Commit ownership before publishing a marker. Each attempt uses a
		// fresh token so a retry against a different mount cannot clone it.
		reserved = randomName()
		_, err = tx.ExecContext(ctx, `INSERT INTO segcache_pool_intents(token) VALUES(?)`, reserved)
		return err
	}); err != nil {
		return err
	}
	if token != "" {
		if err := s.checkMarker(ctx, token); err != nil {
			return err
		}
		s.token = token
		return nil
	}

	if err := s.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, query).Scan(&token)
		if !errors.Is(err, sql.ErrNoRows) {
			if err != nil {
				return err
			}
			return s.checkMarker(ctx, token)
		}
		b, err := s.files.ReadFile(ctx, marker)
		create := errors.Is(err, fs.ErrNotExist) && reserved != ""
		switch {
		case create:
			token = reserved
		case err == nil:
			if err = tx.QueryRowContext(ctx, `SELECT token FROM segcache_pool_intents WHERE token=?`, string(b)).Scan(&token); errors.Is(err, sql.ErrNoRows) {
				return errors.New("shared cache mount belongs to a different pool")
			}
			if err != nil {
				return err
			}
		default:
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO segcache_pool(id,token) VALUES(1,?)`, token); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM segcache_pool_intents`); err != nil {
			return err
		}
		if create {
			return createSharedMarker(ctx, s.files, marker, token)
		}
		return s.checkMarker(ctx, token)
	}); err != nil {
		return err
	}
	s.token = token
	return nil
}

func createSharedMarker(ctx context.Context, files fileStore, path, token string) error {
	f, err := files.OpenFile(ctx, path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("initialize shared cache marker: %w", err)
	}
	info, statErr := f.Stat()
	_, err = io.WriteString(f, token)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil && statErr == nil {
		// Still under the pool lock and before commit. Remove only the file
		// opened by this attempt, including a partial write.
		if _, local := files.(localFiles); !local {
			err = errors.Join(err, files.Remove(ctx, path))
		} else if current, statErr := files.Lstat(ctx, path); statErr == nil && os.SameFile(info, current) {
			err = errors.Join(err, files.Remove(ctx, path))
		}
	}
	return err
}

func randomName() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func (s *sharedCache) checkMount() error {
	ctx, cancel := s.context()
	defer cancel()
	return s.checkMountContext(ctx)
}

func (s *sharedCache) checkMountContext(ctx context.Context) error {
	if !s.ready.Load() {
		return errors.New("The NAS cache is still connecting.")
	}
	return s.checkMarker(ctx, s.token)
}

func (s *sharedCache) checkMarker(ctx context.Context, token string) error {
	b, err := s.files.ReadFile(ctx, filepath.Join(s.root, sharedMarker))
	if err != nil || string(b) != token {
		if s.smb != nil && err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return errors.New("shared cache mount is unavailable or belongs to a different pool")
	}
	return nil
}
func (s *sharedCache) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = store.LockKey(ctx, store.DialectOf(s.db), tx, "segcache:pool"); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *sharedCache) context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}
func (s *sharedCache) log(err error) {
	if err != nil {
		s.c.logger.Warn("shared cache operation", "err", err)
	}
}

// logRows logs a rows iteration error with the operation that produced
// the cursor, so a partial read is attributable in the log.
func (s *sharedCache) logRows(op string, err error) {
	if err != nil {
		s.c.logger.Warn("shared cache "+op+" not fully loaded", "err", err)
	}
}
func (s *sharedCache) path(file string) string {
	return filepath.Join(s.c.dataDir, file[:2], file+".seg")
}
func validFile(file string) bool {
	if len(file) != 32 {
		return false
	}
	_, err := hex.DecodeString(file)
	return err == nil
}
func (s *sharedCache) get(ctx context.Context, id string, seg int) ([]byte, bool) {
	if s.closed() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var file string
	var size int64
	err := s.db.QueryRowContext(ctx, `SELECT file,size FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&file, &size)
	if err != nil || !validFile(file) || ctx.Err() != nil {
		return s.miss()
	}
	if s.checkMountContext(ctx) != nil || ctx.Err() != nil {
		return s.miss()
	}
	var b []byte
	if s.smb == nil {
		b, err = readSegment(s.path(file), size)
	} else {
		var raw []byte
		raw, err = s.files.ReadFile(ctx, s.path(file))
		if err == nil {
			b, err = decodeSegment(raw, size)
		}
	}
	if err != nil {
		if s.writes != nil && ctx.Err() == nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, errCorrupt)) {
			s.writes.Enqueue(sharedWriteKey{id: file, purpose: "damage"}, func(ctx context.Context) error {
				return s.removeDamaged(ctx, id, seg, file, size)
			})
		} else {
			s.reconcileDamage(ctx, id, seg, file, size, err)
		}
	}
	if err != nil || ctx.Err() != nil {
		return s.miss()
	}
	s.c.mu.Lock()
	if !s.c.closed {
		if s.touches == nil {
			s.touches = make(map[sharedTouch]time.Time)
		}
		key := sharedTouch{id, seg, file}
		if now := s.c.now(); now.After(s.touches[key]) {
			s.touches[key] = now
		}
	}
	if _, live := s.liveSegments[id]; live {
		s.liveSegments[id] = true
	}
	s.c.metrics.Hits++
	s.c.metrics.ServedBytes += int64(len(b))
	s.c.mu.Unlock()
	return b, true
}

// flushTouches batches recent hits off the request path. Match the immutable
// file name so a queued hit cannot refresh a replacement.
func (s *sharedCache) flushTouches(ctx context.Context) error {
	s.c.mu.Lock()
	touches := s.touches
	s.touches = nil
	s.c.mu.Unlock()
	if len(touches) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	releases := make(map[string]int64)
	for key, at := range touches {
		sec, ns := at.Unix(), at.Nanosecond()
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_segments SET touched=?,touched_nanos=? WHERE release_id=? AND segment=? AND file=? AND (touched<? OR (touched=? AND touched_nanos<?))`, sec, ns, key.id, key.segment, key.file, sec, sec, ns); err != nil {
			return err
		}
		releases[key.id] = max(releases[key.id], sec)
	}
	for id, at := range releases {
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_releases SET touched=? WHERE release_id=? AND touched<?`, at, id, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sharedCache) peek(id string, seg, n int) ([]byte, int64, bool) {
	if s.closed() {
		return nil, 0, false
	}
	ctx, cancel := s.context()
	defer cancel()
	var file string
	var size int64
	err := s.db.QueryRowContext(ctx, `SELECT file,size FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&file, &size)
	if err != nil || !validFile(file) || size < 0 || s.checkMountContext(ctx) != nil {
		return nil, 0, false
	}
	f, err := s.files.OpenFile(ctx, s.path(file), os.O_RDONLY, 0)
	if err != nil {
		s.reconcileDamage(ctx, id, seg, file, size, err)
		return nil, 0, false
	}
	defer f.Close()
	prefix, err := peekOpenSegment(f, size, n)
	if err != nil {
		s.reconcileDamage(ctx, id, seg, file, size, err)
		return nil, 0, false
	}
	return prefix, size, true
}

func (s *sharedCache) miss() ([]byte, bool) {
	s.c.mu.Lock()
	s.c.metrics.Misses++
	s.c.mu.Unlock()
	return nil, false
}
func (s *sharedCache) has(id string, seg int) bool {
	if s.closed() {
		return false
	}
	ctx, cancel := s.context()
	defer cancel()
	var file string
	var size int64
	if s.db.QueryRowContext(ctx, `SELECT file,size FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&file, &size) != nil || !validFile(file) || s.checkMountContext(ctx) != nil {
		return false
	}
	info, err := s.files.Lstat(ctx, s.path(file))
	if err == nil && (!info.Mode().IsRegular() || info.Size()-headerSize != size || size < 0) {
		err = errCorrupt
	}
	if err != nil {
		s.reconcileDamage(ctx, id, seg, file, size, err)
		return false
	}
	return true
}

// Repair only the indexed version that failed verification. A peer may have
// published a replacement while this reader was inspecting the old file.
func (s *sharedCache) reconcileDamage(ctx context.Context, id string, seg int, file string, size int64, readErr error) {
	if ctx.Err() != nil || (!errors.Is(readErr, os.ErrNotExist) && !errors.Is(readErr, errCorrupt)) {
		return
	}
	s.log(s.removeDamaged(ctx, id, seg, file, size))
}

func (s *sharedCache) removeDamaged(ctx context.Context, id string, seg int, file string, size int64) error {
	var removed bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		// A missing file is only evidence of damage on the expected mount.
		if s.checkMountContext(ctx) != nil {
			return nil
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM segcache_segments WHERE release_id=? AND segment=? AND file=? AND size=?`, id, seg, file, size)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_releases SET bytes=bytes-?,segments=segments-1 WHERE release_id=?`, size, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE segcache_pool SET used=used-?,disk_removed=disk_removed+? WHERE id=1`, size, size)
		removed = err == nil
		return err
	})
	if err == nil && removed {
		s.log(s.unlink(file))
	}
	return err
}

func (s *sharedCache) put(id string, seg int, head, b []byte, lease string) error {
	n := int64(len(head)) + int64(len(b))
	if lease != "" {
		defer func() {
			if lease != "" {
				s.c.endReservation(lease, n)
			}
		}()
	}
	if err := validKey(id, seg); err != nil {
		return err
	}
	s.c.mu.Lock()
	closed, off, budget := s.c.closed, s.c.policy.Mode == "off", s.c.budget
	s.c.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if off {
		return nil
	}
	if budget > 0 && n > budget {
		return ErrTooLarge
	}
	ctx, cancel := s.context()
	defer cancel()
	if err := s.checkMountContext(ctx); err != nil {
		return err
	}
	file := randomName()
	path := s.path(file)
	// Journal allocations before disk IO so a crash leaves discoverable garbage.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO segcache_files(file,created) VALUES(?,?)`, file, time.Now().Unix()); err != nil {
		return err
	}
	if err := s.files.MkdirAll(ctx, filepath.Dir(path), 0755); err != nil {
		return err
	}
	if err := writePoolFile(ctx, s.files, path, 0644, func(w io.Writer) error {
		return writeSegmentParts(w, head, b)
	}); err != nil {
		if unlinkErr := s.unlink(file); unlinkErr != nil {
			lease = "" // Keep charging the reservation until it expires.
			return errors.Join(err, unlinkErr)
		}
		return err
	}
	var err error
	var old string
	var oldReclaim string
	var used int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if lease != "" {
			result, err := tx.ExecContext(ctx, `DELETE FROM segcache_writes WHERE id=? AND expires>`+s.nowSQL(), lease)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return errors.New("segment write reservation expired")
			}
		}
		var size int64
		err := tx.QueryRowContext(ctx, `SELECT file,size FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&old, &size)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := s.c.now()
		if _, err = tx.ExecContext(ctx, `INSERT INTO segcache_segments(release_id,segment,file,size,touched,touched_nanos) VALUES(?,?,?,?,?,?) ON CONFLICT(release_id,segment) DO UPDATE SET file=excluded.file,size=excluded.size,touched=excluded.touched,touched_nanos=excluded.touched_nanos`, id, seg, file, n, now.Unix(), now.Nanosecond()); err != nil {
			return err
		}
		count := 0
		if old == "" {
			count = 1
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO segcache_releases(release_id,bytes,segments,touched) VALUES(?,?,?,?) ON CONFLICT(release_id) DO UPDATE SET bytes=segcache_releases.bytes+excluded.bytes,segments=segcache_releases.segments+excluded.segments,touched=excluded.touched`, id, n-size, count, now.Unix()); err != nil {
			return err
		}
		if old != "" && s.smb != nil {
			oldReclaim = randomName()
			if _, err := tx.ExecContext(ctx, `INSERT INTO segcache_reclaim(id,node,bytes,at) VALUES(?,?,?,`+s.nowSQL()+`)`, oldReclaim, s.node, size); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_pool SET used=used+?,disk_removed=disk_removed+? WHERE id=1`, n-size, size); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT used FROM segcache_pool WHERE id=1`).Scan(&used)
	})
	if err != nil {
		// The file already exists. Keep its physical charge until expiry
		// unless the transaction already transferred it to the index.
		lease = ""
		return err
	}
	lease = "" // transferred to segcache_pool in the transaction above
	s.c.mu.Lock()
	if _, live := s.liveSegments[id]; live {
		s.liveSegments[id] = true
	}
	s.c.mu.Unlock()
	if old != "" {
		if err := s.unlink(old); err != nil {
			s.log(err)
		} else if oldReclaim != "" {
			_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_reclaim WHERE id=?`, oldReclaim)
			s.log(err)
		}
	}
	if s.c.shouldWakeSharedEvict(used) {
		s.c.signalEvict()
	}
	return nil
}
func (s *sharedCache) unlink(file string) error {
	if !validFile(file) {
		return errors.New("invalid cache file")
	}
	ctx, cancel := s.context()
	defer cancel()
	if err := s.checkMountContext(ctx); err != nil {
		return err
	}

	// Caller only supplies immutable versions that are no longer referenced.
	if err := s.files.Remove(ctx, s.path(file)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_files WHERE file=?`, file)
	return err
}
func transient(reason string) bool {
	return reason == "playback:live" || reason == "playback:inprogress"
}
func (s *sharedCache) pin(id, reason string, add bool) error {
	if s.closed() {
		return ErrClosed
	}
	if id == "" || reason == "" {
		return errors.New("empty release or pin reason")
	}
	if transient(reason) {
		s.pinMu.Lock()
		defer s.pinMu.Unlock()
		if s.writes != nil {
			s.queuePin(id, reason, add)
			s.setActivePin(id, reason, add)
			return nil
		}
	}
	ctx, cancel := s.context()
	defer cancel()
	err := s.writePin(ctx, id, reason, add)
	if err == nil && transient(reason) {
		s.setActivePin(id, reason, add)
	}
	return err
}

func (s *sharedCache) queuePin(id, reason string, add bool) {
	s.writes.Enqueue(sharedWriteKey{id: id, purpose: reason}, func(ctx context.Context) error {
		return s.writePin(ctx, id, reason, add)
	})
}

func (s *sharedCache) setActivePin(id, reason string, add bool) {
	if reason == livePlaybackPin {
		s.c.mu.Lock()
		if add {
			if s.liveSegments == nil {
				s.liveSegments = make(map[string]bool)
			}
			if _, exists := s.liveSegments[id]; !exists {
				s.liveSegments[id] = false
			}
		} else {
			delete(s.liveSegments, id)
		}
		s.c.mu.Unlock()
	}
	if add {
		if s.active[id] == nil {
			s.active[id] = map[string]bool{}
		}
		s.active[id][reason] = true
	} else {
		delete(s.active[id], reason)
		if len(s.active[id]) == 0 {
			delete(s.active, id)
		}
	}
}

func (s *sharedCache) writePin(ctx context.Context, id, reason string, add bool) error {
	owner, expiry := "", "0"
	if transient(reason) {
		owner, expiry = s.node, s.nowSQL()+"+180"
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if add {
			_, err := tx.ExecContext(ctx, sharedPinUpsert(expiry), id, reason, owner)
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM segcache_pins WHERE release_id=? AND reason=? AND owner=?`, id, reason, owner)
		return err
	})
}

func sharedPinUpsert(expiry string) string {
	return `INSERT INTO segcache_pins(release_id,reason,owner,expires) VALUES(?,?,?,` + expiry + `) ON CONFLICT(release_id,reason,owner) DO UPDATE SET expires=excluded.expires`
}

func (s *sharedCache) pins() map[string][]string {
	ctx, cancel := s.context()
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT release_id,reason FROM segcache_pins WHERE expires=0 OR expires>`+s.nowSQL()+` ORDER BY reason`)
	if err != nil {
		s.log(err)
		return nil
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var id, reason string
		if rows.Scan(&id, &reason) == nil {
			out[id] = append(out[id], reason)
		}
	}
	s.logRows("pins", rows.Err())
	return out
}
func (s *sharedCache) usage() (int64, int64) {
	ctx, cancel := s.context()
	defer cancel()
	var n int64
	s.log(s.db.QueryRowContext(ctx, `SELECT used FROM segcache_pool WHERE id=1`).Scan(&n))
	s.c.mu.Lock()
	b := s.c.budget
	s.c.mu.Unlock()
	return n, b
}
func (s *sharedCache) releaseBytes(id string) int64 {
	ctx, cancel := s.context()
	defer cancel()
	var n int64
	s.log(s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT bytes FROM segcache_releases WHERE release_id=?),0)`, id).Scan(&n))
	return n
}

func (s *sharedCache) releaseCacheStates(ctx context.Context, ids []string) map[string]core.ReleaseCacheState {
	out := make(map[string]core.ReleaseCacheState, len(ids))
	for batch := range slices.Chunk(ids, 500) {
		if err := s.readReleaseCacheStates(ctx, batch, out); err != nil {
			return nil
		}
	}
	return out
}

func (s *sharedCache) readReleaseCacheStates(ctx context.Context, ids []string, out map[string]core.ReleaseCacheState) error {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	idsSQL := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		idsSQL = `SELECT jsonb_array_elements_text(CAST(? AS jsonb))`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT release_id,bytes,size,played FROM segcache_releases
		WHERE release_id IN (`+idsSQL+`)`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var played int64
		var state core.ReleaseCacheState
		if err := rows.Scan(&id, &state.Bytes, &state.Size, &played); err != nil {
			return err
		}
		if played > 0 {
			state.LastPlayed = time.Unix(played, 0)
		}
		out[id] = state
	}
	return rows.Err()
}

type sharedProvenance struct {
	Source    string            `json:"source,omitempty"`
	Indexer   string            `json:"indexer,omitempty"`
	Origin    string            `json:"origin,omitempty"`
	RatingKey core.RatingKey    `json:"ratingKey,omitempty"`
	CachedAt  time.Time         `json:"cachedAt,omitzero"`
	Causes    []core.CacheCause `json:"causes,omitempty"`
}

func (s *sharedCache) recordProvenance(p core.CacheProvenance) {
	if p.ReleaseID == "" {
		return
	}
	s.c.mu.Lock()
	off := s.c.closed || (p.Play && s.c.policy.Mode == "off")
	now := s.c.now()
	s.c.mu.Unlock()
	if off {
		return
	}
	if s.writes != nil {
		s.writes.Enqueue(sharedWriteKey{id: p.ReleaseID, purpose: "provenance", sequence: s.writeID.Add(1)}, func(ctx context.Context) error {
			return s.writeProvenance(ctx, p, now)
		})
		return
	}
	ctx, cancel := s.context()
	defer cancel()
	s.log(s.writeProvenance(ctx, p, now))
}

func (s *sharedCache) writeProvenance(ctx context.Context, p core.CacheProvenance, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var raw string
		var plays, played int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(provenance,''),plays,played FROM segcache_releases WHERE release_id=?`, p.ReleaseID).Scan(&raw, &plays, &played)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var prov sharedProvenance
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &prov); err != nil {
				s.log(err)
				prov = sharedProvenance{}
			}
		}
		if prov.CachedAt.IsZero() {
			prov.CachedAt = now
		}
		if p.Source != "" {
			prov.Source = p.Source
		}
		if p.Indexer != "" {
			prov.Indexer = p.Indexer
		}
		if p.Origin != "" {
			prov.Origin = p.Origin
		}
		if p.RatingKey != 0 {
			prov.RatingKey = p.RatingKey
		}
		if p.Cause != "" {
			prov.Causes = mergeCause(prov.Causes, core.CacheCause{Code: p.Cause, FirstSeen: now, Shelf: p.Shelf})
		}
		body, err := json.Marshal(prov)
		if err != nil {
			return err
		}
		n, at := 0, int64(0)
		if p.Play {
			n = 1
			at = now.Unix()
		}
		// touched also marks a release without segments as recently described,
		// so Prune keeps it until its first segment lands.
		_, err = tx.ExecContext(ctx, `INSERT INTO segcache_releases(release_id,title,size,plays,played,file,provenance,touched) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(release_id) DO UPDATE SET touched=CASE WHEN segcache_releases.segments=0 THEN excluded.touched ELSE segcache_releases.touched END,title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE segcache_releases.title END,size=CASE WHEN excluded.size>0 THEN excluded.size ELSE segcache_releases.size END,plays=segcache_releases.plays+excluded.plays,played=CASE WHEN excluded.played>0 THEN excluded.played ELSE segcache_releases.played END,file=CASE WHEN excluded.file<>'' THEN excluded.file ELSE segcache_releases.file END,provenance=excluded.provenance`, p.ReleaseID, p.Title, p.Size, n, at, p.File, string(body), now.Unix())
		return err
	})
}
func (s *sharedCache) releases() []ReleaseUsage {
	ctx, cancel := s.context()
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT release_id,bytes,segments,touched,title,size,plays,played,file,provenance FROM segcache_releases WHERE segments>0 ORDER BY touched DESC`)
	if err != nil {
		s.log(err)
		return nil
	}
	var out []ReleaseUsage
	for rows.Next() {
		var r ReleaseUsage
		var touched, played int64
		var raw string
		if err = rows.Scan(&r.ReleaseID, &r.Bytes, &r.Segments, &touched, &r.Title, &r.Size, &r.Plays, &played, &r.file, &raw); err != nil {
			break
		}
		r.LastUsed = time.Unix(touched, 0)
		if played > 0 {
			r.LastPlayed = time.Unix(played, 0)
		}
		if raw != "" {
			var prov sharedProvenance
			if err := json.Unmarshal([]byte(raw), &prov); err != nil {
				s.log(err)
			} else {
				r.source = prov.Source
				r.indexer = prov.Indexer
				r.origin = prov.Origin
				r.ratingKey = prov.RatingKey
				r.cachedAt = prov.CachedAt
				r.causes = prov.Causes
			}
		}
		out = append(out, r)
	}
	s.logRows("releases", rows.Err())
	rows.Close()
	s.log(err)
	pins := s.pins()
	for i := range out {
		out[i].Pins = pins[out[i].ReleaseID]
		delete(pins, out[i].ReleaseID)
	}
	for id, p := range pins {
		out = append(out, ReleaseUsage{ReleaseID: id, Pins: p})
	}
	s.c.mu.Lock()
	policy, now := s.c.policy, s.c.now()
	s.c.mu.Unlock()
	for i := range out {
		out[i].Reason = reasonFor(&out[i], policy, now)
	}
	return out
}
func (s *sharedCache) releaseDetail(id string) (ReleaseDetail, bool) {
	ctx, cancel := s.context()
	defer cancel()
	var bytes, size int64
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT bytes,size,COALESCE(provenance,'') FROM segcache_releases WHERE release_id=?`, id).Scan(&bytes, &size, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		if len(s.pins()[id]) == 0 {
			return ReleaseDetail{}, false
		}
		return buildReleaseDetail(id, nil, 0, 0, time.Time{}), true
	}
	if err != nil {
		s.log(err)
		return ReleaseDetail{}, false
	}
	var first time.Time
	if raw != "" {
		var prov sharedProvenance
		if json.Unmarshal([]byte(raw), &prov) == nil {
			first = earliestTime(prov.CachedAt, prov.Causes)
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT segment,touched FROM segcache_segments WHERE release_id=? ORDER BY segment`, id)
	if err != nil {
		s.log(err)
		return ReleaseDetail{}, false
	}
	defer rows.Close()
	var keys []int
	var earliest int64
	for rows.Next() {
		var seg int
		var touched int64
		if rows.Scan(&seg, &touched) == nil {
			keys = append(keys, seg)
			if touched > 0 && (earliest == 0 || touched < earliest) {
				earliest = touched
			}
		}
	}
	s.logRows("release_detail", rows.Err())
	if len(keys) == 0 && len(s.pins()[id]) == 0 {
		return ReleaseDetail{}, false
	}
	if earliest > 0 {
		t := time.Unix(earliest, 0)
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	return buildReleaseDetail(id, keys, bytes, size, first), true
}
func (s *sharedCache) remove(id string) error {
	_, err := s.evictWhere(id, false, false)
	return err
}
func (s *sharedCache) removeBlocked(id string) error {
	// First finish any files detached by an interrupted attempt on this release.
	if err := s.drainBlockedFiles(id); err != nil {
		return err
	}
	if _, _, err := s.evictTarget(id, false, false, false, -1, time.Time{}, true); err != nil {
		return err
	}
	ctx, cancel := s.context()
	defer cancel()
	var remaining bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM segcache_segments WHERE release_id=?)
		OR EXISTS(SELECT 1 FROM segcache_files WHERE blocked_release=? AND blocked_release<>'')`,
		id, id).Scan(&remaining)
	if err != nil {
		return err
	}
	if remaining {
		return errors.New("cached bytes remain")
	}
	return nil
}

// drainBlockedFiles visits only a bounded set of already detached files.
// With no release specified it also covers cleanup canceled by an unblock.
func (s *sharedCache) drainBlockedFiles(id string) error {
	ctx, cancel := s.context()
	defer cancel()
	query := `SELECT file FROM segcache_files WHERE blocked_release<>''`
	var args []any
	if id != "" {
		query += ` AND blocked_release=?`
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY blocked_release,file LIMIT 256`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var files []string
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return err
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var unlinkErr error
	for _, file := range files {
		unlinkErr = errors.Join(unlinkErr, s.unlink(file))
	}
	return unlinkErr
}

func (s *sharedCache) sweep(expire bool) {
	_, err := s.evictWhere("", expire, false)
	s.log(err)
}
func (s *sharedCache) sweepWatermarked() {
	for !s.closed() {
		more, err := s.evictWhere("", false, true)
		if err != nil {
			s.log(err)
			return
		}
		if !more {
			return
		}
	}
}
func (s *sharedCache) trimFloor() error {
	force := true
	for !s.closed() {
		more, _, err := s.evictTarget("", false, false, force, -1, time.Time{}, false)
		if err != nil || !more {
			return err
		}
		force = false
	}
	return nil
}
func (s *sharedCache) evictWhere(id string, expire bool, watermarked bool) (bool, error) {
	more, _, err := s.evictTarget(id, expire, watermarked, false, -1, time.Time{}, false)
	return more, err
}
func (s *sharedCache) evictTarget(id string, expire, watermarked, forceFloor bool, need int64, cutoff time.Time, blocked bool) (bool, int64, error) {
	if err := s.checkMount(); err != nil {
		return false, 0, err
	}
	s.c.mu.Lock()
	budget, p, closed, pooled := s.c.budget, s.c.policy, s.c.closed, s.c.files != nil
	s.c.mu.Unlock()
	if closed {
		return false, 0, ErrClosed
	}
	prot, _ := s.c.protected()
	s.c.evictMu.Lock()
	defer s.c.evictMu.Unlock()
	var floorCap int64
	var floorOK bool
	if need < 0 && s.smb == nil && !(expire && pooled) {
		floorCap, floorOK = s.c.floorCap(s.sharedUsed, forceFloor)
	}
	if !blocked {
		s.flushPendingTouches()
	}
	ctx, cancel := s.context()
	defer cancel()
	if id == "" && expire && need < 0 && !watermarked && !blocked {
		// The minute's expiry pass: read first, so an idle pool within its
		// budget does not take the writer.
		idle, err := s.nothingToExpire(ctx, usageLimit(budget, floorCap, floorOK), pooled, p)
		if err != nil || idle {
			return false, 0, err
		}
	}
	var files []string
	var reclaimed int64
	var reclaimID string
	var more bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var used int64
		if err := tx.QueryRowContext(ctx, `SELECT used FROM segcache_pool WHERE id=1`).Scan(&used); err != nil {
			return err
		}
		// The budget, or the free-space floor's cap on pool usage when lower.
		// The cap is absolute, so a pass that runs after another node's
		// eviction compares against the pool usage that eviction left.
		limit := usageLimit(budget, floorCap, floorOK)
		target := limit
		if need >= 0 {
			target = max(used-need, 0)
		} else if expire && pooled {
			target = -1 // expiry only; the pool ranks all eligible media under pressure
		}
		if watermarked {
			if limit < 0 {
				return nil
			}
			trigger := false
			if budget > 0 {
				high := highWatermark(budget)
				low := lowWatermark(budget)
				if low < target {
					target = low
				}
				if used >= high && used > target {
					trigger = true
				}
			}
			if floorOK && used > floorCap {
				trigger = true
			}
			if !trigger || used <= target {
				return nil
			}
		}
		within := func() bool { return target < 0 || used <= target }
		if id == "" && !expire && within() {
			return nil
		}
		now := s.c.now()
		if s.writes != nil {
			// A local playback pin protects immediately, even while its row
			// waits behind this eviction transaction.
			local := make(map[string]bool, len(prot))
			for id, active := range prot {
				local[id] = active
			}
			s.pinMu.Lock()
			for id := range s.active {
				local[id] = true
			}
			s.pinMu.Unlock()
			prot = local
		}
		query, args := s.evictionCandidates(id, prot, p, now, cutoff, expire, within(), blocked)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		type candidate struct {
			id, file string
			seg      int
			size     int64
			touched  int64
		}
		var cs []candidate
		for rows.Next() {
			var v candidate
			if err = rows.Scan(&v.id, &v.seg, &v.file, &v.size, &v.touched); err != nil {
				break
			}
			cs = append(cs, v)
		}
		rowErr := rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if rowErr != nil {
			return rowErr
		}
		deltas := map[string][2]int64{}
		for _, v := range cs {
			expired := expire && (p.Mode == "off" || (p.Retention > 0 && now.Sub(time.Unix(v.touched, 0)) >= p.Retention))
			if id == "" && !expired && within() {
				continue
			}
			if watermarked && limit >= 0 && used <= limit && used == v.size {
				break
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM segcache_segments WHERE release_id=? AND segment=? AND file=?`, v.id, v.seg, v.file); err != nil {
				return err
			}
			if blocked {
				if _, err = tx.ExecContext(ctx, `UPDATE segcache_files SET blocked_release=? WHERE file=?`, id, v.file); err != nil {
					return err
				}
			}
			d := deltas[v.id]
			d[0] += v.size
			d[1]++
			deltas[v.id] = d
			used -= v.size
			reclaimed += v.size
			files = append(files, v.file)
		}
		for id, d := range deltas {
			if _, err = tx.ExecContext(ctx, `UPDATE segcache_releases SET bytes=bytes-?,segments=segments-? WHERE release_id=?`, d[0], d[1], id); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_pool SET used=?,disk_removed=disk_removed+? WHERE id=1`, used, reclaimed); err != nil {
			return err
		}
		if reclaimed > 0 {
			// Until these files are unlinked the volume does not show the
			// space yet; floor measurements on any node count it as free.
			reclaimID = rand.Text()
			_, err = tx.ExecContext(ctx, `INSERT INTO segcache_reclaim(id,node,bytes,at) VALUES(?,?,?,`+s.nowSQL()+`)`, reclaimID, s.node, reclaimed)
			if (!expire || watermarked || need >= 0) && !within() {
				more = true
			}
		}
		return err
	})
	if err != nil {
		return false, 0, err
	}
	if s.beforeUnlink != nil {
		s.beforeUnlink()
	}
	var unlinkErr error
	for _, f := range files {
		if err := s.unlink(f); err != nil {
			unlinkErr = errors.Join(unlinkErr, err)
		}
	}
	if reclaimID != "" && unlinkErr == nil {
		ctx, cancel := s.context()
		_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_reclaim WHERE id=?`, reclaimID)
		cancel()
		s.log(err)
	}
	s.c.mu.Lock()
	s.c.metrics.EvictedBytes += reclaimed
	s.c.mu.Unlock()
	return more, reclaimed, unlinkErr
}

// nothingToExpire reports, without a transaction, that an expiry pass would
// remove nothing: the pool is within its limit and no segment is past the
// policy's retention.
func (s *sharedCache) nothingToExpire(ctx context.Context, limit int64, pooled bool, p Policy) (bool, error) {
	var used int64
	if err := s.db.QueryRowContext(ctx, `SELECT used FROM segcache_pool WHERE id=1`).Scan(&used); err != nil {
		return false, err
	}
	if !pooled && limit >= 0 && used > limit {
		return false, nil
	}
	var expired bool
	switch {
	case p.Mode == "off":
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM segcache_segments)`).Scan(&expired); err != nil {
			return false, err
		}
	case p.Retention > 0:
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM segcache_segments WHERE touched<=?)`, s.c.now().Add(-p.Retention).Unix()).Scan(&expired); err != nil {
			return false, err
		}
	}
	return !expired, nil
}

// evictionCandidates ranks the whole eligible cache before capping the
// segment batch. Pins are read in the transaction that removes the rows.
func (s *sharedCache) evictionCandidates(id string, prot map[string]bool, p Policy, now, cutoff time.Time, expire, within, blocked bool) (string, []any) {
	eligible := `NOT EXISTS(SELECT 1 FROM segcache_pins p WHERE p.release_id=s.release_id AND (p.expires=0 OR p.expires>` + s.nowSQL() + `))`
	var args []any
	collation, protectedIDs := ` COLLATE BINARY`, `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		collation, protectedIDs = ` COLLATE "C"`, `SELECT jsonb_array_elements_text(CAST(? AS jsonb))`
	}
	if id != "" {
		eligible += ` AND s.release_id=?`
		args = append(args, id)
		if prot[id] {
			eligible += ` AND FALSE`
		}
	} else if len(prot) != 0 {
		ids := make([]string, 0, len(prot))
		for id := range prot {
			ids = append(ids, id)
		}
		body, _ := json.Marshal(ids)
		eligible += ` AND s.release_id NOT IN (` + protectedIDs + `)`
		args = append(args, string(body))
	}

	const segmentTime = `(CAST(s.touched AS BIGINT)*1000000000+s.touched_nanos)`
	prefix := ""
	from := `segcache_segments s`
	score := segmentTime
	if rank := p.ranking(now); id == "" && rank.boost > 0 {
		// SQL form of releaseRanking.score. The latest segment touch ages the
		// whole release, even when that segment is too recent to be a victim.
		prefix = `WITH eligible_segments AS (SELECT s.* FROM segcache_segments s WHERE ` + eligible + `),
			release_times AS (SELECT s.release_id,MAX(` + segmentTime + `) AS last_used FROM eligible_segments s GROUP BY s.release_id),
			ranked_releases AS (
				SELECT t.release_id,t.last_used + CASE
					WHEN r.played<=? OR r.plays<=1 OR r.played IS NULL THEN 0
					WHEN r.plays>? THEN CAST(? AS BIGINT)
					ELSE (r.plays-1)*CAST(? AS BIGINT) END AS score
				FROM release_times t LEFT JOIN segcache_releases r ON r.release_id=t.release_id
			) `
		args = append(args, rank.playAfter, maxReplayCredits, int64(maxReplayCredits)*rank.boost, rank.boost)
		from = `eligible_segments s JOIN ranked_releases r ON r.release_id=s.release_id`
		eligible, score = `TRUE`, `r.score`
	}

	query := prefix + `SELECT s.release_id,s.segment,s.file,s.size,s.touched FROM ` + from + ` WHERE ` + eligible
	if !cutoff.IsZero() {
		query += ` AND ` + score + `<=?`
		args = append(args, cutoff.UnixNano())
	}
	if blocked {
		return query + ` ORDER BY s.segment LIMIT 256`, args
	}
	order := score + `,s.release_id` + collation + `,s.touched,s.touched_nanos,s.segment`
	if id == "" && expire && p.Mode != "off" {
		if p.Retention <= 0 && within {
			query += ` AND FALSE`
		} else if p.Retention > 0 {
			expired := `s.touched<=?`
			if within {
				query += ` AND ` + expired
			} else {
				order = `CASE WHEN ` + expired + ` THEN 0 ELSE 1 END,` + order
			}
			args = append(args, now.Add(-p.Retention).Unix())
		}
	}
	query += ` ORDER BY ` + order
	if id == "" {
		query += ` LIMIT 256`
	}
	return query, args
}

func (s *sharedCache) flushPendingTouches() {
	ctx, cancel := s.context()
	defer cancel()
	s.log(s.flushTouches(ctx))
}

func (s *sharedCache) heartbeat() {
	s.flushPendingTouches()
	ctx, cancel := s.context()
	defer cancel()
	var stale bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM segcache_writes WHERE expires<=`+s.nowSQL()+`) OR EXISTS(SELECT 1 FROM segcache_reclaim WHERE at<=`+s.nowSQL()+`-?)`, reclaimStale).Scan(&stale)
	s.log(err)
	switch {
	case !stale:
		// Read first: nothing expired, so no write.
	case s.smb != nil:
		s.log(s.retireSMBAllocations(ctx))
	default:
		_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_writes WHERE expires<=`+s.nowSQL())
		s.log(err)
		// Reclaim records of a node that died mid-unlink no longer count.
		_, err = s.db.ExecContext(ctx, `DELETE FROM segcache_reclaim WHERE at<=`+s.nowSQL()+`-?`, reclaimStale)
		s.log(err)
	}
	s.log(s.renewPins(ctx))
	// Immutable abandoned allocations are safe to reclaim. Never scan or delete
	// another node's live temp files, and never recreate an unmounted NAS path.
	if s.checkMount() != nil {
		return
	}
	s.log(s.drainBlockedFiles(""))
	rows, err := s.db.QueryContext(ctx, `SELECT file FROM segcache_files f WHERE created<? AND NOT EXISTS(SELECT 1 FROM segcache_segments s WHERE s.file=f.file) LIMIT 256`, time.Now().Add(-24*time.Hour).Unix())
	if err != nil {
		return
	}
	var files []string
	for rows.Next() {
		var f string
		if rows.Scan(&f) == nil {
			files = append(files, f)
		}
	}
	s.logRows("heartbeat", rows.Err())
	rows.Close()
	for _, f := range files {
		s.log(s.unlink(f))
	}
}

func (s *sharedCache) renewPins(ctx context.Context) error {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	if s.writes != nil {
		for id, reasons := range s.active {
			for reason := range reasons {
				s.queuePin(id, reason, true)
			}
		}
		return nil
	}
	if len(s.active) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		query := sharedPinUpsert(s.nowSQL() + "+180")
		for id, reasons := range s.active {
			for reason := range reasons {
				if _, err := tx.ExecContext(ctx, query, id, reason, s.node); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// releaseRetention is how long a shared release row outlives its last
// segment. It matches the replay-boost window, so pruning never changes an
// eviction score.
const releaseRetention = 30 * 24 * time.Hour

// Prune deletes shared release rows that have no cached segments, no pins,
// and neither a touch nor a play within releaseRetention. A local cache keeps
// no rows and returns 0. The outer predicates are rechecked against a row a
// concurrent Put just refilled.
func (c *Cache) Prune(ctx context.Context) (int64, error) {
	if c == nil || c.shared == nil {
		return 0, nil
	}
	c.mu.Lock()
	now := c.now()
	c.mu.Unlock()
	dbNow := c.shared.nowSQL()
	cutoff := now.Add(-releaseRetention).Unix()
	pins, err := store.PruneBatched(ctx, c.shared.db,
		`DELETE FROM segcache_pins WHERE expires>0 AND expires<=`+dbNow+` AND (release_id,reason,owner) IN (SELECT release_id,reason,owner FROM segcache_pins WHERE expires>0 AND expires<=`+dbNow+` LIMIT ?)`)
	if err != nil {
		return pins, err
	}
	releases, err := store.PruneBatched(ctx, c.shared.db,
		`DELETE FROM segcache_releases WHERE segments=0 AND bytes=0 AND touched<? AND release_id IN (SELECT r.release_id FROM segcache_releases r WHERE r.segments=0 AND r.touched<? AND r.bytes=0 AND r.played<? AND NOT EXISTS(SELECT 1 FROM segcache_pins p WHERE p.release_id=r.release_id AND (p.expires=0 OR p.expires>`+dbNow+`)) ORDER BY r.touched LIMIT ?)`,
		cutoff, cutoff, cutoff)
	return pins + releases, err
}

// CheckVolume verifies the shared cache volume's identity before another
// subsystem reads or writes its files. A local cache has no mount marker.
func (c *Cache) CheckVolume() error {
	if c.shared != nil {
		return c.shared.checkMount()
	}
	return nil
}

// Shared reports whether this cache uses the cluster's NAS pool.
func (c *Cache) Shared() bool { return c.shared != nil }

// StorageError is intentionally suitable for the owner UI and contains no credentials.
func (c *Cache) StorageError() string {
	if c.shared != nil {
		if err := c.shared.checkMount(); err != nil {
			return err.Error()
		}
		ctx, cancel := c.shared.context()
		defer cancel()
		if err := c.shared.db.PingContext(ctx); err != nil {
			return "Shared cache database is unavailable"
		}
	}
	return ""
}

// SharedPinTx joins a fenced preloader transaction. This package owns the pin
// SQL; the caller owns its lease check. Both locks live until the same commit.
func (c *Cache) SharedPinTx(ctx context.Context, tx *sql.Tx, id, reason string, add bool) error {
	if c.shared == nil {
		return errors.New("not a shared cache")
	}
	if err := store.LockKey(ctx, store.DialectOf(c.shared.db), tx, "segcache:pool"); err != nil {
		return err
	}
	var err error
	if add {
		_, err = tx.ExecContext(ctx, `INSERT INTO segcache_pins(release_id,reason,owner,expires) VALUES(?,?,'',0) ON CONFLICT(release_id,reason,owner) DO NOTHING`, id, reason)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM segcache_pins WHERE release_id=? AND reason=? AND owner=''`, id, reason)
	}
	return err
}

// ValidateSharedMount checks a proposed mount without creating a pool or moving
// bytes. A missing marker on an existing pool is a different/unmounted share.
func ValidateSharedMount(dir string, db *sql.DB) error {
	return validateSharedFiles(dir, localFiles{}, db)
}

func ValidateNAS(nas NAS, db *sql.DB) error {
	files, err := newSMBFiles(nas)
	if err != nil {
		return err
	}
	defer files.Close()
	return validateSharedFiles(".", files, db)
}

func validateSharedFiles(dir string, files fileStore, db *sql.DB) error {
	if db == nil {
		return errors.New("shared cache database is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := checkPoolFolder(ctx, files, dir); err != nil {
		return err
	}
	var token string
	err := db.QueryRowContext(ctx, `SELECT token FROM segcache_pool WHERE id=1`).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		// A setup interrupted after publishing its marker can be resumed.
		b, readErr := files.ReadFile(ctx, filepath.Join(dir, sharedMarker))
		if readErr == nil {
			err := db.QueryRowContext(ctx, `SELECT token FROM segcache_pool_intents WHERE token=? UNION ALL SELECT token FROM segcache_pool WHERE id=1 AND token=?`, string(b), string(b)).Scan(&token)
			if err == nil {
				return writePoolProbe(ctx, files, dir)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return errors.New("cannot verify the shared cache database")
			}
		} else if !errors.Is(readErr, fs.ErrNotExist) {
			return poolPathError(files, dir, readErr)
		}
		entries, e := files.ReadDir(ctx, dir)
		if e != nil {
			return poolPathError(files, dir, e)
		}
		if len(entries) > 0 {
			return errors.New("Choose an empty folder for the shared cache.")
		}
		return writePoolProbe(ctx, files, dir)
	}
	if err != nil {
		return errors.New("cannot verify the shared cache database")
	}
	b, err := files.ReadFile(ctx, filepath.Join(dir, sharedMarker))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return poolPathError(files, dir, err)
	}
	if err != nil || string(b) != token {
		return errors.New("this directory does not expose this server's cache pool marker; mount the original NAS share")
	}
	return writePoolProbe(ctx, files, dir)
}

func writePoolFile(ctx context.Context, files fileStore, path string, mode os.FileMode, write func(io.Writer) error) error {
	f, err := files.OpenFile(ctx, path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err == nil {
		err = ce
	}
	return err
}
func (s *sharedCache) closed() bool { s.c.mu.Lock(); defer s.c.mu.Unlock(); return s.c.closed }

func (s *sharedCache) nowSQL() string {
	if store.DialectOf(s.db) == store.Postgres {
		return "CAST(EXTRACT(EPOCH FROM clock_timestamp()) AS BIGINT)"
	}
	return "CAST(strftime('%s','now') AS INTEGER)"
}

// ReleaseSizes is a single metadata query regardless of shelf or segment count.
func (c *Cache) ReleaseSizes() map[string]int64 {
	out := map[string]int64{}
	if c.shared == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		for id, r := range c.rels {
			out[id] = r.bytes
		}
		return out
	}
	ctx, cancel := c.shared.context()
	defer cancel()
	rows, err := c.shared.db.QueryContext(ctx, `SELECT release_id,bytes FROM segcache_releases WHERE bytes>0`)
	if err != nil {
		c.shared.log(err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int64
		if rows.Scan(&id, &n) == nil {
			out[id] = n
		}
	}
	c.shared.logRows("releaseSizes", rows.Err())
	return out
}

// MediaPoolID identifies the volume without exposing its mount verification
// token. Local volumes are scoped to the owning node by the caller.
func (c *Cache) MediaPoolID() string {
	key := "local:" + c.dir
	if c.shared != nil && c.shared.smb == nil {
		key = "shared:" + c.shared.token
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (s *sharedCache) segmentDiskSpace(protected map[string]bool) (space SegmentSpace, err error) {
	if err = s.checkMount(); err != nil {
		return space, err
	}
	// The write outbox can still hold pins that are active in this process.
	local := make(map[string]bool, len(protected))
	for id := range protected {
		local[id] = true
	}
	s.pinMu.Lock()
	for id := range s.active {
		local[id] = true
	}
	s.pinMu.Unlock()
	ctx, cancel := s.context()
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT r.release_id,r.bytes,CASE WHEN EXISTS(
		SELECT 1 FROM segcache_pins p WHERE p.release_id=r.release_id AND (p.expires=0 OR p.expires>`+s.nowSQL()+`)
	) THEN 1 ELSE 0 END FROM segcache_releases r WHERE r.segments>0`)
	if err != nil {
		return space, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var bytes int64
		var pinned int
		if err := rows.Scan(&id, &bytes, &pinned); err != nil {
			return SegmentSpace{}, err
		}
		space.Retained += bytes
		if pinned != 0 || local[id] {
			space.Protected += bytes
		}
	}
	return space, rows.Err()
}
