package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepTitleIDConflictDoesNotSuppressPlay(t *testing.T) {
	for _, elapsed := range []time.Duration{0, time.Hour} {
		t.Run(elapsed.String(), func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
			checked := false
			verify := func(ctx context.Context, _ core.MediaType, _, _ core.IDs) (TitleIDVerdict, error) {
				if core.KeepWork(ctx) {
					checked = true
					return TitleIDConflict, nil
				}
				return TitleIDVerified, nil
			}
			svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{Now: clock.now, VerifyTitleIDs: verify})
			defer svc.Close()
			ep := iLiveAloneE674Title()
			req := searchRequestFor(ep)
			rel := parsedEpisodeRel("alt", "I.Live.Alone.E674.241115.1080p.WEB-DL-NEXT", 1800)
			rel.TitleIDs = core.IDs{TVDB: 998877}
			svc.prepareTitleIDVerifications(keep, ep, req, "", []core.Release{rel})
			if !checked {
				t.Fatal("missing Keep lookup")
			}
			// Play can verify immediately through a newly configured official
			// source, or after its own alias retry interval.
			clock.add(elapsed)
			svc.prepareTitleIDVerifications(play, ep, req, "", []core.Release{rel})
			if got := svc.applyVerifiedTitleIDs(rel, ep, req); got.TitleIDs != req.IDs {
				t.Fatal("Keep conflict suppressed Play verification", got.TitleIDs)
			}
		})
	}
}

func TestKeepRankingEntryPoints(t *testing.T) {
	for _, entry := range []string{"FeedCandidate", "FeedEvaluation", "SearchEvidenceCandidate", "VerifyFeedCandidate", "rankCandidates"} {
		t.Run(entry, func(t *testing.T) {
			s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{VerifyTitleIDs: func(ctx context.Context, _ core.MediaType, _, _ core.IDs) (TitleIDVerdict, error) {
				if !core.KeepWork(ctx) {
					t.Error("lost Keep purpose")
				}
				return TitleIDVerified, nil
			}})
			defer s.Close()
			ctx := core.WithKeptBackground(t.Context())
			ep := iLiveAloneE674Title()
			r := parsedEpisodeRel("alt", "I.Live.Alone.E674.241115.1080p.WEB-DL-NEXT", 1800)
			r.TitleIDs = core.IDs{TVDB: 998877}
			r.Protocol = core.ProtocolHTTP
			r.StreamURL = "https://fixture.invalid/movie"
			rows := []core.Release{r}
			switch entry {
			case "FeedCandidate":
				if _, reason, err := s.FeedCandidate(ctx, ep, r); err != nil || reason != "" {
					t.Fatal(reason, err)
				}
			case "FeedEvaluation":
				e, err := s.FeedEvaluation(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer e.Close()
				if v, err := e.Evaluate(ctx, ep, rows); err != nil || len(v) != 1 || v[0].Reason != "" {
					t.Fatal(v, err)
				}
			case "SearchEvidenceCandidate":
				if got := s.SearchEvidenceCandidate(ctx, ep, rows); got != 0 {
					t.Fatal("verified release rejected", got)
				}
			case "VerifyFeedCandidate":
				if err := s.VerifyFeedCandidate(ctx, ep, r); err != nil {
					t.Fatal(err)
				}
			case "rankCandidates":
				got, _, err := s.rankCandidates(ctx, core.ResolveRequest{Title: ep, Client: feedClient}, searchRequestFor(ep), s.ProfileForTitle(ctx, feedClient, nil, ep), rows, nil, "")
				if err != nil || len(got) != 1 {
					t.Fatal(len(got), err)
				}
			}
		})
	}
}

// Without a plugin host, a profile that ranks with plugins makes every Keep
// entry point, direct ranking and the feed paths, rank without them as Play
// does and record plugin-ranking-unavailable, so the title settles with the
// kind instead of waiting on a gap that never closes. This holds for a
// reusable evaluation prepared under another context too. A profile without
// plugin ranking records nothing, and Play records nothing.
func TestKeepPluginRankingGap(t *testing.T) {
	for _, plugin := range []bool{true, false} {
		for _, entry := range []string{"FeedCandidate", "FeedEvaluation", "SearchEvidenceCandidate", "VerifyFeedCandidate", "rankCandidates", "Play"} {
			t.Run(fmt.Sprintf("plugin=%v/%s", plugin, entry), func(t *testing.T) {
				cfg := testCfg()
				if plugin {
					for i := range cfg.Quality.Profiles {
						cfg.Quality.Profiles[i].PluginScores = map[string]json.RawMessage{"plugin:test.dub/dub": json.RawMessage(`{}`)}
					}
				}
				s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
				defer s.Close()
				ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
				title := matrixTitle()
				r := signalRelease("r", "GROUP", "english")
				r.Protocol = core.ProtocolHTTP
				r.StreamURL = "https://fixture.invalid/movie"
				switch entry {
				case "FeedCandidate":
					_, _, _ = s.FeedCandidate(ctx, title, r)
				case "FeedEvaluation":
					e, err := s.FeedEvaluation(core.WithKeptBackground(t.Context()))
					if err != nil {
						t.Fatal(err)
					}
					defer e.Close()
					_, _ = e.Evaluate(ctx, title, []core.Release{r})
				case "SearchEvidenceCandidate":
					_ = s.SearchEvidenceCandidate(ctx, title, []core.Release{r})
				case "VerifyFeedCandidate":
					_ = s.VerifyFeedCandidate(ctx, title, r)
				case "rankCandidates":
					_, _, _ = s.rankCandidates(ctx, core.ResolveRequest{Title: title, Client: feedClient}, searchRequestFor(title), s.ProfileForTitle(ctx, feedClient, nil, title), []core.Release{r}, nil, "")
				case "Play":
					ctx, cov = core.WithSearchCoverage(core.WithExplicitPlay(t.Context()))
					_, _, _ = s.FeedCandidate(ctx, title, r)
				}
				var want []string
				if plugin && entry != "Play" {
					want = []string{core.KeepCoveragePluginRankingUnavailable}
				}
				// A recorded kind leaves the pass complete for Keep (policy only);
				// without one nothing is missing at all.
				complete := cov.KeepPolicyOnly()
				if len(want) == 0 {
					complete = !cov.Incomplete()
				}
				if got := cov.KeepCoverage(); cov.MissingEvidence() || !complete || !slices.Equal(got, want) {
					t.Fatalf("gap %v incomplete %v kinds %v, want %v", cov.MissingEvidence(), cov.Incomplete(), got, want)
				}
			})
		}
	}
}
