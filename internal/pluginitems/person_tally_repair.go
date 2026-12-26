package pluginitems

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 29, `
ALTER TABLE plugin_kinds ADD COLUMN person_tally_ready INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plugin_kinds ADD COLUMN person_tally_level TEXT NOT NULL DEFAULT '';
ALTER TABLE plugin_kinds ADD COLUMN person_tally_field TEXT NOT NULL DEFAULT '';
ALTER TABLE plugin_kinds ADD COLUMN person_tally_id BIGINT NOT NULL DEFAULT 0;
`)
}

var errPersonTalliesChanged = errors.New("person tally changed during repair")

// requirePersonTallies starts repair only on access to data that uses these
// tallies. Readers see the existing rebuild-pending error until the entire
// library has been corrected.
func (s *Service) requirePersonTallies(ctx context.Context, libraryID core.LibraryID) error {
	var ready int
	err := s.catalogueReader(ctx).QueryRowContext(ctx, `
SELECT person_tally_ready FROM plugin_kinds WHERE library_id=? LIMIT 1`, int64(libraryID)).Scan(&ready)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || ready != 0 {
		return err
	}

	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	if s.bgCtx.Err() != nil || s.personRepairs[libraryID] != nil {
		return ErrKindRebuildPending
	}
	if s.personRepairs == nil {
		s.personRepairs = make(map[core.LibraryID]*syncWorker)
	}
	workCtx, cancel := context.WithCancel(s.bgCtx)
	w := &syncWorker{cancel: cancel, done: make(chan struct{})}
	s.personRepairs[libraryID] = w
	go func() {
		defer close(w.done)
		defer cancel()
		defer func() {
			s.workersMu.Lock()
			delete(s.personRepairs, libraryID)
			s.workersMu.Unlock()
		}()
		// Reserve at most one maintenance connection per service. A global
		// people search can first touch several libraries at once.
		select {
		case s.personRepairGate <- struct{}{}:
			defer func() { <-s.personRepairGate }()
		case <-workCtx.Done():
			return
		}
		if err := s.repairPersonTallies(workCtx, libraryID); err != nil && workCtx.Err() == nil {
			s.log.Warn("person tally repair interrupted", "library", libraryID, "error", err)
		}
	}()
	return ErrKindRebuildPending
}

func (s *Service) repairPersonTallies(ctx context.Context, libraryID core.LibraryID) error {
	kind, err := s.GetKindByLibrary(ctx, libraryID)
	if err != nil {
		return err
	}
	isPG := store.DialectOf(s.db) == store.Postgres
	if isPG {
		unlock, acquired, err := store.TrySessionLock(ctx, s.db, "plugin-person-tallies:"+strconv.FormatInt(int64(libraryID), 10))
		if err != nil || !acquired {
			return err
		}
		defer unlock()
	}
	for {
		done, err := s.repairPersonTallyBatch(ctx, kind, isPG)
		if done || (err != nil && !errors.Is(err, errPersonTalliesChanged) && !errors.Is(err, errWriteChunkBudget)) {
			return err
		}
		if err := s.betweenWriteChunks(ctx); err != nil {
			return err
		}
	}
}

type personCountRepair struct {
	personTallyKey
	version    string
	old, count int64
}

