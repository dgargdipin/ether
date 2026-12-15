package pluginitems

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type MusicParentScope struct {
	Refs      []core.ItemRef
	PersonIDs []int64
	Recursive bool
}

func (s *Service) BrowseMusicParents(ctx context.Context, q BrowseQuery, scopes []MusicParentScope, search string, offset int, countOnly bool) (BrowsePage, error) {
	limit := q.Limit
	col, kind, desc, defaultDesc := parseBrowseSort(q)
	plan, err := s.buildBrowsePlan(ctx, q, "", q.Level, col, kind, desc, defaultDesc, limit, browseTallyInfo{})
	if err != nil || plan.empty {
		return BrowsePage{}, err
	}
	where, args := plan.fullWhereAndArgs()
	rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
	if err != nil {
		return BrowsePage{}, err
	}
	peopleFields := declaredPeopleFields(rec.Decl)
	boundedByDirectParents := false
	for n, scope := range scopes {
		var alternatives []string
		if len(scope.Refs) > 0 {
			params := placeholdersForMusicScope(len(scope.Refs))
			switch {
			case !scope.Recursive:
				alternatives = append(alternatives, "i.parent_ref IN ("+params+")")
				boundedByDirectParents = boundedByDirectParents || len(scope.PersonIDs) == 0
			case boundedByDirectParents:
				alternatives = append(alternatives, `EXISTS (WITH RECURSIVE ancestors(ref) AS (
					SELECT i.parent_ref UNION
					SELECT p.parent_ref FROM ancestors a JOIN plugin_items p ON p.item_ref = a.ref
					WHERE p.library_id = i.library_id
				) SELECT 1 FROM ancestors WHERE ref IN (`+params+`))`)
			default:
				name := fmt.Sprintf("descendants_%d", n)
				alternatives = append(alternatives, "i.item_ref IN (WITH RECURSIVE "+name+"(ref) AS ("+
					"SELECT item_ref FROM plugin_items WHERE library_id = ? AND parent_ref IN ("+params+") UNION "+
					"SELECT p.item_ref FROM "+name+" d JOIN plugin_items p ON p.parent_ref = d.ref "+
					"WHERE p.library_id = ?) SELECT ref FROM "+name+")")
				args = append(args, q.LibraryID)
			}
			for _, ref := range scope.Refs {
				args = append(args, string(ref))
			}
			if scope.Recursive && !boundedByDirectParents {
				args = append(args, q.LibraryID)
			}
		}
		if len(scope.PersonIDs) > 0 && len(peopleFields) > 0 {
			alternatives = append(alternatives, "i.item_ref IN (SELECT f.item_ref FROM plugin_item_fields f WHERE f.field IN ("+
				placeholdersForMusicScope(len(peopleFields))+") AND f.v_int IN ("+placeholdersForMusicScope(len(scope.PersonIDs))+") AND f.v_int > 0)")
			for _, field := range peopleFields {
				args = append(args, field)
			}
			for _, person := range scope.PersonIDs {
				args = append(args, person)
			}
		}
		if len(alternatives) == 0 {
			return BrowsePage{TotalExact: true}, nil
		}
		where += " AND (" + strings.Join(alternatives, " OR ") + ")"
	}
	isPG := store.DialectOf(s.db) == store.Postgres
	where, args = appendMusicSearch(where, args, search, isPG)
	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM plugin_items i WHERE "+where, args...).Scan(&total); err != nil {
		return BrowsePage{}, err
	}
	page := BrowsePage{Total: total, TotalExact: true}
	if countOnly || offset >= total {
		return page, nil
	}

	order := "i.sort_title ASC, i.seq ASC"
	direction := " ASC"
	if desc {
		direction = " DESC"
		order = "i.sort_title DESC, i.seq ASC"
	}
	from := "plugin_items i"
	if col == "idx" {
		from += " LEFT JOIN plugin_items parent ON parent.item_ref = i.parent_ref"
		order = strings.Join([]string{
			"COALESCE(LOWER(parent.title), '')" + direction,
			"COALESCE(parent.seq, 0)" + direction,
			storedDiscOrder(isPG) + direction,
			"i.idx" + direction,
			"i.sort_title" + direction,
			"i.seq ASC",
		}, ", ")
	}
	page.Items, err = s.queryItems(ctx, "SELECT "+prefixedItemCols("i.")+" FROM "+from+
		" WHERE "+where+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, limit, offset), true)
	return page, err
}

func placeholdersForMusicScope(n int) string {
	return strings.Repeat("?,", n-1) + "?"
}

func appendMusicSearch(where string, args []any, search string, isPG bool) (string, []any) {
	tokens := tokenizeSearchQuery(search)
	if len(tokens) == 0 {
		return where, args
	}
	if isPG {
		unicodeQuery := !store.IsASCII(search)
		return where + " AND i.search_tsv @@ " + postgresTSQueryExpr(unicodeQuery),
			append(args, postgresSearchTerms(tokens, "", unicodeQuery))
	}
	return where + " AND i.seq IN (SELECT rowid FROM plugin_item_fts WHERE plugin_item_fts MATCH ?)",
		append(args, buildSQLiteFTSMatch(tokens))
}

func storedDiscOrder(isPG bool) string {
	var values []string
	for _, field := range []struct{ column, key string }{
		{"fields", "disc"}, {"fields", "discNumber"}, {"fields", "disc_number"},
		{"hints", "disc"}, {"hints", "discNumber"},
	} {
		if isPG {
			value := "i." + field.column + "::jsonb ->> '" + field.key + "'"
			values = append(values, "CASE WHEN ("+value+") ~ '^[0-9]{1,18}$' THEN NULLIF(CAST(("+value+") AS BIGINT), 0) END")
		} else {
			value := "json_extract(i." + field.column + ", '$." + field.key + "')"
			values = append(values, "CASE WHEN CAST("+value+" AS INTEGER) > 0 THEN CAST("+value+" AS INTEGER) END")
		}
	}
	return "COALESCE(" + strings.Join(values, ", ") + ", 1)"
}
