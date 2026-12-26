package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRDCachedHintAddPace(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	play := core.WithExplicitPlay(t.Context())
	bg := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		hint         bool
		at, wantNext time.Duration
	}{
		{"inside hinted spacing", t.Context(), true, 2 * time.Second, 2500 * time.Millisecond},
		{"at hinted spacing", t.Context(), true, 2500 * time.Millisecond, 0},
		{"unhinted", t.Context(), false, 2500 * time.Millisecond, 20 * time.Second},
		{"next episode", bg, true, 2500 * time.Millisecond, 20 * time.Second},
		{"detail", core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail), true, 2500 * time.Millisecond, 20 * time.Second},
		{"console", core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), true, 2500 * time.Millisecond, 0},
		{"explicit Play", play, false, 0, 0},
		{"hinted explicit Play", play, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p accountPacer
			p.configureRDAddPace(defaultRDAddSpacing, rdCachedAddSpacing, nil)
			pace := p.rdAddPace(hintedAdd(tc.ctx, tc.hint), lowPriority(tc.ctx))
			*p.rdAdds.window(pace.window) = []time.Time{t0}
			got := p.rdAdds.reserveWithin(t0.Add(tc.at), pace)
			var want time.Time
			if tc.wantNext != 0 {
				want = t0.Add(tc.wantNext)
			}
			if !got.Equal(want) {
				t.Fatalf("next slot %v, want %v", got, want)
			}
		})
	}
}

func TestRDCachedHintAddMinuteBudget(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	ask := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)
	bg := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
	for _, tc := range []struct {
		name string
		ctx  context.Context
		hint bool
		want int
	}{
		{"hinted console", ask, true, 24},
		{"plain console", ask, false, 12},
		{"Play", t.Context(), false, 12},
		{"explicit", core.WithExplicitPlay(t.Context()), true, 12},
		{"hinted Play", t.Context(), true, 24},
		{"hinted background", bg, true, 4},
		{"plain background", bg, false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p accountPacer
			p.configureRDAddPace(time.Millisecond, time.Microsecond, nil)
			pace := p.rdAddPace(hintedAdd(tc.ctx, tc.hint), lowPriority(tc.ctx))
			for i := range tc.want + 1 {
				got := p.rdAdds.reserveWithin(t0.Add(time.Duration(i)*time.Second), pace)
				if i < tc.want && !got.IsZero() || i == tc.want && !got.Equal(t0.Add(time.Minute)) {
					t.Fatalf("slot %d: %v", i+1, got)
				}
			}
		})
	}
}

func TestRDHintedAddSpacingFollowsOwnerSetting(t *testing.T) {
	s := &Service{}
	for _, tc := range []struct {
		seconds int
		want    time.Duration
	}{
		{0, 2500 * time.Millisecond},
		{1, time.Second},
		{20, 20 * time.Second},
		{30, 30 * time.Second},
	} {
		var p accountPacer
		p.configureRDAddPace(s.realDebridAddSpacing(tc.seconds), s.realDebridHintedAddSpacing(tc.seconds), nil)
		if tc.seconds > 0 {
			for _, ctx := range []context.Context{t.Context(), core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)} {
				pace := p.rdAddPace(hintedAdd(ctx, true), false)
				if pace.limit != 12 || pace.window != rdSharedWindow || pace.spacing != tc.want {
					t.Fatalf("owner setting %d: %+v", tc.seconds, pace)
				}
			}
		}
		if got := s.realDebridHintedAddSpacing(tc.seconds); got != tc.want {
			t.Fatalf("setting %d s: hinted spacing %v, want %v", tc.seconds, got, tc.want)
		}
	}
	s.opts.ProviderOptions.RealDebridAddSpacing = time.Hour
	if got := s.realDebridHintedAddSpacing(0); got != time.Hour {
		t.Fatalf("override: hinted spacing %v, want the override", got)
	}
}

