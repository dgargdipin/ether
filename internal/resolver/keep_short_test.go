package resolver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type countingKeepIndex struct {
	*keepIndex
	searches int
}

func (i *countingKeepIndex) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	i.searches++
	return i.keepIndex.Search(ctx, q)
}

// Keep asks the sources only when their answer can change the result: a
// strict pin is the only candidate, and numbering it cannot confirm
// withholds the ranking whatever the sources say. A preference pin and an
// ordinary title still search.
func TestKeepSearchAsksOnlyWhenUseful(t *testing.T) {
	for _, tc := range []struct {
		name     string
		episode  bool
		pin      string // "", "strict" or "fallback"
		numbers  bool   // numbering lookup fails
		searches int
		err      error
	}{
		{name: "movie", searches: 1},
		{name: "strict pin", pin: "strict"},
		{name: "fallback pin", pin: "fallback", searches: 1},
		{name: "episode", episode: true, searches: 1},
		{name: "numbering unknown", episode: true, numbers: true, err: core.ErrSourceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := matrixTitle()
			good := torrent(rel("hd", "The.Signal.1999.1080p.WEB-DL.H264-GRP", 1500))
			opts := Options{}
			if tc.episode {
				title = episodeTitle()
				title.ShowKey = core.ShowKey(1396)
				title.ShowYear = 2005
				title.ShowIDs.TMDB = 1396
				good = torrent(rel("hd", "Boundary.Bay.S01E03.1080p.WEB.H264-GRP", 1500))
				opts.SeriesNamesake = func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }
			}
			if tc.numbers {
				opts.EpisodeNumbering = func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
					return core.ReleaseNumbering{}, core.ErrSourceUnavailable
				}
			}
			good.InfoHash = fmt.Sprintf("%040x", 1)
			pinned := torrent(rel("pinned", good.Name, 1400))
			pinned.InfoHash = fmt.Sprintf("%040x", 2)
			idx := &countingKeepIndex{keepIndex: &keepIndex{t: t, fakeIndexer: &fakeIndexer{releases: []core.Release{good}}}}
			s := New(idx, nil, store.OpenTest(t), testCfg(), opts)
			defer s.Close()
			if tc.pin != "" {
				// A pin holds a release as search normalised it.
				pinned = s.normalizeSearchResults(s.searchRequest(t.Context(), title), []core.Release{pinned})[0]
				if _, err := s.PinWithFallback(t.Context(), title.Key, title.Title, pinned, "", tc.pin == "fallback"); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := s.SearchForKeep(t.Context(), title, "1080p")
			if idx.searches != tc.searches || !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
				t.Fatalf("searches %d err %v rows %v", idx.searches, err, idsForKeep(rows))
			}
			if tc.pin == "strict" && (len(rows) != 1 || rows[0].ID != "pinned") {
				t.Fatalf("strict pin rows %v", idsForKeep(rows))
			}
		})
	}
}

// Play gives the local movie-name check a latency budget and ranks without
// an answer it could not get in time. Keep waits for the answer, and an
// answer it cannot get is a gap that a later pass closes. With no catalogue
// there is nothing to ask, for Keep as for Play.
func TestKeepMovieTitleCheck(t *testing.T) {
	slow := func(ctx context.Context, _ core.RatingKey, _ string, _ int) (bool, error) {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(2 * movieTitleLookupBudget):
			return true, nil
		}
	}
	failing := func(context.Context, core.RatingKey, string, int) (bool, error) {
		return false, core.ErrSourceUnavailable
	}
	other := torrent(rel("other", "Another.Film.1999.1080p.WEB-DL.H264-GRP", 1500))
	for _, tc := range []struct {
		name     string
		keep     bool
		lookup   func(context.Context, core.RatingKey, string, int) (bool, error)
		conflict bool
		gap      bool
	}{
		{name: "play slow", lookup: slow},
		{name: "keep slow", keep: true, lookup: slow, conflict: true},
		{name: "play error", lookup: failing},
		{name: "keep error", keep: true, lookup: failing, gap: true},
		{name: "play none"},
		{name: "keep none", keep: true},
	} {
		// The bubble's clock moves only when every goroutine waits, so the
		// budget runs out before the slow answer however loaded the machine.
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New(&fakeIndexer{}, nil, nil, testCfg(), Options{MovieTitleConflict: tc.lookup})
				defer s.Close()
				ctx := core.WithExplicitPlay(t.Context())
				if tc.keep {
					ctx = core.WithKeptBackground(t.Context())
				}
				ctx, cov := core.WithSearchCoverage(ctx)
				title := matrixTitle()
				check := s.movieTitleCheck(ctx, title, searchRequestFor(title))
				conflict := check != nil && check(other)
				if conflict != tc.conflict || cov.MissingEvidence() != tc.gap {
					t.Fatalf("conflict %t gap %t", conflict, cov.MissingEvidence())
				}
			})
		})
	}
}
