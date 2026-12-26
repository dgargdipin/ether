package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 28, `
ALTER TABLE plugin_sync_state ADD COLUMN delta_end INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plugin_sync_state ADD COLUMN delta_cursor TEXT NOT NULL DEFAULT '';
CREATE TABLE plugin_delta_pages (
	plugin_id TEXT NOT NULL,
	kind_key TEXT NOT NULL,
	position INTEGER NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY (plugin_id, kind_key, position),
	FOREIGN KEY (plugin_id, kind_key) REFERENCES plugin_sync_state(plugin_id, kind_key) ON DELETE CASCADE
);`)
}

// deltaTree overlays only changed refs on the read snapshot. Keeping both
// edges lets the guard follow reparented children and ignore earlier deletes.
type deltaTree struct {
	items    map[core.ItemRef]deleteTarget
	children map[core.ItemRef]map[core.ItemRef]deleteTarget
}

func (t *deltaTree) set(ref core.ItemRef, target deleteTarget) {
	if old := t.items[ref]; old.parentRef != "" {
		delete(t.children[old.parentRef], ref)
	}
	t.items[ref] = target
	if target.parentRef != "" {
		if t.children[target.parentRef] == nil {
			t.children[target.parentRef] = make(map[core.ItemRef]deleteTarget)
		}
		t.children[target.parentRef][ref] = target
	}
}

type deltaOperation struct {
	Upserts []core.KindItem
	Deletes []core.ItemRef
}

// planDelta simulates each page against one snapshot before admitting any
// catalogue writes. The journal stores the approved targets, including
// cascades, so a retry never re-evaluates the guard against partial progress.
func (s *Service) planDelta(ctx context.Context, kind KindRecord, pages []core.KindChangePage, force bool) ([]deltaOperation, error) {
	isSQLite := store.DialectOf(s.db) == store.SQLite
	opts := &sql.TxOptions{ReadOnly: true}
	if !isSQLite {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	total, err := countKindItems(ctx, tx, kind.PluginID, kind.KindKey)
	if err != nil {
		return nil, err
	}
	tree := deltaTree{items: make(map[core.ItemRef]deleteTarget), children: make(map[core.ItemRef]map[core.ItemRef]deleteTarget)}
	added := make(map[core.ItemRef]bool)
	affected := make(map[core.ItemRef]bool)
	leafLevels, levelCount := kind.Decl.LeafLevels(), len(kind.Decl.Levels)
	var operations []deltaOperation
	for _, page := range pages {
		prepared, _, err := prepareUpsertItemsWithOverlay(ctx, tx, kind, page.Upserts, &tree)
		if err != nil {
			return nil, err
		}
		existing, err := lookupExistingItems(ctx, tx, prepared)
		if err != nil {
			return nil, err
		}
		for _, p := range prepared {
			item := p.validated.Item
			if _, known := tree.items[item.Ref]; !known {
				_, found := existing[item.Ref]
				added[item.Ref] = !found
			}
			tree.set(item.Ref, deleteTarget{ref: item.Ref, parentRef: core.ItemRef(p.parentRef), level: item.Level})
		}
		if len(page.Upserts) != 0 {
			operations = append(operations, deltaOperation{Upserts: page.Upserts})
		}

		refs := make([]core.ItemRef, 0, len(page.Deletes))
		for _, id := range page.Deletes {
			refs = append(refs, core.NewItemRef(kind.PluginID, kind.KindKey, id))
		}
		targets, err := loadDeleteTargetsWithOverlay(ctx, tx, isSQLite, refs, levelCount, leafLevels, &tree)
		if err != nil {
			return nil, err
		}
		for ref := range targets {
			if !added[ref] {
				affected[ref] = true
			}
			tree.set(ref, deleteTarget{})
		}
		if exceedsDeleteGuard(total, len(affected), force) {
			return nil, &DeleteGuardError{PluginID: kind.PluginID, KindKey: kind.KindKey, Source: "changes", Missing: len(affected), Total: total}
		}
		for chunk := range slices.Chunk(refsFromDeleteTargets(orderDeleteTargets(targets, levelCount)), upsertChunkSize) {
			operations = append(operations, deltaOperation{Deletes: chunk})
		}
	}
	return operations, nil
}

func (s *Service) applyChangesWithDeletes(ctx context.Context, kind KindRecord, pages []core.KindChangePage, force bool, res *SyncResult) error {
	ctx, unlock, err := s.lockKind(ctx, kind.PluginID, kind.KindKey)
	if err != nil {
		return err
	}
	defer unlock()
	if pending, err := s.pendingKindRebuild(ctx, kind.PluginID, kind.KindKey); err != nil {
		return err
	} else if pending != "" {
		return ErrKindRebuildPending
	}
	kind, err = s.GetKind(ctx, kind.PluginID, kind.KindKey)
	if err != nil {
		return err
	}
	ops, err := s.planDelta(ctx, kind, pages, force)
	if err != nil {
		return err
	}
	return s.applyPlannedDelta(ctx, kind, ops, res)
}

func (s *Service) applyPlannedDelta(ctx context.Context, kind KindRecord, ops []deltaOperation, res *SyncResult) error {
	if len(ops) == 0 {
		return nil
	}
	// Incomplete staging is inert. The final stage write publishes the entire
	// journal.
	for i, op := range ops {
		payload, err := json.Marshal(op)
		if err != nil {
			return err
		}
		_, err = s.runWriteChunk(ctx, false, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_delta_pages(plugin_id, kind_key, position, payload) VALUES(?, ?, ?, ?)`,
				kind.PluginID, kind.KindKey, i, string(payload)); err != nil {
				return err
			}
			if i != len(ops)-1 {
				return nil
			}
			_, err := tx.ExecContext(ctx, `
UPDATE plugin_sync_state SET delta_end=?, delta_cursor=? WHERE plugin_id=? AND kind_key=?`,
				len(ops), res.NextCursor, kind.PluginID, kind.KindKey)
			return err
		})
		if err != nil {
			return err
		}
		if err := s.betweenWriteChunks(ctx); err != nil {
			return err
		}
	}
	return s.applyStagedDelta(ctx, kind, len(ops), res)
}

func (s *Service) applyStagedDelta(ctx context.Context, kind KindRecord, end int, res *SyncResult) error {
	isSQLite := store.DialectOf(s.db) == store.SQLite
	leafLevels := kind.Decl.LeafLevels()
	levelCount := len(kind.Decl.Levels)
	for {
		var position int
		var payload string
		err := s.db.QueryRowContext(ctx, `
SELECT position, payload FROM plugin_delta_pages WHERE plugin_id=? AND kind_key=? AND position<?
ORDER BY position LIMIT 1`, kind.PluginID, kind.KindKey, end).Scan(&position, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			_, err := s.runWriteChunk(ctx, false, func(ctx context.Context, tx *sql.Tx) error {
				return finishStagedDelta(ctx, tx, kind)
			})
			return err
		}
		if err != nil {
			return err
		}
		var op deltaOperation
		if err := json.Unmarshal([]byte(payload), &op); err != nil {
			return err
		}
		if len(op.Upserts) > 0 {
			stats, err := s.upsertItemsWithStatsLocked(ctx, kind.PluginID, kind.KindKey, op.Upserts, 0, true, false, false, false)
			if err != nil {
				return err
			}
			res.Upserted += stats.Accepted
		} else {
			// Live writes between passes can attach new descendants to a
			// journaled deletion. Collect them again under the kind lock.
			targets, err := loadDeleteTargets(ctx, s.db, isSQLite, op.Deletes, levelCount, leafLevels)
			if err != nil {
				return err
			}
			ordered := orderDeleteTargets(targets, levelCount)
			if err := s.writeChunks(ctx, len(ordered), func(start, end int) (time.Duration, error) {
				return s.writeDeleteChunk(ctx, kind, ordered[start:end], isSQLite, leafLevels, false, func(ctx context.Context, tx *sql.Tx) error {
					_, err := s.bumpKindSyncStateTx(ctx, tx, kind.PluginID, kind.KindKey, kind.LibraryID, s.now().Unix(), false)
					return err
				})
			}); err != nil {
				return err
			}
			res.Deleted += len(ordered)
		}

		last := position == end-1
		_, err = s.runWriteChunk(ctx, false, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_delta_pages WHERE plugin_id=? AND kind_key=? AND position=?`, kind.PluginID, kind.KindKey, position); err != nil {
				return err
			}
			if !last {
				return nil
			}
			return finishStagedDelta(ctx, tx, kind)
		})
		if err != nil || last {
			return err
		}
		if err := s.betweenWriteChunks(ctx); err != nil {
			return err
		}
	}
}

