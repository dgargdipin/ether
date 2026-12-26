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
			ShowTitle: "Evening Ledger", Genres: []string{"Talk"}, Title: "The Harbor", ShowYear: 2020,
			Season: 2026, Episode: 123, EpisodeOrder: core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired},
			EpisodeAirDate: airDate, Released: airDate.AddDate(0, 0, -1),
		}
		for _, item := range []struct {
			name string
			want bool
		}{
			{"Evening.Ledger.2026.03.09.1080p.WEB-DL", true},
			{"Evening.Ledger.S01E05.2026.03.09.1080p.WEB-DL", true},
			{"Evening.Ledger.S01E05.2026.03.08.1080p.WEB-DL", false},
			{"Evening.Ledger.S2026E123.2026.03.08.1080p.WEB-DL", true},
			{"Evening.Ledger.S2026E123.2026.03.07.1080p.WEB-DL", false},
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

func releaseMatchesTitle(rel core.Release, title *core.Title) bool {
	return (&Manager{}).releaseMatchesTitle(context.Background(), rel, title)
}

type episodeSubtitleCatalog struct {
	core.Catalog
	titles map[core.RatingKey][]string
}

func (c episodeSubtitleCatalog) StoredEpisodeTitles(context.Context, core.RatingKey) (map[core.RatingKey][]string, error) {
	return c.titles, nil
}

func TestExactEpisodeSubtitleIdentity(t *testing.T) {
	const source = ".2160p.DSNP.WEB-DL.DDP5.1.DV.HDR.H.265.DUAL-Full3R"
	for _, tc := range []struct {
		episode    int
		name, want string
		alias      []string
		reason     string
	}{
		{episode: 1, name: "Chad.Powers.S02E01.7deg.Quarto" + source, want: "Seventh Quarter"},
		{episode: 2, name: "Chad.Powers.S02E02.8deg.Quarto" + source, want: "Eighth Quarter"},
		{episode: 1, name: "Chad.Powers.S02E01.Time.Warp" + source, want: "Seventh Quarter", reason: "subtitle_names_another_episode"},
		{episode: 1, name: "Chad.Powers.S02E01.Dobra.No.Tempo" + source, want: "Seventh Quarter", reason: "subtitle_names_another_episode"},
		{episode: 1, name: "Chad.Powers.S02E01.Time.Warp" + source, want: "Seventh Quarter", alias: []string{"Time Warp"}},
		{episode: 1, name: "Chad.Powers.S02E01.ITVX.1080p.WEB", want: "Seventh Quarter"},
		{episode: 1, name: "Chad.Powers.S02E01.Chad.Powers.Seventh.Quarter.1080p.WEB-playWEB", want: "Seventh Quarter"},
		{episode: 3, name: "Chad.Powers.S02E03.0.21.1080p.WEB", want: "Ninth Quarter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := core.EpisodeKey(100, 2, tc.episode)
			m := Manager{deps: Deps{Catalog: episodeSubtitleCatalog{titles: map[core.RatingKey][]string{
				core.EpisodeKey(100, 1, 8): {"Time Warp", "Dobra no Tempo"},
				key:                        tc.alias,
			}}}}
			title := &core.Title{Key: key, Type: core.TypeEpisode, ShowTitle: "Chad Powers", Season: 2, Episode: tc.episode, Title: tc.want}
			if got := m.releaseIdentityRejection(context.Background(), core.Release{Name: tc.name}, title); got != tc.reason {
				t.Fatalf("rejection = %q, want %q", got, tc.reason)
			}
		})
	}
}

