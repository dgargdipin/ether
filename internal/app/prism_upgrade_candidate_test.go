package app

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// These versions identify the announced candidate, not the frozen delivered
// fixture. Keep the latter at 9503; every transition is applied by the binary.
var prismCandidateMigrations = map[string]int{
	"catalog_episode_show_sort":  1,
	"catalog_browse_sort":        1,
	"catalog_season_sort":        1,
	"sessions":                   14,
	"sessions_samples":           1,
	"viewer_policy":              11,
	"collections":                33,
	"collections_addon_imports":  3,
	"collections_personal_reads": 1,
	"personalize":                17,
	"resolver":                   20,
	"availability":               10,
	"availability_gate":          4,
	"newznab":                    10,
	"newznab_limits":             2,
	"newznab_usage":              2,
	"capability_tickets":         1,
	"capability_headers":         3,
	"frontend_image_grants":      8,
	"frontend_tickets":           3,
	"experience_receipts":        5,
	"handle_reservations":        2,
	"plexwatch":                  8,
	"state_plexwatch":            6,
	"watchsend":                  2,
	"plexmeta":                   3,
	"invites":                    3,
	"onair":                      8,
	"pluginitems":                60,
	"plugins_catalogue":          3,
	"catalog_bulk":               3,
	"problems":                   5,
	"localmedia":                 21,
}

func assertPrismCandidateBoundary(t *testing.T) {
	t.Helper()
	known := store.KnownMigrations()
	for component, version := range prismCandidateMigrations {
		if known[component] < version {
			t.Fatalf("candidate %s/%d missing: got %d", component, version, known[component])
		}
	}
}

func TestPrismUpgradeCandidateMigrationFailures(t *testing.T) {
	assertPrismCandidateBoundary(t)
	components := store.ComponentOrder()
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		var sqlite *sqliteCandidateUpgrade
		for _, component := range components {
			last, candidate := prismCandidateMigrations[component]
			if !candidate {
				continue
			}
			first := last
			if component == "viewer_policy" {
				first = 1
			}
			if component == "availability" {
				first = 5
			}
			if component == "collections" {
				first = 19
			}
			if component == "newznab" {
				first = 9
			}
			if component == "localmedia" {
				first = 17
			}
			if component == "personalize" {
				first = 11
			}
			if component == "pluginitems" {
				first = 57
			}
			for version := first; version <= last; version++ {
				ok := t.Run(fmt.Sprintf("%s/%s/%d", dialect, component, version), func(sub *testing.T) {
					if dialect == store.SQLite {
						if sqlite == nil {
							sqlite = newSQLiteCandidateUpgrade(sub, t.Cleanup)
						}
						sqlite.verifyFailure(sub, component, version)
						return
					}
					verifyPrismMigrationFailure(sub, dialect, component, version)
				})
				if !ok && dialect == store.SQLite {
					t.FailNow()
				}
			}
		}
		if sqlite != nil {
			if err := store.Migrate(context.Background(), sqlite.db); err != nil {
				t.Fatal(err)
			}
			assertUpgradeTables(t, sqlite.db, sqlite.delivered)
			assertUpgradeInventory(t, sqlite.db)
		}
	}
}

// SQLite commits each migration independently. Walk the upgrade in migration
// order so each case starts with its real committed prefix and its successful
// retry supplies that prefix to the next case.
type sqliteCandidateUpgrade struct {
	db        *sql.DB
	delivered map[string]upgradeTable
}

func newSQLiteCandidateUpgrade(t *testing.T, cleanup func(func())) *sqliteCandidateUpgrade {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(1)&_pragma=temp_store(MEMORY)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	cleanup(func() { db.Close() })
	populateDeliveredSQLite(t, db, nil)
	return &sqliteCandidateUpgrade{db: db, delivered: captureUpgradeTables(t, db, store.SQLite)}
}

