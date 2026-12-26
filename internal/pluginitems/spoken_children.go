package pluginitems

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// SpokenChildScope groups parent references with the same child predicate.
type SpokenChildScope struct {
	Parents []core.ItemRef
	Library core.LibraryID
	Levels  []string
	Policy  *libraryfilter.Filter
	Members bool
	Parts   bool
}

type SpokenChildren struct {
	Items []core.KindItem
	Parts []StoredPart
}

// ReadSpokenChildren reads stored tracks, list membership and parts in one
// statement. Explicit members keep list order.
func (s *Service) ReadSpokenChildren(ctx context.Context, scopes []SpokenChildScope) (map[core.ItemRef]SpokenChildren, error) {
	out := make(map[core.ItemRef]SpokenChildren)
	queries, args, err := s.spokenChildrenEdges(ctx, scopes)
	if err != nil {
		return nil, err
	}
	if len(queries) == 0 {
		return out, nil
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, "WITH edges AS ("+strings.Join(queries, " UNION ALL ")+`)
 SELECT `+prefixedItemCols("i.")+`, e.owner, p.seq, p.part_index, p.name, p.mime, p.size, p.duration_sec, p.file_index, p.source, p.updated_at
 FROM edges e JOIN plugin_items i ON i.item_ref=e.child LEFT JOIN plugin_item_parts p ON p.seq=e.part_seq
 ORDER BY e.owner, e.position, i.idx, i.item_ref, p.part_index`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner string
		var seq, index, size, file, updated sql.NullInt64
		var name, mime, source sql.NullString
		var duration sql.NullFloat64
		item, _, _, err := scanItemRowExtra(rows, &owner, &seq, &index, &name, &mime, &size, &duration, &file, &source, &updated)
		if err != nil {
			return nil, err
		}
		ref := core.ItemRef(owner)
		children := out[ref]
		if seq.Valid {
			part := StoredPart{ItemRef: ref, Key: core.PluginKey(seq.Int64), Seq: seq.Int64, PartIndex: int(index.Int64),
				Name: name.String, MIME: mime.String, Size: size.Int64, DurationSec: duration.Float64, Source: source.String, UpdatedAt: updated.Int64}
			if file.Valid {
				i := int(file.Int64)
				part.FileIndex = &i
			}
			children.Parts = append(children.Parts, part)
		} else {
			children.Items = append(children.Items, item)
		}
		out[ref] = children
	}
	return out, rows.Err()
}

func (s *Service) spokenChildrenEdges(ctx context.Context, scopes []SpokenChildScope) ([]string, []any, error) {
	var queries []string
	var args []any
	postgres := store.DialectOf(s.db) == store.Postgres
	for _, scope := range scopes {
		if len(scope.Parents) == 0 {
			continue
		}
		set, arg := memberRefSource(postgres, scope.Parents)
		from, owner, position := "plugin_items i", "i.parent_ref", "-1"
		if scope.Members {
			from, owner, position = displayMembers, "m.item_ref", "m.position"
		}
		var q strings.Builder
		q.WriteString("SELECT " + owner + " AS owner, " + position + " AS position, i.item_ref AS child, CAST(NULL AS BIGINT) AS part_seq FROM " + from + " WHERE " + owner + " IN (" + set + ")")
		args = append(args, arg)
		if !scope.Members {
			q.WriteString(" AND i.library_id=?")
			args = append(args, scope.Library)
			if err := s.appendVisibility(ctx, &q, &args, scope.Library, scope.Policy, false); err != nil {
				return nil, nil, err
			}
		}
		if len(scope.Levels) > 0 {
			q.WriteString(" AND i.level IN (" + store.Placeholders(len(scope.Levels)) + ")")
			for _, level := range scope.Levels {
				args = append(args, level)
			}
		}
		queries = append(queries, q.String())
		if scope.Parts {
			queries = append(queries, "SELECT item_ref, -1, item_ref, seq FROM plugin_item_parts WHERE item_ref IN ("+set+")")
			args = append(args, arg)
		}
	}
	return queries, args, nil
}

