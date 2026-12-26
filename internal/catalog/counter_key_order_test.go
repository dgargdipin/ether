package catalog

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// keyOrderedCounters are shared count rows with too many keys to queue and
// fold (#1729). Two writers may still meet on one of them, so each writer
// takes its rows in key order: a writer waits only for a writer holding a
// lower key, and that writer never waits for it.
var keyOrderedCounters = map[string]string{
	"catalog_person_names":         "person_tmdb",
	"catalog_studio_names":         "studio",
	"catalog_franchises":           "collection_id",
	"network_index_keyword_counts": "keyword",
	"catalog_owner_tag_counts":     "tag",
}

// TestKeyOrderedCounterWriters reads every installed PostgreSQL function
// that writes one of those tables and fails when one could take their rows
// out of key order:
//   - it runs from a statement trigger, never a row trigger, so one pass
//     covers every row a statement changes;
//   - its first statement on the table takes all of the rows it needs in
//     key order (INSERT … ORDER BY key ON CONFLICT, or SELECT … ORDER BY
//     key FOR UPDATE), and it does so once;
//   - its later statements on the table only revisit rows that first
//     statement already holds.
//
// SQLite has one writer at a time and needs no order.
func TestKeyOrderedCounterWriters(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("lock order applies to PostgreSQL")
	}
	ctx := t.Context()
	db := store.OpenTest(t)
	rows, err := db.QueryContext(ctx, `SELECT p.proname, p.prosrc,
		COALESCE((SELECT string_agg(c.relname || ':' || CASE WHEN tg.tgtype & 1 = 1 THEN 'row' ELSE 'statement' END, ',' ORDER BY c.relname)
			FROM pg_trigger tg JOIN pg_class c ON c.oid=tg.tgrelid WHERE tg.tgfoid=p.oid), '')
		FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
		WHERE n.nspname=current_schema() AND p.prolang=(SELECT oid FROM pg_language WHERE lanname='plpgsql')
		ORDER BY p.proname`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	writers := map[string]int{}
	for rows.Next() {
		var name, src, triggers string
		if err := rows.Scan(&name, &src, &triggers); err != nil {
			t.Fatal(err)
		}
		for table, key := range keyOrderedCounters {
			problems := keyOrderProblems(src, table, key)
			if problems == nil {
				continue
			}
			writers[table]++
			if triggers == "" {
				problems = append(problems, "it is not a trigger function, so no statement bounds its rows")
			}
			for _, trigger := range strings.Split(triggers, ",") {
				if strings.HasSuffix(trigger, ":row") {
					problems = append(problems, "row trigger on "+strings.TrimSuffix(trigger, ":row")+" takes one row per call, in the writer's row order")
				}
			}
			for _, problem := range problems[1:] {
				t.Errorf("%s writes %s: %s", name, table, problem)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for table := range keyOrderedCounters {
		if writers[table] == 0 {
			t.Errorf("no installed function writes %s; the lint no longer sees its writers", table)
		}
	}
}

var sqlStatement = regexp.MustCompile(`(?is)[^;]*;`)

// keyOrderProblems is nil when src does not write table, else a non-nil
// list of the ways its writes break key order (empty when there are none).
func keyOrderProblems(src, table, key string) []string {
	write := regexp.MustCompile(`(?is)\b(INSERT\s+INTO|UPDATE|DELETE\s+FROM)\s+` + table + `\b`)
	ordered := regexp.MustCompile(`(?is)\bORDER\s+BY\s+(\w+\.)?` + key + `\b`)
	insertOrdered := regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+` + table + `\b.*\bORDER\s+BY\s+(\w+\.)?` + key + `\b.*\bON\s+CONFLICT\b`)
	lock := regexp.MustCompile(`(?is)\bFROM\s+` + table + `\b.*\bORDER\s+BY\s+(\w+\.)?` + key + `\b.*\bFOR\s+(NO\s+KEY\s+)?UPDATE\b`)
	problems := []string{""}
	acquired := 0
	writes := false
	for _, statement := range sqlStatement.FindAllString(src, -1) {
		if lock.MatchString(statement) || insertOrdered.MatchString(statement) {
			acquired++
			writes = writes || write.MatchString(statement)
			if acquired > 1 {
				problems = append(problems, "it takes its rows in more than one pass: "+compactSQL(statement))
			}
			continue
		}
		if !write.MatchString(statement) {
			continue
		}
		writes = true
		if acquired == 0 {
			if ordered.MatchString(statement) {
				problems = append(problems, "its first write is ordered but neither an upsert nor a lock: "+compactSQL(statement))
			} else {
				problems = append(problems, "its first write takes rows in scan order: "+compactSQL(statement))
			}
			acquired++
		}
	}
	if !writes {
		return nil
	}
	return problems
}

func compactSQL(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}
