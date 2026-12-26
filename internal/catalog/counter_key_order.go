package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Shared count rows with too many keys to queue and fold (#1729) stay
// keyed, and every PostgreSQL writer takes them in key order. A row trigger
// took one count row per changed row, in the order the writer's statement
// visited its rows: two catalogue writers that shared two people, studios,
// franchises or tags could each hold one and wait for the other. Each
// writer now takes all the rows its statement needs in one pass, in key
// order (an INSERT … ORDER BY key ON CONFLICT, or SELECT … ORDER BY key
// FOR UPDATE), and only then revisits them. TestKeyOrderedCounterWriters
// reads the installed functions and fails on any other writer.
//
// Changes to catalog_titles keep their row triggers, whose WHEN clauses
// skip almost every title update, but those triggers now only note the
// change (catalog_title_counter_changes); one statement trigger then
// applies a statement's changes in key order.

const counterKeyOrderComponent = "catalog_counter_key_order"

const pgCounterKeyOrder = `
DROP TRIGGER catalog_person_names_credit_delete ON catalog_credits;
DROP TRIGGER catalog_person_names_credit_rename ON catalog_credits;
DROP FUNCTION catalog_person_names_credit_fn();
CREATE FUNCTION catalog_person_names_credit_delete_batch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_person_names(person_tmdb, name, credits)
 SELECT person_tmdb, '', -COUNT(*) FROM removed_credits WHERE person_tmdb>0
 GROUP BY person_tmdb ORDER BY person_tmdb
 ON CONFLICT(person_tmdb) DO UPDATE SET credits=catalog_person_names.credits+EXCLUDED.credits;
 DELETE FROM catalog_person_names
 WHERE person_tmdb IN (SELECT person_tmdb FROM removed_credits WHERE person_tmdb>0) AND credits<=0;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_person_names_credit_delete AFTER DELETE ON catalog_credits
 REFERENCING OLD TABLE AS removed_credits FOR EACH STATEMENT
 EXECUTE FUNCTION catalog_person_names_credit_delete_batch();
-- Only a trigger without a column list may have transition tables, so the
-- update triggers run for every UPDATE and look for what changed.
-- An UPDATE fills its old and new transition tables row by row, together,
-- so the n-th rows of both are one credit before and after. The last
-- nonempty new name of a person wins, as it did row by row.
CREATE FUNCTION catalog_person_names_credit_rename_batch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE people BIGINT[]; names TEXT[];
BEGIN
 WITH after AS MATERIALIZED (
  SELECT person_tmdb, name, row_number() OVER () AS position FROM renamed_credits
 ), before AS MATERIALIZED (
  SELECT name, row_number() OVER () AS position FROM previous_credits
 ), renamed AS (
  SELECT DISTINCT ON (a.person_tmdb) a.person_tmdb, a.name
  FROM after a JOIN before b USING (position)
  WHERE a.person_tmdb>0 AND a.name COLLATE "C"<>'' AND b.name COLLATE "C" IS DISTINCT FROM a.name
  ORDER BY a.person_tmdb, a.position DESC
 )
 SELECT array_agg(person_tmdb ORDER BY person_tmdb), array_agg(name ORDER BY person_tmdb) INTO people, names FROM renamed;
 IF people IS NULL THEN
  RETURN NULL;
 END IF;
 PERFORM 1 FROM catalog_person_names WHERE person_tmdb=ANY(people) ORDER BY person_tmdb FOR NO KEY UPDATE;
 UPDATE catalog_person_names p SET name=n.name FROM unnest(people, names) AS n(person_tmdb, name)
 WHERE p.person_tmdb=n.person_tmdb AND p.name COLLATE "C" IS DISTINCT FROM n.name;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_person_names_credit_rename AFTER UPDATE ON catalog_credits
 REFERENCING OLD TABLE AS previous_credits NEW TABLE AS renamed_credits FOR EACH STATEMENT
 EXECUTE FUNCTION catalog_person_names_credit_rename_batch();

DROP TRIGGER catalog_studio_names ON catalog_studios;
DROP TRIGGER catalog_studio_names_update ON catalog_studios;
DROP FUNCTION catalog_studio_names();
CREATE FUNCTION catalog_studio_names_added() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_studio_names(studio, titles)
 SELECT studio, COUNT(*) FROM added_studios GROUP BY studio ORDER BY studio
 ON CONFLICT(studio) DO UPDATE SET titles=catalog_studio_names.titles+EXCLUDED.titles;
 RETURN NULL;
END $$;
CREATE FUNCTION catalog_studio_names_removed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_studio_names(studio, titles)
 SELECT studio, -COUNT(*) FROM removed_studios GROUP BY studio ORDER BY studio
 ON CONFLICT(studio) DO UPDATE SET titles=catalog_studio_names.titles+EXCLUDED.titles;
 DELETE FROM catalog_studio_names WHERE studio IN (SELECT studio FROM removed_studios) AND titles<=0;
 RETURN NULL;
END $$;
CREATE FUNCTION catalog_studio_names_changed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_studio_names(studio, titles)
 SELECT studio, SUM(d) FROM (
  SELECT studio, 1 AS d FROM added_studios UNION ALL SELECT studio, -1 FROM removed_studios
 ) c GROUP BY studio HAVING SUM(d)<>0 ORDER BY studio
 ON CONFLICT(studio) DO UPDATE SET titles=catalog_studio_names.titles+EXCLUDED.titles;
 DELETE FROM catalog_studio_names WHERE studio IN (SELECT studio FROM removed_studios) AND titles<=0;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_studio_names_insert AFTER INSERT ON catalog_studios
 REFERENCING NEW TABLE AS added_studios FOR EACH STATEMENT EXECUTE FUNCTION catalog_studio_names_added();
CREATE TRIGGER catalog_studio_names_delete AFTER DELETE ON catalog_studios
 REFERENCING OLD TABLE AS removed_studios FOR EACH STATEMENT EXECUTE FUNCTION catalog_studio_names_removed();
CREATE TRIGGER catalog_studio_names_update AFTER UPDATE ON catalog_studios
 REFERENCING OLD TABLE AS removed_studios NEW TABLE AS added_studios FOR EACH STATEMENT
 EXECUTE FUNCTION catalog_studio_names_changed();

DROP TRIGGER catalog_franchises_collection_name_trg ON catalog_collections;
DROP FUNCTION catalog_franchises_collection_name_fn();
CREATE FUNCTION catalog_franchises_collection_name_batch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ids BIGINT[]; names TEXT[];
BEGIN
 SELECT array_agg(tmdb_id ORDER BY tmdb_id), array_agg(name ORDER BY tmdb_id) INTO ids, names
 FROM (SELECT DISTINCT ON (tmdb_id) tmdb_id, name FROM (
  SELECT tmdb_id, name, row_number() OVER () AS position FROM named_collections
 ) c WHERE name<>'' ORDER BY tmdb_id, position DESC) n;
 IF ids IS NULL THEN
  RETURN NULL;
 END IF;
 PERFORM 1 FROM catalog_franchises WHERE collection_id=ANY(ids) AND name='' ORDER BY collection_id FOR NO KEY UPDATE;
 UPDATE catalog_franchises f SET name=n.name FROM unnest(ids, names) AS n(collection_id, name)
 WHERE f.collection_id=n.collection_id AND f.name='';
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_franchises_collection_name_insert AFTER INSERT ON catalog_collections
 REFERENCING NEW TABLE AS named_collections FOR EACH STATEMENT EXECUTE FUNCTION catalog_franchises_collection_name_batch();
CREATE TRIGGER catalog_franchises_collection_name_update AFTER UPDATE ON catalog_collections
 REFERENCING NEW TABLE AS named_collections FOR EACH STATEMENT EXECUTE FUNCTION catalog_franchises_collection_name_batch();

DROP TRIGGER catalog_owner_tag_counts_tag ON catalog_owner_tags;
DROP TRIGGER catalog_owner_tag_counts_tag_update ON catalog_owner_tags;
DROP FUNCTION catalog_owner_tag_counts_tag();
-- A tag counts while its title exists. Hold those titles, as the row
-- trigger did, so a concurrent title delete counts after this.
CREATE FUNCTION catalog_owner_tag_counts_tags() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM 1 FROM catalog_titles WHERE key IN (
  SELECT key FROM added_tags UNION SELECT key FROM removed_tags
 ) ORDER BY key FOR SHARE;
 INSERT INTO catalog_owner_tag_counts(tag, n)
 SELECT c.tag, SUM(c.d) FROM (
  SELECT key, tag, 1 AS d FROM added_tags UNION ALL SELECT key, tag, -1 FROM removed_tags
 ) c WHERE EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=c.key)
 GROUP BY c.tag HAVING SUM(c.d)<>0 ORDER BY c.tag
 ON CONFLICT(tag) DO UPDATE SET n=catalog_owner_tag_counts.n+EXCLUDED.n;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_owner_tag_counts_tag_insert AFTER INSERT ON catalog_owner_tags
 REFERENCING NEW TABLE AS added_tags FOR EACH STATEMENT EXECUTE FUNCTION catalog_owner_tag_counts_tags();
CREATE TRIGGER catalog_owner_tag_counts_tag_delete AFTER DELETE ON catalog_owner_tags
 REFERENCING OLD TABLE AS removed_tags FOR EACH STATEMENT EXECUTE FUNCTION catalog_owner_tag_counts_tags();
CREATE TRIGGER catalog_owner_tag_counts_tag_update AFTER UPDATE ON catalog_owner_tags
 REFERENCING OLD TABLE AS removed_tags NEW TABLE AS added_tags FOR EACH STATEMENT
 EXECUTE FUNCTION catalog_owner_tag_counts_tags();

CREATE TABLE catalog_title_counter_changes (
 xid BIGINT NOT NULL, id BIGINT GENERATED ALWAYS AS IDENTITY,
 collection_id BIGINT, tag TEXT, d BIGINT NOT NULL, name TEXT NOT NULL DEFAULT ''
);
CREATE INDEX catalog_title_counter_changes_xid ON catalog_title_counter_changes(xid);
CREATE FUNCTION catalog_title_counter_noted() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 PERFORM set_config('ether.title_counter_changes', 'on', true);
END $$;
CREATE OR REPLACE FUNCTION catalog_franchises_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP IN ('UPDATE','DELETE') AND ` + "OLD.type='movie' AND OLD.browsable=1 AND OLD.adult=0 AND OLD.collection_id>0" + ` THEN
  INSERT INTO catalog_title_counter_changes(xid, collection_id, d) VALUES (txid_current(), OLD.collection_id, -1);
  PERFORM catalog_title_counter_noted();
 END IF;
 IF TG_OP IN ('INSERT','UPDATE') AND ` + "NEW.type='movie' AND NEW.browsable=1 AND NEW.adult=0 AND NEW.collection_id>0" + ` THEN
  INSERT INTO catalog_title_counter_changes(xid, collection_id, d, name) VALUES (txid_current(), NEW.collection_id, 1,
   COALESCE(NULLIF(NEW.collection_name,''), (SELECT name FROM catalog_collections WHERE tmdb_id=NEW.collection_id), ''));
  PERFORM catalog_title_counter_noted();
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION catalog_owner_tag_counts_title() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' THEN
  INSERT INTO catalog_title_counter_changes(xid, tag, d) SELECT txid_current(), tag, -1 FROM catalog_owner_tags WHERE key=OLD.key;
  IF FOUND THEN PERFORM catalog_title_counter_noted(); END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  INSERT INTO catalog_title_counter_changes(xid, tag, d) SELECT txid_current(), tag, 1 FROM catalog_owner_tags WHERE key=NEW.key;
  IF FOUND THEN PERFORM catalog_title_counter_noted(); END IF;
 END IF;
 RETURN NULL;
END $$;
-- After a catalog_titles statement's row triggers: apply what they noted,
-- franchises first, then tags, each in key order.
CREATE FUNCTION catalog_title_counters_apply() RETURNS trigger LANGUAGE plpgsql AS $$` + pgTitleCountersApplyStart + `
 INSERT INTO catalog_franchises(collection_id, name, member_count)
 SELECT collection_id, COALESCE((array_agg(name ORDER BY id DESC) FILTER (WHERE d>0 AND name<>''))[1], ''), SUM(d)
 FROM catalog_title_counter_changes WHERE xid=me AND collection_id IS NOT NULL
 GROUP BY collection_id HAVING SUM(d)<>0 OR bool_or(d>0 AND name<>'') ORDER BY collection_id
 ON CONFLICT(collection_id) DO UPDATE SET member_count=catalog_franchises.member_count+EXCLUDED.member_count,
  name=CASE WHEN EXCLUDED.name<>'' THEN EXCLUDED.name ELSE catalog_franchises.name END;` + pgTitleCountersApplyFinish + `
CREATE TRIGGER catalog_title_counters_apply AFTER INSERT OR DELETE
 OR UPDATE OF key, type, browsable, adult, collection_id, collection_name ON catalog_titles
 FOR EACH STATEMENT EXECUTE FUNCTION catalog_title_counters_apply();
`

const pgTitleCountersApplyStart = `
DECLARE me BIGINT;
BEGIN
 IF current_setting('ether.title_counter_changes', true) IS DISTINCT FROM 'on' THEN
  RETURN NULL;
 END IF;
 PERFORM set_config('ether.title_counter_changes', '', true);
 me := txid_current();`

const pgTitleCountersApplyFinish = `
 DELETE FROM catalog_franchises WHERE collection_id IN (
  SELECT collection_id FROM catalog_title_counter_changes WHERE xid=me AND collection_id IS NOT NULL
 ) AND member_count<=0;
 INSERT INTO catalog_owner_tag_counts(tag, n)
 SELECT tag, SUM(d) FROM catalog_title_counter_changes WHERE xid=me AND tag IS NOT NULL
 GROUP BY tag HAVING SUM(d)<>0 ORDER BY tag
 ON CONFLICT(tag) DO UPDATE SET n=catalog_owner_tag_counts.n+EXCLUDED.n;
 DELETE FROM catalog_title_counter_changes WHERE xid=me;
 RETURN NULL;
END $$;`

// INSERT and DELETE each supply one transition table. UPDATE keeps the
// two-table trigger, which nets the old and new rows before taking locks.
const pgOwnerTagCounterDelta = `
CREATE FUNCTION catalog_owner_tag_counts_delta() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM 1 FROM catalog_titles WHERE key IN (SELECT key FROM changed_tags)
 ORDER BY key FOR SHARE;
 INSERT INTO catalog_owner_tag_counts(tag, n)
 SELECT c.tag, COUNT(*) * TG_ARGV[0]::INTEGER FROM changed_tags c
 WHERE EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=c.key)
 GROUP BY c.tag ORDER BY c.tag
 ON CONFLICT(tag) DO UPDATE SET n=catalog_owner_tag_counts.n+EXCLUDED.n;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_owner_tag_counts_tag_insert AFTER INSERT ON catalog_owner_tags
 REFERENCING NEW TABLE AS changed_tags FOR EACH STATEMENT EXECUTE FUNCTION catalog_owner_tag_counts_delta('1');
CREATE OR REPLACE TRIGGER catalog_owner_tag_counts_tag_delete AFTER DELETE ON catalog_owner_tags
 REFERENCING OLD TABLE AS changed_tags FOR EACH STATEMENT EXECUTE FUNCTION catalog_owner_tag_counts_delta('-1');
`

func init() {
	store.RegisterAfter(counterKeyOrderComponent, "catalog", "catalog_space", "catalog_owner_tag_counts")
	store.Register(counterKeyOrderComponent, 1, "SELECT 1;") // SQLite has one writer at a time.
	store.RegisterDialect(counterKeyOrderComponent, 1, store.Postgres, pgCounterKeyOrder)
	store.Register(counterKeyOrderComponent, 2, "")
	store.RegisterDialect(counterKeyOrderComponent, 2, store.Postgres, pgOwnerTagCounterDelta)
	// A statement applies and removes its own changes before it ends: the
	// table holds nothing between statements.
	const changes = "catalog_title_counter_changes"
	store.RegisterLocalTable(changes)
	store.RegisterRestore(changes, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return nil, nil
	}, changes)
}

// holdCounterRows takes, in one statement and in key order, every row of a
// key-ordered count table a write is about to change, adding the ones it
// is about to create with a count of zero (PostgreSQL). ON CONFLICT DO
// UPDATE locks each row it reaches even when its WHERE skips the update.
// The statement triggers that then change these rows find them held, so a
// write that reaches them from several statements (stale rows, renames,
// then new rows, each in chunks) still takes them in one ordered pass.
func holdCounterRows(ctx context.Context, tx *sql.Tx, table, key, count, keyType string, keys any) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+key+`,`+count+`) SELECT k,0 FROM unnest(?::`+keyType+`[]) AS u(k) ORDER BY k
 ON CONFLICT(`+key+`) DO UPDATE SET `+count+`=`+table+`.`+count+` WHERE false`, keys)
	return err
}
