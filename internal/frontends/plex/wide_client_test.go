package plex

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func TestWideRowPreservesPortraitOnWebBundleClients(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	wide := core.Hub{ID: "row.wide", Title: "Wide films", Type: core.TypeMovie, Items: []core.Title{fightClub}, Promoted: true}
	f.srv.setRecommender(presentLayout{
		fakeRecommender: &fakeRecommender{
			home:    []core.Hub{wide},
			section: map[core.MediaType][]core.Hub{core.TypeMovie: {wide}},
		},
		order: []string{wide.ID},
		stamp: "wide-client-layout",
		present: map[string]core.RowPresentation{
			wide.ID: {Layout: core.RowStyleWide},
		},
	})

	// Decode only the fields this test reads. The plex model is written with
	// plex tags, and encoding/json matches keys without case, so the "Rating"
	// tag array would collide with the "rating" score.
	type wireItem struct {
		Thumb, Art string
		Image      []model.Image
	}
	type wireMeta struct{ DisplayImage []model.DisplayImage }
	toMetadata := func(items []wireItem) []model.Metadata {
		out := make([]model.Metadata, 0, len(items))
		for _, item := range items {
			out = append(out, model.Metadata{Thumb: item.Thumb, Art: item.Art, Image: item.Image})
		}
		return out
	}
	toMeta := func(meta *wireMeta) *model.Meta {
		if meta == nil {
			return nil
		}
		return &model.Meta{DisplayImage: meta.DisplayImage}
	}
	decodeContainer := func(t *testing.T, body []byte) model.MediaContainer {
		t.Helper()
		var wire struct {
			MediaContainer struct {
				Hub []struct {
					Key, HubKey string
					Meta        *wireMeta
					Metadata    []wireItem
				}
				Meta     *wireMeta
				Metadata []wireItem
			}
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("decode response: %v: %s", err, string(body))
		}
		mc := model.MediaContainer{Meta: toMeta(wire.MediaContainer.Meta), Metadata: toMetadata(wire.MediaContainer.Metadata)}
		for _, hub := range wire.MediaContainer.Hub {
			mc.Hub = append(mc.Hub, model.Hub{Key: hub.Key, HubKey: hub.HubKey, Meta: toMeta(hub.Meta), Metadata: toMetadata(hub.Metadata)})
		}
		return mc
	}

	assertPortrait := func(t *testing.T, label string, item model.Metadata, meta *model.Meta) {
		t.Helper()
		if !strings.Contains(item.Thumb, "/thumb/") || item.Thumb == item.Art {
			t.Fatalf("%s: expected portrait thumb, got thumb=%q art=%q", label, item.Thumb, item.Art)
		}
		if got := imageURL(item, "coverPoster"); got != item.Thumb {
			t.Fatalf("%s: coverPoster=%q, want portrait thumb=%q", label, got, item.Thumb)
		}
		if got := imageURL(item, "coverArt"); got != "" {
			t.Fatalf("%s: unexpected coverArt=%q on portrait-only client", label, got)
		}
		if meta != nil {
			for _, di := range meta.DisplayImage {
				if di.ImageType == "coverArt" {
					t.Fatalf("%s: unexpected coverArt DisplayImage=%+v", label, meta.DisplayImage)
				}
			}
		}
	}

	assertLandscape := func(t *testing.T, label string, item model.Metadata, meta *model.Meta) {
		t.Helper()
		if !strings.Contains(item.Art, "/art/") || item.Thumb != item.Art {
			t.Fatalf("%s: expected landscape thumb==art, got thumb=%q art=%q", label, item.Thumb, item.Art)
		}
		if got := imageURL(item, "coverPoster"); got != item.Art {
			t.Fatalf("%s: coverPoster=%q, want art=%q", label, got, item.Art)
		}
		if got := imageURL(item, "coverArt"); got != item.Art {
			t.Fatalf("%s: coverArt=%q, want art=%q", label, got, item.Art)
		}
		if meta == nil || len(meta.DisplayImage) == 0 || meta.DisplayImage[0].ImageType != "coverArt" {
			t.Fatalf("%s: expected coverArt DisplayImage, got %+v", label, meta)
		}
	}

	paths := []string{
		"/hubs?excludeContinueWatching=1",
		"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1",
		"/hubs/sections/1",
	}

	for _, client := range []struct {
		name     string
		headers  []string
		wantWide bool
	}{
		{
			name:     "Plex Web",
			headers:  []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"},
			wantWide: false,
		},
		{
			name:     "Plex Desktop",
			headers:  []string{"X-Plex-Product", "Plex Desktop", "X-Plex-Platform", "macOS"},
			wantWide: false,
		},
		{
			name:     "Plex HTPC",
			headers:  []string{"X-Plex-Product", "Plex HTPC for Mac", "X-Plex-Platform", "OSX"},
			wantWide: false,
		},
		{
			name:     "Plex for Samsung",
			headers:  []string{"X-Plex-Product", "Plex for Samsung", "X-Plex-Platform", "Tizen"},
			wantWide: false,
		},
		{
			name:     "Plex for Android (TV)",
			headers:  []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android"},
			wantWide: false,
		},
		{
			name:     "Plex for Amazon FireTV",
			headers:  []string{"X-Plex-Product", "Plex for Amazon FireTV", "X-Plex-Platform", "Android"},
			wantWide: false,
		},
		{
			name:     "Plex for Android (Mobile)",
			headers:  []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android"},
			wantWide: false,
		},
		{
			name:     "Plex for iOS",
			headers:  []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS"},
			wantWide: false,
		},
		{
			name:     "Plex for Roku",
			headers:  []string{"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku"},
			wantWide: false,
		},
		{
			name:     "Plex for Apple TV",
			headers:  []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"},
			wantWide: true,
		},
	} {
		t.Run(client.name, func(t *testing.T) {
			hdr := append([]string{"Accept", "application/json"}, client.headers...)
			for _, path := range paths {
				rec := f.get(t, path, hdr...)
				if rec.Code != 200 {
					t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body.String())
				}
				mc := decodeContainer(t, rec.Body.Bytes())
				if len(mc.Hub) != 1 || len(mc.Hub[0].Metadata) != 1 {
					t.Fatalf("%s: expected 1 wide hub with 1 item, got %+v", path, mc.Hub)
				}
				hub := mc.Hub[0]
				if strings.Contains(hub.Key, wideShelfParam+"=1") != client.wantWide ||
					strings.Contains(hub.HubKey, wideShelfParam+"=1") != client.wantWide {
					t.Fatalf("%s: key=%q hubKey=%q wantWide=%t", path, hub.Key, hub.HubKey, client.wantWide)
				}
				if client.wantWide {
					assertLandscape(t, path+" initial", hub.Metadata[0], hub.Meta)
				} else {
					assertPortrait(t, path+" initial", hub.Metadata[0], hub.Meta)
				}

				refresh := f.get(t, hub.HubKey, hdr...)
				if refresh.Code != 200 {
					t.Fatalf("%s refresh %s: status %d: %s", path, hub.HubKey, refresh.Code, refresh.Body.String())
				}
				rmc := decodeContainer(t, refresh.Body.Bytes())
				if len(rmc.Metadata) != 1 {
					t.Fatalf("%s refresh: expected 1 item, got %+v", path, rmc.Metadata)
				}
				if client.wantWide {
					assertLandscape(t, path+" refresh", rmc.Metadata[0], rmc.Meta)
				} else {
					assertPortrait(t, path+" refresh", rmc.Metadata[0], rmc.Meta)
					// Even if a stale link carries etherWide=1, a portrait-only
					// client must still receive portrait artwork on refresh.
					forced := f.get(t, wideShelfURL(hub.HubKey), hdr...)
					if forced.Code != 200 {
						t.Fatalf("%s forced wide refresh: status %d: %s", path, forced.Code, forced.Body.String())
					}
					fmc := decodeContainer(t, forced.Body.Bytes())
					if len(fmc.Metadata) != 1 {
						t.Fatalf("%s forced wide refresh: expected 1 item, got %+v", path, fmc.Metadata)
					}
					assertPortrait(t, path+" forced etherWide refresh", fmc.Metadata[0], fmc.Meta)
				}
			}
		})
	}
}

