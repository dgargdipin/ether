package playback

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/vault"
)

type fallbackHistoryResolver struct {
	core.Resolver
	history *resolver.Service
}

func (r fallbackHistoryResolver) RecordDeliveredRelease(key core.RatingKey, title, profile, device string, rel core.Release, failover bool, reason string) {
	r.history.RecordDeliveredRelease(key, title, profile, device, rel, failover, reason)
}

type keptFixture struct{ vault.Store }

func (keptFixture) Kept(_ context.Context, releases []core.Release) ([]bool, error) {
	kept := make([]bool, len(releases))
	for i := range kept {
		kept[i] = true
	}
	return kept, nil
}

var _ vault.Membership = keptFixture{}

func TestAliensStartupFallbackUsesProfileAndRecordsDeliveredRelease(t *testing.T) {
	const primary = "Aliens.1986.Special.Edition.Eng.Fre.Ger.Ita.Spa.2160p.BluRay.Hybrid.Remux.DV.HDR.HEVC.Atmos-SGF"
	const low = "Aliens (1986) Special Edition 4K REMASTERED 720p 10bit BluRay x265 HEVC"
	const middle = "Aliens.1986.Theatrical.1080p.BluRay.x265.HEVC.EAC3-SARTRE"
	a, b, c := mkv("uhd", 300_000, time.Minute), mkv("low", 100_000, time.Minute), mkv("middle", 200_000, time.Minute)
	a.OpenErr = errors.New("source unavailable")
	a.Height, b.Height, c.Height = 2160, 720, 1080
	h := newHarness(t, []*fakeRelease{a, b, c}, []string{a.ID, b.ID, c.ID})
	h.catalog.titles[movieKey].Title, h.catalog.titles[movieKey].Year = "Aliens", 1986
	for i, name := range []string{primary, low, middle} {
		h.resolver.candidates[i].Name = name
		h.resolver.candidates[i].Info = releaseparse.Parse(name)
	}
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile {
		return core.QualityProfile{Name: "LAN", MaxHeight: 2160, QualityOrder: config.ResolutionGroups(2160, 720)}
	}
	var lowFetched atomic.Bool
	h.m.deps.FetchNZB = func(_ context.Context, rel core.Release) ([]byte, error) {
		if rel.ID == b.ID {
			lowFetched.Store(true)
		}
		return []byte("nzb-" + rel.ID), nil
	}
	ctx := context.Background()
	history := resolver.New(nil, nil, nil, h.cfg, resolver.Options{Vault: keptFixture{}})
	t.Cleanup(func() { _ = history.Close() })
	history.RecordKindDecision(ctx, resolver.Trace{
		TitleKey: movieKey, TitleName: "Aliens", Winner: a.ID,
		Candidates: []resolver.CandidateTrace{{ReleaseID: a.ID, Name: primary}},
	}, nil)
	h.m.deps.Resolver = fallbackHistoryResolver{Resolver: h.resolver, history: history}

	caps := defaultCaps("aliens")
	caps.DeviceName = "Living Room TV"
	ps, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if ps.Resolution.Release.Name != middle || lowFetched.Load() {
		t.Fatalf("selected %q, fetched 720p=%t", ps.Resolution.Release.Name, lowFetched.Load())
	}
	rows, _, err := history.History(ctx, resolver.HistoryFilter{TitleKey: movieKey})
	if err != nil || len(rows) != 1 || rows[0].Played || rows[0].Kept {
		t.Fatalf("history before delivery = %+v, err %v", rows, err)
	}
	if !h.m.MarkSurfaceOpened(ps.ID) {
		t.Fatal("could not open prepared source")
	}
	record, finish := h.m.TrackEncodedDelivery(ps.ID)
	defer finish()
	record(0)
	record(16)
	record(32)
	active, ok := h.m.Session(ps.ID)
	rows, _, err = history.History(ctx, resolver.HistoryFilter{TitleKey: movieKey})
	if err != nil || !ok || len(rows) != 2 {
		t.Fatalf("history after delivery = %+v, active=%t, err=%v", rows, ok, err)
	}
	if played := rows[0]; !played.Played || !played.Kept || played.ReleaseID != active.Resolution.Release.ID ||
		played.PlaybackDevice != caps.DeviceName || !played.Failover || !strings.Contains(played.PlaybackReason, "source unavailable") {
		t.Fatalf("history delivered release = %+v, active release = %s", played, active.Resolution.Release.ID)
	}
	if rows[1].ReleaseID != a.ID || rows[1].Played || rows[1].Kept {
		t.Fatalf("history resolver pick = %+v", rows[1])
	}
}
