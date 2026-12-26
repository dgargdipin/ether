package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// browseFilteredPersonal counts the same indexed rank rows used by the
// ordered window. Only the selected keys are hydrated into personal items.
func (s *Service) browseFilteredPersonal(ctx context.Context, library core.LibraryID, q PersonalBrowse, limit, offset int) (PersonalDirectoryPage, error) {
	var page PersonalDirectoryPage
	tx, err := s.personalReadSnapshot(ctx)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	var arms, ordering []string
	var args []any
	if q.Secondary == 0 {
		ordering = append(ordering, "kind")
	}
	dialect := store.DialectOf(s.db)
	for kind, include := range []bool{q.Folders, q.Videos} {
		if !include {
			continue
		}
		group, dir := personalRankOrder(library, q, kind)
		key := personalRankRatingKey("r")
		where := personalRankWhereQualified("r") + " AND (" + q.Visibility[kind] + ")"
		bind := append(group, q.VisibilityArgs[kind]...)
		filters := slices.Clone(q.TitleFilters)
		if q.Query != "" {
			filters = append(filters, core.StringFilter{Op: "=", Value: q.Query})
		}
		for _, filter := range filters {
			negate := filter.Op == "!=" || filter.Op == "!=="
			switch filter.Op {
			case "!=":
				filter.Op = "="
			case "!==":
				filter.Op = "=="
			}
			candidate, values := personalSearchCandidate(dialect, int64(library), kind, filter)
			if candidate == "" {
				if filter.Op == "==" && !negate || filter.Op != "==" && strings.ContainsRune(filter.Value, 0) && !negate {
					where += " AND 0=1"
				} else if negate && filter.Value == "" && filter.Op == "=" {
					where += " AND 0=1"
				}
				continue
			}
			op := " IN "
			if negate {
				op = " NOT IN "
			}
			where += " AND r.entry_id" + op + "(" + candidate + ")"
			bind = append(bind, values...)
		}
		if q.Watched != nil {
			status := "EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + key + " AND w.view_count>0)"
			bind = append(bind, q.ViewerID)
			var pending []core.RatingKey
			for k := range q.Pending {
				pending = append(pending, k)
			}
			slices.Sort(pending)
			var cases strings.Builder
			var pendingArgs []any
			for _, k := range pending {
				value := "FALSE"
				if q.Pending[k] {
					value = "TRUE"
				}
				cases.WriteString(" WHEN " + key + "=? THEN " + value)
				pendingArgs = append(pendingArgs, k)
			}
			if len(pendingArgs) > 0 {
				bind = append(bind[:len(bind)-1], append(pendingArgs, q.ViewerID)...)
				status = "CASE" + cases.String() + " ELSE " + status + " END"
			}
			where += " AND (" + status + ")=?"
			bind = append(bind, *q.Watched)
		}
		if q.Favorite != nil {
			where += " AND (EXISTS (SELECT 1 FROM favorites_items f WHERE f.viewer_id=? AND f.kind='title' AND f.subject_id=CAST(" + key + " AS TEXT)))=?"
			bind = append(bind, q.ViewerID, *q.Favorite)
		}
		if q.Resumable {
			where += " AND EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + key + " AND w.view_offset_ns>0)"
			bind = append(bind, q.ViewerID)
		}
		arms = append(arms, fmt.Sprintf("SELECT r.entry_id,r.sort_key,%d AS kind FROM local_personal_rank_rows r WHERE %s", kind, where))
		args = append(args, bind...)
		if q.Secondary == 0 {
			ordering = append(ordering, fmt.Sprintf("CASE WHEN kind=%d THEN sort_key END%s", kind, dir))
		}
	}
	if len(arms) == 0 {
		return page, nil
	}
	if q.Secondary != 0 {
		ordering = append(ordering, "sort_key")
	}
	from := " FROM (" + strings.Join(arms, " UNION ALL ") + ") admitted"
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*)"+from, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	anchor := q.StartAt
	if anchor == 0 {
		anchor = q.After
	}
	if q.AdjacentTo != 0 {
		anchor = q.AdjacentTo
	}
	order := strings.Join(ordering, ",")
	if anchor != 0 {
		kind, id := 0, int64(0)
		if file, ok := anchor.LocalFileID(); ok {
			kind, id = 1, file
		} else {
			id, _ = anchor.LocalFolderID()
		}
		var at int
		err := tx.QueryRowContext(ctx, "SELECT pos FROM (SELECT entry_id,kind,ROW_NUMBER() OVER (ORDER BY "+order+")-1 AS pos"+from+") ranked WHERE kind=? AND entry_id=?", append(slices.Clone(args), kind, id)...).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			return page, ErrNotFound
		}
		if err != nil {
			return page, err
		}
		switch {
		case q.AdjacentTo != 0:
			offset = max(at-1, 0)
			limit = min(at+2, page.Total) - offset
			page.Total = limit
		case q.StartAt != 0:
			offset += at
			page.Total -= at
		default:
			offset += at + 1
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT entry_id,kind"+from+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		return page, err
	}
	var ids [2][]any
	for rows.Next() {
		var id int64
		var kind int
		if err := rows.Scan(&id, &kind); err != nil {
			rows.Close()
			return page, err
		}
		ids[kind] = append(ids[kind], id)
		page.Order = append(page.Order, ratingFromSecondary(kind, id))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return page, err
	}
	if err := rows.Close(); err != nil {
		return page, err
	}
	for kind, keys := range ids {
		if len(keys) == 0 {
			continue
		}
		group, dir := personalRankOrder(library, q, kind)
		pick := "SELECT entry_id,sort_key AS sort_value FROM local_personal_rank_rows WHERE " + personalRankWhere +
			" AND entry_id IN (" + personalPlaceholders(len(keys)) + ")"
		if _, err := appendPersonalRows(ctx, tx, library, &page, kind, pick, dir, append(group, keys...)); err != nil {
			return page, err
		}
	}
	return page, nil
}
