package plex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/overlays"
)

func TestRankedHubNativeTypesAndIsolation(t *testing.T) {
	source := model.Metadata{Type: "movie", RatingKey: "123", Key: "/library/metadata/123", Thumb: "/original/poster", Art: "/original/art", Image: []model.Image{{Type: "coverPoster", URL: "/original/poster"}}}
	rows := stableHomeHubs(nil, []model.Hub{{Type: "movie", HubIdentifier: "ranked", RankedTop10: true, TotalSize: model.Ptr(100), Metadata: []model.Metadata{source}}})
	if len(rows) != 1 || rows[0].TotalSize == nil || *rows[0].TotalSize != 1 || rows[0].Meta != nil {
		t.Fatal(rows)
	}
	got := rows[0].Metadata[0]
	if got.Type != source.Type || got.Key != source.Key || got.Art != source.Art || !strings.Contains(got.Thumb, "ranked=1") {
		t.Fatal(got)
	}
	if source.Image[0].URL != "/original/poster" {
		t.Fatal("mutated ordinary art")
	}
	if imageURL(got, "coverArt") != "" || imageURL(got, "coverPoster") != got.Thumb {
		t.Fatal(got.Image)
	}
}

// Home paints canonical metadata, whereas collection children carry a scoped
// URL. Both must retain authorization across rank variants and photo transcode.
func TestRankedHomeArtwork(t *testing.T) {
	for _, future := range []bool{false, true} {
		for _, layout := range []string{frontend.RowStyleStandard, frontend.RowStyleHero, frontend.RowStyleWide} {
			for _, backdrop := range []string{"/backdrop.jpg", "", "/missing.jpg"} {
				t.Run(fmt.Sprintf("future=%t/layout=%s/backdrop=%s", future, layout, backdrop), func(t *testing.T) {
					f := newFixture()
					defer f.srv.Close()
					title := fightClub
					title.BackdropPath = backdrop
					if future {
						title.Released = fixedNow.Add(48 * time.Hour)
					}
					f.catalog.titles[title.Key] = title
					ck := core.SmartKey(991)
					cols := &scopedFakeCollections{&fakeCollections{cols: map[core.RatingKey]core.Collection{ck: {Key: ck, Type: core.TypeMovie, Upcoming: future}}, items: map[core.RatingKey][]core.Title{ck: {title}}}}
					f.srv.setCollections(cols)
					ov := overlays.New(discoveryDB(t), overlays.Options{CacheDir: t.TempDir()})
					f.srv.setDiscovery((&discovery.Features{Overlays: ov}).Frontend())
					f.srv.bindHost(frontend.Host{Artwork: FrontendArtwork{Server: f.srv}})
					pr := &Request{User: &ownerUser, Product: "Plex for Apple TV", Platform: "tvOS"}
					md := f.srv.metadata(context.Background(), pr, &title, renderOpts{})
					row := presentHub(model.Hub{HubIdentifier: "collection", Type: "movie", Style: "shelf", Metadata: []model.Metadata{md}}, frontend.NeutralHomeRow{
						Present: frontend.RowPresentation{Layout: layout, Numbered: true},
					})
					rows := heroReadyHomeHubs(stableHomeHubs(pr, []model.Hub{
						{HubIdentifier: "continue", Metadata: []model.Metadata{{Type: "movie", Thumb: "/poster", Art: "/art"}}},
						row,
					}))
					item := rows[1].Metadata[0]
					wideRow := layout != frontend.RowStyleStandard
					if wideRow {
						if item.Art == item.Thumb || item.Composite != md.Composite ||
							item.Art != imageURL(item, "background") || item.Art != imageURL(item, "coverArt") {
							t.Fatalf("landscape artwork fields disagree: %+v", item)
						}
						if !strings.Contains(item.Art, "rankshape=wide") {
							t.Fatalf("landscape row has unranked art: %q", item.Art)
						}
					}
					for _, scope := range []bool{false, true} {
						item := rows[1].Metadata[0]
						if scope {
							scoped := f.srv.placeholderMetadata(context.Background(), pr, &title, ck)
							items := []model.Metadata{scoped}
							rankedMetadataOffset(pr, items, 0, wideRow)
							item = items[0]
						}
						for _, img := range item.Image {
							if !strings.Contains(img.URL, "ranked=1") {
								continue
							}
							for _, product := range []string{"Plex Web", "Plex for Apple TV"} {
								for _, wrapped := range []bool{false, true} {
									target := img.URL
									if wrapped {
										target = "/photo/:/transcode?width=240&url=" + url.QueryEscape(target)
									}
									rec := f.get(t, target, "X-Plex-Product", product)
									if rec.Code != http.StatusOK {
										t.Fatalf("%s scoped=%t %s: %d %s", product, scope, target, rec.Code, rec.Body.String())
									}
									raster, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes()))
									if err != nil {
										t.Fatal(err)
									}
									wide := img.Type != "coverPoster"
									bounds := raster.Bounds()
									if (bounds.Dx() > bounds.Dy()) != wide {
										t.Fatalf("wide=%t dimensions=%v", wide, bounds)
									}
									// A successful response must contain painted artwork, not a black tile.
									r, g, b, _ := raster.At(bounds.Max.X*3/4, bounds.Max.Y/2).RGBA()
									if r+g+b < 10000 {
										t.Fatal("blank ranked artwork")
									}
									if denied := f.get(t, target, "X-Plex-Product", product, "X-Plex-Token", friendToken); future && denied.Code != 404 {
										t.Fatalf("placeholder leaked: %d", denied.Code)
									}
								}
							}
						}
					}
				})
			}
		}
	}
}

