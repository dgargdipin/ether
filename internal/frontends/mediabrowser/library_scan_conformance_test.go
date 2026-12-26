package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type mediaScanFixture struct {
	locations map[core.LibraryID][]string
	paths     map[frontend.RatingKey]string
	queued    [][]string
	full      []bool
	busy      bool
}

func (f *mediaScanFixture) Locations(context.Context) (map[core.LibraryID][]string, error) {
	return f.locations, nil
}

func (f *mediaScanFixture) ItemPaths(_ context.Context, keys []frontend.RatingKey) (map[frontend.RatingKey]string, error) {
	result := make(map[frontend.RatingKey]string, len(keys))
	for _, key := range keys {
		result[key] = f.paths[key]
	}
	return result, nil
}

func (f *mediaScanFixture) QueueScan(full bool, paths []string) bool {
	if f.busy {
		return false
	}
	f.queued = append(f.queued, slices.Clone(paths))
	f.full = append(f.full, full)
	return true
}

func TestArrMediaBrowserConnectionConformance(t *testing.T) {
	series, movie := core.ShowKey(123), core.MovieKey(456)
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			ctx := context.Background()
			identity := &memAPIKeyIdentity{
				Identity: frontendtest.Identity{SetupCompleteFunc: func() bool { return true }},
				owner:    &frontend.Viewer{ID: 1, IsOwner: true}, member: &frontend.Viewer{ID: 2}, now: time.Now,
			}
			_, token, err := identity.CreateAPIKey(ctx, "Arr")
			if err != nil {
				t.Fatal(err)
			}
			scan := &mediaScanFixture{
				locations: map[core.LibraryID][]string{
					1: {"/tv"}, 2: {"/movies"}, 3: {"/movies"}, 4: {"/tv"}, 5: {"/local"},
				},
				paths: map[frontend.RatingKey]string{series: "/tv/The Show", movie: "/movies/The Film"},
			}
			exp := frontendtest.Experience{
				ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
					return []frontend.View{
						{ID: "1", LibraryID: 1, Name: "TV Shows", Type: core.TypeShow},
						{ID: "2", LibraryID: 2, Name: "Movies", Type: core.TypeMovie},
						{ID: "3", LibraryID: 3, Name: "Radarr", Type: core.TypeMovie, Virtual: true},
						{ID: "4", LibraryID: 4, Name: "Sonarr", Type: core.TypeShow, Virtual: true},
						{ID: "5", LibraryID: 5, Name: "Local folders", Type: "folders", Virtual: true},
						{ID: "6", LibraryID: 6, Name: "One Pace", Type: core.TypeShow, Virtual: true, PluginID: "test.one-pace", KindKey: "series"},
					}, nil
				},
				LibraryItemsFunc: func(_ context.Context, v *frontend.Viewer, _ frontend.Device, scope string, q frontend.ItemQuery) (core.Page, error) {
					if !v.IsOwner || (scope != "" && scope != "1") || !q.Recursive || q.Limit != 0 ||
						q.Filter.YearFrom != 2020 || q.Filter.YearTo != 2020 || len(q.Types) != 1 {
						t.Fatalf("unexpected Arr browse: %+v, scope %q", q, scope)
					}
					title := core.Title{Key: series, Title: "The Show", Type: core.TypeShow, Year: 2020, IDs: core.IDs{TVDB: 123}}
					if q.Types[0] == core.TypeMovie {
						title = core.Title{Key: movie, Title: "The Film", Type: core.TypeMovie, Year: 2020, IDs: core.IDs{TMDB: 456}}
					}
					return core.Page{Items: []core.Title{title}, Total: 1}, nil
				},
			}
			name := frontend.Settings{"serverName": "Home Media", "quickConnect": false}
			inst, err := mount(ctx, frontend.Host{
				Identity: identity, Experience: exp, LibraryScanner: scan, Config: func() frontend.Settings { return name },
				HostConfig: func() frontend.HostConfig {
					// Protocol startup is complete even when the console setup flag is false.
					cfg := frontend.HostConfig{}
					cfg.Catalog.Language, cfg.Catalog.Region = "fr-CA", "ca"
					return cfg
				},
			}, "arr-test", protocol)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close(ctx) })

			call := func(method, path, credential, body string, status int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				if credential != "" {
					// Match the headers Sonarr and Radarr send together.
					req.Header.Set("X-MediaBrowser-Token", credential)
					req.Header.Set("Authorization", `MediaBrowser Token="`+credential+`"`)
				}
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, req)
				if w.Code != status {
					t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
				}
				return w
			}

			if protocol == "jellyfin" {
				info := call("GET", "/System/Info/Public", "", "", http.StatusOK)
				var public struct{ StartupWizardCompleted bool }
				if err := json.Unmarshal(info.Body.Bytes(), &public); err != nil || !public.StartupWizardCompleted {
					t.Fatalf("public setup state: %v %s", err, info.Body.String())
				}
			}
			call("POST", "/Notifications/Admin", token, `{"Name":"Test from Arr","Description":"Connection test"}`, http.StatusNoContent)
			call("POST", "/Notifications/Admin", "member-grant", `{}`, http.StatusForbidden)
			for _, path := range []string{"/System/Configuration", "/System/Configuration/public"} {
				call("GET", path, "", "", http.StatusUnauthorized)
				memberStatus := http.StatusOK
				if protocol == "emby" {
					memberStatus = http.StatusForbidden
				}
				call("GET", path, "member-grant", "", memberStatus)
				w := call("GET", path, token, "", http.StatusOK)
				var config map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &config); err != nil ||
					config["ServerName"] != "Home Media" || config["PreferredMetadataLanguage"] != "fr" || config["MetadataCountryCode"] != "CA" ||
					config["IsStartupWizardCompleted"] != true || config["QuickConnectAvailable"] != false {
					t.Fatalf("configuration projection: %v %s", err, w.Body.String())
				}
				if protocol == "jellyfin" && path == "/System/Configuration" {
					requireJellyfinSpec(t, "GET", path, w)
				}
			}

			type folderPaths struct {
				Locations      []string
				LibraryOptions struct {
					PathInfos []struct{ Path string }
				}
			}
			folders := call("GET", "/Library/MediaFolders", token, "", http.StatusOK)
			var media struct {
				Items []struct {
					ID string
					folderPaths
				}
			}
			if err := json.Unmarshal(folders.Body.Bytes(), &media); err != nil {
				t.Fatal(err)
			}
			virtual := call("GET", "/Library/VirtualFolders", token, "", http.StatusOK)
			var virtualFolders []struct {
				ItemID string
				folderPaths
			}
			if err := json.Unmarshal(virtual.Body.Bytes(), &virtualFolders); err != nil {
				t.Fatal(err)
			}
			wantLocations := [][]string{{"/tv"}, {"/movies"}, {"/movies"}, {"/tv"}, {"/local"}, {}}
			if len(media.Items) != len(wantLocations) || len(virtualFolders) != len(wantLocations) {
				t.Fatalf("expected six media folders and six virtual folders, got %d and %d", len(media.Items), len(virtualFolders))
			}
			byID := make(map[string]folderPaths, len(virtualFolders))
			for _, folder := range virtualFolders {
				byID[folder.ItemID] = folder.folderPaths
			}
			assertPaths := func(id string, folder folderPaths, want []string, wantOptions bool) {
				t.Helper()
				if id == "" || folder.Locations == nil || !slices.Equal(folder.Locations, want) {
					t.Fatalf("folder %q Locations: got %v, want %v", id, folder.Locations, want)
				}
				infos := folder.LibraryOptions.PathInfos
				if !wantOptions {
					if infos != nil {
						t.Fatalf("folder %q unexpectedly included PathInfos: %v", id, infos)
					}
					return
				}
				if infos == nil || len(infos) != len(want) {
					t.Fatalf("folder %q PathInfos: got %v, want %v", id, infos, want)
				}
				for idx, info := range infos {
					if info.Path != want[idx] {
						t.Fatalf("folder %q PathInfos[%d]: got %q, want %q", id, idx, info.Path, want[idx])
					}
				}
			}
			for idx, want := range wantLocations {
				item := media.Items[idx]
				assertPaths(item.ID, item.folderPaths, want, protocol == "emby")
				assertPaths(item.ID, byID[item.ID], want, true)
			}
			if protocol == "jellyfin" {
				requireJellyfinSpec(t, "GET", "/Library/MediaFolders", folders)
				requireJellyfinSpec(t, "GET", "/Library/VirtualFolders", virtual)
				const physicalPath = "/Library/PhysicalPaths"
				call("GET", physicalPath, "", "", http.StatusUnauthorized)
				call("GET", physicalPath, "member-grant", "", http.StatusForbidden)
				physical := call("GET", physicalPath, token, "", http.StatusOK)
				var paths []string
				if err := json.Unmarshal(physical.Body.Bytes(), &paths); err != nil || !slices.Equal(paths, []string{"/local", "/movies", "/tv"}) {
					t.Fatalf("physical paths: %v %s", err, physical.Body.String())
				}
				requireJellyfinSpec(t, "GET", physicalPath, physical)
			}

			// Sonarr's GetPaths reads Path and ProviderIds from /Items.
			for _, tc := range []struct {
				kind, provider, providerID string
				key                        frontend.RatingKey
			}{{"Series", "Tvdb", "123", series}, {"Movie", "Tmdb", "456", movie}} {
				path := "/Items?recursive=true&includeItemTypes=" + tc.kind + "&fields=Path,ProviderIds&years=2020"
				w := call("GET", path, token, "", http.StatusOK)
				var result struct {
					Items []struct {
						ID, Path    string
						ProviderIDs map[string]string
					}
				}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Items) != 1 ||
					result.Items[0].ID != ids.RatingKeyGUID(tc.key) || result.Items[0].ProviderIDs[tc.provider] != tc.providerID ||
					result.Items[0].Path != scan.paths[tc.key] {
					t.Fatalf("Arr path lookup: %v %s", err, w.Body.String())
				}
				if protocol == "jellyfin" {
					requireJellyfinSpec(t, "GET", "/Items", w)
				}
				body := fmt.Sprintf(`{"Updates":[{"Path":%q,"UpdateType":"Modified"}]}`, result.Items[0].Path)
				updated := call("POST", "/Library/Media/Updated", token, body, http.StatusNoContent)
				if protocol == "jellyfin" {
					requireJellyfinSpec(t, "POST", "/Library/Media/Updated", updated)
				}
			}
			scoped := call("GET", "/Items?recursive=true&includeItemTypes=Series&fields=Path,ProviderIds&years=2020&parentId="+media.Items[0].ID,
				token, "", http.StatusOK)
			var scopedItems struct{ Items []struct{ Path string } }
			if err := json.Unmarshal(scoped.Body.Bytes(), &scopedItems); err != nil || len(scopedItems.Items) != 1 ||
				scopedItems.Items[0].Path != scan.paths[series] {
				t.Fatalf("library-scoped Arr path lookup: %v %s", err, scoped.Body.String())
			}

			call("POST", "/Library/Media/Updated", token, `{"Updates":[]}`, http.StatusNoContent)
			call("POST", "/Library/Media/Updated", token, `{} {}`, http.StatusBadRequest)
			call("POST", "/Library/Media/Updated", "member-grant", `{"Updates":[]}`, http.StatusForbidden)
			call("POST", "/Library/Refresh", "member-grant", "", http.StatusForbidden)
			full := call("POST", "/Library/Refresh", token, "", http.StatusNoContent)
			if !slices.Equal(scan.full, []bool{false, false, true}) ||
				!slices.Equal(scan.queued[0], []string{scan.paths[series]}) ||
				!slices.Equal(scan.queued[1], []string{scan.paths[movie]}) || len(scan.queued[2]) != 0 {
				t.Fatalf("incorrect scan dispatch: %v %v", scan.full, scan.queued)
			}
			if protocol == "jellyfin" {
				requireJellyfinSpec(t, "POST", "/Library/Refresh", full)
			}
			scan.busy = true
			call("POST", "/Library/Refresh", token, "", http.StatusServiceUnavailable)
		})
	}
}
