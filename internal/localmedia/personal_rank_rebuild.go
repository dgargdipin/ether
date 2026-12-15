package localmedia

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const rankGroupColumns = "library_id,scope,kind,coverage,ordering"

type rankRebuildGroup struct {
	library         int64
	scope           string
	kind, mode, ord int
}

func (g rankRebuildGroup) args() []any {
	return []any{g.library, g.scope, g.kind, g.mode, g.ord}
}

type rankRebuildNode struct {
	prefix   string
	total    int
	children []rankRebuildNode
}

type rankRebuildTree struct {
	last  string
	group rankRebuildGroup
	stack []rankRebuildNode
}

func (b *rankRebuildTree) closeTo(depth int) {
	for len(b.stack) > depth+1 {
		n := len(b.stack) - 1
		child := b.stack[n]
		if child.total <= personalRankSpan {
			child.children = nil
		}
		b.stack = b.stack[:n]
		parent := &b.stack[n-1]
		parent.total += child.total
		parent.children = append(parent.children, child)
	}
}

func (b *rankRebuildTree) insert(key string) {
	common := 0
	for common < min(len(key), len(b.last)) && key[common] == b.last[common] {
		common++
	}
	b.closeTo(common)
	for len(b.stack) <= len(key) {
		prefix := key[:len(b.stack)]
		b.stack = append(b.stack, rankRebuildNode{prefix: prefix})
	}
	b.stack[len(b.stack)-1].total++
	b.last = key
}

type rankRebuildSummary struct {
	group rankRebuildGroup
	rankRebuildNode
	parent string
}

func (b *rankRebuildTree) finish(out []rankRebuildSummary) []rankRebuildSummary {
	b.closeTo(0)
	if len(b.stack) == 0 {
		return out
	}
	var walk func(rankRebuildNode, string)
	walk = func(node rankRebuildNode, parent string) {
		out = append(out, rankRebuildSummary{b.group, node, parent})
		if node.total > personalRankSpan {
			for _, child := range node.children {
				walk(child, node.prefix)
			}
		}
	}
	walk(b.stack[0], "~")
	return out
}

func writeRankRebuild(ctx context.Context, tx *sql.Tx, nodes []rankRebuildSummary) error {
	const batch = 100
	for start := 0; start < len(nodes); start += batch {
		var args []any
		for _, node := range nodes[start:min(start+batch, len(nodes))] {
			args = append(args, node.group.args()...)
			split := 0
			if node.total > personalRankSpan {
				split = 1
			}
			args = append(args, node.prefix, node.parent, node.total, split)
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?),", len(args)/9), ",")
		if _, err := tx.ExecContext(ctx, "INSERT INTO local_personal_rank_counts VALUES"+values, args...); err != nil {
			return err
		}
	}
	return nil
}

// RebuildPersonalRanks rebuilds the derived page indexes under the caller's
// exclusive migration or restore transaction. The benchmark uses it to bulk
// load a disposable read fixture.
func RebuildPersonalRanks(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE local_personal_rank_rows SET ranked=0 WHERE ranked=1 AND kind<=1;
		DELETE FROM local_personal_rank_watch;
		DELETE FROM local_personal_rank_favorite;
		DELETE FROM local_personal_rank_counts WHERE kind<=1;
		DELETE FROM local_personal_rank_rows WHERE kind<=1;
	`); err != nil {
		return err
	}
	if err := rebuildPersonalRankData(ctx, tx, dialect); err != nil {
		return err
	}
	if err := backfillPersonalRankFilters(ctx, tx, dialect); err != nil {
		return err
	}
	return backfillSecondaryRanks(ctx, tx, dialect)
}

func rebuildPersonalRankData(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if _, err := tx.ExecContext(ctx, personalRankRowInsert(dialect, "SELECT * FROM local_personal_entries", true)); err != nil {
		return err
	}
	if err := rebuildPersonalRankCounts(ctx, tx, "library_id<>0 AND ordering<3 AND kind<=1"); err != nil {
		return err
	}
	return rebuildPersonalWatchData(ctx, tx, dialect)
}

func rebuildPersonalRankCounts(ctx context.Context, tx *sql.Tx, scope string) error {
	columns := rankGroupColumns + ",sort_key"
	source := "SELECT " + columns + " FROM local_personal_rank_rows WHERE "

	query := source + scope
	order := " ORDER BY " + columns + " LIMIT 20000"
	var b rankRebuildTree
	var args []any
	for {
		rows, err := tx.QueryContext(ctx, query+order, args...)
		if err != nil {
			return err
		}
		var completed []rankRebuildSummary
		var n int
		for rows.Next() {
			var g rankRebuildGroup
			var key string
			if err := rows.Scan(&g.library, &g.scope, &g.kind, &g.mode, &g.ord, &key); err != nil {
				_ = rows.Close()
				return err
			}
			if b.group != g {
				completed = b.finish(completed)
				b = rankRebuildTree{group: g}
			}
			b.insert(key)
			n++
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if n < 20000 {
			completed = b.finish(completed)
		}
		if err := writeRankRebuild(ctx, tx, completed); err != nil {
			return err
		}
		if n < 20000 {
			break
		}
		query = source + scope + " AND (" + columns + ")>(?,?,?,?,?,?)"
		args = append(b.group.args(), b.last)
	}
	return nil
}

func rebuildPersonalWatchData(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	return rebuildPersonalWatchOrders(ctx, tx, dialect, " AND r.ordering<3")
}

func rebuildPersonalWatchOrders(ctx context.Context, tx *sql.Tx, dialect store.Dialect, modeFilter string) error {
	kind, id := personalRankEntryFromKey("w.rating_key")
	seed := `SELECT r.library_id,r.scope,r.kind,r.coverage,r.ordering,r.sort_key,w.user_id
		FROM state_watch w JOIN local_personal_rank_rows r ON r.kind=(` + kind + `)
			AND r.entry_id=(` + id + `) WHERE w.view_count>0 AND r.ordering<>2`
	return rebuildPersonalMembership(ctx, tx, dialect, personalRankWatch, seed+modeFilter)
}

func rebuildPersonalMembership(ctx context.Context, tx *sql.Tx, dialect store.Dialect, table, seed string) error {
	query := `
		INSERT INTO ` + table + `(library_id,scope,kind,coverage,ordering,prefix,user_id,total)
		WITH RECURSIVE path(library_id,scope,kind,coverage,ordering,sort_key,user_id,prefix) AS (
			SELECT s.*,CAST('' AS TEXT) FROM (` + seed + `) s
			UNION ALL
			SELECT p.library_id,p.scope,p.kind,p.coverage,p.ordering,p.sort_key,p.user_id,
				substr(p.sort_key,1,length(p.prefix)+1)
			FROM path p CROSS JOIN local_personal_rank_counts c WHERE ` + personalRankGroup("p", "c") + ` AND c.prefix=p.prefix AND c.split=1
		)
		SELECT library_id,scope,kind,coverage,ordering,prefix,user_id,COUNT(*) FROM path
		GROUP BY library_id,scope,kind,coverage,ordering,prefix,user_id`
	if dialect == store.Postgres {
		query = strings.ReplaceAll(query, "CAST('' AS TEXT)", `CAST('' AS TEXT) COLLATE "C"`)
	}
	_, err := tx.ExecContext(ctx, query)
	return err
}
