package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// PersonalBrowse describes one folder or subtree listing. After identifies an
// exclusive boundary in the same scope and ordering. Offset supports clients
// which send a numeric start index.
type PersonalBrowse struct {
	Scope                      string
	Folders, Videos, Recursive bool
	ByDate, Desc               bool
	Secondary                  int
	Limit, Offset              int
	After                      core.RatingKey
	StartAt, AdjacentTo        core.RatingKey
	Watched, Favorite          *bool
	ViewerID                   int64
	Pending                    map[core.RatingKey]bool
	Query                      string
	TitleFilters               []core.StringFilter
	Visibility                 [2]string
	VisibilityArgs             [2][]any
	Resumable                  bool
}

func (s *Service) BrowsePersonal(ctx context.Context, libraryID core.LibraryID, q PersonalBrowse) (PersonalDirectoryPage, error) {
	var page PersonalDirectoryPage
	if s == nil || !libraryAllowed(ctx, libraryID) {
		return page, nil
	}
	limit, offset := normalizePersonalPageBounds(q.Limit, q.Offset)
	if q.Visibility[0] != "" && (q.Folders && q.Visibility[0] != "1=1" || q.Videos && q.Visibility[1] != "1=1" ||
		q.Query != "" || len(q.TitleFilters) > 0 || q.Resumable || q.Watched != nil && q.Favorite != nil) {
		return s.browseFilteredPersonal(ctx, libraryID, q, limit, offset)
	}
	if q.Secondary > 0 {
		return s.browseSecondary(ctx, libraryID, q, limit, offset)
	}
	filter := personalSearchPredicate(q)
	var read store.Querier = s.db
	var rankTx *sql.Tx
	anchor := q.StartAt
	if q.AdjacentTo != 0 {
		anchor = q.AdjacentTo
	}
	if q.Watched == nil && q.Favorite == nil && filter.Value == "" && q.After == 0 && (offset >= personalRankSpan || anchor != 0) {
		var err error
		rankTx, err = s.personalReadSnapshot(ctx)
		if err != nil {
			return page, err
		}
		defer func() { _ = rankTx.Rollback() }()
		read = rankTx
	}
	afterKind, afterID := 0, int64(0)
	if id, ok := q.After.LocalFileID(); ok {
		afterKind, afterID = 1, id
	} else if id, ok := q.After.LocalFolderID(); ok {
		afterID = id
	} else if q.After != 0 {
		return page, ErrNotFound
	}
	if q.Watched != nil || q.Favorite != nil {
		return s.browseRankedWatch(ctx, libraryID, q, limit, offset, afterKind, afterID)
	}
	totalOverride := -1
	if anchor != 0 && rankTx != nil {
		start, size, err := personalAnchorWindow(ctx, rankTx, libraryID, q, anchor)
		if err != nil {
			return page, err
		}
		totalOverride = size
		offset = min(offset, size)
		limit = min(limit, size-offset)
		offset += start
	}
	for kind, include := range []bool{q.Folders, q.Videos} {
		if !include {
			continue
		}
		total, err := personalCount(ctx, read, libraryID, q.Scope, kind, !q.Recursive)
		if err != nil {
			return page, err
		}
		page.Total += total
		if kind == 0 {
			page.FolderTotal = total
		} else {
			page.ItemTotal = total
		}
		if kind < afterKind || limit == 0 {
			continue
		}
		sortColumn := "title"
		if q.ByDate && kind == 1 {
			sortColumn = "mtime"
		}
		dir, op := " ASC", ">"
		if q.Desc && (!q.ByDate || kind == 1) {
			dir, op = " DESC", "<"
		}
		where := "e.library_id=? AND e.scope=? AND e.kind=?"
		args := []any{int64(libraryID), q.Scope, kind}
		if !q.Recursive {
			where += " AND e.direct=1"
		}
		if kind == afterKind && afterID > 0 {
			var value any
			err := read.QueryRowContext(ctx, `SELECT e.`+sortColumn+` FROM local_personal_entries e WHERE `+where+` AND e.entry_id=?`,
				append(args, afterID)...).Scan(&value)
			if errors.Is(err, sql.ErrNoRows) {
				return page, ErrNotFound
			}
			if err != nil {
				return page, err
			}
			where += " AND (e." + sortColumn + ",e.entry_id)" + op + "(?,?)"
			args = append(args, value, afterID)
		}

		if (q.After == 0 || kind != afterKind) && offset >= total {
			offset -= total
			continue
		}

		from, rankPrefix := "local_personal_entries e", ""
		if candidate, candidateArgs := personalSearchCandidate(store.DialectOf(s.db), int64(libraryID), kind, filter); candidate != "" {
			rankPrefix = "WITH matches AS MATERIALIZED (" + candidate + ") "
			from = "matches CROSS JOIN local_personal_entries e"
			where += " AND e.entry_id=matches.entry_id"
			args = append(candidateArgs, args...)
		}
		// Limit the ordered index walk before fetching description and file rows.
		pick := "SELECT e.entry_id,e." + sortColumn + " AS sort_value FROM " + from + " WHERE " + where +
			" ORDER BY e." + sortColumn + dir + ",e.entry_id" + dir + " LIMIT ? OFFSET ?"
		args = append(args, limit, offset)
		if rankTx != nil && offset >= personalRankSpan {
			pick, args, err = personalRankPage(ctx, rankTx, libraryID, q, kind, offset, limit)
			if err != nil {
				return page, err
			}
		}
		n, err := appendPersonalRows(ctx, read, libraryID, &page, kind, rankPrefix+pick, dir, args)
		if err != nil {
			return page, err
		}
		limit -= n
		offset = 0
	}
	if totalOverride >= 0 {
		page.Total = totalOverride
	}
	return page, nil
}

