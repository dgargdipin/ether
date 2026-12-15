package pluginitems

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

type collectionRankGroupKey struct {
	collection, library int64
	scope, order        string
}

func (g collectionRankGroupKey) args() []any { return []any{g.collection, g.library, g.scope, g.order} }

type collectionRankNode struct {
	prefix   string
	size     int
	children []collectionRankNode
	classes  []collectionRankClassCount
}

type collectionRankClassCount struct{ level, score, count int }

func (n *collectionRankNode) countClass(c collectionRankClassCount) {
	for i, old := range n.classes {
		if old.level == c.level && old.score == c.score {
			n.classes[i].count += c.count
			return
		}
	}
	n.classes = append(n.classes, c)
}

type collectionRankBuilder struct {
	group collectionRankGroupKey
	last  string
	stack []collectionRankNode
}

func (b *collectionRankBuilder) shrink(depth int) {
	for len(b.stack) > depth+1 {
		n := len(b.stack) - 1
		child := b.stack[n]
		b.stack = b.stack[:n]
		parent := &b.stack[n-1]
		parent.size += child.size
		for _, c := range child.classes {
			parent.countClass(c)
		}
		if child.size <= collectionRankBucketSize {
			child.children = nil
		}
		parent.children = append(parent.children, child)
	}
}

func (b *collectionRankBuilder) add(key string, class collectionRankClassCount) {
	common := 0
	for common < min(len(key), len(b.last)) && key[common] == b.last[common] {
		common++
	}
	b.shrink(common)
	for len(b.stack) <= len(key) {
		b.stack = append(b.stack, collectionRankNode{prefix: key[:len(b.stack)]})
	}
	b.stack[len(b.stack)-1].size++
	if class.count != 0 {
		b.stack[len(b.stack)-1].countClass(class)
	}
	b.last = key
}

type collectionRankBucket struct {
	group          collectionRankGroupKey
	prefix, parent string
	total          int
	classes        []collectionRankClassCount
}

func (b *collectionRankBuilder) finish(dst []collectionRankBucket) []collectionRankBucket {
	b.shrink(0)
	var walk func(collectionRankNode, string)
	walk = func(n collectionRankNode, parent string) {
		dst = append(dst, collectionRankBucket{b.group, n.prefix, parent, n.size, n.classes})
		if n.size > collectionRankBucketSize {
			for _, c := range n.children {
				walk(c, n.prefix)
			}
		}
	}
	if len(b.stack) > 0 {
		walk(b.stack[0], "~")
	}
	return dst
}

func writeCollectionRankBuckets(ctx context.Context, tx *sql.Tx, buckets []collectionRankBucket) error {
	for batch := range store.Chunks(buckets, 100) {
		args := make([]any, 0, len(batch)*8)
		for _, b := range batch {
			args = append(args, b.group.args()...)
			args = append(args, b.prefix, b.parent, b.total, store.BoolInt(b.total > collectionRankBucketSize))
		}
		sql := "INSERT INTO plugin_collection_rank_buckets VALUES " + strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?),", len(batch)), ",")
		if _, err := tx.ExecContext(ctx, sql, args...); err != nil {
			return err
		}
	}
	var pending []any
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		ins := "INSERT INTO " + collectionAdmission + " VALUES " + strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,0,?,?,?),", len(pending)/8), ",")
		_, err := tx.ExecContext(ctx, ins, pending...)
		pending = pending[:0]
		return err
	}
	for _, bucket := range buckets {
		for _, class := range bucket.classes {
			pending = append(pending, bucket.group.args()...)
			pending = append(pending, bucket.prefix, class.level, class.score, class.count)
			if len(pending) >= 800 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	return flush()
}

// A full membership replacement seeds ordered keys in bulk. Single title and
// chapter updates use the rank triggers and repair only their bucket paths.
func rebuildCollectionRankBuckets(ctx context.Context, tx *sql.Tx, dialect store.Dialect, id int64, admission bool) error {
	// The caller marks the groups under construction in the same transaction.
	const scope = `collection_id IN (SELECT collection_id FROM plugin_collection_rank_builds)`
	for _, table := range []string{"plugin_collection_rank_buckets", "plugin_collection_rank_rows"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+scope); err != nil {
			return err
		}
	}
	if admission {
		if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_collection_rank_admission WHERE `+scope); err != nil {
			return err
		}
	}
	items := `SELECT * FROM plugin_collection_items WHERE ` + scope
	trackOrder := hasColumnTx(ctx, tx, dialect, "plugin_collection_items", "track_order")
	if _, err := tx.ExecContext(ctx, collectionRankEntries(dialect, items, admission, trackOrder)+collectionRankNumeric(dialect, `SELECT * FROM plugin_collection_fields WHERE `+scope, admission)+collectionRankMissing(dialect, items, "", admission)); err != nil {
		return err
	}
	const keys = collectionRankGroup + ",sort_key"
	columns := keys
	if admission {
		columns += ",rating_level,score_band"
	}
	query := "SELECT " + columns + " FROM plugin_collection_rank_rows WHERE " + scope
	args := []any(nil)
	if id > 0 {
		query = "SELECT " + columns + " FROM plugin_collection_rank_rows WHERE collection_id=?"
		args = append(args, id)
	}
	const batchSize = 20000
	const order = " ORDER BY " + keys + " LIMIT 20000"
	var b collectionRankBuilder
	var last []any
	for {
		paging := ""
		if len(last) > 0 {
			paging = " AND (" + keys + ")>(?,?,?,?,?)"
		}
		rows, err := tx.QueryContext(ctx, query+paging+order, append(append([]any(nil), args...), last...)...)
		if err != nil {
			return err
		}
		var buckets []collectionRankBucket
		var n int
		for rows.Next() {
			var g collectionRankGroupKey
			var key string
			var class collectionRankClassCount
			dest := []any{&g.collection, &g.library, &g.scope, &g.order, &key}
			if admission {
				dest = append(dest, &class.level, &class.score)
				class.count = 1
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return err
			}
			if g != b.group {
				buckets = b.finish(buckets)
				b = collectionRankBuilder{group: g}
			}
			b.add(key, class)
			last = append(g.args(), key)
			n++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if n < batchSize {
			buckets = b.finish(buckets)
		}
		if err := writeCollectionRankBuckets(ctx, tx, buckets); err != nil {
			return err
		}
		if n < batchSize {
			break
		}
	}
	if admission {
		if dialect == store.Postgres && id == 0 {
			if err := analyzePostgresBackfill(ctx, tx, "plugin_collection_rank_rows"); err != nil {
				return err
			}
		}
		if err := rebuildRankWatchAdmission(ctx, tx, dialect); err != nil {
			return err
		}
	}
	var err error
	if id > 0 {
		_, err = tx.ExecContext(ctx, `DELETE FROM plugin_collection_rank_builds WHERE collection_id=?`, id)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM plugin_collection_rank_builds`)
	}
	return err
}
