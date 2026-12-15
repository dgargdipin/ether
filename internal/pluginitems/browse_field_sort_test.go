package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestBrowseIndexedFieldSort(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestService(t, Options{DisableWriteChunkBudget: true})
	const pluginID, libID = "test.numeric-sort", 83
	decl := sampleBookDecl()
	decl.Levels[1].Parent = "series"
	decl.Fields = append(decl.Fields,
		plugins.KindField{Key: "performerCount", Type: "int", Indexed: true},
		plugins.KindField{Key: "desc", Type: "float", Indexed: true})
	decl.Browse.Sorts = append(decl.Browse.Sorts, "field:performerCount", "field:desc", "field:format", "field:duration")
	if _, err := s.UpsertKind(ctx, pluginID, libID, decl, false); err != nil {
		t.Fatal(err)
	}
	items := []core.KindItem{{ID: "parent", Title: "Parent", Level: "series"}}
	for i, id := range []string{"a", "b", "c", "d", "m", "n", "o"} {
		it := core.KindItem{ID: id, Title: "Missing", Level: "book", ParentID: "parent", Playable: true}
		if i < 4 {
			num := []string{"0", "-2", "0", "9007199254740993"}[i]
			real := []string{"1.25", "-0.5", "1.25", "2.5"}[i]
			it.Fields = map[string]json.RawMessage{"performerCount": json.RawMessage(num), "desc": json.RawMessage(real)}
		}
		if id == "o" {
			it.Title = "Earlier missing"
		}
		if it.Fields == nil {
			it.Fields = make(map[string]json.RawMessage)
		}
		if id == "a" || id == "m" {
			it.Fields["format"] = rawJSON(t, "pdf")
		}
		items = append(items, it)
	}
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, items); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sort   string
		desc   bool
		parent bool
		empty  map[string]bool
		facets map[string][]string
		want   string
	}{
		{sort: "field:performerCount:asc", desc: true, want: "b a c d o m n"},
		{sort: "field:performerCount", desc: true, parent: true, want: "d c a b o m n"},
		{sort: "field:desc", want: "b a c d o m n"},
		{sort: "field:desc:DESC", want: "d c a b o m n"},
		{sort: "field:performerCount", empty: map[string]bool{"performerCount": false}, want: "b a c d"},
		{sort: "field:performerCount", empty: map[string]bool{"performerCount": true}, want: "o m n"},
		{sort: "field:performerCount", facets: map[string][]string{"format": {"pdf"}}, want: "a m"},
		{sort: "field:performerCount", facets: map[string][]string{"performerCount": {"0..0"}}, want: "a c"},
	} {
		t.Run(fmt.Sprintf("%s/%v/%v/%v", tc.sort, tc.desc, tc.empty, tc.facets), func(t *testing.T) {
			want := strings.Fields(tc.want)
			jump := BrowseQuery{LibraryID: libID, Level: "book", Sort: tc.sort, Desc: tc.desc, Empty: tc.empty, Facets: tc.facets, Limit: 2}
			if tc.parent {
				jump.ParentRef = core.NewItemRef(pluginID, decl.Key, "parent")
			}
			for offset := 1; offset <= len(want)+1; offset++ {
				cursor, skipped, ok, err := s.SkipBrowse(ctx, jump, offset)
				if err != nil || !ok || skipped != min(offset, len(want)) {
					t.Fatalf("offset %d: skip = %d, ok = %t, err = %v", offset, skipped, ok, err)
				}
				if offset >= len(want) {
					if cursor != "" {
						t.Fatalf("offset %d: unexpected cursor at end", offset)
					}
					continue
				}
				q := jump
				q.Cursor = cursor
				page, err := s.Browse(ctx, q)
				if got := browseSkipIDs(page.Items); err != nil || !slices.Equal(got, want[offset:min(offset+2, len(want))]) {
					t.Fatalf("offset %d: page = %v, err = %v, want %v", offset, got, err, want[offset:min(offset+2, len(want))])
				}
			}
			for _, limit := range []int{1, 2, 3, 8} {
				q := BrowseQuery{LibraryID: libID, Level: "book", Sort: tc.sort, Desc: tc.desc, Empty: tc.empty, Facets: tc.facets, Limit: limit}
				if tc.parent {
					q.ParentRef = core.NewItemRef(pluginID, decl.Key, "parent")
				}
				var got []string
				for page := 0; page <= len(want); page++ {
					p, err := s.Browse(ctx, q)
					if err != nil {
						t.Fatal(err)
					}
					if !p.TotalExact || p.Total != len(want) {
						t.Fatalf("total=%d exact=%v, want %d", p.Total, p.TotalExact, len(want))
					}
					for _, item := range p.Items {
						got = append(got, item.ID)
					}
					q.Cursor = p.NextCursor
					if q.Cursor == "" {
						break
					}
				}
				if q.Cursor != "" || !slices.Equal(got, want) {
					t.Fatalf("limit %d: got %v, want %v", limit, got, want)
				}
			}
		})
	}
	for _, sort := range []string{"field:", "field:performercount", "field:unknown", "field:pages", "field:format", "field:duration"} {
		_, err := s.Browse(ctx, BrowseQuery{LibraryID: libID, Sort: sort})
		if !errors.Is(err, ErrInvalidBrowseField) {
			t.Errorf("sort %q: err=%v, want invalid browse field", sort, err)
		}
	}
	first, err := s.Browse(ctx, BrowseQuery{LibraryID: libID, Level: "book", Sort: "field:desc", Limit: 1})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("expected float cursor, got %v, %v", first, err)
	}
	_, err = s.Browse(ctx, BrowseQuery{LibraryID: libID, Level: "book", Sort: "field:performerCount", Cursor: first.NextCursor})
	if !errors.Is(err, errInvalidPageCursor) {
		t.Fatalf("used another field's cursor: %v", err)
	}
}

