package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5"
)

// Each scale has its own planning clone and shares estimates across workers.
// Inspection uses that clone's original table sizes and planner statistics.
type routeSweepPlans struct {
	mu   sync.Mutex
	db   *sql.DB
	work map[string]routeSweepPlanResult
	rows map[string]int64
	// predicates caches each partial index's WHERE clause by index name.
	predicates map[string]string
	// steps caches a read's measured steps by its SQL and arguments.
	steps map[string]routeSweepSteps
	// planEvidence observes selected PostgreSQL replays without executing a second query.
	planEvidence func(string, sweepPostgresAnalyzed)
}

type routeSweepPlanResult struct {
	lockingRead bool
	work        perfharness.SweepWork
	// ranged is the part of work that range reads contribute. How far a
	// range reads depends on its bound values, which a plan does not have.
	ranged perfharness.SweepWork
	err    error
}

type routeSweepSteps struct {
	steps int64
	err   error
}

func newRouteSweepPlans(db *sql.DB) *routeSweepPlans {
	return &routeSweepPlans{
		db:         db,
		work:       make(map[string]routeSweepPlanResult),
		rows:       make(map[string]int64),
		predicates: make(map[string]string),
		steps:      make(map[string]routeSweepSteps),
	}
}

var sweepPlanSQL = regexp.MustCompile(`(?is)^\s*(?:(?:--[^\n]*\n|/\*.*?\*/)\s*)*(SELECT|WITH|TABLE|VALUES|UPDATE|DELETE|INSERT|REPLACE|MERGE)\b`)

// An unfiltered, unordered single-table window with no offset can stop as
// soon as it produces its result. A LIMIT over filters, joins or a sort may
// still have to look at the whole table.
var sweepSimpleLimit = regexp.MustCompile(`(?i)^\s*SELECT\s+[\w.*,\s]+\s+FROM\s+\w+\s+LIMIT\s+(?:\?\d*|\$\d+|\d+)\s*;?\s*$`)

