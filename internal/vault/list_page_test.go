package vault

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestListPageSortsAndPaginatesAllColumns(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Unix(1_700_000_000, 0)
	s, err := Open(ctx, Options{
		Dir: t.TempDir(),
		DB:  db,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	pl := s.(PageLister)

	putNZB := func(tag, name, source string, size int64, addedAt, lastUsedAt time.Time, uses int, health Health) Key {
		t.Helper()
		now = addedAt
		doc := strings.Replace(fixture, "aa@a", tag+"@a", 1)
		k, err := s.Put(ctx, PutRequest{
			NZB:     []byte(doc),
			Source:  source,
			Release: core.Release{ID: "rel-" + tag, IndexerID: source, Name: name, Size: size},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx,
			`UPDATE vault_releases SET added=?, last_used=?, uses=?, health=? WHERE key=?`,
			addedAt.Unix(), lastUsedAt.Unix(), uses, health, k,
		); err != nil {
			t.Fatal(err)
		}
		return k
	}
	putTorrent := func(hash, name, source string, size int64, addedAt, lastUsedAt time.Time, uses int, health Health) Key {
		t.Helper()
		now = addedAt
		k, err := s.Put(ctx, PutRequest{
			Torrent: &Torrent{InfoHash: hash},
			Source:  source,
			Release: core.Release{ID: "rel-" + hash[:8], IndexerID: source, Name: name, Size: size},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx,
			`UPDATE vault_releases SET added=?, last_used=?, uses=?, health=? WHERE key=?`,
			addedAt.Unix(), lastUsedAt.Unix(), uses, health, k,
		); err != nil {
			t.Fatal(err)
		}
		return k
	}

	base := time.Unix(1_700_000_000, 0)
	// Raw IDs intentionally invert display-name order: idx-z -> "Indexer A", idx-a -> "Indexer B".
	sourceNames := map[string]string{
		"idx-z": "Indexer A",
		"idx-a": "Indexer B",
	}

	kAlpha := putNZB("alpha", "alpha.Movie.2024", "idx-a", 3000, base.Add(1*time.Hour), base.Add(10*time.Hour), 5, HealthOK)
	kBeta := putTorrent("0123456789abcdef0123456789abcdef01234567", "Beta.Show.S01E01", "idx-z", 1000, base.Add(4*time.Hour), base.Add(20*time.Hour), 2, HealthDead)
	kEclair := putNZB("eclair", "Éclair.2025", "idx-deleted-1", 2000, base.Add(2*time.Hour), base.Add(20*time.Hour), 2, HealthUnknown)
	kGolf := putTorrent("111122223333444455556666777788889999aaaa", "golf.2019", "idx-deleted-2", 2500, base.Add(8*time.Hour), base.Add(12*time.Hour), 3, HealthOK)
	kUpload := putNZB("upload", "charlie.2023", "owner:upload", 5000, base.Add(3*time.Hour), base.Add(5*time.Hour), 9, HealthOK)
	kImport := putNZB("import", "Delta.2022", "import:folder", 4000, base.Add(5*time.Hour), base.Add(15*time.Hour), 1, HealthUnknown)
	kLegacy := putNZB("legacy", "echo.2021", LegacyAliasIndexer, 1000, base.Add(6*time.Hour), base.Add(2*time.Hour), 4, HealthOK)
	kBlank := putTorrent("fedcba9876543210fedcba9876543210fedcba98", "Foxtrot.2020", "", 6000, base.Add(7*time.Hour), base.Add(1*time.Hour), 0, HealthDead)

	allKeys := []Key{kAlpha, kBeta, kEclair, kGolf, kUpload, kImport, kLegacy, kBlank}

	collectPages := func(q ListQuery) []Entry {
		t.Helper()
		var out []Entry
		seen := make(map[Key]bool)
		cur := ""
		for pageNum := 0; pageNum < 20; pageNum++ {
			req := q
			req.Cursor = cur
			res, err := pl.ListPage(ctx, req)
			if err != nil {
				t.Fatalf("ListPage(sort=%s desc=%v page=%d): %v", q.Sort, q.Desc, pageNum, err)
			}
			for _, e := range res.Entries {
				if seen[e.Key] {
					t.Fatalf("duplicate key %s across pages for sort=%s desc=%v", e.Key, q.Sort, q.Desc)
				}
				seen[e.Key] = true
				out = append(out, e)
			}
			if res.NextCursor == "" {
				return out
			}
			cur = res.NextCursor
		}
		t.Fatalf("pagination did not terminate for sort=%s desc=%v", q.Sort, q.Desc)
		return nil
	}

	// Verify every sort column in both asc and desc across 2-row pages.
	sorts := []ListSort{
		SortLastUsed, SortName, SortKind, SortSize, SortAdded, SortUses, SortHealth, SortSource,
	}
	for _, sortBy := range sorts {
		for _, desc := range []bool{false, true} {
			got := collectPages(ListQuery{
				Sort:        sortBy,
				Desc:        desc,
				Limit:       2,
				SourceNames: sourceNames,
			})
			if len(got) != len(allKeys) {
				t.Fatalf("sort=%s desc=%v: got %d entries, want %d", sortBy, desc, len(got), len(allKeys))
			}
			for i := 1; i < len(got); i++ {
				prev, cur := got[i-1], got[i]
				if err := assertOrdered(sortBy, desc, prev, cur, sourceNames); err != nil {
					t.Fatalf("sort=%s desc=%v at %d: %v", sortBy, desc, i, err)
				}
			}
		}
	}

	// SortName asc uses UTF-8 byte order on accent-folded name_sort (C / BINARY) identically on SQLite and Postgres.
	gotNameAsc := collectPages(ListQuery{Sort: SortName, Desc: false, Limit: 2})
	wantNameOrder := []Key{kAlpha, kBeta, kUpload, kImport, kLegacy, kEclair, kBlank, kGolf}
	for i, want := range wantNameOrder {
		if gotNameAsc[i].Key != want {
			t.Fatalf("SortName asc[%d] = %s (%q), want %s", i, gotNameAsc[i].Key, gotNameAsc[i].Name, want)
		}
	}

	// Default empty sort uses SortLastUsed; verify most-recent-first when Desc=true.
	gotDefault := collectPages(ListQuery{Desc: true, Limit: 3})
	if len(gotDefault) != len(allKeys) {
		t.Fatalf("default sort returned %d entries, want %d", len(gotDefault), len(allKeys))
	}
	if gotDefault[0].LastUsed.Unix() != base.Add(20*time.Hour).Unix() || gotDefault[len(gotDefault)-1].Key != kBlank {
		t.Fatalf("default sort order wrong: first=%s (%v), last=%s (%v)",
			gotDefault[0].Name, gotDefault[0].LastUsed, gotDefault[len(gotDefault)-1].Name, gotDefault[len(gotDefault)-1].LastUsed)
	}

	// SortSource asc puts "" < "imported" < "indexer a" < "indexer b" < "legacy cache" < "removed indexer" (2 merged sources by key) < "uploaded".
	gotSrcAsc := collectPages(ListQuery{Sort: SortSource, Desc: false, Limit: 2, SourceNames: sourceNames})
	removedFirst, removedSecond := kEclair, kGolf
	if string(removedSecond) < string(removedFirst) {
		removedFirst, removedSecond = removedSecond, removedFirst
	}
	wantSrcOrder := []Key{kBlank, kImport, kBeta, kAlpha, kLegacy, removedFirst, removedSecond, kUpload}
	for i, want := range wantSrcOrder {
		if gotSrcAsc[i].Key != want {
			t.Fatalf("SortSource asc[%d] = %s (source=%q), want %s", i, gotSrcAsc[i].Key, gotSrcAsc[i].Source, want)
		}
	}

	// Filtering combined with sort and pagination (including SortSource and filtered SortLastUsed).
	okHealth := HealthOK
	gotFiltered := collectPages(ListQuery{Kind: KindUsenet, Health: &okHealth, Sort: SortSize, Desc: true, Limit: 1})
	wantFiltered := []Key{kUpload, kAlpha, kLegacy}
	if len(gotFiltered) != len(wantFiltered) {
		t.Fatalf("filtered count=%d, want %d", len(gotFiltered), len(wantFiltered))
	}
	for i, want := range wantFiltered {
		if gotFiltered[i].Key != want {
			t.Fatalf("filtered[%d]=%s, want %s", i, gotFiltered[i].Key, want)
		}
	}

	gotFilteredLastUsed := collectPages(ListQuery{Kind: KindUsenet, Health: &okHealth, Sort: SortLastUsed, Desc: true, Limit: 1})
	wantFilteredLastUsed := []Key{kAlpha, kUpload, kLegacy}
	if len(gotFilteredLastUsed) != len(wantFilteredLastUsed) {
		t.Fatalf("filtered lastUsed count=%d, want %d", len(gotFilteredLastUsed), len(wantFilteredLastUsed))
	}
	for i, want := range wantFilteredLastUsed {
		if gotFilteredLastUsed[i].Key != want {
			t.Fatalf("filtered lastUsed[%d]=%s, want %s", i, gotFilteredLastUsed[i].Key, want)
		}
	}

	gotFilteredSrc := collectPages(ListQuery{Kind: KindUsenet, Sort: SortSource, Desc: false, Limit: 2, SourceNames: sourceNames})
	wantFilteredSrc := []Key{kImport, kAlpha, kLegacy, kEclair, kUpload}
	if len(gotFilteredSrc) != len(wantFilteredSrc) {
		t.Fatalf("filtered source count=%d, want %d", len(gotFilteredSrc), len(wantFilteredSrc))
	}
	for i, want := range wantFilteredSrc {
		if gotFilteredSrc[i].Key != want {
			t.Fatalf("filtered source[%d]=%s, want %s", i, gotFilteredSrc[i].Key, want)
		}
	}

	// Invalid cursor and sort-mismatched cursor return ErrInvalidCursor.
	if _, err := pl.ListPage(ctx, ListQuery{Sort: SortLastUsed, Desc: true, Cursor: "not-valid-base64!!!"}); err != ErrInvalidCursor {
		t.Fatalf("bad cursor err=%v, want ErrInvalidCursor", err)
	}
	page1, err := pl.ListPage(ctx, ListQuery{Sort: SortLastUsed, Desc: true, Limit: 2})
	if err != nil || page1.NextCursor == "" {
		t.Fatalf("page1 err=%v next=%q", err, page1.NextCursor)
	}
	if _, err := pl.ListPage(ctx, ListQuery{Sort: SortName, Desc: false, Cursor: page1.NextCursor}); err != ErrInvalidCursor {
		t.Fatalf("mismatched sort cursor err=%v, want ErrInvalidCursor", err)
	}
	if _, err := pl.ListPage(ctx, ListQuery{Sort: SortLastUsed, Desc: false, Cursor: page1.NextCursor}); err != ErrInvalidCursor {
		t.Fatalf("mismatched dir cursor err=%v, want ErrInvalidCursor", err)
	}
	if _, err := pl.ListPage(ctx, ListQuery{Sort: SortSource, Desc: false, Cursor: page1.NextCursor}); err != ErrInvalidCursor {
		t.Fatalf("mismatched source cursor err=%v, want ErrInvalidCursor", err)
	}
}

func TestListPageNonASCIIBackfillMatchesWritePath(t *testing.T) {
	ctx := t.Context()
	// Open at migration ceiling vault/8 so pre-existing rows exist before migrations 9 & 10 run.
	db, err := store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"vault": 8}))
	if err != nil {
		t.Fatalf("open pre-v9 test db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	backfillNames := []string{
		"Amélie.Backfill.2024",
		"Éclair.Backfill.2024",
		"Über.Backfill.2023",
		"Ångström.Backfill.2022",
		"Alpha.Backfill.2021",
		"Straße.Backfill.2021",
		"ВОЙНА.Backfill.2020",
		"Ωμέγα.Backfill.2019",
	}
	baseTS := int64(1_700_000_000)
	for i, name := range backfillNames {
		k := Key(fmt.Sprintf("%064x", i+1))
		if _, err := db.ExecContext(ctx,
			`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			k, KindUsenet, name, "title", 0, 2024, 0, 0, 1024, 1, "p0", 0, 10, 1, "n1", "idx-a", baseTS+int64(i), baseTS+int64(i), 0, "", "{}",
		); err != nil {
			t.Fatalf("seed pre-v9 row %q: %v", name, err)
		}
	}

	// Apply migrations 9 (name_sort backfill + B-tree indexes) and 10 (trigram search indexes).
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatalf("migrate to latest: %v", err)
	}

	s, err := Open(ctx, Options{
		Dir: t.TempDir(),
		DB:  db,
		Now: func() time.Time { return time.Unix(baseTS+1000, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	pl := s.(PageLister)
	lister := s.(Lister)

	// Write matching live rows via the normal Put write path.
	liveNames := []string{
		"Amélie.Live.2025",
		"Éclair.Live.2025",
		"Über.Live.2025",
		"Ångström.Live.2025",
		"alpha.Live.2025",
		"Straße.Live.2025",
		"ВОЙНА.Live.2025",
		"Ωμέγα.Live.2025",
	}
	for i, name := range liveNames {
		tag := fmt.Sprintf("live%d", i)
		doc := strings.Replace(fixture, "aa@a", tag+"@a", 1)
		if _, err := s.Put(ctx, PutRequest{
			NZB:     []byte(doc),
			Source:  "idx-a",
			Release: core.Release{ID: "rel-" + tag, IndexerID: "idx-a", Name: name, Size: 2048},
		}); err != nil {
			t.Fatalf("Put(%q): %v", name, err)
		}
	}

	// Stored name_sort must equal foldNameSort(name) for EVERY backfilled and live row on both DBs.
	assertAllNameSort := func(q interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	}, label string) {
		t.Helper()
		rows, err := q.QueryContext(ctx, `SELECT name, name_sort FROM vault_releases WHERE dead=0`)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		defer rows.Close()
		var n int
		for rows.Next() {
			var name, nameSort string
			if err := rows.Scan(&name, &nameSort); err != nil {
				t.Fatal(err)
			}
			if want := foldNameSort(name); nameSort != want {
				t.Fatalf("%s: name_sort(%q) = %q, want %q", label, name, nameSort, want)
			}
			n++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if n != len(backfillNames)+len(liveNames) {
			t.Fatalf("%s: checked %d rows, want %d", label, n, len(backfillNames)+len(liveNames))
		}
	}
	assertAllNameSort(db, "post-migrate")

	// Also exercise SQLite multi-batch termination (partial final batch and exact multiple) in a rolled-back tx.
	if store.DialectOf(db) == store.SQLite {
		for _, batchSize := range []int{5, 7} {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE vault_releases SET name_sort=''`); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := backfillVaultNameSortSQLite(ctx, tx, batchSize); err != nil {
				tx.Rollback()
				t.Fatalf("batched backfill(batchSize=%d): %v", batchSize, err)
			}
			assertAllNameSort(tx, fmt.Sprintf("batchSize=%d", batchSize))
			tx.Rollback()
		}
	}

	// Accent-insensitive and Unicode searches must match BOTH backfilled and newly written rows.
	searches := []struct {
		q    string
		want []string
	}{
		{"amelie", []string{"Amélie.Backfill.2024", "Amélie.Live.2025"}},
		{"Amélie", []string{"Amélie.Backfill.2024", "Amélie.Live.2025"}},
		{"eclair", []string{"Éclair.Backfill.2024", "Éclair.Live.2025"}},
		{"éclair", []string{"Éclair.Backfill.2024", "Éclair.Live.2025"}},
		{"uber", []string{"Über.Backfill.2023", "Über.Live.2025"}},
		{"über", []string{"Über.Backfill.2023", "Über.Live.2025"}},
		{"angstrom", []string{"Ångström.Backfill.2022", "Ångström.Live.2025"}},
		{"ångström", []string{"Ångström.Backfill.2022", "Ångström.Live.2025"}},
		{"strasse", []string{"Straße.Backfill.2021", "Straße.Live.2025"}},
		{"straße", []string{"Straße.Backfill.2021", "Straße.Live.2025"}},
		{"alpha", []string{"Alpha.Backfill.2021", "alpha.Live.2025"}},
		{"война", []string{"ВОЙНА.Backfill.2020", "ВОЙНА.Live.2025"}},
		{"ωμεγα", []string{"Ωμέγα.Backfill.2019", "Ωμέγα.Live.2025"}},
		{"ωμέγα", []string{"Ωμέγα.Backfill.2019", "Ωμέγα.Live.2025"}},
	}
	for _, tc := range searches {
		res, err := pl.ListPage(ctx, ListQuery{Q: tc.q, Sort: SortName, Desc: false, Limit: 20})
		if err != nil {
			t.Fatalf("ListPage(q=%q): %v", tc.q, err)
		}
		got := make([]string, len(res.Entries))
		for i, e := range res.Entries {
			got[i] = e.Name
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("ListPage(q=%q) = %v, want %v", tc.q, got, tc.want)
		}
	}

	// Legacy Lister.List and SortSource search must also match accent-insensitively on both backfilled and live rows.
	for _, q := range []string{"amelie", "éclair"} {
		legacyMatches, err := lister.List(ctx, q, "", nil, 20, "")
		if err != nil {
			t.Fatalf("List(q=%q): %v", q, err)
		}
		if len(legacyMatches) != 2 {
			t.Fatalf("List(q=%q) returned %d rows, want 2", q, len(legacyMatches))
		}
		srcMatches, err := pl.ListPage(ctx, ListQuery{Q: q, Sort: SortSource, Desc: false, Limit: 20, SourceNames: map[string]string{"idx-a": "Indexer A"}})
		if err != nil {
			t.Fatalf("ListPage(sort=source, q=%q): %v", q, err)
		}
		if len(srcMatches.Entries) != 2 {
			t.Fatalf("ListPage(sort=source, q=%q) returned %d rows, want 2", q, len(srcMatches.Entries))
		}
	}

	// Full SortName pagination (asc & desc, limit=2) must interleave backfilled and live rows identically.
	wantAsc := []string{
		"Alpha.Backfill.2021",
		"alpha.Live.2025",
		"Amélie.Backfill.2024",
		"Amélie.Live.2025",
		"Ångström.Backfill.2022",
		"Ångström.Live.2025",
		"Éclair.Backfill.2024",
		"Éclair.Live.2025",
		"Straße.Backfill.2021",
		"Straße.Live.2025",
		"Über.Backfill.2023",
		"Über.Live.2025",
		"Ωμέγα.Backfill.2019",
		"Ωμέγα.Live.2025",
		"ВОЙНА.Backfill.2020",
		"ВОЙНА.Live.2025",
	}
	for _, desc := range []bool{false, true} {
		var got []string
		cur := ""
		for page := 0; page < 20; page++ {
			res, err := pl.ListPage(ctx, ListQuery{Sort: SortName, Desc: desc, Limit: 2, Cursor: cur})
			if err != nil {
				t.Fatalf("SortName desc=%v page=%d: %v", desc, page, err)
			}
			for _, e := range res.Entries {
				got = append(got, e.Name)
			}
			if res.NextCursor == "" {
				break
			}
			cur = res.NextCursor
		}
		want := slices.Clone(wantAsc)
		if desc {
			slices.Reverse(want)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("SortName desc=%v:\n got: %v\nwant: %v", desc, got, want)
		}
	}
}

func assertOrdered(sortBy ListSort, desc bool, a, b Entry, names map[string]string) error {
	var cmp int
	switch sortBy {
	case SortLastUsed:
		cmp = compareInt64(a.LastUsed.Unix(), b.LastUsed.Unix())
	case SortAdded:
		cmp = compareInt64(a.Added.Unix(), b.Added.Unix())
	case SortSize:
		cmp = compareInt64(a.Size, b.Size)
	case SortUses:
		cmp = compareInt64(int64(a.Uses), int64(b.Uses))
	case SortHealth:
		cmp = compareInt64(int64(a.Health), int64(b.Health))
	case SortKind:
		cmp = strings.Compare(string(a.Kind), string(b.Kind))
	case SortName:
		cmp = strings.Compare(foldNameSort(a.Name), foldNameSort(b.Name))
	case SortSource:
		cmp = strings.Compare(sourceSortKey(a.Source, names), sourceSortKey(b.Source, names))
	}
	if cmp == 0 {
		cmp = strings.Compare(string(a.Key), string(b.Key))
	}
	if desc && cmp <= 0 {
		return fmt.Errorf("expected %s > %s", a.Key, b.Key)
	}
	if !desc && cmp >= 0 {
		return fmt.Errorf("expected %s < %s", a.Key, b.Key)
	}
	return nil
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func explainListPlanWithSeqScan(t *testing.T, ctx context.Context, db *sql.DB, seqScan bool, query string, args ...any) string {
	t.Helper()
	if store.DialectOf(db) == store.Postgres {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		mode := "off"
		if seqScan {
			mode = "on"
		}
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_seqscan = "+mode); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.QueryContext(ctx, "EXPLAIN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN failed: %v\nSQL: %s", err, query)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v\nSQL: %s", err, query)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, " | ")
}

func explainListPlan(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) string {
	t.Helper()
	return explainListPlanWithSeqScan(t, ctx, db, false, query, args...)
}

func assertListPlan(t *testing.T, isPG bool, label, plan, wantIndex string, requireSeek bool) {
	t.Helper()
	if isPG {
		for _, line := range strings.Split(plan, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "Sort ") || strings.Contains(trimmed, "->  Sort ") || strings.Contains(trimmed, "Incremental Sort") {
				t.Fatalf("%s used Postgres Sort node:\n%s", label, plan)
			}
		}
		if strings.Contains(plan, "ether_search_lower") || strings.Contains(plan, "namematch_fold") {
			t.Fatalf("%s evaluated a fold function per row instead of stored name_sort:\n%s", label, plan)
		}
		if !strings.Contains(plan, wantIndex) {
			t.Fatalf("%s did not use index %s:\n%s", label, wantIndex, plan)
		}
		if !strings.Contains(plan, "Index Scan") && !strings.Contains(plan, "Index Only Scan") {
			t.Fatalf("%s did not use an index scan:\n%s", label, plan)
		}
		if requireSeek && !strings.Contains(plan, "Index Cond:") {
			t.Fatalf("%s did not push seek predicate into Index Cond:\n%s", label, plan)
		}
		return
	}
	if strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("%s used TEMP B-TREE: %s", label, plan)
	}
	if !strings.Contains(plan, wantIndex) {
		t.Fatalf("%s did not use index %s: %s", label, wantIndex, plan)
	}
	if requireSeek {
		if !strings.Contains(plan, "SEARCH") || strings.Contains(plan, "SCAN ") {
			t.Fatalf("%s expected index SEARCH (not SCAN): %s", label, plan)
		}
	}
}

