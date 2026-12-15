package debrid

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
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("debrid", 7, `
CREATE TABLE debrid_rd_add_pacing (
  account TEXT PRIMARY KEY,
  state TEXT NOT NULL,
  expires_at BIGINT NOT NULL
);
CREATE INDEX debrid_rd_add_pacing_expiry ON debrid_rd_add_pacing(expires_at);`)
	// Provider cooldowns still apply after a live database move.
	store.RegisterBackupExcludedTable("debrid_rd_add_pacing")
}

// Each account has one row with at most a minute of admissions and one
// bounded decline history. Times use the same wall clock as provider retry deadlines.
type rdAddState struct {
	Admissions  []time.Time
	Until       time.Time
	LastDecline time.Time
	FirstHash   string
	FirstExpiry time.Time
	HoldLevel   int
	Declines    []rdAddDecline
}

type rdAddDecline struct {
	Hash string
	At   time.Time
}

func (p *accountPacer) pacesRDAdds() bool {
	return p.kind == "realdebrid" || p.addSpacing > 0
}

func (p *accountPacer) reserveSlot(ctx context.Context, now time.Time, add, background bool) (time.Time, error) {
	if !add || !p.pacesRDAdds() {
		return p.window(now, add, background), nil
	}

	spacing := p.addSpacing
	if !background && explicitPlayLane(ctx) {
		// Try the next copy within this Play's open budget. Still record
		// the add for the shared minute budget and for background spacing.
		spacing = 0
	}
	var next time.Time
	// The caller holds mu for admission bookkeeping. Only the in-memory
	// fallback needs it while reserving an add; the DB transaction serializes
	// persisted reservations. The caller rechecks local admission afterward.
	sqlitePlayback := false
	if p.hasRDAddDB() {
		p.mu.Unlock()
		defer p.mu.Lock()
		sqlitePlayback = store.DialectOf(p.answers.db) == store.SQLite && p.answers.queuePace != nil && !background &&
			(core.IsPlaybackDelivery(ctx) || core.ExplicitPlay(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposePlayback)
		state, err := p.readAddAdmission(ctx)
		if err != nil {
			if store.IsDatabaseWriteContention(err) {
				return time.Time{}, fmt.Errorf("%w: %w", core.ErrPreparing, err)
			}
			return time.Time{}, err
		}
		if now.Before(state.Until) {
			return time.Time{}, errRDAddPaused
		}
		// Sleeping until an already known slot is available takes no write
		// lock. Admission still rechecks the state under the actual lock.
		if next := state.reserve(now, spacing, background); !next.IsZero() {
			return next, nil
		}
	}
	writeCtx := ctx
	if sqlitePlayback {
		writeCtx = store.WithoutSQLiteWriterWait(ctx)
	} else if p.hasRDAddDB() && store.DialectOf(p.answers.db) == store.SQLite {
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
	}
	err := p.updateRDAdds(writeCtx, spacing, func(_ context.Context, _ *sql.Tx, state *rdAddState) (bool, error) {
		// Recheck the clock after acquiring the shared lock.
		now := time.Now()
		if now.Before(state.Until) {
			return false, errRDAddPaused
		}
		next = state.reserve(now, spacing, background)
		return next.IsZero(), nil
	})
	if sqlitePlayback && ctx.Err() == nil && store.IsDatabaseWriteContention(err) {
		return p.reservePendingAdd(ctx, spacing)
	}
	if ctx.Err() == nil && store.IsWriteContention(err) {
		err = fmt.Errorf("%w: %w", core.ErrPreparing, err)
	}
	return next, err
}

func (p *accountPacer) readAddAdmission(ctx context.Context) (rdAddState, error) {
	conn, err := p.answers.db.Conn(ctx)
	if err != nil {
		return rdAddState{}, err
	}
	defer conn.Close()
	p.rdAdmissionMu.Lock()
	defer p.rdAdmissionMu.Unlock()
	state, err := readRDAddState(ctx, conn, p.identity)
	p.mergePendingAdmissions(&state)
	return state, err
}

func (p *accountPacer) reservePendingAdd(ctx context.Context, spacing time.Duration) (time.Time, error) {
	conn, err := p.answers.db.Conn(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer conn.Close()
	p.rdAdmissionMu.Lock()
	defer p.rdAdmissionMu.Unlock()
	state, err := readRDAddState(ctx, conn, p.identity)
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now()
	if now.Before(state.Until) {
		return time.Time{}, errRDAddPaused
	}
	p.mergePendingAdmissions(&state)
	if next := state.reserve(now, spacing, false); !next.IsZero() {
		return next, nil
	}
	p.rdPendingAdmissions = slices.DeleteFunc(p.rdPendingAdmissions, func(at time.Time) bool {
		return !now.Before(at.Add(max(time.Minute, spacing)))
	})
	p.rdPendingAdmissions = append(p.rdPendingAdmissions, now)
	p.answers.queuePace(p)
	return time.Time{}, nil
}

// The caller holds rdAdmissionMu. Keep admission checks consistent until
// the SQLite transaction commits these local timestamps.
func (p *accountPacer) mergePendingAdmissions(state *rdAddState) {
	if len(p.rdPendingAdmissions) != 0 {
		state.Admissions = append(state.Admissions, p.rdPendingAdmissions...)
		slices.SortFunc(state.Admissions, time.Time.Compare)
	}
}

func (p *accountPacer) flushPendingAdds(ctx context.Context) error {
	p.mu.Lock()
	spacing := p.addSpacing
	p.mu.Unlock()
	return p.updateRDAdds(ctx, spacing, func(context.Context, *sql.Tx, *rdAddState) (bool, error) {
		return false, nil
	})
}

func (s *rdAddState) reserve(now time.Time, spacing time.Duration, background bool) time.Time {
	if n := len(s.Admissions); n != 0 {
		if next := s.Admissions[n-1].Add(spacing); now.Before(next) {
			return next
		}
	}
	return reserveMinuteWindow(&s.Admissions, now, 12, background)
}

func (p *accountPacer) hasRDAddDB() bool {
	return p.answers != nil && p.answers.db != nil
}

func readRDAddState(ctx context.Context, db store.Querier, account string) (rdAddState, error) {
	var state rdAddState
	var data string
	err := db.QueryRowContext(ctx, `SELECT state FROM debrid_rd_add_pacing WHERE account=?`, account).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("real-debrid: read add pacing: %w", err)
	}
	if err := json.Unmarshal([]byte(data), &state); err != nil {
		return state, fmt.Errorf("real-debrid: decode add pacing: %w", err)
	}
	return state, nil
}

// The database is authoritative when present. Otherwise the caller holds mu.
// A failed reservation never issues a POST against an unknown account state.
func (p *accountPacer) updateRDAdds(ctx context.Context, spacing time.Duration, update func(context.Context, *sql.Tx, *rdAddState) (bool, error)) error {
	if !p.hasRDAddDB() {
		_, err := update(ctx, nil, &p.rdAdds)
		return err
	}
	// A Play may waive the wait. Keep its admission for callers that still
	// observe the configured spacing, even when it exceeds a minute.
	if spacing == 0 {
		p.mu.Lock()
		spacing = p.addSpacing
		p.mu.Unlock()
	}
	db := p.answers.db
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("real-debrid: begin add pacing: %w", err)
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(db), tx, "debrid-rd-add:"+p.identity); err != nil {
		return fmt.Errorf("real-debrid: lock add pacing: %w", err)
	}
	p.rdAdmissionMu.Lock()
	defer p.rdAdmissionMu.Unlock()
	state, err := readRDAddState(ctx, tx, p.identity)
	if err != nil {
		return err
	}
	p.mergePendingAdmissions(&state)
	changed, err := update(ctx, tx, &state)
	if err != nil || !changed && len(p.rdPendingAdmissions) == 0 {
		return err
	}
	expiry := state.Until
	if n := len(state.Admissions); n != 0 {
		if next := state.Admissions[n-1].Add(max(time.Minute, spacing)); next.After(expiry) {
			expiry = next
		}
	}
	for _, decline := range state.Declines {
		if next := decline.At.Add(rdAddDeclineRecentWindow); next.After(expiry) {
			expiry = next
		}
	}
	payload, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_rd_add_pacing(account,state,expires_at)
VALUES(?,?,?) ON CONFLICT(account) DO UPDATE SET state=excluded.state,expires_at=excluded.expires_at`,
		p.identity, string(payload), expiry.Unix()); err != nil {
		return fmt.Errorf("real-debrid: store add pacing: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	p.rdPendingAdmissions = nil
	return nil
}

func (p *accountPacer) noteRDAddSuccess(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	p.mu.Lock()
	spacing := p.addSpacing
	if p.hasRDAddDB() {
		p.mu.Unlock()
		// Most successful adds have no decline streak to reset. Inspect
		// the row on a reader before considering a write transaction.
		state, err := readRDAddState(ctx, p.answers.db, p.identity)
		if err != nil {
			return err
		}
		if state.LastDecline.IsZero() {
			return nil
		}
	} else {
		defer p.mu.Unlock()
	}
	return p.updateRDAdds(ctx, spacing, func(_ context.Context, _ *sql.Tx, state *rdAddState) (bool, error) {
		if state.LastDecline.IsZero() {
			return false, nil
		}
		state.LastDecline, state.FirstExpiry = time.Time{}, time.Time{}
		state.FirstHash, state.HoldLevel = "", 0
		// An already active hold still runs to its promised expiry.
		return true, nil
	})
}

// noteRDAddDecline records the first hash verdict and the decline streak
// together. When a second decline turns the streak into an account hold,
// shorten the first verdict only if it is still the one this streak wrote.
func (p *accountPacer) noteRDAddDecline(ctx context.Context, now time.Time, hash string) (bool, time.Time, error) {
	normalized := normalizeBareHash(hash)
	if normalized == "" {
		return true, time.Time{}, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	key := answerKey{hash: strings.ToLower(hash)}
	p.mu.Lock()
	spacing, steps := p.addSpacing, p.addHoldSteps
	if p.hasRDAddDB() {
		p.mu.Unlock()
	} else {
		defer p.mu.Unlock()
	}
	var held bool
	var until time.Time
	err := p.updateRDAdds(ctx, spacing, func(ctx context.Context, tx *sql.Tx, state *rdAddState) (bool, error) {
		if i := slices.IndexFunc(state.Declines, func(d rdAddDecline) bool { return d.Hash == normalized }); i >= 0 {
			if now.Sub(state.Declines[i].At) <= rdAddDeclineRecentWindow {
				held = true
				return false, nil
			}
			state.Declines = slices.Delete(state.Declines, i, i+1)
			return true, p.recordRDDeclineVerdict(ctx, tx, key, now)
		}
		if len(state.Declines) >= rdAddDeclineRecords {
			state.Declines = slices.DeleteFunc(state.Declines, func(d rdAddDecline) bool {
				return now.Sub(d.At) > rdAddDeclineRecentWindow
			})
			if len(state.Declines) >= rdAddDeclineRecordsMax {
				held = true
				return false, nil
			}
		}
		state.Declines = append(state.Declines, rdAddDecline{Hash: normalized, At: now})
		if state.LastDecline.IsZero() || now.Sub(state.LastDecline) > rdAddDeclineRecentWindow {
			state.LastDecline, state.HoldLevel = now, 0
			state.FirstHash, state.FirstExpiry = key.hash, now.Add(blockedHashTTL)
			return true, p.recordRDDeclineVerdict(ctx, tx, key, now)
		}

		held = true
		state.LastDecline = now
		if len(steps) == 0 {
			steps = defaultRDAddHoldSteps[:]
		}
		if next := now.Add(steps[min(state.HoldLevel, len(steps)-1)]); next.After(state.Until) {
			state.Until = next
		}
		until = state.Until
		state.HoldLevel = min(state.HoldLevel+1, len(steps)-1)
		if err := p.expireFirstRDDecline(ctx, tx, state, now); err != nil {
			return false, err
		}
		return true, nil
	})
	return held, until, err
}

func (p *accountPacer) recordRDDeclineVerdict(ctx context.Context, tx *sql.Tx, key answerKey, now time.Time) error {
	answer := learnedAnswer{verdict: answerBlockedHash, expires: now.Add(blockedHashTTL)}
	if tx != nil {
		return p.persistAnswer(ctx, tx, key, answer, "null")
	}
	p.cacheAnswerLocked(key, answer, now)
	return nil
}

func (p *accountPacer) expireFirstRDDecline(ctx context.Context, tx *sql.Tx, state *rdAddState, now time.Time) error {
	if state.FirstHash == "" || !now.Before(state.FirstExpiry) {
		return nil
	}
	if tx != nil {
		_, err := tx.ExecContext(ctx, `UPDATE debrid_answers SET expires_at=?
WHERE account=? AND info_hash=? AND file_key='' AND verdict=? AND expires_at=?`,
			state.Until.Unix(), p.identity, state.FirstHash, answerBlockedHash, state.FirstExpiry.Unix())
		if err != nil {
			return err
		}
	} else if p.learned != nil {
		key := answerKey{hash: state.FirstHash}
		if answer, ok := p.learned.Get(key); ok && answer.verdict == answerBlockedHash && answer.expires.Equal(state.FirstExpiry) {
			answer.expires = state.Until
			p.learned.Add(key, answer)
		}
	}
	state.FirstExpiry = state.Until
	return nil
}