// Hero and Wide are owner preferences. Only the fields consumed by a
// landscape surface may carry the wide composite.
func TestRankedClientDisplayImageInvariant(t *testing.T) {
	source := model.Metadata{
		Type: "movie", RatingKey: "123", Key: "/library/metadata/123",
		Thumb: "/original/poster", Art: "/original/art", Composite: "/original/composite",
		Image: []model.Image{{Type: "coverPoster", URL: "/original/poster"}},
	}
	cases := []struct {
		name         string
		pr           *Request
		wantHeroArt  bool
		wantCoverArt bool
	}{
		{"unknown", nil, false, false},
		{"Plex for Mac", &Request{Product: "Plex for Mac", Platform: "OSX"}, false, false},
		{"Plex for Windows", &Request{Product: "Plex for Windows", Platform: "Windows"}, false, false},
		{"Plex for Linux", &Request{Product: "Plex for Linux", Platform: "Linux"}, false, false},
		{"Plex Desktop", &Request{Product: "Plex Desktop", Platform: "macOS"}, false, false},
		{"Plex Web", &Request{Product: "Plex Web", Platform: "Chrome"}, true, false},
		{"Plex HTPC", &Request{Product: "Plex HTPC for Mac", Platform: "OSX"}, false, false},
		{"Plex for Samsung", &Request{Product: "Plex for Samsung", Platform: "Tizen"}, false, false},
		{"Plex for iOS", &Request{Product: "Plex for iOS", Platform: "iOS"}, false, false},
		{"Plex iOS product", &Request{Product: "Plex", Platform: "iOS"}, false, false},
		{"Plex for Apple TV", &Request{Product: "Plex for Apple TV", Platform: "tvOS"}, true, true},
		{"Plex for Android", &Request{Product: "Plex for Android (Mobile)", Platform: "Android"}, false, false},
		{"Plex Android product", &Request{Product: "Plex", Platform: "Android"}, false, false},
		{"Google TV", &Request{Product: "Plex for Android (TV)", Platform: "Android", Device: "Google TV Streamer", Version: "2026.24.0"}, false, false},
		{"Fire TV", &Request{Product: "Plex for Amazon FireTV", Platform: "Android", Model: "AFTKRT"}, false, false},
	}
	for _, tc := range cases {
		for _, layout := range []string{"", frontend.RowStyleStandard, frontend.RowStyleHero, frontend.RowStyleWide} {
			t.Run(tc.name+"/"+layout, func(t *testing.T) {
				row := presentHub(model.Hub{
					Type: "movie", HubIdentifier: "ranked", Style: "shelf",
					Key: "/hubs/items/ranked", HubKey: source.Key, Metadata: []model.Metadata{source},
				}, frontend.NeutralHomeRow{Present: frontend.RowPresentation{Layout: layout, Numbered: true}})
				got := heroReadyHomeHubs(stableHomeHubs(tc.pr, []model.Hub{row}))[0]
				wantWide := layout == frontend.RowStyleHero && tc.wantHeroArt ||
					layout == frontend.RowStyleWide && tc.wantCoverArt
				wantCoverArt := wantWide && tc.wantCoverArt
				if got.Style != row.Style || got.Layout != layout {
					t.Fatalf("hub style/layout = %q/%q, want %q/%q", got.Style, got.Layout, row.Style, layout)
				}
				checkArtwork := func(item model.Metadata, meta *model.Meta) {
					t.Helper()
					if !strings.Contains(item.Thumb, "ranked=1") || strings.Contains(item.Thumb, "rankshape=") ||
						imageURL(item, "coverPoster") != item.Thumb || item.Composite != source.Composite {
						t.Fatalf("invalid portrait fields: %+v", item)
					}
					if strings.Contains(item.Art, "rankshape=wide") != wantWide || !wantWide && item.Art != source.Art {
						t.Fatalf("wide art = %q, want ranked wide=%t", item.Art, wantWide)
					}
					hasCoverArt := meta != nil && len(meta.DisplayImage) == 1 && meta.DisplayImage[0].ImageType == "coverArt" &&
						imageURL(item, "coverArt") == item.Art
					if hasCoverArt != wantCoverArt || !wantCoverArt && meta != nil {
						t.Fatalf("Meta.DisplayImage = %+v, want coverArt=%t", meta, wantCoverArt)
					}
				}
				checkArtwork(got.Metadata[0], got.Meta)
				for _, link := range []string{got.Key, got.HubKey} {
					if !strings.Contains(link, rankedShelfParam+"=1") || strings.Contains(link, wideShelfParam+"=1") != wantWide {
						t.Fatalf("shelf link = %q, want wide=%t", link, wantWide)
					}
				}
				mc := &model.MediaContainer{Metadata: []model.Metadata{source}, TotalSize: model.Ptr(10)}
				paintRankedCollection(tc.pr, mc, 0, wantWide)
				checkArtwork(mc.Metadata[0], mc.Meta)
			})
		}
	}

	// End-to-end check on /hubs/promoted?contentDirectoryID=1 (the desktop/web
	// home request), the shelf links, and /photo/:/transcode.
	f := newFixture()
	defer f.srv.Close()
	title := fightClub
	title.BackdropPath = "/backdrop.jpg"
	f.catalog.titles[title.Key] = title
	ov := overlays.New(discoveryDB(t), overlays.Options{CacheDir: t.TempDir()})
	f.srv.setDiscovery((&discovery.Features{Overlays: ov}).Frontend())
	f.srv.bindHost(frontend.Host{Artwork: FrontendArtwork{Server: f.srv}})
	f.srv.setRecommender(&fakeRecommender{section: map[core.MediaType][]core.Hub{
		core.TypeMovie: {{
			ID: "movie.top10", Title: "Top 10 Movies", Type: core.TypeMovie,
			Promoted: true, RankedTop10: true, Items: []core.Title{title, alien},
		}},
	}})

	const promotedPath = "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1"
	fetchHub := func(path, product, platform string) model.Hub {
		t.Helper()
		rec := f.get(t, path,
			"Accept", "application/json",
			"X-Plex-Product", product,
			"X-Plex-Platform", platform,
		)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", product, path, rec.Code, rec.Body.String())
		}
		var resp struct {
			MediaContainer struct {
				Hub []model.Hub `json:"Hub"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, h := range resp.MediaContainer.Hub {
			if strings.HasPrefix(h.HubIdentifier, "movie.top10") {
				return h
			}
		}
		t.Fatalf("%s: movie.top10 hub not found in %+v", product, resp.MediaContainer.Hub)
		return model.Hub{}
	}

	// Lab.17 Plex Web refetched the ordered Top 10 items as a metadata batch.
	webHub := fetchHub("/hubs/sections/1", "Plex Web", "Chrome")
	batch, err := url.Parse(webHub.HubKey)
	if err != nil {
		t.Fatal(err)
	}
	q := batch.Query()
	if q.Get(shelfGenerationParam) == "" || q.Get(rankedShelfParam) != "1" {
		t.Fatalf("Plex Web ranked batch path = %q", webHub.HubKey)
	}
	q.Set("X-Plex-Container-Start", "0")
	q.Set("X-Plex-Container-Size", "10")
	batch.RawQuery = q.Encode()
	webHeaders := []string{"Accept", "application/json", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"}
	batchReply := f.get(t, batch.String(), webHeaders...)
	var metadata struct{ MediaContainer model.MediaContainer }
	if err := json.Unmarshal(batchReply.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	items := metadata.MediaContainer.Metadata
	if batchReply.Code != http.StatusOK || len(items) != 2 ||
		items[0].RatingKey != title.Key.String() || items[1].RatingKey != alien.Key.String() ||
		!strings.Contains(items[0].Thumb, "ranked=1") || !strings.Contains(items[1].Thumb, "ranked=2") {
		t.Fatalf("Plex Web ranked batch: %d %s", batchReply.Code, batchReply.Body)
	}
	photo := "/photo/:/transcode?width=165&height=248&url="
	ranked := f.get(t, photo+url.QueryEscape(items[0].Thumb), webHeaders...)
	webPlain := f.get(t, photo+url.QueryEscape("/library/metadata/"+title.Key.String()+"/thumb"), webHeaders...)
	if ranked.Code != http.StatusOK || webPlain.Code != http.StatusOK || bytes.Equal(ranked.Body.Bytes(), webPlain.Body.Bytes()) {
		t.Fatalf("Plex Web ranked and plain photos: HTTP %d and %d, same body = %v", ranked.Code, webPlain.Code, bytes.Equal(ranked.Body.Bytes(), webPlain.Body.Bytes()))
	}

	macHub := fetchHub(promotedPath, "Plex for Mac", "OSX")
	if macHub.Meta != nil {
		t.Fatalf("Plex for Mac got Meta=%+v, want nil", macHub.Meta)
	}
	macImg := f.get(t, "/photo/:/transcode?width=240&height=360&minSize=1&upscale=1&url="+url.QueryEscape(macHub.Metadata[0].Thumb),
		"X-Plex-Product", "Plex for Mac", "X-Plex-Platform", "OSX")
	if macImg.Code != http.StatusOK {
		t.Fatalf("Plex for Mac transcode thumb: %d %s", macImg.Code, macImg.Body.String())
	}
	macRaster, _, err := image.Decode(bytes.NewReader(macImg.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if macRaster.Bounds().Dy() <= macRaster.Bounds().Dx() {
		t.Fatalf("Plex for Mac ranked thumb dimensions = %v, want portrait", macRaster.Bounds())
	}

	atv := &Request{Product: "Plex for Apple TV", Platform: "tvOS"}
	wideHub := stableHomeHubs(atv, []model.Hub{{
		RankedTop10: true, Layout: frontend.RowStyleWide,
		Metadata: []model.Metadata{{Type: "movie", RatingKey: title.Key.String(), Thumb: "/library/metadata/" + title.Key.String() + "/thumb"}},
	}})[0]
	coverArtURL := wideHub.Metadata[0].Art
	widePhoto := "/photo/:/transcode?width=480&url=" + url.QueryEscape(coverArtURL)
	atvHeaders := []string{"Accept", "application/json", "X-Plex-Product", atv.Product, "X-Plex-Platform", atv.Platform}
	atvImg := f.get(t, widePhoto, atvHeaders...)
	if atvImg.Code != http.StatusOK {
		t.Fatalf("Apple TV transcode coverArt: %d %s", atvImg.Code, atvImg.Body.String())
	}
	atvRaster, _, err := image.Decode(bytes.NewReader(atvImg.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if atvRaster.Bounds().Dx() <= atvRaster.Bounds().Dy() {
		t.Fatalf("Apple TV ranked coverArt dimensions = %v, want wide", atvRaster.Bounds())
	}
	for _, tc := range []struct{ product, platform string }{
		{atv.Product, atv.Platform}, {"Plex for iOS", "iOS"}, {"Plex for Android (Mobile)", "Android"},
	} {
		hub := fetchHub("/hubs/sections/1", tc.product, tc.platform)
		for _, path := range []string{hub.Key, hub.HubKey} {
			// Replay a wide hint on each client's own authorized shelf links.
			rec := f.get(t, wideShelfURL(path), "Accept", "application/json", "X-Plex-Product", tc.product, "X-Plex-Platform", tc.platform)
			// Decode artwork fields only. Plex also sends a Rating array in metadata.
			var wire struct {
				MediaContainer struct {
					Metadata []struct {
						Art   string        `json:"art"`
						Thumb string        `json:"thumb"`
						Image []model.Image `json:"Image"`
					} `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil || rec.Code != http.StatusOK || len(wire.MediaContainer.Metadata) != 2 {
				t.Fatalf("%s %s: status=%d decode=%v items=%d", tc.product, path, rec.Code, err, len(wire.MediaContainer.Metadata))
			}
			item := wire.MediaContainer.Metadata[0]
			if strings.Contains(item.Art, "rankshape=wide") != (tc.product == atv.Product) ||
				!strings.Contains(item.Thumb, "ranked=1") || strings.Contains(item.Thumb, "rankshape=") {
				t.Fatalf("%s %s: unexpected artwork fields: art=%q thumb=%q", tc.product, path, item.Art, item.Thumb)
			}
			if poster := imageURL(model.Metadata{Image: item.Image}, "coverPoster"); poster != item.Thumb {
				t.Fatalf("%s %s: coverPoster=%q, want %q", tc.product, path, poster, item.Thumb)
			}
		}
	}
	// Mobile may replay a cached wide URL without requesting a height. A
	// portrait-sized TV request must also recompose before the transcoder crops.
	for _, tc := range []struct {
		product, platform, urlPrefix string
	}{
		{"Plex for iOS", "iOS", ""},
		{"Plex for Android (Mobile)", "Android", "/photo/:/transcode?width=240&url="},
		{atv.Product, atv.Platform, "/photo/:/transcode?width=240&height=360&minSize=1&upscale=1&url="},
	} {
		photoURL := func(path string) string {
			if tc.urlPrefix == "" {
				return path
			}
			return tc.urlPrefix + url.QueryEscape(path)
		}
		headers := []string{"X-Plex-Product", tc.product, "X-Plex-Platform", tc.platform}
		legacy := f.get(t, photoURL(coverArtURL), headers...)
		portrait := f.get(t, photoURL(wideHub.Metadata[0].Thumb), headers...)
		if legacy.Code != http.StatusOK || portrait.Code != http.StatusOK || !bytes.Equal(legacy.Body.Bytes(), portrait.Body.Bytes()) {
			t.Fatalf("%s old wide URL must render the portrait: wide status %d, portrait status %d", tc.product, legacy.Code, portrait.Code)
		}
	}

	etag := atvImg.Header().Get("ETag")
	if rec := f.get(t, widePhoto, append(atvHeaders, "If-None-Match", etag)...); etag == "" || rec.Code != http.StatusNotModified {
		t.Fatalf("ranked artwork did not revalidate: ETag=%q status=%d", etag, rec.Code)
	}

	infuse := f.get(t, coverArtURL, "X-Plex-Product", "Infuse-Direct")
	plain := f.get(t, "/library/metadata/"+title.Key.String()+"/thumb", "X-Plex-Product", "Infuse-Direct")
	if infuse.Code != http.StatusOK || !bytes.Equal(infuse.Body.Bytes(), plain.Body.Bytes()) {
		t.Fatalf("Infuse fetched a ranked image: ranked URL status %d, standard URL status %d", infuse.Code, plain.Code)
	}

}

