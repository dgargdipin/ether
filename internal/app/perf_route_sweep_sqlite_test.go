package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	routeSweepSQLiteFixturesEnv      = "ETHER_ROUTE_SWEEP_SQLITE_FIXTURES"
	routeSweepSQLiteFixtureDigestEnv = "ETHER_ROUTE_SWEEP_SQLITE_FIXTURE_DIGEST"
)

// TestBuildRouteSweepSQLiteFixtures exports the same two databases the quick
// sweep seeds locally, before it mints credentials or starts the app.
func TestBuildRouteSweepSQLiteFixtures(t *testing.T) {
	dir := os.Getenv("ETHER_ROUTE_SWEEP_BUILD_SQLITE_FIXTURES")
	if dir == "" {
		t.Skip("requires an output directory for SQLite route sweep fixtures")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	small, large := routeSweepScales("quick")
	for name, scale := range map[string]perfharness.Scale{"small": small, "large": large} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			ctx := t.Context()
			db, err := store.Open(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			generatePerfScale(t, ctx, db, scale)
			seedPerfRouteScale(t, ctx, db, scale)
			// Generate already ran ANALYZE, as in the local sweep. Export
			// its statistics and all committed rows into a single file.
			if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, filepath.Join(dir, name+".db")); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: exported %d catalogue rows in %s", name, scale.Rows(), time.Since(start).Round(time.Millisecond))
		})
	}
}

func openRouteSweepSQLiteFixture(t *testing.T, ctx context.Context, dir, name, fixtures string, scale perfharness.Scale) []perfharness.Viewer {
	t.Helper()
	start := time.Now()
	src := filepath.Join(fixtures, strings.TrimPrefix(name, "route_")+".db")
	if err := cloneFile(src, filepath.Join(dir, "ether.db")); err != nil {
		t.Fatalf("copying SQLite fixture %s: %v", src, err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := perfharness.CheckPluginShelfFixture(ctx, db, scale.PluginItems); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	viewers, err := perfharness.MintCredentials(ctx, db, perfharness.RestrictedViewer+1)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: copied SQLite fixture and minted credentials in %s", name, time.Since(start).Round(time.Millisecond))
	return viewers
}
