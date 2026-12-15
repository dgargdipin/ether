package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
)

type preparedJob struct {
	ID, Device, Key, Digest, Node, Boot, State string
	Viewer                                     int64
	Title                                      core.RatingKey
	Created, Changed, Expires                  int64
	preparedPayload
}

type preparedPayload struct {
	PoolID                              string
	Version, Release, Fingerprint, Name string
	Recipe                              core.QualityVariant
	Estimate                            int64
	Remote, Delegated                   bool
	Progress                            *float64      `json:",omitempty"`
	Artifact                            blobcache.Ref `json:",omitempty"`
	Size                                int64         `json:",omitempty"`
	ETag, Problem                       string
	Sidecars                            map[string]string `json:",omitempty"`
	SidecarTracks                       []map[string]any  `json:",omitempty"`
	Media                               *core.MediaInfo   `json:",omitempty"`
	Markers                             []map[string]any  `json:",omitempty"`
}

const preparedColumns = "id, viewer_id, device, request_key, digest, title, node, boot, state, created, changed, expires, payload"

func scanPrepared(row interface{ Scan(...any) error }) (preparedJob, error) {
	var j preparedJob
	var payload string
	err := row.Scan(&j.ID, &j.Viewer, &j.Device, &j.Key, &j.Digest, &j.Title, &j.Node, &j.Boot, &j.State,
		&j.Created, &j.Changed, &j.Expires, &payload)
	if err == nil {
		err = json.Unmarshal([]byte(payload), &j.preparedPayload)
	}
	return j, err
}

func (p *velaPreparedDownloads) preparedByID(ctx context.Context, id string, viewer int64, device string) (preparedJob, error) {
	return scanPrepared(p.db.QueryRowContext(ctx, "SELECT "+preparedColumns+" FROM vela_download_jobs WHERE id=? AND viewer_id=? AND device=?", id, viewer, device))
}

func (p *velaPreparedDownloads) preparedByKey(ctx context.Context, key string, viewer int64, device string) (preparedJob, error) {
	return scanPrepared(p.db.QueryRowContext(ctx, "SELECT "+preparedColumns+" FROM vela_download_jobs WHERE request_key=? AND viewer_id=? AND device=?", key, viewer, device))
}

func (p *velaPreparedDownloads) lockPrepared(ctx context.Context) (*sql.Tx, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// Take the writer lock before reading counts on SQLite; the same row
	// serializes admissions and claims across PostgreSQL workers.
	if _, err := tx.ExecContext(ctx, "UPDATE vela_download_admission SET id=id WHERE id=1"); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (p *velaPreparedDownloads) writePrepared(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, j preparedJob, prior string) (bool, error) {
	payload, err := json.Marshal(j.preparedPayload)
	if err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `UPDATE vela_download_jobs
		SET state=?, changed=CASE WHEN state=? THEN changed ELSE ? END, expires=?, payload=?
		WHERE id=? AND state=? AND node=? AND boot=?
		AND (state NOT IN ('queued','preparing','encoding','finalizing') OR lease_until>?)`,
		j.State, j.State, p.serverNow().UnixMilli(), j.Expires, string(payload), j.ID, prior, j.Node, j.Boot, p.serverNow().UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (p *velaPreparedDownloads) maintainPrepared(ctx context.Context, startup bool) {
	now := p.serverNow()
	where := "lease_until<=?"
	args := []any{now.UnixMilli()}
	if startup {
		where += " OR (node=? AND boot<>?)"
		args = append(args, p.Node, p.boot)
	}
	rows, err := p.db.QueryContext(ctx, "SELECT "+preparedColumns+` FROM vela_download_jobs
		WHERE state IN ('queued','preparing','encoding','finalizing') AND (`+where+")", args...)
	if err != nil {
		return
	}
	var abandoned []preparedJob
	for rows.Next() {
		if j, err := scanPrepared(rows); err == nil {
			abandoned = append(abandoned, j)
		}
	}
	_ = rows.Close()
	for _, j := range abandoned {
		prior := j.State
		j.State, j.Problem, j.Progress = "failed", "server_restarted", nil
		payload, err := json.Marshal(j.preparedPayload)
		if err != nil {
			continue
		}
		match := append([]any{now.UnixMilli(), string(payload), j.ID, prior}, args...)
		res, err := p.db.ExecContext(ctx, `UPDATE vela_download_jobs SET state='failed',changed=?,payload=?
			WHERE id=? AND state=? AND (`+where+")", match...)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 1 {
				p.recordPreparedFailure(j)
			}
		}
	}
	_, _ = p.db.ExecContext(ctx, `DELETE FROM safety_prepared_download_reservations WHERE id IN
		(SELECT id FROM vela_download_jobs WHERE state IN ('failed','cancelled','expired','ready'))`)
	_, _ = p.db.ExecContext(ctx, `DELETE FROM vela_download_jobs WHERE
		(state IN ('failed','cancelled','expired') AND changed<=?)
		OR (state='ready' AND expires<=?)`, now.Add(-24*time.Hour).UnixMilli(), now.Add(-24*time.Hour).UnixMilli())
}

func (p *velaPreparedDownloads) cancelPreparedJob(ctx context.Context, id string) error {
	tx, err := p.lockPrepared(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE vela_download_jobs SET state='cancelled', changed=?
		WHERE id=? AND state<>'cancelled'`, p.serverNow().UnixMilli(), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM safety_prepared_download_reservations WHERE id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}