// ReadSpokenHomeFacts computes playlist order offsets and inherited progress
// in SQL. Only displayed track spans and one summary per book are returned.
func (s *Service) ReadSpokenHomeFacts(ctx context.Context, scopes []SpokenChildScope, viewer int64, visible []core.RatingKey) (map[core.RatingKey]core.SpokenHomeBook, error) {
	queries, args, err := s.spokenChildrenEdges(ctx, scopes)
	out := make(map[core.RatingKey]core.SpokenHomeBook)
	if err != nil || len(queries) == 0 {
		return out, err
	}
	dialect := store.DialectOf(s.db)
	keys, keyArg := store.IntegerKeyRows(dialect, visible)
	args = append(args, keyArg, core.PluginKeyOffset, core.PluginKeyOffset, viewer, viewer)
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, `
WITH edges AS (`+strings.Join(queries, " UNION ALL ")+`),
 wanted(key) AS (`+keys+`),
 tracks AS (
 SELECT b.seq+CAST(? AS BIGINT) AS book_key,COALESCE(p.seq,c.seq)+CAST(? AS BIGINT) AS track_key,e.position,
 COALESCE(p.part_index,c.idx) AS ordinal,c.track_order,
 CAST(1000000000 * COALESCE(p.duration_sec,(SELECT MAX(f.v_int) FROM plugin_item_fields f
  WHERE f.item_ref=c.item_ref AND f.field IN ('duration','runtime','length') AND f.v_int>0),0) AS BIGINT) AS duration
 FROM edges e JOIN plugin_items b ON b.item_ref=e.owner JOIN plugin_items c ON c.item_ref=e.child
 LEFT JOIN plugin_item_parts p ON p.seq=e.part_seq
 WHERE e.part_seq IS NULL OR NOT EXISTS(SELECT 1 FROM edges ordinary WHERE ordinary.owner=e.owner AND ordinary.part_seq IS NULL)
 ), spans AS (
 SELECT *, SUM(duration) OVER (PARTITION BY book_key ORDER BY position,track_order,ordinal,track_key ROWS UNBOUNDED PRECEDING) AS ends,
 SUM(duration) OVER (PARTITION BY book_key) AS total,
 MIN(duration) OVER (PARTITION BY book_key) AS shortest
 FROM tracks
 ), counts AS (
 SELECT x.book_key,COUNT(*) AS children,SUM(CASE
 WHEN parent.last_viewed_at>COALESCE(child.last_viewed_at,0) AND x.shortest>0
  THEN CASE WHEN parent.view_count>0 OR parent.view_offset_ns>=x.ends THEN 1 ELSE 0 END
 WHEN child.view_count>0 THEN 1 ELSE 0 END) AS watched
 FROM spans x LEFT JOIN state_watch parent ON parent.user_id=? AND parent.rating_key=x.book_key
 LEFT JOIN state_watch child ON child.user_id=? AND child.rating_key=x.track_key GROUP BY x.book_key
 )
 SELECT book_key,CAST(0 AS BIGINT),children,watched,CAST(0 AS BIGINT) FROM counts
 UNION ALL SELECT x.book_key,x.track_key,x.ends-x.duration,x.ends,x.total FROM spans x JOIN wanted w ON w.key=x.track_key WHERE x.shortest>0`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var book, track core.RatingKey
		var a, b, c int64
		if err := rows.Scan(&book, &track, &a, &b, &c); err != nil {
			return nil, err
		}
		entry := out[book]
		if track == 0 {
			entry.Count, entry.Viewed = int(a), int(b)
		} else {
			if entry.Tracks == nil {
				entry.Tracks = make(map[core.RatingKey]core.SpokenHomeSpan)
			}
			entry.Tracks[track] = core.SpokenHomeSpan{Start: a, End: b, Total: c}
		}
		out[book] = entry
	}
	return out, rows.Err()
}
