package plex

// Beta 8 lab report: The Martian on Plex for Android (Mobile) on a Tab A11+
// listed Auto plus a "Version -" / "0 Kps" Media. That Media was a
// same-quality slot no release filled under the tablet's 1080p device
// ceiling, because both saved copies were 4K. The app sent a decision for it
// right after Auto's decision. That decision searched, failed, and its failure
// ended the Auto session that had just been admitted. Release names, sizes
// and media facts below are offline stand-ins.

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type mobileSlotMedia struct {
	Container  string `xml:"container,attr"`
	VideoCodec string `xml:"videoCodec,attr"`
	Width      int    `xml:"width,attr"`
	Height     int    `xml:"height,attr"`
	ID         int64  `xml:"id,attr"`
	Title      string `xml:"title,attr"`
	Resolution string `xml:"videoResolution,attr"`
	Bitrate    string `xml:"bitrate,attr"`
	Selected   int    `xml:"selected,attr"`
	Part       []struct {
		Container string `xml:"container,attr"`
		Key       string `xml:"key,attr"`
		Bitrate   string `xml:"bitrate,attr"`
	} `xml:"Part"`
}

func mobileSlotRelease(id, name string, gib int64) core.Release {
	return core.Release{
		ID: id, GUID: id, Indexer: "offline-usenet", IndexerID: "offline-usenet",
		Name: name, Size: gib << 30, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolUsenet, NZBURL: "offline", Info: releaseparse.Parse(name),
	}
}

func mobileSlotProbe(id string) *core.MediaInfo {
	width, height, kbps := 1920, 1080, 9000
	if strings.HasPrefix(id, "uhd-") {
		width, height, kbps = 3840, 2160, 43000
	}
	return &core.MediaInfo{Container: "mkv", Duration: fightClub.Runtime, BitrateKbps: kbps, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Profile: "main 10", BitDepth: 10, Width: width, Height: height},
		{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng"},
	}}
}

// issuedVersions returns the version list Play resolves a mediaIndex
// against for ik, and checks that it matches the rendered menu. A
// single-Media menu is issued as a resolved singleton: the identity keeps no
// rows for it (cloneVariants stores lists of two or more), and releases maps
// its only position to Auto, so a later nonzero mediaIndex cannot pick up a
// version discovered after the menu was read. That one Media is Auto, whose
// Media id is the rating key, which is how Play maps it back.
func issuedVersions(t *testing.T, srv *Server, ik playIdentityKey, media []mobileSlotMedia) []frontend.ReleaseVariant {
	t.Helper()
	now := srv.now()
	pin := srv.playIDs.pinned(ik, false, now)
	positions, issued := srv.playIDs.releases(ik, now)
	if !issued || !pin.configured || len(positions) != len(media) {
		t.Fatalf("issued %d versions for %d Media (issued=%v configured=%v)", len(positions), len(media), issued, pin.configured)
	}
	if len(media) == 1 {
		if positions[0] != "" || len(pin.variants) != 0 || media[0].ID != int64(ik.key) {
			t.Fatalf("single Media is not Auto: position %q, rows %+v, Media id %d, want rating key %d",
				positions[0], pin.variants, media[0].ID, int64(ik.key))
		}
		return []frontend.ReleaseVariant{{Auto: true}}
	}
	if len(pin.variants) != len(media) {
		t.Fatalf("issued %d version rows for %d Media", len(pin.variants), len(media))
	}
	return pin.variants
}

