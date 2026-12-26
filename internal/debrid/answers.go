package debrid

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("debrid", 5, `
CREATE TABLE debrid_answers (
  account TEXT NOT NULL,
  info_hash TEXT NOT NULL,
  file_key TEXT NOT NULL,
  verdict TEXT NOT NULL,
  torrent_id TEXT NOT NULL,
  files TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (account, info_hash, file_key)
);
CREATE INDEX debrid_answers_expiry ON debrid_answers(expires_at, account, info_hash, file_key);`)
	store.Register("debrid", 6, `ALTER TABLE debrid_answers ADD COLUMN retry_after INTEGER NOT NULL DEFAULT 0;`)
	// A live move carries pending provider reconciliation to the new database.
	store.RegisterBackupExcludedTable("debrid_answers")
}

const (
	answerLimit         = 4096
	answerFilesLimit    = 64 << 10
	answerHoldTTL       = 6 * time.Hour
	answerCached        = "cached"
	answerCold          = "cold"
	answerBlockedHash   = "blocked_hash"
	answerBlockedFile   = "blocked_file"
	answerTooLarge      = "too_large"
	answerPending       = "pending"
	answerReconcile     = "reconcile"
	answerReconcileWait = "reconcile_wait"
)

type answerKey struct {
	hash, file string
}

type answerFile struct {
	ID, Path string
	Size     int64
	Selected bool
}

type learnedAnswer struct {
	verdict, torrentID string
	files              []answerFile
	expires            time.Time
	retryAfter         int64 // Unix seconds; independent of the answer expiry
	fileFill           string
}

func (a learnedAnswer) needsReconciliation() bool {
	return a.verdict == answerReconcile || a.verdict == answerReconcileWait
}

func (a learnedAnswer) refusal() error {
	switch a.verdict {
	case answerCold:
		return core.ErrNotCached
	case answerBlockedHash:
		return ErrBlockedHash
	case answerTooLarge:
		return ErrTooLarge
	}
	return nil
}

type answerStore struct {
	db         *sql.DB
	queueFiles func(answerFileWrite)
	queuePace  func(*accountPacer)
}

