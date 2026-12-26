package sessions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// siloPlayMedia is the real broker's playback double: one local file, with the
// audio the watch document has to advertise.
type siloPlayMedia struct{ *offerRevisionPlayback }

func (p *siloPlayMedia) PrepareSurface(ctx context.Context, u *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	ps, err := p.offerRevisionPlayback.PrepareSurface(ctx, u, key, caps, release, exact)
	if err != nil || ps == nil {
		return ps, err
	}
	ps.Info.Streams = []core.StreamInfo{{Type: "audio", Codec: "aac", Language: "eng", Channels: 2, Default: true}}
	return ps, nil
}

// TestSiloWatchPlaybackResume replays the Apple TV play sequence against the
// real session broker. A cold title has no catalogue edition, so watch must
// open one source before playback/start can run.
func TestSiloWatchPlaybackResume(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	path := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(path, []byte("original source"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	playback := &siloPlayMedia{&offerRevisionPlayback{&localRevisionPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, source: localRevisionFile{file}}}}
	progress := state.New(db, state.Options{})
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	key := core.MovieKey(166)
	related := core.MovieKey(167)
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, item core.RatingKey) (*core.Title, error) {
		if item != key {
			return nil, core.ErrNotFound
		}
		return &core.Title{Key: item, Type: core.TypeMovie, Title: "Abzurdah"}, nil
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
		DB: db, Events: events, Playback: playback, Lookup: lookup, MediaLookup: lookup,
		ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 }, Progress: progress,
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	setupSiloVersionHandles(t, db, broker)
	offers, err := NewSourceOffers(db, broker, "silo")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.Viewer{ID: 1}
	exp := frontendtest.Experience{
		ItemFunc: func(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != key {
				return frontend.ItemDetail{}, frontend.ErrNotFound
			}
			status, err := progress.Get(ctx, req.Viewer.ID, req.Key)
			if err != nil {
				return frontend.ItemDetail{}, err
			}
			return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: core.TypeMovie, Title: "Abzurdah", Year: 2015}, UserData: status}, nil
		},
		SimilarFunc: func(context.Context, *core.Viewer, core.Device, core.RatingKey, frontend.ItemQuery) (frontend.SearchPage, error) {
			return frontend.SearchPage{Page: core.Page{Items: []core.Title{{Key: related, Type: core.TypeMovie, Title: "Sintel"}}, Total: 1}}, nil
		},
	}
	inst, err := (silo.Frontend{MachineID: "silo-play"}).Mount(ctx, frontend.Host{
		Identity:     offerAdmissionIdentity{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }}, expires: time.Now().Add(time.Hour)},
		Experience:   exp,
		Sessions:     broker,
		Capabilities: frontendtest.Capabilities{},
		SourceOffers: offers,
		Config:       func() frontend.Settings { return frontend.Settings{"serverName": "Mac Prism Lab"} },
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		r.Header.Set("X-Silo-Client", "Silo Apple TV")
		r.Header.Set("X-Silo-Client-Version", "1.0")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	guid := ids.RatingKeyGUID(key)
	health := call(http.MethodGet, "/api/v1/health", "")
	if health.Code != 200 || !strings.Contains(health.Body.String(), `"status":"ok"`) || !strings.Contains(health.Body.String(), `"server_name":"Mac Prism Lab"`) {
		t.Fatalf("health %d %s", health.Code, health.Body.String())
	}
	item := call(http.MethodGet, "/api/v2/catalog/items/"+guid, "")
	if item.Code != 200 || !strings.Contains(item.Body.String(), `"versions":[]`) {
		t.Fatalf("catalog item probed: %d %s", item.Code, item.Body.String())
	}
	watch := call(http.MethodGet, "/api/v2/watch/"+guid, "")
	var watched struct {
		Versions []struct {
			FileID      string  `json:"file_id"`
			AudioTracks []any   `json:"audio_tracks"`
			Duration    float64 `json:"duration_seconds"`
		} `json:"versions"`
	}
	if watch.Code != 200 || json.Unmarshal(watch.Body.Bytes(), &watched) != nil || len(watched.Versions) != 1 || watched.Versions[0].FileID == "" || len(watched.Versions[0].AudioTracks) != 1 || watched.Versions[0].Duration <= 0 {
		t.Fatalf("watch %d %s", watch.Code, watch.Body.String())
	}
	similar := call(http.MethodGet, "/api/v2/recommendations/similar/"+guid+"?backdrop_width=2688&limit=12&poster_width=440", "")
	if similar.Code != 200 || !strings.Contains(similar.Body.String(), `"title":"Sintel"`) || strings.Contains(similar.Body.String(), `"page"`) {
		t.Fatalf("similar %d %s", similar.Code, similar.Body.String())
	}
	versions := call(http.MethodGet, "/api/v2/catalog/items/"+guid+"/versions", "")
	if versions.Code != 200 || !strings.Contains(versions.Body.String(), `"file_id"`) || !strings.Contains(versions.Body.String(), `"audio_tracks"`) {
		t.Fatalf("versions %d %s", versions.Code, versions.Body.String())
	}
	caps := call(http.MethodGet, "/api/v2/playback/capabilities", "")
	var discovery struct {
		Installation string `json:"installation_id"`
	}
	if caps.Code != 200 || json.Unmarshal(caps.Body.Bytes(), &discovery) != nil || discovery.Installation == "" {
		t.Fatalf("caps %d %s", caps.Code, caps.Body.String())
	}
	play := func(position float64, attempt string) map[string]any {
		raw, _ := json.Marshal(map[string]any{
			"protocol_version": 3, "file_id": watched.Versions[0].FileID,
			"installation_id": discovery.Installation, "playback_attempt_id": attempt,
			"start_position": position,
		})
		w := call(http.MethodPost, "/api/v2/playback/start", string(raw))
		var body map[string]any
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("start %d %s", w.Code, w.Body.String())
		}
		return body
	}
	started := play(0, "attempt-1")
	sessionID, _ := started["session_id"].(string)
	plan, _ := started["playback_plan"].(map[string]any)
	stream, _ := plan["stream"].(map[string]any)
	streamURL, _ := stream["url"].(string)
	if sessionID == "" || streamURL != "/api/v2/stream/"+sessionID {
		t.Fatalf("start document %+v", started)
	}
	media := call(http.MethodGet, streamURL, "")
	if media.Code != 200 || !strings.Contains(media.Body.String(), "source bytes") {
		t.Fatalf("stream %d %s", media.Code, media.Body.String())
	}
	seek := call(http.MethodGet, streamURL+"?seek=3", "")
	if seek.Code != 200 || strings.Contains(seek.Body.String(), "grant") {
		t.Fatalf("seek %d %s", seek.Code, seek.Body.String())
	}
	replanBody, _ := json.Marshal(map[string]any{
		"installation_id": discovery.Installation, "protocol_version": 3, "playback_attempt_id": "attempt-1",
		"replan_request_id": "apple-replan-1", "failed_plan_id": "failedplan", "plan_attempt_id": "planattempt1",
		"plan_attempt_key": "plankey123", "attempted_plan_keys": []string{"plankey123"}, "attempt_count": 1,
		"quality_preference": "auto", "position_seconds": 12,
	})
	revised := call(http.MethodPost, "/api/v2/playback/"+sessionID+"/replan", string(replanBody))
	if revised.Code != 200 || !strings.Contains(revised.Body.String(), `"`+streamURL+`"`) || !strings.Contains(revised.Header().Get("Content-Type"), "json") {
		t.Fatalf("replan %d %s", revised.Code, revised.Body.String())
	}
	sample, _ := json.Marshal(map[string]any{
		"installation_id": discovery.Installation, "position": 90, "sequence": 1, "is_paused": false, "stop_id": "stop-1",
	})
	stopped := call(http.MethodDelete, "/api/v2/playback/"+sessionID, string(sample))
	if stopped.Code != 200 || !strings.Contains(stopped.Body.String(), `"stopped"`) {
		t.Fatalf("stop %d %s", stopped.Code, stopped.Body.String())
	}
	images := call(http.MethodGet, "/api/v2/images/capabilities", "")
	if images.Code != 200 || !strings.Contains(images.Body.String(), `"still_width"`) {
		t.Fatalf("image capabilities %d %s", images.Code, images.Body.String())
	}
	routeEvent, _ := json.Marshal(map[string]any{
		"installation_id": discovery.Installation, "event_id": "event-1", "protocol_version": 3,
		"playback_attempt_id": "attempt-1", "event": "plan_failed", "diagnostics": map[string]string{"error_cause": "ValidationError"},
	})
	accepted := call(http.MethodPost, "/api/v2/playback/route-events", string(routeEvent))
	if accepted.Code != 202 || !strings.Contains(accepted.Body.String(), `"accepted"`) {
		t.Fatalf("route event %d %s", accepted.Code, accepted.Body.String())
	}
	again := call(http.MethodGet, "/api/v2/watch/"+guid, "")
	var resumed struct {
		UserData struct {
			Position float64 `json:"position_seconds"`
		} `json:"user_data"`
		Versions []struct {
			FileID string `json:"file_id"`
		} `json:"versions"`
	}
	if again.Code != 200 || json.Unmarshal(again.Body.Bytes(), &resumed) != nil || resumed.UserData.Position != 90 || len(resumed.Versions) != 1 || resumed.Versions[0].FileID == "" {
		t.Fatalf("resume watch %d %s", again.Code, again.Body.String())
	}
	watched.Versions[0].FileID = resumed.Versions[0].FileID
	resumedPlay := play(90, "attempt-2")
	resumedPlan, _ := resumedPlay["playback_plan"].(map[string]any)
	timeline, _ := resumedPlan["timeline"].(map[string]any)
	if timeline["source_start_seconds"] != 90.0 {
		got, _ := json.Marshal(timeline)
		t.Fatalf("resume timeline %s", got)
	}
}

