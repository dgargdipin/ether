package playback

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type runtimeRejectRecorder struct {
	core.Resolver
	rejected string
}

func (r *runtimeRejectRecorder) RejectRelease(_ context.Context, _ core.RatingKey, rel core.Release) error {
	r.rejected = rel.ID
	return nil
}

func TestWrongShowRuntimePersistedResume(t *testing.T) {
	const name = "Whos.the.Boss.S01E11.1080p.VIKI.WEB-DL.AAC2.0.H.264-FUZEER"
	duration := 45*time.Minute + 51*time.Second
	rels := func() []*fakeRelease {
		right := mkv("right", 100000, 25*time.Minute)
		right.Name = "Whos.the.Boss.S01E11.mkv"
		return []*fakeRelease{mkv("rel1", 100000, duration), right}
	}
	first, second, _, _ := restartHarnesses(t, rels, nil)
	// Seed the old server's remembered selection and persisted probe.
	first.resolver.candidates[0].Name = name
	first.resolver.candidates[0].TitleIDs = core.IDs{TVDB: 76587}
	first.catalog.titles[movieKey].Runtime = duration
	first.prepare(owner, movieKey, "old")
	if err := first.m.Close(); err != nil {
		t.Fatal(err)
	}
	title := &core.Title{Key: movieKey, Type: core.TypeEpisode, ShowTitle: "Who's the Boss?", Title: "Samantha's Growing Up", Season: 1, Episode: 11, ShowIDs: core.IDs{TVDB: 76587}, Runtime: 25 * time.Minute}
	second.catalog.titles[movieKey] = title
	second.resolver.candidates = append(second.resolver.candidates, core.Release{ID: "right", Name: "Whos.the.Boss.1984.S01E09-14"})
	recorder := &runtimeRejectRecorder{Resolver: second.resolver}
	second.m.deps.Resolver = recorder
	// prepare supplies no offset: the remembered release still must be checked.
	ps := second.prepare(owner, movieKey, "new")
	if ps.Resolution.Release.ID != "right" || recorder.rejected != "rel1" {
		t.Fatalf("played %s, rejected %s", ps.Resolution.Release.ID, recorder.rejected)
	}
	if ps.SegmentStart != 0 {
		t.Fatalf("started single-episode file at %s", ps.SegmentStart)
	}
	if second.tr.probes != 1 {
		t.Fatalf("probes = %d; persisted wrong probe should be reused", second.tr.probes)
	}
	for _, tc := range []struct {
		name     string
		filename string
		duration time.Duration
		wrong    bool
	}{
		{name, "", duration, true},
		{"Show.S01E09-14", "Show.S01E11.mkv", 25 * time.Minute, false},
		{"Show.S01E09-14", "Show.S01E11-E12.mkv", 50 * time.Minute, false},
		{"Show.S01E11-E12", "obfuscated.mkv", 50 * time.Minute, false},
		{"Show.S01E11-E12", "obfuscated.mkv", 25 * time.Minute, true},
		{"Show.S01E11", "", 32 * time.Minute, false},
	} {
		if got := releaseRuntimeMismatch(title, core.Release{Name: tc.name}, tc.filename, tc.duration, false); got != tc.wrong {
			t.Errorf("%s, file %q: mismatch %v", tc.name, tc.filename, got)
		}
	}
}

type slotRuntimeCatalog struct {
	core.Catalog
	count int
}

func (c slotRuntimeCatalog) StoredSeasonEpisodeCount(context.Context, *core.Title) (int, error) {
	return c.count, nil
}

type slotRuntimeResolver struct {
	core.Resolver
	highest int
}

func (r slotRuntimeResolver) HighestKnownSeasonReleaseEpisode(*core.Title, *core.Resolution) int {
	return r.highest
}

func TestBroadcastSlotRuntimeMismatch(t *testing.T) {
	title := &core.Title{Type: core.TypeEpisode, Title: "Stone and Sky", Season: 1, Episode: 2, Runtime: 12 * time.Minute}
	const numbered = "Show.S01E02.1080p.WEB-DL"
	for _, tc := range []struct {
		label, name, file string
		count, highest    int
		mismatch          bool
	}{
		{"slot numbered", numbered, "", 4, 2, true},
		{"55 percent", numbered, "", 20, 11, true},
		{"above threshold", numbered, "", 20, 12, false},
		{"small season", numbered, "", 3, 1, false},
		{"unknown release numbers", numbered, "", 4, 0, false},
		{"matching release subtitle", "Show.S01E02.Stone.and.Sky.1080p.WEB-DL", "", 4, 2, false},
		{"matching file subtitle", numbered, "Show.S01E02.Stone.and.Sky.mkv", 4, 2, false},
		{"matching number but wrong subtitle", "Show.S01E02.Different.Story.1080p.WEB-DL", "", 4, 2, true},
		{"explicit episode pair", "Show.S01E02-E03.1080p.WEB-DL", "", 4, 2, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			m := Manager{deps: Deps{
				Catalog:  slotRuntimeCatalog{count: tc.count},
				Resolver: slotRuntimeResolver{highest: tc.highest},
			}}
			res := &core.Resolution{Release: core.Release{Name: tc.name}}
			probed := 24 * time.Minute
			slotMismatch := implicitDoubleEpisode(title, res.Release, tc.file, probed) &&
				m.broadcastSlotMismatch(context.Background(), title, res, tc.file)
			if got := releaseRuntimeMismatch(title, res.Release, tc.file, probed, slotMismatch); got != tc.mismatch {
				t.Errorf("runtime mismatch = %t, want %t", got, tc.mismatch)
			}
		})
	}
}

