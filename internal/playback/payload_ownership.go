package playback

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

const payloadNamespace = "playback-source"
const payloadWitnessSlots = 128
const payloadRecoveryBatch = 40
const payloadPerScope = 256
const payloadPerShard = 4096

// Unknown Close/commit responsibility must survive dropping the Manager itself.
// Only confirmed retirement releases these process roots; OS death releases locks.
var heldPayloadWitnesses sync.Map

var errPayloadCommitUnknown = errors.New("playback: payload ownership commit outcome unknown")

// errPayloadRetained means this source ref is gone, but a non-source holder
// still has the only durable row. The source lifetime stays pending until
// that row is deleted. Another source-open ref is not this case: it carries
// its own lifetime.
var errPayloadRetained = errors.New("playback: payload owner remains with a non-source holder")

var errPayloadWitnessCapacity = errors.New("playback: all 128 payload ownership witness slots are held or unreconciled")
var errPayloadFilesystem = errors.New("playback: payload ownership requires the filesystem checked at startup")

type payloadAnchor struct {
	owner       payloadOwner
	refs        int
	sourceRefs  int // source-open refs; a resume share does not count
	purpose     string
	retiring    bool
	reservation *payloadReservation
	// afterGone runs once the durable row is deleted. The last source ref
	// registers here when a resume holder still shares the row. goneIDs are
	// the releasedAfter keys for those callbacks so shutdown still sees them.
	afterGone []func()
	goneIDs   []string
}

type payloadPark struct {
	owner payloadOwner
	timer *time.Timer
}

type payloadStore struct {
	asyncReservations        bool
	reservations             map[*payloadAnchor]*payloadReservation // protected by mu
	reservationRunning       bool
	anchorScopes             map[payloadScope]int // protected by gate
	recoveryDone             chan struct{}
	recoveryCancel           context.CancelFunc
	gate                     chan struct{}
	anchors                  map[string]*payloadAnchor
	parks                    map[string]*payloadPark
	retired                  map[string]payloadOwner
	releasedAfter            map[string]func()
	releaseDone              chan struct{}
	releaseRunning           bool
	releaseStop              chan struct{}
	releaseRetryTimer        func() (<-chan time.Time, func())
	db                       *sql.DB
	dir, domain, incarnation string
	file                     *os.File
	mu                       sync.Mutex
	active                   int
	closing                  bool
	draining                 bool
	cursor                   int
	// localMarked counts deletion markers this incarnation has written
	// (counted before their commit, so an unknown outcome counts too);
	// localSettled is the count a retry pass last found nothing owed at.
	// Only this process writes markers for its own incarnation, so while
	// they match the retry has nothing to read.
	localMarked, localSettled atomic.Uint64
	afterOwnerCommit          func() error
	afterRemove               func() error
	afterRetireCommit         func() error

	// fs is the data folder's filesystem as judged at open; fsKind is its
	// cheap identity. degraded is why crash recovery runs in safe mode,
	// "" when witness locks prove death. beatStop ends the safe-mode lease.
	fs       PayloadFilesystem
	fsKind   string
	degraded string
	beatStop chan struct{}
}
type payloadOwnerState struct {
	id       string
	anchor   *payloadAnchor
	purpose  string
	mu       sync.Mutex
	released bool
	notified atomic.Bool
}

type payloadOwner struct {
	state                     *payloadOwnerState
	header                    capability.Header
	domain, incarnation, hash string
}

