package resolver

import (
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/store"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type unavailableCour struct{ called *bool }

func (c unavailableCour) LookupCour(context.Context, core.SearchRequest) (core.CourMapping, bool, error) {
	*c.called = true
	return core.CourMapping{}, false, core.ErrSourceUnavailable
}

func TestKeepRankingEvidence(t *testing.T) {
	for _, site := range []string{"year", "namesake", "missing namesake", "missing year", "missing ids", "ids", "cour", "numbering", "independent"} {
		t.Run(site, func(t *testing.T) {
			title := episodeTitle()
			title.ShowKey = core.ShowKey(1396)
			title.ShowYear = 2005
			title.ShowIDs.TMDB = 1396
			good := torrent(rel("first", "Boundary.Bay.S01E03.1080p.WEB.H264-GRP", 1500))
			other := torrent(rel("second", "Boundary.Bay.S01E03.720p.WEB.H264-GRP", 1200))
			opts := Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }}
			called := false
			switch site {
			case "year":
				good.Name = "Boundary.Bay.2023.S01E03.1080p.WEB.H264-GRP"
				opts.SeriesYearConflict = func(context.Context, core.RatingKey, string, int) (bool, error) {
					called = true
					return false, core.ErrSourceUnavailable
				}
			case "namesake":
				opts.SeriesNamesake = func(context.Context, core.RatingKey, string, int) (bool, error) {
					called = true
					return false, core.ErrSourceUnavailable
				}
			case "missing namesake":
				opts.SeriesNamesake = nil
				called = true
			case "missing year":
				good.Name = "Boundary.Bay.2023.S01E03.1080p.WEB.H264-GRP"
				opts.SeriesYearConflict = nil
			case "missing ids":
				good.TitleIDs = core.IDs{TVDB: 99999}
				opts.VerifyTitleIDs = nil
			case "ids":
				good.TitleIDs = core.IDs{TVDB: 99999}
				opts.VerifyTitleIDs = func(context.Context, core.MediaType, core.IDs, core.IDs) (TitleIDVerdict, error) {
					called = true
					return TitleIDConflict, core.ErrSourceUnavailable
				}
			case "cour":
				title.Language = "ja"
				title.Genres = []string{"Animation"}
				title.Keywords = []string{"anime"}
				opts.AnimeCour = unavailableCour{&called}
			case "numbering":
				opts.EpisodeNumbering = func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
					called = true
					return core.ReleaseNumbering{}, core.ErrSourceUnavailable
				}
			}
			idx := &keepIndex{t: t, fakeIndexer: &fakeIndexer{releases: []core.Release{good, other}}}
			s := New(idx, nil, nil, testCfg(), opts)
			defer s.Close()
			rows, err := s.SearchForKeep(t.Context(), title, "1080p")
			// Without a lookup there is nothing to ask: every resolve ranks
			// as it would without the answer, so the pass is complete.
			if site == "independent" || strings.HasPrefix(site, "missing ") {
				if err != nil || len(rows) == 0 {
					t.Fatal(err, idsForKeep(rows))
				}
				return
			}
			if !called || !errors.Is(err, core.ErrSourceUnavailable) || len(rows) != 0 {
				t.Fatalf("called=%v err=%v rows=%v", called, err, idsForKeep(rows))
			}
		})
	}
	if seaDexFetchAllowed(core.WithKeptBackground(t.Context()), core.ResolveRequest{}) {
		t.Error("Keep may enqueue SeaDex")
	}
}

func TestKeepMissingDatabaseFacts(t *testing.T) {
	db := store.OpenTest(t)
	s := &Service{db: db, now: time.Now, healthTTL: time.Hour}
	for _, kind := range []string{"verified", "subtitle"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			ids := []string{"item"}
			if kind == "verified" {
				s.verifiedAmongAt(ctx, ids, s.now(), time.Hour)
			} else {
				s.subtitleVerdicts(ctx, ids)
			}
			if !cov.MissingEvidence() {
				t.Error("DB failure treated as complete")
			}
		})
	}
}