func finishStagedDelta(ctx context.Context, tx *sql.Tx, kind KindRecord) error {
	_, err := tx.ExecContext(ctx, `
UPDATE plugin_sync_state SET cursor=CASE WHEN delta_cursor='' THEN cursor ELSE delta_cursor END,
delta_end=0, delta_cursor='' WHERE plugin_id=? AND kind_key=?`, kind.PluginID, kind.KindKey)
	return err
}

func (s *Service) resumeStagedDelta(ctx context.Context, kind KindRecord, res *SyncResult) (bool, error) {
	ctx, unlock, err := s.lockKind(ctx, kind.PluginID, kind.KindKey)
	if err != nil {
		return true, err
	}
	defer unlock()
	var end int
	err = s.db.QueryRowContext(ctx, `SELECT delta_end, delta_cursor FROM plugin_sync_state WHERE plugin_id=? AND kind_key=?`, kind.PluginID, kind.KindKey).Scan(&end, &res.NextCursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	if end == 0 {
		err := s.clearDeltaJournal(ctx, kind, false)
		return err != nil, err
	}
	return true, s.applyStagedDelta(ctx, kind, end, res)
}

// Discard an unpublished pass or one superseded by a declaration rebuild.
// Unpublish a superseded pass in the same transaction as the first removal.
// Positions may contain full plugin pages, so delete one row per write.
func (s *Service) clearDeltaJournal(ctx context.Context, kind KindRecord, unpublish bool) error {
	for {
		var position int
		err := s.db.QueryRowContext(ctx, `
SELECT position FROM plugin_delta_pages WHERE plugin_id=? AND kind_key=?
ORDER BY position LIMIT 1`, kind.PluginID, kind.KindKey).Scan(&position)
		empty := errors.Is(err, sql.ErrNoRows)
		if empty {
			if !unpublish {
				return nil
			}
		} else if err != nil {
			return err
		}
		_, err = s.runWriteChunk(ctx, false, func(ctx context.Context, tx *sql.Tx) error {
			if unpublish {
				if _, err := tx.ExecContext(ctx, `
UPDATE plugin_sync_state SET delta_end=0, delta_cursor='' WHERE plugin_id=? AND kind_key=?`, kind.PluginID, kind.KindKey); err != nil {
					return err
				}
			}
			if empty {
				return nil
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM plugin_delta_pages WHERE plugin_id=? AND kind_key=? AND position=?`,
				kind.PluginID, kind.KindKey, position)
			return err
		})
		if err != nil || empty {
			return err
		}
		unpublish = false
		if err := s.betweenWriteChunks(ctx); err != nil {
			return err
		}
	}
}
