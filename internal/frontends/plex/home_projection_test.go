package plex

import (
	"context"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestPlaylistHomeProjectionPreservesHub(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	viewer := &core.User{ID: 1, IsOwner: true}
	if _, err := f.srv.playlists().Create(context.Background(), viewer.ID, "Test", []core.RatingKey{core.MovieKey(1)}); err != nil {
		t.Fatal(err)
	}
	pr := &Request{User: viewer}
	h, row, ok := f.srv.playlistsHubProjection(context.Background(), pr, 10)
	legacy, ok2 := f.srv.playlistsHub(context.Background(), pr, 10)
	if !ok || !ok2 || !reflect.DeepEqual(h, legacy) || len(row.Entries) != 1 || row.Entries[0].Kind != frontend.RowEntryPlaylist || row.Entries[0].Playlist.Title != "Test" || row.Entries[0].Playlist.Items != nil {
		t.Fatalf("projection mismatch: %+v %+v", h, row)
	}
}

func TestLiveHomeProjectionPreservesHub(t *testing.T) {
	f, _, channel := liveFixture(t)
	r := httptest.NewRequest("GET", "/hubs", nil)
	r = r.WithContext(withRequest(r.Context(), &Request{User: &core.User{ID: 1, IsOwner: true}}))
	h, row := f.srv.liveTVHubProjection(r)
	// A cold discovery build can outlast the frontend's short join window.
	deadline := time.Now().Add(5 * time.Second)
	for h == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		h, row = f.srv.liveTVHubProjection(r)
	}
	legacy := f.srv.liveTVHub(r)
	if h == nil || legacy == nil || h.HubIdentifier != liveHomeHubID || row.ID != liveHomeHubID || legacy.HubIdentifier != "livetv.onnow" {
		t.Fatalf("Home serves the one live row, the provider keeps On Now: %+v %+v", h, legacy)
	}
	if len(h.Metadata) != 1 || h.Metadata[0].Thumb == "" {
		t.Fatalf("Live TV shelf missing its tile image: %+v", h)
	}
	if card := h.Metadata[0]; card.Title != "Owner programme · "+channel.Name || card.GrandparentTitle != "Owner programme" {
		t.Fatalf("live card labels = %q / %q", card.Title, card.GrandparentTitle)
	}
	provider := *legacy
	provider.HubIdentifier = h.HubIdentifier
	if !reflect.DeepEqual(*h, provider) || len(row.Entries) != 1 {
		t.Fatalf("projection mismatch: %+v %+v", h, row)
	}
	c := row.Entries[0].LiveChannel
	if c == nil || c.ID != channel.ID || c.Current == nil || c.Current.Title != "Owner programme" || c.Current.Start.IsZero() || c.Current.End.IsZero() {
		t.Fatalf("bad live projection: %+v", c)
	}
}

func TestDisabledLiveHomeRowIsMissingFromPlexHubs(t *testing.T) {
	f, _, _ := liveFixture(t)
	f.srv.setRecommender(&hiddenHomeRows{&fakeRecommender{}})
	for _, target := range []string{"/hubs", liveProviderPath + "/hubs/discover", liveProviderPath + "/hubs/sections/home", liveProviderPath + "/hubs/promoted"} {
		res := f.request(t, "GET", target, map[string]string{"Accept": "application/json"})
		if res.Code != 200 || strings.Contains(res.Body.String(), "hub.livetv.onnow") {
			t.Fatalf("%s: disabled Live TV shelf returned: %d %s", target, res.Code, res.Body.String())
		}
	}
}
