package localmedia

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const personalRankWhere = "library_id=? AND scope=? AND kind=? AND coverage=? AND ordering=?"

// personalRankPage locates the bucket containing an offset by subtracting
// sibling sizes. A bucket has at most 17 siblings (hex digits and separator).
// Only the remaining offset within a leaf is passed to the ordered index.
func personalRankPage(ctx context.Context, tx *sql.Tx, lib core.LibraryID, q PersonalBrowse, kind, offset, limit int) (string, []any, error) {
	group, dir := personalRankOrder(lib, q, kind)
	return personalRankPick(ctx, tx, group, dir, offset, limit)
}

func personalRankPick(ctx context.Context, tx *sql.Tx, group []any, dir string, offset, limit int) (string, []any, error) {
	op := ">="
	if dir == " DESC" {
		op = "<"
	}
	parent := "~" // The root bucket has an empty prefix and this sentinel parent.
	for {
		prefix, remainder, split, err := personalRankChild(ctx, tx, group, parent, dir, offset)
		if err != nil {
			return "", nil, err
		}
		offset = remainder
		if split {
			parent = prefix
			continue
		}
		if op == "<" {
			prefix += "~"
		}
		where := personalRankWhere + " AND sort_key" + op + "?"
		args := append(group, prefix, limit, offset)
		return "SELECT entry_id,sort_key AS sort_value FROM local_personal_rank_rows WHERE " + where +
			" ORDER BY sort_key" + dir + " LIMIT ? OFFSET ?", args, nil
	}
}

func personalRankOrder(lib core.LibraryID, q PersonalBrowse, kind int) ([]any, string) {
	coverage, ordering := 0, 0
	if !q.Recursive {
		coverage = 1
	}
	if q.ByDate && kind == 1 {
		ordering = 1
	}
	if q.Secondary > 0 {
		return []any{int64(lib), q.Scope, kind, coverage, q.Secondary}, " ASC"
	}
	dir := " ASC"
	if q.Desc && (!q.ByDate || kind == 1) {
		dir = " DESC"
	}
	return []any{int64(lib), q.Scope, kind, coverage, ordering}, dir
}

func personalRankWhereQualified(alias string) string {
	return alias + ".library_id=? AND " + alias + ".scope=? AND " + alias + ".kind=? AND " + alias + ".coverage=? AND " + alias + ".ordering=?"
}

func personalRankChild(ctx context.Context, tx *sql.Tx, group []any, parent, dir string, offset int) (string, int, bool, error) {
	args := append(group, parent)
	rows, err := tx.QueryContext(ctx, "SELECT prefix,total,split FROM local_personal_rank_counts WHERE "+personalRankWhere+
		" AND parent=? ORDER BY prefix"+dir, args...)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var prefix string
		var size, split int
		if err := rows.Scan(&prefix, &size, &split); err != nil {
			return "", 0, false, err
		}
		if offset < size {
			return prefix, offset, split != 0, nil
		}
		offset -= size
	}
	if err := rows.Err(); err != nil {
		return "", 0, false, err
	}
	return "", 0, false, sql.ErrNoRows
}

func (s *Service) personalReadSnapshot(ctx context.Context) (*sql.Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if store.DialectOf(s.db) == store.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return s.db.BeginTx(ctx, opts)
}

// personalAnchorRank finds the position of an already scoped entry. Sibling
// sizes skip earlier buckets. Only the anchor's own leaf is inspected.
func personalAnchorRank(ctx context.Context, tx *sql.Tx, lib core.LibraryID, q PersonalBrowse, kind int, id int64) (int, error) {
	group, dir := personalRankOrder(lib, q, kind)
	var anchor string
	err := tx.QueryRowContext(ctx, "SELECT sort_key FROM local_personal_rank_rows WHERE "+personalRankWhere+
		" AND entry_id=?", append(group, id)...).Scan(&anchor)
	if err != nil {
		return 0, err
	}
	op := "<"
	if dir == " DESC" {
		op = ">"
	}
	parent, rank := "~", 0
	for {
		prefix, sizeBefore, split, err := personalRankAnchorChild(ctx, tx, group, parent, dir, anchor)
		if err != nil {
			return 0, err
		}
		rank += sizeBefore
		if split {
			parent = prefix
			continue
		}
		rows, err := tx.QueryContext(ctx, "SELECT entry_id FROM local_personal_rank_rows WHERE "+personalRankWhere+
			" AND sort_key>=? AND sort_key<? AND sort_key"+op+"?",
			append(group, prefix, prefix+"~", anchor)...)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			rank++
		}
		err = rows.Err()
		_ = rows.Close()
		return rank, err
	}
}

func personalRankAnchorChild(ctx context.Context, tx *sql.Tx, group []any, parent, dir, anchor string) (string, int, bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT prefix,total,split FROM local_personal_rank_counts WHERE "+personalRankWhere+
		" AND parent=? ORDER BY prefix"+dir, append(group, parent)...)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = rows.Close() }()
	var rank int
	for rows.Next() {
		var prefix string
		var total, split int
		if err := rows.Scan(&prefix, &total, &split); err != nil {
			return "", 0, false, err
		}
		if strings.HasPrefix(anchor, prefix) {
			return prefix, rank, split != 0, nil
		}
		rank += total
	}
	if err := rows.Err(); err != nil {
		return "", 0, false, err
	}
	return "", 0, false, sql.ErrNoRows
}
