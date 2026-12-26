package debrid

import (
	"context"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// v3: retention finds expired cache rows by age. Torrent rows that
	// remember a torrent on the account are never pruned, so their index
	// leaves them out.
	store.Register("debrid", 3, `
CREATE INDEX debrid_payloads_updated ON debrid_payloads(updated_at);
CREATE INDEX debrid_torrents_checked ON debrid_torrents(checked_at) WHERE torrent_id='';`)
	store.RegisterAfter("debrid_retention", "debrid")
	store.Register("debrid_retention", 1, `CREATE INDEX debrid_leases_expires ON debrid_leases(expires_at);`)
}

// pruneMargin is how far past its TTL a cache row is kept before Prune
// deletes it, so a clock skew between nodes never races a read.
const (
	pruneMargin      = 24 * time.Hour
	leasePruneMargin = time.Hour
)

// Prune deletes cache rows past their TTL by pruneMargin and expired cluster
// streaming leases:
//
//   - debrid_payloads older than PayloadTTL (storedPayload ignores them);
//   - debrid_torrents availability answers older than the longer of
//     CachedTTL and UncachedTTL (knownFor ignores them), only when the row
//     records no torrent id on the account (reuse, removal and streaming
//     leases key on that id) and holds no live add claim;
//   - debrid_leases and idle Real-Debrid add pacing rows past their retention margin;
//   - add claims, after claimRetention, that were refused (no add was
//     sent, or the provider refused it), whose item's removal is recorded,
//     or that named a stream or a transfer. Every other claim may still
//     name an item held on the account and is kept.
func (s *Service) Prune(ctx context.Context) (int64, error) {
	if s == nil {
		return 0, nil
	}
	for _, e := range s.active() {
		if p := e.api; p != nil {
			p.mu.Lock()
			p.pruneKeepSends(p.clock())
			p.mu.Unlock()
		}
	}
	if s.db == nil {
		return 0, nil
	}
	now := s.now()
	total, err := store.PruneBatched(ctx, s.db,
		`DELETE FROM debrid_payloads WHERE release_key IN (SELECT release_key FROM debrid_payloads WHERE updated_at<? ORDER BY updated_at LIMIT ?)`,
		now.Add(-s.opts.PayloadTTL-pruneMargin).Unix())
	if err != nil {
		return total, err
	}
	ttl := max(s.opts.CachedTTL, s.opts.UncachedTTL)
	// PostgreSQL can wait for a writer after choosing a batch. Check the
	// current row again before deleting a newly claimed or confirmed item.
	const eligible = `torrent_id='' AND checked_at<? AND (claimed_at<? OR
 ((claimed_by LIKE 'sent/keep/%' OR claimed_by LIKE 'reconcile/%') AND claimed_at<?))`
	cutoff := now.Add(-ttl - pruneMargin).Unix()
	sentCutoff := now.Add(-keepSendWindow).Unix()
	n, err := store.PruneBatched(ctx, s.db,
		`DELETE FROM debrid_torrents WHERE `+eligible+` AND (provider_id, info_hash) IN
 (SELECT provider_id, info_hash FROM debrid_torrents WHERE `+eligible+` ORDER BY checked_at LIMIT ?)`,
		cutoff, cutoff, sentCutoff, cutoff, cutoff, sentCutoff)
	total += n
	if err != nil {
		return total, err
	}
	m, err := store.PruneBatched(ctx, s.db,
		`DELETE FROM debrid_leases WHERE (provider_id, torrent_id, node_id) IN (SELECT provider_id, torrent_id, node_id FROM debrid_leases WHERE expires_at<? ORDER BY expires_at LIMIT ?)`,
		now.Add(-leasePruneMargin).Unix())
	total += m
	if err != nil {
		return total, err
	}
	n, err = store.PruneBatched(ctx, s.db,
		`DELETE FROM debrid_rd_add_pacing WHERE expires_at<? AND account IN (SELECT account FROM debrid_rd_add_pacing WHERE expires_at<? ORDER BY expires_at LIMIT ?)`,
		now.Add(-pruneMargin).Unix(), now.Add(-pruneMargin).Unix())
	total += n
	if err != nil {
		return total, err
	}
	n, err = store.PruneBatched(ctx, s.db,
		`DELETE FROM debrid_keep_admission WHERE expires_at<? AND account IN (SELECT account FROM debrid_keep_admission WHERE expires_at<? ORDER BY expires_at LIMIT ?)`,
		now.Add(-pruneMargin).Unix(), now.Add(-pruneMargin).Unix())
	total += n
	if err != nil {
		return total, err
	}
	// Verification reads already ignore expired answers. Reclaim them
	// and enforce the cache's count limit on maintenance, outside adds.
	n, err = store.PruneBatched(ctx, s.db,
		`DELETE FROM debrid_answers WHERE (account,info_hash,file_key) IN
		(SELECT account,info_hash,file_key FROM debrid_answers WHERE expires_at<=? ORDER BY expires_at LIMIT ?)`, now.Unix())
	total += n
	if err != nil {
		return total, err
	}
	n, err = store.PruneBatched(ctx, s.db,
		`DELETE FROM debrid_answers WHERE (account,info_hash,file_key) IN
		(SELECT account,info_hash,file_key FROM debrid_answers ORDER BY expires_at DESC,account DESC,info_hash DESC,file_key DESC
		LIMIT ? OFFSET `+strconv.Itoa(answerLimit)+`)`)
	total += n
	if err != nil {
		return total, err
	}
	s.claims.prune(now.Add(-claimRetention))
	return total, nil
}
