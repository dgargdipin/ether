package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const episodeLibraryCountTable = "catalog_episode_library_total"
const episodeParentCountTable = "catalog_episode_library_parent"
const episodeLibraryPendingTable = "catalog_episode_library_pending"
const seedEpisodeParents = "INSERT INTO catalog_episode_library_parent SELECT * FROM catalog_episode_library_source"
const totalEpisodeParents = "UPDATE catalog_episode_library_total SET known=(SELECT COALESCE(SUM(known*included),0) FROM catalog_episode_library_parent) WHERE id=1"

// Store the weighted total of ordinary catalogue shows and the first
// regular episode that can prove each show's airing. The request applies
// its own release, evidence, manual-library and hidden-title corrections.
func init() {
	const component = "catalog_episode_library_count"
	store.RegisterAfter(component, "catalog")
	const schema = `
CREATE TABLE catalog_episode_library_total(id BIGINT PRIMARY KEY, known BIGINT NOT NULL);
INSERT INTO catalog_episode_library_total VALUES(1,0);
CREATE TABLE catalog_episode_library_parent(show_key BIGINT PRIMARY KEY, known BIGINT NOT NULL, first_air BIGINT, included BIGINT NOT NULL);
CREATE INDEX catalog_episode_library_parent_air ON catalog_episode_library_parent(first_air,show_key) WHERE known>0 AND included=1;
CREATE VIEW catalog_episode_library_source AS
 SELECT a.show_key,a.known,
 (SELECT e.released_ts FROM catalog_titles e WHERE e.show_key=a.show_key
  AND e.type='episode' AND e.season>0 AND e.release_known=1 AND e.adult=0
  ORDER BY e.released_ts LIMIT 1) AS first_air,
 CASE WHEN t.type='show' AND t.browsable=1 AND t.adult=0 AND t.release_known=1 THEN 1 ELSE 0 END AS included
 FROM catalog_show_episodes a LEFT JOIN catalog_titles t ON t.key=a.show_key;
`
	refresh := episodeParentRefresh
	const add = "UPDATE catalog_episode_library_total SET known=known+new.known*new.included WHERE id=1;"
	const remove = "UPDATE catalog_episode_library_total SET known=known-old.known*old.included WHERE id=1;"
	const change = "UPDATE catalog_episode_library_total SET known=known+new.known*new.included-old.known*old.included WHERE id=1;"
	const parentDelete = "DELETE FROM catalog_episode_library_parent WHERE show_key=old.show_key;"
	const fields = "type,browsable,adult,released_ts,show_key,season"
	const changed = `old.type IS DISTINCT FROM new.type OR old.browsable IS DISTINCT FROM new.browsable OR old.adult IS DISTINCT FROM new.adult
 OR (old.released_ts=0) IS DISTINCT FROM (new.released_ts=0) OR old.show_key IS DISTINCT FROM new.show_key
 OR (old.season>0) IS DISTINCT FROM (new.season>0)
 OR ((old.type='episode' OR new.type='episode') AND old.released_ts IS DISTINCT FROM new.released_ts)`
	store.Register(component, 1, schema+`
CREATE TRIGGER catalog_episode_library_total_insert AFTER INSERT ON catalog_episode_library_parent WHEN new.known*new.included<>0 BEGIN `+add+` END;
CREATE TRIGGER catalog_episode_library_total_delete AFTER DELETE ON catalog_episode_library_parent WHEN old.known*old.included<>0 BEGIN `+remove+` END;
CREATE TRIGGER catalog_episode_library_total_update AFTER UPDATE ON catalog_episode_library_parent
 WHEN old.known*old.included<>new.known*new.included BEGIN `+change+` END;
CREATE TRIGGER catalog_episode_library_weight_insert AFTER INSERT ON catalog_show_episodes BEGIN `+refresh("show_key=new.show_key")+` END;
CREATE TRIGGER catalog_episode_library_weight_update AFTER UPDATE OF known ON catalog_show_episodes BEGIN `+refresh("show_key=new.show_key")+` END;
CREATE TRIGGER catalog_episode_library_weight_delete AFTER DELETE ON catalog_show_episodes BEGIN `+parentDelete+` END;
CREATE TRIGGER catalog_episode_library_title_insert AFTER INSERT ON catalog_titles WHEN new.type IN ('episode','show')
 BEGIN `+refresh("show_key=CASE WHEN new.type='show' THEN new.key ELSE new.show_key END")+` END;
CREATE TRIGGER catalog_episode_library_title_delete AFTER DELETE ON catalog_titles WHEN old.type IN ('episode','show')
 BEGIN `+refresh("show_key=CASE WHEN old.type='show' THEN old.key ELSE old.show_key END")+` END;
CREATE TRIGGER catalog_episode_library_title_update AFTER UPDATE OF `+fields+` ON catalog_titles
 WHEN (old.type IN ('episode','show') OR new.type IN ('episode','show')) AND (`+changed+`) BEGIN `+
		refresh("show_key IN (CASE WHEN old.type='show' THEN old.key ELSE old.show_key END,CASE WHEN new.type='show' THEN new.key ELSE new.show_key END)")+` END;
`+store.BackfillPending(episodeLibraryCountBackfill))
	store.RegisterDialect(component, 1, store.Postgres, schema+store.BackfillPending(episodeLibraryCountBackfill)+`
CREATE FUNCTION catalog_episode_library_delta() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF new.known*new.included<>0 THEN `+add+` END IF;
 ELSIF TG_OP='DELETE' THEN
  IF old.known*old.included<>0 THEN `+remove+` END IF;
 ELSIF old.known*old.included<>new.known*new.included THEN `+change+` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_library_total_delta AFTER INSERT OR DELETE OR UPDATE ON catalog_episode_library_parent
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_library_delta();
CREATE FUNCTION catalog_episode_library_weight_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN `+parentDelete+` ELSE `+refresh("show_key=new.show_key")+` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_library_weight_change AFTER INSERT OR DELETE OR UPDATE OF known ON catalog_show_episodes
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_library_weight_change();
CREATE FUNCTION catalog_episode_library_title_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE old_parent BIGINT; new_parent BIGINT;
BEGIN
 IF TG_OP<>'INSERT' AND old.type IN ('episode','show') THEN
  old_parent:=CASE WHEN old.type='show' THEN old.key ELSE old.show_key END;
 END IF;
 IF TG_OP<>'DELETE' AND new.type IN ('episode','show') THEN
  new_parent:=CASE WHEN new.type='show' THEN new.key ELSE new.show_key END;
 END IF;
 IF old_parent IS NOT NULL OR new_parent IS NOT NULL THEN
  `+refresh("show_key IN (old_parent,new_parent)")+`
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_library_title_insert_delete AFTER INSERT OR DELETE ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_library_title_change();
CREATE TRIGGER catalog_episode_library_title_update AFTER UPDATE OF `+fields+` ON catalog_titles
 FOR EACH ROW WHEN (`+changed+`) EXECUTE FUNCTION catalog_episode_library_title_change();
`)
	// The summary reads every series, so it is filled after the server
	// listens; until then the count sums catalog_show_episodes directly.
	store.RegisterBackfill(episodeLibraryCountBackfill, component, 1, episodeLibraryCountChunk(false), episodeLibraryCountChunk(true))
	// Version 2 (#1729): every catalogue writer that changed a series'
	// weight updated the one total row from a row trigger and held it to
	// commit. A season backfill holds it from its first episode, then
	// waits on the people of its later episodes, which a sync writer holds
	// while it waits on the total: deadlocks. Writers now append their
	// change (catalog_episode_library_pending); the fold adds it to the
	// total after they commit (foldEpisodeLibraryTotal), and readers add
	// what is queued (episodeLibraryTotalSQL).
	store.Register(component, 2, "SELECT 1;")
	store.RegisterDialect(component, 2, store.Postgres, `
CREATE TABLE catalog_episode_library_pending(known BIGINT NOT NULL);
CREATE OR REPLACE FUNCTION catalog_episode_library_delta() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE change BIGINT := 0;
BEGIN
 IF TG_OP<>'INSERT' THEN change:=change-old.known*old.included; END IF;
 IF TG_OP<>'DELETE' THEN change:=change+new.known*new.included; END IF;
 IF change<>0 THEN
  INSERT INTO catalog_episode_library_pending(known) VALUES(change);
  PERFORM catalog_queue_commit(current_schema());
 END IF;
 RETURN NULL;
END $$;
CREATE FUNCTION catalog_fold_episode_library(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql AS $$
DECLARE claimed tid[]; change BIGINT;
BEGIN
 SELECT ARRAY(SELECT ctid FROM catalog_episode_library_pending LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed;
 IF cardinality(claimed)=0 THEN
  RETURN 0;
 END IF;
 WITH taken AS (DELETE FROM catalog_episode_library_pending WHERE ctid=ANY(claimed) RETURNING known)
 SELECT COALESCE(SUM(known),0) INTO change FROM taken;
 IF change<>0 THEN
  UPDATE catalog_episode_library_total SET known=known+change WHERE id=1;
 END IF;
 RETURN cardinality(claimed);
END $$;
`)
	store.RegisterAfterVersion(component, 2, "catalog_browse_invalidation", 3)
	// The aired tally replaces the first_air correction on both engines.
	// Record the drop under the owning component so older index repair
	// code can see that this component's index set has changed.
	store.RegisterPostgresIndexDrop(component, 3, "catalog_episode_library_parent_air")
	store.RegisterDialect(component, 3, store.SQLite, "DROP INDEX IF EXISTS catalog_episode_library_parent_air;")
	store.RegisterLocalTable(episodeLibraryCountTable)
	store.RegisterLocalTable(episodeParentCountTable)
	// The queue is not state: the restore recounts the total from the
	// parents and empties it.
	store.RegisterLocalTable(episodeLibraryPendingTable)
	store.RegisterRestore(episodeLibraryPendingTable, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return nil, nil
	}, episodeLibraryPendingTable)
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return store.RebuildPostgresRestoreTables(ctx, tx, []string{episodeParentCountTable},
					"TRUNCATE catalog_episode_library_parent", seedEpisodeParents,
					"DELETE FROM "+episodeLibraryPendingTable, totalEpisodeParents)
			}
			return rebuildEpisodeLibraryCount(ctx, tx)
		}, nil
	}, episodeLibraryCountTable, episodeParentCountTable)
}

