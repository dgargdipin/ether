package vela

import (
	"context"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rankedstyle"
)

type velaWideCardSigner struct {
	frontendtest.ImageGrants
	reqs []frontend.ImagePageRequest
}

func (s *velaWideCardSigner) SignPage(_ context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
	s.reqs = append(s.reqs, req)
	out := make([]frontend.ImageBatchItem, 0, len(req.Titles))
	for _, title := range req.Titles {
		poster := frontend.Image{Kind: frontend.ImagePoster, Path: "poster-path", Tag: "p1", Width: 500, Height: 750}
		backdrop := frontend.Image{Kind: frontend.ImageBackdrop, Path: "backdrop-path", Tag: "b1", Width: 1920, Height: 1080}
		secret := "clean-backdrop"
		if req.WideCard && (title.Key.Kind() == frontend.KindMovie || title.Key.Kind() == frontend.KindShow) {
			backdrop = frontend.WideCardArtwork(backdrop)
			secret = "wide-backdrop"
		}
		out = append(out, frontend.ImageBatchItem{
			Item:          title.Key,
			Authoritative: true,
			Images: []frontend.GrantedImage{
				{Image: poster, Secret: "poster-secret"},
				{Image: backdrop, Secret: secret},
			},
		})
	}
	return out, nil
}

