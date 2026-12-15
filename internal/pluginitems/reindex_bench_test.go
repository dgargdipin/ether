package pluginitems

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func BenchmarkSQLiteReindex(b *testing.B) {
	for _, picked := range []int{0, 20, 200} {
		b.Run(fmt.Sprint(picked), func(b *testing.B) {
			db := store.OpenTest(b)
			if store.DialectOf(db) != store.SQLite {
				b.Skip("SQLite FTS5")
			}
			ctx := b.Context()
			s, err := New(ctx, db, Options{IsLeader: func() bool { return false }})
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			decl := restoreTestDecl()
			const plugin = "sample.books"
			if _, err = s.UpsertKind(ctx, plugin, 91, decl, false); err != nil {
				b.Fatal(err)
			}
			items := make([]core.KindItem, upsertChunkSize)
			refs := make([]core.ItemRef, len(items))
			for i := range items {
				id := fmt.Sprintf("clip-%07d", i)
				items[i] = core.KindItem{ID: id, Level: "book", Title: fmt.Sprintf("Harbor Clip %07d", i), Playable: true}
				refs[i] = core.NewItemRef(plugin, "book", id)
			}
			if _, err = s.UpsertItems(ctx, plugin, "book", items); err != nil {
				b.Fatal(err)
			}
			if picked > 0 {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					b.Fatal(err)
				}
				defer tx.Rollback()
				if err = s.ReplaceCollectionItemsTx(ctx, tx, 41, refs[:picked]); err != nil {
					b.Fatal(err)
				}
				if err = tx.Commit(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				if _, err := db.ExecContext(ctx, "DELETE FROM plugin_item_fts"); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				n, _, _, wrote, err := s.reindexKindOneChunkLocked(ctx, false, true, plugin, "book", 91, decl, "")
				if err != nil || !wrote || n != len(items) {
					b.Fatalf("reindex %d: %v, wrote %v", n, err, wrote)
				}
			}
			var count int
			if err := db.QueryRow("SELECT COUNT(*) FROM plugin_item_fts WHERE plugin_item_fts MATCH 'harbor'").Scan(&count); err != nil || count != len(items) {
				b.Fatalf("search %d: %v", count, err)
			}
			if err := db.QueryRow("SELECT COUNT(*) FROM plugin_collection_terms WHERE collection_id=41 AND term='=harbor'").Scan(&count); err != nil || count != picked {
				b.Fatalf("postings %d: %v", count, err)
			}
		})
	}
}
