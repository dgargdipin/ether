package mediabrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// variantEditions is a minimal frontend.Editions that serves a fixed ranked
// release list and records how often it was asked.
type variantEditions struct {
	variants []frontend.ReleaseVariant
	calls    int
}

func (e *variantEditions) Editions(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey) ([]frontend.Version, error) {
	return nil, nil
}

func (e *variantEditions) Variants(_ context.Context, _ frontend.ResolveRequest, max int) ([]frontend.ReleaseVariant, error) {
	e.calls++
	if len(e.variants) > max {
		return e.variants[:max], nil
	}
	return e.variants, nil
}

func (e *variantEditions) RefillSearchCache(*frontend.Title) <-chan struct{} { return nil }
func (e *variantEditions) Available(context.Context, frontend.RatingKey) (bool, bool) {
	return false, false
}

// variantHandles issues a deterministic handle per release id and resolves
// only ids it issued.
type variantHandles struct {
	item    frontend.RatingKey
	allowed map[string]bool
}

func newVariantHandles(item frontend.RatingKey, releases ...string) *variantHandles {
	allowed := make(map[string]bool, len(releases))
	for _, r := range releases {
		allowed[r] = true
	}
	return &variantHandles{item: item, allowed: allowed}
}

func handleFor(release string) string {
	// A stable, UUID-shaped id per release, unrelated to the release name.
	sum := 0
	for _, c := range release {
		sum = sum*31 + int(c)
	}
	return ids.RatingKeyGUID(frontend.RatingKey(1<<40 + sum))
}

func (h *variantHandles) Issue(_ context.Context, _ frontend.VersionScope, item frontend.RatingKey, release string) (string, error) {
	if item != h.item || !h.allowed[release] {
		return "", errors.New("not offered")
	}
	return handleFor(release), nil
}

func (h *variantHandles) Resolve(_ context.Context, _ frontend.VersionScope, id string) (frontend.VersionTarget, error) {
	for release := range h.allowed {
		if handleFor(release) == id {
			return frontend.VersionTarget{Item: h.item, Release: release}, nil
		}
	}
	return frontend.VersionTarget{}, errors.New("unknown handle")
}

func (h *variantHandles) MatchSession(context.Context, frontend.VersionScope, string, string) error {
	return errors.New("no session")
}

func releaseVariant(id, name string, height int, size int64) frontend.ReleaseVariant {
	info := frontend.MediaInfo{Estimated: true, Container: "mkv", Size: size, BitrateKbps: 8000, Streams: []frontend.StreamInfo{{Type: "video", Width: height * 16 / 9, Height: height}, {Type: "audio", Codec: "truehd", Channels: 8}}}
	return frontend.ReleaseVariant{
		ID:      id,
		Label:   name,
		Release: frontend.Release{ID: id, Name: name, Size: size, Info: frontend.ReleaseInfo{Height: height, VideoCodec: "hevc", Source: "webdl", AudioCodec: "truehd", Channels: "7.1"}},
		Info:    info,
	}
}

func mountVariants(t *testing.T, front frontend.Frontend, editions *variantEditions, handles *variantHandles, sessions frontendtest.Sessions, detail frontend.ItemDetail) frontend.Instance {
	t.Helper()
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	experience := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return detail, nil
	}}
	inst, err := front.Mount(context.Background(), frontend.Host{
		Identity:       identity,
		Experience:     experience,
		Sessions:       sessions,
		Capabilities:   frontendtest.Capabilities{},
		Editions:       editions,
		VersionHandles: handles,
	})
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

func TestDetailListsAutoAndReleaseVariants(t *testing.T) {
	variants := []frontend.ReleaseVariant{
		{Auto: true, Release: frontend.Release{ID: "auto-rel", Info: frontend.ReleaseInfo{Height: 1080, Source: "bluray"}}, Info: frontend.MediaInfo{Estimated: true}},
		releaseVariant("rel-2160", "4K Dolby Vision WEB-DL · TrueHD 7.1 · 17.1 GB", 2160, 18_400_000_000),
		releaseVariant("rel-1080", "1080p BluRay HEVC", 1080, 4_200_000_000),
	}
	variants[1].Release.Info.DolbyVision = true
	editions := &variantEditions{variants: variants}
	for _, tc := range []struct {
		name  string
		front frontend.Frontend
		path  string
		token string
	}{
		{"jellyfin", Jellyfin{MachineID: "test"}, "/Items/" + ids.RatingKeyGUID(5), "X-Emby-Token"},
		{"emby", Emby{MachineID: "test"}, "/Items/" + ids.RatingKeyGUID(5), "X-Emby-Token"},
	} {
		handles := newVariantHandles(5, "rel-2160", "rel-1080")
		inst := mountVariants(t, tc.front, editions, handles, frontendtest.Sessions{}, frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}})
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Header.Set(tc.token, "grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body.String())
		}
		body := w.Body.String()
		sources := mediaSourcesFrom(t, w.Body.Bytes())
		if len(sources) != 3 {
			t.Fatalf("%s: want Auto + 2 variants, got %d: %s", tc.name, len(sources), body)
		}
		if sources[0]["Name"] != "Auto" {
			t.Fatalf("%s: first source is not Auto: %v", tc.name, sources[0])
		}
		if sources[0]["Id"] != ids.RatingKeyGUID(5) {
			t.Fatalf("%s: Auto Id changed: %v", tc.name, sources[0]["Id"])
		}
		if sources[1]["Id"] != handleFor("rel-2160") || sources[2]["Id"] != handleFor("rel-1080") {
			t.Fatalf("%s: variant handles missing: %v", tc.name, sources)
		}
		name, _ := sources[1]["Name"].(string)
		if want := variants[1].Label + " · HEVC"; name != want {
			t.Fatalf("%s: source name = %q, want shared version label %q", tc.name, name, want)
		}
		if sources[1]["Path"] != "/Movies/Movie/Movie - 2160p WEB-DL HEVC DV.mkv" ||
			sources[2]["Path"] != "/Movies/Movie/Movie - 1080p WEB-DL HEVC.mkv" {
			t.Fatalf("%s: incorrect version paths: %v, %v", tc.name, sources[1]["Path"], sources[2]["Path"])
		}
		if strings.Contains(body, "rel-2160") || strings.Contains(body, "rel-1080") {
			t.Fatalf("%s: release ids leaked: %s", tc.name, body)
		}
	}
}

