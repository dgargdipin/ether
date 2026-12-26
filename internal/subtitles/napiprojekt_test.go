package subtitles

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestNapiToken(t *testing.T) {
	// Values from the reference client's check-value function.
	for hash, want := range map[string]string{
		"0123456789abcdef0123456789abcdef": "e2308",
		"d41d8cd98f00b204e9800998ecf8427e": "8030b",
		"ffffffffffffffffffffffffffffffff": "eebcd",
	} {
		if got := napiToken(hash); got != want {
			t.Errorf("napiToken(%s) = %s, want %s", hash, got, want)
		}
	}
}

func TestNapiHash(t *testing.T) {
	if _, err := NapiHash(bytes.NewReader(make([]byte, 1000)), 1000); err == nil {
		t.Fatal("a tiny file must not hash")
	}
	// Only the first 10 MiB count.
	a := make([]byte, napiHashBytes+100)
	b := bytes.Clone(a)
	b[napiHashBytes+50] = 1
	ha, err1 := NapiHash(bytes.NewReader(a), int64(len(a)))
	hb, err2 := NapiHash(bytes.NewReader(b), int64(len(b)))
	if err1 != nil || err2 != nil || ha != hb || !isHex(ha, 32) {
		t.Fatalf("%s %s %v %v", ha, hb, err1, err2)
	}
	b[0] = 1
	if hc, _ := NapiHash(bytes.NewReader(b), int64(len(b))); hc == ha {
		t.Fatal("a change inside the first 10 MiB must change the hash")
	}
}

type napiFake struct {
	mu    sync.Mutex
	files map[string][]byte
	asked []string
}

func (f *napiFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	f.asked = append(f.asked, r.URL.Path+" "+q.Get("l")+" "+q.Get("f")+" "+q.Get("t")+" "+q.Get("v"))
	if body, ok := f.files[q.Get("f")]; ok {
		_, _ = w.Write(body)
		return
	}
	_, _ = io.WriteString(w, napiNotFound)
}

func TestNapiProjektSearchAndDownload(t *testing.T) {
	video := make([]byte, 2<<20)
	video[10] = 7
	hash, _ := NapiHash(bytes.NewReader(video), int64(len(video)))
	mpl2, _ := charmap.Windows1250.NewEncoder().String("[10][35]Cześć, świecie\n")
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(mpl2))
	_ = zw.Close()
	f := &napiFake{files: map[string][]byte{hash: gz.Bytes()}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	svc := New(Options{NapiProjekt: config.NapiProjekt{Enabled: true}, CacheDir: t.TempDir(), NapiProjektURL: srv.URL, HTTPClient: srv.Client()})
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie}
	const release = "Film.2020.1080p.mkv"
	ctx := context.Background()

	if !svc.Enabled() || svc.SearchNeedsHash() {
		t.Fatal("NapiProjekt alone enables search without asking playback for an OpenSubtitles hash")
	}
	// Without a remembered local hash there is nothing to look up.
	if c, err := svc.SearchOnDemand(ctx, title, "pl", release); err != nil || len(c) != 0 || len(f.asked) != 0 {
		t.Fatalf("no hash: %+v %v %v", c, err, f.asked)
	}
	svc.RememberNapiHash(title.Key, release, hash)
	cands, err := svc.SearchOnDemand(ctx, title, "pl", release)
	if err != nil || len(cands) != 1 {
		t.Fatalf("search: %+v %v", cands, err)
	}
	c := cands[0]
	if c.ProviderID != config.SubtitleProviderNapiProjekt || !c.HashMatch || c.Release != release {
		t.Fatalf("candidate %+v", c)
	}
	if want := napiprojektPath + " PL " + hash + " " + napiToken(hash) + " dreambox"; f.asked[0] != want {
		t.Fatalf("asked %q, want %q", f.asked[0], want)
	}
	st, err := svc.DownloadOnDemand(ctx, title, c.FileID)
	if err != nil || st.ProviderTitle != "NapiProjekt" {
		t.Fatalf("pick: %+v %v", st, err)
	}
	// NapiProjekt refuses a quick repeat of the same hash: the pick uses
	// what the search already fetched.
	if len(f.asked) != 1 {
		t.Fatalf("%d lookups for one search and pick", len(f.asked))
	}
	rc, _, err := svc.OpenFormat(st.ExternalURL, "srt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !strings.Contains(string(got), "00:00:01,000 --> 00:00:03,500") || !strings.Contains(string(got), "Cześć, świecie") {
		t.Fatalf("subtitle:\n%s", got)
	}

	// English only: no lookup.
	n := len(f.asked)
	if c, err := svc.searchNapiProjekt(ctx, title, "en", release); err != nil || c != nil || len(f.asked) != n {
		t.Fatalf("english: %+v %v", c, err)
	}
}

