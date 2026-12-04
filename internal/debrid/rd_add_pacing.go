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
	store.RegisterLocalTable("debrid_rd_add_pacing")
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

	var next time.Time
	err := p.updateRDAdds(ctx, func(_ context.Context, _ *sql.Tx, state *rdAddState) (bool, error) {
		// Recheck the clock after acquiring the shared lock.
		now := time.Now()
		if now.Before(state.Until) {
			return false, errRDAddPaused
		}
		next = state.reserve(now, p.addSpacing, background)
		return next.IsZero(), nil
	})
	return next, err
}

func (s *rdAddState) reserve(now time.Time, spacing time.Duration, background bool) time.Time {
	if n := len(s.Admissions); n != 0 {
		if next := s.Admissions[n-1].Add(spacing); now.Before(next) {
			return next
		}
	}
	return reserveMinuteWindow(&s.Admissions, now, 12, background)
}

// updateRDAdds runs under p.mu. The database is authoritative when present.
// A failed reservation never issues a POST against an unknown account state.
func (p *accountPacer) updateRDAdds(ctx context.Context, update func(context.Context, *sql.Tx, *rdAddState) (bool, error)) error {
	if p.answers == nil || p.answers.db == nil {
		_, err := update(ctx, nil, &p.rdAdds)
		return err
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
	var state rdAddState
	var data string
	err = tx.QueryRowContext(ctx, `SELECT state FROM debrid_rd_add_pacing WHERE account=?`, p.identity).Scan(&data)
	switch {
	case err == nil:
		if err := json.Unmarshal([]byte(data), &state); err != nil {
			return fmt.Errorf("real-debrid: decode add pacing: %w", err)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("real-debrid: read add pacing: %w", err)
	}
	changed, err := update(ctx, tx, &state)
	if err != nil || !changed {
		return err
	}
	expiry := state.Until
	if n := len(state.Admissions); n != 0 {
		if next := state.Admissions[n-1].Add(max(time.Minute, p.addSpacing)); next.After(expiry) {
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
	return tx.Commit()
}

func (p *accountPacer) noteRDAddSuccess(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.updateRDAdds(ctx, func(_ context.Context, _ *sql.Tx, state *rdAddState) (bool, error) {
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
	defer p.mu.Unlock()
	var held bool
	var until time.Time
	err := p.updateRDAdds(ctx, func(ctx context.Context, tx *sql.Tx, state *rdAddState) (bool, error) {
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
		steps := p.addHoldSteps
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
		return p.persistAnswer(ctx, tx, key, answer, []byte("null"), now)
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
