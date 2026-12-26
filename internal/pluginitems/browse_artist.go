package pluginitems

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		keys := artistReleaseOrder(dialect)
		store.RegisterDialect("pluginitems", 54, dialect,
			"CREATE INDEX IF NOT EXISTS plugin_items_artist_release ON plugin_items(library_id, parent_ref, "+keys+");")
	}
}

// Every key in this tuple is ascending so the same expression can drive both
// the index and the keyset range. Release date and popularity are negated.
func artistReleaseOrder(dialect store.Dialect) string {
	textValue := func(key string) string {
		return fmt.Sprintf("CASE WHEN json_type(fields, '$.%s') = 'text' THEN json_extract(fields, '$.%s') END", key, key)
	}
	numberValue := func(key string) string {
		return fmt.Sprintf("CASE WHEN json_type(fields, '$.%s') IN ('integer','real') THEN json_extract(fields, '$.%s') END", key, key)
	}
	yearStart := "COALESCE(CAST(strftime('%s', printf('%04d-01-01', year)) AS BIGINT), 0)"
	if dialect == store.Postgres {
		textValue = func(key string) string {
			return fmt.Sprintf("CASE WHEN jsonb_typeof(fields::jsonb -> '%s') = 'string' THEN fields::jsonb ->> '%s' END", key, key)
		}
		numberValue = func(key string) string {
			return fmt.Sprintf("CASE WHEN jsonb_typeof(fields::jsonb -> '%s') = 'number' THEN CAST(fields::jsonb ->> '%s' AS DOUBLE PRECISION) END", key, key)
		}
		yearStart = "CAST(EXTRACT(EPOCH FROM make_date(CAST(year AS INTEGER), 1, 1)) AS BIGINT)"
	}
	var popularity []string
	for _, key := range []string{"popularity", "fans", "listeners"} {
		value := numberValue(key)
		popularity = append(popularity, "CASE WHEN ("+value+") > 0 THEN ("+value+") END")
	}
	rank := musicReleaseRankSQL(textValue, "title")
	date := "(-CASE WHEN released > 0 THEN released WHEN year BETWEEN 1 AND 9999 THEN " + yearStart + " ELSE 0 END)"
	score := "(-COALESCE(" + strings.Join(popularity, ", ") + ", 0))"
	// PostgreSQL needs every index expression in its own parentheses.
	return "(" + rank + "), " + date + ", " + score + ", sort_title, seq"
}

func musicReleaseRankSQL(textValue func(string) string, title string) string {
	var types []string
	for _, key := range []string{"releaseType", "release_type", "albumType", "album_type", "type"} {
		types = append(types, "NULLIF(TRIM("+textValue(key)+"), '')")
	}
	return `CASE lower(COALESCE(` + strings.Join(types, ", ") + `, ''))
		WHEN 'album' THEN 0 WHEN 'studio' THEN 0 WHEN 'studio album' THEN 0 WHEN 'lp' THEN 0
		WHEN 'ep' THEN 1 WHEN 'single' THEN 2
		WHEN 'compilation' THEN 3 WHEN 'greatest hits' THEN 3 WHEN 'anthology' THEN 3 WHEN 'live' THEN 3 WHEN 'soundtrack' THEN 3
		WHEN 'remix' THEN 4 WHEN 'remixes' THEN 4 WHEN 'b-side' THEN 4 WHEN 'b-sides' THEN 4
		WHEN 'bsides' THEN 4 WHEN 'instrumental' THEN 4 WHEN 'karaoke' THEN 4
		ELSE CASE
			WHEN lower(` + title + `) LIKE '%remix%' OR lower(` + title + `) LIKE '%b-side%' OR lower(` + title + `) LIKE '%b side%' THEN 4
			WHEN lower(` + title + `) LIKE '%greatest hits%' OR lower(` + title + `) LIKE '%best of%' OR lower(` + title + `) LIKE '%anthology%' OR lower(` + title + `) LIKE '%compilation%' THEN 3
			WHEN COALESCE(` + strings.Join(types, ", ") + `, '') = '' THEN 0
			ELSE 5 END
		END`
}

func (s *Service) ArtistReleases(ctx context.Context, q BrowseQuery) (BrowsePage, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultBrowseLimit
	}
	limit = min(limit, MaxBrowseLimit)
	parent := string(q.ParentRef)
	tally, err := s.browseTallyProbe(ctx, q, parent, "")
	if err != nil {
		return BrowsePage{}, err
	}
	plan, err := s.buildBrowsePlan(ctx, q, parent, "", "idx", "int", false, false, limit, tally)
	if err != nil || plan.empty {
		return BrowsePage{}, err
	}

	order := artistReleaseOrder(store.DialectOf(s.db))
	where, args := plan.fullWhereAndArgs()
	offset := max(q.Offset, 0)
	if q.Cursor != "" {
		if legacy, err := strconv.Atoi(q.Cursor); err == nil {
			offset = max(0, legacy)
		} else {
			cur, err := decodeBrowseCursor(q.Cursor)
			if err != nil || cur.Sort != "artist_release" {
				return BrowsePage{}, fmt.Errorf("invalid page position")
			}
			seq, err := strconv.ParseInt(cur.ItemRef, 10, 64)
			if err != nil {
				return BrowsePage{}, fmt.Errorf("invalid page position")
			}
			where += " AND (" + order + ") > (?, ?, ?, ?, ?)"
			args = append(append([]any(nil), args...), cur.Phase, cur.IntVal, cur.FloatVal, cur.StrVal, seq)
		}
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, "SELECT "+prefixedItemCols("i.")+", "+order+
		" FROM plugin_items i WHERE "+where+" ORDER BY "+order+" LIMIT ? OFFSET ?",
		append(append([]any(nil), args...), limit+1, offset)...)
	if err != nil {
		return BrowsePage{}, err
	}
	defer rows.Close()
	var page BrowsePage
	var last browseCursor
	for rows.Next() {
		if len(page.Items) == limit {
			page.NextCursor = encodeBrowseCursor(last)
			break
		}
		var seq int64
		item, _, _, err := scanItemRowExtra(rows, &last.Phase, &last.IntVal, &last.FloatVal, &last.StrVal, &seq)
		if err != nil {
			return BrowsePage{}, err
		}
		last.Sort, last.ItemRef = "artist_release", strconv.FormatInt(seq, 10)
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return BrowsePage{}, err
	}
	if err := rows.Close(); err != nil {
		return BrowsePage{}, err
	}
	if err := s.hydrateArtSlice(ctx, page.Items); err != nil {
		return BrowsePage{}, err
	}
	page.Total, page.TotalExact, err = s.resolveBrowseTotal(ctx, q, plan, true, parent, tally, q.Cursor == "" && q.Offset == 0 && page.NextCursor == "", len(page.Items))
	return page, err
}
