package networkindex

import (
	"strconv"
	"strings"
)

const (
	dirtyMembership = 1 << iota
	dirtyOrder
	dirtyGenres
	dirtyKeywords
	dirtyFacts
)

func sqliteTitleDirtyTriggers() string {
	var sql strings.Builder
	add := func(name, event, table, when, body string) {
		sql.WriteString("CREATE TRIGGER IF NOT EXISTS network_dirty_" + name + " AFTER " + event +
			" ON " + table + " WHEN EXISTS (SELECT 1 FROM network_index_membership_bulk WHERE fresh=1) AND (" + when + ") BEGIN " + body + " END;")
	}
	queue := func(row string, mask int) string {
		return "INSERT INTO network_index_title_dirty VALUES(" + row + ".key," + strconv.Itoa(mask) +
			") ON CONFLICT(key) DO UPDATE SET mask=mask|excluded.mask WHERE (mask&excluded.mask)=0;"
	}
	changes := func(fields string) string {
		var terms []string
		for _, field := range strings.Split(fields, ",") {
			terms = append(terms, "OLD."+field+" IS NOT NEW."+field)
		}
		return strings.Join(terms, " OR ")
	}
	add("title_insert", "INSERT", "catalog_titles", "NEW.type='show'", queue("NEW", dirtyMembership))
	add("title_delete", "DELETE", "catalog_titles", "OLD.type='show'", queue("OLD", dirtyMembership))
	for _, group := range []struct {
		name, fields, extra string
		mask                int
	}{
		{"member", "key,type,adult,browsable,manual_type,manual_library,content_rating_rank,released_ts,release_epoch",
			changes("key,type,adult,browsable,manual_type,manual_library,content_rating_rank,release_known"), dirtyMembership},
		{"order", "rating,popularity,released_ts", changes("rating,popularity,released_ts"), dirtyOrder},
		{"year", "year", changes("year"), dirtyGenres},
		{"facts", "language,runtime_sec,vote_count,popularity", changes("language,runtime_sec,vote_count,popularity"), dirtyFacts},
	} {
		add(group.name+"_update", "UPDATE OF "+group.fields, "catalog_titles",
			"(OLD.type='show' OR NEW.type='show') AND ("+group.extra+")",
			queue("OLD", group.mask)+queue("NEW", group.mask))
	}
	for _, field := range []struct {
		table, column string
		mask          int
	}{
		{"catalog_studios", "studio", dirtyMembership}, {"catalog_genres", "genre", dirtyGenres},
		{"catalog_keywords", "keyword", dirtyKeywords}, {"catalog_countries", "country", dirtyFacts},
	} {
		add(field.column+"_insert", "INSERT", field.table, "1=1", queue("NEW", field.mask))
		add(field.column+"_delete", "DELETE", field.table, "1=1", queue("OLD", field.mask))
		fields := "key," + field.column
		add(field.column+"_update", "UPDATE OF "+fields, field.table, changes(fields), queue("OLD", field.mask)+queue("NEW", field.mask))
	}
	return sql.String()
}
