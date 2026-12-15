package pluginitems

import (
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const numericFacetPostgresBatchVersion = 68

const numericFacetPendingTable = "plugin_facet_number_pending"
const numericFacetFlushTable = "plugin_facet_number_flush"

// Version 67 skipped release-second members when an edit left the timestamp
// alone. Align their metadata with the current items when replacing the triggers.
const numericFacetPostgresRepairReleaseMembers = `
UPDATE plugin_facet_number_member m SET added_at=i.added_at,year=i.year
FROM plugin_items i
WHERE m.kind='release-second' AND m.item_ref=i.item_ref
	AND (m.added_at,m.year) IS DISTINCT FROM (i.added_at,i.year);
`

func init() {
	store.Register("pluginitems", numericFacetPostgresBatchVersion, "SELECT 1;")
	store.RegisterDialect("pluginitems", numericFacetPostgresBatchVersion, store.Postgres,
		"LOCK TABLE plugin_items, plugin_item_fields IN SHARE ROW EXCLUSIVE MODE;\n"+
			numericFacetPostgresBatchSchema()+numericFacetPostgresMemberTriggers()+numericFacetPostgresFieldInsert()+
			numericFacetPostgresItemInsert()+numericFacetPostgresItemUpdate()+numericFacetPostgresRepairReleaseMembers)
	store.RegisterLocalTable(numericFacetPendingTable)
	store.RegisterLocalTable(numericFacetFlushTable)
}

// Count changes rewrite indexed tuples. A long transaction repeatedly
// incrementing a popular bucket makes its next upsert walk the tuple versions
// that vacuum cannot remove until the transaction ends. Record membership
// changes in an append-only queue and update each exact bucket once per flush.
func numericFacetPostgresBatchSchema() string {
	return `
CREATE TABLE IF NOT EXISTS plugin_facet_number_pending (
	xact xid8 NOT NULL, library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL,
	field TEXT NOT NULL, bucket BIGINT NOT NULL, delta BIGINT NOT NULL, search_label TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS plugin_facet_number_pending_xact ON plugin_facet_number_pending(xact);
CREATE TABLE IF NOT EXISTS plugin_facet_number_flush (xact xid8 PRIMARY KEY);

CREATE OR REPLACE FUNCTION ether_flush_plugin_numeric_facets() RETURNS void
LANGUAGE plpgsql SET jit=off AS $$
DECLARE
	current_xact xid8 := pg_current_xact_id();
	touched_library BIGINT;
BEGIN
	FOR touched_library IN
		SELECT DISTINCT library_id FROM plugin_facet_number_pending WHERE xact=current_xact ORDER BY library_id
	LOOP
		PERFORM ` + numericFacetLockSQL("touched_library") + `;
	END LOOP;
	IF NOT FOUND THEN RETURN; END IF;

	WITH pending AS (
		DELETE FROM plugin_facet_number_pending WHERE xact=current_xact
		RETURNING library_id,level,kind,field,bucket,delta,search_label
	), scoped AS (
		SELECT library_id,level,kind,field,bucket,delta,search_label FROM pending
		UNION ALL
		SELECT library_id,'','all-'||kind,field,bucket,delta,search_label FROM pending
		WHERE kind IN ('year','rating','release-second')
	), net AS (
		SELECT library_id,level,kind,field,bucket,SUM(delta) AS delta,
			COALESCE(MIN(search_label) FILTER (WHERE delta>0),'') AS search_label
		FROM scoped GROUP BY library_id,level,kind,field,bucket HAVING SUM(delta)<>0
	)
	INSERT INTO plugin_facet_number_batch_delta(library_id,level,kind,field,bucket,delta,old_count,search_label)
	SELECT library_id,level,kind,field,bucket,delta,COALESCE((
		SELECT c.cnt FROM plugin_facet_number_count c
		WHERE (c.library_id,c.level,c.kind,c.field,c.bucket)=(net.library_id,net.level,net.kind,net.field,net.bucket)
	),0),search_label FROM net;

	` + strings.Join(numericFacetApplyBatchDeltas(true), ";\n\t") + `;
END; $$;

CREATE OR REPLACE FUNCTION plugin_facet_number_flush_pending() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	PERFORM ether_flush_plugin_numeric_facets();
	DELETE FROM plugin_facet_number_flush WHERE xact=NEW.xact;
	RETURN NULL;
END; $$;
DROP TRIGGER IF EXISTS plugin_facet_number_flush_pending ON plugin_facet_number_flush;
CREATE CONSTRAINT TRIGGER plugin_facet_number_flush_pending AFTER INSERT ON plugin_facet_number_flush
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION plugin_facet_number_flush_pending();
`
}

func numericFacetPostgresMemberTriggers() string {
	const member = "plugin_facet_number_member"
	// Explicit catalogue batches capture their own net deltas. Keep those
	// members out of the queue, including writes from a pre-migration worker.
	trigger := func(op, suffix, rows string, delta int) string {
		name := member + "_" + suffix
		return dropNumericTrigger(true, name, member) + fmt.Sprintf(`
CREATE OR REPLACE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO plugin_facet_number_pending(xact,library_id,level,kind,field,bucket,delta,search_label)
	SELECT pg_current_xact_id(), m.library_id,m.level,m.kind,m.field,m.bucket,%[2]d,m.search_label
	FROM changed_members m
	WHERE NOT EXISTS (SELECT 1 FROM plugin_facet_number_batch b WHERE b.item_ref=m.item_ref COLLATE "default");
	IF FOUND THEN
		INSERT INTO plugin_facet_number_flush VALUES (pg_current_xact_id()) ON CONFLICT DO NOTHING;
	END IF;
	RETURN NULL;
END; $$;
CREATE TRIGGER %[1]s AFTER %[3]s ON %[4]s REFERENCING %[5]s TABLE AS changed_members
	FOR EACH STATEMENT EXECUTE FUNCTION %[1]s();
`, name, delta, op, member, rows)
	}
	return trigger("INSERT", "add", "NEW", 1) + trigger("DELETE", "subtract", "OLD", -1)
}

// Project the envelope from the supplied item rows without looking up the
// items again. CASE also keeps invalid release dates out of to_timestamp.
func numericFacetPostgresItemSource(from string) string {
	var buckets []string
	for _, facet := range numericItemBuckets(true) {
		buckets = append(buckets, "('"+facet.kind+"',CASE WHEN "+facet.present+" THEN "+facet.key+" END)")
	}
	return `SELECT i.library_id,i.level,facet.kind,'',facet.bucket,i.item_ref,i.released,i.added_at,i.year,` +
		numericEnvelopeSearchLabel + `
	FROM ` + from + `
	CROSS JOIN LATERAL (VALUES ` + strings.Join(buckets, ",\n\t\t") + `) facet(kind,bucket)
	WHERE facet.bucket IS NOT NULL`
}

// Fields may already exist when an item is inserted. Probe the numeric field
// index for those rows and use the transition row for scope and metadata.
func numericFacetPostgresItemFields(ctes, items string) string {
	from := items + ` i
	JOIN plugin_kinds k ON k.plugin_id=i.plugin_id AND k.kind_key=i.kind_key
	CROSS JOIN LATERAL jsonb_array_elements(CAST(k.decl AS jsonb)->'fields') d(value)
	CROSS JOIN LATERAL (
		SELECT item_ref,field,v_int,v_real FROM plugin_item_fields
		WHERE item_ref=i.item_ref AND field=d.value->>'key' AND v_text='' OFFSET 0
	) f
	WHERE d.value->>'type' IN ('int','float','date','duration')`
	return numericFacetMemberInsert + numericFieldProjection(true, ctes, from, "d.value->>'type'") + ";\n"
}

func numericFacetPostgresOutsideBatch(ref string) string {
	return `NOT EXISTS (SELECT 1 FROM plugin_facet_number_batch b WHERE b.item_ref=` + ref + ` COLLATE "default")`
}

func numericFacetPostgresItemInsert() string {
	const name = "plugin_facet_number_item_insert"
	ctes := `affected AS (
		SELECT i.item_ref,i.library_id,i.level,i.plugin_id,i.kind_key,i.released,i.added_at,i.year,i.rating
		FROM inserted_items i WHERE ` + numericFacetPostgresOutsideBatch("i.item_ref") + `
	)`
	return dropNumericTrigger(true, name, "plugin_items") + `
CREATE OR REPLACE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NOT EXISTS (SELECT 1 FROM inserted_items) THEN RETURN NULL; END IF;
	` + numericFacetMemberInsert + "WITH " + ctes + "\n" + numericFacetPostgresItemSource("affected i") + `;
	` + numericFacetPostgresItemFields(ctes+", ", "affected") + `
	RETURN NULL;
END; $$;
CREATE TRIGGER ` + name + ` AFTER INSERT ON plugin_items REFERENCING NEW TABLE AS inserted_items
	FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `();
`
}

// PostgreSQL disallows UPDATE OF with transition tables. Use the row images
// to skip search-only writes entirely. Membership changes still accumulate
// in the transaction's existing count queue.
func numericFacetPostgresScopedItemUpdate() string {
	const name = "plugin_facet_number_item_update"
	const columns = numericFacetMoveColumns + "," + numericFacetOrderColumns + ",rating"
	const item = `SELECT NEW.item_ref,NEW.library_id,NEW.level,NEW.plugin_id,NEW.kind_key,
		NEW.released,NEW.added_at,NEW.year,NEW.rating`
	moved := triggerColumnsChanged(true, numericFacetMoveColumns)
	changed := triggerColumnsChanged(true, columns)
	return dropNumericTrigger(true, name, "plugin_items") + `
CREATE OR REPLACE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
	moved boolean := ` + moved + `;
	same_ref boolean := OLD.item_ref=NEW.item_ref;
	new_staged boolean := NOT ` + numericFacetPostgresOutsideBatch("NEW.item_ref") + `;
BEGIN
	IF same_ref AND new_staged THEN RETURN NULL; END IF;
	IF same_ref OR ` + numericFacetPostgresOutsideBatch("OLD.item_ref") + ` THEN
		` + numericFacetRemoveItemMembers + ` AND (moved OR (field='' AND (
			(kind='year' AND OLD.year<>NEW.year) OR
			(kind='decade' AND (OLD.year/10<>NEW.year/10 OR NEW.year NOT BETWEEN 1000 AND 9999)) OR
			(kind IN ('released','release-second') AND OLD.released<>NEW.released) OR
			(kind='rating' AND OLD.rating<>NEW.rating)
		)));
	END IF;
	IF new_staged THEN RETURN NULL; END IF;
	` + numericFacetMemberInsert + numericFacetPostgresItemSource("("+item+") i") + `
	ON CONFLICT(item_ref,field,kind,bucket) DO NOTHING;
	IF moved THEN
		` + numericFacetPostgresItemFields("affected AS ("+item+"), ", "affected") + `
	ELSE
		UPDATE plugin_facet_number_member m SET released=NEW.released,added_at=NEW.added_at,year=NEW.year
		WHERE m.item_ref=NEW.item_ref AND
			(m.released,m.added_at,m.year) IS DISTINCT FROM (NEW.released,NEW.added_at,NEW.year);
	END IF;
	RETURN NULL;
END; $$;
CREATE TRIGGER ` + name + ` AFTER UPDATE OF ` + columns + ` ON plugin_items
	FOR EACH ROW WHEN (` + changed + `) EXECUTE FUNCTION ` + name + `();
`
}

// Version 68 matches transitions by membership identity. A changed item_ref
// leaves one old-only key to remove and one new-only key to project.
func numericFacetPostgresItemUpdate() string {
	const name = "plugin_facet_number_item_update"
	const table = "plugin_items"
	ctes := `paired AS (
		SELECT n.item_ref,n.library_id,n.level,n.plugin_id,n.kind_key,n.released,n.added_at,n.year,n.rating,
			COALESCE(n.item_ref,o.item_ref) AS member_ref,
			o.released AS old_released,o.added_at AS old_added_at,o.year AS old_year,o.rating AS old_rating,
			(n.library_id,n.level,n.plugin_id,n.kind_key) IS DISTINCT FROM
			(o.library_id,o.level,o.plugin_id,o.kind_key) AS moved
		FROM previous_items o FULL JOIN updated_items n ON o.item_ref=n.item_ref
	), affected AS (
		SELECT p.* FROM paired p
		WHERE (p.moved OR (p.released,p.added_at,p.year,p.rating) IS DISTINCT FROM
			(p.old_released,p.old_added_at,p.old_year,p.old_rating))
		AND ` + numericFacetPostgresOutsideBatch("p.member_ref") + `
	)`
	with := "WITH " + ctes + "\n"
	return dropNumericTrigger(true, "plugin_facet_number_item_move", table) +
		dropNumericTrigger(true, "plugin_facet_number_item_rating", table) + dropNumericTrigger(true, name, table) + `
DROP FUNCTION IF EXISTS plugin_facet_number_item_move();
DROP FUNCTION IF EXISTS plugin_facet_number_item_rating();
CREATE OR REPLACE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NOT EXISTS (` + with + `SELECT 1 FROM affected) THEN RETURN NULL; END IF;
	` + with + `DELETE FROM plugin_facet_number_member m USING affected a
	WHERE m.item_ref=a.member_ref AND (a.moved OR (m.field='' AND (
		(m.kind='year' AND a.old_year<>a.year) OR
		(m.kind='decade' AND (a.old_year/10<>a.year/10 OR a.year NOT BETWEEN 1000 AND 9999)) OR
		(m.kind IN ('released','release-second') AND a.old_released<>a.released) OR
		(m.kind='rating' AND a.old_rating<>a.rating)
	)));
	` + numericFacetMemberInsert + with + numericFacetPostgresItemSource("(SELECT * FROM affected WHERE item_ref IS NOT NULL) i") + `
	ON CONFLICT(item_ref,field,kind,bucket) DO NOTHING;
	` + numericFacetPostgresItemFields(ctes+`, moved_items AS (
		SELECT * FROM affected WHERE moved AND item_ref IS NOT NULL
	), `, "moved_items") + with + `UPDATE plugin_facet_number_member m
	SET released=a.released,added_at=a.added_at,year=a.year
	FROM affected a
	WHERE NOT a.moved AND m.item_ref=a.item_ref AND
		(m.released,m.added_at,m.year) IS DISTINCT FROM (a.released,a.added_at,a.year);
	RETURN NULL;
END; $$;
CREATE TRIGGER ` + name + ` AFTER UPDATE ON plugin_items
	REFERENCING OLD TABLE AS previous_items NEW TABLE AS updated_items
	FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `();
`
}

// An INSERT can add multiple values for the same item and field. Reproject
// each affected pair once using the current numeric rows, including values
// that were already present. The partial index also serves single-item
// projections, where the field-first indexes can require a broad scan.
func numericFacetPostgresFieldInsert() string {
	const name = "plugin_facet_number_field_insert"
	const affected = `affected AS MATERIALIZED (
		SELECT DISTINCT f.item_ref,f.field FROM changed_fields f WHERE f.v_text=''
		AND NOT EXISTS (SELECT 1 FROM plugin_facet_number_batch b WHERE b.item_ref=f.item_ref COLLATE "default")
	)`
	const from = `affected a
		CROSS JOIN LATERAL (
			SELECT item_ref,field,v_int,v_real FROM plugin_item_fields
			WHERE item_ref=a.item_ref AND field=a.field AND v_text='' OFFSET 0
		) f
		CROSS JOIN LATERAL (
			SELECT library_id,level,plugin_id,kind_key,released,added_at,year FROM plugin_items
			WHERE item_ref=a.item_ref OFFSET 0
		) i
		JOIN plugin_kinds k ON k.plugin_id=i.plugin_id AND k.kind_key=i.kind_key
		CROSS JOIN LATERAL jsonb_array_elements(CAST(k.decl AS jsonb)->'fields') d(value)
		WHERE d.value->>'key'=f.field`
	return `
CREATE INDEX IF NOT EXISTS plugin_item_fields_numeric_member ON plugin_item_fields(item_ref,field) WHERE v_text='';
` + dropNumericTrigger(true, name, "plugin_item_fields") + `
CREATE OR REPLACE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NOT EXISTS (SELECT 1 FROM changed_fields WHERE v_text='') THEN RETURN NULL; END IF;
	WITH ` + affected + `
	DELETE FROM plugin_facet_number_member m USING affected a WHERE m.item_ref=a.item_ref AND m.field=a.field;
	` + numericFacetMemberInsert + numericFieldProjection(true, affected+", ", from, "d.value->>'type'") + `;
	RETURN NULL;
END; $$;
CREATE TRIGGER ` + name + ` AFTER INSERT ON plugin_item_fields REFERENCING NEW TABLE AS changed_fields
	FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `();
`
}
