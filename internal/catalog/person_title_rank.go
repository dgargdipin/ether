package catalog

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const personTitleRankBackfill = `INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
	SELECT DISTINCT cr.person_tmdb,t.key,t.type,t.popularity
	FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
	WHERE cr.person_tmdb>0 AND t.adult=0;`

func init() {
	// One entry per eligible (person, title), regardless of how many roles
	// the credit table records. The index serves top credits in popularity
	// order without sorting every title that credits the person.
	// The rows are filled after the server listens (personTitleRankChunk);
	// the triggers keep every title current from now on.
	store.Register("catalog", 105, `
CREATE TABLE catalog_person_title_rank (
	person_tmdb INTEGER NOT NULL,
	key INTEGER NOT NULL,
	type TEXT NOT NULL,
	popularity REAL NOT NULL,
	PRIMARY KEY (key, person_tmdb)
) WITHOUT ROWID;
`+store.BackfillPending(personTitleRankComponent)+`
CREATE INDEX catalog_person_title_rank_top ON catalog_person_title_rank(person_tmdb,popularity DESC,key,type);

CREATE TRIGGER catalog_person_title_rank_credit_insert AFTER INSERT ON catalog_credits
WHEN new.person_tmdb>0 BEGIN
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT new.person_tmdb,key,type,popularity FROM catalog_titles WHERE key=new.key AND adult=0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;
CREATE TRIGGER catalog_person_title_rank_credit_delete AFTER DELETE ON catalog_credits
WHEN old.person_tmdb>0 BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key AND person_tmdb=old.person_tmdb
		AND NOT EXISTS (SELECT 1 FROM catalog_credits WHERE key=old.key AND person_tmdb=old.person_tmdb);
END;
CREATE TRIGGER catalog_person_title_rank_credit_update AFTER UPDATE OF key,person_tmdb ON catalog_credits
WHEN old.key<>new.key OR old.person_tmdb<>new.person_tmdb BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key AND person_tmdb=old.person_tmdb
		AND NOT EXISTS (SELECT 1 FROM catalog_credits WHERE key=old.key AND person_tmdb=old.person_tmdb);
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT new.person_tmdb,key,type,popularity FROM catalog_titles WHERE key=new.key AND adult=0 AND new.person_tmdb>0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;
CREATE TRIGGER catalog_person_title_rank_title_insert AFTER INSERT ON catalog_titles
WHEN new.adult=0 BEGIN
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT person_tmdb,new.key,new.type,new.popularity FROM catalog_credits WHERE key=new.key AND person_tmdb>0
		ON CONFLICT(key,person_tmdb) DO UPDATE SET type=excluded.type,popularity=excluded.popularity;
END;
CREATE TRIGGER catalog_person_title_rank_title_delete AFTER DELETE ON catalog_titles BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key;
END;
CREATE TRIGGER catalog_person_title_rank_title_update AFTER UPDATE OF key,type,popularity,adult ON catalog_titles
WHEN old.key<>new.key OR old.type<>new.type OR old.popularity<>new.popularity OR old.adult<>new.adult BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key;
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT person_tmdb,new.key,new.type,new.popularity FROM catalog_credits WHERE key=new.key AND person_tmdb>0 AND new.adult=0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;`)
	store.RegisterDialect("catalog", 105, store.Postgres, "")
	// PostgreSQL fills its table after readiness itself (RunPostgresPersonTitleRank).
	store.RegisterBackfill(personTitleRankComponent, "catalog", 105, personTitleRankChunk, nil)
	const pgPersonRank = "catalog_person_title_rank_pg"
	store.RegisterAfter(pgPersonRank, "catalog")
	store.Register(pgPersonRank, 1, "")
	store.RegisterDialect(pgPersonRank, 1, store.Postgres, `
CREATE TABLE IF NOT EXISTS catalog_person_title_rank (
	person_tmdb BIGINT NOT NULL,
	key BIGINT NOT NULL,
	type TEXT NOT NULL,
	popularity DOUBLE PRECISION NOT NULL,
	PRIMARY KEY (key, person_tmdb)
);

CREATE INDEX IF NOT EXISTS catalog_person_title_rank_order ON catalog_person_title_rank(person_tmdb,type,popularity DESC,key);
CREATE TABLE IF NOT EXISTS catalog_person_title_rank_progress (
	id BIGINT PRIMARY KEY CHECK (id=1),
	last_key BIGINT NOT NULL DEFAULT 0,
	ready BOOLEAN NOT NULL DEFAULT FALSE
);
INSERT INTO catalog_person_title_rank_progress (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

CREATE OR REPLACE FUNCTION catalog_project_person_credit(title_key BIGINT, person_id BIGINT) RETURNS VOID
LANGUAGE plpgsql AS $$
DECLARE
	title_type TEXT;
	title_popularity DOUBLE PRECISION;
	title_adult BOOLEAN;
BEGIN
	IF person_id <= 0 THEN RETURN; END IF;
	-- Serialize credit changes with each other and with the title's projection.
	SELECT type,popularity,adult<>0 INTO title_type,title_popularity,title_adult
	FROM catalog_titles WHERE key=title_key FOR NO KEY UPDATE;
	IF FOUND AND NOT title_adult AND EXISTS (
		SELECT 1 FROM catalog_credits WHERE key=title_key AND person_tmdb=person_id
	) THEN
		INSERT INTO catalog_person_title_rank VALUES (person_id,title_key,title_type,title_popularity)
		ON CONFLICT (key,person_tmdb) DO UPDATE SET type=excluded.type,popularity=excluded.popularity;
	ELSE
		DELETE FROM catalog_person_title_rank WHERE key=title_key AND person_tmdb=person_id;
	END IF;
END;
$$;

CREATE OR REPLACE FUNCTION catalog_person_title_rank_credit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'UPDATE' THEN
		IF (OLD.key,OLD.person_tmdb) = (NEW.key,NEW.person_tmdb) THEN RETURN NULL; END IF;
	END IF;
	IF TG_OP <> 'INSERT' THEN PERFORM catalog_project_person_credit(OLD.key,OLD.person_tmdb); END IF;
	IF TG_OP <> 'DELETE' THEN PERFORM catalog_project_person_credit(NEW.key,NEW.person_tmdb); END IF;
	RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION catalog_person_title_rank_title() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'UPDATE' THEN
		IF (OLD.key,OLD.type,OLD.popularity,OLD.adult) = (NEW.key,NEW.type,NEW.popularity,NEW.adult) THEN
			RETURN NULL;
		END IF;
	END IF;
	IF TG_OP <> 'INSERT' THEN DELETE FROM catalog_person_title_rank WHERE key=OLD.key; END IF;
	IF TG_OP <> 'DELETE' THEN
		IF NEW.adult=0 THEN
			INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
			SELECT DISTINCT person_tmdb,NEW.key,NEW.type,NEW.popularity
			FROM catalog_credits WHERE key=NEW.key AND person_tmdb>0
			ON CONFLICT (key,person_tmdb) DO UPDATE SET type=excluded.type,popularity=excluded.popularity;
		END IF;
	END IF;
	RETURN NULL;
END;
$$;
CREATE OR REPLACE TRIGGER catalog_person_title_rank_title
AFTER INSERT OR DELETE OR UPDATE OF key,type,popularity,adult ON catalog_titles
FOR EACH ROW EXECUTE FUNCTION catalog_person_title_rank_title();
CREATE OR REPLACE TRIGGER catalog_person_title_rank_credit
AFTER INSERT OR DELETE OR UPDATE OF key,person_tmdb ON catalog_credits
FOR EACH ROW EXECUTE FUNCTION catalog_person_title_rank_credit();
`)
	store.RegisterAfter("catalog_person_credit_order", "catalog", pgPersonRank)
	store.Register("catalog_person_credit_order", 1, `
CREATE INDEX catalog_person_title_rank_order ON catalog_person_title_rank(person_tmdb,type,popularity DESC,key);
DROP INDEX catalog_person_title_rank_top;`)
	store.RegisterDialect("catalog_person_credit_order", 1, store.Postgres, "")
	store.RegisterLocalTable("catalog_person_title_rank")
	store.RegisterLocalTable("catalog_person_title_rank_progress")
	store.RegisterRestore("catalog_person_title_rank", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreDialect(ctx) == store.Postgres {
			return func(ctx context.Context, tx *sql.Tx) error {
				return store.RebuildPostgresRestoreTables(ctx, tx, []string{"catalog_person_title_rank"},
					`DELETE FROM catalog_person_title_rank`, personTitleRankBackfill)
			}, nil
		}
		return rebuildPersonTitleRank, nil
	}, "catalog_person_title_rank")
}

