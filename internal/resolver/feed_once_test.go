package resolver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title's known releases are judged each on its own, but what those
// judgements look up is read once for all of them. The verdicts are those of
// releases judged alone.
func TestFeedEvaluationReadsOncePerTitle(t *testing.T) {
	names := []string{
		"The.Signal.Room.S01E03.1080p.WEB-DL.x264-GRP%d",
		"The.Signal.Room.S01E03.2160p.WEB-DL.DV.HDR.H265-GRP%d",
		"The.Signal.Room.S01.1080p.BluRay.x264-GRP%d",        // a pack without an episode list
		"The.Signal.Room.S01E01-E06.1080p.WEB-DL.x264-GRP%d", // a pack that lists it
		"The.Signal.Room.S01E04.1080p.WEB-DL.x264-GRP%d",     // another episode
		"Another.Show.S01E03.1080p.WEB-DL.x264-GRP%d",
		"The.Signal.Room.S01E03.1080p.HDCAM.x264-GRP%d",
	}
	title := &core.Title{Key: core.EpisodeKey(77, 1, 3), ShowKey: core.ShowKey(77), Type: core.TypeEpisode, ShowTitle: "The Signal Room", Title: "Static",
		Season: 1, Episode: 3, Released: time.Now().Add(-48 * time.Hour), Runtime: 45 * time.Minute}
	for _, count := range []int{1, 188, 1000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			cfg := testCfg()
			cfg.Resolver.HardSubtitles = "exclude"
			var releases []core.Release
			for i := range count {
				name := fmt.Sprintf(names[i%len(names)], i)
				r := core.Release{ID: fmt.Sprint("r", i), GUID: fmt.Sprint("g", i), Name: name, Protocol: core.ProtocolUsenet, Size: 3 << 30, Info: releaseparse.Parse(name)}
				if i%2 == 1 {
					r.Protocol = core.ProtocolTorrent
				}
				releases = append(releases, r)
			}
			judge := func(ctx context.Context, all bool) (out []core.FeedVerdict) {
				s := New(&fakeIndexer{}, fakeHealth{}, db, cfg, Options{})
				defer s.Close()
				ev, err := s.FeedEvaluation(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer ev.Close()
				if all {
					out, err = ev.Evaluate(ctx, title, releases)
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				for _, r := range releases {
					one, err := ev.Evaluate(ctx, title, []core.Release{r})
					if err != nil {
						t.Fatal(err)
					}
					out = append(out, one...)
				}
				return out
			}
			// Every third release has burned-in subtitles, every fifth played
			// slowly, under the plain ID and under that of its episode.
			search := searchRequestFor(title)
			for i, r := range releases {
				for _, id := range []string{r.ID, withTarget(r, search).ID} {
					if i%3 == 0 {
						if _, err := db.ExecContext(ctx, `INSERT INTO resolver_hardsub(release_id,burned) VALUES(?,1) ON CONFLICT DO NOTHING`, id); err != nil {
							t.Fatal(err)
						}
					}
					if i%5 == 0 {
						if _, err := db.ExecContext(ctx, `INSERT INTO resolver_slow_playback(rating_key,release_id,source_path,expires_at) VALUES(?,?,'debrid-unknown',?) ON CONFLICT DO NOTHING`,
							int64(title.Key), id, time.Now().Add(time.Hour).Unix()); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			alone := judge(ctx, false)
			for _, memo := range []bool{false, true} {
				read := ctx
				if memo {
					read = reqmemo.With(ctx)
				}
				read, stats := store.WithQueryStats(read)
				got := judge(read, true)
				reasons := map[string]int{}
				for i := range releases {
					reasons[got[i].Reason]++
					if got[i] != alone[i] {
						t.Errorf("%s: %+v, judged alone %+v", releases[i].Name, got[i], alone[i])
					}
				}
				if count > len(names) && (len(reasons) < 4 || reasons[""] == 0) {
					t.Errorf("the releases do not cover the rules: %v", reasons)
				}
				if n := stats.Queries(); n > 20 {
					t.Errorf("%d queries for %d releases", n, count)
				}
				t.Log(count, "releases", stats.Queries(), "queries", reasons)
			}
		})
	}
}
