package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("debrid", 10, `
CREATE TABLE debrid_keep_admission (
  account TEXT PRIMARY KEY,
  state TEXT NOT NULL,
  expires_at BIGINT NOT NULL
);
CREATE INDEX debrid_keep_admission_expiry ON debrid_keep_admission(expires_at);`)
	// Keep counts an account's uncached adds of the last hour
	// (keepUncachedQuery): read by account and send time, so the count
	// costs the hour's claims, not the account's whole history.
	store.Register("debrid", 11, `CREATE INDEX debrid_claims_account_sent ON debrid_claims(account_fp, sent_at);`)
	// Like Play's add pacing: waits, not data worth restoring.
	store.RegisterBackupExcludedTable("debrid_keep_admission")
}

// keepAdmissionState is Keep's own record of adds on one account, shared
// by every node through the database: the wait refusals started, and the
// releases Keep does not send there again for a while. Play never reads
// it, and Keep's refusals write nothing Play reads.
type keepAdmissionState struct {
	Until    time.Time  `json:",omitzero"`  // no Keep add on the account before this
	Rung     int        `json:",omitempty"` // Real-Debrid: the next wait's step
	Refusals int        `json:",omitempty"` // other providers: refusals in a row
	Last     time.Time  `json:",omitzero"`  // the latest refusal
	Marks    []keepMark `json:",omitempty"`
	// Keep's allowance (keep_allowance.go): its adds in the last minute,
	// and its uncached adds in the last hour.
	Sends    []time.Time `json:",omitempty"`
	Uncached []time.Time `json:",omitempty"`
}

type keepMark struct {
	Hash  string
	Until time.Time
	At    time.Time // the refusal that set Level
	Level int       `json:",omitempty"`
}

// keepRefusalRules is what a refused Keep add leaves in Keep's own state,
// by the provider's answer: how long Keep does not send that release on
// the account again, and whether the refusal counts toward Keep's wait.
// Each value is Play's own for the same answer, so Keep is never quicker
// to retry than Play. Real-Debrid's add declines use keepRDRefusal.
var keepRefusalRules = []struct {
	err    error
	mark   time.Duration
	counts bool
}{
	{ErrAddRefused, addRefusedTTL, true}, // Play: entry.addRefused and markRefused
	{ErrBlocked, blockedHashTTL, false},  // Play: a blocked_hash or blocked_file answer
	{ErrTooLarge, answerHoldTTL, false},  // Play: a too_large answer
}

const keepMarkRecords = 256

func (s *keepAdmissionState) mark(hash string, until, at time.Time, level int) {
	s.Marks = slices.DeleteFunc(s.Marks, func(m keepMark) bool { return m.Hash == hash || !m.Until.After(at) && at.Sub(m.At) > rdAddMarkMemory })
	if len(s.Marks) >= keepMarkRecords {
		s.Marks = s.Marks[len(s.Marks)-keepMarkRecords+1:]
	}
	s.Marks = append(s.Marks, keepMark{Hash: hash, Until: until, At: at, Level: level})
}

func (s *keepAdmissionState) marked(hash string) (keepMark, bool) {
	i := slices.IndexFunc(s.Marks, func(m keepMark) bool { return m.Hash == hash })
	if i < 0 {
		return keepMark{}, false
	}
	return s.Marks[i], true
}

// keepRDRefusal is Real-Debrid's add decline for Keep (owner T85, T86):
// no Keep add there for 2 minutes, then one try; refused again 5, then 15
// minutes; a success, or two hours with no refusal, starts over. Only a
// refusal with no wait before it marks the release: 6 hours, a day, a week
// when refused again on a later day.
func (s *keepAdmissionState) keepRDRefusal(hash string, now time.Time) {
	if now.Sub(s.Last) >= rdAddDeclineRecentWindow {
		s.Rung = 0
	}
	steps := defaultRDAddHoldSteps
	if s.Rung == 0 {
		level := 0
		if m, ok := s.marked(hash); ok {
			level = m.Level
			if now.Sub(m.At) >= rdAddMarkNewDay {
				level = min(level+1, len(rdAddMarkTTLs)-1)
			}
		}
		s.mark(hash, now.Add(rdAddMarkTTLs[level]), now, level)
	}
	s.Until = now.Add(steps[min(s.Rung, len(steps)-1)])
	s.Rung = min(s.Rung+1, len(steps)-1)
	s.Last = now
}

// keepRefusal is any other provider's refusal for Keep: the release is
// marked for Play's duration; two refused adds within 15 minutes stop Keep
// there for 2 minutes, doubling to 15 (Play's entry.addRefused values).
func (s *keepAdmissionState) keepRefusal(hash string, now time.Time, mark time.Duration, counts bool) {
	s.mark(hash, now.Add(mark), now, 0)
	if !counts {
		return
	}
	if now.Sub(s.Last) > addPauseMax {
		s.Refusals = 0
	}
	s.Refusals++
	s.Last = now
	if s.Refusals >= 2 {
		s.Until = now.Add(min(addPauseMin<<min(s.Refusals-2, 3), addPauseMax))
	}
}