const (
	personTitleRankComponent = "catalog_person_title_rank_backfill"
	personTitleRankTitles    = 500
)

// personTitleRankChunk adds the credits of a range of titles. A title's rows
// are a function of the title and its credits, and the triggers write the
// same rows, so a row already there is current.
func personTitleRankChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var after int64
	if cursor != "" {
		var err error
		if after, err = strconv.ParseInt(cursor, 10, 64); err != nil {
			return cursor, false, err
		}
	}
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(key) FROM (SELECT key FROM catalog_titles WHERE key>? ORDER BY key LIMIT ?) page`,
		after, store.ChunkRows(ctx, personTitleRankTitles)).Scan(&last); err != nil || !last.Valid {
		return cursor, err == nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
	SELECT DISTINCT cr.person_tmdb,t.key,t.type,t.popularity
	FROM catalog_titles t JOIN catalog_credits cr ON cr.key=t.key
	WHERE t.key>? AND t.key<=? AND cr.person_tmdb>0 AND t.adult=0
	ON CONFLICT(key,person_tmdb) DO NOTHING`, after, last.Int64); err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last.Int64, 10), false, nil
}

func rebuildPersonTitleRank(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_person_title_rank`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, personTitleRankBackfill)
	return err
}

func personCreditKeysSQL(person int64, types []core.MediaType, limit int) (string, []any) {
	return personTopCreditsSQL("?", []any{person}, types, limit)
}

// personTopCreditsSQL reads person's most popular credited titles of types
// (at most limit), as rows (key, popularity). person is an SQL expression
// with personArgs bound once per type, so the same statement reads one
// bound person or, correlated, each person of a list.
func personTopCreditsSQL(person string, personArgs []any, types []core.MediaType, limit int) (string, []any) {
	var sources []string
	var args []any
	var seen []core.MediaType
	for _, typ := range types {
		if slices.Contains(seen, typ) {
			continue
		}
		seen = append(seen, typ)
		sources = append(sources, `SELECT * FROM (
			SELECT r.canonical_key AS key,r.popularity FROM catalog_search_credits r
			WHERE r.person_tmdb=`+person+` AND r.type=? AND `+searchWithoutAlias("r.canonical_key")+`
			ORDER BY r.popularity DESC,r.canonical_key LIMIT ?
		) AS typed_credits`)
		args = append(append(args, personArgs...), string(typ), limit)
	}
	// An item below the page in its own type cannot reach the merged page.
	return strings.Join(sources, " UNION ALL ") + " ORDER BY popularity DESC,key LIMIT ?", append(args, limit)
}

// RunPostgresPersonTitleRank fills the derived index after public readiness.
// Readers use the credit index until the last batch commits. The progress row
// serializes batches on shared databases and makes interrupted work resumable.
func (c *Catalog) RunPostgresPersonTitleRank(ctx context.Context) {
	if store.DialectOf(c.db) != store.Postgres {
		return
	}
	// A fill that has rows left is part of an upgrade the console counts.
	var filled func()
	defer func() {
		if filled != nil {
			filled()
		}
	}()
	for ctx.Err() == nil {
		ready, err := c.backfillPersonTitleRankBatch(ctx)
		if ready {
			c.personRankReady.Store(true)
			return
		}
		if err == nil && filled == nil {
			filled = store.TrackUpgradeWork(c.db)
		}
		delay := 25 * time.Millisecond
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			c.log.Warn("catalog: person title rank backfill", "err", err)
			delay = 30 * time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Catalog) backfillPersonTitleRankBatch(ctx context.Context) (bool, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var last int64
	var ready bool
	err = tx.QueryRowContext(ctx, `SELECT last_key,ready FROM catalog_person_title_rank_progress
		WHERE id=1 FOR UPDATE SKIP LOCKED`).Scan(&last, &ready)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ready {
		return true, nil
	}
	var end sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		WITH batch AS MATERIALIZED (
			SELECT key,type,popularity,adult FROM catalog_titles
			WHERE key>? ORDER BY key LIMIT 500 FOR NO KEY UPDATE
		), inserted AS (
			INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
			SELECT DISTINCT cr.person_tmdb,t.key,t.type,t.popularity
			FROM batch t JOIN catalog_credits cr ON cr.key=t.key
			WHERE t.adult=0 AND cr.person_tmdb>0
			ON CONFLICT (key,person_tmdb) DO NOTHING
		)
		SELECT MAX(key) FROM batch`, last).Scan(&end)
	if err != nil {
		return false, err
	}
	if end.Valid {
		_, err = tx.ExecContext(ctx, `UPDATE catalog_person_title_rank_progress SET last_key=? WHERE id=1`, end.Int64)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE catalog_person_title_rank_progress SET ready=TRUE WHERE id=1`)
	}
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return !end.Valid, nil
}
