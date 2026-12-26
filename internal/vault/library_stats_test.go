package vault

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// One statement can take every release of a title at once: quota eviction,
// retry expiry and title rebinding all do.
func TestLibraryStatsFollowWholeTitleStatements(t *testing.T) {
	for _, tc := range []struct{ name, query string }{
		{"rebind", `UPDATE vault_releases SET library_catalog_key=77,library_name='Moved' WHERE title_key='moving'`},
		{"partial rebind", `UPDATE vault_releases SET library_catalog_key=77 WHERE title_key='moving' AND last_used<102`},
		{"evict", `UPDATE vault_releases SET dead=2 WHERE title_key='moving'`},
		{"revive", `UPDATE vault_releases SET dead=0 WHERE title_key='retired'`},
		{"delete", `DELETE FROM vault_releases WHERE title_key='moving'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			for i, title := range []string{"moving", "moving", "moving", "staying", "retired", "retired"} {
				dead := 0
				if title == "retired" {
					dead = 2
				}
				if _, err := db.ExecContext(t.Context(),
					`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info,dead)
					 VALUES(?,?,?,?,0,2024,0,0,1024,1,'',0,10,1,'','idx',?,?,0,'','{}',?)`,
					fmt.Sprintf("%064x", i+1), KindTorrent, title, title, 100+i, 100+i, dead); err != nil {
					t.Fatal(err)
				}
			}
			checkLibraryStats(t, db)
			if _, err := db.ExecContext(t.Context(), tc.query); err != nil {
				t.Fatal(err)
			}
			checkLibraryStats(t, db)
		})
	}
}

// checkLibraryStats compares the maintained totals with a fresh count.
func checkLibraryStats(t *testing.T, db *sql.DB) {
	t.Helper()
	dump := func(query string) (out []string) {
		t.Helper()
		rows, err := db.QueryContext(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var title, latest string
			var releases, lastUsed int64
			if err := rows.Scan(&title, &releases, &lastUsed, &latest); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(title, releases, lastUsed, latest))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	got := dump(`SELECT title_key,releases,last_used,latest_release FROM vault_library_counts ORDER BY latest_release`)
	// last_used and key rise together in this fixture.
	want := dump(`SELECT ` + libraryTitleKey + `,count(*),max(last_used),max(key) FROM vault_releases WHERE dead=0 GROUP BY 1 ORDER BY 4`)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("title counts = %v, want %v", got, want)
	}
	var titles, releases, bytes, live, liveBytes int64
	if err := db.QueryRowContext(t.Context(), `SELECT titles,releases,bytes,
 (SELECT count(*) FROM vault_releases WHERE dead=0),
 (SELECT COALESCE(sum(len),0) FROM vault_releases WHERE dead=0)
 FROM vault_library_stats WHERE id=1`).Scan(&titles, &releases, &bytes, &live, &liveBytes); err != nil {
		t.Fatal(err)
	}
	if titles != int64(len(want)) || releases != live || bytes != liveBytes {
		t.Errorf("totals = %d titles, %d releases, %d bytes; want %d, %d, %d", titles, releases, bytes, len(want), live, liveBytes)
	}
}
