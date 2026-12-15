package plexwatch

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Restore the sequence with its cursors. Older dumps use the seed clock
	// and legacy cursor, so their watch rows must not replay export triggers.
	store.RegisterRestore("plexwatch_pms", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, "plexwatch_pms") >= 9 {
			return nil, nil
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE plexwatch_pms_sent SET offset_ms=-1`)
			return err
		}, nil
	}, "plexwatch_pms_export_clock")
	store.Register("plexwatch_pms", 9, `
ALTER TABLE plexwatch_pms_sent ADD COLUMN local_seq BIGINT NOT NULL DEFAULT 0;
UPDATE plexwatch_pms_sent SET offset_ms=-1;
`)
	store.RegisterAfter("plexwatch_pms", "state_plexwatch")
	const schema = `
ALTER TABLE state_watch ADD COLUMN pms_export_seq BIGINT NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN out_seq BIGINT NOT NULL DEFAULT 0;
CREATE TABLE plexwatch_pms_export_clock (
  id INTEGER PRIMARY KEY,
  seq BIGINT NOT NULL
);
INSERT INTO plexwatch_pms_export_clock(id,seq) VALUES(1,0);
CREATE INDEX state_watch_pms_export ON state_watch(user_id,pms_export_seq) WHERE pms_export_seq>0;
CREATE INDEX state_watch_pms_legacy ON state_watch(user_id,updated_at,rating_key) WHERE pms_export_seq=0;
`
	kind := store.RatingKeyKindSQL("NEW.rating_key") + " IN (1,4)"
	changed := `OLD.user_id<>NEW.user_id OR OLD.view_count<>NEW.view_count OR OLD.view_offset_ns<>NEW.view_offset_ns
		OR OLD.watch_at<>NEW.watch_at OR OLD.last_viewed_at<>NEW.last_viewed_at`
	// The clock and row advance in the same transaction. Updating the clock
	// serializes allocation through commit, so a pass cannot skip an earlier
	// uncommitted sequence while observing a later one.
	const sqliteAdvance = `
	UPDATE plexwatch_pms_export_clock SET seq=seq+1 WHERE id=1;
	UPDATE state_watch SET pms_export_seq=(SELECT seq FROM plexwatch_pms_export_clock WHERE id=1)
		WHERE user_id=NEW.user_id AND rating_key=NEW.rating_key;
`
	store.Register("plexwatch_pms", 8, schema+`
CREATE TRIGGER state_watch_pms_export_insert AFTER INSERT ON state_watch WHEN `+kind+`
BEGIN `+sqliteAdvance+` END;
CREATE TRIGGER state_watch_pms_export_update AFTER UPDATE OF user_id,view_count,view_offset_ns,watch_at,last_viewed_at
	ON state_watch WHEN `+kind+` AND (`+changed+`)
BEGIN `+sqliteAdvance+` END;
`)
	store.RegisterDialect("plexwatch_pms", 8, store.Postgres, schema+`
CREATE FUNCTION state_watch_pms_export_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF `+kind+` THEN
		IF TG_OP='INSERT' THEN
			UPDATE plexwatch_pms_export_clock SET seq=seq+1 WHERE id=1 RETURNING seq INTO NEW.pms_export_seq;
		ELSIF `+changed+` THEN
			UPDATE plexwatch_pms_export_clock SET seq=seq+1 WHERE id=1 RETURNING seq INTO NEW.pms_export_seq;
		END IF;
	END IF;
	RETURN NEW;
END; $$;
CREATE TRIGGER state_watch_pms_export_change
	BEFORE INSERT OR UPDATE OF user_id,view_count,view_offset_ns,watch_at,last_viewed_at
	ON state_watch FOR EACH ROW EXECUTE FUNCTION state_watch_pms_export_change();
`)
}
