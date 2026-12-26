package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	retierMeta             = "browse_retier"
	reconsiderReleasedMeta = "promote_released_reconsider"
)

type browseBars struct {
	Popularity float64
	Votes      int
}

func currentBrowseBars(cfg config.Catalog) browseBars {
	pop, votes := cfg.Bars()
	return browseBars{pop, votes}
}

type retierCheckpoint struct {
	RequestedAt time.Time
	Bars        browseBars
	Cursor      int64
	LastKey     int64
	Total       int
	Scanned     int
	Planned     bool
}

type retierWorker struct {
	mu      sync.Mutex
	running bool
	wakes   uint64
}

type RetierProgress struct {
	Pending bool `json:"pending"`
	Running bool `json:"running"`
	Planned bool `json:"planned"`
	Scanned int  `json:"scanned"`
	Total   int  `json:"total"`
}

// JobsStatus is the cheap progress snapshot polled by the TMDB settings.
func (c *Catalog) JobsStatus(ctx context.Context) any {
	sync := c.SyncProgress()
	jobs := map[string]any{
		"running": sync.Running, "titlesSeen": sync.TitlesSeen,
		"failed": sync.Result == "failed", "finished": sync.Result != "",
		"attemptId": sync.AttemptID, "trigger": sync.Trigger, "phase": sync.Phase,
		"result": sync.Result, "lastProgressAt": sync.LastProgressAt,
		"diagnostic": sync.Diagnostic,
	}
	if !sync.NextRetryAt.IsZero() {
		jobs["nextRetryAt"] = sync.NextRetryAt
	}
	return map[string]any{
		"sync":   jobs,
		"retier": c.retierProgress(ctx),
	}
}

func (c *Catalog) retierProgress(ctx context.Context) RetierProgress {
	var p retierCheckpoint
	if json.Unmarshal([]byte(c.getMeta(ctx, retierMeta)), &p) != nil || p.Bars != currentBrowseBars(c.config()) {
		return RetierProgress{}
	}
	c.retier.mu.Lock()
	running := c.retier.running
	c.retier.mu.Unlock()
	return RetierProgress{Pending: true, Running: running, Planned: p.Planned, Scanned: min(p.Scanned, p.Total), Total: p.Total}
}

