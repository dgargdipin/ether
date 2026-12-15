package personalize

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLibraryUtilitySkipsInactiveRows(t *testing.T) {
	var personal int
	h := newHarness(t, func(o *Options) {
		o.PersonalRecent = func(context.Context, *core.User, core.LibraryID, int) ([]core.Title, error) {
			personal++
			return nil, nil
		}
	})
	viewer := &core.User{ID: 1}
	hc := hubContext(testNow, "phone")
	hc.SectionID = 2
	resume := core.EpisodeKey(showKey(0, 0).TMDB(), 1, 1)
	h.start(viewer.ID, resume, 0.5, testNow.Add(-time.Hour))
	for _, tc := range []struct {
		name             string
		progress, recent bool
	}{
		{"both", true, true}, {"hidden", true, false}, {"viewer", true, false}, {"otherViewer", true, true},
		{"audience", false, true}, {"schedule", true, false}, {"weekly", true, false}, {"absent", true, false},
		{"neither", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := hc
			p := rpage(libPage(2), prow(KindContinue, core.PlacementAuto, 0), prow(KindRecentlyAdded, core.PlacementAuto, 0))
			switch tc.name {
			case "hidden":
				p.Rows[1].Placement.Mode = core.PlacementHide
			case "viewer":
				viewerOverride(&p, viewer.ID, p.Rows[1].ID, core.PlacementHide, 0)
			case "otherViewer":
				viewerOverride(&p, 42, p.Rows[1].ID, core.PlacementHide, 0)
			case "audience":
				p.Rows[0].Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{42}}
			case "schedule":
				p.Rows[1].Placement.When = &core.Schedule{Days: []int{(int(hc.Now.Weekday()) + 1) % 7}}
			case "weekly":
				// Move to a day the one-day cap leaves out.
				p.Rows[1].Placement.DaysPerWeek = 1
				for weekEligible(viewer.ID, p.Rows[1].ID, hc, 1) {
					hc.Now = hc.Now.Add(24 * time.Hour)
				}
			case "absent":
				p.Rows = p.Rows[:1]
			case "neither":
				for _, r := range p.Rows {
					viewerOverride(&p, viewer.ID, r.ID, core.PlacementHide, 0)
				}
			}
			ctx := withDraftPage(t.Context(), p)
			allow := func(_ context.Context, _ *core.User, t *core.Title) bool { return t.Key == resume || t.Key%3 != 0 }
			// The preview needs the complete data even for a hidden row.
			preview := h.e.libraryUtilityRows(ctx, viewer, core.TypeShow, hc, 12, allow)
			if len(preview) != 2 {
				t.Fatalf("got %d preview rows", len(preview))
			}
			var want []core.Hub
			if tc.progress {
				want = append(want, preview[0].Hub)
			}
			if tc.recent {
				want = append(want, preview[1].Hub)
			}
			personal = 0
			var checkedResume bool
			got := h.e.LibraryUtilityHubs(ctx, viewer, core.TypeShow, hc, 12, func(ctx context.Context, u *core.User, title *core.Title) bool {
				if title.Key == resume {
					checkedResume = true
				}
				return allow(ctx, u, title)
			})
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected hubs (got %d, want %d)", len(got), len(want))
			}
			wantPersonal := 0
			if tc.recent {
				wantPersonal = 1
			}
			if checkedResume != tc.progress || personal != wantPersonal {
				t.Fatalf("resume checked=%t, personal requests=%d", checkedResume, personal)
			}
		})
	}
}