func validPayloadID(v string) bool {
	if len(v) != 64 {
		return false
	}
	for _, c := range v {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}
func verifyWitnessFile(f *os.File) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	path, err := os.Lstat(f.Name())
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !path.Mode().IsRegular() || !os.SameFile(opened, path) {
		return core.ErrNotAvailable
	}
	return nil
}
func writeWitness(f *os.File, value string) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt([]byte(value), 0); err != nil {
		return err
	}
	return f.Sync()
}
func readWitness(f *os.File) (string, error) {
	b, err := io.ReadAll(io.NewSectionReader(f, 0, 256))
	if err != nil {
		return "", err
	}
	return string(b), nil
}
func openPayloadStore(ctx context.Context, db *sql.DB, dir string) (*payloadStore, error) {
	info, err := inspectPayloadFilesystem(dir)
	if err != nil {
		return nil, err
	}
	degraded := payloadTrust(info.Class, func() error { return datafs.Probe(dir) })
	p := &payloadStore{gate: make(chan struct{}, 1), anchors: make(map[string]*payloadAnchor), parks: map[string]*payloadPark{}, releaseStop: make(chan struct{}), db: db, dir: dir, incarnation: randomID(32), fsKind: info.Kind, degraded: degraded}
	if degraded == "" {
		// Keep the durable protocol when readers cannot proceed alongside a
		// writer, or this filesystem cannot prove lock ownership.
		p.asyncReservations, err = store.SQLiteWAL(ctx, db)
		if err != nil {
			return nil, err
		}
	}
	locks := filepath.Join(dir, ".owners")
	if err := os.MkdirAll(locks, 0700); err != nil {
		return nil, err
	}
	domainFile, err := os.OpenFile(filepath.Join(dir, ".domain"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer domainFile.Close()
	if err := p.lockWitness(domainFile); err != nil {
		return nil, fmt.Errorf("playback: payload domain lock: %w", err)
	}
	if err := p.checkWitness(domainFile); err != nil {
		return nil, err
	}
	domain, err := readWitness(domainFile)
	if err != nil {
		return nil, err
	}
	if domain == "" {
		domain = randomID(32)
		if err := writeWitness(domainFile, domain); err != nil {
			return nil, err
		}
	}
	if !validPayloadID(domain) {
		return nil, errors.New("playback: invalid payload domain witness")
	}
	// The domain lock only serializes identity creation, not backend lifetimes.
	domainFile.Close()
	p.domain = domain
	recovery := 0
	for slot := 0; slot < payloadWitnessSlots; slot++ {
		f, err := os.OpenFile(filepath.Join(locks, fmt.Sprintf("%03d.lock", slot)), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err := p.lockWitness(f); err != nil {
			f.Close()
			continue
		}
		if err := p.checkWitness(f); err != nil {
			f.Close()
			continue
		}
		value, err := readWitness(f)
		if err != nil {
			f.Close()
			continue
		}
		if value != "" {
			parts := strings.Split(value, "\n")
			if len(parts) != 2 || parts[0] != domain || !validPayloadID(parts[1]) {
				f.Close()
				continue
			}
			if recovery >= 4 || !p.leaseExpired(f, parts[1]) {
				f.Close()
				continue
			}
			recovery++
			clear, err := p.recoverIncarnation(ctx, parts[1], f)
			if err != nil {
				f.Close()
				return nil, err
			}
			if !clear {
				f.Close()
				continue
			}
		}
		// Any registry whose witness is absent/mismatched remains protected.
		var occupied int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM playback_payload_incarnations WHERE domain=? AND witness_slot=?`, domain, slot).Scan(&occupied); err != nil {
			f.Close()
			return nil, err
		}
		if occupied != 0 {
			f.Close()
			continue
		}
		if err := writeWitness(f, domain+"\n"+p.incarnation); err != nil {
			f.Close()
			return nil, err
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO playback_payload_incarnations(domain,incarnation,witness_slot) VALUES(?,?,?)`, domain, p.incarnation, slot); err != nil {
			f.Close()
			return nil, err
		}
		p.file = f
		heldPayloadWitnesses.Store(p.incarnation, p)
		p.fs = newPayloadFilesystem(info, degraded)
		if degraded != "" {
			p.beatStop = make(chan struct{})
			go p.beat(f.Name(), p.beatStop)
		}
		return p, nil
	}
	return nil, errPayloadWitnessCapacity
}

// drainBackground lets queued releases finish and joins any canceled recovery
// before close decides whether the witness still protects a live owner.
func (p *payloadStore) drainBackground(ctx context.Context) {
	p.beginDrain()
	p.mu.Lock()
	if p.recoveryCancel != nil {
		p.recoveryCancel()
	}
	recovery, releases := p.recoveryDone, p.releaseDone
	p.mu.Unlock()
	for _, done := range []chan struct{}{recovery, releases} {
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (p *payloadStore) beginDrain() {
	p.mu.Lock()
	p.draining = true
	parks := p.parks
	p.parks = map[string]*payloadPark{}
	p.mu.Unlock()
	for _, park := range parks {
		if park.timer != nil {
			park.timer.Stop()
		}
		p.releaseOrQueue(park.owner)
	}
}

func (p *payloadStore) close() {
	p.beginDrain()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closing {
		if p.recoveryCancel != nil {
			p.recoveryCancel()
		}
		p.closing = true
		close(p.releaseStop)
	}
	if p.active == 0 {
		p.dropWitnessLocked()
	}
}
func (p *payloadStore) begin() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing || p.file == nil || p.active >= 4096 {
		return core.ErrNotAvailable
	}
	p.active++
	return nil
}
func (p *payloadStore) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active--
	if p.closing && p.active == 0 {
		p.dropWitnessLocked()
	}
}
func payloadLock(ctx context.Context, db *sql.DB, tx *sql.Tx, domain, hash string) error {
	return store.LockKey(ctx, store.DialectOf(db), tx, "playback:payload:"+domain+":"+hash)
}

// reserve claims a local reference before opening a source. A resume writer
// waits for the durable claim before creating or replacing a payload file.
func (p *payloadStore) reserve(ctx context.Context, user int64, surface, device, lifetime, hash, purpose string) (payloadOwner, error) {
	if user <= 0 || !validPayloadID(hash) || lifetime == "" || purpose == "" || len(surface) > 128 || len(device) > 512 {
		return payloadOwner{}, core.ErrNotAvailable
	}
	if surface == "" {
		surface = "plex" // Historical persisted identity of an unscoped source lifetime.
	}
	if !p.asyncReservations {
		if _, bounded := ctx.Deadline(); purpose != "source-open" || !bounded {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
		}
	}
	h := capability.Header{HeaderScope: capability.HeaderScope{Namespace: payloadNamespace, ViewerID: user, Surface: surface, DeviceID: device}, Digest: randomID(32), ExpiresMillis: time.Now().Add(time.Hour).UnixMilli()}
	owner, err := p.reserveAnchor(ctx, payloadOwner{header: h, domain: p.domain, incarnation: p.incarnation, hash: hash}, lifetime, purpose)
	if err != nil {
		return payloadOwner{}, err
	}
	if pending := owner.state.anchor.reservation; pending != nil && purpose == "resume-write" {
		select {
		case <-pending.done:
		case <-p.releaseStop:
			err = core.ErrNotAvailable
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err != nil {
			p.queueRelease(owner)
			return payloadOwner{}, err
		}
	}
	return owner, nil
}

func (p *payloadStore) reserveAnchor(ctx context.Context, owner payloadOwner, lifetime, purpose string) (payloadOwner, error) {
	if err := p.enter(ctx); err != nil {
		return payloadOwner{}, err
	}
	defer p.leave()
	if err := p.begin(); err != nil {
		return payloadOwner{}, err
	}
	keep := false
	defer func() {
		if !keep {
			p.finish()
		}
	}()
	if err := p.verifyProof(p.file, p.incarnation); err != nil {
		return payloadOwner{}, err
	}
	if anchor := p.anchors[owner.hash]; anchor != nil {
		if !anchor.retiring {
			anchor.refs++
			if purpose == "source-open" {
				anchor.sourceRefs++
			}
			ref := anchor.owner
			ref.state = &payloadOwnerState{id: randomID(32), anchor: anchor, purpose: purpose}
			keep = true
			return ref, nil
		}
		if !p.asyncReservations {
			return payloadOwner{}, core.ErrNotAvailable
		}
	}

	anchor := &payloadAnchor{owner: owner, refs: 1, purpose: purpose}
	if p.asyncReservations {
		if err := p.enqueueReservation(anchor, lifetime); err != nil {
			return payloadOwner{}, err
		}
	} else if err := p.persistReservation(ctx, owner, lifetime, purpose); err != nil {
		keep = errors.Is(err, errPayloadCommitUnknown)
		return payloadOwner{}, err
	}
	if purpose == "source-open" {
		anchor.sourceRefs = 1
	}
	owner.state = &payloadOwnerState{id: randomID(32), anchor: anchor, purpose: purpose}
	p.anchors[owner.hash] = anchor
	keep = true
	return owner, nil
}

func (p *payloadStore) persistReservation(ctx context.Context, o payloadOwner, lifetime, purpose string) error {
	h := o.header
	h.ExpiresMillis = time.Now().Add(time.Hour).UnixMilli()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if p.asyncReservations {
		// A retry after an uncertain commit uses the same digest. The owner
		// row proves its header and claim committed in the same transaction.
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM playback_payload_owners WHERE namespace=? AND digest=? AND domain=? AND incarnation=?`, payloadNamespace, h.Digest, o.domain, o.incarnation).Scan(&exists)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if err := tagPayloadCapacity(capability.AdmitHeadersInTx(ctx, p.db, tx, []capability.Header{h}, capability.Limits{PerScope: payloadPerScope, PerShard: payloadPerShard})); err != nil {
		return err
	}
	if err := payloadLock(ctx, p.db, tx, o.domain, o.hash); err != nil {
		return err
	}
	if p.asyncReservations {
		// The queued reservation still holds the shared file lock. It can
		// cancel a deletion that has yet to acquire the exclusive lock.
		if _, err := tx.ExecContext(ctx, `DELETE FROM playback_payload_deleting WHERE domain=? AND payload_hash=?`, o.domain, o.hash); err != nil {
			return err
		}
	} else {
		var deleting int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM playback_payload_deleting WHERE domain=? AND payload_hash=?`, o.domain, o.hash).Scan(&deleting); err != nil {
			return err
		}
		if deleting != 0 {
			return core.ErrNotAvailable
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO playback_payload_owners(namespace,digest,viewer_id,surface,device_id,domain,incarnation,source_lifetime,payload_hash,purpose) VALUES(?,?,?,?,?,?,?,?,?,?)`, payloadNamespace, h.Digest, h.ViewerID, h.Surface, h.DeviceID, o.domain, o.incarnation, lifetime, o.hash, purpose); err != nil {
		return err
	}
	claimed, err := capability.ClaimHeaderInTx(ctx, p.db, tx, h, capability.RetirementOwnerClaim, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if !claimed {
		return core.ErrNotAvailable
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: %w", errPayloadCommitUnknown, err)
	}
	if p.afterOwnerCommit != nil {
		if err := p.afterOwnerCommit(); err != nil {
			return fmt.Errorf("%w: %w", errPayloadCommitUnknown, err)
		}
	}
	return nil
}

// share adds an in-memory ref to a live anchor. The caller must release it.
// It does not commit. A retiring or unknown hash is not shared.
func (p *payloadStore) share(ctx context.Context, hash string) (payloadOwner, bool) {
	if err := p.enter(ctx); err != nil {
		return payloadOwner{}, false
	}
	defer p.leave()
	if err := p.begin(); err != nil {
		return payloadOwner{}, false
	}
	anchor := p.anchors[hash]
	if anchor == nil || anchor.retiring {
		p.finish()
		return payloadOwner{}, false
	}
	anchor.refs++
	if anchor.purpose == "source-open" {
		anchor.sourceRefs++
	}
	ref := anchor.owner
	ref.state = &payloadOwnerState{id: randomID(32), anchor: anchor, purpose: anchor.purpose}
	return ref, true
}

// releaseSourceLater is releaseLater for a source lifetime. A resume holder
// sharing the row does not settle that lifetime; onGone runs when the row
// is actually deleted.
func (p *payloadStore) releaseSourceLater(ctx context.Context, o payloadOwner, delay time.Duration, onGone func()) error {
	return p.releaseOwnedLater(ctx, o, delay, true, onGone)
}

func (p *payloadStore) releaseOwnedLater(ctx context.Context, o payloadOwner, delay time.Duration, forSource bool, onGone func()) error {
	if delay <= 0 || o.state == nil {
		return p.releaseOwned(ctx, o, forSource, onGone, forSource)
	}
	hold, ok := p.share(ctx, o.hash)
	if !ok {
		return p.releaseOwned(ctx, o, forSource, onGone, forSource)
	}
	if err := p.releaseOwned(ctx, o, forSource, onGone, forSource); err != nil {
		p.releaseOrQueue(hold)
		return err
	}
	park := &payloadPark{owner: hold}
	p.mu.Lock()
	if p.closing || p.draining {
		p.mu.Unlock()
		return p.release(context.Background(), hold)
	}
	p.parks[hold.state.id] = park
	park.timer = time.AfterFunc(delay, func() {
		p.mu.Lock()
		current := p.parks[hold.state.id]
		if current != park {
			p.mu.Unlock()
			return
		}
		delete(p.parks, hold.state.id)
		p.mu.Unlock()
		p.releaseOrQueue(hold)
	})
	p.mu.Unlock()
	return nil
}

// releaseOrQueue drops a grace hold. A failed release (a database timeout
// under load) goes to the retry queue: dropped, it would leave the payload
// retiring and refuse every later open of that release until restart (#262).
func (p *payloadStore) releaseOrQueue(hold payloadOwner) {
	if err := p.release(context.Background(), hold); err != nil {
		p.queueRelease(hold)
	}
}
func dropPayloadOwner(ctx context.Context, db *sql.DB, tx *sql.Tx, o payloadOwner) (string, error) {
	if err := capability.LockHeaderScopeInTx(ctx, db, tx, o.header.HeaderScope); err != nil {
		return "", err
	}
	if err := store.LockKey(ctx, store.DialectOf(db), tx, "playback:payload-delete-admission"); err != nil {
		return "", err
	}
	if err := payloadLock(ctx, db, tx, o.domain, o.hash); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM playback_payload_owners WHERE namespace=? AND digest=? AND domain=? AND incarnation=?`, payloadNamespace, o.header.Digest, o.domain, o.incarnation); err != nil {
		return "", err
	}
	if err := capability.DropHeadersInTx(ctx, tx, o.header.HeaderScope, []string{o.header.Digest}); err != nil {
		return "", err
	}
	return markPayloadDeletingTx(ctx, tx, o.domain, o.hash, o.incarnation)
}

func markPayloadDeletingTx(ctx context.Context, tx *sql.Tx, domain, hash, incarnation string) (string, error) {
	var owners, refs int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM playback_payload_owners WHERE domain=? AND payload_hash=?`, domain, hash).Scan(&owners); err != nil {
		return "", err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM playback_resume WHERE nzb_hash=?`, hash).Scan(&refs); err != nil {
		return "", err
	}
	if owners != 0 || refs != 0 {
		return "", nil
	}
	var marker, who string
	err := tx.QueryRowContext(ctx, `SELECT digest,incarnation FROM playback_payload_deleting WHERE domain=? AND payload_hash=?`, domain, hash).Scan(&marker, &who)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil {
		if who != incarnation {
			return "", nil
		}
		return marker, nil
	}
	var global, scoped int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN domain=? THEN 1 ELSE 0 END),0) FROM playback_payload_deleting`, domain).Scan(&global, &scoped); err != nil {
		return "", err
	}
	if global >= 8192 || scoped >= 256 {
		return "", core.ErrNotAvailable
	}
	marker = randomID(32)
	if _, err := tx.ExecContext(ctx, `INSERT INTO playback_payload_deleting(domain,payload_hash,digest,incarnation) VALUES(?,?,?,?)`, domain, hash, marker, incarnation); err != nil {
		return "", err
	}
	return marker, nil
}

func (p *payloadStore) release(ctx context.Context, o payloadOwner) error {
	return p.releaseOwned(ctx, o, false, nil, false)
}

func (p *payloadStore) releaseOwned(ctx context.Context, o payloadOwner, forSource bool, onGone func(), deferWrite bool) error {
	if o.state == nil {
		return core.ErrNotAvailable
	}
	o.state.mu.Lock()
	defer o.state.mu.Unlock()
	if o.state.released {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var notify []func()
	defer func() {
		for _, fn := range notify {
			fn()
		}
	}()
	if err := p.enter(ctx); err != nil {
		return err
	}
	defer p.leave()
	anchor := o.state.anchor
	if anchor == nil || (!anchor.retiring && p.anchors[o.hash] != anchor) {
		return core.ErrNotAvailable
	}
	if anchor.refs > 1 {
		anchor.refs--
		if o.state.purpose == "source-open" && anchor.sourceRefs > 0 {
			anchor.sourceRefs--
		}
		o.state.released = true
		p.finish()
		// A resume (or read) share is not another source lifetime. Dropping
		// the last source ref must not report the row deleted. PostgreSQL
		// lets that share land before RetireSource; SQLite's single writer
		// usually lets the delete run first. Both have to wait for the row.
		if forSource && o.state.purpose == "source-open" && anchor.sourceRefs == 0 {
			if onGone != nil {
				anchor.afterGone = append(anchor.afterGone, onGone)
				anchor.goneIDs = append(anchor.goneIDs, o.state.id)
				p.mu.Lock()
				if p.releasedAfter == nil {
					p.releasedAfter = map[string]func(){}
				}
				p.releasedAfter[o.state.id] = onGone
				p.mu.Unlock()
			}
			return errPayloadRetained
		}
		return nil
	}
	anchor.retiring = true
	if p.asyncReservations {
		if job := anchor.reservation; !job.finished() && !job.writing {
			p.completeReservation(anchor)
		}
		if deferWrite || !anchor.reservation.finished() {
			return errPayloadQueued
		}
		// Retiring refs keep the witness alive. They no longer serialize with
		// admission, and another open may install a fresh anchor for this hash.
		p.leave()
	}
	err := p.retireOwner(ctx, o)
	if p.asyncReservations {
		_ = p.enter(context.Background())
	}
	if err != nil {
		return err
	}
	if p.anchors[o.hash] == anchor {
		delete(p.anchors, o.hash)
	}
	if p.asyncReservations {
		scope := scopeOfPayload(o.header)
		p.anchorScopes[scope]--
		if p.anchorScopes[scope] == 0 {
			delete(p.anchorScopes, scope)
		}
	}
	anchor.refs = 0
	o.state.released = true
	notify = anchor.afterGone
	p.mu.Lock()
	for _, id := range anchor.goneIDs {
		delete(p.releasedAfter, id)
	}
	p.mu.Unlock()
	anchor.afterGone = nil
	anchor.goneIDs = nil
	p.finish()
	return nil
}

func (p *payloadStore) retireOwner(ctx context.Context, o payloadOwner) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	marker, err := dropPayloadOwner(ctx, p.db, tx, o)
	if err != nil {
		return err
	}
	p.notedMarker(marker, o.incarnation)
	if err := tx.Commit(); err != nil {
		return err
	}
	if p.afterRetireCommit != nil {
		if err := p.afterRetireCommit(); err != nil {
			return err
		}
	}
	if marker != "" {
		return p.removeMarked(ctx, o.hash, o.incarnation, marker, p.file)
	}
	return nil
}

// recoverIncarnation is called only while holding that exact, verified kernel
// witness, proving its real backend/writer can no longer be using a payload.
func (p *payloadStore) recoverIncarnation(ctx context.Context, incarnation string, f *os.File) (bool, error) {
	value, err := readWitness(f)
	if err != nil || value != p.domain+"\n"+incarnation {
		return false, err
	}
	if err := p.verifyProof(f, incarnation); err != nil {
		return false, err
	}
	var slot int
	err = p.db.QueryRowContext(ctx, `SELECT witness_slot FROM playback_payload_incarnations WHERE domain=? AND incarnation=?`, p.domain, incarnation).Scan(&slot)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && filepath.Base(f.Name()) != fmt.Sprintf("%03d.lock", slot) {
		return false, core.ErrNotAvailable
	}

	rows, err := p.db.QueryContext(ctx, `SELECT digest,viewer_id,surface,device_id,payload_hash FROM playback_payload_owners WHERE domain=? AND incarnation=? ORDER BY digest LIMIT ?`, p.domain, incarnation, payloadRecoveryBatch)
	if err != nil {
		return false, err
	}
	var owners []payloadOwner
	for rows.Next() {
		o := payloadOwner{domain: p.domain, incarnation: incarnation}
		o.header.Namespace = payloadNamespace
		if err := rows.Scan(&o.header.Digest, &o.header.ViewerID, &o.header.Surface, &o.header.DeviceID, &o.hash); err != nil {
			rows.Close()
			return false, err
		}
		owners = append(owners, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	for _, o := range owners {
		tx, err := p.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		marker, err := dropPayloadOwner(ctx, p.db, tx, o)
		if err != nil {
			tx.Rollback()
			return false, err
		}
		p.notedMarker(marker, o.incarnation)
		if err := tx.Commit(); err != nil {
			return false, err
		}
		if marker != "" {
			if err := p.removeMarked(ctx, o.hash, incarnation, marker, f); err != nil {
				return false, err
			}
		}
	}
	markers, err := p.db.QueryContext(ctx, `SELECT payload_hash FROM playback_payload_deleting WHERE domain=? AND incarnation=? ORDER BY payload_hash LIMIT ?`, p.domain, incarnation, payloadRecoveryBatch)
	if err != nil {
		return false, err
	}
	var hashes []string
	for markers.Next() {
		var hash string
		if err := markers.Scan(&hash); err != nil {
			markers.Close()
			return false, err
		}
		hashes = append(hashes, hash)
	}
	err = markers.Err()
	markers.Close()
	if err != nil {
		return false, err
	}
	for _, hash := range hashes {
		if err := p.removeUnreferenced(ctx, hash, incarnation, f); err != nil {
			return false, err
		}
	}
	// RESTRICT is a hard backstop if either bounded batch has work remaining.
	var n int
	if err := p.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM playback_payload_owners WHERE domain=? AND incarnation=?)+(SELECT COUNT(*) FROM playback_payload_deleting WHERE domain=? AND incarnation=?)`, p.domain, incarnation, p.domain, incarnation).Scan(&n); err != nil {
		return false, err
	}
	if n != 0 {
		return false, nil
	}
	_, err = p.db.ExecContext(ctx, `DELETE FROM playback_payload_incarnations WHERE domain=? AND incarnation=?`, p.domain, incarnation)
	return err == nil, err
}

