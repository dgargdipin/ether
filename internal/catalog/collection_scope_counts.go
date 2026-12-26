package catalog

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A library's Collections tab total is the number of plain collections with
// a released member and a shared member the library lists. Counting them
// walked every collection the viewer can see, so the total grew with the
// number of collections.
//
// collections_scope_projection keeps, for each collection, the instant it
// enters a movie or a series library's tab: the later of its release
// projection instant and its first shared member that the catalogue tally
// counts (browsable, not adult, release known) of that type. The release
// projection's triggers refresh it in the same statement list, so no title
// write gains a trigger of its own. collections_scope_totals keeps how many
// collections of each owner and browse type have such an instant.
//
// A tab total is then those counts, less the collections whose instant is
// still to come (an index range), corrected over the collections that hold a
// title the catalogue tally re-checks (catalogue tallyUnsettled: titles
// released within the last hour or later, hidden and excluded titles, titles
// another manual library owns). The work follows those exceptions, never the
// number of collections.
const (
	collectionScopeComponent = "collections_release_counts"
	collectionScopeVersion   = 4
	// Version 5 adds aired_show_at: the instant a collection enters a series
	// library whose date fallback admits only series that have aired
	// (catalog_show_aired), and the indexes that list the collections whose
	// membership witness can fail (collectionScopeExceptions).
	collectionScopeAiredVersion  = 5
	collectionScopeLookupVersion = 6
)

// PostgreSQL can choose a browse index filtered by type and visibility,
// then scan it from the start for every member until the title key matches.
// Look up the unique key before testing eligibility, including during the
// initial backfill. SQLite keeps its ordinary primary-key join.
func collectionScopeSource(pg, aired bool) string {
	join := "JOIN catalog_titles t ON t.key=cm.key"
	if pg {
		join = `JOIN LATERAL (
   SELECT key,type,browsable,adult,release_known,released_ts
   FROM catalog_titles WHERE key=cm.key LIMIT 1
  ) t ON true`
	}
	columns := collectionScopeAt("movie", join) + " AS movie_at," + collectionScopeAt("show", join) + " AS show_at"
	if aired {
		columns += ",\n " + collectionScopeAiredAt(join) + " AS aired_show_at"
	}
	return "VIEW collections_scope_source AS\n SELECT p.id,p.owner_user_id,p.browse_type," + columns +
		"\n FROM collections_release_projection p;\n"
}

func collectionScopeAt(typ, join string) string {
	return `CASE WHEN p.release_at IS NULL THEN NULL ELSE (
  SELECT CASE WHEN MIN(t.released_ts) IS NULL THEN NULL WHEN MIN(t.released_ts)>p.release_at THEN MIN(t.released_ts) ELSE p.release_at END
  FROM collections_members cm ` + join + `
  WHERE cm.spec_id=p.id AND cm.shared=1 AND t.type='` + typ + `' AND t.browsable=1 AND t.adult=0 AND t.release_known=1
 ) END`
}

// collectionScopeAiredAt is the instant a collection enters a series
// library that admits only aired series: the later of its release
// projection instant and the earliest instant one of its shared tally
// series has both released and aired.
func collectionScopeAiredAt(join string) string {
	return `CASE WHEN p.release_at IS NULL THEN NULL ELSE (
  SELECT CASE WHEN MIN(CASE WHEN a.aired_at>t.released_ts THEN a.aired_at ELSE t.released_ts END) IS NULL THEN NULL
   WHEN MIN(CASE WHEN a.aired_at>t.released_ts THEN a.aired_at ELSE t.released_ts END)>p.release_at
   THEN MIN(CASE WHEN a.aired_at>t.released_ts THEN a.aired_at ELSE t.released_ts END) ELSE p.release_at END
  FROM collections_members cm ` + join + ` JOIN catalog_show_aired a ON a.key=t.key
  WHERE cm.spec_id=p.id AND cm.shared=1 AND t.type='show' AND t.browsable=1 AND t.adult=0 AND t.release_known=1 AND a.aired_at IS NOT NULL
 ) END`
}

