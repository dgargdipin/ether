package mediabrowser

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/conform/openapi/spectest"
	"github.com/braedonsaunders/ether/internal/core"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"

	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestMediaDetailsPreserveChapterAndInterlaceMetadata(t *testing.T) {
	media := frontend.MediaInfo{Chapters: []core.Chapter{{Title: "Opening", Start: 15 * time.Second}}, Streams: []frontend.StreamInfo{{Type: "video", Index: 0, Interlaced: true}, {Type: "audio", Index: 1}}}
	source := map[string]any{}
	addChapters(source, media)
	chapters := source["Chapters"].([]any)
	chapter := chapters[0].(map[string]any)
	if chapter["Name"] != "Opening" || chapter["StartPositionTicks"] != int64(150000000) {
		t.Fatal(chapter)
	}
	streams := mediaStreams(media.Streams)
	if streams[0].(map[string]any)["IsInterlaced"] != true {
		t.Fatal(streams)
	}
	if streams[1].(map[string]any)["IsInterlaced"] != false {
		t.Fatal(streams)
	}
}

func TestMediaStreamUsesReportedDispositions(t *testing.T) {
	yes, no := true, false
	streams := mediaStreams([]frontend.StreamInfo{{Type: "audio", Default: true, DefaultDisposition: &no, ForcedDisposition: &yes, HearingImpaired: &yes, Original: &yes}})
	got := streams[0].(map[string]any)
	if got["IsDefault"] != false || got["IsForced"] != true || got["IsHearingImpaired"] != true || got["IsOriginal"] != true {
		t.Fatal(got)
	}
}

func TestStreamCapacityResponseIncludesRetryDelay(t *testing.T) {
	w := httptest.NewRecorder()
	streamError("jellyfin", w, &frontend.TranscodeCapacityError{RetryAfter: 1500 * time.Millisecond})
	if w.Code != 503 || w.Header().Get("Retry-After") != "2" {
		t.Fatal(w.Code, w.Header())
	}
}

func TestStreamErrorPreparingQueuedDownloadNotMaskedAsNotFound(t *testing.T) {
	err := &frontend.PreparingError{RetryAfter: 5 * time.Second, Err: &frontend.UncachedError{Err: frontend.ErrDownloadQueued}}
	if noCompatibleStream(err) {
		t.Fatal("noCompatibleStream(preparing+queued) = true, want false")
	}
	for _, proto := range []frontend.Protocol{"jellyfin", "emby"} {
		w := httptest.NewRecorder()
		streamError(proto, w, err)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" || w.Header().Get("X-Ether-Media-Error") != "preparing" {
			t.Fatalf("%s streamError(preparing+queued) = %d %v %s", proto, w.Code, w.Header(), w.Body.String())
		}
		w2 := httptest.NewRecorder()
		streamError(proto, w2, &frontend.PreparingError{RetryAfter: 5 * time.Second, Err: &frontend.UncachedError{Err: &frontend.DownloadQueuedError{Provider: "TorBox", ActiveDownloads: 3, Err: frontend.ErrDownloadQueued}}})
		if w2.Code != http.StatusServiceUnavailable || !strings.Contains(w2.Body.String(), "Getting playback ready…") {
			t.Fatalf("%s streamError(queued behind) = %d %s", proto, w2.Code, w2.Body.String())
		}
	}
}

type detailedPluginRejection struct{ reason core.PlaybackRejectionReason }

func (e *detailedPluginRejection) Error() string { return core.ErrKindCandidatesRejected.Error() }
func (e *detailedPluginRejection) Unwrap() error { return core.ErrKindCandidatesRejected }
func (e *detailedPluginRejection) PlaybackProblemReason() core.PlaybackRejectionReason {
	return e.reason
}

func TestJellyfinStreamErrorIncludesSafePluginRejectionDetail(t *testing.T) {
	err := &detailedPluginRejection{reason: core.PlaybackRejectionSceneDateMismatch}
	w := httptest.NewRecorder()
	streamError("jellyfin", w, err)
	if w.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(w.Body.String(), "This title can't play right now. Try again in a few minutes.") {
		t.Fatalf("Jellyfin rejection = %d %q", w.Code, w.Body.String())
	}
}