type siloHLS struct{ id string }

func (s *siloHLS) ID() string { return s.id }
func (s *siloHLS) ServePlaylist(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("variant playlist"))
}
func (s *siloHLS) ServeSegment(http.ResponseWriter, *http.Request, int) {}
func (s *siloHLS) SwapInput(context.Context, string, core.MediaInfo, time.Duration) error {
	return nil
}
func (s *siloHLS) LastAccess() time.Time { return time.Now() }
func (s *siloHLS) Close() error          { return nil }

type siloTranscoder struct{ session *siloHLS }

func (siloTranscoder) Probe(context.Context, string) (*core.MediaInfo, error) {
	return nil, core.ErrNotAvailable
}
func (siloTranscoder) Decide(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision {
	return core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCodec: "aac", Container: "mpegts", BitrateKbps: 4000, Reason: "client asked for HLS"}
}
func (t *siloTranscoder) StartHLS(_ context.Context, r core.HLSRequest) (core.HLSSession, error) {
	t.session = &siloHLS{id: r.SessionID}
	return t.session, nil
}
func (t *siloTranscoder) Session(id string) (core.HLSSession, bool) {
	if t.session == nil || t.session.id != id {
		return nil, false
	}
	return t.session, true
}
func (t *siloTranscoder) Stop(string)        {}
func (siloTranscoder) HWAccel() core.HWAccel { return core.HWAccel{} }

