package localmedia

import (
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

// Version 3 removes the duplicate source filter from the title trigger
// functions. The membership filter in mixedRankRows still applies.
func postgresMixedTitleFunctions() string {
	add := mixedRankRows(store.Postgres, catalogueMembersTable, " AND m.key=NEW.key", 0)
	return fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION catalog_titles_local_mixed_insert() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN %s RETURN NULL; END; $$;
		CREATE OR REPLACE FUNCTION catalog_titles_local_mixed_update() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN %s RETURN NULL; END; $$;`, add, removeMixedTitleRanks+";"+add)
}

func postgresMixedMembershipSchema(installTriggers bool) string {
	const changedMembers = "SELECT source_id,key FROM %s EXCEPT SELECT source_id,key FROM %s"
	joined := "(" + fmt.Sprintf(changedMembers, "new_members", "old_members") + ")"
	left := "(" + fmt.Sprintf(changedMembers, "old_members", "new_members") + ")"
	remove := func(members string) string {
		// CASE keeps non-local sources out of the cast regardless of join order.
		return `DELETE FROM local_personal_rank_rows WHERE ctid=ANY(ARRAY(
			SELECT r.ctid FROM ` + members + ` m CROSS JOIN LATERAL (
				SELECT ctid FROM local_personal_rank_rows WHERE kind IN (3,4) AND entry_id=m.key AND library_id=
					CASE WHEN m.source_id LIKE 'local:%' THEN CAST(substr(m.source_id,7) AS BIGINT) END OFFSET 0
			) r
		));`
	}
	add := func(members string) string {
		return mixedRankRowsFrom(store.Postgres, members+` m CROSS JOIN LATERAL (
			SELECT key,type,adult,sort_title,title FROM catalog_titles WHERE key=m.key OFFSET 0
		) t`, "", 0)
	}

	var schema string
	if installTriggers {
		schema = `DROP TRIGGER libraries_catalogue_members_local_mixed ON libraries_catalogue_members;
			DROP TRIGGER libraries_catalogue_members_local_mixed_delete ON libraries_catalogue_members;`
	}
	return schema + postgresMixedStatementTrigger(installTriggers, catalogueMembersTable, "INSERT", "local_mixed", "NEW TABLE AS new_members", add("new_members")) +
		postgresMixedStatementTrigger(installTriggers, catalogueMembersTable, "DELETE", "local_mixed_delete", "OLD TABLE AS old_members", remove("old_members")) +
		postgresMixedStatementTrigger(installTriggers, catalogueMembersTable, "UPDATE", "local_mixed_update", "OLD TABLE AS old_members NEW TABLE AS new_members",
			// The added-time maintenance also writes this table. A date-only
			// update needs no projection changes.
			"IF NOT EXISTS ("+fmt.Sprintf(changedMembers, "new_members", "old_members")+") THEN RETURN NULL; END IF;"+
				remove(left)+add(joined)) +
		postgresMixedRankSchema(installTriggers)
}

func postgresMixedStatementTrigger(installTrigger bool, table, event, suffix, references, body string) string {
	name := table + "_" + suffix
	schema := fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN %s RETURN NULL; END; $$;`, name, body)
	if !installTrigger {
		return schema
	}
	return schema + fmt.Sprintf(`
		CREATE TRIGGER %[1]s AFTER %[2]s ON %[3]s REFERENCING %[4]s
		FOR EACH STATEMENT EXECUTE FUNCTION %[1]s();`, name, event, table, references)
}

