package localmix

import (
	"os"
	"testing"

	_ "github.com/braedonsaunders/ether/internal/catalog"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresMixedMembershipBatch(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires a PostgreSQL test database")
	}
	db := store.OpenTest(t)
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	checkInt := func(want int, query string, args ...any) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, query, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("got %d, want %d, error %v for %s %v", got, want, err, query, args)
		}
	}
	checkRanks := func(library, want int) {
		t.Helper()
		checkInt(want*2, `SELECT COUNT(*) FROM local_personal_rank_rows WHERE library_id=? AND kind=3 AND ranked=1`, library)
		checkInt(want*2, `SELECT COALESCE(SUM(total),0) FROM local_personal_rank_counts WHERE library_id=? AND kind=3 AND prefix=''`, library)
		// A large batch can fill multiple children in a single split.
		checkInt(0, `SELECT COUNT(*) FROM local_personal_rank_counts p
			WHERE p.library_id=? AND p.kind=3 AND (
				(p.split=0 AND p.total>128) OR
				(p.split=1 AND p.total<>COALESCE((
					SELECT SUM(c.total) FROM local_personal_rank_counts c
					WHERE c.library_id=p.library_id AND c.scope=p.scope AND c.kind=p.kind
						AND c.coverage=p.coverage AND c.ordering=p.ordering AND c.parent=p.prefix
				),0))
			)`, library)
	}

	exec(`INSERT INTO local_roots(id,library_id,path,created_at,updated_at)
		VALUES (1,10,'/first',0,0),(2,11,'/second',0,0)`)
	exec(`INSERT INTO local_files(id,root_id,relpath,match_state,title_key,created_at,updated_at)
		VALUES (1,1,'movie','matched',1,20,0),(2,2,'movie','matched',1,70,0)`)
	exec(`INSERT INTO catalog_titles(key,type,title,adult)
		SELECT key,'movie',CASE WHEN key<=300 THEN 'Shared name A' ELSE 'Shared name B' END,
			CASE WHEN key=601 THEN 1 ELSE 0 END FROM generate_series(1,601) key`)

	const addMembers = `INSERT INTO libraries_catalogue_members(source_id,key)
		SELECT 'local:10',key FROM catalog_titles ON CONFLICT DO NOTHING`
	exec(addMembers)
	exec(addMembers)
	checkRanks(10, 600)
	checkInt(20, `SELECT local_added_at FROM libraries_catalogue_members WHERE source_id='local:10' AND key=1`)

	exec(`UPDATE libraries_catalogue_members
		SET source_id=CASE WHEN key<=300 THEN 'local:11' ELSE 'external' END WHERE source_id='local:10'`)
	checkRanks(10, 0)
	checkRanks(11, 300)
	checkInt(70, `SELECT local_added_at FROM libraries_catalogue_members WHERE source_id='local:11' AND key=1`)

	exec(`DELETE FROM libraries_catalogue_members WHERE source_id='local:11'`)
	checkRanks(11, 0)
	checkInt(0, `SELECT COUNT(*) FROM local_personal_rank_counts WHERE kind=3 AND library_id IN (10,11)`)
}
