package catalog

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The title change journal: one row per movie or show whose facts changed,
// stamped with the position of its latest change, so a consumer that has
// applied every change up to a position can read just the titles changed
// since (TitleChangesSince) instead of the catalogue.
//
// Triggers on the title and its fact tables (genres, countries, studios,
// keywords, credits, alternative titles, owner tags) note a title while at
// least one consumer is registered; with none, nothing is written. A
// consumer records the position it has applied (AdvanceTitleChanges), and
// that write prunes every row below the lowest applied position. Nothing
// prunes on a timer.
//
// Positions name the first change a consumer has not applied, so a
// consumer at p reads the changes numbered p and later.
//   - SQLite has one writer at a time, so each note takes the next number
//     (seq), and a position is one past the highest number seen. The
//     highest row is never pruned, so numbers never go back.
//   - PostgreSQL writers commit out of order, so a note records its
//     transaction id, and a position is the xmin of a snapshot: every
//     transaction still running then, or begun later, has an id at or past
//     it. A reader takes every committed change at or past its position and
//     moves to its own xmin, so a change committed past that is read again
//     next time (applying it twice changes nothing).
//
// The journal is local to the database: a dump never carries it, and after
// a restore or a move every consumer starts again from a full read (no
// consumer is registered, so TitleChangesCovered is false).
const (
	titleChangesComponent = "catalog_title_changes"
	titleChangesTable     = "catalog_title_changes"
	titleChangeConsumers  = "catalog_title_change_consumers"
)

// titleChangeColumns are the title columns a rule, a sort or a card of a
// collection can read: a change to any other column (when a title was
// fetched, say) is not noted.
var titleChangeColumns = []string{
	"key", "type", "browsable", "adult", "title", "original_title", "english_title", "sort_title",
	"year", "released_ts", "primary_released_ts", "release_known", "added_at", "show_added_ts", "last_air_ts",
	"runtime_sec", "status", "language", "content_rating", "content_rating_rank", "enforcement_rating",
	"rating", "vote_count", "popularity", "collection_id", "detail",
}

// titleChangeFacts are the fact tables keyed by title whose rows a rule can
// read.
var titleChangeFacts = []string{
	"catalog_genres", "catalog_countries", "catalog_studios", "catalog_keywords", "catalog_credits",
	"catalog_alt_titles", "catalog_owner_tags",
}

// titleKeyBound is the first key past the show range: fact rows of seasons,
// episodes and other kinds are not noted.
const titleKeyBound = "3000000000000000"

func titleChangedSQL() string {
	parts := make([]string, len(titleChangeColumns))
	for i, c := range titleChangeColumns {
		parts[i] = "OLD." + c + " IS NOT NEW." + c
	}
	return strings.Join(parts, " OR ")
}

func pgTitleChangedSQL() string {
	parts := make([]string, len(titleChangeColumns))
	for i, c := range titleChangeColumns {
		parts[i] = "OLD." + c + " IS DISTINCT FROM NEW." + c
	}
	return strings.Join(parts, " OR ")
}

func sqliteNoteTitle(key string) string {
	return `INSERT INTO ` + titleChangesTable + `(key,seq) SELECT ` + key + `,COALESCE((SELECT MAX(seq) FROM ` + titleChangesTable + `),0)+1
 WHERE EXISTS(SELECT 1 FROM ` + titleChangeConsumers + `)
 ON CONFLICT(key) DO UPDATE SET seq=excluded.seq;`
}

