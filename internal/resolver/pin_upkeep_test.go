package resolver

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	upkeepA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	upkeepB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	upkeepC = "cccccccccccccccccccccccccccccccccccccccc"
	upkeepD = "dddddddddddddddddddddddddddddddddddddddd"
)

func torrentRel(id, hash string) core.Release {
	r := rel(id, "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-"+id, 8000)
	r.NZBURL, r.Protocol, r.InfoHash = "", core.ProtocolTorrent, hash
	return r
}

func base32Hash(t *testing.T, hexHash string) string {
	raw, err := hex.DecodeString(hexHash)
	if err != nil {
		t.Fatal(err)
	}
	return base32.StdEncoding.EncodeToString(raw)
}

// magnetOnly is a torrent release known only by its magnet.
func magnetOnly(id, hash string) core.Release {
	r := torrentRel(id, "")
	r.MagnetURL = "magnet:?xt=urn:btih:" + hash + "&dn=x"
	return r
}

func upkeepCfgService(t *testing.T, on bool, opts Options) *Service {
	t.Helper()
	cfg := testCfg()
	cfg.Availability.PinUpkeep = on
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, openTestDB(t), cfg, opts)
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func viewsByKey(svc *Service) (map[core.RatingKey]pinView, bool) {
	views, on := svc.pinViews(context.Background())
	out := map[core.RatingKey]pinView{}
	for _, v := range views {
		out[v.TitleKey] = v
	}
	return out, on
}

// The Pinned page shows the last saved pass for preferred torrent pins, and
// only while upkeep is on. Strict pins and Usenet pins are not checked.
func TestPinUpkeepShownForPreferredTorrentPins(t *testing.T) {
	ctx := context.Background()
	svc := upkeepCfgService(t, true, Options{})
	pins := []struct {
		key      core.RatingKey
		rel      core.Release
		fallback bool
	}{
		{core.MovieKey(1), torrentRel("t1", strings.ToUpper(upkeepA)), true},
		{core.MovieKey(2), torrentRel("t1", upkeepA), false},
		{core.MovieKey(3), torrentRel("t2", upkeepB), true},
		{core.MovieKey(4), rel("nzb", "The.Signal.1999.720p.BluRay.x264-GRP", 4000), true},
		{core.MovieKey(5), torrentRel("t3", base32Hash(t, upkeepC)), true},
		{core.MovieKey(6), magnetOnly("t4", upkeepD), true},
	}
	for _, p := range pins {
		if _, err := svc.PinWithFallback(ctx, p.key, "", p.rel, "", p.fallback); err != nil {
			t.Fatal(err)
		}
	}
	if last, err := svc.LastPinUpkeep(ctx); err != nil || !last.IsZero() {
		t.Fatalf("last pass before any: %v %v", last, err)
	}
	at := time.Unix(1_800_000_000, 0)
	if err := svc.SavePinUpkeep(ctx, at, map[string]PinUpkeep{upkeepA: UpkeepMissing, upkeepC: UpkeepReady, upkeepD: UpkeepMissing}, nil); err != nil {
		t.Fatal(err)
	}
	if last, err := svc.LastPinUpkeep(ctx); err != nil || !last.Equal(at) {
		t.Fatalf("last pass %v %v", last, err)
	}
	views, on := viewsByKey(svc)
	if !on || !views[core.MovieKey(1)].Upkeep || views[core.MovieKey(1)].UpkeepStatus != UpkeepMissing || !views[core.MovieKey(1)].UpkeepCheckedAt.Equal(at) {
		t.Fatalf("preferred pin view %+v on=%v", views[core.MovieKey(1)], on)
	}
	// A base32 hash and a magnet-only pin match the hex results.
	if views[core.MovieKey(5)].UpkeepStatus != UpkeepReady || views[core.MovieKey(6)].UpkeepStatus != UpkeepMissing {
		t.Fatalf("base32 %+v magnet %+v", views[core.MovieKey(5)], views[core.MovieKey(6)])
	}
	for _, k := range []core.RatingKey{core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)} {
		if v := views[k]; v.UpkeepStatus != "" || !v.UpkeepCheckedAt.IsZero() || v.Upkeep != (k == core.MovieKey(3)) {
			t.Fatalf("pin %v shows upkeep %+v", k, v)
		}
	}
	// The next pass replaces the whole result.
	at2 := at.Add(25 * time.Hour)
	if err := svc.SavePinUpkeep(ctx, at2, map[string]PinUpkeep{upkeepB: UpkeepReady}, nil); err != nil {
		t.Fatal(err)
	}
	views, _ = viewsByKey(svc)
	if views[core.MovieKey(1)].UpkeepStatus != "" || views[core.MovieKey(3)].UpkeepStatus != UpkeepReady {
		t.Fatalf("second pass views %+v", views)
	}
	if last, _ := svc.LastPinUpkeep(ctx); !last.Equal(at2) {
		t.Fatalf("last pass %v", last)
	}
	// A pass whose check fails inside the save leaves the stored one.
	stale := errors.New("settings changed")
	if err := svc.SavePinUpkeep(ctx, at2.Add(time.Hour), map[string]PinUpkeep{upkeepA: UpkeepReady}, func() error { return stale }); !errors.Is(err, stale) {
		t.Fatalf("save with a failed check: %v", err)
	}
	if views, _ = viewsByKey(svc); views[core.MovieKey(1)].UpkeepStatus != "" || views[core.MovieKey(3)].UpkeepStatus != UpkeepReady {
		t.Fatalf("discarded pass was stored: %+v", views)
	}
	if last, _ := svc.LastPinUpkeep(ctx); !last.Equal(at2) {
		t.Fatalf("last pass after a discarded save %v", last)
	}
	// Over HTTP.
	srv := httptest.NewServer(svc.ConsoleHandler(ConsoleDeps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}))
	defer srv.Close()
	var body struct {
		Pins []struct {
			TitleKey     core.RatingKey `json:"titleKey,string"`
			Upkeep       bool           `json:"upkeep"`
			UpkeepStatus string         `json:"upkeepStatus"`
		}
	}
	resp, err := http.Get(srv.URL + "/pins")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	checked := map[core.RatingKey]string{}
	for _, p := range body.Pins {
		if p.Upkeep {
			checked[p.TitleKey] = p.UpkeepStatus
		}
	}
	if len(body.Pins) != 6 || len(checked) != 4 || checked[core.MovieKey(1)] != "" || checked[core.MovieKey(3)] != "ready" {
		t.Fatalf("GET /pins %+v", body)
	}
	// Off: nothing is shown.
	cfg := testCfg()
	svc.UpdateConfig(cfg)
	views, on = viewsByKey(svc)
	if on || views[core.MovieKey(3)].UpkeepStatus != "" || views[core.MovieKey(3)].Upkeep {
		t.Fatalf("upkeep shown while off: %+v", views[core.MovieKey(3)])
	}
}

