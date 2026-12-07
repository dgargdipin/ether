package app

import (
	"context"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
)

func (a *App) warmLaunchPlan(ctx context.Context, libID core.LibraryID, item core.KindItem, plan *clientlaunch.Plan) {
	plan.CacheOnly = true
	var library string
	for _, resource := range plan.Resources {
		if resource.PlayRequired {
			plan.PrefetchOnly = true
		}
		if resource.Release == nil {
			continue
		}
		if library == "" {
			if lib, err := a.libraries.Get(ctx, libID); err == nil {
				library = lib.Key
			}
		}
		if _, ok := a.pluginsRT.kindResolver.CachedLaunchRelease(library, item.Ref, *resource.Release); !ok {
			plan.PrefetchOnly = true
		}
	}
}

func (a *App) openMaterializedLaunchRelease(ctx context.Context, access clientlaunch.Access, selected clientlaunch.ReleaseSpec, cacheOnly, noQueue bool) (blobcache.ByteSource, error) {
	ref, err := core.ParseItemRef(access.Item)
	if err != nil || a.pluginsRT.blobcache == nil {
		return nil, core.ErrNotFound
	}
	kind := a.pluginsRT.kindResolver
	ns := a.pluginsRT.blobcache.Namespace(access.LibraryKey, blobcache.Quota{})
	if cacheOnly {
		if cached, ok := kind.CachedLaunchRelease(access.LibraryKey, ref, selected); ok {
			if file, err := ns.Open(cached); err == nil {
				return file, nil
			}
		}
		return nil, &clientlaunch.ResourceProblem{
			Status: http.StatusConflict, Code: "play_required", Message: "Start playback to load this content.",
		}
	}
	cached, err := kind.MaterializeLaunchRelease(ctx, access.LibraryKey, ref, selected, !noQueue)
	if err != nil {
		var preparing *core.PreparingError
		switch {
		case errors.Is(err, core.ErrScopedQueueBusy):
			return nil, &clientlaunch.ResourceProblem{
				Status: http.StatusConflict, Code: "source_queue_busy", Message: "Another release is already downloading. Try again once it finishes.",
			}
		case noQueue && (errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrDownloadQueued)):
			return nil, &clientlaunch.ResourceProblem{
				Status: http.StatusConflict, Code: "no_alternate_source", Message: "No ready alternate source is available. If the original release is queued, it can finish after you go back.",
			}
		case errors.As(err, &preparing) && core.DownloadQueuedDetail(err) != "":
			return nil, &clientlaunch.ResourceProblem{
				Status: http.StatusServiceUnavailable, Code: clientlaunch.SourceQueued, Message: "The configured source has queued the release behind active downloads.",
			}
		case errors.As(err, &preparing):
			return nil, &clientlaunch.ResourceProblem{
				Status: http.StatusServiceUnavailable, Code: "preparing", Message: "The configured source is preparing the release.",
			}
		case errors.Is(err, core.ErrNoMatchingReleaseFile):
			return nil, &clientlaunch.ResourceProblem{
				Status: http.StatusConflict, Code: "no_matching_file", Message: "No matching file was found in the release.",
			}
		case errors.Is(err, blobcache.ErrTooLarge), errors.Is(err, kindstream.ErrSizeLimitExceeded):
			return nil, &clientlaunch.ResourceProblem{
				Status: http.StatusInsufficientStorage, Code: "source_too_large", Message: "The selected file does not fit in the media cache budget.",
			}
		default:
			return nil, &clientlaunch.ResourceProblem{
				Status: http.StatusConflict, Code: "source_unavailable", Message: "The selected release could not be opened through the configured sources.",
			}
		}
	}
	return ns.Open(cached)
}
