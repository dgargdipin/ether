package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// On PostgreSQL the read path subtracts only upcoming episodes from these
// totals. An indexed first release supplies the missing season premiere.
const fillSeasonEpisodeCounts = `
INSERT INTO catalog_season_episode_counts(show_key,season,total,known)
SELECT show_key,season,COUNT(*),COUNT(*) FILTER (WHERE adult=0 AND release_known=1)
FROM catalog_titles WHERE type='episode' AND adult IS NOT NULL AND show_key<>0
GROUP BY show_key,season;`

func init() {
	store.Register("catalog_aired_counts", 2, "SELECT 1;")
	store.RegisterDialect("catalog_aired_counts", 2, store.Postgres, `
CREATE TABLE catalog_season_episode_counts(
	show_key BIGINT NOT NULL,
	season BIGINT NOT NULL,
	total BIGINT NOT NULL,
	known BIGINT NOT NULL,
	PRIMARY KEY(show_key,season)
);
`+fillSeasonEpisodeCounts+`
CREATE FUNCTION catalog_update_season_episode_counts() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
	old_episode boolean := false;
	new_episode boolean := false;
	old_known integer := 0;
	new_known integer := 0;
BEGIN
	IF TG_OP <> 'INSERT' THEN
		old_episode := OLD.type='episode' AND OLD.adult IS NOT NULL AND OLD.show_key<>0;
		old_known := CASE WHEN OLD.adult=0 AND OLD.release_known=1 THEN 1 ELSE 0 END;
	END IF;
	IF TG_OP <> 'DELETE' THEN
		new_episode := NEW.type='episode' AND NEW.adult IS NOT NULL AND NEW.show_key<>0;
		new_known := CASE WHEN NEW.adult=0 AND NEW.release_known=1 THEN 1 ELSE 0 END;
	END IF;
	IF old_episode AND new_episode AND OLD.show_key=NEW.show_key AND OLD.season=NEW.season THEN
		IF old_known<>new_known THEN
			UPDATE catalog_season_episode_counts SET known=known+new_known-old_known
				WHERE show_key=NEW.show_key AND season=NEW.season;
		END IF;
		RETURN NULL;
	END IF;
	IF old_episode THEN
		UPDATE catalog_season_episode_counts SET total=total-1,known=known-old_known
			WHERE show_key=OLD.show_key AND season=OLD.season;
	END IF;
	IF new_episode THEN
		INSERT INTO catalog_season_episode_counts(show_key,season,total,known)
			VALUES (NEW.show_key,NEW.season,1,new_known)
		ON CONFLICT(show_key,season) DO UPDATE SET
			total=catalog_season_episode_counts.total+1,known=catalog_season_episode_counts.known+EXCLUDED.known;
	END IF;
	RETURN NULL;
END $$;
CREATE TRIGGER catalog_update_season_episode_counts
	AFTER INSERT OR DELETE OR UPDATE OF type,show_key,season,adult,released_ts ON catalog_titles
	FOR EACH ROW EXECUTE FUNCTION catalog_update_season_episode_counts();
`)
	// PostgreSQL rebuilds these totals from the copied catalogue rows.
	store.RegisterLocalTable("catalog_season_episode_counts")
	store.RegisterRestore("catalog_season_episode_counts", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreDialect(ctx) != store.Postgres {
			return nil, nil
		}
		return rebuildSeasonEpisodeCounts, nil
	}, "catalog_season_episode_counts")
}

func rebuildSeasonEpisodeCounts(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "TRUNCATE catalog_season_episode_counts;"+fillSeasonEpisodeCounts)
	return err
}

// RebuildSeasonEpisodeCounts refreshes the derived PostgreSQL counts after
// offline bulk loaders have written episodes with the triggers disabled.
func RebuildSeasonEpisodeCounts(ctx context.Context, db *sql.DB) error {
	if store.DialectOf(db) != store.Postgres {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := rebuildSeasonEpisodeCounts(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}