const collectionScopeSchema = `
CREATE TABLE collections_scope_projection(id BIGINT PRIMARY KEY,owner_user_id BIGINT NOT NULL,browse_type TEXT NOT NULL,movie_at BIGINT,show_at BIGINT);
CREATE INDEX collections_scope_projection_movie ON collections_scope_projection(owner_user_id,browse_type,movie_at) WHERE movie_at IS NOT NULL;
CREATE INDEX collections_scope_projection_show ON collections_scope_projection(owner_user_id,browse_type,show_at) WHERE show_at IS NOT NULL;
CREATE TABLE collections_scope_totals(owner_user_id BIGINT NOT NULL,browse_type TEXT NOT NULL,member_type TEXT NOT NULL,n BIGINT NOT NULL,
 PRIMARY KEY(owner_user_id,browse_type,member_type));
`

// collectionScopeAiredSchema upgrades version 2's projection. The NULL
// indexes list the collections no member admits, which the exception
// listing reads with those whose instant is still to come.
const collectionScopeAiredSchema = `
ALTER TABLE collections_scope_projection ADD COLUMN aired_show_at BIGINT;
CREATE INDEX collections_scope_projection_aired ON collections_scope_projection(owner_user_id,browse_type,aired_show_at) WHERE aired_show_at IS NOT NULL;
CREATE INDEX collections_scope_projection_movie_none ON collections_scope_projection(owner_user_id,browse_type) WHERE movie_at IS NULL;
CREATE INDEX collections_scope_projection_show_none ON collections_scope_projection(owner_user_id,browse_type) WHERE show_at IS NULL;
CREATE INDEX collections_scope_projection_aired_none ON collections_scope_projection(owner_user_id,browse_type) WHERE aired_show_at IS NULL;
CREATE INDEX collections_release_projection_none ON collections_release_projection(owner_user_id,browse_type) WHERE release_at IS NULL;
CREATE INDEX collections_specs_exception ON collections_specs(owner_user_id) WHERE browse_mode<>1 OR last_built_at=0 OR build_hash='';
DROP VIEW collections_scope_source;
`

// collectionScopeRefresh recomputes the scope rows of the collections that
// predicate selects, after their release projection rows. aired is whether
// the projection has version 3's column.
func collectionScopeRefresh(predicate string, aired bool) string {
	columns := []string{"owner_user_id", "browse_type", "movie_at", "show_at"}
	if aired {
		columns = append(columns, "aired_show_at")
	}
	set, differs := "", ""
	for i, column := range columns {
		if i > 0 {
			set += ","
			differs += "\n OR "
		}
		set += column + "=excluded." + column
		differs += "collections_scope_projection." + column + " IS DISTINCT FROM excluded." + column
	}
	list := "id," + strings.Join(columns, ",")
	return `INSERT INTO collections_scope_projection(` + list + `)
 SELECT ` + list + ` FROM collections_scope_source WHERE ` + predicate + `
 ON CONFLICT(id) DO UPDATE SET ` + set + `
 WHERE ` + differs + `;`
}

const collectionScopeRemove = "DELETE FROM collections_scope_projection WHERE id=old.id;"

// collectionScopeMemberTypes are the totals a projection row counts in,
// each read from the column of the same name plus "_at".
func collectionScopeMemberTypes(aired bool) []string {
	if aired {
		return []string{"movie", "show", "aired_show"}
	}
	return []string{"movie", "show"}
}