func personalAnchorWindow(ctx context.Context, tx *sql.Tx, lib core.LibraryID, q PersonalBrowse, anchor core.RatingKey) (int, int, error) {
	kind, id := 0, int64(0)
	if folder, ok := anchor.LocalFolderID(); ok && q.Folders {
		id = folder
	} else if video, ok := anchor.LocalFileID(); ok && q.Videos {
		kind, id = 1, video
	} else {
		return 0, 0, ErrNotFound
	}
	rank, err := personalAnchorRank(ctx, tx, lib, q, kind, id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, ErrNotFound
	}
	if err != nil {
		return 0, 0, err
	}
	var total int
	for k, include := range []bool{q.Folders, q.Videos} {
		if !include {
			continue
		}
		n, err := personalCount(ctx, tx, lib, q.Scope, k, !q.Recursive)
		if err != nil {
			return 0, 0, err
		}
		total += n
		if k < kind {
			rank += n
		}
	}
	if q.AdjacentTo != 0 {
		start := max(0, rank-1)
		return start, min(rank+2, total) - start, nil
	}
	return rank, total - rank, nil
}

func appendPersonalRows(ctx context.Context, read store.Querier, libraryID core.LibraryID, page *PersonalDirectoryPage, kind int, pick, dir string, args []any) (int, error) {
	order := " ORDER BY page.sort_value" + dir + ",page.entry_id" + dir
	if kind == 0 {
		folders, err := queryPersonalFolders(ctx, read, libraryID, `
			SELECT f.id,f.path,f.parent_path,f.name,COALESCE(pf.id,0),
			(SELECT COALESCE(SUM(total),0) FROM local_personal_counts c WHERE c.library_id=f.library_id AND c.scope=f.path AND c.direct=1)
			FROM (`+pick+`) page JOIN local_personal_folders f ON f.id=page.entry_id
			LEFT JOIN local_personal_folders pf ON pf.library_id=f.library_id AND pf.path=f.parent_path`+order, args...)
		page.Folders = append(page.Folders, folders...)
		return len(folders), err
	}
	items, err := queryPersonalItems(ctx, read, `
		SELECT p.file_id,f.root_id,p.library_id,p.parent_path,f.relpath,p.folder_chain,p.title,f.size,p.mtime,f.probe,COALESCE(pf.id,0),f.mtime,f.key_volume,f.key_index,
		COALESCE(f.identity_mtime,f.mtime), COALESCE(f.identity_volume,f.key_volume), COALESCE(f.identity_index,f.key_index)
		FROM (`+pick+`) page JOIN local_personal p ON p.file_id=page.entry_id
		JOIN local_files f ON f.id=p.file_id
		LEFT JOIN local_personal_folders pf ON pf.library_id=p.library_id AND pf.path=p.parent_path`+order, args...)
	page.Items = append(page.Items, items...)
	return len(items), err
}

func personalPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func queryPersonalFolders(ctx context.Context, read store.Querier, libraryID core.LibraryID, query string, args ...any) ([]PersonalFolder, error) {
	rows, err := read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PersonalFolder
	for rows.Next() {
		fd := PersonalFolder{LibraryID: libraryID}
		if err := rows.Scan(&fd.ID, &fd.Path, &fd.ParentPath, &fd.Name, &fd.ParentID, &fd.ChildCount); err != nil {
			return nil, err
		}
		out = append(out, fd)
	}
	return out, rows.Err()
}
