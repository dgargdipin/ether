package playback

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
)

// OpenOriginalDownload uses the ordinary source resolver and probe, but never
// registers a session or reserves stream capacity. The returned handle owns the
// generation until its caller finishes serving the download ticket.
func (m *Manager) OpenOriginalDownload(ctx context.Context, viewer *core.Viewer, title *core.Title, caps core.ClientCaps, release string, kind *core.KindInput, declaration *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	if viewer == nil || title == nil || title.IsFutureRelease(m.now()) || !declaration.Valid() {
		return nil, frontend.ErrVersionUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, m.opts.PrepareTimeout)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	ctx = withDeferredGenerationFills(ctx)

	caps.Download, caps.OriginalDownload = true, true
	caps.NoPlaybackTelemetry, caps.DeferSourceCodecValidation = true, true
	if caps.DefaultRemoteBitrate {
		caps.MaxBitrateKbps, caps.DefaultRemoteBitrate = 0, false
	}
	caps.VideoCodecs = slices.Clone(declaration.VideoDecoders)
	caps.AudioCodecs = slices.Clone(declaration.AudioDecoders)
	caps.Containers = slices.Clone(declaration.DemuxContainers)
	id := identity{userID: viewer.ID, clientID: caps.ClientID, key: title.Key, surface: m.playbackSurface(string(caps.Protocol))}
	profile := m.selectProfile(caps, viewer, title.Key)
	s := newSession(randomID(16), id, viewer, caps, title, profileKey(profile), m.now())
	defer s.sources.seal()
	defer s.stopCancel()
	s.prefer, s.exact = release, release != "" && !core.IsAutoVersionSelector(release)
	s.offlineOriginal = func(info core.MediaInfo) bool {
		video := info.Video()
		bitrate := info.BitrateKbps
		if bitrate <= 0 && info.Duration > 0 && info.Size > 0 {
			bitrate = int(float64(info.Size) * 8 / info.Duration.Seconds() / 1000)
		}
		return declaration.Supports(info, -1) && video != nil &&
			(caps.MaxHeight <= 0 || video.Height > 0 && video.Height <= caps.MaxHeight) &&
			(caps.MaxBitrateKbps <= 0 || bitrate > 0 && bitrate <= caps.MaxBitrateKbps)
	}

	var g *generation
	var err error
	if kind != nil {
		s.kindOpen, s.kindOpenCandidate, s.kindSourceID = kind.Open, kind.OpenCandidate, kind.SourceID
		fallback := func(size int64) core.MediaInfo { return core.MediaInfo{Size: size, Estimated: true} }
		var excluded []string
		for attempt := 0; attempt < core.MaxVariants && ctx.Err() == nil; attempt++ {
			var res *core.Resolution
			g, res, err = m.openKindCandidate(ctx, s, excluded, fallback)
			if err == nil || s.exact || res == nil {
				break
			}
			excluded = append(excluded, res.Release.ID)
		}
	} else {
		g, err = m.openInitial(ctx, s, profile)
	}
	if err != nil {
		return nil, err
	}
	if g == nil {
		return nil, frontend.ErrVersionUnavailable
	}
	// The probe may have used the loopback token. The HTTP download owns a
	// direct reader and never needs the playback route.
	m.mu.Lock()
	delete(m.tokens, s.id+"/"+g.token)
	m.mu.Unlock()
	g.markIndexReady()
	size := g.src.Size()
	revision := core.SourceRevision(&core.PlaySession{Key: title.Key, Source: g.src})
	if ctx.Err() != nil {
		m.dropGeneration(g)
		return nil, ctx.Err()
	}
	if size <= 0 || revision == "" || (kind != nil && s.exact && !g.res.MatchesVersion(release)) {
		m.dropGeneration(g)
		return nil, frontend.ErrVersionUnavailable
	}
	name := g.src.Name()
	info := g.infoSnapshot()
	// The grant needs probe facts. Keep seek indexes on the generation.
	info.Keyframes, info.CopyTimeline = nil, nil
	// Warm playback probes may carry another session's subtitle selections.
	info.Streams = slices.DeleteFunc(info.Streams, func(st core.StreamInfo) bool { return st.External })
	releaseName := ""
	if g.res != nil {
		releaseName = g.res.Release.Name
	}
	media := &frontend.OfflineDownloadSource{
		ReaderAt: g.src, Closer: offlineGeneration{m, g}, ReleaseName: releaseName,
		Release: g.releaseID(), Name: name, Size: size, Media: info,
		MIME:       contentTypeForInfo(info, name, sourceMIME(g.src)),
		ETag:       rangefile.StrongETag(g.releaseID()+"\x00"+revision, size, time.Time{}),
		ReadFailed: func(offset int64, cause error) { m.downloadReadFailure(g, offset, cause) },
	}
	return media, nil
}

