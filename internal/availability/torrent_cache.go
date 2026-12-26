package availability

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

const torrentFileEvidenceBackfill = "availability_torrent_file_evidence_backfill"

func init() {
	const component = "availability_torrent_file_evidence"
	store.RegisterAfter(component, "availability_gate", "catalog_theatrical_evidence")
	// The recheck reads every movie awaiting home release, so it runs after
	// the server listens, in chunks of catalogue keys. Until a chunk reaches
	// a movie, its legacy evidence keeps the admission it had.
	store.Register(component, 1, store.BackfillPending(torrentFileEvidenceBackfill))
	store.RegisterBackfill(torrentFileEvidenceBackfill, component, 1, torrentFileEvidenceChunk(store.SQLite), torrentFileEvidenceChunk(store.Postgres))
}

func torrentFileEvidenceChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "catalog_home_release", "h", "key", cursor, moviePublicationTitles)
		if err != nil {
			return "", false, err
		}
		for _, statement := range recheckTorrentFileEvidence(d, r.Where) {
			if _, err := tx.ExecContext(ctx, statement, r.Args...); err != nil {
				return "", false, err
			}
		}
		return r.Next, r.Last, nil
	}
}

// recheckTorrentFileEvidence clears legacy hash-only evidence for movies,
// of the home-release rows h matching where, still awaiting home release.
// Each statement takes the arguments of where once.
func recheckTorrentFileEvidence(d store.Dialect, where string) []string {
	const legacyHit = `protocol='torrent' AND (reason='Cached by a configured debrid provider'
 OR (check_result='verified' AND reason='Source passed a saved check'))`
	pending := pendingMoviesSQL(d, where)
	const awaitingHome = `SELECT key FROM pending_movies WHERE checked=1`
	return []string{
		pending + `DELETE FROM availability_gate
 WHERE closed=0
 AND rating_key IN (` + awaitingHome + `)
 AND EXISTS (SELECT 1 FROM availability_releases
  WHERE rating_key=availability_gate.rating_key AND source_id=availability_gate.source_id AND ` + legacyHit + `)
 AND NOT EXISTS (SELECT 1 FROM availability_releases
  WHERE rating_key=availability_gate.rating_key AND state='verified' AND NOT (` + legacyHit + `))`,
		pending + `UPDATE availability_releases SET state='observed',reason='',verified_at=0,first_verified=0,
 checked_id='',check_at=0,check_result='',check_scope='',next_check=0
 WHERE ` + legacyHit + ` AND rating_key IN (` + awaitingHome + `)`}
}

func (s *Service) hasTorrentCacheCheck() bool {
	return s.d.CacheCheckFiles != nil || s.d.CacheCheck != nil
}

func (s *Service) checkTorrentCache(ctx context.Context, hashes []string) (map[string]bool, map[string][][]debrid.File, bool) {
	if s.d.CacheCheckFiles != nil {
		return s.d.CacheCheckFiles(ctx, hashes)
	}
	cached, definitive := s.d.CacheCheck(ctx, hashes)
	return cached, nil, definitive
}

func cachedTorrentRejection(title core.Title, target *core.ReleaseTarget, lists [][]debrid.File, now time.Time) string {
	if len(lists) == 0 {
		// The cached files may be a cinema recording while the film is not
		// out at home. An older film has nothing to wait for.
		if policy := releasepolicy.MoviePublicationFor(&title, now); policy.AwaitingHomeDate || policy.HomeReleasePending {
			return "Could not check which files are in this copy"
		}
		return ""
	}
	if cachedTorrentFilesMatch(lists, target) {
		return ""
	}
	return "This copy has no matching video file"
}

func cachedTorrentFilesMatch(lists [][]debrid.File, target *core.ReleaseTarget) bool {
	if target == nil {
		return false
	}
	for _, files := range lists {
		if file, err := debrid.ChooseFile(files, target); err == nil && file.Path != "" {
			return true
		}
	}
	return false
}
