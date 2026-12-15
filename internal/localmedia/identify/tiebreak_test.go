package identify

import (
	"context"
	"testing"
	"time"
)

// Two shows carry the same name and no folder year separates them, so
// title scoring ties. Episode existence must decide: the 1963 show has
// no season 5 episode 3 in this fake, the 2005 one does.
func TestTieBreakByEpisodeExistence(t *testing.T) {
	search := SearcherFunc(func(_ context.Context, _ string, _ int, _ string) ([]Candidate, error) {
		return []Candidate{
			{IDs: IDs{TMDB: 1}, Title: "Doctor Who", Year: 1963, Kind: "tv"},
			{IDs: IDs{TMDB: 2}, Title: "Doctor Who", Year: 2005, Kind: "tv"},
		}, nil
	})
	entries := []Entry{{RelPath: "Doctor Who/Season 05/Doctor Who - S05E03.mkv", Kind: KindVideo, Size: 100}}

	// Without evidence the tie goes to Needs a look.
	props, err := Identify(context.Background(), entries, Options{Searcher: search})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 || !props[0].NeedsLook {
		t.Fatalf("tie without checker: %+v", props)
	}

	checker := func(_ context.Context, ids IDs, season, episode int) (bool, bool) {
		return ids.TMDB == 2 && season == 5 && episode == 3, true
	}
	props, err = Identify(context.Background(), entries, Options{Searcher: search, EpisodeChecker: checker})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 || props[0].NeedsLook || props[0].Candidates[0].IDs.TMDB != 2 {
		t.Fatalf("tie with checker: %+v", props)
	}

	// Unknown evidence breaks nothing.
	unknown := func(context.Context, IDs, int, int) (bool, bool) { return false, false }
	props, err = Identify(context.Background(), entries, Options{Searcher: search, EpisodeChecker: unknown})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 || !props[0].NeedsLook {
		t.Fatalf("tie with unknown checker: %+v", props)
	}
}

// A file dated 1990 cannot be the 2005 show, whatever the titles say.
func TestTieBreakByFileDate(t *testing.T) {
	search := SearcherFunc(func(_ context.Context, _ string, _ int, _ string) ([]Candidate, error) {
		return []Candidate{
			{IDs: IDs{TMDB: 1}, Title: "Doctor Who", Year: 1963, Kind: "tv"},
			{IDs: IDs{TMDB: 2}, Title: "Doctor Who", Year: 2005, Kind: "tv"},
		}, nil
	})
	entries := []Entry{{
		RelPath: "Doctor Who/Season 05/Doctor Who - S05E03.mkv", Kind: KindVideo, Size: 100,
		ModTime: time.Date(1990, 6, 1, 0, 0, 0, 0, time.UTC),
	}}
	props, err := Identify(context.Background(), entries, Options{Searcher: search})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 || props[0].NeedsLook || props[0].Candidates[0].IDs.TMDB != 1 {
		t.Fatalf("file date tie: %+v", props)
	}
}
