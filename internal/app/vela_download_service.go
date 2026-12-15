package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const preparedLease = time.Minute

type velaPreparedDownloadDeps struct {
	Pool       *blobcache.Cache
	PoolReady  func() bool
	Node       string
	PoolID     string
	SharedPool bool
	Encoder    *transcode.DownloadRemuxer
	WithSource func(context.Context, *core.Viewer, core.RatingKey, core.ClientCaps, string, string, *core.KindInput, func(*core.PlaySession, string, string) error) error
	KindSource func(context.Context, *core.Viewer, core.RatingKey) (*core.KindInput, error)
	Viewer     func(context.Context, int64) (*core.Viewer, error)
	Forward    func(http.ResponseWriter, *http.Request, string) bool
	ReachNode  func(context.Context, string) bool
	Failure    func(core.RatingKey, int64, string, string, string)
}

type velaPreparedDownloads struct {
	velaPreparedDownloadDeps
	db         *sql.DB
	quota      surfaceViewerPolicy
	hostConfig func() frontend.HostConfig
	now        func() time.Time
	ctx        context.Context
	stop       context.CancelFunc
	boot       string
	mu         sync.Mutex
	cancel     map[string]context.CancelFunc
	wg         sync.WaitGroup
	closed     bool
}

func (a *App) mountVelaPreparedDownloads(ctx context.Context, deps *velaPreparedDownloadDeps, hostConfig func() frontend.HostConfig, now func() time.Time) (frontend.PreparedDownloads, error) {
	var token [24]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(ctx)
	p := &velaPreparedDownloads{
		velaPreparedDownloadDeps: *deps,
		db:                       a.db, quota: surfaceViewerPolicy{app: a}, hostConfig: hostConfig, now: now,
		ctx: ctx, stop: stop, boot: base64.RawURLEncoding.EncodeToString(token[:]),
		cancel: make(map[string]context.CancelFunc),
	}
	p.maintainPrepared(ctx, true)
	p.sweepPrepared(ctx)
	p.reconcilePreparedFiles(ctx)
	p.wg.Go(func() {
		timer := time.NewTicker(20 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				p.maintainPrepared(ctx, false)
				p.sweepPrepared(ctx)
			}
		}
	})
	return p, nil
}

func (p *velaPreparedDownloads) Close() {
	p.stop()
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *velaPreparedDownloads) Available() bool {
	return p.PoolReady != nil && p.PoolReady() && p.Encoder.ExplicitAvailable()
}

func (p *velaPreparedDownloads) Variants(info frontend.MediaInfo, caps frontend.ClientCaps, offline *frontend.OriginalPlaybackCapabilities) []frontend.PreparedDownloadVariant {
	return p.Encoder.ExplicitVariants(info, caps, offline)
}

