package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
)

const pluginHostAccessInvalidation = "invalidate:plugin-host-access"

type hostAccessSnapshot struct {
	record Record
	grants Grants
}

// invalidateHostAccess is called after local writes and on cluster invalidation.
func (s *storage) invalidateHostAccess() {
	s.hostAccessMu.Lock()
	defer s.hostAccessMu.Unlock()
	s.resetHostAccessLocked()
}

func (s *storage) resetHostAccessLocked() {
	s.hostAccessRevision.Add(1)
	s.hostAccessCache = nil
	s.hostAccessExpires = time.Time{}
}

// hostAccessChanged only runs after a successful write or commit. This
// includes installed record edits, grants, bundle replacement and removal.
// The no-op grants updates used to lock KV and badge writes change no data.
func (s *storage) hostAccessChanged(ctx context.Context) {
	s.invalidateHostAccess()
	if s.publishHostAccessChange != nil {
		s.publishHostAccessChange(ctx)
	}
}

func (s *storage) writeHostAccess(ctx context.Context, query string, args ...any) error {
	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	s.hostAccessChanged(ctx)
	return nil
}

func publishHostAccessChange(ctx context.Context, bus clusterbus.Bus, origin string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), clusterbus.PublishTimeout)
	defer cancel()
	return bus.Publish(ctx, pluginHostAccessInvalidation, []byte(origin))
}

// DisableRetiredPlugin disables a retired plugin during startup before a
// manager exists on this node. Notify any already-running peers.
func DisableRetiredPlugin(ctx context.Context, db *sql.DB, bus clusterbus.Bus, id string) error {
	s := storage{db: db}
	if bus != nil {
		s.publishHostAccessChange = func(ctx context.Context) {
			_ = publishHostAccessChange(ctx, bus, clusterbus.NewOrigin())
		}
	}
	return s.writeHostAccess(ctx, `UPDATE plugins_installed SET enabled=0 WHERE id=?`, id)
}

// hostAccess returns a read-only snapshot. The lock covers the cache only.
// Record and grants are always loaded together in a single statement.
func (s *storage) hostAccess(ctx context.Context, id string) (Record, Grants, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, Grants{}, err
	}
	s.hostAccessMu.Lock()
	if s.hostAccessCacheTTL > 0 {
		now := s.now()
		if !s.hostAccessExpires.IsZero() && !now.Before(s.hostAccessExpires) {
			s.resetHostAccessLocked()
		}
		if s.hostAccessExpires.IsZero() {
			s.hostAccessExpires = now.Add(s.hostAccessCacheTTL)
		}
	}
	cached, ok := s.hostAccessCache[id]
	revision := s.hostAccessRevision.Load()
	s.hostAccessMu.Unlock()
	if ok {
		return cached.record, cached.grants, nil
	}

	var raw string
	row, err := scanRawPluginRow(s.db.QueryRowContext(ctx, `SELECT `+pluginRecordCols+`, COALESCE(
   (SELECT grants FROM plugins_grants WHERE plugin=plugins_installed.id), '{}')
   FROM plugins_installed WHERE id=?`, id), &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, Grants{}, ErrNotFound
	}
	if err != nil {
		return Record{}, Grants{}, err
	}
	r, err := s.finalizeRecord(ctx, row)
	if err != nil {
		return Record{}, Grants{}, err
	}
	if !r.Enabled {
		return Record{}, Grants{}, ErrDisabled
	}
	var g Grants
	if err := json.Unmarshal([]byte(raw), &g); err != nil {
		return Record{}, Grants{}, err
	}

	s.hostAccessMu.Lock()
	if s.hostAccessRevision.Load() == revision {
		if s.hostAccessCache == nil {
			s.hostAccessCache = make(map[string]hostAccessSnapshot)
		}
		s.hostAccessCache[id] = hostAccessSnapshot{record: r, grants: g}
	}
	s.hostAccessMu.Unlock()
	return r, g, nil
}