func (s *Service) repairPersonTallyBatch(ctx context.Context, kind KindRecord, isPG bool) (bool, error) {
	ctx, unlock, err := s.lockKind(ctx, kind.PluginID, kind.KindKey)
	if err != nil {
		return false, err
	}
	defer unlock()
	var cursor personTallyKey
	var ready int
	err = s.catalogueReader(ctx).QueryRowContext(ctx, `
SELECT person_tally_ready, person_tally_level, person_tally_field, person_tally_id
FROM plugin_kinds WHERE plugin_id=? AND kind_key=? AND library_id=?`,
		kind.PluginID, kind.KindKey, int64(kind.LibraryID)).Scan(&ready, &cursor.level, &cursor.field, &cursor.vInt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && ready != 0) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	batch, err := s.readPersonCountRepairs(ctx, kind.LibraryID, cursor, isPG)
	if err != nil {
		return false, err
	}
	done := len(batch) == 0
	_, err = s.runWriteChunk(ctx, len(batch) > 1, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockFieldPresence(ctx, tx, isPG, kind.LibraryID); err != nil {
			return err
		}
		for _, row := range batch {
			if isPG {
				var version string
				err := tx.QueryRowContext(ctx, `
SELECT xmin::text FROM plugin_item_person_tally WHERE library_id=? AND level=? AND field=? AND v_int=? FOR UPDATE`,
					int64(kind.LibraryID), row.level, row.field, row.vInt).Scan(&version)
				if errors.Is(err, sql.ErrNoRows) || (err == nil && version != row.version) {
					return errPersonTalliesChanged
				}
				if err != nil {
					return err
				}
			}
			if err := repairPersonCount(ctx, tx, kind.LibraryID, row); err != nil {
				return err
			}
			cursor = row.personTallyKey
		}
		if done {
			ready = 1
		}
		_, err := tx.ExecContext(ctx, `
UPDATE plugin_kinds SET person_tally_ready=?, person_tally_level=?, person_tally_field=?, person_tally_id=?
WHERE plugin_id=? AND kind_key=? AND library_id=?`,
			ready, cursor.level, cursor.field, cursor.vInt, kind.PluginID, kind.KindKey, int64(kind.LibraryID))
		return err
	})
	return done && err == nil, err
}

// Duplicate credits could only inflate an existing key. The normal item
// writer still maintains that key's label, representative and thumbnail.
// Repair only its count, using the person lookup index in a read snapshot.
func (s *Service) readPersonCountRepairs(ctx context.Context, libraryID core.LibraryID, cursor personTallyKey, isPG bool) ([]personCountRepair, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	version := "''"
	if isPG {
		opts.Isolation = sql.LevelRepeatableRead
		version = "xmin::text"
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
SELECT level, field, v_int, cnt, `+version+` FROM plugin_item_person_tally
WHERE library_id=? AND (level, field, v_int)>(?, ?, ?) ORDER BY level, field, v_int LIMIT 8`,
		int64(libraryID), cursor.level, cursor.field, cursor.vInt)
	if err != nil {
		return nil, err
	}
	var batch []personCountRepair
	for rows.Next() {
		var row personCountRepair
		if err := rows.Scan(&row.level, &row.field, &row.vInt, &row.old, &row.version); err != nil {
			rows.Close()
			return nil, err
		}
		batch = append(batch, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range batch {
		row := &batch[i]
		where := "i.level <> ''"
		args := []any{row.field, row.vInt, int64(libraryID)}
		if row.level != "" {
			where = "i.level = ?"
			args = append(args, row.level)
		}
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT f.item_ref) FROM plugin_item_fields f JOIN plugin_items i ON i.item_ref=f.item_ref
WHERE f.field=? AND f.v_int=? AND f.v_int<>0 AND f.v_text<>'' AND i.library_id=? AND `+where, args...).Scan(&row.count); err != nil {
			return nil, err
		}
	}
	return batch, nil
}

func repairPersonCount(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, row personCountRepair) error {
	if row.old == row.count {
		return nil
	}
	args := []any{int64(libraryID), row.level, row.field, row.vInt}
	const key = " WHERE library_id=? AND level=? AND field=? AND v_int=?"
	var err error
	if row.count == 0 {
		_, err = tx.ExecContext(ctx, "DELETE FROM plugin_item_person_tally"+key, args...)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE plugin_item_person_tally SET cnt=?"+key, append([]any{row.count}, args...)...)
	}
	if err != nil {
		return fmt.Errorf("repair person count: %w", err)
	}
	return nil
}
