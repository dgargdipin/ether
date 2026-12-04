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
	"strings"
	"testing"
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
	if !svc.preferenceEligible(p.TitleKey, r) || svc.recentlyFailedRelease(r) {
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
