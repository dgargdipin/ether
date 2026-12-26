package mediabrowser

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type wideCardPageSigner struct {
	frontendtest.ImageGrants
	reqs []frontend.ImagePageRequest
}

func (s *wideCardPageSigner) SignPage(_ context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
	s.reqs = append(s.reqs, req)
	out := make([]frontend.ImageBatchItem, 0, len(req.Titles))
	for _, title := range req.Titles {
		backdrop := frontend.Image{Kind: frontend.ImageBackdrop, Path: "backdrop-fjord", Tag: "b1", Width: 1920, Height: 1080}
		secret := "backdrop-plain"
		if req.WideCard {
			backdrop = frontend.WideCardArtwork(backdrop)
			secret = "backdrop-wide"
		}
		out = append(out, frontend.ImageBatchItem{
			Item:          title.Key,
			Authoritative: true,
			Images: []frontend.GrantedImage{
				{Image: frontend.Image{Kind: frontend.ImagePoster, Path: "poster-fjord", Tag: "p1", Width: 500, Height: 750}, Secret: "poster-secret"},
				{Image: frontend.Image{Kind: frontend.ImageThumb, Path: "thumb-fjord", Tag: "t1", Width: 1280, Height: 720}, Secret: "thumb-secret"},
				{Image: backdrop, Secret: secret},
			},
		})
	}
	return out, nil
}

