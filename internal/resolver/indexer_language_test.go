package resolver

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// withIndexerAudio is what the Newznab parser does with repeated language
// attributes (#1709): it keeps them and merges them into the parsed audio.
func withIndexerAudio(r core.Release, langs ...string) core.Release {
	r.IndexerAudioLanguages = langs
	r.Info.Languages = releaseparse.MergeStatedAudio(r.Info, langs)
	return r
}

// #1709: a release whose title names no language but whose indexer states
// English and German audio ranks for a German-first viewer like a release
// whose title says GERMAN, ahead of an untagged copy. Verified tracks from
// the file itself replace the indexer's statement.
func TestIndexerStatedAudioRanksLikeTitleLanguage(t *testing.T) {
	title := &core.Title{
		Key:       core.EpisodeKey(247718, 1, 1),
		Type:      core.TypeEpisode,
		ShowKey:   core.ShowKey(247718),
		ShowTitle: "MobLand",
		ShowYear:  2025,
		ShowIDs:   core.IDs{TMDB: 247718},
		Title:     "Stick or Twist",
		Season:    1,
		Episode:   1,
		Language:  "en",
		Runtime:   50 * time.Minute,
	}
	user := &core.User{ID: 2, AudioLanguages: []string{"de", "en"}}
	pool := []core.Release{
		withIndexerAudio(withParsed(rel("stated", "MobLand.S01E01.1080p.AMZN.WEB-DL.DDP5.1.H.264-ATTR", 4000)), "english", "german"),
		withParsed(rel("untagged", "MobLand.S01E01.1080p.AMZN.WEB-DL.DDP5.1.H.264-SPWEB", 4000)),
		withParsed(rel("titled", "MobLand.S01E01.GERMAN.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", 4000)),
	}
	if len(pool[0].Info.SubtitleLanguages) != 0 || len(pool[0].IndexerSubtitles) != 0 {
		t.Fatalf("stated audio leaked into subtitles: %+v", pool[0])
	}

	rank := func(probe func(core.Release) (core.MediaInfo, bool)) ([]string, Trace) {
		t.Helper()
		cfg := testCfg()
		cfg.Catalog.Language = "de-DE"
		svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{Now: func() time.Time { return corpusNow }})
		t.Cleanup(func() { svc.Close() })
		if probe != nil {
			svc.SetProbedMedia(probe)
		}
		caps := appleTV4K()
		profile := SelectProfileForMedia(cfg.Quality, caps, user, titleMedia(title))
		var tr Trace
		req := core.ResolveRequest{Title: title, Client: caps, User: user}
		cands, _, err := svc.rankCandidates(context.Background(), req, searchRequestFor(title), profile, slices.Clone(pool), &tr, "")
		if err != nil {
			t.Fatalf("rankCandidates: %v", err)
		}
		order := make([]string, len(cands))
		for i, c := range cands {
			order[i] = c.rel.ID
		}
		return order, tr
	}
	viewerScore := func(tr Trace, id string) (int, string) {
		t.Helper()
		ct := findTraceCandidate(t, tr, id)
		for _, f := range ct.CustomFormats {
			if f.ID == core.FormatViewerLanguage {
				return f.Score, f.Name
			}
		}
		return 0, ""
	}

	order, tr := rank(nil)
	stated, statedName := viewerScore(tr, "stated")
	titled, _ := viewerScore(tr, "titled")
	untagged, _ := viewerScore(tr, "untagged")
	if stated != titled || stated <= untagged {
		t.Fatalf("viewer-language scores stated=%d (%s) titled=%d untagged=%d; want stated == titled > untagged",
			stated, statedName, titled, untagged)
	}
	if slices.Index(order, "stated") > slices.Index(order, "untagged") {
		t.Fatalf("order = %v, want the indexer-stated German copy ahead of the untagged one", order)
	}

	// The file's own tracks are English only: they win over the indexer.
	_, tr = rank(func(r core.Release) (core.MediaInfo, bool) {
		return core.MediaInfo{Streams: []core.StreamInfo{
			{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Type: "audio", Codec: "eac3", Language: "eng", Channels: 6},
		}}, r.ID == "stated"
	})
	verified, verifiedName := viewerScore(tr, "stated")
	titled, _ = viewerScore(tr, "titled")
	if verified >= titled || !strings.Contains(verifiedName, "english") {
		t.Fatalf("verified English-only tracks scored %d (%s), want an English match below the German title's %d",
			verified, verifiedName, titled)
	}
}
