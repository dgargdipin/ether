package plex

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type bedrockLabIndexer struct {
	byEpisode    map[int]core.Release
	playSearches atomic.Int32
	specBlocked  atomic.Int32
}

func (*bedrockLabIndexer) Name() string { return "stremio-usenet-addon" }

func (i *bedrockLabIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	// Speculative warm-ups cannot open uncached on-demand Stremio Usenet streams.
	if core.IsSpeculative(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeWarmup || core.SpeculativeIndexerWork(ctx) {
		i.specBlocked.Add(1)
		return nil, core.ErrForegroundOnly
	}
	i.playSearches.Add(1)
	if rel, ok := i.byEpisode[req.Episode]; ok {
		return []core.Release{rel}, nil
	}
	return nil, nil
}

func (i *bedrockLabIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte("nzb-" + r.ID), nil
}

// Regression for #670: Plex for iOS direct play builds its track list and
// initial direct-play audio track from the pre-play /playQueues and
// /library/metadata responses rather than /decision. On a cold dual-audio
// episode (track 1 Japanese default, track 2 English) from an on-demand source
// where speculative warm-ups cannot open, POST /playQueues and the lean
// pre-play /library/metadata read (including advancing S01E01 -> S01E02 in an
// active continuous PlayQueue) must run the foreground play probe so the very
// first metadata response exposes both real tracks with English selected="1"
// and /decision adopts the same warm flight without re-probing.
func TestBedrockIOSFirstPlayDualAudioSelectsPreferredTrack(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Defaults(dir)
	cfg.Quality.Default = "lab1080"
	cfg.Quality.DefaultAway = ""
	cfg.Quality.Rules = nil
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "lab1080", MaxHeight: 1080}}

	const relSize = int64(2) << 30
	ep1Name := "Boundary.Bay.S01E01.1080p.NF.WEB-DL.H264.DDP5.1.Dual-HONE"
	ep2Name := "Boundary.Bay.S01E02.1080p.BluRay.x264-REDBLADE"
	idx := &bedrockLabIndexer{
		byEpisode: map[int]core.Release{
			1: {
				ID: "ep1-dual", GUID: "ep1-dual", Indexer: "stremio-usenet-addon",
				Name: ep1Name, Size: relSize, PubDate: fixedNow.Add(-24 * time.Hour),
				NZBURL: "offline", Info: releaseparse.Parse(ep1Name),
			},
			2: {
				ID: "ep2-dual", GUID: "ep2-dual", Indexer: "stremio-usenet-addon",
				Name: ep2Name, Size: relSize, PubDate: fixedNow.Add(-24 * time.Hour),
				NZBURL: "offline", Info: releaseparse.Parse(ep2Name),
			},
		},
	}

	var clock atomic.Int64
	clock.Store(fixedNow.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	f := newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return cfg })
		setDepsNow(d, nowFn)
		d.DisableEnrichment = true
		d.HomeCache = &testHomeCache{NoProviderWait: func(ctx context.Context) context.Context {
			return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
		}}
	})
	defer f.srv.Close()
	f.srv.setTranscoder(&issue459Transcoder{fakeTranscoder: f.trans})

	prefs := trackprefs.New(store.OpenTest(t))
	f.srv.setTrackPreferences(prefs)
	rules := trackprefs.Default()
	rules.AudioLanguages = []string{"en"}
	rules.PreferOriginal = false
	if err := prefs.PutRules(context.Background(), ownerUser.ID, rules); err != nil {
		t.Fatal(err)
	}

	rs := resolver.New(idx, nil, nil, cfg, resolver.Options{Now: nowFn})
	defer rs.Close()

	db, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var probes atomic.Int32
	probedDual := core.MediaInfo{
		Container: "mkv", Duration: bbE1.Runtime, BitrateKbps: 8000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Profile: "high", Width: 1920, Height: 1080, BitDepth: 8, Default: true, BitrateKbps: 6720},
			{Index: 1, Type: "audio", Codec: "eac3", Language: "jpn", Channels: 6, Default: true, BitrateKbps: 640},
			{Index: 2, Type: "audio", Codec: "eac3", Language: "eng", Channels: 6, Default: false, BitrateKbps: 640},
		},
	}
	mgr, err := playback.New(playback.Deps{
		Catalog:       f.catalog,
		State:         f.state,
		Resolver:      rs,
		Engine:        &shieldLocalEngine{size: relSize},
		Transcoder:    f.trans,
		SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
		DB:            db,
		NativeProbe: func(_ context.Context, s core.MediaSource) (*core.MediaInfo, error) {
			probes.Add(1)
			info := core.CloneMediaInfo(probedDual)
			info.Size = s.Size()
			return &info, nil
		},
	}, cfg, playback.Options{
		SessionSurface: func(surface string) string {
			if surface == "plex" {
				return ""
			}
			return surface
		},
		DataDir: dir,
		Now:     nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	f.srv.setPlayback(mgr)
	f.srv.setVariants(rs)

	iosHeaders := []string{
		"X-Plex-Product", "Plex for iOS",
		"X-Plex-Platform", "iOS",
		"X-Plex-Device", "iPhone",
		"X-Plex-Client-Identifier", "iphone-670",
		"X-Plex-Session-Identifier", "sess-670",
	}
	ep1Key := bbE1.Key.String()
	ep2Key := bbE2.Key.String()

	// 1. Browsing the S01E01 detail page before Play must NOT trigger a foreground play search.
	browse := f.get(t, "/library/metadata/"+ep1Key+"?includeRelated=1&includeExtras=1", iosHeaders...)
	if browse.Code != http.StatusOK {
		t.Fatalf("detail browse %d: %s", browse.Code, browse.Body.String())
	}
	if idx.playSearches.Load() != 0 {
		t.Fatalf("detail browse ran foreground play search (%d)", idx.playSearches.Load())
	}

	// 2. Pressing Play creates a continuous PlayQueue [S01E01, S01E02]: POST /playQueues
	// must run ProbePlayMetadata and expose BOTH real tracks with English (index 2) selected.
	ep1URI := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + ep1Key)
	pq := f.request(t, http.MethodPost, "/playQueues?type=video&continuous=1&uri="+ep1URI, headerMap(iosHeaders...))
	if pq.Code != http.StatusOK {
		t.Fatalf("POST /playQueues %d: %s", pq.Code, pq.Body.String())
	}
	pqAudios := selectedMediaAudioTags(pq.Body.String())
	if len(pqAudios) != 2 {
		t.Fatalf("POST /playQueues returned %d audio tracks, want 2 (jpn + eng):\n%s", len(pqAudios), pq.Body.String())
	}
	pqEng := audioByLang(pqAudios, "eng")
	pqJpn := audioByLang(pqAudios, "jpn")
	if pqEng == "" || !strings.Contains(pqEng, `selected="1"`) || streamAttr(pqEng, "index") != "2" {
		t.Fatalf("POST /playQueues did not select English track 2: %q", pqAudios)
	}
	if pqJpn == "" || strings.Contains(pqJpn, `selected="1"`) {
		t.Fatalf("POST /playQueues wrongly selected Japanese default track: %q", pqAudios)
	}

	// 3. Follow-up GET /library/metadata/S01E01 right before /decision returns the
	// exact same probed tracks with English selected="1" and no extra search/probe.
	searchesAfterPQ := idx.playSearches.Load()
	probesAfterPQ := probes.Load()
	meta1 := f.get(t, "/library/metadata/"+ep1Key, iosHeaders...)
	if meta1.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata ep1 %d: %s", meta1.Code, meta1.Body.String())
	}
	meta1Eng := audioByLang(selectedMediaAudioTags(meta1.Body.String()), "eng")
	if meta1Eng == "" || !strings.Contains(meta1Eng, `selected="1"`) || streamAttr(meta1Eng, "index") != "2" {
		t.Fatalf("pre-play metadata ep1 did not select English track 2: %s", meta1.Body.String())
	}
	if idx.playSearches.Load() != searchesAfterPQ || probes.Load() != probesAfterPQ {
		t.Fatalf("pre-play metadata ep1 repeated work: searches %d->%d probes %d->%d",
			searchesAfterPQ, idx.playSearches.Load(), probesAfterPQ, probes.Load())
	}

	// 4. /decision adopts the same warm flight (no second search/probe) and picks English.
	dec1 := f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/"+ep1Key+
		"&hasMDE=1&directPlay=1&directStream=1&mediaIndex=0&partIndex=0&protocol=hls&session=s670-1", iosHeaders...)
	if dec1.Code != http.StatusOK {
		t.Fatalf("decision ep1 %d: %s", dec1.Code, dec1.Body.String())
	}
	if f.trans.lastOpts.AudioStream != 2 {
		t.Fatalf("decision ep1 audioStream = %d, want 2 (English)", f.trans.lastOpts.AudioStream)
	}
	if idx.playSearches.Load() != searchesAfterPQ || probes.Load() != probesAfterPQ {
		t.Fatalf("decision ep1 repeated work instead of adopting warm flight: searches %d->%d probes %d->%d",
			searchesAfterPQ, idx.playSearches.Load(), probesAfterPQ, probes.Load())
	}

	// 5. Advancing to S01E02 in the continuous PlayQueue (12 min later) sends a lean
	// GET /library/metadata/S01E02 without a new POST /playQueues. It must probe
	// S01E02 and return both real tracks with English selected="1" on first play.
	clock.Store(fixedNow.Add(12 * time.Minute).UnixNano())
	meta2 := f.get(t, "/library/metadata/"+ep2Key, iosHeaders...)
	if meta2.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata ep2 %d: %s", meta2.Code, meta2.Body.String())
	}
	meta2Audios := selectedMediaAudioTags(meta2.Body.String())
	if len(meta2Audios) != 2 {
		t.Fatalf("pre-play metadata ep2 returned %d audio tracks, want 2:\n%s", len(meta2Audios), meta2.Body.String())
	}
	meta2Eng := audioByLang(meta2Audios, "eng")
	if meta2Eng == "" || !strings.Contains(meta2Eng, `selected="1"`) || streamAttr(meta2Eng, "index") != "2" {
		t.Fatalf("pre-play metadata ep2 did not select English track 2: %q", meta2Audios)
	}
	searchesAfterMeta2 := idx.playSearches.Load()
	probesAfterMeta2 := probes.Load()
	dec2 := f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/"+ep2Key+
		"&hasMDE=1&directPlay=1&directStream=1&mediaIndex=0&partIndex=0&protocol=hls&session=s670-2", iosHeaders...)
	if dec2.Code != http.StatusOK || f.trans.lastOpts.AudioStream != 2 {
		t.Fatalf("decision ep2 code=%d audioStream=%d, want 200 and 2", dec2.Code, f.trans.lastOpts.AudioStream)
	}
	if idx.playSearches.Load() != searchesAfterMeta2 || probes.Load() != probesAfterMeta2 {
		t.Fatalf("decision ep2 repeated work instead of adopting warm flight: searches %d->%d probes %d->%d",
			searchesAfterMeta2, idx.playSearches.Load(), probesAfterMeta2, probes.Load())
	}
}

