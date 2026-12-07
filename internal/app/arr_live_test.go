package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestArrLiveModeWebhookAndLocalFile(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(101), Type: core.TypeMovie, IDs: core.IDs{TMDB: 101}, Title: "Sample Movie", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := cat.UpsertDetailedTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, db: db, catalog: cat, collections: cols, log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	incoming := http.NewServeMux()
	incoming.HandleFunc("POST "+arrWebhookRoute+"{connection}", a.receiveArrEvent)
	callback := httptest.NewServer(incoming)
	defer callback.Close()
	var callsMu sync.Mutex
	var calls []string
	var notification map[string]any
	var registeredSecret string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsMu.Lock()
		defer callsMu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("X-Api-Key") != "test-key" {
			t.Error("request did not use the saved Arr key")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/notification":
			rows := []any{map[string]any{"id": 99, "name": "Existing webhook", "implementation": "Webhook"}}
			if notification != nil {
				rows = append(rows, notification)
			}
			_ = json.NewEncoder(w).Encode(rows)
		case "POST /api/v3/notification":
			if err := json.NewDecoder(r.Body).Decode(&notification); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			for _, flag := range []string{"onGrab", "onDownload", "onUpgrade", "onRename", "onMovieAdded", "onMovieDelete", "onMovieFileDelete"} {
				if notification[flag] != true {
					t.Errorf("expected %s on", flag)
				}
			}
			if notification["implementation"] != "Webhook" || notification["configContract"] != "WebhookSettings" {
				t.Errorf("wrong implementation")
			}
			fields := map[string]any{}
			for _, raw := range notification["fields"].([]any) {
				field := raw.(map[string]any)
				fields[field["name"].(string)] = field["value"]
			}
			registeredSecret, _ = fields["password"].(string)
			event, err := http.NewRequest(http.MethodPost, fields["url"].(string), strings.NewReader(`{"eventType":"Test"}`))
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			event.SetBasicAuth("ether", registeredSecret)
			response, err := callback.Client().Do(event)
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			_ = response.Body.Close()
			if response.StatusCode != 204 {
				t.Errorf("test webhook returned %d", response.StatusCode)
			}
			notification["id"] = 7
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(notification)
		case "DELETE /api/v3/notification/7":
			notification = nil
			w.WriteHeader(204)
		case "GET /api/v3/movie/17":
			_, _ = fmt.Fprint(w, `{"id":17,"tmdbId":101,"monitored":false,"hasFile":true,"path":"/movies/Sample Movie","movieFile":{"relativePath":"movie.mkv"}}`)
		default:
			t.Errorf("unexpected Arr request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Sample Movie"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Sample Movie", "movie.mkv"), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	body := config.ArrIntegration{Kind: "radarr", Name: "Movies", URL: server.URL, APIKey: "test-key",
		ArrSyncSettings: config.ArrSyncSettings{WebhookBaseURL: callback.URL, ArrPath: "/movies", EtherPath: root},
	}
	handler := (&librariesConsole{app: a}).arrIntegrationsHandler()
	save := func(method, path string, status int) arrIntegrationDTO {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(string(encoded))))
		if w.Code != status {
			t.Fatalf("save %d: %s", w.Code, w.Body.String())
		}
		var saved arrIntegrationDTO
		if w.Code != 204 {
			if err := json.NewDecoder(w.Body).Decode(&saved); err != nil {
				t.Fatal(err)
			}
		}
		return saved
	}
	saved := save("POST", "/", 200)
	if saved.Mode != "readonly" || saved.Live || len(calls) != 0 {
		t.Fatalf("default is not read only: %+v, %v", saved, calls)
	}
	if err := a.applyArrTitleAction(ctx, arrTitleRequest{Connection: saved.ID, TitleKey: title.Key.String()}); err == nil {
		t.Fatal("read only accepted an add")
	}
	body.Mode = "full"
	path := "/" + saved.ID
	saved = save("PUT", path, 200)
	callsMu.Lock()
	secret := registeredSecret
	callsMu.Unlock()
	if !saved.Live || secret == "" || secret == body.APIKey || strings.Contains(saved.APIKey, secret) {
		t.Fatal("missing isolated webhook registration")
	}
	event := func(payload, password string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", arrWebhookRoute+saved.ID, strings.NewReader(payload))
		r.SetBasicAuth("ether", password)
		incoming.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("webhook status %d, want %d", w.Code, status)
		}
	}
	event(`{"eventType":"Download","movie":{"id":17}}`, body.APIKey, 401)
	event(`{"eventType":"Download","movie":{"id":17}}`, secret, 204)
	item, err := a.storedArrItem(ctx, saved.ArrIntegration, title.Key)
	if err != nil || item.ID != 17 || item.Monitored {
		t.Fatalf("missing unmonitored membership: %+v, %v", item, err)
	}
	if status := a.arrLiveStatus(ctx, saved.ArrIntegration); status.LastEvent == 0 {
		t.Fatal("missing last event")
	}
	rels := a.arrLocalReleases(ctx, core.SearchRequest{Type: core.TypeMovie, ArrTitleKey: title.Key, Title: title.Title, IDs: title.IDs})
	if len(rels) != 1 {
		t.Fatalf("local releases: %+v", rels)
	}
	sources := adapters.NewStreamSources(nil)
	sources.SetArrFiles(a.arrLocalReleases, a.prepareArrFile, a.openArrFile)
	payload, err := sources.FetchNZB(ctx, rels[0])
	if err != nil {
		t.Fatal(err)
	}
	media, err := sources.WrapEngine(nil).Open(ctx, rels[0].ID, payload)
	if err != nil {
		t.Fatal(err)
	}
	var sample [6]byte
	if _, err := media.ReadAt(sample[:], 0); err != nil || string(sample[:]) != "sample" {
		t.Errorf("mapped data: %q, %v", sample, err)
	}
	_ = media.Close()
	// Replace the mapped movie with a library link to an unmounted target.
	moviePath := filepath.Join(root, "Sample Movie", "movie.mkv")
	if err := os.Remove(moviePath); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "unmounted", "movie.mkv")
	if err := os.Symlink(missing, moviePath); err != nil {
		t.Fatal(err)
	}
	sources = adapters.NewStreamSources(arrFallbackIndexer{})
	sources.SetArrFiles(a.arrLocalReleases, a.prepareArrFile, a.openArrFile)
	found, err := sources.Search(ctx, core.SearchRequest{Type: core.TypeMovie, ArrTitleKey: title.Key, Title: title.Title, IDs: title.IDs})
	if err != nil || len(found) != 1 || found[0].ID != "remote" {
		t.Fatalf("broken link blocked remote fallback: %+v, %v", found, err)
	}
	files := a.arrFileChecks.status(saved.ArrIntegration)
	if files == nil || files.Reachable != 0 || files.Unreachable != 1 || files.ExamplePath != missing || !files.SymlinkTarget {
		t.Fatalf("broken symlink status: %+v", files)
	}

	a.arrEvents = make(chan queuedArrEvent, 1)
	func() {
		a.arrMu.Lock()
		defer a.arrMu.Unlock()
		event(`{"eventType":"MovieDelete","movie":{"id":17}}`, secret, 202)
		select {
		case pending := <-a.arrEvents:
			if got := a.applyArrEvent(ctx, pending); got != 204 {
				t.Fatalf("queued delete returned %d", got)
			}
		default:
			t.Fatal("busy connection did not queue the event")
		}
	}()
	if releases := a.arrLocalReleases(ctx, core.SearchRequest{Type: core.TypeMovie, ArrTitleKey: title.Key}); len(releases) != 0 {
		t.Fatal("a deleted movie still offers its file")
	}
	body.Mode = "readonly"
	_ = save("PUT", path, 200)
	event(`{"eventType":"Download","movie":{"id":17}}`, secret, 404)
	_ = save("DELETE", path, 204)
	want := []string{"GET /api/v3/notification", "POST /api/v3/notification", "GET /api/v3/movie/17", "GET /api/v3/notification", "DELETE /api/v3/notification/7"}
	callsMu.Lock()
	defer callsMu.Unlock()
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", calls, want)
	}
}

