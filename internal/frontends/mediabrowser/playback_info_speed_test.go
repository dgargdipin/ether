package mediabrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// storedVariantHandles is variantHandles with a stored lookup, a batch and
// call counters, safe for the concurrent use PlaybackInfo now makes of it.
type storedVariantHandles struct {
	*variantHandles
	stored     map[string]frontend.VersionTarget
	lookupErr  error
	lookups    atomic.Int32
	resolves   atomic.Int32
	batches    atomic.Int32
	failBatchN int32
}

func (h *storedVariantHandles) Resolve(ctx context.Context, scope frontend.VersionScope, id string) (frontend.VersionTarget, error) {
	h.resolves.Add(1)
	return h.variantHandles.Resolve(ctx, scope, id)
}

func (h *storedVariantHandles) LookupStoredVersion(_ context.Context, _ frontend.VersionScope, id string) (frontend.VersionTarget, error) {
	h.lookups.Add(1)
	if h.lookupErr != nil {
		return frontend.VersionTarget{}, h.lookupErr
	}
	if target, ok := h.stored[id]; ok {
		return target, nil
	}
	return frontend.VersionTarget{}, frontend.ErrVersionNotStored
}

func (h *storedVariantHandles) IssueBatch(ctx context.Context, scope frontend.VersionScope, item frontend.RatingKey, releases []string) (map[string]string, error) {
	if n := h.batches.Add(1); n <= h.failBatchN {
		return nil, errors.New("writer busy")
	}
	out := make(map[string]string, len(releases))
	for _, release := range releases {
		handle, err := h.Issue(ctx, scope, item, release)
		if err != nil {
			return nil, err
		}
		out[release] = handle
	}
	return out, nil
}