// TestBedrockPlayQueueProbesVersionsConcurrentlyWithAuto verifies Bedrock
// direct-play clients (Plex for iOS / Android / FireTV) share the same
// concurrent Auto + free-source non-Auto version header probe path on
// POST /playQueues (#715), without triggering any probes on detail browsing.
func TestBedrockPlayQueueProbesVersionsConcurrentlyWithAuto(t *testing.T) {
	mkvBytes, err := os.ReadFile(filepath.Join("..", "..", "transcode", "testdata", "nativeprobe", "h264_aac_srt_chapters.mkv"))
	if err != nil {
		t.Fatalf("read mkv fixture: %v", err)
	}
	mkvBytes = bytes.Replace(mkvBytes, []byte("jpn"), []byte("eng"), 1)
	dir := t.TempDir()
	cfg := config.Defaults(dir)
	cfg.Quality.Default = "lab1080"
	cfg.Quality.DefaultAway = ""
	cfg.Quality.Rules = nil
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "lab1080", MaxHeight: 1080}}
	cfg.Resolver.SameQualityAlternatives = 0
	cfg.Resolver.OfferHigherVersions = true
	cfg.Resolver.AlternativesPerResolution = true
	cfg.Cache.DisableSpeculation = true
	cfg.Cache.DetailWarmup = "off"

	rel1080Name := "Fjord.Harbor.1999.1080p.WEB-DL.DDP5.1.H.264-AUTOGRP"
	rel4KName := "Fjord.Harbor.1999.2160p.WEB-DL.HDR10.DDP5.1.HEVC-FOURK1"
	rel1080 := core.Release{
		ID: "bedrock-1080", GUID: "bedrock-1080", Indexer: "offline-plezy-stream",
		Name: rel1080Name, Size: int64(3) << 30, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolUsenet, NZBURL: "offline", Info: releaseparse.Parse(rel1080Name),
	}
	rel4K := core.Release{
		ID: "bedrock-4k", GUID: "bedrock-4k", Indexer: "offline-plezy-stream",
		Name: rel4KName, Size: int64(10) << 30, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolTorrent, InfoHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		NZBURL: "offline", Info: releaseparse.Parse(rel4KName),
	}

	releaseAuto := make(chan struct{})
	fourKOpened := make(chan struct{}, 1)
	idx := &plezyStreamingIndexer{batch1: []core.Release{rel1080, rel4K}}
	nowFn := func() time.Time { return fixedNow }

	f := newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return cfg })
		setDepsNow(d, nowFn)
		d.DisableEnrichment = true
		d.HomeCache = &testHomeCache{NoProviderWait: func(ctx context.Context) context.Context {
			return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
		}}
	})
	defer f.srv.Close()

	prefs := trackprefs.New(store.OpenTest(t))
	f.srv.setTrackPreferences(prefs)
	rules := trackprefs.Default()
	rules.SubtitleLanguages = []string{"en"}
	rules.SubtitleMode = "always"
	if err := prefs.PutRules(context.Background(), ownerUser.ID, rules); err != nil {
		t.Fatal(err)
	}

	// These copies are saved (verified, or cached on the debrid): Plex
	// configured rows are filled from saved copies only.
	saved := func(context.Context, *core.Title) []core.Release { return []core.Release{rel1080, rel4K} }
	rs := resolver.New(idx, nil, nil, cfg, resolver.Options{Now: nowFn, SavedVersionCandidates: saved})
	defer rs.Close()

	db, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	autoProbed := core.MediaInfo{
		Container: "mkv", Duration: fightClub.Runtime, Size: rel1080.Size, BitrateKbps: 6000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, Default: true},
			{Index: 1, Type: "audio", Codec: "eac3", Language: "en", Channels: 6, Default: true},
			{Index: 2, Type: "subtitle", Codec: "subrip", Language: "en"},
		},
	}

	mgr, err := playback.New(playback.Deps{
		Catalog:       f.catalog,
		State:         f.state,
		Resolver:      rs,
		Engine:        &shieldLocalEngine{size: int64(8) << 30},
		Transcoder:    f.trans,
		SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
		DB:            db,
		OnVersionProbed: func(_ core.RatingKey, _ core.Release) {
			rs.RefreshDetailVariants()
		},
		OpenCachedDebrid: func(_ context.Context, rel core.Release) (core.MediaSource, error) {
			if rel.ID != rel4K.ID {
				return nil, core.ErrNotFound
			}
			select {
			case fourKOpened <- struct{}{}:
			default:
			}
			return &plezyBytesSource{id: rel.ID, name: rel.Name + ".mkv", data: mkvBytes}, nil
		},
		NativeProbe: func(pctx context.Context, _ core.MediaSource) (*core.MediaInfo, error) {
			select {
			case <-releaseAuto:
			case <-pctx.Done():
				return nil, pctx.Err()
			}
			cp := core.CloneMediaInfo(autoProbed)
			return &cp, nil
		},
	}, cfg, playback.Options{
		SessionSurface: func(surface string) string {
			if surface == "plex" {
				return ""
			}
			return surface
		},
		DataDir: dir,
		Now:     nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	rs.SetProbedMedia(mgr.CachedReleaseProbe)

	f.srv.setPlayback(mgr)
	f.srv.setVariants(plezySlotVariants{rs: rs, mgr: mgr})

	iosHeaders := []string{
		"X-Plex-Product", "Plex for iOS",
		"X-Plex-Platform", "iOS",
		"X-Plex-Device", "iPhone",
		"X-Plex-Client-Identifier", "iphone-715",
		"X-Plex-Session-Identifier", "sess-715",
	}
	movieKey := fightClub.Key.String()
	movieURI := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + movieKey)

	respCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		respCh <- f.request(t, http.MethodPost, "/playQueues?type=video&uri="+movieURI, headerMap(iosHeaders...))
	}()

	select {
	case <-fourKOpened:
	case <-time.After(4 * time.Second):
		close(releaseAuto)
		t.Fatal("Bedrock POST /playQueues did not start 4K header probe concurrently with Auto")
	}
	close(releaseAuto)

	pq := <-respCh
	if pq.Code != http.StatusOK {
		t.Fatalf("POST /playQueues %d: %s", pq.Code, pq.Body.String())
	}
	type xmlStream struct {
		StreamType int `xml:"streamType,attr"`
		Selected   int `xml:"selected,attr"`
	}
	type xmlPart struct {
		Stream []xmlStream `xml:"Stream"`
	}
	type xmlMedia struct {
		ID    int64     `xml:"id,attr"`
		Title string    `xml:"title,attr"`
		Part  []xmlPart `xml:"Part"`
	}
	type xmlContainer struct {
		Video []struct {
			Media []xmlMedia `xml:"Media"`
		} `xml:"Video"`
	}
	var mc xmlContainer
	if err := xml.Unmarshal(pq.Body.Bytes(), &mc); err != nil {
		t.Fatalf("unmarshal playQueue: %v\n%s", err, pq.Body.String())
	}
	// The native picker can project a compact display label or the probed
	// sample's dimensions. Identify the issued row by the release behind
	// its selector so a different alternate cannot satisfy this assertion.
	ik := playIdentityKey{userID: ownerUser.ID, clientID: "iphone-715", key: fightClub.Key}
	pin := f.srv.playIDs.pinned(ik, false, f.srv.now())
	var selector string
	for _, v := range pin.variants {
		if !v.Auto && v.Release.ID == rel4K.ID {
			selector = versionPartIdentity(v) // the id its Media is keyed by
			if v.Release.Size != rel4K.Size {
				t.Fatalf("4K offer lost its advertised source size: %+v", v.Release)
			}
			break
		}
	}
	if selector == "" || len(mc.Video) != 1 {
		t.Fatalf("POST /playQueues missing issued 4K choice:\n%s", pq.Body.String())
	}
	var media4K *xmlMedia
	for i := range mc.Video[0].Media {
		m := &mc.Video[0].Media[i]
		if ref, ok := f.srv.variantIDs.lookup(m.ID); ok && ref.key == fightClub.Key && ref.releaseID == selector {
			if media4K != nil {
				t.Fatalf("POST /playQueues duplicated the 4K choice:\n%s", pq.Body.String())
			}
			media4K = m
		}
	}
	if media4K == nil || media4K.ID == int64(fightClub.Key) || media4K.Title == "" || len(media4K.Part) != 1 {
		t.Fatalf("POST /playQueues missing a usable 4K Media entry:\n%s", pq.Body.String())
	}
	hasSelectedSub := false
	for _, st := range media4K.Part[0].Stream {
		if st.StreamType == 3 && st.Selected == 1 {
			hasSelectedSub = true
			break
		}
	}
	if !hasSelectedSub {
		t.Fatalf("POST /playQueues 4K Media entry missing rule-selected subtitle:\n%s", pq.Body.String())
	}
}

