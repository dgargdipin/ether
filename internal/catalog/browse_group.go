package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func (c *Catalog) compileBrowseGroup(ctx context.Context, g *core.FilterGroup, alias string, kind core.KeyKind, rootType core.MediaType) (string, []any, error) {
	return c.compileBrowseGroupForRow(ctx, g, alias, kind, rootType, false)
}

func (c *Catalog) compileBrowseGroupForRow(ctx context.Context, g *core.FilterGroup, alias string, kind core.KeyKind, rootType core.MediaType, typed bool) (string, []any, error) {
	if g.MatchNone {
		return "1=0", nil, nil
	}
	if g.Scope != "" {
		return c.compileScopedBrowseGroup(ctx, g, alias, kind, rootType)
	}
	if g.ParentOnly && kind != 0 {
		copy := *g
		copy.ParentOnly = false
		return c.compileBrowseGroup(ctx, &copy, "t", 0, core.TypeShow)
	}
	if g.OnWatchlist != nil || g.Watchlist != nil || g.Favorite != nil || g.StateField != "" ||
		g.Watched != nil || g.Unwatched != nil || g.InProgress != nil || g.History != nil ||
		g.LastViewedAfter > 0 || g.LastViewedBefore > 0 {
		var parts []string
		var args []any

		addWatch := func(cond string, want bool) {
			if g.UserID <= 0 {
				if want {
					parts = append(parts, "1=0")
				} else {
					parts = append(parts, "1=1")
				}
				return
			}
			if want {
				parts = append(parts, alias+".key IN (SELECT w.rating_key FROM state_watch w WHERE w.user_id=? AND "+cond+")")
			} else {
				parts = append(parts, "NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key="+alias+".key AND "+cond+")")
			}
			args = append(args, g.UserID)
		}

		addWatchlist := func(want bool) {
			if g.UserID <= 0 {
				if want {
					parts = append(parts, "1=0")
				} else {
					parts = append(parts, "1=1")
				}
				return
			}
			if want {
				parts = append(parts, alias+".key IN (SELECT w.item_key FROM watchlist_items w WHERE w.user_id=?)")
			} else {
				parts = append(parts, "NOT EXISTS (SELECT 1 FROM watchlist_items w WHERE w.user_id=? AND w.item_key="+alias+".key)")
			}
			args = append(args, g.UserID)
		}

		if g.OnWatchlist != nil {
			addWatchlist(*g.OnWatchlist)
		}
		if g.Watchlist != nil {
			addWatchlist(*g.Watchlist)
		}
		if g.Favorite != nil {
			if g.UserID <= 0 {
				if *g.Favorite {
					parts = append(parts, "1=0")
				} else {
					parts = append(parts, "1=1")
				}
			} else if *g.Favorite {
				parts = append(parts, alias+".key IN (SELECT CAST(fav.subject_id AS BIGINT) FROM favorites_items fav WHERE fav.viewer_id=? AND fav.kind='title')")
				args = append(args, g.UserID)
			} else {
				parts = append(parts, "NOT EXISTS (SELECT 1 FROM favorites_items fav WHERE fav.viewer_id=? AND fav.kind='title' AND fav.subject_id=CAST("+alias+".key AS TEXT))")
				args = append(args, g.UserID)
			}
		}
		addWatched := func(want bool) {
			if g.UserID <= 0 {
				if want {
					parts = append(parts, "1=0")
				} else {
					parts = append(parts, "1=1")
				}
				return
			}
			clause, wArgs := c.watchedPredicateSQL(alias, kind, rootType, g.UserID, want)
			parts = append(parts, clause)
			args = append(args, wArgs...)
		}
		if g.Watched != nil {
			addWatched(*g.Watched)
		}
		if g.Unwatched != nil {
			addWatched(!*g.Unwatched)
		}
		if g.InProgress != nil {
			if g.UserID <= 0 {
				if *g.InProgress {
					parts = append(parts, "1=0")
				} else {
					parts = append(parts, "1=1")
				}
			} else {
				p := "EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + alias + ".key" +
					" AND (w.view_offset_ns>0 OR (w.reading_locator<>'' AND w.reading_fraction>0 AND w.reading_fraction<?)))"
				if !*g.InProgress {
					p = "NOT " + p
				}
				parts = append(parts, p)
				args = append(args, g.UserID, core.ReadingCompletedThreshold)
			}
		}
		if g.History != nil {
			addWatch("(w.last_viewed_at>0 OR w.view_count>0 OR w.view_offset_ns>0)", *g.History)
		}
		if g.LastViewedAfter > 0 || g.LastViewedBefore > 0 {
			if g.UserID <= 0 {
				parts = append(parts, "1=0")
			} else {
				p := alias + ".key IN (SELECT w.rating_key FROM state_watch w WHERE w.user_id=? AND w.last_viewed_at>0"
				args = append(args, g.UserID)
				// state_watch timestamps are nanoseconds; Plex filter bounds
				// and unixOrZero use whole seconds.
				const maxSeconds = int64(9223372036)
				if g.LastViewedAfter > 0 {
					if g.LastViewedAfter > maxSeconds {
						p += " AND 1=0"
					} else {
						p += " AND w.last_viewed_at>=?"
						args = append(args, g.LastViewedAfter*1_000_000_000)
					}
				}
				if g.LastViewedBefore > 0 && g.LastViewedBefore < maxSeconds {
					p += " AND w.last_viewed_at<?"
					args = append(args, (g.LastViewedBefore+1)*1_000_000_000)
				}
				parts = append(parts, p+")")
			}
		}
		if g.StateField != "" {
			if g.StateField == "viewedLeafCount" || g.StateField == "viewedOrInProgressLeafCount" || g.StateField == "unviewedLeafCount" || g.StateField == "unwatchedLeaves" {
				op := ""
				switch g.StateOperator {
				case "=", "==":
					op = "="
				case "!=", "!==":
					op = "<>"
				case "<<", "<":
					op = "<"
				case "<<=", "<=":
					op = "<="
				case ">>", ">":
					op = ">"
				case ">>=", ">=":
					op = ">="
				default:
					return "", nil, fmt.Errorf("invalid leaf operator")
				}
				predicate := "COALESCE(w.view_count,0)>0"
				if g.StateField == "viewedOrInProgressLeafCount" {
					predicate = "(COALESCE(w.view_count,0)>0 OR COALESCE(w.view_offset_ns,0)>0)"
				}
				if g.StateField == "unviewedLeafCount" || g.StateField == "unwatchedLeaves" {
					predicate = "COALESCE(w.view_count,0)=0"
				}
				seasonClause := " AND (" + alias + ".type IN ('show','episode') OR e.season=" + alias + ".season)"
				if g.StateField == "unwatchedLeaves" {
					seasonClause = ""
				}
				col := "(SELECT COUNT(*) FROM catalog_titles e LEFT JOIN state_watch w ON w.rating_key=e.key AND w.user_id=? WHERE e.show_key=CASE WHEN " + alias + ".type='show' THEN " + alias + ".key ELSE " + alias + ".show_key END AND e.type='episode' AND e.season>0" + seasonClause + " AND e.adult=0 AND e.release_known=1 AND e.released_ts<=? AND " + predicate + ")"
				value := g.StateValue
				if g.StateField == "unwatchedLeaves" {
					if value == 1 {
						op = ">"
					} else {
						op = "="
					}
					value = 0
				}
				parts = append(parts, col+op+"?")
				args = append(args, g.UserID, c.now().Unix(), value)
			} else {
				column := ""
				scale := int64(1)
				switch g.StateField {
				case "viewCount":
					column = "w.view_count"
				case "skipCount":
					column = "0"
				case "viewOffset":
					column = "w.view_offset_ns"
					scale = 1000000
				case "lastViewedAt":
					column = "w.last_viewed_at/1000000000"
				case "lastRatedAt":
					column = "w.rating_at/1000000000"
				case "lastSkippedAt":
					column = "0"
				default:
					return "", nil, fmt.Errorf("invalid state field")
				}
				op := ""
				switch g.StateOperator {
				case "=", "==":
					op = "="
				case "!=", "!==":
					op = "<>"
				case "<<", "<":
					op = "<"
				case "<<=", "<=":
					op = "<="
				case ">>", ">":
					op = ">"
				case ">>=", ">=":
					op = ">="
				default:
					return "", nil, fmt.Errorf("invalid state operator")
				}
				if g.StateField == "viewOffset" || g.StateField == "lastViewedAt" || g.StateField == "lastRatedAt" || g.StateField == "lastSkippedAt" {
					parts = append(parts, "COALESCE((SELECT "+column+" FROM state_watch w WHERE w.user_id=? AND w.rating_key="+alias+".key),0)"+op+"?")
					args = append(args, g.UserID, g.StateValue*scale)
				} else {
					parts = append(parts, "EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key="+alias+".key AND "+column+op+"?)")
					args = append(args, g.UserID, g.StateValue)
				}
			}
		}
		return strings.Join(parts, " AND "), args, nil
	}
	if g.Filter != nil {
		f := *g.Filter
		if kind == 0 {
			return c.browseWhere(ctx, f)
		}
		if typed {
			nested := f.Group
			f.Group = nil
			sql, args, err := c.browseWhereMode(ctx, f, true)
			if err != nil {
				return "", nil, err
			}
			sql = "EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=" + alias + ".key AND " + sql + ")"
			if nested != nil {
				clause, values, err := c.compileBrowseGroupForRow(ctx, nested, alias, kind, rootType, true)
				if err != nil {
					return "", nil, err
				}
				sql += " AND (" + clause + ")"
				args = append(args, values...)
			}
			return sql, args, nil
		}
		show, excluded := splitStoredFilter(f, kind)
		sql, args, err := c.browseWhere(ctx, show)
		if err != nil {
			return "", nil, err
		}
		child, vals := c.childFilterConds(ctx, alias, f, excluded)
		if len(child) > 0 {
			sql += " AND " + strings.Join(child, " AND ")
			args = append(args, vals...)
		}
		if f.Group != nil {
			nested, values, err := c.compileBrowseGroup(ctx, f.Group, alias, kind, rootType)
			if err != nil {
				return "", nil, err
			}
			sql += " AND (" + nested + ")"
			args = append(args, values...)
		}
		return sql, args, nil
	}
	if g.Operator != "and" && g.Operator != "or" {
		return "", nil, fmt.Errorf("catalog: invalid filter group operator %q", g.Operator)
	}
	parts := make([]string, 0, len(g.Children))
	var args []any
	for i := range g.Children {
		sql, vals, err := c.compileBrowseGroupForRow(ctx, &g.Children[i], alias, kind, rootType, typed)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, "("+sql+")")
		args = append(args, vals...)
	}
	if len(parts) == 0 {
		return "1=1", nil, nil
	}
	op := " AND "
	if g.Operator == "or" {
		op = " OR "
	}
	return strings.Join(parts, op), args, nil
}

