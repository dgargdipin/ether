package remuxdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	packHash  = "20a13f268110d8e8d7e80fe1299442fb68dda466"
	movieHash = "592f23739259a32c9a3fc32926ba2ede4787c6d4"
)

// episodeAnswer is a trimmed RemuxDB answer for one episode: a dual-audio
// file from a season pack and an unrelated release.
const episodeAnswer = `[
  {"content_hash":"a1","container":"mkv","duration":1482.143,"size":832971127,"bitrate":4496036,
   "chapters":[{"id":1,"start_time":0,"end_time":90,"title":"Opening"}],
   "sources":[{"kind":"torrent","filename":"Show/Show 01 [1080p].mkv","torrent_info_hash":"20A13F268110D8E8D7E80FE1299442FB68DDA466","torrent_file_idx":15}],
   "tracks":[
     {"kind":"video","idx":0,"codec":"hevc","width":1920,"height":1080,"fps":23.976,"pixel_format":"yuv420p10le","is_default":true,"dv_profile":null},
     {"kind":"audio","idx":1,"codec":"aac","language":"jpn","channels":2,"channel_layout":"stereo","sample_rate":48000,"is_default":true},
     {"kind":"audio","idx":2,"codec":"aac","language":"ita","channels":6,"channel_layout":"5.1","sample_rate":48000,"bit_rate":384000},
     {"kind":"subtitle","idx":3,"codec":"subrip","language":"und","is_forced":true,"is_hearing_impaired":true},
     {"kind":"subtitle","idx":4,"codec":"subrip","language":"eng","is_external":true},
     {"kind":"attachment","idx":5,"codec":"ttf"}
   ]},
  {"content_hash":"b2","container":"mkv","duration":1480,"size":400000000,
   "sources":[{"kind":"nzb","filename":"show.s01e01.mkv","indexer":"example","indexer_guid":"abc"}],
   "tracks":[{"kind":"video","idx":0,"codec":"h264","width":1280,"height":720}]}
]`

func episodeTitle() *core.Title {
	return &core.Title{Type: core.TypeEpisode, ShowIDs: core.IDs{IMDB: "tt0213338"}, Season: 1, Episode: 1}
}

func TestTitleID(t *testing.T) {
	for _, tc := range []struct {
		title *core.Title
		want  string
	}{
		{&core.Title{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}}, "tt0133093"},
		{episodeTitle(), "tt0213338:1:1"},
		{&core.Title{Type: core.TypeEpisode, ShowIDs: core.IDs{IMDB: "tt0213338"}, Season: 0, Episode: 2}, ""},
		{&core.Title{Type: core.TypeMovie, IDs: core.IDs{IMDB: "nm0000206"}}, ""},
		{&core.Title{Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}}, ""},
		{&core.Title{Type: core.TypeShow, IDs: core.IDs{IMDB: "tt0213338"}}, ""},
		{nil, ""},
	} {
		if got := TitleID(tc.title); got != tc.want {
			t.Errorf("TitleID(%+v) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

func TestFetch(t *testing.T) {
	var gotPath, gotClient string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotClient = r.URL.Path, r.Header.Get("X-Client-Id")
		switch r.URL.Path {
		case "/api/media/tt0213338:1:1/versions":
			_, _ = w.Write([]byte(episodeAnswer))
		case "/api/media/tt0000001/versions":
			http.NotFound(w, r)
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	versions, err := Fetch(context.Background(), srv.Client(), srv.URL+"/", "client-1", "tt0213338:1:1")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/media/tt0213338:1:1/versions" || gotClient != "client-1" {
		t.Fatalf("request path %q, client id %q", gotPath, gotClient)
	}
	if len(versions) != 2 || len(versions[0].Tracks) != 6 || versions[0].Sources[0].TorrentFileIdx == nil {
		t.Fatalf("decoded %+v", versions)
	}

	if versions, err := Fetch(context.Background(), srv.Client(), srv.URL, "client-1", "tt0000001"); err != nil || versions != nil {
		t.Fatalf("404 = %v, %v; want nothing and no error", versions, err)
	}
	if _, err := Fetch(context.Background(), srv.Client(), srv.URL, "client-1", "tt0000002"); err == nil {
		t.Fatal("HTTP 500 did not return an error")
	}
}

func TestMediaInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(episodeAnswer))
	}))
	defer srv.Close()
	versions, err := Fetch(context.Background(), srv.Client(), srv.URL, "c", "tt0213338:1:1")
	if err != nil {
		t.Fatal(err)
	}
	info := MediaInfo(versions[0])
	if !info.Estimated {
		t.Fatal("RemuxDB facts must stay Estimated")
	}
	if info.Container != "mkv" || info.Size != 832971127 || info.BitrateKbps != 4496 || info.Duration.Round(time.Millisecond) != 1482143*time.Millisecond {
		t.Fatalf("file facts %+v", info)
	}
	if len(info.Streams) != 4 {
		t.Fatalf("got %d streams, want video, two audio and one embedded subtitle: %+v", len(info.Streams), info.Streams)
	}
	video, jpn, ita, sub := info.Streams[0], info.Streams[1], info.Streams[2], info.Streams[3]
	if video.Type != "video" || video.Codec != "hevc" || video.Height != 1080 || video.BitDepth != 10 || video.DolbyVision || !video.Default {
		t.Fatalf("video %+v", video)
	}
	if jpn.Language != "jpn" || !jpn.Default || jpn.Channels != 2 {
		t.Fatalf("first audio %+v", jpn)
	}
	if ita.Index != 2 || ita.Language != "ita" || ita.Channels != 6 || ita.ChannelLayout != "5.1" || ita.BitrateKbps != 384 {
		t.Fatalf("second audio %+v", ita)
	}
	if sub.Language != "" || !sub.Forced || sub.HearingImpaired == nil || !*sub.HearingImpaired {
		t.Fatalf("subtitle %+v", sub)
	}
}

