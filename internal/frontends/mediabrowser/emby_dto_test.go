package mediabrowser

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestEmbyItemDetailUsesKnownSourceFacts(t *testing.T) {
	i := &instance{}
	m := map[string]any{}
	i.embyItemDetailDTO(m, frontend.ItemDetail{})
	if _, ok := m["Size"]; ok || m["SupportsSync"] != false {
		t.Fatalf("unknown source facts: %#v", m)
	}
	added := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	parts := 1
	i.embyItemDetailDTO(m, frontend.ItemDetail{Versions: []frontend.Version{{AddedAt: added, FileName: "movie.mp4", PartCount: &parts, Media: core.MediaInfo{
		Container: "mp4", Size: 123, BitrateKbps: 456, Streams: []core.StreamInfo{{Type: "video", Width: 1920, Height: 1080}}, Chapters: []core.Chapter{{Title: "Opening", Start: time.Second}},
	}}}})
	if _, ok := m["DateCreated"]; ok {
		t.Fatal("catalogue fallback was presented as a source creation date")
	}
	if m["FileName"] != "movie.mp4" || m["PartCount"] != 1 || m["Container"] != "mp4" || m["Size"] != int64(123) || m["Bitrate"] != 456000 || m["Width"] != 1920 || m["Height"] != 1080 {
		t.Fatalf("source facts: %#v", m)
	}
	chapter := m["Chapters"].([]any)[0].(map[string]any)
	if chapter["Name"] != "Opening" || chapter["StartPositionTicks"] != int64(10000000) || chapter["ChapterIndex"] != 0 {
		t.Fatalf("chapter facts: %#v", chapter)
	}
	ambiguous := map[string]any{}
	i.embyItemDetailDTO(ambiguous, frontend.ItemDetail{Versions: []frontend.Version{{Media: core.MediaInfo{Size: 123}}, {Media: core.MediaInfo{Size: 456}}}})
	if _, ok := ambiguous["Size"]; ok {
		t.Fatalf("selected an unspecified version: %#v", ambiguous)
	}
	richer := map[string]any{}
	i.embyItemDetailDTO(richer, frontend.ItemDetail{Versions: []frontend.Version{
		{Media: core.MediaInfo{Container: "mp4", Size: 10, BitrateKbps: 100, Streams: []core.StreamInfo{{Type: "video", Index: 0, Codec: "h264", Width: 1280, Height: 720}}}},
		{FileName: "big.mp4", Media: core.MediaInfo{Container: "mp4", Size: 99, BitrateKbps: 8000, Streams: []core.StreamInfo{{Type: "video", Index: 0, Codec: "h264", Width: 3840, Height: 2160}, {Type: "audio", Index: 1, Codec: "aac"}}}},
	}})
	streams, _ := richer["MediaStreams"].([]any)
	if richer["FileName"] != "big.mp4" || richer["Container"] != "mp4" || richer["MimeType"] != "video/mp4" || richer["Size"] != int64(99) || richer["Bitrate"] != 8000000 || richer["Width"] != 3840 || richer["Height"] != 2160 || len(streams) != 2 {
		t.Fatalf("primary version: %#v", richer)
	}
	unsafe := map[string]any{}
	i.embyItemDetailDTO(unsafe, frontend.ItemDetail{Versions: []frontend.Version{{FileName: "private/secret.mkv"}}})
	if _, ok := unsafe["FileName"]; ok {
		t.Fatal("source path leaked as a filename")
	}
}

// TestEmbyListFieldsEmitsRequestedCollections checks that an Emby list row
// carries the collection keys the request's Fields names as arrays, matching
// Emby's presence semantics, and drops them otherwise.
func TestEmbyListFieldsEmitsRequestedCollections(t *testing.T) {
	i := &instance{protocol: "emby"}
	item := map[string]any{"Id": "x"}
	r := httptest.NewRequest("GET", "/Users/1/Items?Fields=People,Studios,Genres,Chapters,RemoteTrailers,Taglines,MediaSources", nil)
	i.embyListFields(r, item)
	for _, key := range []string{"People", "Studios", "GenreItems", "Chapters", "RemoteTrailers", "Taglines", "MediaSources"} {
		v, ok := item[key].([]any)
		if !ok || v == nil {
			t.Fatalf("%s not an empty array: %#v", key, item[key])
		}
	}
	bare := map[string]any{"Id": "x", "People": []any{map[string]any{"Name": "n"}}}
	i.embyListFields(httptest.NewRequest("GET", "/Users/1/Items", nil), bare)
	if _, ok := bare["People"]; ok {
		t.Fatalf("ungated collection survived: %#v", bare)
	}
}

