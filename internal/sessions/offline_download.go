package sessions

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type offlineDownloadSources struct {
	opener     frontend.OfflineDownloadOpener
	blocks     core.ReleaseBlockChecker
	kindSource func(context.Context, *core.Viewer, core.RatingKey) (*core.KindInput, error)
	isKindKey  func(core.RatingKey) bool
}

// NewOfflineDownloadSources binds the playback source opener for this host.
// Only backends with a detached opener can advertise the feature.
func NewOfflineDownloadSources(playback core.Playback, kindSource func(context.Context, *core.Viewer, core.RatingKey) (*core.KindInput, error)) frontend.OfflineDownloadSources {
	return NewOfflineDownloadSourcesForKind(playback, kindSource, nil)
}

// NewOfflineDownloadSourcesForKind binds the playback source opener with an
// explicit non-catalogue kind-key predicate (plugin and personal local keys).
func NewOfflineDownloadSourcesForKind(playback core.Playback, kindSource func(context.Context, *core.Viewer, core.RatingKey) (*core.KindInput, error), isKindKey func(core.RatingKey) bool) frontend.OfflineDownloadSources {
	opener, ok := playback.(frontend.OfflineDownloadOpener)
	if !ok {
		return nil
	}
	blocks, _ := playback.(core.ReleaseBlockChecker)
	return offlineDownloadSources{opener: opener, blocks: blocks, kindSource: kindSource, isKindKey: isKindKey}
}

func (s offlineDownloadSources) ReleaseBlocked(ctx context.Context, release string) (bool, error) {
	if s.blocks == nil {
		return false, nil
	}
	return s.blocks.ReleaseBlocked(ctx, release)
}

func (s offlineDownloadSources) OpenOfflineDownload(ctx context.Context, viewer *core.Viewer, title *core.Title, caps core.ClientCaps, release string, declaration *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	var kind *core.KindInput
	if title.Key.IsPluginKey() || (s.isKindKey != nil && s.isKindKey(title.Key)) {
		if s.kindSource == nil {
			return nil, core.ErrNotAvailable
		}
		var err error
		kind, err = s.kindSource(ctx, viewer, title.Key)
		if err != nil || kind == nil {
			return nil, core.ErrNotAvailable
		}
		if core.IsAutoVersionSelector(release) {
			release = ""
		}
		kind.PreferSourceID, kind.Exact = release, release != ""
	}
	return s.opener.OpenOriginalDownload(ctx, viewer, title, caps, release, kind, declaration)
}