// Through the service: a release a source marks as cached on Real-Debrid
// reaches the account's pacer as a cached-hint add; one without the marker
// keeps the account's spacing. The account's spacing is far longer than
// the open budget, so only the hinted add can be admitted.
func TestRDCachedHintReachesTheAddPacer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached []string
		want   error
	}{
		{"marked cached on Real-Debrid", []string{config.DebridRealDebrid}, nil},
		{"marked cached elsewhere only", []string{"torbox"}, core.ErrDebridAddPaced},
		{"not marked", nil, core.ErrDebridAddPaced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			f, rd := newRefusingRD(t)
			svc := refusalService(t, rd, nil, true, &now)
			rd.pace.configureRDAddPace(time.Hour, time.Nanosecond, nil)
			first := core.Release{ID: "first", Name: "Movie.2024.1080p", Protocol: core.ProtocolTorrent, InfoHash: hashN(1)}
			if _, err := svc.Acquire(t.Context(), first); err != nil {
				t.Fatal(err)
			}
			rel := core.Release{ID: "second", Name: "Movie.2024.2160p", Protocol: core.ProtocolTorrent, InfoHash: hashN(2), DebridCached: tc.cached}
			ctx := core.WithDebridPlaybackDeadline(t.Context(), time.Now().Add(time.Minute))
			_, err := svc.Acquire(ctx, rel)
			if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("second add: %v, want %v", err, tc.want)
			}
			if wantAdds := map[bool]int{true: 1, false: 0}[tc.want == nil]; f.addCount(hashN(2)) != wantAdds {
				t.Fatalf("Real-Debrid asked %d times, want %d", f.addCount(hashN(2)), wantAdds)
			}
		})
	}
}

func TestRDHintedTrafficLeavesExplicitPlayFree(t *testing.T) {
	for _, durable := range []bool{false, true} {
		for name, play := range map[string]context.Context{
			"explicit": core.WithExplicitPlay(t.Context()),
			"playback": core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback),
			"default":  t.Context(),
		} {
			t.Run(fmt.Sprintf("%s/database=%v", name, durable), func(t *testing.T) {
				f, rd := newRefusingRD(t)
				if durable {
					rd = holdTestProvider(rd, store.OpenTest(t))
				}
				p := rd.pace
				p.configureRDAddPace(20*time.Second, time.Nanosecond, nil)
				ask := core.WithDebridPlaybackDeadline(hintedAdd(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), true), time.Now().Add(time.Second))
				for i := range 24 {
					_, release, err := p.reserve(ask, true)
					if err != nil {
						t.Fatalf("console add %d: %v", i+1, err)
					}
					release()
				}
				deadline := time.Now().Add(time.Second)
				if _, _, err := p.reserve(core.WithDebridPlaybackDeadline(ask, deadline), true); !errors.Is(err, core.ErrDebridAddPaced) {
					t.Fatalf("25th console add: %v", err)
				}
				var want error
				wantAdds := 1
				if name != "explicit" {
					want = core.ErrDebridAddPaced
					wantAdds = 0
				}
				acquireHoldRelease(t, core.WithDebridPlaybackDeadline(play, deadline), rd, 25, want)
				if got := f.addCount(hashN(25)); got != wantAdds {
					t.Fatalf("Play adds %d, want %d", got, wantAdds)
				}
			})
		}
	}
}

func TestRDHintedInspectionKeepsSpacing(t *testing.T) {
	for _, budget := range []bool{false, true} {
		for _, name := range []string{"files", "pack", "warmup"} {
			t.Run(fmt.Sprintf("%s/budget=%v", name, budget), func(t *testing.T) {
				now := time.Now()
				f, rd := newRefusingRD(t)
				svc := refusalService(t, rd, nil, true, &now)
				if budget {
					rd.pace.configureRDAddPace(2*time.Nanosecond, time.Nanosecond, nil)
					for range 12 {
						_, release, err := rd.pace.reserve(core.WithExplicitPlay(t.Context()), true)
						if err != nil {
							t.Fatal(err)
						}
						release()
					}
				} else {
					rd.pace.configureRDAddPace(time.Hour, time.Nanosecond, nil)
					acquireHoldRelease(t, core.WithExplicitPlay(t.Context()), rd, 1, nil)
				}
				rel := core.Release{ID: "second", Name: "Movie.2024.2160p", Protocol: core.ProtocolTorrent, InfoHash: hashN(2), DebridCached: []string{"realdebrid"}}
				ctx := core.WithDebridPlaybackDeadline(t.Context(), time.Now().Add(time.Second))
				switch name {
				case "files":
					svc.ListReleaseFiles(ctx, rel)
				case "pack":
					svc.CachedPackMatcher(ctx, rel)
				case "warmup":
					svc.Acquire(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup), rel)
				}
				if f.addCount(hashN(2)) != 0 {
					t.Fatal("inspection used fast add")
				}
			})
		}
	}
}

