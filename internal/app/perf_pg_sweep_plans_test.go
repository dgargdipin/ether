package app

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestPostgresSweepPlans plans every read the PostgreSQL route sweep
// captured against its small fixture with full-mirror statistics, and
// reports each whole read of a catalogue or history table, as
// TestPostgresHotPlans does for its replay. The route sweep's own estimate
// plans with sequential scans disabled, so it proves an index path exists;
// this check proves PostgreSQL picks it once the tables are a full mirror's
// size.
//
// ETHER_PG_SWEEP_PLAN_TRACES is the route sweep's kept trace directory
// (ETHER_PERF_GATE_KEEP). The small fixture named by
// ETHER_ROUTE_SWEEP_PG_FIXTURE_SUFFIX is copied, so it is not modified.
func TestPostgresSweepPlans(t *testing.T) {
	dir := os.Getenv("ETHER_PG_SWEEP_PLAN_TRACES")
	if dir == "" || os.Getenv(PerfGatePGEnv) == "" {
		t.Skip("set ETHER_PG_SWEEP_PLAN_TRACES and " + PerfGatePGEnv + " to plan a PostgreSQL route sweep's statements")
	}
	ctx := t.Context()
	traces, err := filepath.Glob(filepath.Join(dir, "route_*-trace.jsonl"))
	if err != nil || len(traces) == 0 {
		t.Fatalf("no route sweep traces in %s", dir)
	}
	type traced struct {
		fingerprint string
		routes      map[string]bool
	}
	stmts := map[string]*traced{}
	for _, path := range traces {
		records, _, err := perfharness.ReadTrace(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range records {
			if !strings.HasPrefix(rec.Tag, "sweep-") {
				continue
			}
			route := rec.Surface + " " + rec.Method + " " + rec.Path
			if parts := strings.SplitN(rec.Tag, "|", 4); len(parts) == 4 {
				route = parts[1] + " " + parts[2]
			}
			for _, st := range rec.Statements {
				q := strings.TrimSpace(st.SQL)
				upper := strings.ToUpper(q)
				if strings.HasPrefix(q, store.SQLiteOnly) || !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "WITH") {
					continue
				}
				e := stmts[st.SQL]
				if e == nil {
					normal, _ := store.FingerprintStatement(st.SQL, store.Postgres)
					id := sha256.Sum256([]byte(normal))
					e = &traced{fingerprint: fmt.Sprintf("%x", id[:12]), routes: map[string]bool{}}
					stmts[st.SQL] = e
				}
				e.routes[route] = true
			}
		}
	}
	if len(stmts) == 0 {
		t.Fatal("the traces hold no reads")
	}

	// Plan on a copy: the statistics below are rewritten for the check.
	source := routeSweepPGFixtureURL(t, "route_small")
	parsed, err := url.Parse(source)
	if err != nil {
		t.Fatal(err)
	}
	fixture := strings.TrimPrefix(parsed.Path, "/")
	copyName := fixture + "_plans"
	admin, err := sql.Open(store.PostgresDriverName, os.Getenv(PerfGatePGEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	quote := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	if _, err := admin.ExecContext(ctx, `DROP DATABASE IF EXISTS `+quote(copyName)); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+quote(copyName)+` TEMPLATE `+quote(fixture)); err != nil {
		t.Fatal(err)
	}
	defer admin.ExecContext(ctx, `DROP DATABASE IF EXISTS `+quote(copyName))
	parsed.Path = "/" + copyName
	pg, err := sql.Open(store.PostgresDriverName, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	pg.SetMaxOpenConns(1)
	var schema string
	if err := pg.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	small, _ := routeSweepScales("large")
	plansSeedStatistics(t, ctx, pg, small)

	keys := make([]string, 0, len(stmts))
	for q := range stmts {
		keys = append(keys, q)
	}
	sort.Strings(keys)
	type finding struct{ table, fingerprint, node, routes string }
	var found []finding
	for _, q := range keys {
		e := stmts[q]
		plan, err := plansExplain(ctx, pg, schema, q)
		if err != nil {
			t.Errorf("PostgreSQL could not explain statement %s: %v", e.fingerprint, err)
			continue
		}
		issues := plansIssues(plan, true)
		for _, issue := range issues {
			table := ""
			if m := plansIssueTable.FindStringSubmatch(issue); m != nil {
				table = m[1]
			}
			found = append(found, finding{table: table, fingerprint: e.fingerprint, node: issue, routes: keysOf(e.routes)})
		}
		if len(issues) > 0 {
			t.Errorf("statement %s at full-mirror statistics: %s\n  routes: %s\n  sql: %.600s\n  plan:\n%s",
				e.fingerprint, strings.Join(issues, "; "), keysOf(e.routes), q, strings.Join(plan, "\n"))
		}
	}
	if report := os.Getenv("ETHER_PG_SWEEP_PLAN_REPORT"); report != "" {
		var b strings.Builder
		b.WriteString("table\tfingerprint\tplan node\troutes\n")
		for _, f := range found {
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", f.table, f.fingerprint, f.node, f.routes)
		}
		if err := os.WriteFile(report, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("planned %d captured reads; %d whole reads of catalogue or history tables", len(keys), len(found))
}

var plansIssueTable = regexp.MustCompile(`(?:of|reads) (\w+)`)
