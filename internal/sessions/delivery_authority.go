package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("sessions_retention", "sessions")
	store.Register("sessions_retention", 1, `CREATE INDEX sessions_devices_updated ON sessions_devices(updated_at);`)
}

const (
	deliveryNamespace     = "sessions.delivery"
	deviceRetention       = 90 * 24 * time.Hour
	sourceOfferPruneLimit = 2000
	// deliveryGrantLifetime is how long a delivery grant stays live after it
	// is published or renewed.
	deliveryGrantLifetime = 2 * time.Hour
	// webdavGrantLifetime is the WebDAV grant lifetime. Nothing reads a WebDAV
	// grant back: WebDAV plans carry no client session, so
	// rememberedDeliveryRelease never matches one, and playback is authorized
	// by the lazy-stream capability (one minute, renewed per GET). Two hours
	// per file would let a scan of hundreds of distinct files hold a viewer's
	// 256-grant quota long after rclone stopped reading them.
	webdavGrantLifetime = 2 * time.Minute
)

// deliveryLifetime returns how long a grant on surface stays live.
func deliveryLifetime(surface string) time.Duration {
	if surface == "webdav" {
		return webdavGrantLifetime
	}
	return deliveryGrantLifetime
}

type deliveryAuthority struct {
	ViewerID   int64
	ItemID     int64
	Surface    string
	DeviceID   string
	SessionID  string
	Generation int64
	ReleaseID  string
	Revision   string
	Token      int64
	Digest     string
}

func reserveDeliveryToken(ctx context.Context, db *sql.DB) (int64, error) {
	if db == nil {
		return 0, nil
	}
	var token int64
	err := db.QueryRowContext(ctx, `INSERT INTO sessions_delivery_tokens DEFAULT VALUES RETURNING id`).Scan(&token)
	if err != nil || token <= 0 {
		if err == nil {
			err = errors.New("sessions: delivery token was not issued")
		}
		return 0, err
	}
	return token, nil
}

// deliveryTokenKeep is how many of the newest delivery tokens Prune keeps.
// A token is checked only when its own session publishes, and sessions have
// no fixed lifetime, so retention counts later plays instead of time: a
// session would have to outlive 100,000 newer plays to lose its token. A
// token row is one integer, so the kept window costs about a megabyte.
const deliveryTokenKeep = 100_000

// Prune deletes delivery tokens older than the newest deliveryTokenKeep,
// expired transient session handles/connections/flows, and stale device
// capability and declared play caps rows, reporting the rows removed.
func (b *Broker) Prune(ctx context.Context) (int64, error) {
	if b == nil || b.deps.DB == nil {
		return 0, nil
	}
	db := b.deps.DB
	now := time.Now()
	if b.deps.Now != nil {
		now = b.deps.Now()
	}
	nowMS := now.UnixMilli()
	deviceCutoff := now.Add(-deviceRetention).UnixMilli()

	total, err := pruneDeliveryTokens(ctx, db, deliveryTokenKeep)
	if err != nil {
		return total, err
	}
	steps := []struct {
		del  string
		args []any
	}{
		{`DELETE FROM sessions_xtream_connections WHERE (grant_reference,target) IN (SELECT grant_reference,target FROM sessions_xtream_connections WHERE expires<=? ORDER BY expires LIMIT ?)`, []any{nowMS}},
		{`DELETE FROM sessions_lazy_streams WHERE hash IN (SELECT s.hash FROM sessions_lazy_streams s WHERE s.expires<=? AND NOT EXISTS (SELECT 1 FROM capability_headers h WHERE h.namespace='lazy-stream' AND h.digest=s.hash) ORDER BY s.expires LIMIT ?)`, []any{nowMS}},
		{`DELETE FROM capability_headers WHERE namespace=? AND digest IN (SELECT digest FROM capability_headers WHERE namespace=? AND shard=0 AND expires<=? ORDER BY expires LIMIT ?)`, []any{sourceOfferRevocationNamespace, sourceOfferRevocationNamespace, nowMS}},
		{`DELETE FROM sessions_version_revocations WHERE (surface,handle) IN (SELECT surface,handle FROM sessions_version_revocations WHERE expires<=? ORDER BY expires LIMIT ?)`, []any{now.Unix()}},
		{`DELETE FROM sessions_version_ids WHERE handle IN (SELECT handle FROM sessions_version_ids WHERE seen_at<=? ORDER BY seen_at LIMIT ?)`, []any{now.Add(-versionLifetime).Unix()}},
		{`DELETE FROM sessions_detail_sources WHERE handle IN (SELECT handle FROM sessions_detail_sources WHERE expires<=? ORDER BY expires LIMIT ?)`, []any{now.Add(-detailSourceRetain).UnixMilli()}},
		{`DELETE FROM plex_decision_arms WHERE (user_id,client_id,session_id,title_key) IN (SELECT user_id,client_id,session_id,title_key FROM plex_decision_arms WHERE expires<=? ORDER BY expires LIMIT ?)`, []any{nowMS}},
		{`DELETE FROM plex_version_flows WHERE (user_id,client_id,title_key) IN (SELECT user_id,client_id,title_key FROM plex_version_flows WHERE expires<=? ORDER BY expires LIMIT ?)`, []any{nowMS}},
		{`DELETE FROM sessions_devices WHERE (viewer_id,protocol,device_id) IN (SELECT viewer_id,protocol,device_id FROM sessions_devices WHERE updated_at<? ORDER BY updated_at LIMIT ?)`, []any{deviceCutoff}},
		{`DELETE FROM sessions_play_caps WHERE (viewer_id,protocol,device_id) IN (SELECT viewer_id,protocol,device_id FROM sessions_play_caps WHERE updated_at<? ORDER BY updated_at LIMIT ?)`, []any{now.Add(-playCapsTTL).UnixMilli()}},
	}
	for _, st := range steps {
		n, err := store.PruneBatched(ctx, db, st.del, st.args...)
		total += n
		if err != nil {
			return total, err
		}
	}
	n, err := pruneExpiredSourceOffers(ctx, db, nowMS)
	total += n
	if err != nil {
		return total, err
	}
	return total, nil
}

