package resolver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestReconsiderRangedPackRejections(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM schema_migrations WHERE component='resolver' AND version=15`)

	const pack = "Show.S01E01-06.1080p"
	allocated, _ := core.AllocatedKey(core.KindEpisode, 1)
	cases := []struct {
		id        string
		key       core.RatingKey
		name      string
		available int
		manual    bool
		wantRetry bool
	}{
		{"pack", core.EpisodeKey(1, 1, 3), pack, 0, false, true},
		{"allocated", allocated, pack, 1, false, true},
		{"blocked", core.EpisodeKey(1, 1, 4), pack, 0, true, false},
		{"single", core.EpisodeKey(1, 1, 5), "Show.S01E05", 0, false, false},
		{"movie", core.MovieKey(1), pack, 0, false, false},
	}
	for _, tc := range cases {
		raw, err := json.Marshal(core.Release{ID: tc.id, Name: tc.name})
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO resolver_rejected(rating_key,release_id,release_json) VALUES (?,?,?)`, tc.key, tc.id, string(raw))
		exec(`INSERT INTO resolver_availability(rating_key,available,checked_at,expires_at) VALUES (?,?,0,1)`, tc.key, tc.available)
		if tc.manual {
			exec(`INSERT INTO resolver_bad(release_id,created_at,manual) VALUES (?,0,1)`, tc.id)
		}
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		var rejected, availability int
		err := db.QueryRowContext(ctx, `SELECT
(SELECT COUNT(*) FROM resolver_rejected WHERE rating_key=? AND release_id=?),
(SELECT COUNT(*) FROM resolver_availability WHERE rating_key=?)`, tc.key, tc.id, tc.key).Scan(&rejected, &availability)
		if err != nil {
			t.Fatal(err)
		}
		if want := store.BoolInt(!tc.wantRetry); rejected != want {
			t.Errorf("%s rejection rows = %d, want %d", tc.id, rejected, want)
		}
		if want := store.BoolInt(!tc.wantRetry || tc.available == 1); availability != want {
			t.Errorf("%s availability rows = %d, want %d", tc.id, availability, want)
		}
	}
}
