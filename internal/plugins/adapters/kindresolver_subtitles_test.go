package adapters_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

type subtitleSourceEnv struct {
	h      *kindTestHarness
	kr     *adapters.KindResolver
	item   core.KindItem
	viewer *core.Viewer
	logs   *bytes.Buffer
}

// openWithSubtitles installs a plugin whose /resolve answers sources, opens
// its one track, and returns the opened release and the resolver's log.
func openWithSubtitles(t *testing.T, sources string) (*kindTestHarness, core.Release, string) {
	t.Helper()
	e := newSubtitleSourceEnv(t, sources)
	return e.h, e.open(t), e.logs.String()
}

func newSubtitleSourceEnv(t *testing.T, sources string) *subtitleSourceEnv {
	t.Helper()
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "t.mp4", time.Unix(1_700_000_000, 0), bytes.NewReader([]byte("video:"+r.URL.Path)))
	}))
	t.Cleanup(mediaSrv.Close)
	httpClient := &http.Client{Transport: hostRewriteTransport{target: mediaSrv.URL, base: mediaSrv.Client().Transport}}
	h := newKindTestHarness(t, 0, httpClient)
	ctx := context.Background()
	h.rt.callContext = func(_ context.Context, req plugins.Request) (plugins.Response, error) {
		switch req.Path {
		case "/ether/health":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"status":"ok"}`)}, nil
		case "/ether/v1/kinds/recordings/resolve":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"sources":` + sources + `}`)}, nil
		default:
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"items":[]}`)}, nil
		}
	}
	const pluginID = "community.example.subtitles"
	decl := recordingsKindDecl(true)
	decl["sync"] = map[string]any{"mode": "push"}
	installStudioManifest(t, h.mgr, map[string]any{
		"id": pluginID, "version": "1.0.0", "name": "Subtitles",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "content",
			"summary":      "Sources with subtitle files",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider", "kind_resolver"},
			"permissions":  map[string]any{"network": []string{"media.example"}},
			"strings":      map[string]any{"en": "i18n/en.json"},
			"contributes":  map[string]any{"mediaKinds": []map[string]any{decl}},
		},
	}, map[string][]byte{"i18n/en.json": []byte(`{"lib_name":"Subtitles"}`)})
	if _, err := h.mgr.HostFor(pluginID).KindUpsert(ctx, "recordings", []core.KindItem{
		{ID: "alb", Level: "album", Title: "Album"},
		{ID: "t1", Level: "track", ParentID: "alb", Index: 1, Title: "Lesson", Playable: true},
	}); err != nil {
		t.Fatalf("KindUpsert: %v", err)
	}
	var logs bytes.Buffer
	kr := adapters.NewKindResolver(adapters.KindResolverDeps{
		SubtitleSealer: h.cfg,
		Manager:        h.mgr, Libraries: h.libs, Items: h.items, Blobs: h.blobs, Catalog: h.catalog,
		HTTP: httpClient, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	t.Cleanup(kr.Close)
	item, _, err := h.items.GetByExternal(ctx, pluginID, "recordings", "t1")
	if err != nil {
		t.Fatal(err)
	}
	return &subtitleSourceEnv{h: h, kr: kr, item: item, viewer: &core.Viewer{ID: 1, IsOwner: true}, logs: &logs}
}

func (e *subtitleSourceEnv) open(t *testing.T) core.Release {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	prepared, err := e.kr.AwaitKindSource(ctx, e.viewer, e.item.Key, nil)
	if err != nil {
		t.Fatalf("AwaitKindSource: %v", err)
	}
	media, err := e.kr.OpenKind(prepared, e.viewer, e.item.Key, nil)
	if err != nil {
		t.Fatalf("OpenKind: %v", err)
	}
	defer media.Closer.Close()
	if _, err := io.ReadAll(io.NewSectionReader(media.ReaderAt, 0, media.Size)); err != nil {
		t.Fatal(err)
	}
	return media.Release
}

// A source's subtitle files reach the release as sealed sidecars with their
// language, label and format. A file outside the plugin's network grants is
// left out, as its media would be.
func TestKindSourceSubtitlesBecomeSealedSidecars(t *testing.T) {
	h, rel, logs := openWithSubtitles(t, `[{"id":"lesson","pattern":"range","mime":"video/mp4","url":"https://media.example/lesson.mp4","subtitles":[
		{"url":"https://media.example/lesson.en.srt","language":"eng","label":"English (CC)"},
		{"url":"https://media.example/lesson.zh-Hans.vtt","language":"zh-Hans","forced":true},
		{"url":"https://media.example/lesson.srt","language":""},
		{"url":"https://elsewhere.example/lesson.fr.srt","language":"fr","label":"French"}
	]}]`)
	subs := rel.AddonSubtitles
	if len(subs) != 3 {
		t.Fatalf("sidecars = %+v, want the three on granted hosts", subs)
	}
	want := []struct {
		lang, label, codec, url string
		forced                  bool
	}{
		{"en", "English (CC)", "srt", "https://media.example/lesson.en.srt", false},
		{"zh-cn", "", "webvtt", "https://media.example/lesson.zh-Hans.vtt", true},
		{"", "", "srt", "https://media.example/lesson.srt", false},
	}
	for i, w := range want {
		got := subs[i]
		if got.Language != w.lang || got.Label != w.label || got.Codec != w.codec || got.Forced != w.forced {
			t.Fatalf("sidecar %d = %+v, want %+v", i, got, w)
		}
		if strings.Contains(got.Reference, "media.example") {
			t.Fatalf("sidecar %d reference is not sealed: %q", i, got.Reference)
		}
		plain, _, err := h.cfg.OpenField(got.Reference, core.AddonSubtitleSealContext)
		if err != nil || plain != subtitles.PluginSubtitlePayload("community.example.subtitles", w.lang, w.url) {
			t.Fatalf("sidecar %d opens to %q (%v)", i, plain, err)
		}
	}
	if !strings.Contains(logs, "subtitle") || !strings.Contains(logs, "elsewhere.example") {
		t.Fatalf("dropped subtitle not logged:\n%s", logs)
	}
}

func TestKindSourceWithoutSubtitlesHasNoSidecars(t *testing.T) {
	_, rel, _ := openWithSubtitles(t, `[{"id":"lesson","pattern":"range","mime":"video/mp4","url":"https://media.example/lesson.mp4"}]`)
	if rel.AddonSubtitles != nil {
		t.Fatalf("sidecars = %+v, want none", rel.AddonSubtitles)
	}
}

// A track played before its source listed subtitle files (or before this
// build kept them) gets them on the next resolve, though playback reopens the
// saved source without asking the plugin.
func TestSavedKindSourceTakesSubtitlesFromTheNextResolve(t *testing.T) {
	e := newSubtitleSourceEnv(t, `[{"id":"lesson","pattern":"range","mime":"video/mp4","url":"https://media.example/lesson.mp4","subtitles":[
		{"url":"https://media.example/lesson.en.srt","language":"en","label":"English"}
	]}]`)
	ctx := context.Background()
	if err := e.h.items.SavePartResolution(ctx, e.item.Ref, nil, core.PlayableSource{ID: "lesson", Pattern: "range", MIME: "video/mp4", URL: "https://media.example/lesson.mp4"}); err != nil {
		t.Fatal(err)
	}
	if rel := e.open(t); rel.AddonSubtitles != nil {
		t.Fatalf("saved source without subtitles listed %+v", rel.AddonSubtitles)
	}
	if _, err := e.kr.KindVersions(ctx, e.viewer, e.item.Key, nil, true); err != nil {
		t.Fatalf("KindVersions: %v", err)
	}
	if rel := e.open(t); len(rel.AddonSubtitles) != 1 || rel.AddonSubtitles[0].Label != "English" {
		t.Fatalf("sidecars after the resolve = %+v", rel.AddonSubtitles)
	}
}

// A plugin's subtitle file is fetched only while its URL, and every redirect
// hop, is inside that plugin's network grants: a granted LAN host works, an
// ungranted one is refused even with a valid sealed reference.
func TestPluginSubtitleFetchChecksGrantsEachTime(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nNot granted.\n\n")
	}))
	t.Cleanup(other.Close)
	granted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop.srt" {
			http.Redirect(w, r, other.URL+"/x.srt", http.StatusFound)
			return
		}
		io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nGranted.\n\n")
	}))
	t.Cleanup(granted.Close)
	grantedHost := strings.TrimPrefix(granted.URL, "http://")

	h := newKindTestHarness(t, 0, nil)
	const pluginID = "community.example.lan"
	installStudioManifest(t, h.mgr, map[string]any{
		"id": pluginID, "version": "1.0.0", "name": "LAN",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "content",
			"summary":      "Subtitle files on a LAN host",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider", "kind_resolver"},
			"permissions":  map[string]any{"network": []string{grantedHost}},
			"strings":      map[string]any{"en": "i18n/en.json"},
			"contributes":  map[string]any{"mediaKinds": []map[string]any{recordingsKindDecl(true)}},
		},
	}, map[string][]byte{"i18n/en.json": []byte(`{"lib_name":"LAN"}`)})
	svc := subtitles.New(subtitles.Options{CacheDir: t.TempDir(), AddonSubtitleSealer: h.cfg})
	adapters.AttachSubtitles(h.mgr, svc)

	fetch := func(plugin, link string) (string, error) {
		t.Helper()
		return fetchPluginSubtitle(t, h, svc, plugin, link)
	}
	if body, err := fetch(pluginID, granted.URL+"/a.srt"); err != nil || !strings.Contains(body, "Granted.") {
		t.Fatalf("granted host: %q, %v", body, err)
	}
	if body, err := fetch(pluginID, other.URL+"/b.srt"); err == nil {
		t.Fatalf("ungranted host was fetched: %q", body)
	}
	if body, err := fetch(pluginID, granted.URL+"/hop.srt"); err == nil {
		t.Fatalf("redirect to an ungranted host was followed: %q", body)
	}
	if body, err := fetch("community.example.other", granted.URL+"/c.srt"); err == nil {
		t.Fatalf("another plugin's grant was used: %q", body)
	}
}

// fetchPluginSubtitle seals link as plugin's subtitle file, lists it on a
// release and reads the track the way a player does.
func fetchPluginSubtitle(t *testing.T, h *kindTestHarness, svc *subtitles.Service, plugin, link string) (string, error) {
	t.Helper()
	ref, err := h.cfg.SealField(subtitles.PluginSubtitlePayload(plugin, "en", link), core.AddonSubtitleSealContext)
	if err != nil {
		t.Fatal(err)
	}
	info := &core.MediaInfo{}
	svc.Enrich(context.Background(), &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}, &core.User{ID: 1},
		&core.Resolution{Release: core.Release{Name: "Lesson", AddonSubtitles: []core.AddonSubtitle{{Language: "en", Reference: ref}}}}, nil, info)
	if len(info.Streams) != 1 {
		t.Fatalf("tracks = %+v", info.Streams)
	}
	rc, _, err := svc.OpenFormat(strings.TrimPrefix(info.Streams[0].ExternalURL, subtitles.URLPrefix), "srt")
	if err != nil {
		return "", err
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	return string(body), err
}

// A plugin granted only a public host cannot point a subtitle file at a
// loopback, private or link-local address, or at a non-http scheme: such
// files are left out of the release, and a sealed reference to one is
// refused at fetch time without a request reaching the address.
func TestPluginSubtitleRefusesLocalAddressesAndOtherSchemes(t *testing.T) {
	var hits atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nLocal.\n\n")
	}))
	t.Cleanup(local.Close)
	refused := []string{
		local.URL + "/loopback.srt",
		strings.Replace(local.URL, "127.0.0.1", "localhost", 1) + "/name.srt",
		"http://[::1]/v6.srt",
		"http://192.168.1.10/lan.srt",
		"http://10.0.0.5/private.srt",
		"http://169.254.169.254/latest/meta-data",
		"file:///etc/passwd",
		"ftp://media.example/lesson.srt",
		"gopher://media.example/lesson.srt",
	}
	var listed []string
	for _, u := range refused {
		listed = append(listed, `{"url":"`+u+`","language":"en"}`)
	}
	listed = append(listed, `{"url":"https://media.example/lesson.en.srt","language":"en"}`)
	e := newSubtitleSourceEnv(t, `[{"id":"lesson","pattern":"range","mime":"video/mp4","url":"https://media.example/lesson.mp4","subtitles":[`+strings.Join(listed, ",")+`]}]`)
	rel := e.open(t)
	if len(rel.AddonSubtitles) != 1 {
		t.Fatalf("sidecars = %+v, want only the granted https file", rel.AddonSubtitles)
	}
	plain, _, err := e.h.cfg.OpenField(rel.AddonSubtitles[0].Reference, core.AddonSubtitleSealContext)
	if err != nil || !strings.HasSuffix(plain, "https://media.example/lesson.en.srt") {
		t.Fatalf("kept sidecar opens to %q (%v)", plain, err)
	}

	svc := subtitles.New(subtitles.Options{CacheDir: t.TempDir(), AddonSubtitleSealer: e.h.cfg})
	adapters.AttachSubtitles(e.h.mgr, svc)
	for _, u := range refused {
		if body, err := fetchPluginSubtitle(t, e.h, svc, "community.example.subtitles", u); err == nil {
			t.Errorf("%s was fetched: %q", u, body)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("loopback server got %d requests", n)
	}
}