func TestNapiProjektUntimedMicroDVDIsSkipped(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef"
	f := &napiFake{files: map[string][]byte{hash: []byte("{25}{50}Bez klatek na sekundę\n")}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	svc := New(Options{NapiProjekt: config.NapiProjekt{Enabled: true}, CacheDir: t.TempDir(), NapiProjektURL: srv.URL, HTTPClient: srv.Client()})
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie}
	svc.RememberNapiHash(title.Key, "r", hash)
	if c, err := svc.searchNapiProjekt(context.Background(), title, "pl", "r"); err != nil || c != nil {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestNapiProjektConnectionTest(t *testing.T) {
	f := &napiFake{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	if err := testNapiProjekt(context.Background(), srv.Client(), srv.URL); err != nil {
		t.Fatal(err)
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer down.Close()
	if err := testNapiProjekt(context.Background(), down.Client(), down.URL); err == nil {
		t.Fatal("a failing site must fail the test")
	}
}

func TestEnrichRemembersNapiHashForLocalFiles(t *testing.T) {
	svc := New(Options{NapiProjekt: config.NapiProjekt{Enabled: true}, CacheDir: t.TempDir()})
	video := make([]byte, 2<<20)
	hash, _ := NapiHash(bytes.NewReader(video), int64(len(video)))
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie}
	for _, tc := range []struct {
		id   string
		want string
	}{
		{"debrid:abc", ""},
		{"local:1", hash},
	} {
		svc.napiHashes = nil
		res := &core.Resolution{Release: core.Release{ID: tc.id, Name: "Film.mkv"}}
		svc.EnrichWithLocal(context.Background(), title, nil, res, bytesSource{bytes.NewReader(video)}, &core.MediaInfo{}, nil, Preferences{})
		if got := svc.lookupNapiHash(title, "Film.mkv"); got != tc.want {
			t.Fatalf("%s: hash %q, want %q", tc.id, got, tc.want)
		}
	}
}

type bytesSource struct{ *bytes.Reader }

func (b bytesSource) Name() string      { return "Film.mkv" }
func (b bytesSource) ReleaseID() string { return "local:1" }
func (b bytesSource) Close() error      { return nil }

// NapiProjekt sits behind a Cloudflare rule that answers a burst of a few
// lookups with 429 "error code: 1015" (seen live). That must fail only its
// own search, not pause OpenSubtitles' quota for every automatic lookup.
func TestNapiProjekt429DoesNotPauseOpenSubtitles(t *testing.T) {
	ctx := context.Background()
	budget := NewAutomaticBudget(store.OpenTest(t))
	svc := New(Options{NapiProjekt: config.NapiProjekt{Enabled: true}, CacheDir: t.TempDir(), NapiProjektURL: "https://napiprojekt.example", Napisy24URL: "https://napisy24.example"})
	actx := context.WithValue(ctx, automaticHTTPKey{}, budget)
	answer := func(raw string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}, Request: req}
	}
	for _, raw := range []string{"https://napiprojekt.example/unit_napisy/dl.php?f=x", "https://napisy24.example/libs/webapi.php?imdb=tt1"} {
		if err := svc.automaticPause(actx, answer(raw)); err != nil {
			t.Fatal(err)
		}
		if paused, err := budget.openSubtitlesPaused(ctx, time.Now()); err != nil || paused {
			t.Fatalf("%s paused OpenSubtitles: %v %v", raw, paused, err)
		}
	}
	if err := svc.automaticPause(actx, answer("https://api.opensubtitles.example/api/v1/subtitles")); err != nil {
		t.Fatal(err)
	}
	if paused, err := budget.openSubtitlesPaused(ctx, time.Now()); err != nil || !paused {
		t.Fatalf("an OpenSubtitles 429 must still pause it: %v %v", paused, err)
	}
}
