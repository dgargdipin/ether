package catalog

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A studio filter read through the vocabulary returns exactly the titles a
// studio of which matches the value, for every operator, through studio
// writes, case differences, accents, short values and LIKE metacharacters.
func TestStudioFiltersMatchTheirNames(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	names := []string{"Universal Pictures", "universal", "Focus Features", "Studio Ghibli", "Ghibli 100%", "Éclair Films", "A_B Co", "BBC", ""}
	studios := map[core.RatingKey][]string{}
	for i := int64(1); i <= 60; i++ {
		key := core.MovieKey(i)
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,detail) VALUES(?,?,?,?,?,1,1)`, int64(key), "movie", fmt.Sprint("t", i), fmt.Sprint("t", i), time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
		for j, n := range names {
			if (int(i)+j)%4 == 0 {
				exec(`INSERT INTO catalog_studios(key,studio) VALUES(?,?)`, int64(key), n)
				studios[key] = append(studios[key], n)
			}
		}
	}
	// Writes the vocabulary follows: a rename, a removal, a new name.
	exec(`UPDATE catalog_studios SET studio='Focus Pictures' WHERE studio='Focus Features' AND key=?`, int64(core.MovieKey(1)))
	exec(`DELETE FROM catalog_studios WHERE studio='BBC'`)
	exec(`INSERT INTO catalog_studios(key,studio) VALUES(?,?)`, int64(core.MovieKey(2)), "Pixar")
	studios = map[core.RatingKey][]string{}
	rows, err := db.QueryContext(ctx, `SELECT key, studio FROM catalog_studios`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k int64
		var n string
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatal(err)
		}
		studios[core.RatingKey(k)] = append(studios[core.RatingKey(k)], n)
	}
	rows.Close()
	// The exact single-name filter must exercise the tally count.
	pixar := core.Filter{Type: core.TypeMovie, StudioFilters: []core.StringFilter{{Op: "==", Value: "pixar"}}}
	where, args, err := c.browseWhere(ctx, pixar)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok, err := c.tallyTotal(ctx, pixar, where, args); err != nil || !ok || n != 1 {
		t.Fatalf("Pixar tally: total=%d used=%v err=%v", n, ok, err)
	}

	match := map[string]func(name, v string) bool{
		"=":  func(n, v string) bool { return strings.Contains(strings.ToLower(n), v) },
		"==": func(n, v string) bool { return strings.ToLower(n) == v },
		"<=": func(n, v string) bool { return strings.HasPrefix(strings.ToLower(n), v) },
		">=": func(n, v string) bool { return strings.HasSuffix(strings.ToLower(n), v) },
	}
	for _, v := range []string{"universal", "Universal Pictures", "ghibli", "100%", "a_b", "éclair", "Éclair", "bb", "pic", "focus pictures", "pixar", "zz"} {
		for op, ok := range match {
			page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, StudioFilters: []core.StringFilter{{Op: op, Value: v}}}, Sort: core.SortTitle, Limit: 500})
			if err != nil {
				t.Fatal(err)
			}
			var got, want []int64
			for _, it := range page.Items {
				got = append(got, int64(it.Key))
			}
			for k, ns := range studios {
				if slices.ContainsFunc(ns, func(n string) bool { return ok(n, strings.ToLower(v)) }) {
					want = append(want, int64(k))
				}
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) || page.Total != len(want) {
				t.Errorf("studio%s%q: got %v (total %d), want %v", op, v, got, page.Total, want)
			}
		}
	}
}

// A small studio's title-sorted page is sorted from the studio index, and a
// large one is probed in title order: below studioProbeMinTitles the page
// keeps the IN-list form (a bounded sort), at or above it the probe (a walk
// that stops at the page). Both answer the same page, so the switch is only
// about cost, and neither cost follows the library.
func TestStudioPagePicksItsStrategyBySize(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	// "Big Studio" carries studioProbeMinTitles titles; "Small Studio" three.
	big := int(studioProbeMinTitles)
	for i := 0; i < big+3; i++ {
		key := core.MovieKey(int64(i + 1))
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,detail) VALUES(?,?,?,?,?,1,1)`, int64(key), "movie", fmt.Sprint("t", i), fmt.Sprint("t", i), released)
		name := "Big Studio"
		if i >= big {
			name = "Small Studio"
		}
		exec(`INSERT INTO catalog_studios(key,studio) VALUES(?,?)`, int64(key), name)
	}
	for _, tc := range []struct {
		studio string
		probe  bool
	}{
		{"Big Studio", true},
		{"Small Studio", false},
	} {
		f := core.Filter{Type: core.TypeMovie, Studio: tc.studio}
		if got := c.studioFilterTitles(ctx, f); (got >= studioProbeMinTitles) != tc.probe {
			t.Fatalf("%s: studioFilterTitles=%d, want probe=%v", tc.studio, got, tc.probe)
		}
		where, _, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		probed := c.studioProbe(ctx, where, f)
		if isProbe := probed != where; isProbe != tc.probe {
			t.Fatalf("%s: probe=%v (where %q -> %q), want %v", tc.studio, isProbe, where, probed, tc.probe)
		}
		// Either form answers the same, correct title-sorted page.
		limit := big + 3
		want := big
		if tc.studio == "Small Studio" {
			want = 3
		}
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortTitle, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != want || page.Total != want {
			t.Fatalf("%s: got %d items (total %d), want %d", tc.studio, len(page.Items), page.Total, want)
		}
		for i := 1; i < len(page.Items); i++ {
			if page.Items[i-1].SortTitle > page.Items[i].SortTitle {
				t.Fatalf("%s: page not title-sorted", tc.studio)
			}
		}
	}
}

