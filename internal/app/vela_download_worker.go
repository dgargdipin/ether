package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (p *velaPreparedDownloads) insertPrepared(ctx context.Context, j preparedJob, viewer *core.Viewer) (bool, error) {
	tx, err := p.lockPrepared(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var waiting, personal int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN viewer_id=? THEN 1 ELSE 0 END),0)
		FROM vela_download_jobs WHERE state='queued' AND lease_until>?`, j.Viewer, j.Created).Scan(&waiting, &personal); err != nil {
		return false, err
	}
	if waiting >= 32 || personal >= 2 {
		return false, nil
	}
	decision, err := p.quota.ReservePreparedDownload(ctx, tx, viewer, j.Title, j.ID, j.Estimate, false)
	if err != nil {
		return false, err
	}
	if !decision.Allowed {
		return false, frontend.ErrPreparedDownloadLimit
	}
	payload, err := json.Marshal(j.preparedPayload)
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO vela_download_jobs (`+preparedColumns+`, lease_until)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, j.ID, j.Viewer, j.Device, j.Key, j.Digest, j.Title, j.Node, j.Boot,
		j.State, j.Created, j.Changed, j.Expires, string(payload), p.serverNow().Add(preparedLease).UnixMilli())
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (p *velaPreparedDownloads) claimPrepared(ctx context.Context, j *preparedJob) (bool, error) {
	tx, err := p.lockPrepared(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var active, personal int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN viewer_id=? THEN 1 ELSE 0 END),0)
		FROM vela_download_jobs WHERE state IN ('preparing','encoding','finalizing') AND lease_until>?`,
		j.Viewer, p.serverNow().UnixMilli()).Scan(&active, &personal); err != nil {
		return false, err
	}
	cfg := p.hostConfig().Downloads
	global, perViewer := cfg.MaxConcurrent, cfg.MaxConcurrentPerUser
	if global <= 0 {
		global = 2
	}
	if perViewer <= 0 {
		perViewer = 1
	}
	if active >= global || personal >= perViewer {
		return false, nil
	}
	next := *j
	next.State = "preparing"
	changed, err := p.writePrepared(ctx, tx, next, j.State)
	if err != nil || !changed {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	*j = next
	return true, nil
}

func (p *velaPreparedDownloads) runPrepared(parent context.Context, j preparedJob, req frontend.PreparedDownloadRequest) {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	id, boot := j.ID, j.Boot
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				now := p.serverNow()
				res, err := p.db.ExecContext(ctx, `UPDATE vela_download_jobs SET lease_until=?
					WHERE id=? AND boot=? AND lease_until>? AND state IN ('queued','preparing','encoding','finalizing')`,
					now.Add(preparedLease).UnixMilli(), id, boot, now.UnixMilli())
				if err == nil {
					if n, _ := res.RowsAffected(); n == 1 {
						continue
					}
				}
				stop()
				return
			}
		}
	}()
	defer func() { stop(); <-heartbeatDone }()
	err := p.convertPrepared(ctx, &j, req)
	if err == nil || p.ctx.Err() != nil {
		return
	}
	// A cancelled job or a lost lease fences this worker from publication.
	finish, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	prior := j.State
	j.State, j.Progress, j.Problem = "failed", nil, "conversion_failed"
	switch {
	case errors.Is(err, frontend.ErrPreparedDownloadPolicy):
		j.Problem = "download_not_allowed"
	case errors.Is(err, frontend.ErrPreparedDownloadLimit):
		j.Problem = "download_limit"
	case errors.Is(err, core.ErrSourceChanged), errors.Is(err, core.ErrVersionUnavailable):
		j.Problem = "quality_changed"
	case errors.Is(err, core.ErrDownloadBudget), errors.Is(err, blobcache.ErrTooLarge), errors.Is(err, blobcache.ErrQuotaFull):
		j.Problem = "download_storage_full"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, transcode.ErrDownloadPreempted):
		j.Problem = "resource_capacity"
	}
	if changed, _ := p.finishPrepared(finish, j, prior, nil); changed {
		p.recordPreparedFailure(j)
	}
}

