package vela

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

// Keep wire grants comfortably inside the row cursor (10m), row visit (15m)
// and receipt (30m) lifetimes. Lazy eviction needs no idle worker.
const bootstrapAttempts = 3

// bootstrapChangedError is private: clients only see the bounded retry contract.
type bootstrapChangedError struct{}

func (*bootstrapChangedError) Error() string { return "bootstrap changed during assembly" }

const bootstrapTTL = 2 * time.Minute
const bootstrapBytes = 8 << 20

type bootstrapEntry struct {
	ready     chan struct{}
	revision  frontend.HomeRevision
	freshness frontend.PageFreshness
	expires   time.Time
	payload   json.RawMessage
	rows      []frontend.RowViewPageRequest
	previous  *bootstrapEntry
}

type bootstrapDeadlineKey struct{}
type bootstrapDeadline struct {
	expires time.Time
	rows    []frontend.RowViewPageRequest
	partial bool
}

func logDroppedHomeRow(r *http.Request, rowID, stage string, err error) {
	if lease, ok := r.Context().Value(bootstrapDeadlineKey{}).(*bootstrapDeadline); ok {
		lease.partial = true
	}
	// Source errors can contain provider URLs and credentials.
	slog.WarnContext(r.Context(), "Vela row omitted", "row", rowID, "stage", stage, "error_class", fmt.Sprintf("%T", err))
}

func noteBootstrapDeadline(r *http.Request, expiry time.Time) {
	if lease, ok := r.Context().Value(bootstrapDeadlineKey{}).(*bootstrapDeadline); ok && !expiry.IsZero() && expiry.Before(lease.expires) {
		lease.expires = expiry
	}
}

func noteBootstrapRow(r *http.Request, req frontend.RowViewPageRequest) {
	if lease, ok := r.Context().Value(bootstrapDeadlineKey{}).(*bootstrapDeadline); ok {
		lease.rows = append(lease.rows, req)
	}
}

func (i *instance) validateBootstrapRows(ctx context.Context, rows []frontend.RowViewPageRequest, expires time.Time) error {
	if len(rows) > 0 {
		if source, ok := i.host.Experience.(frontend.RowViewValidator); ok {
			if err := source.ValidateRowViews(ctx, rows); err != nil {
				if errors.Is(err, frontend.ErrNotFound) {
					return frontend.ErrRowViewStale
				}
				return err
			}
		}
		i.rowMu.Lock()
		defer i.rowMu.Unlock()
		for _, row := range rows {
			if _, ok := i.rowMeta[row.ID]; !ok {
				return frontend.ErrRowViewStale
			}
		}
	}
	if !time.Now().Before(expires) {
		return frontend.ErrRowViewStale
	}
	return nil
}

type homeRevisionSource interface {
	HomeRevision(context.Context, *frontend.Viewer) (frontend.HomeRevision, bool, error)
}

func (i *instance) viewerSpoilerFree(ctx context.Context, v *frontend.Viewer) (bool, error) {
	if i.host.LiveEvents == nil || v == nil {
		return false, nil
	}
	sf, err := i.host.LiveEvents.SpoilerFree(ctx, v)
	if errors.Is(err, frontend.ErrNotAvailable) {
		return false, nil
	}
	return sf, err
}