func TestBrowseIndexedFieldSortPlan(t *testing.T) {
	ctx := context.Background()
	count := 50_000
	million := os.Getenv("ETHER_TEST_MILLION_FIELD_SORT") == "1"
	if million {
		count = 1_000_000
	}
	fileBacked := million && os.Getenv(store.TestPostgresEnv) == ""
	var s *Service
	var db *sql.DB
	if fileBacked {
		// The deserialized in-memory fixture has a maximum size. Use a fresh
		// SQLite file for the million-row version of this test.
		var err error
		db, err = store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		s, err = New(ctx, db, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
	} else {
		s, db = openTestService(t, Options{})
	}
	isPG := store.DialectOf(db) == store.Postgres
	const libID = 84
	decl := sampleBookDecl()
	decl.Fields = append(decl.Fields, plugins.KindField{Key: "score", Type: "float", Indexed: true})
	decl.Browse.Sorts = []string{"field:pages", "field:score"}
	if _, err := s.UpsertKind(ctx, "test.scale", libID, decl, false); err != nil {
		t.Fatal(err)
	}
	// Half the rows share the same value. An offset or a value-only seek
	// would revisit a large prefix of that bucket on each deep page.
	batchSize := count
	if fileBacked {
		batchSize = 10_000
	}
	// The SQLite fixture loads large batches to exercise browse indexes.
	// Numeric facet projections are separate from the queries it measures.
	var restoreSQLiteTrigger string
	if !isPG {
		if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='plugin_facet_number_field_insert'`).Scan(&restoreSQLiteTrigger); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DROP TRIGGER plugin_facet_number_field_insert`); err != nil {
			t.Fatal(err)
		}
	}
	for start := 1; start <= count; start += batchSize {
		end := min(start+batchSize-1, count)
		lo, hi := fmt.Sprintf("pk:test.scale:book:%07d", start), fmt.Sprintf("pk:test.scale:book:%07d", end)
		for _, seed := range []struct {
			sql  string
			args []any
		}{
			{`WITH RECURSIVE nums(n) AS (SELECT CAST(? AS INTEGER) UNION ALL SELECT n+1 FROM nums WHERE n < ?)
		INSERT INTO plugin_items (item_ref, seq, plugin_id, kind_key, library_id, external_id, level, title, sort_title, added_at, updated_at, seen_at, presence_counted)
		SELECT 'pk:test.scale:book:' || substr('0000000' || CAST(n AS TEXT), length(CAST(n AS TEXT))+1),
			n, 'test.scale', 'book', 84, substr('0000000' || CAST(n AS TEXT), length(CAST(n AS TEXT))+1), 'book', 'Book', 'book', 1, 1, 1, 1 FROM nums`, []any{start, end}},
			{`INSERT INTO plugin_item_fields (item_ref, field, v_int) SELECT item_ref, 'pages', CASE WHEN seq <= ? THEN 1 ELSE 2 END FROM plugin_items WHERE item_ref BETWEEN ? AND ?`, []any{count / 2, lo, hi}},
			{`INSERT INTO plugin_item_fields (item_ref, field, v_real) SELECT item_ref, 'score', CASE WHEN seq <= ? THEN 1.5 ELSE 2.5 END FROM plugin_items WHERE item_ref BETWEEN ? AND ?`, []any{count / 2, lo, hi}},
		} {
			if _, err := db.ExecContext(ctx, seed.sql, seed.args...); err != nil {
				t.Fatal(err)
			}
		}
		if fileBacked {
			if _, err := store.TruncateWAL(ctx, db, time.Second); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !isPG {
		if _, err := db.ExecContext(ctx, restoreSQLiteTrigger); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO plugin_item_field_presence (library_id, level, is_root, field, n, text_n) VALUES (84, 'book', 1, '', ?, 0), (84, 'book', 1, 'pages', ?, 0), (84, 'book', 1, 'score', ?, 0)`, count, count, count); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`ANALYZE plugin_items`, `ANALYZE plugin_item_fields`} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, sort := range decl.Browse.Sorts {
		for _, desc := range []bool{false, true} {
			t.Run(sort+"/"+strconv.FormatBool(desc), func(t *testing.T) {
				field, err := s.resolveIndexedBrowseSort(ctx, libID, sort)
				if err != nil {
					t.Fatal(err)
				}
				n, delta := count/2-100, 1
				if desc {
					n, delta = count/4, -1
				}
				cursor := browseCursor{Sort: sort, ItemRef: fmt.Sprintf("pk:test.scale:book:%07d", n), Desc: desc, IntVal: 1, FloatVal: 1.5}
				q := BrowseQuery{
					LibraryID: libID, Sort: sort, Desc: desc, NoTotal: true, Cursor: encodeBrowseCursor(cursor), Limit: 12,
					Facets: map[string][]string{"pages": {"1..1"}},
				}
				plan, err := s.buildBrowsePlan(ctx, q, "", "", sort, "field", desc, false, q.Limit, browseTallyInfo{})
				if err != nil {
					t.Fatal(err)
				}
				query, args := fieldSortPageSQL(isPG, plan, field, cursor, "", false, desc, q.Limit+1)
				var explain string
				if isPG {
					rows, err := db.QueryContext(ctx, "EXPLAIN (ANALYZE, COSTS OFF) "+query, args...)
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					for rows.Next() {
						var line string
						if err := rows.Scan(&line); err != nil {
							t.Fatal(err)
						}
						explain += line + "\n"
					}
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					if strings.Contains(explain, "Seq Scan") || strings.Contains(explain, "Sort") || !strings.Contains(explain, "Index Cond:") || !strings.Contains(explain, "ROW("+field.column+", item_ref)") {
						t.Fatalf("expected an ordered tuple seek:\n%s", explain)
					}
				} else {
					explain = explainSQLitePlan(t, ctx, db, query, args...)
					if strings.Contains(explain, "SCAN") || strings.Contains(explain, "TEMP B-TREE") || !strings.Contains(explain, "("+field.column+",item_ref)") {
						t.Fatalf("expected an ordered tuple seek:\n%s", explain)
					}
				}
				if !strings.Contains(explain, field.index) {
					t.Fatalf("expected %s:\n%s", field.index, explain)
				}
				p, err := s.Browse(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				if len(p.Items) != q.Limit || p.NextCursor == "" {
					t.Fatalf("page length=%d cursor=%q", len(p.Items), p.NextCursor)
				}
				for i, it := range p.Items {
					if want := fmt.Sprintf("%07d", n+(i+1)*delta); it.ID != want {
						t.Fatalf("item %d is %q, want %q", i, it.ID, want)
					}
				}
			})
		}
	}
}