// BrowseBarsChanged queues a pass only after the owner saves stricter limits.
// Disabled clauses act as infinity since either enabled clause can admit a title.
func (c *Catalog) BrowseBarsChanged(ctx, lifetime context.Context, prev, next config.Catalog) error {
	before, after := currentBrowseBars(prev), currentBrowseBars(next)
	if before == after {
		return nil
	}
	c.retier.mu.Lock()
	defer c.retier.mu.Unlock()
	if after != currentBrowseBars(c.config()) {
		return nil // superseded by another save
	}
	stricter := func(old, new float64) bool {
		return old > 0 && (new <= 0 || new > old)
	}
	requested := time.Now().UTC()
	if stricter(after.Popularity, before.Popularity) || stricter(float64(after.Votes), float64(before.Votes)) {
		// The next normal sync revisits already released search-only rows
		// under the lower bar, even if their TMDB facts have not changed.
		if err := c.setMeta(ctx, reconsiderReleasedMeta, requested.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	if !stricter(before.Popularity, after.Popularity) && !stricter(float64(before.Votes), float64(after.Votes)) {
		_, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `DELETE FROM catalog_meta WHERE k=?`, retierMeta)
		return err
	}
	raw, err := json.Marshal(retierCheckpoint{RequestedAt: requested, Bars: after})
	if err != nil {
		return err
	}
	if err := c.setMeta(ctx, retierMeta, string(raw)); err != nil {
		return err
	}
	c.startRetierLocked(lifetime)
	return nil
}

// ResumeRetier is an explicit owner action after a restart or interrupted pass.
func (c *Catalog) ResumeRetier(lifetime context.Context) {
	c.retier.mu.Lock()
	defer c.retier.mu.Unlock()
	c.startRetierLocked(lifetime)
}

func (c *Catalog) startRetierLocked(ctx context.Context) {
	c.retier.wakes++
	if c.retier.running || ctx.Err() != nil || !c.beginBackground() {
		return
	}
	c.retier.running = true
	go func(wake uint64) {
		defer c.background.Done()
		for {
			if err := c.runRetier(ctx); err != nil && ctx.Err() == nil {
				c.log.Warn("catalog: apply browse limits", "err", err)
			}
			c.retier.mu.Lock()
			if wake == c.retier.wakes || ctx.Err() != nil {
				c.retier.running = false
				c.retier.mu.Unlock()
				return
			}
			wake = c.retier.wakes
			c.retier.mu.Unlock()
		}
	}(c.retier.wakes)
}

func (c *Catalog) runRetier(ctx context.Context) error {
	ctx = store.WithBackgroundDB(ctx)
	// Finish any sync that could have buffered admissions under the old
	// bars before the owner saved. New syncs read the current config.
	syncUnlock, err := store.SessionLock(ctx, c.db, "catalog-sync")
	if err != nil {
		return err
	}
	if syncUnlock != nil {
		syncUnlock()
	}
	unlock, err := store.SessionLock(ctx, c.db, retierMeta)
	if err != nil {
		return err
	}
	if unlock != nil {
		defer unlock()
	}
	for c.syncing.Load() {
		if !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
	}
	var touched *tierTouched
	var tables map[string]bool
	for {
		var raw string
		err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, retierMeta).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var p retierCheckpoint
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		if p.Bars != currentBrowseBars(c.config()) {
			return nil
		}
		if !p.Planned {
			if err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(key),0)
FROM catalog_titles WHERE type IN ('movie','show') AND browsable=1`).Scan(&p.Total, &p.LastKey); err != nil {
				return err
			}
			p.Planned = true
			next, err := json.Marshal(p)
			if err != nil {
				return err
			}
			if _, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `UPDATE catalog_meta SET v=? WHERE k=? AND v=?`, string(next), retierMeta, raw); err != nil {
				return err
			}
			continue
		}
		if touched == nil && p.Total != 0 {
			tables, err = existingTables(ctx, c.db, store.DialectOf(c.db))
			if err != nil {
				return err
			}
			touched, _, err = c.collectTouched(ctx)
			if err != nil {
				return err
			}
		}
		if err := store.WaitWALBudget(ctx, c.db); err != nil {
			return err
		}
		if err := c.retierBatch(ctx, raw, p, tables, touched); err != nil {
			if store.IsWriteContention(err) && sleepCtx(ctx, tierGenEvery) {
				continue
			}
			return err
		}
	}
}

func (c *Catalog) retierBatch(ctx context.Context, raw string, p retierCheckpoint, tables map[string]bool, touched *tierTouched) error {
	// Serialize with owner-inclusion changes and local catalogue config swaps.
	c.configUpdateMu.Lock()
	defer c.configUpdateMu.Unlock()
	if p.Bars != currentBrowseBars(c.config()) {
		return nil
	}
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	query := `SELECT key,popularity,vote_count,detail,collection_id,released_ts
FROM catalog_titles
WHERE key>? AND key<=? AND type IN ('movie','show') AND browsable=1
ORDER BY key LIMIT 250`
	if store.DialectOf(c.db) == store.Postgres {
		query += " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, query, p.Cursor, p.LastKey)
	if err != nil {
		return err
	}
	var heads []tierGroup
	before := p.Cursor
	now := c.now()
	for rows.Next() {
		var r tierRow
		var detail int
		if err := rows.Scan(&r.key, &r.popularity, &r.votes, &detail, &r.collectionID, &r.releasedTS); err != nil {
			rows.Close()
			return err
		}
		p.Cursor = int64(r.key)
		p.Scanned++
		r.detail = detail != 0
		if !c.tierKeepsOwnFacts(r, p.Bars.Popularity, p.Bars.Votes, now, touched) {
			heads = append(heads, tierGroup{head: r.key})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// A shorter range may be exhausted even if the last key was removed
	// or demoted by another writer.
	done := p.Cursor >= p.LastKey || p.Cursor == before
	if err := recheckTierA(ctx, tx, tables, tierBatchRanges(heads), touched); err != nil {
		return err
	}
	var drop []any
	for _, g := range heads {
		if !touched.has(g.head) {
			drop = append(drop, int64(g.head))
		}
	}
	if len(drop) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET browsable=0 WHERE key IN (`+placeholders(len(drop))+`)`, drop...); err != nil {
			return err
		}
	}
	var saved sql.Result
	if done {
		saved, err = tx.ExecContext(ctx, `DELETE FROM catalog_meta WHERE k=? AND v=?`, retierMeta, raw)
	} else {
		next, encodeErr := json.Marshal(p)
		if encodeErr != nil {
			return encodeErr
		}
		saved, err = tx.ExecContext(ctx, `UPDATE catalog_meta SET v=? WHERE k=? AND v=?`, string(next), retierMeta, raw)
	}
	if err != nil {
		return err
	}
	n, err := saved.RowsAffected()
	if err != nil || n == 0 {
		return err // a newer save superseded this batch
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(drop) > 0 {
		c.writeGen.Add(1)
	}
	return nil
}