// ReleaseBlocked asks the resolver's blocklist directly. Unlike releaseBlocked,
// a failed lookup is returned, so it never moves a download to another file.
func (m *Manager) ReleaseBlocked(ctx context.Context, id string) (bool, error) {
	checker, ok := m.deps.Resolver.(core.ReleaseBlockChecker)
	if !ok || id == "" {
		return false, nil
	}
	return checker.ReleaseBlocked(ctx, id)
}

type offlineGeneration struct {
	manager    *Manager
	generation *generation
}

func (o offlineGeneration) Close() error {
	o.manager.dropGeneration(o.generation)
	return nil
}

// The Usenet and debrid readers attempt repair or upstream rerouting before
// returning an error. Preserve ticket coordinates even when recovery fails.
func (m *Manager) downloadReadFailure(g *generation, offset int64, cause error) {
	m.log.Warn("download source read failed", "key", g.sess.ident.key, "release", g.releaseID(), "offset", offset, "cause", OwnerError(cause))
	g.downloadFailure.Do(func() {
		g.noteReadFailure(cause)
		if g.releaseID() != "" {
			m.markBad(g.releaseID(), "download source read failed")
		}
	})
	// A kind session read in download-range mode has no failover: its bytes
	// are the failed release's, so after a permanent failure (article missing
	// that repair could not fix, a lost original) every retry would fail the
	// same way until the session times out. End it now. Transient failures
	// keep the session and the retryable 503.
	if g.sess.isKind() && permanentSourceFailure(cause) {
		m.Stop(g.sess.id)
	}
}

func (m *Manager) serveDownloadRange(w http.ResponseWriter, r *http.Request, s *session) {
	s.mu.Lock()
	g := s.cur
	unchanged := g == s.virtualGen
	etag, modified := s.etag, s.modTime
	s.mu.Unlock()
	if !unchanged {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if g == nil || !g.acquire() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer g.release()
	name, size := g.src.Name(), g.src.Size()
	w.Header().Set("Content-Type", contentTypeForInfo(g.infoSnapshot(), name, sourceMIME(g.src)))
	w.Header().Set("ETag", etag)
	w = &downloadDeliveryWriter{ResponseWriter: newStallWriter(w, m.opts.WriteStallTimeout), session: s, now: m.now}
	rangefile.ServeChecked(w, r, name, "", size, modified, g.src, func(offset int64, cause error) {
		m.downloadReadFailure(g, offset, cause)
		if s.isKind() && permanentSourceFailure(cause) {
			// Tell the caller the session ended on its source, so a ranged
			// retry is refused instead of preparing another release.
			if ended := core.DownloadSourceEnded(r.Context()); ended != nil {
				ended()
			}
		}
	})
}

// downloadDeliveryWriter records bytes accepted by the client connection.
// Some part clients use download=1 for whole-file playback, so
// those writes are playback-delivery evidence just like ordinary ranges.
type downloadDeliveryWriter struct {
	http.ResponseWriter
	session *session
	now     func() time.Time
}

func (w *downloadDeliveryWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.session.addBytes(n, w.now())
	return n, err
}

func (w *downloadDeliveryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
