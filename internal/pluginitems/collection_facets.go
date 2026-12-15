package pluginitems

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const collectionFacetRawJoin = "JOIN plugin_item_fields f ON f.item_ref=r.source_ref"

const collectionFacetInsert = `INSERT INTO plugin_collection_facets(collection_id,library_id,field,value,item_ref)
 SELECT r.collection_id,r.library_id,f.field,substr(f.v_text,1,384),r.item_ref
 FROM plugin_collection_items r ` + collectionFacetRawJoin + `
 WHERE r.live=1 AND f.v_text<>''`

func collectionFacetSchema(dialect store.Dialect, typed ...bool) string {
	const schema = `
CREATE TABLE IF NOT EXISTS plugin_collection_facets (
 collection_id BIGINT NOT NULL, library_id BIGINT NOT NULL, field TEXT NOT NULL, value TEXT NOT NULL, item_ref TEXT NOT NULL,
 PRIMARY KEY(collection_id,library_id,field,value,item_ref)
);
CREATE INDEX IF NOT EXISTS plugin_collection_facet_member ON plugin_collection_facets(collection_id,item_ref,field,value);
CREATE TABLE IF NOT EXISTS plugin_collection_facet_counts (
 collection_id BIGINT NOT NULL, library_id BIGINT NOT NULL, field TEXT NOT NULL, value TEXT NOT NULL, total BIGINT NOT NULL,
 PRIMARY KEY(collection_id,library_id,field,value)
);
CREATE TABLE IF NOT EXISTS plugin_collection_rank_builds(collection_id BIGINT PRIMARY KEY);`
	const inc = `INSERT INTO plugin_collection_facet_counts VALUES(NEW.collection_id,NEW.library_id,NEW.field,NEW.value,1)
 ON CONFLICT(collection_id,library_id,field,value) DO UPDATE SET total=plugin_collection_facet_counts.total+1;`
	const matchOld = `collection_id=OLD.collection_id AND library_id=OLD.library_id AND field=OLD.field AND value=OLD.value`
	const dec = `UPDATE plugin_collection_facet_counts SET total=total-1 WHERE ` + matchOld + `;
 DELETE FROM plugin_collection_facet_counts WHERE ` + matchOld + ` AND total=0;`
	postings := "plugin_item_fields"
	if len(typed) > 0 && typed[0] {
		postings = "plugin_collection_facet_values"
	}
	insert := strings.Replace(collectionFacetInsert, "JOIN plugin_item_fields", "JOIN "+postings, 1)
	addPick := insert + ` AND r.collection_id=NEW.collection_id AND r.item_ref=NEW.item_ref ON CONFLICT DO NOTHING;`
	const removePick = `DELETE FROM plugin_collection_facets WHERE collection_id=OLD.collection_id AND item_ref=OLD.item_ref;`
	addField := `INSERT INTO plugin_collection_facets(collection_id,library_id,field,value,item_ref)
 SELECT r.collection_id,r.library_id,NEW.field,substr(NEW.v_text,1,384),r.item_ref
 FROM plugin_collection_items r WHERE r.source_ref=NEW.item_ref AND r.live=1 AND NEW.v_text<>''
 ON CONFLICT DO NOTHING;`
	removeField := `DELETE FROM plugin_collection_facets WHERE field=OLD.field AND value=substr(OLD.v_text,1,384)
 AND (collection_id,item_ref) IN (SELECT r.collection_id,r.item_ref FROM plugin_collection_items r WHERE r.source_ref=OLD.item_ref)
 AND NOT EXISTS(SELECT 1 FROM plugin_item_fields f WHERE f.item_ref=OLD.item_ref AND f.field=OLD.field AND f.v_text<>''
 AND substr(f.v_text,1,384)=substr(OLD.v_text,1,384));`
	doUpdate := "OLD.v_text<>'' OR NEW.v_text<>''"
	doInsert, doDelete := "NEW.v_text<>''", "OLD.v_text<>''"
	if postings != "plugin_item_fields" {
		addPick += collectionMissingFacetInsert(dialect, ` AND r.collection_id=NEW.collection_id AND r.item_ref=NEW.item_ref`, "")
		// Replace the one affected field (including its missing-value
		// posting). The scope lookup is by source and saved member key.
		remove := func(row string) string {
			return `DELETE FROM plugin_collection_facets
			WHERE field IN (` + row + `.field,'@int:'||` + row + `.field,'@float:'||` + row + `.field,'@present:'||` + row + `.field,'@missing:'||` + row + `.field)
			AND (collection_id,item_ref) IN (SELECT collection_id,item_ref FROM plugin_collection_items WHERE source_ref=` + row + `.item_ref);`
		}
		add := func(row string) string {
			return insert + ` AND r.source_ref=` + row + `.item_ref
			AND f.field IN (` + row + `.field,'@int:'||` + row + `.field,'@float:'||` + row + `.field,'@present:'||` + row + `.field) ON CONFLICT DO NOTHING;` +
				collectionMissingFacetInsert(dialect, " AND r.source_ref="+row+".item_ref", row+".field")
		}
		removeField = remove("OLD") + add("OLD")
		addField = remove("NEW") + add("NEW")
		doInsert, doDelete, doUpdate = "", "", "OLD.v_text<>NEW.v_text OR OLD.v_int<>NEW.v_int OR OLD.v_real<>NEW.v_real OR OLD.field<>NEW.field OR OLD.item_ref<>NEW.item_ref"
	}
	const pickColumns = "live,library_id,source_ref"
	changedPick := triggerColumnsChanged(dialect == store.Postgres, pickColumns)
	fieldUpdateEvent := "UPDATE"
	ddl := schema
	if len(typed) > 1 && typed[1] {
		const fieldShapeCols = "item_ref,field,v_text"
		fieldUpdateEvent = "UPDATE OF " + fieldShapeCols
		doUpdate = triggerColumnsChanged(false, fieldShapeCols)
		for _, key := range []struct{ column, prefix string }{{"v_int", "@int:"}, {"v_real", "@float:"}} {
			field := "'" + key.prefix + "'||NEW.field"
			remove := `DELETE FROM plugin_collection_facets WHERE field=` + field + `
AND (collection_id,item_ref) IN (SELECT collection_id,item_ref FROM plugin_collection_items WHERE source_ref=NEW.item_ref);`
			add := insert + " AND r.source_ref=NEW.item_ref AND f.field=" + field + " ON CONFLICT DO NOTHING;"
			when := "CASE WHEN (" + triggerColumnsChanged(false, key.column) + ") AND NOT (" + doUpdate + ") THEN " +
				"EXISTS(SELECT 1 FROM plugin_collection_items WHERE source_ref=NEW.item_ref) ELSE 0 END"
			ddl += collectionDerivedTrigger(dialect, "plugin_item_fields", "UPDATE OF "+key.column, "collection_facet_"+key.column, when, remove+add)
		}
	}
	for _, trigger := range []struct{ table, event, name, when, body string }{
		{"plugin_collection_facets", "INSERT", "count_add", "", inc},
		{"plugin_collection_facets", "DELETE", "count_remove", "", dec},
		{"plugin_collection_items", "INSERT", "facet_add", "NEW.live=1", addPick},
		{"plugin_collection_items", "DELETE", "facet_remove", "", removePick},
		{"plugin_collection_items", "UPDATE OF " + pickColumns, "facet_change", changedPick, removePick + addPick},
		{"plugin_item_fields", "INSERT", "collection_facet_add", doInsert, addField},
		{"plugin_item_fields", "DELETE", "collection_facet_remove", doDelete, removeField},
		{"plugin_item_fields", fieldUpdateEvent, "collection_facet_change", doUpdate, removeField + addField},
	} {
		if trigger.table == "plugin_item_fields" {
			if postings != "plugin_item_fields" {
				// Catalogue writes outside collections only need the
				// source-ref probe, even when publishing many fields.
				picked := "EXISTS(SELECT 1 FROM plugin_collection_items WHERE source_ref="
				switch trigger.event {
				case "INSERT":
					picked += "NEW.item_ref)"
				case "DELETE":
					picked += "OLD.item_ref)"
				default:
					picked += "OLD.item_ref OR source_ref=NEW.item_ref)"
				}
				if dialect == store.Postgres {
					trigger.body = "IF " + picked + " THEN " + trigger.body + " END IF;"
				} else if trigger.when == "" {
					trigger.when = picked
				} else {
					trigger.when = "(" + trigger.when + ") AND " + picked
				}
			}
			ddl += collectionDerivedTrigger(dialect, trigger.table, trigger.event, trigger.name, trigger.when, trigger.body)
		} else {
			ddl += collectionIncrementalTrigger(dialect, trigger.table, trigger.event, trigger.name, trigger.when, trigger.body)
		}
	}
	return ddl
}