func TestRDDeliveryBeforeExplicitPlay(t *testing.T) {
	var p accountPacer
	p.configureRDAddPace(20*time.Second, 2500*time.Millisecond, nil)
	delivery := p.rdAddPace(hintedAdd(core.WithPlaybackDelivery(t.Context()), true), false)
	play := p.rdAddPace(core.WithExplicitPlay(t.Context()), false)
	start := time.Unix(1800000000, 0)
	for i := range 16 {
		if next := p.rdAdds.reserveWithin(start.Add(time.Duration(i)*2500*time.Millisecond), delivery); !next.IsZero() {
			t.Fatalf("delivery %d deferred to +%v", i+1, next.Sub(start))
		}
	}
	// Beta admits only the deliveries at 0 and 20 seconds. The ninth
	// explicit Play at +38 is admission 11, within its 12-slot window.
	at := start.Add(38 * time.Second)
	for i := range 12 {
		if next := p.rdAdds.reserveWithin(at, play); !next.IsZero() {
			t.Fatalf("Play %d deferred to +%v", i+1, next.Sub(start))
		}
	}
	if next := p.rdAdds.reserveWithin(at, play); !next.Equal(start.Add(98 * time.Second)) {
		t.Fatalf("13th Play at +%v", next.Sub(start))
	}
}

func TestRDConsoleBeforePlayInspection(t *testing.T) {
	for _, count := range []int{12, 24} {
		for name, ctx := range map[string]context.Context{
			"explicit": context.WithValue(core.WithExplicitPlay(t.Context()), rdInspectionKey{}, true),
			"listing":  context.WithValue(t.Context(), rdInspectionKey{}, true),
			"warmup":   core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup),
		} {
			t.Run(fmt.Sprintf("%d/%s", count, name), func(t *testing.T) {
				var p accountPacer
				p.configureRDAddPace(20*time.Second, 2500*time.Millisecond, nil)
				console := p.rdAddPace(hintedAdd(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), true), false)
				start := time.Unix(1800000000, 0)
				for i := range count {
					if next := p.rdAdds.reserveWithin(start.Add(time.Duration(i)*2500*time.Millisecond), console); !next.IsZero() {
						t.Fatalf("console %d deferred to +%v", i+1, next.Sub(start))
					}
				}
				// Non-explicit inspections see the last console admission
				// at +27.5s or +57.5s. Explicit Play still waives spacing.
				at, want := 40*time.Second, start.Add(47500*time.Millisecond)
				if count == 24 {
					at, want = 60*time.Second, start.Add(77500*time.Millisecond)
				}
				if name == "explicit" {
					want = time.Time{}
				}
				if next := p.rdAdds.reserveWithin(start.Add(at), p.rdAddPace(ctx, false)); !next.Equal(want) {
					t.Fatalf("inspection at +%v: next %v, want %v", at, next, want)
				}
			})
		}
	}
}

func TestRDSharedAddAccounting(t *testing.T) {
	var p accountPacer
	p.configureRDAddPace(20*time.Second, 2500*time.Millisecond, nil)
	start := time.Unix(1800000000, 0)
	explicit := p.rdAddPace(hintedAdd(core.WithExplicitPlay(t.Context()), true), false)
	delivery := p.rdAddPace(hintedAdd(core.WithPlaybackDelivery(t.Context()), true), false)
	plain := p.rdAddPace(t.Context(), false)
	admit := func(at time.Time, pace rdPace) {
		t.Helper()
		if next := p.rdAdds.reserveWithin(at, pace); !next.IsZero() {
			t.Fatalf("at +%v: %+v deferred to +%v", at.Sub(start), pace, next.Sub(start))
		}
	}
	// The ordinary add consumes one of the twelve slots available to
	// explicit Play. Only fast hinted adds use their own allowance.
	admit(start, plain)
	for range 11 {
		admit(start, explicit)
	}
	for i := range 24 {
		admit(start.Add(time.Duration(i)*2500*time.Millisecond), delivery)
	}
	for _, pace := range []rdPace{explicit, delivery} {
		if next := p.rdAdds.reserveWithin(start.Add(59*time.Second), pace); !next.Equal(start.Add(time.Minute)) {
			t.Fatalf("%+v: next slot %v", pace, next)
		}
	}
}

