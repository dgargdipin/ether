package screens

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The owner's per-app switches for document screens and surfaces ("Show in
// apps"). A switch the owner has never touched follows the manifest's
// default; once set it is sticky across plugin updates and restarts.

func init() {
	store.Register("plugin_screen_publish", 1, `
CREATE TABLE plugin_screen_publish (
	plugin_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	item_id TEXT NOT NULL,
	frontend TEXT NOT NULL,
	enabled INTEGER NOT NULL,
	updated_at BIGINT NOT NULL,
	PRIMARY KEY(plugin_id, kind, item_id, frontend)
);
`)
}

// PublishStore holds the switches in memory, backed by the database.
type PublishStore struct {
	db *sql.DB

	writes chan struct{}
	values atomic.Pointer[map[publishKey]bool]
	order  atomic.Pointer[map[string][]string]
}

type publishKey struct {
	plugin, kind, id, frontend string
}

// NewPublishStore loads persisted settings before the store is exposed to readers.
func NewPublishStore(ctx context.Context, db *sql.DB) (*PublishStore, error) {
	p := &PublishStore{db: db, writes: make(chan struct{}, 1)}
	values := make(map[publishKey]bool)
	order := make(map[string][]string)
	if db != nil {
		var err error
		if values, err = loadPublished(ctx, db); err != nil {
			return nil, err
		}
		if order, err = loadOverlayOrder(ctx, db); err != nil {
			return nil, err
		}
	}
	p.values.Store(&values)
	p.order.Store(&order)
	return p, nil
}

func loadPublished(ctx context.Context, db *sql.DB) (map[publishKey]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT plugin_id, kind, item_id, frontend, enabled FROM plugin_screen_publish`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make(map[publishKey]bool)
	for rows.Next() {
		var k publishKey
		var on int
		if err := rows.Scan(&k.plugin, &k.kind, &k.id, &k.frontend, &on); err != nil {
			return nil, err
		}
		values[k] = on == 1
	}
	return values, rows.Err()
}

// Only writers wait for the previous commit and snapshot publication.
func (p *PublishStore) beginWrite(ctx context.Context) error {
	select {
	case p.writes <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Published reports the switch, or def when the owner never set it.
func (p *PublishStore) Published(_ context.Context, pluginID, kind, id, frontendID string, def bool) bool {
	if p == nil {
		return def
	}
	v, ok := (*p.values.Load())[publishKey{pluginID, kind, id, frontendID}]
	if !ok {
		return def
	}
	return v
}

// Set records the owner's switch.
func (p *PublishStore) Set(ctx context.Context, pluginID, kind, id, frontendID string, enabled bool) error {
	if err := p.beginWrite(ctx); err != nil {
		return err
	}
	defer func() { <-p.writes }()
	if p.db != nil {
		on := 0
		if enabled {
			on = 1
		}
		if _, err := p.db.ExecContext(ctx, `INSERT INTO plugin_screen_publish(plugin_id,kind,item_id,frontend,enabled,updated_at) VALUES(?,?,?,?,?,?)
			ON CONFLICT(plugin_id,kind,item_id,frontend) DO UPDATE SET enabled=excluded.enabled, updated_at=excluded.updated_at`,
			pluginID, kind, id, frontendID, on, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	values := maps.Clone(*p.values.Load())
	values[publishKey{pluginID, kind, id, frontendID}] = enabled
	p.values.Store(&values)
	return nil
}

func init() {
	store.Register("plugin_screen_overlay_order", 1, `
CREATE TABLE plugin_screen_overlay_order (
	frontend TEXT PRIMARY KEY,
	ids TEXT NOT NULL,
	updated_at BIGINT NOT NULL
);
`)
}

// OverlayOrder is the owner's order of player overlays per app, by surface
// wire id: when more than two overlays share an anchor, the first two in this
// order show. Unlisted overlays follow in install order.
func (p *PublishStore) OverlayOrder(_ context.Context, frontendID string) []string {
	if p == nil {
		return nil
	}
	return slices.Clone((*p.order.Load())[frontendID])
}

func loadOverlayOrder(ctx context.Context, db *sql.DB) (map[string][]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT frontend, ids FROM plugin_screen_overlay_order`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	order := make(map[string][]string)
	for rows.Next() {
		var fe, raw string
		if err := rows.Scan(&fe, &raw); err != nil {
			return nil, err
		}
		var ids []string
		if json.Unmarshal([]byte(raw), &ids) == nil {
			order[fe] = ids
		}
	}
	return order, rows.Err()
}

// SetOverlayOrder records the owner's order (at most 64 ids).
func (p *PublishStore) SetOverlayOrder(ctx context.Context, frontendID string, ids []string) error {
	if len(ids) > 64 {
		ids = ids[:64]
	}
	if err := p.beginWrite(ctx); err != nil {
		return err
	}
	defer func() { <-p.writes }()
	raw, _ := json.Marshal(ids)
	if p.db != nil {
		if _, err := p.db.ExecContext(ctx, `INSERT INTO plugin_screen_overlay_order(frontend, ids, updated_at) VALUES(?,?,?)
			ON CONFLICT(frontend) DO UPDATE SET ids=excluded.ids, updated_at=excluded.updated_at`, frontendID, string(raw), time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	order := maps.Clone(*p.order.Load())
	order[frontendID] = slices.Clone(ids)
	p.order.Store(&order)
	return nil
}
