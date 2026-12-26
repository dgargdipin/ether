package resolver

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Upgrading from v0.4.2-beta.2 binds every saved release of a title to its
// playable item in one statement.
func TestUpgradeBindsEveryReleaseOfATitle(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"vault": 10, "resolver": 22}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for i := 1; i <= 2; i++ {
		key, id := fmt.Sprintf("%064x", i), fmt.Sprintf("rel-%d", i)
		if _, err := db.ExecContext(ctx,
			`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
			 VALUES(?,?,?,'movie',0,2024,0,0,1024,0,'',0,10,1,'','idx',?,?,0,'','{}')`,
			key, vault.KindTorrent, id, i, i); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('idx',?,?)`, id, key); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO resolver_history(id,resolved_at,rating_key,title_name,release_id) VALUES(?,1,77,'Movie',?)`, i, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var title string
	var rows, releases, lastUsed int64
	if err := db.QueryRowContext(ctx, `SELECT count(*),MIN(title_key),MIN(releases),MIN(last_used) FROM vault_library_counts`).
		Scan(&rows, &title, &releases, &lastUsed); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || title != "playable:77" || releases != 2 || lastUsed != 2 {
		t.Fatalf("counts = %d rows, %q with %d releases last used at %d; want one playable:77 row with 2 at 2", rows, title, releases, lastUsed)
	}
}
