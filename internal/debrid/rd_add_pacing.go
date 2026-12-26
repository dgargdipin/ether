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
	"github.com/braedonsaunders/ether/internal/lane"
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

// Each account has one row with at most a minute of admissions, the add
// wait after refusals and a bounded history of the releases it marked.
// Admissions use the pacer's clock; waits and marks use rdClock.
//
// Until identifies the wait seen by an in-flight add.
// Older rows have no AllowPlay flag, so their holds still apply to all.
// Rung and LastRefusal track only foreground refusals.
type rdAddState struct {
	Admissions       []time.Time
	KeepAdmissions   []time.Time `json:",omitempty"`
	HintedAdmissions []time.Time `json:",omitempty"`
	Until            time.Time
	AllowPlay        bool        `json:",omitempty"`
	Rung             int         `json:",omitempty"`
	LastRefusal      time.Time   `json:",omitzero"`
	Marks            []rdAddMark `json:",omitempty"`
}

// At records the refusal that set Level. Keep the first refused retry
// separately so it cannot erase the history used to lengthen a mark.
type rdAddMark struct {
	Hash    string
	Level   int
	At      time.Time `json:",omitzero"`
	TriedAt time.Time `json:",omitzero"`
}

func (m rdAddMark) latest() time.Time {
	if m.TriedAt.After(m.At) {
		return m.TriedAt
	}
	return m.At
}

// rdClock is the clock of Real-Debrid add waits and release marks.
func (p *accountPacer) rdClock() time.Time {
	if p.rdNow != nil {
		return p.rdNow()
	}
	return time.Now()
}

// rdAddWaiting is the outcome of an add on an account that waits after a
// refusal: retryable, distinct from a refused release, and carrying when
// the wait ends.
func (p *accountPacer) rdAddWaiting(until time.Time) error {
	return fmt.Errorf("%w: %w", errRDAddPaused, p.throttleErrorAt(until))
}

// A wall clock step or a writer ahead of this node can leave a deadline
// farther away than any new wait. Preserve the former one-hour holds.
func (s *rdAddState) boundWait(now time.Time) bool {
	limit := defaultRDAddHoldSteps[len(defaultRDAddHoldSteps)-1]
	if !s.AllowPlay && s.LastRefusal.IsZero() {
		limit = time.Hour
	}
	if s.Until.Sub(now) <= limit {
		return false
	}
	s.Until = now.Add(limit)
	if s.LastRefusal.After(now) {
		s.LastRefusal = now
	}
	return true
}

func (p *accountPacer) checkRDWait(ctx context.Context, state *rdAddState, slot *admission) error {
	slot.waitUntil = state.Until
	slot.duringWait = p.rdClock().Before(state.Until)
	if slot.duringWait && !(state.AllowPlay && laneOf(ctx).Lane == lane.Play) {
		return p.rdAddWaiting(state.Until)
	}
	return nil
}

type cachedHintKey struct{}

// Inspections may inherit a viewer's context while checking other releases.
type rdInspectionKey struct{}

func hintedAdd(ctx context.Context, hinted bool) context.Context {
	if !hinted {
		return ctx
	}
	return context.WithValue(ctx, cachedHintKey{}, true)
}

type rdAddWindow uint8

const (
	rdSharedWindow rdAddWindow = iota // beta accounting, including all adds
	rdPlayWindow
	rdHintedWindow
)

type rdPendingAdd struct {
	at     time.Time
	window rdAddWindow
}

type rdPace struct {
	spacing    time.Duration
	limit      int
	background bool
	window     rdAddWindow
	keep, play bool
}

func (p *accountPacer) rdAddPace(ctx context.Context, background bool) rdPace {
	pace := rdPace{spacing: p.addSpacing, limit: rdAddsPerMinute, background: background, keep: core.KeepWork(ctx), play: !background && laneOf(ctx).Lane == lane.Play}
	explicit := !background && explicitPlayLane(ctx)
	if explicit {
		pace.spacing = 0
	}
	if background || p.hintedAddSpacing <= 0 || p.hintedAddSpacing >= p.addSpacing {
		return pace
	}
	if explicit {
		pace.window = rdPlayWindow
		return pace
	}

	r := laneOf(ctx)
	inspection, _ := ctx.Value(rdInspectionKey{}).(bool)
	// A bare warm-up tag can be a version precheck, even in the Play lane.
	inspection = inspection || r.Purpose == lane.PurposeWarmup && !r.Marked
	hinted, _ := ctx.Value(cachedHintKey{}).(bool)
	if hinted && !inspection && (r.Lane == lane.Play || r.Lane == lane.Ask) {
		pace.window = rdHintedWindow
		pace.spacing = p.hintedAddSpacing
		pace.limit = rdHintedAddsPerMinute
	}
	return pace
}