// A missing torrent changes nothing but what the Pinned page shows: no
// blocklist entry, no failure memory, no change to the pin or its last
// status, no event, and the preference stays eligible.
func TestPinUpkeepMissingChangesNothingElse(t *testing.T) {
	ctx := context.Background()
	bus, rec := events.NewTestBus(t)
	svc := upkeepCfgService(t, true, Options{Events: bus})
	r := torrentRel("t1", upkeepA)
	p, err := svc.PinWithFallback(ctx, core.MovieKey(1), "Movie", r, "", true)
	if err != nil {
		t.Fatal(err)
	}
	rec.WaitFor(t, events.EventResolverPinCreated, time.Second)
	before := len(rec.Events())
	if err := svc.SavePinUpkeep(ctx, time.Now(), map[string]PinUpkeep{upkeepA: UpkeepMissing}, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.PinFor(p.TitleKey)
	if got.LastStatus != "" || got.LastReason != "" || !got.LastCheckedAt.IsZero() || got.Release.ID != "t1" || !got.Fallback {
		t.Fatalf("pin changed: %+v", got)
	}
	if entries, n, err := svc.Blocklist(ctx, BlockFilter{}); err != nil || n != 0 || len(entries) != 0 {
		t.Fatalf("blocklist after upkeep: %d %v", n, err)
	}
	if svc.recentlyFailedRelease(r) {
		t.Fatal("upkeep made the preference ineligible")
	}
	if id, ok := svc.PreferredRelease(core.ResolveRequest{Title: &core.Title{Key: p.TitleKey, Type: core.TypeMovie}}); id != "t1" || !ok {
		t.Fatalf("preferred release %q %v", id, ok)
	}
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	if after := rec.Events(); len(after) != before {
		t.Fatalf("events published: %+v", after[before:])
	}
}

// One upkeep pass may start a day, counted from the last one that started.
func TestClaimPinUpkeepOncePerDay(t *testing.T) {
	ctx := context.Background()
	svc := upkeepCfgService(t, true, Options{})
	at := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{at, true},
		{at.Add(23 * time.Hour), false},
		{at.Add(24 * time.Hour), true},
		{at.Add(47 * time.Hour), false},
	} {
		if got, err := svc.ClaimPinUpkeep(ctx, tc.at, 24*time.Hour); err != nil || got != tc.want {
			t.Fatalf("claim at %v: %v %v, want %v", tc.at.Sub(at), got, err, tc.want)
		}
	}
}

