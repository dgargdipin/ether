package app

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/perfharness"
)

func TestRouteSweepHouseholdFixture(t *testing.T) {
	small, large := routeSweepScales("quick")
	for _, tt := range []struct {
		name         string
		scale        perfharness.Scale
		ownerHistory int
		totalHistory int
	}{
		{"1x", small, 2, 6},
		{"10x", large, 20, 60},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)

			// Use a small history and the real household size at both scales.
			// The schema only needs the columns read by the validator.
			scale := tt.scale
			scale.HistoryPerViewer = 2
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE TABLE auth_users(id INTEGER PRIMARY KEY, is_owner INTEGER, restricted INTEGER);
				CREATE TABLE state_playlists(user_id INTEGER);
				CREATE TABLE state_history(user_id INTEGER);
				CREATE TABLE state_watch(user_id INTEGER, view_offset_ns INTEGER);
				WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<30)
					INSERT INTO auth_users SELECT i,i=1,i=3 FROM n;
				INSERT INTO state_playlists SELECT id FROM auth_users
					CROSS JOIN (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3) AS lists;
				WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<48)
					INSERT INTO state_watch SELECT 1,1 FROM n;`)
			exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
				INSERT INTO state_history SELECT CASE WHEN i<=? THEN 1 ELSE 2+(i-?-1)%29 END FROM n`,
				tt.totalHistory, tt.ownerHistory, tt.ownerHistory)
			if scale.Viewers != 29 {
				t.Fatalf("seeded viewer count: got %d non-owners, want 29", scale.Viewers)
			}
			if err := checkRouteSweepHousehold(ctx, db, scale); err != nil {
				t.Fatal(err)
			}

			// Preserve aggregate counts while breaking the per-viewer shape.
			exec(`UPDATE state_playlists SET user_id=3 WHERE rowid=(SELECT MIN(rowid) FROM state_playlists WHERE user_id=2)`)
			if err := checkRouteSweepHousehold(ctx, db, scale); err == nil || !strings.Contains(err.Error(), "playlists") {
				t.Fatalf("redistributed playlist: got %v, want a playlist count error", err)
			}
			exec(`UPDATE state_playlists SET user_id=2 WHERE rowid=(SELECT MIN(rowid) FROM state_playlists WHERE user_id=3)`)
			exec(`UPDATE state_history SET user_id=1 WHERE rowid=(SELECT MIN(rowid) FROM state_history WHERE user_id=2)`)
			if err := checkRouteSweepHousehold(ctx, db, scale); err == nil || !strings.Contains(err.Error(), "watch history") {
				t.Fatalf("redistributed history: got %v, want a watch history count error", err)
			}
		})
	}
}
