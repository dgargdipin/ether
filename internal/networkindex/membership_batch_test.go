package networkindex

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteSavedKeywordStagingSeeks(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite-cached", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	const catalogSchema = `
CREATE TABLE catalog_keywords (key INTEGER NOT NULL, keyword TEXT NOT NULL, PRIMARY KEY(key,keyword));
CREATE INDEX catalog_keywords_console_lower ON catalog_keywords(LOWER(keyword),key);
`
	if _, err := db.ExecContext(ctx, catalogSchema+schema+keywordSchema(store.SQLite)+membershipBatchSchema+sqliteKeywordFoldSchema()); err != nil {
		t.Fatal(err)
	}

	restrict, args := sqliteProjectionScope("arr:test")
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+sqliteKeys+sqliteStageSavedKeywords+restrict, append([]any{"[1,2]"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, detail := range plan {
		if strings.Contains(detail, "catalog_keywords_console_lower") && !strings.HasPrefix(detail, "SEARCH k ") {
			t.Fatalf("unexpected keyword index scan:\n%s", strings.Join(plan, "\n"))
		}
	}
	for _, constraint := range []string{"(<expr>=?)", "(<expr>=? AND key=?)"} {
		if !slices.ContainsFunc(plan, func(detail string) bool {
			return strings.HasPrefix(detail, "SEARCH k ") && strings.Contains(detail, "catalog_keywords_console_lower "+constraint)
		}) {
			t.Fatalf("missing keyword index seek %s:\n%s", constraint, strings.Join(plan, "\n"))
		}
	}
}