// removeUnreferenced commits a marker before filesystem removal. Admission and
// every resume writer take the same payload lock and reject the marker. A crash
// or unknown completion leaves it for the verified incarnation's reconciliation.
func (p *payloadStore) removeUnreferenced(ctx context.Context, hash, incarnation string, witness *os.File) error {
	if !validPayloadID(hash) {
		return core.ErrNotAvailable
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(p.db), tx, "playback:payload-delete-admission"); err != nil {
		return err
	}
	if err := payloadLock(ctx, p.db, tx, p.domain, hash); err != nil {
		return err
	}
	marker, err := markPayloadDeletingTx(ctx, tx, p.domain, hash, incarnation)
	if err != nil {
		return err
	}
	p.notedMarker(marker, incarnation)
	if err := tx.Commit(); err != nil {
		return err
	}
	if marker == "" {
		return nil
	}
	return p.removeMarked(ctx, hash, incarnation, marker, witness)
}
func (p *payloadStore) removeMarked(ctx context.Context, hash, incarnation, marker string, witness *os.File) error {
	if err := p.verifyProof(witness, incarnation); err != nil {
		return err
	}
	removed, err := p.unlinkMarked(ctx, hash, incarnation, marker)
	if err != nil || !removed {
		return err
	}
	if p.afterRemove != nil {
		if err := p.afterRemove(); err != nil {
			return err
		}
	}
	_, err = p.db.ExecContext(ctx, `DELETE FROM playback_payload_deleting WHERE domain=? AND payload_hash=? AND digest=? AND incarnation=?`, p.domain, hash, marker, incarnation)
	return err
}

