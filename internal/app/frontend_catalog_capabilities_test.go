package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestPlexExperienceSuppliesCatalogueBatchCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name                string
		disableAvailability bool
	}{
		{name: "with availability"},
		{name: "without availability", disableAvailability: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: tc.disableAvailability})
			if disabled := a.availability == nil; disabled != tc.disableAvailability {
				t.Fatalf("availability disabled = %t, want %t", disabled, tc.disableAvailability)
			}
			exp, err := a.newSurfaceExperience("plex")
			if err != nil {
				t.Fatal(err)
			}
			cat := exp.CatalogSource()
			if _, ok := cat.(frontend.SearchLeafFactsCatalog); !ok {
				t.Errorf("catalogue %T lacks the search leaf facts batch", cat)
			}
			if _, ok := cat.(frontend.RankedHistoryTitleReader); !ok {
				t.Errorf("catalogue %T lacks the ranked history titles batch", cat)
			}
		})
	}
}