func (p *routeSweepPlans) measure(ctx context.Context, statements []store.StatementStat) (perfharness.SweepWork, error) {
	dialect := store.DialectOf(p.db)
	var total perfharness.SweepWork
	fingerprints := make([]string, len(statements))
	if len(statements) != 0 {
		total.Statements = make(map[string]perfharness.SweepStatementWork)
	}
	writes := make([]bool, len(statements))
	arguments := make(map[string]map[string]bool)
	siteCounts := make(map[string]int64)
	for i, statement := range statements {
		fingerprint, write := store.FingerprintStatement(statement.SQL, dialect)
		fingerprints[i], writes[i] = fingerprint, write
		entry := total.Statements[fingerprint]
		entry.Count += statement.Count
		entry.Write = entry.Write || write
		// A statement that runs once per item on a page runs with a
		// different argument set each time.
		seen := arguments[fingerprint]
		if seen == nil {
			seen = make(map[string]bool)
			arguments[fingerprint] = seen
		}
		for _, args := range statement.Args {
			key, err := sweepStepsKey("", args)
			if err != nil {
				return total, err
			}
			seen[key] = true
		}
		entry.Arguments = len(seen)
		if statement.Site != "" && statement.Count > siteCounts[fingerprint] {
			siteCounts[fingerprint] = statement.Count
			entry.Site = statement.Site
		}
		total.Statements[fingerprint] = entry
	}

	if dialect == store.Postgres {
		total.PendingStreamClaim = sweepAdmissionEvidence(statements, fingerprints)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	db := p.db
	for i, statement := range statements {
		query := statement.SQL
		if !sweepPlanSQL.MatchString(query) {
			continue
		}
		if statement.Open != 0 {
			id := sha256.Sum256([]byte(query))
			where := ""
			if statement.Site != "" {
				where = " at " + statement.Site
			}
			return total, fmt.Errorf("scan work unavailable: a database statement is still open (SQL %x%s)", id[:6], where)
		}
		result, cached := p.work[query]
		if !cached {
			if dialect == store.Postgres {
				result = p.postgres(ctx, db, query)
			} else {
				result.work, result.ranged, result.err = p.sqlite(ctx, db, query)
			}
			p.work[query] = result
		}
		if result.err != nil {
			// Driver errors can include SQL literals. Keep the report
			// limited to the operation and the error category.
			id := sha256.Sum256([]byte(query))
			var coded interface{ SQLState() string }
			if errors.As(result.err, &coded) {
				return total, fmt.Errorf("scan plan unavailable on %s for statement %x (SQLSTATE %s)", store.DialectOf(db), id[:6], coded.SQLState())
			}
			return total, fmt.Errorf("scan plan unavailable on %s for statement %x (%T)", store.DialectOf(db), id[:6], result.err)
		}
		work, ranged := result.work, result.ranged
		scanRows := work.ScanRows * statement.Count
		sortRows := work.SortRows * statement.Count
		var steps int64
		if !writes[i] {
			var err error
			if steps, err = p.readSteps(ctx, db, statement, result.lockingRead); err != nil {
				return total, err
			}
		}
		if dialect == store.SQLite && !writes[i] {
			// Each row a loop visits or a sorter takes costs at least one
			// instruction, so a range read, sized from its index without
			// its bounds, read no more rows than the statement's steps.
			scanRows += min(ranged.ScanRows*statement.Count, steps) - ranged.ScanRows*statement.Count
			sortRows += min(ranged.SortRows*statement.Count, steps) - ranged.SortRows*statement.Count
		}
		if sweepSimpleLimit.MatchString(query) {
			scanRows = min(scanRows, statement.Rows)
		}
		total.ScanRows += scanRows
		total.SortRows += sortRows
		total.ReadSteps += steps
		entry := total.Statements[fingerprints[i]]
		entry.ScanRows += scanRows
		entry.SortRows += sortRows
		entry.ReadSteps += steps
		total.Statements[fingerprints[i]] = entry
	}
	return total, nil
}

// readSteps re-runs a read with the arguments each of its executions in the
// request was bound to and adds up the instructions SQLite executed. The
// planning clone holds the fixture as the request found it. A statement
// that ran more times than the trace kept arguments for is scaled to its
// count.
func (p *routeSweepPlans) readSteps(ctx context.Context, db *sql.DB, statement store.StatementStat, lockingRead bool) (int64, error) {
	if len(statement.Args) == 0 {
		if statement.Count == 0 {
			return 0, nil
		}
		return 0, fmt.Errorf("read steps unavailable: no arguments were captured for a statement")
	}
	var total int64
	for _, args := range statement.Args {
		key, err := sweepStepsKey(statement.SQL, args)
		if err != nil {
			return 0, err
		}
		result, ok := p.steps[key]
		if !ok {
			if store.DialectOf(db) == store.Postgres {
				result.steps, result.err = sweepPostgresReadRows(ctx, db, statement.SQL, args, lockingRead, p.planEvidence)
			} else {
				result.steps, result.err = store.SQLiteStatementSteps(ctx, db, statement.SQL, args)
			}
			p.steps[key] = result
		}
		if result.err != nil {
			id := sha256.Sum256([]byte(statement.SQL))
			return 0, fmt.Errorf("read steps unavailable for statement %x: %w", id[:6], result.err)
		}
		total += result.steps
	}
	if kept := int64(len(statement.Args)); statement.Count > kept {
		total = total * statement.Count / kept
	}
	return total, nil
}

// sweepPostgresReadRows runs a read with its captured arguments under
// EXPLAIN ANALYZE, in a rolled-back transaction on the planning copy, and adds
// up the rows its scans read: the rows each relation and index scan
// returned and the rows its filters and rechecks discarded, over every loop.
// It is PostgreSQL's measure of the work the request's own arguments asked
// for, which a generic plan's estimate cannot give for a range or a list
// whose bounds are parameters.
func sweepPostgresReadRows(ctx context.Context, db *sql.DB, query string, args []any, lockingRead bool, evidence func(string, sweepPostgresAnalyzed)) (int64, error) {
	// PostgreSQL rejects row locks in read-only transactions. Keep the
	// original query and its locking plan on the isolated clone. Rollback
	// releases those locks before the next measurement.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !lockingRead})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var encoded []byte
	if err := tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&encoded); err != nil {
		return 0, err
	}
	var plans []struct{ Plan sweepPostgresAnalyzed }
	if err := json.Unmarshal(encoded, &plans); err != nil {
		return 0, err
	}
	if len(plans) != 1 {
		return 0, fmt.Errorf("unexpected PostgreSQL plan")
	}
	if evidence != nil {
		evidence(query, plans[0].Plan)
	}
	return plans[0].Plan.readRows(), nil
}

