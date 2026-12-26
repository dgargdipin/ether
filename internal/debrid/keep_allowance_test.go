package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Keep's numbers, per provider kind: each sourced, or no entry (Keep
// cannot be switched on there).
func TestKeepPaceTable(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		hinted   bool
		want     keepPace
		measured bool
	}{
		{config.DebridRealDebrid, true, keepPace{perMinute: 24, spaced: true}, true},
		{config.DebridRealDebrid, false, keepPace{}, true}, // Play's add ledger: 20 s apart
		{config.DebridTorBox, false, keepPace{perMinute: 80, uncachedShare: 30, uncachedTotal: 60}, true},
		{config.DebridOffcloud, false, keepPace{perMinute: 125}, true},
		{config.DebridAllDebrid, false, keepPace{}, true}, // Play's pacing; 15 of 30 active
		{config.DebridDebridLink, false, keepPace{}, false},
		{config.DebridPremiumize, false, keepPace{}, false},
		{config.DebridDebridge, false, keepPace{}, false},
		{config.DebridEasyDebrid, false, keepPace{}, false},
		{config.DebridDebrider, false, keepPace{}, false},
		{config.DebridTorrin, false, keepPace{}, false},
		{"plugin", false, keepPace{}, false},
		{"plugin:x", false, keepPace{}, false}, // a plugin's own kind: the same class
	} {
		got, measured := keepPaceFor(tc.kind, tc.hinted)
		if got != tc.want || measured != tc.measured {
			t.Errorf("%s hinted=%v: %+v measured=%v", tc.kind, tc.hinted, got, measured)
		}
		s := &Service{}
		if err := s.SetKeepAdds(true, tc.kind); (err == nil) != tc.measured || s.keepAdds.enabled(tc.kind) != tc.measured {
			t.Errorf("%s: switching on: %v", tc.kind, err)
		}
	}
	if keepADActiveShare*2 != 30 || keepTorBoxUncachedShare*2 != keepTorBoxUncachedPerHour {
		t.Error("Keep's shares are half of the provider limits")
	}
}

// The allowance per minute, the Real-Debrid cached-add spacing, and that
// both live in the database: another node, or this one after a restart,
// sees them.
func TestKeepAllowanceWindows(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		hinted  bool
		limit   int
		spacing time.Duration
	}{
		{config.DebridTorBox, false, 80, 0},
		{config.DebridOffcloud, false, 125, 0},
		// The owner's spacing of 1 s: the 24 a minute binds before it.
		{config.DebridRealDebrid, true, 24, time.Second},
	} {
		for _, side := range []string{"memory", "database"} {
			t.Run(tc.kind+"/"+side, func(t *testing.T) {
				f := newLifecycle(t, tc.kind, "ready")
				var db = store.OpenTest(t)
				if side == "memory" {
					db = nil
				}
				s := f.service(db, nil)
				spaced := func(s *Service) *Service {
					if p := s.active()[0].api; p != nil && tc.spacing > 0 {
						p.mu.Lock()
						p.hintedAddSpacing = tc.spacing
						p.mu.Unlock()
					}
					return s
				}
				s = spaced(s)
				pace, _ := keepPaceFor(tc.kind, tc.hinted)
				now := f.clock.now()
				step := max(tc.spacing, time.Millisecond)
				for i := range tc.limit {
					if _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, now.Add(time.Duration(i)*step)); err != nil {
						t.Fatalf("add %d: %v", i, err)
					}
				}
				if tc.spacing > 0 {
					if _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, now.Add(time.Duration(tc.limit)*step-time.Millisecond)); !errors.Is(err, errKeepPaced) {
						t.Fatalf("inside the spacing: %v", err)
					}
				}
				if side == "database" {
					s = spaced(f.service(db, nil)) // a restart, or another node
				}
				last := now.Add(time.Duration(tc.limit) * step)
				_, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, last)
				if want := now.Add(time.Minute); !errors.Is(err, errKeepPaced) || side == "database" && !core.SourceRetryAt(err).Equal(want) {
					t.Fatalf("add %d: %v, want a wait until %v", tc.limit+1, err, want)
				}
				if side == "memory" {
					return
				}
				if _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, now.Add(time.Minute)); err != nil {
					t.Fatalf("after the minute: %v", err)
				}
			})
		}
	}
}