// Claims compare full time, not whole seconds: a claim at .900 holds until
// the same instant a day later.
func TestClaimPinUpkeepKeepsSubSeconds(t *testing.T) {
	ctx := context.Background()
	svc := upkeepCfgService(t, true, Options{})
	at := time.Unix(1_800_000_000, 900_000_000)
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{at, true},
		{at.Add(24*time.Hour - 700*time.Millisecond), false},
		{at.Add(24*time.Hour - time.Nanosecond), false},
		{at.Add(24 * time.Hour), true},
	} {
		if got, err := svc.ClaimPinUpkeep(ctx, tc.at, 24*time.Hour); err != nil || got != tc.want {
			t.Fatalf("claim at %v: %v %v, want %v", tc.at.Sub(at), got, err, tc.want)
		}
	}
}

// Upgrading from a build without the attempt record counts the last
// completed pass as the last attempt.
func TestClaimPinUpkeepAfterUpgradeCountsTheLastPass(t *testing.T) {
	ctx := context.Background()
	svc := upkeepCfgService(t, true, Options{})
	at := time.Unix(1_800_000_000, 900_000_000)
	if err := svc.SavePinUpkeep(ctx, at, map[string]PinUpkeep{upkeepA: UpkeepReady}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.db.ExecContext(ctx, `DROP TABLE resolver_pin_upkeep_attempt; DELETE FROM schema_migrations WHERE component = 'resolver' AND version = 14`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, svc.db); err != nil {
		t.Fatal(err)
	}
	for _, later := range []time.Duration{time.Hour, 24*time.Hour - 500*time.Millisecond} {
		if got, err := svc.ClaimPinUpkeep(ctx, at.Add(later), 24*time.Hour); err != nil || got {
			t.Fatalf("claim %v after the last pass: %v %v, want refused", later, got, err)
		}
	}
	if got, err := svc.ClaimPinUpkeep(ctx, at.Add(24*time.Hour+100*time.Millisecond), 24*time.Hour); err != nil || !got {
		t.Fatalf("claim a day after the last pass: %v %v, want claimed", got, err)
	}
}

// The upkeep schedule is woken when the set of torrents it checks changes:
// a preferred torrent pin or unpin here, or a change of a pin's checked
// torrent on another node. Status notes from playback, unpinning nothing,
// reloads that change nothing, strict and Usenet pins, and a torrent already
// checked for another title do not wake it.
func TestPinsChangedWakesOnlyForCheckedTorrents(t *testing.T) {
	ctx := context.Background()
	var wakes atomic.Int32
	svc := upkeepCfgService(t, true, Options{PinsChanged: func() { wakes.Add(1) }})
	cfg := testCfg()
	cfg.Availability.PinUpkeep = true
	other := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, svc.db, cfg, Options{})
	t.Cleanup(func() { _ = other.Close() })
	a, b := torrentRel("a", upkeepA), torrentRel("b", upkeepB)
	for _, step := range []struct {
		name string
		do   func() error
		want int32
	}{
		{"pin", func() error { _, err := svc.PinWithFallback(ctx, core.MovieKey(1), "", a, "", true); return err }, 1},
		{"status note", func() error {
			svc.notePinStatus(ctx, core.MovieKey(1), a.ID, PinHealthy, "", "", true)
			return nil
		}, 0},
		{"reload without change", func() error { svc.reloadPin(ctx, core.MovieKey(1)); return nil }, 0},
		{"full reload without change", func() error { svc.loadPins(ctx); return nil }, 0},
		{"repinned on another node", func() error {
			if _, err := other.PinWithFallback(ctx, core.MovieKey(1), "", b, "", true); err != nil {
				return err
			}
			svc.reloadPin(ctx, core.MovieKey(1))
			return nil
		}, 1},
		{"made strict on another node", func() error {
			if _, err := other.PinWithFallback(ctx, core.MovieKey(1), "", b, "", false); err != nil {
				return err
			}
			svc.loadPins(ctx)
			return nil
		}, 1},
		{"preferred again on another node", func() error {
			if _, err := other.PinWithFallback(ctx, core.MovieKey(1), "", b, "", true); err != nil {
				return err
			}
			svc.loadPins(ctx)
			return nil
		}, 1},
		{"unpin", func() error { _, err := svc.Unpin(ctx, core.MovieKey(1)); return err }, 1},
		{"unpin nothing", func() error { _, err := svc.Unpin(ctx, core.MovieKey(1)); return err }, 0},
		{"strict pin", func() error { _, err := svc.PinWithFallback(ctx, core.MovieKey(2), "", a, "", false); return err }, 0},
		{"usenet pin", func() error {
			_, err := svc.PinWithFallback(ctx, core.MovieKey(3), "", rel("u", "The.Signal.1999.1080p.WEB-DL-u", 8000), "", true)
			return err
		}, 0},
		{"unpin strict", func() error { _, err := svc.Unpin(ctx, core.MovieKey(2)); return err }, 0},
		{"same torrent on another title", func() error {
			if _, err := svc.PinWithFallback(ctx, core.MovieKey(4), "", a, "", true); err != nil {
				return err
			}
			wakes.Store(0)
			_, err := svc.PinWithFallback(ctx, core.MovieKey(5), "", a, "", true)
			return err
		}, 0},
	} {
		wakes.Store(0)
		if err := step.do(); err != nil {
			t.Fatal(step.name, err)
		}
		if got := wakes.Load(); got != step.want {
			t.Errorf("%s: %d wakes, want %d", step.name, got, step.want)
		}
	}
}