func (s *keepAdmissionState) expires() time.Time {
	at := s.Until
	if next := s.Last.Add(rdAddDeclineRecentWindow); next.After(at) {
		at = next
	}
	if n := len(s.Sends); n > 0 {
		at = later(at, s.Sends[n-1].Add(time.Minute))
	}
	if n := len(s.Uncached); n > 0 {
		at = later(at, s.Uncached[n-1].Add(time.Hour))
	}
	for _, m := range s.Marks {
		if m.Until.After(at) {
			at = m.Until
		}
		if next := m.At.Add(rdAddMarkMemory); next.After(at) {
			at = next
		}
	}
	return at
}

// errKeepMarked is a release Keep was refused on this account recently.
var errKeepMarked = fmt.Errorf("debrid: refused for Keep on this account recently: %w", ErrAddRefused)

// keepRefusalWait refuses a Keep add before anything is sent while Keep's
// own wait runs on the account or the release is marked for Keep.
func (s *Service) keepRefusalWait(ctx context.Context, e *entry, hash string, now time.Time) error {
	st, err := s.readKeepState(ctx, e)
	if err != nil {
		return err
	}
	if now.Before(st.Until) {
		return keepWaitError(e.config().Kind, st.Until)
	}
	if m, ok := st.marked(hash); ok && now.Before(m.Until) {
		return errKeepMarked
	}
	return nil
}

// noteKeepOutcome records the provider's answer to a Keep add it was
// sent, in Keep's state only.
func (s *Service) noteKeepOutcome(ctx context.Context, e *entry, hash string, err error) error {
	now := s.now()
	if err == nil {
		// Most successes have nothing to reset: read before writing.
		if st, rerr := s.readKeepState(ctx, e); rerr != nil || st.Rung == 0 && st.Refusals == 0 {
			return rerr
		}
		return s.updateKeepState(ctx, e, func(st *keepAdmissionState) bool {
			changed := st.Rung != 0 || st.Refusals != 0
			st.Rung, st.Refusals = 0, 0
			return changed
		})
	}
	if errors.Is(err, errAddNameSkipped) || errors.Is(err, errAddsPaused) {
		return nil // nothing was asked of the provider
	}
	rd := e.config().Kind == config.DebridRealDebrid && errors.Is(err, ErrAddRefused)
	for _, rule := range keepRefusalRules {
		if !rd && !errors.Is(err, rule.err) {
			continue
		}
		return s.updateKeepState(ctx, e, func(st *keepAdmissionState) bool {
			if rd {
				st.keepRDRefusal(hash, now)
			} else {
				st.keepRefusal(hash, now, rule.mark, rule.counts)
			}
			return true
		})
	}
	return nil
}

// keepMemory is Keep's state without a database, per account.
type keepMemory struct {
	mu       sync.Mutex
	accounts map[string]keepAdmissionState
}

func (s *Service) readKeepState(ctx context.Context, e *entry) (keepAdmissionState, error) {
	if s.db == nil {
		s.keepMemory.mu.Lock()
		defer s.keepMemory.mu.Unlock()
		return s.keepMemory.accounts[e.accountFP()], nil
	}
	return readKeepState(ctx, s.db, e.accountFP())
}

func readKeepState(ctx context.Context, db store.Querier, account string) (keepAdmissionState, error) {
	var st keepAdmissionState
	var data string
	err := db.QueryRowContext(ctx, `SELECT state FROM debrid_keep_admission WHERE account=?`, account).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("debrid: read Keep admission: %w", err)
	}
	if err := json.Unmarshal([]byte(data), &st); err != nil {
		return st, fmt.Errorf("debrid: decode Keep admission: %w", err)
	}
	return st, nil
}

// updateKeepState changes e's Keep state under the account's lock, on
// every node when there is a database.
func (s *Service) updateKeepState(ctx context.Context, e *entry, update func(*keepAdmissionState) bool) error {
	account := e.accountFP()
	if s.db == nil {
		s.keepMemory.mu.Lock()
		defer s.keepMemory.mu.Unlock()
		if s.keepMemory.accounts == nil {
			s.keepMemory.accounts = map[string]keepAdmissionState{}
		}
		st := s.keepMemory.accounts[account]
		if update(&st) {
			s.keepMemory.accounts[account] = st
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("debrid: begin Keep admission: %w", err)
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "debrid-keep-admission:"+account); err != nil {
		return fmt.Errorf("debrid: lock Keep admission: %w", err)
	}
	st, err := readKeepState(ctx, tx, account)
	if err != nil || !update(&st) {
		return err
	}
	payload, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_keep_admission(account,state,expires_at) VALUES(?,?,?)
ON CONFLICT(account) DO UPDATE SET state=excluded.state,expires_at=excluded.expires_at`, account, string(payload), st.expires().Unix()); err != nil {
		return fmt.Errorf("debrid: store Keep admission: %w", err)
	}
	return tx.Commit()
}