type queueDeadlinePlayback struct {
	*fakePlayback
	deadlines []time.Time
}

func (p *queueDeadlinePlayback) ProbePlayMetadata(ctx context.Context, _ *core.User, _ core.RatingKey, _ core.ClientCaps) error {
	deadline, _ := ctx.Deadline()
	p.deadlines = append(p.deadlines, deadline)
	return core.ErrPrepareSlow
}

func TestGoogleTVQueueLeavesColdSourceToDecision(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	pb := &queueDeadlinePlayback{fakePlayback: f.playback}
	f.srv.setPlayback(pb)

	headers := map[string]string{
		"X-Plex-Product":           "Plex for Android (TV)",
		"X-Plex-Model":             "kirkwood",
		"X-Plex-Client-Identifier": "google-tv-queue",
	}
	path := "/library/metadata/" + fightClub.Key.String()
	uri := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
	if rec := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+uri, headers); rec.Code != http.StatusOK {
		t.Fatalf("POST play queue: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.request(t, http.MethodGet, path, headers); rec.Code != http.StatusOK {
		t.Fatalf("GET pre-play metadata: %d %s", rec.Code, rec.Body.String())
	}
	if len(pb.deadlines) != 0 {
		t.Fatalf("queue and metadata started %d foreground probes before decision", len(pb.deadlines))
	}
}

