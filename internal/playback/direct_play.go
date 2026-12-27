package playback

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type directPlayPackKey struct {
	userID  int64
	showKey core.RatingKey
	season  int
}

type directPlayPackEntry struct {
	packID  string
	release core.Release
	at      time.Time
}

const (
	directPlayPackTTL = 24 * time.Hour
	directPlayPackCap = 128
)

func (m *Manager) rememberDirectPlayPack(viewer *core.User, title *core.Title, rel core.Release) {
	if m == nil || viewer == nil || viewer.ID <= 0 || title == nil ||
		title.Type != core.TypeEpisode || title.ShowKey == 0 || title.Season <= 0 {
		return
	}
	packID := ""
	if rel.Target != nil && rel.Target.PackID != "" {
		packID = rel.Target.PackID
	} else if rel.Info.FullSeason && rel.ID != "" {
		packID = rel.ID
	}
	if packID == "" {
		return
	}
	base := rel
	base.ID = packID
	base.Target = nil
	now := time.Now()
	if m.now != nil {
		now = m.now()
	}
	key := directPlayPackKey{userID: viewer.ID, showKey: title.ShowKey, season: title.Season}
	m.directPlayPacksMu.Lock()
	defer m.directPlayPacksMu.Unlock()
	if m.directPlayPacks == nil {
		m.directPlayPacks = make(map[directPlayPackKey]directPlayPackEntry)
	}
	if len(m.directPlayPacks) >= directPlayPackCap {
		for k, v := range m.directPlayPacks {
			if now.Sub(v.at) > directPlayPackTTL {
				delete(m.directPlayPacks, k)
			}
		}
		if len(m.directPlayPacks) >= directPlayPackCap {
			for k := range m.directPlayPacks {
				delete(m.directPlayPacks, k)
				break
			}
		}
	}
	m.directPlayPacks[key] = directPlayPackEntry{packID: packID, release: base, at: now}
}

func (m *Manager) directPlayPackCandidate(viewer *core.User, title *core.Title) (core.Release, bool) {
	if m == nil || viewer == nil || viewer.ID <= 0 || title == nil ||
		title.Type != core.TypeEpisode || title.ShowKey == 0 || title.Season <= 0 || title.Episode <= 0 {
		return core.Release{}, false
	}
	now := time.Now()
	if m.now != nil {
		now = m.now()
	}
	key := directPlayPackKey{userID: viewer.ID, showKey: title.ShowKey, season: title.Season}
	m.directPlayPacksMu.Lock()
	entry, ok := m.directPlayPacks[key]
	if ok && now.Sub(entry.at) > directPlayPackTTL {
		delete(m.directPlayPacks, key)
		ok = false
	}
	m.directPlayPacksMu.Unlock()
	if !ok || entry.packID == "" {
		return core.Release{}, false
	}
	target := core.ReleaseTarget{
		Season:  title.Season,
		Episode: title.Episode,
		PackID:  entry.packID,
	}
	rel := entry.release
	rel.Target = &target
	rel.ID = core.TargetReleaseID(entry.packID, target)
	return rel, true
}

