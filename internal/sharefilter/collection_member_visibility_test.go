package sharefilter

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteCollectionMemberVisibilityReusesRejectedTitles(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "collection-visibility.db")
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	_, err = writer.ExecContext(ctx, `
		CREATE TABLE collections_specs (id INTEGER PRIMARY KEY, owner_user_id INTEGER, builtin INTEGER, spec_json TEXT);
		CREATE TABLE collections_members (spec_id INTEGER, pos INTEGER, key INTEGER, shared INTEGER, PRIMARY KEY(spec_id,pos));
		CREATE INDEX collections_members_title ON collections_members(key);
		CREATE INDEX collections_members_profile_lookup ON collections_members(spec_id,key,shared);
		CREATE TABLE catalog_titles (key INTEGER PRIMARY KEY, show_key INTEGER, collection_name TEXT);
		CREATE TABLE catalog_owner_tags (key BIGINT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY(key,tag));
		CREATE INDEX catalog_owner_tags_value ON catalog_owner_tags(tag,key);
		WITH RECURSIVE specs(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM specs WHERE id<64)
		INSERT INTO collections_specs SELECT id,0,0,'{"name":"Other"}' FROM specs;
		WITH RECURSIVE keys(key) AS (SELECT 1 UNION ALL SELECT key+1 FROM keys WHERE key<16)
		INSERT INTO catalog_titles SELECT key,0,'Other' FROM keys;
		INSERT INTO collections_members SELECT s.id,t.key,t.key,1 FROM collections_specs s CROSS JOIN catalog_titles t;
		INSERT INTO catalog_titles VALUES (17,0,'Family');
		INSERT INTO collections_members VALUES (1,17,17,1);
	`)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := store.OpenSQLitePlanReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	const requested = "SELECT id FROM collections_specs"
	predicate, args := CollectionLabelProbeSQL(store.SQLite, "t.collection_name", "COALESCE(NULLIF(t.show_key,0),t.key)",
		[]string{"family"}, false, "t.key", "t.show_key")
	batched, batchedArgs := SQLiteCollectionMemberVisibilityCTEs(requested, predicate, nil, args)
	batched += " SELECT COUNT(*) FROM collection_visibility WHERE present"
	memberFirst := `WITH requested(spec_id) AS (` + requested + `)
		SELECT COUNT(*) FROM requested r WHERE EXISTS (
			SELECT 1 FROM collections_members cm CROSS JOIN catalog_titles t
			WHERE cm.spec_id=r.spec_id AND cm.shared=1 AND t.key=cm.key AND ` + predicate + `
			LIMIT 1 OFFSET 0
		)`
	read := func(query string, args []any) int64 {
		t.Helper()
		var visible int
		if err := reader.QueryRowContext(ctx, query, args...).Scan(&visible); err != nil || visible != 1 {
			t.Fatalf("visible collections = %d, want 1: %v", visible, err)
		}
		steps, err := store.SQLiteStatementSteps(ctx, reader, query, args)
		if err != nil || steps <= 0 {
			t.Fatalf("measuring collection visibility: %d steps, %v", steps, err)
		}
		return steps
	}
	repeated, batchedSteps := read(memberFirst, args), read(batched, batchedArgs)
	if batchedSteps >= repeated {
		t.Fatalf("overlapping collections took %d batched steps and %d member-first steps", batchedSteps, repeated)
	}
}