func pruneExpiredSourceOffers(ctx context.Context, db *sql.DB, nowMS int64) (int64, error) {
	var total int64
	for total < sourceOfferPruneLimit && ctx.Err() == nil {
		var hasExpired bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capability_headers WHERE namespace='sessions.source-offer' AND expires<=?)`, nowMS).Scan(&hasExpired); err != nil {
			return total, err
		}
		if !hasExpired {
			break
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return total, err
		}
		if err = store.LockKey(ctx, store.DialectOf(db), tx, "sessions:source-offer-admission"); err != nil {
			tx.Rollback()
			return total, err
		}
		n, err := capability.PruneHeadersInTx(ctx, tx, "sessions.source-offer", nowMS, capability.HeaderBatchMax)
		if err != nil {
			tx.Rollback()
			return total, err
		}
		if err = tx.Commit(); err != nil {
			return total, err
		}
		total += n
		if n < int64(capability.HeaderBatchMax) {
			break
		}
	}
	n, err := store.PruneBatched(ctx, db, `DELETE FROM sessions_source_offers WHERE id IN (SELECT o.id FROM sessions_source_offers o WHERE NOT EXISTS (SELECT 1 FROM capability_headers h WHERE h.namespace=o.namespace AND h.digest=o.digest) ORDER BY o.id LIMIT ?)`)
	return total + n, err
}

func pruneDeliveryTokens(ctx context.Context, db *sql.DB, keep int64) (int64, error) {
	var newest int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM sessions_delivery_tokens`).Scan(&newest); err != nil || newest <= keep {
		return 0, err
	}
	return store.PruneBatched(ctx, db, `DELETE FROM sessions_delivery_tokens WHERE id IN (SELECT id FROM sessions_delivery_tokens WHERE id<=? AND id NOT IN (SELECT token FROM sessions_delivery_authority) ORDER BY id LIMIT ?)`, newest-keep)
}