// TorBox's 60 uncached adds an hour per key: Keep at most 30, none while
// Play's and Keep's together reach 60. Play's are read from the claims
// record and never limited by Keep's.
func TestKeepTorBoxUncached(t *testing.T) {
	for _, play := range []int{0, 25, 40, 60} {
		t.Run(fmt.Sprint(play), func(t *testing.T) {
			db := store.OpenTest(t)
			f := newLifecycle(t, config.DebridTorBox, "ready")
			s := f.service(db, nil)
			e := s.active()[0]
			now := f.clock.now()
			for i := range play {
				if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("play-%d", i), "account", "torbox", e.accountFP(), keepHash(i), "", "", "play", "acquire", "download", 0, "acked", now.Add(-30*time.Minute).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			// Not counted: an hour old, cached-only, refused, not added,
			// another account, Keep's own lanes.
			for i, row := range [][]any{
				{e.accountFP(), 0, "acked", now.Add(-61 * time.Minute), "play"},
				{e.accountFP(), 1, "acked", now, "play"},
				{e.accountFP(), 0, "refused", now, "play"},
				{e.accountFP(), 0, "not-added", now, "play"},
				{"other", 0, "acked", now, "play"},
				{e.accountFP(), 0, "acked", now, "keep-add"},
				{e.accountFP(), 0, "acked", now, "kept-put-back"},
			} {
				if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("x-%d", i), "account", "torbox", row[0], keepHash(i), "", "", row[4], "acquire", "download", row[1], row[2], row[3].(time.Time).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			counted := play
			if play == 60 {
				// A download add that found the torrent cached is not uncached.
				if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET outcome='ready' WHERE claim_id='play-0'`); err != nil {
					t.Fatal(err)
				}
				counted--
			}
			pace, _ := keepPaceFor(config.DebridTorBox, false)
			sent := 0
			for i := range 40 {
				if _, err := s.reserveKeepAdd(t.Context(), e, pace, true, now.Add(time.Duration(i)*time.Second)); err == nil {
					sent++
				} else if !errors.Is(err, errKeepPaced) {
					t.Fatal(err)
				}
			}
			if want := min(30, 60-counted); sent != want {
				t.Fatalf("with %d uncached Play adds Keep sent %d uncached, want %d", counted, sent, want)
			}
		})
	}
	// The hour includes its first instant: a Play add sent exactly an hour
	// ago is counted, one a millisecond older is not.
	db := store.OpenTest(t)
	f := newLifecycle(t, config.DebridTorBox, "ready")
	edge := f.service(db, nil)
	e := edge.active()[0]
	now := f.clock.now()
	for i, at := range []time.Time{now.Add(-time.Hour), now.Add(-time.Hour - time.Millisecond)} {
		if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("edge-%d", i), "account", "torbox", e.accountFP(), keepHash(i), "", "", "play", "acquire", "download", 0, "acked", at.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := edge.playUncachedAdds(t.Context(), e, now); err != nil || n != 1 {
		t.Fatalf("uncached Play adds at the hour's edge: %d, %v (want 1)", n, err)
	}
	// Without a database Play's uncached adds cannot be counted: none.
	f = newLifecycle(t, config.DebridTorBox, "ready")
	s := f.service(nil, nil)
	pace, _ := keepPaceFor(config.DebridTorBox, false)
	if _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, true, f.clock.now()); !errors.Is(err, errKeepPaced) {
		t.Fatalf("uncached without a database: %v", err)
	}
}

// An add that sent nothing gives its allowance back; one that was sent
// keeps it. Restores (put-backs) take from the same allowance, so they
// trickle instead of bursting.
func TestKeepAllowanceRefundAndRestores(t *testing.T) {
	f := newLifecycle(t, config.DebridOffcloud, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	e := s.active()[0]
	add := func(h string, recheck func(context.Context) error) error {
		f.hash.Store(h)
		_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeRestore, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: h, Name: "Film"}, Download: true, Recheck: recheck}))
		return err
	}
	if err := add(keepHash(0), func(context.Context) error { return errors.New("no longer wanted") }); !errors.Is(err, ErrKeepVetoed) {
		t.Fatal(err)
	}
	st, _ := s.readKeepState(t.Context(), e)
	if len(st.Sends) != 0 || f.adds.Load() != 0 {
		t.Fatalf("vetoed add kept its allowance: %d, sent %d", len(st.Sends), f.adds.Load())
	}
	if err := add(keepHash(1), nil); err != nil {
		t.Fatal(err)
	}
	st, _ = s.readKeepState(t.Context(), e)
	if len(st.Sends) != 1 || f.adds.Load() != 1 {
		t.Fatalf("sent add: allowance %d, sent %d", len(st.Sends), f.adds.Load())
	}
	// Fill the minute, then one more restore waits.
	if err := s.updateKeepState(t.Context(), e, func(st *keepAdmissionState) bool {
		for len(st.Sends) < keepOffcloudAddsPerMinute {
			st.Sends = append(st.Sends, f.clock.now())
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := add(keepHash(2), nil); !errors.Is(err, errKeepPaced) || f.adds.Load() != 1 {
		t.Fatalf("restore past the allowance: %v, sent %d", err, f.adds.Load())
	}
}

// AllDebrid: Keep adds only while fewer than 15 magnets are downloading on
// the account; Play is not limited by it.
func TestKeepAllDebridActiveShare(t *testing.T) {
	for _, downloading := range []int32{14, 15, 29} {
		t.Run(fmt.Sprint(downloading), func(t *testing.T) {
			f := newLifecycle(t, config.DebridAllDebrid, "ready")
			s := keepAll(f.service(nil, nil))
			f.downloading.Store(downloading)
			_, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: true}))
			if full := downloading >= keepADActiveShare; full != errors.Is(err, errKeepPaced) || full && f.adds.Load() != 0 {
				t.Fatalf("Keep with %d downloading: %v, sent %d", downloading, err, f.adds.Load())
			}
			adds := f.adds.Load()
			f.hash.Store(keepHash(9))
			if err := f.run(core.WithExplicitPlay(t.Context()), s); err != nil && !errors.Is(err, ErrPending) || f.adds.Load() == adds {
				t.Fatalf("Play with %d downloading: %v, sent %d", downloading, err, f.adds.Load()-adds)
			}
		})
	}
}

// Real-Debrid: a Keep add with a cached hint is paced by Keep's own window
// and leaves Play's add ledger as it was; one without a hint is kept 20 s
// apart in Play's ledger, as on beta. Either way it respects the account's
// decline wait (set by Play's 451 / code 35 refusals): the hint changes
// only Keep's spacing and allowance. While a wait runs no Keep add leaves,
// hinted or not, whatever its purpose or format; an explicit Play still
// may when the wait lets Play through. The Keep add's allowance is given
// back, Play's ledger, wait, rung and marks stay as they were, and the
// error says when to retry. Once the wait is over every caller adds. With
// a database the wait is read as another node wrote it; the mark is on
// another release, so the wait is the account's.
func TestKeepRealDebridLedgers(t *testing.T) {
	declined := strings.Repeat("cd", 20) // the release whose add was declined
	for _, side := range []string{"memory", "database"} {
		for _, wait := range []string{"none", "play-open", "play-closed", "expired"} {
			for _, caller := range []string{"keep-hinted", "keep-restore", "keep-backup", "keep", "play"} {
				for _, upload := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/upload=%t", side, wait, caller, upload), func(t *testing.T) {
						f := newLifecycle(t, config.DebridRealDebrid, "ready")
						var db *sql.DB
						if side == "database" {
							db = store.OpenTest(t)
						}
						s := keepAll(f.service(db, nil))
						s.SetKeepBackup(true)
						writer := s
						if db != nil {
							writer = f.service(db, nil) // another node
						}
						now := time.Now()
						seeded := rdAddState{Rung: 1, LastRefusal: now, Marks: []rdAddMark{{Hash: declined, Level: 1, At: now}}}
						switch wait {
						case "play-open":
							seeded.Until, seeded.AllowPlay = now.Add(10*time.Minute), true
						case "play-closed":
							seeded.Until = now.Add(10 * time.Minute)
						case "expired":
							seeded.Until, seeded.LastRefusal, seeded.Marks[0].At = now.Add(-time.Minute), now.Add(-2*time.Minute), now.Add(-2*time.Minute)
						}
						if wait != "none" {
							if err := writer.active()[0].api.updateRDAdds(t.Context(), 0, func(_ context.Context, _ *sql.Tx, st *rdAddState) (bool, error) {
								*st = seeded
								return true, nil
							}); err != nil {
								t.Fatal(err)
							}
						}
						e := s.active()[0]
						rdState := func() string {
							var st rdAddState
							if db != nil {
								var err error
								if st, err = e.api.readAddAdmission(t.Context()); err != nil {
									t.Fatal(err)
								}
							} else {
								e.api.mu.Lock()
								st = e.api.rdAdds
								e.api.mu.Unlock()
							}
							out, _ := json.Marshal(st)
							return string(out)
						}
						before, playBefore := rdState(), playState(t, s, f.clock.now(), testHash, declined)
						var data []byte
						if upload {
							data = []byte("d4:infod4:name4:Filmee")
						}
						var err error
						hinted := caller != "keep" && caller != "play"
						if caller == "play" {
							_, err = s.acquireOn(core.WithExplicitPlay(t.Context()), e, Payload{InfoHash: testHash, Magnet: bareMagnet(testHash), torrentData: data}, acquireReq(false).Choose, true, false)
						} else {
							rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}
							if upload {
								rel.SetTorrentSource(bareMagnet(testHash), data)
							}
							req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true, Hinted: hinted})
							switch caller {
							case "keep-restore":
								req.Purpose = KeepPurposeRestore
							case "keep-backup":
								req.Backup, req.Download = true, false
							}
							_, err = s.AcquireForKeep(t.Context(), e.config().ID, req)
						}
						keep, kerr := s.readKeepState(t.Context(), e)
						if kerr != nil {
							t.Fatal(kerr)
						}
						if caller != "play" {
							// Everything Play reads before an add (pauses, refusal
							// marks, answers, the add wait and marks), whatever
							// the outcome.
							if after := playState(t, s, f.clock.now(), testHash, declined); after != playBefore {
								t.Errorf("a Keep add changed Play's state:\n%s\nwas\n%s", after, playBefore)
							}
						}
						if wait == "play-closed" || wait == "play-open" && caller != "play" {
							var retry *core.DebridThrottleError
							if f.adds.Load() != 0 || !errors.As(err, &retry) || !retry.Until.Equal(seeded.Until) {
								t.Fatalf("an add during the decline wait: %v, sent %d (want held until %v)", err, f.adds.Load(), seeded.Until)
							}
							if after := rdState(); after != before {
								t.Errorf("Play's add state changed:\n%s\nwas\n%s", after, before)
							}
							if len(keep.Sends) != 0 {
								t.Errorf("Keep's allowance was not given back: %d sends", len(keep.Sends))
							}
							return
						}
						if err != nil || f.adds.Load() != 1 {
							t.Fatalf("add: %v, sent %d", err, f.adds.Load())
						}
						switch {
						case hinted:
							if after := rdState(); after != before || len(keep.Sends) != 1 {
								t.Errorf("hinted: Play's ledger %s (was %s), Keep's sends %d", after, before, len(keep.Sends))
							}
						case caller == "keep":
							var play rdAddState
							_ = json.Unmarshal([]byte(rdState()), &play)
							if len(play.KeepAdmissions) != 1 || len(keep.Sends) != 0 {
								t.Errorf("unhinted: Play's ledger %+v, Keep's sends %d", play, len(keep.Sends))
							}
						}
					})
				}
			}
		}
	}
}

// Shared per-minute add windows (Real-Debrid without a hint; the generic
// window of AllDebrid, Debrid-Link and Torrin) model the provider's own
// rate, so Keep's adds count in them. Keep may fill at most half of one
// (its background share is a third: 4 of 12); Play then sends its burst
// of the other half at once, as it would without Keep.
func TestKeepShareOfSharedWindows(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridDebridLink, config.DebridTorrin} {
		t.Run(kind, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			p := &accountPacer{kind: kind, now: func() time.Time { return now }}
			const spacing = time.Second
			if kind == config.DebridRealDebrid {
				p.configureRDAddPace(spacing, spacing, nil)
			}
			keep := 0
			for {
				_, release, err := p.reserve(keepAdmitted(t.Context()), true)
				if err != nil {
					if !errors.Is(err, core.ErrWaitingForSlot) && !errors.Is(err, core.ErrBudgetExhausted) {
						t.Fatal(err)
					}
					break
				}
				release()
				keep++
				// Clear per-add spacing without expiring the minute window.
				now = now.Add(spacing)
			}
			if keep != 12/3 {
				t.Fatalf("Keep took %d of the 12", keep)
			}
			// Play's burst of six is granted at once: a deadline already
			// passed turns any wait for a slot into an error.
			for i := range 12 / 2 {
				ctx := core.WithDebridPlaybackDeadline(core.WithExplicitPlay(t.Context()), now)
				_, release, err := p.reserve(ctx, true)
				if err != nil {
					t.Fatalf("Play's add %d of 6 after Keep's share had to wait: %v", i+1, err)
				}
				release()
			}
		})
	}
}

// Keep's count of an account's recent uncached adds uses the index on
// account and send time, with the send time as a condition of the plan,
// whatever the account's history. Checked on the production query's plan
// with old claims, the hour's claims and another account's, on a fresh
// database and on one migrated from the previous debrid version with the
// claims already written.
func TestKeepPlayUncachedAddsUsesIndex(t *testing.T) {
	for _, from := range []string{"fresh", "upgrade"} {
		t.Run(from, func(t *testing.T) {
			db := store.OpenTest(t)
			ctx := t.Context()
			pg := store.DialectOf(db) == store.Postgres
			if from == "upgrade" {
				// A database at the previous version: the index is not there
				// until the migration runs.
				if _, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS debrid_claims_account_sent`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='debrid' AND version=11`); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			insert := `INSERT INTO debrid_claims(claim_id,account_fp,provider_id,provider_kind,purpose,info_hash,sent_at,state,cached_only,outcome,lane) VALUES(?,?,'p','realdebrid','trial',?,?,?,?,?,?)`
			n := 0
			for _, acct := range []string{"acct", "other"} {
				for i := range 600 {
					at := now.Add(-time.Duration(i+2) * 24 * time.Hour) // history, kept for its items
					if i < 12 {
						at = now.Add(-time.Duration(i) * time.Minute) // this hour
					}
					n++
					if _, err := db.ExecContext(ctx, insert, fmt.Sprintf("c%d", n), acct, fmt.Sprintf("%040x", n), at.UnixMilli(), "acked", 0, "", "play"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if from == "upgrade" {
				// The claims were written before the version: the migration
				// indexes the rows already there.
				if err := store.Migrate(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatal(err)
			}
			args := []any{"acct", now.Add(-time.Hour).UnixMilli(), "keep-add", "kept-put-back"}
			var plan []string
			if pg {
				rows, err := db.QueryContext(ctx, `EXPLAIN `+keepUncachedQuery, args...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					var line string
					if err := rows.Scan(&line); err != nil {
						t.Fatal(err)
					}
					plan = append(plan, line)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
			} else {
				rows, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+keepUncachedQuery, args...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					var id, parent, notused int
					var detail string
					if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
						t.Fatal(err)
					}
					plan = append(plan, detail)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
			}
			joined := strings.Join(plan, "\n")
			t.Logf("plan:\n%s", joined)
			// The named index is used and the send time is a condition.
			byTime := strings.Contains(joined, "sent_at>?") || strings.Contains(joined, "sent_at >=")
			if !strings.Contains(joined, "debrid_claims_account_sent") || !byTime {
				t.Fatalf("plan %q, want a search of debrid_claims_account_sent by account and send time", joined)
			}
			var got int
			if err := db.QueryRowContext(ctx, keepUncachedQuery, args...).Scan(&got); err != nil || got != 12 {
				t.Fatalf("count %d, %v; want 12", got, err)
			}
		})
	}
}

// keepReservers are the reservations Keep's allowance takes: Real-Debrid
// with a cached hint (a minute window), TorBox cached (a minute window),
// TorBox download (a minute and an hour window) and Offcloud (a minute
// window).
var keepReservers = []struct {
	name, kind       string
	hinted, download bool
}{
	{"realdebrid-hinted", config.DebridRealDebrid, true, false},
	{"torbox-cached", config.DebridTorBox, false, false},
	{"torbox-download", config.DebridTorBox, false, true},
	{"offcloud", config.DebridOffcloud, false, true},
}

// keepRow reports whether the account has a Keep state row (database) or
// entry (memory).
func keepRow(t *testing.T, s *Service, e *entry) bool {
	t.Helper()
	if s.db == nil {
		s.keepMemory.mu.Lock()
		defer s.keepMemory.mu.Unlock()
		_, ok := s.keepMemory.accounts[e.accountFP()]
		return ok
	}
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_keep_admission WHERE account=?`, e.accountFP()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// A refund gives back exactly the reservation it names, from every window
// that holds it, once. A refund of nothing (no reservation, one already
// given back, one that left the window) writes nothing: a row that is gone
// (pruned) is not made again.
func TestKeepAllowanceRefund(t *testing.T) {
	for _, r := range keepReservers {
		t.Run(r.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := newLifecycle(t, r.kind, "ready")
			s := f.service(db, nil)
			e := s.active()[0]
			pace, _ := keepPaceFor(r.kind, r.hinted)
			now := f.clock.now()
			at, err := s.reserveKeepAdd(t.Context(), e, pace, r.download, now)
			if err != nil || at.IsZero() {
				t.Fatalf("reserve: %v at %v", err, at)
			}
			st, _ := s.readKeepState(t.Context(), e)
			windows := len(st.Sends) + len(st.Uncached)
			if want := map[bool]int{false: 1, true: 2}[r.download && pace.uncachedShare > 0]; windows != want {
				t.Fatalf("reserved in %d windows, want %d", windows, want)
			}
			if err := s.refundKeepAdd(t.Context(), e, at); err != nil {
				t.Fatal(err)
			}
			if st, _ = s.readKeepState(t.Context(), e); len(st.Sends)+len(st.Uncached) != 0 {
				t.Fatalf("after the refund: %+v", st)
			}
			// The row goes (pruned); refunds of nothing must not make it again.
			if _, err := db.ExecContext(t.Context(), `DELETE FROM debrid_keep_admission`); err != nil {
				t.Fatal(err)
			}
			for name, at := range map[string]time.Time{"once more": at, "absent": now.Add(time.Second), "none": {}} {
				if err := s.refundKeepAdd(t.Context(), e, at); err != nil || keepRow(t, s, e) {
					t.Fatalf("refund of %s: %v, row made again %t", name, err, keepRow(t, s, e))
				}
			}
			// One that left its window: nothing to give back, nothing written.
			if at, err = s.reserveKeepAdd(t.Context(), e, pace, r.download, now); err != nil {
				t.Fatal(err)
			}
			if err := s.updateKeepState(t.Context(), e, func(st *keepAdmissionState) bool {
				st.Sends, st.Uncached = nil, nil
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(t.Context(), `DELETE FROM debrid_keep_admission`); err != nil {
				t.Fatal(err)
			}
			if err := s.refundKeepAdd(t.Context(), e, at); err != nil || keepRow(t, s, e) {
				t.Fatalf("refund of an expired reservation: %v, row made again %t", err, keepRow(t, s, e))
			}
		})
	}
}

// A Keep add whose context is already cancelled reserves nothing: no
// allowance is taken and given back, nothing is written and nothing sent.
// One cancelled after its reservation and stopped before any add request
// still gives the allowance back (the refund does not use the request's
// context).
func TestKeepCancelledBeforeReserve(t *testing.T) {
	for _, r := range keepReservers {
		for _, side := range []string{"memory", "database"} {
			if r.download && r.kind == config.DebridTorBox && side == "memory" {
				continue // no uncached TorBox add without a database
			}
			t.Run(r.name+"/"+side, func(t *testing.T) {
				f := newLifecycle(t, r.kind, "ready")
				var db *sql.DB
				if side == "database" {
					db = store.OpenTest(t)
				}
				s := keepAll(f.service(db, nil))
				e := s.active()[0]
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: r.download, Hinted: r.hinted})
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err := s.AcquireForKeep(ctx, e.config().ID, req); !errors.Is(err, context.Canceled) || f.adds.Load() != 0 || keepRow(t, s, e) {
					t.Fatalf("already cancelled: %v, sent %d, Keep state written %t", err, f.adds.Load(), keepRow(t, s, e))
				}
				ctx, cancel = context.WithCancel(t.Context())
				req.Recheck = func(context.Context) error {
					cancel()
					s.keepAdds.set(false, keepClass(r.kind))
					return nil
				}
				_, err := s.AcquireForKeep(ctx, e.config().ID, req)
				st, _ := s.readKeepState(t.Context(), e)
				if !errors.Is(err, ErrKeepAddsOff) || f.adds.Load() != 0 || len(st.Sends)+len(st.Uncached) != 0 {
					t.Fatalf("cancelled after the reservation: %v, sent %d, allowance kept %d", err, f.adds.Load(), len(st.Sends)+len(st.Uncached))
				}
			})
		}
	}
}

// A vetoed Keep add whose refund fails reports all three: the veto, its
// cause, and the refund's failure. Nothing is sent.
func TestKeepVetoRefundFailure(t *testing.T) {
	cause := errors.New("the job no longer wants it")
	for _, r := range keepReservers {
		for _, purpose := range []string{KeepPurposeNew, KeepPurposeRestore} {
			t.Run(r.name+"/"+purpose, func(t *testing.T) {
				db := store.OpenTest(t)
				f := newLifecycle(t, r.kind, "ready")
				s := keepAll(f.service(db, nil))
				e := s.active()[0]
				_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: purpose, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: r.download, Hinted: r.hinted,
					Recheck: func(ctx context.Context) error {
						// The refund that follows cannot reach Keep's state.
						if _, err := db.ExecContext(ctx, `DROP TABLE debrid_keep_admission`); err != nil {
							t.Fatal(err)
						}
						return cause
					}}))
				if !errors.Is(err, ErrKeepVetoed) || !errors.Is(err, cause) || !strings.Contains(fmt.Sprint(err), "Keep admission") || f.adds.Load() != 0 {
					t.Fatalf("vetoed add with a failed refund: %v, sent %d (want the veto, its cause and the refund's failure)", err, f.adds.Load())
				}
			})
		}
	}
}