func (i *instance) bootstrap(w http.ResponseWriter, r *http.Request) {
	if local, ok := i.host.Experience.(interface {
		NoProviderWait(context.Context) context.Context
	}); ok {
		r = r.WithContext(local.NoProviderWait(r.Context()))
	}
	source, hasRevision := i.host.Experience.(homeRevisionSource)
	refresh := false
	joined := false
	request := r
	for attempt := 0; attempt < bootstrapAttempts && request.Context().Err() == nil; attempt++ {
		// A rejected visit's authorization and catalogue reads must not
		// survive into the replacement visit.
		ctx := frontend.WithFreshRequestMemo(reqmemo.With(request.Context()))
		r := request.WithContext(ctx)
		v, token, err := i.viewer(r)
		if err != nil {
			fail(w, err, r)
			return
		}
		plexHomeSwitchAllowed := i.plexHomeSwitchAllowed(v)
		live := i.liveTVAvailable(r.Context(), v)
		r = r.WithContext(context.WithValue(r.Context(), liveTVCapabilityKey{}, live))
		downloads := i.downloadsFeature(r.Context(), v)
		r = r.WithContext(context.WithValue(r.Context(), downloadCapabilityKey{}, downloads))
		dev := requestDevice(r)
		avatar := i.viewerAvatar(r, v, token, dev)
		spoilerFree, err := i.viewerSpoilerFree(r.Context(), v)
		if err != nil {
			if retryBootstrap(err) {
				refresh = true
				continue
			}
			fail(w, err, r)
			return
		}
		freshness := i.bootstrapFreshness()
		screensGeneration := i.screensGeneration()
		// Credentials scope the image grants and cursor scope includes the complete
		// viewer policy. Do not reuse wire responses between refresh families/devices,
		// certificate-region preferences, or viewer spoiler-free preferences.
		scope := hashJSON([]any{v, dev, token, avatar, spoilerFree, downloads, live, plexHomeSwitchAllowed, r.URL.RequestURI(), i.appearanceDocument().etag, i.livePreviewMode(), i.trailerPlaybackMode(), i.liveEventsAvailable(), i.extrasAvailable(), i.extraPlaybackAvailable(), i.previewAvailable(), i.themeAvailable(), i.capabilitiesRevision(), i.signInMethods(), i.preferredRatingRegions(r), screensGeneration, i.resumeRevision(), screenClient(r), frontend.ScreenPreviewFrom(r.Context())})
		var before frontend.HomeRevision
		cacheable := false
		if hasRevision {
			before, cacheable, err = source.HomeRevision(r.Context(), v)
			if retryBootstrap(err) {
				refresh = true
				continue
			}
			if err != nil {
				fail(w, bootstrapTransientError(err), r)
				return
			}
		}
		var fallback *bootstrapEntry
		var pending *bootstrapEntry
		if cacheable {
			i.bootstrapMu.Lock()
			entry := i.bootstraps[scope]
			if entry != nil && entry.payload == nil {
				i.bootstrapMu.Unlock()
				select {
				case <-entry.ready:
				case <-r.Context().Done():
					return
				}
				// Joining an in-flight response does not consume an assembly attempt.
				// Bound repeated joins in case another request keeps replacing it.
				if !joined {
					attempt--
				}
				joined = true
				continue
			}
			if entry != nil && time.Now().Before(entry.expires) && entry.revision == before && entry.freshness == freshness {
				i.bootstrapMu.Unlock()
				// The wire cache can outlive a replaced snapshot even when the
				// viewer revision and grant deadlines still match.
				err := i.validateBootstrapRows(r.Context(), entry.rows, entry.expires)
				if err == nil {
					varyLanguage(w)
					cacheWithRevision(w, r, entry.payload, before.Viewer)
					return
				}
				if !retryBootstrap(err) {
					fail(w, bootstrapTransientError(err), r)
					return
				}
				i.bootstrapMu.Lock()
				if i.bootstraps[scope] != entry {
					i.bootstrapMu.Unlock()
					continue
				}
				delete(i.bootstraps, scope)
			}
			// Preserve the last complete visit through a replacement attempt.
			// Only layout and listing changes can fall back. All access and
			// publication inputs still have to match the current request.
			if entry != nil && entry.payload != nil && i.bootstraps[scope] == entry &&
				time.Now().Before(entry.expires) && entry.revision.Policy == before.Policy && sameBootstrapAccess(entry.freshness, freshness) {
				fallback = entry
			}
			if i.bootstraps == nil {
				i.bootstraps = make(map[string]*bootstrapEntry)
			}
			total := 0
			for key, old := range i.bootstraps {
				if old.payload != nil && !time.Now().Before(old.expires) {
					delete(i.bootstraps, key)
					continue
				}
				total += old.bytes()
			}
			// Admission bounds both pending builders and retained responses. A full
			// cache does not block other viewers or start background work.
			if (len(i.bootstraps) < 32 || i.bootstraps[scope] != nil) && total <= bootstrapBytes {
				pending = &bootstrapEntry{ready: make(chan struct{}), revision: before, freshness: freshness, expires: time.Now().Add(bootstrapTTL), previous: fallback}
				i.bootstraps[scope] = pending
			} else {
				delete(i.bootstraps, scope)
			}
			i.bootstrapMu.Unlock()
		}
		lease := &bootstrapDeadline{expires: time.Now().Add(bootstrapTTL)}
		buildRequest := r.WithContext(context.WithValue(r.Context(), bootstrapDeadlineKey{}, lease))
		if cacheable {
			if source, ok := i.host.Experience.(interface {
				BeginBootstrapRead(context.Context, *frontend.Viewer, frontend.HomeRevision) context.Context
			}); ok {
				buildRequest = buildRequest.WithContext(source.BeginBootstrapRead(buildRequest.Context(), v, before))
			}
		}
		out, buildErr := i.buildBootstrap(buildRequest, v, token, avatar, spoilerFree, refresh, plexHomeSwitchAllowed)
		var payload json.RawMessage
		if buildErr == nil {
			payload, buildErr = json.Marshal(out)
		}
		// playheadMoved: only the viewer's resume positions changed during
		// assembly (playback on another device persists progress about once a
		// second). Rows, cursors and policy still match, so the payload is
		// served, but it is not cached under a revision it may not reflect.
		playheadMoved := false
		refreshRows := retryBootstrap(buildErr)
		// Validate with fresh request reads, independent from assembly and
		// previous attempts. Share those reads across the revision and rows.
		finalCtx := reqmemo.With(request.Context())
		if buildErr == nil && cacheable {
			after, available, revisionErr := source.HomeRevision(finalCtx, v)
			afterSpoilerFree, sfErr := i.viewerSpoilerFree(finalCtx, v)
			if revisionErr != nil {
				buildErr = revisionErr
			} else if sfErr != nil {
				buildErr = sfErr
			} else if !available || freshness != i.bootstrapFreshness() || screensGeneration != i.screensGeneration() || afterSpoilerFree != spoilerFree || i.plexHomeSwitchAllowed(v) != plexHomeSwitchAllowed {
				buildErr = frontend.ErrRowViewStale
			} else if before != after {
				playheadMoved = before.Listing != "" && before.Listing == after.Listing && before.Policy == after.Policy
				if !playheadMoved {
					buildErr = frontend.ErrRowViewStale
				}
			}
		}
		if buildErr == nil {
			buildErr = i.validateBootstrapRows(finalCtx, lease.rows, lease.expires)
			refreshRows = retryBootstrap(buildErr)
		}
		if pending != nil {
			i.bootstrapMu.Lock()
			total := len(payload)
			for key, old := range i.bootstraps {
				if key != scope {
					total += old.bytes()
				}
			}
			if buildErr == nil && !lease.partial && !playheadMoved && total <= bootstrapBytes {
				pending.payload = payload
				pending.expires = lease.expires
				pending.rows = lease.rows
			} else if retryBootstrap(buildErr) && fallback != nil && time.Now().Before(fallback.expires) {
				i.bootstraps[scope] = fallback
			} else {
				delete(i.bootstraps, scope)
			}
			pending.previous = nil
			close(pending.ready)
			i.bootstrapMu.Unlock()
		}
		if retryBootstrap(buildErr) {
			if attempt+1 == bootstrapAttempts && fallback != nil &&
				i.validateBootstrapRows(finalCtx, fallback.rows, fallback.expires) == nil {
				ctx := frontend.WithFreshRequestMemo(reqmemo.With(request.Context()))
				currentViewer, currentToken, authErr := i.viewer(request.WithContext(ctx))
				current, available, err := source.HomeRevision(ctx, v)
				sf, sfErr := i.viewerSpoilerFree(ctx, v)
				if authErr == nil && currentToken == token && hashJSON(currentViewer) == hashJSON(v) &&
					err == nil && sfErr == nil && available && current.Policy == fallback.revision.Policy &&
					sf == spoilerFree && i.plexHomeSwitchAllowed(v) == plexHomeSwitchAllowed &&
					screensGeneration == i.screensGeneration() && sameBootstrapAccess(fallback.freshness, i.bootstrapFreshness()) {
					varyLanguage(w)
					cacheWithRevision(w, r, fallback.payload, fallback.revision.Viewer)
					return
				}
			}
			refresh = refresh || refreshRows
			continue
		}
		if buildErr != nil {
			fail(w, bootstrapTransientError(buildErr), r)
			return
		}
		varyLanguage(w)
		// Preference changes also invalidate bootstrap when the affected title
		// was only on a library row and the Home payload is otherwise identical.
		cacheWithRevision(w, r, payload, before.Viewer)
		return
	}
	if err := request.Context().Err(); err != nil {
		fail(w, err, request)
		return
	}
	fail(w, &bootstrapChangedError{}, r)
}