const episodeLibraryCountBackfill = "catalog_episode_library_count_backfill"

// episodeLibraryCountRows is the most series one chunk summarizes.
const episodeLibraryCountRows = 2000

func episodeLibraryCountChunk(pg bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "catalog_show_episodes", "a", "show_key", cursor, episodeLibraryCountRows)
		if err != nil {
			return "", false, err
		}
		if pg {
			// Every parent row a trigger wrote is current: a change to a
			// series refreshes its parent after the change. A chunk only
			// adds the parents its range is missing (DO NOTHING), so a
			// trigger's row always wins. The one change it could miss is a
			// series' weight row deleted between this chunk's read and its
			// insert, which would leave a parent behind; holding the range's
			// weight rows makes such a delete wait for the chunk, and
			// nothing else.
			if _, err := tx.ExecContext(ctx, "SELECT 1 FROM catalog_show_episodes a WHERE "+r.Where+
				" ORDER BY a.show_key FOR SHARE", r.Args...); err != nil {
				return "", false, err
			}
		}
		// Each new parent reaches the total through the parent triggers: on
		// PostgreSQL the delta queue and its fold (version 2).
		_, err = tx.ExecContext(ctx, `INSERT INTO catalog_episode_library_parent SELECT show_key,known,first_air,included
 FROM catalog_episode_library_source a WHERE `+r.Where+`
 ON CONFLICT(show_key) DO NOTHING`, r.Args...)
		if err != nil {
			return "", false, err
		}
		return r.Next, r.Last, nil
	}
}