type sweepPostgresAnalyzed struct {
	Type          string                  `json:"Node Type"`
	Relation      string                  `json:"Relation Name,omitempty"`
	Index         string                  `json:"Index Name,omitempty"`
	Rows          float64                 `json:"Actual Rows"`
	Loops         float64                 `json:"Actual Loops"`
	FilterRemoved float64                 `json:"Rows Removed by Filter"`
	RecheckRemove float64                 `json:"Rows Removed by Index Recheck"`
	Children      []sweepPostgresAnalyzed `json:"Plans"`
}

func reportSelectedSweepPlans(scale int) func(string, sweepPostgresAnalyzed) {
	reported := make(map[[2]string]bool)
	return func(query string, plan sweepPostgresAnalyzed) {
		var family string
		switch {
		case strings.Contains(query, "stats_live_home") && strings.Contains(query, "UNION ALL") && strings.Contains(query, "SUM(watched_ms)"):
			family = "live-trending"
		case strings.Contains(query, "WITH wanted(rating_key)") && strings.Contains(query, "availability_releases") && strings.Contains(query, "catalog_release_evidence"):
			family = "version-candidates"
		case strings.Contains(query, "WITH wanted(rating_key)") && strings.Contains(query, "state_history_") && strings.Contains(query, "LIMIT 500"):
			family = "history-viewers"
		default:
			return
		}
		// The plans can vary with the fixture inputs. Keep both empty and
		// populated replays, but suppress exact duplicate evidence.
		raw, err := json.Marshal(plan)
		if err != nil {
			return
		}
		shape := [2]string{family, string(raw)}
		if !reported[shape] {
			reported[shape] = true
			fmt.Printf("route sweep plan x%d %s %s\n", scale, family, raw)
		}
	}
}

func (n sweepPostgresAnalyzed) readRows() int64 {
	var read float64
	switch n.Type {
	case "Seq Scan", "Index Scan", "Index Only Scan", "Bitmap Index Scan", "Tid Scan", "Tid Range Scan", "Sample Scan":
		read = (n.Rows + n.FilterRemoved + n.RecheckRemove) * n.Loops
	case "Bitmap Heap Scan":
		// Its Bitmap Index Scan already counted the entries it fetches.
		read = (n.FilterRemoved + n.RecheckRemove) * n.Loops
	}
	total := int64(math.Round(read))
	for _, child := range n.Children {
		total += child.readRows()
	}
	return total
}

// sweepStepsKey names a statement and its argument values, types included.
func sweepStepsKey(query string, args []any) (string, error) {
	typed := make([][2]any, len(args))
	for i, arg := range args {
		typed[i] = [2]any{fmt.Sprintf("%T", arg), arg}
	}
	key, err := json.Marshal(typed)
	if err != nil {
		return "", err
	}
	return query + "\x00" + string(key), nil
}

func sweepQuoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// countTable counts a table's rows, or with where set, the rows a partial
// index on it holds.
func (p *routeSweepPlans) countTable(ctx context.Context, db *sql.DB, qualified, where string) (int64, error) {
	key := qualified
	query := "SELECT COUNT(*) FROM " + qualified
	if where != "" {
		key += " WHERE " + where
		query += " WHERE " + where
	}
	if n, ok := p.rows[key]; ok {
		return n, nil
	}
	var n int64
	if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0, err
	}
	p.rows[key] = n
	return n, nil
}

