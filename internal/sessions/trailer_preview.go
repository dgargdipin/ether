package sessions

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
)

type PreviewRequest = frontend.TrailerPreviewRequest
type PreviewResult = frontend.TrailerPreviewResult

// PreviewSource is already cached. Opening it never invokes a resolver.
type PreviewSource struct {
	MIMEType, SourceGeneration string
	Open                       func() (*os.File, error)
	ActivePicture              func() *frontend.ActivePicture
}

var ErrPreviewPreparing = errors.New("preview preparing")

// A preparation has no media grant or playback session. At most four exist,
// each starts on focus and stops on replacement, shutdown or its 90 second bound.
type previewPreparation struct {
	item     core.RatingKey
	extra    core.RatingKey
	device   string
	protocol frontend.Protocol
	language string
	key      string
	done     chan struct{}
	cancel   context.CancelFunc
	load     func() (PreviewSource, error)
	started  bool
	source   PreviewSource
	err      error
	finished time.Time
}

func (b *Broker) previewSource(ctx context.Context, req PreviewRequest, viewer *core.Viewer, title *core.Title, poll bool) (*previewPreparation, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if b.previewPreparations == nil {
		b.previewPreparations = map[int64]*previewPreparation{}
	}
	for id, job := range b.previewPreparations {
		if !job.finished.IsZero() && time.Since(job.finished) > time.Minute {
			delete(b.previewPreparations, id)
		}
	}
	job := b.previewPreparations[viewer.ID]
	if job == nil || job.key != req.IdempotencyKey || job.item != req.Item || job.extra != req.Extra || job.device != req.Device.ID || job.protocol != req.Protocol || job.language != req.Language {
		if poll || job == nil && len(b.previewPreparations) >= 4 {
			b.mu.Unlock()
			return nil, core.ErrNotAvailable
		}
		// Reuse the viewer's worker slot. Rapid refocus replaces only the
		// pending request, even if the running loader is still unwinding.
		start := job == nil || !job.finished.IsZero()
		if job != nil {
			job.cancel()
			if !job.started {
				job.err = core.ErrNotAvailable
				close(job.done)
			}
		}
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		job = &previewPreparation{item: req.Item, extra: req.Extra, device: req.Device.ID, protocol: req.Protocol, language: req.Language, key: req.IdempotencyKey, done: make(chan struct{}), cancel: cancel}
		job.load = func() (PreviewSource, error) {
			if err := workCtx.Err(); err != nil {
				return PreviewSource{}, err
			}
			if req.Extra != 0 {
				return b.deps.ExtraSource(workCtx, viewer, title, req.Extra, req.Language)
			}
			return b.deps.PreviewSource(workCtx, viewer, title, req.Language)
		}
		b.previewPreparations[viewer.ID] = job
		if start {
			job.started = true
			b.previewWG.Add(1)
			go b.runPreviewPreparation(viewer.ID, job)
		}
	}
	b.mu.Unlock()
	if poll {
		select {
		case <-job.done:
			return job, job.err
		default:
			return nil, ErrPreviewPreparing
		}
	}
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-job.done:
		return job, job.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		b.mu.Lock()
		current := b.previewPreparations[viewer.ID] == job
		b.mu.Unlock()
		if !current {
			return nil, core.ErrNotAvailable
		}
		return nil, ErrPreviewPreparing
	}
}

func (b *Broker) runPreviewPreparation(viewer int64, job *previewPreparation) {
	defer b.previewWG.Done()
	for {
		source, err := job.load()
		job.cancel()
		b.mu.Lock()
		job.source, job.err, job.finished, job.load = source, err, time.Now(), nil
		close(job.done)
		next := b.previewPreparations[viewer]
		if next == job || next == nil {
			if next == job && err != nil {
				delete(b.previewPreparations, viewer)
			}
			b.mu.Unlock()
			return
		}
		next.started = true
		b.mu.Unlock()
		job = next
	}
}

type previewSession struct {
	lifetime   context.Context
	cancel     context.CancelFunc
	public     frontend.Session
	grant      frontend.TrailerPreviewGrant
	token, key string
	extra      core.RatingKey
	caps       core.ClientCaps
	source     PreviewSource
}