func (b *Broker) bindDeliveryAuthority(ctx context.Context, s *brokerSession, ps *core.PlaySession) error {
	if b == nil || b.deps.DB == nil || s == nil {
		return nil
	}
	b.mu.Lock()
	live := b.sessions[s.public.ID]
	if live == nil || live.playID != s.playID {
		b.mu.Unlock()
		return core.ErrNotAvailable
	}
	token := live.deliveryToken
	b.mu.Unlock()
	if token <= 0 {
		var err error
		token, err = reserveDeliveryToken(ctx, b.deps.DB)
		if err != nil {
			return err
		}
		b.mu.Lock()
		live = b.sessions[s.public.ID]
		if live == nil || live.playID != s.playID {
			b.mu.Unlock()
			return core.ErrNotAvailable
		}
		if live.deliveryToken <= 0 {
			live.deliveryToken = token
		} else {
			token = live.deliveryToken
		}
		b.mu.Unlock()
	}
	b.mu.Lock()
	live = b.sessions[s.public.ID]
	if live == nil || live.playID != s.playID || live.deliveryToken != token {
		b.mu.Unlock()
		return core.ErrNotAvailable
	}
	live.deliveryGeneration++
	generation := live.deliveryGeneration
	sessionID := live.deliverySession
	b.mu.Unlock()
	release := s.playID
	if ps != nil && ps.Resolution != nil && ps.Resolution.Release.ID != "" {
		release = ps.Resolution.Release.ID
	}
	revision := sourceRevision(ps)
	if revision == "" {
		revision = release
	}
	// A lost compare-and-swap leaves the newer authority in place. The stream
	// still starts; an older token cannot replace that row.
	_, err := publishDeliveryAuthority(ctx, b.deps.DB, deliveryAuthority{
		ViewerID: s.public.ViewerID, ItemID: int64(s.public.Item), Surface: string(s.public.Protocol),
		DeviceID: s.public.Device.ID, SessionID: sessionID, Generation: generation, ReleaseID: release,
		Revision: revision, Token: token,
	}, b.deps.Now())
	return err
}

