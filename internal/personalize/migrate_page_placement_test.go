package personalize

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMigratePagePlacement(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	doc := `{
		"mode":"personalized","picks":true,"length":{"rows":2},"rows":[
			{"id":"rcontinue","source":{"kind":"continue-watching"},"placement":{"mode":"pinned","position":1}},
			{"id":"rtrending","source":{"kind":"trending"},"placement":{"mode":"show"}},
			{"id":"rwatchlst","source":{"kind":"watchlist"},"placement":{"mode":"hide","audience":{"mode":"everyone"}}}
		],"variants":[
			{"viewer":1,"mode":"curated","rows":[]},
			{"viewer":2,"rows":[
				{"hub":"home.trending","placement":{"mode":"pinned","position":2}},
				{"row":"rcontinue","placement":{"mode":"hide"}}
			]}
		]
	}`
	tx, err := h.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO personalize_pages(page, document, revision) VALUES ('home', ?, 1)`, doc); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migratePagePlacement(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	var revision int
	if err := tx.QueryRowContext(ctx, `SELECT document, revision FROM personalize_pages WHERE page='home'`).Scan(&doc, &revision); err != nil {
		t.Fatal(err)
	}
	var p core.RowPage
	if err := json.Unmarshal([]byte(doc), &p); err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateStructure(); err != nil {
		t.Fatal(err)
	}
	if revision != 2 || len(p.Rows) < 3 || p.Rows[0].Placement.Position != 1 || p.Rows[1].Placement.Mode != core.PlacementAuto {
		t.Fatalf("unexpected revision or placements: %d %+v", revision, p.Rows)
	}
	if slices.ContainsFunc(p.Rows, func(r core.Row) bool { return r.Source.Kind == KindWatchlist }) {
		t.Fatal("migration added the removed watchlist row back")
	}
	if o := p.VariantFor(2).Rows; len(o) != 1 || o[0].Placement.Mode != core.PlacementHide {
		t.Fatalf("viewer hide was replaced: %+v", o)
	}
	if variant := p.VariantFor(1); len(variant.Rows) != len(p.Rows) || variant.Rows[len(p.Rows)-1].Placement.Position != 2 {
		t.Fatalf("viewer pins were not migrated: %+v", variant)
	}
}

func TestMigratePagePinOrder(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	tx, err := h.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	doc := `{"rows":[{"id":"auto"},{"id":"second","placement":{"mode":"pinned","position":2}},{"id":"first","placement":{"mode":"pinned","position":1}}]}`
	if _, err := tx.ExecContext(ctx, `INSERT INTO personalize_pages(page, document, revision) VALUES ('home', ?, 4)`, doc); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migratePagePinOrder(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	var revision int
	if err := tx.QueryRowContext(ctx, `SELECT document, revision FROM personalize_pages WHERE page='home'`).Scan(&doc, &revision); err != nil {
		t.Fatal(err)
	}
	var p core.RowPage
	if err := json.Unmarshal([]byte(doc), &p); err != nil {
		t.Fatal(err)
	}
	if revision != 5 || p.Rows[0].ID != "first" || p.Rows[1].ID != "second" || p.Rows[2].ID != "auto" {
		t.Fatalf("revision %d, document %s", revision, doc)
	}
}

func TestMigratePageSlots(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	page := rpage(core.PageHome, prow(KindFeaturedBanner, core.PlacementHide, 0))
	page.Rows = append(page.Rows, starterRows(page.Key, []templateRow{trendingWeek})...)
	custom := prow(KindTrending, core.PlacementAuto, 0)
	custom.Source.Params = map[string]string{"window": "day"}
	page.Rows = append(page.Rows, custom, prow(KindContinue, core.PlacementPinned, 1))
	hidden := custom.Placement
	hidden.Mode = core.PlacementHide
	page.Variants = []core.PageVariant{{Viewer: 7, Rows: []core.RowOverride{{Row: custom.ID, Placement: &hidden}}}}
	if err := h.e.store.savePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	tx, err := h.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := migratePageSlots(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	pages, err := h.e.store.loadPages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := pages[core.PageHome]
	if !got.ListOrder || len(got.Rows) != 3 || got.Rows[0].Source.Kind != KindContinue ||
		got.Rows[1].Source.Kind != KindPickedByEther || got.Rows[2].Source.Param("window", "") != "day" {
		t.Fatalf("migrated rows: %+v", got.Rows)
	}
	if override := got.VariantFor(7).Rows[0]; override.Row != custom.ID || override.Placement.Mode != core.PlacementHide {
		t.Fatalf("migrated override: %+v", override)
	}
	if state, err := h.e.MigrationState(ctx, FeaturedBannerMigration); state != "off" || err != nil {
		t.Fatalf("banner setting: %q, %v", state, err)
	}
}

func TestListRowsFillSlotsInPlace(t *testing.T) {
	first := prow(KindPickedByEther, core.PlacementAuto, 0)
	regular := prow(KindTrending, core.PlacementAuto, 0)
	hidden := prow(KindNewReleases, core.PlacementAuto, 0)
	hidden.Placement.When = &core.Schedule{Months: []int{int(testNow.AddDate(0, 1, 0).Month())}}
	last := prow(KindPickedByEther, core.PlacementAuto, 0)
	page := rpage(core.PageHome, first, regular, hidden, last)
	page.ListOrder = true

	rows := []core.HomeRow{
		pageServedRow("home.trending", KindTrending, 12),
		pageServedRow("home.gems", KindHiddenGems, 12),
		pageServedRow("home.gems", KindHiddenGems, 12),
		pageServedRow("home.new", KindNewReleases, 12),
		pageServedRow("home.toprated", KindTopRated, 12),
	}
	// Keep the suggestions distinct so this fixture tests slot placement.
	for i := range rows[4].Items {
		rows[4].Items[i].Key = core.MovieKey(int64(4000 + i))
	}
	hc := hubContext(testNow, core.DeviceTV)
	got := arrangePage(rows, compilePage(page, true, 7, nil), 7, hc, 14)
	if ids := pageVisibleIDs(got); !slices.Equal(ids, []string{"home.gems", "home.trending", "home.toprated"}) {
		t.Fatalf("visible order: %v", ids)
	}
	if got[0].RowID != first.ID || got[2].RowID != last.ID || got[3].HiddenCode != "outside_schedule" || got[3].RowID != hidden.ID {
		t.Fatalf("slot and hidden row identities: %+v", got)
	}
}
