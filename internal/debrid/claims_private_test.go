package debrid

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// A private torrent that carries its trackers is downloaded as itself: its
// original file is uploaded (Real-Debrid's addTorrent) and the request is
// not cached-only. Its claim is a download, not a cached-only trial, so it
// gets no cleanup deadline.
func TestPrivateTrackerUploadClaimIsDownload(t *testing.T) {
	bstr := func(v string) string { return fmt.Sprintf("%d:%s", len(v), v) }
	announce := "https://tracker.example/fixture/announce"
	doc := "d8:announce" + bstr(announce) + "4:infod6:lengthi1234e4:name9:Movie.mkv7:privatei1eee"
	meta, err := newznab.ParseTorrent([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	selected := false
	mux := http.NewServeMux()
	mux.HandleFunc("GET /release", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, doc) })
	mux.HandleFunc("GET /torrents", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) })
	mux.HandleFunc("PUT /torrents/addTorrent", func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); string(body) != doc {
			t.Error("the provider did not receive the original torrent file")
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"T1","uri":"x"}`)
	})
	mux.HandleFunc("GET /torrents/info/T1", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		status, sel := "waiting_files_selection", 0
		if selected {
			status, sel = "downloading", 1
		}
		fmt.Fprintf(w, `{"id":"T1","hash":"%s","status":"%s","files":[{"id":1,"path":"/Movie.mkv","bytes":1234,"selected":%d}],"links":[]}`, meta.InfoHash, status, sel)
	})
	mux.HandleFunc("POST /torrents/selectFiles/T1", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		selected = true
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	defer server.Close()

	db := store.OpenTest(t)
	inner := newznab.NewManager(nil, []config.Indexer{{
		ID: "fixture", Name: "fixture", URL: server.URL, Enabled: true, Protocol: "torrent", DailyGrabs: 10,
	}}, newznab.Options{})
	svc := NewService(config.Debrid{Providers: []config.DebridProvider{{
		ID: "test", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true,
	}}}, Options{ProviderOptions: fastOpts(server.URL), DB: db, InstallID: claimTestInstall})
	t.Cleanup(svc.Close)
	rel := core.Release{
		ID: "fixture-release", GUID: "fixture-release", Indexer: "fixture", IndexerID: "fixture",
		Name: "Movie.mkv", Protocol: core.ProtocolTorrent, Private: true, InfoHash: meta.InfoHash, NZBURL: server.URL + "/release",
	}
	_, _ = NewIndexer(inner, svc).QueueDownload(t.Context(), rel)
	mu.Lock()
	sent := slices.Clone(requests)
	mu.Unlock()
	if !slices.Contains(sent, "PUT /torrents/addTorrent") {
		t.Fatalf("no torrent upload: %v", sent)
	}
	flushClaims(t, svc.claims)
	var purpose, origin string
	var cachedOnly, cleanupDue int64
	if err := db.QueryRow(`SELECT purpose, cached_only, cleanup_due, origin FROM debrid_claims`).Scan(&purpose, &cachedOnly, &cleanupDue, &origin); err != nil {
		t.Fatal(err)
	}
	if purpose != purposeDownload || cachedOnly != 0 || cleanupDue != 0 {
		t.Fatalf("claim purpose=%s cached_only=%d cleanup_due=%d, want a download, not cached-only, no cleanup deadline", purpose, cachedOnly, cleanupDue)
	}
	if origin != originCreated {
		t.Fatalf("origin %s, want created (the upload answered 201)", origin)
	}
}