func sqliteTitleChangesSchema() string {
	var b strings.Builder
	b.WriteString(`CREATE TABLE ` + titleChangesTable + `(key INTEGER PRIMARY KEY, seq INTEGER NOT NULL);
CREATE INDEX catalog_title_changes_seq ON ` + titleChangesTable + `(seq);
CREATE TABLE ` + titleChangeConsumers + `(name TEXT PRIMARY KEY, pos INTEGER NOT NULL, epoch INTEGER NOT NULL);
CREATE TRIGGER catalog_title_changes_insert AFTER INSERT ON catalog_titles WHEN NEW.type IN ('movie','show') BEGIN ` + sqliteNoteTitle("NEW.key") + ` END;
CREATE TRIGGER catalog_title_changes_delete AFTER DELETE ON catalog_titles WHEN OLD.type IN ('movie','show') BEGIN ` + sqliteNoteTitle("OLD.key") + ` END;
CREATE TRIGGER catalog_title_changes_update AFTER UPDATE OF ` + strings.Join(titleChangeColumns, ",") + ` ON catalog_titles
 WHEN (OLD.type IN ('movie','show') OR NEW.type IN ('movie','show')) AND (` + titleChangedSQL() + `) BEGIN
 ` + sqliteNoteTitle("OLD.key") + `
 ` + sqliteNoteTitle("NEW.key") + `
END;
`)
	for _, table := range titleChangeFacts {
		name := strings.TrimPrefix(table, "catalog_")
		b.WriteString(`CREATE TRIGGER catalog_title_changes_` + name + `_insert AFTER INSERT ON ` + table + ` WHEN NEW.key<` + titleKeyBound + ` BEGIN ` + sqliteNoteTitle("NEW.key") + ` END;
CREATE TRIGGER catalog_title_changes_` + name + `_delete AFTER DELETE ON ` + table + ` WHEN OLD.key<` + titleKeyBound + ` BEGIN ` + sqliteNoteTitle("OLD.key") + ` END;
CREATE TRIGGER catalog_title_changes_` + name + `_update AFTER UPDATE ON ` + table + ` WHEN OLD.key<` + titleKeyBound + ` OR NEW.key<` + titleKeyBound + ` BEGIN
 ` + sqliteNoteTitle("OLD.key") + `
 ` + sqliteNoteTitle("NEW.key") + `
END;
`)
	}
	return b.String()
}

func pgTitleChangesSchema() string {
	var b strings.Builder
	b.WriteString(`CREATE TABLE ` + titleChangesTable + `(key BIGINT PRIMARY KEY, seq BIGINT NOT NULL);
CREATE INDEX catalog_title_changes_seq ON ` + titleChangesTable + `(seq);
CREATE TABLE ` + titleChangeConsumers + `(name TEXT PRIMARY KEY, pos BIGINT NOT NULL, epoch BIGINT NOT NULL);
CREATE FUNCTION catalog_title_note(k BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 IF k<` + titleKeyBound + ` AND EXISTS (SELECT 1 FROM ` + titleChangeConsumers + `) THEN
  INSERT INTO ` + titleChangesTable + `(key,seq) VALUES (k, txid_current())
  ON CONFLICT(key) DO UPDATE SET seq=EXCLUDED.seq WHERE ` + titleChangesTable + `.seq<>EXCLUDED.seq;
 END IF;
END $$;
CREATE FUNCTION catalog_title_changes_row() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' THEN PERFORM catalog_title_note(OLD.key); END IF;
 IF TG_OP<>'DELETE' AND (TG_OP='INSERT' OR NEW.key<>OLD.key) THEN PERFORM catalog_title_note(NEW.key); END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_title_changes_insert AFTER INSERT ON catalog_titles FOR EACH ROW
 WHEN (NEW.type IN ('movie','show')) EXECUTE FUNCTION catalog_title_changes_row();
CREATE TRIGGER catalog_title_changes_delete AFTER DELETE ON catalog_titles FOR EACH ROW
 WHEN (OLD.type IN ('movie','show')) EXECUTE FUNCTION catalog_title_changes_row();
CREATE TRIGGER catalog_title_changes_update AFTER UPDATE ON catalog_titles FOR EACH ROW
 WHEN ((OLD.type IN ('movie','show') OR NEW.type IN ('movie','show')) AND (` + pgTitleChangedSQL() + `))
 EXECUTE FUNCTION catalog_title_changes_row();
`)
	for _, table := range titleChangeFacts {
		name := strings.TrimPrefix(table, "catalog_")
		b.WriteString(`CREATE TRIGGER catalog_title_changes_` + name + ` AFTER INSERT OR UPDATE OR DELETE ON ` + table + ` FOR EACH ROW
 EXECUTE FUNCTION catalog_title_changes_row();
`)
	}
	return b.String()
}

