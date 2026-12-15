package adapters

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// NormalizeManualSource checks the active plugin declaration and its current
// grants. FetchNZB and the stream engine recheck them when opening the source.
func (s *StreamSources) NormalizeManualSource(ctx context.Context, src core.ManualTitleSource) (core.ManualTitleSource, error) {
	mgr := s.manager()
	if mgr == nil || len(src.Ref) > 4096 || strings.TrimSpace(src.Ref) == "" {
		return core.ManualTitleSource{}, core.ErrUnsupported
	}
	rec, err := mgr.Get(ctx, src.Plugin)
	if err != nil || !rec.Enabled || !rec.Manifest.HasCapability(plugins.CapStreamSource) {
		return core.ManualTitleSource{}, core.ErrUnsupported
	}
	switch src.Kind {
	case "file":
		if s.isRemote(ctx, src.Plugin) {
			file, err := s.validateRemoteFile(ctx, src.Plugin, src.Ref)
			if err != nil {
				return core.ManualTitleSource{}, core.ErrUnsupported
			}
			src.Ref = file.full
		} else {
			path, _, err := s.validateLocalFile(ctx, src.Plugin, src.Ref)
			if err != nil {
				return core.ManualTitleSource{}, core.ErrUnsupported
			}
			src.Ref = path
		}
	case "lazy":
	default:
		return core.ManualTitleSource{}, core.ErrUnsupported
	}
	return src, nil
}

func (s *StreamSources) SetManualSource(fn func(context.Context, core.RatingKey) (core.ManualTitleSource, error)) {
	s.manualSource = fn
}

func (s *StreamSources) attachedReleases(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	local := s.NativeLocalFileReleases(ctx, req)
	manual, err := s.manualReleases(ctx, req)
	return append(local, manual...), err
}

// NativeLocalFileReleases lists native local-file releases (0.4) without
// querying remote indexers.
func (s *StreamSources) NativeLocalFileReleases(ctx context.Context, req core.SearchRequest) []core.Release {
	if s.localFiles == nil {
		return nil
	}
	return s.localFiles(ctx, req)
}

// SetLocalFiles wires the native local-files lookup, prepare and open
// hooks.
func (s *StreamSources) SetLocalFiles(search func(context.Context, core.SearchRequest) []core.Release,
	prepare func(context.Context, core.Release) ([]byte, error), open func(context.Context, string) (*os.File, error)) {
	s.localFiles, s.localPrepare, s.localOpen = search, prepare, open
}

// SetLocalFilePresence wires the indexed native local-file presence check.
func (s *StreamSources) SetLocalFilePresence(fn func(context.Context, core.SearchRequest) bool) {
	s.localHasFile = fn
}

// SetLocalSourceOpen wires the native local-files source opener:
// stacked parts and disc folders open as one media source, not one
// file. It takes precedence over the SetLocalFiles file opener for
// engine opens and health checks.
func (s *StreamSources) SetLocalSourceOpen(fn func(context.Context, string, string) (core.MediaSource, error)) {
	s.localSourceOpen = fn
}

func (s *StreamSources) openLocalSource(ctx context.Context, ref, releaseID string) (core.MediaSource, bool, error) {
	if s.localSourceOpen == nil {
		return nil, false, nil
	}
	src, err := s.localSourceOpen(ctx, ref, releaseID)
	return src, true, err
}

func (s *StreamSources) openLocalFile(ctx context.Context, ref string) (*os.File, error) {
	if s.localOpen == nil {
		return nil, core.ErrNotAvailable
	}
	return s.localOpen(ctx, ref)
}

func (s *StreamSources) manualReleases(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if req.AttachedKey == 0 || s.manualSource == nil {
		return nil, nil
	}
	src, err := s.manualSource(ctx, req.AttachedKey)
	if err != nil || src.Plugin == "" {
		return nil, err
	}
	src, err = s.NormalizeManualSource(ctx, src)
	if err != nil {
		return nil, nil
	}
	rec, err := s.manager().Get(ctx, src.Plugin)
	if err != nil {
		return nil, err
	}
	spec := etherStream{ReleaseName: req.Title}
	if src.Kind == "file" {
		spec.File, spec.ReleaseName = src.Ref, filepath.Base(src.Ref)
	} else {
		spec.ID, spec.Lazy = src.Ref, true
	}
	rel, ok := s.directRelease(ctx, rec, req, spec)
	if !ok {
		return nil, nil
	}
	if req.Type == core.TypeEpisode {
		rel.Info.Seasons, rel.Info.Episodes = []int{req.Season}, []int{req.Episode}
		rel.Info.AirDate = ""
	}
	rel.ID = fmt.Sprintf("attached:%x", sha256.Sum256([]byte(rel.GUID)))
	rel.Indexer = rec.Name
	return []core.Release{rel}, nil
}