func (p *accountPacer) answer(ctx context.Context, key answerKey, now time.Time) learnedAnswer {
	key.hash = strings.ToLower(key.hash)
	if key.hash == "" || len(key.hash) > 128 {
		return learnedAnswer{}
	}
	var a learnedAnswer
	var missing bool
	if p.answers != nil && p.answers.db != nil {
		var at int64
		var files string
		err := p.answers.db.QueryRowContext(ctx, `SELECT verdict,torrent_id,files,expires_at,retry_after FROM debrid_answers
WHERE account=? AND info_hash=? AND file_key=? AND expires_at>?`, p.identity, key.hash, key.file, now.Unix()).
			Scan(&a.verdict, &a.torrentID, &files, &at, &a.retryAfter)
		if err == nil {
			a.expires = time.Unix(at, 0)
			a.files = p.readAnswerFiles(key, files)
			return a
		}
		missing = errors.Is(err, sql.ErrNoRows)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.learned != nil {
		a, _ = p.learned.Get(key)
		// An ambiguous POST must still be reconciled if the durable
		// write failed. A database miss invalidates other local snapshots.
		if now.Before(a.expires) && (!missing || a.needsReconciliation()) {
			return a
		}
	}
	return learnedAnswer{}
}

// hashAnswers is answer for many torrent-level keys (no file) at once: one
// database read per chunk of hashes instead of one per hash, with the same
// fallback to this node's memory. Hashes with no answer are absent.
func (p *accountPacer) hashAnswers(ctx context.Context, hashes []string, now time.Time) map[string]learnedAnswer {
	out := map[string]learnedAnswer{}
	var keys []string
	for _, hash := range hashes {
		if hash = strings.ToLower(hash); hash != "" && len(hash) <= 128 {
			keys = append(keys, hash)
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	read := map[string]bool{} // hashes the database answered for, row or not
	if p.answers != nil && p.answers.db != nil {
		for chunk := range store.Chunks(keys, 500) {
			args := make([]any, 0, len(chunk)+2)
			args = append(args, p.identity, now.Unix())
			for _, hash := range chunk {
				args = append(args, hash)
			}
			rows, err := p.answers.db.QueryContext(ctx, `SELECT info_hash,verdict,torrent_id,files,expires_at,retry_after FROM debrid_answers
WHERE account=? AND file_key='' AND expires_at>? AND info_hash IN (`+store.Placeholders(len(chunk))+`)`, args...)
			if err != nil {
				break
			}
			for rows.Next() {
				var hash, files string
				var a learnedAnswer
				var at int64
				if rows.Scan(&hash, &a.verdict, &a.torrentID, &files, &at, &a.retryAfter) != nil {
					continue
				}
				a.expires = time.Unix(at, 0)
				a.files = p.readAnswerFiles(answerKey{hash: hash}, files)
				out[hash] = a
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				break
			}
			for _, hash := range chunk {
				read[hash] = true
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.learned == nil {
		return out
	}
	for _, hash := range keys {
		if _, ok := out[hash]; ok {
			continue
		}
		// As in answer: a database miss invalidates other local snapshots.
		if a, _ := p.learned.Get(answerKey{hash: hash}); a.verdict != "" && now.Before(a.expires) && (!read[hash] || a.needsReconciliation()) {
			out[hash] = a
		}
	}
	return out
}

const answerFileFillPrefix = "pending:"

func (p *accountPacer) readAnswerFiles(key answerKey, raw string) []answerFile {
	if strings.HasPrefix(raw, answerFileFillPrefix) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.learned != nil {
			if a, ok := p.learned.Peek(key); ok && a.fileFill == raw {
				return a.files
			}
		}
		return nil
	}
	var files []answerFile
	_ = json.Unmarshal([]byte(raw), &files)
	return files
}

func (p *accountPacer) writeAnswer(ctx context.Context, key answerKey, a learnedAnswer, now time.Time) {
	key.hash = strings.ToLower(key.hash)
	if key.hash == "" || len(key.hash) > 128 {
		return
	}
	credential, _ := ctx.Value(providerResponseCredentialKey{}).(string)
	if providerCredentialEcho(credential, a.torrentID) || slices.ContainsFunc(a.files, func(f answerFile) bool {
		return providerCredentialEcho(credential, f.ID) || providerCredentialEcho(credential, f.Path)
	}) {
		return
	}
	switch a.verdict {
	case answerCached:
		a.expires = now.Add(24 * time.Hour)
	case answerCold, answerTooLarge, answerPending:
		a.expires = now.Add(answerHoldTTL)
	case answerReconcile, answerReconcileWait:
		if a.expires.IsZero() {
			a.expires = now.Add(answerHoldTTL)
		}
	case answerBlockedHash, answerBlockedFile:
		a.expires = now.Add(7 * 24 * time.Hour)
	}
	files, _ := json.Marshal(a.files)
	if len(files) > answerFilesLimit {
		a.files, files = nil, []byte("null")
	}
	stored := string(files)
	// Commit provider ownership and reconciliation with a small row.
	// The list is useful for reusing a pack, so keep it in memory while
	// the background writer fills the same revision on disk.
	if len(files) > 4<<10 && p.answers != nil && p.answers.queueFiles != nil &&
		(core.IsPlaybackDelivery(ctx) || core.ExplicitPlay(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposePlayback) {
		a.fileFill = answerFileFillPrefix + rand.Text()
		stored = a.fileFill
	}
	timeout := 2 * time.Second
	cancelledPending := a.verdict == answerPending && ctx.Err() != nil
	if cancelledPending {
		// The provider acknowledged the item before cancellation. Keep the
		// account and hash ownership checks live while recording its ID.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
	}
	if !clusterGuard(ctx).current(ctx) {
		return
	}
	owner, _ := ctx.Value(hashOwnerKey{}).(*hashOwner)
	p.mu.Lock()
	if owner != nil && owner.cancelKeep != nil && p.acquiring[owner.hash] != owner {
		p.mu.Unlock()
		return
	}
	// A Real-Debrid transport failure also writes a reconciliation answer.
	// Do not let its ordinary six-hour lifetime outlast this Keep send.
	if owner != nil && owner.cancelKeep != nil && a.needsReconciliation() {
		if sent, ok := p.keepSends[owner.hash]; ok && a.expires.After(sent.Add(keepSendWindow)) {
			a.expires = sent.Add(keepSendWindow)
		}
	}
	p.cacheAnswerLocked(key, a, now)
	p.mu.Unlock()
	if p.answers == nil || p.answers.db == nil {
		return
	}
	if a.verdict == answerCached && store.DialectOf(p.answers.db) == store.SQLite {
		timeout = 250 * time.Millisecond
	}
	if !cancelledPending {
		if owner == nil || owner.cancelKeep == nil {
			ctx = context.WithoutCancel(ctx)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if p.persistAnswer(ctx, p.answers.db, key, a, stored) == nil && a.fileFill != "" {
		p.answers.queueFiles(answerFileWrite{
			account: p.identity, key: key, expected: a.fileFill, files: string(files),
		})
	}
}

func (p *accountPacer) cacheAnswerLocked(key answerKey, a learnedAnswer, now time.Time) {
	if p.learned == nil {
		p.learned = lru.New(lru.Options[answerKey, learnedAnswer]{MaxEntries: 256, MaxCost: 4 << 20, Cost: func(_ answerKey, a learnedAnswer) int64 {
			cost := 128
			for _, f := range a.files {
				cost += 64 + len(f.ID) + len(f.Path)
			}
			return int64(cost)
		}})
	}
	// A zero expiry is a tombstone until the bounded memory entry is evicted.
	if p.answers == nil || p.answers.db == nil {
		p.learned.RemoveFunc(func(_ answerKey, previous learnedAnswer) bool { return !now.Before(previous.expires) })
	}
	p.learned.Add(key, a)
}

func (p *accountPacer) persistAnswer(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, key answerKey, a learnedAnswer, files string) error {
	if a.verdict == "" {
		_, err := tx.ExecContext(ctx, `DELETE FROM debrid_answers WHERE account=? AND info_hash=? AND file_key=?`, p.identity, key.hash, key.file)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO debrid_answers(account,info_hash,file_key,verdict,torrent_id,files,expires_at,retry_after)
VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(account,info_hash,file_key) DO UPDATE SET
verdict=excluded.verdict,torrent_id=excluded.torrent_id,files=excluded.files,expires_at=excluded.expires_at,retry_after=excluded.retry_after`,
		p.identity, key.hash, key.file, a.verdict, a.torrentID, files, a.expires.Unix(), a.retryAfter)
	return err
}

func fileAnswerKey(hash, path string, size int64, id string) answerKey {
	identity := strings.TrimLeft(path, "/")
	if identity == "" {
		identity = id
	}
	digest := sha256.Sum256([]byte(identity + "\x00" + strconv.FormatInt(size, 10)))
	return answerKey{hash: hash, file: hex.EncodeToString(digest[:])}
}

// Allow a provider operation (45 seconds) and two one-minute list
// refreshes before retrying an ambiguous send. A miss does not renew it.
const keepSendWindow = 3 * time.Minute
const keepSendLimit = 256

// The caller holds p.mu. Never evict live evidence to admit a new add.
func (p *accountPacer) pruneKeepSends(now time.Time) {
	maps.DeleteFunc(p.keepSends, func(_ string, at time.Time) bool {
		return !now.Before(at.Add(keepSendWindow))
	})
}

type hashOwnerKey struct{}

// Ownership, including whether a send crossed the dispatch boundary, is
// protected by the pacer mutex. A late release only closes its own flight.
type hashOwner struct {
	p          *accountPacer
	hash       string
	done       chan struct{}
	cancelKeep context.CancelFunc
	parallel   int
	sent       bool
	addStatus  int
	noItem     bool
	// mayHoldItem: the add's answer may follow an item that exists
	// (Torrin's "job not complete"); keepAddRejected keeps the record.
	mayHoldItem bool
	sentAt      time.Time // when the send left (keepSends), under p.mu
}

// holds reports that o still owns its hash on the account.
func (o *hashOwner) holds() bool {
	o.p.mu.Lock()
	defer o.p.mu.Unlock()
	return o.p.acquiring[o.hash] == o
}

func (o *hashOwner) beginDispatch() error {
	o.p.mu.Lock()
	defer o.p.mu.Unlock()
	if o.p.acquiring[o.hash] != o {
		return core.ErrBudgetExhausted
	}
	if _, unresolved := o.p.keepSends[o.hash]; unresolved {
		return errKeepUnconfirmed
	}
	if o.cancelKeep != nil {
		if o.p.keepSends == nil {
			o.p.keepSends = make(map[string]time.Time)
		}
		now := o.p.clock()
		if len(o.p.keepSends) >= keepSendLimit {
			o.p.pruneKeepSends(now)
			if len(o.p.keepSends) >= keepSendLimit {
				return core.ErrBudgetExhausted
			}
		}
		o.p.keepSends[o.hash] = now
		o.sent = true
		o.sentAt = now
	}
	return nil
}

// A cancelled POST can still commit. A release or list miss cannot
// retire a send early.
func (o *hashOwner) confirmed() bool {
	o.p.mu.Lock()
	defer o.p.mu.Unlock()
	if o.p.acquiring[o.hash] != o {
		return false
	}
	delete(o.p.keepSends, o.hash)
	return true
}

func (o *hashOwner) reconcile(ctx context.Context, req *AcquireRequest) error {
	o.p.mu.Lock()
	since, sent := o.p.keepSends[o.hash]
	o.p.mu.Unlock()
	if !sent && (!clusterGuard(ctx).reconciling() || o.handedBack(ctx)) {
		return nil
	}
	// Debridge provisions on every stream request, even with a handle.
	// Premiumize may still serve an existing cache hit without a transfer.
	switch req.provider.(type) {
	case *debridge:
		return errKeepUnconfirmed
	case *premiumize:
		req.cachedOnlyBefore = req.CachedOnly
		req.CachedOnly = true
		req.reconcileTransfer = true
		return nil
	}
	if req.TorrentID == "" {
		var id string
		var err error
		switch provider := req.provider.(type) {
		case *realDebrid:
			if since.IsZero() {
				since = time.Unix(0, 0)
			}
			id, err = provider.reconcileAdd(ctx, o.hash, since)
		case *torBox:
			id, _, err = provider.findInMyList(ctx, o.hash)
		case interface {
			loadList(context.Context) (map[string]string, error)
		}:
			var items map[string]string
			items, err = provider.loadList(ctx)
			id = items[o.hash]
		default:
			if provider != nil {
				id, err = provider.Find(ctx, o.hash)
			}
		}
		if err != nil && !errors.Is(err, ErrUnsupported) && !errors.Is(err, core.ErrPreparing) && !errors.Is(err, errRDAddUnconfirmed) {
			return err
		}
		if id == "" || err != nil {
			if !sent && o.handedBack(ctx) {
				return nil // the send was withdrawn while the list was read
			}
			return errKeepUnconfirmed
		}
		req.TorrentID = id
	}
	return nil
}

// handedBack reports that the send this request took over to reconcile was
// withdrawn before it left: the other node handed the claim back as an
// ordinary one (withdrawSend), and this node holds no send of its own on
// the hash. The request then goes on as an ordinary acquisition. Only that
// proof counts; a list that cannot answer is no permission to add.
func (o *hashOwner) handedBack(ctx context.Context) bool {
	g := clusterGuard(ctx)
	if !g.reconciling() {
		return false
	}
	o.p.mu.Lock()
	_, sent := o.p.keepSends[o.hash]
	o.p.mu.Unlock()
	return !sent && g.unreconcile(ctx)
}

func (o *hashOwner) release() {
	o.p.mu.Lock()
	if o.parallel > 1 {
		o.parallel--
		o.p.mu.Unlock()
		return
	}
	if o.p.acquiring[o.hash] == o {
		delete(o.p.acquiring, o.hash)
	}
	close(o.done)
	o.p.mu.Unlock()
	if o.cancelKeep != nil {
		o.cancelKeep()
	}
}

func (p *accountPacer) lockHash(ctx context.Context, hash string) (context.Context, *hashOwner, error) {
	hash = strings.ToLower(hash)
	// These providers have independent foreground acquisitions. Count
	// them together so Keep yields until the last one leaves.
	parallel := (p.kind == config.DebridDebridge || p.kind == config.DebridTorrin) &&
		!yieldsToPlay(ctx) && !clusterGuard(ctx).reconciling()
	for {
		p.mu.Lock()
		if at, ok := p.keepSends[hash]; ok {
			// A newly won bare claim means another node settled the
			// previous send. A failed claim write gives no such proof.
			if g := clusterGuard(ctx); (g != nil && g.fresh) || !p.clock().Before(at.Add(keepSendWindow)) {
				delete(p.keepSends, hash)
			}
		}
		old := p.acquiring[hash]
		if parallel && old != nil && old.parallel > 0 {
			old.parallel++
			p.mu.Unlock()
			return context.WithValue(ctx, hashOwnerKey{}, old), old, nil
		}
		if old == nil || old.cancelKeep != nil && !yieldsToPlay(ctx) {
			if p.acquiring == nil {
				p.acquiring = make(map[string]*hashOwner)
			}
			o := &hashOwner{p: p, hash: hash, done: make(chan struct{})}
			if core.KeepWork(ctx) {
				ctx, o.cancelKeep = context.WithCancel(ctx)
			} else if _, pending := p.keepSends[hash]; parallel && !pending {
				o.parallel = 1
			}
			p.acquiring[hash] = o
			p.mu.Unlock()
			if old != nil {
				old.cancelKeep()
			}
			return context.WithValue(ctx, hashOwnerKey{}, o), o, nil
		}
		p.mu.Unlock()
		if yields(ctx, lane.SiteRemembered, kindClass(p.kind)) {
			return ctx, nil, errBackgroundUndecided
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				if err := p.cooldown(); err != nil {
					return ctx, nil, err
				}
			}
			return ctx, nil, ctx.Err()
		case <-old.done:
		}
	}
}

var errSelectionMismatch = fmt.Errorf("debrid: requested file is not selected in the account torrent: %w", core.ErrNotCached)

// acquireRemembered shares the mutation and learns solely from provider
// observations. File metadata here carries no provider links.
func (p *accountPacer) acquireRemembered(ctx context.Context, req AcquireRequest, now func() time.Time, acquire func(context.Context, AcquireRequest) (*Acquired, error)) (*Acquired, error) {
	return p.acquireUnderHash(ctx, req, func(ctx context.Context, req AcquireRequest) (*Acquired, error) {
		return p.acquireLocked(ctx, req, now, acquire)
	})
}

// Stream providers need the dispatch guard even when their
// results are not reusable as remembered torrent answers.
func (p *accountPacer) acquireUnderHash(ctx context.Context, req AcquireRequest, acquire func(context.Context, AcquireRequest) (*Acquired, error)) (*Acquired, error) {
	if req.InfoHash == "" {
		return acquire(ctx, req)
	}
	ctx, owner, err := p.lockHash(ctx, req.InfoHash)
	if err != nil {
		return nil, err
	}
	defer owner.release()
	if err := owner.reconcile(ctx, &req); err != nil {
		return nil, err
	}
	got, err := acquire(ctx, req)
	keepNoteResult(ctx, got, err) // before a takeover below drops it
	if owner.cancelKeep != nil {
		p.mu.Lock()
		stale := p.acquiring[owner.hash] != owner
		p.mu.Unlock()
		if stale || !clusterGuard(ctx).current(ctx) {
			// Preserve evidence for a dispatched add before returning a wait.
			req.claims.settle(got, err)
			return nil, core.ErrBudgetExhausted
		}
	}
	// Premiumize's reconciling cache hit serves this Play from the cache; it
	// says nothing about Keep's unanswered transfer, which stays held.
	if (err == nil || owner.noItem) && !req.reconcileTransfer && owner.confirmed() {
		if g := clusterGuard(ctx); g != nil {
			g.settled = true
		}
	}
	return got, err
}

// Only a refusal from provisioning itself proves non-creation. A transport
// error or rate limit (including a 503 with Retry-After) is inconclusive.
func keepAddRejected(ctx context.Context, err error) {
	o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner)
	if o == nil || !o.sent || err == nil {
		return
	}
	// Some providers encode refusals in successful HTTP responses.
	// Never trust a refusal-looking body from an ambiguous server error.
	if (o.addStatus/100 != 2 && o.addStatus/100 != 4) || o.addStatus == 408 || o.addStatus == http.StatusTooManyRequests ||
		errors.Is(err, ErrTransport) || errors.Is(err, ErrRateLimited) || errors.Is(err, errDuplicateTorrent) || o.mayHoldItem {
		// Unanswered, throttled, or an answer that may follow an item that
		// exists (a duplicate, Torrin's "job not complete"): the send stays
		// unknown. Only Keep's sends carry this record; Play is unchanged.
		return
	}
	if o.addStatus/100 == 4 {
		// The provider answered and rejected the add: a refused Keep add
		// cannot hold Play, so its send evidence clears at once, whatever
		// the error's class (Debridge's unexpected codes included).
		o.noItem = true
		keepNoteNoItem(ctx)
		return
	}
	o.noItem = errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrDownloadLimit) ||
		errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, ErrBlocked) ||
		errors.Is(err, ErrAuth) || errors.Is(err, errRDAddPaused)
	if o.noItem {
		keepNoteNoItem(ctx) // the receipt's "rejected"
	}
}

// keepAddMayHoldItem marks the send's answer in ctx as one that may follow
// an item that exists, so it never clears the send's record.
func keepAddMayHoldItem(ctx context.Context) {
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil && o.sent {
		o.mayHoldItem = true
	}
}

// keepPluginAnswered is keepAddRejected for a plugin provider's add, which
// carries no provider status: a refusal error from the provider (an add
// refused, a torrent blocked or too large) is definitive and clears the
// send's evidence, as an explicit "not added" answer already does
// (ClaimAnswered). The HTTP plugin contract has no refusal answer (its 409
// is "not cached" and does not say whether an upstream add was made), so
// today only a provider registered in Go can return one; any other plugin
// error stays unknown and holds the hash for the window.
func keepPluginAnswered(ctx context.Context, err error) {
	o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner)
	if o != nil && o.sent && keepRefused(err) {
		o.noItem = true
	}
}

func (p *accountPacer) acquireLocked(ctx context.Context, req AcquireRequest, now func() time.Time, acquire func(context.Context, AcquireRequest) (*Acquired, error)) (*Acquired, error) {
	key := answerKey{hash: req.InfoHash}
	a := p.answer(ctx, key, now())
	if err := a.refusal(); err != nil && (a.verdict != answerCold || req.CachedOnly && req.TorrentID == "") {
		p.noteRemembered()
		keepNoteAnswer(ctx, err) // answered from memory: a Keep refusal from here on
		return nil, err
	}
	if a.torrentID != "" && req.TorrentID == "" {
		req.TorrentID = a.torrentID
		p.noteRemembered()
	}
	req.rememberedFiles = a.files
	choose := req.Choose
	var files []answerFile
	var chosen File
	req.Choose = func(raw []File) (File, error) {
		files = answerFiles(raw)
		f, err := choose(raw)
		chosen = f
		if err == nil && p.answer(ctx, fileAnswerKey(req.InfoHash, f.Path, f.Size, f.ID), now()).verdict == answerBlockedFile {
			p.noteRemembered()
			return File{}, ErrBlockedFile
		}
		return f, err
	}
	req.selectedFiles = func(raw []File) { files = answerFiles(raw) }
	got, err := acquire(ctx, req)
	credential, _ := ctx.Value(providerResponseCredentialKey{}).(string)
	if got != nil && providerCredentialEcho(credential, got.TorrentID) ||
		providerCredentialEcho(credential, pendingTorrent(err)) {
		return nil, errProviderCredentialEcho
	}
	keepNoteAnswer(ctx, err) // as the provider answered, before the rewrites below
	var untracked *untrackedPending
	_, queued := pendingQueue(err)
	switch {
	case err == nil:
		// Keep freshly confirmed identical maps without taking a write
		// lock on every episode; revalidation extends them near expiry.
		at := now()
		if a.verdict != answerCached || a.torrentID != got.TorrentID || !slices.Equal(a.files, files) || a.expires.Sub(at) <= time.Hour {
			p.writeAnswer(ctx, key, learnedAnswer{verdict: answerCached, torrentID: got.TorrentID, files: files}, at)
		}
	case keepRefusedHere(ctx, err):
		// A Keep refusal is remembered by Keep alone (keep_refusals.go).
	case errors.Is(err, ErrBlockedFile) && chosen.ID != "":
		file := fileAnswerKey(req.InfoHash, chosen.Path, chosen.Size, chosen.ID)
		if p.answer(ctx, file, now()).verdict != answerBlockedFile {
			p.writeAnswer(ctx, file, learnedAnswer{verdict: answerBlockedFile}, now())
		}
	case errors.Is(err, errAddNameSkipped):
		// Real-Debrid was not asked: nothing is learned about the hash.
	case errors.Is(err, errRDAddBlockedRecorded):
		err = ErrBlockedHash // Recorded with the add pacing update.
	case errors.Is(err, ErrBlockedHash) || errors.Is(err, ErrBlocked) && !errors.Is(err, ErrBlockedFile):
		err = ErrBlockedHash
		p.writeAnswer(ctx, key, learnedAnswer{verdict: answerBlockedHash}, now())
	case errors.Is(err, ErrTooLarge):
		p.writeAnswer(ctx, key, learnedAnswer{verdict: answerTooLarge}, now())
	case pendingTorrent(err) != "":
		p.writeAnswer(ctx, key, learnedAnswer{verdict: answerPending, torrentID: pendingTorrent(err)}, now())
	case !queued && !errors.As(err, &untracked) && errors.Is(err, core.ErrNotCached) && req.TorrentID == "" && !refusal(err) && !errors.Is(err, errSelectionMismatch) && !errors.Is(err, core.ErrDownloadLimit):
		p.writeAnswer(ctx, key, learnedAnswer{verdict: answerCold}, now())
	case errors.Is(err, ErrGone) && req.TorrentID != "" && req.TorrentID == a.torrentID:
		p.writeAnswer(ctx, key, learnedAnswer{}, now())
	}
	return got, err
}

func answerFiles(raw []File) []answerFile {
	files := make([]answerFile, 0, len(raw))
	for _, f := range raw {
		id := f.ID
		if id == f.Link || strings.Contains(id, "://") {
			id = "" // AllDebrid identifies files by a provider-side URL.
		}
		files = append(files, answerFile{ID: id, Path: f.Path, Size: f.Size, Selected: f.selected})
	}
	return files
}

// selectedPack is the ready selection observed in the last account info
// response. Pack matching needs only identities and never unlocks a link.
func (p *accountPacer) selectedPack(ctx context.Context, hash string) []File {
	now := p.now()
	a := p.answer(ctx, answerKey{hash: hash}, now)
	if a.verdict != answerCached || len(a.files) == 0 {
		return nil
	}
	blocked := make(map[string]bool)
	if p.answers != nil && p.answers.db != nil {
		rows, err := p.answers.db.QueryContext(ctx, `SELECT file_key FROM debrid_answers
WHERE account=? AND info_hash=? AND verdict=? AND expires_at>?`, p.identity, hash, answerBlockedFile, now.Unix())
		if err != nil {
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var file string
			if err := rows.Scan(&file); err != nil {
				return nil
			}
			blocked[file] = true
		}
		if rows.Err() != nil {
			return nil
		}
	} else {
		p.mu.Lock()
		if p.learned != nil {
			for key, answer := range p.learned.All() {
				if key.hash == hash && answer.verdict == answerBlockedFile && now.Before(answer.expires) {
					blocked[key.file] = true
				}
			}
		}
		p.mu.Unlock()
	}

	files := make([]File, 0, len(a.files))
	for _, f := range a.files {
		if f.Selected && !blocked[fileAnswerKey(hash, f.Path, f.Size, f.ID).file] {
			files = append(files, File{ID: f.ID, Path: f.Path, Size: f.Size, selected: true})
		}
	}
	return files
}

func (p *accountPacer) linkRemembered(ctx context.Context, h Handle, now func() time.Time, link func(context.Context, Handle) (DirectLink, error)) (DirectLink, error) {
	key := fileAnswerKey(h.InfoHash, h.Path, h.Size, h.FileID)
	if p.answer(ctx, answerKey{hash: h.InfoHash}, now()).verdict == answerBlockedHash {
		p.noteRemembered()
		keepNoteAnswer(ctx, ErrBlockedHash)
		return DirectLink{}, ErrBlockedHash
	}
	if p.answer(ctx, key, now()).verdict == answerBlockedFile {
		p.noteRemembered()
		keepNoteAnswer(ctx, ErrBlockedFile)
		return DirectLink{}, ErrBlockedFile
	}
	result, err := link(ctx, h)
	keepNoteAnswer(ctx, err)
	switch {
	case keepRefusedHere(ctx, err):
		// Remembered by Keep alone.
	case errors.Is(err, ErrBlockedHash):
		p.writeAnswer(ctx, answerKey{hash: h.InfoHash}, learnedAnswer{verdict: answerBlockedHash}, now())
	case errors.Is(err, ErrBlocked):
		p.writeAnswer(ctx, key, learnedAnswer{verdict: answerBlockedFile}, now())
		err = ErrBlockedFile
	}
	return result, err
}
