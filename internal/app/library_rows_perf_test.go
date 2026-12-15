package app

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestSparseLibraryRecommendedPerformance replays Vela Recommended in-process
// on the perf harness catalogue. Run with ETHER_PERF_SPARSE_LIBRARY=1.
func TestSparseLibraryRecommendedPerformance(t *testing.T) {
	if os.Getenv("ETHER_PERF_SPARSE_LIBRARY") != "1" {
		t.Skip("set ETHER_PERF_SPARSE_LIBRARY=1 to run the sparse library fixture")
	}
	ctx, now := t.Context(), perfGateNow()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Frontends = map[string]config.Frontend{"vela": {Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	scale := perfharness.LargeScale
	scale.PluginItems, scale.HistoryPerViewer = 0, 500
	if err := perfharness.Generate(ctx, db, scale, now); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// Spread the rule matches through the film catalogue (1,000 in 250,000).
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_keywords(key,keyword)
		SELECT key,'sparse-fixture' FROM catalog_titles WHERE type='movie' AND tmdb_id%250=0`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// Give the sampled members enough votes to qualify for Top Rated.
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET rating=8.8,vote_count=2000
		WHERE key IN (SELECT key FROM catalog_keywords WHERE keyword='sparse-fixture')`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := perfharness.MintCredentials(ctx, db, 2); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	a, err := New(ctx, Options{DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.catalog.FreezeCacheMinute()
	lib, err := a.libraries.Create(ctx, "Sparse movies", core.TypeMovie, []core.LibraryExclusion{
		{Name: "Matched movies", Action: "show", Match: "all", MediaType: "movie",
			Rules: []core.CollectionRule{{Field: "keyword", Op: "in", Value: json.RawMessage(`["sparse-fixture"]`)}}},
	}, "hide", core.Presentations{Vela: &core.VelaPresentation{Type: "movies"}})
	if err != nil {
		t.Fatal(err)
	}
	tab := a.libraryRowsTab(ctx, lib.ID)
	skipHome := false
	if _, err := a.personalize.SavePage(ctx, core.RowPage{
		Key: core.LibraryPage(lib.ID, tab), ListOrder: true, SkipHome: &skipHome, Rows: []core.Row{
			{Source: core.RowSource{Kind: "top-rated"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
			{Source: core.RowSource{Kind: "recently-added"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.personalize.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := (vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
		Experience: a.frontends.velaExperience, Identity: surfaceIdentity{surface: "vela", grants: grants}, Sessions: frontendtest.Sessions{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close(ctx)
	store.CaptureCallSites(true)
	store.SetCallSiteDepth(24)
	defer store.SetCallSiteDepth(1)
	defer store.CaptureCallSites(false)
	t.Logf("%d catalogue rows, 1,000 sparse members", scale.Rows())
	for i, phase := range []string{"cold", "warm 1", "warm 2"} {
		// An independent device and grant bypass the protocol's own response
		// cache so each sample reaches the shared recommendation source.
		device := core.Device{ID: "sparse-perf-" + strconv.Itoa(i), Product: "Vela", Platform: "Web"}
		token, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
		if err != nil {
			t.Fatal(err)
		}
		reqCtx, stats := store.WithQueryStats(ctx)
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/vela/v0/libraries/%d/rows?tab=%s&limit=30", lib.ID, tab), nil).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Vela-Device-Id", device.ID)
		req.Header.Set("X-Vela-Platform", device.Platform)
		w := httptest.NewRecorder()
		start := time.Now()
		instance.Handler().ServeHTTP(w, req)
		elapsed := time.Since(start)
		var page struct {
			Items []struct {
				Name  string
				Items []json.RawMessage
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) == 0 {
			t.Fatalf("%s: %d %s", phase, w.Code, w.Body)
		}
		var poolStatements, poolPages int64
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.Site, "internal/personalize/library_candidates.go:") && strings.Contains(statement.SQL, "catalog_") {
				poolStatements += statement.Count
				if strings.Contains(statement.SQL, "AS page_key") {
					poolPages += statement.Count
				}
			}
		}
		cards := 0
		populated := map[string]bool{}
		for _, row := range page.Items {
			cards += len(row.Items)
			populated[row.Name] = len(row.Items) > 0
		}
		t.Logf("%s: %s request, %s DB, %d queries, %d rows read, %d pool SQL statements (%d filtered page selectors), %d rows and %d cards returned",
			phase, elapsed, stats.DBTime(), stats.Queries(), stats.Rows(), poolStatements, poolPages, len(page.Items), cards)
		if i == 0 && poolPages != 4 || i > 0 && poolStatements != 0 {
			t.Errorf("%s: unexpected catalogue pool work: %d statements, %d page selectors", phase, poolStatements, poolPages)
		}
		for _, name := range []string{"Recently Added", "Top Rated"} {
			if !populated[name] {
				t.Errorf("%s did not populate %s: %v", phase, name, populated)
			}
		}
	}
}
