package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

const routeSweepPGFixtureDigestEnv = "ETHER_ROUTE_SWEEP_PG_FIXTURE_DIGEST"

func routeSweepPGFixtureURL(t *testing.T, name string) string {
	t.Helper()
	raw := os.Getenv(PerfGatePGEnv)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("%s must be a PostgreSQL URL", PerfGatePGEnv)
	}
	// A shared local server can hold several workers' fixtures. A suffix of
	// lowercase letters and digits keeps each worker's pair apart.
	suffix := os.Getenv("ETHER_ROUTE_SWEEP_PG_FIXTURE_SUFFIX")
	if strings.Trim(suffix, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
		t.Fatal("ETHER_ROUTE_SWEEP_PG_FIXTURE_SUFFIX must be lowercase letters and digits")
	}
	if suffix != "" {
		suffix = "_" + suffix
	}
	u.Path, u.RawPath = "/ether_gate_"+name+"_fixture"+suffix, ""
	query := u.Query()
	query.Set("search_path", "public")
	u.RawQuery = query.Encode()
	return u.String()
}

// The dump includes sealed cluster settings. Use the same synthetic key on
// the builder and each shard so no credential key needs to travel with it.
func installRouteSweepPGFixtureKey(t *testing.T, dir, name string) {
	t.Helper()
	key := sha256.Sum256([]byte("ether disposable route sweep fixture: " + name))
	if err := config.InstallCredentialKey(dir, key[:]); err != nil {
		t.Fatal(err)
	}
}

// routeSweepPGStagingEnv names a directory holding one SQLite staging data
// directory per scale (route_small, route_large). CI builds them in one
// step and loads them into PostgreSQL in the next, so each step has its own
// time limit and a generator regression cannot hide inside the load.
const routeSweepPGStagingEnv = "ETHER_ROUTE_SWEEP_PG_STAGING"

func routeSweepPGScales() map[string]perfharness.Scale {
	small, large := routeSweepScales("large")
	return map[string]perfharness.Scale{"route_small": small, "route_large": large}
}

// buildRouteSweepPGStaging writes a scale's SQLite library into dir: the
// data directory clusterconfig.Init copies into PostgreSQL.
func buildRouteSweepPGStaging(t *testing.T, ctx context.Context, dir, name string, scale perfharness.Scale) {
	t.Helper()
	start := time.Now()
	installRouteSweepPGFixtureKey(t, dir, name)
	configurePerfScale(t, dir, true, nil)
	seedRouteSweepSQLiteFixture(t, ctx, dir, scale)
	t.Logf("%s: generated %d catalogue rows in %s", name, scale.Rows(), time.Since(start).Round(time.Millisecond))
}

// TestBuildRouteSweepPostgresStaging writes each scale's SQLite staging
// library under $ETHER_ROUTE_SWEEP_PG_STAGING for
// TestBuildRouteSweepPostgresFixtures to load.
func TestBuildRouteSweepPostgresStaging(t *testing.T) {
	root := os.Getenv(routeSweepPGStagingEnv)
	if root == "" || os.Getenv("ETHER_ROUTE_SWEEP_BUILD_PG_STAGING") != "1" {
		t.Skip("requires an output directory for the PostgreSQL route sweep staging libraries")
	}
	for name, scale := range routeSweepPGScales() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(root, name)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatalf("staging directory %s must not exist yet: %v", dir, err)
			}
			buildRouteSweepPGStaging(t, t.Context(), dir, name, scale)
		})
	}
}

// TestBuildRouteSweepPostgresFixtures prepares both scales for the CI dump
// step. Credentials and replay-specific state are minted on the shard. With
// $ETHER_ROUTE_SWEEP_PG_STAGING set it loads, and consumes, the staging
// libraries TestBuildRouteSweepPostgresStaging wrote; otherwise it generates
// them first.
//
// The scales load one after the other. Each load first creates the whole
// schema in one transaction, which holds about 6,900 locks until it commits:
// within a stock server's lock table (max_locks_per_transaction 64 for some
// 122 backends), as a user's server is, but not twice at once. CI keeps the
// stock setting so the fixture proves a fresh install on it.
func TestBuildRouteSweepPostgresFixtures(t *testing.T) {
	if os.Getenv("ETHER_ROUTE_SWEEP_BUILD_PG_FIXTURES") != "1" {
		t.Skip("requires disposable PostgreSQL fixture databases")
	}
	staging := os.Getenv(routeSweepPGStagingEnv)
	scales := routeSweepPGScales()
	for _, name := range slices.Sorted(maps.Keys(scales)) {
		scale := scales[name]
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var dir string
			if staging != "" {
				dir = filepath.Join(staging, name)
				if _, err := os.Stat(filepath.Join(dir, "ether.db")); err != nil {
					t.Fatalf("%s has no staging library: %v", name, err)
				}
			} else {
				dir = t.TempDir()
				buildRouteSweepPGStaging(t, ctx, dir, name, scale)
			}

			start := time.Now()
			databaseURL := routeSweepPGFixtureURL(t, name)
			err := clusterconfig.Init(store.WithRestoreNow(store.WithDisposablePostgresCopy(ctx), perfGateNow()), clusterconfig.InitOptions{
				DataDir: dir, DatabaseURL: databaseURL, RequireEmpty: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: bulk loaded PostgreSQL in %s", name, time.Since(start).Round(time.Millisecond))

			start = time.Now()
			db, err := store.OpenPostgresMonitor(databaseURL)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := perfharness.CheckPluginShelfFixture(ctx, db, scale.PluginItems); err != nil {
				t.Fatal(err)
			}
			if err := checkRouteSweepHousehold(ctx, db, scale); err != nil {
				t.Fatal(err)
			}
			// Collect stats after COPY, index creation, restore hooks and
			// shared settings writes have finished.
			if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
				t.Fatalf("analyzing built PostgreSQL fixture: %v", err)
			}
			t.Logf("%s: analyzed PostgreSQL in %s", name, time.Since(start).Round(time.Millisecond))
			if err := checkRouteSweepDetailFixture(ctx, db); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func seedRouteSweepSQLiteFixture(t *testing.T, ctx context.Context, dir string, scale perfharness.Scale) {
	t.Helper()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := perfharness.GeneratePostgresFixture(ctx, db, scale, perfGateNow()); err != nil {
		t.Fatal(err)
	}
	// SQLite staging is consumed by COPY. The SQLite artifact path analyzes
	// its own fully seeded database and fingerprints its planner statistics.
	if err := seedRouteSweep(ctx, db, scale); err != nil {
		t.Fatal(err)
	}
}

func openRouteSweepPGFixture(t *testing.T, ctx context.Context, dir, name string, scale perfharness.Scale) []perfharness.Viewer {
	t.Helper()
	databaseURL := routeSweepPGFixtureURL(t, name)
	db, err := store.OpenPostgresMonitor(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := perfharness.CheckPluginShelfFixture(ctx, db, scale.PluginItems); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	viewers, err := perfharness.MintCredentials(ctx, db, perfharness.RestrictedViewer+1)
	if err != nil {
		t.Fatal(fmt.Errorf("minting credentials in restored %s fixture: %w", name, err))
	}
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Database = config.Database{Driver: config.DatabasePostgres, URL: databaseURL, Mode: config.DatabaseModeCluster}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return viewers
}