func init() {
	store.Register("pluginitems", 46, "SELECT 1;")
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, collectionFacetSchema(dialect)); err != nil {
				return err
			}
			return seedCollectionFacets(ctx, tx, dialect, false)
		}
		if dialect == store.SQLite {
			store.RegisterSQLiteApply("pluginitems", 46, apply)
		} else {
			store.RegisterPostgresApply("pluginitems", 46, apply)
		}
	}
	store.Register("pluginitems", 48, "SELECT 1;")
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, collectionFacetTypedDDL(dialect)+collectionFacetSchema(dialect, true)); err != nil {
				return err
			}
			if dialect == store.Postgres {
				// Range arms and numeric keys use the same byte order as
				// the rank keys and the Go interval builder.
				if _, err := tx.ExecContext(ctx, `ALTER TABLE plugin_collection_facets ALTER COLUMN value TYPE TEXT COLLATE "C";
				 ALTER TABLE plugin_collection_facet_counts ALTER COLUMN value TYPE TEXT COLLATE "C";`); err != nil {
					return err
				}
			}
			return seedCollectionFacets(ctx, tx, dialect, true)
		}
		if dialect == store.SQLite {
			store.RegisterSQLiteApply("pluginitems", 48, apply)
		} else {
			store.RegisterPostgresApply("pluginitems", 48, apply)
		}
	}
	store.RegisterLocalTable("plugin_collection_facets")
	store.RegisterLocalTable("plugin_collection_facet_counts")
	store.RegisterRestore("plugin_collection_facets", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			return seedCollectionFacets(ctx, tx, store.RestoreDialect(ctx), true)
		}, nil
	}, "plugin_collection_facets", "plugin_collection_facet_counts")
}