func TestPostgresRareStudiosBrowsePlan(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL query plan")
	}
	ctx := t.Context()
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	first := int64(core.MovieKey(1))
	exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,content_rating_rank)
		SELECT CAST(? AS BIGINT)+n,'movie','Movie',lpad(CAST(n AS TEXT),5,'0'),1500000000,1,n%5+1
		FROM generate_series(0,19999) AS n`, first)
	exec(`INSERT INTO catalog_studios(key,studio)
		SELECT key,'Common Studio' FROM catalog_titles
		UNION ALL SELECT CAST(? AS BIGINT),'Rare'
		UNION ALL SELECT CAST(? AS BIGINT),'RARE'
		UNION ALL SELECT CAST(? AS BIGINT),'Rare2'`, first+19998, first+19999, first+19999)
	exec("ANALYZE catalog_titles")
	exec("ANALYZE catalog_studios")
	exec("ANALYZE catalog_studio_names")

	f := core.Filter{Type: core.TypeMovie, Studios: []string{"rare", "RARE2", "Missing", "Rare"}}
	names, err := c.resolveRareStudios(ctx, f.Studios)
	if err != nil || len(names) != 3 {
		t.Fatalf("resolved studios = %v, err = %v", names, err)
	}
	for _, sort := range []core.SortOrder{core.SortTitle, core.SortContentRating} {
		q := core.BrowseQuery{Filter: f, Sort: sort, Limit: 20}
		page, err := c.Browse(ctx, q)
		if err != nil || len(page.Items) != 2 || page.Total != 2 || !page.TotalExact {
			t.Fatalf("%v: got %d items, total %d (exact %t), err = %v", sort, len(page.Items), page.Total, page.TotalExact, err)
		}
		keys := []int64{int64(page.Items[0].Key), int64(page.Items[1].Key)}
		slices.Sort(keys)
		if !slices.Equal(keys, []int64{first + 19998, first + 19999}) {
			t.Fatalf("%v: unexpected studio matches %v", sort, keys)
		}

		query, args, err := c.rareStudioPageSQL(ctx, q, c.config(), c.now().Unix(), names)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.QueryContext(ctx, "EXPLAIN (COSTS OFF) "+query, append(args, q.Limit, 0)...)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var step string
			if err := rows.Scan(&step); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan.WriteString(step + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		got := plan.String()
		lines := strings.Split(got, "\n")
		var studioScan, titleLookup, innerSort bool
		for i, line := range lines {
			node := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "->"))
			if strings.Contains(node+" ", " using catalog_studios_studio on catalog_studios ") ||
				node == "Bitmap Index Scan on catalog_studios_studio" {
				studioScan = true
			}
			// The page sort sits above both branches. Reject a sort inside the title lookup branch.
			if studioScan && (node == "Sort" || node == "Incremental Sort") {
				innerSort = true
			}
			scan, _, onTitles := strings.Cut(node+" ", " on catalog_titles ")
			if !onTitles {
				continue
			}
			// Both title indexes lead with key.
			index, indexed := strings.CutPrefix(scan, "Index Scan using ")
			if !indexed {
				index, indexed = strings.CutPrefix(scan, "Index Only Scan using ")
			}
			if !studioScan || innerSort || !indexed ||
				(index != "catalog_titles_pkey" && index != "catalog_titles_console_candidate_page") {
				t.Fatalf("%v: expected studio index followed by title key lookups:\n%s", sort, got)
			}
			cond := strings.TrimSpace(lines[i+1])
			if cond != "Index Cond: (key = s.key)" && cond != "Index Cond: (key = studio_matches.key)" {
				t.Fatalf("%v: expected title lookup by studio key:\n%s", sort, got)
			}
			titleLookup = true
		}
		if !titleLookup || strings.Contains(got, "catalog_studio_names") {
			t.Fatalf("%v: expected studio index followed by title key lookups:\n%s", sort, got)
		}
	}
}

func TestStudioNamesLikeRestoresTrigramForASCIIAndUsesUnicodeLowerForNonASCII(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite-specific trigram/unicode_lower plan test")
	}
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	asciiSQL, asciiArgs := c.studioNamesLike("%universal%", "universal")
	if !strings.Contains(asciiSQL, "catalog_studio_names_fts") || strings.Contains(asciiSQL, "unicode_lower") || len(asciiArgs) != 2 {
		t.Fatalf("ASCII studioNamesLike = (%q, %v), want FTS5 trigram without unicode_lower", asciiSQL, asciiArgs)
	}
	uniSQL, uniArgs := c.studioNamesLike("%éclair%", "éclair")
	if strings.Contains(uniSQL, "catalog_studio_names_fts") || !strings.Contains(uniSQL, "n.studio_fold") || !strings.Contains(uniSQL, "unicode_lower") || len(uniArgs) != 2 {
		t.Fatalf("Unicode studioNamesLike = (%q, %v), want shadow studio_fold + unfolded fallback without FTS5 trigram", uniSQL, uniArgs)
	}
}