func TestRankedMixedHubUsesBothCardTypes(t *testing.T) {
	items := []model.Metadata{{Type: "show", RatingKey: "1", Thumb: "/show"}, {Type: "movie", RatingKey: "2", Thumb: "/movie"}}
	rows := stableHomeHubs(&Request{Product: "Plex for Apple TV"}, []model.Hub{{
		Type: "mixed", HubIdentifier: "chart", Style: "hero", Layout: frontend.RowStyleHero, RankedTop10: true, Metadata: items,
	}})
	got := rows[0]
	if !strings.Contains(got.Metadata[0].Thumb, "ranked=1") || !strings.Contains(got.Metadata[1].Thumb, "ranked=2") {
		t.Fatal(got.Metadata)
	}
	styles := got.Meta.DisplayImage
	if len(styles) != 2 || styles[0].Type != "show" || styles[1].Type != "movie" {
		t.Fatal(styles)
	}
	if items[0].Thumb != "/show" || items[1].Thumb != "/movie" {
		t.Fatal("ranked variants replaced canonical artwork")
	}
}

func TestRankedArtworkFallsBackToAuthorizedPoster(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	path := "/library/metadata/" + fightClub.Key.String() + "/thumb"
	headers := []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS"}
	plain := f.get(t, path, headers...)
	ranked := f.get(t, path+"?ranked=10", headers...)
	if plain.Code != http.StatusOK || ranked.Code != http.StatusOK || !bytes.Equal(plain.Body.Bytes(), ranked.Body.Bytes()) {
		t.Fatalf("plain poster fallback: plain status %d, ranked status %d", plain.Code, ranked.Code)
	}
	if rec := f.get(t, path+"?ranked=11", headers...); rec.Code != http.StatusNotFound {
		t.Fatalf("invalid rank status = %d", rec.Code)
	}
}