// A title with two 4K versions on a Mobile profile (1080p device ceiling):
// every client lists only versions it can play, each fully described, and a
// pick of every listed version plays the version it listed.
func TestPlexMobileListsOnlyPlayableVersionsOfTwo4KCopies(t *testing.T) {
	uhdA := mobileSlotRelease("uhd-a", "Fjord.Harbor.1999.2160p.UHD.BluRay.REMUX.HEVC.DTS-HD.MA.5.1-AAA", 44)
	uhdB := mobileSlotRelease("uhd-b", "Fjord.Harbor.1999.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1-BBB", 41)
	hd := mobileSlotRelease("hd", "Fjord.Harbor.1999.1080p.BluRay.x265.DDP5.1-CCC", 9)

	cfg := config.Defaults(t.TempDir())
	cfg.Quality.DefaultAway, cfg.Quality.Rules = "", nil
	cfg.Resolver.SameQualityAlternatives = 1
	cfg.Resolver.OfferHigherVersions = false
	cfg.Cache.DisableSpeculation = true
	cfg.Cache.DetailWarmup = "off"

	// The lab state: the search cache is cold after a restart, and the two
	// verified 4K copies are the saved evidence for this title.
	rs := resolver.New(&issue94Indexer{[]core.Release{uhdA, uhdB, hd}}, nil, nil, cfg, resolver.Options{
		SavedVersionCandidates: func(_ context.Context, title *core.Title) []core.Release {
			if title == nil || title.Key != fightClub.Key {
				return nil
			}
			return []core.Release{uhdA, uhdB}
		},
	})
	defer rs.Close()
	f := newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return cfg })
		d.DisableEnrichment = true
	})
	defer f.srv.Close()
	tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
	mgr, err := playback.New(playback.Deps{Catalog: f.catalog, Resolver: rs, Engine: issue94Engine{}, Transcoder: tr,
		SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
		NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
			return mobileSlotProbe(source.ReleaseID()), nil
		},
	}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	rs.SetProbedMedia(mgr.CachedReleaseProbe)
	f.srv.setPlayback(mgr)
	f.srv.setTranscoder(tr)
	f.srv.setVariants(plezySlotVariants{rs, mgr})

	key := fightClub.Key
	detailPath := "/library/metadata/" + key.String()
	readMenu := func(t *testing.T, headers []string) []mobileSlotMedia {
		t.Helper()
		rec := f.get(t, detailPath+"?checkFiles=1&includeStreams=1", headers...)
		var body struct {
			Media []mobileSlotMedia `xml:"Video>Media"`
		}
		if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || len(body.Media) == 0 {
			t.Fatalf("detail HTTP %d: %v\n%s", rec.Code, err, rec.Body.String())
		}
		return body.Media
	}
	decide := func(t *testing.T, headers []string, media []mobileSlotMedia, index int, session string) {
		t.Helper()
		q := url.Values{"path": {detailPath}, "mediaIndex": {strconv.Itoa(index)}, "partIndex": {"0"},
			"mediaID": {fmt.Sprint(media[index].ID)}, "session": {session},
			"protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}}
		if index > 0 && len(media[index].Part) == 1 {
			q.Set("key", media[index].Part[0].Key)
		}
		rec := f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), headers...)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `generalDecisionCode="`+strconv.Itoa(codeGeneralError)+`"`) {
			t.Fatalf("pick of Media[%d] did not play: HTTP %d\n%s", index, rec.Code, rec.Body.String())
		}
	}

	t.Run("Plex for Android (Mobile)", func(t *testing.T) {
		const clientID = "tab-a11-plus"
		headers := []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android",
			"X-Plex-Platform-Version", "16", "X-Plex-Device", "SM-X230", "X-Plex-Model", "gta11pwifi",
			"X-Plex-Client-Identifier", clientID, "X-Plex-Session-Identifier", "tab-playback"}
		media := readMenu(t, headers)
		ik := playIdentityKey{userID: ownerUser.ID, clientID: clientID, key: key}
		issued := issuedVersions(t, f.srv, ik, media)
		// Neither 4K copy fits this device's 1080p ceiling, so no release can
		// fill the same-quality slot here. Only Auto is listed.
		if len(media) != 1 || !issued[0].Auto {
			t.Fatalf("Mobile listed %d Media, want Auto only: %+v", len(media), media)
		}
		for i, v := range issued {
			if !v.Auto && placeholderSlot(v) {
				t.Fatalf("Media[%d] is a version no release fills: %+v", i, v)
			}
		}
		for i, m := range media {
			if i == 0 {
				continue
			}
			if kbps, err := strconv.Atoi(m.Bitrate); m.Resolution == "" || err != nil || kbps <= 0 {
				t.Fatalf("Media[%d] is not fully described: %+v", i, m)
			}
		}
		for i := range media {
			decide(t, headers, media, i, fmt.Sprintf("tab-pick-%d", i))
		}
		ps, ok := mgr.SessionFor(ownerUser.ID, clientID, key)
		if !ok || ps.Resolution == nil || ps.Resolution.Release.ID != hd.ID {
			t.Fatalf("Auto admitted %+v, want the 1080p copy within the device ceiling", ps)
		}

		// A failed decision for another version of this title is that
		// request's answer only. Plex apps can send one for a listed Media
		// while starting another; it must not fail, terminate or thaw the
		// admitted Auto session, even when it reuses its transcode session.
		_, admitted := f.srv.playIDs.admitted(ik)
		if admitted != ps.ID {
			t.Fatalf("admitted play %q, want %q", admitted, ps.ID)
		}
		pr := &Request{User: &ownerUser, ClientID: clientID, SessionID: "tab-playback",
			Product: "Plex for Android (Mobile)", Platform: "Android"}
		probe := playRequest{key: key, mediaIndex: 1, mediaID: int64(key) + 1, sessionID: "tab-pick-0", protocol: "hls"}
		req := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/decision", nil)
		rec := httptest.NewRecorder()
		f.srv.writeDecisionFailure(rec, req, req.Context(), pr, nil, core.ErrNotAvailable, probe)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), strconv.Itoa(codeGeneralError)) {
			t.Fatalf("failed version decision answered HTTP %d\n%s", rec.Code, rec.Body.String())
		}
		f.srv.termMu.Lock()
		_, terminated := f.srv.terms[trackID(ownerUser.ID, clientID, "tab-playback")]
		f.srv.termMu.Unlock()
		if terminated {
			t.Fatal("a failed decision for another version terminated the admitted session")
		}
		if _, failed := f.srv.transcodes.takeFailure("tab-pick-0", ownerUser.ID, key, f.srv.now()); failed {
			t.Fatal("a failed decision for another version failed the admitted transcode session")
		}
		if _, still := f.srv.playIDs.admitted(ik); still != ps.ID {
			t.Fatalf("a failed decision for another version thawed the admitted session: %q", still)
		}
		// The admitted version's own failure still ends its session.
		own := probe
		own.mediaIndex, own.mediaID = 0, int64(key)
		f.srv.writeDecisionFailure(httptest.NewRecorder(), req, req.Context(), pr, nil, core.ErrNotAvailable, own)
		f.srv.termMu.Lock()
		_, terminated = f.srv.terms[trackID(ownerUser.ID, clientID, "tab-playback")]
		f.srv.termMu.Unlock()
		if !terminated {
			t.Fatal("the admitted version's own failure did not reach the player")
		}
	})

	t.Run("Plex Web", func(t *testing.T) {
		const clientID = "web-two-4k"
		headers := []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome", "X-Plex-Client-Identifier", clientID}
		media := readMenu(t, headers)
		ik := playIdentityKey{userID: ownerUser.ID, clientID: clientID, key: key}
		pin := f.srv.playIDs.pinned(ik, false, f.srv.now())
		if len(pin.variants) != len(media) || len(media) < 2 || !pin.variants[0].Auto {
			t.Fatalf("Web should list Auto and the other 4K copy: issued %+v, Media %+v", pin.variants, media)
		}
		for i, v := range pin.variants {
			if !v.Auto && placeholderSlot(v) {
				t.Fatalf("Media[%d] is a version no release fills: %+v", i, v)
			}
		}
		if alt := pin.variants[1].Release.ID; alt != uhdA.ID && alt != uhdB.ID {
			t.Fatalf("Web alternative = %q, want the other 4K copy", alt)
		}
		for i := 1; i < len(media); i++ {
			decide(t, headers, media, i, fmt.Sprintf("web-pick-%d", i))
			ps, ok := mgr.SessionFor(ownerUser.ID, clientID, key)
			if !ok || ps.Resolution == nil || ps.Resolution.Release.ID != pin.variants[i].Release.ID {
				t.Fatalf("pick of Media[%d] admitted %+v, want listed release %q", i, ps, pin.variants[i].Release.ID)
			}
		}
	})
}