func seedCollectionFacets(ctx context.Context, tx *sql.Tx, dialect store.Dialect, typed bool) error {
	if dialect == store.Postgres {
		if err := analyzePostgresBackfill(ctx, tx, "plugin_collection_items", "plugin_item_fields", "plugin_kinds"); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_collection_rank_builds
	SELECT collection_id FROM plugin_collection_items UNION SELECT collection_id FROM plugin_collection_facets WHERE TRUE ON CONFLICT DO NOTHING`); err != nil {
		return err
	}
	if dialect == store.Postgres {
		if err := analyzePostgresBackfill(ctx, tx, "plugin_collection_rank_builds"); err != nil {
			return err
		}
	}
	if err := rebuildCollectionFacets(ctx, tx, dialect, typed); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM plugin_collection_rank_builds`)
	return err
}

func rebuildCollectionFacets(ctx context.Context, tx *sql.Tx, dialect store.Dialect, typed bool) error {
	const scope = "collection_id IN (SELECT collection_id FROM plugin_collection_rank_builds)"
	postings := "plugin_item_fields"
	if typed {
		postings = "plugin_collection_facet_values"
	}
	join := "JOIN " + postings + " f ON f.item_ref=r.source_ref"
	if dialect == store.Postgres {
		join = "CROSS JOIN LATERAL (SELECT field,v_text FROM " + postings + " WHERE item_ref=r.source_ref OFFSET 0) f"
	}
	insert := strings.Replace(collectionFacetInsert, collectionFacetRawJoin, join, 1) + " AND r." + scope + " ON CONFLICT DO NOTHING;"
	if typed {
		insert += collectionMissingFacetInsert(dialect, " AND r."+scope, "")
	}
	_, err := tx.ExecContext(ctx, `
 DELETE FROM plugin_collection_facets WHERE `+scope+`;
 DELETE FROM plugin_collection_facet_counts WHERE `+scope+`;
 `+insert+`
 INSERT INTO plugin_collection_facet_counts
 SELECT collection_id,library_id,field,value,COUNT(*) FROM plugin_collection_facets WHERE `+scope+`
 GROUP BY collection_id,library_id,field,value;`)
	return err
}