func sampleListCursor(t *testing.T, sortBy ListSort, desc bool) string {
	t.Helper()
	c := listCursor{Sort: sortBy, Desc: desc, Key: "0000000000000000000000000000000000000000000000000000000000000800"}
	switch sortBy {
	case SortLastUsed, SortAdded:
		c.Int = 1_700_000_000
	case SortSize:
		c.Int = 25000
	case SortUses:
		c.Int = 5
	case SortHealth:
		c.Int = int64(HealthOK)
	case SortKind:
		c.Str = string(KindUsenet)
	case SortName:
		c.Str = "middle.release.2024"
	}
	tok, err := encodeListCursor(c)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestListPageUsesIndexesWithoutTempSort(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s, err := Open(ctx, Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	lib := s.(*library)
	isPG := store.DialectOf(db) == store.Postgres

	indexedSorts := []struct {
		sort  ListSort
		index string
	}{
		{SortLastUsed, "vault_list_last_used"},
		{SortAdded, "vault_list_added"},
		{SortSize, "vault_list_size"},
		{SortName, "vault_list_name"},
		{SortUses, "vault_list_uses"},
		{SortKind, "vault_list_kind"},
		{SortHealth, "vault_list_health"},
	}

	// Empty q and short (<3 char) exact-fallback queries walk the sort indexes without temp sort
	// (and on Postgres never touch vault_list_name_trgm).
	// 3+ char trigram-indexed plans are verified in TestListPageSearchTrigramPlans.
	searchQueries := []string{"", "é", "ze"}

	for _, tc := range indexedSorts {
		for _, searchQ := range searchQueries {
			for _, desc := range []bool{true, false} {
				for _, withCursor := range []bool{false, true} {
					cur := ""
					if withCursor {
						cur = sampleListCursor(t, tc.sort, desc)
					}
					query, args, _, _, err := lib.buildListPageQuery(ctx, ListQuery{
						Q:      searchQ,
						Sort:   tc.sort,
						Desc:   desc,
						Limit:  50,
						Cursor: cur,
					})
					if err != nil {
						t.Fatalf("buildListPageQuery(%s, q=%q, desc=%v, cursor=%v): %v", tc.sort, searchQ, desc, withCursor, err)
					}
					plan := explainListPlan(t, ctx, db, query, args...)
					label := fmt.Sprintf("sort=%s q=%q desc=%v cursor=%v", tc.sort, searchQ, desc, withCursor)
					assertListPlan(t, isPG, label, plan, tc.index, withCursor)
				}
			}
		}
	}

	// SortSource: loose index skip-scan for distinct sources + per-source bucket walk (with and without short q).
	firstPlan := explainListPlan(t, ctx, db, distinctSourceFirstSQL)
	assertListPlan(t, isPG, "SortSource distinctSources first", firstPlan, "vault_list_source", false)
	nextPlan := explainListPlan(t, ctx, db, distinctSourceNextSQL, "idx-a")
	assertListPlan(t, isPG, "SortSource distinctSources next", nextPlan, "vault_list_source", true)
	for _, searchQ := range searchQueries {
		for _, desc := range []bool{false, true} {
			for _, afterKey := range []Key{"", "deadbeef00000000000000000000000000000000"} {
				query, args, err := lib.buildSourceBucketQuery(ctx, "idx-a", afterKey, ListQuery{
					Q:     searchQ,
					Sort:  SortSource,
					Desc:  desc,
					Limit: 50,
				}, 51)
				if err != nil {
					t.Fatalf("buildSourceBucketQuery(q=%q, desc=%v): %v", searchQ, desc, err)
				}
				plan := explainListPlan(t, ctx, db, query, args...)
				label := fmt.Sprintf("sort=source q=%q desc=%v afterKey=%v", searchQ, desc, afterKey != "")
				assertListPlan(t, isPG, label, plan, "vault_list_source", true)
			}
		}
	}

	// Filtered lastUsed sorts (kind, health, kind+health, with and without short q) must use composite indexes without temp sort.
	okHealth := HealthOK
	filteredCases := []struct {
		name   string
		kind   Kind
		health *Health
		index  string
	}{
		{"kind+lastUsed", KindUsenet, nil, "vault_list_kind_last_used"},
		{"health+lastUsed", "", &okHealth, "vault_list_health_last_used"},
		{"kind+health+lastUsed", KindUsenet, &okHealth, "vault_list_kind_health_last_used"},
	}
	for _, fc := range filteredCases {
		for _, searchQ := range searchQueries {
			for _, desc := range []bool{true, false} {
				for _, withCursor := range []bool{false, true} {
					cur := ""
					if withCursor {
						cur = sampleListCursor(t, SortLastUsed, desc)
					}
					query, args, _, _, err := lib.buildListPageQuery(ctx, ListQuery{
						Q:      searchQ,
						Kind:   fc.kind,
						Health: fc.health,
						Sort:   SortLastUsed,
						Desc:   desc,
						Limit:  50,
						Cursor: cur,
					})
					if err != nil {
						t.Fatalf("buildListPageQuery(%s, q=%q, desc=%v, cursor=%v): %v", fc.name, searchQ, desc, withCursor, err)
					}
					plan := explainListPlan(t, ctx, db, query, args...)
					label := fmt.Sprintf("%s q=%q desc=%v cursor=%v", fc.name, searchQ, desc, withCursor)
					assertListPlan(t, isPG, label, plan, fc.index, true)
				}
			}
		}
	}
}

func assertTrigramSearchPlan(t *testing.T, isPG bool, label, plan string) {
	t.Helper()
	if isPG {
		if strings.Contains(plan, "Seq Scan") {
			t.Fatalf("%s fell back to Postgres Seq Scan:\n%s", label, plan)
		}
		if strings.Contains(plan, "ether_search_lower") || strings.Contains(plan, "namematch_fold") {
			t.Fatalf("%s evaluated a fold function per row:\n%s", label, plan)
		}
		if !strings.Contains(plan, "vault_list_name_trgm") {
			t.Fatalf("%s did not use pg_trgm index vault_list_name_trgm:\n%s", label, plan)
		}
		return
	}
	if !strings.Contains(plan, "VIRTUAL TABLE INDEX") {
		t.Fatalf("%s did not use SQLite FTS5 trigram index: %s", label, plan)
	}
	if !strings.Contains(plan, "SEARCH vault_releases USING INTEGER PRIMARY KEY (rowid=?)") {
		t.Fatalf("%s did not probe vault_releases by rowid from FTS5: %s", label, plan)
	}
	if strings.Contains(plan, "SCAN vault_releases ") {
		t.Fatalf("%s scanned vault_releases instead of driving from FTS5: %s", label, plan)
	}
}

func TestListPageSearchTrigramPlans(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	base := time.Unix(1_700_000_000, 0)
	s, err := Open(ctx, Options{
		Dir: t.TempDir(),
		DB:  db,
		Now: func() time.Time { return base },
	})
	if err != nil {
		t.Fatal(err)
	}
	lib := s.(*library)
	pl := s.(PageLister)
	lister := s.(Lister)
	isPG := store.DialectOf(db) == store.Postgres

	// Seed filler rows with uncorrelated sort columns:
	// - Postgres: 50,000 rows in one generate_series INSERT so partial indexes on
	//   dead=0 do not outrank vault_list_name_trgm at tiny scale, with 5,000
	//   "MidGrp" rows (< 50k SortSource probe limit) and 50,000 "1080p" rows (>= 50k).
	// - SQLite: 4,000 rows with 2,500 "MidGrp" rows and 4,000 "1080p" rows
	//   (both > 2k sort-index probe limit and < 50k SortSource probe limit).
	fillerCount := 4000
	midCount := 2500
	if isPG {
		fillerCount = 50000
		midCount = 5000
	}
	startTS := base.Unix() - int64(fillerCount/2)*60
	if isPG {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO vault_releases(
				key,kind,name,name_sort,title_key,tmdb,year,season,episode,
				size,segments,pack,off,len,crc,holders,source,added,last_used,
				uses,health,private,profile_fp,info
			)
			SELECT
				lpad(to_hex(g + 1), 64, '0'),
				CASE WHEN g % 2 = 0 THEN 'usenet' ELSE 'torrent' END,
				chr(65 + (g % 26)) || '.Item.' || lpad(g::text, 5, '0') ||
					CASE WHEN g < 5000 THEN '.MidGrp' ELSE '.Series' END || '.1080p',
				chr(97 + (g % 26)) || '.item.' || lpad(g::text, 5, '0') ||
					CASE WHEN g < 5000 THEN '.midgrp' ELSE '.series' END || '.1080p',
				'title', 0, 2024, 0, 0,
				((g * 7919) % 50000) + 1,
				1, 'p0', 0, 10, 1, 'n1',
				(ARRAY['idx-a','idx-b','idx-c','idx-d'])[(g % 4) + 1],
				CAST(? AS BIGINT) + (((g * 3989) % 50000) * 60),
				CAST(? AS BIGINT) + (((g * 3989) % 50000) * 60),
				g % 12,
				g % 3,
				0, '', '{}'
			FROM generate_series(0, 49999) AS g`,
			startTS, startTS,
		); err != nil {
			t.Fatalf("seed PG filler rows: %v", err)
		}
	} else {
		sources := []string{"idx-a", "idx-b", "idx-c", "idx-d"}
		kinds := []Kind{KindUsenet, KindTorrent}
		healths := []Health{HealthUnknown, HealthOK, HealthDead}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO vault_releases(key,kind,name,name_sort,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,uses,health,private,profile_fp,info)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		for i := 0; i < fillerCount; i++ {
			k := Key(fmt.Sprintf("%064x", i+1))
			tag := "Series"
			if i < midCount {
				tag = "MidGrp"
			}
			name := fmt.Sprintf("%c.Item.%05d.%s.1080p", 'A'+rune(i%26), i, tag)
			ts := startTS + int64((i*3989)%fillerCount)*60
			sz := int64((i*7919)%fillerCount + 1)
			if _, err := stmt.ExecContext(ctx,
				k, kinds[i%len(kinds)], name, foldNameSort(name), "title", 0, 2024, 0, 0,
				sz, 1, "p0", 0, 10, 1, "n1", sources[i%len(sources)], ts, ts, i%12, healths[i%len(healths)], 0, "", "{}",
			); err != nil {
				stmt.Close()
				tx.Rollback()
				t.Fatalf("seed filler %d: %v", i, err)
			}
		}
		if err := stmt.Close(); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	// Insert rare target rows through the live Put write path (exercises FTS5 triggers + PG GIN maintenance).
	targets := []struct {
		tag    string
		name   string
		source string
	}{
		{"zxq1", "ZxqNeedle.Alpha.2025", "idx-a"},
		{"zxq2", "ZxqNeedle.Beta.2024", "idx-b"},
		{"eclair", "Éclair.Rare_Tag.2025", "idx-a"},
		{"short", "Q9.Short_Hit.50%.0%.O.A_B.100%.2025", "idx-a"},
		{"cyrillic", "ВОЙНА.Rare.2025", "idx-a"},
		{"greek", "Ωμέγα.Rare.2025", "idx-a"},
	}
	targetKeys := make(map[string]Key, len(targets))
	for _, tc := range targets {
		doc := strings.Replace(fixture, "aa@a", tc.tag+"@a", 1)
		k, err := s.Put(ctx, PutRequest{
			NZB:     []byte(doc),
			Source:  tc.source,
			Release: core.Release{ID: "rel-" + tc.tag, IndexerID: tc.source, Name: tc.name, Size: 2048},
		})
		if err != nil {
			t.Fatalf("Put(%q): %v", tc.name, err)
		}
		targetKeys[tc.tag] = k
	}

	if _, err := db.ExecContext(ctx, `ANALYZE vault_releases`); err != nil {
		t.Fatalf("ANALYZE vault_releases: %v", err)
	}

	pgHasTrgm := false
	if isPG {
		var err error
		pgHasTrgm, err = store.PostgresIndexValid(ctx, db, vaultNameTrgmIndex)
		if err != nil {
			t.Fatalf("check %s: %v", vaultNameTrgmIndex, err)
		}
	}

	indexedSorts := []struct {
		sort  ListSort
		index string
	}{
		{SortLastUsed, "vault_list_last_used"},
		{SortAdded, "vault_list_added"},
		{SortSize, "vault_list_size"},
		{SortName, "vault_list_name"},
		{SortUses, "vault_list_uses"},
		{SortKind, "vault_list_kind"},
		{SortHealth, "vault_list_health"},
	}

	// Verify longestLiteralRun extraction used by SQLite FTS5 probing.
	for _, tc := range []struct {
		in    string
		term  string
		runes int
	}{
		{"h_264", "264", 3},
		{"rare_tag", "rare", 4},
		{"100%", "100", 3},
		{"50%", "50", 2},
		{"ze", "ze", 2},
		{"a_b", "a", 1},
		{"___", "", 0},
		{foldNameSort("é_éclair"), "eclair", 6},
		{"аб_война", "война", 5},
	} {
		gotTerm, gotRunes := longestLiteralRun(tc.in)
		if gotTerm != tc.term || gotRunes != tc.runes {
			t.Fatalf("longestLiteralRun(%q) = (%q, %d), want (%q, %d)", tc.in, gotTerm, gotRunes, tc.term, tc.runes)
		}
	}

	// 1. Selective 3+ char search queries MUST use the trigram index
	// (SQLite FTS5 live plan; Postgres index usability at 50k rows with SET LOCAL enable_seqscan = off,
	// including literal '%' and '_' queries like "50%", "0%.o", "a_b", and "h_264").
	if !isPG || pgHasTrgm {
		trigramQueries := []string{"zxqneedle", "éclair", "rare_tag"}
		if isPG {
			trigramQueries = append(trigramQueries, "50%", "0%.o", "a_b", "h_264")
		} else {
			trigramQueries = append(trigramQueries, "война", "ωμέγα")
		}
		for _, searchQ := range trigramQueries {
			for _, tc := range indexedSorts {
				for _, desc := range []bool{true, false} {
					for _, withCursor := range []bool{false, true} {
						cur := ""
						if withCursor {
							cur = sampleListCursor(t, tc.sort, desc)
						}
						query, args, _, _, err := lib.buildListPageQuery(ctx, ListQuery{
							Q:      searchQ,
							Sort:   tc.sort,
							Desc:   desc,
							Limit:  50,
							Cursor: cur,
						})
						if err != nil {
							t.Fatalf("buildListPageQuery(%s, q=%q): %v", tc.sort, searchQ, err)
						}
						plan := explainListPlan(t, ctx, db, query, args...)
						label := fmt.Sprintf("trigram sort=%s q=%q desc=%v cursor=%v", tc.sort, searchQ, desc, withCursor)
						if isPG && withCursor && !strings.Contains(plan, vaultNameTrgmIndex) {
							// A cursor can bound the sort index to a small range where a B-tree walk
							// genuinely beats GIN + Sort; accept a cursor-bounded sort-index scan.
							assertListPlan(t, true, label, plan, tc.index, true)
						} else {
							assertTrigramSearchPlan(t, isPG, label, plan)
						}
					}
				}
			}
			// SortSource computes the trigram match set once per request on both SQLite and PG.
			sp, err := lib.resolveSourceSearchPlan(ctx, searchQ, sourceSearchProbeLimit)
			if err != nil {
				t.Fatalf("resolveSourceSearchPlan(q=%q): %v", searchQ, err)
			}
			if !sp.singleShot {
				t.Fatalf("resolveSourceSearchPlan(q=%q).singleShot = false, want true", searchQ)
			}
			srcSQL, srcArgs := lib.buildSourceSingleShotQuery(sp, ListQuery{Q: searchQ, Sort: SortSource, Limit: 50})
			srcPlan := explainListPlan(t, ctx, db, srcSQL, srcArgs...)
			assertTrigramSearchPlan(t, isPG, fmt.Sprintf("trigram sort=source single-shot q=%q", searchQ), srcPlan)

			listSQL, listArgs, err := lib.buildListQuery(ctx, searchQ, "", nil, 50, "")
			if err != nil {
				t.Fatalf("buildListQuery(q=%q): %v", searchQ, err)
			}
			listPlan := explainListPlan(t, ctx, db, listSQL, listArgs...)
			assertTrigramSearchPlan(t, isPG, fmt.Sprintf("trigram List q=%q", searchQ), listPlan)
		}
	}

	// 2. Short (<3 char) queries MUST NEVER use the trigram index on either DB
	// (prevents PG GIN full scans on 1–2 char literals like "ze").
	// On SQLite, wildcard queries whose longest literal run is <3 runes also skip FTS5.
	shortQueries := []string{"ze", "q9", "é"}
	if !isPG {
		shortQueries = append(shortQueries, "50%", "a_b", "___")
	}
	for _, shortQ := range shortQueries {
		for _, tc := range indexedSorts {
			query, args, _, _, err := lib.buildListPageQuery(ctx, ListQuery{
				Q:     shortQ,
				Sort:  tc.sort,
				Desc:  true,
				Limit: 50,
			})
			if err != nil {
				t.Fatal(err)
			}
			plan := explainListPlan(t, ctx, db, query, args...)
			if isPG {
				if strings.Contains(plan, vaultNameTrgmIndex) {
					t.Fatalf("short q=%q sort=%s unexpectedly used %s:\n%s", shortQ, tc.sort, vaultNameTrgmIndex, plan)
				}
			} else if strings.Contains(plan, "vault_releases_fts") || strings.Contains(plan, "VIRTUAL TABLE") {
				t.Fatalf("short q=%q sort=%s unexpectedly used FTS5: %s", shortQ, tc.sort, plan)
			}
			assertListPlan(t, isPG, fmt.Sprintf("short q=%q sort=%s", shortQ, tc.sort), plan, tc.index, false)
		}
		sp, err := lib.resolveSourceSearchPlan(ctx, shortQ, sourceSearchProbeLimit)
		if err != nil {
			t.Fatalf("resolveSourceSearchPlan(q=%q): %v", shortQ, err)
		}
		if sp.singleShot || sp.useFTS {
			t.Fatalf("short q=%q unexpectedly selected singleShot/FTS: %+v", shortQ, sp)
		}
		for _, desc := range []bool{false, true} {
			for _, afterKey := range []Key{"", "0000000000000000000000000000000000000000000000000000000000000800"} {
				srcSQL, srcArgs, err := lib.buildSourceBucketQuery(ctx, "idx-a", afterKey, ListQuery{
					Q:     shortQ,
					Sort:  SortSource,
					Desc:  desc,
					Limit: 50,
				}, 51)
				if err != nil {
					t.Fatalf("buildSourceBucketQuery(q=%q, desc=%v, cursor=%v): %v", shortQ, desc, afterKey != "", err)
				}
				srcPlan := explainListPlan(t, ctx, db, srcSQL, srcArgs...)
				if isPG {
					if strings.Contains(srcPlan, vaultNameTrgmIndex) {
						t.Fatalf("short q=%q sort=source desc=%v cursor=%v unexpectedly used %s:\n%s", shortQ, desc, afterKey != "", vaultNameTrgmIndex, srcPlan)
					}
				} else if strings.Contains(srcPlan, "vault_releases_fts") || strings.Contains(srcPlan, "VIRTUAL TABLE") {
					t.Fatalf("short q=%q sort=source desc=%v cursor=%v unexpectedly used FTS5: %s", shortQ, desc, afterKey != "", srcPlan)
				}
				assertListPlan(t, isPG, fmt.Sprintf("short q=%q sort=source desc=%v cursor=%v", shortQ, desc, afterKey != ""), srcPlan, "vault_list_source", true)
			}
		}
	}

	// 2b. Selectivity thresholds & cache upgrades:
	// - "midgrp" matches midCount rows (2,500 SQLite / 5,000 PG): exceeds 2k sort-index limit
	//   on SQLite, stays below 50k SortSource probe limit on both DBs.
	// - Over-limit SortSource falls back to vault_list_source bucket walk (without FTS5/GIN).
	if !isPG {
		for _, commonQ := range []string{"1080p", "midgrp", "h_1080p"} {
			for _, tc := range indexedSorts {
				query, args, _, _, err := lib.buildListPageQuery(ctx, ListQuery{
					Q:     commonQ,
					Sort:  tc.sort,
					Desc:  true,
					Limit: 50,
				})
				if err != nil {
					t.Fatal(err)
				}
				plan := explainListPlan(t, ctx, db, query, args...)
				if strings.Contains(plan, "vault_releases_fts") || strings.Contains(plan, "VIRTUAL TABLE") {
					t.Fatalf("common q=%q sort=%s unexpectedly used FTS5: %s", commonQ, tc.sort, plan)
				}
				assertListPlan(t, false, fmt.Sprintf("common q=%q sort=%s", commonQ, tc.sort), plan, tc.index, false)
			}
		}
	}
	if !isPG || pgHasTrgm {
		spMid, err := lib.resolveSourceSearchPlan(ctx, "midgrp", sourceSearchProbeLimit)
		if err != nil {
			t.Fatalf("resolveSourceSearchPlan(midgrp, 50k): %v", err)
		}
		if !spMid.singleShot {
			t.Fatalf("resolveSourceSearchPlan(midgrp, 50k).singleShot = false, want true for %d < %d", midCount, sourceSearchProbeLimit)
		}
		midSQL, midArgs := lib.buildSourceSingleShotQuery(spMid, ListQuery{Q: "midgrp", Sort: SortSource, Limit: 50})
		midPlan := explainListPlan(t, ctx, db, midSQL, midArgs...)
		assertTrigramSearchPlan(t, isPG, "mid-selectivity sort=source single-shot q=\"midgrp\"", midPlan)

		overLimit := sourceSearchProbeLimit
		if !isPG {
			overLimit = sqliteFTSProbeLimit // 4,000 >= 2,000 on SQLite; 50,000 >= 50,000 on PG
		}
		spOver, err := lib.resolveSourceSearchPlan(ctx, "1080p", overLimit)
		if err != nil {
			t.Fatalf("resolveSourceSearchPlan(1080p, %d): %v", overLimit, err)
		}
		if spOver.singleShot || spOver.useFTS {
			t.Fatalf("resolveSourceSearchPlan(1080p, %d) unexpectedly used singleShot/FTS: %+v", overLimit, spOver)
		}
		overSQL, overArgs := lib.buildSourceBucketQueryWithPlan(spOver, "idx-a", "", ListQuery{
			Q:     "1080p",
			Sort:  SortSource,
			Desc:  false,
			Limit: 50,
		}, 51)
		overPlan := explainListPlan(t, ctx, db, overSQL, overArgs...)
		if isPG && strings.Contains(overPlan, vaultNameTrgmIndex) {
			t.Fatalf("over-limit sort=source fallback unexpectedly used %s:\n%s", vaultNameTrgmIndex, overPlan)
		}
		if !isPG && (strings.Contains(overPlan, "vault_releases_fts") || strings.Contains(overPlan, "VIRTUAL TABLE")) {
			t.Fatalf("over-limit sort=source fallback unexpectedly used FTS5: %s", overPlan)
		}
		assertListPlan(t, isPG, "over-limit sort=source fallback q=\"1080p\"", overPlan, "vault_list_source", true)

		// Verify probe cache stores exact/upgraded counts (and on PG probes full escaped h_264).
		lib.searchProbeMu.Lock()
		entRare, okRare := lib.searchProbe["zxqneedle"]
		entMid, okMid := lib.searchProbe["midgrp"]
		entH264, okH264 := lib.searchProbe["h_264"]
		entCommon, okCommon := lib.searchProbe["1080p"]
		lib.searchProbeMu.Unlock()
		if !okRare || entRare.count != 2 {
			t.Fatalf("searchProbe[zxqneedle] = (%+v, %v), want count=2", entRare, okRare)
		}
		if !okMid || entMid.count != midCount || entMid.limit < sourceSearchProbeLimit {
			t.Fatalf("searchProbe[midgrp] = (%+v, %v), want count=%d limit>=%d", entMid, okMid, midCount, sourceSearchProbeLimit)
		}
		if !okCommon || entCommon.count != overLimit {
			t.Fatalf("searchProbe[1080p] = (%+v, %v), want count=%d", entCommon, okCommon, overLimit)
		}
		if isPG && (!okH264 || entH264.count != 0) {
			t.Fatalf("PG searchProbe[h_264] = (%+v, %v), want count=0 (full escaped pattern)", entH264, okH264)
		}
	}

	// 3. Functional correctness across 3+ char, short (<3 char), Unicode, literal wildcard, and paginated searches.
	cases := []struct {
		q    string
		want []string
	}{
		{"zxqneedle", []string{"ZxqNeedle.Alpha.2025", "ZxqNeedle.Beta.2024"}},
		{"ZXQNEEDLE", []string{"ZxqNeedle.Alpha.2025", "ZxqNeedle.Beta.2024"}},
		{"zx", []string{"ZxqNeedle.Alpha.2025", "ZxqNeedle.Beta.2024"}},
		{"éclair", []string{"Éclair.Rare_Tag.2025"}},
		{"eclair", []string{"Éclair.Rare_Tag.2025"}},
		{"rare_tag", []string{"Éclair.Rare_Tag.2025"}},
		{"rarextag", nil},
		{"h_1080p", nil},
		{"h_264", nil},
		{"50%", []string{"Q9.Short_Hit.50%.0%.O.A_B.100%.2025"}},
		{"0%.o", []string{"Q9.Short_Hit.50%.0%.O.A_B.100%.2025"}},
		{"a_b", []string{"Q9.Short_Hit.50%.0%.O.A_B.100%.2025"}},
		{"100%", []string{"Q9.Short_Hit.50%.0%.O.A_B.100%.2025"}},
		{"q9", []string{"Q9.Short_Hit.50%.0%.O.A_B.100%.2025"}},
		{"война", []string{"ВОЙНА.Rare.2025"}},
		{"ωμέγα", []string{"Ωμέγα.Rare.2025"}},
		{"ωμεγα", []string{"Ωμέγα.Rare.2025"}},
	}
	for _, tc := range cases {
		res, err := pl.ListPage(ctx, ListQuery{Q: tc.q, Sort: SortName, Desc: false, Limit: 20})
		if err != nil {
			t.Fatalf("ListPage(q=%q): %v", tc.q, err)
		}
		var got []string
		for _, e := range res.Entries {
			got = append(got, e.Name)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("ListPage(q=%q) = %v, want %v", tc.q, got, tc.want)
		}
		legacy, err := lister.List(ctx, tc.q, "", nil, 20, "")
		if err != nil {
			t.Fatalf("List(q=%q): %v", tc.q, err)
		}
		if len(legacy) != len(tc.want) {
			t.Fatalf("List(q=%q) returned %d rows, want %d", tc.q, len(legacy), len(tc.want))
		}
	}

	// Paginate 2 matches with Limit=1 to verify cursor seeking combined with trigram search.
	page1, err := pl.ListPage(ctx, ListQuery{Q: "zxqneedle", Sort: SortName, Desc: false, Limit: 1})
	if err != nil || len(page1.Entries) != 1 || page1.Entries[0].Name != "ZxqNeedle.Alpha.2025" || page1.NextCursor == "" {
		t.Fatalf("paginated trigram page1 = (%+v, %v)", page1, err)
	}
	page2, err := pl.ListPage(ctx, ListQuery{Q: "zxqneedle", Sort: SortName, Desc: false, Limit: 1, Cursor: page1.NextCursor})
	if err != nil || len(page2.Entries) != 1 || page2.Entries[0].Name != "ZxqNeedle.Beta.2024" || page2.NextCursor != "" {
		t.Fatalf("paginated trigram page2 = (%+v, %v)", page2, err)
	}

	// Paginate SortSource across multiple source buckets (display names invert raw IDs):
	// selective single-shot ("zxqneedle"), short 2-char bucket-walk ("zx"),
	// mid-selectivity cached single-shot ("midgrp"), over-limit bucket-walk ("1080p"), and 0-match wildcard ("h_264").
	srcNames := map[string]string{"idx-b": "Indexer A", "idx-a": "Indexer B"}
	for _, searchQ := range []string{"zxqneedle", "zx"} {
		for _, tc := range []struct {
			desc  bool
			first string
			last  string
		}{
			{false, "ZxqNeedle.Beta.2024", "ZxqNeedle.Alpha.2025"},
			{true, "ZxqNeedle.Alpha.2025", "ZxqNeedle.Beta.2024"},
		} {
			sp1, err := pl.ListPage(ctx, ListQuery{Q: searchQ, Sort: SortSource, Desc: tc.desc, Limit: 1, SourceNames: srcNames})
			if err != nil || len(sp1.Entries) != 1 || sp1.Entries[0].Name != tc.first || sp1.NextCursor == "" {
				t.Fatalf("SortSource q=%q desc=%v page1 = (%+v, %v), want %s", searchQ, tc.desc, sp1, err, tc.first)
			}
			sp2, err := pl.ListPage(ctx, ListQuery{Q: searchQ, Sort: SortSource, Desc: tc.desc, Limit: 1, Cursor: sp1.NextCursor, SourceNames: srcNames})
			if err != nil || len(sp2.Entries) != 1 || sp2.Entries[0].Name != tc.last || sp2.NextCursor != "" {
				t.Fatalf("SortSource q=%q desc=%v page2 = (%+v, %v), want %s", searchQ, tc.desc, sp2, err, tc.last)
			}
		}
	}
	for _, qTerm := range []string{"midgrp", "1080p"} {
		p1, err := pl.ListPage(ctx, ListQuery{Q: qTerm, Sort: SortSource, Desc: false, Limit: 25, SourceNames: srcNames})
		if err != nil || len(p1.Entries) != 25 || p1.NextCursor == "" {
			t.Fatalf("SortSource %s asc page1 = (len=%d next=%q err=%v)", qTerm, len(p1.Entries), p1.NextCursor, err)
		}
		p2, err := pl.ListPage(ctx, ListQuery{Q: qTerm, Sort: SortSource, Desc: false, Limit: 25, Cursor: p1.NextCursor, SourceNames: srcNames})
		if err != nil || len(p2.Entries) != 25 || p2.NextCursor == "" {
			t.Fatalf("SortSource %s asc page2 = (len=%d next=%q err=%v)", qTerm, len(p2.Entries), p2.NextCursor, err)
		}
		if p1.Entries[0].Source != "idx-b" || p2.Entries[0].Source != "idx-b" || p2.Entries[0].Key <= p1.Entries[24].Key {
			t.Fatalf("SortSource %s asc pagination order invalid: p1_last=(%s,%s) p2_first=(%s,%s)",
				qTerm, p1.Entries[24].Source, p1.Entries[24].Key, p2.Entries[0].Source, p2.Entries[0].Key)
		}
		d1, err := pl.ListPage(ctx, ListQuery{Q: qTerm, Sort: SortSource, Desc: true, Limit: 25, SourceNames: srcNames})
		if err != nil || len(d1.Entries) != 25 || d1.NextCursor == "" {
			t.Fatalf("SortSource %s desc page1 = (len=%d next=%q err=%v)", qTerm, len(d1.Entries), d1.NextCursor, err)
		}
		d2, err := pl.ListPage(ctx, ListQuery{Q: qTerm, Sort: SortSource, Desc: true, Limit: 25, Cursor: d1.NextCursor, SourceNames: srcNames})
		if err != nil || len(d2.Entries) != 25 || d2.NextCursor == "" {
			t.Fatalf("SortSource %s desc page2 = (len=%d next=%q err=%v)", qTerm, len(d2.Entries), d2.NextCursor, err)
		}
		if d2.Entries[0].Key >= d1.Entries[24].Key && sourceSortKey(d2.Entries[0].Source, srcNames) == sourceSortKey(d1.Entries[24].Source, srcNames) {
			t.Fatalf("SortSource %s desc pagination order invalid: d1_last=(%s,%s) d2_first=(%s,%s)",
				qTerm, d1.Entries[24].Source, d1.Entries[24].Key, d2.Entries[0].Source, d2.Entries[0].Key)
		}
	}
	noMatchSrc, err := pl.ListPage(ctx, ListQuery{Q: "h_264", Sort: SortSource, Desc: false, Limit: 10, SourceNames: srcNames})
	if err != nil || len(noMatchSrc.Entries) != 0 || noMatchSrc.NextCursor != "" {
		t.Fatalf("SortSource wildcard h_264 = (%+v, %v), want empty", noMatchSrc, err)
	}

	// Verify single-shot SortSource cached the sorted key lists across pages/directions and stays bounded.
	if !isPG || pgHasTrgm {
		midCacheKey := makeSourceSortCacheKey(ListQuery{Q: "midgrp", SourceNames: srcNames})
		rareCacheKey := makeSourceSortCacheKey(ListQuery{Q: "zxqneedle", SourceNames: srcNames})
		lib.sourceCacheMu.Lock()
		midEnt, okMidCache := lib.sourceCache[midCacheKey]
		rareEnt, okRareCache := lib.sourceCache[rareCacheKey]
		cachedRows := lib.sourceCacheRows
		lib.sourceCacheMu.Unlock()
		if !okRareCache || len(rareEnt.items) != 2 {
			t.Fatalf("sourceCache[zxqneedle] = (len=%d, ok=%v), want len=2", len(rareEnt.items), okRareCache)
		}
		if !okMidCache || len(midEnt.items) != midCount {
			t.Fatalf("sourceCache[midgrp] = (len=%d, ok=%v), want len=%d", len(midEnt.items), okMidCache, midCount)
		}
		if cachedRows > sourceSortCacheMaxRows {
			t.Fatalf("sourceCacheRows = %d, exceeds bound %d", cachedRows, sourceSortCacheMaxRows)
		}
	}

	// 4. Verify PostgreSQL fallback when vault_list_name_trgm is absent (e.g. server without pg_trgm).
	if isPG && pgHasTrgm {
		dropTx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dropTx.ExecContext(ctx, `DROP INDEX vault_list_name_trgm`); err != nil {
			dropTx.Rollback()
			t.Fatal(err)
		}
		query, args, _, _, err := lib.buildListPageQuery(ctx, ListQuery{Q: "zxqneedle", Sort: SortName, Desc: false, Limit: 10})
		if err != nil {
			dropTx.Rollback()
			t.Fatal(err)
		}
		rows, err := dropTx.QueryContext(ctx, query, args...)
		if err != nil {
			dropTx.Rollback()
			t.Fatalf("pg fallback query without vault_list_name_trgm: %v", err)
		}
		var names []string
		for rows.Next() {
			row, err := scanPageRow(rows)
			if err != nil {
				rows.Close()
				dropTx.Rollback()
				t.Fatal(err)
			}
			names = append(names, row.entry.Name)
		}
		rows.Close()
		dropTx.Rollback()
		want := []string{"ZxqNeedle.Alpha.2025", "ZxqNeedle.Beta.2024"}
		if !slices.Equal(names, want) {
			t.Fatalf("pg fallback without trigram index = %v, want %v", names, want)
		}
	}

	// 5. Verify UPDATE trigger keeps FTS5 / GIN in sync on OwnerMatch rename, caches invalidate, plus SQLite FTS5 integrity-check.
	genBefore := lib.searchProbeGen.Load()
	doc := strings.Replace(fixture, "aa@a", "zxq1@a", 1)
	if _, err := s.Put(ctx, PutRequest{
		NZB:        []byte(doc),
		Source:     "idx-a",
		OwnerMatch: true,
		Release:    core.Release{ID: "rel-zxq1", IndexerID: "idx-a", Name: "ZxqRenamed.Alpha.2025", Size: 2048},
	}); err != nil {
		t.Fatalf("rename Put: %v", err)
	}
	if lib.searchProbeGen.Load() <= genBefore {
		t.Fatalf("searchProbeGen did not advance after Put: before=%d after=%d", genBefore, lib.searchProbeGen.Load())
	}
	lib.sourceCacheMu.Lock()
	remainingCacheEntries, remainingCacheRows := len(lib.sourceCache), lib.sourceCacheRows
	lib.sourceCacheMu.Unlock()
	if remainingCacheEntries != 0 || remainingCacheRows != 0 {
		t.Fatalf("sourceCache not cleared on Put: entries=%d rows=%d", remainingCacheEntries, remainingCacheRows)
	}
	resOld, err := pl.ListPage(ctx, ListQuery{Q: "zxqneedle", Sort: SortName, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(resOld.Entries) != 1 || resOld.Entries[0].Key != targetKeys["zxq2"] {
		t.Fatalf("after rename, q=zxqneedle returned %+v, want only zxq2", resOld.Entries)
	}
	resNew, err := pl.ListPage(ctx, ListQuery{Q: "zxqrenamed", Sort: SortName, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(resNew.Entries) != 1 || resNew.Entries[0].Key != targetKeys["zxq1"] {
		t.Fatalf("after rename, q=zxqrenamed returned %+v, want zxq1", resNew.Entries)
	}
	if !isPG {
		if _, err := db.ExecContext(ctx, `INSERT INTO vault_releases_fts(vault_releases_fts) VALUES('integrity-check')`); err != nil {
			t.Fatalf("vault_releases_fts integrity-check failed: %v", err)
		}
	}

	// 6. Verify background concurrent PG trigram builder recreates vault_list_name_trgm on a populated table.
	if isPG && pgHasTrgm {
		if _, err := db.ExecContext(ctx, `DROP INDEX `+vaultNameTrgmIndex); err != nil {
			t.Fatalf("drop %s: %v", vaultNameTrgmIndex, err)
		}
		valid, err := store.PostgresIndexValid(ctx, db, vaultNameTrgmIndex)
		if err != nil || valid {
			t.Fatalf("after drop, PostgresIndexValid = (%v, %v), want (false, nil)", valid, err)
		}
		// Drive the real retry loop: TryPostgresIndexBuild uses a 500ms lock_timeout
		// and DB-wide advisory lock, so parallel PG test suites in the same database
		// can legitimately defer individual attempts with (false, nil).
		const maxBuildAttempts = 120
		var buildErr error
		retries := 0
		runPostgresSearchIndexes(ctx, db, nil, func(ctx context.Context, attempt int, err error) bool {
			retries = attempt
			if err != nil {
				buildErr = err
				return false
			}
			if attempt >= maxBuildAttempts {
				return false
			}
			timer := time.NewTimer(50 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				buildErr = ctx.Err()
				return false
			case <-timer.C:
				return true
			}
		})
		if buildErr != nil {
			t.Fatalf("runPostgresSearchIndexes failed after %d attempt(s): %v", retries, buildErr)
		}
		valid, err = store.PostgresIndexValid(ctx, db, vaultNameTrgmIndex)
		if err != nil || !valid {
			t.Fatalf("after concurrent build (%d retry attempt(s)), PostgresIndexValid = (%v, %v), want (true, nil)", retries, valid, err)
		}
	}
}

func TestListPageSourceCacheInvalidation(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	isPG := store.DialectOf(db) == store.Postgres
	pgHasTrgm := false
	if isPG {
		var err error
		pgHasTrgm, err = store.PostgresIndexValid(ctx, db, vaultNameTrgmIndex)
		if err != nil {
			t.Fatalf("PostgresIndexValid(%s): %v", vaultNameTrgmIndex, err)
		}
	}
	expectCached := !isPG || pgHasTrgm

	now := time.Unix(1_700_000_000, 0)
	nowFn := func() time.Time { return now }
	s1, err := Open(ctx, Options{Dir: t.TempDir(), DB: db, Now: nowFn})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, Options{Dir: t.TempDir(), DB: db, Now: nowFn})
	if err != nil {
		t.Fatal(err)
	}
	lib1 := s1.(*library)
	pl1 := s1.(PageLister)

	putNZB := func(st Store, tag, name, source string) Key {
		t.Helper()
		now = now.Add(time.Minute)
		doc := strings.Replace(fixture, "aa@a", tag+"@a", 1)
		k, err := st.Put(ctx, PutRequest{
			NZB:     []byte(doc),
			Source:  source,
			Release: core.Release{ID: "rel-" + tag, IndexerID: source, Name: name, Size: 2048},
		})
		if err != nil {
			t.Fatalf("Put(%s): %v", tag, err)
		}
		return k
	}

	srcNames := map[string]string{
		"idx-a":          "Indexer A",
		"idx-b":          "Indexer B",
		"idx-m":          "Mid Indexer",
		ArrPendingSource: "Alpha Pending",
		"import:arr":     "Zulu Retained",
	}

	// 1. MarkHealth invalidates filtered SortSource cache immediately (no stale row or short page).
	k1 := putNZB(s1, "mh1", "SrcCache.One.2025", "idx-a")
	k2 := putNZB(s1, "mh2", "SrcCache.Two.2025", "idx-a")
	k3 := putNZB(s1, "mh3", "SrcCache.Three.2025", "idx-b")
	for _, k := range []Key{k1, k2, k3} {
		if err := s1.MarkHealth(ctx, k, HealthOK); err != nil {
			t.Fatalf("MarkHealth(%s, OK): %v", k, err)
		}
	}
	okHealth := HealthOK
	filteredQ := ListQuery{Q: "srccache", Sort: SortSource, Health: &okHealth, Limit: 2, SourceNames: srcNames}
	page, err := pl1.ListPage(ctx, filteredQ)
	if err != nil || len(page.Entries) != 2 {
		t.Fatalf("initial filtered SortSource = (len=%d, err=%v), want 2", len(page.Entries), err)
	}
	if expectCached {
		lib1.sourceCacheMu.Lock()
		_, cached := lib1.sourceCache[makeSourceSortCacheKey(filteredQ)]
		lib1.sourceCacheMu.Unlock()
		if !cached {
			t.Fatalf("expected filtered SortSource query to populate sourceCache")
		}
	}
	genBefore := lib1.searchProbeGen.Load()
	dbGenBefore, ok := lib1.dbSearchGen(ctx)
	if !ok {
		t.Fatalf("dbSearchGen unavailable after migration 10")
	}
	if err := s1.MarkHealth(ctx, k1, HealthDead); err != nil {
		t.Fatalf("MarkHealth(%s, Dead): %v", k1, err)
	}
	if lib1.searchProbeGen.Load() <= genBefore {
		t.Fatalf("MarkHealth did not advance searchProbeGen")
	}
	if dbGenAfter, ok := lib1.dbSearchGen(ctx); !ok || dbGenAfter <= dbGenBefore {
		t.Fatalf("MarkHealth did not advance vault_search_gen: before=%d after=%d ok=%v", dbGenBefore, dbGenAfter, ok)
	}
	page, err = pl1.ListPage(ctx, filteredQ)
	if err != nil || len(page.Entries) != 2 {
		t.Fatalf("post-MarkHealth filtered SortSource = (len=%d, err=%v), want 2", len(page.Entries), err)
	}
	for _, e := range page.Entries {
		if e.Key == k1 || e.Health != HealthOK {
			t.Fatalf("post-MarkHealth returned stale row: %+v", e)
		}
	}

	// 2. RetainArrStream changes source via standalone tx helper -> DB trigger bumps gen and re-sorts.
	kPending := putNZB(s1, "arrp", "ArrRetain.Pending.2025", ArrPendingSource)
	kMid := putNZB(s1, "arrm", "ArrRetain.Mid.2025", "idx-m")
	arrQ := ListQuery{Q: "arrretain", Sort: SortSource, Limit: 10, SourceNames: srcNames}
	arrPage, err := pl1.ListPage(ctx, arrQ)
	if err != nil || len(arrPage.Entries) != 2 || arrPage.Entries[0].Key != kPending {
		t.Fatalf("pre-RetainArrStream = (%+v, %v), want pending first", arrPage.Entries, err)
	}
	dbGenBefore, _ = lib1.dbSearchGen(ctx)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RetainArrStream(ctx, tx, kPending); err != nil {
		tx.Rollback()
		t.Fatalf("RetainArrStream: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if dbGenAfter, ok := lib1.dbSearchGen(ctx); !ok || dbGenAfter <= dbGenBefore {
		t.Fatalf("RetainArrStream did not advance vault_search_gen: before=%d after=%d ok=%v", dbGenBefore, dbGenAfter, ok)
	}
	arrPage, err = pl1.ListPage(ctx, arrQ)
	if err != nil || len(arrPage.Entries) != 2 || arrPage.Entries[0].Key != kMid || arrPage.Entries[1].Key != kPending || arrPage.Entries[1].Source != "import:arr" {
		t.Fatalf("post-RetainArrStream = (%+v, %v), want mid then retained", arrPage.Entries, err)
	}
	// No-op RetainArrStream (source already 'import:arr') and no-op MarkHealth must NOT bump vault_search_gen.
	dbGenNoOp, _ := lib1.dbSearchGen(ctx)
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RetainArrStream(ctx, tx, kPending); err != nil {
		tx.Rollback()
		t.Fatalf("repeat RetainArrStream: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s1.MarkHealth(ctx, k3, HealthOK); err != nil {
		t.Fatalf("no-op MarkHealth: %v", err)
	}
	if dbGenAfterNoOp, ok := lib1.dbSearchGen(ctx); !ok || dbGenAfterNoOp != dbGenNoOp {
		t.Fatalf("no-op updates bumped vault_search_gen: before=%d after=%d ok=%v", dbGenNoOp, dbGenAfterNoOp, ok)
	}
	if isPG {
		// On PostgreSQL, deferred constraint triggers bump vault_search_gen at most once per
		// transaction at COMMIT and never deadlock concurrent multi-row writers.
		kMulti1 := putNZB(s1, "mp1", "MultiTx.One.2025", ArrPendingSource)
		kMulti2 := putNZB(s1, "mp2", "MultiTx.Two.2025", ArrPendingSource)
		ordered := []Key{kMulti1, kMulti2}
		slices.Sort(ordered)
		dbGenMulti, _ := lib1.dbSearchGen(ctx)
		tx, err = db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range ordered {
			if err := RetainArrStream(ctx, tx, k); err != nil {
				tx.Rollback()
				t.Fatalf("multi RetainArrStream(%s): %v", k, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if dbGenAfterMulti, ok := lib1.dbSearchGen(ctx); !ok || dbGenAfterMulti != dbGenMulti+1 {
			t.Fatalf("PG 2-row tx bumped vault_search_gen by %d, want 1", dbGenAfterMulti-dbGenMulti)
		}
		var wg sync.WaitGroup
		errCh := make(chan error, 3)
		for worker := 0; worker < 2; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for iter := 0; iter < 20; iter++ {
					wtx, err := db.BeginTx(ctx, nil)
					if err != nil {
						errCh <- err
						return
					}
					for _, k := range ordered {
						if _, err := wtx.ExecContext(ctx, `UPDATE vault_releases SET source=? WHERE key=?`, fmt.Sprintf("idx-w-%d", iter%2), k); err != nil {
							wtx.Rollback()
							errCh <- err
							return
						}
					}
					if err := wtx.Commit(); err != nil {
						errCh <- err
						return
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 20; iter++ {
				h := HealthOK
				if iter%2 == 1 {
					h = HealthDead
				}
				if err := s2.MarkHealth(ctx, ordered[1], h); err != nil {
					errCh <- err
					return
				}
			}
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent PG writers failed (deadlock?): %v", err)
		}
	}

	// 3. Cross-instance writes (s2 on the same DB) invalidate s1 via DB generation without waiting for any TTL.
	page, err = pl1.ListPage(ctx, filteredQ)
	if err != nil || len(page.Entries) != 2 {
		t.Fatalf("pre-cross-instance filtered SortSource = (len=%d, err=%v), want 2", len(page.Entries), err)
	}
	k4 := putNZB(s2, "mh4", "SrcCache.Four.2025", "idx-b")
	if err := s2.MarkHealth(ctx, k4, HealthOK); err != nil {
		t.Fatalf("s2.MarkHealth(k4, OK): %v", err)
	}
	if err := s2.MarkHealth(ctx, k2, HealthDead); err != nil {
		t.Fatalf("s2.MarkHealth(k2, Dead): %v", err)
	}
	page, err = pl1.ListPage(ctx, filteredQ)
	if err != nil || len(page.Entries) != 2 {
		t.Fatalf("post-cross-instance SortSource = (len=%d, err=%v), want 2 (k3, k4)", len(page.Entries), err)
	}
	gotKeys := []Key{page.Entries[0].Key, page.Entries[1].Key}
	if slices.Contains(gotKeys, k2) || !slices.Contains(gotKeys, k3) || !slices.Contains(gotKeys, k4) {
		t.Fatalf("post-cross-instance keys = %v, want {k3=%s, k4=%s} without k2=%s", gotKeys, k3, k4, k2)
	}

	// 4. Hydration re-check catches a stale cached key list (wrong health / wrong label / missing) and retries fresh.
	if expectCached {
		cacheKey := makeSourceSortCacheKey(filteredQ)
		curDBGen, _ := lib1.dbSearchGen(ctx)
		curLocalGen := lib1.searchProbeGen.Load()
		lib1.storeSourceSortKeys(cacheKey, []sourcedKey{
			{key: k1, label: "indexer a"},                 // HealthDead in DB -> must not surface
			{key: Key("missing-key"), label: "indexer a"}, // does not exist -> must not shorten page
			{key: k3, label: "wrong label"},               // source label mismatch -> must retry fresh
			{key: k4, label: "indexer b"},
		}, curLocalGen, curDBGen)
		page, err = pl1.ListPage(ctx, filteredQ)
		if err != nil || len(page.Entries) != 2 {
			t.Fatalf("hydration retry SortSource = (len=%d, err=%v), want 2", len(page.Entries), err)
		}
		for _, e := range page.Entries {
			if e.Health != HealthOK || e.Key == k1 {
				t.Fatalf("hydration retry surfaced invalid row: %+v", e)
			}
		}
	}

	// 5. SetLayout eviction clears sourceCache and prevents short pages when a cached row is evicted.
	dbEvict := store.OpenTest(t)
	sEvict, err := Open(ctx, Options{Dir: t.TempDir(), DB: dbEvict, Now: nowFn})
	if err != nil {
		t.Fatal(err)
	}
	libEvict := sEvict.(*library)
	plEvict := sEvict.(PageLister)
	kl1 := putNZB(sEvict, "lay1", "EvictLay.One.2025", "idx-a")
	kl2 := putNZB(sEvict, "lay2", "EvictLay.Two.2025", "idx-a")
	kl3 := putNZB(sEvict, "lay3", "EvictLay.Three.2025", "idx-b")
	layQ := ListQuery{Q: "evictlay", Sort: SortSource, Limit: 2, SourceNames: srcNames}
	layPage, err := plEvict.ListPage(ctx, layQ)
	if err != nil || len(layPage.Entries) != 2 || layPage.NextCursor == "" {
		t.Fatalf("pre-SetLayout SortSource = (len=%d next=%q err=%v)", len(layPage.Entries), layPage.NextCursor, err)
	}
	var totalLen int64
	if err := dbEvict.QueryRowContext(ctx, `SELECT COALESCE(sum(len),0) FROM vault_releases WHERE dead=0`).Scan(&totalLen); err != nil {
		t.Fatal(err)
	}
	// Cap leaves room for kl2+kl3 but forces SetLayout(kl3) to evict the oldest record (kl1).
	sEvict.(Capper).SetCapBytes(totalLen - 1)
	genBefore = libEvict.searchProbeGen.Load()
	dbGenBefore, _ = libEvict.dbSearchGen(ctx)
	if err := sEvict.SetLayout(ctx, kl3, Layout{
		Container:     "raw",
		Members:       []Member{{Name: "EvictLay.Three.2025.mkv", Size: 2048}},
		FirstArticles: map[int][]byte{0: []byte("hdr")},
	}); err != nil {
		t.Fatalf("SetLayout: %v", err)
	}
	sEvict.(Capper).SetCapBytes(0)
	if libEvict.searchProbeGen.Load() <= genBefore {
		t.Fatalf("SetLayout did not advance searchProbeGen")
	}
	if dbGenAfter, ok := libEvict.dbSearchGen(ctx); !ok || dbGenAfter <= dbGenBefore {
		t.Fatalf("SetLayout eviction did not advance vault_search_gen: before=%d after=%d ok=%v", dbGenBefore, dbGenAfter, ok)
	}
	layPage, err = plEvict.ListPage(ctx, layQ)
	if err != nil || len(layPage.Entries) != 2 || layPage.NextCursor != "" {
		t.Fatalf("post-SetLayout SortSource = (len=%d next=%q err=%v), want exact 2-row page [kl2, kl3]", len(layPage.Entries), layPage.NextCursor, err)
	}
	if layPage.Entries[0].Key != kl2 || layPage.Entries[1].Key != kl3 {
		t.Fatalf("post-SetLayout keys = [%s, %s], want [%s, %s] (kl1=%s evicted)", layPage.Entries[0].Key, layPage.Entries[1].Key, kl2, kl3, kl1)
	}

	// 6. MigrateDir eviction invalidates sourceCache.
	legacyDir := t.TempDir()
	legacyDoc := strings.Replace(fixture, "aa@a", "mig1@a", 1)
	if err := os.WriteFile(filepath.Join(legacyDir, "legacy-mig1.nzb"), []byte(legacyDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pl1.ListPage(ctx, filteredQ); err != nil {
		t.Fatal(err)
	}
	genBefore = lib1.searchProbeGen.Load()
	if err := s1.(Migrator).MigrateDir(ctx, legacyDir); err != nil {
		t.Fatalf("MigrateDir: %v", err)
	}
	if lib1.searchProbeGen.Load() <= genBefore {
		t.Fatalf("MigrateDir did not advance searchProbeGen")
	}
	lib1.sourceCacheMu.Lock()
	cacheLen := len(lib1.sourceCache)
	lib1.sourceCacheMu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("MigrateDir left %d entries in sourceCache", cacheLen)
	}

	// 7. When DB generation is unavailable, sourceCache is skipped rather than caching unversioned keys.
	dbNoGen := store.OpenTest(t)
	sNoGen, err := Open(ctx, Options{Dir: t.TempDir(), DB: dbNoGen, Now: nowFn})
	if err != nil {
		t.Fatal(err)
	}
	putNZB(sNoGen, "ng1", "NoGenTag.One.2025", "idx-a")
	putNZB(sNoGen, "ng2", "NoGenTag.Two.2025", "idx-b")
	if _, err := dbNoGen.ExecContext(ctx, `DELETE FROM vault_search_gen`); err != nil {
		t.Fatalf("clear vault_search_gen: %v", err)
	}
	libNoGen := sNoGen.(*library)
	if _, ok := libNoGen.dbSearchGen(ctx); ok {
		t.Fatalf("expected dbSearchGen=false when vault_search_gen row is absent")
	}
	ngPage, err := sNoGen.(PageLister).ListPage(ctx, ListQuery{Q: "nogentag", Sort: SortSource, Limit: 10, SourceNames: srcNames})
	if err != nil || len(ngPage.Entries) != 2 {
		t.Fatalf("no-gen SortSource = (len=%d, err=%v), want 2", len(ngPage.Entries), err)
	}
	libNoGen.sourceCacheMu.Lock()
	noGenCached := len(libNoGen.sourceCache)
	libNoGen.sourceCacheMu.Unlock()
	if noGenCached != 0 {
		t.Fatalf("sourceCache populated %d entries when DB generation was unavailable", noGenCached)
	}
}
