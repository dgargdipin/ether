package silo

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type previewExperience struct {
	frontendtest.Experience
	titles map[frontend.RatingKey][]frontend.Title
	calls  int
}

func (e *previewExperience) CollectionPreviewTitles(context.Context, *frontend.Viewer, []frontend.RatingKey, int) (map[frontend.RatingKey][]frontend.Title, error) {
	e.calls++
	return e.titles, nil
}

func TestLandscapeCollectionRowPreviewsAnEligibleTitle(t *testing.T) {
	service, restricted := core.SmartKey(1), core.SmartKey(2)
	bare, film := core.MovieKey(10), core.MovieKey(11)
	exp := &previewExperience{titles: map[frontend.RatingKey][]frontend.Title{
		// The first title has no backdrop; every title of the other
		// collection is hidden from this viewer.
		service: {{Key: bare, Type: core.TypeMovie}, {Key: film, Type: core.TypeMovie}},
	}}
	signed := 0
	i := &instance{host: frontend.Host{Experience: exp, ImageGrants: pageImageSigner{sign: func(_ context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
		signed++
		var out []frontend.ImageBatchItem
		for _, title := range req.Titles {
			item := frontend.ImageBatchItem{Item: title.Key, Authoritative: true}
			if title.Key == film {
				item.Images = []frontend.GrantedImage{{Image: frontend.Image{Kind: frontend.ImageBackdrop, Path: "/film.jpg"}, Secret: "film-grant"}}
			}
			out = append(out, item)
		}
		return out, nil
	}}}}
	cards := []any{
		map[string]any{"backdrop_url": "service-logo", "backdrop_thumbhash": "logo"},
		map[string]any{"backdrop_url": "other-logo"},
	}
	i.paintCollectionHeroes(httptest.NewRequest("GET", "/api/v2/home/sections", nil), &frontend.Viewer{ID: 7}, "grant", cards, []frontend.RatingKey{service, restricted})
	first, second := cards[0].(map[string]any), cards[1].(map[string]any)
	if u, _ := first["backdrop_url"].(string); !strings.Contains(u, "film-grant") {
		t.Errorf("preview = %q, want the first title with a backdrop", u)
	}
	if _, stale := first["backdrop_thumbhash"]; stale {
		t.Error("the logo's thumbhash stayed on the title's backdrop")
	}
	if second["backdrop_url"] != "other-logo" {
		t.Errorf("a collection without an eligible title lost its artwork: %v", second["backdrop_url"])
	}
	if exp.calls != 1 || signed != 1 {
		t.Errorf("%d preview reads and %d signing calls for one row, want one each", exp.calls, signed)
	}
}