// collectionScopeDelta adds sign to the totals the record counts in.
func collectionScopeDelta(record, sign string, aired bool) string {
	var out strings.Builder
	for _, typ := range collectionScopeMemberTypes(aired) {
		out.WriteString(`INSERT INTO collections_scope_totals(owner_user_id,browse_type,member_type,n)
 SELECT ` + record + `.owner_user_id,` + record + `.browse_type,'` + typ + `',` + sign + ` WHERE ` + record + `.` + typ + `_at IS NOT NULL
 ON CONFLICT(owner_user_id,browse_type,member_type) DO UPDATE SET n=collections_scope_totals.n+excluded.n;
`)
		if sign != "1" {
			// A viewer's emptied counts leave with their last collection.
			out.WriteString(`DELETE FROM collections_scope_totals WHERE owner_user_id=` + record + `.owner_user_id AND browse_type=` + record +
				`.browse_type AND member_type='` + typ + `' AND n=0;
`)
		}
	}
	return out.String()
}

func collectionScopeCounted(aired bool) string {
	counted := `old.owner_user_id IS DISTINCT FROM new.owner_user_id OR old.browse_type IS DISTINCT FROM new.browse_type`
	for _, typ := range collectionScopeMemberTypes(aired) {
		counted += "\n OR (old." + typ + "_at IS NULL) IS DISTINCT FROM (new." + typ + "_at IS NULL)"
	}
	return counted
}

// collectionScopeTriggersSQLite keeps the scope rows with the release
// projection's. A collection's own writes refresh both at once. Member,
// title and airing writes queue the collections they reach
// (collections_release_spec_pending), and the commit work refreshes each
// queued collection once (collectionReleaseSpecRefreshes). Members also
// queue on a shared flag change, and titles on the browsable and
// release-known flags the scope reads.
func collectionScopeTriggersSQLite(aired bool) string {
	both := func(predicate string) string {
		return collectionReleaseRefresh(predicate) + collectionScopeRefresh(predicate, aired)
	}
	const specColumns = "owner_user_id,browse_type,browse_mode,last_built_at,build_hash"
	queue := func(spec string) string {
		return "INSERT INTO collections_release_spec_pending(spec_id) VALUES(" + spec + ")" + sqliteQueueSpecConflict
	}
	queueMembers := func(key string) string {
		return "INSERT INTO collections_release_spec_pending(spec_id) SELECT spec_id FROM collections_members WHERE key=" + key + sqliteQueueSpecConflict
	}
	var out strings.Builder
	for _, name := range []string{
		"collections_release_spec_add", "collections_release_spec_change", "collections_release_spec_remove",
		"collections_release_member_add", "collections_release_member_remove", "collections_release_member_change",
		"collections_release_catalog_titles_add", "collections_release_catalog_titles_remove", "collections_release_catalog_titles_change",
		"collections_release_catalog_home_release_add", "collections_release_catalog_home_release_remove", "collections_release_catalog_home_release_change",
		"collections_scope_add", "collections_scope_remove", "collections_scope_change",
		"collections_scope_aired_add", "collections_scope_aired_remove", "collections_scope_aired_change",
	} {
		out.WriteString("DROP TRIGGER IF EXISTS " + name + ";\n")
	}
	out.WriteString(`
CREATE TRIGGER collections_scope_add AFTER INSERT ON collections_scope_projection BEGIN ` + collectionScopeDelta("new", "1", aired) + ` END;
CREATE TRIGGER collections_scope_remove AFTER DELETE ON collections_scope_projection BEGIN ` + collectionScopeDelta("old", "-1", aired) + ` END;
CREATE TRIGGER collections_scope_change AFTER UPDATE ON collections_scope_projection WHEN ` + collectionScopeCounted(aired) + `
 BEGIN ` + collectionScopeDelta("old", "-1", aired) + collectionScopeDelta("new", "1", aired) + ` END;
CREATE TRIGGER collections_release_spec_add AFTER INSERT ON collections_specs BEGIN ` + both("id=new.id") + ` END;
CREATE TRIGGER collections_release_spec_change AFTER UPDATE OF ` + specColumns + ` ON collections_specs BEGIN ` + both("id=new.id") + ` END;
CREATE TRIGGER collections_release_spec_remove AFTER DELETE ON collections_specs BEGIN ` + collectionReleaseRemoveSpec + collectionScopeRemove + ` END;
CREATE TRIGGER collections_release_member_add AFTER INSERT ON collections_members BEGIN ` + queue("new.spec_id") + ` END;
CREATE TRIGGER collections_release_member_remove AFTER DELETE ON collections_members BEGIN ` + queue("old.spec_id") + ` END;
CREATE TRIGGER collections_release_member_change AFTER UPDATE OF spec_id,key,shared ON collections_members BEGIN ` + queue("old.spec_id") + queue("new.spec_id") + ` END;
`)
	for _, row := range collectionReleaseCatalogRows(true) {
		prefix := "collections_release_" + row.table
		out.WriteString("CREATE TRIGGER " + prefix + "_add AFTER INSERT ON " + row.table + " BEGIN " + queueMembers("new.key") + " END;\n")
		out.WriteString("CREATE TRIGGER " + prefix + "_remove AFTER DELETE ON " + row.table + " BEGIN " + queueMembers("old.key") + " END;\n")
		out.WriteString("CREATE TRIGGER " + prefix + "_change AFTER UPDATE OF " + row.update + " ON " + row.table + " WHEN " + row.change + " BEGIN " + queueMembers("new.key") + " END;\n")
	}
	if aired {
		// A series' airing reaches the collections that hold it. Only the
		// commit work of the title writes changes catalog_show_aired; the
		// collections it queues are refreshed on that work's next pass.
		out.WriteString(`CREATE TRIGGER collections_scope_aired_add AFTER INSERT ON catalog_show_aired BEGIN ` + queueMembers("new.key") + ` END;
CREATE TRIGGER collections_scope_aired_remove AFTER DELETE ON catalog_show_aired BEGIN ` + queueMembers("old.key") + ` END;
CREATE TRIGGER collections_scope_aired_change AFTER UPDATE OF aired_at ON catalog_show_aired BEGIN ` + queueMembers("new.key") + ` END;
`)
	}
	return out.String()
}