func TestRequestedPlaybackVersionMatchesHandler(t *testing.T) {
	key := frontend.MovieKey(5)
	handle := handleFor("rel")
	for _, tc := range []struct {
		name, query, body, want string
	}{
		{"none", "", "", ""},
		{"body", "", handle, handle},
		{"query wins", "?MediaSourceId=" + handle, "other", handle},
		{"item itself", "?MediaSourceId=" + ids.RatingKeyGUID(key), "", ""},
		{"wire id", "?MediaSourceId=" + strings.ToUpper(ids.RatingKeyGUID(key)), "", ""},
		{"repeated query", "?MediaSourceId=a&MediaSourceId=b", handle, ""},
	} {
		r := httptest.NewRequest("POST", "/Items/x/PlaybackInfo"+tc.query, nil)
		if got := requestedPlaybackVersion(r, tc.body, ids.RatingKeyGUID(key), key); got != tc.want {
			t.Fatalf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A stored miss skips Resolve (it would read the same missing row) but not
// the detail-source or listed-version fallbacks; any other lookup outcome
// still runs Resolve, and the results match a host without a stored lookup.
func TestResolvePlaybackSourceSkipsResolveAfterStoredMiss(t *testing.T) {
	key := frontend.MovieKey(5)
	req := httptest.NewRequest("POST", "/Items/x/PlaybackInfo", nil)
	scope := frontend.VersionScope{Viewer: &frontend.Viewer{ID: 1}, Protocol: "jellyfin"}

	plain := newVariantHandles(key, "rel")
	plainInst := &instance{protocol: "jellyfin", host: frontend.Host{VersionHandles: plain}}

	missing := &storedVariantHandles{variantHandles: newVariantHandles(key, "rel")}
	missInst := &instance{protocol: "jellyfin", host: frontend.Host{VersionHandles: missing}}
	unknown := handleFor("never-issued")
	_, _, _, wantErr := plainInst.resolvePlaybackSource(req, scope, key, unknown)
	_, _, _, gotErr := missInst.resolvePlaybackSource(req, scope, key, unknown)
	if wantErr == nil || gotErr == nil || !errors.Is(gotErr, frontend.ErrNotFound) {
		t.Fatalf("miss: got %v, plain %v", gotErr, wantErr)
	}
	if missing.resolves.Load() != 0 || missing.lookups.Load() != 1 {
		t.Fatalf("miss ran resolve %d times, lookup %d", missing.resolves.Load(), missing.lookups.Load())
	}

	// A handle Resolve knows but whose row the lookup could not read for
	// another reason still resolves through Resolve.
	failing := &storedVariantHandles{variantHandles: newVariantHandles(key, "rel"), lookupErr: frontend.ErrUnauthorized}
	failInst := &instance{protocol: "jellyfin", host: frontend.Host{VersionHandles: failing}}
	target, kind, tag, err := failInst.resolvePlaybackSource(req, scope, key, handleFor("rel"))
	wantTarget, wantKind, wantTag, wantErr := plainInst.resolvePlaybackSource(req, scope, key, handleFor("rel"))
	if err != nil || wantErr != nil || target != wantTarget || kind != wantKind || tag != wantTag || failing.resolves.Load() != 1 {
		t.Fatalf("lookup error: %v %s %s %v, want %v %s %s; resolves %d", target, kind, tag, err, wantTarget, wantKind, wantTag, failing.resolves.Load())
	}

	// A stored hit answers without Resolve, for the item it names only.
	hit := &storedVariantHandles{variantHandles: newVariantHandles(key, "rel"), stored: map[string]frontend.VersionTarget{handleFor("rel"): {Item: key, Release: "rel"}}}
	hitInst := &instance{protocol: "jellyfin", host: frontend.Host{VersionHandles: hit}}
	if target, kind, tag, err := hitInst.resolvePlaybackSource(req, scope, key, handleFor("rel")); err != nil || target != key || kind != "version" || tag != "rel" || hit.resolves.Load() != 0 {
		t.Fatalf("hit: %v %s %s %v resolves %d", target, kind, tag, err, hit.resolves.Load())
	}
	// For another item the stored row is not taken: Resolve decides, and the
	// handler then rejects its different parent.
	if target, _, _, err := hitInst.resolvePlaybackSource(req, scope, frontend.MovieKey(6), handleFor("rel")); (err == nil && target == frontend.MovieKey(6)) || hit.resolves.Load() != 1 {
		t.Fatalf("a stored hit for another item: %v %v resolves %d", target, err, hit.resolves.Load())
	}
}

func mountStoredVariants(t *testing.T, handles *storedVariantHandles, sessions frontendtest.Sessions, allowed bool) frontend.Instance {
	t.Helper()
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	experience := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		if !allowed {
			return frontend.ItemDetail{}, frontend.ErrNotFound
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:       identity,
		Experience:     experience,
		Sessions:       sessions,
		Capabilities:   frontendtest.Capabilities{},
		Editions:       &variantEditions{},
		VersionHandles: handles,
	})
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// The handle lookup now runs alongside authorization: an item the viewer
// may not see still answers 404 without planning or resolving anything, and
// an allowed one plans exactly the stored version.
func TestPlaybackInfoOverlappedHandleLookupKeepsAuthorization(t *testing.T) {
	handle := handleFor("rel-2160")
	for _, allowed := range []bool{false, true} {
		handles := &storedVariantHandles{variantHandles: newVariantHandles(5, "rel-2160"), stored: map[string]frontend.VersionTarget{handle: {Item: 5, Release: "rel-2160"}}}
		var planned atomic.Pointer[frontend.PlanRequest]
		sessions := frontendtest.Sessions{PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
			planned.Store(&req)
			return frontend.PlayPlan{ID: "plan", Decision: frontend.Decision{Kind: "directplay", VideoCopy: true}}, nil
		}}
		inst := mountStoredVariants(t, handles, sessions, allowed)
		r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo?MediaSourceId="+handle, strings.NewReader(`{"IsPlayback":false}`))
		r.Header.Set("X-Emby-Token", "grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		got := planned.Load()
		if !allowed {
			if w.Code != 404 || got != nil || handles.resolves.Load() != 0 {
				t.Fatalf("hidden item: %d planned=%v resolves=%d", w.Code, got, handles.resolves.Load())
			}
			continue
		}
		if w.Code != 200 || got == nil || got.Version != handle || got.ResolvedRelease != "rel-2160" || !got.Intent.ExactVersion || handles.resolves.Load() != 0 || handles.lookups.Load() != 1 {
			t.Fatalf("allowed item: %d %+v resolves=%d lookups=%d %s", w.Code, got, handles.resolves.Load(), handles.lookups.Load(), w.Body.String())
		}
	}
}

// PlaybackInfo POSTs now carry the per-request viewer and visibility memo.
func TestPlaybackInfoPostCarriesRequestMemo(t *testing.T) {
	var memo atomic.Bool
	sessions := frontendtest.Sessions{PlanFunc: func(ctx context.Context, _ frontend.PlanRequest) (frontend.PlayPlan, error) {
		memo.Store(frontend.RequestMemoFrom(ctx) != nil)
		return frontend.PlayPlan{ID: "plan", Decision: frontend.Decision{Kind: "directplay", VideoCopy: true}}, nil
	}}
	inst := mountVariants(t, Jellyfin{MachineID: "test"}, &variantEditions{}, newVariantHandles(5), sessions, frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}})
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("X-Emby-Token", "grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !memo.Load() {
		t.Fatalf("%d memo=%v %s", w.Code, memo.Load(), w.Body.String())
	}
}

func menuVariants() []frontend.ReleaseVariant {
	probed := frontend.MediaInfo{
		Container: "mkv",
		Size:      6 << 30,
		Duration:  2 * time.Hour,
		Streams: []frontend.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
			{Index: 1, Type: "audio", Codec: "eac3", Language: "jpn", Default: true},
			{Index: 2, Type: "audio", Codec: "eac3", Language: "eng"},
			{Index: 3, Type: "subtitle", Codec: "subrip", Language: "ara"},
		},
	}
	return []frontend.ReleaseVariant{
		{ID: "r-auto", Label: "1080p", Auto: true, Release: frontend.Release{ID: "r-auto"}, Info: probed},
		{ID: "r-alt", Label: "1080p alt", Release: frontend.Release{ID: "r-alt"}, Info: probed},
		{ID: "r-third", Label: "720p", Release: frontend.Release{ID: "r-third"}, Info: probed},
	}
}

