package playback

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// The open-time episode check honours the later-season number the resolver
// proved, and only for that episode.
func TestSeasonSplitPassesOpenCheck(t *testing.T) {
	const name = "Boundary.Bay.S02E13.German.1080p.WEB.H264-GRP"
	title := &core.Title{Key: core.EpisodeKey(1234, 1, 13), Type: core.TypeEpisode, ShowTitle: "Boundary Bay", Season: 1, Episode: 13}
	rel := core.Release{ID: "boundary-bay", Name: name, Info: releaseparse.Parse(name)}
	if releaseMatchesTitle(rel, title) {
		t.Fatal("unmapped release accepted")
	}
	rel.Target = &core.ReleaseTarget{CanonicalSeason: 1, CanonicalEpisode: 13, Season: 2, Episode: 13,
		Aliases: []core.EpisodeNumber{{Season: 2, Episode: 13}}, SeasonSplit: true}
	ctx := context.Background()
	resume := newTestResumeStore(t)
	payload, err := json.Marshal(map[string]any{"path": name + ".mkv", "target": rel.Target})
	if err != nil {
		t.Fatal(err)
	}
	nzb := append([]byte(debridPayloadPrefix), payload...)
	if err := resume.save(ctx, resumeRecord{userID: 7, key: title.Key, release: rel, updatedAt: time.Now()}, nzb); err != nil {
		t.Fatal(err)
	}
	rec, err := resume.get(ctx, 7, title.Key)
	if err != nil || rec == nil || rec.release.Target == nil || !rec.release.Target.SeasonSplit {
		t.Fatalf("split target lost on resume: %+v, %v", rec, err)
	}
	savedPayload, err := resume.readResumeNZB(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if !releaseMatchesTitle(rec.release, title) || !payloadMatchesTitle(savedPayload, title) {
		t.Fatal("mapped release rejected")
	}
	wrongFile := []byte(strings.Replace(string(savedPayload), name, strings.Replace(name, "S02E13", "S02E14", 1), 1))
	if payloadMatchesTitle(wrongFile, title) {
		t.Fatal("mapping accepted a different release file")
	}
	title.EpisodeOrder.Source = core.MetadataTVDB
	if releaseMatchesTitle(rec.release, title) || payloadMatchesTitle(savedPayload, title) {
		t.Fatal("TMDB split accepted for a TVDB episode")
	}
	title.EpisodeOrder.Source = ""
	title.Episode = 25
	if releaseMatchesTitle(rec.release, title) || payloadMatchesTitle(savedPayload, title) {
		t.Fatal("mapping accepted for another episode")
	}
}

func TestTVDBSeasonSplitUnlimitedBladeWorksOpenAndResume(t *testing.T) {
	const name = "Fate.Stay.Night.Unlimited.Blade.Works.S02E09.Answer.1080p.FLAC.2.0.AVC.REMUX-FraMeSToR"
	tvdbAired := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	// Matched TVDB-ordered episodes retain their TMDB EpisodeKey (S02E09) while
	// displaying and resolving under TVDB S01E21 coordinates.
	epKey := core.EpisodeKey(60863, 2, 9)
	title := &core.Title{
		Key:          epKey,
		Type:         core.TypeEpisode,
		ShowKey:      core.ShowKey(60863),
		ShowIDs:      core.IDs{TMDB: 60863, TVDB: 279557},
		ShowTitle:    "Fate/stay night [Unlimited Blade Works]",
		ShowYear:     2014,
		Title:        "Answer",
		Season:       1,
		Episode:      21,
		Keywords:     []string{"anime"},
		EpisodeOrder: tvdbAired,
	}
	rel := core.Release{
		ID:       "framestor-ubw",
		Name:     name,
		Protocol: core.ProtocolTorrent,
		Info:     releaseparse.Parse(name),
	}
	if releaseMatchesTitle(rel, title) {
		t.Fatal("unmapped split release accepted")
	}
	rel.Target = &core.ReleaseTarget{
		CanonicalSeason:  1,
		CanonicalEpisode: 21,
		Season:           2,
		Episode:          9,
		Aliases:          []core.EpisodeNumber{{Season: 2, Episode: 9}},
		SeasonSplit:      true,
		EpisodeOrder:     tvdbAired,
		ShowYear:         2014,
		EpisodeTitle:     "Answer",
		Anime:            true,
	}
	rawPayload, err := json.Marshal(map[string]any{"path": name + ".mkv", "target": rel.Target})
	if err != nil {
		t.Fatal(err)
	}
	nzb := append([]byte(debridPayloadPrefix), rawPayload...)
	if !releaseMatchesTitle(rel, title) || !payloadMatchesTitle(nzb, title) {
		t.Fatalf("proven TVDB split rejected: reason=%q", (&Manager{}).releaseIdentityRejection(context.Background(), rel, title))
	}

	// Wrong episode under the same TVDB order must still be rejected.
	otherEp := *title
	otherEp.Episode = 22
	if releaseMatchesTitle(rel, &otherEp) || payloadMatchesTitle(nzb, &otherEp) {
		t.Fatal("TVDB split accepted for a different episode")
	}

	// Different episode orders (TMDB aired or TVDB DVD) must reject a TVDB aired split.
	for _, wrongOrder := range []core.EpisodeOrder{
		{},
		{Source: core.MetadataTMDB, Kind: core.OrderAired},
		{Source: core.MetadataTVDB, Kind: core.OrderDVD},
	} {
		wrongTitle := *title
		wrongTitle.EpisodeOrder = wrongOrder
		if releaseMatchesTitle(rel, &wrongTitle) || payloadMatchesTitle(nzb, &wrongTitle) {
			t.Fatalf("TVDB aired split accepted under episode order %+v", wrongOrder)
		}
	}

	// End-to-end manual pick + persisted ResumePoint / ResumeFor agreement.
	h := newHarness(t, []*fakeRelease{mkv("framestor-ubw", 4<<20, 24*time.Minute)}, []string{"framestor-ubw"})
	h.catalog.titles[epKey] = title
	h.resolver.candidates[0] = rel
	slot := core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODAsInMiOiJyZW11eCJ9"
	h.m.deps.Resolver = slotTestResolver{Resolver: h.resolver, selector: slot, release: rel.ID}

	ctx := t.Context()
	caps := defaultCaps("ubw-client")
	ps, err := h.m.PrepareExactVariant(ctx, owner, epKey, caps, slot)
	if err != nil || ps == nil || ps.Resolution.Release.ID != rel.ID {
		t.Fatalf("PrepareExactVariant on TVDB split slot: ps=%+v err=%v", ps, err)
	}
	h.m.Stop(ps.ID)

	if rp, err := h.m.ResumePoint(ctx, owner.ID, epKey); err != nil || rp == nil || rp.Release.ID != rel.ID {
		t.Fatalf("ResumePoint dropped TVDB split release: rp=%+v err=%v", rp, err)
	}
	if rp, err := h.m.ResumeFor(ctx, owner, epKey, caps); err != nil || rp == nil || rp.Release.ID != rel.ID {
		t.Fatalf("ResumeFor dropped TVDB split release: rp=%+v err=%v", rp, err)
	}
}

func TestManualPickIdentityRejectionDoesNotPoisonRetry(t *testing.T) {
	epKey := core.EpisodeKey(60863, 1, 21)
	title := &core.Title{
		Key:       epKey,
		Type:      core.TypeEpisode,
		ShowKey:   core.ShowKey(60863),
		ShowTitle: "Fate/stay night [Unlimited Blade Works]",
		ShowYear:  2014,
		Title:     "Answer",
		Season:    1,
		Episode:   21,
	}
	const wrongName = "Fate.Stay.Night.Unlimited.Blade.Works.S02E10.Wrong.1080p.REMUX-GRP"
	const rightName = "Fate.Stay.Night.Unlimited.Blade.Works.S01E21.Answer.1080p.REMUX-GRP"

	h := newHarness(t, []*fakeRelease{mkv("remux-pick", 4<<20, 24*time.Minute), mkv("web-alt", 2<<20, 24*time.Minute)}, []string{"remux-pick", "web-alt"})
	h.catalog.titles[epKey] = title
	h.resolver.candidates[0] = core.Release{ID: "remux-pick", Name: wrongName, Info: releaseparse.Parse(wrongName)}
	h.resolver.candidates[1] = core.Release{ID: "web-alt", Name: "Fate.Stay.Night.Unlimited.Blade.Works.S01E21.Answer.1080p.WEB-GRP", Info: releaseparse.Parse("Fate.Stay.Night.Unlimited.Blade.Works.S01E21.Answer.1080p.WEB-GRP")}
	slot := core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODAsInMiOiJyZW11eCJ9"
	h.m.deps.Resolver = slotTestResolver{Resolver: h.resolver, selector: slot, release: "remux-pick"}

	ctx := core.WithExplicitPlay(t.Context())
	caps := defaultCaps("manual-pick")
	variant := core.ReleaseVariant{ID: slot, Label: "1080p Remux", Release: h.resolver.candidates[0]}

	open := func(openCtx context.Context, sel string) (*core.PlaySession, error) {
		return h.m.PrepareExactVariant(openCtx, owner, epKey, caps, sel)
	}
	_, err := open(core.WithExactReleaseChoice(ctx, variant.Release), variant.Release.ID)
	if !errors.Is(err, core.ErrReleaseIdentity) || errors.Is(err, core.ErrVersionUnavailable) {
		t.Fatalf("exact manual pick identity rejection err = %v, want ErrReleaseIdentity without ErrVersionUnavailable", err)
	}
	callsBeforeRetry := len(h.resolver.excludes)
	if _, retryErr := core.RetryVersionCopy(ctx, variant, "", err, open); !errors.Is(retryErr, core.ErrReleaseIdentity) {
		t.Fatalf("RetryVersionCopy err = %v, want ErrReleaseIdentity", retryErr)
	}
	if len(h.resolver.excludes) != callsBeforeRetry {
		t.Fatalf("RetryVersionCopy ran SameTier retry after identity rejection (resolves=%d, want %d)", len(h.resolver.excludes), callsBeforeRetry)
	}
	if h.m.isReleaseStale(t.Context(), epKey, "remux-pick") {
		t.Fatal("exact manual pick identity rejection marked release stale")
	}

	// Non-exact slot failover must also skip noteStaleRelease on open-boundary identity rejection.
	fallbackPS, err := h.m.PrepareVariant(t.Context(), owner, epKey, caps, slot)
	if err != nil || fallbackPS == nil || fallbackPS.Resolution.Release.ID != "web-alt" {
		t.Fatalf("non-exact slot fallback: ps=%+v err=%v", fallbackPS, err)
	}
	h.m.Stop(fallbackPS.ID)
	if h.m.isReleaseStale(t.Context(), epKey, "remux-pick") {
		t.Fatal("non-exact slot identity rejection marked release stale (poisoning later tries)")
	}

	// Once the target mapping matches the episode, retrying the slot plays remux-pick without excluding it.
	h.resolver.mu.Lock()
	h.resolver.candidates[0] = core.Release{ID: "remux-pick", Name: rightName, Info: releaseparse.Parse(rightName)}
	h.resolver.excludes = nil
	h.resolver.mu.Unlock()

	ps, err := h.m.PrepareExactVariant(ctx, owner, epKey, caps, slot)
	if err != nil || ps == nil || ps.Resolution.Release.ID != "remux-pick" {
		t.Fatalf("retry after identity rejection: ps=%+v err=%v", ps, err)
	}
	h.m.Stop(ps.ID)
	if len(h.resolver.excludes) != 1 || len(h.resolver.excludes[0]) != 0 {
		t.Fatalf("retry passed stale exclusions to resolver: %+v", h.resolver.excludes)
	}
}

func TestSeasonSplitRejectsMultiEpisodeAndUnnumberedReleases(t *testing.T) {
	tvdbAired := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	title := &core.Title{
		Key:          core.EpisodeKey(60863, 2, 9),
		Type:         core.TypeEpisode,
		ShowKey:      core.ShowKey(60863),
		ShowTitle:    "Fate/stay night [Unlimited Blade Works]",
		ShowYear:     2014,
		Title:        "Answer",
		Season:       1,
		Episode:      21,
		EpisodeOrder: tvdbAired,
	}
	target := &core.ReleaseTarget{
		CanonicalSeason:  1,
		CanonicalEpisode: 21,
		Season:           2,
		Episode:          9,
		Aliases:          []core.EpisodeNumber{{Season: 2, Episode: 9}},
		SeasonSplit:      true,
		EpisodeOrder:     tvdbAired,
		ShowYear:         2014,
		EpisodeTitle:     "Answer",
	}
	for _, name := range []string{
		"Fate.Stay.Night.Unlimited.Blade.Works.S02E01-E12.2014.1080p.BluRay.x264-GRP",
		"Fate.Stay.Night.Unlimited.Blade.Works.S02E08-E09.2014.1080p.BluRay.x264-GRP",
		"Fate.Stay.Night.Unlimited.Blade.Works.2014.Answer.1080p.BluRay.x264-GRP",
		"Fate.Stay.Night.Unlimited.Blade.Works.S02.Complete.2014.1080p.BluRay.x264-GRP",
	} {
		rel := core.Release{
			ID:     "rel-" + name,
			Name:   name,
			Info:   releaseparse.Parse(name),
			Target: target,
		}
		if releaseMatchesTitle(rel, title) {
			t.Errorf("SeasonSplit accepted non-single-episode release %q", name)
		}
	}
}

type countingResumeCatalog struct {
	core.Catalog
	getCalls      int
	cachedCalls   int
	subtitleCalls int
}

func (c *countingResumeCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.getCalls++
	return c.Catalog.Get(ctx, key)
}

func (c *countingResumeCatalog) CachedGet(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.cachedCalls++
	return c.Catalog.Get(ctx, key)
}

func (c *countingResumeCatalog) StoredEpisodeTitles(context.Context, core.RatingKey) (map[core.RatingKey][]string, error) {
	c.subtitleCalls++
	return map[core.RatingKey][]string{}, nil
}

func TestResumedVersionTileRenderAvoidsCatalogAndSubtitleSQL(t *testing.T) {
	const name = "Fate.Stay.Night.Unlimited.Blade.Works.S02E09.Alt.Subtitle.1080p.REMUX-FraMeSToR"
	tvdbAired := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	epKey := core.EpisodeKey(60863, 2, 9)
	title := &core.Title{
		Key:          epKey,
		Type:         core.TypeEpisode,
		ShowKey:      core.ShowKey(60863),
		ShowIDs:      core.IDs{TMDB: 60863, TVDB: 279557},
		ShowTitle:    "Fate/stay night [Unlimited Blade Works]",
		ShowYear:     2014,
		Title:        "Answer",
		Season:       1,
		Episode:      21,
		Keywords:     []string{"anime"},
		EpisodeOrder: tvdbAired,
	}
	rel := core.Release{
		ID:       "framestor-ubw-tile",
		Name:     name,
		Protocol: core.ProtocolTorrent,
		Info:     releaseparse.Parse(name),
		Target: &core.ReleaseTarget{
			CanonicalSeason:  1,
			CanonicalEpisode: 21,
			Season:           2,
			Episode:          9,
			Aliases:          []core.EpisodeNumber{{Season: 2, Episode: 9}},
			SeasonSplit:      true,
			EpisodeOrder:     tvdbAired,
			ShowYear:         2014,
			EpisodeTitle:     "Answer",
			Anime:            true,
		},
	}

	h := newHarness(t, []*fakeRelease{mkv("framestor-ubw-tile", 4<<20, 24*time.Minute)}, []string{"framestor-ubw-tile"})
	h.catalog.titles[epKey] = title
	h.resolver.candidates[0] = rel

	ctx := t.Context()
	caps := defaultCaps("tile-client")
	ps, err := h.m.Prepare(ctx, owner, epKey, caps)
	if err != nil || ps == nil {
		t.Fatalf("Prepare: ps=%+v err=%v", ps, err)
	}
	h.m.Stop(ps.ID)
	h.m.waitResumeSaves()

	counter := &countingResumeCatalog{Catalog: h.catalog}
	h.m.deps.Catalog = counter

	// List/tile renders pass the already-loaded Title via ResumedVersionForTitle:
	// zero Catalog.Get, zero CachedGet, and zero StoredEpisodeTitles scans.
	info, gotRel, _, ok := h.m.ResumedVersionForTitle(ctx, owner, title, caps)
	if !ok || gotRel.ID != rel.ID || info.Estimated {
		t.Fatalf("ResumedVersionForTitle = (est=%v, id=%q, ok=%v), want hit %q", info.Estimated, gotRel.ID, ok, rel.ID)
	}
	if counter.getCalls != 0 || counter.cachedCalls != 0 || counter.subtitleCalls != 0 {
		t.Fatalf("ResumedVersionForTitle triggered catalogue SQL: get=%d cached=%d subtitles=%d",
			counter.getCalls, counter.cachedCalls, counter.subtitleCalls)
	}

	// Key-only ResumedVersion under LocalResponse + reqmemo must use CachedGet
	// (never remote Catalog.Get) and never run StoredEpisodeTitles.
	localCtx := reqmemo.With(core.WithLocalResponse(ctx))
	_, gotRel, _, ok = h.m.ResumedVersion(localCtx, owner, epKey, caps)
	if !ok || gotRel.ID != rel.ID {
		t.Fatalf("ResumedVersion(local) = (id=%q, ok=%v), want hit %q", gotRel.ID, ok, rel.ID)
	}
	if counter.getCalls != 0 || counter.cachedCalls != 1 || counter.subtitleCalls != 0 {
		t.Fatalf("ResumedVersion(local) counts: get=%d cached=%d subtitles=%d; want 0, 1, 0",
			counter.getCalls, counter.cachedCalls, counter.subtitleCalls)
	}
}
