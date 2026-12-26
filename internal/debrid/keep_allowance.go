package debrid

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// keepPace is Keep's add allowance on one account of a provider kind, on
// top of the provider's own pacing that Play's adds use too. Its windows
// live in Keep's state row, so every node shares them and a restart keeps
// them. Play never reads them.
type keepPace struct {
	perMinute int  // Keep's adds a minute; 0: only the provider's pacing applies
	spaced    bool // Real-Debrid: the cached-add spacing between Keep's adds
	// TorBox: Keep's uncached adds an hour, and the account's uncached adds
	// an hour (Play's and Keep's) past which Keep sends none.
	uncachedShare, uncachedTotal int
}

// Keep's numbers. Each is sourced; where a provider limit is shared with
// Play, Keep takes at most half of it (our choice), and Play never counts
// Keep's use. Kinds without a sourced number have no entry: Keep stays
// off there (SetKeepAdds refuses them).
//
//	Real-Debrid, with a cached hint: Play's cached-add pace, 24 a minute
//	at least 2.5 s apart, in Keep's own window (Play's hinted window is
//	separate and untouched). Without a hint: Play's add ledger keeps
//	Keep's adds 20 s apart (the measured add spacing), as on beta.
//	TorBox: 80 adds a minute (a reference client's measured per-endpoint
//	limit, and under 125, half the 250 requests a minute the reference
//	clients pace at). Uncached adds: 30 of the
//	provider's 60 an hour per key; none while Play's and Keep's together
//	reach 60.
//	Offcloud: 125 adds a minute (half the reference clients' 250).
//	Shared minute windows (Real-Debrid without a hint, and the 12 adds
//	a minute of AllDebrid, Debrid-Link and Torrin) model the provider's
//	rate, so Keep's adds count in them; Keep takes at most its background
//	share, a third (4 of 12), under the half rule, and none while a Play
//	waits, which leaves Play at least the other 8.
//	AllDebrid: Play's add pacing; Keep adds only while fewer than 15 of
//	the 30 active magnets the provider allows are downloading
//	(keepADActiveShare).
const (
	keepTorBoxAddsPerMinute   = 80
	keepTorBoxUncachedShare   = 30
	keepTorBoxUncachedPerHour = 60
	keepOffcloudAddsPerMinute = 125
	keepADActiveShare         = 15
)

func keepPaceFor(kind string, hinted bool) (keepPace, bool) {
	switch kind {
	case config.DebridRealDebrid:
		if hinted {
			return keepPace{perMinute: rdHintedAddsPerMinute, spaced: true}, true
		}
		return keepPace{}, true
	case config.DebridTorBox:
		return keepPace{perMinute: keepTorBoxAddsPerMinute, uncachedShare: keepTorBoxUncachedShare, uncachedTotal: keepTorBoxUncachedPerHour}, true
	case config.DebridOffcloud:
		return keepPace{perMinute: keepOffcloudAddsPerMinute}, true
	case config.DebridAllDebrid:
		return keepPace{}, true
	}
	return keepPace{}, false // unmeasured: Debrid-Link, Premiumize, Debridge, Torrin, plugins
}

// ErrKeepUnmeasured is a provider kind without sourced numbers for Keep.
var ErrKeepUnmeasured = errors.New("debrid: no measured Keep pace for this provider")

// errKeepPaced is Keep's own allowance used up for now.
var errKeepPaced = fmt.Errorf("debrid: Keep's add allowance on this account is used for now: %w", core.ErrWaitingForSlot)

func keepPacedUntil(kind string, until time.Time) error {
	return &core.SourceCooldownError{Account: kind, Until: until, Cause: errKeepPaced}
}

// keepOwnPaceKey marks a Keep add paced by Keep's own window, which Play's
// add ledger does not count (Real-Debrid with a cached hint).
type keepOwnPaceKey struct{}

func keepOwnPaced(ctx context.Context) bool {
	own, _ := ctx.Value(keepOwnPaceKey{}).(bool)
	return own && keepTicketOf(ctx) != nil
}