func (u *sqliteCandidateUpgrade) verifyFailure(t *testing.T, component string, version int) {
	t.Helper()
	ctx := context.Background()
	ceiling := make(map[string]int)
	pastTarget := false
	for _, name := range store.ComponentOrder() {
		if name == component {
			ceiling[name] = version - 1
			pastTarget = true
		} else if pastTarget {
			ceiling[name] = 0
		}
	}
	step := store.WithMigrationCeiling(ctx, ceiling)
	if err := store.Migrate(step, u.db); err != nil {
		t.Fatalf("prepare migration prefix: %v", err)
	}
	before, err := store.AppliedMigrations(ctx, u.db)
	if err != nil {
		t.Fatal(err)
	}
	trigger := fmt.Sprintf(`CREATE TRIGGER reject_final_migration BEFORE INSERT ON schema_migrations WHEN NEW.component='%s' AND NEW.version=%d BEGIN SELECT RAISE(ABORT,'acceptance final-step failure'); END`, component, version)
	if _, err := u.db.ExecContext(ctx, trigger); err != nil {
		t.Fatal(err)
	}
	schema := sqliteCandidateSchema(t, u.db)
	ceiling[component] = version
	err = store.Migrate(step, u.db)
	if err == nil || !strings.Contains(err.Error(), "acceptance final-step failure") {
		t.Fatalf("injected failure: %v", err)
	}
	applied, err := store.AppliedMigrations(ctx, u.db)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(applied, before) || sqliteCandidateSchema(t, u.db) != schema {
		t.Fatal("failed step changed the migration ledger or schema")
	}
	assertUpgradeTables(t, u.db, u.delivered)
	if _, err := u.db.ExecContext(ctx, `DROP TRIGGER reject_final_migration`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(step, u.db); err != nil {
		t.Fatalf("step recovery: %v", err)
	}
	if got := maxMigration(t, u.db, component); got != version {
		t.Fatalf("recovered migration %s=%d want %d", component, got, version)
	}
	assertUpgradeTables(t, u.db, u.delivered)
}

func sqliteCandidateSchema(t *testing.T, db *sql.DB) string {
	t.Helper()
	var schema string
	if err := db.QueryRow(`SELECT group_concat(sql, char(10) ORDER BY name) FROM sqlite_schema`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func assertPrismCandidateArtifacts(t *testing.T, db *sql.DB) {
	t.Helper()
	assertUpgradeInventory(t, db)
	var generation, used int64
	if err := db.QueryRow(`SELECT generation FROM viewer_policy_epoch WHERE id=1`).Scan(&generation); err != nil || generation < 1 {
		t.Fatalf("policy singleton generation %d: %v", generation, err)
	}
	if err := db.QueryRow(`SELECT used FROM sessions_lazy_capacity WHERE id=1`).Scan(&used); err != nil || used < 0 {
		t.Fatalf("lazy capacity singleton %d: %v", used, err)
	}
	var collectionOrder string
	if err := db.QueryRow(`SELECT v FROM collections_meta WHERE k='tab_order'`).Scan(&collectionOrder); err != nil || collectionOrder != "existing" {
		t.Fatalf("default collection order %q: %v", collectionOrder, err)
	}
	for _, query := range []string{
		`SELECT generation FROM viewer_policy_epoch WHERE id=1`,
		`SELECT used FROM sessions_lazy_capacity WHERE id=1`,
		`SELECT viewer_id,used FROM sessions_lazy_viewer_capacity`,
		`SELECT session_id,installation_id,sequence,fingerprint FROM sessions_sample_receipts`,
		`SELECT namespace,digest,purpose FROM capability_claims`,
		`SELECT namespace,digest,purpose,source_hash,device FROM capability_tickets`,
		`SELECT policy_digest FROM availability_releases`,
		`SELECT policy_digest FROM availability_feed_items`,
		`SELECT last_new_at FROM availability_feeds`,
		`SELECT feed_hits FROM newznab_budget`,
		`SELECT endpoint FROM newznab_api_limits`,
		`SELECT at,kind,background,count FROM newznab_request_usage`,
		`SELECT user_id,spec_id FROM collections_console_favorites`,
		`SELECT app_position FROM collections_specs`,
		`SELECT binding_generation, binding_pending, scan_epoch FROM local_roots`,
		`SELECT root_id, node_id, scan_epoch FROM local_node_roots`,
		`SELECT match_evidence, catalogue_pending FROM local_files`,
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("candidate artifact %s: %v", query, err)
		}
		rows.Close()
	}
	dialect := store.DialectOf(db)
	for _, table := range []string{"frontend_image_grants", "frontend_tickets", "handle_reservations", "experience_receipt_actions"} {
		if upgradeTableExists(t, db, dialect, table) {
			t.Errorf("retired table %s remains", table)
		}
	}
	for table := range upgradeDroppedTables {
		if upgradeTableExists(t, db, dialect, table) {
			t.Errorf("retired table %s remains", table)
		}
	}
}
