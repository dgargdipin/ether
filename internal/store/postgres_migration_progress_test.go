package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

func TestPostgresMigrationProgressOnRestart(t *testing.T) {
	pgURL(t)
	db := OpenTest(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS schema_migration_progress`); err != nil {
		t.Fatal(err)
	}

	const component = "storetest_progress"
	interrupted := errors.New("interrupt after the saved chunk")
	stop := true
	regMu.Lock()
	saved := migrations
	migrations = append(append([]migration(nil), saved...), migration{
		component: component,
		version:   1,
		pgChunk: func(_ context.Context, _ *sql.Tx, cursor string) (string, bool, error) {
			if stop && cursor == "" {
				return "first", false, nil
			}
			if cursor != "first" {
				return "", false, fmt.Errorf("unexpected cursor %q", cursor)
			}
			if stop {
				return "", false, interrupted
			}
			return "", true, nil
		},
	})
	regMu.Unlock()
	t.Cleanup(func() {
		regMu.Lock()
		migrations = saved
		regMu.Unlock()
	})

	if err := Migrate(ctx, db); !errors.Is(err, interrupted) {
		t.Fatalf("first migration did not create the table and reach the second chunk: %v", err)
	}
	stop = false
	for _, start := range []string{"resume", "unchanged"} {
		t.Run(start, func(t *testing.T) {
			ctx, stats := WithQueryStats(t.Context())
			stats.TrackAllStatements()
			if err := Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			for _, statement := range stats.Statements() {
				if statement.SQL == createMigrationProgress {
					t.Fatalf("issued CREATE for the existing progress table: %s", statement.SQL)
				}
			}
		})
	}
	var recorded, cursorLeft bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=1),
		EXISTS(SELECT 1 FROM schema_migration_progress WHERE component=? AND version=1)`,
		component, component).Scan(&recorded, &cursorLeft); err != nil || !recorded || cursorLeft {
		t.Fatalf("resumed migration recorded=%v, cursor left=%v: %v", recorded, cursorLeft, err)
	}
}