func (p *velaPreparedDownloads) convertPrepared(ctx context.Context, j *preparedJob, req frontend.PreparedDownloadRequest) error {
	for {
		v, err := p.authorizePrepared(ctx, *j, req)
		if err != nil {
			return err
		}
		claimed, err := p.claimPrepared(ctx, j)
		if err != nil {
			return err
		}
		if claimed {
			err = p.encodePrepared(ctx, j, req, v)
			if !errors.Is(err, transcode.ErrDownloadPreempted) {
				return err
			}
			prior := j.State
			next := *j
			next.State, next.Progress = "queued", nil
			if changed, e := p.writePrepared(ctx, p.db, next, prior); e != nil || !changed {
				return err
			}
			*j = next
		}
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (p *velaPreparedDownloads) encodePrepared(ctx context.Context, j *preparedJob, req frontend.PreparedDownloadRequest, viewer *frontend.Viewer) error {
	var kind *core.KindInput
	if j.Title.IsPluginKey() || j.Title.IsLocalFileKey() {
		if p.KindSource == nil {
			return core.ErrNotAvailable
		}
		var err error
		kind, err = p.KindSource(ctx, viewer, j.Title)
		if err != nil {
			return err
		}
	}
	return p.WithSource(ctx, viewer, j.Title, req.Caps, j.ID, j.Release, kind,
		func(source *core.PlaySession, url, revision string) error {
			var match *core.QualityVariant
			variants := p.Encoder.ExplicitVariants(source.Info, req.Caps, req.OriginalPlayback)
			for index := range variants {
				recipe := &variants[index]
				if recipe.Rung == j.Recipe.Rung && recipe.Decision.AudioCodec == j.Recipe.Decision.AudioCodec {
					match = recipe
					break
				}
			}
			if match == nil {
				return core.ErrSourceChanged
			}
			j.Fingerprint = revision
			return p.stagePrepared(ctx, j, req, source, url, *match)
		})
}

func (p *velaPreparedDownloads) stagePrepared(ctx context.Context, j *preparedJob, req frontend.PreparedDownloadRequest, source *core.PlaySession, input string, recipe core.QualityVariant) error {
	info := source.Info
	ns := p.preparedPool()
	part, err := ns.OpenPartial(ctx, j.ID)
	if err != nil {
		return err
	}
	defer part.Close()
	defer part.Discard()
	if info.Duration <= 0 {
		return core.ErrSourceChanged
	}
	// Reserve for the peak mux rate and for faststart rewriting. FFmpeg's
	// file-size guard uses a smaller bound within this reservation.
	maxBytes := int64(float64(recipe.Rung.Bandwidth)*info.Duration.Seconds()/8) + 8<<20
	var out *core.MediaInfo
	phase := func(state string) error {
		next := *j
		next.State, next.Progress = state, nil
		changed, err := p.writePrepared(ctx, p.db, next, j.State)
		if err != nil {
			return err
		}
		if !changed {
			return context.Canceled
		}
		*j = next
		return nil
	}
	err = part.ExternalStage(ctx, maxBytes, maxBytes, func(path string) error {
		var previous time.Time
		var err error
		out, err = p.Encoder.ExplicitDownload(ctx, core.DownloadRemuxRequest{InputURL: input, Info: info,
			ViewerID: j.Viewer, Caps: req.Caps}, recipe, path, maxBytes, phase, func(fraction float64) {
			now := p.serverNow()
			if now.Sub(previous) >= time.Second {
				previous = now
				fraction = min(fraction, 0.999)
				j.Progress = &fraction
				_, _ = p.writePrepared(ctx, p.db, *j, "encoding")
			}
		})
		return err
	})
	if err != nil {
		return err
	}
	if !req.OriginalPlayback.Supports(*out, -1) {
		return core.ErrSourceChanged
	}
	v, err := p.authorizePrepared(ctx, *j, req)
	if err != nil {
		return err
	}
	artifact, err := part.Commit(ctx, j.ID)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, _ = ns.RemoveAlias(cleanup, j.ID)
		}
	}()
	f, err := ns.Open(artifact.Ref)
	if err != nil {
		return err
	}
	defer f.Close()
	digest, err := artifact.Ref.Hash()
	if err != nil {
		return err
	}
	expiry := time.Duration(p.hostConfig().Downloads.Expiry)
	if expiry <= 0 {
		expiry = 24 * time.Hour
	}
	next := *j
	next.State, next.Artifact, next.Size, next.Media = "ready", artifact.Ref, artifact.Size, out
	next.Expires = p.serverNow().Add(expiry).UnixMilli()
	next.ETag = `"sha256-` + digest + `"`
	// Sidecar lookup uses the acquired release's identity and the new MP4's
	// embedded tracks, so the grant never reports a discarded source track.
	subtitleSource := &frontend.OfflineDownloadSource{Release: j.Release, Size: info.Size, Media: *out}
	if source.Resolution != nil {
		subtitleSource.ReleaseName = source.Resolution.Release.Name
	}
	metadata := req.Describe(ctx, v, subtitleSource)
	next.SidecarTracks, next.Sidecars, next.Markers = metadata.SidecarTracks, metadata.Sidecars, metadata.Markers
	published, err = p.finishPrepared(ctx, next, j.State, v)
	if err == nil && !published {
		err = context.Canceled
	}
	return err
}

