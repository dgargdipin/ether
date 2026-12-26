package service

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("artwork_metadata_retry", 1, `CREATE TABLE artwork_image_metadata_retry (
	image_key TEXT PRIMARY KEY,
	retry_at INTEGER NOT NULL,
	failures INTEGER NOT NULL
);`)
}

type artworkMetadataRetry struct {
	until    int64
	failures int
}

type artworkMetadataResult struct {
	key         string
	metadata    artworkMetadata
	retry       artworkMetadataRetry
	attemptedAt int64
	persist     bool
	write       bool
	clearRetry  bool
}

func nextArtworkMetadataRetry(previous artworkMetadataRetry, err error) artworkMetadataRetry {
	failures := min(previous.failures+1, 12)
	base, limit := time.Minute, 24*time.Hour
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, ErrRemoteImageNotFound) || errors.Is(err, artwork.ErrNotFound) {
		base, limit = time.Hour, 7*24*time.Hour
	}
	delay := min(base<<(failures-1), limit)
	return artworkMetadataRetry{until: time.Now().Add(delay).Unix(), failures: failures}
}

func (q *MetadataQueue) loadRetry(ctx context.Context, key string) (artworkMetadataRetry, error) {
	var retry artworkMetadataRetry
	err := q.db.QueryRowContext(ctx, `SELECT retry_at,failures FROM artwork_image_metadata_retry WHERE image_key=?`, key).Scan(&retry.until, &retry.failures)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return retry, err
}

func (q *MetadataQueue) runWrites(writes <-chan artworkMetadataResult) {
	defer q.workers.Done()
	for {
		select {
		case <-q.ctx.Done():
			return
		case first := <-writes:
			batch := q.collectWrites(first, writes)
			if q.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(q.ctx, 5*time.Second)
			err := q.persistResults(ctx, batch)
			cancel()
			for _, result := range batch {
				if err != nil {
					result.metadata = artworkMetadata{}
					if result.retry.until == 0 {
						result.retry = nextArtworkMetadataRetry(result.retry, err)
					}
				}
				q.complete(result)
			}
		}
	}
}

func (q *MetadataQueue) collectWrites(first artworkMetadataResult, writes <-chan artworkMetadataResult) []artworkMetadataResult {
	batch := make([]artworkMetadataResult, 1, 32)
	batch[0] = first
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	for len(batch) < cap(batch) {
		select {
		case <-q.ctx.Done():
			return batch
		case <-timer.C:
			return batch
		case next := <-writes:
			batch = append(batch, next)
		}
	}
	return batch
}

func (q *MetadataQueue) persistResults(ctx context.Context, batch []artworkMetadataResult) error {
	// Cluster nodes acquire row locks in the same order when batches overlap.
	slices.SortFunc(batch, func(a, b artworkMetadataResult) int { return strings.Compare(a.key, b.key) })
	tx, cleanup, err := store.BeginJoinedTx(ctx, q.db)
	if err != nil {
		return err
	}
	defer cleanup()
	for i := range batch {
		if err := saveArtworkMetadataResult(ctx, tx, &batch[i]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func saveArtworkMetadataResult(ctx context.Context, tx *sql.Tx, result *artworkMetadataResult) error {
	if result.retry.until != 0 {
		// A concurrent failure published since this attempt started keeps its
		// backoff. A concurrent success is picked up by the next metadata read.
		_, err := tx.ExecContext(ctx, `INSERT INTO artwork_image_metadata_retry(image_key,retry_at,failures) VALUES(?,?,?)
ON CONFLICT(image_key) DO UPDATE SET retry_at=excluded.retry_at,failures=excluded.failures
WHERE artwork_image_metadata_retry.retry_at<=?`, result.key, result.retry.until, result.retry.failures, result.attemptedAt)
		return err
	}
	m := &result.metadata
	_, err := tx.ExecContext(ctx, `INSERT INTO artwork_image_metadata(image_key,width,height,blurhash,thumbhash,used_at) VALUES(?,?,?,?,?,?)
ON CONFLICT(image_key) DO UPDATE SET width=excluded.width,height=excluded.height,blurhash=excluded.blurhash,thumbhash=excluded.thumbhash,used_at=excluded.used_at
WHERE artwork_image_metadata.width<=0 OR artwork_image_metadata.height<=0 OR artwork_image_metadata.blurhash='' OR artwork_image_metadata.thumbhash=''`,
		result.key, m.width, m.height, m.blurhash, m.thumbhash, m.usedAt)
	if err != nil {
		return err
	}
	if result.clearRetry {
		if _, err := tx.ExecContext(ctx, `DELETE FROM artwork_image_metadata_retry WHERE image_key=?`, result.key); err != nil {
			return err
		}
	}
	return tx.QueryRowContext(ctx, `SELECT width,height,blurhash,thumbhash,used_at FROM artwork_image_metadata WHERE image_key=?`, result.key).
		Scan(&m.width, &m.height, &m.blurhash, &m.thumbhash, &m.usedAt)
}