func TestMediaInfoDolbyVision(t *testing.T) {
	info := MediaInfo(Version{Tracks: []Track{{Kind: "video", Codec: "HEVC", DVProfile: 8, HDR10PlusPresent: true, BitDepth: 10, ColorTransfer: "smpte2084"}}})
	v := info.Streams[0]
	if v.Codec != "hevc" || !v.DolbyVision || v.DolbyVisionProfile != 8 || v.HDR10Plus == nil || !*v.HDR10Plus || v.ColorTransfer != "smpte2084" {
		t.Fatalf("video %+v", v)
	}
}

func TestMatch(t *testing.T) {
	idx := func(i int) *int { return &i }
	disc := []Version{
		{ContentHash: "main", Sources: []Source{{Kind: "torrent", TorrentInfoHash: movieHash, TorrentFileIdx: idx(46), Filename: "Movie/BDMV/STREAM/00029.m2ts"}}},
		{ContentHash: "extra", Sources: []Source{{Kind: "torrent", TorrentInfoHash: movieHash, TorrentFileIdx: idx(3), Filename: "Movie/BDMV/STREAM/00003.m2ts"}}},
		{ContentHash: "single", Sources: []Source{{Kind: "torrent", TorrentInfoHash: packHash, Filename: "Show 01.mkv"}}},
		{ContentHash: "usenet", Sources: []Source{{Kind: "nzb", Filename: "Show 01.mkv"}}},
	}
	for _, tc := range []struct {
		name     string
		hash     string
		fileIdx  *int
		filePath string
		want     string
	}{
		{"single file, hash only", strings.ToUpper(packHash), nil, "", "single"},
		{"several files, no file known", movieHash, nil, "", ""},
		{"several files, file index", movieHash, idx(46), "", "main"},
		{"several files, file name", movieHash, nil, `D:\dl\00003.m2ts`, "extra"},
		{"file index not probed", movieHash, idx(7), "", ""},
		{"known file name differs", packHash, nil, "Show 02.mkv", ""},
		{"unknown torrent", "ffffffffffffffffffffffffffffffffffffffff", nil, "", ""},
		{"no hash", "", nil, "", ""},
	} {
		got, ok := Match(disc, tc.hash, tc.fileIdx, tc.filePath)
		if ok != (tc.want != "") || got.ContentHash != tc.want {
			t.Errorf("%s: got %q (ok=%v), want %q", tc.name, got.ContentHash, ok, tc.want)
		}
	}
}

