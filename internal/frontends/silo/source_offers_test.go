package silo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
)

type testSourceOffers struct {
	issue   func(frontend.VersionScope, []frontend.SourceOfferTarget) ([]frontend.SourceOffer, error)
	resolve func(frontend.VersionScope, string) (frontend.SourceOffer, error)
}

func (s testSourceOffers) Issue(ctx context.Context, scope frontend.VersionScope, target frontend.SourceOfferTarget) (frontend.SourceOffer, error) {
	all, err := s.IssueBatch(ctx, scope, []frontend.SourceOfferTarget{target})
	if err != nil {
		return frontend.SourceOffer{}, err
	}
	return all[0], nil
}
func (s testSourceOffers) IssueBatch(_ context.Context, scope frontend.VersionScope, targets []frontend.SourceOfferTarget) ([]frontend.SourceOffer, error) {
	if s.issue != nil {
		return s.issue(scope, targets)
	}
	out := make([]frontend.SourceOffer, len(targets))
	for n, target := range targets {
		out[n] = frontend.SourceOffer{ID: strconv.FormatInt(101+int64(n), 10), Target: target, ExpiresAt: time.Now().Add(time.Minute)}
	}
	return out, nil
}
func (s testSourceOffers) Resolve(_ context.Context, scope frontend.VersionScope, id string) (frontend.SourceOffer, error) {
	if s.resolve != nil {
		return s.resolve(scope, id)
	}
	if id != "101" {
		return frontend.SourceOffer{}, frontend.ErrSourceGone
	}
	return frontend.SourceOffer{ID: id, Target: frontend.SourceOfferTarget{Item: 1000000000000001, VersionHandle: "handle"}}, nil
}
func (testSourceOffers) Revoke(context.Context, frontend.VersionScope, string) error { return nil }
func (h testVersionHandles) IssueBatch(ctx context.Context, scope frontend.VersionScope, key frontend.RatingKey, releases []string) (map[string]string, error) {
	out := map[string]string{}
	for _, release := range releases {
		handle, err := h.Issue(ctx, scope, key, release)
		if err != nil {
			return nil, err
		}
		out[release] = handle
	}
	return out, nil
}

type embeddedDetailSessions = frontend.Sessions

type testDetailSessions struct {
	embeddedDetailSessions
	detail func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error)
	match  func(context.Context, frontend.VersionScope, string, string) error
}

func (s testDetailSessions) DetailPlan(ctx context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
	return s.detail(ctx, req)
}
func (testDetailSessions) ResolveDetailSource(context.Context, frontend.VersionScope, string) (frontend.DetailSourceTarget, error) {
	return frontend.DetailSourceTarget{}, errors.New("not used")
}
func (s testDetailSessions) MatchDetailSession(ctx context.Context, scope frontend.VersionScope, handle, id string) error {
	if s.match != nil {
		return s.match(ctx, scope, handle, id)
	}
	return nil
}

