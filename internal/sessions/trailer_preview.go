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

// PreviewSource opens cached bytes or relays an explicitly requested trailer.
type PreviewSource struct {
	MIMEType, SourceGeneration string
	Open                       func() (*os.File, error)
	Serve                      http.HandlerFunc
	ActivePicture              func() *frontend.ActivePicture
}

var ErrPreviewPreparing = errors.New("preview preparing")

type previewSlot struct {
	viewer   int64
	protocol frontend.Protocol
	device   string
	purpose  string
}

type previewIdentity struct {
	slot        previewSlot
	item, extra core.RatingKey
	language    string
	key         string
}

func trailerIdentity(viewer int64, req PreviewRequest, purpose string) previewIdentity {
	return previewIdentity{
		slot: previewSlot{viewer: viewer, protocol: req.Protocol, device: req.Device.ID, purpose: purpose},
		item: req.Item, extra: req.Extra, key: req.IdempotencyKey,
		language: strings.ToLower(strings.TrimSpace(req.Language)),
	}
}

// A preparation has no media grant or playback session. At most four exist,
// each starts on focus and stops on replacement, shutdown or its 90 second bound.
type previewPreparation struct {
	identity previewIdentity
	done     chan struct{}
	cancel   context.CancelFunc
	load     func() (PreviewSource, error)
	started  bool
	source   PreviewSource
	err      error
	finished time.Time
}