func TestWideCollectionRowPreservesPortraitOnWebClients(t *testing.T) {
	base := presentHub(model.Hub{
		HubIdentifier: "row.collections",
		Type:          "collection",
		Style:         "shelf",
		Size:          1,
		Directory:     []model.Directory{{Type: "collection", Thumb: "/collection/poster", Art: "/collection/backdrop"}},
	}, frontend.NeutralHomeRow{
		Present: frontend.RowPresentation{Layout: frontend.RowStyleWide},
	})

	web := stableHomeHubs(&Request{Product: "Plex Web", Platform: "Chrome"}, []model.Hub{base})
	if len(web) != 1 || len(web[0].Directory) != 1 || web[0].Directory[0].Thumb != "/collection/poster" {
		t.Fatalf("Plex Web wide collection thumb = %+v, want portrait /collection/poster", web)
	}

	for _, client := range []*Request{
		{Product: "Plex for Android (TV)", Platform: "Android"},
		{Product: "Plex for iOS", Platform: "iOS"},
	} {
		got := stableHomeHubs(client, []model.Hub{base})
		if len(got) != 1 || len(got[0].Directory) != 1 || got[0].Directory[0].Thumb != "/collection/poster" {
			t.Fatalf("%s wide collection thumb = %+v, want portrait /collection/poster", client.Product, got)
		}
	}

	atv := stableHomeHubs(&Request{Product: "Plex for Apple TV", Platform: "tvOS"}, []model.Hub{base})
	if len(atv) != 1 || len(atv[0].Directory) != 1 || atv[0].Directory[0].Thumb != "/collection/backdrop" {
		t.Fatalf("Apple TV wide collection thumb = %+v, want landscape /collection/backdrop", atv)
	}
}
