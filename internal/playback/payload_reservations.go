package playback

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

var errPayloadQueued = errors.New("playback: payload ownership is awaiting persistence or cleanup")
var errPayloadFileBusy = errors.New("playback: payload cleanup is in progress")

type payloadScope struct {
	viewer  int64
	surface string
}

func scopeOfPayload(h capability.Header) payloadScope {
	return payloadScope{h.ViewerID, h.Surface}
}

type payloadReservation struct {
	lifetime string
	guard    *os.File
	done     chan struct{}
	writing  bool // protected by gate
}

func (r *payloadReservation) finished() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// Each stripe uses a stable file so a pending owner protects its payload even
// from another process using this folder. Only unpublished owners and the
// actual unlink take these locks. Process death releases them automatically.
func (p *payloadStore) lockPayloadFile(hash string, shared bool) (*os.File, error) {
	if !validPayloadID(hash) {
		return nil, core.ErrNotAvailable
	}
	f, err := os.OpenFile(filepath.Join(p.dir, ".owners", hash[:3]+".payload"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if shared {
		err = datafs.TryReadLock(f)
	} else {
		err = datafs.TryLock(f)
	}
	if err == nil {
		err = verifyWitnessFile(f)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// enqueueReservation runs under gate. The active reference and per-viewer
// charge bound the queue until the owner has been safely retired.
func (p *payloadStore) enqueueReservation(anchor *payloadAnchor, lifetime string) error {
	scope := scopeOfPayload(anchor.owner.header)
	if p.anchorScopes[scope] >= payloadPerScope {
		return tagPayloadCapacity(&capability.CapacityError{Scope: "viewer"})
	}
	guard, err := p.lockPayloadFile(anchor.owner.hash, true)
	if datafs.Held(err) {
		return fmt.Errorf("%w: %w", errPayloadFileBusy, err)
	}
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		guard.Close()
		return core.ErrNotAvailable
	}
	if p.anchorScopes == nil {
		p.anchorScopes = make(map[payloadScope]int)
	}
	p.anchorScopes[scope]++
	job := &payloadReservation{lifetime: lifetime, guard: guard, done: make(chan struct{})}
	anchor.reservation = job
	if p.reservations == nil {
		p.reservations = make(map[*payloadAnchor]*payloadReservation)
	}
	p.reservations[anchor] = job
	if !p.reservationRunning {
		p.reservationRunning = true
		go p.runReservations()
	}
	return nil
}

func (p *payloadStore) runReservations() {
	for {
		p.mu.Lock()
		if p.closing || len(p.reservations) == 0 {
			p.reservationRunning = false
			p.mu.Unlock()
			return
		}
		var anchor *payloadAnchor
		var job *payloadReservation
		for anchor, job = range p.reservations {
			break
		}
		p.mu.Unlock()

		_ = p.enter(context.Background())
		if job.finished() {
			p.leave()
			continue
		}
		job.writing = true
		p.leave()

		err := p.writeReservation(anchor, job)
		_ = p.enter(context.Background())
		job.writing = false
		finished := err == nil || anchor.retiring
		if finished {
			p.completeReservation(anchor)
		}
		p.leave()
		if finished {
			continue
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-p.releaseStop:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// completeReservation runs under gate, after the row commits or after the
// last reference ends and all attempts have returned. Retirement can then
// remove a row even if the last attempt reported an uncertain commit.
func (p *payloadStore) completeReservation(anchor *payloadAnchor) {
	job := anchor.reservation
	job.guard.Close()
	close(job.done)
	p.mu.Lock()
	delete(p.reservations, anchor)
	p.mu.Unlock()
}

func (p *payloadStore) writeReservation(anchor *payloadAnchor, job *payloadReservation) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done, err := store.BackgroundWrite(ctx, p.db)
	if err != nil {
		return err
	}
	defer done()
	return p.persistReservation(ctx, anchor.owner, job.lifetime, anchor.purpose)
}

func (p *payloadStore) unlinkMarked(ctx context.Context, hash, incarnation, marker string) (bool, error) {
	if p.asyncReservations {
		guard, err := p.lockPayloadFile(hash, false)
		if err != nil {
			// An unpublished owner (or another delete) will release the
			// stripe. Keep the durable marker for maintenance to retry.
			if datafs.Held(err) {
				return false, nil
			}
			return false, err
		}
		defer guard.Close()
		// An owner may have committed and cancelled the marker since the
		// delete transaction returned. Recheck while opens cannot get in.
		var exists int
		err = p.db.QueryRowContext(ctx, `SELECT 1 FROM playback_payload_deleting WHERE domain=? AND payload_hash=? AND digest=? AND incarnation=?`, p.domain, hash, marker, incarnation).Scan(&exists)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
	}
	if err := os.Remove(filepath.Join(p.dir, hash+".nzb")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, nil
}
