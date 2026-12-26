package stream

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/nzb"
)

func TestLooseAndArchiveFeatureWithSupplementWords(t *testing.T) {
	for _, name := range []string{
		"Death.Proof.2007.mkv",
		"Death.Proof.mkv",
		"Interview.with.the.Vampire.S01E01.mkv",
		"The.Interview.2014.mkv",
		"Proof.of.Life.2000.mkv",
		"Trailer.Park.Boys.S01E01.mkv",
		"Extras/Extras.S01E01.mkv",
	} {
		t.Run(name, func(t *testing.T) {
			fetch := newFakeFetcher()
			video := mkvBytes(1, 48_000)
			sample := mkvBytes(2, 64_000)
			engine := newTestEngine(t, fetch, nil, Options{})
			raw := post(t, fetch, 24_000, postFile{name: name, data: video}, postFile{name: "Movie.sample.mkv", data: sample})
			source := openSource(t, engine, "feature", raw)
			defer source.Close()
			if source.Size() != int64(len(video)) {
				t.Fatalf("selected %d bytes, want %d", source.Size(), len(video))
			}
			members := []archive.Member{{Name: "Sample/Movie.mkv", Size: 64_000}, {Name: name, Size: 48_000}}
			if got := chooseMember(members); got == nil || got.Name != name {
				t.Fatalf("selected archive member %+v, want %q", got, name)
			}
		})
	}
}

func TestNumberedEpisodeTitleInArchive(t *testing.T) {
	for _, tc := range []struct {
		name            string
		season, episode int
		want            bool
	}{
		{"House - S06E14 - 5 to 9.mkv", 6, 5, false},
		{"House - S06E14 - 5 to 9.mkv", 6, 14, true},
		{"Black Mirror - S01E02 - 15 Million Merits.mkv", 1, 2, true},
	} {
		hint := nzb.EpisodeHint{Season: tc.season, Episode: tc.episode}
		doc := &nzb.NZB{Meta: map[string][]string{nzb.MetaEpisode: {hint.String()}}}
		b := &builder{rel: &release{doc: doc}}
		got := b.chooseMember([]archive.Member{{Name: tc.name, Size: 1 << 30}})
		if (got != nil) != tc.want {
			t.Errorf("%q for S%02dE%02d: got %v, want match %t", tc.name, tc.season, tc.episode, got != nil, tc.want)
		}
	}
}
