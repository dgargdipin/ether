package state

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func BenchmarkContinueSeriesHistory(b *testing.B) {
	for _, tc := range []struct{ rows, shows int }{{20, 5}, {10000, 1}, {10000, 300}, {10000, 10000}} {
		b.Run(fmt.Sprintf("%drows_%dshows", tc.rows, tc.shows), func(b *testing.B) {
			db, err := store.OpenMemory(b.Context())
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			s := New(db, Options{})
			tx, err := db.Begin()
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Rollback()
			stmt, err := tx.Prepare("INSERT INTO state_history(user_id,rating_key,viewed_at,completed) VALUES(1,?,?,1)")
			if err != nil {
				b.Fatal(err)
			}
			defer stmt.Close()
			for i := 0; i < tc.rows; i++ {
				key := core.EpisodeKey(int64(1+i%tc.shows), 1, 1+(i/tc.shows)%24)
				if _, err := stmt.Exec(int64(key), int64(i/3)); err != nil {
					b.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				rows, err := s.ContinueSeriesHistory(b.Context(), 1, 50)
				if err != nil || len(rows) != min(tc.shows, 50) {
					b.Fatalf("got %d entries: %v", len(rows), err)
				}
			}
		})
	}
}