// indexPredicate returns the WHERE clause of a partial SQLite index, or ""
// for a full index or no index.
func (p *routeSweepPlans) indexPredicate(ctx context.Context, db *sql.DB, index string) (string, error) {
	if index == "" {
		return "", nil
	}
	key := "predicate:" + strings.ToLower(index)
	if where, ok := p.predicates[key]; ok {
		return where, nil
	}
	var definition sql.NullString
	err := db.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='index' AND name=? COLLATE NOCASE`, index).Scan(&definition)
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	where := sweepIndexPredicate(definition.String)
	p.predicates[key] = where
	return where, nil
}

// sweepIndexPredicate extracts the WHERE clause that follows the column
// list of a CREATE INDEX statement. Automatic indexes have no SQL.
func sweepIndexPredicate(definition string) string {
	open := strings.IndexByte(definition, '(')
	if open < 0 {
		return ""
	}
	depth, quote := 0, byte(0)
	for i := open; i < len(definition); i++ {
		c := definition[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				rest := strings.TrimSpace(definition[i+1:])
				if len(rest) > 5 && strings.EqualFold(rest[:5], "WHERE") {
					return strings.TrimSpace(rest[5:])
				}
				return ""
			}
		}
	}
	return ""
}

type sweepSQLiteLoop struct {
	parent int
	name   string
	scan   bool
	// A full index walk is relevant when it feeds a temporary sort.
	indexed     bool
	rangeLookup bool
	// index is the named index the loop reads, which also names its table.
	// It is empty for a plain scan, a rowid lookup and an automatic index.
	index string
	// equal is how many leading index columns the loop's constraint fixes
	// with an equality before its range starts.
	equal int
	// primaryKey is a read through a WITHOUT ROWID table's primary key,
	// which is that table's index but has no name in the plan.
	primaryKey bool
}

// sweepSQLiteNode is any other plan line. CO-ROUTINE and MATERIALIZE name
// a subquery or CTE whose rows a sibling loop of the same name then reads.
type sweepSQLiteNode struct {
	parent int
	detail string
}

var sweepSQLiteFrom = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+`)
var sweepSQLiteSource = regexp.MustCompile(`(?i)^(?:main\.)?(\w+)(?:\s+(?:AS\s+)?(\w+))?`)
var sweepSQLiteIndex = regexp.MustCompile(`\bUSING (?:COVERING )?INDEX (\S+)`)
var sweepSQLiteConstraint = regexp.MustCompile(`\(([^()]*)\)\s*$`)

func parseSweepSQLiteLoop(parent int, detail string) (sweepSQLiteLoop, bool) {
	kind, rest, _ := strings.Cut(detail, " ")
	name, access, _ := strings.Cut(rest, " ")
	if (kind != "SCAN" && kind != "SEARCH") || name == "" || strings.Contains(access, "VIRTUAL TABLE INDEX") {
		return sweepSQLiteLoop{}, false
	}
	loop := sweepSQLiteLoop{
		parent: parent, name: name, scan: kind == "SCAN",
		indexed: strings.Contains(access, " INDEX "), rangeLookup: strings.ContainsAny(access, "<>"),
	}
	if match := sweepSQLiteIndex.FindStringSubmatch(access); match != nil {
		loop.index = match[1]
	}
	loop.primaryKey = strings.HasPrefix(access, "USING PRIMARY KEY ")
	if match := sweepSQLiteConstraint.FindStringSubmatch(access); match != nil {
		for _, term := range strings.Split(match[1], " AND ") {
			if !strings.HasSuffix(term, "=?") || strings.ContainsAny(term, "<>") {
				break
			}
			loop.equal++
		}
	}
	return loop, true
}