func (b *Broker) previewSource(ctx context.Context, viewer *core.Viewer, title *core.Title, identity previewIdentity, poll bool) (*previewPreparation, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	slot := identity.slot
	if !poll {
		if b.previewPreparations == nil {
			b.previewPreparations = make(map[previewSlot]*previewPreparation)
		}
		for slot, job := range b.previewPreparations {
			if !job.finished.IsZero() && time.Since(job.finished) > time.Minute {
				delete(b.previewPreparations, slot)
			}
		}
	}
	job := b.previewPreparations[slot]
	if job == nil || job.identity != identity {
		if poll || job == nil && len(b.previewPreparations) >= 4 {
			b.mu.Unlock()
			return nil, core.ErrNotAvailable
		}
		// Reuse the device's worker slot. Rapid refocus replaces only the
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
		job = &previewPreparation{identity: identity, done: make(chan struct{}), cancel: cancel}
		job.load = func() (PreviewSource, error) {
			for {
				if err := workCtx.Err(); err != nil {
					return PreviewSource{}, err
				}
				var source PreviewSource
				var err error
				if identity.extra != 0 {
					source, err = b.deps.ExtraSource(workCtx, viewer, title, identity.extra, identity.language)
				} else {
					source, err = b.deps.PreviewSource(workCtx, viewer, title, identity.language)
				}
				if !errors.Is(err, ErrPreviewPreparing) {
					return source, err
				}
				// Cache contention is transient. Keep the original focus job
				// alive until it resolves, is replaced, or reaches its deadline.
				timer := time.NewTimer(time.Second)
				select {
				case <-workCtx.Done():
					timer.Stop()
					return PreviewSource{}, workCtx.Err()
				case <-timer.C:
				}
			}
		}
		b.previewPreparations[slot] = job
		if start {
			job.started = true
			b.previewWG.Add(1)
			go b.runPreviewPreparation(slot, job)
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
		current := b.previewPreparations[slot] == job
		b.mu.Unlock()
		if !current {
			return nil, core.ErrNotAvailable
		}
		return nil, ErrPreviewPreparing
	}
}

func (b *Broker) runPreviewPreparation(slot previewSlot, job *previewPreparation) {
	defer b.previewWG.Done()
	for {
		source, err := job.load()
		job.cancel()
		b.mu.Lock()
		job.source, job.err, job.finished, job.load = source, err, time.Now(), nil
		close(job.done)
		next := b.previewPreparations[slot]
		if next == job || next == nil {
			if next == job && err != nil {
				delete(b.previewPreparations, slot)
			}
			b.mu.Unlock()
			return
		}
		next.started = true
		b.mu.Unlock()
		job = next
	}
}

const (
	previewIdleTimeout = 2 * time.Minute
	previewMaxLifetime = 10 * time.Minute
	maxEndedPreviews   = 512
)

type previewSession struct {
	lifetime      context.Context
	cancel        context.CancelFunc
	public        frontend.Session
	grant         frontend.TrailerPreviewGrant
	token         string
	identity      previewIdentity
	caps          core.ClientCaps
	source        PreviewSource
	idleUntil     time.Time
	readers       int
	title, viewer string
}

type endedPreview struct {
	session frontend.Session
	token   string
	until   time.Time
}

func (s previewSession) expired(now time.Time) bool {
	return !now.Before(s.grant.ExpiresAt) || (s.readers == 0 && !s.idleUntil.IsZero() && !now.Before(s.idleUntil))
}

// TrailerPreview has a separate lightweight allowance: one per viewer and device,
// at most 128 grants and 4 pending requests per broker. It never reserves feature-film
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
	if title == nil || title.Key != req.Item || b.titleUnreleased(ctx, title) || b.deps.PreviewSource == nil {
		return unavailable, nil
	}
	identity := trailerIdentity(viewer.ID, req, purpose)
	b.mu.Lock()
	if b.previews == nil {
		b.previews = make(map[string]previewSession)
	}
	b.prunePreviewsLocked()
	if b.closed {
		b.mu.Unlock()
		return unavailable, core.ErrNotAvailable
	}
	if ready := b.previewGrantLocked(identity); ready != nil {
		b.mu.Unlock()
		return PreviewResult{State: "ready", Grant: ready}, nil
	}
	// A new focus relinquishes the previous grant before any cold work.
	for id, old := range b.previews {
		if !poll && old.identity.slot == identity.slot {
			b.retirePreviewLocked(id, old)
		}
	}
	b.mu.Unlock()
	job, err := b.previewSource(ctx, viewer, title, identity, poll)
	if errors.Is(err, ErrPreviewPreparing) {
		return PreviewResult{State: "preparing", RetryAfterSeconds: 1}, nil
	}
	if err != nil || (job.source.Open == nil && job.source.Serve == nil) || job.source.SourceGeneration == "" {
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
	if title == nil || title.Key != req.Item || b.titleUnreleased(ctx, title) {
		return unavailable, nil
	}
	if err = ctx.Err(); err != nil {
		return unavailable, err
	}
	id, token := rand.Text(), rand.Text()
	lifetimeLimit := previewMaxLifetime
	if purpose == "playback" {
		lifetimeLimit = 2 * time.Hour
	}
	now := b.deps.Now()
	grant := frontend.TrailerPreviewGrant{SessionID: id, URL: "/sessions/media/" + id + "/" + token + "/preview.mp4", MIMEType: source.MIMEType, ExpiresAt: now.Add(lifetimeLimit), Purpose: purpose, SourceGeneration: 1, SeekGeneration: 1}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return unavailable, core.ErrNotAvailable
	}
	b.prunePreviewsLocked()
	if b.previewPreparations[identity.slot] != job {
		if ready := b.previewGrantLocked(identity); ready != nil {
			return PreviewResult{State: "ready", Grant: ready}, nil
		}
		return unavailable, nil
	}
	for sid, s := range b.previews {
		if s.identity.slot == identity.slot {
			b.retirePreviewLocked(sid, s)
		}
	}
	if len(b.previews) >= 128 {
		return unavailable, nil
	}
	delete(b.previewPreparations, identity.slot)
	lifetime, cancel := context.WithCancel(context.Background())
	var idleUntil time.Time
	if purpose == "preview" {
		idleUntil = now.Add(previewIdleTimeout)
	}
	b.previews[id] = previewSession{title: title.Title, viewer: viewer.Username, idleUntil: idleUntil, lifetime: lifetime, cancel: cancel, public: frontend.Session{ID: id, MediaPath: grant.URL, Protocol: req.Protocol, ViewerID: viewer.ID, Device: req.Device, Item: req.Item, StartedAt: now, PlayMethod: "DirectPlay", Purpose: purpose}, identity: identity, grant: grant, token: token, caps: req.Caps, source: source}
	return PreviewResult{State: "ready", Grant: previewGrantWithPicture(grant, source)}, nil
}

// previewGrantLocked reuses an authorized idempotent grant while its bytes
// are still available, including when concurrent polls finish together.
func (b *Broker) previewGrantLocked(identity previewIdentity) *frontend.TrailerPreviewGrant {
	for _, s := range b.previews {
		if s.identity != identity {
			continue
		}
		if s.source.Serve != nil {
			return previewGrantWithPicture(s.grant, s.source)
		}
		file, err := s.source.Open()
		if err == nil {
			file.Close()
			return previewGrantWithPicture(s.grant, s.source)
		}
		b.retirePreviewLocked(s.public.ID, s)
	}
	return nil
}

func previewGrantWithPicture(grant frontend.TrailerPreviewGrant, source PreviewSource) *frontend.TrailerPreviewGrant {
	if source.ActivePicture != nil {
		grant.ActivePicture = source.ActivePicture()
	}
	return &grant
}

func (b *Broker) retirePreviewLocked(id string, s previewSession) {
	s.cancel()
	b.stopShortMedia(id)
	delete(b.previews, id)
	if s.grant.Purpose != "preview" {
		return
	}
	if b.endedPreviews == nil {
		b.endedPreviews = make(map[string]endedPreview)
	}
	if len(b.endedPreviews) >= maxEndedPreviews {
		var oldestID string
		var oldest time.Time
		for key, ended := range b.endedPreviews {
			if oldestID == "" || ended.until.Before(oldest) {
				oldestID, oldest = key, ended.until
			}
		}
		delete(b.endedPreviews, oldestID)
	}
	b.endedPreviews[id] = endedPreview{session: s.public, token: s.token, until: b.deps.Now().Add(frontend.PreviewEndGrace)}
}