func (p *velaPreparedDownloads) serverNow() time.Time {
	if p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

func (p *velaPreparedDownloads) preparedPool() *blobcache.Namespace {
	budget := p.hostConfig().Downloads.DiskBudgetBytes
	if budget <= 0 {
		budget = 20 << 30
	}
	return p.Pool.Namespace("vela-prepared-downloads", blobcache.Quota{MaxBytes: budget})
}

func (p *velaPreparedDownloads) recordPreparedFailure(j preparedJob) {
	if p.Failure != nil {
		p.Failure(j.Title, j.Viewer, j.ID, j.Problem, j.Name)
	}
}

func (p *velaPreparedDownloads) ByID(ctx context.Context, id string, viewer int64, device string) (frontend.PreparedDownloadJob, error) {
	j, err := p.preparedByID(ctx, id, viewer, device)
	return p.job(j, err)
}

func (p *velaPreparedDownloads) ByKey(ctx context.Context, key string, viewer int64, device string) (frontend.PreparedDownloadJob, error) {
	j, err := p.preparedByKey(ctx, key, viewer, device)
	return p.job(j, err)
}

func (p *velaPreparedDownloads) job(j preparedJob, err error) (frontend.PreparedDownloadJob, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return nil, frontend.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &velaPreparedJob{service: p, job: j}, nil
}

func (p *velaPreparedDownloads) Create(ctx context.Context, viewer *frontend.Viewer, req frontend.PreparedDownloadRequest) (frontend.PreparedDownloadJob, error) {
	now := p.serverNow()
	j := preparedJob{
		ID: req.ID, Viewer: viewer.ID, Device: req.Device, Key: req.Key, Digest: req.Digest,
		Title: req.Title.Key, Node: p.Node, Boot: p.boot, State: "queued", Created: now.UnixMilli(), Changed: now.UnixMilli(),
		preparedPayload: preparedPayload{
			Version: req.Version, Release: req.Release, Name: req.Title.Title, PoolID: p.PoolID,
			Recipe: req.Recipe, Estimate: req.Estimate, Remote: req.Caps.Remote, Delegated: viewer.Delegated,
		},
	}
	accepted, err := p.insertPrepared(ctx, j, viewer)
	if err != nil || !accepted {
		return nil, err
	}
	p.mu.Lock()
	if !p.closed {
		jobCtx, cancel := context.WithTimeout(p.ctx, 6*time.Hour)
		p.cancel[j.ID] = cancel
		p.wg.Go(func() {
			defer cancel()
			defer func() {
				p.mu.Lock()
				delete(p.cancel, j.ID)
				p.mu.Unlock()
			}()
			p.runPrepared(jobCtx, j, req)
		})
	}
	p.mu.Unlock()
	return p.job(j, nil)
}

func (p *velaPreparedDownloads) authorizePrepared(ctx context.Context, j preparedJob, req frontend.PreparedDownloadRequest) (*frontend.Viewer, error) {
	v, err := p.Viewer(ctx, j.Viewer)
	if err != nil || v == nil {
		return nil, frontend.ErrPreparedDownloadPolicy
	}
	if j.Delegated {
		who := *v
		who.Delegated = true
		v = &who
	}
	return req.Authorize(ctx, v, j.info())
}

type velaPreparedJob struct {
	service *velaPreparedDownloads
	job     preparedJob
}

func (j preparedJob) info() frontend.PreparedDownloadInfo {
	return frontend.PreparedDownloadInfo{
		ID: j.ID, Device: j.Device, Digest: j.Digest, State: j.State, Viewer: j.Viewer, Title: j.Title, Expires: j.Expires,
		Version: j.Version, Release: j.Release, Name: j.Name, ETag: j.ETag, Problem: j.Problem,
		Remote: j.Remote, Rung: j.Recipe.Rung, Progress: j.Progress, Size: j.Size, Media: j.Media,
		PreparedDownloadMetadata: frontend.PreparedDownloadMetadata{Sidecars: j.Sidecars, SidecarTracks: j.SidecarTracks, Markers: j.Markers},
	}
}

func (h *velaPreparedJob) Info() frontend.PreparedDownloadInfo { return h.job.info() }

func (h *velaPreparedJob) Check(ctx context.Context) {
	h.job = h.service.checkPreparedFile(ctx, h.job)
}

func (h *velaPreparedJob) Cancel(ctx context.Context) error {
	p, j := h.service, h.job
	if j.State != "cancelled" {
		if err := p.cancelPreparedJob(ctx, j.ID); err != nil {
			return err
		}
	}
	p.mu.Lock()
	if cancel := p.cancel[j.ID]; cancel != nil {
		cancel()
	}
	p.mu.Unlock()
	j.State, j.Progress = "cancelled", nil
	p.deletePreparedFile(ctx, j)
	h.job = j
	return nil
}

func (h *velaPreparedJob) CanReach(ctx context.Context) bool {
	p, j := h.service, h.job
	if !h.NeedsForwarding() {
		return j.PoolID == p.PoolID && p.PoolReady()
	}
	return p.ReachNode != nil && p.ReachNode(ctx, j.Node)
}

func (h *velaPreparedJob) NeedsForwarding() bool {
	return h.service.needsForwarding(h.job)
}

func (p *velaPreparedDownloads) needsForwarding(j preparedJob) bool {
	return j.Node != p.Node && (!p.SharedPool || j.PoolID != p.PoolID)
}

type forwardedVelaDownloadKey struct{}

func (h *velaPreparedJob) Forward(w http.ResponseWriter, r *http.Request) bool {
	p := h.service
	return r.Context().Value(forwardedVelaDownloadKey{}) == nil && p.Forward != nil && p.Forward(w, r, h.job.Node)
}

func (h *velaPreparedJob) Open() (frontend.PreparedDownloadFile, error) {
	p, j := h.service, h.job
	if j.PoolID != p.PoolID {
		return nil, frontend.ErrNotFound
	}
	f, err := p.preparedPool().OpenByKey(j.ID)
	if err != nil {
		return nil, err
	}
	if f.Size() != j.Size {
		f.Close()
		return nil, frontend.ErrNotFound
	}
	return f, nil
}

func (h *velaPreparedJob) RecordReadFailure() {
	j := h.job
	j.Problem = "conversion_failed"
	h.service.recordPreparedFailure(j)
}