func TestRankedWideArtworkFallsBackToAuthorizedBackdrop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		overlays frontend.DiscoveryOverlays
	}{
		{name: "unavailable"},
		{name: "render error", overlays: fakeCustomPosterOverlays{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			f.srv.setDiscovery(&frontend.DiscoveryFeatures{Overlays: tc.overlays})
			f.srv.bindHost(frontend.Host{Artwork: FrontendArtwork{Server: f.srv}})
			path := "/library/metadata/" + fightClub.Key.String() + "/art"
			for _, client := range []struct{ product, platform string }{
				{"Plex Web", "Chrome"},
				{"Plex for Apple TV", "tvOS"},
			} {
				plainURL, rankedURL := path, path+"?ranked=10&rankshape=wide"
				if client.platform == "tvOS" {
					const photo = "/photo/:/transcode?width=480&url="
					plainURL, rankedURL = photo+url.QueryEscape(plainURL), photo+url.QueryEscape(rankedURL)
				}
				headers := []string{"X-Plex-Product", client.product, "X-Plex-Platform", client.platform}
				plain := f.get(t, plainURL, headers...)
				ranked := f.get(t, rankedURL, headers...)
				if plain.Code != http.StatusOK || ranked.Code != http.StatusOK || !bytes.Equal(plain.Body.Bytes(), ranked.Body.Bytes()) {
					t.Fatalf("%s plain backdrop fallback: plain status %d, ranked status %d", client.product, plain.Code, ranked.Code)
				}
			}
		})
	}
}