// The schedule reads the shared record of the last started pass, and two
// nodes due at once start one pass between them.
func TestPinUpkeepAttemptSharedAcrossNodes(t *testing.T) {
	ctx := context.Background()
	svc := upkeepCfgService(t, true, Options{})
	cfg := testCfg()
	cfg.Availability.PinUpkeep = true
	other := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, svc.db, cfg, Options{})
	t.Cleanup(func() { _ = other.Close() })
	if at, err := svc.PinUpkeepAttempted(ctx); err != nil || !at.IsZero() {
		t.Fatalf("no pass yet: %v %v", at, err)
	}
	at := time.Unix(1_800_000_000, 500_000_000)
	var claimed atomic.Int32
	var wg sync.WaitGroup
	for _, node := range []*Service{svc, other, svc, other} {
		wg.Go(func() {
			if ok, err := node.ClaimPinUpkeep(ctx, at, 24*time.Hour); err != nil {
				t.Error(err)
			} else if ok {
				claimed.Add(1)
			}
		})
	}
	wg.Wait()
	if claimed.Load() != 1 {
		t.Fatalf("%d passes claimed, want 1", claimed.Load())
	}
	for _, node := range []*Service{svc, other} {
		if got, err := node.PinUpkeepAttempted(ctx); err != nil || !got.Equal(at) {
			t.Fatalf("attempt read %v %v, want %v", got, err, at)
		}
	}
}