func TestQueuePlayIntentSharesProbeDeadline(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	pb := &queueDeadlinePlayback{fakePlayback: f.playback}
	f.srv.setPlayback(pb)

	const clientID = "plex-linux-queue-deadline"
	headers := map[string]string{
		"Accept": "application/json", "X-Plex-Product": "Plex for Linux",
		"X-Plex-Client-Identifier": clientID,
	}
	path := "/library/metadata/" + fightClub.Key.String()
	uri := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
	post := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+uri, headers)
	queue := decodeJSON(t, post)
	queuePath := fmt.Sprintf("/playQueues/%.0f?own=1", queue["playQueueID"])
	get := func(target string) {
		t.Helper()
		rec := f.request(t, http.MethodGet, target, headers)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", target, rec.Code, rec.Body.String())
		}
	}
	get(queuePath)
	get(path)
	if len(pb.deadlines) != 3 || pb.deadlines[0].IsZero() ||
		!pb.deadlines[0].Equal(pb.deadlines[1]) || !pb.deadlines[0].Equal(pb.deadlines[2]) {
		t.Fatalf("POST, GET queue, and GET metadata should share one deadline, got %v", pb.deadlines)
	}

	itemID := int64(queue["playQueueSelectedItemID"].(float64))
	key := queueProbeKey{ownerUser.ID, clientID, itemID}
	f.srv.queueProbeWaits.items.Add(key, time.Now().Add(-time.Second))
	get(queuePath)
	get(path)
	if len(pb.deadlines) != 3 {
		t.Fatalf("requests restarted an expired wait: %v", pb.deadlines)
	}
}

type shieldQueueReplacementPlayback struct {
	*fakePlayback
	active       bool
	sharedJoinAt time.Time
	probes       int
}

func (*shieldQueueReplacementPlayback) WarmProbeInfo(*core.User, core.ClientCaps, core.RatingKey) (core.MediaInfo, bool) {
	return postPlayProbe, true
}

func (p *shieldQueueReplacementPlayback) HasActivePrepare(*core.User, core.RatingKey, core.ClientCaps) bool {
	return p.active
}

func (p *shieldQueueReplacementPlayback) ProbePlexPlayHeaders(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, version string, schedule bool) error {
	p.probes++
	if !core.QueuePlayProbe(ctx) || version != "" || schedule {
		return core.ErrPrepareSlow
	}
	p.sharedJoinAt, _ = ctx.Deadline()
	info := core.CloneMediaInfo(postPlayProbe)
	info.Streams[0].Codec = "hevc"
	info.Streams[1].Language = "jpn"
	info.Streams[2].Language = "fre"
	p.mu.Lock()
	p.sessions["replacement-1663"] = &core.PlaySession{
		ID: "replacement-1663", UserID: user.ID, ClientID: caps.ClientID, Key: key, Info: info,
		Resolution: &core.Resolution{Release: core.Release{ID: "replacement", Name: "Fjord.Harbor.1080p.HEVC"}},
	}
	p.mu.Unlock()
	return nil
}

func TestShieldQueueWithCachedTracksJoinsActiveDecision(t *testing.T) {
	checkAndroidQueueReplacement(t, "Plex for Android (TV)", "SHIELD Android TV")
}

func TestFireTVQueueWithCachedTracksJoinsActiveDecision(t *testing.T) {
	checkAndroidQueueReplacement(t, "Plex for Amazon FireTV", "AFTMA08C15")
}

func TestGoogleTVQueueWithCachedTracksJoinsActiveDecision(t *testing.T) {
	checkAndroidQueueReplacement(t, "Plex for Android (TV)", "Google TV Streamer")
}

func TestMobileQueueWithCachedTracksJoinsActiveDecision(t *testing.T) {
	checkAndroidQueueReplacement(t, "Plex for Android (Mobile)", "SM-F956U")
}

