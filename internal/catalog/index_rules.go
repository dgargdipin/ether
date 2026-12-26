package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// The catalogue's indexes that are absent on purpose at times, and the ones
// it builds after start, for store.RepairMissingIndexes (index_repair.go), which
// rebuilds every other expected index a database lacks.

// catalogMeta is catalog_meta's value for k, "" when there is none.
func catalogMeta(ctx context.Context, q store.Querier, k string) (string, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func init() {
	for _, d := range []store.Dialect{store.SQLite, store.Postgres} {
		// The manifest has the indexes of catalog_rank_a, the copy a fresh
		// schema starts live; a rebuild gives catalog_rank_b the same ones
		// (rankIndexSQL) when it makes that copy live.
		for _, ddl := range strings.Split(strings.TrimSuffix(rankIndexSQL("b"), ";"), ";\n") {
			ix, err := store.IndexFromDDL(ddl)
			if err != nil {
				panic(err)
			}
			store.RegisterRuntimeIndex(d, ix, nil)
		}
		// Only the live copy of the rank has indexes: a rebuild fills the
		// idle one without them, and the copy it retires loses them.
		for _, side := range []string{"a", "b"} {
			store.RegisterIndexRule(d, store.IndexRule{Tables: []string{"catalog_rank_" + side}, Expected: func(ctx context.Context, q store.Querier) (bool, error) {
				live, err := catalogMeta(ctx, q, "rank_side")
				return live == side, err
			}})
		}
	}
	// The SQLite tier migration copies catalog_titles beside itself with the
	// indexes it has when the copy begins.
	store.RegisterIndexRule(store.SQLite, store.IndexRule{Tables: []string{"catalog_titles", "catalog_titles_keep"}, Expected: func(ctx context.Context, q store.Querier) (bool, error) {
		indexes, err := catalogMeta(ctx, q, tierMetaIndex)
		if err != nil || indexes == "" {
			return err == nil, err
		}
		phase, err := catalogMeta(ctx, q, tierMetaPhase)
		return phase == "cleanup" || phase == "orphans" || phase == "swept", err
	}})
	// The stored search lexicon builds these when its backfill finishes
	// (finishPostgresStoredLexicon).
	lexiconDone := func(ctx context.Context, q store.Querier) (bool, error) {
		var pending int
		err := q.QueryRowContext(ctx, `SELECT pending FROM catalog_search_lexicon_progress WHERE id=1`).Scan(&pending)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return pending == 0, err
	}
	for _, ix := range postgresLexiconFinishIndexes {
		table, _, _ := strings.Cut(ix.def, "(")
		store.RegisterRuntimeIndex(store.Postgres, store.ExpectedIndex{Name: ix.name, Table: table, Def: "ON " + ix.def}, lexiconDone)
	}
}
