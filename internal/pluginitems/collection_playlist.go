package pluginitems

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// playlistReverseIndex is the reverse lookup of playlist members, and
// playlistReverseIndexDef its definition after ON.
const (
	playlistReverseIndex    = "plugin_item_members_by_member"
	playlistReverseIndexDef = "plugin_item_members(item_ref,member_ref,position)"
)

func init() {
	store.Register("pluginitems", 34, `CREATE INDEX IF NOT EXISTS `+playlistReverseIndex+` ON `+playlistReverseIndexDef+`;`)
	store.RegisterDialect("pluginitems", 34, store.Postgres, `SELECT 1;`)
	// Built by the leader after start (ensurePlaylistIndex), not by the
	// migration. store.RepairMissingIndexes rebuilds it if it goes missing.
	store.RegisterRuntimeIndex(store.Postgres, store.ExpectedIndex{Name: playlistReverseIndex, Table: "plugin_item_members", Def: "ON " + playlistReverseIndexDef}, nil)
}

// PostgreSQL builds the optional reverse lookup outside migrations and
// transactions. A missing or interrupted build uses the bounded position plan.
func (s *Service) runPlaylistIndexWorker() {
	defer close(s.playlistIndexDone)
	ctx := s.bgCtx
	for {
		valid, err := s.ensurePlaylistIndex(ctx)
		if valid {
			s.playlistReverseReady.Store(true)
			return
		}
		if err != nil && ctx.Err() == nil {
			s.log.Warn("plugin playlist index build deferred", "err", err)
		}
		timer := time.NewTimer(30 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) ensurePlaylistIndex(ctx context.Context) (bool, error) {
	valid, err := store.PostgresIndexValid(ctx, s.db, playlistReverseIndex)
	if err != nil || valid || !s.leader() {
		return valid, err
	}
	return store.TryPostgresIndexBuild(ctx, s.db, func(conn *sql.Conn) error {
		return store.BuildPostgresIndex(ctx, conn, playlistReverseIndex, playlistReverseIndexDef)
	})
}

type PlaylistGrant struct {
	CollectionID int64
	Policy       *libraryfilter.Filter
}

type GrantedPlaylistResult struct {
	Items      []core.KindItem
	Positions  []int
	NextCursor string
	Total      int
	TotalExact bool
}

// GrantedPlaylistOrderedPage seeks the ordered edge index, tests the viewer's
// grant (including every registered ancestor), then limits eligible edges.
// The reverse index is used to drive sparse grants without descendants.
func (s *Service) GrantedPlaylistOrderedPage(ctx context.Context, q BrowseQuery, playlist core.ItemRef, grants []PlaylistGrant, cursor string, limit int) (GrantedPlaylistResult, error) {
	if len(grants) == 0 {
		return GrantedPlaylistResult{TotalExact: true}, nil
	}
	limit = min(max(1, limit), MaxBrowseLimit)
	isPG := store.DialectOf(s.db) == store.Postgres
	var ready bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_playlist_order_ready WHERE playlist_ref=?)`, playlist).Scan(&ready); err != nil {
		return GrantedPlaylistResult{}, err
	}
	col, kind, desc, _ := parseBrowseSort(q)
	position := q.Sort == "" || q.Sort == "position"
	if position {
		col, kind, desc = "position", "int", false
	}
	if kind == "field" || kind == "last_viewed" {
		col, kind = "sort_title", "str"
	}
	dir, op := "ASC", ">"
	if desc {
		dir, op = "DESC", "<"
	}

	where, args, _, empty, err := s.buildBrowsePredicates(ctx, q, "", q.Level, "sort_title", "str", false, false, limit, browseTallyInfo{})
	if err != nil || empty {
		return GrantedPlaylistResult{}, err
	}
	var policy strings.Builder
	var policyArgs, ids []any
	for n, g := range grants {
		if n > 0 {
			policy.WriteString(" OR ")
		}
		policy.WriteString("(g.collection_id=?")
		ids = append(ids, g.CollectionID)
		policyArgs = append(policyArgs, g.CollectionID)
		if err := s.appendVisibilityForViewer(ctx, &policy, &policyArgs, q.LibraryID, g.Policy, false, q.ViewerID); err != nil {
			return GrantedPlaylistResult{}, err
		}
		policy.WriteString(")")
	}

	useReverse := position && (!isPG || s.playlistReverseReady.Load())
	if useReverse {
		for _, g := range grants {
			tally, err := s.collectionBrowseTally(ctx, BrowseQuery{LibraryID: q.LibraryID, CollectionID: g.CollectionID, AnyLevel: true}, "", "")
			if err != nil {
				return GrantedPlaylistResult{}, err
			}
			if tally.total > 128 {
				useReverse = false
				break
			}
		}
	}
	var from, sortExpr, scope string
	var scopeArgs []any
	mJoin := " CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=m.member_ref"
	if isPG {
		mJoin = " CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=m.member_ref LIMIT 1) i"
	}
	if useReverse {
		// Probe at most the known small collection for a granted container.
		// Container grants use the position index and an ancestor lookup,
		// irrespective of how many descendants the grant covers.
		var hasChildren bool
		assess := append(append([]any(nil), ids...), int64(q.LibraryID))
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_collection_items g
			WHERE g.collection_id IN (`+store.Placeholders(len(ids))+`) AND g.library_id=? AND g.live=1 AND g.part_key=0
			AND EXISTS(SELECT 1 FROM plugin_items p WHERE p.library_id=g.library_id AND p.parent_ref=g.source_ref LIMIT 1))`, assess...).Scan(&hasChildren)
		if err != nil {
			return GrantedPlaylistResult{}, err
		}
		useReverse = !hasChildren
	}
	if useReverse {
		edges := " CROSS JOIN plugin_item_members m INDEXED BY plugin_item_members_by_member ON m.item_ref=? AND m.member_ref=g.source_ref"
		if isPG {
			edges = " CROSS JOIN LATERAL (SELECT position,member_ref FROM plugin_item_members WHERE item_ref=? AND member_ref=g.source_ref LIMIT ALL OFFSET 0) m"
		}
		from = "plugin_collection_items g" + edges + mJoin
		sortExpr = "m.position"
		scope = "g.collection_id IN (" + store.Placeholders(len(ids)) + ") AND g.library_id=? AND g.live=1 AND g.part_key=0 AND (" + policy.String() + ")"
		scopeArgs = append([]any{string(playlist)}, ids...)
		scopeArgs = append(scopeArgs, int64(q.LibraryID))
		scopeArgs = append(scopeArgs, policyArgs...)
	} else {
		from = "plugin_item_members m" + mJoin
		sortExpr = "i." + col
		if position {
			sortExpr = "m.position"
		}
		playlistColumn := "m.item_ref"
		if ready {
			from = "plugin_playlist_order m" + mJoin
			if col != "updated_at" {
				sortExpr = "m." + col
			}
			playlistColumn = "m.playlist_ref"
		}
		scope = playlistColumn + `=? AND EXISTS (
			WITH RECURSIVE ancestors(ref,depth) AS (
				SELECT i.item_ref,0 UNION ALL
				SELECT p.parent_ref,a.depth+1 FROM ancestors a JOIN plugin_items p ON p.item_ref=a.ref
				WHERE p.parent_ref<>'' AND a.depth<5
			)
			SELECT 1 FROM ancestors a JOIN plugin_collection_items g ON g.item_ref=a.ref
			WHERE g.collection_id IN (` + store.Placeholders(len(ids)) + `) AND g.library_id=i.library_id AND g.live=1 AND g.part_key=0
			AND (` + policy.String() + `)
		)`
		scopeArgs = append([]any{string(playlist)}, ids...)
		scopeArgs = append(scopeArgs, policyArgs...)
		if ready {
			scope += ` AND m.live=1 AND EXISTS (SELECT 1 FROM plugin_item_members e
				WHERE e.item_ref=m.playlist_ref AND e.position=m.position AND e.member_ref=m.member_ref)`
			if q.MaxContentRating != "" {
				scope += " AND m.rating_level>0 AND m.rating_level<=?"
				scopeArgs = append(scopeArgs, int(contentrating.EnforceLevelOf(q.MaxContentRating)))
			}
		}
	}
	queryArgs := append(scopeArgs, args...)
	out := GrantedPlaylistResult{}
	exact := core.ExactListingTotal(ctx)
	if exact {
		count := "COUNT(*)"
		if useReverse {
			count = "COUNT(DISTINCT m.position)"
		}
		if err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT "+count+" FROM "+from+" WHERE "+scope+" AND "+where, queryArgs...).Scan(&out.Total); err != nil {
			return GrantedPlaylistResult{}, err
		}
		out.TotalExact = true
	}
	if cursor != "" {
		cur, err := decodeBrowseCursor(cursor)
		if err != nil {
			return GrantedPlaylistResult{}, err
		}
		pos, err := strconv.Atoi(cur.ItemRef)
		if err != nil {
			return GrantedPlaylistResult{}, err
		}
		var value any = cur.IntVal
		if kind == "str" {
			value = cur.StrVal
		} else if kind == "float" {
			value = cur.FloatVal
		}
		where += " AND (" + sortExpr + ",m.position) " + op + " (?,?)"
		queryArgs = append(queryArgs, value, pos)
	}
	selectWord := "SELECT "
	if useReverse {
		selectWord += "DISTINCT "
	}
	statement := selectWord + "i.item_ref,m.position," + sortExpr + " AS order_value FROM " + from + " WHERE " + scope + " AND " + where +
		" ORDER BY order_value " + dir + ",m.position " + dir + " LIMIT ?"
	if !exact && ready && !useReverse && col != "updated_at" && q.MaxContentRating != "" {
		cap := int(contentrating.EnforceLevelOf(q.MaxContentRating))
		if cap <= 0 {
			return GrantedPlaylistResult{}, nil
		}
		if !isPG {
			from = strings.Replace(from, "plugin_playlist_order m", "plugin_playlist_order m INDEXED BY plugin_playlist_rating_"+col, 1)
		}
		var arms []string
		var params []any
		for band := 1; band <= cap; band++ {
			arms = append(arms, "SELECT * FROM (SELECT i.item_ref,m.position,"+sortExpr+" AS order_value FROM "+from+
				" WHERE "+scope+" AND "+where+" AND m.rating_level=? ORDER BY order_value "+dir+",m.position "+dir+" LIMIT ?) band")
			params = append(params, queryArgs...)
			params = append(params, band, limit+1)
		}
		statement = "SELECT * FROM (" + strings.Join(arms, " UNION ALL ") + ") entries ORDER BY order_value " + dir + ",position " + dir + " LIMIT ?"
		queryArgs = params
	}

	queryArgs = append(queryArgs, limit+1)
	if exact {
		statement += " OFFSET ?"
		queryArgs = append(queryArgs, max(q.Offset, 0))
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, statement, queryArgs...)
	if err != nil {
		return GrantedPlaylistResult{}, err
	}
	var refs []core.ItemRef
	var anchor browseCursor
	for rows.Next() {
		if len(refs) == limit {
			out.NextCursor = encodeBrowseCursor(anchor)
			break
		}
		var ref core.ItemRef
		var pos int
		var value browseSortValue
		var dest any = &value.Int
		if kind == "str" {
			dest = &value.Str
		} else if kind == "float" {
			dest = &value.Float
		}
		if err = rows.Scan(&ref, &pos, dest); err != nil {
			rows.Close()
			return GrantedPlaylistResult{}, err
		}
		refs = append(refs, ref)
		out.Positions = append(out.Positions, pos)
		anchor = newBrowseCursor(col, desc, strconv.Itoa(pos), value)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return GrantedPlaylistResult{}, err
	}
	byRef, err := s.fetchItemsByRefsWithArt(ctx, refs)
	if err != nil {
		return GrantedPlaylistResult{}, err
	}
	positions := out.Positions[:0]
	for n, ref := range refs {
		if item, ok := byRef[ref]; ok {
			out.Items = append(out.Items, item)
			positions = append(positions, out.Positions[n])
		}
	}
	out.Positions = positions
	return out, nil
}

// GrantedPlaylistPage is the natural-position compatibility entry point.
func (s *Service) GrantedPlaylistPage(ctx context.Context, q BrowseQuery, playlist core.ItemRef, grants []PlaylistGrant, after, limit, _ int) ([]core.KindItem, []int, int, error) {
	cursor := ""
	if after >= 0 {
		cursor = encodeBrowseCursor(newBrowseCursor("position", false, strconv.Itoa(after), browseSortValue{Int: int64(after)}))
	}
	out, err := s.GrantedPlaylistOrderedPage(ctx, q, playlist, grants, cursor, limit)
	if err != nil {
		return nil, nil, -1, err
	}
	next := -1
	if out.NextCursor != "" && len(out.Positions) > 0 {
		next = out.Positions[len(out.Positions)-1]
	}
	return out.Items, out.Positions, next, nil
}
