package resolver

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const (
	cont13 = "Night.Harbor.2024.S02E13.German.ML.ANiME.1080p.CR.WEB.H264-NEST"
	cont14 = "Night.Harbor.2024.S02E14.German.ML.ANiME.1080p.CR.WEB.H264-NEST"
	again1 = "Night.Harbor.2024.S02E01.German.ML.ANiME.1080p.CR.WEB.H264-NEST"
)

var testSplit = core.SeasonSplit{Season: 2, Offset: 12, Length: 13, Titles: map[int]string{
	13: "You Aren't E-Rank, Are You", 14: "I Suppose You Aren't Aware", 25: "On to the Next Target",
}}

func splitRelease(name string) core.Release {
	return core.Release{ID: name, Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolUsenet, Size: 1 << 30}
}

func splitRequest(episode int) core.SearchRequest {
	return core.SearchRequest{Type: core.TypeEpisode, Title: "Night Harbor", Year: 2024, Season: 1, Episode: episode,
		EpisodeTitle: "Folge", IDs: core.IDs{TMDB: 4242}}
}

func TestSeasonSplitProof(t *testing.T) {
	const (
		titled13 = "Night.Harbor.2024.S02E13.On.to.the.Next.Target.1080p.CR.WEB-DL.H.264-HUB"
		titled14 = "Night.Harbor.2024.S02E14.I.Suppose.You.Arent.Aware.1080p.CR.WEB-DL.H.264-HUB"
		unknown  = "Night.Harbor.2024.S02E13.Etwas.Ganz.Anderes.1080p.CR.WEB-DL.H.264-HUB"
		other720 = "Night.Harbor.2024.S02E14.German.ML.ANiME.720p.CR.WEB.H264-NEST"
		another  = "Other.Show.2024.S02E13.German.ML.ANiME.1080p.CR.WEB.H264-NEST"
		pack     = "Night.Harbor.2024.S02.German.ML.ANiME.1080p.CR.WEB.H264-NEST"
	)
	for _, tc := range []struct {
		name  string
		names []string
		want  map[int][]string
	}{
		{"count runs on", []string{cont13, cont14}, map[int][]string{13: {cont13}, 14: {cont14}, 25: nil}},
		{"count restarts", []string{again1, cont13}, map[int][]string{13: {again1}, 25: {cont13}}},
		{"no sibling", []string{cont13}, map[int][]string{13: nil, 25: nil}},
		{"both counts in one style", []string{again1, cont13, cont14}, map[int][]string{13: {again1}, 14: {cont14}, 25: nil}},
		{"sibling published differently", []string{cont13, other720}, map[int][]string{13: nil, 25: nil}},
		{"title names the other episode", []string{titled13, titled14}, map[int][]string{13: nil, 14: {titled14}, 25: {titled13}}},
		{"unrecognised title", []string{unknown, titled14}, map[int][]string{13: nil, 25: nil}},
		{"another show or a pack", []string{another, pack, cont14}, map[int][]string{13: nil}},
	} {
		var evidence []core.Release
		for _, name := range tc.names {
			evidence = append(evidence, splitRelease(name))
		}
		for episode, want := range tc.want {
			var got []string
			for _, rel := range addProvenSplit(splitRequest(episode), testSplit, nil, evidence, splitPreference{}) {
				got = append(got, rel.Name)
				if !seasonSplitTarget(rel, splitRequest(episode)) || seasonSplitTarget(rel, splitRequest(episode+1)) {
					t.Errorf("%s: target %+v", tc.name, rel.Target)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: episode %d got %v, want %v", tc.name, episode, got, want)
			}
		}
	}
}

// When the episode was found and only the viewer's language is missing, the
// later season adds only releases in that language: a higher resolution in
// another one would otherwise outrank the release the search had found.
func TestSeasonSplitAddsOnlyMissingLanguage(t *testing.T) {
	const (
		japanese14 = "Night.Harbor.2024.S01E14.1080p.CR.WEB-DL.AAC2.0.H.264-GRP"
		uhd14      = "Night.Harbor.S02E02.2160p.CR.WEB-DL.JPN.AAC2.0.H.265-HUB"
	)
	show := &core.Title{Type: core.TypeEpisode, Language: "ja"}
	for _, tc := range []struct {
		name        string
		found, want []string
		audio       []string
	}{
		{"episode found, language missing", []string{japanese14}, []string{japanese14, cont14}, []string{"de", "en"}},
		{"episode missing", nil, []string{uhd14, cont14}, []string{"de", "en"}},
		{"original language, episode missing", nil, []string{uhd14, cont14}, []string{"ja"}},
		{"original language missing", []string{cont14}, []string{cont14, uhd14}, []string{"ja"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			indexer := &splitIndexer{season: []string{uhd14, cont14}}
			svc := New(indexer, fakeHealth{}, nil, testCfg(), Options{SeasonSplits: func(context.Context, int64) ([]core.SeasonSplit, error) {
				return []core.SeasonSplit{testSplit}, nil
			}})
			defer svc.Close()
			var found []core.Release
			for _, name := range tc.found {
				found = append(found, splitRelease(name))
			}
			ctx := withSeasonSplit(context.Background(), tc.audio, show)
			svc.cachedSplitMetadata(ctx, splitRequest(14))
			svc.bgWG.Wait()
			var got []string
			for _, rel := range svc.addSeasonSplit(ctx, splitRequest(14), found) {
				got = append(got, rel.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	if got := addProvenSplit(splitRequest(14), testSplit, nil, []core.Release{splitRelease(uhd14), splitRelease(cont14)}, splitPreference{language: "de"}); len(got) != 1 || got[0].Name != cont14 {
		t.Fatalf("language filter: %v", got)
	}
}

func TestSeasonSplitPreservesExistingAliasTarget(t *testing.T) {
	req := splitRequest(13)
	req.ReleaseAliases = []core.EpisodeNumber{{Season: 2, Episode: 13}}
	rel := withTarget(splitRelease(cont13), req)
	got := addProvenSplit(req, testSplit, []core.Release{rel}, []core.Release{rel, splitRelease(cont14)}, splitPreference{})
	if len(got) != 1 || got[0].Target != rel.Target || got[0].Target.SeasonSplit {
		t.Fatalf("split changed an already accepted target: %+v", got)
	}
}

func TestSeasonSplitRespectsExplicitNumbering(t *testing.T) {
	for _, numbering := range []core.ReleaseNumbering{{CanonicalOnly: true}, {Explicit: true}} {
		svc := New(&splitIndexer{}, fakeHealth{}, nil, testCfg(), Options{
			EpisodeNumbering: func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
				return numbering, nil
			},
			SeasonSplits: func(context.Context, int64) ([]core.SeasonSplit, error) {
				return []core.SeasonSplit{testSplit}, nil
			},
		})
		ctx := withSeasonSplit(context.Background(), []string{"de"}, nil)
		req := splitRequest(13)
		rel := targetSeasonSplit(splitRelease(again1), req)
		svc.cachedSplitMetadata(ctx, req)
		svc.bgWG.Wait()
		mapped := svc.explicitNumberedRequest(ctx, req)
		if got := svc.addSeasonSplit(ctx, mapped, nil); len(got) != 0 || !mapped.DisableSeasonSplits {
			t.Errorf("explicit numbering widened the search: %+v", got)
		}
		title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 13, ShowTitle: req.Title, ShowIDs: req.IDs, ShowYear: req.Year}
		if svc.RememberedReleaseAllowed(ctx, title, rel) {
			t.Error("explicit numbering accepted a remembered split")
		}
		_ = svc.Close()
	}
}

func TestSeasonSplitLoadsMetadataOffPlayPath(t *testing.T) {
	indexer := &splitIndexer{season: []string{again1}}
	started, unblock := make(chan struct{}), make(chan struct{})
	svc := New(indexer, fakeHealth{}, nil, testCfg(), Options{SeasonSplits: func(ctx context.Context, _ int64) ([]core.SeasonSplit, error) {
		close(started)
		select {
		case <-unblock:
			return []core.SeasonSplit{testSplit}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}})
	defer svc.Close()
	ctx, coverage := core.WithSearchCoverage(withSeasonSplit(context.Background(), []string{"de"}, nil))
	req := splitRequest(13)
	done := make(chan []core.Release, 1)
	go func() { done <- svc.addSeasonSplit(ctx, req, nil) }()
	select {
	case got := <-done:
		if len(got) != 0 || !coverage.Incomplete() || indexer.searched() != 0 {
			t.Fatalf("cold lookup: %v, incomplete=%v, searches=%d", got, coverage.Incomplete(), indexer.searched())
		}
	case <-time.After(time.Second):
		t.Fatal("split metadata blocked the search")
	}
	<-started
	close(unblock)
	svc.bgWG.Wait()
	ctx = withSeasonSplit(context.Background(), []string{"de"}, nil)
	if got := svc.addSeasonSplit(ctx, splitRequest(12), nil); len(got) != 0 || indexer.searched() != 0 {
		t.Fatal("queried a later season for an episode outside the split")
	}
	if got := svc.addSeasonSplit(ctx, req, nil); len(got) != 1 || !seasonSplitTarget(got[0], req) || indexer.searched() != 1 {
		t.Fatalf("warm lookup: %v, searches=%d", got, indexer.searched())
	}
}

func TestSeasonSplitTargetDoesNotCarryOver(t *testing.T) {
	rel := targetSeasonSplit(splitRelease(cont14), splitRequest(14))
	if rel.Target == nil || rel.Target.Season != 2 || rel.Target.Episode != 14 || rel.Target.CanonicalEpisode != 14 {
		t.Fatalf("target: %+v", rel.Target)
	}
	if again := withTarget(rel, splitRequest(14)); !seasonSplitTarget(again, splitRequest(14)) || len(again.Target.Aliases) != 1 {
		t.Fatalf("lost mapping: %+v", again.Target)
	}
	mapped := splitRequest(15)
	mapped.ReleaseAliases = []core.EpisodeNumber{{Season: 2, Episode: 3}}
	if moved := withTarget(rel, mapped); moved.Target.SeasonSplit || seasonSplitTarget(moved, mapped) {
		t.Fatalf("proof reused for another episode: %+v", moved.Target)
	}
}

type splitIndexer struct {
	fakeIndexer
	mu                       sync.Mutex
	episode, season, rescued []string
	queries                  []core.SearchRequest
}

func (x *splitIndexer) answer(req core.SearchRequest, names []string) []core.Release {
	var out []core.Release
	for _, name := range names {
		out = append(out, splitRelease(name))
	}
	return out
}

func (x *splitIndexer) Search(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.queries = append(x.queries, req)
	if req.Season == 2 && req.Episode == 0 {
		return x.answer(req, x.season), nil
	}
	return x.answer(req, x.episode), nil
}

func (x *splitIndexer) SearchRescue(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if req.Season == 2 {
		return nil, nil
	}
	return x.answer(req, x.rescued), nil
}

func (x *splitIndexer) searched() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.queries)
}

func TestResolveSplitSeason(t *testing.T) {
	const japanese = "Night.Harbor.2024.S01E13.1080p.CR.WEB-DL.AAC2.0.H.264-GRP"
	const japanese25 = "Night.Harbor.2024.S01E25.1080p.CR.WEB-DL.AAC2.0.H.264-GRP"
	const unproven = "Night.Harbor.2024.S02E13.Unrelated.Subtitle.German.1080p.WEB-GRP"
	title := func(episode int) *core.Title {
		return &core.Title{Key: core.EpisodeKey(4242, 1, episode), Type: core.TypeEpisode, Title: "Folge", ShowTitle: "Night Harbor",
			ShowKey: core.ShowKey(4242), ShowIDs: core.IDs{TMDB: 4242}, ShowYear: 2024, Season: 1, Episode: episode, Language: "ja",
			Keywords: []string{"anime"}, AbsoluteEpisode: episode}
	}
	for _, tc := range []struct {
		name, audio, canonical string
		season, rescued        []string
		episode, searches      int
		want                   string
	}{
		{"found by season search", "de", japanese, []string{cont13, cont14}, nil, 13, 2, cont13},
		{"found by rescue, proven by season search", "de", japanese, []string{cont14}, []string{cont13, unproven}, 13, 2, cont13},
		{"count restarts", "de", japanese, []string{again1}, nil, 13, 2, again1},
		{"original language needs nothing more", "ja", japanese, []string{cont13, cont14}, nil, 13, 1, japanese},
		{"same name is another episode", "de", japanese25, []string{cont13, cont14}, []string{cont13}, 25, 2, japanese25},
		{"nothing to prove it", "de", japanese, []string{cont13}, nil, 13, 2, japanese},
	} {
		t.Run(tc.name, func(t *testing.T) {
			indexer := &splitIndexer{episode: []string{tc.canonical}, season: tc.season, rescued: tc.rescued}
			svc := New(indexer, fakeHealth{}, nil, testCfg(), Options{SeasonSplits: func(context.Context, int64) ([]core.SeasonSplit, error) {
				return []core.SeasonSplit{testSplit}, nil
			}})
			defer svc.Close()
			request := core.ResolveRequest{Title: title(tc.episode), Client: webCaps(), User: &core.User{ID: 1, AudioLanguages: []string{tc.audio, "en"}}}
			if tc.audio != "ja" {
				svc.cachedSplitMetadata(context.Background(), splitRequest(tc.episode))
				svc.bgWG.Wait()
			}
			for range 2 {
				res, err := svc.Resolve(context.Background(), request)
				if err != nil || res.Release.Name != tc.want {
					t.Fatalf("resolve: %+v %v, want %s", res, err, tc.want)
				}
				if indexer.searched() != tc.searches {
					t.Fatalf("searches %d, want %d", indexer.searched(), tc.searches)
				}
				cached, _ := svc.peekSearchCache(searchCacheKey(searchRequestFor(request.Title)))
				if slices.ContainsFunc(cached, func(r core.Release) bool { return r.Name == unproven }) {
					t.Fatal("unproven rescue result leaked into the episode search cache")
				}
				if tc.want != cont13 && tc.want != again1 {
					continue
				}
				target := res.Release.Target
				if target == nil || !target.SeasonSplit || target.Season != 2 || target.Episode != res.Release.Info.Episodes[0] || target.CanonicalSeason != 1 || target.CanonicalEpisode != 13 {
					t.Fatalf("target: %+v", target)
				}
				if !svc.RememberedReleaseAllowed(context.Background(), title(13), res.Release) {
					t.Fatal("resume rejects the proven release")
				}
				if svc.RememberedReleaseAllowed(context.Background(), title(25), res.Release) {
					t.Fatal("proof accepted for another episode")
				}
			}
		})
	}
}