// collectionScopeTriggersPostgres installs the scope rows' totals and
// makes the release projection's collection refresh and fold also refresh
// the scope rows. Member and title writes keep only queueing
// (collections_release_member_refresh, collections_release_catalog_refresh);
// members also queue on a shared flag change, and titles on the flags the
// scope reads.
func collectionScopeTriggersPostgres() string {
	return collectionScopeDeltaPostgres("CREATE", false) + `
CREATE TRIGGER collections_scope_delta AFTER INSERT OR UPDATE OR DELETE ON collections_scope_projection
 FOR EACH ROW EXECUTE FUNCTION collections_scope_delta();
` + collectionScopeRefreshPostgres(false) + `
DROP TRIGGER collections_release_member_refresh ON collections_members;
CREATE TRIGGER collections_release_member_refresh AFTER INSERT OR DELETE OR UPDATE OF spec_id,key,shared ON collections_members
 FOR EACH ROW EXECUTE FUNCTION collections_release_member_refresh();
DROP TRIGGER collections_release_catalog_title ON catalog_titles;
CREATE TRIGGER collections_release_catalog_title AFTER INSERT OR DELETE OR UPDATE OF ` + collectionReleaseCatalogRows(true)[0].update + ` ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION collections_release_catalog_refresh();
`
}