func (p *payloadStore) gc(ctx context.Context, hash string) error {
	if !validPayloadID(hash) {
		return core.ErrNotAvailable
	}
	if !p.asyncReservations {
		if err := p.enter(ctx); err != nil {
			return err
		}
		defer p.leave()
	}
	if err := p.begin(); err != nil {
		return err
	}
	defer p.finish()
	return p.removeUnreferenced(ctx, hash, p.incarnation, p.file)
}

// queueRelease is bounded by the same admitted-owner budget as reserve. It is
// safe from an outbox merge callback: no filesystem/DB work occurs under mu.
func (p *payloadStore) queueRelease(o payloadOwner) {
	p.queueReleaseAfter(o, nil)
}

// Each callback belongs to one admitted source responsibility. Enqueue after
// shutdown retains the exact owner/callback and witness for observable pending
// retirement and crash recovery; it never reports settlement without a retry.
func (p *payloadStore) queueReleaseAfter(o payloadOwner, after func()) bool {
	// Invalid owners cannot be retried. The caller must retain its obligation;
	// enqueue failure is never evidence of successful durable cleanup.
	if o.state == nil {
		return false
	}
	p.mu.Lock()
	if p.retired == nil {
		p.retired = make(map[string]payloadOwner)
	}
	p.retired[o.state.id] = o
	if after != nil {
		if p.releasedAfter == nil {
			p.releasedAfter = make(map[string]func())
		}
		if p.releasedAfter[o.state.id] == nil {
			p.releasedAfter[o.state.id] = after
		}
	}
	if !p.releaseRunning && !p.closing {
		p.releaseRunning = true
		p.releaseDone = make(chan struct{})
		go p.runReleases()
	}
	p.mu.Unlock()
	return true
}
func (p *payloadStore) stopReleasesLocked() {
	p.releaseRunning = false
	close(p.releaseDone)
}
func (p *payloadStore) runReleases() {
	for {
		p.mu.Lock()
		if p.closing || len(p.retired) == 0 {
			// Exit and enqueue inspect/update the same state under mu. There
			// is no empty-queue/deferred-exit gap that can lose a new retry.
			p.stopReleasesLocked()
			p.mu.Unlock()
			return
		}
		var id string
		var owner payloadOwner
		for key, value := range p.retired {
			id, owner = key, value
			break
		}
		p.mu.Unlock()
		if err := p.release(context.Background(), owner); err == nil {
			p.mu.Lock()
			delete(p.retired, id)
			after := p.releasedAfter[id]
			delete(p.releasedAfter, id)
			p.mu.Unlock()
			// release returned and actor ownership is committed away. Callback
			// runs outside the owner state, store, payload gate and source locks.
			if after != nil && owner.state.notified.CompareAndSwap(false, true) {
				after()
			}
			continue
		}
		var retry <-chan time.Time
		var stop func()
		if p.releaseRetryTimer != nil {
			retry, stop = p.releaseRetryTimer()
		} else {
			timer := time.NewTimer(time.Second)
			retry, stop = timer.C, func() { timer.Stop() }
		}
		select {
		case <-p.releaseStop:
			stop()
			p.mu.Lock()
			p.stopReleasesLocked()
			p.mu.Unlock()
			return
		case <-retry:
			stop()
		}
	}
}