func TestPlaybackInfoEstimatesAndOpens(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	var calls []string
	sessions := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		if req.Viewer != viewer || req.Protocol != "jellyfin" || req.Item != 5 || req.Intent.Options.DirectStream || req.Intent.AllowTranscoding == nil || *req.Intent.AllowTranscoding {
			t.Fatal(req)
		}
		if req.Intent.Estimate {
			calls = append(calls, "estimate")
		} else {
			calls = append(calls, "plan")
		}
		tag := ""
		if !req.Intent.Estimate {
			tag = "source-revision"
		}
		return frontend.PlayPlan{ID: "plan", Estimated: req.Intent.Estimate, Media: frontend.MediaInfo{Container: "mp4"}, Decision: frontend.Decision{Kind: "directplay"}, DirectPlay: true, ETag: tag}, nil
	}, OpenFunc: func(_ context.Context, req frontend.OpenRequest) (frontend.Session, error) {
		calls = append(calls, "open")
		return frontend.Session{ID: "session"}, nil
	}, StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, id string, _ frontend.StreamRequest) (string, error) {
		calls = append(calls, "stream")
		return "/sessions/media/path/grant/direct", nil
	}}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Sessions: sessions, Capabilities: frontendtest.Capabilities{}, SurfaceURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/jellyfin", nil }})
	if err != nil {
		t.Fatal(err)
	}
	path := "/jellyfin/Items/" + ids.RatingKeyGUID(5) + "/PlaybackInfo"
	call := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	w := call(`{"IsPlayback":false,"EnableDirectStream":false,"EnableTranscoding":false}`)
	if w.Code != 200 || strings.Join(calls, ",") != "estimate" || !strings.Contains(w.Body.String(), `"SupportsDirectPlay":true`) || !strings.Contains(w.Body.String(), `"SupportsTranscoding":false`) {
		t.Fatal(w.Code, w.Body.String(), calls)
	}
	if doc := spectest.Document(t, "jellyfin"); doc != nil {
		if e := doc.Validate("POST", strings.TrimPrefix(path, "/jellyfin"), w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); e != nil {
			t.Fatal(e)
		}
	}
	if w := call(`{"IsPlayback":true,"EnableDirectStream":false,"EnableTranscoding":false}`); w.Code != 200 || strings.Join(calls, ",") != "estimate,plan,open,stream" || !strings.Contains(w.Body.String(), "https://ether.example/jellyfin/sessions/media/") || !strings.Contains(w.Body.String(), `"ETag":"source-revision"`) {
		t.Fatal(w.Code, w.Body.String(), calls)
	}
}

