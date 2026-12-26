package plex

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type fakeCustomPosterOverlays struct{}

func (fakeCustomPosterOverlays) CustomPostersEnabled() bool { return true }

func (fakeCustomPosterOverlays) Ranked(context.Context, []byte, int, bool, ...int) ([]byte, string, error) {
	return nil, "", frontend.ErrNotFound
}

func (fakeCustomPosterOverlays) RankedPoster(context.Context, []byte, int, int) ([]byte, string, error) {
	return nil, "", frontend.ErrNotFound
}

func (fakeCustomPosterOverlays) WideCard(_ context.Context, backdrop, _ []byte, _ string, _ ...int) ([]byte, string, error) {
	return backdrop, "image/jpeg", nil
}

func (fakeCustomPosterOverlays) Paths(context.Context, *core.User, *core.Title, string) (string, string) {
	return "", ""
}

func (fakeCustomPosterOverlays) WithSettingsSnapshot(ctx context.Context) context.Context { return ctx }

func (fakeCustomPosterOverlays) WithArtworkPage(ctx context.Context, _ []core.RatingKey) (context.Context, error) {
	return ctx, nil
}

func (fakeCustomPosterOverlays) WithTitlePage(ctx context.Context, _ *core.User, _ []core.Title) (context.Context, error) {
	return ctx, nil
}

func TestCustomShowPosterKeptOnEpisodesAndSeasonsWhenOverlaysEnabled(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	show := core.Title{
		Key:        core.ShowKey(884201),
		Type:       core.TypeShow,
		Title:      "Poster Show",
		Year:       2025,
		Released:   time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC),
		PosterPath: "/show-poster.jpg",
	}
	season := core.Title{
		Key:       core.SeasonKey(884201, 1),
		Type:      core.TypeSeason,
		Title:     "Season 1",
		ShowKey:   show.Key,
		ShowTitle: show.Title,
		Season:    1,
		Year:      2025,
		Released:  time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC),
	}
	ep := core.Title{
		Key:       core.EpisodeKey(884201, 1, 1),
		Type:      core.TypeEpisode,
		Title:     "Pilot",
		ShowKey:   show.Key,
		ShowTitle: show.Title,
		Season:    1,
		Episode:   1,
		Year:      2025,
		Released:  time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC),
		StillPath: "/ep-still.jpg",
	}

	f.catalog.titles[show.Key] = show
	f.catalog.titles[season.Key] = season
	f.catalog.titles[ep.Key] = ep
	f.catalog.children[show.Key] = []core.RatingKey{season.Key}
	f.catalog.children[season.Key] = []core.RatingKey{ep.Key}

	f.srv.setDiscovery(&frontend.DiscoveryFeatures{
		Overlays: fakeCustomPosterOverlays{},
		SelectArtworkFn: func(_ context.Context, _ *core.User, title *core.Title, _ string) frontend.DiscoveryArtworkSelection {
			if title != nil && title.Key == show.Key {
				return frontend.DiscoveryArtworkSelection{Enabled: true, PosterVersion: "ov1.showcustom"}
			}
			return frontend.DiscoveryArtworkSelection{Enabled: true, PosterVersion: "ov1.epbadge"}
		},
	})

	wantShowThumb := discoveryArtworkURL(show.Key, "poster", "ov1.showcustom", "")

	epRes := f.get(t, "/library/metadata/"+ep.Key.String())
	if epRes.Code != http.StatusOK {
		t.Fatalf("episode detail status = %d, want 200: %s", epRes.Code, epRes.Body.String())
	}
	if !strings.Contains(epRes.Body.String(), `grandparentThumb="`+wantShowThumb+`"`) {
		t.Fatalf("episode grandparentThumb did not use custom show poster when overlays enabled: %s", epRes.Body.String())
	}
	if !strings.Contains(epRes.Body.String(), `type="coverPoster" url="`+wantShowThumb+`"`) {
		t.Fatalf("episode coverPoster did not use custom show poster when overlays enabled: %s", epRes.Body.String())
	}

	seasonRes := f.get(t, "/library/metadata/"+season.Key.String())
	if seasonRes.Code != http.StatusOK {
		t.Fatalf("season detail status = %d, want 200: %s", seasonRes.Code, seasonRes.Body.String())
	}
	if !strings.Contains(seasonRes.Body.String(), `parentThumb="`+wantShowThumb+`"`) {
		t.Fatalf("season parentThumb did not use custom show poster when overlays enabled: %s", seasonRes.Body.String())
	}
}