func TestRDInspectionCountsHintedAdds(t *testing.T) {
	var p accountPacer
	p.configureRDAddPace(20*time.Second, 2500*time.Millisecond, nil)
	start := time.Unix(1800000000, 0)
	console := p.rdAddPace(hintedAdd(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), true), false)
	for i := range 12 {
		if next := p.rdAdds.reserveWithin(start.Add(time.Duration(i)*2500*time.Millisecond), console); !next.IsZero() {
			t.Fatalf("check %d deferred to %v", i+1, next)
		}
	}
	inspection := p.rdAddPace(context.WithValue(t.Context(), rdInspectionKey{}, true), false)
	// At +48 spacing has elapsed but all twelve checks still count.
	if next := p.rdAdds.reserveWithin(start.Add(48*time.Second), inspection); !next.Equal(start.Add(time.Minute)) {
		t.Fatalf("inspection next slot %v", next)
	}
}

func TestRDWindowSwitchAndPendingAdds(t *testing.T) {
	db := store.OpenTest(t)
	p := (&accountPaces{answers: &answerStore{db: db, queuePace: func(*accountPacer) {}}}).forAccount("realdebrid", testKey, nil)
	p.configureRDAddPace(20*time.Second, time.Nanosecond, nil)
	explicit := core.WithExplicitPlay(t.Context())
	delivery := hintedAdd(core.WithPlaybackDelivery(t.Context()), true)
	for _, ctx := range []context.Context{t.Context(), explicit, delivery} {
		if next, err := p.reservePendingAdd(ctx, p.rdAddPace(ctx, false), p.addSpacing, &admission{}); err != nil || !next.IsZero() {
			t.Fatalf("pending add: next=%v err=%v", next, err)
		}
	}
	if err := p.flushPendingAdds(t.Context()); err != nil {
		t.Fatal(err)
	}
	state, err := p.readAddAdmission(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.HintedAdmissions) != 1 || len(state.Admissions) != 2 {
		t.Fatalf("merged windows: %+v", state)
	}
	// An owner override restores the single shared budget immediately.
	p.configureRDAddPace(20*time.Second, 20*time.Second, nil)
	now := state.HintedAdmissions[0]
	for range 9 {
		if next := state.reserveWithin(now, p.rdAddPace(explicit, false)); !next.IsZero() {
			t.Fatalf("early limit at %v", next)
		}
	}
	if next := state.reserveWithin(now, p.rdAddPace(explicit, false)); !next.Equal(state.Admissions[0].Add(time.Minute)) {
		t.Fatalf("shared limit: %v", next)
	}
}

// Under SQLite contention with owner spacing > 60s, an explicit Play (whose
// own spacing is 0) must not prune pending admissions still within p.addSpacing.
func TestRDPendingAddRetainsLongOwnerSpacing(t *testing.T) {
	db := store.OpenTest(t)
	p := (&accountPaces{answers: &answerStore{db: db, queuePace: func(*accountPacer) {}}}).forAccount("realdebrid", testKey, nil)
	spacing := 2 * time.Minute
	p.configureRDAddPace(spacing, spacing, nil)
	older := time.Now().Add(-90 * time.Second)
	p.rdAdmissionMu.Lock()
	p.rdPendingAdmissions = []rdPendingAdd{{at: older, window: rdSharedWindow}}
	p.rdAdmissionMu.Unlock()

	explicit := core.WithExplicitPlay(t.Context())
	if next, err := p.reservePendingAdd(explicit, p.rdAddPace(explicit, false), spacing, &admission{}); err != nil || !next.IsZero() {
		t.Fatalf("explicit Play pending add: next=%v err=%v", next, err)
	}
	p.rdAdmissionMu.Lock()
	got := len(p.rdPendingAdmissions)
	p.rdAdmissionMu.Unlock()
	if got != 2 {
		t.Fatalf("pending admissions = %d, want 2 (older admission within 2m spacing pruned)", got)
	}
}

