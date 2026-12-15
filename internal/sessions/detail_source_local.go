package sessions

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type detailSourceWrite struct {
	detailSourceRecord
	handle, device  string
	viewer          int64
	surface         frontend.Protocol
	cutoff, expires int64
}

func (b *Broker) pendingDetailSource(handle string, viewer int64, protocol frontend.Protocol, device string) (detailSourceWrite, bool) {
	if b.detailSourceWrites != nil {
		if pending, ok := b.detailSourceWrites.Pending(handle); ok &&
			pending.viewer == viewer && pending.surface == protocol && pending.device == device {
			return pending, true
		}
	}
	return detailSourceWrite{}, false
}

func (b *Broker) issueLocalDetailSource(ctx context.Context, req frontend.PlanRequest, release, revision string) (string, error) {
	b.detailSourceMu.Lock()
	defer b.detailSourceMu.Unlock()
	queue := b.detailSourceWrites
	pending := queue.PendingValues()
	now := b.deps.Now().UnixMilli()
	write := detailSourceWrite{
		detailSourceRecord: detailSourceRecord{item: req.Item, release: release, revision: revision},
		viewer:             req.Viewer.ID, surface: req.Protocol, device: req.Device.ID,
		cutoff: now, expires: now + detailSourceTTL.Milliseconds(),
	}
	pendingViewer := 0
	for _, p := range pending {
		if p.viewer != write.viewer || p.surface != write.surface || p.expires <= now {
			continue
		}
		pendingViewer++
		if p.device == write.device && p.item == write.item && p.revision == write.revision {
			write.handle, write.release = p.handle, p.release
			break
		}
	}
	if write.handle == "" {
		err := b.deps.DB.QueryRowContext(ctx, `SELECT handle,release_id FROM sessions_detail_sources WHERE viewer_id=? AND surface=? AND device_id=? AND item_id=? AND revision=? AND expires>?`,
			write.viewer, string(write.surface), write.device, int64(write.item), write.revision, now).Scan(&write.handle, &write.release)
		if errors.Is(err, sql.ErrNoRows) {
			var total, viewer int
			if err = b.deps.DB.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN viewer_id=? AND surface=? THEN 1 ELSE 0 END),0) FROM sessions_detail_sources WHERE expires>?`,
				write.viewer, string(write.surface), now).Scan(&total, &viewer); err != nil {
				return "", err
			}
			if total+len(pending) >= maxDetailSources || viewer+pendingViewer >= maxDetailSourcesPerViewer {
				return "", &frontend.SessionBusyError{RetryAfter: time.Second}
			}
			write.handle, err = randomUUID()
		}
		if err != nil {
			return "", err
		}
	}
	if !queue.Enqueue(write.handle, write) {
		return "", &frontend.SessionBusyError{RetryAfter: time.Second}
	}
	return write.handle, nil
}

func (b *Broker) saveDetailSource(ctx context.Context, handle string, w detailSourceWrite) error {
	tx, err := b.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE sessions_detail_sources SET revision='expired:'||handle
WHERE viewer_id=? AND surface=? AND device_id=? AND item_id=? AND revision=? AND expires<=? AND handle<>?`,
		w.viewer, string(w.surface), w.device, int64(w.item), w.revision, w.cutoff, handle); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO sessions_detail_sources(handle,viewer_id,surface,device_id,item_id,release_id,revision,expires)
VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(handle) DO UPDATE SET expires=excluded.expires WHERE sessions_detail_sources.expires<excluded.expires`,
		handle, w.viewer, string(w.surface), w.device, int64(w.item), w.release, w.revision, w.expires); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM sessions_detail_sources WHERE expires<=?`, w.cutoff-detailSourceRetain.Milliseconds()); err != nil {
		return err
	}
	return tx.Commit()
}
