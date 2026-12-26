package overlays

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestPosterCertificationUsesViewerCountry(t *testing.T) {
	title := &core.Title{
		Key:           core.MovieKey(1),
		ContentRating: "PG-13",
		ContentRatings: map[string]string{
			"US": "PG-13", "GB": "15", "DE": "16", "FR": "16", "CH": "16",
		},
	}
	cfg := Settings{Enabled: true, Details: true, RatingLayout: RatingLayoutPills, AgeRatingFormat: AgeRatingBadge}
	for _, tc := range []struct{ language, format, label, badge string }{
		{"en-US", AgeRatingBadge, "PG-13", "us-pg-13"},
		{"en-GB", AgeRatingBadge, "15", "gb-15"},
		{"de-DE", AgeRatingBadge, "16", "de-16"},
		{"fr-FR;q=0.5,de-DE;q=0.9", AgeRatingBadge, "16", "de-16"},
		{"fr-FR", AgeRatingBadge, "16", "fr-16"},
		{"de-CH", AgeRatingBadge, "PG-13", ""},
		{"de-DE", AgeRatingText, "PG-13", ""},
		{"de-DE", "", "PG-13", ""},
	} {
		t.Run(tc.language+"/"+tc.format, func(t *testing.T) {
			design := cfg
			design.AgeRatingFormat = tc.format
			regions := contentrating.PreferredRegions(tc.language, "US")
			e := posterPlan(title, design, time.Time{}, Facts{}, nil, nil, nil, tc.language, regions...).Elements
			if e.ContentRating != tc.label || e.certificationBadge != tc.badge {
				t.Fatalf("got rating %q and badge %q, want %q and %q", e.ContentRating, e.certificationBadge, tc.label, tc.badge)
			}
		})
	}
}

func TestEmbeddedCertificationsRasterize(t *testing.T) {
	ctx := context.Background()
	for key := range certifications {
		t.Run(key, func(t *testing.T) {
			img := loadCertificationBadge(ctx, key)
			if img == nil || img.Bounds().Empty() {
				t.Fatal("embedded certification failed to rasterize")
			}
			if loadCertificationBadge(ctx, key) != img {
				t.Fatal("decoded certification was not reused")
			}
		})
	}
}