func TestMediaBrowserWideCardRequestsAndCleanBackdrop(t *testing.T) {
	signer := &wideCardPageSigner{}
	inst := &instance{
		protocol: "jellyfin",
		host:     frontend.Host{ImageGrants: signer},
	}
	movie := frontend.Title{Key: frontend.MovieKey(101), Type: frontend.TypeMovie, Title: "Fjord Harbor"}

	makeReq := func(client string) *http.Request {
		r := httptest.NewRequest("GET", "/Users/u/Items", nil)
		r.Header.Set("X-Emby-Client", client)
		r.Header.Set("X-Emby-Token", "tok")
		return r
	}

	// 1. Wide row (CleanBackdrop: false) on Jellyfin Web -> WideCard: true and prefers Backdrop over Thumb.
	wideRow := frontend.Row{ID: "wide-default", Title: "Fjord Picks"}
	wideRow.Layout.Present = frontend.RowPresentation{Layout: frontend.RowStyleWide, Card: "landscape"}
	webWideReq := withRowCardArtwork(makeReq("Jellyfin Web"), wideRow)
	if !wideCardRow(webWideReq) {
		t.Fatal("expected wideCardRow=true for Jellyfin Web wide row")
	}
	rows := inst.gridImagesFor(webWideReq, []frontend.Title{movie})
	if len(signer.reqs) != 1 || !signer.reqs[0].WideCard {
		t.Fatalf("expected SignPage WideCard=true, got %+v", signer.reqs)
	}
	item := maps.Clone(rows[movie.Key])
	applyCardArtwork(webWideReq, item)
	tags, _ := item["ImageTags"].(map[string]string)
	if tags["Primary"] != "Backdrop.backdrop-wide" {
		t.Fatalf("wide row Primary = %q, want %q", tags["Primary"], "Backdrop.backdrop-wide")
	}
	if ratio, _ := item["PrimaryImageAspectRatio"].(float64); ratio != float64(16)/9 {
		t.Fatalf("wide row PrimaryImageAspectRatio = %v, want 16/9", ratio)
	}

	// 2. Wide row without explicit landscape Card still substitutes Backdrop on Jellyfin Web.
	widePosterCardRow := frontend.Row{ID: "wide-poster-default", Title: "Alpine Express Picks"}
	widePosterCardRow.Layout.Present = frontend.RowPresentation{Layout: frontend.RowStyleWide, Card: "poster"}
	webWidePosterReq := withRowCardArtwork(makeReq("Jellyfin Web"), widePosterCardRow)
	rows = inst.gridImagesFor(webWidePosterReq, []frontend.Title{movie})
	if got := signer.reqs[len(signer.reqs)-1]; !got.WideCard {
		t.Fatalf("expected SignPage WideCard=true for wide row with poster card, got %+v", got)
	}
	item = maps.Clone(rows[movie.Key])
	applyCardArtwork(webWidePosterReq, item)
	tags, _ = item["ImageTags"].(map[string]string)
	if tags["Primary"] != "Backdrop.backdrop-wide" {
		t.Fatalf("wide row (poster card) Primary = %q, want %q", tags["Primary"], "Backdrop.backdrop-wide")
	}

	// 3. CleanBackdrop: true -> WideCard: false and keeps existing Thumb preference.
	cleanRow := frontend.Row{ID: "wide-clean", Title: "Clean Landscape"}
	cleanRow.Layout.Present = frontend.RowPresentation{Layout: frontend.RowStyleWide, Card: "landscape", CleanBackdrop: true}
	webCleanReq := withRowCardArtwork(makeReq("Jellyfin Web"), cleanRow)
	if wideCardRow(webCleanReq) {
		t.Fatal("expected wideCardRow=false when CleanBackdrop=true")
	}
	rows = inst.gridImagesFor(webCleanReq, []frontend.Title{movie})
	if got := signer.reqs[len(signer.reqs)-1]; got.WideCard {
		t.Fatalf("expected SignPage WideCard=false when CleanBackdrop=true, got %+v", got)
	}
	item = maps.Clone(rows[movie.Key])
	applyCardArtwork(webCleanReq, item)
	tags, _ = item["ImageTags"].(map[string]string)
	if tags["Primary"] != "Thumb.thumb-secret" {
		t.Fatalf("clean wide row Primary = %q, want %q", tags["Primary"], "Thumb.thumb-secret")
	}

	// 4. Native client (supportsCardArtwork == false) -> WideCard: false and keeps original Primary.
	nativeWideReq := withRowCardArtwork(makeReq("Swiftfin"), wideRow)
	if wideCardRow(nativeWideReq) {
		t.Fatal("expected wideCardRow=false on native client")
	}
	rows = inst.gridImagesFor(nativeWideReq, []frontend.Title{movie})
	if got := signer.reqs[len(signer.reqs)-1]; got.WideCard {
		t.Fatalf("expected SignPage WideCard=false on native client, got %+v", got)
	}
	item = maps.Clone(rows[movie.Key])
	applyCardArtwork(nativeWideReq, item)
	tags, _ = item["ImageTags"].(map[string]string)
	if tags["Primary"] != "poster-secret" {
		t.Fatalf("native client Primary = %q, want %q", tags["Primary"], "poster-secret")
	}

	// 5. RankedTop10 row -> WideCard: false even with Layout == RowStyleWide.
	rankedWideRow := frontend.Row{ID: "wide-ranked", Title: "Top 10", RankedTop10: true}
	rankedWideRow.Layout.Present = frontend.RowPresentation{Layout: frontend.RowStyleWide, Card: "landscape"}
	webRankedReq := withRowCardArtwork(makeReq("Jellyfin Web"), rankedWideRow)
	if wideCardRow(webRankedReq) {
		t.Fatal("expected wideCardRow=false on RankedTop10 row")
	}
	_ = inst.gridImagesFor(webRankedReq, []frontend.Title{movie})
	if got := signer.reqs[len(signer.reqs)-1]; got.WideCard {
		t.Fatalf("expected SignPage WideCard=false on RankedTop10 row, got %+v", got)
	}

	// 6. Stored personal shelves round-trip Layout, Card, and CleanBackdrop.
	raw, err := encodeShelves([]personalShelf{
		{number: 1, wireID: "w1", name: "Fjord Picks", kind: "movies", count: 1, row: wideRow},
		{number: 2, wireID: "w2", name: "Clean Landscape", kind: "movies", count: 1, row: cleanRow},
	})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeShelves(raw)
	if err != nil || len(decoded) != 2 {
		t.Fatalf("decodeShelves = %+v, %v", decoded, err)
	}
	if p := decoded[0].row.Layout.Present; p.Layout != frontend.RowStyleWide || p.Card != "landscape" || p.CleanBackdrop {
		t.Fatalf("decoded[0].Present = %+v", p)
	}
	if p := decoded[1].row.Layout.Present; p.Layout != frontend.RowStyleWide || p.Card != "landscape" || !p.CleanBackdrop {
		t.Fatalf("decoded[1].Present = %+v", p)
	}
}