// TrailerPreview has a separate lightweight allowance: one per viewer, at most
// 128 grants and 4 pending requests per broker. It never reserves feature-film
// stream/encoder slots, warms releases, or calls progress/history callbacks.
// Focus starts bounded preparation only when needed. Slow preparation returns
// preparing quickly; no grant exists until a fresh request rechecks policy.
func (b *Broker) TrailerPreview(ctx context.Context, req PreviewRequest) (PreviewResult, error) {
	req.Extra = 0
	return b.trailerSession(ctx, req, "preview", false)
}

// TrailerPreviewStatus can consume completed preparation, but never starts or replaces it.
func (b *Broker) TrailerPreviewStatus(ctx context.Context, req PreviewRequest) (PreviewResult, error) {
	req.Extra = 0
	return b.trailerSession(ctx, req, "preview", true)
}

func (b *Broker) ExtraPlayback(ctx context.Context, req PreviewRequest) (PreviewResult, error) {
	if !b.ExtraPlaybackAvailable() {
		return PreviewResult{State: "unavailable", Reason: "feature_unavailable"}, nil
	}
	extra, ok := b.deps.ExtraLookup(req.Item)
	if !ok || extra.Key != req.Item || extra.ParentKey == 0 || (extra.Kind != "trailer" && extra.Kind != "teaser") {
		return PreviewResult{State: "unavailable", Reason: "trailer_unavailable"}, nil
	}
	req.Extra, req.Item = req.Item, extra.ParentKey
	return b.trailerSession(ctx, req, "playback", false)
}

func (b *Broker) trailerSession(ctx context.Context, req PreviewRequest, purpose string, poll bool) (PreviewResult, error) {
	unavailable := PreviewResult{State: "unavailable", Reason: "trailer_unavailable"}
	if req.Protocol == "" || req.Device.ID == "" || len(req.Device.ID) > 256 || req.IdempotencyKey == "" || len(req.IdempotencyKey) > 256 || req.Item == 0 {
		return unavailable, core.ErrUnauthorized
	}
	viewer, err := b.viewer(ctx, req.Viewer)
	if err != nil {
		return unavailable, err
	}
	viewer, err = b.confirm(ctx, viewer, req.Caps)
	if err != nil {
		return unavailable, err
	}
	title, err := b.deps.Lookup(core.WithLiveApp(ctx, string(req.Protocol)), viewer, req.Device, req.Item)
	if err != nil {
		return unavailable, err
	}
	if title == nil || title.Key != req.Item || (!title.Released.IsZero() && title.Released.After(b.deps.Now())) || b.deps.PreviewSource == nil {
		return unavailable, nil
	}
	b.mu.Lock()
	if b.previews == nil {
		b.previews = make(map[string]previewSession)
	}
	b.prunePreviewsLocked()
	if b.closed {
		b.mu.Unlock()
		return unavailable, core.ErrNotAvailable
	}
	if ready := b.previewGrantLocked(viewer.ID, req, purpose); ready != nil {
		b.mu.Unlock()
		return PreviewResult{State: "ready", Grant: ready}, nil
	}
	// A new focus relinquishes the previous grant before any cold work.
	for id, old := range b.previews {
		if !poll && old.public.ViewerID == viewer.ID && old.grant.Purpose == purpose {
			old.cancel()
			delete(b.previews, id)
		}
	}
	b.mu.Unlock()
	job, err := b.previewSource(ctx, req, viewer, title, poll)
	if errors.Is(err, ErrPreviewPreparing) {
		return PreviewResult{State: "preparing", RetryAfterSeconds: 1}, nil
	}
	if err != nil || job.source.Open == nil || job.source.SourceGeneration == "" {
		if ctx.Err() != nil {
			return unavailable, ctx.Err()
		}
		return unavailable, nil
	}
	source := job.source
	// Reconfirm membership and playback policy after a potentially slow download.
	viewer, err = b.viewer(ctx, viewer)
	if err != nil {
		return unavailable, err
	}
	viewer, err = b.confirm(ctx, viewer, req.Caps)
	if err != nil {
		return unavailable, err
	}
	title, err = b.deps.Lookup(core.WithLiveApp(ctx, string(req.Protocol)), viewer, req.Device, req.Item)
	if err != nil {
		return unavailable, err
	}
	if title == nil || title.Key != req.Item || (!title.Released.IsZero() && title.Released.After(b.deps.Now())) {
		return unavailable, nil
	}
	if err = ctx.Err(); err != nil {
		return unavailable, err
	}
	id, token := rand.Text(), rand.Text()
	lifetimeLimit := 2 * time.Minute
	if purpose == "playback" {
		lifetimeLimit = 2 * time.Hour
	}
	grant := frontend.TrailerPreviewGrant{SessionID: id, URL: "/sessions/media/" + id + "/" + token + "/preview.mp4", MIMEType: source.MIMEType, ExpiresAt: b.deps.Now().Add(lifetimeLimit), Purpose: purpose, SourceGeneration: 1, SeekGeneration: 1}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return unavailable, core.ErrNotAvailable
	}
	b.prunePreviewsLocked()
	if b.previewPreparations[viewer.ID] != job {
		if ready := b.previewGrantLocked(viewer.ID, req, purpose); ready != nil {
			return PreviewResult{State: "ready", Grant: ready}, nil
		}
		return unavailable, nil
	}
	for sid, s := range b.previews {
		if s.public.ViewerID == viewer.ID && s.grant.Purpose == purpose {
			s.cancel()
			delete(b.previews, sid)
		}
	}
	if len(b.previews) >= 128 {
		return unavailable, nil
	}
	delete(b.previewPreparations, viewer.ID)
	lifetime, cancel := context.WithCancel(context.Background())
	b.previews[id] = previewSession{lifetime: lifetime, cancel: cancel, public: frontend.Session{ID: id, MediaPath: grant.URL, Protocol: req.Protocol, ViewerID: viewer.ID, Device: req.Device, Item: req.Item, StartedAt: b.deps.Now(), PlayMethod: "DirectPlay", Purpose: purpose}, extra: req.Extra, grant: grant, token: token, key: req.IdempotencyKey, caps: req.Caps, source: source}
	return PreviewResult{State: "ready", Grant: previewGrantWithPicture(grant, source, req.Protocol)}, nil
}