// episodeParentRefresh rewrites the parent summary rows of the series
// condition selects from catalog_episode_library_source, changing only those
// that differ.
func episodeParentRefresh(condition string) string {
	return `INSERT INTO catalog_episode_library_parent SELECT show_key,known,first_air,included
 FROM catalog_episode_library_source WHERE ` + condition + `
 ON CONFLICT(show_key) DO UPDATE SET known=excluded.known, first_air=excluded.first_air, included=excluded.included
 WHERE catalog_episode_library_parent.known IS DISTINCT FROM excluded.known
 OR catalog_episode_library_parent.first_air IS DISTINCT FROM excluded.first_air
 OR catalog_episode_library_parent.included IS DISTINCT FROM excluded.included;`
}

func rebuildEpisodeLibraryCount(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_episode_library_parent"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE catalog_episode_library_total SET known=0 WHERE id=1"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, seedEpisodeParents)
	return err
}

// episodeLibraryKnown uses the published total for the plain parent filter.
// Series that could disagree with the tally are read by release date,
// airing instant, explicit keys or the viewer's hidden-set index.
func (c *Catalog) episodeLibraryKnown(ctx context.Context, show core.Filter, where string, args []any) (string, []any, bool) {
	if ready, err := store.Applied(ctx, c.db, episodeLibraryCountBackfill, 1); err != nil || !ready {
		return "", nil, false
	}
	shapeFilter := show
	shapeFilter.GateShowAired = false
	shapeFilter.StepAsideProtocol, shapeFilter.StepAsideRevision = "", 0
	shape, ok := c.tallyShape(shapeFilter)
	if !ok || shape.ranked || shape.genre != "" || shape.country != "" || shape.studioNames != "" ||
		shape.years || shape.yearSet != nil || shape.first != nil {
		return "", nil, false
	}
	unsettled, unsettledArgs := c.tallyUnsettled(shape, show)
	if show.StepAsideProtocol != "" {
		unsettled += ` UNION ALL SELECT key FROM media_server_hidden WHERE protocol=? AND key>? AND key<?`
		unsettledArgs = append(unsettledArgs, show.StepAsideProtocol, showKeyStart, showKeyEnd)
	}
	total := episodeLibraryTotalSQL(store.DialectOf(c.db))
	included := "a.included"
	if show.GateShowAired && show.ShowGateCutoff != 0 {
		if ready, err := store.Applied(ctx, c.db, showAiredComponent, showAiredVersion); err != nil || !ready {
			return "", nil, false
		}
		// The "has aired" gate is catalog_show_aired's instant, as for the
		// series themselves (tallyUnsettled): the series it re-checks are
		// the same, and once every unaired series is marked their episodes
		// come off the total (tally_unaired.go), so a marked series counts
		// none from it.
		aired := shape
		aired.airedShows = true
		aired.unaired = shape.staged && c.tallyUnairedReady(ctx)
		arms, armArgs := c.airedArms(aired, show)
		unsettled += ` UNION ALL ` + strings.Join(arms, ` UNION ALL `)
		unsettledArgs = append(unsettledArgs, armArgs...)
		if aired.unaired {
			total = `(` + total + ` - (SELECT CAST(COALESCE(SUM(n),0) AS BIGINT) FROM (SELECT n FROM catalog_browse_tally WHERE type='` + episodeUnairedType + `'
			UNION ALL SELECT d FROM catalog_browse_tally_delta WHERE type='` + episodeUnairedType + `') unaired))`
			included = `a.included*(1-(CASE WHEN EXISTS (SELECT 1 FROM catalog_tally_unaired tu WHERE tu.key=a.show_key) THEN 1 ELSE 0 END))`
		}
	}
	if c.playbackPins.Load() != nil {
		pins := c.pinSnapshot(ctx)
		if len(pins.keys) > 0 {
			unsettled += " UNION ALL SELECT key FROM catalog_titles WHERE key IN (" + joinInts(pins.keys) + ")"
		}
		if len(pins.shows) > 0 {
			unsettled += " UNION ALL SELECT key FROM catalog_titles WHERE key IN (" + joinInts(pins.shows) + ")"
		}
	}
	// Start from the exceptions and look up both rows by primary key.
	// Driving from the parent summary would still visit every admitted show.
	parentLookup := " CROSS JOIN catalog_episode_library_parent a ON a.show_key=u.key"
	if store.DialectOf(c.db) == store.Postgres {
		parentLookup = " CROSS JOIN LATERAL (SELECT * FROM catalog_episode_library_parent WHERE show_key=u.key LIMIT 1) a"
	}
	query := `SELECT ` + total + ` + COALESCE((
		SELECT SUM((CASE WHEN ` + where + ` THEN 1 ELSE 0 END - ` + included + `) * a.known)
		FROM (SELECT DISTINCT key FROM (` + unsettled + `) candidates) u` + parentLookup + c.episodeCountShowJoin("a") + `
	),0)`
	return query, append(append([]any{}, args...), unsettledArgs...), true
}

// episodeLibraryTotalSQL reads the episode total. On PostgreSQL it adds
// the changes committed writers queued, in the same statement and so the
// same snapshot: the fold moving them never changes what readers see.
func episodeLibraryTotalSQL(dialect store.Dialect) string {
	if dialect == store.Postgres {
		return `(SELECT known + (SELECT CAST(COALESCE(SUM(known),0) AS BIGINT) FROM catalog_episode_library_pending)
			FROM catalog_episode_library_total WHERE id=1)`
	}
	return "(SELECT known FROM catalog_episode_library_total WHERE id=1)"
}

// episodeLibraryFoldBatch bounds the queued changes one fold moves.
const episodeLibraryFoldBatch = 4096

// foldEpisodeLibraryTotal adds queued episode total changes to the total.
func foldEpisodeLibraryTotal(ctx context.Context, db *sql.DB) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT catalog_fold_episode_library(?)`, episodeLibraryFoldBatch).Scan(&n)
	return n, err
}