func TestPlaybackInfoListsAutoAndReleaseVariants(t *testing.T) {
	variants := []frontend.ReleaseVariant{
		{Auto: true, Release: frontend.Release{ID: "auto-rel", Info: frontend.ReleaseInfo{Height: 1080}}, Info: frontend.MediaInfo{Estimated: true}},
		releaseVariant("rel-2160", "2160p", 2160, 18_000_000_000),
	}
	editions := &variantEditions{variants: variants}
	handles := newVariantHandles(5, "rel-2160")
	sessions := frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
		return frontend.PlayPlan{ID: "plan", Media: frontend.MediaInfo{Container: "mkv"}, Decision: frontend.Decision{Kind: "directplay", VideoCopy: true}, DirectPlay: true}, nil
	}}
	inst := mountVariants(t, Jellyfin{MachineID: "test"}, editions, handles, sessions, frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}})
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("X-Emby-Token", "grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	sources := mediaSourcesFrom(t, w.Body.Bytes())
	if len(sources) != 2 || sources[0]["Name"] != "Auto" || sources[1]["Id"] != handleFor("rel-2160") {
		t.Fatalf("expected Auto + variant: %v", sources)
	}
}

func TestPlaybackInfoVariantIdPlansThatRelease(t *testing.T) {
	handles := newVariantHandles(5, "rel-2160")
	var planned frontend.PlanRequest
	sessions := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		planned = req
		return frontend.PlayPlan{ID: "plan", Decision: frontend.Decision{Kind: "directplay", VideoCopy: true}}, nil
	}}
	inst := mountVariants(t, Jellyfin{MachineID: "test"}, &variantEditions{}, handles, sessions, frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}})
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo?MediaSourceId="+handleFor("rel-2160"), strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("X-Emby-Token", "grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || planned.Version != handleFor("rel-2160") || !planned.Intent.ExactVersion {
		t.Fatal(w.Code, planned, w.Body.String())
	}
}

func TestAutoKeepsAcceptedVideoEncode(t *testing.T) {
	variants := []frontend.ReleaseVariant{
		{Auto: true, Release: frontend.Release{ID: "auto-rel"}},
		releaseVariant("rel-dp", "direct play", 1080, 4_000_000_000),
	}
	var requests []frontend.PlanRequest
	sessions := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		requests = append(requests, req)
		return frontend.PlayPlan{
			ID: "plan", Media: frontend.MediaInfo{Streams: []frontend.StreamInfo{{Type: "video", Height: 2160}}},
			Decision: frontend.Decision{Kind: "transcode"},
		}, nil
	}}
	inst := mountVariants(t, Jellyfin{MachineID: "test"}, &variantEditions{variants: variants}, newVariantHandles(5, "rel-dp"), sessions,
		frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}})
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":true}`))
	r.Header.Set("X-Emby-Token", "grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || len(requests) != 1 || requests[0].Version != "" || requests[0].Intent.Estimate {
		t.Fatalf("Auto made extra or exact plans: status=%d requests=%+v body=%s", w.Code, requests, w.Body.String())
	}
	sources := mediaSourcesFrom(t, w.Body.Bytes())
	if len(sources) == 0 || sources[0]["Id"] != ids.RatingKeyGUID(5) {
		t.Fatalf("Auto source changed: %v", sources)
	}
}

func TestAutoTriesNextReleaseWhenNoPlaybackPath(t *testing.T) {
	variants := []frontend.ReleaseVariant{
		{Auto: true, Release: frontend.Release{ID: "auto-rel"}},
		releaseVariant("bad", "Unplayable", 2160, 10),
		releaseVariant("good", "Playable", 1080, 5),
	}
	handles := newVariantHandles(5, "bad", "good")
	var tried []string
	sessions := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		if !req.Intent.Estimate {
			tried = append(tried, req.ResolvedRelease)
		}
		if req.ResolvedRelease != "good" || req.Intent.Estimate {
			return frontend.PlayPlan{}, &frontend.NoCompatiblePathError{}
		}
		return frontend.PlayPlan{ID: "fallback", Decision: frontend.Decision{Kind: "transcode"}}, nil
	}}
	inst := mountVariants(t, Jellyfin{MachineID: "test"}, &variantEditions{variants: variants}, handles, sessions,
		frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}})
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":true}`))
	r.Header.Set("X-Emby-Token", "grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || strings.Join(tried, ",") != ",bad,good" {
		t.Fatalf("status=%d tried=%v body=%s", w.Code, tried, w.Body.String())
	}
	sources := mediaSourcesFrom(t, w.Body.Bytes())
	if len(sources) != 1 || sources[0]["Id"] != handleFor("good") {
		t.Fatalf("fallback source = %v", sources)
	}
}

func mediaSourcesFrom(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var parsed struct {
		MediaSources []map[string]any
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed.MediaSources
}
