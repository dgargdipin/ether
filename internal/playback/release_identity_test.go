package playback

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

func TestMappedSourceOverrideChecksExactFileAndTitle(t *testing.T) {
	title := &core.Title{Key: core.EpisodeKey(123, 3, 5), Type: core.TypeEpisode, Season: 3, Episode: 5, ShowYear: 2008}
	target := &core.ReleaseTarget{ExactFile: "Boundary Bay (2010)/S03E05 Localized Title.mkv", OwnerOverride: true}
	const hash = "0123456789abcdef0123456789abcdef01234567"
	rel := core.Release{ID: core.SourceOverrideReleaseID(hash, title.Key, target.ExactFile), InfoHash: hash, Protocol: core.ProtocolTorrent, Target: target}
	payload := debrid.Payload{ReleaseID: rel.ID, InfoHash: hash, Path: "S03E05 Localized Title.mkv", Size: 1, Target: target}
	if !releaseMatchesTitle(rel, title) || !payloadMatchesTitle(payload.Encode(), title) {
		t.Fatal("the mapped file was rejected")
	}
	other := *title
	other.Key = core.EpisodeKey(123, 3, 6)
	if releaseMatchesTitle(rel, &other) || payloadMatchesTitle(payload.Encode(), &other) {
		t.Fatal("the override matched a different episode")
	}
	payload.Path = "S03E06 Another Title.mkv"
	if payloadMatchesTitle(payload.Encode(), title) {
		t.Fatal("the override accepted a different file")
	}
}

func TestFallbackCannotOpenConflictingEpisodeIdentity(t *testing.T) {
	h := newHarness(t, nil, nil)
	s := &session{title: &core.Title{Type: core.TypeEpisode, ShowYear: 2005, Title: "Stone and Sky"}}
	wrong := core.Release{ID: "wrong", Name: "Space.Pilot.2023.S02E02.1080p.WEB"}
	_, err := h.m.openGeneration(t.Context(), s, &core.Resolution{Release: wrong}, nil)
	if !errors.Is(err, core.ErrNotAvailable) || h.engine.openCount() != 0 {
		t.Fatalf("conflicting fallback reached engine: err=%v opens=%d", err, h.engine.openCount())
	}
	if errors.Is(err, core.ErrReleaseRejected) {
		t.Fatal("identity mismatch must not blacklist a release valid for another show")
	}
}

func TestAlternatesSkipConflictingEpisodeBeforeFetching(t *testing.T) {
	h := newHarness(t, nil, nil)
	s := &session{title: &core.Title{Type: core.TypeEpisode, ShowYear: 2005, Title: "Stone and Sky"}}
	var fetched []string
	h.m.deps.FetchNZB = func(_ context.Context, rel core.Release) ([]byte, error) {
		fetched = append(fetched, rel.ID)
		return []byte("nzb-" + rel.ID), nil
	}
	res, err := h.m.nextResolution(t.Context(), s, nil, []core.Release{
		{ID: "reboot", Name: "Space.Pilot.2023.S02E02.1080p.WEB"},
		{ID: "other-episode", Name: "Space.Pilot.S02E02.Other.Story.1080p.WEB"},
		{ID: "correct", Name: "Space.Pilot.2005.S02E02.1080p.WEB"},
	})
	if err != nil || res == nil || res.Release.ID != "correct" || len(fetched) != 1 || fetched[0] != "correct" {
		t.Fatalf("alternate identity: res=%+v err=%v fetched=%v", res, err, fetched)
	}
}

func TestCachedTorrentRequiresCurrentEpisodeTarget(t *testing.T) {
	title := &core.Title{Type: core.TypeEpisode, ShowYear: 2005, Title: "Stone and Sky"}
	rel := core.Release{Name: "Space.Pilot.2005.S02E02.1080p.WEB", Protocol: core.ProtocolTorrent}
	if releaseMatchesTitle(rel, title) {
		t.Fatal("old descriptor without an episode identity was reusable")
	}
	rel.Target = &core.ReleaseTarget{ShowYear: 2005, EpisodeTitle: "Stone and Sky"}
	if !releaseMatchesTitle(rel, title) {
		t.Fatal("current identity target was rejected")
	}
	rel.Target.EpisodeTitle = "Other Story"
	if releaseMatchesTitle(rel, title) {
		t.Fatal("descriptor for another episode was reusable")
	}
}

