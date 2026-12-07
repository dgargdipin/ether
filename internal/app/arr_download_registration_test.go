package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestArrDownloadRegistration(t *testing.T) {
	for _, kind := range []string{"radarr", "sonarr"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			db := store.OpenTest(t)
			a := &App{db: db, arrDownloads: &arrdownload.Service{DB: db}}
			var mu sync.Mutex
			clients := []collections.ArrDownloadClient{{ID: 1, Name: "Owner qBittorrent", Implementation: "QBittorrent"}}
			var writes, tests int
			root := t.TempDir()
			visible := true
			mounted := filepath.Join(root, "home")
			if kind == "sonarr" {
				mounted = "/downloads/ether/home"
			}
			const api = "/arr/api/v3/downloadclient"
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Header.Get("X-Api-Key") != "owner-arr-key" {
					t.Error("missing Arr API key")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodGet {
					switch r.URL.Path {
					case "/arr/api/v3/filesystem":
						var files []map[string]string
						if visible && r.URL.Query().Get("path") == mounted && r.URL.Query().Get("includeFiles") == "true" {
							entries, err := os.ReadDir(filepath.Join(root, "home"))
							if err != nil {
								t.Error(err)
							}
							for _, entry := range entries {
								if strings.HasPrefix(entry.Name(), "ether-folder-check-") {
									files = append(files, map[string]string{"name": entry.Name()})
								}
							}
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
						return
					case "/arr/api/v3/rootfolder", "/arr/api/v3/remotepathmapping":
						_, _ = w.Write([]byte("[]"))
						return
					}
				}
				if r.Method == http.MethodGet && r.URL.Path == api {
					_ = json.NewEncoder(w).Encode(clients)
					return
				}
				if r.Method == http.MethodDelete {
					writes++
					id, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, api+"/"))
					for i, c := range clients {
						if c.ID == id {
							clients = append(clients[:i], clients[i+1:]...)
							break
						}
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var want collections.ArrDownloadClient
				if err := json.NewDecoder(r.Body).Decode(&want); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				settings := map[string]any{}
				for _, field := range want.Fields {
					settings[field.Name] = field.Value
				}
				category := "movieCategory"
				if kind == "sonarr" {
					category = "tvCategory"
				}
				if settings[category] != "ether" || want.Priority != 1 || settings["host"] != "ether" {
					t.Errorf("unexpected client: %+v", want)
				}
				if r.URL.Path == api+"/test" && r.Method == http.MethodPost {
					tests++
					w.WriteHeader(http.StatusOK)
					return
				}
				writes++
				if r.Method == http.MethodPost && r.URL.Path == api {
					want.ID = len(clients) + 1
					clients = append(clients, want)
				} else if r.Method == http.MethodPut {
					for i, c := range clients {
						if c.ID == want.ID {
							clients[i] = want
						}
					}
				} else {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(want)
			}))
			defer fake.Close()

			row := config.ArrIntegration{ID: "home", Kind: kind, URL: fake.URL + "/arr", Name: "Home", APIKey: "owner-arr-key",
				DownloadClient: config.ArrDownloadClient{EtherURL: "http://ether:32450", CompletedPath: root},
			}
			syncClient := func() {
				t.Helper()
				if err := a.syncArrDownloadClient(ctx, row, true, false); err != nil {
					t.Fatal(err)
				}
			}
			syncClient()
			mu.Lock()
			if writes != 0 || tests != 0 {
				t.Error("a read-only connection wrote to the arr")
			}
			mu.Unlock()
			row.Mode = "full"
			syncClient()
			status := a.arrDownloads.Status(ctx, row.ID)
			if !status.Registered || status.EtherURL != row.DownloadClient.EtherURL || status.FolderPath != mounted || status.FolderState != "visible" {
				t.Fatalf("registration status: %+v", status)
			}
			entries, err := os.ReadDir(filepath.Join(root, "home"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("probe was left behind: %v (%v)", entries, err)
			}
			mu.Lock()
			if len(clients) != 3 || writes != 2 || tests != 2 {
				t.Errorf("registration: %d clients, %d writes, %d tests", len(clients), writes, tests)
			} else {
				clients[1].Name = "Renamed Ether client"
			}
			mu.Unlock()
			row.Mode = "readonly"
			syncClient()
			mu.Lock()
			if len(clients) != 1 || clients[0].ID != 1 || writes != 4 {
				t.Errorf("unregister changed the wrong clients: %+v", clients)
			}
			visible = false
			mu.Unlock()
			row.Mode = "full"
			syncClient()
			status = a.arrDownloads.Status(ctx, row.ID)
			mu.Lock()
			if status.Registered || status.FolderState != "missing" || writes != 4 {
				t.Errorf("invisible mount enabled a client: %+v, writes %d", status, writes)
			}
			mu.Unlock()
		})
	}
}

func TestArrDownloadAddressFallback(t *testing.T) {
	var tried []string
	var mu sync.Mutex
	row := config.ArrIntegration{ID: "home", Kind: "radarr", APIKey: "test-arr-key"}
	registered := arrDownloadDefinitions(row, "test-download-key")
	for i := range registered {
		registered[i].ID = i + 10
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v3/downloadclient" {
			_ = json.NewEncoder(w).Encode(registered)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/v3/downloadclient/test" || r.Header.Get("X-Api-Key") != "test-arr-key" {
			t.Errorf("unexpected test call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var want collections.ArrDownloadClient
		if err := json.NewDecoder(r.Body).Decode(&want); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, saved := range registered {
			if want.Name == saved.Name && want.ID != saved.ID {
				t.Errorf("retesting %s with ID %d, want %d", want.Implementation, want.ID, saved.ID)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		for _, f := range want.Fields {
			if f.Name == "host" {
				host, _ := f.Value.(string)
				mu.Lock()
				tried = append(tried, host)
				mu.Unlock()
				if host != "ether-lan.example" {
					w.WriteHeader(http.StatusBadRequest)
				}
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer fake.Close()
	row.URL = fake.URL
	got, err := verifyArrDownloadAddress(context.Background(), row, "test-download-key", []string{"https://ether-public.example", "http://ether-lan.example:32450"}, true)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || got != "http://ether-lan.example:32450" || strings.Join(tried, ",") != "ether-public.example,ether-lan.example,ether-lan.example" {
		t.Fatalf("address verification selected %q (%v), tried %v", got, err, tried)
	}
}
