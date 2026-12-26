package vela

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type versionsEditionsFake struct {
	mu           sync.Mutex
	slots        []frontend.ReleaseVariant
	choice       *frontend.ViewerChoiceSummary
	searches     int
	clearCalls   int
	lastCleared  string
	slotRequests int
	awaitPicker  bool
}

func (f *versionsEditionsFake) Editions(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey) ([]frontend.Version, error) {
	return nil, nil
}
func (f *versionsEditionsFake) RefillSearchCache(*frontend.Title) <-chan struct{} {
	f.mu.Lock()
	f.searches++
	f.mu.Unlock()
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (f *versionsEditionsFake) Available(context.Context, frontend.RatingKey) (bool, bool) {
	return true, true
}

func (f *versionsEditionsFake) Variants(ctx context.Context, req frontend.ResolveRequest, max int) ([]frontend.ReleaseVariant, error) {
	return f.VersionSlots(ctx, req, max, true)
}

func (f *versionsEditionsFake) VersionSlots(ctx context.Context, _ frontend.ResolveRequest, _ int, _ bool) ([]frontend.ReleaseVariant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slotRequests++
	if f.awaitPicker && frontend.LocalResponse(ctx) {
		return nil, nil
	}
	f.awaitPicker = false
	out := append([]frontend.ReleaseVariant(nil), f.slots...)
	if f.choice == nil {
		for i := range out {
			out[i].Remembered = false
		}
	}
	return out, nil
}

func (f *versionsEditionsFake) ViewerChoiceFor(_ context.Context, _ *frontend.Viewer, _ *frontend.Title) (*frontend.ViewerChoiceSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.choice == nil {
		return nil, nil
	}
	cp := *f.choice
	return &cp, nil
}

func (f *versionsEditionsFake) ClearViewerChoice(_ context.Context, _ *frontend.Viewer, _ *frontend.Title, scope string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clearCalls++
	f.lastCleared = scope
	if f.choice == nil {
		return false, nil
	}
	f.choice = nil
	return true, nil
}

type versionsHandlesFake struct {
	item   frontend.RatingKey
	toUUID map[string]string
}

func (h *versionsHandlesFake) Issue(_ context.Context, _ frontend.VersionScope, key frontend.RatingKey, sel string) (string, error) {
	if key != h.item {
		return "", frontend.ErrNotFound
	}
	if u, ok := h.toUUID[sel]; ok {
		return u, nil
	}
	return "", frontend.ErrNotFound
}

func (h *versionsHandlesFake) IssueBatch(ctx context.Context, scope frontend.VersionScope, key frontend.RatingKey, sels []string) (map[string]string, error) {
	out := make(map[string]string, len(sels))
	for _, s := range sels {
		u, err := h.Issue(ctx, scope, key, s)
		if err != nil {
			return nil, err
		}
		out[s] = u
	}
	return out, nil
}

func (h *versionsHandlesFake) Resolve(_ context.Context, _ frontend.VersionScope, handle string) (frontend.VersionTarget, error) {
	for sel, u := range h.toUUID {
		if u == handle {
			return frontend.VersionTarget{Item: h.item, Release: sel}, nil
		}
	}
	return frontend.VersionTarget{}, frontend.ErrNotFound
}

func (h *versionsHandlesFake) MatchSession(context.Context, frontend.VersionScope, string, string) error {
	return nil
}

type versionsSessionsFake struct {
	sessionFake
	mu             sync.Mutex
	planFunc       func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error)
	switchFunc     func(context.Context, frontend.SessionAccess, string, string, time.Duration) (frontend.PlayPlan, error)
	lastPlanReq    frontend.PlanRequest
	lastSwitchPos  time.Duration
	lastSwitchVer  string
	startStreamCnt int
}

func (s *versionsSessionsFake) Plan(ctx context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
	s.mu.Lock()
	s.lastPlanReq = req
	fn := s.planFunc
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return frontend.PlayPlan{
		ID:            "plan-1",
		Media:         frontend.MediaInfo{Container: "mkv", Duration: 2 * time.Hour, Streams: []frontend.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160}, {Index: 1, Type: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}}},
		Decision:      frontend.Decision{Kind: frontend.DecisionDirectPlay, AudioStream: 1, SubtitleStream: -1, Reason: "direct_play"},
		DirectPlay:    true,
		DirectStream:  true,
		HLS:           true,
		ETag:          "etag-1",
		VersionHandle: req.Version,
		ReleaseID:     "rel-dv-remux",
	}, nil
}

func (s *versionsSessionsFake) Open(_ context.Context, req frontend.OpenRequest) (frontend.Session, error) {
	return frontend.Session{ID: "sess-1", Item: frontend.MovieKey(603)}, nil
}

func (s *versionsSessionsFake) StartStream(ctx context.Context, a frontend.SessionAccess, id string, req frontend.StreamRequest) (string, error) {
	s.mu.Lock()
	s.startStreamCnt++
	fn := s.StartStreamFunc
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, a, id, req)
	}
	if req.Format == frontend.StreamHLS {
		return "/sessions/media/" + id + "/master.m3u8", nil
	}
	return "/sessions/media/" + id + "/file", nil
}

func (s *versionsSessionsFake) SwitchVersion(ctx context.Context, a frontend.SessionAccess, id, versionHandle string, pos time.Duration) (frontend.PlayPlan, error) {
	s.mu.Lock()
	s.lastSwitchVer = versionHandle
	s.lastSwitchPos = pos
	fn := s.switchFunc
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, a, id, versionHandle, pos)
	}
	return frontend.PlayPlan{
		ID:            id,
		Media:         frontend.MediaInfo{Container: "mp4", Duration: 2 * time.Hour, Streams: []frontend.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}, {Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}}},
		Decision:      frontend.Decision{Kind: frontend.DecisionDirectPlay, AudioStream: 1, SubtitleStream: -1, Reason: "direct_play"},
		DirectPlay:    true,
		DirectStream:  true,
		HLS:           true,
		ETag:          "etag-2",
		VersionHandle: versionHandle,
		ReleaseID:     "rel-1080p-webdl",
	}, nil
}

func openVelaTestReplayDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mountVersionsVela(t *testing.T, movieKey frontend.RatingKey, editions *versionsEditionsFake, handles *versionsHandlesFake, sess *versionsSessionsFake) http.Handler {
	t.Helper()
	db := openVelaTestReplayDB(t)
	titles := map[frontend.RatingKey]frontend.Title{
		movieKey:                  {Key: movieKey, Type: frontend.TypeMovie, Title: "The Matrix", Year: 1999},
		frontend.ShowKey(10):      {Key: frontend.ShowKey(10), Type: frontend.TypeShow, Title: "Severance"},
		frontend.SeasonKey(10, 1): {Key: frontend.SeasonKey(10, 1), Type: frontend.TypeSeason, Title: "Season 1"},
		frontend.EpisodeKey(10, 1, 2): {
			Key: frontend.EpisodeKey(10, 1, 2), ShowKey: frontend.ShowKey(10),
			Type: frontend.TypeEpisode, Title: "Half Loop", Season: 1, Episode: 2,
		},
	}
	exp := frontendtest.Experience{
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if title, ok := titles[req.Key]; ok {
				return frontend.ItemDetail{Title: title}, nil
			}
			return frontend.ItemDetail{}, frontend.ErrNotFound
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	host := frontend.Host{
		Identity:       identityFake{},
		Experience:     exp,
		Sessions:       sess,
		Editions:       editions,
		VersionHandles: handles,
		Capabilities:   frontendtest.Capabilities{},
	}
	inst, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	return inst.Handler()
}

func velaReq(method, path, body string) *http.Request {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("Authorization", "Bearer tok")
	r.Header.Set("X-Vela-Device-Id", "dev-1")
	return r
}

func TestVelaVersionsEndpointAndChoiceClearing(t *testing.T) {
	movieKey := frontend.MovieKey(603)
	movieGUID := ids.RatingKeyGUID(movieKey)
	showGUID := ids.RatingKeyGUID(frontend.ShowKey(10))
	seasonGUID := ids.RatingKeyGUID(frontend.SeasonKey(10, 1))

	hAuto := "11111111-1111-4111-8111-111111111111"
	hAlt := "22222222-2222-4222-8222-222222222222"
	editions := &versionsEditionsFake{
		choice: &frontend.ViewerChoiceSummary{Scope: "title", Label: "4K DV Remux"},
		slots: []frontend.ReleaseVariant{
			{
				ID: "slot:auto", Auto: true, Remembered: true, Availability: frontend.VersionInstant,
				Edition: "Director's Cut",
				Release: frontend.Release{
					ID: "rel-dv-remux", Size: 58 << 30,
					Name: "/mnt/media/The.Matrix.1999.2160p.REMUX.DV.TrueHD.7.1.Atmos-SECRETGRP.mkv", Protocol: "local",
					Info: frontend.ReleaseInfo{
						Height: 2160, Source: frontend.Source("remux"), VideoCodec: "hevc",
						DolbyVision: true, AudioCodec: "truehd", Atmos: true, Channels: "7.1", Group: "SECRETGRP",
					},
				},
				Info: frontend.MediaInfo{
					Estimated: false,
					Size:      58 << 30,
					Streams: []frontend.StreamInfo{
						{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 8},
						{Type: "audio", Codec: "truehd", Channels: 8, ChannelLayout: "7.1", Language: "eng", Default: true, Profile: "Dolby TrueHD + Dolby Atmos"},
						{Type: "audio", Codec: "ac3", Channels: 6, Language: "fre"},
					},
				},
			},
			{
				ID: "slot:alt1", Pinned: true, Availability: frontend.VersionCached,
				Release: frontend.Release{
					ID: "rel-1080p-webdl", Size: 7 << 30,
					Name:   "The.Matrix.1999.1080p.WEB-DL.DDP5.1.Atmos.H.264-OTHERGRP",
					NZBURL: "https://example.invalid/download?token=fixture-access-key",
					Info: frontend.ReleaseInfo{
						Height: 1080, Source: frontend.Source("webdl"), VideoCodec: "h264",
						AudioCodec: "eac3", Atmos: true, Channels: "5.1", Group: "OTHERGRP",
					},
				},
				Info: frontend.MediaInfo{Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080, Stereo3D: "TAB"}}},
			},
		},
	}
	handles := &versionsHandlesFake{item: movieKey, toUUID: map[string]string{"slot:auto": hAuto, "slot:alt1": hAlt}}
	handler := mountVersionsVela(t, movieKey, editions, handles, &versionsSessionsFake{})

	// 1. Capabilities advertises features.versions.available = true.
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/capabilities", ""))
	if w.Code != 200 {
		t.Fatalf("capabilities %d: %s", w.Code, w.Body.String())
	}
	var capResp struct {
		Features map[string]struct{ Available bool } `json:"features"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &capResp); err != nil {
		t.Fatal(err)
	}
	if !capResp.Features["versions"].Available {
		t.Fatalf("features.versions.available = false, want true")
	}

	// 2. GET /vela/v0/titles/{id}/versions returns clean human labels, probed audio,
	// remembered + pinned badges, and display names without access details.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+movieGUID+"/versions", ""))
	if w.Code != 200 {
		t.Fatalf("GET versions %d: %s", w.Code, w.Body.String())
	}
	rawBody := w.Body.String()
	for _, forbidden := range []string{"/mnt/media", "example.invalid", "fixture-access-key", "slot:auto", "rel-dv-remux", "SECRETGRP", "OTHERGRP", "The.Matrix.1999"} {
		if strings.Contains(rawBody, forbidden) {
			t.Error("versions response exposed internal source details")
		}
	}
	var listResp struct {
		TitleID           string  `json:"titleId"`
		SelectedVersionID *string `json:"selectedVersionId"`
		RememberedChoice  *struct {
			Scope  string `json:"scope"`
			Active bool   `json:"active"`
			Label  string `json:"label"`
		} `json:"rememberedChoice"`
		Versions []struct {
			ID           string            `json:"id"`
			Label        string            `json:"label"`
			ReleaseName  string            `json:"releaseName"`
			Recommended  bool              `json:"recommended"`
			Remembered   bool              `json:"remembered"`
			Pinned       bool              `json:"pinned"`
			Resolution   string            `json:"resolution"`
			DynamicRange string            `json:"dynamicRange"`
			VideoCodec   string            `json:"videoCodec"`
			Source       string            `json:"source"`
			Edition      string            `json:"edition"`
			SizeBytes    int64             `json:"sizeBytes"`
			Languages    []string          `json:"languages"`
			Availability string            `json:"availability"`
			Stereo3D     map[string]string `json:"stereo3d"`
			Audio        *struct {
				Codec    string `json:"codec"`
				Channels string `json:"channels"`
				Atmos    bool   `json:"atmos"`
			} `json:"audio"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.TitleID != movieGUID || listResp.SelectedVersionID == nil || *listResp.SelectedVersionID != hAuto {
		t.Fatalf("unexpected header fields: %+v", listResp)
	}
	if listResp.RememberedChoice == nil || listResp.RememberedChoice.Scope != "title" || !listResp.RememberedChoice.Active {
		t.Fatalf("rememberedChoice = %+v, want active title choice", listResp.RememberedChoice)
	}
	if len(listResp.Versions) != 2 {
		t.Fatalf("len(versions) = %d, want 2", len(listResp.Versions))
	}
	v0 := listResp.Versions[0]
	if v0.ID != hAuto || v0.Recommended || !v0.Remembered || v0.Resolution != "4K" || v0.DynamicRange != "dv" || v0.VideoCodec != "hevc" || v0.Source != "Remux" || v0.Edition != "Director's Cut" || v0.Availability != "instant" {
		t.Fatalf("v0 = %+v", v0)
	}
	if v0.Audio == nil || v0.Audio.Codec != "truehd" || v0.Audio.Channels != "7.1" || !v0.Audio.Atmos {
		t.Fatalf("v0.Audio = %+v", v0.Audio)
	}
	if len(v0.Languages) != 2 || v0.Languages[0] != "en" || v0.Languages[1] != "fr" {
		t.Fatalf("v0.Languages = %v, want [en fr]", v0.Languages)
	}
	if !strings.HasPrefix(v0.Label, "Auto · 4K Dolby Vision Remux") || !strings.Contains(v0.Label, "TrueHD Atmos 7.1") {
		t.Fatalf("v0.Label = %q", v0.Label)
	}
	v1 := listResp.Versions[1]
	if v1.ID != hAlt || !v1.Pinned || v1.Remembered || v1.Availability != "cached" {
		t.Fatalf("v1 = %+v", v1)
	}
	if v0.Stereo3D != nil || len(v1.Stereo3D) != 1 || v1.Stereo3D["layout"] != "top-bottom" ||
		!strings.HasPrefix(v1.Label, "3D · Top/Bottom · 1080p") {
		t.Fatalf("stereo labels and facts: Auto=%+v, explicit=%+v", v0, v1)
	}
	if v0.ReleaseName != strings.TrimPrefix(v0.Label, "Auto · ") || v1.ReleaseName != v1.Label {
		t.Error("source display names must describe the media")
	}
	if editions.searches != 0 {
		t.Fatalf("GET /versions triggered %d RefillSearchCache calls, want 0", editions.searches)
	}

	// 3. Non-playable show/season rejected with 400 request/not_playable on GET /versions.
	for _, guid := range []string{showGUID, seasonGUID} {
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+guid+"/versions", ""))
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"not_playable"`) {
			t.Fatalf("GET versions on %s: %d %s", guid, w.Code, w.Body.String())
		}
	}

	// 4. DELETE /vela/v0/titles/{id}/versions/choice clears choice and returns refreshed versions!
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("DELETE", "/vela/v0/titles/"+movieGUID+"/versions/choice", `{"idempotencyKey":"clear-1","scope":"all"}`))
	if w.Code != 200 {
		t.Fatalf("DELETE choice %d: %s", w.Code, w.Body.String())
	}
	var clearResp struct {
		Cleared  bool `json:"cleared"`
		Versions []struct {
			Recommended bool `json:"recommended"`
			Remembered  bool `json:"remembered"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &clearResp); err != nil {
		t.Fatal(err)
	}
	if !clearResp.Cleared || len(clearResp.Versions) != 2 || !clearResp.Versions[0].Recommended || clearResp.Versions[0].Remembered {
		t.Fatalf("clearResp = %+v", clearResp)
	}
	// Idempotent replay does NOT invoke ClearViewerChoice a second time.
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, velaReq("DELETE", "/vela/v0/titles/"+movieGUID+"/versions/choice", `{"idempotencyKey":"clear-1","scope":"all"}`))
	if w2.Code != 200 || editions.clearCalls != 1 {
		t.Fatalf("idempotent replay: code=%d clearCalls=%d", w2.Code, editions.clearCalls)
	}
	// Show is allowed on DELETE choice; season is rejected with 400 not_playable.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("DELETE", "/vela/v0/titles/"+showGUID+"/versions/choice", `{"idempotencyKey":"clear-show","scope":"show"}`))
	if w.Code != 200 {
		t.Fatalf("DELETE show choice %d: %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("DELETE", "/vela/v0/titles/"+seasonGUID+"/versions/choice", `{"idempotencyKey":"clear-season"}`))
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"not_playable"`) {
		t.Fatalf("DELETE season choice %d: %s", w.Code, w.Body.String())
	}
}

func TestVelaPlaybackWithVersionAndInSessionVersionSwitch(t *testing.T) {
	movieKey := frontend.MovieKey(603)
	movieGUID := ids.RatingKeyGUID(movieKey)
	hAuto := "11111111-1111-4111-8111-111111111111"
	hAlt := "22222222-2222-4222-8222-222222222222"
	slotSlow := frontend.VersionSelectorPrefix + "slow"
	hPlayingAuto := "55555555-5555-4555-8555-555555555555"
	hPlayingSlow := "44444444-4444-4444-8444-444444444444"
	hReplacement := "66666666-6666-4666-8666-666666666666"

	editions := &versionsEditionsFake{
		slots: []frontend.ReleaseVariant{
			{ID: frontend.KindAutoVersionID, Auto: true, Availability: frontend.VersionInstant, Release: frontend.Release{ID: "rel-dv-remux", Info: frontend.ReleaseInfo{Height: 2160, Source: frontend.Source("remux"), DolbyVision: true}}},
			{ID: "slot:alt1", Availability: frontend.VersionCached, Release: frontend.Release{ID: "rel-1080p-webdl", Info: frontend.ReleaseInfo{Height: 1080, Source: frontend.Source("webdl")}}},
			{ID: slotSlow, Availability: frontend.VersionFetch, Release: frontend.Release{ID: "rel-slow", Info: frontend.ReleaseInfo{Height: 2160, Source: frontend.Source("bluray")}}},
		},
	}
	handles := &versionsHandlesFake{item: movieKey, toUUID: map[string]string{frontend.KindAutoVersionID: hAuto, "slot:alt1": hAlt, "rel-slow": hPlayingSlow, "rel-new": hReplacement, "rel-dv-remux": hPlayingAuto}}
	sess := &versionsSessionsFake{}
	handler := mountVersionsVela(t, movieKey, editions, handles, sess)

	// 1. POST /playback with versionId + channelId rejected with 400 invalid_request.
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/playback", `{"idempotencyKey":"bad-target","channelId":"ch-1","versionId":"`+hAlt+`","client":{"device":{"id":"dev-1"}}}`))
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"invalid_request"`) {
		t.Fatalf("channel+versionId = %d %s", w.Code, w.Body.String())
	}

	// 2. POST /playback with valid versionId returns the active version while the menu is deferred.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/playback", `{"idempotencyKey":"play-1","titleId":"`+movieGUID+`","versionId":"`+hAuto+`","positionSeconds":120,"client":{"device":{"id":"dev-1"},"hls":true}}`))
	if w.Code != 200 {
		t.Fatalf("POST playback %d: %s", w.Code, w.Body.String())
	}
	var playResp struct {
		SessionID         string   `json:"sessionId"`
		Revision          uint64   `json:"revision"`
		SourceGeneration  uint64   `json:"sourceGeneration"`
		SeekGeneration    uint64   `json:"seekGeneration"`
		SelectedVersionID string   `json:"selectedVersionId"`
		Versions          []object `json:"versions"`
		Paths             []object `json:"paths"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &playResp); err != nil {
		t.Fatal(err)
	}
	if playResp.SelectedVersionID != hPlayingAuto || len(playResp.Versions) != 0 || len(playResp.Paths) == 0 {
		t.Fatalf("playResp = %+v", playResp)
	}

	menuPath := "/vela/v0/titles/" + movieGUID + "/versions"
	menu := httptest.NewRecorder()
	handler.ServeHTTP(menu, velaReq("GET", menuPath, ""))
	if menu.Code != 200 || !strings.Contains(menu.Body.String(), `"id":"`+hPlayingSlow+`"`) {
		t.Fatalf("switchable slot did not advertise its release's handle: %d %s", menu.Code, menu.Body.String())
	}

	// 3. In-session version switch to slow/fetching version returns 503 source/version_preparing
	// with Retry-After, leaves active session untouched, and does NOT persist 503 replay!
	preparing := true
	retiring := false
	sess.switchFunc = func(_ context.Context, _ frontend.SessionAccess, id, ver string, pos time.Duration) (frontend.PlayPlan, error) {
		if ver == hPlayingSlow && preparing {
			return frontend.PlayPlan{}, &frontend.PreparingError{RetryAfter: 5 * time.Second}
		}
		if retiring {
			return frontend.PlayPlan{}, core.ErrEncoderPending
		}
		return frontend.PlayPlan{
			ID:            id,
			Media:         frontend.MediaInfo{Container: "mp4", Duration: 2 * time.Hour, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080, Stereo3D: "HSBS"}}},
			Decision:      frontend.Decision{Kind: frontend.DecisionDirectPlay, AudioStream: -1, SubtitleStream: -1, Reason: "direct_play"},
			DirectPlay:    true,
			ETag:          "etag-switched",
			VersionHandle: ver,
			ReleaseID:     "rel-slow",
		}, nil
	}
	cmdBody := `{"idempotencyKey":"switch-slow","kind":"version","versionId":"` + hPlayingSlow + `","sourceGeneration":1,"seekGeneration":1}`
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/sessions/"+playResp.SessionID+"/commands", cmdBody))
	if w.Code != 503 || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Body.String(), `"version_preparing"`) {
		t.Fatalf("slow switch = %d Retry-After=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	// Verify active session snapshot is completely undisturbed (same generations and selectedVersionId!).
	wSnap := httptest.NewRecorder()
	handler.ServeHTTP(wSnap, velaReq("GET", "/vela/v0/sessions/"+playResp.SessionID, ""))
	if wSnap.Code != 200 || !strings.Contains(wSnap.Body.String(), `"selectedVersionId":"`+hPlayingAuto+`"`) || !strings.Contains(wSnap.Body.String(), `"sourceGeneration":1`) {
		t.Fatalf("snapshot disturbed after 503: %d %s", wSnap.Code, wSnap.Body.String())
	}

	editions.mu.Lock()
	editions.slots[2].Release.ID = "rel-new"
	editions.mu.Unlock()
	menu = httptest.NewRecorder()
	handler.ServeHTTP(menu, velaReq("GET", menuPath, ""))
	if menu.Code != 200 || !strings.Contains(menu.Body.String(), `"id":"`+hReplacement+`"`) ||
		strings.Contains(menu.Body.String(), `"id":"`+hPlayingSlow+`"`) {
		t.Fatalf("refreshed slot did not get a different handle: %d %s", menu.Code, menu.Body.String())
	}

	preparing = false
	busy := true
	starts := 0
	sess.StartStreamFunc = func(_ context.Context, _ frontend.SessionAccess, id string, req frontend.StreamRequest) (string, error) {
		starts++
		if !req.NoEncoderWait {
			t.Error("version switch allows the encoder to queue")
		}
		if busy {
			return "", &frontend.TranscodeCapacityError{RetryAfter: 5 * time.Second}
		}
		return "/sessions/media/" + id + "/file", nil
	}
	retiring = true
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/sessions/"+playResp.SessionID+"/commands", cmdBody))
	if w.Code != 503 || w.Header().Get("Retry-After") != "1" || !strings.Contains(w.Body.String(), `"encoder_pending"`) || starts != 0 {
		t.Fatalf("pending retirement = %d Retry-After=%q starts=%d body=%s", w.Code, w.Header().Get("Retry-After"), starts, w.Body.String())
	}

	// Once the prior encoder retires, a busy replacement still returns a
	// capacity retry instead of queuing inside the command deadline.
	retiring = false
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/sessions/"+playResp.SessionID+"/commands", cmdBody))
	if w.Code != 503 || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Body.String(), `"playback_capacity"`) {
		t.Fatalf("busy switch = %d Retry-After=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}

	// The same command can succeed once capacity is available.
	busy = false
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/sessions/"+playResp.SessionID+"/commands", cmdBody))
	if w.Code != 200 {
		t.Fatalf("retry switch %d: %s", w.Code, w.Body.String())
	}
	var switchResp struct {
		Stereo3D          map[string]string `json:"stereo3d"`
		SessionID         string            `json:"sessionId"`
		Revision          uint64            `json:"revision"`
		SourceGeneration  uint64            `json:"sourceGeneration"`
		SeekGeneration    uint64            `json:"seekGeneration"`
		PositionSeconds   float64           `json:"positionSeconds"`
		SelectedVersionID string            `json:"selectedVersionId"`
		PlayingVersionID  string            `json:"playingVersionId"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &switchResp); err != nil {
		t.Fatal(err)
	}
	if switchResp.SessionID != playResp.SessionID || switchResp.SourceGeneration != 2 || switchResp.SeekGeneration != 2 || switchResp.Revision <= playResp.Revision || switchResp.SelectedVersionID != hPlayingSlow || switchResp.PlayingVersionID != hPlayingSlow || switchResp.PositionSeconds != 120 {
		t.Fatalf("switchResp = %+v", switchResp)
	}
	if switchResp.Stereo3D["layout"] != "side-by-side" || switchResp.Stereo3D["packing"] != "half" {
		t.Fatalf("switch stereo = %v", switchResp.Stereo3D)
	}
	if sess.lastSwitchPos != 120*time.Second {
		t.Fatalf("lastSwitchPos = %v, want 120s (current position)", sess.lastSwitchPos)
	}

	// Auto can choose the exact release already playing. Update the menu,
	// leaving the active attachment and the media generations alone.
	sess.switchFunc = func(_ context.Context, _ frontend.SessionAccess, id, ver string, _ time.Duration) (frontend.PlayPlan, error) {
		return frontend.PlayPlan{ID: id, VersionHandle: ver, ReleaseID: "rel-slow", DeliveryUnchanged: true}, nil
	}
	started := starts
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/sessions/"+playResp.SessionID+"/commands", `{"idempotencyKey":"switch-auto","kind":"version","versionId":"`+hAuto+`","sourceGeneration":2,"seekGeneration":2,"positionSeconds":125}`))
	var unchanged struct {
		SessionID         string   `json:"sessionId"`
		SourceGeneration  uint64   `json:"sourceGeneration"`
		SeekGeneration    uint64   `json:"seekGeneration"`
		SelectedVersionID string   `json:"selectedVersionId"`
		PlayingVersionID  string   `json:"playingVersionId"`
		PositionSeconds   float64  `json:"positionSeconds"`
		Paths             []object `json:"paths"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &unchanged); w.Code != 200 || err != nil ||
		unchanged.SessionID != playResp.SessionID || unchanged.SourceGeneration != 2 || unchanged.SeekGeneration != 2 ||
		unchanged.SelectedVersionID != hPlayingSlow || unchanged.PlayingVersionID != hPlayingSlow || unchanged.PositionSeconds != 120 ||
		starts != started || len(unchanged.Paths) == 0 || unchanged.Paths[0]["url"] != "/sessions/media/"+playResp.SessionID+"/file" {
		t.Fatalf("same-release Auto: status=%d %s starts=%d (was %d)", w.Code, w.Body.String(), starts, started)
	}

	// 5. Stale generation rejected with 409 stale_generation.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/sessions/"+playResp.SessionID+"/commands", `{"idempotencyKey":"switch-stale","kind":"version","versionId":"`+hAlt+`","sourceGeneration":1,"seekGeneration":1}`))
	if w.Code != 409 || !strings.Contains(w.Body.String(), `"stale_generation"`) {
		t.Fatalf("stale switch = %d %s", w.Code, w.Body.String())
	}
}

func TestPluginVersionsEndpointW152ShapeAndClearChoice(t *testing.T) {
	pluginKey := frontend.PluginKey(77)
	hAuto := "00000000-0000-4000-8000-000000000101"
	h1080 := "00000000-0000-4000-8000-000000000102"
	hFeed := "00000000-0000-4000-8000-000000000103"

	editions := &versionsEditionsFake{
		slots: []frontend.ReleaseVariant{
			{
				ID:           frontend.KindAutoVersionID,
				Label:        "Auto · 4K Remux",
				Auto:         true,
				Remembered:   true,
				Availability: frontend.VersionCached,
				Release: frontend.Release{
					ID:   "kind:4k",
					Name: "Concert.2025.2160p.REMUX.HEVC-GRP",
					Size: 30 << 30,
					Info: frontend.ReleaseInfo{Height: 2160, VideoCodec: "hevc", Source: frontend.Source("remux")},
				},
				Info: frontend.MediaInfo{Estimated: true, Size: 30 << 30},
			},
			{
				ID:           "kind:1080p",
				Label:        "1080p WEB-DL",
				Availability: frontend.VersionFetch,
				Release: frontend.Release{
					ID:   "kind:1080p",
					Name: "Concert.2025.1080p.WEB-DL.H.264-GRP",
					Size: 8 << 30,
					Info: frontend.ReleaseInfo{Height: 1080, VideoCodec: "h264", Source: frontend.Source("webdl")},
				},
				Info: frontend.MediaInfo{Estimated: true, Size: 8 << 30},
			},
			{
				ID:           "kind:src:mirror",
				Label:        "Backup Mirror",
				Availability: frontend.VersionCached,
				Release: frontend.Release{
					ID:   "kind:src:mirror",
					Name: "Backup Mirror",
				},
				Info: frontend.MediaInfo{Estimated: true},
			},
		},
		choice: &frontend.ViewerChoiceSummary{
			Scope: "title", Active: true, Label: "4K Remux", ReleaseID: "kind:4k",
		},
	}
	handles := &versionsHandlesFake{
		item: pluginKey,
		toUUID: map[string]string{
			frontend.KindAutoVersionID: hAuto,
			"kind:1080p":               h1080,
			"kind:src:mirror":          hFeed,
		},
	}
	handler := mountVersionsVela(t, pluginKey, editions, handles, &versionsSessionsFake{})

	titleID := ids.RatingKeyGUID(pluginKey)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+titleID+"/versions", ""))
	if w.Code != 200 {
		t.Fatalf("GET plugin versions %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		TitleID           string `json:"titleId"`
		SelectedVersionID string `json:"selectedVersionId"`
		RememberedChoice  *struct {
			Scope  string `json:"scope"`
			Active bool   `json:"active"`
			Label  string `json:"label"`
		} `json:"rememberedChoice"`
		Versions []struct {
			ID          string `json:"id"`
			Label       string `json:"label"`
			Recommended bool   `json:"recommended"`
			Remembered  bool   `json:"remembered"`
			Resolution  string `json:"resolution"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TitleID != titleID || resp.SelectedVersionID != hAuto || len(resp.Versions) != 3 {
		t.Fatalf("unexpected plugin versions payload: %+v", resp)
	}
	if resp.Versions[0].ID != hAuto || !resp.Versions[0].Remembered || resp.Versions[0].Resolution != "4K" {
		t.Fatalf("index 0 must be synthetic Auto slot with remembered 4K metadata: %+v", resp.Versions[0])
	}
	if resp.Versions[1].ID != h1080 || resp.Versions[1].Resolution != "1080p" {
		t.Fatalf("index 1 = %+v, want 1080p", resp.Versions[1])
	}
	// A plugin source without media facts keeps its handle and gets a neutral label.
	if resp.Versions[2].ID != hFeed || resp.Versions[2].Label != "Standard" || strings.Contains(w.Body.String(), "Backup Mirror") {
		t.Fatalf("index 2 = %+v, want Standard label and no plugin source name", resp.Versions[2])
	}
	if resp.RememberedChoice == nil || !resp.RememberedChoice.Active || resp.RememberedChoice.Scope != "title" {
		t.Fatalf("rememberedChoice = %+v, want active title choice", resp.RememberedChoice)
	}

	// Clearing the remembered choice succeeds for a plugin key and refreshes versions.
	wClear := httptest.NewRecorder()
	handler.ServeHTTP(wClear, velaReq("DELETE", "/vela/v0/titles/"+titleID+"/versions/choice", `{"idempotencyKey":"clear-plugin-1"}`))
	if wClear.Code != 200 || editions.clearCalls != 1 {
		t.Fatalf("DELETE choice = %d clearCalls=%d body=%s", wClear.Code, editions.clearCalls, wClear.Body.String())
	}
}

func TestPluginVideoPickerFillsColdSessionVersions(t *testing.T) {
	key := frontend.PluginKey(77)
	const (
		playingID = "rel-dv-remux"
		otherID   = "kind:1080p"
		playing   = "00000000-0000-4000-8000-000000000201"
		other     = "00000000-0000-4000-8000-000000000202"
	)
	editions := &versionsEditionsFake{
		awaitPicker: true,
		slots: []frontend.ReleaseVariant{
			{ID: playingID, Release: frontend.Release{ID: playingID, Info: frontend.ReleaseInfo{Height: 2160}}},
			{ID: otherID, Release: frontend.Release{ID: otherID, Info: frontend.ReleaseInfo{Height: 1080}}},
		},
	}
	handles := &versionsHandlesFake{item: key, toUUID: map[string]string{playingID: playing, otherID: other}}
	handler := mountVersionsVela(t, key, editions, handles, &versionsSessionsFake{})
	titleID := ids.RatingKeyGUID(key)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/playback", `{"idempotencyKey":"plugin-play","titleId":"`+titleID+`","client":{"device":{"id":"dev-1"},"hls":true}}`))
	if w.Code != 200 {
		t.Fatalf("POST playback %d: %s", w.Code, w.Body.String())
	}
	var plan struct{ SessionID string }
	if err := json.Unmarshal(w.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	sessionPath := "/vela/v0/sessions/" + plan.SessionID
	// Let the initial cold, local projection run before the picker refresh.
	deadline := time.Now().Add(2 * time.Second)
	for {
		editions.mu.Lock()
		coldRead := editions.slotRequests != 0 && editions.awaitPicker
		editions.mu.Unlock()
		if coldRead {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session did not read the cold menu locally")
		}
		time.Sleep(time.Millisecond)
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+titleID+"/versions", ""))
	if w.Code != 200 || !strings.Contains(w.Body.String(), other) {
		t.Fatalf("title picker %d: %s", w.Code, w.Body.String())
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, velaReq("GET", sessionPath, ""))
		if w.Code == 200 && strings.Contains(w.Body.String(), other) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session did not publish the refreshed version menu: %d %s", w.Code, w.Body.String())
		}
		time.Sleep(time.Millisecond)
	}
}