// A local media URL uses the broker grant and rechecks current viewer policy.
// This record remembers the delivered release across plans and restarts.
func (b *Broker) queueDeliveryAuthority(s *brokerSession, ps *core.PlaySession) {
	release := s.playID
	if ps != nil && ps.Resolution != nil && ps.Resolution.Release.ID != "" {
		release = ps.Resolution.Release.ID
	}
	revision := sourceRevision(ps)
	if revision == "" {
		revision = release
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	live := b.sessions[s.public.ID]
	if b.closed || live == nil || live.playID != s.playID {
		return
	}
	b.deliveryOrder++
	live.deliveryOrder = b.deliveryOrder
	live.deliveryRelease = release
	live.deliveryGeneration++
	row := deliveryAuthority{
		ViewerID: s.public.ViewerID, ItemID: int64(s.public.Item), Surface: string(s.public.Protocol),
		DeviceID: s.public.Device.ID, SessionID: live.deliverySession, Generation: live.deliveryGeneration,
		ReleaseID: release, Revision: revision,
	}
	b.deliveryWrites.Enqueue("bind/"+s.public.ID+"/"+s.playID, func(ctx context.Context) error {
		b.mu.Lock()
		next := row
		next.Token = live.deliveryToken
		b.mu.Unlock()
		if next.Token == 0 {
			token, err := reserveDeliveryToken(ctx, b.deps.DB)
			if err != nil {
				return err
			}
			b.mu.Lock()
			live.deliveryToken = token
			b.mu.Unlock()
			next.Token = token
		}
		_, err := publishDeliveryAuthority(ctx, b.deps.DB, next, b.deps.Now())
		return err
	})
}

func (b *Broker) localDeliveryRelease(viewer int64, surface, device string, item core.RatingKey, sessionID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var release string
	var order uint64
	for _, s := range b.sessions {
		if s.deliveryOrder <= order || s.deliverySession != sessionID || s.public.ViewerID != viewer ||
			string(s.public.Protocol) != surface || s.public.Device.ID != device || s.public.Item != item {
			continue
		}
		order, release = s.deliveryOrder, s.deliveryRelease
	}
	return release
}

func (b *Broker) rememberedDeliveryRelease(ctx context.Context, viewer int64, surface, device string, item core.RatingKey, sessionID string) (string, error) {
	if b == nil || b.deps.DB == nil || sessionID == "" {
		return "", nil
	}
	if b.deliveryWrites != nil {
		if release := b.localDeliveryRelease(viewer, surface, device, item, sessionID); release != "" {
			return release, nil
		}
	}
	row, ok, err := lookupDeliveryAuthority(ctx, b.deps.DB, viewer, int64(item), surface, device)
	if err != nil || !ok || row.SessionID != sessionID || row.ReleaseID == "" {
		return "", err
	}
	if b.deliveryWrites != nil {
		var active bool
		err = b.deps.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capability_headers WHERE namespace=? AND digest=? AND viewer_id=? AND surface=? AND device_id=? AND expires>?)`, deliveryNamespace, row.Digest, row.ViewerID, row.Surface, row.DeviceID, b.deps.Now().UnixMilli()).Scan(&active)
		if err != nil || !active {
			return "", err
		}
		b.deliveryWrites.Enqueue("renew/"+row.Digest, func(ctx context.Context) error {
			err := renewDeliveryAuthority(ctx, b.deps.DB, row, b.deps.Now())
			if errors.Is(err, core.ErrNotAvailable) {
				return nil // A newer delivery replaced this grant while it was queued.
			}
			return err
		})
		return row.ReleaseID, nil
	}
	if err = renewDeliveryAuthority(ctx, b.deps.DB, row, b.deps.Now()); err != nil {
		// The header is the grant. Once it has expired or been removed, this
		// row is no longer authority. Silo reuses one installation id as the
		// client session, so failing the plan here would block every later
		// play of the title on that device. A new plan publishes a new grant.
		if errors.Is(err, core.ErrNotAvailable) {
			return "", nil
		}
		return "", err
	}
	return row.ReleaseID, nil
}

func publishDeliveryAuthority(ctx context.Context, db *sql.DB, next deliveryAuthority, now time.Time) (bool, error) {
	if db == nil || next.ViewerID <= 0 || next.ItemID == 0 || next.Surface == "" || next.SessionID == "" || next.ReleaseID == "" || next.Revision == "" || next.Generation <= 0 || next.Token <= 0 || now.IsZero() {
		return false, errors.New("sessions: invalid delivery authority")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	scope := capability.HeaderScope{Namespace: deliveryNamespace, ViewerID: next.ViewerID, Surface: next.Surface, DeviceID: next.DeviceID}
	if err = capability.LockHeaderScopeInTx(ctx, db, tx, scope); err != nil {
		return false, err
	}
	if err = retireExpiredDeliveryInTx(ctx, tx, next.ViewerID, now); err != nil {
		return false, err
	}
	var issued int
	if err = tx.QueryRowContext(ctx, `SELECT 1 FROM sessions_delivery_tokens WHERE id=?`, next.Token).Scan(&issued); err != nil {
		return false, err
	}
	var current deliveryAuthority
	err = tx.QueryRowContext(ctx, `SELECT session_id,generation,release_id,source_revision,token,header_digest FROM sessions_delivery_authority WHERE viewer_id=? AND item_id=? AND surface=? AND device_id=?`, next.ViewerID, next.ItemID, next.Surface, next.DeviceID).Scan(&current.SessionID, &current.Generation, &current.ReleaseID, &current.Revision, &current.Token, &current.Digest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	replace := errors.Is(err, sql.ErrNoRows) || next.Token > current.Token || (next.Token == current.Token && next.SessionID == current.SessionID && next.Generation > current.Generation)
	if !replace {
		return false, nil
	}
	digest := lazyHash(fmt.Sprintf("%d\x00%s\x00%d\x00%s\x00%s", next.Token, next.SessionID, next.Generation, next.ReleaseID, next.Revision))
	header := capability.Header{HeaderScope: scope, Digest: digest, ExpiresMillis: now.Add(deliveryLifetime(next.Surface)).UnixMilli()}
	if current.Digest != "" {
		if _, err = tx.ExecContext(ctx, `DELETE FROM capability_claims WHERE namespace=? AND digest=? AND purpose=?`, deliveryNamespace, current.Digest, capability.RetirementOwnerClaim); err != nil {
			return false, err
		}
		if err = capability.DropHeadersInTx(ctx, tx, scope, []string{current.Digest}); err != nil {
			return false, err
		}
	}
	// publishDeliveryAuthority is the only AdmitHeadersInTx writer for
	// sessions.delivery, and every header it writes expires at now+its surface
	// lifetime on this same clock. An expired grant authorizes nothing (renewal needs a live
	// header), and retireExpiredDeliveryInTx drains expired rows in this
	// transaction. Charging only live headers stops a viewer's expired backlog
	// from refusing its own new grant.
	limits := capability.Limits{PerScope: 256, PerShard: 4096, LiveAfterMillis: now.UnixMilli()}
	if err = capability.AdmitHeadersInTx(ctx, db, tx, []capability.Header{header}, limits); err != nil {
		return false, tagCapacityDomain(err, "delivery")
	}
	claimed, err := capability.ClaimHeaderInTx(ctx, db, tx, header, capability.RetirementOwnerClaim, now.UnixMilli())
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, core.ErrNotAvailable
	}
	if current.Digest == "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO sessions_delivery_authority(viewer_id,item_id,surface,device_id,session_id,generation,release_id,source_revision,token,header_digest) VALUES(?,?,?,?,?,?,?,?,?,?)`, next.ViewerID, next.ItemID, next.Surface, next.DeviceID, next.SessionID, next.Generation, next.ReleaseID, next.Revision, next.Token, digest)
	} else {
		var result sql.Result
		result, err = tx.ExecContext(ctx, `UPDATE sessions_delivery_authority SET session_id=?,generation=?,release_id=?,source_revision=?,token=?,header_digest=? WHERE viewer_id=? AND item_id=? AND surface=? AND device_id=? AND token=? AND generation=?`, next.SessionID, next.Generation, next.ReleaseID, next.Revision, next.Token, digest, next.ViewerID, next.ItemID, next.Surface, next.DeviceID, current.Token, current.Generation)
		if err == nil {
			var n int64
			n, err = result.RowsAffected()
			if err == nil && n != 1 {
				return false, nil
			}
		}
	}
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// deliveryRetireBatch bounds the expired grants one publish retires. A
// publish admits one header, so retiring several keeps every shard
// draining even while most of its viewers are idle.
const deliveryRetireBatch = 32