func checkAndroidQueueReplacement(t *testing.T, product, device string) {
	t.Helper()
	f := newFixture()
	defer f.srv.Close()
	pb := &shieldQueueReplacementPlayback{fakePlayback: f.playback}
	f.srv.setPlayback(pb)
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
		fightClub.Key: {{ID: core.KindAutoVersionID, Auto: true, Info: postPlayProbe,
			Release: core.Release{ID: "lead", Name: "Fjord.Harbor.1080p.H264"}}},
	}})
	const clientID = "shield-replacement-1663"
	headers := map[string]string{
		"Accept": "application/json", "X-Plex-Product": product,
		"X-Plex-Platform": "Android", "X-Plex-Device": device, "X-Plex-Client-Identifier": clientID,
	}
	path := "/library/metadata/" + fightClub.Key.String()
	uri := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
	post := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+uri, headers)
	if post.Code != http.StatusOK || pb.probes != 0 {
		t.Fatalf("POST with verified tracks and no active decision: status=%d probes=%d", post.Code, pb.probes)
	}
	if video, audio, subs := trackFacts(t, decodeSectionItemsRaw(t, post.Body.Bytes())[fightClub.Key.String()]); video != "h264" || audio != "eng" || subs != 1 {
		t.Fatalf("initial Auto tracks: video=%q audio=%q subtitles=%d, want h264, English and one subtitle", video, audio, subs)
	}
	queue := decodeJSON(t, post)
	itemID := int64(queue["playQueueSelectedItemID"].(float64))
	key := queueProbeKey{ownerUser.ID, clientID, itemID}
	deadline, ok := f.srv.queueProbeWaits.items.Get(key)
	if !ok {
		t.Fatal("queue creation did not store the shared deadline")
	}
	pb.active = true
	queuePath := fmt.Sprintf("/playQueues/%.0f?own=1", queue["playQueueID"])
	get := f.request(t, http.MethodGet, queuePath, headers)
	if get.Code != http.StatusOK || pb.probes != 1 || !pb.sharedJoinAt.Equal(deadline) {
		t.Fatalf("queue reread: status=%d probes=%d joined until %v, want one join until %v", get.Code, pb.probes, pb.sharedJoinAt, deadline)
	}
	media, part := firstRawMediaAndPart(t, decodeSectionItemsRaw(t, get.Body.Bytes())[fightClub.Key.String()])
	if media["id"] != float64(fightClub.Key) || media["selected"] != true || part["selected"] != true {
		t.Fatalf("queue reread did not select the Auto Media and Part: %s", get.Body.String())
	}
	tracks, _ := part["Stream"].([]any)
	want := []struct{ codec, language string }{{"hevc", ""}, {"eac3", "jpn"}, {"srt", "fra"}}
	if len(tracks) != len(want) {
		t.Fatalf("selected Auto Part has extra or missing tracks: %+v", tracks)
	}
	for i, expected := range want {
		track := tracks[i].(map[string]any)
		language, _ := track["languageCode"].(string)
		if track["streamType"] != float64(i+1) || track["codec"] != expected.codec || language != expected.language {
			t.Fatalf("selected Auto track %d = %+v, want %+v", i+1, track, expected)
		}
	}
}

// blockedAutoPick holds the first episode's playback Auto pick after discovery.
type blockedAutoPick struct {
	core.Resolver
	ready     chan struct{}
	release   chan struct{}
	readyOnce sync.Once
	calls     atomic.Int32
}