// reserveKeepAdd takes one add from Keep's allowance on e, and an uncached
// add when download may add an uncached torrent. It returns the
// reservation's time for refundKeepAdd, zero when nothing was taken.
func (s *Service) reserveKeepAdd(ctx context.Context, e *entry, pace keepPace, download bool, now time.Time) (time.Time, error) {
	uncached := download && pace.uncachedShare > 0
	if pace.perMinute == 0 && !uncached {
		return time.Time{}, nil
	}
	var playUncached int
	if uncached {
		if s.db == nil {
			// Play's uncached adds are counted from the claims record.
			return time.Time{}, keepPacedUntil(e.config().Kind, now.Add(time.Hour))
		}
		n, err := s.playUncachedAdds(ctx, e, now)
		if err != nil {
			return time.Time{}, err
		}
		playUncached = n
	}
	spacing := time.Duration(0)
	if pace.spaced && e.api != nil {
		e.api.mu.Lock()
		spacing = e.api.hintedAddSpacing
		e.api.mu.Unlock()
	}
	var wait time.Time
	err := s.updateKeepState(ctx, e, func(st *keepAdmissionState) bool {
		st.Sends = keepWindow(st.Sends, now, time.Minute)
		st.Uncached = keepWindow(st.Uncached, now, time.Hour)
		if n := len(st.Sends); pace.perMinute > 0 && n >= pace.perMinute {
			wait = st.Sends[n-pace.perMinute].Add(time.Minute)
		}
		if n := len(st.Sends); spacing > 0 && n > 0 && now.Before(st.Sends[n-1].Add(spacing)) {
			wait = later(wait, st.Sends[n-1].Add(spacing))
		}
		if uncached {
			if n := len(st.Uncached); n >= pace.uncachedShare {
				wait = later(wait, st.Uncached[n-pace.uncachedShare].Add(time.Hour))
			}
			if len(st.Uncached)+playUncached >= pace.uncachedTotal {
				// Play's adds leave the window as the hour passes.
				wait = later(wait, now.Add(time.Minute))
			}
		}
		if !wait.IsZero() {
			return false
		}
		if pace.perMinute > 0 {
			st.Sends = append(st.Sends, now)
		}
		if uncached {
			st.Uncached = append(st.Uncached, now)
		}
		return true
	})
	if err != nil {
		return time.Time{}, err
	}
	if !wait.IsZero() {
		return time.Time{}, keepPacedUntil(e.config().Kind, wait)
	}
	return now, nil
}

// refundKeepAdd gives back a reservation no add request used.
func (s *Service) refundKeepAdd(ctx context.Context, e *entry, at time.Time) error {
	if at.IsZero() {
		return nil
	}
	return s.updateKeepState(ctx, e, func(st *keepAdmissionState) bool {
		changed := false
		drop := func(times []time.Time) []time.Time {
			if i := slices.IndexFunc(times, at.Equal); i >= 0 {
				changed = true
				return slices.Delete(times, i, i+1)
			}
			return times
		}
		st.Sends, st.Uncached = drop(st.Sends), drop(st.Uncached)
		return changed // nothing to give back (already given, or expired): no write
	})
}

// keepUncachedQuery counts an account's uncached adds since a time, Keep's
// own lanes left out.
const keepUncachedQuery = `SELECT COUNT(*) FROM debrid_claims WHERE account_fp=? AND sent_at>=? AND cached_only=0
AND state NOT IN ('refused','not-added') AND outcome<>'ready' AND lane NOT IN (?,?)`

// playUncachedAdds counts the account's adds in the last hour that were
// not Keep's, may have added an uncached torrent, and were sent: the
// claims record, as committed.
func (s *Service) playUncachedAdds(ctx context.Context, e *entry, now time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, keepUncachedQuery, e.accountFP(), now.Add(-time.Hour).UnixMilli(), "keep-add", "kept-put-back").Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("debrid: count uncached adds: %w", err)
	}
	return n, nil
}

func keepWindow(times []time.Time, now time.Time, span time.Duration) []time.Time {
	return slices.DeleteFunc(times, func(at time.Time) bool { return !now.Before(at.Add(span)) || at.After(now.Add(span)) })
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// keepADActiveFull reports, for a Keep add on AllDebrid, that the account
// already has keepADActiveShare magnets downloading: Keep adds nothing
// that could take one of the rest. ms is the listing the upload reads
// anyway.
func keepADActiveFull(ctx context.Context, ms []adListed) bool {
	if !keepSent(ctx) {
		return false
	}
	active := 0
	for _, m := range ms {
		if m.StatusCode != nil && *m.StatusCode < adStatusReady {
			active++
		}
	}
	return active >= keepADActiveShare
}