// collectionScopeAiredTriggersPostgres moves the functions to the aired
// column. A series' airing queues the collections that hold it, for the
// fold to refresh after the write commits.
func collectionScopeAiredTriggersPostgres() string {
	return collectionScopeDeltaPostgres("CREATE OR REPLACE", true) + collectionScopeRefreshPostgres(true) + `
CREATE FUNCTION collections_scope_aired_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE changed_key BIGINT;
BEGIN
 IF TG_OP='DELETE' THEN changed_key:=old.key; ELSE changed_key:=new.key; END IF;
 IF EXISTS(SELECT 1 FROM collections_members WHERE key=changed_key) THEN
  INSERT INTO collections_release_spec_pending(spec_id,xid)
   SELECT spec_id,txid_current() FROM collections_members WHERE key=changed_key ON CONFLICT DO NOTHING;
  PERFORM catalog_queue_commit(current_schema());
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_scope_aired_refresh AFTER INSERT OR DELETE OR UPDATE OF aired_at ON catalog_show_aired
 FOR EACH ROW EXECUTE FUNCTION collections_scope_aired_refresh();
`
}

func collectionScopeDeltaPostgres(create string, aired bool) string {
	return create + ` FUNCTION collections_scope_delta() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF NOT (` + collectionScopeCounted(aired) + `) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN ` + collectionScopeDelta("old", "-1", aired) + ` END IF;
 IF TG_OP<>'DELETE' THEN ` + collectionScopeDelta("new", "1", aired) + ` END IF;
 RETURN NULL;
END $$;
`
}

// collectionScopeRefreshPostgres replaces the collection writes' refresh
// and the fold with ones that refresh the scope rows after the release
// rows.
func collectionScopeRefreshPostgres(aired bool) string {
	both := func(predicate string) string {
		return collectionReleaseRefresh(predicate) + collectionScopeRefresh(predicate, aired)
	}
	return `
CREATE OR REPLACE FUNCTION collections_release_spec_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE locked BIGINT;
BEGIN
 ` + collectionReleaseLock + `
 IF TG_OP='DELETE' THEN ` + collectionReleaseRemoveSpec + collectionScopeRemove + ` ELSE ` + both("id=new.id") + ` END IF;
 RETURN NULL;
END $$;
` + collectionReleaseFoldPostgres(both)
}

// registerCollectionScope installs the scope projection beside the release
// projection it reads (RegisterCollectionReleaseProjection).
func registerCollectionScope() {
	store.Register(collectionScopeComponent, collectionScopeVersion, "")
	store.Register(collectionScopeComponent, collectionScopeAiredVersion, "")
	store.RegisterAfterVersion(collectionScopeComponent, collectionScopeAiredVersion, showAiredComponent, showAiredVersion)
	// Install the keyed view on databases that already completed version 5.
	// Its output is unchanged, so existing projection rows remain valid.
	store.Register(collectionScopeComponent, collectionScopeLookupVersion, "SELECT 1;")
	store.RegisterDialect(collectionScopeComponent, collectionScopeLookupVersion, store.Postgres, "CREATE OR REPLACE "+collectionScopeSource(true, true))
	store.RegisterAfterVersion(collectionScopeComponent, collectionScopeLookupVersion, showAiredComponent, showAiredVersion)
	chunk := func(pg, aired bool) func(context.Context, *sql.Tx, string) (string, bool, error) {
		return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			if cursor == "" {
				ddl := collectionScopeSchema
				if aired {
					ddl = collectionScopeAiredSchema
				}
				ddl += "CREATE " + collectionScopeSource(pg, aired)
				if !pg {
					ddl += collectionScopeTriggersSQLite(aired)
				} else if aired {
					ddl += collectionScopeAiredTriggersPostgres()
				} else {
					ddl += collectionScopeTriggersPostgres()
				}
				_, err := tx.ExecContext(ctx, ddl)
				return "0", false, err
			}
			return collectionScopeBackfill(ctx, tx, cursor, pg, aired)
		}
	}
	store.RegisterSQLiteChunks(collectionScopeComponent, collectionScopeVersion, chunk(false, false))
	store.RegisterPostgresChunks(collectionScopeComponent, collectionScopeVersion, chunk(true, false))
	store.RegisterSQLiteChunks(collectionScopeComponent, collectionScopeAiredVersion, chunk(false, true))
	store.RegisterPostgresChunks(collectionScopeComponent, collectionScopeAiredVersion, chunk(true, true))
	store.RegisterLocalTable("collections_scope_projection")
	store.RegisterLocalTable("collections_scope_totals")
}