func collectionFacetTypedDDL(dialect store.Dialect) string {
	const ddl = `
CREATE VIEW IF NOT EXISTS plugin_collection_facet_values AS
 SELECT f.item_ref,CASE s.n WHEN 1 THEN '@int:'||f.field WHEN 2 THEN '@float:'||f.field WHEN 3 THEN '@present:'||f.field ELSE f.field END AS field,
 CASE s.n WHEN 1 THEN collection_rank_integer(f.v_int) WHEN 2 THEN collection_rank_float(f.v_real) WHEN 3 THEN 'present' ELSE f.v_text END AS v_text
 FROM plugin_item_fields f CROSS JOIN (SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3) s
 WHERE (s.n=0 AND f.v_text<>'') OR (s.n=1 AND (f.v_text='' OR f.v_int<>0)) OR (s.n=2 AND f.v_text='') OR s.n=3;`
	if dialect == store.Postgres {
		return strings.Replace(ddl, "CREATE VIEW IF NOT EXISTS", "CREATE OR REPLACE VIEW", 1)
	}
	return ddl
}

func collectionMissingFacetInsert(dialect store.Dialect, scope, only string) string {
	fields := `JOIN json_each(k.decl,'$.fields') md ON TRUE`
	name := `json_extract(md.value,'$.key')`
	eligible := `(json_extract(md.value,'$.indexed')=1 OR json_extract(md.value,'$.type')='people')`
	if dialect == store.Postgres {
		fields = `JOIN LATERAL jsonb_array_elements(CAST(k.decl AS jsonb)->'fields') md(value) ON TRUE`
		name = `md.value->>'key'`
		eligible = `(md.value->>'indexed'='true' OR md.value->>'type'='people')`
	}
	if only != "" {
		scope += " AND (" + name + ")=" + only
	}
	return `INSERT INTO plugin_collection_facets(collection_id,library_id,field,value,item_ref)
	 SELECT r.collection_id,r.library_id,'@missing:'||(` + name + `),'missing',r.item_ref
	 FROM plugin_collection_items r JOIN plugin_kinds k ON k.library_id=r.library_id ` + fields + `
	 WHERE r.live=1 AND ` + eligible + scope + ` AND NOT EXISTS (SELECT 1 FROM plugin_item_fields f
	 WHERE f.item_ref=r.source_ref AND f.field=(` + name + `)) ON CONFLICT DO NOTHING;`
}

func collectionIncrementalTrigger(dialect store.Dialect, table, event, name, when, body string) string {
	row := "NEW"
	if event == "DELETE" {
		row = "OLD"
	}
	gate := "NOT EXISTS(SELECT 1 FROM plugin_collection_rank_builds WHERE collection_id=" + row + ".collection_id)"
	if dialect == store.Postgres {
		body = "IF " + gate + " THEN " + body + " END IF;"
	} else if when == "" {
		when = gate
	} else {
		when = "(" + when + ") AND " + gate
	}
	return collectionDerivedTrigger(dialect, table, event, name, when, body)
}