// GitHub #1706: Plex for Android (Mobile) on a title with a local Arr file
// and remote releases. After a restart the search cache was cold, so the
// menu listed the on-demand "More versions" entry after Auto, with no
// resolution, rate or file. The app chose it for Watch, its resolve leaves
// local files out, and playback failed with "not available yet".
type localArrIndexer struct {
	issue94Indexer
	local core.Release
}

func (i *localArrIndexer) NativeLocalFileReleases(context.Context, core.SearchRequest) []core.Release {
	return []core.Release{i.local}
}

// Mobile lists only fully described versions, Auto plays the local file,
// and a pick of each listed version plays the version it listed, before and
// after discovery has found streaming copies.
func TestPlexMobilePlaysLocalArrFileAndEachListedPick(t *testing.T) {
	local := core.Release{
		ID: "local:fjord-harbor", GUID: "local-file:1706", Indexer: "Local files", Protocol: "direct",
		Name: "Fjord.Harbor.1999.1080p.WEB-DL.EAC3.2.0.H.264-ARR.mkv", Size: 3 << 30,
		TitleIDs: fightClub.IDs, TitleIDsEchoed: true,
	}
	local.Info = releaseparse.Parse(local.Name)
	remoteA := mobileSlotRelease("web-a", "Fjord.Harbor.1999.1080p.WEB-DL.DDP5.1.H.264-AAA", 6)
	remoteB := mobileSlotRelease("web-b", "Fjord.Harbor.1999.1080p.BluRay.x264.DTS-BBB", 11)
	probe := func(id string) *core.MediaInfo {
		if id != local.ID {
			return mobileSlotProbe(id)
		}
		// The local file's stored facts from the report: MKV, 1080p H.264,
		// E-AC-3 2.0.
		return &core.MediaInfo{Container: "mkv", Duration: fightClub.Runtime, BitrateKbps: 3000, Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 2, Language: "eng"},
		}}
	}

	type lab struct {
		f   *fixture
		rs  *resolver.Service
		mgr *playback.Manager
		cfg config.Config
	}
	setup := func(t *testing.T) lab {
		t.Helper()
		cfg := config.Defaults(t.TempDir())
		cfg.Quality.DefaultAway, cfg.Quality.Rules = "", nil
		cfg.Resolver.SameQualityAlternatives = 1
		cfg.Resolver.OfferHigherVersions = false
		cfg.Cache.DisableSpeculation = true
		cfg.Cache.DetailWarmup = "off"
		idx := &localArrIndexer{issue94Indexer: issue94Indexer{[]core.Release{remoteA, remoteB}}, local: local}
		rs := resolver.New(idx, nil, nil, cfg, resolver.Options{})
		t.Cleanup(func() { rs.Close() })
		f := newFixture(func(d *testServerDeps) {
			setDepsConfig(d, func() config.Config { return cfg })
			d.DisableEnrichment = true
		})
		t.Cleanup(func() { f.srv.Close() })
		tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
		mgr, err := playback.New(playback.Deps{Catalog: f.catalog, Resolver: rs, Engine: issue94Engine{}, Transcoder: tr,
			SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
			NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
				return probe(source.ReleaseID()), nil
			},
		}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { mgr.Close() })
		rs.SetProbedMedia(mgr.CachedReleaseProbe)
		f.srv.setPlayback(mgr)
		f.srv.setTranscoder(tr)
		f.srv.setVariants(plezySlotVariants{rs, mgr})
		return lab{f: f, rs: rs, mgr: mgr, cfg: cfg}
	}

	key := fightClub.Key
	detailPath := "/library/metadata/" + key.String()
	mobileHeaders := func(clientID string) []string {
		return []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android",
			"X-Plex-Platform-Version", "16", "X-Plex-Device", "SM-X230", "X-Plex-Model", "gta11pwifi",
			"X-Plex-Client-Identifier", clientID, "X-Plex-Session-Identifier", clientID + "-playback"}
	}
	// readMenu reads the detail page as a Mobile client and checks that the
	// page and the issued list agree, Auto is the local file, and every
	// other version is a fully described release.
	readMenu := func(t *testing.T, x lab, clientID string) ([]mobileSlotMedia, []frontend.ReleaseVariant) {
		t.Helper()
		rec := x.f.get(t, detailPath+"?checkFiles=1&includeStreams=1", mobileHeaders(clientID)...)
		var body struct {
			Media []mobileSlotMedia `xml:"Video>Media"`
		}
		if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || len(body.Media) == 0 {
			t.Fatalf("detail HTTP %d: %v\n%s", rec.Code, err, rec.Body.String())
		}
		ik := playIdentityKey{userID: ownerUser.ID, clientID: clientID, key: key}
		issued := issuedVersions(t, x.f.srv, ik, body.Media)
		// A singleton keeps no Auto row to read its release from; playEach
		// proves that Auto plays the local file.
		if !issued[0].Auto || (len(issued) > 1 && issued[0].Release.ID != local.ID) {
			t.Fatalf("Auto = %+v, want the local file %q", issued[0], local.ID)
		}
		for i, v := range issued {
			if i == 0 {
				continue
			}
			if v.Auto || placeholderSlot(v) {
				t.Fatalf("Media[%d] is a version no release fills: %+v", i, v)
			}
			m := body.Media[i]
			if kbps, err := strconv.Atoi(m.Bitrate); m.Resolution == "" || err != nil || kbps <= 0 {
				t.Fatalf("Media[%d] is not fully described: %+v", i, m)
			}
		}
		return body.Media, issued
	}
	decide := func(t *testing.T, x lab, clientID string, media []mobileSlotMedia, index int) {
		t.Helper()
		q := url.Values{"path": {detailPath}, "mediaIndex": {strconv.Itoa(index)}, "partIndex": {"0"},
			"mediaID": {fmt.Sprint(media[index].ID)}, "session": {fmt.Sprintf("%s-pick-%d", clientID, index)},
			"protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}}
		if index > 0 && len(media[index].Part) == 1 {
			q.Set("key", media[index].Part[0].Key)
		}
		rec := x.f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), mobileHeaders(clientID)...)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `generalDecisionCode="`+strconv.Itoa(codeGeneralError)+`"`) {
			t.Fatalf("pick of Media[%d] did not play: HTTP %d\n%s", index, rec.Code, rec.Body.String())
		}
	}
	// playEach gives each listed version its own phone. Every phone reads
	// the menu before any version plays, so a remembered pick cannot change
	// the menu another phone was issued. Auto plays first and plays the
	// local file; every other pick plays exactly the release it listed.
	playEach := func(t *testing.T, x lab, prefix string, want []frontend.ReleaseVariant) {
		t.Helper()
		menus := make([][]mobileSlotMedia, len(want))
		for i := range want {
			clientID := fmt.Sprintf("%s-%d", prefix, i)
			media, issued := readMenu(t, x, clientID)
			if len(issued) != len(want) || issued[i].Release.ID != want[i].Release.ID {
				t.Fatalf("%s read a different menu: %+v, want %+v", clientID, issued, want)
			}
			menus[i] = media
		}
		for i := range want {
			clientID := fmt.Sprintf("%s-%d", prefix, i)
			decide(t, x, clientID, menus[i], i)
			wantID := want[i].Release.ID
			if want[i].Auto {
				wantID = local.ID
			}
			ps, ok := x.mgr.SessionFor(ownerUser.ID, clientID, key)
			if !ok || ps.Resolution == nil || ps.Resolution.Release.ID != wantID {
				t.Fatalf("pick of Media[%d] admitted %+v, want %q", i, ps, wantID)
			}
		}
	}

	t.Run("search cache cold", func(t *testing.T) {
		x := setup(t)
		// The cold menu holds Auto and the on-demand "More versions" entry.
		// Other Plex apps keep that entry for an explicit pick. Mobile lists
		// it only once a release fills it.
		caps := func(pr *Request) frontend.ClientCaps {
			pr.User = &ownerUser
			return pr.ClientCaps(x.cfg.Transcode.RemoteMaxBitrateKbps)
		}
		slots := func(c frontend.ClientCaps) []core.ReleaseVariant {
			t.Helper()
			title := fightClub
			out, err := x.rs.VersionSlots(t.Context(), core.ResolveRequest{Title: &title, Client: c, User: &ownerUser}, core.MaxVariants, true)
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		moreVersions := func(vs []core.ReleaseVariant) bool {
			for _, v := range vs {
				if v.ID == core.MoreVersionsSelector {
					return true
				}
			}
			return false
		}
		if web := slots(caps(&Request{ClientID: "arr-web", Product: "Plex Web", Platform: "Chrome"})); !moreVersions(web) {
			t.Fatalf("Plex Web lost the on-demand More versions entry: %+v", web)
		}
		mobile := caps(&Request{ClientID: "arr-phone", Product: "Plex for Android (Mobile)", Platform: "Android", Device: "SM-X230", Model: "gta11pwifi"})
		if vs := slots(mobile); moreVersions(vs) {
			t.Fatalf("Mobile lists the unfilled More versions entry: %+v", vs)
		}

		_, want := readMenu(t, x, "arr-cold")
		playEach(t, x, "arr-cold-pick", want)
	})

	t.Run("after discovery", func(t *testing.T) {
		x := setup(t)
		title := fightClub
		done := x.rs.RefillSearchCache(&title)
		if done == nil {
			t.Fatal("discovery did not start")
		}
		<-done
		_, want := readMenu(t, x, "arr-warm")
		if len(want) < 2 {
			t.Fatalf("Mobile lists %d versions after discovery, want Auto and a streaming copy: %+v", len(want), want)
		}
		for i, v := range want[1:] {
			if v.Release.ID != remoteA.ID && v.Release.ID != remoteB.ID {
				t.Fatalf("Media[%d] = %q, want a remote release", i+1, v.Release.ID)
			}
		}
		playEach(t, x, "arr-warm-pick", want)
	})
}