// previewGrantLocked reuses an authorized idempotent grant while its bytes
// are still available, including when concurrent polls finish together.
func (b *Broker) previewGrantLocked(viewer int64, req PreviewRequest, purpose string) *frontend.TrailerPreviewGrant {
	for _, s := range b.previews {
		if s.public.ViewerID != viewer || s.public.Device.ID != req.Device.ID || s.public.Protocol != req.Protocol ||
			s.public.Item != req.Item || s.extra != req.Extra || s.grant.Purpose != purpose || s.key != req.IdempotencyKey {
			continue
		}
		file, err := s.source.Open()
		if err == nil {
			file.Close()
			return previewGrantWithPicture(s.grant, s.source, req.Protocol)
		}
		s.cancel()
		delete(b.previews, s.public.ID)
	}
	return nil
}

func previewGrantWithPicture(grant frontend.TrailerPreviewGrant, source PreviewSource, protocol frontend.Protocol) *frontend.TrailerPreviewGrant {
	if protocol == "vela" && grant.Purpose == "preview" && source.ActivePicture != nil {
		grant.ActivePicture = source.ActivePicture()
	}
	return &grant
}

func (b *Broker) prunePreviewsLocked() {
	for id, s := range b.previews {
		if !b.deps.Now().Before(s.grant.ExpiresAt) {
			s.cancel()
			delete(b.previews, id)
		}
	}
}

