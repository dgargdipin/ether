package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type scopedMemberSource struct {
	query string
	args  []any
	// A negative tally means this source has no maintained total.
	tally int
}

func (m scopedMemberSource) fits(ctx context.Context, db *sql.DB, limit int) (bool, error) {
	if m.query == "" {
		return false, nil
	}
	if m.tally >= 0 {
		return m.tally <= limit, nil
	}
	// Sources without a tally need only show that their membership range
	// ends before the limit. This seek walks at most limit+1 index entries.
	var overflow bool
	err := db.QueryRowContext(ctx, "SELECT EXISTS ("+m.query+" LIMIT 1 OFFSET ?)", append(slices.Clone(m.args), limit)...).Scan(&overflow)
	return !overflow, err
}

func (c *Catalog) scopedSearchMembers(ctx context.Context, scope core.Filter, kind core.MediaType) (scopedMemberSource, error) {
	d := store.DialectOf(c.db)
	if scope.IncludeKeys != nil {
		return scopedMemberSource{scopedSearchJSONKeys(d), []any{ratingKeyJSON(scope.IncludeKeys)}, len(scope.IncludeKeys)}, nil
	}
	if scope.CollectionMembers != 0 {
		return scopedMemberSource{"SELECT key FROM collections_members WHERE spec_id=? AND shared=1", []any{scope.CollectionMembers}, -1}, nil
	}
	if source := arrLibrarySource(scope); source != "" && scope.ManualLibraryID == 0 {
		if kind == core.TypeSeason || kind == core.TypeEpisode {
			kind = core.TypeShow
		}
		return scopedMemberSource{"SELECT key FROM arr_downloaded_titles WHERE source_id=? AND kind=?", []any{source, string(kind)}, -1}, nil
	}
	if !hasRestrictedCatalogueSources(scope.CatalogueSources) {
		return scopedMemberSource{}, nil
	}
	var args []any
	for _, source := range scope.CatalogueSources {
		if source == string(core.MetadataManual) && scope.ManualLibraryID != 0 {
			source = core.ManualMembershipSource(scope.ManualLibraryID)
		}
		args = append(args, core.CatalogueSourceStorageKey(source))
	}
	query := "SELECT key FROM libraries_catalogue_members WHERE source_id IN (" + placeholders(len(args)) + ")"
	if scope.ManualLibraryID != 0 {
		query += " UNION ALL SELECT key FROM catalog_titles WHERE manual_library=? AND manual_library>0"
		args = append(args, scope.ManualLibraryID)
	} else if slices.Contains(scope.CatalogueSources, string(core.MetadataManual)) {
		query += " UNION ALL SELECT key FROM catalog_titles WHERE manual_type<>''"
	}
	members := scopedMemberSource{query, args, -1}
	if id, ok := parseLocalLibrarySource(localLibrarySource(scope)); ok && scope.ManualLibraryID == 0 {
		// Some catalogue-only binaries and fixtures omit the mixed ranks.
		var installed bool
		err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations
			WHERE component='localmedia_mixed' AND version=1)`).Scan(&installed)
		if err != nil || !installed {
			return members, err
		}
		// Use the root tallies used by CountMatchedTitles. Match the source
		// range, which may contain both movies and shows.
		err = c.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(total),0) FROM local_personal_rank_counts
			WHERE library_id=? AND scope='~mixed:title' AND kind IN (3,4) AND coverage=1 AND ordering=2 AND prefix=''`, id).Scan(&members.tally)
		return members, err
	}
	return members, nil
}

func (c *Catalog) scopedMemberCTEs(m scopedMemberSource, kind core.MediaType, limit int) (string, []any, string) {
	ctes := "member_rows AS MATERIALIZED (" + m.query + " LIMIT ?)"
	args := append(slices.Clone(m.args), limit+1)
	capped := fmt.Sprintf("EXISTS (SELECT 1 FROM member_rows LIMIT 1 OFFSET %d)", limit)
	rows := "member_rows"
	if kind == core.TypeSeason || kind == core.TypeEpisode {
		// Bound both the parent range and its expansion. Several seasons or
		// episodes can inherit one library membership row.
		children := "SELECT child.key FROM parents p CROSS JOIN catalog_titles child WHERE child.show_key=p.key AND child.type=?"
		if store.DialectOf(c.db) == store.Postgres {
			children = "SELECT child.key FROM parents p CROSS JOIN LATERAL (SELECT key FROM catalog_titles WHERE show_key=p.key AND type=? OFFSET 0) child"
		}
		ctes += ", parents AS MATERIALIZED (SELECT DISTINCT key FROM member_rows), child_rows AS MATERIALIZED (" + children + " LIMIT ?)"
		args = append(args, string(kind), limit+1)
		capped += fmt.Sprintf(" OR EXISTS (SELECT 1 FROM child_rows LIMIT 1 OFFSET %d)", limit)
		rows = "child_rows"
	}
	// Duplicate memberships are possible when the library combines sources.
	return strings.Join([]string{ctes, "matches AS MATERIALIZED (SELECT DISTINCT key FROM " + rows + ")"}, ", "), args, capped
}
