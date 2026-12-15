package state

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("state", 22, `
ALTER TABLE state_watch ADD COLUMN reading_action_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE state_watch ADD COLUMN reading_client_observed_at INTEGER NOT NULL DEFAULT 0;`)
	store.Register("state", 12, `
ALTER TABLE state_watch ADD COLUMN reading_locator TEXT NOT NULL DEFAULT '';
ALTER TABLE state_watch ADD COLUMN reading_fraction REAL NOT NULL DEFAULT 0;
ALTER TABLE state_watch ADD COLUMN reading_label TEXT NOT NULL DEFAULT '';
ALTER TABLE state_watch ADD COLUMN reading_observed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE state_watch ADD COLUMN reading_updated_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX state_watch_reading_inprogress ON state_watch(user_id, last_viewed_at DESC, updated_at DESC) WHERE reading_locator <> '' AND reading_fraction > 0 AND reading_fraction < 0.98;`)
}

const (
	// ReadingCompletedThreshold is the fraction at which a book is marked read.
	ReadingCompletedThreshold = core.ReadingCompletedThreshold
	// ReadingObservedMaxSkew clamps client-supplied observedAt timestamps so a
	// skewed clock cannot pin future reading progress.
	ReadingObservedMaxSkew = 5 * time.Minute
)

var _ core.ReadingState = (*State)(nil)

// ErrInvalidReadingProgress reports malformed reading progress arguments.
var ErrInvalidReadingProgress = errors.New("state: invalid reading progress")

func isReadingInProgress(r *core.ReadingProgress) bool {
	return r != nil && r.Locator != "" && r.Fraction > 0 && r.Fraction < ReadingCompletedThreshold
}

func scanReading(locator string, fraction float64, label string, observedNS, updatedNS int64) *core.ReadingProgress {
	if locator == "" {
		return nil
	}
	return &core.ReadingProgress{
		Locator:    locator,
		Fraction:   fraction,
		Label:      label,
		ObservedAt: unixTime(observedNS),
		UpdatedAt:  unixTime(updatedNS),
	}
}

func readingColumns(r *core.ReadingProgress) (locator string, fraction float64, label string, observedNS, updatedNS int64) {
	if r == nil || r.Locator == "" {
		return "", 0, "", 0, 0
	}
	return r.Locator, r.Fraction, r.Label, unixNano(r.ObservedAt), unixNano(r.UpdatedAt)
}

// Explicit watch actions set a cutoff independent of the saved position.
func (r *row) recordReadingAction(at time.Time) {
	if at.After(r.readingActionAt) {
		r.readingActionAt = at
	}
	r.readingClientObservedAt = 0
}

func readingObservation(obs time.Time) time.Time {
	// Legacy rows store signed Unix nanoseconds, with zero meaning unset.
	// Clamp out-of-range dates before storing them so an old clock stays old.
	if ns := obs.UnixNano(); !time.Unix(0, ns).Equal(obs) {
		if obs.Before(time.Unix(0, 0)) {
			return time.Unix(0, math.MinInt64).UTC()
		}
		return time.Unix(0, math.MaxInt64).UTC()
	} else if ns == 0 {
		return time.Unix(0, -1).UTC()
	}
	return obs.UTC()
}

// ignoresReadingObservation orders timestamped writes. Different payloads at
// the same time can be page turns from a low-resolution clock and win on arrival.
func (r row) ignoresReadingObservation(obs time.Time, clientNS int64, locator string, fraction float64, label string) bool {
	if !r.readingActionAt.IsZero() && !obs.After(r.readingActionAt) {
		return true
	}
	current := r.ws.Reading
	if current == nil {
		return false
	}
	// Before timestamps were checked, old dates could wrap beyond the maximum
	// permitted at save time. Let a valid report replace that position.
	if !current.UpdatedAt.IsZero() && current.ObservedAt.After(current.UpdatedAt.Add(ReadingObservedMaxSkew)) {
		return false
	}
	if obs.Before(current.ObservedAt) {
		return true
	}
	sameObservation := clientNS == r.readingClientObservedAt ||
		(r.readingClientObservedAt == 0 && obs.Equal(current.ObservedAt))
	return sameObservation && locator == current.Locator && fraction == current.Fraction && label == current.Label
}