// Concurrent explicit Plays, hinted console checks, and refusal failover across
// two Real-Debrid accounts must stay race-free and keep Play moving.
func TestRDConcurrentPlayHintedAndMultiAccountRace(t *testing.T) {
	db := store.OpenTest(t)
	_, rd1 := newRefusingRD(t, hashN(101), hashN(102))
	_, rd2 := newRefusingRD(t)
	paces := &accountPaces{answers: &answerStore{db: db}}
	opts1 := rd1.opts
	opts1.paces = paces
	rd1 = newRealDebrid("rd-key-primary", opts1)
	opts2 := rd2.opts
	opts2.paces = paces
	rd2 = newRealDebrid("rd-key-backup", opts2)
	rd1.pace.configureRDAddPace(20*time.Second, time.Nanosecond, nil)
	rd2.pace.configureRDAddPace(20*time.Second, time.Nanosecond, nil)

	now := time.Now()
	cfg := config.Debrid{
		CachedOnly:     true,
		RemoveUncached: true,
		Providers: []config.DebridProvider{
			{ID: "rd1", Name: "Real-Debrid 1", Kind: config.DebridRealDebrid, APIKey: "rd-key-primary", Priority: 0, Enabled: true},
			{ID: "rd2", Name: "Real-Debrid 2", Kind: config.DebridRealDebrid, APIKey: "rd-key-backup", Priority: 1, Enabled: true},
		},
	}
	svc := NewService(cfg, Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
		NewProvider: func(c config.DebridProvider, _ ProviderOptions) (Provider, error) {
			if c.ID == "rd1" {
				return rd1, nil
			}
			return rd2, nil
		},
	})

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	// Four concurrent explicit Plays (including hashes refused on rd1 -> failover to rd2).
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rel := core.Release{
				ID:           fmt.Sprintf("play-%d", i),
				Name:         "Sample.Movie.2024.1080p.WEB-DL",
				Protocol:     core.ProtocolTorrent,
				InfoHash:     hashN(101 + i),
				DebridCached: []string{config.DebridRealDebrid},
			}
			ctx := core.WithDebridPlaybackDeadline(core.WithExplicitPlay(t.Context()), time.Now().Add(5*time.Second))
			if _, err := svc.Acquire(ctx, rel); err != nil {
				errs <- fmt.Errorf("play %d: %w", i, err)
			}
		}(i)
	}
	// Eight concurrent hinted console checks.
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rel := core.Release{
				ID:           fmt.Sprintf("ask-%d", i),
				Name:         "Sample.Movie.2024.2160p.WEB-DL",
				Protocol:     core.ProtocolTorrent,
				InfoHash:     hashN(120 + i),
				DebridCached: []string{config.DebridRealDebrid},
			}
			ctx := core.WithDebridPlaybackDeadline(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), time.Now().Add(5*time.Second))
			_, _ = svc.Acquire(ctx, rel)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Beta's console add at 0 spaces the inspection to +20s, past its +15s
// deadline. By +61s the console add has expired and all 12 Plays fit.
func TestRDInspectionBeforeExplicitPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &accountPacer{kind: "realdebrid"}
		p.configureRDAddPace(20*time.Second, 2500*time.Millisecond, nil)
		reserve := func(ctx context.Context) error {
			_, release, err := p.reserve(ctx, true)
			if err == nil {
				release()
			}
			return err
		}
		start := time.Now()
		console := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)
		if err := reserve(hintedAdd(console, true)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		inspection := context.WithValue(t.Context(), rdInspectionKey{}, true)
		if err := reserve(core.WithDebridPlaybackDeadline(inspection, start.Add(15*time.Second))); !errors.Is(err, core.ErrDebridAddPaced) {
			t.Errorf("inspection at +10s: got %v, want deferred", err)
		}
		time.Sleep(time.Until(start.Add(61 * time.Second)))
		play := core.WithDebridPlaybackDeadline(core.WithExplicitPlay(t.Context()), start.Add(61*time.Second))
		for i := range 12 {
			if err := reserve(play); err != nil {
				t.Fatalf("explicit Play %d at +61s: %v", i+1, err)
			}
		}
		if err := reserve(play); !errors.Is(err, core.ErrDebridAddPaced) {
			t.Fatalf("13th Play: got %v, want deferred", err)
		}
	})
}