// The prefetched version list is the list built without it, including
// when the early handle batch failed and is issued again in order.
func TestReleaseMenuPrefetchBuildsSameSources(t *testing.T) {
	key := frontend.MovieKey(1)
	viewer := &frontend.Viewer{ID: 1, IsOwner: true}
	scope := frontend.VersionScope{Viewer: viewer, Protocol: "jellyfin"}
	build := func(t *testing.T, failEarly int32, prefetched bool) ([]byte, *storedVariantHandles, *releaseMenuPrefetch) {
		t.Helper()
		handles := &storedVariantHandles{variantHandles: newVariantHandles(key, "r-alt", "r-third"), failBatchN: failEarly}
		i := &instance{protocol: "jellyfin", host: frontend.Host{VersionHandles: handles, TrackPreferences: fixedSelectPrefs{audio: 2, sub: 3}}}
		req := httptest.NewRequest("POST", "/Items/1/PlaybackInfo", nil)
		variants := menuVariants()
		var prefetch *releaseMenuPrefetch
		if prefetched {
			prefetch = i.prefetchReleaseMenu(req, scope, key, "ja", variants)
		}
		auto := i.defaultMediaSource(req, viewer, "tok", key)
		got := i.releaseVersionSourcesWith(req, scope, key, frontend.Title{Language: "ja"}, variants, auto, prefetch)
		body, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		return body, handles, prefetch
	}
	want, serial, _ := build(t, 0, false)
	if serial.batches.Load() != 1 || !strings.Contains(string(want), handleFor("r-third")) || !strings.Contains(string(want), `"DefaultSubtitleStreamIndex":3`) {
		t.Fatalf("serial list: batches=%d %s", serial.batches.Load(), want)
	}
	got, early, prefetch := build(t, 0, true)
	if string(got) != string(want) || early.batches.Load() != 1 || !prefetch.consumed {
		t.Fatalf("prefetched list differs (batches %d):\n%s\nwant\n%s", early.batches.Load(), got, want)
	}
	retried, failed, _ := build(t, 1, true)
	if string(retried) != string(want) || failed.batches.Load() != 2 {
		t.Fatalf("failed early batch: batches=%d\n%s\nwant\n%s", failed.batches.Load(), retried, want)
	}
}

// PlaybackInfo with a version list lists the same sources while it plays,
// and the stream start runs while the list's handles are issued.
func TestPlaybackInfoPlayListsVariantsWithPrefetch(t *testing.T) {
	variants := []frontend.ReleaseVariant{
		{Auto: true, Release: frontend.Release{ID: "auto-rel", Info: frontend.ReleaseInfo{Height: 1080}}, Info: frontend.MediaInfo{Estimated: true}},
		releaseVariant("rel-2160", "2160p", 2160, 18_000_000_000),
		releaseVariant("rel-1080", "1080p", 1080, 4_000_000_000),
	}
	handles := &storedVariantHandles{variantHandles: newVariantHandles(5, "rel-2160", "rel-1080")}
	viewer := &frontend.Viewer{ID: 1}
	sessions := frontendtest.Sessions{
		PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{ID: "plan", Media: frontend.MediaInfo{Container: "mkv", Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}, Decision: frontend.Decision{Kind: "directplay", VideoCopy: true}, DirectPlay: true}, nil
		},
		OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "session"}, nil
		},
		StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
			return "/sessions/media/session/stream", nil
		},
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Movie"}}, nil
		}},
		Sessions:       sessions,
		Capabilities:   frontendtest.Capabilities{},
		Editions:       &variantEditions{variants: variants},
		VersionHandles: handles,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(5)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":true}`))
	r.Header.Set("X-Emby-Token", "grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	sources := mediaSourcesFrom(t, w.Body.Bytes())
	if len(sources) != 3 || sources[0]["Name"] != "Auto" || sources[1]["Id"] != handleFor("rel-2160") || sources[2]["Id"] != handleFor("rel-1080") || handles.batches.Load() != 1 {
		t.Fatalf("sources %v batches %d", sources, handles.batches.Load())
	}
}