func TestDetailSourceOfferFlowsThroughPlaybackAndSessionCheck(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	key := frontend.RatingKey(1000000000000001)
	detailCalls, plans, streams, stops, matches := 0, 0, 0, 0, 0
	var target frontend.SourceOfferTarget
	revoked, mismatch := false, false
	media := frontend.MediaInfo{Container: "mp4", Duration: time.Minute, Size: 123, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}}
	sessions := testDetailSessions{embeddedDetailSessions: frontendtest.Sessions{
		PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
			plans++
			if req.DetailSource != "detail" || req.ExpectedSourceETag != "generation" || req.Version != "" || req.Item != key || req.Intent.Estimate {
				t.Fatalf("wrong planned source %+v", req)
			}
			return frontend.PlayPlan{ID: "plan", ETag: "generation", Media: media, Decision: frontend.Decision{Kind: "directplay"}}, nil
		},
		OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "session"}, nil
		},
		StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
			streams++
			return "/sessions/media/session/grant/file", nil
		},
		StopFunc: func(context.Context, frontend.SessionAccess, string) error { stops++; return nil },
	}, detail: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		detailCalls++
		if req.Intent.Estimate || req.Item != key || req.Device.ID != "tv" {
			t.Fatal(req)
		}
		return frontend.PlayPlan{Media: media, DetailSource: "detail", ETag: "generation"}, nil
	}, match: func(_ context.Context, scope frontend.VersionScope, handle, id string) error {
		matches++
		if scope.Viewer != viewer || scope.Device.ID != "tv" || handle != "detail" || id != "session" {
			t.Fatal("wrong match scope")
		}
		if mismatch {
			return frontend.ErrSourceGone
		}
		return nil
	}}
	offers := testSourceOffers{issue: func(scope frontend.VersionScope, targets []frontend.SourceOfferTarget) ([]frontend.SourceOffer, error) {
		if len(targets) != 1 || scope.Viewer != viewer || scope.Device.ID != "tv" {
			t.Fatal(targets)
		}
		target = targets[0]
		return []frontend.SourceOffer{{ID: "101", Target: target}}, nil
	}, resolve: func(scope frontend.VersionScope, id string) (frontend.SourceOffer, error) {
		if revoked || id != "101" {
			return frontend.SourceOffer{}, frontend.ErrSourceGone
		}
		return frontend.SourceOffer{ID: id, Target: target}, nil
	}}
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Released: time.Unix(10000, 0)}}, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer), Experience: exp, Sessions: sessions, SourceOffers: offers, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	w := call("GET", "/api/v2/catalog/items/"+ids.RatingKeyGUID(key), "")
	var body map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("detail %d %s", w.Code, w.Body.String())
	}
	versions := body["versions"].([]any)
	if len(versions) != 0 || detailCalls != 0 {
		t.Fatalf("browse planned a source: %s calls=%d", w.Body.String(), detailCalls)
	}
	target = frontend.SourceOfferTarget{Item: key, DetailSource: "detail", ETag: "generation"}
	start := `{"protocol_version":3,"file_id":"101","profile_id":"7","installation_id":"` + inst.(*instance).installationID() + `","playback_attempt_id":"attempt"}`
	w = call("POST", "/api/v2/playback/start", start)
	if w.Code != 201 || detailCalls != 0 || plans != 1 || streams != 1 || matches != 2 {
		t.Fatalf("play %d %s counts=%d/%d/%d/%d", w.Code, w.Body.String(), detailCalls, plans, streams, matches)
	}
	mismatch = true
	w = call("POST", "/api/v2/playback/start", start)
	if w.Code != 503 || streams != 1 || stops != 1 {
		t.Fatalf("mismatch streamed %d %s", w.Code, w.Body.String())
	}
	revoked = true
	w = call("POST", "/api/v2/playback/start", start)
	if w.Code != 503 || plans != 2 || streams != 1 {
		t.Fatalf("revoked offer %d %s", w.Code, w.Body.String())
	}
}