func postgresMixedRankSchema(installTriggers bool) string {
	// Mixed title orderings have no per-viewer tallies. Their count trees can
	// accumulate a whole statement's changes before updating each prefix.
	const replaceRowTriggers = `
		DROP TRIGGER local_personal_rank_rows_add_rank ON local_personal_rank_rows;
		CREATE TRIGGER local_personal_rank_rows_add_rank AFTER INSERT ON local_personal_rank_rows
		FOR EACH ROW WHEN (NEW.ranked=0 AND (NEW.kind NOT IN (3,4) OR NEW.ordering<>2))
		EXECUTE FUNCTION local_personal_rank_rows_add_rank();
		DROP TRIGGER local_personal_rank_rows_remove_rank ON local_personal_rank_rows;
		CREATE TRIGGER local_personal_rank_rows_remove_rank AFTER DELETE ON local_personal_rank_rows
		FOR EACH ROW WHEN (OLD.ranked=1 AND (OLD.kind NOT IN (3,4) OR OLD.ordering<>2)
			AND (current_setting('` + personalBatchSetting + `',true) IS DISTINCT FROM 'on' OR OLD.kind>1))
		EXECUTE FUNCTION local_personal_rank_rows_remove_rank();
	`
	const pending = "SELECT * FROM new_ranks WHERE kind IN (3,4) AND ordering=2 AND ranked=0"
	const removed = "SELECT * FROM old_ranks WHERE kind IN (3,4) AND ordering=2 AND ranked=1"
	groupKeys := func(rows string) string {
		return "SELECT DISTINCT " + rankGroupColumns + " FROM (" + rows + ") ranks"
	}
	// Take the same root row locks as the scalar rank triggers. Acquire
	// groups in order and walk their trees in a separate SQL command so the
	// paths see any splits committed by a writer we waited for.
	insert := `
		IF NOT EXISTS (` + pending + `) THEN RETURN NULL; END IF;
		INSERT INTO local_personal_rank_counts(` + rankGroupColumns + `,prefix,parent,total,split)
		SELECT g.*,'','~',0,0 FROM (` + groupKeys(pending) + `) g ORDER BY ` + rankGroupColumns + `
		ON CONFLICT(` + rankGroupColumns + `,prefix) DO UPDATE SET total=local_personal_rank_counts.total;
		UPDATE local_personal_rank_rows SET ranked=1 WHERE ctid=ANY(ARRAY(
			SELECT r.ctid FROM (` + pending + `) n CROSS JOIN LATERAL (
				SELECT r.ctid FROM local_personal_rank_rows r
				WHERE ` + personalRankGroup("r", "n") + ` AND r.sort_key=n.sort_key OFFSET 0
			) r
		));
	` + postgresMixedRankPaths(pending) + postgresMixedRankAdd()
	remove := `
		IF NOT EXISTS (` + removed + `) THEN RETURN NULL; END IF;
		PERFORM c.library_id FROM local_personal_rank_counts c JOIN (` + groupKeys(removed) + `) g
		ON ` + personalRankGroup("c", "g") + ` AND c.prefix=''
		ORDER BY c.library_id,c.scope,c.kind,c.coverage,c.ordering FOR UPDATE OF c;
	` + postgresMixedRankPaths(removed) + `
		UPDATE local_personal_rank_counts c SET total=c.total-d.total FROM delta d
		WHERE ` + personalRankGroup("c", "d") + ` AND c.prefix=d.prefix;
		DELETE FROM local_personal_rank_counts c USING (` + groupKeys(removed) + `) g
		WHERE ` + personalRankGroup("c", "g") + ` AND c.total=0;
	`
	var schema string
	if installTriggers {
		schema = replaceRowTriggers
	}
	return schema + postgresMixedStatementTrigger(installTriggers, personalRankRows, "INSERT", "mixed_rank", "NEW TABLE AS new_ranks", insert) +
		postgresMixedStatementTrigger(installTriggers, personalRankRows, "DELETE", "mixed_unrank", "OLD TABLE AS old_ranks", remove)
}