func init() {
	store.RegisterAfter(titleChangesComponent, "catalog")
	store.Register(titleChangesComponent, 1, sqliteTitleChangesSchema())
	store.RegisterDialect(titleChangesComponent, 1, store.Postgres, pgTitleChangesSchema())
	for _, table := range []string{titleChangesTable, titleChangeConsumers} {
		store.RegisterLocalTable(table)
	}
	store.RegisterRestore(titleChangesComponent, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return nil, nil
	}, titleChangesTable, titleChangeConsumers)
}

// TitleChangePosition is the journal position a consumer records before it
// reads the catalogue in full: every change after it is read by
// TitleChangesSince(position).
func (m *Mirror) TitleChangePosition(ctx context.Context) (int64, error) {
	return titleChangePosition(ctx, m.db)
}

func titleChangePosition(ctx context.Context, db *sql.DB) (int64, error) {
	query := `SELECT COALESCE(MAX(seq),0)+1 FROM ` + titleChangesTable
	if store.DialectOf(db) == store.Postgres {
		query = `SELECT pg_snapshot_xmin(pg_current_snapshot())::text::bigint`
	}
	var pos int64
	err := db.QueryRowContext(ctx, query).Scan(&pos)
	return pos, err
}

// RegisterTitleChanges registers consumer name, so the journal records
// changes from then on, and returns its registration's epoch. A consumer
// already registered keeps its epoch. Positions are comparable only within
// one epoch: a restore or a move drops the registration (the journal is
// local), and a position stored before it names no change of the new one.
//
// The registration is seen by every write that starts after it commits.
// On PostgreSQL a write already running could still miss it, so the
// registration first waits for the writers of the noted tables to end
// (a SHARE lock, bounded by lock_timeout; a failure leaves the consumer
// unregistered and the caller reads in full).
func (m *Mirror) RegisterTitleChanges(ctx context.Context, name string) (int64, error) {
	if epoch, err := m.titleChangeEpoch(ctx, name); err != nil || epoch != 0 {
		return epoch, err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if store.DialectOf(m.db) == store.Postgres {
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='2s'`); err != nil {
			return 0, err
		}
		tables := append([]string{"catalog_titles"}, titleChangeFacts...)
		if _, err := tx.ExecContext(ctx, `LOCK TABLE `+strings.Join(tables, ",")+` IN SHARE MODE`); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+titleChangeConsumers+`(name,pos,epoch) VALUES(?,0,?) ON CONFLICT(name) DO NOTHING`,
		name, rand.Int64N(1<<62)+1); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return m.titleChangeEpoch(ctx, name)
}

func (m *Mirror) titleChangeEpoch(ctx context.Context, name string) (int64, error) {
	var epoch int64
	err := m.db.QueryRowContext(ctx, `SELECT epoch FROM `+titleChangeConsumers+` WHERE name=?`, name).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return epoch, err
}

// TitleChangesCovered reports whether the journal holds every change since
// pos, read in epoch, for consumer name: it is registered in that epoch and
// has pruned nothing past pos.
func (m *Mirror) TitleChangesCovered(ctx context.Context, name string, epoch, pos int64) (bool, error) {
	var at int64
	err := m.db.QueryRowContext(ctx, `SELECT pos FROM `+titleChangeConsumers+` WHERE name=? AND epoch=?`, name, epoch).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && at <= pos, err
}

// TitleChangesSince reads the titles changed after pos, at most limit, and
// the position they bring a consumer to. More than limit changes report
// overflow and no keys: reading the catalogue is then the cheaper way.
func (m *Mirror) TitleChangesSince(ctx context.Context, pos int64, limit int) (keys []core.RatingKey, next int64, overflow bool, err error) {
	var rows *sql.Rows
	if store.DialectOf(m.db) == store.Postgres {
		// Every committed change since pos is read. The next position is
		// this read's xmin: a transaction still running is read on the
		// next pass, and so, again, are the ones that committed after it.
		rows, err = m.db.QueryContext(ctx, `WITH h AS (SELECT pg_snapshot_xmin(pg_current_snapshot())::text::bigint AS hi)
SELECT c.key,h.hi FROM h LEFT JOIN (SELECT key FROM `+titleChangesTable+` WHERE seq>=? LIMIT ?) c ON true`, pos, limit+1)
	} else {
		rows, err = m.db.QueryContext(ctx, `SELECT key,seq+1 FROM `+titleChangesTable+` WHERE seq>=? ORDER BY seq LIMIT ?`, pos, limit+1)
	}
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	next = pos
	for rows.Next() {
		var key sql.NullInt64
		var at int64
		if err := rows.Scan(&key, &at); err != nil {
			return nil, 0, false, err
		}
		if key.Valid {
			keys = append(keys, core.RatingKey(key.Int64))
		}
		next = max(next, at)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	if len(keys) > limit {
		return nil, 0, true, nil
	}
	return keys, next, false, nil
}

// AdvanceTitleChanges records that consumer name has applied every change
// before pos, and prunes the changes every consumer has applied.
func (m *Mirror) AdvanceTitleChanges(ctx context.Context, name string, pos int64) error {
	if _, err := m.db.ExecContext(ctx, `UPDATE `+titleChangeConsumers+` SET pos=? WHERE name=? AND pos<?`, pos, name, pos); err != nil {
		return err
	}
	prune := `DELETE FROM ` + titleChangesTable + ` WHERE seq<(SELECT MIN(pos) FROM ` + titleChangeConsumers + `)`
	if store.DialectOf(m.db) != store.Postgres {
		// SQLite numbers a change one past the highest, which stays.
		prune += ` AND seq<(SELECT MAX(seq) FROM ` + titleChangesTable + `)`
	}
	_, err := m.db.ExecContext(ctx, prune)
	return err
}

// DatedField names the dates DatedBetween reads.
type DatedField int

const (
	// DatedReleased is a movie's or show's release (first air) date.
	DatedReleased DatedField = iota
	// DatedCatalogAdded is when a title entered the catalogue.
	DatedCatalogAdded
	// DatedDisplayAdded is the owner's date added: a movie's release, a
	// show's latest aired episode, then its first air date. A show is read
	// when any of its episodes aired in the range, which includes every
	// show whose latest aired episode did.
	DatedDisplayAdded
)

// DatedBetween reads the browsable movies and shows whose field falls in
// [lo, hi], at most limit; more report overflow. A consumer that applied
// every change up to a time reads with it the titles whose standing
// against a moving date (now, or a window relative to now) can have changed
// since, through the date indexes: the rows read grow with the releases in
// the range, not with the catalogue.
func (m *Mirror) DatedBetween(ctx context.Context, field DatedField, lo, hi int64, limit int) (keys []core.RatingKey, overflow bool, err error) {
	if hi < lo {
		return nil, false, nil
	}
	column := "t.released_ts"
	if field == DatedCatalogAdded {
		column = "t.added_at"
	}
	query := `SELECT t.key FROM catalog_titles t WHERE ` + mirrorBrowsableWhere + ` AND ` + column + `>=? AND ` + column + `<=?`
	args := []any{lo, hi}
	if field == DatedDisplayAdded {
		query = `SELECT key FROM (` + query + ` UNION SELECT DISTINCT e.show_key FROM catalog_titles e
 WHERE e.type='episode' AND e.release_known=1 AND e.released_ts>=? AND e.released_ts<=?) dated`
		args = append(args, lo, hi)
	}
	rows, err := m.db.QueryContext(ctx, query+` LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, false, err
		}
		keys = append(keys, core.RatingKey(k))
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(keys) > limit {
		return nil, true, nil
	}
	return keys, false, nil
}