func TestEstimatedVersionsShowKnownReleaseFacts(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	key := frontend.RatingKey(1000000000000001)
	media := frontend.MediaInfo{Estimated: true, Container: "mp4", Size: 123456, Duration: time.Hour, BitrateKbps: 9000, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Height: 1080}}}
	release := frontend.Release{
		ID: "release", Name: "Example.1080p.mkv", Size: 6 << 30, Indexer: "private-indexer",
		Info: frontend.ReleaseInfo{Height: 1080, AudioCodec: "eac3", Channels: "5.1"},
	}
	display := quality.VariantDisplay(frontend.ReleaseVariant{Release: release, Info: media}, true)
	slot := frontend.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUiLCJvIjoxfQ"
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie"}, Versions: []frontend.Version{{ID: "cut", Media: media}, {ID: slot, ReleaseID: release.ID, Media: media, Display: display}}}, nil
	}}
	calls := 0
	sessions := frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
		calls++
		return frontend.PlayPlan{}, nil
	}}
	offers := testSourceOffers{issue: func(scope frontend.VersionScope, targets []frontend.SourceOfferTarget) ([]frontend.SourceOffer, error) {
		if len(targets) != 2 || targets[0].ListedRelease != "" || targets[1].ListedRelease != release.ID {
			t.Fatalf("version rows issued the wrong targets: %+v", targets)
		}
		return (testSourceOffers{}).IssueBatch(context.Background(), scope, targets)
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp, Sessions: sessions, VersionHandles: testVersionHandles{}, SourceOffers: offers, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	keyGUID := ids.RatingKeyGUID(key)
	for _, path := range []string{"/api/v2/catalog/items/" + keyGUID, "/api/v2/catalog/items/" + keyGUID + "/versions", "/api/v2/watch/" + keyGUID} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 || calls != 0 {
			t.Fatalf("%s: %d %s, plan calls=%d", path, w.Code, w.Body.String(), calls)
		}
		var payload struct {
			Versions []struct {
				FileID      string `json:"file_id"`
				Size        int64  `json:"file_size"`
				Resolution  string `json:"resolution"`
				Audio       string `json:"codec_audio"`
				Label       string `json:"quality_label"`
				ReleaseName string `json:"release_name"`
				FileName    string `json:"file_name"`
			} `json:"versions"`
			Items json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Items != nil {
			if err := json.Unmarshal(payload.Items, &payload.Versions); err != nil {
				t.Fatal(err)
			}
		}
		if len(payload.Versions) != 2 {
			t.Fatalf("%s: versions = %+v", path, payload.Versions)
		}
		unknown, known := payload.Versions[0], payload.Versions[1]
		if unknown.FileID != "101" || unknown.Size != 0 || unknown.Resolution != "" || unknown.FileName != "" {
			t.Errorf("%s: estimated media published as known: %+v", path, unknown)
		}
		if known.FileID != "102" || known.Size != 6<<30 || known.Resolution != "1080p" || known.Audio != "eac3" ||
			known.Label != "1080p · DD+ 5.1 · 6.0 GB" || known.ReleaseName != release.Name || known.FileName != "Untitled - 1080p.mp4" {
			t.Errorf("%s: missing version facts: %+v", path, known)
		}
		for _, absent := range []string{`"video_tracks"`, `"audio_tracks"`, `"playback_variants"`, release.Indexer} {
			if strings.Contains(w.Body.String(), absent) {
				t.Errorf("%s: unexpected %q in %s", path, absent, w.Body.String())
			}
		}
	}
}

func TestSourceOffersMarkOnlyUnresolvedAutoSlotAsLogicalAuto(t *testing.T) {
	key := frontend.MovieKey(1)
	slot := frontend.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUiLCJvIjoxfQ"
	versions := []frontend.Version{
		// Populated Auto slot: the displayed row is bound to its concrete
		// representative, so an explicit direct-play pick must stay valid.
		{ID: frontend.KindAutoVersionID, ReleaseID: "rel-a", Representative: "rel-a", Media: frontend.MediaInfo{Estimated: true}},
		// Unresolved logical Auto slot has no concrete release to bind.
		{ID: frontend.KindAutoVersionID, Media: frontend.MediaInfo{Estimated: true}},
		// Explicit slot selectors are never logical Auto offers.
		{ID: slot, ReleaseID: "rel-b", Representative: "rel-b", Media: frontend.MediaInfo{Estimated: true}},
	}
	i := &instance{host: frontend.Host{
		VersionHandles: testVersionHandles{},
		SourceOffers:   testSourceOffers{},
	}}
	_, offers, err := i.issueListedSourceOffers(
		httptest.NewRequest("GET", "/api/v2/catalog/items/"+ids.RatingKeyGUID(key), nil),
		frontend.VersionScope{Viewer: &frontend.Viewer{ID: 7}, Device: frontend.Device{ID: "tv"}},
		key,
		versions)
	if err != nil || len(offers) != 3 {
		t.Fatalf("offers: %d %+v err=%v", len(offers), offers, err)
	}
	if offers[0].Target.LogicalAuto || offers[0].Target.ListedRelease != "rel-a" {
		t.Fatalf("populated Auto target: %+v", offers[0].Target)
	}
	if !offers[1].Target.LogicalAuto || offers[1].Target.ListedRelease != "" {
		t.Fatalf("unresolved Auto target: %+v", offers[1].Target)
	}
	if offers[2].Target.LogicalAuto || offers[2].Target.ListedRelease != "rel-b" {
		t.Fatalf("concrete explicit target: %+v", offers[2].Target)
	}
}

type siloDetailSubtitleCatalog struct {
	frontend.SubtitleCatalog
	project func(frontend.SourceTrackRequest)
}

func (s siloDetailSubtitleCatalog) ProjectSourceTracks(_ context.Context, req frontend.SourceTrackRequest) frontend.MediaInfo {
	s.project(req)
	return req.Media
}

func TestVersionsRouteProbesOneSource(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	key := frontend.RatingKey(1000000000000001)
	calls, prepared := 0, 0
	known, progressive := true, false
	media := frontend.MediaInfo{Container: "mp4", Duration: time.Minute, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Height: 1080, Width: 1920, ProbedInterlaced: &progressive, DolbyVisionConfigurationPresent: &known, DolbyVisionBLCompatibilityIDPresent: &known, ColorTransfer: "bt709", HDR10Plus: &progressive}, {Type: "audio", Codec: "aac", Language: "eng", Channels: 2, Default: true}}}
	sessions := testDetailSessions{embeddedDetailSessions: frontendtest.Sessions{}, detail: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		calls++
		if req.Intent.Estimate || req.Item != key {
			t.Fatal(req)
		}
		return frontend.PlayPlan{Media: media, DetailSource: "detail", ETag: "generation", ReleaseID: "release", ReleaseName: "Film.2026.1080p"}, nil
	}}
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Title: "Film"}}, nil
	}}
	subtitles := siloDetailSubtitleCatalog{project: func(req frontend.SourceTrackRequest) {
		prepared++
		if req.Title == nil || req.Title.Key != key || req.Access.Viewer != viewer || req.Access.Device.ID != "tv" ||
			req.Access.Protocol != "silo" || req.Media.Video() == nil || req.ReleaseID != "release" ||
			req.ReleaseName != "Film.2026.1080p" || req.SourceRevision != "generation" ||
			!req.RequestedAt.IsZero() || !req.SourceOpenedAt.IsZero() || !req.BackgroundUntil.IsZero() {
			t.Fatalf("detail must prepare the authorized offer without waiting: %+v", req)
		}
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity: testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return viewer, nil
		}}, viewer), Experience: exp, Sessions: sessions,
		SourceOffers: testSourceOffers{}, Capabilities: frontendtest.Capabilities{}, Subtitles: subtitles,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	item := call("/api/v2/catalog/items/" + ids.RatingKeyGUID(key))
	if item.Code != 200 || calls != 0 || prepared != 0 || !strings.Contains(item.Body.String(), `"versions":[]`) {
		t.Fatalf("item browse probed: %d calls=%d %s", item.Code, calls, item.Body.String())
	}
	versions := call("/api/v2/catalog/items/" + ids.RatingKeyGUID(key) + "/versions")
	if versions.Code != 200 || calls != 1 || prepared != 1 || !strings.Contains(versions.Body.String(), `"file_id"`) || !strings.Contains(versions.Body.String(), `"interlaced":false`) || !strings.Contains(versions.Body.String(), `"audio_tracks"`) || strings.Contains(versions.Body.String(), `"file_name"`) {
		t.Fatalf("versions probe: %d calls=%d %s", versions.Code, calls, versions.Body.String())
	}
	watch := call("/api/v2/watch/" + ids.RatingKeyGUID(key))
	if watch.Code != 200 || calls != 2 || prepared != 2 || !strings.Contains(watch.Body.String(), `"file_id"`) || !strings.Contains(watch.Body.String(), `"audio_tracks"`) || !strings.Contains(watch.Body.String(), `"duration_seconds"`) || strings.Contains(watch.Body.String(), `"versions":[]`) {
		t.Fatalf("watch probe: %d calls=%d %s", watch.Code, calls, watch.Body.String())
	}
}