// compileScopedBrowseGroup applies the entire subtree to the same hierarchy
// row. The child lookup follows the catalog's show_key and season indexes.
func (c *Catalog) compileScopedBrowseGroup(ctx context.Context, g *core.FilterGroup, alias string, kind core.KeyKind, rootType core.MediaType) (string, []any, error) {
	scope := g.Scope
	leaf := *g
	leaf.Scope = ""
	result := rootType
	switch kind {
	case core.KindSeason:
		result = core.TypeSeason
	case core.KindEpisode:
		result = core.TypeEpisode
	}
	if scope == result {
		return c.compileBrowseGroupForRow(ctx, &leaf, alias, kind, rootType, true)
	}
	if scope == core.TypeShow && kind != 0 {
		return c.compileBrowseGroup(ctx, &leaf, "t", 0, core.TypeShow)
	}
	if (result == core.TypeMovie || scope == core.TypeMovie) || (kind == 0 && result != core.TypeShow) {
		return "1=0", nil, nil
	}
	childKind := core.KindEpisode
	if scope == core.TypeSeason {
		childKind = core.KindSeason
	}
	showKey := alias + ".show_key"
	if result == core.TypeShow {
		showKey = alias + ".key"
	}
	const child = "scoped_child"
	match := child + ".show_key=" + showKey
	if kind != 0 {
		match += " AND " + child + ".season=" + alias + ".season"
	}
	availability := child + ".release_known=1 AND " + child + ".released_ts<=?"
	if childKind == core.KindSeason {
		availability = "((" + availability + ") OR " + child + ".season=0)"
	}
	predicate, args, err := c.compileBrowseGroupForRow(ctx, &leaf, child, childKind, core.TypeShow, true)
	if err != nil {
		return "", nil, err
	}
	where := child + ".type=? AND " + child + ".adult=0 AND " + availability + " AND (" + predicate + ")"
	args = append([]any{scope, c.now().Unix()}, args...)
	if result == core.TypeShow && scope == core.TypeEpisode {
		if uid, ok := episodeResumeViewer(&leaf); ok {
			// A positive progress constraint can start from this viewer's
			// resume index and resolve each episode by its primary key.
			return alias + ".key IN (SELECT " + child + ".show_key FROM state_watch resume CROSS JOIN catalog_titles " +
					child + " WHERE resume.user_id=? AND resume.view_offset_ns>0 AND " + child + ".key=resume.rating_key AND " + where + ")",
				append([]any{uid}, args...), nil
		}
	}
	return "EXISTS (SELECT 1 FROM catalog_titles " + child + " WHERE " + match + " AND " + where + ")", args, nil
}