func TestCachedAndFallbackReleasesRecheckReportedIDs(t *testing.T) {
	title := &core.Title{Key: core.EpisodeKey(123, 2, 2), Type: core.TypeEpisode, ShowIDs: core.IDs{TMDB: 123},
		Season: 2, Episode: 2, ShowYear: 2005, Title: "Stone and Sky"}
	r := core.Release{Name: "Pilote.Spatial.S02E02.Pierre.et.Ciel.1080p.WEB", TitleIDs: core.IDs{TMDB: 123}}
	if !releaseMatchesTitle(r, title) {
		t.Fatal("canonical series ID did not support alternate episode name")
	}
	r.Name = "Space.Pilot.2005.S02E03.1080p.WEB"
	if releaseMatchesTitle(r, title) {
		t.Fatal("matching ID bypassed wrong cached episode")
	}
	title.ShowIDs.TVDB = 789
	r.Name = "Space.Pilot.2005.S02E02.1080p.WEB"
	r.TitleIDs.TMDB = 456
	if releaseMatchesTitle(r, title) {
		t.Fatal("conflicting series ID reached open")
	}
	title.Type, title.IDs = core.TypeMovie, core.IDs{TMDB: 123}
	if releaseMatchesTitle(r, title) {
		t.Fatal("conflicting movie ID reached open")
	}
}

func TestPayloadMatchesTitleAndZeroByteRangeFailureReturns503(t *testing.T) {
	title := &core.Title{Key: core.EpisodeKey(33238, 1, 1), Type: core.TypeEpisode, Season: 1, Episode: 1, ShowYear: 2010, Title: "Times Square"}
	wrongPayload := []byte("ETHER-DEBRID/1\n{\"path\":\"Running Man Episode 1-129 English Subbed 720P/[iSUBS]Running.Man.E43.720P.avi\",\"size\":2748515170}")
	rightPayload := []byte("ETHER-DEBRID/1\n{\"path\":\"Running Man Episode 1-129 English Subbed 720P/[iSUBS]Running.Man.E01.720P.avi\",\"size\":1491294208}")
	if payloadMatchesTitle(wrongPayload, title) {
		t.Fatal("wrong episode file in pack payload matched S01E01")
	}
	if !payloadMatchesTitle(rightPayload, title) {
		t.Fatal("matching episode file in pack payload was rejected")
	}

	// A direct-play range request that fails before writing its first byte must
	// answer 503 (never a 0-byte 206 Partial Content that players treat as EOF).
	a := mkv("A", 200000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{a}, []string{"A"})
	ps := h.prepare(owner, movieKey, "c1")
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady
	g.src = retryDirectSource{g.src}
	a.setFail(100000, 200000, core.ErrSourceUnavailable)
	srv := directPlayServer(t, h.m, ps.ID)
	resp, body, err := get(t, srv.URL, map[string]string{"Range": "bytes=120000-129999"})
	if err != nil {
		t.Fatalf("range request failed: %v", err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Content-Range") != "" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 503 without Content-Range on 0-byte failure, got status=%d headers=%v body=%q", resp.StatusCode, resp.Header, body)
	}
}

func TestStaleWrongEpisodeResumeAndPreferredFallThrough(t *testing.T) {
	epKey := core.EpisodeKey(33238, 1, 1)
	epTitle := &core.Title{Key: epKey, Type: core.TypeEpisode, Season: 1, Episode: 1, ShowYear: 2010, Title: "Times Square"}
	good := mkv("38feded1", 200000, 88*time.Minute)
	h := newHarness(t, []*fakeRelease{good}, []string{"38feded1"})
	h.catalog.titles[epKey] = epTitle
	h.resolver.candidates[0].Name = "Running.Man.2010.S01E01.Times.Square.720p"

	wrongPayload := []byte("ETHER-DEBRID/1\n{\"path\":\"Running Man/[iSUBS]Running.Man.E02.720P.avi\",\"size\":1491294208}")
	wrongRel := core.Release{ID: "stale-ep2", Name: "Running.Man.2010.S01E02.Suwon.World.Cup.Stadium.720p"}
	if err := h.m.Remember(t.Context(), owner, epKey, defaultCaps("c1"), &core.Resolution{
		Title:   epKey,
		Release: wrongRel,
		NZB:     wrongPayload,
	}); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	if rp, err := h.m.ResumePoint(t.Context(), owner.ID, epKey); err != nil || rp != nil {
		t.Fatalf("expected stale wrong-episode ResumePoint to be dropped, got rp=%+v err=%v", rp, err)
	}

	ps, err := h.m.PrepareSurface(t.Context(), owner, epKey, defaultCaps("c1"), "stale-ep2", true)
	if err != nil || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID != "38feded1" {
		t.Fatalf("expected stale preferred wrong-episode release to fall through to fresh candidate, got ps=%+v err=%v", ps, err)
	}
}

