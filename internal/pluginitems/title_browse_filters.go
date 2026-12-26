package pluginitems

import (
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// pluginTitleRequestPredicate filters the title as it is projected for
// MediaBrowser. A collection's picked rows use the same facts as their
// source titles, with the picked part's sort name and runtime when present.
// genresIndexed is TitleRankPolicy.TitleGenresIndexed.
func pluginTitleRequestPredicate(d store.Dialect, q BrowseQuery, decl plugins.MediaKindMeta, genresIndexed bool) (string, []any) {
	f := q.TitleFilter
	name := "i.sort_title"
	if q.CollectionID > 0 {
		name = "r.sort_title"
	}
	lo, hi, bounded, none := core.SortNameBounds(*f)
	if none {
		return "0=1", nil
	}
	var conditions []string
	var args []any
	add := func(sql string, bind ...any) {
		conditions = append(conditions, sql)
		args = append(args, bind...)
	}
	if bounded {
		add(name + "<>''")
		if d == store.Postgres {
			name += ` COLLATE "C"`
		}
		if lo != "" {
			add(name+" >= ?", lo)
		}
		if hi != "" {
			add(name+" < ?", hi)
		}
	}
	if len(f.Genres) > 0 {
		match, bind := titleGenrePredicate(d, genresIndexed, extraTitleGenreFields(decl), f.Genres)
		add(match, bind...)
	}
	if f.Studio != "" || len(f.Studios) > 0 {
		names := f.Studios
		if f.Studio != "" {
			names = []string{f.Studio}
		}
		match, bind := store.FoldInSQL(d, "st.value", foldProjectionValues(names))
		studios := projectedTextValues(d, []string{"studio", "studios", "channel", "publisher", "author"})
		add("EXISTS (SELECT 1 FROM ("+studios+") st WHERE "+match+")", bind...)
	}
	if len(f.Tags) > 0 {
		match, bind := sharefilter.OwnerTagMatchSQL([]string{memberKeySQL(q.CollectionID > 0)}, f.Tags)
		add(match, bind...)
	}
	if len(f.TagNames) > 0 {
		// Plugin titles carry no provider keywords: a tag name matches their
		// owner tags only.
		match, bind := sharefilter.OwnerTagMatchSQL([]string{memberKeySQL(q.CollectionID > 0)}, f.TagNames)
		add(match, bind...)
	}
	year := projectedTitleYear(d)
	if f.YearFrom > 0 {
		add(year+">=?", f.YearFrom)
	}
	if f.YearTo > 0 {
		add(year+"<=? AND "+year+">0", f.YearTo)
	}
	if len(f.Years) > 0 {
		bind := make([]any, len(f.Years))
		for i, y := range f.Years {
			bind[i] = y
		}
		add(year+" IN ("+store.Placeholders(len(bind))+")", bind...)
	}
	if len(f.ContentRatings) > 0 {
		match, bind := pluginRatingMatches(d, f.ContentRatings)
		add(match, bind...)
	}
	if f.MinRating > 0 {
		add("i.rating>=?", f.MinRating)
	}
	if len(f.ReleasedFilters) > 0 {
		add("i.released>0")
		for _, rf := range f.ReleasedFilters {
			match, bind := projectedReleasePredicate(rf)
			add(match, bind...)
		}
	}
	if f.MinRuntime > 0 || f.MaxRuntime > 0 {
		var durationFields []string
		for _, field := range decl.Fields {
			if field.Type == "duration" {
				durationFields = append(durationFields, field.Key)
			}
		}
		durationFields = append(durationFields, "duration", "runtime", "length")
		duration := "COALESCE(" + positiveRankField(d == store.Postgres, durationFields, true) + ",0)"
		if q.CollectionID > 0 {
			duration = "CASE WHEN r.part_key>0 THEN COALESCE((SELECT part.duration_sec FROM plugin_item_parts part WHERE part.seq=r.part_key-" +
				strconv.FormatInt(core.PluginKeyOffset, 10) + "),0) ELSE " + duration + " END"
		}
		if f.MinRuntime > 0 {
			add(duration+">=?", f.MinRuntime.Seconds())
		}
		if f.MaxRuntime > 0 {
			add(duration+"<=?", f.MaxRuntime.Seconds())
		}
	}
	return strings.Join(conditions, " AND "), args
}

func projectedTitleYear(d store.Dialect) string {
	if d == store.Postgres {
		return "COALESCE(NULLIF(i.year,0),CASE WHEN i.released>0 THEN CAST(EXTRACT(YEAR FROM to_timestamp(i.released) AT TIME ZONE 'UTC') AS BIGINT) END,0)"
	}
	return "COALESCE(NULLIF(i.year,0),CASE WHEN i.released>0 THEN CAST(strftime('%Y',i.released,'unixepoch') AS BIGINT) END,0)"
}

func projectedReleasePredicate(f core.DateFilter) (string, []any) {
	const day = 86400
	switch f.Op {
	case ">>":
		return "i.released>?", []any{f.Unix}
	case ">=":
		return "i.released>=?", []any{f.Unix}
	case "<<":
		return "i.released<?", []any{f.Unix}
	case "<=":
		end := f.Unix
		if f.SpanDay {
			end += day - 1
		}
		return "i.released<=?", []any{end}
	case "!=", "!==":
		if f.SpanDay {
			return "(i.released<? OR i.released>=?)", []any{f.Unix, f.Unix + day}
		}
		return "i.released<>?", []any{f.Unix}
	default:
		if f.SpanDay {
			return "i.released>=? AND i.released<?", []any{f.Unix, f.Unix + day}
		}
		return "i.released=?", []any{f.Unix}
	}
}