func TestSiloTranscodePlanURL(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	path := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(path, []byte("original source"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	playback := &siloPlayMedia{&offerRevisionPlayback{&localRevisionPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, source: localRevisionFile{file}}}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	key := core.MovieKey(166)
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, item core.RatingKey) (*core.Title, error) {
		if item != key {
			return nil, core.ErrNotFound
		}
		return &core.Title{Key: item, Type: core.TypeMovie, Title: "Abzurdah"}, nil
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
		DB: db, Events: events, Playback: playback, Transcoder: &siloTranscoder{}, Lookup: lookup, MediaLookup: lookup,
		ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 }, Progress: state.New(db, state.Options{}),
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	setupSiloVersionHandles(t, db, broker)
	offers, err := NewSourceOffers(db, broker, "silo")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.Viewer{ID: 1}
	inst, err := (silo.Frontend{MachineID: "silo-transcode"}).Mount(ctx, frontend.Host{
		Identity: offerAdmissionIdentity{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }}, expires: time.Now().Add(time.Hour)},
		Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: core.TypeMovie, Title: "Abzurdah"}}, nil
		}},
		Sessions: broker, Capabilities: frontendtest.Capabilities{}, SourceOffers: offers,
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
	guid := ids.RatingKeyGUID(key)
	watch := call(http.MethodGet, "/api/v2/watch/"+guid, "")
	var watched struct {
		Versions []struct {
			FileID string `json:"file_id"`
		} `json:"versions"`
	}
	if watch.Code != 200 || json.Unmarshal(watch.Body.Bytes(), &watched) != nil || len(watched.Versions) != 1 {
		t.Fatalf("watch %d %s", watch.Code, watch.Body.String())
	}
	caps := call(http.MethodGet, "/api/v2/playback/capabilities", "")
	var discovery struct {
		Installation string `json:"installation_id"`
	}
	if json.Unmarshal(caps.Body.Bytes(), &discovery) != nil || discovery.Installation == "" {
		t.Fatalf("caps %d %s", caps.Code, caps.Body.String())
	}
	raw, _ := json.Marshal(map[string]any{
		"protocol_version": 3, "file_id": watched.Versions[0].FileID,
		"installation_id": discovery.Installation, "playback_attempt_id": "transcode-1", "start_position": 0,
		"client_playback_context": map[string]any{"deliveries": map[string]any{
			"original_http": map[string]any{"enabled": false, "supported_on_device": false},
			"hls":           map[string]any{"enabled": true, "supported_on_device": true},
		}},
	})
	started := call(http.MethodPost, "/api/v2/playback/start", string(raw))
	var body map[string]any
	if started.Code != 201 || json.Unmarshal(started.Body.Bytes(), &body) != nil {
		t.Fatalf("start %d %s", started.Code, started.Body.String())
	}
	sessionID, _ := body["session_id"].(string)
	plan, _ := body["playback_plan"].(map[string]any)
	stream, _ := plan["stream"].(map[string]any)
	streamURL, _ := stream["url"].(string)
	want := "/api/v2/playback/transcode/" + sessionID + "/master.m3u8"
	if streamURL != want || plan["delivery"] != "server_transcode_hls" {
		t.Fatalf("transcode plan %s", started.Body.String())
	}
	master := call(http.MethodGet, streamURL, "")
	if master.Code != 200 || !strings.Contains(master.Body.String(), "segment/base~index.m3u8") {
		t.Fatalf("master %d %s", master.Code, master.Body.String())
	}
	variant := call(http.MethodGet, "/api/v2/playback/transcode/"+sessionID+"/segment/base~index.m3u8", "")
	if variant.Code != 200 || !strings.Contains(variant.Body.String(), "variant playlist") {
		t.Fatalf("variant %d %s", variant.Code, variant.Body.String())
	}
}

