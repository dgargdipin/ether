package resolver

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const localFilePreferred = "local file preferred"

func isNativeLocalFile(r core.Release) bool {
	return strings.HasPrefix(r.GUID, "local-file:")
}

// stripNativeLocalFiles removes native local-file: releases from shared
// search batches and cache entries when the indexer supports viewer-scoped
// NativeLocalFileReleases, so detached/shared searches cannot leak
// restricted local files across viewers.
func (s *Service) stripNativeLocalFiles(in []core.Release) []core.Release {
	if s == nil || s.indexer == nil {
		return in
	}
	if _, ok := s.indexer.(core.NativeLocalFileIndexer); !ok {
		return in
	}
	if !slices.ContainsFunc(in, isNativeLocalFile) {
		return in
	}
	out := make([]core.Release, 0, len(in))
	for _, r := range in {
		if !isNativeLocalFile(r) {
			out = append(out, r)
		}
	}
	return out
}

// MayHaveLocalFile reports without running plugin searches or filesystem I/O
// whether req.Title may have a reachable local file.
func (s *Service) MayHaveLocalFile(ctx context.Context, req core.ResolveRequest) bool {
	if req.Title == nil || s.indexer == nil {
		return false
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	return s.mayHaveLocalFileFor(ctx, s.searchRequest(ctx, req.Title))
}

func (s *Service) mayHaveLocalFileFor(ctx context.Context, search core.SearchRequest) bool {
	if s.indexer == nil {
		return false
	}
	if presence, ok := s.indexer.(core.LocalFilePresence); ok {
		return presence.MayHaveLocalFile(ctx, search)
	}
	_, hasFolders := s.indexer.(core.LocalFileIndexer)
	_, hasNativeFiles := s.indexer.(core.NativeLocalFileIndexer)
	return hasFolders || hasNativeFiles
}

// nativeLocalFilesFor reads viewer-scoped native local-file releases from the
// database without running indexers or filesystem I/O, and records them in the
// title release lookup table for subsequent explicit play/choice lookups.
func (s *Service) nativeLocalFilesFor(ctx context.Context, req core.ResolveRequest) []core.Release {
	if req.Title == nil || s.indexer == nil {
		return nil
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	sreq := s.cachedSearchRequest(req.Title)
	// The native lookup already scopes and validates its matches. The broader
	// presence check also reads folder plugin grants, which cannot supply a
	// native release and would repeat for every title on a shelf.
	rels := s.localFilesFor(ctx, sreq)
	if len(rels) == 0 {
		return nil
	}
	s.rememberReleases(req.Title, rels)
	return rels
}

// menuLocalFiles replaces remembered or pinned native releases with the
// currently authorized versions of those same files, plus any new ones.
func (s *Service) menuLocalFiles(ctx context.Context, req core.ResolveRequest, results []core.Release) []core.Release {
	results = s.stripNativeLocalFiles(results)
	for _, r := range s.nativeLocalFilesFor(ctx, req) {
		results = withRelease(results, r)
	}
	return results
}

func (s *Service) filterCachedLocalVariants(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) []core.ReleaseVariant {
	if _, ok := s.indexer.(core.NativeLocalFileIndexer); !ok {
		return versions
	}
	if !slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return isNativeLocalFile(v.Release) }) {
		return versions
	}
	allowed := s.nativeLocalFilesFor(ctx, req)
	return slices.DeleteFunc(versions, func(v core.ReleaseVariant) bool {
		return isNativeLocalFile(v.Release) && !slices.ContainsFunc(allowed, func(r core.Release) bool {
			return r.GUID == v.Release.GUID
		})
	})
}

// resolveLocalFileFirst checks local sources before Auto can reuse a fetched
// release or return early from discovery. Admission honors the caller deadline and allows
// foreground playback time to wake a sleeping disk.
func (s *Service) resolveLocalFileFirst(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, arr []core.Release, trace *Trace) (*core.Resolution, bool, []string) {
	localCtx, cancel := context.WithTimeout(ctx, core.LocalFileProbeTimeout(ctx))
	defer cancel()

	files := slices.Clone(arr)
	cached, _ := s.peekSearchCacheFor(search)
	for _, r := range expandReleaseFallbacks(cached) {
		if r.GrantedLocalFile() {
			if strings.HasPrefix(r.GUID, "local-file:") {
				continue // native local files come fresh from localFilesFor (viewer-scoped)
			}
			files = withRelease(files, r)
		}
	}
	var failed []string
	// Do not wait on plugin discovery when a check of a mapped file or
	// a known folder result already found a usable source.
	if res, tried := s.admitLocalFiles(localCtx, req, search, profile, files, trace); res != nil {
		return res, true, tried
	} else {
		failed = append(failed, tried...)
	}
	if ctx.Err() != nil || localCtx.Err() != nil {
		return nil, true, failed
	}
	if folders, ok := s.indexer.(core.LocalFileIndexer); ok {
		releases, complete := folders.LocalFileReleases(localCtx, search)
		if res, tried := s.admitLocalFiles(localCtx, req, search, profile, releases, trace); res != nil {
			return res, true, append(failed, tried...)
		} else {
			failed = append(failed, tried...)
		}
		if localCtx.Err() != nil {
			return nil, true, failed
		}
		return nil, complete, failed
	}
	return nil, true, failed
}

func (s *Service) admitLocalFiles(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, files []core.Release, trace *Trace) (*core.Resolution, []string) {
	if len(files) == 0 || ctx.Err() != nil {
		return nil, nil
	}
	files = slices.DeleteFunc(s.normalizeSearchResults(search, files), func(r core.Release) bool {
		return !r.GrantedLocalFile()
	})
	ranked, _, err := s.rankCandidatesLocal(ctx, req, search, profile, files, trace, "", false)
	if err != nil {
		return nil, nil
	}
	ranked = slices.DeleteFunc(ranked, func(c candidate) bool { return !c.localFirst })
	var failed []string
	// Keep the rest of the local choices available if opening the first fails.
	for i, c := range ranked {
		if c.autoVideo == autoVideoEncode {
			// Leave the file in the main slate if a video copy can win.
			continue
		}
		winner, payload, err := s.validateCandidates(ctx, ranked[i:i+1], trace, 1)
		if err == nil && winner == 0 {
			s.rememberReleases(req.Title, []core.Release{c.rel})
			return s.acceptResolution(ctx, req.Title.Key, ranked, i, payload, trace), failed
		}
		failed = append(failed, c.rel.ID)
		if ctx.Err() != nil {
			for _, rest := range ranked[i+1:] {
				failed = append(failed, rest.rel.ID)
			}
			break
		}
	}
	return nil, failed
}
