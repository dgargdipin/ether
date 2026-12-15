package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type personalWatchOverride struct {
	key     string
	id      int64
	watched bool
}

type personalWatchScope struct {
	tx           *sql.Tx
	group        []any
	viewer, base int64
	wanted, desc bool
	unfiltered   bool
	favorite     bool
	dir          string
	overrides    []personalWatchOverride
}

type personalWatchBucket struct {
	prefix string
	size   int
	split  bool
}

func newPersonalWatchScope(ctx context.Context, tx *sql.Tx, library core.LibraryID, q PersonalBrowse, kind int) (personalWatchScope, error) {
	group, dir := personalRankOrder(library, q, kind)
	base := int64(core.LocalKey(0))
	if kind == 0 {
		base = int64(core.LocalFolderKey(1) - 1)
	}
	scope := personalWatchScope{
		tx: tx, group: group, dir: dir, desc: dir == " DESC",
		viewer: q.ViewerID, base: base, favorite: q.Watched == nil,
	}
	if q.Watched == nil && q.Favorite == nil {
		scope.unfiltered = true
		return scope, nil
	}
	if scope.favorite {
		scope.wanted = *q.Favorite
		return scope, nil
	}
	scope.wanted = *q.Watched
	// Pending standalone state writes are bounded by the pending queue.
	var ids []any
	for key := range q.Pending {
		id, ok := key.LocalFileID()
		if kind == 0 {
			id, ok = key.LocalFolderID()
		}
		if ok {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return scope, nil
	}
	args := append([]any{q.ViewerID, base}, group...)
	args = append(args, ids...)
	rows, err := tx.QueryContext(ctx, `SELECT r.entry_id,r.sort_key,COALESCE(w.view_count,0)
		FROM local_personal_rank_rows r LEFT JOIN state_watch w ON w.user_id=? AND w.rating_key=r.entry_id+?
		WHERE `+personalRankWhereQualified("r")+` AND r.entry_id IN (`+personalPlaceholders(len(ids))+`)`, args...)
	if err != nil {
		return scope, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var override personalWatchOverride
		var count int
		if err := rows.Scan(&override.id, &override.key, &count); err != nil {
			return scope, err
		}
		override.watched = q.Pending[core.RatingKey(base+override.id)]
		if override.watched != (count > 0) {
			scope.overrides = append(scope.overrides, override)
		}
	}
	return scope, rows.Err()
}

func (p personalWatchScope) buckets(ctx context.Context, parent string) ([]personalWatchBucket, error) {
	var args []any
	total := "0"
	if !p.unfiltered {
		table := personalRankWatch
		if p.favorite {
			table = personalRankFavorite
		}
		total = `COALESCE((SELECT w.total FROM ` + table + ` w WHERE ` + personalRankGroup("c", "w") +
			` AND w.prefix=c.prefix AND w.user_id=? LIMIT 1),0)`
		args = append(args, p.viewer)
	}
	args = append(args, p.group...)
	args = append(args, parent)
	// A correlated count probe prevents a hash of the viewer's whole scope.
	rows, err := p.tx.QueryContext(ctx, `SELECT c.prefix,c.total,`+total+`,c.split FROM local_personal_rank_counts c
		WHERE `+personalRankWhereQualified("c")+` AND c.parent=? ORDER BY c.prefix`+p.dir, args...)

	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []personalWatchBucket
	for rows.Next() {
		var b personalWatchBucket
		var watched, split int
		if err := rows.Scan(&b.prefix, &b.size, &watched, &split); err != nil {
			return nil, err
		}
		for _, o := range p.overrides {
			if strings.HasPrefix(o.key, b.prefix) {
				if o.watched {
					watched++
				} else {
					watched--
				}
			}
		}
		if p.wanted {
			b.size = watched
		} else {
			b.size -= watched
		}
		b.split = split != 0
		out = append(out, b)
	}
	return out, rows.Err()
}

func (p personalWatchScope) seek(ctx context.Context, offset int) (personalWatchBucket, int, error) {
	parent := "~"
	for {
		buckets, err := p.buckets(ctx, parent)
		if err != nil {
			return personalWatchBucket{}, 0, err
		}
		found := false
		for _, bucket := range buckets {
			if offset < bucket.size {
				if !bucket.split {
					return bucket, offset, nil
				}
				parent, found = bucket.prefix, true
				break
			}
			offset -= bucket.size
		}
		if !found {
			return personalWatchBucket{}, 0, sql.ErrNoRows
		}
	}
}

func (p personalWatchScope) after(ctx context.Context, id int64) (int, error) {
	var anchor string
	err := p.tx.QueryRowContext(ctx, "SELECT sort_key FROM local_personal_rank_rows WHERE "+personalRankWhere+
		" AND entry_id=?", append(p.group, id)...).Scan(&anchor)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	parent, rank := "~", 0
	for {
		buckets, err := p.buckets(ctx, parent)
		if err != nil {
			return 0, err
		}
		found := false
		for _, bucket := range buckets {
			if !strings.HasPrefix(anchor, bucket.prefix) {
				rank += bucket.size
				continue
			}
			if bucket.split {
				parent, found = bucket.prefix, true
				break
			}
			query, args := p.pick(bucket.prefix, 0, personalRankSpan)
			op := "<="
			if p.desc {
				op = ">="
			}
			rows, err := p.tx.QueryContext(ctx, "SELECT entry_id FROM ("+query+") page WHERE sort_value"+op+"?", append(args, anchor)...)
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
		if !found {
			return 0, ErrNotFound
		}
	}
}

func (p personalWatchScope) pick(prefix string, offset, limit int) (string, []any) {
	if p.unfiltered {
		query := "SELECT r.entry_id,r.sort_key AS sort_value FROM local_personal_rank_rows r WHERE " +
			personalRankWhereQualified("r") + " AND r.sort_key>=? AND r.sort_key<? ORDER BY r.sort_key" + p.dir + " LIMIT ? OFFSET ?"
		return query, append(p.group, prefix, prefix+"~", limit, offset)
	}
	args := append(append([]any{}, p.group...), prefix, prefix+"~", p.viewer, p.base)
	status := "EXISTS"
	if !p.wanted {
		status = "NOT EXISTS"
	}
	predicate := status + "(SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=r.entry_id+? AND w.view_count>0 LIMIT 1 OFFSET 0)"
	if p.favorite {
		predicate = status + `(SELECT 1 FROM favorites_items f WHERE f.viewer_id=? AND f.kind='title'
		AND f.subject_id=CAST(r.entry_id+? AS TEXT) LIMIT 1 OFFSET 0)`
	}
	var include, exclude []any
	for _, o := range p.overrides {
		if !strings.HasPrefix(o.key, prefix) {
			continue
		}
		if o.watched == p.wanted {
			include = append(include, o.id)
		} else {
			exclude = append(exclude, o.id)
		}
	}
	if len(include) > 0 {
		predicate = "(" + predicate + " OR r.entry_id IN (" + personalPlaceholders(len(include)) + "))"
		args = append(args, include...)
	}
	if len(exclude) > 0 {
		predicate += " AND r.entry_id NOT IN (" + personalPlaceholders(len(exclude)) + ")"
		args = append(args, exclude...)
	}
	query := "SELECT r.entry_id,r.sort_key AS sort_value FROM local_personal_rank_rows r WHERE " +
		personalRankWhereQualified("r") + " AND r.sort_key>=? AND r.sort_key<? AND " + predicate +
		" ORDER BY r.sort_key" + p.dir + " LIMIT ? OFFSET ?"
	return query, append(args, limit, offset)
}

func (s *Service) browseRankedWatch(ctx context.Context, library core.LibraryID, q PersonalBrowse, limit, offset int, afterKind int, afterID int64) (PersonalDirectoryPage, error) {
	var page PersonalDirectoryPage
	tx, err := s.personalReadSnapshot(ctx)
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	for kind, include := range []bool{q.Folders, q.Videos} {
		if !include {
			continue
		}
		scope, err := newPersonalWatchScope(ctx, tx, library, q, kind)
		if err != nil {
			return page, err
		}
		roots, err := scope.buckets(ctx, "~")
		if err != nil {
			return page, err
		}
		total := 0
		if len(roots) > 0 {
			total = roots[0].size
		}
		page.Total += total
		if kind == 0 {
			page.FolderTotal = total
		} else {
			page.ItemTotal = total
		}
		if kind < afterKind || limit <= 0 {
			continue
		}
		if afterID != 0 && kind == afterKind {
			start, err := scope.after(ctx, afterID)
			if err != nil {
				return page, err
			}
			offset += start
		}
		for offset < total && limit > 0 {
			bucket, within, err := scope.seek(ctx, offset)
			if err != nil {
				return page, err
			}
			expected := min(limit, bucket.size-within)
			pick, args := scope.pick(bucket.prefix, within, expected)
			n, err := appendPersonalRows(ctx, tx, library, &page, kind, pick, scope.dir, args)
			if err != nil {
				return page, err
			}
			if n != expected {
				return page, errors.New("personal watch ranks disagree with stored watch state")
			}
			limit, offset = limit-n, offset+n
		}
		offset = max(0, offset-total)
	}
	return page, nil
}