func (b *Broker) prunePreviewsLocked() {
	now := b.deps.Now()
	for id, ended := range b.endedPreviews {
		if !now.Before(ended.until) {
			delete(b.endedPreviews, id)
		}
	}
	for id, s := range b.previews {
		if s.expired(now) {
			b.retirePreviewLocked(id, s)
		}
	}
}

func previewMediaMatches(s frontend.Session, token, supplied string, protocol frontend.Protocol, access *frontend.SessionAccess) bool {
	return subtle.ConstantTimeCompare([]byte(supplied), []byte(token)) == 1 &&
		(protocol == "" || protocol == s.Protocol) &&
		(access == nil || (!access.Owner && access.Viewer != nil && access.Viewer.ID == s.ViewerID &&
			access.Protocol == s.Protocol && access.Device.ID == s.Device.ID))
}

func serveEndedPreview(w http.ResponseWriter) {
	// Vela's Android data source reads an empty 2xx response as EOF. A 200
	// would attempt to skip to the range offset. A 205 carries an explicit
	// zero length, including for requests that specified a bounded range.
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusResetContent)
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
		if current, exists := b.previews[id]; exists {
			b.retirePreviewLocked(id, current)
		}
		b.mu.Unlock()
	} else if s.expired(b.deps.Now()) || s.lifetime.Err() != nil {
		return true, core.ErrNotFound
	}
	return true, nil
}
func (b *Broker) servePreview(protocol frontend.Protocol, access *frontend.SessionAccess, w http.ResponseWriter, r *http.Request) bool {
	path, ok := strings.CutPrefix(r.URL.Path, "/sessions/media/")
	if !ok {
		return false
	}
	parts := strings.Split(path, "/")
	if len(parts) != 3 || parts[2] != "preview.mp4" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	id := parts[0]
	b.mu.Lock()
	s, ok := b.previews[id]
	if ok && s.expired(b.deps.Now()) {
		b.retirePreviewLocked(id, s)
		ok = false
	}
	ended := b.endedPreviews[id]
	b.mu.Unlock()
	deny := func() { http.NotFound(w, r) }
	if !ok {
		if !b.deps.Now().Before(ended.until) {
			return false
		}
		if previewMediaMatches(ended.session, ended.token, parts[1], protocol, access) {
			serveEndedPreview(w)
		} else {
			deny()
		}
		return true
	}
	if !previewMediaMatches(s.public, s.token, parts[1], protocol, access) {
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
	if err != nil || title == nil || title.Key != s.public.Item || b.titleUnreleased(r.Context(), title) {
		deny()
		return true
	}
	b.mu.Lock()
	current, exists := b.previews[id]
	now := b.deps.Now()
	if exists && current.expired(now) {
		b.retirePreviewLocked(id, current)
		exists = false
	}
	if !exists {
		b.mu.Unlock()
		if s.grant.Purpose == "preview" {
			serveEndedPreview(w)
		} else {
			deny()
		}
		return true
	}
	if s.grant.Purpose == "preview" && r.Method == http.MethodGet {
		current.readers++
		current.idleUntil = now.Add(previewIdleTimeout)
		b.previews[id] = current
		defer b.finishPreviewRead(id)
	}
	b.mu.Unlock()
	ctx, cancel := context.WithDeadline(r.Context(), s.grant.ExpiresAt)
	defer cancel()
	done := context.AfterFunc(s.lifetime, cancel)
	defer done()
	w.Header().Set("Content-Type", s.grant.MIMEType)
	w.Header().Set("Cache-Control", "private, no-store")
	caps := s.caps
	caps.Protocol = s.public.Protocol
	row := core.PlaySession{
		ID: id, UserID: s.public.ViewerID, ClientID: s.public.Device.ID, Client: caps,
		Key: s.public.Item, TitleName: s.title, Username: s.viewer, StartedAt: s.public.StartedAt,
	}
	w, r, finish := b.trackShortMedia(w, r.WithContext(ctx), row, s.lifetime)
	defer finish()
	if s.source.Serve != nil {
		s.source.Serve(w, r)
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
	rangefile.Serve(w, r, "preview.mp4", cmp.Or(s.source.SourceGeneration, filepath.Base(file.Name())), info.Size(), info.ModTime(), previewReadSeeker{File: file, ctx: r.Context()})
	return true
}

func (b *Broker) finishPreviewRead(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s, ok := b.previews[id]; ok {
		s.readers--
		s.idleUntil = b.deps.Now().Add(previewIdleTimeout)
		b.previews[id] = s
	}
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