func (b *Broker) previewControl(ctx context.Context, a frontend.SessionAccess, id string, stop bool) (bool, error) {
	b.mu.Lock()
	s, ok := b.previews[id]
	b.mu.Unlock()
	if !ok {
		return false, nil
	}
	v, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return true, err
	}
	owner := a.Owner && v.IsOwner && !v.Delegated
	if !owner && (a.Owner || v.ID != s.public.ViewerID || a.Protocol != s.public.Protocol || a.Device.ID == "" || a.Device.ID != s.public.Device.ID) {
		return true, core.ErrUnauthorized
	}
	if stop {
		b.mu.Lock()
		s.cancel()
		delete(b.previews, id)
		b.mu.Unlock()
	} else if !b.deps.Now().Before(s.grant.ExpiresAt) || s.lifetime.Err() != nil {
		return true, core.ErrNotFound
	}
	return true, nil
}
func (b *Broker) servePreview(protocol frontend.Protocol, access *frontend.SessionAccess, w http.ResponseWriter, r *http.Request) bool {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/sessions/media/"), "/")
	if len(parts) != 3 {
		return false
	}
	b.mu.Lock()
	s, ok := b.previews[parts[0]]
	b.mu.Unlock()
	if !ok {
		return false
	}
	deny := func() { http.NotFound(w, r) }
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || parts[2] != "preview.mp4" || !b.deps.Now().Before(s.grant.ExpiresAt) || subtle.ConstantTimeCompare([]byte(parts[1]), []byte(s.token)) != 1 || (protocol != "" && protocol != s.public.Protocol) {
		deny()
		return true
	}
	if access != nil && (access.Owner || access.Viewer == nil || access.Viewer.ID != s.public.ViewerID || access.Protocol != s.public.Protocol || access.Device.ID != s.public.Device.ID) {
		deny()
		return true
	}
	viewer, err := b.viewer(r.Context(), &core.Viewer{ID: s.public.ViewerID})
	if err != nil {
		deny()
		return true
	}
	if viewer, err = b.confirmCurrent(r.Context(), viewer, s.caps); err != nil {
		deny()
		return true
	}
	lookup := b.deps.CurrentMediaLookup
	if lookup == nil {
		lookup = b.deps.MediaLookup
	}
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	title, err := lookup(core.WithLiveApp(r.Context(), string(s.public.Protocol)), viewer, s.public.Device, s.public.Item)
	if err != nil || title == nil || title.Key != s.public.Item || (!title.Released.IsZero() && title.Released.After(b.deps.Now())) {
		deny()
		return true
	}
	file, err := s.source.Open()
	if err != nil {
		deny()
		return true
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		deny()
		return true
	}
	b.mu.Lock()
	_, current := b.previews[parts[0]]
	b.mu.Unlock()
	if !current {
		deny()
		return true
	}
	ctx, cancel := context.WithDeadline(r.Context(), s.grant.ExpiresAt)
	defer cancel()
	done := context.AfterFunc(s.lifetime, cancel)
	defer done()
	w.Header().Set("Content-Type", s.grant.MIMEType)
	w.Header().Set("Cache-Control", "private, no-store")
	rangefile.Serve(w, r.WithContext(ctx), "preview.mp4", cmp.Or(s.source.SourceGeneration, filepath.Base(file.Name())), info.Size(), info.ModTime(), previewReadSeeker{File: file, ctx: ctx})
	return true
}

func (s surface) TrailerPreviewStatus(ctx context.Context, r frontend.TrailerPreviewRequest) (frontend.TrailerPreviewResult, error) {
	if r.Protocol != s.protocol {
		return frontend.TrailerPreviewResult{}, core.ErrUnauthorized
	}
	if p, ok := s.broker.(frontend.TrailerPreviewStatuses); ok {
		return p.TrailerPreviewStatus(ctx, r)
	}
	return frontend.TrailerPreviewResult{State: "unavailable", Reason: "unsupported"}, nil
}

func (s surface) TrailerPreview(ctx context.Context, r frontend.TrailerPreviewRequest) (frontend.TrailerPreviewResult, error) {
	if r.Protocol != s.protocol {
		return frontend.TrailerPreviewResult{}, core.ErrUnauthorized
	}
	if p, ok := s.broker.(frontend.TrailerPreviews); ok {
		return p.TrailerPreview(ctx, r)
	}
	return frontend.TrailerPreviewResult{State: "unavailable", Reason: "unsupported"}, nil
}

type previewReadSeeker struct {
	*os.File
	ctx context.Context
}

func (f previewReadSeeker) Read(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	return f.File.Read(p)
}

func (b *Broker) TrailerPreviewAvailable() bool {
	return b.deps.PreviewSource != nil && (b.deps.PreviewAvailable == nil || b.deps.PreviewAvailable())
}
func (s surface) TrailerPreviewAvailable() bool {
	if p, ok := s.broker.(frontend.TrailerPreviewAvailability); ok {
		return p.TrailerPreviewAvailable()
	}
	return false
}

func (b *Broker) ExtraPlaybackAvailable() bool {
	return b.TrailerPreviewAvailable() && b.deps.ExtraLookup != nil && b.deps.ExtraSource != nil
}
func (s surface) ExtraPlaybackAvailable() bool {
	p, ok := s.broker.(frontend.ExtraPlaybacks)
	return ok && p.ExtraPlaybackAvailable()
}
func (s surface) ExtraPlayback(ctx context.Context, r frontend.TrailerPreviewRequest) (frontend.TrailerPreviewResult, error) {
	if r.Protocol != s.protocol {
		return frontend.TrailerPreviewResult{}, core.ErrUnauthorized
	}
	if p, ok := s.broker.(frontend.ExtraPlaybacks); ok {
		return p.ExtraPlayback(ctx, r)
	}
	return frontend.TrailerPreviewResult{State: "unavailable", Reason: "unsupported"}, nil
}