func TestPlaybackInfoExplicitEstimateCarriesSourceFacts(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	broker := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		if !req.Intent.Estimate {
			t.Fatal("estimate resolved a release")
		}
		return frontend.PlayPlan{Estimated: true, Media: frontend.MediaInfo{Estimated: true, Container: "mkv", Size: 1203120000, FileSize: 1203120000, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264"}}}}, nil
	}}
	for _, front := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		inst, err := front.Mount(context.Background(), frontend.Host{Identity: identity, Sessions: broker, Capabilities: frontendtest.Capabilities{}})
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{"POST", "GET"} {
			body := `{"IsPlayback":false}`
			if method == "GET" {
				body = ""
			}
			r := httptest.NewRequest(method, "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(body))
			r.Header.Set("X-Emby-Token", "grant")
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"Container":"mkv"`) || !strings.Contains(w.Body.String(), `"Size":1203120000`) || !strings.Contains(w.Body.String(), `"Codec":"h264"`) || !strings.Contains(w.Body.String(), `"SupportsProbing":false`) {
				t.Fatal(w.Code, w.Body.String())
			}
		}
	}
}

func TestTimelineReportsAndStops(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	var states []string
	var observations []frontend.Timeline
	sessions := frontendtest.Sessions{ReportFunc: func(_ context.Context, a frontend.SessionAccess, id string, timeline frontend.Timeline) error {
		if a.Viewer != viewer || id != "session" || timeline.Position.Milliseconds() != 1000 {
			t.Fatal(a, id, timeline)
		}
		states = append(states, timeline.State)
		observations = append(observations, timeline)
		return nil
	}, StopFunc: func(_ context.Context, _ frontend.SessionAccess, id string) error {
		states = append(states, "stop")
		return nil
	}}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	doc := spectest.Document(t, "jellyfin")
	for _, p := range []string{"/Sessions/Playing/Progress", "/Sessions/Playing/Stopped"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", p, strings.NewReader(`{"PlaySessionId":"session","PositionTicks":10000000}`))
		r.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatal(w.Code, w.Body.String())
		}
		if doc != nil {
			if e := doc.Validate("POST", p, w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); e != nil {
				t.Fatal(e)
			}
		}
	}
	if strings.Join(states, ",") != "playing,stopped,stop" {
		t.Fatal(states)
	}
	for _, body := range []string{
		`{"PlaySessionId":"session","PositionTicks":10000000,"EventName":"timeupdate"}`,
		`{"PlaySessionId":"session","PositionTicks":10000000,"SubtitleStreamIndex":-1,"AudioStreamIndex":1,"EventName":"timeupdate"}`,
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/Sessions/Playing/Progress", strings.NewReader(body))
		r.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	absent, off := observations[len(observations)-2], observations[len(observations)-1]
	if absent.SubtitleStreamIndex != nil || absent.AudioStreamIndex != nil || off.SubtitleStreamIndex == nil || *off.SubtitleStreamIndex != -1 || off.AudioStreamIndex == nil || *off.AudioStreamIndex != 1 {
		t.Fatal("selection presence lost", absent, off)
	}

}

func TestInfuseTimelineRecordsFileSourceWithoutBrokerSession(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	item := frontend.RatingKey(5)
	guid := ids.RatingKeyGUID(item)
	var reports []frontend.Timeline
	sessions := frontendtest.Sessions{
		ReportFunc: func(context.Context, frontend.SessionAccess, string, frontend.Timeline) error {
			return frontend.ErrNotFound
		},
		ReportItemFunc: func(_ context.Context, a frontend.SessionAccess, key frontend.RatingKey, timeline frontend.Timeline) error {
			if a.Viewer != viewer || a.Device.ID != "appletv" || key != item {
				t.Fatal(a, key)
			}
			reports = append(reports, timeline)
			return nil
		},
	}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"PlaySessionId":"infuse-session","ItemId":"` + guid + `","MediaSourceId":"` + guid + `","PositionTicks":17450000000,"RunTimeTicks":36000000000,"IsPaused":true,"PlayMethod":"DirectStream"}`
	for _, path := range []string{"/Sessions/Playing/Progress", "/Sessions/Playing/Stopped"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Device-Id", "appletv")
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatal(path, w.Code, w.Body.String())
		}
	}
	if len(reports) != 2 || reports[0].State != "paused" || reports[0].Position != 1745*time.Second || reports[0].Duration != time.Hour || reports[0].PlaybackID != "infuse-session" || reports[1].State != "stopped" {
		t.Fatal(reports)
	}
	user, err := ids.GUID(ids.User, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("DELETE", "/Users/"+user+"/PlayingItems/"+guid, nil)
	r.Header.Set("X-Emby-Token", "grant")
	r.Header.Set("X-Emby-Device-Id", "appletv")
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 204 || len(reports) != 3 || reports[2].State != "stopped" || reports[2].PlaybackID != "" {
		t.Fatal(w.Code, reports)
	}
}

func TestPlaybackInfoWithoutSourceUsesProtocolError(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	for _, planErr := range []error{nil, frontend.ErrNotFound, frontend.ErrNotAvailable, &frontend.NoCompatiblePathError{}} {
		sessions := frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			if planErr != nil {
				return frontend.PlayPlan{}, planErr
			}
			return frontend.PlayPlan{Estimated: true, Media: frontend.MediaInfo{Estimated: true}}, nil
		}}
		host := frontend.Host{Identity: ident, Sessions: sessions, Capabilities: frontendtest.Capabilities{}}
		inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), host)
		if err != nil {
			t.Fatal(err)
		}
		emby, err := (Emby{MachineID: "test"}).Mount(context.Background(), host)
		if err != nil {
			t.Fatal(err)
		}
		uri := "/Items/" + ids.RatingKeyGUID(5) + "/PlaybackInfo"
		for _, surface := range []frontend.Instance{inst, emby} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", uri, strings.NewReader(`{"IsPlayback":true}`))
			r.Header.Set("X-Emby-Token", "grant")
			surface.Handler().ServeHTTP(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"ErrorCode":"NoCompatibleStream"`) || !strings.Contains(w.Body.String(), `"MediaSources":[]`) {
				t.Fatal(planErr, w.Code, w.Body.String())
			}
		}

		r := httptest.NewRequest("POST", uri, strings.NewReader(`{"IsPlayback":true}`))
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Client", "Jellyfin Roku")
		r.Header.Set("X-Emby-Client-Version", "3.2.4")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusUnprocessableEntity || w.Body.Len() != 0 || w.Header().Get("X-Application-Error-Code") != "NoCompatibleStream" {
			t.Fatalf("Roku PlaybackInfo: status=%d body=%q", w.Code, w.Body.String())
		}
	}
}

func TestStreamAliasChecksSessionItemAndOmitsCredential(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	calls := 0
	sessions := frontendtest.Sessions{SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
		return []frontend.Session{{ID: "session", Item: 5, Protocol: "jellyfin", Device: frontend.Device{ID: "tv"}}}, nil
	}, StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, id string, req frontend.StreamRequest) (string, error) {
		calls++
		if id != "session" || req.Format != frontend.StreamHLS {
			t.Fatal(id, req)
		}
		return "/sessions/media/session/scoped/index.m3u8", nil
	}, ServeMediaFunc: func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sessions/media/session/scoped/index.m3u8" || strings.Contains(r.URL.RawQuery, "secret") {
			t.Fatalf("unexpected internal URL %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-ENDLIST\n"))
	}}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	call := func(key frontend.RatingKey) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/jellyfin/Videos/"+ids.RatingKeyGUID(key)+"/master.m3u8?PlaySessionId=session&api_key=secret", nil)
		r.Header.Set("X-Emby-Device-Id", "tv")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	if w := call(6); w.Code != 404 || calls != 0 {
		t.Fatal(w.Code, calls)
	}
	if w := call(5); w.Code != http.StatusOK || calls != 1 || w.Header().Get("Location") != "" {
		t.Fatal(w.Code, w.Header(), calls)
	}
}

func TestPlaybackQueryPassesSelectionsAndVerifiedPeer(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	capsCalled := false
	planned := false
	capabilities := frontendtest.Capabilities{BuildFunc: func(ctx context.Context, r frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
		ip, ok := frontend.ClientIP(ctx)
		if !ok || ip.String() != "192.0.2.1" || r.Profile.MaxStreamingBitrate != 4000000 {
			t.Fatal(ip, r.Profile)
		}
		capsCalled = true
		return frontend.CapabilityResult{}, nil
	}}
	broker := frontendtest.Sessions{PlanFunc: func(_ context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
		if r.Intent.Position != 2*time.Second || r.Intent.Options.AudioStream != 3 || r.Intent.Options.SubtitleStream != -1 || !r.Intent.AudioSet || !r.Intent.SubtitleSet || r.Intent.AllowTranscoding == nil || *r.Intent.AllowTranscoding {
			t.Fatal(r.Intent)
		}
		planned = true
		return frontend.PlayPlan{Estimated: true}, nil
	}}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Sessions: broker, Capabilities: capabilities, ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true }})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo?startTimeTicks=20000000&audioStreamIndex=3&subtitleStreamIndex=-1&maxStreamingBitrate=4000000&enableTranscoding=false", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("X-Emby-Token", "grant")
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !capsCalled || !planned {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestVersionSelectionDelegatesToBroker(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	var version string
	var keepVersion bool
	broker := frontendtest.Sessions{PlanFunc: func(_ context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
		version, keepVersion = r.Version, r.Intent.KeepVersion
		return frontend.PlayPlan{Estimated: true}, nil
	}}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Sessions: broker, Capabilities: frontendtest.Capabilities{}, VersionHandles: &testVersionHandles{item: 5, handle: "variant-1"}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo?MediaSourceId=variant-1", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("X-Emby-Token", "grant")
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || version != "variant-1" || !keepVersion {
		t.Fatal(w.Code, version, w.Body.String())
	}
}

func TestSessionBusyReturnsRetryAfterOnPlaybackAndStream(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	broker := frontendtest.Sessions{
		PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{ID: "plan", Decision: frontend.Decision{Kind: "directplay"}}, nil
		},
		OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "private-session"}, nil
		},
		StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
			return "", &frontend.SessionBusyError{RetryAfter: 1500 * time.Millisecond}
		},
		SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
			return []frontend.Session{{ID: "private-session", Item: 5, Protocol: "jellyfin", Device: frontend.Device{ID: "tv"}}}, nil
		},
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity, Sessions: broker, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	id := ids.RatingKeyGUID(5)
	for _, tc := range []struct{ method, path, body string }{{"POST", "/Items/" + id + "/PlaybackInfo", `{"IsPlayback":true}`}, {"GET", "/Videos/" + id + "/stream?PlaySessionId=private-session", ""}} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("X-Emby-Token", "account-secret")
		req.Header.Set("X-Emby-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		if w.Code != 503 || w.Header().Get("Retry-After") != "2" || strings.Contains(w.Body.String(), "account-secret") || strings.Contains(w.Body.String(), "private-session") {
			t.Fatal(w.Code, w.Header(), w.Body.String())
		}
	}
}

func TestJellyfinPlaybackInfoNamesProbedVideoSource(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	no := false
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	experience := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Buck Bunny"}}, nil
	}}
	sessions := frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
		return frontend.PlayPlan{ID: "plan", Media: frontend.MediaInfo{Container: "mp4", Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", DolbyVisionConfigurationPresent: &no, HDR10Plus: &no}, {Type: "audio", Language: "eng"}}}, Decision: frontend.Decision{Kind: "directplay"}, DirectPlay: true}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: sessions, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":false,"DeviceProfile":{"AlwaysUseMostCompatibleTranscodingProfile":true}}`))
	r.Header.Set("X-Emby-Token", "grant")
	inst.Handler().ServeHTTP(w, r)
	for _, want := range []string{`"Name":"Buck Bunny"`, `"VideoType":"VideoFile"`, `"UseMostCompatibleTranscodingProfile":true`, `"VideoRange":"SDR"`, `"LocalizedLanguage":"English"`} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatal(want, w.Code, w.Body.String())
		}
	}
}

