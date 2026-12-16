package playback

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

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
	request := core.ResolveRequest{Title: req.Title, Client: req.Caps, User: req.Viewer}
	exact := req.ReleaseID != "" && !req.Auto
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
	src, err := m.openResolution(ctx, res)
	if err != nil {
		return core.DirectPlaySourceResult{}, mapDirectPlayOpenError(ctx, err, exact)
	}
	if src == nil {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	defer src.Close()

	direct, ok := src.(core.DirectURLSource)
	if !ok {
		return core.DirectPlaySourceResult{}, core.ErrDirectPlayDirectOriginalUnavailable
	}
	link, ok := direct.DirectURL()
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