// slotRerankPlayback records the exact release of every prepare so a test
// can prove a bound offer never substitutes the slot's new representative.
type slotRerankPlayback struct {
	*fakePlayback
	source    localRevisionFile
	mu        sync.Mutex
	exactSeen []string
	withdrawn bool
}

func (p *slotRerankPlayback) PrepareSurface(ctx context.Context, u *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	p.mu.Lock()
	if exact {
		p.exactSeen = append(p.exactSeen, release)
	}
	withdrawn := p.withdrawn
	p.mu.Unlock()
	if exact && withdrawn && release == "rel-a" {
		return nil, core.ErrNotAvailable
	}
	ps, err := p.fakePlayback.Prepare(ctx, u, key, caps)
	if err != nil {
		return ps, err
	}
	ps.Source = p.source
	id := release
	if id == "" {
		id = "rel-b"
	}
	ps.Resolution = &core.Resolution{Release: core.Release{ID: id}}
	ps.Info = core.MediaInfo{Container: "mp4", Duration: 10 * time.Minute, Streams: []core.StreamInfo{{Type: "audio", Codec: "aac", Language: "eng", Channels: 2, Default: true}}}
	return ps, nil
}

func (p *slotRerankPlayback) exactOpened() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.exactSeen...)
}

// TestSiloExplicitOfferSurvivesStopAndSlotRerank binds a populated explicit
// slot row to its displayed representative at /watch issuance: after the
// slot menu reranks to another release, Play still opens the shown file,
// a stop + immediate resume reuses the same file ID, and withdrawing the
// bound release fails unavailable without substituting or leaking a session.
func TestSiloExplicitOfferSurvivesStopAndSlotRerank(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	path := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(path, []byte("original source"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fake := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	playback := &slotRerankPlayback{fakePlayback: fake, source: localRevisionFile{file}}
	progress := state.New(db, state.Options{})
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	key := core.MovieKey(166)
	slotID := core.VersionSelectorPrefix + "dGVzdA"
	var repMu sync.Mutex
	currentRep := "rel-a"
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, item core.RatingKey) (*core.Title, error) {
		if item != key {
			return nil, core.ErrNotFound
		}
		return &core.Title{Key: item, Type: core.TypeMovie, Title: "Abzurdah"}, nil
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
		DB: db, Events: events, Playback: playback, Lookup: lookup, MediaLookup: lookup,
		ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 }, Progress: progress,
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
			repMu.Lock()
			defer repMu.Unlock()
			return []core.ReleaseVariant{{ID: slotID, Release: core.Release{ID: currentRep, Info: core.ReleaseInfo{Height: 2160}}, Info: core.MediaInfo{Estimated: true, Container: "mkv"}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	handles, err := NewVersionHandles(db, broker, "silo", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	offers, err := NewSourceOffers(db, broker, "silo")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.Viewer{ID: 1}
	exp := frontendtest.Experience{
		ItemFunc: func(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != key {
				return frontend.ItemDetail{}, frontend.ErrNotFound
			}
			return frontend.ItemDetail{
				Title: frontend.Title{Key: key, Type: core.TypeMovie, Title: "Abzurdah", Year: 2015},
				Versions: []frontend.Version{{
					ID: slotID, Representative: "rel-a",
					Media:        core.MediaInfo{Estimated: true},
					DisplayFacts: &core.VersionDisplayFacts{Height: 2160, VideoCodec: "hevc", Source: "remux", Group: "FRAMESTOR", DynamicRange: "DV"},
				}},
			}, nil
		},
	}
	inst, err := (silo.Frontend{MachineID: "silo-rerank"}).Mount(ctx, frontend.Host{
		Identity:       offerAdmissionIdentity{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }}, expires: time.Now().Add(time.Hour)},
		Experience:     exp,
		Sessions:       broker,
		Capabilities:   frontendtest.Capabilities{},
		SourceOffers:   offers,
		VersionHandles: handles,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		r.Header.Set("X-Silo-Client", "Silo TV")
		r.Header.Set("X-Silo-Client-Version", "1.0")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	guid := ids.RatingKeyGUID(key)
	watch := call(http.MethodGet, "/api/v2/watch/"+guid, "")
	var watched struct {
		Versions []struct {
			FileID string `json:"file_id"`
		} `json:"versions"`
	}
	if watch.Code != 200 || json.Unmarshal(watch.Body.Bytes(), &watched) != nil || len(watched.Versions) != 1 || watched.Versions[0].FileID == "" {
		t.Fatalf("watch %d %s", watch.Code, watch.Body.String())
	}
	for _, want := range []string{`"source_type":"remux"`, `"release_group":"FRAMESTOR"`, `"dynamic_range":"DV"`, `"estimated":true`} {
		if !strings.Contains(watch.Body.String(), want) {
			t.Fatalf("watch missing %s: %s", want, watch.Body.String())
		}
	}
	caps := call(http.MethodGet, "/api/v2/playback/capabilities", "")
	var discovery struct {
		Installation string `json:"installation_id"`
	}
	if caps.Code != 200 || json.Unmarshal(caps.Body.Bytes(), &discovery) != nil || discovery.Installation == "" {
		t.Fatalf("caps %d %s", caps.Code, caps.Body.String())
	}
	play := func(position float64, attempt string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{
			"protocol_version": 3, "file_id": watched.Versions[0].FileID,
			"installation_id": discovery.Installation, "playback_attempt_id": attempt,
			"start_position": position,
		})
		return call(http.MethodPost, "/api/v2/playback/start", string(raw))
	}
	startOK := func(position float64, attempt string) string {
		w := play(position, attempt)
		var body map[string]any
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("start %s: %d %s", attempt, w.Code, w.Body.String())
		}
		plan, _ := body["playback_plan"].(map[string]any)
		timeline, _ := plan["timeline"].(map[string]any)
		if timeline["source_start_seconds"] != position {
			raw, _ := json.Marshal(timeline)
			t.Fatalf("start %s timeline %s want position %v", attempt, raw, position)
		}
		sessionID, _ := body["session_id"].(string)
		return sessionID
	}
	// The slot menu reranks to a different representative after issuance.
	repMu.Lock()
	currentRep = "rel-b"
	repMu.Unlock()

	first := startOK(90, "rerank-1")
	sample, _ := json.Marshal(map[string]any{
		"installation_id": discovery.Installation, "position": 90, "sequence": 1, "is_paused": false, "stop_id": "stop-rerank-1",
	})
	stopped := call(http.MethodDelete, "/api/v2/playback/"+first, string(sample))
	if stopped.Code != 200 {
		t.Fatalf("stop %d %s", stopped.Code, stopped.Body.String())
	}
	// Immediate resume on the same file ID still opens the shown release.
	second := startOK(90, "rerank-2")
	sample, _ = json.Marshal(map[string]any{
		"installation_id": discovery.Installation, "position": 95, "sequence": 2, "is_paused": false, "stop_id": "stop-rerank-2",
	})
	if stopped := call(http.MethodDelete, "/api/v2/playback/"+second, string(sample)); stopped.Code != 200 {
		t.Fatalf("stop2 %d %s", stopped.Code, stopped.Body.String())
	}
	for _, opened := range playback.exactOpened() {
		if opened != "rel-a" {
			t.Fatalf("exact prepare opened %q, want only rel-a (%v)", opened, playback.exactOpened())
		}
	}
	// Withdrawing the bound release fails unavailable: no substitution.
	playback.mu.Lock()
	playback.withdrawn = true
	playback.mu.Unlock()
	failed := play(90, "rerank-3")
	if failed.Code != http.StatusConflict || !strings.Contains(failed.Body.String(), "This version can't play right now") {
		t.Fatalf("withdrawn start %d %s", failed.Code, failed.Body.String())
	}
	for _, opened := range playback.exactOpened() {
		if opened != "rel-a" {
			t.Fatalf("exact prepare opened %q after withdrawal, want only rel-a (%v)", opened, playback.exactOpened())
		}
	}
	if sessions := fake.Sessions(); len(sessions) != 0 {
		t.Fatalf("leaked playback sessions after stop+failed start: %d", len(sessions))
	}
}

// TestSiloAutoOfferPinsConcreteFile is the NV-5 binding in both Auto shapes:
// a populated Auto row (slot0 filled with rel-a) issues a concrete handle, so
// after the slot reranks to rel-b a track-switch restart still opens rel-a
// and a withdrawn rel-a fails unavailable with no substitution; a placeholder
// Auto first Play returns a concrete effective_media_file_id for the file
// actually opened, and restarting with that pin opens the same file exactly.
func TestSiloAutoOfferPinsConcreteFile(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	path := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(path, []byte("original source"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fake := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	playback := &slotRerankPlayback{fakePlayback: fake, source: localRevisionFile{file}}
	progress := state.New(db, state.Options{})
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	key := core.MovieKey(177)
	var repMu sync.Mutex
	currentRep := "rel-a"
	key2 := core.MovieKey(178)
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, item core.RatingKey) (*core.Title, error) {
		if item != key && item != key2 {
			return nil, core.ErrNotFound
		}
		return &core.Title{Key: item, Type: core.TypeMovie, Title: "Auto Pin"}, nil
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
		DB: db, Events: events, Playback: playback, Lookup: lookup, MediaLookup: lookup,
		ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 }, Progress: progress,
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
			repMu.Lock()
			defer repMu.Unlock()
			return []core.ReleaseVariant{{ID: core.KindAutoVersionID, Release: core.Release{ID: currentRep, Info: core.ReleaseInfo{Height: 2160}}, Info: core.MediaInfo{Estimated: true, Container: "mkv"}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	handles, err := NewVersionHandles(db, broker, "silo", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	offers, err := NewSourceOffers(db, broker, "silo")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.Viewer{ID: 1}
	// placeholder toggles the projected Auto row between logical and populated.
	var rowMu sync.Mutex
	placeholder := false
	exp := frontendtest.Experience{
		ItemFunc: func(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != key && req.Key != key2 {
				return frontend.ItemDetail{}, frontend.ErrNotFound
			}
			rep := "rel-a"
			rowMu.Lock()
			if placeholder {
				rep = ""
			}
			rowMu.Unlock()
			return frontend.ItemDetail{
				Title: frontend.Title{Key: req.Key, Type: core.TypeMovie, Title: "Auto Pin", Year: 2024},
				Versions: []frontend.Version{{
					ID: core.KindAutoVersionID, Representative: rep,
					Media: core.MediaInfo{Estimated: true},
				}},
			}, nil
		},
	}
	inst, err := (silo.Frontend{MachineID: "silo-auto-pin"}).Mount(ctx, frontend.Host{
		Identity:       offerAdmissionIdentity{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }}, expires: time.Now().Add(time.Hour)},
		Experience:     exp,
		Sessions:       broker,
		Capabilities:   frontendtest.Capabilities{},
		SourceOffers:   offers,
		VersionHandles: handles,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		r.Header.Set("X-Silo-Client", "Silo TV")
		r.Header.Set("X-Silo-Client-Version", "1.0")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	guid := ids.RatingKeyGUID(key)
	watchFileID := func(itemGUID string) string {
		w := call(http.MethodGet, "/api/v2/watch/"+itemGUID, "")
		var watched struct {
			Versions []struct {
				FileID string `json:"file_id"`
			} `json:"versions"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &watched) != nil || len(watched.Versions) != 1 || watched.Versions[0].FileID == "" {
			t.Fatalf("watch %d %s", w.Code, w.Body.String())
		}
		return watched.Versions[0].FileID
	}
	caps := call(http.MethodGet, "/api/v2/playback/capabilities", "")
	var discovery struct {
		Installation string `json:"installation_id"`
	}
	if caps.Code != 200 || json.Unmarshal(caps.Body.Bytes(), &discovery) != nil || discovery.Installation == "" {
		t.Fatalf("caps %d %s", caps.Code, caps.Body.String())
	}
	play := func(fileID, attempt string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{
			"protocol_version": 3, "file_id": fileID,
			"installation_id": discovery.Installation, "playback_attempt_id": attempt,
			"start_position": 90,
		})
		return call(http.MethodPost, "/api/v2/playback/start", string(raw))
	}
	startOK := func(fileID, attempt string) (sessionID, effective string) {
		w := play(fileID, attempt)
		var body map[string]any
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("start %s: %d %s", attempt, w.Code, w.Body.String())
		}
		plan, _ := body["playback_plan"].(map[string]any)
		effective, _ = plan["effective_media_file_id"].(string)
		sessionID, _ = body["session_id"].(string)
		return sessionID, effective
	}
	stop := func(sessionID, tag string) {
		sample, _ := json.Marshal(map[string]any{
			"installation_id": discovery.Installation, "position": 95, "sequence": 1, "is_paused": false, "stop_id": tag,
		})
		if w := call(http.MethodDelete, "/api/v2/playback/"+sessionID, string(sample)); w.Code != 200 {
			t.Fatalf("stop %s %d %s", tag, w.Code, w.Body.String())
		}
	}

	// Populated Auto: watch issues the concrete rel-a handle; after the menu
	// reranks to rel-b, restart on that file id still opens rel-a exactly.
	populatedID := watchFileID(guid)
	repMu.Lock()
	currentRep = "rel-b"
	repMu.Unlock()
	sess, effective := startOK(populatedID, "auto-pop-1")
	if effective != populatedID {
		t.Fatalf("populated Auto effective = %q, want requested %q", effective, populatedID)
	}
	stop(sess, "stop-auto-pop-1")
	sess, _ = startOK(populatedID, "auto-pop-2")
	stop(sess, "stop-auto-pop-2")
	for _, opened := range playback.exactOpened() {
		if opened != "rel-a" {
			t.Fatalf("populated Auto opened %q, want only rel-a (%v)", opened, playback.exactOpened())
		}
	}
	// Withdrawn bound file: typed unavailable, no substitution.
	playback.mu.Lock()
	playback.withdrawn = true
	playback.mu.Unlock()
	if w := play(populatedID, "auto-pop-3"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "This version can't play right now") {
		t.Fatalf("withdrawn populated Auto start %d %s", w.Code, w.Body.String())
	}
	playback.mu.Lock()
	playback.withdrawn = false
	playback.mu.Unlock()

	// Placeholder Auto: first Play is logical, so the start must return a
	// concrete effective pin for the file actually opened (rel-b in the fake),
	// and a restart with that pin opens rel-b exactly.
	rowMu.Lock()
	placeholder = true
	rowMu.Unlock()
	logicalID := watchFileID(ids.RatingKeyGUID(key2))
	if logicalID == populatedID {
		t.Fatalf("placeholder Auto reissued the concrete handle, want a distinct logical id")
	}
	sess, pin := startOK(logicalID, "auto-place-1")
	if pin == "" || pin == logicalID {
		t.Fatalf("placeholder Auto effective = %q, want a new concrete pin (requested %q)", pin, logicalID)
	}
	stop(sess, "stop-auto-place-1")
	// The placeholder menu projects only logical Auto, but a watch naming the
	// bound pin must still carry that exact row so a restart can find it.
	boundWatch := call(http.MethodGet, "/api/v2/watch/"+ids.RatingKeyGUID(key2)+"?file_id="+pin, "")
	var boundBody struct {
		Versions []struct {
			FileID string `json:"file_id"`
		} `json:"versions"`
	}
	if boundWatch.Code != 200 || json.Unmarshal(boundWatch.Body.Bytes(), &boundBody) != nil {
		t.Fatalf("bound watch %d %s", boundWatch.Code, boundWatch.Body.String())
	}
	foundPin := false
	for _, v := range boundBody.Versions {
		if v.FileID == pin {
			foundPin = true
		}
	}
	if !foundPin {
		t.Fatalf("bound watch missing pin row %q in %s", pin, boundWatch.Body.String())
	}
	sess, effective2 := startOK(pin, "auto-place-2")
	stop(sess, "stop-auto-place-2")
	if effective2 != pin {
		t.Fatalf("pin restart effective = %q, want %q", effective2, pin)
	}
	opened := playback.exactOpened()
	if len(opened) == 0 || opened[len(opened)-1] != "rel-b" {
		t.Fatalf("pin restart opened %v, want last exactly rel-b", opened)
	}
	if sessions := fake.Sessions(); len(sessions) != 0 {
		t.Fatalf("leaked playback sessions: %d", len(sessions))
	}
}
