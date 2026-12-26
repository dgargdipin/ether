package debrid

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The check for other claims looks up the item and the hash through their
// indexes, on SQLite and PostgreSQL: with many claims on one account the
// plan searches one index on the item's kind and id and one on the hash,
// never every claim of the account. Planner text is not compared beyond
// the columns each search is bounded by.
func TestRemovalOtherClaimsQueryUsesIndexes(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3000 {
		account := "fp-x"
		if i%10 == 0 {
			account = "fp-other"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, item_id, item_kind)
VALUES (?, 'rd', 'realdebrid', ?, ?, 'i', 'trial', 'acked', ?, ?, 'torrent')`, fmt.Sprintf("c%d", i), account, fmt.Sprintf("%040x", i), int64(i), fmt.Sprintf("i%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	query, args := othersCommittedQuery, othersCommittedArgs("fp-x", "c1", itemTorrent, "i5", testHash, 1500)
	// Without planner statistics (a database nobody analyzed) and with.
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			if _, err := db.ExecContext(ctx, `ANALYZE debrid_claims`); err != nil {
				t.Fatal(err)
			}
		}
		searches := indexSearches(t, db, query, args, "debrid_claims")["debrid_claims"]
		// The item's search must name its kind as well: an index search
		// bounded by the account alone reads every claim of the account.
		var item, hash bool
		for _, s := range searches {
			s = strings.ReplaceAll(s, " ", "")
			item = item || strings.Contains(s, "item_kind=") && strings.Contains(s, "item_id=")
			hash = hash || strings.Contains(s, "info_hash=")
		}
		if !item || !hash {
			t.Fatalf("analyzed %v: index searches %q, want one on the item's kind and id and one on the hash", analyzed, searches)
		}
	}
}

// Keep's read of a delete that began (RemovalStarted) searches the item
// index by the account, the kind and the id in all its lookups, never
// every claim of the account. The account also holds a long history of
// TorBox queued entries (no item id, a queue id each): the queued lookup
// names that kind and the empty id as literals, and its partial index on
// the account and the queue id serves it.
func TestRemovalStartedQueryUsesIndex(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3000 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, item_id, item_kind)
VALUES (?, 'rd', 'realdebrid', 'fp-x', ?, 'i', 'trial', 'acked', ?, ?, 'torrent')`, fmt.Sprintf("c%d", i), fmt.Sprintf("%040x", i), int64(i), fmt.Sprintf("i%d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, item_id, item_kind, alt_id)
VALUES (?, 'tb', 'torbox', 'fp-x', ?, 'i', 'trial', 'acked', ?, '', 'queued', ?)`, fmt.Sprintf("q%d", i), fmt.Sprintf("%040x", i), int64(i), fmt.Sprintf("%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			if _, err := db.ExecContext(ctx, `ANALYZE debrid_claims`); err != nil {
				t.Fatal(err)
			}
		}
		searches := indexSearches(t, db, removalStartedQuery, removalStartedArgs("fp-x", "i5"), "debrid_claims")["debrid_claims"]
		// Every item lookup searches the account, the kind and the id; the
		// queued entry's lookup searches the account and the queue id on
		// its partial index, so a long queued history costs nothing.
		items, queued := 0, 0
		for _, s := range searches {
			s = strings.ReplaceAll(s, " ", "")
			switch {
			case strings.Contains(s, "account_fp=") && strings.Contains(s, "alt_id="):
				queued++
			case strings.Contains(s, "item_kind=") && strings.Contains(s, "item_id="):
				items++
			}
		}
		if items != len(removalItemKinds) || queued != 1 || len(searches) != items+queued {
			t.Fatalf("analyzed %v: index searches %q, want one per item kind on the kind and id and one on the queue id", analyzed, searches)
		}
	}
}

// The adoption check looks up a recorded torrent by its hash and a pending
// answer by its primary key, on SQLite and PostgreSQL: with many records
// of providers configured, disabled or removed, the plan searches the
// torrents by hash and the answers by account, hash and file key, never
// every record of a table and never a whole index.
func TestRemovalAdoptionQueryUsesIndexes(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "cleanup")
	db := store.OpenTest(t)
	svc := f.serviceAs(db, nil, "account", "off:account2", "elsewhere")
	ctx := t.Context()
	own, other := svc.entryByID("account").accountFP(), svc.entryByID("elsewhere").accountFP()
	providers := []string{"account", "account2", "elsewhere", "gone-1", "gone-2"}
	accounts := []string{own, other, accountFingerprint("realdebrid", testKey+"-gone")}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3000 {
		hash := fmt.Sprintf("%040x", i)
		// Every fifth torrent is a claim's placeholder: no id, never checked.
		id, checked := fmt.Sprintf("t%d", i), int64(i+1)
		if i%5 == 0 {
			id, checked = "", 0
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_torrents (provider_id, info_hash, torrent_id, cached, checked_at) VALUES (?, ?, ?, ?, ?)`,
			providers[i%len(providers)], hash, id, i%2, checked); err != nil {
			t.Fatal(err)
		}
		file, verdict := "", answerPending
		if i%3 == 0 {
			file, verdict = fmt.Sprintf("f%d", i), answerCold
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_answers (account, info_hash, file_key, verdict, torrent_id, files, expires_at) VALUES (?, ?, ?, ?, ?, 'null', ?)`,
			accounts[i%len(accounts)], hash, file, verdict, fmt.Sprintf("t%d", i), claimTestNow.Add(time.Duration(i)*time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	scope := claimTestScope(db, "realdebrid", true)
	scope.svc, scope.providerID, scope.accountFP, scope.hash = svc, "account", own, strings.ToUpper(fmt.Sprintf("%040x", 1500))
	query, args := scope.begin().adoptionQuery("t1500")
	if !strings.Contains(query, "NOT IN") {
		t.Fatalf("query %q does not read providers no longer configured", query)
	}
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			for _, table := range []string{"debrid_torrents", "debrid_answers"} {
				if _, err := db.ExecContext(ctx, `ANALYZE `+table); err != nil {
					t.Fatal(err)
				}
			}
		}
		searches := indexSearches(t, db, query, args, "debrid_torrents", "debrid_answers")
		t.Logf("analyzed %v: %q", analyzed, searches)
		if !bounded(searches["debrid_torrents"], "info_hash") {
			t.Errorf("analyzed %v: torrent searches %q, want one bounded by the hash", analyzed, searches["debrid_torrents"])
		}
		if !bounded(searches["debrid_answers"], "account", "info_hash", "file_key") {
			t.Errorf("analyzed %v: answer searches %q, want one on account, hash and file key", analyzed, searches["debrid_answers"])
		}
	}
}

// bounded reports a search whose condition names every column with an
// equality.
func bounded(searches []string, columns ...string) bool {
	for _, s := range searches {
		s = strings.NewReplacer(" ", "", "(", "", ")", "").Replace(s)
		all := true
		for _, c := range columns {
			all = all && strings.Contains(s, c+"=")
		}
		if all {
			return true
		}
	}
	return false
}

// indexSearches returns, per table, the conditions of the plan's index
// searches of the tables named, and fails the test on a scan of one of
// them: a table scan, or an index read not bounded by the index's leading
// column.
func indexSearches(t *testing.T, db *sql.DB, query string, args []any, tables ...string) map[string][]string {
	t.Helper()
	if store.DialectOf(db) == store.Postgres {
		return postgresIndexSearches(t, db, query, args, tables)
	}
	return sqliteIndexSearches(t, db, query, args, tables)
}

// sqliteIndexSearches reads EXPLAIN QUERY PLAN. A SEARCH lists only the
// index columns it is bounded by, leading column first; a skip-scan
// (ANY) and every SCAN read the whole table or index.
func sqliteIndexSearches(t *testing.T, db *sql.DB, query string, args []any, tables []string) map[string][]string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		for _, table := range tables {
			switch {
			case strings.HasPrefix(detail, "SCAN "+table+" ") || detail == "SCAN "+table:
				t.Errorf("plan scans %s: %q", table, detail)
			case strings.HasPrefix(detail, "SEARCH "+table+" ") && strings.Contains(detail, "ANY("):
				t.Errorf("plan skip-scans %s: %q", table, detail)
			case strings.HasPrefix(detail, "SEARCH "+table+" "):
				out[table] = append(out[table], detail)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// postgresIndexSearches reads EXPLAIN (FORMAT JSON). An index read counts
// as a search only when its condition bounds the index's leading column
// with an equality; anything else, or a sequential scan, reads the whole
// index or table.
func postgresIndexSearches(t *testing.T, db *sql.DB, query string, args []any, tables []string) map[string][]string {
	t.Helper()
	var doc string
	if err := db.QueryRowContext(t.Context(), `EXPLAIN (FORMAT JSON) `+query, args...).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	var plans []struct{ Plan map[string]any }
	if err := json.Unmarshal([]byte(doc), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("plan %s: %v", doc, err)
	}
	named := map[string]bool{}
	for _, table := range tables {
		named[table] = true
	}
	out := map[string][]string{}
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		kind, _ := n["Node Type"].(string)
		rel, _ := n["Relation Name"].(string)
		if kind == "Seq Scan" && named[rel] {
			t.Errorf("plan scans %s: %s", rel, doc)
		}
		if index, _ := n["Index Name"].(string); index != "" {
			var table, lead string
			if err := db.QueryRowContext(t.Context(), `SELECT c.relname, a.attname FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0] WHERE i.indexrelid = to_regclass(?)`, index).Scan(&table, &lead); err != nil {
				t.Fatalf("index %s: %v", index, err)
			}
			cond, _ := n["Index Cond"].(string)
			switch {
			case !named[table]:
			case !bounded([]string{cond}, lead):
				t.Errorf("plan reads all of %s (%s on %s): %s", index, cond, table, doc)
			default:
				out[table] = append(out[table], cond)
			}
		}
		children, _ := n["Plans"].([]any)
		for _, c := range children {
			if m, ok := c.(map[string]any); ok {
				walk(m)
			}
		}
	}
	walk(plans[0].Plan)
	return out
}