func (p *payloadStore) enter(ctx context.Context) error {
	select {
	case p.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p *payloadStore) leave() { <-p.gate }

func (p *payloadStore) verifyProof(f *os.File, incarnation string) error {
	if err := p.checkFilesystem(); err != nil {
		return err
	}
	if f == nil {
		return core.ErrNotAvailable
	}
	if err := p.checkWitness(f); err != nil {
		return err
	}
	value, err := readWitness(f)
	if err != nil {
		return err
	}
	if value != p.domain+"\n"+incarnation {
		return core.ErrNotAvailable
	}
	if p.degraded != "" {
		// Without trusted file identity, the witness at the path must be
		// the one this store holds open.
		byPath, err := os.ReadFile(f.Name())
		if err != nil {
			return err
		}
		if string(byPath) != value {
			return core.ErrNotAvailable
		}
	}
	domain, err := os.ReadFile(filepath.Join(p.dir, ".domain"))
	if err != nil {
		return err
	}
	if string(domain) != p.domain {
		return core.ErrNotAvailable
	}
	return nil
}

// scheduleRecovery reuses the manager's pin-maintenance trigger. Only one
// bounded actor can reconcile this store; no broker gate waits for filesystem
// or DB work, and shutdown cancellation never drops a witness mid-operation.
func (p *payloadStore) scheduleRecovery() {
	p.mu.Lock()
	if p.draining || p.closing || p.recoveryDone != nil || p.active >= 4096 {
		p.mu.Unlock()
		return
	}
	done := make(chan struct{})
	p.recoveryDone = done
	p.active++
	ctx, cancel := context.WithTimeout(perftrace.WithOrigin(context.Background(), "playback payload recovery"), 10*time.Second)
	p.recoveryCancel = cancel
	p.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			p.finish()
			p.mu.Lock()
			p.recoveryDone = nil
			p.recoveryCancel = nil
			close(done)
			p.mu.Unlock()
		}()
		p.reconcileSlots(ctx)
	}()
}
func (p *payloadStore) reconcileSlots(ctx context.Context) error {
	if err := p.checkFilesystem(); err != nil {
		return err
	}
	retryErr := p.retryLocalDeleting(ctx)
	p.mu.Lock()
	first := p.cursor
	p.cursor = (p.cursor + 4) % payloadWitnessSlots
	p.mu.Unlock()
	for i := 0; i < 4; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		slot := (first + i) % payloadWitnessSlots
		f, err := os.OpenFile(filepath.Join(p.dir, ".owners", fmt.Sprintf("%03d.lock", slot)), os.O_RDWR, 0600)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if err := p.lockWitness(f); err != nil {
			f.Close()
			continue
		}
		value, err := readWitness(f)
		if err != nil {
			f.Close()
			return err
		}
		parts := strings.Split(value, "\n")
		if len(parts) != 2 || parts[0] != p.domain || !validPayloadID(parts[1]) || parts[1] == p.incarnation || !p.leaseExpired(f, parts[1]) {
			f.Close()
			continue
		}
		_, err = p.recoverIncarnation(ctx, parts[1], f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return retryErr
}

// notedMarker records that a deletion marker for incarnation is about to
// commit, so the next retry pass reads this incarnation's markers.
func (p *payloadStore) notedMarker(marker, incarnation string) {
	if marker != "" && incarnation == p.incarnation {
		p.localMarked.Add(1)
	}
}

// Retry the bounded durable marker set, including ambiguous GC commits. The
// local gate serializes with ordinary GC and owner release; removeUnreferenced
// rechecks references under the payload lock and verifies the live witness.
// A pass reads the database only when a marker was written since the last
// pass that found none owed.
func (p *payloadStore) retryLocalDeleting(ctx context.Context) error {
	marked := p.localMarked.Load()
	if marked == p.localSettled.Load() {
		return nil
	}
	if !p.asyncReservations {
		if err := p.enter(ctx); err != nil {
			return err
		}
		defer p.leave()
	}
	if err := p.begin(); err != nil {
		return err
	}
	defer p.finish()
	rows, err := p.db.QueryContext(ctx, `SELECT payload_hash FROM playback_payload_deleting WHERE domain=? AND incarnation=? ORDER BY payload_hash LIMIT 256`, p.domain, p.incarnation)
	if err != nil {
		return err
	}
	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			rows.Close()
			return err
		}
		hashes = append(hashes, hash)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var result error
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.removeUnreferenced(ctx, hash, p.incarnation, p.file); err != nil {
			result = err
		}
	}
	if len(hashes) == 0 {
		// Nothing was owed when the pass began. A marker written since has
		// advanced localMarked past this value and gets the next pass.
		p.localSettled.Store(marked)
	}
	return result
}
func (p *payloadStore) pendingError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active != 0 {
		return fmt.Errorf("playback: %d payload ownership operations remain protected", p.active)
	}
	return nil
}

// tagPayloadCapacity names the payload quota that refused an admission, so a
// log line no longer reads as a ticket refusal. Other errors, and nil, pass
// through unchanged.
func tagPayloadCapacity(err error) error {
	var capacity *capability.CapacityError
	if errors.As(err, &capacity) && capacity.Domain == "" {
		tagged := *capacity
		tagged.Domain = "payload-ownership"
		return &tagged
	}
	return err
}