func (r *blockedAutoPick) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	if core.IndexerPurpose(ctx) != core.IndexerPurposePlayback || req.Title.Key != bbE1.Key || !core.IsAutoVersionSelector(req.Prefer) {
		return r.Resolver.Resolve(ctx, req)
	}
	r.calls.Add(1)
	res, err := r.Resolver.Resolve(ctx, req)
	if err != nil {
		return res, err
	}
	r.readyOnce.Do(func() { close(r.ready) })
	select {
	case <-r.release:
		return res, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type queueSubtitleJoinObserver struct {
	*playback.Manager
	joining chan time.Time
}

func (p *queueSubtitleJoinObserver) ProbePlexPlayHeaders(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, version string, schedule bool) error {
	if key == bbE1.Key && !schedule && core.QueuePlayProbe(ctx) {
		deadline, _ := ctx.Deadline()
		select {
		case p.joining <- deadline:
		default:
		}
	}
	return p.Manager.ProbePlexPlayHeaders(ctx, user, key, caps, version, schedule)
}

// Regression for #758 and #1663: desktop and Android TV Plex clients use
// the PlayQueue/metadata row for their subtitle menu and initial track
// selection. On a cold MKV with embedded SubRip tracks and
// viewer subtitles set to Always on, detail browsing must stay probe-free,
// while POST /playQueues, pre-play /library/metadata (including advancing in a
// continuous queue), and a metadata read arriving during an active Prepare must
// expose all embedded subtitle tracks with the Always-on track selected and
// share the single resolve+probe flight with direct play.
func TestDirectPlayFirstPlayExposesEmbeddedSubtitlesAndSelectsAlwaysOn(t *testing.T) {
	clients := []struct {
		name    string
		headers []string
	}{
		{
			name: "plex-for-linux",
			headers: []string{
				"X-Plex-Product", "Plex for Linux",
				"X-Plex-Platform", "Linux",
				"X-Plex-Device", "Linux",
				"X-Plex-Client-Identifier", "plex-linux-758",
				"X-Plex-Session-Identifier", "sess-linux-758",
			},
		},
		{
			name: "plex-for-mac",
			headers: []string{
				"X-Plex-Product", "Plex for Mac",
				"X-Plex-Platform", "OSX",
				"X-Plex-Device", "OSX",
				"X-Plex-Client-Identifier", "plex-mac-758",
				"X-Plex-Session-Identifier", "sess-mac-758",
			},
		},
		{
			name: "plex-for-fire-tv",
			headers: []string{
				"X-Plex-Product", "Plex for Amazon FireTV",
				"X-Plex-Platform", "Android",
				"X-Plex-Device", "AFTMA08C15",
				"X-Plex-Client-Identifier", "plex-firetv-1663",
				"X-Plex-Session-Identifier", "sess-firetv-1663",
			},
		},
		{
			// The Streamer omits the profile on its queue and reads metadata
			// before /decision. Both responses feed its first track menu.
			name: "plex-for-android-tv-streamer",
			headers: []string{
				"X-Plex-Product", "Plex for Android (TV)",
				"X-Plex-Platform", "Android",
				"X-Plex-Device", "Google TV Streamer",
				"X-Plex-Model", "kirkwood",
				"X-Plex-Client-Identifier", "plex-streamer-1663",
				"X-Plex-Session-Identifier", "sess-streamer-1663",
			},
		},
		{
			name: "plex-for-android-tv-shield",
			headers: []string{
				"X-Plex-Product", "Plex for Android (TV)",
				"X-Plex-Platform", "Android",
				"X-Plex-Device", "SHIELD Android TV",
				"X-Plex-Client-Identifier", "plex-shield-1663",
				"X-Plex-Session-Identifier", "sess-shield-1663",
			},
		},
	}

	for _, client := range clients {
		t.Run(client.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.Defaults(dir)
			cfg.Quality.Default = "lab2160"
			cfg.Quality.DefaultAway = ""
			cfg.Quality.Rules = nil
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "lab2160", MaxHeight: 2160}}

			const relSize = int64(4) << 30
			ep1Name := "Boundary.Bay.S01E01.2160p.WEB-DL.DDP5.1.H.265-GRP"
			ep2Name := "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-GRP"
			idx := &bedrockLabIndexer{
				byEpisode: map[int]core.Release{
					1: {
						ID: "ep1-758", GUID: "ep1-758", Indexer: "stremio-usenet-addon",
						Name: ep1Name, Size: relSize, PubDate: fixedNow.Add(-24 * time.Hour),
						NZBURL: "offline", Info: releaseparse.Parse(ep1Name),
					},
					2: {
						ID: "ep2-758", GUID: "ep2-758", Indexer: "stremio-usenet-addon",
						Name: ep2Name, Size: relSize, PubDate: fixedNow.Add(-24 * time.Hour),
						NZBURL: "offline", Info: releaseparse.Parse(ep2Name),
					},
				},
			}

			var clock atomic.Int64
			clock.Store(fixedNow.UnixNano())
			nowFn := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

			f := newFixture(func(d *testServerDeps) {
				setDepsConfig(d, func() config.Config { return cfg })
				setDepsNow(d, nowFn)
				d.DisableEnrichment = true
				d.HomeCache = &testHomeCache{NoProviderWait: func(ctx context.Context) context.Context {
					return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
				}}
			})
			defer f.srv.Close()
			f.srv.setTranscoder(&issue459Transcoder{fakeTranscoder: f.trans})

			prefs := trackprefs.New(store.OpenTest(t))
			f.srv.setTrackPreferences(prefs)
			rules := trackprefs.Default()
			rules.SubtitleMode = "always"
			rules.SubtitleLanguages = []string{"en", "hu", "fr", "es", "pt", "it"}
			if err := prefs.PutRules(context.Background(), ownerUser.ID, rules); err != nil {
				t.Fatal(err)
			}

			rs := resolver.New(idx, nil, nil, cfg, resolver.Options{Now: nowFn})
			defer rs.Close()

			db, err := store.Open(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			var probes atomic.Int32
			hi := true
			probedMKV := core.MediaInfo{
				Container: "mkv", Duration: bbE1.Runtime, BitrateKbps: 18000,
				Streams: []core.StreamInfo{
					{Index: 0, Type: "video", Codec: "hevc", Profile: "main 10", Width: 3840, Height: 2160, BitDepth: 10, Default: true, BitrateKbps: 17000},
					{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Channels: 6, Default: true, BitrateKbps: 640},
					{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"},
					{Index: 3, Type: "subtitle", Codec: "subrip", Language: "eng", Title: "SDH", HearingImpaired: &hi},
				},
			}
			var sourceResolver core.Resolver = rs
			var pick *blockedAutoPick
			if client.name == "plex-for-android-tv-shield" || client.name == "plex-for-android-tv-streamer" || client.name == "plex-for-fire-tv" {
				pick = &blockedAutoPick{Resolver: rs, ready: make(chan struct{}), release: make(chan struct{})}
				sourceResolver = pick
			}

			mgr, err := playback.New(playback.Deps{
				Catalog:       f.catalog,
				State:         f.state,
				Resolver:      sourceResolver,
				Engine:        &shieldLocalEngine{size: relSize},
				Transcoder:    f.trans,
				SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
				DB:            db,
				NativeProbe: func(_ context.Context, s core.MediaSource) (*core.MediaInfo, error) {
					probes.Add(1)
					info := core.CloneMediaInfo(probedMKV)
					info.Size = s.Size()
					return &info, nil
				},
			}, cfg, playback.Options{
				SessionSurface: func(surface string) string {
					if surface == "plex" {
						return ""
					}
					return surface
				},
				DataDir: dir,
				Now:     nowFn,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			var player core.Playback = mgr
			var observer *queueSubtitleJoinObserver
			if pick != nil {
				observer = &queueSubtitleJoinObserver{Manager: mgr, joining: make(chan time.Time, 1)}
				player = observer
			}
			f.srv.setPlayback(player)
			f.srv.setVariants(rs)

			ep1Key := bbE1.Key.String()
			ep2Key := bbE2.Key.String()

			// Android TV can request a conversion before the decision when
			// its first Auto row lacks video or names the audio as unknown.
			// Tracks on a different version or the next episode don't help.
			checkShieldAuto := func(stage, body string) {
				t.Helper()
				var queue struct {
					Videos []struct {
						Key   string `xml:"ratingKey,attr"`
						Media []struct {
							ID   string `xml:"id,attr"`
							Body string `xml:",innerxml"`
						} `xml:"Media"`
					} `xml:"Video"`
				}
				if err := xml.Unmarshal([]byte(body), &queue); err != nil {
					t.Fatalf("%s: %v", stage, err)
				}
				for _, item := range queue.Videos {
					if item.Key != ep1Key {
						continue
					}
					for _, media := range item.Media {
						if media.ID != ep1Key {
							continue
						}
						video, audio := streamTagsOfType(media.Body, "1"), audioTags(media.Body)
						if len(video) != 1 || streamAttr(video[0], "codec") != "hevc" ||
							len(audio) != 1 || streamAttr(audio[0], "codec") != "eac3" ||
							streamAttr(audio[0], "languageCode") != "eng" || len(subtitleTags(media.Body)) != 2 {
							t.Fatalf("%s: expected Auto's HEVC video, English EAC3 and two subtitles: %s", stage, media.Body)
						}
						return
					}
				}
				t.Fatalf("%s: missing Auto media for episode %s", stage, ep1Key)
			}

			checkEmbeddedSubs := func(stage, body string) {
				t.Helper()
				subs := subtitleTags(body)
				if len(subs) != 2 {
					t.Fatalf("%s returned %d subtitle tracks, want 2 embedded SubRip tracks:\n%s", stage, len(subs), body)
				}
				if streamAttr(subs[0], "index") != "3" && streamAttr(subs[1], "index") != "3" {
					t.Fatalf("%s is missing embedded track 3: %q", stage, subs)
				}
				sel := selectedTag(subs)
				if sel == "" || streamAttr(sel, "languageCode") != "eng" || streamAttr(sel, "index") != "2" {
					t.Fatalf("%s did not select Always-on English track 2: selected=%q all=%q", stage, sel, subs)
				}
			}

			// 1. Detail browse before Play must not trigger a foreground play search.
			browse := f.get(t, "/library/metadata/"+ep1Key+"?includeRelated=1&includeExtras=1", client.headers...)
			if browse.Code != http.StatusOK {
				t.Fatalf("detail browse %d: %s", browse.Code, browse.Body.String())
			}
			if idx.playSearches.Load() != 0 {
				t.Fatalf("detail browse ran foreground play search (%d)", idx.playSearches.Load())
			}

			// 2. Pressing Play creates a continuous PlayQueue: POST /playQueues must
			// probe before answering and return both embedded SubRip tracks with
			// the Always-on English track selected="1".
			ep1URI := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + ep1Key)
			queuePath := "/playQueues?type=video&continuous=1&uri=" + ep1URI
			metadataPath := "/library/metadata/" + ep1Key
			var pq, meta1 *httptest.ResponseRecorder
			if pick == nil {
				pq = f.request(t, http.MethodPost, queuePath, headerMap(client.headers...))
			} else {
				started := time.Now()
				queueDone := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					queueDone <- f.request(t, http.MethodPost, queuePath, headerMap(client.headers...))
				}()
				select {
				case <-pick.ready:
				case early := <-queueDone:
					t.Fatalf("play queue returned before the Auto pick was ready: %d %s", early.Code, early.Body)
				}

				// Keep the pick blocked until metadata reaches the join-only probe.
				metaDone := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					metaDone <- f.get(t, metadataPath, client.headers...)
				}()
				select {
				case deadline := <-observer.joining:
					close(pick.release)
					if deadline.Before(started.Add(core.SelectedSourcePreparationTimeout)) {
						t.Errorf("metadata loses the selected probe before it finishes: budget %v, want at least %v", deadline.Sub(started), core.SelectedSourcePreparationTimeout)
					}
					meta1 = <-metaDone
					pq = <-queueDone
				case early := <-metaDone:
					close(pick.release)
					<-queueDone
					t.Fatalf("metadata returned without joining the queue's Auto pick: %d %s", early.Code, early.Body)
				}
			}
			if pq.Code != http.StatusOK {
				t.Fatalf("POST /playQueues %d: %s", pq.Code, pq.Body.String())
			}
			checkEmbeddedSubs("POST /playQueues", pq.Body.String())

			searchesAfterPQ := idx.playSearches.Load()
			probesAfterPQ := probes.Load()

			// 3. Follow-up GET /library/metadata and direct-play file.mkv adopt the
			// same warm flight without re-probing.
			if meta1 == nil {
				meta1 = f.get(t, metadataPath, client.headers...)
			}
			if meta1.Code != http.StatusOK {
				t.Fatalf("GET /library/metadata ep1 %d: %s", meta1.Code, meta1.Body.String())
			}
			checkEmbeddedSubs("GET /library/metadata ep1", meta1.Body.String())
			if pick != nil {
				checkShieldAuto("POST /playQueues", pq.Body.String())
				checkShieldAuto("GET /library/metadata ep1", meta1.Body.String())
			}

			partHeaders := headerMap(client.headers...)
			partHeaders["Range"] = "bytes=0-15"
			part := f.request(t, http.MethodGet, "/library/parts/"+ep1Key+"/0/file.mkv", partHeaders)
			if part.Code != http.StatusPartialContent && part.Code != http.StatusOK {
				t.Fatalf("GET /library/parts ep1 %d: %s", part.Code, part.Body.String())
			}
			if idx.playSearches.Load() != searchesAfterPQ || probes.Load() != probesAfterPQ {
				t.Fatalf("direct play ep1 repeated work instead of adopting warm flight: searches %d->%d probes %d->%d",
					searchesAfterPQ, idx.playSearches.Load(), probesAfterPQ, probes.Load())
			}

			if pick != nil && pick.calls.Load() != 1 {
				t.Fatalf("queue, metadata, and direct play resolved episode 1 %d times, want 1", pick.calls.Load())
			}

			// 4. Advancing to S01E02 in the continuous PlayQueue via a lean
			// GET /library/metadata/S01E02 without a new POST /playQueues also
			// probes and selects the Always-on embedded English subtitle.
			clock.Store(fixedNow.Add(12 * time.Minute).UnixNano())
			meta2 := f.get(t, "/library/metadata/"+ep2Key, client.headers...)
			if meta2.Code != http.StatusOK {
				t.Fatalf("GET /library/metadata ep2 %d: %s", meta2.Code, meta2.Body.String())
			}
			checkEmbeddedSubs("GET /library/metadata ep2", meta2.Body.String())
		})
	}
}

