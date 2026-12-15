package localmedia

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

func (s *Service) rankConsolePersonal(ctx context.Context, library core.LibraryID, allowed []core.LibraryID, limit, offset int) ([]PersonalItem, error) {
	tx, err := s.personalReadSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var page PersonalDirectoryPage
	group := []any{int64(library), "", 1, 0, 2}
	if library != 0 || len(allowed) == 0 {
		pick, args, err := personalRankPick(ctx, tx, group, " ASC", offset, limit)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		_, err = appendPersonalRows(ctx, tx, library, &page, 1, pick, " ASC", args)
		return page.Items, err
	}

	// Intersect the global rank tree with the admitted libraries. If a
	// library did not split at a global prefix, its nearest leaf bounds
	// the range probe to personalRankSpan rows.
	for limit > 0 {
		leaf, within, count, err := seekAllowedConsoleLeaf(ctx, tx, allowed, offset)
		if errors.Is(err, sql.ErrNoRows) {
			return page.Items, nil
		}
		if err != nil {
			return nil, err
		}
		take := min(limit, count-within)
		pick := `SELECT r.entry_id,r.sort_key AS sort_value FROM local_personal_rank_rows r
			WHERE ` + personalRankWhereQualified("r") + ` AND r.sort_key>=? AND r.sort_key<?
			AND EXISTS(SELECT 1 FROM local_personal p WHERE p.file_id=r.entry_id AND p.library_id IN (` + personalPlaceholders(len(allowed)) + `))
			ORDER BY r.sort_key LIMIT ? OFFSET ?`
		args := append(group, leaf, leaf+"~")
		for _, id := range allowed {
			args = append(args, int64(id))
		}
		args = append(args, take, within)
		n, err := appendPersonalRows(ctx, tx, 0, &page, 1, pick, " ASC", args)
		if err != nil {
			return nil, err
		}
		if n != take {
			return nil, errors.New("personal console ranks disagree with admitted libraries")
		}
		limit, offset = limit-n, offset+n
	}
	return page.Items, nil
}

func seekAllowedConsoleLeaf(ctx context.Context, tx *sql.Tx, allowed []core.LibraryID, offset int) (string, int, int, error) {
	parent := "~"
	for {
		nodes, err := allowedConsoleChildren(ctx, tx, parent)
		if err != nil {
			return "", 0, 0, err
		}
		next := ""
		found := false
		for _, node := range nodes {
			count, err := allowedConsoleSize(ctx, tx, allowed, node.prefix)
			if err != nil {
				return "", 0, 0, err
			}
			if offset >= count {
				offset -= count
				continue
			}
			if !node.split {
				return node.prefix, offset, count, nil
			}
			next, found = node.prefix, true
			break
		}
		if !found {
			return "", 0, 0, sql.ErrNoRows
		}
		parent = next
	}
}

func allowedConsoleChildren(ctx context.Context, tx *sql.Tx, parent string) ([]personalWatchBucket, error) {
	rows, err := tx.QueryContext(ctx, `SELECT prefix,total,split FROM local_personal_rank_counts
		WHERE library_id=0 AND scope='' AND kind=1 AND coverage=0 AND ordering=2 AND parent=? ORDER BY prefix`, parent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []personalWatchBucket
	for rows.Next() {
		var node personalWatchBucket
		var split int
		if err := rows.Scan(&node.prefix, &node.size, &split); err != nil {
			return nil, err
		}
		node.split = split != 0
		out = append(out, node)
	}
	return out, rows.Err()
}

func allowedConsoleSize(ctx context.Context, tx *sql.Tx, allowed []core.LibraryID, prefix string) (int, error) {
	var count int
	for _, lib := range allowed {
		var size int
		err := tx.QueryRowContext(ctx, `SELECT total FROM local_personal_rank_counts
			WHERE library_id=? AND scope='' AND kind=1 AND coverage=0 AND ordering=2 AND prefix=?`, int64(lib), prefix).Scan(&size)
		if errors.Is(err, sql.ErrNoRows) {
			rows, qerr := tx.QueryContext(ctx, `SELECT entry_id FROM local_personal_rank_rows
				WHERE library_id=? AND scope='' AND kind=1 AND coverage=0 AND ordering=2 AND sort_key>=? AND sort_key<? LIMIT ?`,
				int64(lib), prefix, prefix+"~", personalRankSpan+1)
			if qerr != nil {
				return 0, qerr
			}
			for rows.Next() {
				size++
			}
			err = rows.Err()
			_ = rows.Close()
			if err == nil && size > personalRankSpan {
				return 0, errors.New("personal console bucket exceeds its rank span")
			}
		}
		if err != nil {
			return 0, err
		}
		count += size
	}
	return count, nil
}