func TestEmbyInfuseListFileIncludesUncachedMovie(t *testing.T) {
	i := &instance{protocol: "emby"}
	r := withJellyfinListFiles(httptest.NewRequest("GET", "/Users/1/Items?Fields=Etag,MediaSources,Path", nil))
	r.Header.Set("X-Emby-Client", "Infuse-Direct")
	title := frontend.Title{Key: 5, Type: "movie", Title: "Sintel", Year: 2010, Runtime: 15 * time.Minute}
	item := i.itemDTO(r, title, frontend.WatchStatus{})
	i.shapeJellyfinItem(r, &frontend.Viewer{ID: 1}, item, title)
	i.embyListFields(r, item)
	sources, ok := item["MediaSources"].([]any)
	if !ok || len(sources) != 1 || item["Etag"] == nil || item["Path"] != "/Movies/Sintel (2010)/Sintel (2010).mkv" {
		t.Fatalf("uncached browse row: %#v", item)
	}
	source := sources[0].(map[string]any)
	if source["ItemId"] != item["Id"] || source["Path"] != item["Path"] || source["SupportsDirectPlay"] != false {
		t.Fatalf("uncached browse source: %#v", source)
	}
	pathOnly := withJellyfinListFiles(httptest.NewRequest("GET", "/Users/1/Items?Fields=Path", nil))
	pathOnly.Header.Set("X-Emby-Client", "Infuse-Direct")
	row := i.itemDTO(pathOnly, title, frontend.WatchStatus{})
	i.shapeJellyfinItem(pathOnly, &frontend.Viewer{ID: 1}, row, title)
	if row["Path"] != "/Movies/Sintel (2010)/Sintel (2010).mkv" {
		t.Fatalf("path-only browse row: %#v", row)
	}
	placeholder := map[string]any{"Id": item["Id"], "IsPlaceHolder": true}
	i.embyInfuseListFile(r, placeholder, title)
	if placeholder["Path"] != nil || placeholder["MediaSources"] != nil {
		t.Fatalf("placeholder offered playback metadata: %#v", placeholder)
	}
}

// TestEmbySeriesDetailFacts checks the series-only detail keys Emby clients
// read: an empty AirDays array, the default Aired display order and the
// season child count.
func TestEmbySeriesDetailFacts(t *testing.T) {
	i := &instance{protocol: "emby"}
	m := map[string]any{}
	i.embyItemDetailDTO(m, frontend.ItemDetail{Title: frontend.Title{Type: "show", ChildCount: 3}})
	if days, ok := m["AirDays"].([]any); !ok || days == nil {
		t.Fatalf("AirDays: %#v", m["AirDays"])
	}
	if m["DisplayOrder"] != "Aired" || m["ChildCount"] != 3 {
		t.Fatalf("series facts: %#v", m)
	}
	movie := map[string]any{}
	i.embyItemDetailDTO(movie, frontend.ItemDetail{Title: frontend.Title{Type: "movie"}})
	if _, ok := movie["AirDays"]; ok {
		t.Fatalf("AirDays leaked to a movie: %#v", movie)
	}
	if _, ok := movie["DisplayOrder"]; ok {
		t.Fatalf("DisplayOrder leaked to a movie: %#v", movie)
	}
}

func TestEmbyItemBaseDoesNotChangeJellyfin(t *testing.T) {
	title := frontend.Title{Title: "Example", SortTitle: "Example, The", Type: "movie", IDs: core.IDs{IMDB: "tt1234567", TMDB: 42}}
	emby := (&instance{protocol: "emby"}).itemDTO(nil, title, frontend.WatchStatus{})
	jellyfin := (&instance{protocol: "jellyfin"}).itemDTO(nil, title, frontend.WatchStatus{})
	if emby["LockData"] != false || emby["ForcedSortName"] != title.SortTitle || emby["ParentId"] == "" || emby["ParentId"] == nil {
		t.Fatalf("Emby base fields: %#v", emby)
	}
	if _, ok := jellyfin["LockData"]; ok {
		t.Fatalf("Emby field leaked to Jellyfin: %#v", jellyfin)
	}
	if _, ok := jellyfin["ParentId"]; ok {
		t.Fatalf("library parent leaked to Jellyfin: %#v", jellyfin)
	}
	urls := emby["ExternalUrls"].([]any)
	if len(urls) != 2 || urls[0].(map[string]string)["Url"] != "https://www.imdb.com/title/tt1234567/" || urls[1].(map[string]string)["Url"] != "https://www.themoviedb.org/movie/42" {
		t.Fatalf("external URLs: %#v", urls)
	}
	invalid := (&instance{protocol: "emby"}).itemDTO(nil, frontend.Title{IDs: core.IDs{IMDB: "tt1/../../unsafe"}}, frontend.WatchStatus{})
	if _, ok := invalid["ExternalUrls"]; ok {
		t.Fatal("invalid provider ID produced a URL")
	}
}

func TestEmbyItemPreferenceIDUsesViewerScopedStore(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	host := frontend.Host{Identity: identity, Preferences: frontendtest.Preferences{}}
	inst, err := (Emby{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	item := inst.(*instance).itemDTO(nil, frontend.Title{Key: 5, Type: "movie"}, frontend.WatchStatus{})
	key, ok := item["DisplayPreferencesId"].(string)
	if !ok || key == "" || key != item["Id"] {
		t.Fatal(item)
	}
	r := httptest.NewRequest("GET", "/DisplayPreferences/"+key+"?client=Emby", nil)
	r.Header.Set("X-Emby-Token", "grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Id":"`+key+`"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, ok := (&instance{protocol: "emby"}).itemDTO(nil, frontend.Title{Key: 5, Type: "movie"}, frontend.WatchStatus{})["DisplayPreferencesId"]; ok {
		t.Fatal("advertised unavailable preferences")
	}
}