func TestVelaWideCardSignsBackdropOverlayUnlessCleanBackdrop(t *testing.T) {
	source := frontendtest.Experience{UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
		return nil, nil
	}}
	signer := &velaWideCardSigner{}
	inst := &instance{host: frontend.Host{Experience: source, ImageGrants: signer}}
	r := httptest.NewRequest("GET", "/vela/v0/rows", nil)
	viewer := &frontend.Viewer{ID: 1}

	movie := frontend.Title{Key: frontend.MovieKey(101), Type: frontend.TypeMovie, Title: "Fjord Harbor"}
	show := frontend.Title{Key: frontend.ShowKey(202), Type: frontend.TypeShow, Title: "Alpine Express"}

	entryFor := func(title frontend.Title, handle string) frontend.RowEntry {
		cp := title
		return frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &cp, Handle: handle}
	}

	heroRow := frontend.Row{ID: "row-hero", Title: "Featured", Entries: []frontend.RowEntry{entryFor(movie, "h1")}}
	heroRow.Layout.Present = core.RowPresentation{Layout: frontend.RowStyleHero}

	wideRow := frontend.Row{ID: "row-wide", Title: "Wide Picks", Entries: []frontend.RowEntry{entryFor(movie, "h2"), entryFor(show, "h3")}}
	wideRow.Layout.Present = core.RowPresentation{Layout: frontend.RowStyleWide, Card: "landscape"}

	cleanWideRow := frontend.Row{ID: "row-wide-clean", Title: "Clean Wide", Entries: []frontend.RowEntry{entryFor(movie, "h4")}}
	cleanWideRow.Layout.Present = core.RowPresentation{Layout: frontend.RowStyleWide, Card: "landscape", CleanBackdrop: true}

	standardRow := frontend.Row{ID: "row-standard", Title: "Standard", Entries: []frontend.RowEntry{entryFor(movie, "h5")}}
	standardRow.Layout.Present = core.RowPresentation{Layout: frontend.RowStyleStandard, Card: "poster"}

	rankedWideRow := frontend.Row{ID: "row-ranked-wide", Title: "Top 10", RankedTop10: true, Entries: []frontend.RowEntry{entryFor(movie, "h6")}}
	rankedWideRow.Layout.Present = core.RowPresentation{Layout: frontend.RowStyleWide, Card: "landscape", Numbered: true}

	heroSources := map[string]heroSource{}
	wires, err := inst.rowsToWire(r, viewer, "token", []frontend.Row{heroRow, wideRow, cleanWideRow, standardRow, rankedWideRow}, nil, nil, false, 20, heroSources)
	if err != nil {
		t.Fatal(err)
	}
	if len(wires) != 5 {
		t.Fatalf("got %d rows, want 5", len(wires))
	}

	backdropTag := func(row object, itemIndex int) string {
		t.Helper()
		items := row["items"].([]object)
		titleObj := items[itemIndex]["title"].(object)
		art := titleObj["artwork"].([]object)
		for _, a := range art {
			if a["kind"] == frontend.ImageBackdrop {
				tag, _ := a["tag"].(string)
				return tag
			}
		}
		t.Fatalf("missing backdrop artwork in row %v item %d: %+v", row["id"], itemIndex, art)
		return ""
	}

	// Only two SignPage calls: 1 shared clean page prefetch, 1 WideCard re-sign for wideRow.
	if len(signer.reqs) != 2 {
		t.Fatalf("SignPage calls = %d, want 2 (%+v)", len(signer.reqs), signer.reqs)
	}
	if signer.reqs[0].WideCard {
		t.Fatalf("shared page prefetch set WideCard=true: %+v", signer.reqs[0])
	}
	if !signer.reqs[1].WideCard {
		t.Fatalf("wideRow re-sign did not set WideCard=true: %+v", signer.reqs[1])
	}
	for n, req := range signer.reqs {
		if len(req.Ranked) > 0 {
			t.Fatalf("Vela SignPage[%d] unexpectedly set Ranked: %+v", n, req.Ranked)
		}
	}

	// Hero, CleanBackdrop wide, Standard, and Ranked rows must keep clean backdrop tags.
	if tag := backdropTag(wires[0], 0); tag != "b1" {
		t.Fatalf("hero row backdrop tag = %q, want %q", tag, "b1")
	}
	if tag := backdropTag(wires[1], 0); tag != "widecard-v1:b1" {
		t.Fatalf("wide row movie backdrop tag = %q, want %q", tag, "widecard-v1:b1")
	}
	if tag := backdropTag(wires[1], 1); tag != "widecard-v1:b1" {
		t.Fatalf("wide row show backdrop tag = %q, want %q", tag, "widecard-v1:b1")
	}
	if tag := backdropTag(wires[2], 0); tag != "b1" {
		t.Fatalf("clean wide row backdrop tag = %q, want %q (shared cache mutated?)", tag, "b1")
	}
	if tag := backdropTag(wires[3], 0); tag != "b1" {
		t.Fatalf("standard row backdrop tag = %q, want %q (shared cache mutated?)", tag, "b1")
	}
	if tag := backdropTag(wires[4], 0); tag != "b1" {
		t.Fatalf("ranked wide row backdrop tag = %q, want %q", tag, "b1")
	}
	if wires[4]["presentation"] != "ranked" {
		t.Fatalf("ranked wide row presentation = %v, want ranked", wires[4]["presentation"])
	}

	for _, tc := range []struct {
		row     object
		version string
	}{
		{wires[3], ""},
		{wires[4], rankedstyle.Version},
	} {
		title := tc.row["items"].([]object)[0]["title"].(object)
		for _, art := range title["artwork"].([]object) {
			size := art["sizes"].([]object)[0]
			u, err := url.Parse(size["url"].(string))
			if err != nil || u.Query().Get("rs") != tc.version {
				t.Fatalf("row %s artwork %s: URL %v, want rs=%q", tc.row["id"], art["kind"], size["url"], tc.version)
			}
		}
	}

	// Hero backdrops captured during rowsToWire must stay clean (never overwritten by wideRow).
	heroBackdrop := heroSources[heroRow.ID].backdrops[ids.RatingKeyGUID(movie.Key)]
	if heroBackdrop["tag"] != "b1" {
		t.Fatalf("heroBackdrops[%s] tag = %v, want %q", ids.RatingKeyGUID(movie.Key), heroBackdrop["tag"], "b1")
	}

	// Items-only row (len(Entries) == 0) also receives wide-card artwork when RowStyleWide && !CleanBackdrop.
	itemsOnly := frontend.Row{ID: "row-wide-items", Title: "Items Wide", Items: []frontend.Title{movie}}
	itemsOnly.Layout.Present = core.RowPresentation{Layout: frontend.RowStyleWide, Card: "landscape"}
	itemsWire, err := inst.rowWire(r, viewer, "token", itemsOnly, 0, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if tag := backdropTag(itemsWire, 0); tag != "widecard-v1:b1" {
		t.Fatalf("items-only wide row backdrop tag = %q, want %q", tag, "widecard-v1:b1")
	}
}