func retireExpiredDeliveryInTx(ctx context.Context, tx *sql.Tx, viewer int64, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT digest,viewer_id,surface,device_id FROM capability_headers WHERE namespace=? AND shard=? AND expires<=? ORDER BY expires LIMIT ?`,
		deliveryNamespace, viewer%capability.HeaderShardCount, now.UnixMilli(), deliveryRetireBatch)
	if err != nil {
		return err
	}
	type expired struct {
		digest string
		scope  capability.HeaderScope
	}
	var stale []expired
	for rows.Next() {
		e := expired{scope: capability.HeaderScope{Namespace: deliveryNamespace}}
		if err = rows.Scan(&e.digest, &e.scope.ViewerID, &e.scope.Surface, &e.scope.DeviceID); err != nil {
			rows.Close()
			return err
		}
		stale = append(stale, e)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, e := range stale {
		if _, err = tx.ExecContext(ctx, `DELETE FROM sessions_delivery_authority WHERE header_digest=? AND viewer_id=? AND surface=? AND device_id=?`, e.digest, e.scope.ViewerID, e.scope.Surface, e.scope.DeviceID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM capability_claims WHERE namespace=? AND digest=?`, deliveryNamespace, e.digest); err != nil {
			return err
		}
		if err = capability.DropHeadersInTx(ctx, tx, e.scope, []string{e.digest}); err != nil {
			return err
		}
	}
	return nil
}

func lookupDeliveryAuthority(ctx context.Context, db *sql.DB, viewer, item int64, surface, device string) (deliveryAuthority, bool, error) {
	var row deliveryAuthority
	err := db.QueryRowContext(ctx, `SELECT viewer_id,item_id,surface,device_id,session_id,generation,release_id,source_revision,token,header_digest FROM sessions_delivery_authority WHERE viewer_id=? AND item_id=? AND surface=? AND device_id=?`, viewer, item, surface, device).Scan(&row.ViewerID, &row.ItemID, &row.Surface, &row.DeviceID, &row.SessionID, &row.Generation, &row.ReleaseID, &row.Revision, &row.Token, &row.Digest)
	if errors.Is(err, sql.ErrNoRows) {
		return deliveryAuthority{}, false, nil
	}
	if err != nil {
		return deliveryAuthority{}, false, err
	}
	return row, true, nil
}

func renewDeliveryAuthority(ctx context.Context, db *sql.DB, row deliveryAuthority, now time.Time) error {
	if db == nil || row.Digest == "" || now.IsZero() {
		return errors.New("sessions: invalid delivery renewal")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	header := capability.Header{HeaderScope: capability.HeaderScope{Namespace: deliveryNamespace, ViewerID: row.ViewerID, Surface: row.Surface, DeviceID: row.DeviceID}, Digest: row.Digest, ExpiresMillis: now.Add(deliveryLifetime(row.Surface)).UnixMilli()}
	ok, err := capability.RenewHeaderInTx(ctx, db, tx, header, now.UnixMilli())
	if err != nil || !ok {
		if err == nil {
			err = core.ErrNotAvailable
		}
		return err
	}
	return tx.Commit()
}