func (p *accountPacer) pacesRDAdds() bool {
	return p.kind == "realdebrid" || p.addSpacing > 0
}

func (p *accountPacer) reserveSlot(ctx context.Context, now time.Time, add, background bool, slot *admission) (time.Time, error) {
	if !add || !p.pacesRDAdds() {
		return p.windowAt(now, add, background, slot), nil
	}
	if keepOwnPaced(ctx) {
		// Keep's own window paced it; Play's add ledger does not count it.
		// The account's decline wait still holds it.
		return time.Time{}, p.keepRDWait(ctx, slot)
	}

	pace := p.rdAddPace(ctx, background)
	spacing := p.addSpacing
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
		// Persist a clock correction under the account lock before reporting it.
		if !state.boundWait(p.rdClock()) {
			if err := p.checkRDWait(ctx, &state, slot); err != nil {
				return time.Time{}, err
			}
			// Sleeping until an already known slot is available takes no write
			// lock. Admission still rechecks the state under the actual lock.
			if next := state.reserveWithin(now, pace); !next.IsZero() {
				return next, nil
			}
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
	var waitErr error
	err := p.updateRDAdds(writeCtx, spacing, func(_ context.Context, _ *sql.Tx, state *rdAddState) (bool, error) {
		// Recheck the clock after acquiring the shared lock.
		now := p.clock()
		corrected := state.boundWait(p.rdClock())
		if corrected {
			state.trimFuture(now, spacing)
		}
		waitErr = p.checkRDWait(ctx, state, slot)
		if waitErr != nil {
			return corrected, nil
		}
		next = state.reserveWithin(now, pace)
		if next.IsZero() && pace.keep {
			slot.keepAt = now
		}
		return corrected || next.IsZero(), nil
	})
	if err == nil && waitErr != nil {
		return time.Time{}, waitErr
	}
	if sqlitePlayback && ctx.Err() == nil && store.IsDatabaseWriteContention(err) {
		return p.reservePendingAdd(ctx, pace, spacing, slot)
	}
	if ctx.Err() == nil && store.IsWriteContention(err) {
		err = fmt.Errorf("%w: %w", core.ErrPreparing, err)
	}
	return next, err
}

// keepRDWait applies the account's decline wait to a Keep add paced by
// Keep's own window. It only reads: nothing is reserved in Play's ledger
// and its wait, rung and marks are left as they are. A state that cannot
// be read sends nothing. The caller holds mu.
func (p *accountPacer) keepRDWait(ctx context.Context, slot *admission) error {
	state := p.rdAdds
	if p.hasRDAddDB() {
		p.mu.Unlock()
		defer p.mu.Lock()
		var err error
		if state, err = p.readAddAdmission(ctx); err != nil {
			return err
		}
	}
	state.boundWait(p.rdClock()) // on this copy only
	return p.checkRDWait(ctx, &state, slot)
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

func (p *accountPacer) reservePendingAdd(ctx context.Context, pace rdPace, spacing time.Duration, slot *admission) (time.Time, error) {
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
	now := p.clock()
	state.boundWait(p.rdClock())
	if err := p.checkRDWait(ctx, &state, slot); err != nil {
		return time.Time{}, err
	}
	p.mergePendingAdmissions(&state)
	if next := state.reserveWithin(now, pace); !next.IsZero() {
		return next, nil
	}
	p.rdPendingAdmissions = slices.DeleteFunc(p.rdPendingAdmissions, func(add rdPendingAdd) bool {
		return !now.Before(add.at.Add(max(time.Minute, spacing)))
	})
	p.rdPendingAdmissions = append(p.rdPendingAdmissions, rdPendingAdd{at: now, window: pace.window})
	p.answers.queuePace(p)
	return time.Time{}, nil
}

// The caller holds rdAdmissionMu. Keep admission checks consistent until
// the SQLite transaction commits these local timestamps.
func (p *accountPacer) mergePendingAdmissions(state *rdAddState) {
	if len(p.rdPendingAdmissions) == 0 {
		return
	}
	for _, add := range p.rdPendingAdmissions {
		times := state.window(add.window)
		*times = append(*times, add.at)
	}
	for _, times := range state.windows() {
		slices.SortFunc(*times, time.Time.Compare)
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
	return s.reserveWithin(now, rdPace{spacing: spacing, limit: rdAddsPerMinute, background: background})
}

func (s *rdAddState) windows() [3]*[]time.Time {
	return [3]*[]time.Time{&s.Admissions, &s.HintedAdmissions, &s.KeepAdmissions}
}

func (s *rdAddState) window(kind rdAddWindow) *[]time.Time {
	if kind == rdHintedWindow {
		return &s.HintedAdmissions
	}
	return &s.Admissions
}

func (s *rdAddState) trimFuture(now time.Time, spacing time.Duration) {
	for _, times := range s.windows() {
		*times = trimFutureAdmissions(*times, now, spacing)
	}
}

func (s *rdAddState) reserveWithin(now time.Time, pace rdPace) time.Time {
	// Keep sends count against the same minute budget. Their spacing
	// applies to the next Keep, never to playback.
	if pace.window != rdHintedWindow && (pace.keep || len(s.KeepAdmissions) > 0 || pace.window == rdSharedWindow && len(s.HintedAdmissions) > 0) {
		s.trimFuture(now, pace.spacing)
		ordinary := s.Admissions
		if pace.window == rdSharedWindow {
			ordinary = slices.Concat(ordinary, s.HintedAdmissions)
		}
		all := slices.Concat(ordinary, s.KeepAdmissions)
		slices.SortFunc(all, time.Time.Compare)
		if pace.play && len(s.KeepAdmissions) > 0 {
			if len(ordinary) > 0 {
				if next := slices.MaxFunc(ordinary, time.Time.Compare).Add(pace.spacing); now.Before(next) {
					return next
				}
			}
			pace.spacing = 0
		}
		if next := reserveRDWindow(&all, now, pace); !next.IsZero() {
			return next
		}
		expired := func(at time.Time) bool { return !now.Before(at.Add(time.Minute)) }
		s.KeepAdmissions = slices.DeleteFunc(s.KeepAdmissions, expired)
		s.Admissions = slices.DeleteFunc(s.Admissions, expired)
		if pace.window == rdSharedWindow {
			s.HintedAdmissions = slices.DeleteFunc(s.HintedAdmissions, expired)
		}
		if pace.keep {
			s.KeepAdmissions = append(s.KeepAdmissions, now)
		} else {
			s.Admissions = append(s.Admissions, now)
		}
		return time.Time{}
	}
	times := s.window(pace.window)
	*times = trimFutureAdmissions(*times, now, pace.spacing)
	return reserveRDWindow(times, now, pace)
}

func reserveRDWindow(times *[]time.Time, now time.Time, pace rdPace) time.Time {
	if n := len(*times); n > 0 {
		if next := (*times)[n-1].Add(pace.spacing); now.Before(next) {
			return next
		}
	}
	return reserveMinuteWindow(times, now, pace.limit, pace.background)
}

func trimFutureAdmissions(times []time.Time, now time.Time, spacing time.Duration) []time.Time {
	limit := defaultRDAddHoldSteps[len(defaultRDAddHoldSteps)-1]
	for len(times) > 0 {
		last := times[len(times)-1]
		if !last.After(now) || last.Add(max(time.Minute, spacing)).Sub(now) <= limit {
			break
		}
		times = times[:len(times)-1]
	}
	return times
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
	for _, times := range state.windows() {
		if n := len(*times); n > 0 {
			if next := (*times)[n-1].Add(max(time.Minute, spacing)); next.After(expiry) {
				expiry = next
			}
		}
	}
	if !state.LastRefusal.IsZero() {
		if next := state.LastRefusal.Add(rdAddDeclineRecentWindow); next.After(expiry) {
			expiry = next
		}
	}
	for _, mark := range state.Marks {
		if next := mark.latest().Add(rdAddMarkMemory); next.After(expiry) {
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

func (p *accountPacer) noteRDAddSuccess(ctx context.Context, admittedUntil time.Time) error {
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
		if state.Rung == 0 || !state.Until.Equal(admittedUntil) {
			return nil
		}
	} else {
		defer p.mu.Unlock()
	}
	return p.updateRDAdds(ctx, spacing, func(_ context.Context, _ *sql.Tx, state *rdAddState) (bool, error) {
		if state.Rung == 0 || !state.Until.Equal(admittedUntil) {
			return false, nil
		}
		state.resetLadder()
		// An already active wait still runs to its promised end.
		return true, nil
	})
}

// A refused retry belongs only to the current ladder.
func (s *rdAddState) resetLadder() {
	s.Rung = 0
	for i := range s.Marks {
		s.Marks[i].TriedAt = time.Time{}
	}
}

func recentRDRefusal(at, now time.Time) bool {
	return !at.IsZero() && !at.After(now) && now.Sub(at) < rdAddDeclineRecentWindow
}

// A background refusal can start a short wait but cannot advance the
// foreground ladder. A first refused retry may reflect an account lock,
// so defer its verdict until the same release fails another retry.
func (p *accountPacer) noteRDAddDecline(ctx context.Context, now time.Time, hash string, slot admission) (marked, started bool, until time.Time, err error) {
	// Ignore a Play refusal even if its answer arrives after the wait.
	if slot.duringWait {
		if now.Before(slot.waitUntil) {
			return false, false, slot.waitUntil, nil
		}
		return false, false, time.Time{}, nil
	}
	normalized := normalizeBareHash(hash)
	if normalized == "" {
		return false, false, time.Time{}, nil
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
	if len(steps) == 0 {
		steps = defaultRDAddHoldSteps[:]
	}
	err = p.updateRDAdds(ctx, spacing, func(ctx context.Context, tx *sql.Tx, state *rdAddState) (bool, error) {
		corrected := state.boundWait(now)
		marked, started, until = false, false, state.Until
		if now.Before(state.Until) {
			return corrected, nil
		}
		if now.Sub(state.LastRefusal) >= rdAddDeclineRecentWindow {
			state.resetLadder()
		}
		// While an account already has an active foreground refusal ladder,
		// a background refusal may start only a short Play-open wait and must
		// not mark a release that could be failing due to an account lock.
		if slot.background && state.Rung > 0 {
			started = true
			state.AllowPlay = true
			state.Until = now.Add(steps[0])
			until = state.Until
			return true, nil
		}
		step := state.Rung
		if slot.background {
			step = 0
		}
		mark := state.refusalRecord(normalized, now)
		repeat := step > 0 && recentRDRefusal(mark.TriedAt, now)
		if !repeat {
			started = true
			state.AllowPlay = step == 0
			state.Until = now.Add(steps[min(step, len(steps)-1)])
			until = state.Until
			if !slot.background {
				state.Rung = max(1, min(step+1, len(steps)-1))
				state.LastRefusal = now
			}
		}
		if step > 0 && !repeat {
			mark.TriedAt = now
			return true, nil
		}
		mark.TriedAt = time.Time{}
		if mark.At.IsZero() {
			mark.At = now
		} else if now.Sub(mark.At) >= rdAddMarkNewDay {
			mark.Level = min(mark.Level+1, len(rdAddMarkTTLs)-1)
			mark.At = now
		}
		marked = true
		return true, p.recordRDDeclineVerdict(ctx, tx, key, now.Add(rdAddMarkTTLs[mark.Level]), now)
	})
	return marked, started, until, err
}

func (state *rdAddState) refusalRecord(hash string, now time.Time) *rdAddMark {
	state.Marks = slices.DeleteFunc(state.Marks, func(m rdAddMark) bool { return now.Sub(m.latest()) > rdAddMarkMemory })
	i := slices.IndexFunc(state.Marks, func(m rdAddMark) bool { return m.Hash == hash })
	if i < 0 {
		if len(state.Marks) >= rdAddMarkRecords {
			oldest := 0
			for j, m := range state.Marks {
				if m.latest().Before(state.Marks[oldest].latest()) {
					oldest = j
				}
			}
			state.Marks = slices.Delete(state.Marks, oldest, oldest+1)
		}
		state.Marks = append(state.Marks, rdAddMark{Hash: hash})
		i = len(state.Marks) - 1
	}
	return &state.Marks[i]
}

func (p *accountPacer) recordRDDeclineVerdict(ctx context.Context, tx *sql.Tx, key answerKey, expires, now time.Time) error {
	answer := learnedAnswer{verdict: answerBlockedHash, expires: expires}
	if tx != nil {
		return p.persistAnswer(ctx, tx, key, answer, "null")
	}
	p.cacheAnswerLocked(key, answer, now)
	return nil
}

// A lost claim or cancellation before dispatch must not spend an add
// slot. Only undo this reservation, including on the shared account row.
func (p *accountPacer) refundKeepAdmission(ctx context.Context, at time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	p.mu.Lock()
	spacing := p.addSpacing
	if p.hasRDAddDB() {
		p.mu.Unlock()
	} else {
		defer p.mu.Unlock()
	}
	return p.updateRDAdds(ctx, spacing, func(_ context.Context, _ *sql.Tx, state *rdAddState) (bool, error) {
		i := slices.IndexFunc(state.KeepAdmissions, at.Equal)
		if i < 0 {
			return false, nil
		}
		state.KeepAdmissions = slices.Delete(state.KeepAdmissions, i, i+1)
		return true, nil
	})
}