type iosFailedPickIndexer struct {
	localArrIndexer
	afterMenu    atomic.Bool
	liveSearches atomic.Int32
	known        []core.Release
}

func (i *iosFailedPickIndexer) Search(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
	if !i.afterMenu.Load() {
		return i.releases, nil
	}
	if !core.CachedIndexerSearch(ctx) {
		i.liveSearches.Add(1)
		return nil, errors.New("unexpected live discovery after opening the listed copy")
	}
	core.NoteSearchIncomplete(ctx)
	return i.known, nil
}

func TestPlexIOSFailedTierDecisionUsesKnownCopiesAndKeepsAutoLocal(t *testing.T) {
	const slot = core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODAsIm4iOjF9"
	local := mobileSlotRelease("uhd-local", "Fjord.Harbor.1999.2160p.WEB-DL.DDP5.1.H.265-LOCAL.mkv", 22)
	local.ID, local.GUID, local.Indexer, local.Protocol = "local:"+local.ID, "local-file:1706-ios", "Local files", "direct"
	local.TitleIDs, local.TitleIDsEchoed = fightClub.IDs, true
	higherRanked := mobileSlotRelease("ios-hd-remux", "Fjord.Harbor.1999.1080p.BluRay.REMUX.AVC.DDP5.1-FIRST", 15)
	listed := mobileSlotRelease("ios-hd-listed", "Fjord.Harbor.1999.1080p.WEB-DL.DDP5.1.H.265-LISTED", 6)
	replacement := mobileSlotRelease("ios-hd-copy", "Fjord.Harbor.1999.1080p.WEB-DL.DDP5.1.H.265-OTHER", 7)
	lower := mobileSlotRelease("ios-720p", "Fjord.Harbor.1999.720p.WEB-DL.AAC2.0.H.264-LOWER", 3)
	higherRanked.Info.Languages, listed.Info.Languages, replacement.Info.Languages = []string{"en"}, []string{"en"}, []string{"en"}

	for _, tc := range []struct {
		name        string
		known       []core.Release
		wantRelease string
		wantCode    int
	}{
		{"no equivalent copy", []core.Release{lower}, "", codeGeneralError},
		{"known equivalent copy", []core.Release{lower, replacement}, replacement.ID, codeConversionOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults(t.TempDir())
			cfg.Quality.DefaultAway, cfg.Quality.Rules = "", nil
			cfg.Resolver.AlternativesPerResolution = true
			cfg.Cache.DisableSpeculation = true
			cfg.Cache.DetailWarmup = "off"
			idx := &iosFailedPickIndexer{
				localArrIndexer: localArrIndexer{issue94Indexer: issue94Indexer{[]core.Release{higherRanked, listed}}, local: local},
				known:           tc.known,
			}
			rs := resolver.New(idx, nil, nil, cfg, resolver.Options{Now: func() time.Time {
				if idx.afterMenu.Load() {
					return fixedNow.Add(2 * cfg.Resolver.SearchCacheTTL.D())
				}
				return fixedNow
			}})
			t.Cleanup(func() { rs.Close() })
			f := newFixture(func(d *testServerDeps) {
				setDepsConfig(d, func() config.Config { return cfg })
				d.DisableEnrichment = true
			})
			t.Cleanup(func() { f.srv.Close() })
			var failedOpens atomic.Int32
			var pickedID string
			engine := issue94Engine{openError: func(id string) error {
				if idx.afterMenu.Load() && id == pickedID {
					failedOpens.Add(1)
					return core.ErrArticleMissing
				}
				return nil
			}}
			tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
			mgr, err := playback.New(playback.Deps{Catalog: f.catalog, Resolver: rs, Engine: engine, Transcoder: tr,
				SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
				NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
					info := mobileSlotProbe(strings.TrimPrefix(source.ReleaseID(), "local:"))
					if source.ReleaseID() == lower.ID {
						info.Streams[0].Width, info.Streams[0].Height = 1280, 720
					}
					return info, nil
				},
			}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { mgr.Close() })
			rs.SetProbedMedia(mgr.CachedReleaseProbe)
			f.srv.setPlayback(mgr)
			f.srv.setTranscoder(tr)
			f.srv.setVariants(plezySlotVariants{rs, mgr})

			title := fightClub
			done := rs.RefillSearchCache(&title)
			if done == nil {
				t.Fatal("menu discovery did not start")
			}
			<-done
			key := title.Key
			path := "/library/metadata/" + key.String()
			const client = "ios-1706"
			headers := []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS", "X-Plex-Device", "iPhone",
				"X-Plex-Client-Identifier", client, "X-Plex-Session-Identifier", "ios-1706-playback"}
			menu := f.get(t, path+"?checkFiles=1", headers...)
			var body struct {
				Media []mobileSlotMedia `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(menu.Body.Bytes(), &body); err != nil || menu.Code != http.StatusOK {
				t.Fatalf("version menu HTTP %d: %v\n%s", menu.Code, err, menu.Body.String())
			}
			ik := playIdentityKey{userID: ownerUser.ID, clientID: client, key: key}
			issued := issuedVersions(t, f.srv, ik, body.Media)
			pick := -1
			for j, v := range issued {
				if v.ID == slot {
					pick, pickedID = j, v.Release.ID
					break
				}
			}
			if pick < 1 || (pickedID != listed.ID && pickedID != higherRanked.ID) || body.Media[pick].Resolution != "1080" {
				t.Fatalf("expected a filled 1080p tier, got %+v", issued)
			}
			// On iOS a plain tap on Play sent the 1080p index for a local
			// 2160p Auto file. Only Auto should advertise a delivery option.
			// A manual choice below must still resolve the original slot.
			if !issued[0].Auto || issued[0].Release.ID != local.ID {
				t.Fatalf("Auto did not select the local file: %+v", issued[0])
			}
			checkMenu := func(media []mobileSlotMedia) {
				t.Helper()
				if len(media) != len(body.Media) || media[0].Selected != 1 || media[0].Container == "" {
					t.Fatalf("missing local Auto or changed menu: %+v", media)
				}
				for i, m := range media {
					if m.ID != body.Media[i].ID || len(m.Part) != 1 || m.Part[0].Key != body.Media[i].Part[0].Key {
						t.Fatalf("slot %d changed identity: %+v", i, m)
					}
					if i > 0 && (m.Container != "" || m.Part[0].Container != "" || m.VideoCodec != "" || m.Width != 0 || m.Height != 0) {
						t.Fatalf("alternative %d competes with local Auto on Play: %+v", i, m)
					}
				}
				if media[pick].Resolution != "1080" {
					t.Fatal("1080p picker label lost")
				}
			}
			checkMenu(body.Media)
			uri := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
			pq := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+uri, headerMap(headers...))
			var queue struct {
				Media []mobileSlotMedia `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(pq.Body.Bytes(), &queue); err != nil || pq.Code != http.StatusOK {
				t.Fatalf("queue HTTP %d: %v", pq.Code, err)
			}
			checkMenu(queue.Media)
			// The iOS client still has the menu after the resolver cache expires.
			idx.afterMenu.Store(true)
			decide := func(index int, session string, wantCode int) {
				t.Helper()
				q := url.Values{"path": {path}, "mediaIndex": {strconv.Itoa(index)}, "session": {session},
					"protocol": {"hls"}, "directPlay": {"0"}, "directStream": {"0"},
					"videoResolution": {"1280x720"}, "maxVideoBitrate": {"2000"}}
				rec := f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), headers...)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fmt.Sprintf(`generalDecisionCode="%d"`, wantCode)) {
					t.Fatalf("Media[%d] decision HTTP %d\n%s", index, rec.Code, rec.Body.String())
				}
				if wantCode == codeGeneralError && !strings.Contains(rec.Body.String(), "Pick another version.") {
					t.Fatalf("expected the picked-version failure, got %s", rec.Body.String())
				}
			}
			assertAdmitted := func(session, wantRelease string) {
				t.Helper()
				entry, ok := f.srv.transcodes.get(session)
				if !ok {
					t.Fatalf("no transcode for %s", session)
				}
				req, d := entry.requested, entry.decision
				if req.sourceRelease != wantRelease || req.opts.MaxHeight != 720 || req.opts.MaxBitrateKbps != 2000 {
					t.Fatalf("want %s with a 720p / 2 Mbps cap, got %s with %dp / %d kbps",
						wantRelease, req.sourceRelease, req.opts.MaxHeight, req.opts.MaxBitrateKbps)
				}
				// The 2 Mbps cap includes audio. That leaves less than the
				// 2 Mbps video budget required for the 720p H.264 rung.
				if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" ||
					d.MaxHeight != 480 || d.BitrateKbps != 2000 {
					t.Fatalf("want %s encoded as 480p H.264 at 2 Mbps total, got %s copy=%t %s %dp / %d kbps",
						wantRelease, d.Kind, d.VideoCopy, d.VideoCodec, d.MaxHeight, d.BitrateKbps)
				}
			}

			decide(pick, "ios-picked", tc.wantCode)
			if n := failedOpens.Load(); n != 1 {
				t.Fatalf("opened the missing listed copy %d times, want one", n)
			}
			if n := idx.liveSearches.Load(); n != 0 {
				t.Fatalf("decision started %d live searches after the listed copy failed", n)
			}
			if tc.wantRelease != "" {
				assertAdmitted("ios-picked", tc.wantRelease)
			} else if _, playID := f.srv.playIDs.admitted(ik); playID != "" {
				t.Fatalf("failed pick admitted playback %q", playID)
			}
			decide(0, "ios-auto", codeConversionOK)
			assertAdmitted("ios-auto", local.ID)
		})
	}
}