type activePrepareHook struct {
	*playback.Manager
	checked chan struct{}
}

func (h *activePrepareHook) HasActivePrepare(u *core.User, key core.RatingKey, caps core.ClientCaps) bool {
	ok := h.Manager.HasActivePrepare(u, key, caps)
	if ok {
		select {
		case h.checked <- struct{}{}:
		default:
		}
	}
	return ok
}

// Regression for #758: if a direct-play client starts streaming /library/parts
// without a prior PlayQueue and reads /library/metadata while Prepare is still
// probing the file, the metadata read waits for that active Prepare flight and
// returns the real embedded subtitles with Always-on selection instead of
// falling back to an estimate.
func TestMetadataReadDuringActivePrepareJoinsProbedSubtitles(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Defaults(dir)
	cfg.Quality.Default = "lab2160"
	cfg.Quality.DefaultAway = ""
	cfg.Quality.Rules = nil
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "lab2160", MaxHeight: 2160}}

	const relSize = int64(4) << 30
	ep1Name := "Boundary.Bay.S01E01.2160p.WEB-DL.DDP5.1.H.265-GRP"
	idx := &bedrockLabIndexer{
		byEpisode: map[int]core.Release{
			1: {
				ID: "ep1-join", GUID: "ep1-join", Indexer: "stremio-usenet-addon",
				Name: ep1Name, Size: relSize, PubDate: fixedNow.Add(-24 * time.Hour),
				NZBURL: "offline", Info: releaseparse.Parse(ep1Name),
			},
		},
	}

	nowFn := func() time.Time { return fixedNow }
	f := newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return cfg })
		setDepsNow(d, nowFn)
		d.DisableEnrichment = true
		d.HomeCache = &testHomeCache{NoProviderWait: func(ctx context.Context) context.Context {
			return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
		}}
	})
	defer f.srv.Close()

	prefs := trackprefs.New(store.OpenTest(t))
	f.srv.setTrackPreferences(prefs)
	rules := trackprefs.Default()
	rules.SubtitleMode = "always"
	rules.SubtitleLanguages = []string{"en"}
	if err := prefs.PutRules(context.Background(), ownerUser.ID, rules); err != nil {
		t.Fatal(err)
	}

	rs := resolver.New(idx, nil, nil, cfg, resolver.Options{Now: nowFn})
	defer rs.Close()

	db, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	probeEntered := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	var probes atomic.Int32
	probedMKV := core.MediaInfo{
		Container: "mkv", Duration: bbE1.Runtime, BitrateKbps: 18000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, Default: true},
			{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Channels: 6, Default: true},
			{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"},
		},
	}
	mgr, err := playback.New(playback.Deps{
		Catalog:       f.catalog,
		State:         f.state,
		Resolver:      rs,
		Engine:        &shieldLocalEngine{size: relSize},
		Transcoder:    f.trans,
		SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
		DB:            db,
		NativeProbe: func(pctx context.Context, s core.MediaSource) (*core.MediaInfo, error) {
			probes.Add(1)
			select {
			case probeEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseProbe:
			case <-pctx.Done():
				return nil, pctx.Err()
			}
			info := core.CloneMediaInfo(probedMKV)
			info.Size = s.Size()
			return &info, nil
		},
	}, cfg, playback.Options{
		SessionSurface: func(surface string) string {
			if surface == "plex" {
				return ""
			}
			return surface
		},
		DataDir: dir,
		Now:     nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	hook := &activePrepareHook{Manager: mgr, checked: make(chan struct{}, 1)}
	f.srv.setPlayback(hook)
	f.srv.setVariants(rs)

	headers := []string{
		"X-Plex-Product", "Plex for Linux",
		"X-Plex-Platform", "Linux",
		"X-Plex-Device", "Linux",
		"X-Plex-Client-Identifier", "plex-linux-join-758",
		"X-Plex-Session-Identifier", "sess-linux-join-758",
	}
	ep1Key := bbE1.Key.String()

	partDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		h := headerMap(headers...)
		h["Range"] = "bytes=0-15"
		partDone <- f.request(t, http.MethodGet, "/library/parts/"+ep1Key+"/0/file.mkv", h)
	}()
	<-probeEntered

	metaDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		metaDone <- f.get(t, "/library/metadata/"+ep1Key, headers...)
	}()
	select {
	case <-hook.checked:
	case <-time.After(4 * time.Second):
		close(releaseProbe)
		t.Fatal("metadata read did not check active Prepare flight")
	}
	close(releaseProbe)

	partRec := <-partDone
	if partRec.Code != http.StatusPartialContent && partRec.Code != http.StatusOK {
		t.Fatalf("GET /library/parts %d: %s", partRec.Code, partRec.Body.String())
	}
	metaRec := <-metaDone
	if metaRec.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata %d: %s", metaRec.Code, metaRec.Body.String())
	}
	subs := subtitleTags(metaRec.Body.String())
	if len(subs) != 1 {
		t.Fatalf("metadata during active Prepare returned %d subtitle tracks, want 1:\n%s", len(subs), metaRec.Body.String())
	}
	if sel := selectedTag(subs); sel == "" || streamAttr(sel, "languageCode") != "eng" {
		t.Fatalf("metadata during active Prepare did not select Always-on English track: %q", subs)
	}
	if idx.playSearches.Load() != 1 || probes.Load() != 1 {
		t.Fatalf("active Prepare join repeated work: searches=%d probes=%d, want 1/1", idx.playSearches.Load(), probes.Load())
	}
}