func TestServiceLooksUpInBackground(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(episodeAnswer))
	}))
	defer srv.Close()

	var enabled atomic.Bool
	updated := make(chan struct{}, 1)
	svc := New(Options{
		Config:   func() config.RemuxDB { return config.RemuxDB{Enabled: enabled.Load(), BaseURL: srv.URL} },
		Client:   srv.Client(),
		OnUpdate: func() { updated <- struct{}{} },
	})
	defer svc.Close()

	rel := core.Release{ID: "pack", Protocol: core.ProtocolTorrent, InfoHash: packHash, Target: &core.ReleaseTarget{Season: 1, Episode: 1}}
	if _, ok := svc.Lookup(episodeTitle(), rel, ""); ok || calls.Load() != 0 {
		t.Fatalf("disabled service looked up (calls=%d)", calls.Load())
	}

	enabled.Store(true)
	if _, ok := svc.Lookup(episodeTitle(), rel, ""); ok {
		t.Fatal("a cold title answered before its lookup finished")
	}
	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not finish")
	}
	info, ok := svc.Lookup(episodeTitle(), rel, "")
	if !ok || !info.Estimated || len(info.Streams) != 4 {
		t.Fatalf("lookup after fetch = %+v, %v", info, ok)
	}
	if _, ok := svc.Lookup(episodeTitle(), core.Release{ID: "other", InfoHash: movieHash}, ""); ok {
		t.Fatal("a torrent RemuxDB doesn't list matched")
	}
	if calls.Load() != 1 {
		t.Fatalf("RemuxDB asked %d times, want once", calls.Load())
	}
}

func TestServiceKeepsFilesWhenARefreshFails(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(episodeAnswer))
	}))
	defer srv.Close()

	var mu sync.Mutex
	now := time.Unix(1_000_000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	updated := make(chan struct{}, 4)
	svc := New(Options{
		Config:   func() config.RemuxDB { return config.RemuxDB{Enabled: true, BaseURL: srv.URL} },
		Client:   srv.Client(),
		OnUpdate: func() { updated <- struct{}{} },
		Now:      clock,
	})
	defer svc.Close()
	rel := core.Release{ID: "pack", InfoHash: packHash}

	svc.Lookup(episodeTitle(), rel, "")
	<-updated
	fail.Store(true)
	mu.Lock()
	now = now.Add(hitTTL + time.Second)
	mu.Unlock()

	if _, ok := svc.Lookup(episodeTitle(), rel, ""); !ok {
		t.Fatal("a stale title stopped answering while it refreshes")
	}
	waitIdle(t, svc)
	if _, ok := svc.Lookup(episodeTitle(), rel, ""); !ok {
		t.Fatal("a failed refresh dropped the files found earlier")
	}
}

func TestServiceCacheCompactionAndBaseURLSwitch(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(episodeAnswer))
	}))
	defer second.Close()

	var base atomic.Value
	base.Store(first.URL)
	updated := make(chan struct{}, 2)
	svc := New(Options{
		Config:   func() config.RemuxDB { return config.RemuxDB{Enabled: true, BaseURL: base.Load().(string)} },
		Client:   second.Client(),
		OnUpdate: func() { updated <- struct{}{} },
	})
	defer svc.Close()

	rel := core.Release{ID: "pack", Protocol: core.ProtocolTorrent, InfoHash: packHash}
	svc.Lookup(episodeTitle(), rel, "")
	waitIdle(t, svc)
	if _, ok := svc.Lookup(episodeTitle(), rel, ""); ok {
		t.Fatal("empty instance matched")
	}

	// Switching baseUrl invalidates the cached miss from the first instance.
	base.Store(second.URL)
	if _, ok := svc.Lookup(episodeTitle(), rel, ""); ok {
		t.Fatal("switched baseUrl answered before fetching")
	}
	<-updated
	if _, ok := svc.Lookup(episodeTitle(), rel, ""); !ok {
		t.Fatal("switched baseUrl did not load versions from new instance")
	}

	svc.mu.Lock()
	e, ok := svc.titles.Peek("tt0213338:1:1")
	cost := svc.titles.Cost()
	svc.mu.Unlock()
	if !ok || len(e.versions) != 1 || len(e.versions[0].Tracks) != 4 || cost <= 0 || cost > maxCacheBytes {
		t.Fatalf("compacted entry = %+v (cost=%d)", e, cost)
	}
}

func waitIdle(t *testing.T, svc *Service) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		svc.mu.Lock()
		idle := len(svc.pending) == 0 && len(svc.queue) == 0
		svc.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("lookups did not finish")
}
