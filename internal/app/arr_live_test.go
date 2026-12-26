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

	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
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
	a.arrDownloads = &arrdownload.Service{DB: db, Lookup: a.downloadConnection, Source: arrDownloadSource{a}}
	incoming := http.NewServeMux()
	incoming.HandleFunc("POST "+arrWebhookRoute+"{connection}", a.receiveArrEvent)
	callback := httptest.NewServer(incoming)
	defer callback.Close()
	var callsMu sync.Mutex
	var calls []string
	var notification map[string]any
	downloadClients := []collections.ArrDownloadClient{}
	var registeredSecret string
	completed := t.TempDir()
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
		case "GET /api/v3/rootfolder":
			_, _ = fmt.Fprint(w, `[{"id":1,"path":"/movies"}]`)
		case "GET /api/v3/movie/17":
			_, _ = fmt.Fprint(w, `{"id":17,"tmdbId":101,"monitored":false,"hasFile":true,"path":"/movies/Sample Movie","movieFile":{"relativePath":"movie.mkv"}}`)
		case "GET /api/v3/filesystem":
			folder := r.URL.Query().Get("path")
			if filepath.Dir(folder) != completed || r.URL.Query().Get("includeFiles") != "true" {
				t.Errorf("unexpected completed folder lookup: %s", r.URL.RawQuery)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			entries, err := os.ReadDir(folder)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			files := make([]map[string]string, 0, len(entries))
			for _, entry := range entries {
				files = append(files, map[string]string{"name": entry.Name()})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
		case "GET /api/v3/downloadclient":
			_ = json.NewEncoder(w).Encode(downloadClients)
		case "POST /api/v3/downloadclient/test":
			w.WriteHeader(http.StatusOK)
		case "POST /api/v3/downloadclient":
			var client collections.ArrDownloadClient
			if err := json.NewDecoder(r.Body).Decode(&client); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			client.ID = 8
			downloadClients = append(downloadClients, client)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(client)
		case "DELETE /api/v3/downloadclient/8":
			downloadClients = nil
			w.WriteHeader(http.StatusNoContent)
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
		DownloadClient:  config.ArrDownloadClient{EtherURL: callback.URL, CompletedPath: completed},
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
	if saved.Mode != "readonly" || saved.Live || fmt.Sprint(calls) != "[]" {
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
	row, ok := a.downloadConnection(saved.ID)
	if !ok {
		t.Fatal("missing saved Arr download connection")
	}
	if err := a.syncArrDownloadClient(ctx, row, false, false); err != nil {
		t.Fatal(err)
	}
	if status := a.arrDownloads.Status(ctx, saved.ID); !status.Registered {
		t.Fatalf("missing Arr download client registration: %+v", status)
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
	// The Arr file now reaches playback as a native local file; the
	// identity the scanner trusts comes from the stored snapshot.
	infos, err := a.localArrForRoot(ctx, localmedia.Root{Path: root})
	if err != nil {
		t.Fatal(err)
	}
	info, ok := infos["Sample Movie/movie.mkv"]
	if !ok || info.IDs.TMDB != 101 || info.Kind != "movie" {
		t.Fatalf("arr identity for local root: %+v", infos)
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
	infos, err = a.localArrForRoot(ctx, localmedia.Root{Path: root})
	if err != nil || len(infos) != 0 {
		t.Fatalf("a deleted movie still asserts identity: %+v, %v", infos, err)
	}
	body.Mode = "readonly"
	_ = save("PUT", path, 200)
	event(`{"eventType":"Download","movie":{"id":17}}`, secret, 404)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("delete %d: %s", w.Code, w.Body.String())
	}
	var result arrDeleteResult
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.Webhook != "done" || result.DownloadClient != "done" {
		t.Fatalf("cleanup outcomes: %+v", result)
	}
	var webhook, download bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM arr_webhooks WHERE connection_id=?),
		EXISTS (SELECT 1 FROM arr_download_connections WHERE connection_id=?)`, saved.ID, saved.ID).Scan(&webhook, &download); err != nil {
		t.Fatal(err)
	}
	if webhook || download {
		t.Fatalf("local registrations still present: webhook=%t download=%t", webhook, download)
	}
	want := []string{
		"GET /api/v3/notification", "POST /api/v3/notification",
		"GET /api/v3/filesystem", "GET /api/v3/downloadclient", "POST /api/v3/downloadclient/test",
		"GET /api/v3/downloadclient", "POST /api/v3/downloadclient",
		"GET /api/v3/movie/17", "GET /api/v3/notification", "DELETE /api/v3/notification/7",
		"GET /api/v3/downloadclient", "DELETE /api/v3/downloadclient/8",
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if notification != nil || len(downloadClients) != 0 {
		t.Fatal("remote registrations still present")
	}
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", calls, want)
	}
}
