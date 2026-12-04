package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCatalogStatusWithDatabaseConnectionHeld(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	db.SetMaxOpenConns(1)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{catalog: cat}
	h := admin.NewHandler(admin.Deps{
		Config: cfg, CatalogStatus: a.catalogStatus, StatusTimeout: 50 * time.Millisecond,
	})
	readStatus := func() json.RawMessage {
		t.Helper()
		sections := h.SnapshotDashboard(ctx)["sections"].(map[string]any)
		raw, err := json.Marshal(sections["catalog"])
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if got := readStatus(); string(got) != "null" {
		t.Fatalf("catalog status before the first sample = %s, want null", got)
	}
	if !a.refreshCatalogStatus(ctx) {
		t.Fatal("initial catalog sample did not publish")
	}
	before := readStatus()
	var stats struct{ Movies *int }
	if err := json.Unmarshal(before, &stats); err != nil || stats.Movies == nil {
		t.Fatalf("initial catalog status = %s, want counts", before)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// Holding the only SQLite connection forces an inline status read to
	// exhaust the provider deadline, even with a previously successful sample.
	busyCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if a.refreshCatalogStatus(busyCtx) {
		t.Fatal("timed-out refresh published a new snapshot")
	}
	if got := readStatus(); string(got) != string(before) {
		t.Fatalf("catalog status with database busy = %s, want %s", got, before)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpsertTitle(ctx, core.Title{
		Key: core.MovieKey(123), Type: core.TypeMovie, IDs: core.IDs{TMDB: 123},
		Title: "Example", Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
	}, true); err != nil {
		t.Fatal(err)
	}
	if !a.refreshCatalogStatus(ctx) {
		t.Fatal("catalog sample did not recover")
	}
	after := readStatus()
	if err := json.Unmarshal(after, &stats); err != nil || stats.Movies == nil || *stats.Movies != 1 {
		t.Fatalf("catalog status after recovery = %s, want one movie", after)
	}
}