func (e *bootstrapEntry) bytes() int {
	if e.previous != nil {
		return len(e.previous.payload)
	}
	return len(e.payload)
}

func sameBootstrapAccess(a, b frontend.PageFreshness) bool {
	a.Layout, b.Layout = 0, 0
	return a == b
}

func retryBootstrap(err error) bool {
	return errors.Is(err, frontend.ErrRowViewStale) || errors.Is(err, frontend.ErrLiveGuideStale)
}

// bootstrapTransientError prevents transient unavailability during bootstrap
// assembly from answering 409 not_available with retry.allowed: false; clients
// receive 503 + Retry-After so they wait and recover automatically.
func bootstrapTransientError(err error) error {
	if errors.Is(err, frontend.ErrNotAvailable) && !errors.Is(err, frontend.ErrPreparing) {
		return &frontend.PreparingError{RetryAfter: 2 * time.Second, Err: err}
	}
	return err
}

// Catalogue enrichment and plugin item sync refresh on the TTL. Libraries and
// Screens already track plugin Home structure. Policy revocations
// use HomeRevision.Policy; owner settings, grant rotations and library changes
// are hard inputs even when they do not write the shared policy epoch.
func (i *instance) bootstrapFreshness() frontend.PageFreshness {
	if i.host.PageFreshness == nil {
		return frontend.PageFreshness{}
	}
	f := i.host.PageFreshness()
	return frontend.PageFreshness{Config: f.Config, Layout: f.Layout, Grants: f.Grants, Accounts: f.Accounts, Safety: f.Safety, Libraries: f.Libraries, Images: f.Images, Screens: f.Screens}
}