// SetReadingProgress stores per-user reading progress for a book item on
// state_watch.
//
// Ordering:
//   - When ObservedAt is non-zero, it is clamped to now + 5 min; updates whose
//     clamped ObservedAt is earlier than the saved observation or at or before
//     the last manual watch action are ignored. Exact retries are no-ops.
//   - When ObservedAt is zero, the update wins on arrival (reading_observed_at
//     is stamped with server now).
//
// Completion:
//   - Fraction >= 0.98 marks the book played (increments view_count once and
//     sets counted = true). Completion is sticky until Unscrobble clears it.
func (s *State) SetReadingProgress(ctx context.Context, userID int64, key core.RatingKey, progress core.ReadingProgress) error {
	locator := strings.TrimSpace(progress.Locator)
	if locator == "" || math.IsNaN(progress.Fraction) || math.IsInf(progress.Fraction, 0) || progress.Fraction < 0 || progress.Fraction > 1 {
		return ErrInvalidReadingProgress
	}
	label := strings.TrimSpace(progress.Label)
	if err := s.applyPendingReadingActions(ctx, userID, key); err != nil {
		return err
	}
	return s.update(ctx, userID, []core.RatingKey{key}, func(cur *row, now time.Time) (bool, bool, []Event) {
		effectiveObserved := now
		var clientNS int64
		if !progress.ObservedAt.IsZero() {
			obs := readingObservation(progress.ObservedAt)
			clientNS = obs.UnixNano()
			effectiveObserved = obs
			if maxObs := now.Add(ReadingObservedMaxSkew); obs.After(maxObs) {
				effectiveObserved = maxObs
			}
			if cur.ignoresReadingObservation(effectiveObserved, clientNS, locator, progress.Fraction, label) {
				cur.skipSave = true
				return false, false, nil
			}
		}

		cur.readingClientObservedAt = clientNS
		cur.ws.Reading = &core.ReadingProgress{
			Locator:    locator,
			Fraction:   progress.Fraction,
			Label:      label,
			ObservedAt: effectiveObserved,
			UpdatedAt:  now,
		}
		cur.ws.LastViewedAt = now
		cur.ws.UpdatedAt = now
		cur.watchAt = now

		completed := false
		if progress.Fraction >= ReadingCompletedThreshold {
			if !cur.counted {
				if cur.ws.ViewCount == 0 {
					cur.ws.ViewCount = 1
				} else {
					cur.ws.ViewCount++
				}
				completed = true
			}
			cur.counted = true
		} else if progress.Fraction > 0 {
			cur.restoreReadingContinue = true
		}

		ev := Event{
			Kind:      EventProgress,
			UserID:    userID,
			Key:       cur.ws.Key,
			Fraction:  progress.Fraction,
			Completed: completed,
			At:        now,
		}
		evs := []Event{ev}
		if completed {
			comp := ev
			comp.Kind = EventCompleted
			evs = append(evs, comp)
		}
		return completed, completed, evs
	})
}

// Standalone manual watch actions may still be queued when the next page
// arrives. Apply the retained chain for this key before ordering that page.
func (s *State) applyPendingReadingActions(ctx context.Context, uid int64, key core.RatingKey) error {
	if s.pending == nil {
		return nil
	}
	k := progressKey{uid, key}
	w, ok := s.pending.snapshot(uid, []core.RatingKey{key})[key]
	if !ok {
		return nil
	}
	for action := &w.progress; action != nil; action = action.before {
		if action.kind == watchScrobble || action.kind == watchUnscrobble {
			if err := s.pending.apply(ctx, k, w); err != nil {
				return err
			}
			s.pending.acknowledge(k, w)
			break
		}
	}
	return nil
}