func collectionDerivedTrigger(dialect store.Dialect, table, event, suffix, predicate, body string) string {
	name := table + "_" + suffix
	when := ""
	if predicate != "" {
		when = " WHEN (" + predicate + ")"
	}
	if dialect == store.Postgres {
		return fmt.Sprintf(`CREATE OR REPLACE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %[5]s RETURN NULL; END; $$;
DROP TRIGGER IF EXISTS %[1]s ON %[2]s;
CREATE TRIGGER %[1]s AFTER %[3]s ON %[2]s FOR EACH ROW%[4]s EXECUTE FUNCTION %[1]s();`, name, table, event, when, body)
	}
	return fmt.Sprintf(`DROP TRIGGER IF EXISTS %[1]s; CREATE TRIGGER %[1]s AFTER %[3]s ON %[2]s%[4]s BEGIN %[5]s END;`, name, table, event, when, body)
}

// Use scoped cardinalities to choose the side. The driver is a
// candidate superset and the original query still admits the final rows.
func (s *Service) collectionFacetDriver(ctx context.Context, q BrowseQuery, clauses []browseFacetClause, pageLimit int) (*browseDriver, error) {
	if len(clauses) == 0 {
		return nil, nil
	}
	var size int
	if err := s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(total),0) FROM plugin_collection_tallies WHERE collection_id=? AND library_id=?`, q.CollectionID, q.LibraryID).Scan(&size); err != nil {
		return nil, err
	}
	var best *browseDriver
	for _, clause := range clauses {
		if clause.negate {
			// An updated kind can introduce an indexed field before its
			// first republish. Its missing-value postings cannot drive a
			// complement until they cover every live member.
			var covered int
			if err := s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(total),0)
				FROM plugin_collection_facet_counts WHERE collection_id=? AND library_id=?
				AND ((field=? AND value='present') OR (field=? AND value='missing'))`,
				q.CollectionID, q.LibraryID, "@present:"+clause.key, "@missing:"+clause.key).Scan(&covered); err != nil {
				return nil, err
			}
			if covered != size {
				continue
			}
		}
		arms := collectionFacetArms(clause)
		if len(arms) == 0 {
			continue
		}
		var total int
		var selects []string
		var args []any
		for _, arm := range arms {
			where := ` WHERE collection_id=? AND library_id=? AND field=? AND ` + arm.where
			probe := append([]any{q.CollectionID, int64(q.LibraryID), arm.field}, arm.args...)
			var count int
			if err := s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(total),0) FROM plugin_collection_facet_counts`+where, probe...).Scan(&count); err != nil {
				return nil, err
			}
			total += count
			if total > max(2*pageLimit, size/4) || (best != nil && total >= best.estCount) {
				break
			}
			selects = append(selects, collectionFacetPostingSQL(store.DialectOf(s.db), where))
			args = append(args, probe...)
		}
		if len(selects) != len(arms) || (best != nil && total >= best.estCount) {
			continue
		}
		best = &browseDriver{cteSQL: `SELECT DISTINCT item_ref FROM (` + strings.Join(selects, " UNION ALL ") + `) facet_matches`, cteArgs: args, estCount: total}
	}
	return best, nil
}

// Seek postings by exact value on PostgreSQL. A skewed range such as
// "anything except the common tag" can make its planner estimate half
// the collection and choose a sequential scan of the postings table.
func collectionFacetPostingSQL(dialect store.Dialect, where string) string {
	if dialect != store.Postgres {
		return `SELECT item_ref FROM plugin_collection_facets` + where
	}
	return `SELECT p.item_ref FROM (SELECT collection_id,library_id,field,value
		FROM plugin_collection_facet_counts` + where + `) v CROSS JOIN LATERAL (
		SELECT item_ref FROM plugin_collection_facets WHERE collection_id=v.collection_id
		AND library_id=v.library_id AND field=v.field AND value=v.value OFFSET 0) p`
}

type collectionFacetArm struct {
	field, where string
	args         []any
}

func collectionFacetArms(c browseFacetClause) []collectionFacetArm {
	if c.kind == clauseDisjunction {
		var arms []collectionFacetArm
		for _, alt := range c.alternatives {
			child := collectionFacetArms(alt)
			if len(child) == 0 {
				return nil
			}
			arms = append(arms, child...)
		}
		return arms
	}

	var fields []string
	var exact []string
	var ranges []fieldDisjunct
	var encode, col string
	switch c.kind {
	case clauseText:
		fields = []string{c.key}
		for _, value := range c.vals {
			chars := []rune(value)
			if c.negate && len(chars) >= 384 {
				return nil
			}
			exact = append(exact, string(chars[:min(384, len(chars))]))
		}
	case clausePeople, clausePersonID:
		fields = []string{"@int:" + c.key}
		if c.kind == clausePersonID {
			fields = nil
			for _, field := range c.peopleFields {
				fields = append(fields, "@int:"+field)
			}
		}
		for _, pid := range c.pids {
			exact = append(exact, fmt.Sprintf("%016x", uint64(pid)^(1<<63)))
		}
	case clauseInt, clauseDateDecade:
		fields, ranges, encode, col = []string{"@int:" + c.key}, c.disjuncts, "collection_rank_integer(?)", "f.v_int"
	case clauseFloat:
		fields, ranges, encode, col = []string{"@float:" + c.key}, c.disjuncts, "collection_rank_float(?)", "f.v_real"
	default:
		return nil
	}

	var arms []collectionFacetArm
	for _, field := range fields {
		switch {
		case len(exact) > 0 && !c.negate:
			args := make([]any, len(exact))
			for i, v := range exact {
				args[i] = v
			}
			arms = append(arms, collectionFacetArm{field, `value IN (` + store.Placeholders(len(args)) + `)`, args})
		case len(exact) > 0:
			// Values outside the excluded set are contiguous ranges of
			// the postings index. Missing fields are another posting.
			// For multivalued fields the complete NOT EXISTS rechecks
			// items that have both excluded and nonexcluded values.
			slices.Sort(exact)
			exact = slices.Compact(exact)
			arms = append(arms, collectionFacetArm{field, "value<?", []any{exact[0]}})
			for i := 1; i < len(exact); i++ {
				arms = append(arms, collectionFacetArm{field, "value>? AND value<?", []any{exact[i-1], exact[i]}})
			}
			arms = append(arms, collectionFacetArm{field, "value>?", []any{exact[len(exact)-1]}})
		case len(ranges) > 0:
			var predicates []string
			var args []any
			for _, span := range ranges {
				predicates = append(predicates, "("+strings.NewReplacer(col, "value", "?", encode).Replace(span.sql)+")")
				args = append(args, span.args...)
			}
			predicate := "(" + strings.Join(predicates, " OR ") + ")"
			if c.negate {
				predicate = "NOT " + predicate
			}
			arms = append(arms, collectionFacetArm{field, predicate, args})
		}
	}
	if c.negate {
		if c.ftype == "" {
			return nil
		} // no typed presence posting for an undeclared field
		arms = append(arms, collectionFacetArm{"@missing:" + c.key, "value='missing'", nil})
	}
	return arms
}

func collectionFacetEntries(isPG bool, driver string) string {
	from := "(" + driver + ") facet CROSS JOIN plugin_collection_items r ON r.collection_id=? AND r.item_ref=facet.item_ref"
	if isPG {
		from = "(" + driver + ") facet CROSS JOIN LATERAL (SELECT * FROM plugin_collection_items WHERE collection_id=? AND item_ref=facet.item_ref LIMIT 1) r"
	}
	return collectionEntryJoin(isPG, from)
}
