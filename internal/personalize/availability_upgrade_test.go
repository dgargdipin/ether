package personalize

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestUpgradeStoredAvailabilityRows(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	viewer := &core.User{ID: 2, Username: "mia"}
	h.users.users = []core.User{*viewer}

	movie := core.Title{Key: core.MovieKey(77901), Title: "Movie", Type: core.TypeMovie}
	episode := core.Title{Key: core.EpisodeKey(77902, 1, 1), Title: "Episode", Type: core.TypeEpisode}
	h.e.SetExtraHomeRows(func(context.Context, *core.User, core.HubContext, string, int) []core.Hub {
		return []core.Hub{
			{ID: "availability.movies", Title: "New movies", Items: []core.Title{movie}},
			{ID: "availability.episodes", Title: "New episodes", Items: []core.Title{episode}},
		}
	})

	migrate := func() string {
		t.Helper()
		tx, err := h.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := migrateAvailabilityRows(ctx, tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var doc string
		if err := h.db.QueryRowContext(ctx, `SELECT document FROM personalize_pages WHERE page='home'`).Scan(&doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}

	for _, mode := range []string{core.PlacementPinned, core.PlacementAuto} {
		t.Run(mode, func(t *testing.T) {
			pos := 0
			if mode == core.PlacementPinned {
				pos = 1
			}
			legacy := prow(KindNewlyAvail, mode, pos)
			p := rpage(core.PageHome, legacy)
			p.Revision = 7
			viewerOverride(&p, viewer.ID, legacy.ID, core.PlacementPinned, 1)
			if err := h.e.store.savePage(ctx, p); err != nil {
				t.Fatal(err)
			}

			// A raw legacy plan still recognizes both shelves.
			plan := compilePage(p, true, 0, nil)
			for _, hub := range []string{"availability.movies", "availability.episodes"} {
				if r := plan.match(core.HomeRow{HubID: hub}); r == nil || r.Mode != mode {
					t.Fatalf("%s: legacy rule = %#v", hub, r)
				}
			}

			doc := migrate()
			if got := migrate(); got != doc {
				t.Fatal("repeating the migration changed the document")
			}
			var stored core.RowPage
			if err := json.Unmarshal([]byte(doc), &stored); err != nil {
				t.Fatal(err)
			}
			if len(stored.Rows) != 2 || stored.Rows[0].Source.Kind != KindNewlyAvailMovies ||
				stored.Rows[1].Source.Kind != KindNewlyAvailEpisodes {
				t.Fatalf("database still has the old row: %#v", stored.Rows)
			}
			pages, err := h.e.store.loadPages(ctx)
			if err != nil {
				t.Fatal(err)
			}
			upgraded := pages[p.Key]
			if upgraded.Revision != p.Revision || !reflect.DeepEqual(upgraded.Rows, stored.Rows) {
				t.Fatalf("unexpected upgraded page: %#v", upgraded)
			}
			h.e.mu.Lock()
			h.e.pages[p.Key] = upgraded
			h.e.mu.Unlock()

			saved, err := h.e.SavePage(ctx, p) // A draft opened before the upgrade.
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(saved.Rows, upgraded.Rows) || !reflect.DeepEqual(saved.Variants, upgraded.Variants) {
				t.Fatal("saving a legacy draft changed the migrated rows or viewer overrides")
			}
			for _, as := range []*core.User{nil, viewer} {
				for _, draft := range []*core.RowPage{&p, &saved, nil} {
					out, err := h.e.PreviewPage(ctx, as, p.Key, core.PagePreviewRequest{Page: draft})
					if err != nil {
						t.Fatal(err)
					}
					var shown []core.HomeRow
					for _, row := range out.Rows {
						if row.Kind == KindNewlyAvailMovies || row.Kind == KindNewlyAvailEpisodes {
							shown = append(shown, row)
						}
					}
					if as == nil && mode == core.PlacementHide {
						if len(shown) != 2 || !shown[0].Ghost || !shown[1].Ghost {
							t.Fatalf("expected placeholders for shelves with viewer overrides: %v", shown)
						}
						continue
					}
					if len(shown) != 2 || shown[0].Kind != KindNewlyAvailMovies || shown[1].Kind != KindNewlyAvailEpisodes {
						t.Fatalf("expected both shelves in order: %v", shown)
					}
					if as != nil || mode == core.PlacementPinned {
						if shown[0].Mode != core.PlacementPinned || shown[1].Mode != core.PlacementPinned ||
							shown[0].Slot != 1 || shown[1].Slot != 2 {
							t.Fatalf("expected pins in slots 1 and 2: %v", shown)
						}
					}
				}
			}
		})
	}
}