// The pinned modernc driver exposes DBStatus but has no statement status API.
// EQP supplies the loop shape, and counts from the fixture give a full scan's
// size. Temporary B-trees fed by whole scans, index ranges or index
// equalities use the input size as a conservative estimate: the whole table,
// or for an equality on the index's leading columns (with or without a range
// after it), the most rows any one value of those columns has in the
// fixture. A sort over rowid lookups contributes no estimated work, and one
// over a unique index's lookups contributes one row.
//
// A loop is sized from the table its plan reads. A named index identifies its
// table exactly. A loop that reads a sibling CO-ROUTINE or MATERIALIZE of the
// same name reads that subquery's bounded output, whose own loops are counted
// where they appear. Only the remaining loops fall back to the aliases in the
// statement text, where one name can be both a subquery and a table.
func (p *routeSweepPlans) sqlite(ctx context.Context, db *sql.DB, query string) (work, ranged perfharness.SweepWork, err error) {
	_, params := store.Rebind(query)
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, make([]any, params)...)
	if err != nil {
		return work, ranged, err
	}
	defer rows.Close()
	var loops []sweepSQLiteLoop
	var nodes []sweepSQLiteNode
	sorts := make(map[int]int64)
	// SQLite sorts only the trailing terms of an ORDER BY whose leading
	// terms an index already delivers, one run of equal leading values at
	// a time ("LAST TERM OF" or "RIGHT PART OF ORDER BY").
	fullSorts := make(map[int]int64)
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return work, ranged, err
		}
		if strings.HasPrefix(detail, "USE TEMP B-TREE") {
			sorts[parent]++
			if !strings.Contains(detail, " OF ORDER BY") {
				fullSorts[parent]++
			}
			continue
		}
		if loop, ok := parseSweepSQLiteLoop(parent, detail); ok {
			loops = append(loops, loop)
			continue
		}
		nodes = append(nodes, sweepSQLiteNode{parent: parent, detail: detail})
	}
	if err := rows.Err(); err != nil {
		return work, ranged, err
	}
	if err := rows.Close(); err != nil {
		return work, ranged, err
	}
	transient := make(map[int]map[string]bool)
	for _, node := range nodes {
		for _, prefix := range []string{"CO-ROUTINE ", "MATERIALIZE "} {
			if name, ok := strings.CutPrefix(node.detail, prefix); ok && name != "" {
				if transient[node.parent] == nil {
					transient[node.parent] = make(map[string]bool)
				}
				transient[node.parent][strings.ToLower(name)] = true
			}
		}
	}
	aliases := make(map[string]string)
	for _, from := range sweepSQLiteFrom.FindAllStringIndex(query, -1) {
		if match := sweepSQLiteSource.FindStringSubmatch(query[from[1]:]); match != nil && match[2] != "" {
			aliases[strings.ToLower(match[2])] = match[1]
		}
	}
	for _, loop := range loops {
		var keyed string
		if loop.primaryKey && loop.index == "" {
			// A WITHOUT ROWID table is the B-tree of its primary key, an
			// index with no entry of its own in the schema.
			table := loop.name
			if alias := aliases[strings.ToLower(table)]; alias != "" {
				table = alias
			}
			err := db.QueryRowContext(ctx, `SELECT l.name, m.name FROM main.sqlite_schema m, pragma_index_list(m.name) l
				WHERE m.type='table' AND m.name=? COLLATE NOCASE AND l.origin='pk'`, table).Scan(&loop.index, &keyed)
			if err != nil && err != sql.ErrNoRows {
				return work, ranged, err
			}
		}
		scan := loop.scan && !loop.indexed
		sortCount := sorts[loop.parent]
		// An equality on a named index reads every row of one key value,
		// which a temporary B-tree then sorts. A rowid or automatic-index
		// lookup has no named index to size and stays a point read.
		equalRead := !loop.scan && loop.equal > 0 && loop.index != ""
		if equalRead && !loop.rangeLookup {
			// The index delivers the equality's rows in order. Only a
			// sort that must see every row first holds the whole group,
			// as a partial sort of an index-ordered read stops with it.
			sortCount = fullSorts[loop.parent]
		}
		if !scan && (sortCount == 0 || !loop.scan && !loop.rangeLookup && !equalRead) {
			continue
		}
		var physical string
		var err error
		switch {
		case keyed != "":
			physical = keyed
		case loop.index != "":
			err = db.QueryRowContext(ctx, `SELECT tbl_name FROM main.sqlite_schema WHERE type='index' AND name=? COLLATE NOCASE`, loop.index).Scan(&physical)
		case transient[loop.parent][strings.ToLower(loop.name)]:
			continue
		default:
			// EQP uses aliases for base tables and also reports scans of CTEs
			// and transient results. Only size physical tables in the fixture.
			table := loop.name
			if alias := aliases[strings.ToLower(table)]; alias != "" {
				table = alias
			}
			err = db.QueryRowContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='table' AND name=? COLLATE NOCASE`, table).Scan(&physical)
		}
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return work, ranged, err
		}
		// A partial index holds only the rows its WHERE clause admits, so
		// a read through it is sized from those rows alone.
		where, err := p.indexPredicate(ctx, db, loop.index)
		if err != nil {
			return work, ranged, err
		}
		n, err := p.countTable(ctx, db, `main.`+sweepQuoteIdentifier(physical), where)
		if err != nil {
			return work, ranged, err
		}
		if scan {
			work.ScanRows += n
		}
		if !loop.scan && loop.equal > 0 {
			// The range reads one value of its leading equality columns.
			if n, err = p.countPrefix(ctx, db, physical, loop.index, where, query, loop.equal, n); err != nil {
				return work, ranged, err
			}
		}
		work.SortRows += n * sortCount
		if !loop.scan && loop.rangeLookup {
			// The bounds decide how much of that a range reads.
			ranged.SortRows += n * sortCount
		}
	}
	return work, ranged, nil
}

// countPrefix returns the most rows any one value of the index's first
// columns has in the fixture. That bounds a range read after an equality on
// those columns whatever the bound value is, and it still grows when the
// rows behind one value grow with the library. An index this cannot read
// column by column (an expression or the rowid) keeps the table's size.
//
// An equality never matches NULL, so NULLs in the leading column form no
// group unless the statement tests that column with IS. Ether stores "none"
// in an ID column as 0 or ” (a title outside any collection, a
// server-owned collection, a file with no IMDb ID), and that one value can
// hold most of the table. A statement reads it only by naming it: such a
// group counts when the statement compares the leading column to a literal
// 0 or ”, and otherwise only the values a lookup can ask for do.
func (p *routeSweepPlans) countPrefix(ctx context.Context, db *sql.DB, table, index, where, query string, columns int, whole int64) (int64, error) {
	if index == "" {
		return whole, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT cid, name FROM pragma_index_xinfo(?) WHERE key=1 ORDER BY seqno`, index)
	if err != nil {
		return 0, err
	}
	var names, raw []string
	usable := true
	for rows.Next() && len(names) < columns {
		var cid int
		var name sql.NullString
		if err := rows.Scan(&cid, &name); err != nil {
			rows.Close()
			return 0, err
		}
		if cid < 0 || !name.Valid {
			usable = false
		}
		names = append(names, sweepQuoteIdentifier(name.String))
		raw = append(raw, name.String)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if !usable || len(names) != columns {
		return whole, nil
	}
	lead := regexp.QuoteMeta(raw[0])
	nulls := regexp.MustCompile(`(?i)\b` + lead + `\s+IS\b`).MatchString(query)
	none := regexp.MustCompile(`(?i)(\b` + lead + `\s*(=|==|IN\s*\()\s*(0|'')(\W|$))|((^|\W)(0|'')\s*==?\s*(\w+\.)?` + lead + `\b)`).MatchString(query)
	key := fmt.Sprintf("%s.%s/%d/%v/%v", table, index, columns, nulls, none)
	if n, ok := p.rows[key]; ok {
		return n, nil
	}
	var filters []string
	if where != "" {
		filters = append(filters, "("+where+")")
	}
	if !nulls {
		filters = append(filters, names[0]+" IS NOT NULL")
	}
	if !none {
		filters = append(filters, "CASE typeof("+names[0]+") WHEN 'integer' THEN "+names[0]+"<>0 WHEN 'text' THEN "+names[0]+"<>'' ELSE 1 END")
	}
	filter := ""
	if len(filters) != 0 {
		filter = " WHERE " + strings.Join(filters, " AND ")
	}
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) AS n FROM main.`+
		sweepQuoteIdentifier(table)+filter+` GROUP BY `+strings.Join(names, ",")+`)`).Scan(&n); err != nil {
		return 0, err
	}
	p.rows[key] = n
	return n, nil
}

type sweepPostgresNode struct {
	Type      string              `json:"Node Type"`
	Schema    string              `json:"Schema"`
	Relation  string              `json:"Relation Name"`
	Rows      int64               `json:"Plan Rows"`
	IndexCond string              `json:"Index Cond"`
	Recheck   string              `json:"Recheck Cond"`
	Index     string              `json:"Index Name"`
	Children  []sweepPostgresNode `json:"Plans"`
}

func (n sweepPostgresNode) containsNode(kind string) bool {
	if n.Type == kind {
		return true
	}
	for _, child := range n.Children {
		if child.containsNode(kind) {
			return true
		}
	}
	return false
}

// Consult the parsed plan, since a locking clause may be nested and
// quoted text can look like a lock. A modifying CTE is never eligible.
func (n sweepPostgresNode) lockingRead() bool {
	return n.containsNode("LockRows") && !n.containsNode("ModifyTable")
}

// PostgreSQL 14 does not have EXPLAIN (GENERIC_PLAN). Force a generic plan
// for a prepared statement instead, using the same approach as the hot-plan
// gate. EXPLAIN without ANALYZE works without pg_stat_statements, and does
// not execute the captured statement even when it is a write.
func (p *routeSweepPlans) postgres(ctx context.Context, db *sql.DB, query string) routeSweepPlanResult {
	plan, err := sweepPostgresPlan(ctx, db, query)
	if err != nil {
		return routeSweepPlanResult{err: err}
	}
	n, err := p.postgresScanRows(ctx, db, plan, false)
	return routeSweepPlanResult{work: perfharness.SweepWork{ScanRows: n}, lockingRead: plan.lockingRead(), err: err}
}

func sweepPostgresPlan(ctx context.Context, db *sql.DB, query string) (sweepPostgresNode, error) {
	bound, _ := store.Rebind(query)
	conn, err := db.Conn(ctx)
	if err != nil {
		return sweepPostgresNode{}, err
	}
	defer conn.Close()

	var encoded []byte
	err = conn.Raw(func(driverConn any) error {
		pg := driverConn.(interface{ PgxConn() *pgx.Conn }).PgxConn()
		tx, err := pg.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_generic_plan"); err != nil {
			return err
		}
		// PostgreSQL reads a table of a page or two (auth_users at 3 or 30
		// viewers, identity_grants at 18 or 75 rows) sequentially even for a
		// primary-key lookup, because that costs less, and switches to the
		// index as the table grows. Planning with sequential scans disabled
		// shows the plan the table's size cannot change: a sequential scan
		// that remains has no index that could serve it.
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
			return err
		}

		// The extended protocol parses exactly one statement and describes
		// its parameters, including queries already using native placeholders.
		const name = "ether_route_sweep_plan"
		stmt, err := tx.Prepare(ctx, name, bound)
		if err != nil {
			return err
		}
		defer func() {
			// A failed EXPLAIN aborts the transaction, but the prepared
			// statement persists on the connection.
			_ = tx.Rollback(ctx)
			_ = pg.Deallocate(ctx, name)
		}()

		explain := "EXPLAIN (FORMAT JSON, VERBOSE) EXECUTE " + name
		if n := len(stmt.ParamOIDs); n != 0 {
			explain += "(" + strings.Repeat("NULL,", n-1) + "NULL)"
		}
		return tx.QueryRow(ctx, explain, pgx.QueryExecModeSimpleProtocol).Scan(&encoded)
	})
	if err != nil {
		return sweepPostgresNode{}, err
	}
	var plans []struct{ Plan sweepPostgresNode }
	if err := json.Unmarshal(encoded, &plans); err != nil {
		return sweepPostgresNode{}, err
	}
	if len(plans) != 1 || plans[0].Plan.Type == "" {
		return sweepPostgresNode{}, fmt.Errorf("unexpected PostgreSQL plan")
	}
	return plans[0].Plan, nil
}

// postgresScanRows sizes the plan's whole-relation reads: each sequential
// scan, and each index scan with no index condition, which walks the whole
// index unless a LIMIT above it stops the walk early. The plan is made with
// sequential scans disabled, so a sequential scan that remains is one no
// index can replace, and a lookup whose condition no longer fits an index
// shows as a full index walk instead.
func (p *routeSweepPlans) postgresScanRows(ctx context.Context, db *sql.DB, plan sweepPostgresNode, limited bool) (int64, error) {
	var total int64
	walk := (plan.Type == "Index Scan" || plan.Type == "Index Only Scan") && plan.IndexCond == "" && !limited
	if plan.Type == "Seq Scan" || walk {
		total = plan.Rows
		if plan.Schema != "" && plan.Relation != "" {
			// Plan Rows is after filtering and can also be stale. Size
			// the underlying relation to catch scans masked by either.
			// An index walk reads only the rows a partial index holds.
			var where string
			if walk && plan.Index != "" {
				key := "predicate:" + plan.Schema + "." + plan.Index
				var ok bool
				if where, ok = p.predicates[key]; !ok {
					if err := db.QueryRowContext(ctx, `SELECT COALESCE(pg_get_expr(i.indpred, i.indrelid), '')
FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname=$1 AND c.relname=$2`, plan.Schema, plan.Index).Scan(&where); err != nil && err != sql.ErrNoRows {
						return 0, err
					}
					p.predicates[key] = where
				}
			}
			n, err := p.countTable(ctx, db, sweepQuoteIdentifier(plan.Schema)+"."+sweepQuoteIdentifier(plan.Relation), where)
			if err != nil {
				return 0, err
			}
			total = max(total, n)
		}
	}
	// A LIMIT stops the nodes that stream rows to it, as SQLite's estimate
	// does not count an index walk either. A node that reads all its input
	// first (a sort, an aggregate, a hash) ends that.
	switch plan.Type {
	case "Limit":
		limited = true
	case "Result", "Subquery Scan", "Append", "Merge Append", "Gather", "Gather Merge", "Nested Loop", "Unique":
	default:
		limited = false
	}
	for _, child := range plan.Children {
		n, err := p.postgresScanRows(ctx, db, child, limited)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}