func TestMovieRuntimeRejectsMislabeledReleaseAndKeepsExtendedCut(t *testing.T) {
	const theatrical = 179 * time.Minute
	const extended = 245 * time.Minute
	h := newHarness(t, []*fakeRelease{
		mkv("wrong-file", 100_000, 115*time.Minute),
		mkv("extended-cut", 100_000, extended),
	}, []string{"wrong-file", "extended-cut"})
	h.catalog.titles[movieKey] = &core.Title{
		Key: movieKey, Type: core.TypeMovie, Title: "The Lord of the Rings: The Two Towers", Year: 2002, Runtime: theatrical,
	}
	h.resolver.candidates[0].Name = "The.Lord.of.the.Rings.The.Two.Towers.2002.Theatrical.1080p.BluRay"
	h.resolver.candidates[1].Name = "The.Lord.of.the.Rings.The.Two.Towers.2002.Extended.Edition.2160p.WEB-DL"
	recorder := &runtimeRejectRecorder{Resolver: h.resolver}
	h.m.deps.Resolver = recorder
	ps := h.prepare(owner, movieKey, "movie-runtime")
	if ps.Resolution.Release.ID != "extended-cut" || ps.Info.Duration != extended || recorder.rejected != "wrong-file" {
		t.Fatalf("played %s at %v, rejected %s", ps.Resolution.Release.ID, ps.Info.Duration, recorder.rejected)
	}
}

type movieCheckingResolver struct {
	core.Resolver
	identity *resolver.Service
}

func (r movieCheckingResolver) MovieReleaseTitleConflicts(ctx context.Context, title *core.Title, release core.Release) bool {
	return r.identity.MovieReleaseTitleConflicts(ctx, title, release)
}

func TestMovieFailoverSkipsPreviouslyAdmittedWrongTitle(t *testing.T) {
	const duration = 179 * time.Minute
	h := newHarness(t, []*fakeRelease{
		mkv("initial", 100_000, duration),
		mkv("wrong-title", 100_000, duration),
		mkv("backup", 100_000, duration),
	}, []string{"initial", "wrong-title", "backup"})
	title := &core.Title{
		Key: movieKey, Type: core.TypeMovie, Title: "The Lord of the Rings: The Two Towers", Year: 2002,
		IDs: core.IDs{TMDB: 121, IMDB: "tt0167261"}, Runtime: duration,
		AlternativeTitles: []string{"The Two Towers"},
	}
	h.catalog.titles[movieKey] = title
	h.resolver.candidates[0].Name = "The.Lord.of.the.Rings.The.Two.Towers.2002.1080p.BluRay.x264-OFT"
	h.resolver.candidates[1].Name = "The.Ring.2002.2160p.ATVP.PMTP.WEB-DL.DD.5.1.DV.HDR.H.265-PiRaTeS"
	h.resolver.candidates[1].TitleIDs = title.IDs
	h.resolver.candidates[2].Name = "The.Two.Towers.2002.1080p.BluRay"
	identity := resolver.New(nil, nil, nil, config.Config{}, resolver.Options{})
	defer identity.Close()
	h.m.deps.Resolver = movieCheckingResolver{Resolver: h.resolver, identity: identity}
	h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
		return []byte("nzb-" + r.ID), nil
	}

	ps := h.prepare(owner, movieKey, "movie-failover")
	next, err := h.m.Failover(t.Context(), ps.ID, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if next.Resolution.Release.ID != "backup" {
		t.Fatalf("failover played %s, want the verified title alias", next.Resolution.Release.ID)
	}
	h.engine.mu.Lock()
	defer h.engine.mu.Unlock()
	if slices.Contains(h.engine.opens, "wrong-title") {
		t.Fatal("wrong-title alternate reached the media engine")
	}
}