func TestArrMappedFileExcludesEscapes(t *testing.T) {
	root := t.TempDir()
	row := config.ArrIntegration{ArrSyncSettings: config.ArrSyncSettings{ArrPath: `D:\Movies`, EtherPath: root}}
	for _, name := range []string{"test.MKV", "test.STRM"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := openMappedArrFile(row, `d:\movies\test.MKV`)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	for _, raw := range []string{`D:\Movies\..\test.MKV`, `D:\MoviesElsewhere\test.MKV`} {
		if f, err := openMappedArrFile(row, raw); err == nil {
			_ = f.Close()
			t.Errorf("allowed %s", raw)
		}
	}
}

func TestArrSonarrFileUsesTVDBEpisodeIdentity(t *testing.T) {
	item := collections.ArrItem{EpisodePaths: []collections.ArrEpisodePath{
		{Season: 1, Episode: 9, TVDB: 45, Path: "/shows/clip.mkv"},
		{Season: 2, Episode: 1, TVDB: 46, Path: "/shows/other.mkv"},
	}}
	req := core.SearchRequest{Season: 2, Episode: 1, ArrEpisodeTVDB: 45}
	season, episode := arrPlaybackCoordinates(item, req)
	if p := arrPlaybackPath(item, season, episode); p != "/shows/clip.mkv" {
		t.Fatalf("wrong file for TVDB episode 45: %q", p)
	}
	req.ArrEpisodeTVDB = 47
	season, episode = arrPlaybackCoordinates(item, req)
	if p := arrPlaybackPath(item, season, episode); p != "" {
		t.Fatalf("different TVDB episode claimed the file %q", p)
	}
}

type arrFallbackIndexer struct{}

func (arrFallbackIndexer) Name() string { return "remote" }
func (arrFallbackIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return []core.Release{{ID: "remote"}}, nil
}
func (arrFallbackIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return []byte("remote"), nil
}

func TestArrSymlinkPathMappings(t *testing.T) {
	library, mount := t.TempDir(), t.TempDir()
	for _, p := range []string{filepath.Join(library, "inside.mkv"), filepath.Join(mount, "target.mkv"), filepath.Join(mount, "link.strm")} {
		if err := os.WriteFile(p, []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"relative.mkv":       "inside.mkv",
		"library.mkv":        "/arr/movies/inside.mkv",
		"mounted.mkv":        "/debrid/target.mkv",
		"mount-relative.mkv": "../../debrid/target.mkv",
		"same-path.mkv":      filepath.Join(mount, "target.mkv"),
		"mount-directory":    "/debrid",
		"stream-link.mkv":    "/debrid/link.strm",
		"cycle.mkv":          "cycle.mkv",
	} {
		if err := os.Symlink(target, filepath.Join(library, name)); err != nil {
			t.Fatal(err)
		}
	}
	row := config.ArrIntegration{ID: "movies", Mode: "readonly", ArrSyncSettings: config.ArrSyncSettings{
		ArrPath: "/arr/movies", EtherPath: library, ArrMountPath: "/debrid", EtherMountPath: mount,
	}}
	a := &App{}
	for _, name := range []string{"relative.mkv", "library.mkv", "mounted.mkv", "mount-relative.mkv", "mount-directory/target.mkv", "same-path.mkv"} {
		f, err := a.checkArrFile(row, "/arr/movies/"+name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = f.Close()
	}
	streamLink, err := a.checkArrFile(row, "/arr/movies/stream-link.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if !arrStreamLink(streamLink.Name()) {
		t.Fatal("a .strm symlink lost its target type")
	}
	_ = streamLink.Close()
	if f, err := a.checkArrFile(row, "/arr/movies/cycle.mkv"); err == nil {
		_ = f.Close()
		t.Fatal("a cyclic link was offered as media")
	}
	status := a.arrFileChecks.status(row)
	if status == nil || status.Reachable != 6 || status.Unreachable != 1 || !status.SymlinkTarget {
		t.Fatalf("checks: %+v", status)
	}
	samePath := row
	samePath.ArrMountPath, samePath.EtherMountPath = "", ""
	f, err := openMappedArrFile(samePath, "/arr/movies/same-path.mkv")
	if err != nil {
		t.Fatalf("same-path mount: %v", err)
	}
	_ = f.Close()

	row.EtherMountPath = t.TempDir()
	if status := a.arrFileChecks.status(row); status != nil {
		t.Fatalf("mapping change reused stale checks: %+v", status)
	}
}