// collectionScopeBackfill fills the scope rows of one page of collections.
// The triggers keep every row they touch exact from the first chunk on.
func collectionScopeBackfill(ctx context.Context, tx *sql.Tx, cursor string, pg, aired bool) (string, bool, error) {
	page := store.ChunkRows(ctx, 256)
	after, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return cursor, false, err
	}
	if pg {
		// Serialize with the refresh triggers, which take the same row.
		var locked int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM collections_release_lock WHERE id=1 FOR UPDATE").Scan(&locked); err != nil {
			return cursor, false, err
		}
	}
	var last int64
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0),COUNT(*) FROM (
		SELECT id FROM collections_specs WHERE id>? ORDER BY id LIMIT ?) page_ids`, after, page).Scan(&last, &n); err != nil {
		return cursor, false, err
	}
	if n == 0 {
		return cursor, true, nil
	}
	predicate := "id>" + strconv.FormatInt(after, 10) + " AND id<=" + strconv.FormatInt(last, 10)
	if !aired {
		// The release backfill depends on this component and can still be
		// pending. Stage this page's missing release inputs before scope.
		if _, err := tx.ExecContext(ctx, collectionReleaseRefresh(predicate+`
 AND NOT EXISTS (SELECT 1 FROM collections_release_projection p WHERE p.id=collections_release_source.id)`)); err != nil {
			return cursor, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, collectionScopeRefresh(predicate, aired)); err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last, 10), n < page, nil
}

// rebuildCollectionScope recomputes every scope row after the release
// projection was rebuilt. Before the scope migration it does nothing.
func rebuildCollectionScope(ctx context.Context, tx *sql.Tx) error {
	exists, err := collectionScopeInstalled(ctx, tx, "")
	if err != nil || !exists {
		return err
	}
	aired, err := collectionScopeInstalled(ctx, tx, "aired_show_at")
	if err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM collections_scope_projection",
		"DELETE FROM collections_scope_totals",
		strings.TrimSuffix(collectionScopeRefresh("true", aired), ";"),
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// collectionScopeInstalled reports whether the scope projection exists,
// and with column when one is named.
func collectionScopeInstalled(ctx context.Context, tx *sql.Tx, column string) (bool, error) {
	var exists bool
	query := "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='collections_scope_projection')"
	if column != "" {
		query = "SELECT EXISTS(SELECT 1 FROM pragma_table_info('collections_scope_projection') WHERE name='" + column + "')"
	}
	dialect, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return false, err
	}
	if dialect == store.Postgres {
		query = "SELECT to_regclass('collections_scope_projection') IS NOT NULL"
		if column != "" {
			query = "SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='collections_scope_projection' AND column_name='" + column + "')"
		}
	}
	err = tx.QueryRowContext(ctx, query).Scan(&exists)
	return exists, err
}

// collectionScope is how a library's member scope reads the scope
// projection: the instant column whose totals count it, and the titles
// (catalogue tallyUnsettled and the other exceptions of the library's
// predicate) whose collections must be judged by the predicate itself.
type collectionScope struct {
	at, memberType string
	unsettled      string
	unsettledArgs  []any
}

// collectionScopeFor reports the projection reading of f's member scope
// for collections of typ, ok false when f is not a catalogue tally shape or
// the projection it needs is not filled yet.
func (c *Catalog) collectionScopeFor(ctx context.Context, typ core.MediaType, f core.Filter, now int64) (collectionScope, bool, error) {
	var scope collectionScope
	if typ != core.TypeMovie && typ != core.TypeShow {
		return scope, false, nil
	}
	if ready, err := store.Applied(ctx, c.db, collectionScopeComponent, collectionScopeVersion); err != nil || !ready {
		return scope, false, err
	}
	// The date fallback admits a series once it has aired. Outside the
	// exceptions below that is catalog_show_aired's instant, which the
	// aired column of the projection follows.
	aired := typ == core.TypeShow && f.GateShowAired && f.ShowGateCutoff != 0
	if aired {
		for _, component := range []struct {
			name    string
			version int
		}{{showAiredComponent, showAiredVersion}, {collectionScopeComponent, collectionScopeAiredVersion}} {
			if ready, err := store.Applied(ctx, c.db, component.name, component.version); err != nil || !ready {
				return scope, false, err
			}
		}
	}
	shapeFilter := f
	if aired {
		shapeFilter.GateShowAired = false
	}
	unsettled, unsettledArgs, ok := c.plainTallyUnsettled(ctx, shapeFilter, f, typ)
	if !ok {
		return scope, false, nil
	}
	scope.memberType = string(typ)
	scope.unsettled, scope.unsettledArgs = unsettled, unsettledArgs
	if aired {
		scope.memberType = "aired_show"
		// The gate reads its own premiere window for series released
		// within it, and a series that airs within the hour either side
		// of the request's clocks may pass it at one and not the other.
		// A series airing later fails the gate, and its collection's
		// aired instant is still to come: the two agree, and the range is
		// bounded on both sides.
		hour := int64(time.Hour / time.Second)
		gNow := gateNowTS(f, now)
		airedCutoff, clock := min(now, gNow)-hour, max(now, gNow)+hour
		scope.unsettled += ` UNION ALL SELECT key FROM catalog_titles WHERE type='show' AND released_ts>? AND released_ts<=?
		UNION ALL SELECT key FROM catalog_show_aired WHERE aired_at>? AND aired_at<=?`
		scope.unsettledArgs = append(scope.unsettledArgs, f.ShowGateCutoff, clock, airedCutoff, clock)
	}
	scope.at = "p." + scope.memberType + "_at"
	return scope, true, nil
}

// collectionScopeTotal answers the scoped Collections tab total from the
// scope projection when the library's member scope is a catalogue tally
// shape. witness and witnessArgs are the selection's per-collection proof.
func (c *Catalog) collectionScopeTotal(ctx context.Context, owner int64, typ core.MediaType, f core.Filter, witness string, witnessArgs []any, now int64) (int, bool, error) {
	scope, ok, err := c.collectionScopeFor(ctx, typ, f, now)
	if err != nil || !ok {
		return 0, false, err
	}
	at := scope.at
	join := " CROSS JOIN collections_specs s ON s.id=u.spec_id"
	corrected := `SELECT DISTINCT cm.spec_id FROM collections_members cm WHERE cm.key IN (` + scope.unsettled + `)`
	if store.DialectOf(c.db) == store.Postgres {
		join = " JOIN collections_specs s ON s.id=u.spec_id"
		// A collection whose member or title writes wait for the fold
		// still has its old scope row: judge it by the witness too.
		corrected = `SELECT DISTINCT spec_id FROM (SELECT cm.spec_id FROM collections_members cm WHERE cm.key IN (` + scope.unsettled + `)
			UNION ALL ` + collectionReleasePendingSpecs + `) corrected`
	}
	query := `SELECT (SELECT COALESCE(SUM(n),0) FROM collections_scope_totals
		WHERE owner_user_id IN (0,?) AND browse_type IN (?,'mixed') AND member_type=?)
	- (SELECT COUNT(*) FROM collections_scope_projection p
		WHERE p.owner_user_id IN (0,?) AND p.browse_type IN (?,'mixed') AND ` + at + `>?)
	+ COALESCE((SELECT SUM(CASE WHEN ` + witness + ` THEN 1 ELSE 0 END - CASE WHEN ` + at + `<=? THEN 1 ELSE 0 END)
		FROM (` + corrected + `) u` + join + `
		LEFT JOIN collections_scope_projection p ON p.id=s.id
		WHERE s.owner_user_id IN (0,?) AND s.browse_mode=1 AND s.browse_type IN (?,'mixed')),0)`
	args := []any{owner, string(typ), scope.memberType, owner, string(typ), now}
	args = append(args, witnessArgs...)
	args = append(args, now)
	args = append(args, scope.unsettledArgs...)
	args = append(args, owner, string(typ))
	var total int
	if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), query, args, &total); err != nil {
		return 0, false, err
	}
	return total, true, nil
}

// collectionScopeExceptionCandidates lists a superset of the scoped
// collections of owner whose witness can fail: the rule and unbuilt
// collections, those whose scope instant is unknown or still to come, and
// those holding a title of the scope's exceptions. Elsewhere the witness
// holds exactly when the instant has passed (collectionScopeTotal), so the
// work follows the exceptions, never the number of collections.
func (c *Catalog) collectionScopeExceptionCandidates(ctx context.Context, owner int64, typ core.MediaType, f core.Filter, now int64) (string, []any, bool, error) {
	scope, ok, err := c.collectionScopeFor(ctx, typ, f, now)
	if err != nil || !ok {
		return "", nil, false, err
	}
	query := collectionExceptionSpecs + `
		UNION ALL SELECT p.id FROM collections_scope_projection p WHERE p.owner_user_id IN (0,?) AND p.browse_type IN (?,'mixed') AND ` + scope.at + ` IS NULL
		UNION ALL SELECT p.id FROM collections_scope_projection p WHERE p.owner_user_id IN (0,?) AND p.browse_type IN (?,'mixed') AND ` + scope.at + `>?
		UNION ALL SELECT cm.spec_id FROM collections_members cm WHERE cm.key IN (` + scope.unsettled + `)`
	if store.DialectOf(c.db) == store.Postgres {
		// So are the collections whose scope rows wait for the fold.
		query += `
		UNION ALL ` + collectionReleasePendingSpecs
	}
	args := []any{owner, owner, string(typ), owner, string(typ), now}
	return query, append(args, scope.unsettledArgs...), true, nil
}

// plainTallyUnsettled reports the titles of typ whose admission by f's
// predicate can differ from their catalogue tally membership, when
// shapeFilter is the tally's plain shape of typ (no facet or rating
// dimension): catalogue tallyUnsettled, the titles a media server stepped
// aside from, and playback pins. Outside those titles, f admits exactly the
// tally members.
func (c *Catalog) plainTallyUnsettled(ctx context.Context, shapeFilter, f core.Filter, typ core.MediaType) (string, []any, bool) {
	shapeFilter.StepAsideProtocol, shapeFilter.StepAsideRevision, shapeFilter.StepAsideSessionKeys = "", 0, nil
	shape, ok := c.tallyShape(shapeFilter)
	if !ok || shape.ranked || shape.genre != "" || shape.country != "" || shape.studioNames != "" ||
		shape.years || shape.yearSet != nil || shape.first != nil || len(shape.types) != 1 || shape.types[0] != string(typ) {
		return "", nil, false
	}
	unsettled, unsettledArgs := c.tallyUnsettled(shape, f)
	if f.StepAsideProtocol != "" {
		unsettled += ` UNION ALL SELECT key FROM media_server_hidden WHERE protocol=?`
		unsettledArgs = append(unsettledArgs, f.StepAsideProtocol)
	}
	if c.playbackPins.Load() != nil {
		pins := c.pinSnapshot(ctx)
		for _, keys := range [][]int64{pins.keys, pins.shows} {
			if len(keys) > 0 {
				unsettled += " UNION ALL SELECT key FROM catalog_titles WHERE key IN (" + joinInts(keys) + ")"
			}
		}
	}
	return unsettled, unsettledArgs, true
}