type pluginSiloEditions struct {
	variants func(context.Context, frontend.ResolveRequest, int) ([]frontend.ReleaseVariant, error)
}

func (e pluginSiloEditions) Editions(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey) ([]frontend.Version, error) {
	return nil, nil
}

func (e pluginSiloEditions) Variants(ctx context.Context, req frontend.ResolveRequest, max int) ([]frontend.ReleaseVariant, error) {
	return e.variants(ctx, req, max)
}

func (e pluginSiloEditions) Available(context.Context, frontend.RatingKey) (bool, bool) {
	return false, false
}

func (e pluginSiloEditions) RefillSearchCache(*frontend.Title) <-chan struct{} {
	return nil
}

func TestPluginItemVersionsWatchAndPlayback(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	key := core.PluginKey(9001)
	var variantCalls int
	var lastLocal bool
	var lastPurpose string
	var issuedTargets []frontend.SourceOfferTarget
	media1080 := frontend.MediaInfo{
		Container: "mp4",
		Duration:  90 * time.Minute,
		Streams: []frontend.StreamInfo{
			{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Type: "audio", Codec: "aac", Language: "eng", Channels: 2, Default: true},
		},
	}
	editions := pluginSiloEditions{
		variants: func(ctx context.Context, req frontend.ResolveRequest, _ int) ([]frontend.ReleaseVariant, error) {
			variantCalls++
			lastLocal = core.LocalResponse(ctx)
			lastPurpose = core.IndexerPurpose(ctx)
			if req.Title == nil || req.Title.Key != key {
				t.Fatalf("unexpected ResolveRequest title: %+v", req.Title)
			}
			return []frontend.ReleaseVariant{
				{ID: core.KindAutoVersionID, Label: "Auto · 1080p", Auto: true, Info: media1080},
				{ID: "src-1080", Label: "1080p Feed", Release: frontend.Release{ID: "src-1080"}, Info: media1080},
				{ID: "src-1080", Label: "Duplicate 1080p Feed", Release: frontend.Release{ID: "src-1080"}, Info: media1080},
			}, nil
		},
	}
	var detailPlanCalls int
	var plannedReq frontend.PlanRequest
	dec := frontend.Decision{Kind: frontend.DecisionDirectPlay, VideoCopy: true, AudioCopy: true, Container: "mp4"}
	sess := frontend.Session{
		ID: "silo-plugin-sess", Item: key, Device: frontend.Device{ID: "tv"},
		Media: &media1080,
	}
	sessions := testDetailSessions{
		embeddedDetailSessions: frontendtest.Sessions{
			PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
				plannedReq = req
				return frontend.PlayPlan{ID: "plan-1", Media: media1080, Decision: dec, DirectPlay: true}, nil
			},
			OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
				return sess, nil
			},
			StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
				return "/sessions/media/" + sess.ID + "/scoped/direct", nil
			},
		},
		detail: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			detailPlanCalls++
			return frontend.PlayPlan{}, errors.New("plugin key must not call DetailPlan")
		},
	}
	offeredByID := map[string]frontend.SourceOffer{}
	offers := testSourceOffers{
		issue: func(_ frontend.VersionScope, targets []frontend.SourceOfferTarget) ([]frontend.SourceOffer, error) {
			issuedTargets = append([]frontend.SourceOfferTarget(nil), targets...)
			out := make([]frontend.SourceOffer, len(targets))
			for idx, target := range targets {
				id := strconv.Itoa(500 + idx)
				out[idx] = frontend.SourceOffer{ID: id, Target: target}
				offeredByID[id] = out[idx]
			}
			return out, nil
		},
		resolve: func(_ frontend.VersionScope, id string) (frontend.SourceOffer, error) {
			if o, ok := offeredByID[id]; ok {
				return o, nil
			}
			return frontend.SourceOffer{}, frontend.ErrSourceGone
		},
	}
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Title: "Championship Final"}}, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:       testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer),
		Experience:     exp,
		Editions:       editions,
		Sessions:       sessions,
		VersionHandles: testVersionHandles{},
		SourceOffers:   offers,
		Capabilities:   frontendtest.Capabilities{},
		IDs:            ids.Codecs{Allocator: fileIDs{}},
	})
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}

	// 1. Item browse MUST NOT call Editions.Variants or DetailPlan.
	browse := call("GET", "/api/v2/catalog/items/"+ids.RatingKeyGUID(key), "")
	if browse.Code != 200 || variantCalls != 0 || detailPlanCalls != 0 || !strings.Contains(browse.Body.String(), `"versions":[]`) {
		t.Fatalf("item browse resolved plugin versions: code=%d variantCalls=%d detailCalls=%d body=%s", browse.Code, variantCalls, detailPlanCalls, browse.Body.String())
	}

	// 2. /versions resolves the plugin version menu with !LocalResponse and Playback purpose,
	//    deduplicates variant IDs, and issues VersionHandle offers (never DetailSource).
	versionsRes := call("GET", "/api/v2/catalog/items/"+ids.RatingKeyGUID(key)+"/versions", "")
	if versionsRes.Code != 200 || variantCalls != 1 || detailPlanCalls != 0 {
		t.Fatalf("/versions failed: code=%d variantCalls=%d detailCalls=%d body=%s", versionsRes.Code, variantCalls, detailPlanCalls, versionsRes.Body.String())
	}
	if lastLocal {
		t.Fatalf("pluginVersions passed LocalResponse=true; cold plugin items would return empty")
	}
	if lastPurpose != core.IndexerPurposePlayback {
		t.Fatalf("pluginVersions IndexerPurpose = %q, want %q", lastPurpose, core.IndexerPurposePlayback)
	}
	if len(issuedTargets) != 2 {
		t.Fatalf("issuedTargets = %+v, want 2 deduplicated version-handle targets", issuedTargets)
	}
	for _, tgt := range issuedTargets {
		if tgt.Item != key || tgt.VersionHandle == "" || tgt.DetailSource != "" {
			t.Fatalf("unexpected target %+v, want VersionHandle only", tgt)
		}
	}

	// 3. /watch returns those file_ids and POST /api/v2/playback/start plans via VersionHandle.
	watchRes := call("GET", "/api/v2/watch/"+ids.RatingKeyGUID(key), "")
	if watchRes.Code != 200 || variantCalls != 2 || detailPlanCalls != 0 {
		t.Fatalf("/watch failed: code=%d variantCalls=%d detailCalls=%d body=%s", watchRes.Code, variantCalls, detailPlanCalls, watchRes.Body.String())
	}
	var watchBody struct {
		Versions []struct {
			FileID string `json:"file_id"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(watchRes.Body.Bytes(), &watchBody); err != nil {
		t.Fatalf("decode /watch: %v", err)
	}
	if len(watchBody.Versions) != 2 {
		t.Fatalf("/watch versions = %+v, want 2", watchBody.Versions)
	}
	startBody := `{"protocol_version":3,"file_id":"` + watchBody.Versions[1].FileID + `","profile_id":"7","installation_id":"` + inst.(*instance).installationID() + `","playback_attempt_id":"att-1","client_capabilities":{"codecs_video":["h264"]}}`
	startRes := call("POST", "/api/v2/playback/start", startBody)
	if startRes.Code != 201 {
		t.Fatalf("POST /api/v2/playback/start status=%d body=%s", startRes.Code, startRes.Body.String())
	}
	if plannedReq.Item != key || !plannedReq.Intent.ExactVersion || plannedReq.Version != issuedTargets[1].VersionHandle || plannedReq.DetailSource != "" {
		t.Fatalf("Plan req = %+v, want Item=%v ExactVersion=true Version=%q DetailSource=\"\"", plannedReq, key, issuedTargets[1].VersionHandle)
	}
}

type overrideEditions struct{ batchEditions }

func (overrideEditions) SourceOverrideID(frontend.ResolveRequest) string { return "imported-source" }

func TestSourceOverrideRoutesSiloAutoThroughResolver(t *testing.T) {
	key := frontend.MovieKey(1)
	i := &instance{host: frontend.Host{
		Editions: overrideEditions{},
		VersionHandles: testVersionHandles{issue: func(_ frontend.VersionScope, item frontend.RatingKey, release string) (string, error) {
			if item != key || release != frontend.KindAutoVersionID {
				t.Fatalf("offered %s for %s instead of Auto", release, item)
			}
			return "auto-handle", nil
		}},
		SourceOffers: testSourceOffers{},
	}}
	versions, offers, err := i.sourceVersions(httptest.NewRequest("GET", "/api/v2/watch/movie", nil), frontend.VersionScope{}, frontend.ItemDetail{
		Title:    frontend.Title{Key: key, Type: frontend.TypeMovie},
		Versions: []frontend.Version{{ID: "alternative", Media: frontend.MediaInfo{Size: 1 << 30}}},
	})
	if err != nil || len(versions) != 1 || versions[0].ID != frontend.KindAutoVersionID || len(offers) != 1 || offers[0].Target.VersionHandle != "auto-handle" {
		t.Fatalf("unexpected override offer: %+v %+v %v", versions, offers, err)
	}
}

func TestSourceOverrideKeepsLiveVersionsList(t *testing.T) {
	key := frontend.MovieKey(1)
	i := &instance{host: frontend.Host{
		Editions: overrideEditions{},
		VersionHandles: testVersionHandles{issue: func(_ frontend.VersionScope, item frontend.RatingKey, release string) (string, error) {
			if item != key || release != "alternative" {
				t.Fatalf("offered %s for %s instead of alternative", release, item)
			}
			return "alt-handle", nil
		}},
		SourceOffers: testSourceOffers{},
	}}
	versions, offers, err := i.sourceVersions(httptest.NewRequest("GET", "/api/v2/catalog/items/1/versions?live=1", nil), frontend.VersionScope{}, frontend.ItemDetail{
		Title:    frontend.Title{Key: key, Type: frontend.TypeMovie},
		Versions: []frontend.Version{{ID: "alternative", Media: frontend.MediaInfo{Size: 1 << 30}}},
	})
	if err != nil || len(versions) != 1 || versions[0].ID != "alternative" || len(offers) != 1 || offers[0].Target.VersionHandle != "alt-handle" {
		t.Fatalf("unexpected live versions offer: %+v %+v %v", versions, offers, err)
	}
}
