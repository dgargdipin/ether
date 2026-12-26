package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// catalog_space/1 installs last-credit cleanup and replaces the
	// PostgreSQL credit trigger function. Keep this change after it.
	store.Register("catalog_space", 2, `
DROP TRIGGER catalog_person_names_credit_delete;
CREATE TRIGGER catalog_person_names_credit_delete AFTER DELETE ON catalog_credits WHEN old.person_tmdb>0 BEGIN
 DELETE FROM catalog_person_names WHERE person_tmdb=old.person_tmdb AND credits<=1;
 UPDATE catalog_person_names SET credits=credits-1 WHERE person_tmdb=old.person_tmdb;
END;
DROP TRIGGER catalog_person_names_credit_rename;
CREATE TRIGGER catalog_person_names_credit_rename AFTER UPDATE OF name ON catalog_credits
 WHEN new.person_tmdb>0 AND new.name<>'' AND old.name IS NOT new.name BEGIN
 UPDATE catalog_person_names SET name=new.name WHERE person_tmdb=new.person_tmdb AND name IS NOT new.name;
END;
`)
	store.RegisterDialect("catalog_space", 2, store.Postgres, `
DROP TRIGGER catalog_person_names_credit ON catalog_credits;

CREATE FUNCTION catalog_person_names_credit_insert_batch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 -- PostgreSQL appends successfully inserted rows to the transition tuplestore
 -- as they arrive. Number that scan before grouping so the last nonempty
 -- name still wins, including when a later credit has a blank name.
 WITH arrived AS (
  SELECT person_tmdb, name, row_number() OVER () AS position
  FROM inserted_credits WHERE person_tmdb>0
 ), counted AS (
  SELECT person_tmdb, count(*) AS credits,
   COALESCE((array_agg(name ORDER BY position DESC) FILTER (WHERE name<>''))[1], '') AS name
  FROM arrived GROUP BY person_tmdb
 )
 INSERT INTO catalog_person_names(person_tmdb, name, credits)
 SELECT person_tmdb, name, credits FROM counted ORDER BY person_tmdb
 ON CONFLICT(person_tmdb) DO UPDATE SET credits=catalog_person_names.credits+EXCLUDED.credits,
  name=COALESCE(NULLIF(EXCLUDED.name,''), catalog_person_names.name);
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_person_names_credit_insert AFTER INSERT ON catalog_credits
 REFERENCING NEW TABLE AS inserted_credits FOR EACH STATEMENT
 EXECUTE FUNCTION catalog_person_names_credit_insert_batch();

CREATE OR REPLACE FUNCTION catalog_person_names_credit_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN
  UPDATE catalog_person_names SET credits=credits-1 WHERE person_tmdb=OLD.person_tmdb;
  DELETE FROM catalog_person_names WHERE person_tmdb=OLD.person_tmdb AND credits<=0;
 ELSE
  UPDATE catalog_person_names SET name=NEW.name WHERE person_tmdb=NEW.person_tmdb AND name IS DISTINCT FROM NEW.name;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_person_names_credit_delete AFTER DELETE ON catalog_credits
 FOR EACH ROW WHEN (OLD.person_tmdb>0) EXECUTE FUNCTION catalog_person_names_credit_fn();
CREATE TRIGGER catalog_person_names_credit_rename AFTER UPDATE OF name ON catalog_credits
 FOR EACH ROW WHEN (NEW.person_tmdb>0 AND NEW.name<>'' AND OLD.name IS DISTINCT FROM NEW.name)
 EXECUTE FUNCTION catalog_person_names_credit_fn();
`)
	store.Register("catalog_space", 3, "SELECT 1;") // SQLite already separates counts from names.
	store.RegisterDialect("catalog_space", 3, store.Postgres, `
CREATE OR REPLACE FUNCTION catalog_person_names_credit_insert_batch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 -- Keep the last nonempty name in transition-table arrival order.
 WITH arrived AS (
  SELECT person_tmdb, name, row_number() OVER () AS position
  FROM inserted_credits WHERE person_tmdb>0
 ), counted AS MATERIALIZED (
  SELECT person_tmdb, count(*) AS credits,
   COALESCE((array_agg(name ORDER BY position DESC) FILTER (WHERE name<>''))[1], '') AS name
  FROM arrived GROUP BY person_tmdb
 ), existing AS MATERIALIZED (
  SELECT c.person_tmdb, c.credits, c.name,
   c.name<>'' AND c.name IS DISTINCT FROM p.name AS renamed
  FROM counted c JOIN catalog_person_names p USING (person_tmdb)
  ORDER BY c.person_tmdb FOR NO KEY UPDATE OF p
 ), incremented AS (
  UPDATE catalog_person_names p SET credits=p.credits+e.credits
  FROM existing e WHERE p.person_tmdb=e.person_tmdb AND NOT e.renamed
 ), renamed AS (
  UPDATE catalog_person_names p SET credits=p.credits+e.credits, name=e.name
  FROM existing e WHERE p.person_tmdb=e.person_tmdb AND e.renamed
 )
 -- Existing people are locked and classified once, so the two updates
 -- touch disjoint rows. Only new people reach the insert. A concurrent
 -- first credit can still win that insert, so keep the upsert fallback.
 INSERT INTO catalog_person_names(person_tmdb, name, credits)
 SELECT c.person_tmdb, c.name, c.credits
 FROM counted c LEFT JOIN existing e USING (person_tmdb)
 WHERE e.person_tmdb IS NULL ORDER BY c.person_tmdb
 ON CONFLICT(person_tmdb) DO UPDATE SET credits=catalog_person_names.credits+EXCLUDED.credits,
  name=COALESCE(NULLIF(EXCLUDED.name,''), catalog_person_names.name);
 RETURN NULL;
END $$;
`)
	store.Register("catalog_space", 4, "SELECT 1;")
	store.RegisterDialect("catalog_space", 4, store.Postgres, `
CREATE OR REPLACE FUNCTION catalog_person_names_credit_insert_batch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 WITH arrived AS (
  SELECT person_tmdb, name, row_number() OVER () AS position
  FROM inserted_credits WHERE person_tmdb>0
 ), counted AS (
  SELECT person_tmdb, count(*) AS credits,
   COALESCE((array_agg(name ORDER BY position DESC) FILTER (WHERE name<>''))[1], '') AS name
  FROM arrived GROUP BY person_tmdb
 )
 -- Inserts and conflicts both take locks in person ID order. Keep existing
 -- names out of the conflict update so it only changes the credit count.
 INSERT INTO catalog_person_names(person_tmdb, name, credits)
 SELECT person_tmdb, name, credits FROM counted ORDER BY person_tmdb
 ON CONFLICT(person_tmdb) DO UPDATE SET credits=catalog_person_names.credits+EXCLUDED.credits;

 -- Those person rows are already locked. In a separate command, apply
 -- only actual renames. A data-modifying CTE cannot update a row twice.
 WITH arrived AS (
  SELECT person_tmdb, name, row_number() OVER () AS position
  FROM inserted_credits WHERE person_tmdb>0 AND name<>''
 ), names AS (
  SELECT DISTINCT ON (person_tmdb) person_tmdb, name
  FROM arrived ORDER BY person_tmdb, position DESC
 )
 UPDATE catalog_person_names p SET name=n.name
 FROM names n WHERE p.person_tmdb=n.person_tmdb AND p.name IS DISTINCT FROM n.name;
 RETURN NULL;
END $$;
`)

	store.Register("catalog_space", 5, "SELECT 1;")
	store.RegisterDialect("catalog_space", 5, store.Postgres, `
CREATE OR REPLACE FUNCTION catalog_person_names_credit_insert_batch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 WITH arrived AS (
  SELECT person_tmdb, name, row_number() OVER () AS position
  FROM inserted_credits WHERE person_tmdb>0
 ), counted AS (
  SELECT person_tmdb, count(*) AS credits,
   COALESCE((array_agg(name ORDER BY position DESC) FILTER (WHERE name COLLATE "C"<>''))[1], '') AS name
  FROM arrived GROUP BY person_tmdb
 )
 -- Acquire person locks in ID order and keep count-only writes off the name indexes.
 INSERT INTO catalog_person_names(person_tmdb, name, credits)
 SELECT person_tmdb, name, credits FROM counted ORDER BY person_tmdb
 ON CONFLICT(person_tmdb) DO UPDATE SET credits=catalog_person_names.credits+EXCLUDED.credits;

 -- The transition scan supplies arrival order. Compare names bytewise,
 -- as the Go fold and SQLite do, and apply only actual renames.
 WITH arrived AS (
  SELECT person_tmdb, name, row_number() OVER () AS position
  FROM inserted_credits WHERE person_tmdb>0 AND name COLLATE "C"<>''
 ), names AS (
  SELECT DISTINCT ON (person_tmdb) person_tmdb, name
  FROM arrived ORDER BY person_tmdb, position DESC
 )
 UPDATE catalog_person_names p SET name=n.name
 FROM names n WHERE p.person_tmdb=n.person_tmdb AND p.name COLLATE "C" IS DISTINCT FROM n.name;
 RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION catalog_person_names_credit_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN
  UPDATE catalog_person_names SET credits=credits-1 WHERE person_tmdb=OLD.person_tmdb;
  DELETE FROM catalog_person_names WHERE person_tmdb=OLD.person_tmdb AND credits<=0;
 ELSE
  UPDATE catalog_person_names SET name=NEW.name WHERE person_tmdb=NEW.person_tmdb AND name COLLATE "C" IS DISTINCT FROM NEW.name;
 END IF;
 RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS catalog_person_names_credit_rename ON catalog_credits;
CREATE TRIGGER catalog_person_names_credit_rename AFTER UPDATE OF name ON catalog_credits
 FOR EACH ROW WHEN (NEW.person_tmdb>0 AND NEW.name COLLATE "C"<>'' AND OLD.name COLLATE "C" IS DISTINCT FROM NEW.name)
 EXECUTE FUNCTION catalog_person_names_credit_fn();
`)
}
