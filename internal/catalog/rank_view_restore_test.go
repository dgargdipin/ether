package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRankReadProjectionsCastRank(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	projection := regexp.MustCompile(`(?is)\bSELECT\s+([^;]*?)\s+FROM\s+catalog_rank\b`)
	rank := regexp.MustCompile(`(?i)\brk\b|^\s*(?:\w+\.)?\*\s*$`)
	cast := regexp.MustCompile(`(?i)CAST\(\s*-?(?:MIN\()?(?:\w+\.)?rk\)?\s+AS DOUBLE PRECISION\)`)
	positions := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(positions, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			sql, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatal(err)
			}
			for _, result := range projection.FindAllStringSubmatch(sql, -1) {
				if rank.MatchString(cast.ReplaceAllString(result[1], "")) {
					t.Errorf("%s returns rank without a double precision cast: %s", positions.Position(literal.Pos()), result[0])
				}
			}
			return false
		})
	}
}

func TestRankRebuildWidensLegacyPostgresWithPreparedReaders(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := context.Background()
	c, _ := rankViewFixture(t, ctx)
	// Three pinned readers, the rebuild's advisory-lock session, and a
	// connection to execute the rebuild's transactions.
	c.db.SetMaxOpenConns(6)
	for _, stmt := range []string{
		`DROP VIEW catalog_rank`,
		`ALTER TABLE catalog_rank_a ALTER COLUMN rk TYPE REAL`,
		`ALTER TABLE catalog_rank_b ALTER COLUMN rk TYPE REAL`,
		`CREATE VIEW catalog_rank AS SELECT ` + rankColumns + ` FROM catalog_rank_b`,
		`UPDATE catalog_titles SET popularity=100.000001 WHERE key=` + strconv.FormatInt(int64(core.MovieKey(1)), 10),
	} {
		if _, err := c.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var reads []*sql.Stmt
	for range 3 {
		conn, err := c.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		stmt, err := conn.PrepareContext(ctx, rankByKey)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stmt.Close() })
		reads = append(reads, stmt)
	}
	read := func(want float64) {
		t.Helper()
		for _, stmt := range reads {
			var got float64
			if err := stmt.QueryRowContext(ctx, int64(core.MovieKey(1))).Scan(&got); err != nil || got != want {
				t.Fatalf("prepared rank read = %v, %v, want %v", got, err, want)
			}
		}
	}
	oldSide := rankSideOf(t, ctx, c.db)
	read(-1)
	rankBuildHook = func() {
		read(-1)
		if side := rankSideOf(t, ctx, c.db); side != oldSide {
			t.Fatalf("live side changed during build: %s", side)
		}
	}
	t.Cleanup(func() { rankBuildHook = nil })
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	read(-100.000001)
	for _, table := range []string{"catalog_rank", "catalog_rank_a", "catalog_rank_b"} {
		if typ, err := rankFloatOf(ctx, c.db, table); typ != rankFloatPG || err != nil {
			t.Fatalf("%s rank type = %q, %v", table, typ, err)
		}
	}
}

// rankViewFixture stores movies and rebuilds the rank once, so the live
// copy is catalog_rank_b and catalog_rank_a is the emptied, retired one.
func rankViewFixture(t *testing.T, ctx context.Context) (*Catalog, int) {
	t.Helper()
	c := newChunkTestCatalog(t)
	rel := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	var titles []core.Title
	for i := int64(1); i <= 25; i++ {
		titles = append(titles, core.Title{Key: core.MovieKey(i), Type: core.TypeMovie, Title: fmt.Sprint("M", i), Released: rel, Popularity: float64(i)})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	if side := rankSideOf(t, ctx, c.db); side != "b" {
		t.Fatalf("fixture: live rank copy %q after one rebuild, want b", side)
	}
	return c, len(titles)
}

func rankSideOf(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	var side string
	if err := db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k='rank_side'`).Scan(&side); err != nil {
		t.Fatal(err)
	}
	return side
}

func rankViewRows(t *testing.T, ctx context.Context, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_rank`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A logical copy (ether cluster init from SQLite to PostgreSQL, a backup
// restore) restores tables, not views: the target's view is the one its
// migrations created, on catalog_rank_a, while the restored rank_side names
// catalog_rank_b. Popularity pages read the empty retired copy, and on
// PostgreSQL every later rebuild failed to drop catalog_rank_a ("other
// objects depend on it"), so the rank never recovered.
func TestLogicalRestoreKeepsTheRankViewOnTheLiveCopy(t *testing.T) {
	ctx := context.Background()
	src, titles := rankViewFixture(t, ctx)
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, src.db, &dump); err != nil {
		t.Fatal(err)
	}
	dst := newChunkTestCatalog(t)
	if err := store.ImportLogical(ctx, dst.db, bytes.NewReader(dump.Bytes())); err != nil {
		t.Fatal(err)
	}
	if got := rankViewRows(t, ctx, dst.db); got != titles {
		t.Fatalf("catalog_rank after restore: %d rows, want %d", got, titles)
	}
	if _, err := dst.RebuildRank(ctx); err != nil {
		t.Fatalf("rank rebuild after restore: %v", err)
	}
	if got := rankViewRows(t, ctx, dst.db); got != titles {
		t.Fatalf("catalog_rank after the next rebuild: %d rows, want %d", got, titles)
	}
}

// A database already left with the view on the retired copy recovers at
// the next rebuild.
func TestRankRebuildRepairsAViewOnTheIdleCopy(t *testing.T) {
	ctx := context.Background()
	c, titles := rankViewFixture(t, ctx)
	for _, q := range []string{`DROP VIEW catalog_rank`, `CREATE VIEW catalog_rank AS SELECT ` + rankColumns + ` FROM catalog_rank_a`} {
		if _, err := c.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if got := rankViewRows(t, ctx, c.db); got != 0 {
		t.Fatalf("fixture: view on the retired copy reads %d rows", got)
	}
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatalf("rank rebuild with the view on the idle copy: %v", err)
	}
	if got := rankViewRows(t, ctx, c.db); got != titles {
		t.Fatalf("catalog_rank after the rebuild: %d rows, want %d", got, titles)
	}
}