func TestInfuseEstimatePlaybackInfoAdvertisesStaticDirect(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	sessions := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		if !req.Intent.Estimate {
			t.Fatal("estimate resolved a release")
		}
		return frontend.PlayPlan{Estimated: true, DirectPlay: false, DirectStream: true, Transcoding: true, Decision: frontend.Decision{Kind: "copy"}}, nil
	}, OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
		t.Fatal("estimate opened playback")
		return frontend.Session{}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity, Sessions: sessions, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("Authorization", `MediaBrowser Client="Infuse-Direct", Device="AppleTV", DeviceId="appletv", Version="8.5.9", Token="grant"`)
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	var body struct {
		MediaSources []struct {
			SupportsDirectPlay   bool
			SupportsDirectStream bool
			Protocol             string
			IsRemote             bool
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.MediaSources) != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	src := body.MediaSources[0]
	if !src.SupportsDirectPlay || !src.SupportsDirectStream || src.Protocol != "File" || src.IsRemote {
		t.Fatal(w.Body.String())
	}
}

func TestInfuseTranscodeResumePlaybackInfoDoesNot503(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	sessions := frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
		return frontend.PlayPlan{ID: "plan", DirectPlay: false, DirectStream: false, Transcoding: true, Decision: frontend.Decision{Kind: "transcode"}}, nil
	}, OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
		return frontend.Session{ID: "session"}, nil
	}, StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
		return "", errors.New("hls failed")
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity, Sessions: sessions, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":true,"StartTimeTicks":23000000000}`))
	r.Header.Set("Authorization", `MediaBrowser Client="Infuse-Direct", Device="AppleTV", DeviceId="appletv", Version="8.5.9", Token="grant"`)
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	var body struct {
		MediaSources []struct {
			SupportsDirectPlay   bool
			SupportsDirectStream bool
			Protocol             string
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.MediaSources) != 1 || !body.MediaSources[0].SupportsDirectPlay || !body.MediaSources[0].SupportsDirectStream || body.MediaSources[0].Protocol != "File" {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestPlayingPingKeepsSessionAlive(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	var kept string
	var reports int
	sessions := frontendtest.Sessions{
		KeepAliveFunc: func(_ context.Context, access frontend.SessionAccess, id string) error {
			if access.Viewer != viewer || access.Protocol != "jellyfin" {
				t.Fatalf("unexpected session access: %+v", access)
			}
			kept = id
			return nil
		},
		ReportFunc: func(context.Context, frontend.SessionAccess, string, frontend.Timeline) error {
			reports++
			return nil
		},
	}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return viewer, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query, body, want string
		status                  int
	}{
		{"query", "?playSessionId=abc", "", "abc", http.StatusNoContent},
		{"body fallback", "", `{"PlaySessionId":"def","PositionTicks":123}`, "def", http.StatusNoContent},
		{"query takes precedence", "?PlaySessionId=abc", `{"PlaySessionId":"def"}`, "abc", http.StatusNoContent},
		{"missing session", "", "", "", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept = ""
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Ping"+tc.query, strings.NewReader(tc.body))
			r.Header.Set("X-Emby-Token", "grant")
			inst.Handler().ServeHTTP(w, r)
			if w.Code != tc.status || kept != tc.want || reports != 0 {
				t.Fatalf("ping status=%d kept=%q reports=%d", w.Code, kept, reports)
			}
		})
	}
}