func TestNumberedOffClearsRankedArtworkOnShelfAndSeeAll(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	var layoutVer uint64 = 1
	f.srv.bindHost(frontend.Host{
		PageFreshness: func() frontend.PageFreshness {
			return frontend.PageFreshness{Layout: layoutVer}
		},
	})
	rec := &fakeRecommender{
		home: []core.Hub{{
			ID: "home.top10", Title: "Top 10 for You", Type: core.TypeMovie,
			Promoted: true, RankedTop10: true, Items: []core.Title{fightClub, alien},
		}},
		section: map[core.MediaType][]core.Hub{
			core.TypeMovie: {{
				ID: "movie.top10", Title: "Top 10 for You", Type: core.TypeMovie,
				Promoted: true, RankedTop10: true, Items: []core.Title{fightClub, alien},
			}},
		},
	}
	layout := presentLayout{
		fakeRecommender: rec,
		order:           []string{"home.top10", "movie.top10"},
		present: map[string]core.RowPresentation{
			"home.top10":  {Numbered: false},
			"movie.top10": {Numbered: false},
		},
		stamp: "v1",
	}
	f.srv.setRecommender(layout)

	readFirstThumb := func(path, product, platform string) string {
		t.Helper()
		res := f.get(t, path, "Accept", "application/json", "X-Plex-Product", product, "X-Plex-Platform", platform)
		if res.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, res.Code, res.Body.String())
		}
		var resp struct {
			MediaContainer struct {
				Hub      []model.Hub      `json:"Hub"`
				Metadata []model.Metadata `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.MediaContainer.Metadata) > 0 {
			return resp.MediaContainer.Metadata[0].Thumb
		}
		for _, h := range resp.MediaContainer.Hub {
			if len(h.Metadata) > 0 {
				return h.Metadata[0].Thumb
			}
		}
		t.Fatalf("GET %s returned no metadata: %s", path, res.Body.String())
		return ""
	}

	checks := []struct {
		path, product, platform string
	}{
		{"/hubs/sections/1", "Plex for iOS", "iOS"},
		{"/hubs/items/movie.top10?contentDirectoryID=1", "Plex for iOS", "iOS"},
		{"/hubs", "Plex for iOS", "iOS"},
		{"/hubs/items/home.top10", "Plex for iOS", "iOS"},
		{"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1", "Plex for Mac", "macOS"},
		{"/hubs/items/movie.top10@1?contentDirectoryID=1", "Plex for Mac", "macOS"},
		{"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1", "Plex for Apple TV", "tvOS"},
		{"/hubs/items/movie.top10@1?contentDirectoryID=1", "Plex for Apple TV", "tvOS"},
	}

	// Numbered: Off must remove ranked= artwork from both the shelf and See All.
	for _, tc := range checks {
		if thumb := readFirstThumb(tc.path, tc.product, tc.platform); strings.Contains(thumb, "ranked=") {
			t.Fatalf("Numbered=false on %s (%s) still returned ranked thumb %q", tc.path, tc.product, thumb)
		}
	}

	// Switching Numbered back On + bumping layout freshness must restore ranked= artwork on both.
	layoutVer = 2
	layout.stamp = "v2"
	layout.present["home.top10"] = core.RowPresentation{Numbered: true}
	layout.present["movie.top10"] = core.RowPresentation{Numbered: true}
	f.srv.setRecommender(layout)

	for _, tc := range checks {
		if thumb := readFirstThumb(tc.path, tc.product, tc.platform); !strings.Contains(thumb, "ranked=1") {
			t.Fatalf("Numbered=true on %s (%s) returned thumb %q, want ranked=1", tc.path, tc.product, thumb)
		}
	}
}