func TestReportedExactEpisodeSubtitleIdentity(t *testing.T) {
	// The reporter provided only the leading portion of names ending in "...".
	for _, tc := range []struct {
		show, name, want string
		season, episode  int
		siblingEpisode   int
		sibling          string
		reason           string
	}{
		{"Spider-Noir", "Spider-Noir.S01E01.BW.2160p.AMZN.WEB-DL.DUAL.DDP5.1.Atmos.DoVi.HDR.H.265-TURG", "Step into My Office", 1, 1, 0, "", ""},
		{"Star Wars Visions Presents The Ninth Jedi", "Star.Wars.Visions.Presents.The.Ninth.Jedi.S01E08.FiNAL.The.Ninth.Jedi.MULTi.AD.2160p.DSNP.WEB.DV.HDR.H265-BYOR", "The Ninth Jedi", 1, 8, 0, "", ""},
		{"The Ghost in the Shell", "The.Ghost.in.the.Shell.S01E10.FiNAL.MULTi.VFF.1080p.WEB.EAC3.2.0.x265-MTLQC", "EPISODE 10: BRAIN DRAIN iii + GHOST COAST + EPILOGUE", 1, 10, 0, "", ""},
		{"The Walking Dead", "The.Walking.Dead.S01E04.Vatos.2010.BluRay.1080p.AVC.TrueHD.5.1.REMUX-FraMeSToR", "Vatos", 1, 4, 0, "", ""},
		{"Silo", "Silo.S02E02.Order.REPACK2.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-Kitsune", "Order", 2, 2, 0, "", ""},
		{"Slow Horses", "Slow.Horses.S06E06.Judgment.Day...", "Judgement Day", 6, 6, 0, "", ""},
		{"Taskmaster Australia", "Taskmaster.Australia.S05E04.Jesus.would.have.nailed.this...", "Jesus Would've Nailed This", 5, 4, 0, "", ""},
		{"The Chelsea Detective", "The.Chelsea.Detective.S01E02.Mrs.and.Mrs.Romano...", "Mrs Romano", 1, 2, 0, "", ""},
		{"The Middle", "The.Middle.S09E13.Mamapalooza...", "Mommapalooza", 9, 13, 0, "", ""},
		{"The First 48", "The.First.48.S29E02.Betrayed...", "Betrayal", 29, 2, 0, "", ""},
		{"Avatar Seven Havens", "Avatar.Seven.Havens.S01E13.The.Root.of.Chakra...", "The Root Chakra", 1, 13, 0, "", ""},
		{"FBI", "FBI.S08E17.Shabadah...", "Shahadah", 8, 17, 0, "", ""},
		{"Boardwalk Empire", "Boardwalk.Empire.S02E05.Gimcrack.&.Bunkum...", "Gimcrack & Bunkum", 2, 5, 0, "", ""},
		{"FBI", "FBI.S08E01.Takedown...", "Takeover", 8, 1, 0, "", ""},
		{"The Chelsea Detective", "The.Chelsea.Detective.S04E02.The.13th.Earl.1080p.AMZN.WEB-DL.DDP5.1.H.264-playWEB", "Death on the Aether (2)", 4, 2, 3, "The 13th Earl (1)", "subtitle_names_another_episode"},
		{"The Chelsea Detective", "The.Chelsea.Detective.S04E03.Beauty.Costs...", "The 13th Earl (1)", 4, 3, 5, "Beauty Costs", "subtitle_names_another_episode"},
		{"Coven Academy", "Coven.Academy.S01E10.Time.Warp.MULTI.1080p.DSNP.US.WEB-DL.DDP5.1.x264-AndreMor", "Bloodlines / After the Ashes", 1, 10, 5, "Time Warp / The Night It Happened", "subtitle_names_another_episode"},
		{"The Office", "The.Office.Superfan.Episodes.S04E04.Dunder.Mifflin.Infinity.Part.2.Extended.Cut.1080p.PCOK.WEB-DL.DDP5.1.H.264-xblz", "Money", 4, 4, 2, "Dunder Mifflin Infinity", "subtitle_names_another_episode"},
		{"Coven Academy", "Coven.Academy.S01E10.Bloodlines.MULTI.1080p.DSNP.US.WEB-DL.DDP5.1.x264-AndreMor", "Bloodlines / After the Ashes", 1, 10, 5, "Bloodlines", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := core.EpisodeKey(100, tc.season, tc.episode)
			stored := map[core.RatingKey][]string{key: {tc.want}}
			if tc.sibling != "" {
				stored[core.EpisodeKey(100, tc.season, tc.siblingEpisode)] = []string{tc.sibling}
			}
			m := Manager{deps: Deps{Catalog: episodeSubtitleCatalog{titles: stored}}}
			title := &core.Title{Key: key, Type: core.TypeEpisode, ShowTitle: tc.show, Season: tc.season, Episode: tc.episode, Title: tc.want}
			if got := m.releaseIdentityRejection(context.Background(), core.Release{Name: tc.name}, title); got != tc.reason {
				t.Fatalf("rejection = %q, want %q", got, tc.reason)
			}
		})
	}
}

func TestSeasonTargetShowTitleAllowsOnDemandAndDebridPayload(t *testing.T) {
	title := &core.Title{
		Type:      core.TypeEpisode,
		ShowTitle: "James May: Our Man In...",
		ShowIDs:   core.IDs{IMDB: "tt10622058"},
		Season:    1,
		Episode:   1,
		Title:     "Go!",
	}
	const japan = "James.May.Our.Man.in.Japan.S01E01.Go.2160p.AMZN.WEB-DL.H.265-GRP"
	const italy = "James.May.Our.Man.In.Italy.S01E01.Go.2160p.AMZN.WEB-DL.H.265-GRP"
	admitted := core.Release{
		Name:               japan,
		Protocol:           core.ProtocolHTTP,
		StreamOnDemand:     true,
		StreamURL:          "https://example.invalid/japan.mkv",
		StremioEpisodeIMDb: "tt10622058",
		Target: &core.ReleaseTarget{
			Season:     1,
			Episode:    1,
			ShowTitles: []string{"James May Our Man in Japan"},
		},
	}
	m := &Manager{}
	if reason := m.releaseIdentityRejection(context.Background(), admitted, title); reason != "" {
		t.Fatalf("admitted standalone-season on-demand release rejected: %q", reason)
	}
	wrong := core.Release{
		Name:               italy,
		Protocol:           core.ProtocolHTTP,
		StreamOnDemand:     true,
		StreamURL:          "https://example.invalid/italy.mkv",
		StremioEpisodeIMDb: "tt10622058",
	}
	if reason := m.releaseIdentityRejection(context.Background(), wrong, title); reason != "addon_series_title" {
		t.Fatalf("unadmitted sibling-season release reason = %q, want addon_series_title", reason)
	}
	admittedPayload := []byte(`ETHER-DEBRID/1` + "\n" + `{"onDemand":true,"path":"` + japan + `.mkv","target":{"season":1,"episode":1,"showTitles":["James May Our Man in Japan"]}}`)
	if !payloadMatchesTitle(admittedPayload, title) {
		t.Fatal("admitted standalone-season debrid payload rejected")
	}
	wrongPayload := []byte(`ETHER-DEBRID/1` + "\n" + `{"onDemand":true,"path":"` + italy + `.mkv","target":{"season":1,"episode":1}}`)
	if payloadMatchesTitle(wrongPayload, title) {
		t.Fatal("unadmitted sibling-season debrid payload accepted")
	}
}
