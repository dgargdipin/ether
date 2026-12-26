package catalogue

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("plugins_catalogue", 1, `
CREATE TABLE IF NOT EXISTS plugins_catalogue_index (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  raw_json   TEXT NOT NULL DEFAULT '',
  signature  TEXT NOT NULL DEFAULT '',
  fetched_at INTEGER NOT NULL DEFAULT 0
);
`)
	store.Register("plugins_catalogue", 2, `ALTER TABLE plugins_catalogue_index ADD COLUMN source_hash TEXT NOT NULL DEFAULT '';`)
	store.Register("plugins_catalogue", 3, `DROP TABLE IF EXISTS plugins_catalogue_entries;`)
	store.Register("plugins_catalogue", 4, `
CREATE TABLE plugins_marketplace_indexes (
 id TEXT PRIMARY KEY,
 raw_json TEXT NOT NULL DEFAULT '',
 signature TEXT NOT NULL DEFAULT '',
 fetched_at INTEGER NOT NULL DEFAULT 0
);`)
}

type cacheStore struct {
	db            *sql.DB
	marketplaceID string
}

// rejectRollback rejects signed older indexes and equivocation at the same
// generation time. Equal indexes may be fetched repeatedly.
func rejectRollback(old, next Index) error {
	if old.GeneratedAt == "" {
		return nil
	}
	prev, err := time.Parse(time.RFC3339Nano, old.GeneratedAt)
	if err != nil {
		return fmt.Errorf("catalogue: cached generation time invalid")
	}
	current, err := time.Parse(time.RFC3339Nano, next.GeneratedAt)
	if err != nil {
		return fmt.Errorf("catalogue: generation time required")
	}
	if current.Before(prev) {
		return fmt.Errorf("catalogue: older signed index rejected")
	}
	if current.Equal(prev) {
		a, _ := json.Marshal(old)
		b, _ := json.Marshal(next)
		if !bytes.Equal(a, b) {
			return fmt.Errorf("catalogue: conflicting signed index generation")
		}
	}
	return nil
}

func (s *cacheStore) save(ctx context.Context, idx Index, rawJSON []byte, sig string, fetchedAt time.Time, source string, key ed25519.PublicKey) error {
	if s.db == nil {
		return nil
	}
	unix := fetchedAt.Unix()
	// Shutdown cancels the catalogue refresh and waits for it to return.
	// Keep the connection checked out until any automatic rollback finishes.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if s.marketplaceID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugins_marketplace_indexes (id) VALUES (?) ON CONFLICT (id) DO UPDATE SET id=excluded.id`, s.marketplaceID); err != nil {
			return err
		}
		if old, _, ok := s.loadVerified(ctx, tx, key, source); ok {
			if err := rejectRollback(old, idx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plugins_marketplace_indexes SET raw_json=?, signature=?, fetched_at=? WHERE id=?`, string(rawJSON), sig, unix, s.marketplaceID); err != nil {
			return err
		}
		return tx.Commit()
	}

	// Serialize comparisons and updates across nodes sharing this database.
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugins_catalogue_index (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET id=excluded.id`); err != nil {
		return err
	}
	var oldRaw, oldSig, oldSource string
	if err := tx.QueryRowContext(ctx, `SELECT raw_json,signature,source_hash FROM plugins_catalogue_index WHERE id=1`).Scan(&oldRaw, &oldSig, &oldSource); err != nil {
		return err
	}
	if oldRaw != "" && oldSource == sourceHash(source) {
		old, err := ParseAndVerify([]byte(oldRaw), []byte(oldSig), key)
		if err == nil {
			if err := rejectRollback(old, idx); err != nil {
				return err
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugins_catalogue_index (id, raw_json, signature, fetched_at, source_hash)
VALUES (1, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
  raw_json = excluded.raw_json,
  signature = excluded.signature,
  fetched_at = excluded.fetched_at,
  source_hash = excluded.source_hash`, string(rawJSON), sig, unix, sourceHash(source)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *cacheStore) load(ctx context.Context, key ed25519.PublicKey, source string) (Index, time.Time, bool) {
	if s.db == nil {
		return Index{}, time.Time{}, false
	}
	return s.loadVerified(ctx, s.db, key, source)
}

func (s *cacheStore) loadVerified(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key ed25519.PublicKey, source string) (Index, time.Time, bool) {

	var raw, signature, cachedSource string
	var fetched int64
	if s.marketplaceID != "" {
		err := q.QueryRowContext(ctx, `SELECT raw_json, signature, fetched_at FROM plugins_marketplace_indexes WHERE id=?`, s.marketplaceID).Scan(&raw, &signature, &fetched)
		if err == nil && raw != "" {
			idx, verifyErr := ParseAndVerify([]byte(raw), []byte(signature), key)
			return idx, time.Unix(fetched, 0).UTC(), verifyErr == nil
		}
	}
	err := q.QueryRowContext(ctx, `SELECT raw_json, signature, fetched_at, source_hash FROM plugins_catalogue_index WHERE id = 1`).Scan(&raw, &signature, &fetched, &cachedSource)
	if err != nil || raw == "" || cachedSource != sourceHash(source) {
		return Index{}, time.Time{}, false
	}
	idx, err := ParseAndVerify([]byte(raw), []byte(signature), key)
	if err != nil {
		return Index{}, time.Time{}, false
	}
	return idx, time.Unix(fetched, 0).UTC(), true
}

func sourceHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}