// ResolveDirectPlaySource implements core.DirectPlaySourceResolver. It uses
// the same resolver and provider source open primitives as playback, but
// never creates or promotes a playback session and never calls session
// start/stop/progress machinery. The opened source is closed immediately
// after its direct URL and immutable binding are snapshotted.
func (m *Manager) ResolveDirectPlaySource(ctx context.Context, req core.DirectPlaySourceRequest) (core.DirectPlaySourceResult, error) {
	if m == nil || m.deps.Resolver == nil || m.deps.Engine == nil {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	if req.Title == nil || req.Viewer == nil {
		return core.DirectPlaySourceResult{}, core.ErrUnauthorized
	}
	resolveCtx := core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
	exact := req.ReleaseID != "" && !req.Auto
	// Same-pack binge fast path: when Auto resolves another episode of a season
	// whose pack already played for this viewer, target that pack directly
	// before falling back to full Auto discovery.
	if !exact && req.Auto {
		if packRel, ok := m.directPlayPackCandidate(req.Viewer, req.Title); ok {
			packCtx := core.WithExactReleaseChoice(resolveCtx, packRel)
			packReq := core.ResolveRequest{
				Title:         req.Title,
				Client:        req.Caps,
				User:          req.Viewer,
				Prefer:        packRel.ID,
				PreferredOnly: true,
			}
			if res, err := m.deps.Resolver.Resolve(packCtx, packReq); err == nil && res != nil && res.Release.ID != "" {
				if out, openErr := m.openDirectPlayResolution(ctx, req, res); openErr == nil {
					m.rememberDirectPlayPack(req.Viewer, req.Title, res.Release)
					return out, nil
				}
			}
		}
	}
	request := core.ResolveRequest{Title: req.Title, Client: req.Caps, User: req.Viewer}
	if exact {
		request.Prefer = req.ReleaseID
		request.PreferredOnly = true
		if req.Release != nil {
			resolveCtx = core.WithExactReleaseChoice(resolveCtx, *req.Release)
		}
	}
	res, err := m.deps.Resolver.Resolve(resolveCtx, request)
	if err != nil {
		return core.DirectPlaySourceResult{}, mapDirectPlayResolveError(ctx, err, exact)
	}
	if res == nil || res.Release.ID == "" {
		if exact {
			return core.DirectPlaySourceResult{}, core.ErrDirectPlayEditionUnavailable
		}
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	if exact && res.Release.ID != req.ReleaseID {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayEditionChanged
	}
	if core.IsAutoVersionSelector(res.Release.ID) || core.IsExplicitVersionSlotSelector(res.Release.ID) {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayEditionUnavailable
	}
	out, err := m.openDirectPlayResolution(ctx, req, res)
	if err != nil {
		return core.DirectPlaySourceResult{}, err
	}
	m.rememberDirectPlayPack(req.Viewer, req.Title, res.Release)
	return out, nil
}

func (m *Manager) openDirectPlayResolution(ctx context.Context, req core.DirectPlaySourceRequest, res *core.Resolution) (core.DirectPlaySourceResult, error) {
	exact := req.ReleaseID != "" && !req.Auto
	src, err := m.openResolution(ctx, res)
	if err != nil {
		return core.DirectPlaySourceResult{}, mapDirectPlayOpenError(ctx, err, exact)
	}
	if src == nil {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	defer src.Close()

	var (
		link core.DirectSourceLink
		ok   bool
	)
	if ownerDirect, hasOwner := src.(core.DirectPlayURLSource); hasOwner {
		link, ok = ownerDirect.DirectPlayURL()
	} else if direct, hasDirect := src.(core.DirectURLSource); hasDirect {
		link, ok = direct.DirectURL()
	} else {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	if !ok || strings.TrimSpace(link.URL) == "" {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	bound, ok := src.(core.DirectPlayBindingProvider)
	if !ok {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayImmutableBindingUnavailable
	}
	binding, ok := bound.DirectPlayBinding()
	if !ok || binding.RepresentationRecord == "" || binding.ByteLength <= 0 {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayImmutableBindingUnavailable
	}
	if binding.ContentEncoding == "" {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayImmutableBindingUnavailable
	}
	if !strings.EqualFold(binding.ContentEncoding, "identity") {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayIdentityEncodingRequired
	}
	edition, err := directPlayEditionRecord(req.Title.Key, res.Release)
	if err != nil {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayImmutableBindingUnavailable
	}
	var alternates []string
	if altProvider, hasAlt := src.(core.DirectPlayAlternateURLsProvider); hasAlt {
		alternates = altProvider.DirectPlayAlternateURLs(ctx, link.Edge, 4)
	}
	release := res.Release
	return core.DirectPlaySourceResult{
		ReleaseID:            release.ID,
		Release:              &release,
		EditionRecord:        edition,
		RepresentationRecord: binding.RepresentationRecord,
		ByteLength:           binding.ByteLength,
		ContentEncoding:      "identity",
		MediaURL:             link.URL,
		MediaExpiresAt:       link.Expires,
		AlternateURLs:        alternates,
	}, nil
}

func directPlayEditionRecord(item core.RatingKey, release core.Release) (string, error) {
	record := struct {
		Item     core.RatingKey      `json:"item"`
		Release  string              `json:"release"`
		Target   *core.ReleaseTarget `json:"target,omitempty"`
		Protocol string              `json:"protocol,omitempty"`
	}{Item: item, Release: release.ID, Target: release.Target, Protocol: release.Protocol}
	data, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func mapDirectPlayResolveError(ctx context.Context, err error, exact bool) error {
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return core.ErrDirectPlayResolutionTimeout
	}
	if errors.Is(err, context.Canceled) {
		return core.ErrDirectPlayResolutionTimeout
	}
	if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound) {
		return err
	}
	var pinned *core.PinnedReleaseError
	if errors.As(err, &pinned) {
		if exact {
			return core.ErrDirectPlayEditionUnavailable
		}
		return core.ErrDirectPlayDirectOriginalUnavailable
	}
	if exact {
		if errors.Is(err, core.ErrVersionUnavailable) || errors.Is(err, core.ErrNotAvailable) ||
			errors.Is(err, core.ErrSourceChanged) || errors.Is(err, core.ErrReleaseIdentity) ||
			errors.Is(err, core.ErrNoUsableFile) {
			return core.ErrDirectPlayEditionUnavailable
		}
	}
	if errors.Is(err, core.ErrVersionUnavailable) || errors.Is(err, core.ErrNotAvailable) ||
		errors.Is(err, core.ErrReleaseIdentity) || errors.Is(err, core.ErrWrongContent) ||
		errors.Is(err, core.ErrNoUsableFile) {
		return core.ErrDirectPlayDirectOriginalUnavailable
	}
	if errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrPrepareSlow) {
		return core.ErrDirectPlayProviderUnavailable
	}
	if errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrNotCached) ||
		errors.Is(err, core.ErrDownloadQueued) {
		return core.ErrDirectPlayProviderUnavailable
	}
	return core.ErrDirectPlayProviderUnavailable
}

func mapDirectPlayOpenError(ctx context.Context, err error, exact bool) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return core.ErrDirectPlayResolutionTimeout
	}
	if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound) {
		return err
	}
	var pinned *core.PinnedReleaseError
	if errors.As(err, &pinned) {
		if exact {
			return core.ErrDirectPlayEditionUnavailable
		}
		return core.ErrDirectPlayDirectOriginalUnavailable
	}
	if exact {
		if errors.Is(err, core.ErrVersionUnavailable) || errors.Is(err, core.ErrSourceChanged) ||
			errors.Is(err, core.ErrReleaseIdentity) || errors.Is(err, core.ErrNoUsableFile) {
			return core.ErrDirectPlayEditionUnavailable
		}
	}
	if errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrReleaseRejected) ||
		errors.Is(err, core.ErrWrongContent) || errors.Is(err, core.ErrNoUsableFile) {
		return core.ErrDirectPlayDirectOriginalUnavailable
	}
	if errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrNotCached) ||
		errors.Is(err, core.ErrDownloadQueued) || errors.Is(err, core.ErrDebridThrottled) ||
		errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrPrepareSlow) {
		return core.ErrDirectPlayProviderUnavailable
	}
	return core.ErrDirectPlayProviderUnavailable
}