func postgresMixedRankAdd() string {
	// A batch can overflow several levels at once. Count the children of
	// each newly split leaf from its indexed range, descending only through
	// children above the span. Existing paths stop at unsplit leaves, so
	// the count upsert and descendant insert affect disjoint prefixes.
	// Probe each delta's full count key. Keeping this lookup correlated
	// avoids repeated scans of the count table when its statistics are stale.
	// Carry the split decision into both writes to avoid rejoining the deltas.
	return fmt.Sprintf(`,
		buckets AS MATERIALIZED (
			SELECT d.*,CASE WHEN COALESCE(c.split,0)=0 AND COALESCE(c.total,0)+d.total>%[2]d
				THEN 1 ELSE 0 END AS split
			FROM delta d LEFT JOIN LATERAL (
				SELECT c.split,c.total FROM local_personal_rank_counts c
				WHERE %[1]s AND c.parent=d.parent AND c.prefix=d.prefix OFFSET 0
			) c ON TRUE
		), tallied AS (
			INSERT INTO local_personal_rank_counts(%[3]s,prefix,parent,total,split)
			SELECT %[3]s,prefix,parent,total,split FROM buckets
			ON CONFLICT(%[3]s,prefix) DO UPDATE SET
				total=local_personal_rank_counts.total+excluded.total,
				split=GREATEST(local_personal_rank_counts.split,excluded.split)
		), leaves AS (
			SELECT s.library_id,s.scope,s.kind,s.coverage,s.ordering,r.sort_key,
				substr(r.sort_key,1,length(s.prefix)+1) AS prefix,s.prefix AS parent
			FROM (SELECT * FROM buckets WHERE split=1) s CROSS JOIN LATERAL (
				SELECT r.sort_key FROM local_personal_rank_rows r WHERE %[4]s AND r.ranked=1
				AND r.sort_key>=s.prefix AND r.sort_key<s.prefix||'~' OFFSET 0
			) r
		), children AS (
			SELECT l.*,COUNT(*) OVER (PARTITION BY %[3]s,prefix) AS total FROM leaves l
			UNION ALL
			SELECT c.library_id,c.scope,c.kind,c.coverage,c.ordering,c.sort_key,
				substr(c.sort_key,1,length(c.prefix)+1),c.prefix,
				COUNT(*) OVER (PARTITION BY %[3]s,substr(c.sort_key,1,length(c.prefix)+1))
			FROM children c WHERE c.total>%[2]d
		)
		INSERT INTO local_personal_rank_counts(%[3]s,prefix,parent,total,split)
		SELECT DISTINCT %[3]s,prefix,parent,total,CASE WHEN total>%[2]d THEN 1 ELSE 0 END
		FROM children;`, personalRankGroup("c", "d"), personalRankSpan, rankGroupColumns,
		personalRankGroup("r", "s"))
}

func postgresMixedRankPaths(rows string) string {
	return `
		WITH RECURSIVE path(` + rankGroupColumns + `,prefix,parent,sort_keys) AS (
			SELECT ` + rankGroupColumns + `,''::text COLLATE "C",'~'::text COLLATE "C",array_agg(sort_key COLLATE "C")
			FROM (` + rows + `) ranks
			GROUP BY ` + rankGroupColumns + `
			UNION ALL
			SELECT p.library_id,p.scope,p.kind,p.coverage,p.ordering,child.prefix,p.prefix,child.sort_keys
			FROM path p CROSS JOIN LATERAL (
				SELECT substr(keys.sort_key,1,length(p.prefix)+1) COLLATE "C" AS prefix,
					array_agg(keys.sort_key COLLATE "C") AS sort_keys
				FROM unnest(p.sort_keys) AS keys(sort_key)
				GROUP BY 1
			) child WHERE EXISTS (
				SELECT 1 FROM local_personal_rank_counts c
				WHERE ` + personalRankGroup("c", "p") + ` AND c.parent=p.parent AND c.prefix=p.prefix AND c.split=1 OFFSET 0
			)
		), delta AS (
			SELECT ` + rankGroupColumns + `,prefix,parent,cardinality(sort_keys)::bigint AS total FROM path
		)
	`
}