func TestPlaybackInfoNegativeAudioIndexLeavesAudioUnset(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	var got frontend.PlayIntent
	broker := frontendtest.Sessions{PlanFunc: func(_ context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
		got = r.Intent
		return frontend.PlayPlan{Estimated: true}, nil
	}}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Sessions: broker, Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query, body string
	}{
		{"body", "", `{"IsPlayback":false,"AudioStreamIndex":-1,"SubtitleStreamIndex":-1}`},
		{"query", "?AudioStreamIndex=-1&SubtitleStreamIndex=-1", `{"IsPlayback":false,"AudioStreamIndex":2}`},
	} {
		got = frontend.PlayIntent{}
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo"+tc.query, strings.NewReader(tc.body))
		r.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 || got.AudioSet || got.Options.AudioStream != -1 || !got.SubtitleSet || got.Options.SubtitleStream != -1 {
			t.Fatalf("%s: status=%d intent=%+v", tc.name, w.Code, got)
		}
	}
}

func TestFindroidPlaybackInfoUsesAndroidCeiling(t *testing.T) {
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1}, nil
		}},
		Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			client, err := (caps.Builder{}).Build(ctx, req.Device, req.Profile, nil, req.UserAgent)
			return frontend.CapabilityResult{Client: client}, err
		}},
		Sessions: frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
			if req.Caps.MaxHeight != 1080 || req.Caps.MaxBitrateKbps != 1_000_000 {
				t.Fatalf("Findroid caps: %+v", req.Caps)
			}
			return frontend.PlayPlan{Estimated: true, Transcoding: true, Decision: frontend.Decision{Kind: "transcode"}}, nil
		}},
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	body := `{"IsPlayback":false,"DeviceProfile":{"Name":"Direct play all","MaxStreamingBitrate":1000000000,"CodecProfiles":[],"DirectPlayProfiles":[],"TranscodingProfiles":[]}}`
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(body))
	r.Header.Set("Authorization", `MediaBrowser Client="Findroid", Device="Reno11 Pro", DeviceId="phone", Version="1.2.0", Token="grant"`)
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"SupportsDirectPlay":false`) || !strings.Contains(w.Body.String(), `"Protocol":"File"`) {
		t.Fatalf("PlaybackInfo: %d %s", w.Code, w.Body.String())
	}
}

func TestFindroidPlaybackInfoOffersSeekableHLSPath(t *testing.T) {
	const master = "/sessions/media/findroid-session/scoped/master.m3u8"
	duration := 107*time.Minute + 41789*time.Millisecond
	session := frontend.Session{ID: "findroid-session", Item: 5, Protocol: "jellyfin"}
	starts := 0
	broker := frontendtest.Sessions{
		PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{
				ID: "plan", HLS: true, HTTP: true, HLSContainer: "fmp4", Transcoding: true,
				Decision: frontend.Decision{Kind: "transcode", VideoCopy: true},
				Media: frontend.MediaInfo{Container: "mkv", Duration: duration, Streams: []frontend.StreamInfo{
					{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Type: "audio", Codec: "dts", Index: 1, Channels: 8},
				}},
			}, nil
		},
		OpenFunc: func(_ context.Context, req frontend.OpenRequest) (frontend.Session, error) {
			session.Device = req.Device
			return session, nil
		},
		StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
			starts++
			if req.Format != frontend.StreamHLS || !req.FullTimeline || req.Position != 85*time.Second {
				t.Fatalf("stream request = %+v", req)
			}
			session.MediaPath = master
			return master, nil
		},
		SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
			return []frontend.Session{session}, nil
		},
	}
	host := frontend.Host{
		Sessions: broker, Capabilities: frontendtest.Capabilities{}, ClientIP: anonClientIP,
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1}, nil
		}},
		SurfaceURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/jellyfin", nil },
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	item := ids.RatingKeyGUID(5)
	r := httptest.NewRequest("POST", "/jellyfin/Items/"+item+"/PlaybackInfo", strings.NewReader(
		`{"IsPlayback":true,"StartTimeTicks":850000000,"DeviceProfile":{"Name":"Direct play all","MaxStreamingBitrate":1000000000}}`))
	r.Header.Set("Authorization", `MediaBrowser Client="Findroid", Device="Reno11 Pro", DeviceId="phone", Version="1.2.0", Token="grant"`)
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	var response struct {
		MediaSources []struct {
			Path, Protocol, TranscodingSubProtocol string
			RunTimeTicks                           int64
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || len(response.MediaSources) != 1 {
		t.Fatalf("PlaybackInfo = %d %s, decode error %v", w.Code, w.Body.String(), err)
	}
	source := response.MediaSources[0]
	if source.Path != "https://ether.example/jellyfin"+master || source.Protocol != "Http" ||
		source.TranscodingSubProtocol != "hls" || source.RunTimeTicks != duration.Nanoseconds()/100 {
		t.Fatalf("unexpected media source %+v", source)
	}
	alias := anonymousStream(inst, "jellyfin", 5, "", "&mediaSourceId="+item)
	if alias.Code != http.StatusTemporaryRedirect || alias.Header().Get("Location") != "/jellyfin"+videoHLSURL(item, master) || starts != 1 {
		t.Fatalf("static alias = %d %q, stream starts = %d", alias.Code, alias.Header().Get("Location"), starts)
	}
}
