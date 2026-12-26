package resolver

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEditionVersionsKeepOrdinarySlotsAndUseBestCopy(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	profile := core.QualityProfile{MaxHeight: 2160}
	copyOf := func(id, edition string, height int) core.Release {
		r := rel(id, "The.Signal.1999.1080p.BluRay.x264-GRP", 4000)
		r.Info.Edition, r.Info.Height = edition, height
		return r
	}
	extended := copyOf("extended-uhd", "Extended Edition", 2160)
	extendedHD := copyOf("extended-hd", "Extended Cut", 1080)
	theatrical := copyOf("theatrical-hd", "", 1080)
	taggedTheatrical := copyOf("tagged-theatrical", "Theatrical Cut", 1080)
	director := copyOf("director-hd", "DC", 1080)
	ordinary := make([]core.ReleaseVariant, core.MaxVariants)
	ordinary[0] = core.ReleaseVariant{ID: versionSlot{Kind: "auto"}.id(), Auto: true, Release: extended}
	for i := range ordinary[1:] {
		ordinary[i+1].ID = versionSlot{Kind: "alternative", Ordinal: i}.id()
	}
	ordinary[1].Release = extendedHD
	ordinary[2].Release = director
	wantOrdinary := slices.Clone(ordinary)

	strict := []candidate{{rel: extended}, {rel: extendedHD}, {rel: theatrical}, {rel: taggedTheatrical}, {rel: director}}
	got := svc.withEditionVersions(t.Context(), req, ordinary, strict, nil, profile, nil, true, 0)
	if len(got) != core.MaxVariants+1 {
		t.Fatalf("menu has %d rows, want %d", len(got), core.MaxVariants+1)
	}
	for i, row := range wantOrdinary {
		if got[i].ID != row.ID || got[i].Release.ID != row.Release.ID {
			t.Fatalf("ordinary row %d changed selection", i)
		}
	}
	if got[0].MenuEdition != "Extended" || !got[0].EditionSlot || got[1].MenuEdition != "Extended" || got[1].EditionSlot ||
		got[2].MenuEdition != "Director's Cut" || !got[2].EditionSlot {
		t.Fatalf("unexpected Auto, alternative, or Director's Cut edition labels")
	}
	for _, limit := range []int{0, core.MaxVariants} {
		menu := got
		if limit > 0 {
			menu = svc.withEditionVersions(t.Context(), req, slices.Clone(wantOrdinary), strict, nil, profile, nil, true, limit)
			if len(menu) != limit {
				t.Fatalf("menu has %d rows, want %d", len(menu), limit)
			}
		}
		row := menu[len(menu)-1]
		if row.ID != theatrical.ID || row.Release.ID != theatrical.ID || row.MenuEdition != "Theatrical" || !row.EditionSlot {
			t.Errorf("last edition row = %+v, want theatrical", row)
		}
	}
	got[0].Release = theatrical
	got[0].EditionSlot = false
	got = labelEditionAuto(got, false)
	if got[0].MenuEdition != "Theatrical" || !got[0].EditionSlot || len(got) != core.MaxVariants {
		t.Errorf("Auto did not absorb the duplicate theatrical row: %+v", got)
	}

	for _, tc := range []struct {
		name   string
		ranked []candidate
		limit  int
	}{
		{"one edition with aliases", strict[:2], core.MaxVariants},
		{"one-row projection", strict, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			menu := svc.withEditionVersions(t.Context(), req, slices.Clone(wantOrdinary), tc.ranked, nil, profile, nil, true, tc.limit)
			if len(menu) != len(wantOrdinary) || slices.ContainsFunc(menu, func(v core.ReleaseVariant) bool { return v.MenuEdition != "" }) {
				t.Fatal("added edition choices where the menu should stay unchanged")
			}
		})
	}
}