func TestOpenTimeIdentityAcceptsAliasNumberedFiles(t *testing.T) {
	title := &core.Title{
		Key:             core.EpisodeKey(37854, 1, 750),
		Type:            core.TypeEpisode,
		ShowKey:         core.ShowKey(37854),
		ShowTitle:       "One Piece",
		ShowYear:        1999,
		Title:           "A Desperate Situation!",
		Season:          1,
		Episode:         750,
		AbsoluteEpisode: 750,
	}
	canonicalTarget := &core.ReleaseTarget{
		Season:           1,
		Episode:          750,
		CanonicalSeason:  1,
		CanonicalEpisode: 750,
		AbsoluteEpisode:  750,
		Aliases:          []core.EpisodeNumber{{Season: 18, Episode: 4}},
		ShowYear:         1999,
		EpisodeTitle:     title.Title,
	}
	absRel := core.Release{
		ID:       "abs",
		Name:     "One.Piece.-.750.-.ENG.UNCUT.1080p.WEB.H.264.-NanDesuKa.(FUNi)",
		Protocol: core.ProtocolHTTP,
		Target:   canonicalTarget,
	}
	if !releaseMatchesTitle(absRel, title) {
		t.Fatal("canonical/absolute release with alias target was rejected")
	}
	aliasPayload := []byte(`ETHER-DEBRID/1` + "\n" + `{"path":"One.Piece.S18E04.1080p.WEB-DL.mkv","size":943718400,"target":{"season":1,"episode":750,"canonicalSeason":1,"canonicalEpisode":750,"absoluteEpisode":750,"aliases":[{"season":18,"episode":4}],"showYear":1999}}`)
	if !payloadMatchesTitle(aliasPayload, title) {
		t.Fatal("alias-numbered payload file S18E04 was rejected at open time")
	}

	tvdbRel := core.Release{
		ID:       "tvdb",
		Name:     "[Judas] One Piece - S18E04 [1080p]",
		Protocol: core.ProtocolTorrent,
		Target: &core.ReleaseTarget{
			Season:           18,
			Episode:          4,
			CanonicalSeason:  1,
			CanonicalEpisode: 750,
			AbsoluteEpisode:  750,
			Aliases:          []core.EpisodeNumber{{Season: 18, Episode: 4}},
			ShowYear:         1999,
			EpisodeTitle:     title.Title,
		},
	}
	if !releaseMatchesTitle(tvdbRel, title) {
		t.Fatal("TVDB alias release S18E04 was rejected")
	}
	absPayload := []byte(`ETHER-DEBRID/1` + "\n" + `{"path":"[SubsPlease] One Piece - 750 (1080p).mkv","size":1258291200,"target":{"season":18,"episode":4,"canonicalSeason":1,"canonicalEpisode":750,"absoluteEpisode":750,"aliases":[{"season":18,"episode":4}],"showYear":1999}}`)
	if !payloadMatchesTitle(absPayload, title) {
		t.Fatal("absolute-numbered payload file on TVDB alias release was rejected")
	}

	wrongAliasPayload := []byte(`ETHER-DEBRID/1` + "\n" + `{"path":"One.Piece.S18E05.1080p.WEB-DL.mkv","size":943718400,"target":{"season":1,"episode":750,"canonicalSeason":1,"canonicalEpisode":750,"absoluteEpisode":750,"aliases":[{"season":18,"episode":4}],"showYear":1999}}`)
	if payloadMatchesTitle(wrongAliasPayload, title) {
		t.Fatal("wrong alias episode S18E05 matched S01E750")
	}

	t.Run("effective broadcast date", func(t *testing.T) {
		airDate := time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)
		daily := &core.Title{
			Key: core.EpisodeKey(5, 1, 7), Type: core.TypeEpisode, ShowKey: core.ShowKey(5),
			ShowTitle: "Evening Ledger", Title: "The Harbor", ShowYear: 2020,
			Season: 2026, Episode: 123, EpisodeOrder: core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired},
			EpisodeAirDate: airDate, Released: airDate.AddDate(0, 0, -1),
		}
		for _, item := range []struct {
			name string
			want bool
		}{
			{"Evening.Ledger.2026.03.09.1080p.WEB-DL", true},
			{"Evening.Ledger.2026.03.08.1080p.WEB-DL", false},
			{"Unrelated.Show.2026.03.09.1080p.WEB-DL", false},
		} {
			rel := core.Release{Name: item.name, Protocol: core.ProtocolHTTP}
			if got := releaseMatchesTitle(rel, daily); got != item.want {
				t.Fatalf("open-time match for %s = %v, want %v", item.name, got, item.want)
			}
		}
	})
}

func TestOpenTimeAnimeBareEpisodeUsesAbsoluteNumber(t *testing.T) {
	title := &core.Title{Type: core.TypeEpisode, ShowTitle: "Naruto Shippuden", Title: "Compensation for Power", Season: 5, Episode: 1, AbsoluteEpisode: 89}
	target := &core.ReleaseTarget{Season: 5, Episode: 1, AbsoluteEpisode: 89, Anime: true, EpisodeTitle: title.Title}
	wrong := core.Release{Name: "Naruto.Shippuden.E001.1080p", Target: target}
	if releaseMatchesTitle(wrong, title) {
		t.Fatal("anime S05E01 absolute 89 accepted season-less E001 at open time")
	}
	right := core.Release{Name: "Naruto.Shippuden.E089.1080p", Target: target}
	if !releaseMatchesTitle(right, title) {
		t.Fatal("anime S05E01 absolute 89 rejected season-less E089 at open time")
	}
}
