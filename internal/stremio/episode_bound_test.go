package stremio

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// An add-on that answers an episode lookup with an HTTP link serves that
// episode, even when it names the file after the whole pack.
func episodeBoundRequest() core.SearchRequest {
	return core.SearchRequest{Type: core.TypeEpisode, Title: "Silver Spoon", OriginalTitle: "Мажор", Season: 1, Episode: 3}
}

func episodeBoundOpts() convertOptions {
	return convertOptions{instance: "ix1", lookupID: "tt4426042:1:3"}
}

func TestHTTPPackRowForEpisodeLookupIsThatEpisode(t *testing.T) {
	const folder = "Мажор [S01-05 + Фильм + Сочи + Дубай]"
	for _, tc := range []struct {
		name string
		s    stream
	}{
		{"folder name label", stream{Name: "Мажор [S01-05] WEB-DL 1080p", URL: "https://addon.example/play/x", BehaviorHints: behaviorHints{Filename: "Мажор [S01-05] WEB-DL 1080p", VideoSize: 735 << 20}}},
		{"filename is the folder", stream{Name: "AIOStreams", Description: folder, URL: "https://addon.example/play/x", BehaviorHints: behaviorHints{Filename: folder, VideoSize: 735 << 20}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rels, _, _ := convertWith([]stream{tc.s}, episodeBoundRequest(), false, episodeBoundOpts())
			if len(rels) != 1 {
				t.Fatalf("got %d releases, want 1", len(rels))
			}
			r := rels[0]
			if r.Protocol != core.ProtocolHTTP || r.Info.FullSeason || !slices.Equal(r.Info.Episodes, []int{3}) || !slices.Equal(r.Info.Seasons, []int{1}) {
				t.Fatalf("protocol %q, info %+v", r.Protocol, r.Info)
			}
			if r.AddonStream == nil {
				t.Fatal("no addon stream identity")
			}
		})
	}
}

func TestHTTPPackRowForAnotherSeasonStaysAPack(t *testing.T) {
	s := stream{Name: "Мажор S02 COMPLETE WEB-DL 1080p", URL: "https://addon.example/play/x", BehaviorHints: behaviorHints{VideoSize: 5 << 30}}
	rels, _, _ := convertWith([]stream{s}, episodeBoundRequest(), false, episodeBoundOpts())
	for _, r := range rels {
		if !r.Info.FullSeason || !slices.Equal(r.Info.Seasons, []int{2}) || len(r.Info.Episodes) != 0 {
			t.Fatalf("season 2 pack accepted as S01E03: %+v", r.Info)
		}
	}
}

func TestTorrentPackRowStaysAPack(t *testing.T) {
	const folder = "Мажор [S01-05 + Фильм + Сочи + Дубай]"
	idx := 2
	s := stream{Name: "Мажор [S01-05] WEB-DL 1080p", InfoHash: hashA, FileIdx: &idx, BehaviorHints: behaviorHints{Filename: folder}}
	rels, _, _ := convertWith([]stream{s}, episodeBoundRequest(), false, episodeBoundOpts())
	// Behaviour before the change: a pack-named file with a hash never passed
	// the non-anime file name check, so it was dropped. It must stay so.
	if len(rels) != 0 {
		t.Fatalf("torrent pack row kept: %+v", rels[0].Info)
	}
	// Without a pack-looking file name the torrent keeps its pack identity.
	s = stream{Name: "Мажор [S01-05] WEB-DL 1080p", InfoHash: hashA, FileIdx: &idx}
	rels, _, _ = convertWith([]stream{s}, episodeBoundRequest(), false, episodeBoundOpts())
	for _, r := range rels {
		if r.Protocol != core.ProtocolTorrent || !r.Info.FullSeason {
			t.Fatalf("torrent row changed: %q %+v", r.Protocol, r.Info)
		}
	}
}

func TestHTTPWrongShowRowStaysOut(t *testing.T) {
	s := stream{Name: "003_Ликвидация_x720.mkv", URL: "https://addon.example/play/x", BehaviorHints: behaviorHints{Filename: "003_Ликвидация_x720.mkv", VideoSize: 1 << 30}}
	rels, _, _ := convertWith([]stream{s}, episodeBoundRequest(), false, episodeBoundOpts())
	if len(rels) != 0 {
		t.Fatalf("wrong-show row kept: %+v", rels[0])
	}
}

func TestHTTPPackFileWithOtherEpisodeLabelStaysOut(t *testing.T) {
	const folder = "Мажор [S01-05 + Фильм + Сочи + Дубай]"
	for _, tc := range []struct {
		name  string
		label string
	}{
		{"another episode", "Мажор S01E07 WEB-DL"},
		{"another season pack", "Мажор S02 COMPLETE WEB-DL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := stream{Name: tc.label, URL: "https://addon.example/play/x", BehaviorHints: behaviorHints{Filename: folder, VideoSize: 1 << 30}}
			rels, _, _ := convertWith([]stream{s}, episodeBoundRequest(), false, episodeBoundOpts())
			if len(rels) != 0 {
				t.Fatalf("row labelled %q kept: %+v", tc.label, rels[0].Info)
			}
		})
	}
}

func TestHTTPPackRowWithoutEpisodeLookupStaysAPack(t *testing.T) {
	s := stream{Name: "Мажор [S01-05] WEB-DL 1080p", URL: "https://addon.example/play/x", BehaviorHints: behaviorHints{VideoSize: 5 << 30}}
	rels, _, _ := convertWith([]stream{s}, episodeBoundRequest(), false, convertOptions{instance: "ix1"})
	for _, r := range rels {
		if !r.Info.FullSeason {
			t.Fatalf("converted without an episode lookup: %+v", r.Info)
		}
	}
}