// Pair the probe with the actual Auto release as playback.Manager does.
// A probe without a release ID cannot safely replace a concrete menu row.
type coldAndroidAutoPlayback struct{ *shieldMetadataPlayback }

func (p *coldAndroidAutoPlayback) WarmProbeRelease(*core.User, core.ClientCaps, core.RatingKey) (core.MediaInfo, string, bool) {
	return p.facts, "lead", p.ready
}

type fireTVHeaderPlayback struct{ *coldAndroidAutoPlayback }

func (p *fireTVHeaderPlayback) ProbePlexPlayHeaders(ctx context.Context, u *core.User, k core.RatingKey, caps core.ClientCaps, _ string, _ bool) error {
	return p.ProbeMetadata(ctx, u, k, caps)
}

func TestAndroidColdAudioStaysOutOfFirstPlayPicker(t *testing.T) {
	for _, tc := range []struct{ product, language string }{
		{"Plex for Android (TV)", ""},
		{"Plex for Android (Mobile)", ""},
		{"Plex for Android (Mobile)", "en"},
		{"Plex for Android (Mobile)", "und"},
		{"Plex for Amazon FireTV", ""},
	} {
		t.Run(strings.TrimSpace(tc.product+" "+tc.language), func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			product := tc.product
			estimate := issue624PlaceholderInfo()
			estimate.Streams[1].Language = tc.language
			pb := &shieldMetadataPlayback{Playback: f.playback, facts: estimate, err: core.ErrPrepareSlow}
			cold := &coldAndroidAutoPlayback{pb}
			if product == "Plex for Amazon FireTV" {
				f.srv.setPlayback(&fireTVHeaderPlayback{cold})
			} else {
				f.srv.setPlayback(cold)
			}
			f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
				fightClub.Key: {{ID: core.KindAutoVersionID, Auto: true, Release: core.Release{ID: "lead", Name: "Fjord.Harbor.1080p.H264"}, Info: estimate}},
			}})
			headers := map[string]string{"Accept": "application/json", "X-Plex-Product": product, "X-Plex-Platform": "Android", "X-Plex-Client-Identifier": "cold-player"}
			path := "/library/metadata/" + fightClub.Key.String()
			read := func(method, target string) map[string]any {
				t.Helper()
				r := f.request(t, method, target, headers)
				if r.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", target, r.Code, r.Body.String())
				}
				return decodeSectionItemsRaw(t, r.Body.Bytes())[fightClub.Key.String()]
			}
			_, part := firstRawMediaAndPart(t, read(http.MethodGet, path))
			streams, _ := part["Stream"].([]any)
			if tc.language == "en" {
				if len(streams) != 2 || streams[1].(map[string]any)["languageCode"] != "eng" {
					t.Fatalf("mapped detail lost its release language: %+v", streams)
				}
			} else if len(streams) != 2 || streams[1].(map[string]any)["displayTitle"] != "Auto" || streams[1].(map[string]any)["languageCode"] != nil {
				t.Fatalf("cold detail claimed a track: %+v", streams)
			}
			uri := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
			for _, item := range []map[string]any{read(http.MethodPost, "/playQueues?type=video&uri="+uri), read(http.MethodGet, path)} {
				_, part := firstRawMediaAndPart(t, item)
				rows, _ := part["Stream"].([]any)
				for _, row := range rows {
					if row.(map[string]any)["streamType"] == float64(2) {
						t.Fatalf("estimated audio in player picker: %+v", row)
					}
				}
			}
			pb.facts = core.CloneMediaInfo(postPlayProbe)
			pb.facts.Streams[1].Language = "jpn"
			pb.ready = true
			pb.err = nil
			if video, audio, subs := trackFacts(t, read(http.MethodGet, path)); video != "h264" || audio != "jpn" || subs != 1 {
				t.Fatalf("completed read: %q %q %d", video, audio, subs)
			}
		})
	}
}