func (p *velaPreparedDownloads) finishPrepared(ctx context.Context, j preparedJob, prior string, viewer *core.Viewer) (bool, error) {
	tx, err := p.lockPrepared(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	changed, err := p.writePrepared(ctx, tx, j, prior)
	if err != nil || !changed {
		return false, err
	}
	if viewer != nil {
		decision, err := p.quota.ReservePreparedDownload(ctx, tx, viewer, j.Title, j.ID, j.Size, true)
		if err != nil {
			return false, err
		}
		if !decision.Allowed {
			return false, frontend.ErrPreparedDownloadLimit
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM safety_prepared_download_reservations WHERE id=?", j.ID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (p *velaPreparedDownloads) checkPreparedFile(ctx context.Context, j preparedJob) preparedJob {
	if j.State != "ready" || p.needsForwarding(j) {
		return j
	}
	if j.Expires <= p.serverNow().UnixMilli() {
		p.expirePreparedFile(ctx, &j)
		return j
	}
	if p.PoolReady() {
		ref, exists := p.preparedPool().LookupKey(j.ID)
		if !exists || ref != j.Artifact {
			p.expirePreparedFile(ctx, &j)
		}
	}
	return j
}

func (p *velaPreparedDownloads) expirePreparedFile(ctx context.Context, j *preparedJob) {
	j.State = "expired"
	_, _ = p.writePrepared(ctx, p.db, *j, "ready")
}

func (p *velaPreparedDownloads) deletePreparedFile(ctx context.Context, j preparedJob) {
	if j.PoolID != p.PoolID || !p.SharedPool && j.Node != p.Node || !p.PoolReady() {
		return
	}
	removed, err := p.preparedPool().RemoveAlias(ctx, j.ID)
	if removed && err == nil && j.Artifact != "" {
		j.Artifact = ""
		_, _ = p.writePrepared(ctx, p.db, j, j.State)
	}
}

func (p *velaPreparedDownloads) sweepPrepared(ctx context.Context) {
	rows, err := p.db.QueryContext(ctx, "SELECT "+preparedColumns+` FROM vela_download_jobs WHERE
		(state='ready' AND expires<=?) OR state IN ('failed','cancelled','expired')`, p.serverNow().UnixMilli())
	if err != nil {
		return
	}
	var jobs []preparedJob
	for rows.Next() {
		if j, err := scanPrepared(rows); err == nil {
			jobs = append(jobs, j)
		}
	}
	_ = rows.Close()
	for _, j := range jobs {
		if j.State == "ready" {
			if !p.SharedPool && j.Node != p.Node {
				continue
			}
			p.expirePreparedFile(ctx, &j)
		}
		p.deletePreparedFile(ctx, j)
	}
}

// A crash can leave a published cache alias without a job, for example
// after the owning viewer was deleted. New jobs always exist before their
// alias appears, so a missing owner is safe to retire under the pool lease.
func (p *velaPreparedDownloads) reconcilePreparedFiles(ctx context.Context) {
	if !p.PoolReady() {
		return
	}
	ns := p.preparedPool()
	keys, err := ns.AliasKeys(ctx)
	if err != nil {
		return
	}
	for _, key := range keys {
		var id string
		err := p.db.QueryRowContext(ctx, "SELECT id FROM vela_download_jobs WHERE id=?", key).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			_, _ = ns.RemoveAlias(ctx, key)
		}
	}
}
