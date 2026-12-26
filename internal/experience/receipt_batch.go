package experience

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// IssueBatch atomically issues receipts and shared admission in input order.
func (s *Receipts) IssueBatch(ctx context.Context, viewer *core.User, device core.Device, protocol core.Protocol, subjects []ReceiptSubject) ([]string, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return s.issueBatchChecked(ctx, viewer, device, protocol, subjects, nil, nil)
}

func (s *Receipts) issueBatchChecked(ctx context.Context, viewer *core.User, device core.Device, protocol core.Protocol, subjects []ReceiptSubject, current func() bool, fence func(context.Context, *sql.Tx) error) ([]string, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	for attempt := 0; ; attempt++ {
		tokens, err := s.issueBatchAttempt(ctx, viewer, device, protocol, subjects, current, fence)
		// Once receipts are issued, retrying a sink error could count an
		// already recorded delivery twice.
		// A bootstrap proof is fixed to the visit. The outer assembly must
		// restart to observe the new epoch.
		if tokens != nil || !errors.Is(err, viewerpolicy.ErrChanged) || attempt == 1 || ctx.Err() != nil ||
			(viewer != nil && bootstrapProofFor(ctx, viewer.ID) != nil) {
			return tokens, err
		}
	}
}

func (s *Receipts) issueBatchAttempt(ctx context.Context, viewer *core.User, device core.Device, protocol core.Protocol, subjects []ReceiptSubject, current func() bool, fence func(context.Context, *sql.Tx) error) ([]string, error) {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.opts.PolicyLease != nil {
		release, err := s.opts.PolicyLease(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	epoch, err := viewerpolicy.Read(ctx, s.opts.DB)
	if err != nil {
		return nil, err
	}
	if viewer == nil || viewer.ID <= 0 || device.ID == "" || protocol == "" || len(subjects) == 0 || len(subjects) > s.opts.MaxPerDevice {
		return nil, ErrReceipt
	}
	// An unrestricted viewer's Home revision carries no policy epoch (0):
	// policy changes don't reach it, so it has nothing to fence.
	if proof := bootstrapProofFor(ctx, viewer.ID); proof != nil && proof.epoch != 0 && proof.epoch != epoch {
		return nil, viewerpolicy.ErrChanged
	}
	snapshots := make([]string, len(subjects))
	for i, subject := range subjects {
		if subject.Kind == "" || subject.ID == "" {
			return nil, ErrReceipt
		}
		if imp := subject.Impression; imp != nil {
			if !snapshotMatches(subject, imp) || len(imp.Items) > 1000 || len(imp.Entries) > 1000 || len(imp.Placement) > 128 || len(imp.ViewID) > 512 || len(imp.RowID) > 512 || len(imp.Kind) > 512 || len(imp.Title) > 2048 {
				return nil, ErrReceipt
			}
			sealed := *imp
			if subject.Kind != "row" {
				sealed = entryImpression(subject, imp)
			}
			b, err := json.Marshal(sealed)
			if err != nil || len(b) > 32768 {
				return nil, ErrReceipt
			}
			snapshots[i] = string(b)
		}
	}
	active, err := bootstrapActive(ctx, s.opts.Active, viewer.ID)
	if err != nil || active == nil || active.ID != viewer.ID {
		return nil, ErrReceipt
	}
	ctx = core.WithCatalogViewer(ctx, active)
	if s.opts.Prefetch != nil {
		// The titles the subjects and their rows' entries name, plus parent
		// shows for episodes and seasons so inherited visibility never falls
		// back to per-show single-key reads.
		var keys []core.RatingKey
		seen := map[core.RatingKey]bool{}
		addKey := func(key core.RatingKey) {
			if key == 0 || seen[key] {
				return
			}
			seen[key] = true
			keys = append(keys, key)
			if key.Kind() == core.KindEpisode || key.Kind() == core.KindSeason {
				show := key.Parent()
				if key.Kind() == core.KindEpisode {
					show = show.Parent()
				}
				if show != 0 && !seen[show] {
					seen[show] = true
					keys = append(keys, show)
				}
			}
		}
		add := func(kind, id string) {
			if kind != string(frontend.RowEntryTitle) {
				return
			}
			if key, err := core.ParseRatingKey(id); err == nil {
				addKey(key)
			}
		}
		for _, subject := range subjects {
			add(subject.Kind, subject.ID)
			if imp := subject.Impression; imp != nil {
				for _, e := range imp.Entries {
					add(string(e.Kind), e.ID)
				}
			}
		}
		if len(keys) > 1 {
			s.opts.Prefetch(ctx, keys)
		}
	}
	ctx = context.WithValue(ctx, rowInteractionBatchKey{}, make(map[*core.NeutralImpression]bool))
	if s.opts.PrepareBatch != nil {
		ctx = s.opts.PrepareBatch(ctx, active, subjects)
	}
	for _, subject := range subjects {
		if !s.opts.Allowed(ctx, active, device, protocol, subject) {
			return nil, ErrReceipt
		}
	}
	var generation int64
	if s.opts.Generation != nil {
		generation, err = s.opts.Generation(ctx, active, device, protocol)
		if err != nil || generation < 0 {
			return nil, ErrReceipt
		}
	}
	tokens := make([]string, len(subjects))
	viewerID := viewer.ID
	expires := s.opts.Now().Add(s.opts.TTL).Unix()
	if s.seal != nil {
		binding := receiptBinding(viewerID, device.ID, protocol)
		var deliveries []ReceiptSubject
		var recordErr error
		for i, subject := range subjects {
			if subject.delivered {
				if s.opts.AllowedAction(ctx, active, device, protocol, subject, frontend.RowImpression) {
					deliveries = append(deliveries, subject)
				} else {
					subject.delivered = false
					recordErr = ErrReceipt
				}
			}
			tokens[i], err = s.sealReceipt(receiptToken{
				Expires: expires, Generation: generation, Kind: subject.Kind, ID: subject.ID,
				Purpose: string(subject.Purpose), Rank: subject.Rank, Snapshot: snapshots[i], Delivered: subject.delivered,
			}, binding)
			if err != nil {
				return nil, err
			}
		}
		// Recheck the visit after sealing and before returning the batch.
		if current != nil && !current() {
			return nil, ErrRowViewStale
		}
		if after, err := viewerpolicy.Read(ctx, s.opts.DB); err != nil || after != epoch {
			if err != nil {
				return nil, err
			}
			return nil, viewerpolicy.ErrChanged
		}
		// One server delivery owns the impression. Its private play receipt
		// needs no impression claim, and retries before this fence record nothing.
		interaction := frontend.RowInteraction{Device: device, Protocol: protocol, Kind: frontend.RowImpression}
		for _, subject := range deliveries {
			recordErr = errors.Join(recordErr, s.recordInteraction(ctx, active, interaction, subject))
		}
		return tokens, recordErr
	}
	if current != nil && !current() {
		return nil, ErrRowViewStale
	}
	hashes := make([]string, len(subjects))
	pending := make(map[string]pendingReceipt, len(subjects))
	millis, e := receiptExpiresMillis(expires)
	if e != nil {
		return nil, e
	}
	for i := range subjects {
		tokens[i], hashes[i], err = s.codec.Issue()
		if err != nil {
			return nil, err
		}
	}

	headers := make([]capability.Header, 0, len(hashes))
	for _, hash := range hashes {
		headers = append(headers, capability.Header{HeaderScope: capability.HeaderScope{Namespace: ReceiptCapabilityNamespace, ViewerID: viewerID, Surface: string(protocol), DeviceID: device.ID}, Digest: hash, ExpiresMillis: millis})
	}
	rows := make([][]any, 0, len(subjects))
	for i, subject := range subjects {
		pending[hashes[i]] = pendingReceipt{expires: expires, kind: subject.Kind, id: subject.ID, purpose: string(subject.Purpose), rank: subject.Rank, snapshot: snapshots[i], generation: generation}
		rows = append(rows, []any{hashes[i], viewerID, device.ID, string(protocol), expires, subject.Kind, subject.ID, string(subject.Purpose), subject.Rank, snapshots[i], generation})
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	fields := []string{"TEXT", "BIGINT", "TEXT", "TEXT", "BIGINT", "TEXT", "TEXT", "TEXT", "BIGINT", "TEXT", "BIGINT"}
	cols := make([]string, len(fields))
	for i, typ := range fields {
		if store.DialectOf(s.opts.DB) == store.Postgres {
			cols[i] = fmt.Sprintf("CAST(value->>%d AS %s)", i, typ)
		} else {
			cols[i] = fmt.Sprintf("CAST(json_extract(value,'$[%d]') AS %s)", i, typ)
		}
	}
	source := "json_each(?)"
	if store.DialectOf(s.opts.DB) == store.Postgres {
		source = "json_array_elements(CAST(? AS JSON))"
	}
	insert := `INSERT INTO experience_receipts(hash,viewer_id,device_id,protocol,expires,kind,subject,purpose,rank,impression,generation) SELECT ` + strings.Join(cols, ",") + ` FROM ` + source
	publish := func(writeCtx context.Context, tx *sql.Tx, plan evictionPlan, queued bool) error {
		return s.publishReceiptBatch(writeCtx, tx, viewerID, device.ID, protocol, epoch, generation, expires, headers, insert, string(b), plan, fence, queued)
	}
	if protocol == "vela" && store.DialectOf(s.opts.DB) == store.SQLite && store.HasBookkeeping(s.opts.DB) {
		s.issueMu.Lock()
		defer s.issueMu.Unlock()
		queued, err := s.queueReceiptBatch(ctx, rowVisitScope{viewerID, device.ID, string(protocol)}, pending, publish)
		if err != nil {
			return nil, err
		}
		if queued {
			return tokens, nil
		}
	}
	// Ranking a full device's authority sorts up to MaxPerDevice rows; do it
	// as a plain read so the write transaction only deletes by digest.
	plan, err := s.planEviction(ctx, viewerID, device.ID, protocol, generation, len(subjects))
	if err != nil {
		return nil, err
	}
	// A shared receipt must be claimable immediately on another node. The
	// local capacity-recovery path also needs an exact admission response.
	var txOptions *sql.TxOptions
	if store.DialectOf(s.opts.DB) == store.Postgres {
		// The policy fence reads a fresh snapshot after taking its lock.
		txOptions = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := s.opts.DB.BeginTx(ctx, txOptions)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = publish(ctx, tx, plan, false); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	s.queueReceiptSweep(viewerID, device.ID, protocol)
	return tokens, nil
}

func (s *Receipts) publishReceiptBatch(ctx context.Context, tx *sql.Tx, viewer int64, device string, protocol core.Protocol, epoch, generation, expires int64, headers []capability.Header, insert, payload string, plan evictionPlan, fence func(context.Context, *sql.Tx) error, queued bool) error {
	var err error
	if err = capability.LockHeaderScopeInTx(ctx, s.opts.DB, tx, capability.HeaderScope{Namespace: ReceiptCapabilityNamespace, ViewerID: viewer, Surface: string(protocol), DeviceID: device}); err != nil {
		return err
	}
	if err = store.LockKey(ctx, store.DialectOf(s.opts.DB), tx, fmt.Sprintf("experience:receipts:%d:%s", viewer, device)); err != nil {
		return err
	}
	// Reject a stale preflight before writing. On SQLite this establishes
	// the snapshot that the first write must successfully upgrade.
	checkEpoch := func() error {
		var actual int64
		if e := tx.QueryRowContext(ctx, `SELECT generation FROM viewer_policy_generation WHERE id=1`).Scan(&actual); e != nil {
			return e
		}
		if actual != epoch {
			return viewerpolicy.ErrChanged
		}
		return nil
	}
	if err = checkEpoch(); err != nil {
		if queued && errors.Is(err, viewerpolicy.ErrChanged) {
			return nil
		}
		return err
	}
	now := s.opts.Now().Unix()
	if expires <= now && queued {
		return nil
	}
	if fence != nil && queued {
		if err := fence(ctx, tx); err != nil {
			if errors.Is(err, ErrRowViewStale) {
				return nil
			}
			return err
		}
	}
	if queued || !store.HasBookkeeping(s.opts.DB) {
		if err = s.sweepExpired(ctx, tx, viewer, device, now); err != nil {
			return err
		}
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires>?`, viewer, device, now).Scan(&count); err != nil {
		return err
	}
	if count+len(headers) > s.opts.MaxPerDevice {
		// Retire only this device's oldest dispensable authority, as planned
		// before the transaction. The delete triggers retire headers and
		// claims in the same transaction.
		need := int64(count + len(headers) - s.opts.MaxPerDevice)
		removed, evictErr := s.evictPlanned(ctx, tx, viewer, device, now, plan, need)
		if evictErr != nil {
			return evictErr
		}
		// A planned row that was claimed, or retired by another issue, since
		// the read leaves a shortfall; rank in the transaction only then.
		if removed < need {
			more, evictErr := s.evictRanked(ctx, tx, viewer, device, now, protocol, generation, need-removed)
			if evictErr != nil {
				return evictErr
			}
			removed += more
		}
		// Recount live authority after the bounded eviction.
		if removed > 0 {
			if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires>?`, viewer, device, now).Scan(&count); err != nil {
				return err
			}
		}
		if count+len(headers) > s.opts.MaxPerDevice {
			var earliest int64
			if err = tx.QueryRowContext(ctx, `SELECT MIN(expires) FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires>?`, viewer, device, now).Scan(&earliest); err != nil {
				return err
			}
			return &frontend.ReceiptCapacityError{RetryAfter: time.Duration(max(1, earliest-now)) * time.Second}
		}
	}
	if err = s.bindHeaders(ctx, tx, headers); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, insert, payload); err != nil {
		return err
	}
	if fence != nil && !queued {
		if err = fence(ctx, tx); err != nil {
			return err
		}
	}
	// Only authority publication needs a commit fence. Keep it after all
	// receipt and row-view work so policy writers can progress during it.
	if store.DialectOf(s.opts.DB) == store.Postgres {
		err = viewerpolicy.Fence(ctx, s.opts.DB, tx, epoch)
	} else {
		err = checkEpoch()
	}
	if err != nil {
		return err
	}
	return nil
}

// evictionPlan is a device's oldest dispensable live authority, read outside
// the write transaction. superseded holds the digests whose reason cannot
// lapse before the transaction: a newer duplicate (eviction retires oldest
// first, so it outlives the older row) or another generation. The rest were
// unclaimed and are rechecked when deleted.
type evictionPlan struct {
	superseded, unclaimed []string
}

// The window ranks only one quota-bounded device, never the library; older
// duplicates are superseded even if an impression was reported.
const receiptEvictionRank = `SELECT r.hash, CASE WHEN r.recency>1 OR (?=1 AND r.protocol=? AND r.generation<>?) THEN 1 ELSE 0 END FROM (
 SELECT hash,expires,protocol,generation,
 ROW_NUMBER() OVER (PARTITION BY protocol,kind,subject,purpose,rank,generation ORDER BY expires DESC,hash DESC) AS recency
 FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires>?
 ) r WHERE r.recency>1 OR (?=1 AND r.protocol=? AND r.generation<>?) OR NOT EXISTS (
 SELECT 1 FROM capability_claims c WHERE c.namespace=? AND c.digest=r.hash)
 ORDER BY r.expires,r.hash LIMIT ?`

func (s *Receipts) evictionRankArgs(viewer int64, device string, now int64, protocol core.Protocol, generation, limit int64) []any {
	gen := store.BoolInt(s.opts.Generation != nil)
	return []any{gen, string(protocol), generation, viewer, device, now, gen, string(protocol), generation, ReceiptCapabilityNamespace, limit}
}

func (s *Receipts) planEviction(ctx context.Context, viewer int64, device string, protocol core.Protocol, generation int64, incoming int) (evictionPlan, error) {
	var plan evictionPlan
	now := s.opts.Now().Unix()
	var count int
	if err := s.opts.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires>?`, viewer, device, now).Scan(&count); err != nil {
		return plan, err
	}
	need := count + incoming - s.opts.MaxPerDevice
	if need <= 0 {
		return plan, nil
	}
	rows, err := s.opts.DB.QueryContext(ctx, receiptEvictionRank, s.evictionRankArgs(viewer, device, now, protocol, generation, int64(need))...)
	if err != nil {
		return plan, err
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		var superseded int
		if err = rows.Scan(&hash, &superseded); err != nil {
			return plan, err
		}
		if superseded == 1 {
			plan.superseded = append(plan.superseded, hash)
		} else {
			plan.unclaimed = append(plan.unclaimed, hash)
		}
	}
	return plan, rows.Err()
}

// evictPlanned retires up to need planned digests that are still this
// device's live authority, oldest first, by primary key. Unclaimed ones are
// skipped if an impression was reported since the plan. The delete triggers
// retire headers and claims in the same transaction.
func (s *Receipts) evictPlanned(ctx context.Context, tx *sql.Tx, viewer int64, device string, now int64, plan evictionPlan, need int64) (int64, error) {
	if len(plan.superseded)+len(plan.unclaimed) == 0 || need <= 0 {
		return 0, nil
	}
	all, err := json.Marshal(append(append([]string{}, plan.superseded...), plan.unclaimed...))
	if err != nil {
		return 0, err
	}
	superseded, err := json.Marshal(append([]string{}, plan.superseded...))
	if err != nil {
		return 0, err
	}
	source := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.opts.DB) == store.Postgres {
		source = "SELECT value FROM json_array_elements_text(CAST(? AS JSON))"
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM experience_receipts WHERE hash IN (
 SELECT r.hash FROM (`+source+`) planned CROSS JOIN experience_receipts r WHERE r.hash=planned.value AND r.viewer_id=? AND r.device_id=? AND r.expires>? AND (r.hash IN (`+source+`) OR NOT EXISTS (
 SELECT 1 FROM capability_claims c WHERE c.namespace=? AND c.digest=r.hash))
 ORDER BY r.expires,r.hash LIMIT ?)`, string(all), viewer, device, now, string(superseded), ReceiptCapabilityNamespace, need)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// evictRanked ranks and retires in the transaction; the fallback when the
// plan came up short.
func (s *Receipts) evictRanked(ctx context.Context, tx *sql.Tx, viewer int64, device string, now int64, protocol core.Protocol, generation, need int64) (int64, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM experience_receipts WHERE viewer_id=? AND device_id=? AND hash IN (SELECT hash FROM (`+receiptEvictionRank+`) ranked)`, append([]any{viewer, device}, s.evictionRankArgs(viewer, device, now, protocol, generation, need)...)...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// receiptsLive checks only the fixed page's digests, so cache reuse cannot
// publish tokens retired by quota recovery on this or another node.
func (s *Receipts) receiptsLive(ctx context.Context, viewer int64, device string, protocol core.Protocol, tokens []string) (bool, error) {
	if len(tokens) == 0 {
		return true, nil
	}
	if len(tokens) > s.opts.MaxPerDevice {
		return false, nil
	}
	hashes := make([]string, 0, len(tokens))
	verified := 0
	scope := rowVisitScope{viewer, device, string(protocol)}
	var batches []*pendingReceiptBatch
	for _, value := range store.PendingBookkeepingValues(s.opts.DB, receiptBookkeepingKind) {
		batch := value.(*pendingReceiptBatch)
		if batch.scope == scope && batch.expires > s.opts.Now().Unix() {
			batches = append(batches, batch)
		}
	}
	for _, token := range tokens {
		if strings.HasPrefix(token, velaReceiptPrefix) {
			if _, _, ok := s.openReceipt(token, receiptBinding(viewer, device, protocol)); !ok {
				return false, nil
			}
			verified++
			continue
		}
		hash, ok := s.codec.Hash(token)
		if !ok {
			return false, nil
		}
		queued := false
		for _, batch := range batches {
			if _, ok := batch.receipts[hash]; ok {
				queued = true
				break
			}
		}
		if queued {
			verified++
		} else {
			hashes = append(hashes, hash)
		}
	}
	if len(hashes) == 0 {
		return true, nil
	}
	b, err := json.Marshal(hashes)
	if err != nil {
		return false, err
	}
	source := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.opts.DB) == store.Postgres {
		source = "SELECT value FROM json_array_elements_text(CAST(? AS JSON))"
	}
	var count int
	err = s.opts.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts WHERE viewer_id=? AND device_id=? AND protocol=? AND expires>? AND hash IN (`+source+`)`, viewer, device, string(protocol), s.opts.Now().Unix(), string(b)).Scan(&count)
	return count+verified == len(tokens), err
}

// entryImpression is the snapshot a card's receipt carries: its row's
// context and that one entry at its place in the row. Only the row's own
// receipt holds every entry. Redeeming a card checks and records just that
// card (RowInteractionPolicy.Allowed, RecordNeutralEntryImpression), and
// sealing the whole row into each of its cards made a page's receipts grow
// with the square of its row length. The caller has matched subject to imp.
func entryImpression(subject ReceiptSubject, imp *core.NeutralImpression) core.NeutralImpression {
	out := *imp
	out.Entries, out.Items, out.EntryOffset = nil, nil, 0
	for n, entry := range imp.Entries {
		if entry.Kind != subject.Kind || subject.ID != imp.RowID+"/"+entry.Kind+"/"+entry.ID {
			continue
		}
		out.Entries = []core.NeutralEntryRef{entry}
		out.EntryOffset = imp.EntryOffset + n
		if key, err := core.ParseRatingKey(entry.ID); err == nil && slices.Contains(imp.Items, key) {
			out.Items = []core.RatingKey{key}
		}
		break
	}
	return out
}