type versionHealthEditionsFake struct {
	*versionsEditionsFake
	failed string
}

func (f *versionHealthEditionsFake) VersionSourceUnavailable(_ frontend.RatingKey, release frontend.Release) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed == release.ID
}

type playingReleaseSessionsFake struct {
	*versionsSessionsFake
	playing frontend.Release
	origin  string
	media   frontend.MediaInfo
}

func (s *playingReleaseSessionsFake) PlayingRelease(context.Context, frontend.SessionAccess, string) (frontend.PlayingReleaseState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return frontend.PlayingReleaseState{Release: s.playing, Media: s.media, ReleaseName: frontend.ReleaseDisplayName(s.playing), SourceOrigin: s.origin}, nil
}

// The top release is its own selectable row beside Auto, Auto never claims
// its pick's quality, and a session that fell back (at open, then again
// mid-stream) reports the release actually playing.
func TestVelaVersionsReportPlayingReleaseAfterFallback(t *testing.T) {
	movieKey := frontend.MovieKey(603)
	movieGUID := ids.RatingKeyGUID(movieKey)
	hAuto := "11111111-1111-4111-8111-111111111111"
	h4K := "22222222-2222-4222-8222-222222222222"
	h1080 := "33333333-3333-4333-8333-333333333333"
	h720 := "44444444-4444-4444-8444-444444444444"
	rel4K := frontend.Release{ID: "rel-4k", Name: "Example.2160p.REMUX", Info: frontend.ReleaseInfo{Height: 2160, Source: frontend.Source("remux"), VideoCodec: "hevc"}}
	rel1080 := frontend.Release{ID: "rel-1080", Name: "/srv/media/example/versions/Example.1080p.mkv", Protocol: "local", Info: frontend.ReleaseInfo{Height: 1080, Source: frontend.Source("webdl"), VideoCodec: "hevc"}}
	rel720 := frontend.Release{ID: "rel-720", Name: "Plugin source: 720p", Info: frontend.ReleaseInfo{Height: 720, Source: frontend.Source("webdl"), VideoCodec: "h264"}}
	editions := &versionHealthEditionsFake{versionsEditionsFake: &versionsEditionsFake{slots: []frontend.ReleaseVariant{
		{ID: frontend.KindAutoVersionID, Label: "Auto · 4K Remux", Auto: true, Availability: frontend.VersionCached, Release: rel4K},
		{ID: rel4K.ID, Availability: frontend.VersionCached, Release: rel4K},
	}}}
	handles := &versionsHandlesFake{item: movieKey, toUUID: map[string]string{frontend.KindAutoVersionID: hAuto, rel4K.ID: h4K, rel1080.ID: h1080, rel720.ID: h720}}
	base := &versionsSessionsFake{}
	sess := &playingReleaseSessionsFake{versionsSessionsFake: base, playing: rel1080, origin: "Local file"}
	base.planFunc = func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		// Auto: the 4K pick failed at open (missing articles), 1080p plays.
		return frontend.PlayPlan{
			ID:         "plan-1",
			Media:      frontend.MediaInfo{Container: "mkv", Duration: 2 * time.Hour, Streams: []frontend.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080}, {Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}}},
			Decision:   frontend.Decision{Kind: frontend.DecisionDirectPlay, AudioStream: 1, SubtitleStream: -1, Reason: "direct_play"},
			DirectPlay: true, DirectStream: true, HLS: true, ETag: "etag-1",
			ReleaseID: rel1080.ID, ReleaseName: "Example.1080p.mkv", SourceOrigin: "Local file",
		}, nil
	}
	db := openVelaTestReplayDB(t)
	exp := frontendtest.Experience{
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key == movieKey {
				return frontend.ItemDetail{Title: frontend.Title{Key: movieKey, Type: frontend.TypeMovie, Title: "The Matrix", Year: 1999}}, nil
			}
			return frontend.ItemDetail{}, frontend.ErrNotFound
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	inst, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(context.Background(), frontend.Host{
		Identity: identityFake{}, Experience: exp, Sessions: sess, Editions: editions, VersionHandles: handles, Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	handler := inst.Handler()

	type versionsShape struct {
		SessionID         string   `json:"sessionId"`
		Revision          uint64   `json:"revision"`
		SelectedVersionID string   `json:"selectedVersionId"`
		PlayingVersionID  *string  `json:"playingVersionId"`
		PlayingLabel      string   `json:"playingLabel"`
		SourceOrigin      string   `json:"sourceOrigin"`
		Versions          []object `json:"versions"`
		Paths             []object `json:"paths"`
		SelectedPathID    string   `json:"selectedPathId"`
	}

	// Outside a session: Auto plus an explicit, selectable 4K row.
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+movieGUID+"/versions", ""))
	var list versionsShape
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil {
		t.Fatalf("GET versions %d: %s", w.Code, w.Body.String())
	}
	if len(list.Versions) != 2 || list.Versions[0]["id"] != hAuto || list.Versions[1]["id"] != h4K || list.Versions[1]["resolution"] != "4K" {
		t.Fatalf("versions = %+v, want Auto then an explicit 4K row", list.Versions)
	}
	if list.Versions[0]["label"] != "Auto (best available)" || list.PlayingVersionID != nil || list.PlayingLabel != "" {
		t.Fatalf("idle Auto label = %v playing=%v/%q", list.Versions[0]["label"], list.PlayingVersionID, list.PlayingLabel)
	}
	for _, version := range list.Versions[1:] {
		if version["releaseName"] != version["label"] {
			t.Fatalf("source display name differs from version label: %+v", version)
		}
	}

	// Auto fell back at open: both fields name the 1080p release.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("POST", "/vela/v0/playback", `{"idempotencyKey":"play-1","titleId":"`+movieGUID+`","client":{"device":{"id":"dev-1"},"hls":true}}`))
	var plan versionsShape
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &plan) != nil {
		t.Fatalf("POST playback %d: %s", w.Code, w.Body.String())
	}
	if plan.SourceOrigin != "Local file" || len(plan.Versions) != 0 || plan.SelectedVersionID != h1080 || plan.PlayingVersionID == nil || *plan.PlayingVersionID != h1080 || !strings.HasPrefix(plan.PlayingLabel, "1080p") {
		t.Fatalf("plan selected=%q playing=%v/%q", plan.SelectedVersionID, plan.PlayingVersionID, plan.PlayingLabel)
	}
	for range 10_000 {
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, velaReq("GET", "/vela/v0/sessions/"+plan.SessionID, ""))
		var snapshot struct{ Plan versionsShape }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &snapshot) != nil {
			t.Fatalf("snapshot %d: %s", w.Code, w.Body.String())
		}
		if len(snapshot.Plan.Versions) > 0 {
			plan = snapshot.Plan
			break
		}
		runtime.Gosched()
	}
	if len(plan.Versions) != 3 || plan.SelectedVersionID != h1080 {
		t.Fatalf("deferred menu was not published: %+v", plan)
	}
	if label, _ := plan.Versions[0]["label"].(string); label != "Auto · now "+plan.PlayingLabel || plan.Versions[0]["resolution"] != "1080p" {
		t.Fatalf("playing Auto row = %+v", plan.Versions[0])
	}
	if plan.Versions[0]["releaseName"] != plan.PlayingLabel || selectedPlaybackPath(object{"selectedPathId": plan.SelectedPathID}, plan.Paths)["releaseName"] != "Example.1080p.mkv" {
		t.Fatal("Auto and the selected playback path must name the admitted source")
	}

	// A warm menu reports a recorded source failure even when the same
	// active release continues playing and the catalogue still lists it.
	editions.mu.Lock()
	editions.failed = rel4K.ID
	editions.mu.Unlock()
	checkHealth := func(versions []object) {
		t.Helper()
		for _, row := range versions {
			if row["id"] == h4K && row["availability"] == "unavailable" &&
				row["sourceAvailability"] == "unavailable" && row["deliveryEligibility"] == "ineligible" &&
				row["unavailableReason"] == "source_unavailable" {
				return
			}
		}
		t.Fatalf("failed version still advertised as ready: %+v", versions)
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+movieGUID+"/versions", ""))
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil {
		t.Fatalf("GET versions after failure %d: %s", w.Code, w.Body.String())
	}
	checkHealth(list.Versions)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/sessions/"+plan.SessionID, ""))
	var afterFailure struct{ Plan versionsShape }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &afterFailure) != nil {
		t.Fatalf("snapshot after failure %d: %s", w.Code, w.Body.String())
	}
	checkHealth(afterFailure.Plan.Versions)

	// A mid-stream failover gets a concrete handle even outside the menu.
	sess.mu.Lock()
	sess.playing, sess.origin = rel720, "TorBox"
	sess.mu.Unlock()
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/sessions/"+plan.SessionID, ""))
	var snap struct {
		Revision uint64        `json:"revision"`
		Plan     versionsShape `json:"plan"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &snap) != nil {
		t.Fatalf("snapshot %d: %s", w.Code, w.Body.String())
	}
	if snap.Plan.SelectedVersionID != h720 || snap.Plan.PlayingVersionID == nil || *snap.Plan.PlayingVersionID != h720 || !strings.HasPrefix(snap.Plan.PlayingLabel, "720p") || snap.Plan.Revision <= plan.Revision {
		t.Fatalf("after failover selected=%q playing=%v/%q revision %d->%d", snap.Plan.SelectedVersionID, snap.Plan.PlayingVersionID, snap.Plan.PlayingLabel, plan.Revision, snap.Plan.Revision)
	}
	found := false
	for _, row := range snap.Plan.Versions {
		found = found || row["id"] == h720
	}
	if !found {
		t.Fatal("the menu is missing its selected release")
	}
	target, err := handles.Resolve(context.Background(), frontend.VersionScope{}, *snap.Plan.PlayingVersionID)
	if err != nil || target.Release != rel720.ID {
		t.Fatalf("playing handle resolved to %+v, %v", target, err)
	}
	if snap.Plan.SourceOrigin != "TorBox" || selectedPlaybackPath(object{"selectedPathId": snap.Plan.SelectedPathID}, snap.Plan.Paths)["releaseName"] != rel720.Name {
		t.Fatal("selected playback path must name the replacement source")
	}
}

func TestVersionItemReleaseNameOmitsSourceLocators(t *testing.T) {
	for _, name := range []string{
		"https://example.invalid/play/opaque",
		"//example.invalid/play/opaque",
		"/play/video.mkv?token=opaque/path",
		"https%3a%2f%2fexample.invalid%2fopaque",
		"magnet:?xt=opaque",
		"token=opaque",
		"",
	} {
		rel := frontend.Release{ID: "plugin-source", Name: name, StreamURL: "https://example.invalid/opaque"}
		if _, ok := formatVersionItem("handle", frontend.ReleaseVariant{Release: rel}, "")["releaseName"]; ok {
			t.Error("version exposed a name for an unnamed or locator-shaped plugin source")
		}
	}
	unnamed := frontend.Release{ID: "unnamed-plugin", Name: "Generated title", DisplayName: new("")}
	if _, ok := formatVersionItem("handle", frontend.ReleaseVariant{Release: unnamed}, "")["releaseName"]; ok {
		t.Fatal("version exposed a synthetic source title")
	}
	folder := frontend.Release{
		ID: "folder-source", Protocol: "direct", Name: "Custom ranking title",
		GUID: `plugin:folders:file:C:\media\deep\Example.mkv`,
	}
	if formatVersionItem("handle", frontend.ReleaseVariant{Release: folder}, "")["releaseName"] != "Standard" {
		t.Fatal("folder release must show a neutral name when media facts are unknown")
	}
}

func TestVelaDiscVersionsUseDistinctMediaLabels(t *testing.T) {
	key := frontend.MovieKey(809)
	size := 9*(1<<30) + 410*(1<<20)
	disc := frontend.ReleaseVariant{
		ID: "disc1", DiscFormat: "dvd", Label: "SD · 9.4 GB · AndreMor",
		Release: frontend.Release{ID: "disc1", Name: "Shrek.2.2004.DVD9.PROPER-AndreMor", Size: int64(size),
			Indexer: "PrivateIndexer", Info: frontend.ReleaseInfo{Group: "AndreMor", Edition: "PROPER"}},
	}
	other := disc
	other.ID, other.Release.ID = "disc2", "disc2"
	other.Release.Name = "Shrek.2.2004.DVD9.REPACK-OtherUploader"
	editions := &versionsEditionsFake{slots: []frontend.ReleaseVariant{disc, other}}
	handles := &versionsHandlesFake{item: key, toUUID: map[string]string{
		"disc1": "11111111-1111-4111-8111-111111111111",
		"disc2": "22222222-2222-4222-8222-222222222222",
	}}
	handler := mountVersionsVela(t, key, editions, handles, &versionsSessionsFake{})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+ids.RatingKeyGUID(key)+"/versions", ""))
	var reply struct{ Versions []object }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.Versions) != 2 {
		t.Fatalf("versions response %d: %s", w.Code, w.Body)
	}
	for _, token := range []string{"AndreMor", "OtherUploader", "Shrek.2", "PROPER", "REPACK", "PrivateIndexer"} {
		if strings.Contains(w.Body.String(), token) {
			t.Errorf("response contains %q: %s", token, w.Body)
		}
	}
	if got := reply.Versions[0]["label"]; got != "DVD · SD · 9.4 GB" {
		t.Errorf("first label = %q", got)
	}
	if got := reply.Versions[1]["label"]; got != "DVD · SD · 9.4 GB · Version 2" {
		t.Errorf("second label = %q", got)
	}
}

// The resolver's rows for a title with two cuts reach Vela's version sheet
// with each cut named: every row's label leads with its cut and carries it as
// the edition, and Auto names its pick's cut once.
func TestVelaVersionsNameEachCut(t *testing.T) {
	movieKey := frontend.MovieKey(603)
	movieGUID := ids.RatingKeyGUID(movieKey)
	uhd := func(id, name, edition string, sizeGB int64) frontend.Release {
		return frontend.Release{ID: id, Name: name, Size: sizeGB << 30, Info: frontend.ReleaseInfo{
			Height: 2160, Source: frontend.Source("bluray"), VideoCodec: "hevc", AudioCodec: "dts", Channels: "5.1", Edition: edition,
		}}
	}
	theatricalA := uhd("theatrical-a", "The.Martian.2015.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", "", 40)
	theatricalB := uhd("theatrical-b", "The.Martian.2015.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", "", 38)
	extendedA := uhd("extended-a", "The.Martian.2015.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", "Extended", 35)
	estimated := frontend.MediaInfo{Estimated: true}
	editions := &versionsEditionsFake{slots: []frontend.ReleaseVariant{
		{ID: "slot:auto", Auto: true, Availability: frontend.VersionCached, Release: theatricalA, Info: estimated, MenuEdition: "Theatrical"},
		{ID: "theatrical-b", Availability: frontend.VersionCached, Release: theatricalB, Info: estimated, MenuEdition: "Theatrical"},
		{ID: "extended-a", Availability: frontend.VersionFetch, Release: extendedA, Info: estimated, Edition: "Extended", MenuEdition: "Extended", EditionSlot: true},
	}}
	handles := &versionsHandlesFake{item: movieKey, toUUID: map[string]string{
		"slot:auto":    "11111111-1111-4111-8111-111111111111",
		"theatrical-b": "22222222-2222-4222-8222-222222222222",
		"extended-a":   "33333333-3333-4333-8333-333333333333",
	}}
	handler := mountVersionsVela(t, movieKey, editions, handles, &versionsSessionsFake{})

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, velaReq("GET", "/vela/v0/titles/"+movieGUID+"/versions", ""))
	if w.Code != 200 {
		t.Fatalf("GET versions %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Versions []struct {
			ID      string `json:"id"`
			Label   string `json:"label"`
			Edition string `json:"edition"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Versions) != 3 {
		t.Fatalf("versions = %+v, want Auto and one row per listed copy", resp.Versions)
	}
	auto, theatrical, extended := resp.Versions[0], resp.Versions[1], resp.Versions[2]
	if !strings.HasPrefix(auto.Label, "Auto · Theatrical · ") || strings.Count(auto.Label, "Auto") != 1 || auto.Edition != "Theatrical" {
		t.Fatalf("Auto = %+v, want its pick's cut named once", auto)
	}
	if !strings.HasPrefix(theatrical.Label, "Theatrical · 2160p") || theatrical.Edition != "Theatrical" {
		t.Fatalf("Theatrical row = %+v", theatrical)
	}
	if !strings.HasPrefix(extended.Label, "Extended · 2160p") || extended.Edition != "Extended" {
		t.Fatalf("Extended row = %+v", extended)
	}
}