// A pin changed on another node is not missed when this node's reload of
// it fails: the reload is tried again a bounded number of times.
// A pin reload, or a full reload, that fails leaves the cached pins in
// place. They are read again on the service's own context, at most five
// times, and Close stops it.
func TestPinReloadFailureRecovers(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(1)
	type fixture struct {
		svc   *Service
		wakes *atomic.Int32
		hide  func(bool)
		reads func() []time.Duration // recovery reads, from the start
	}
	setup := func(t *testing.T) fixture {
		f := fixture{wakes: new(atomic.Int32)}
		f.svc = upkeepCfgService(t, true, Options{PinsChanged: func() { f.wakes.Add(1) }})
		var mu sync.Mutex
		var at []time.Duration
		start := time.Now()
		f.svc.onPinRecovery = func([]core.RatingKey, bool) {
			mu.Lock()
			at = append(at, time.Since(start))
			mu.Unlock()
		}
		f.reads = func() []time.Duration {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(at)
		}
		cfg := testCfg()
		cfg.Availability.PinUpkeep = true
		other := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, f.svc.db, cfg, Options{})
		t.Cleanup(func() { _ = other.Close() })
		if _, err := other.PinWithFallback(ctx, key, "", torrentRel("a", upkeepA), "", true); err != nil {
			t.Fatal(err)
		}
		// Hiding the table fails the read the way a lost database would.
		f.hide = func(on bool) {
			from, to := "resolver_pins", "resolver_pins_hidden"
			if !on {
				from, to = to, from
			}
			if _, err := f.svc.db.ExecContext(ctx, `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	for _, full := range []bool{false, true} {
		name := "recovers"
		if full {
			name = "full reload recovers"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setup(t)
				f.hide(true)
				if full {
					f.svc.loadPins(ctx)
				} else {
					f.svc.reloadPin(ctx, key)
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if f.wakes.Load() != 0 {
					t.Fatal("woke on a failed reload")
				}
				f.hide(false)
				time.Sleep(time.Hour)
				synctest.Wait()
				if got := f.reads(); !slices.Equal(got, []time.Duration{time.Second, 3 * time.Second}) {
					t.Fatalf("recovery reads at %v, want 1s (failed) and 3s", got)
				}
				if _, ok := f.svc.PinFor(key); !ok || f.wakes.Load() != 1 {
					t.Fatalf("pin reloaded %v, %d wakes, want reloaded with 1", ok, f.wakes.Load())
				}
			})
		})
	}
	t.Run("gives up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := setup(t)
			f.hide(true)
			f.svc.reloadPin(ctx, key)
			time.Sleep(time.Hour)
			synctest.Wait()
			want := []time.Duration{time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second, 31 * time.Second}
			if got := f.reads(); !slices.Equal(got, want) {
				t.Fatalf("recovery reads at %v, want %v", got, want)
			}
			f.hide(false)
			time.Sleep(time.Hour)
			synctest.Wait()
			if _, ok := f.svc.PinFor(key); ok || f.wakes.Load() != 0 || len(f.reads()) != len(want) {
				t.Fatal("reload retried past its bound")
			}
		})
	})
	t.Run("stops on close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := setup(t)
			f.hide(true)
			f.svc.reloadPin(ctx, key)
			f.hide(false)
			_ = f.svc.Close()
			time.Sleep(time.Minute)
			synctest.Wait()
			if _, ok := f.svc.PinFor(key); ok || f.wakes.Load() != 0 || len(f.reads()) != 0 {
				t.Fatal("reload retried after Close")
			}
		})
	})
}

// Unpinning the last preferred torrent wakes upkeep once the pin is gone
// from the database, also when an earlier attempt failed, and also with no
// database at all.
func TestUnpinWakesWhenThePinIsGone(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(1)
	t.Run("after a failed attempt", func(t *testing.T) {
		var wakes atomic.Int32
		svc := upkeepCfgService(t, true, Options{PinsChanged: func() { wakes.Add(1) }})
		if _, err := svc.PinWithFallback(ctx, key, "", torrentRel("a", upkeepA), "", true); err != nil {
			t.Fatal(err)
		}
		wakes.Store(0)
		if _, err := svc.db.ExecContext(ctx, `ALTER TABLE resolver_pins RENAME TO resolver_pins_hidden`); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Unpin(ctx, key); err == nil {
			t.Fatal("unpin with the table gone succeeded")
		}
		if _, ok := svc.PinFor(key); !ok || wakes.Load() != 0 {
			t.Fatalf("after a failed unpin: pin kept %v, %d wakes; want kept, 0", ok, wakes.Load())
		}
		if _, err := svc.db.ExecContext(ctx, `ALTER TABLE resolver_pins_hidden RENAME TO resolver_pins`); err != nil {
			t.Fatal(err)
		}
		if removed, err := svc.Unpin(ctx, key); err != nil || !removed {
			t.Fatalf("unpin: %v %v", removed, err)
		}
		if _, ok := svc.PinFor(key); ok || wakes.Load() != 1 {
			t.Fatalf("after the unpin: pin kept %v, %d wakes; want gone, 1", ok, wakes.Load())
		}
	})
	t.Run("no database", func(t *testing.T) {
		var wakes atomic.Int32
		cfg := testCfg()
		cfg.Availability.PinUpkeep = true
		svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, nil, cfg, Options{PinsChanged: func() { wakes.Add(1) }})
		t.Cleanup(func() { _ = svc.Close() })
		if _, err := svc.PinWithFallback(ctx, key, "", torrentRel("a", upkeepA), "", true); err != nil {
			t.Fatal(err)
		}
		wakes.Store(0)
		if removed, err := svc.Unpin(ctx, key); err != nil || !removed || wakes.Load() != 1 {
			t.Fatalf("unpin: %v %v, %d wakes; want 1", removed, err, wakes.Load())
		}
	})
}

// Failed pin reads, however many and for however many titles, make one
// recovery: rounds 1, 3, 7, 15 and 31 s after the first failure, each
// reading every title still waiting, or every pin once a full reload has
// failed; then it gives up. A later failure starts a new recovery.
func TestPinRecoveryIsOneBoundedSequence(t *testing.T) {
	type round struct {
		at     time.Duration
		titles []core.RatingKey
		all    bool
	}
	run := func(t *testing.T, hints func(svc *Service)) []round {
		ctx := context.Background()
		svc := upkeepCfgService(t, true, Options{})
		var mu sync.Mutex
		var rounds []round
		start := time.Now()
		svc.onPinRecovery = func(titles []core.RatingKey, all bool) {
			mu.Lock()
			rounds = append(rounds, round{time.Since(start), titles, all})
			mu.Unlock()
		}
		if _, err := svc.db.ExecContext(ctx, `ALTER TABLE resolver_pins RENAME TO resolver_pins_hidden`); err != nil {
			t.Fatal(err)
		}
		hints(svc)
		time.Sleep(time.Hour)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(rounds)
	}
	same := func(got, want []round) bool {
		return slices.EqualFunc(got, want, func(a, b round) bool {
			return a.at == b.at && a.all == b.all && slices.Equal(a.titles, b.titles)
		})
	}
	ctx := context.Background()
	at := []time.Duration{time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second, 31 * time.Second}
	three := []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}
	t.Run("titles", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			got := run(t, func(svc *Service) {
				for i := range 9 {
					svc.reloadPin(ctx, three[i%3]) // repeated hints, three titles
					time.Sleep(100 * time.Millisecond)
				}
			})
			var want []round
			for _, d := range at {
				want = append(want, round{d, three, false})
			}
			if !same(got, want) {
				t.Fatalf("rounds %v, want %v", got, want)
			}
		})
	})
	t.Run("full reload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			got := run(t, func(svc *Service) {
				svc.reloadPin(ctx, three[0])
				time.Sleep(100 * time.Millisecond)
				svc.loadPins(ctx)
				for i := range 20 {
					svc.reloadPin(ctx, three[i%3])
					time.Sleep(100 * time.Millisecond)
				}
			})
			if len(got) != len(at) {
				t.Fatalf("rounds %v, want %d", got, len(at))
			}
			for i, r := range got {
				if r.at != at[i] || !r.all {
					t.Fatalf("round %d: %+v, want a full read at %v", i, r, at[i])
				}
			}
		})
	})
	t.Run("again after giving up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			got := run(t, func(svc *Service) {
				svc.reloadPin(ctx, three[0])
				time.Sleep(time.Minute)
				synctest.Wait()
				svc.reloadPin(ctx, three[1])
			})
			var want []round
			for _, d := range at {
				want = append(want, round{d, three[:1], false})
			}
			for _, d := range at {
				want = append(want, round{time.Minute + d, three[1:2], false})
			}
			if !same(got, want) {
				t.Fatalf("rounds %v, want %v", got, want)
			}
		})
	})
}

// A reload whose read began before this node changed a pin never puts the
// old pin back: the read is discarded and read again.
func TestPinReloadKeepsALaterLocalChange(t *testing.T) {
	for _, full := range []bool{false, true} {
		for _, change := range []string{"unpin", "pin"} {
			name := change
			if full {
				name += " during a full reload"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := context.Background()
					key := core.MovieKey(1)
					svc := upkeepCfgService(t, true, Options{})
					if change == "unpin" {
						if _, err := svc.PinWithFallback(ctx, key, "", torrentRel("a", upkeepA), "", true); err != nil {
							t.Fatal(err)
						}
					}
					once := true
					svc.afterPinRead = func() {
						if !once {
							return
						}
						once = false
						var err error
						if change == "unpin" {
							_, err = svc.Unpin(ctx, key)
						} else {
							_, err = svc.PinWithFallback(ctx, key, "", torrentRel("a", upkeepA), "", true)
						}
						if err != nil {
							t.Error(err)
						}
					}
					if full {
						svc.loadPins(ctx)
					} else {
						svc.reloadPin(ctx, key)
					}
					if _, ok := svc.PinFor(key); ok != (change == "pin") {
						t.Fatalf("pinned %v right after the reload, want %v", ok, change == "pin")
					}
					time.Sleep(time.Minute)
					synctest.Wait()
					if _, ok := svc.PinFor(key); ok != (change == "pin") {
						t.Fatalf("pinned %v after the recovery, want %v", ok, change == "pin")
					}
				})
			})
		}
	}
}
