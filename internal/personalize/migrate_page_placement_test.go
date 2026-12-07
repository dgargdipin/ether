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
