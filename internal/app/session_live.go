package app

import (
	"bytes"
	"context"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/transcode"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

var liveTagURI = regexp.MustCompile(`URI="([^"]+)"`)

type sessionLive struct {
	service *livetv.Service
	app     *App
	cached  func(context.Context, core.RatingKey) (*core.Title, error)
}

func (l sessionLive) Allowed(ctx context.Context, viewer *core.Viewer, id string) error {
	return l.allowed(ctx, viewer, id, nil)
}

func (l sessionLive) AllowedForOpen(ctx context.Context, viewer *core.Viewer, id string, caps core.ClientCaps) error {
	return l.allowed(ctx, viewer, id, &caps)
}

func (l sessionLive) allowed(ctx context.Context, viewer *core.Viewer, id string, caps *core.ClientCaps) error {
	if l.app != nil && !l.app.cfg.Read().LiveTV.AppsOffered() {
		return core.ErrNotAvailable
	}
	if l.app.liveTVRemote() {
		in := liveTVWorkFor(ctx, viewer)
		in.ID = id
		if caps != nil {
			in.Caps, in.recordAdmission = liveTVClientCaps(*caps), true
		}
		_, err := callLiveTVWorker[any](ctx, l.app, "allowed-channel", in)
		return err
	}
	return l.service.AllowedChannelCached(ctx, viewer, id, l.cached)
}
func (l sessionLive) AllowedSession(ctx context.Context, viewer *core.Viewer, id, sessionID string) error {
	if l.app.liveTVRemote() {
		in := liveTVWorkFor(ctx, viewer)
		in.ID, in.Session = id, sessionID
		_, err := callLiveTVWorker[any](ctx, l.app, "allowed-session", in)
		return err
	}
	if l.app != nil && !l.app.cfg.Read().LiveTV.AppsOffered() {
		return core.ErrNotAvailable
	}
	return l.service.AllowedSessionChannelCached(ctx, viewer, id, sessionID, l.cached)
}
func (l sessionLive) DirectAllowed(ctx context.Context, viewer *core.Viewer, target *frontend.DirectLiveTarget) error {
	if target == nil || target.LibraryID <= 0 || l.app == nil {
		return core.ErrNotAvailable
	}
	svc := l.app.pluginLiveService()
	if svc == nil {
		return core.ErrNotAvailable
	}
	_, _, err := svc.AllowViewer(ctx, viewer, target.LibraryID, target.Tab)
	return err
}
func (l sessionLive) TuneDirect(ctx context.Context, viewer *core.Viewer, target *frontend.DirectLiveTarget, caps core.ClientCaps, clientSession string) (string, *core.MediaInfo, error) {
	if l.app.liveTVRemote() {
		in := liveTVWorkFor(ctx, viewer)
		in.Direct, in.Caps, in.Session = target, liveTVClientCaps(caps), clientSession
		out, err := callLiveTVWorker[frontend.LiveTVSessionInfo](ctx, l.app, "tune-direct", in)
		return out.ID, out.MediaInfo, err
	}
	if target == nil || target.URL == "" || l.service == nil {
		return "", nil, core.ErrNotAvailable
	}
	surface := core.LiveApp(ctx)
	libID := target.LibraryID
	tab := target.Tab
	var allowCheck func(context.Context, *core.User) error
	var resolve func(context.Context) (livetv.DirectStreamResult, error)
	if l.app != nil {
		allowCheck = func(checkCtx context.Context, u *core.User) error {
			svc := l.app.pluginLiveService()
			if svc == nil {
				return core.ErrNotAvailable
			}
			_, _, err := svc.AllowViewer(core.WithLiveApp(checkCtx, surface), u, libID, tab)
			return err
		}
		if libID > 0 && target.ItemID != "" && viewer != nil {
			itemID := target.ItemID
			viewerCopy := *viewer
			resolve = func(resolveCtx context.Context) (livetv.DirectStreamResult, error) {
				svc := l.app.pluginLiveService()
				if svc == nil {
					return livetv.DirectStreamResult{}, core.ErrNotAvailable
				}
				lib, _, err := svc.AllowViewer(core.WithLiveApp(resolveCtx, surface), &viewerCopy, libID, tab)
				if err != nil {
					return livetv.DirectStreamResult{}, err
				}
				stream, err := svc.Resolve(resolveCtx, lib, itemID)
				if err != nil {
					return livetv.DirectStreamResult{}, err
				}
				return livetv.DirectStreamResult{URL: stream.URL, Headers: stream.Headers}, nil
			}
		}
	}
	info, err := l.service.TuneDirectStream(ctx, viewer, livetv.DirectStream{
		ID:         target.ItemID,
		Title:      target.Title,
		URL:        target.URL,
		Headers:    target.Headers,
		AllowCheck: allowCheck,
		Resolve:    resolve,
	}, liveTVClientCaps(caps), clientSession)
	return info.ID, info.MediaInfo, err
}
func (l sessionLive) Tune(ctx context.Context, viewer *core.Viewer, id string, caps core.ClientCaps, clientSession string) (string, error) {
	if l.app.liveTVRemote() {
		id, _, err := l.TuneMedia(ctx, viewer, id, caps, clientSession)
		return id, err
	}
	info, err := l.service.TuneWithSession(ctx, viewer, id, liveTVClientCaps(caps), clientSession)
	return info.ID, err
}
func (l sessionLive) TuneMedia(ctx context.Context, viewer *core.Viewer, id string, caps core.ClientCaps, clientSession string) (string, *core.MediaInfo, error) {
	if l.app.liveTVRemote() {
		in := liveTVWorkFor(ctx, viewer)
		in.ID, in.Caps, in.Session = id, liveTVClientCaps(caps), clientSession
		in.DeferPlaylist = caps.DeferLivePlaylist
		out, err := callLiveTVWorker[frontend.LiveTVSessionInfo](ctx, l.app, "tune", in)
		return out.ID, out.MediaInfo, err
	}
	info, err := l.service.TuneWithSession(ctx, viewer, id, liveTVClientCaps(caps), clientSession)
	return info.ID, info.MediaInfo, err
}
func (l sessionLive) LiveVideoEncoded(id string) (bool, error) {
	if l.app.liveTVRemote() {
		return callLiveTVWorker[bool](context.Background(), l.app, "encoded", liveTVWorkRequest{ID: id})
	}
	return l.service.LiveVideoEncoded(id)
}

func (l sessionLive) Stop(ctx context.Context, viewer *core.Viewer, id string) error {
	if l.app.liveTVRemote() {
		in := liveTVWorkFor(ctx, viewer)
		in.ID = id
		_, err := callLiveTVWorker[any](ctx, l.app, "stop", in)
		return err
	}
	return l.service.Stop(ctx, id, viewer)
}

func normalizeLiveTail(tail string) string {
	if rest, ok := strings.CutPrefix(tail, "resource-"); ok && rest != "" && !strings.Contains(rest, "/") {
		return "resource/" + rest
	}
	if rest, ok := strings.CutPrefix(tail, "relay-"); ok && rest != "" && !strings.Contains(rest, "/") {
		return "relay/" + rest
	}
	return tail
}

func (l sessionLive) Serve(w http.ResponseWriter, r *http.Request, viewer *core.Viewer, id, tail, base string) {
	if l.app.liveTVRemote() {
		in := liveTVMediaRequest{ID: id, Tail: tail, Base: base, Surface: core.LiveApp(r.Context())}
		if err := l.app.relayLiveTVMedia(w, r, "broker", viewer, in); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	mediasafety.SetHeaders(w)
	// Live TV's Plex adapter can propagate Plex credentials into playlists.
	// Scoped broker paths carry the grant already, so strip credential inputs.
	clean := r.Clone(r.Context())
	clean.Header = r.Header.Clone()
	clean.Header.Del("X-Plex-Token")
	query := url.Values{}
	if offset := r.URL.Query().Get("offset"); offset != "" {
		query.Set("offset", offset)
	}
	if r.URL.Query().Get(livetv.LiveCaptionMediaParam) == "1" {
		query.Set(livetv.LiveCaptionMediaParam, "1")
	}
	clean.URL.RawQuery = query.Encode()
	if normalizeLiveTail(tail) == "stream.ts" {
		// Continuous MPEG-TS for IPTV apps that ask for ".ts". Timelines that
		// are not MPEG-TS fall back to the HLS playlist beside it without
		// resolving against the internal broker path on clean.URL.Path.
		if !l.service.ServeContinuous(w, clean, id, viewer) {
			target := "index.m3u8"
			if base != "" && base != "./" {
				target = base + "index.m3u8"
			}
			w.Header().Set("Location", target)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
		return
	}
	sessionPrefix := "/livetv/sessions/" + id + "/0/"
	p := &livePlaylistWriter{
		ResponseWriter: w,
		from:           []byte(sessionPrefix),
		to:             []byte(base),
		flatSegments:   strings.HasSuffix(base, "/segment/") || strings.HasSuffix(base, "/"+frontend.SiloLiveRecoveryPrefix),
		sessionPrefix:  sessionPrefix,
		base:           base,
	}
	defer p.finish()
	tail = normalizeLiveTail(tail)
	parts := strings.Split(tail, "/")
	switch {
	case tail == "index.m3u8":
		l.service.ServePlaylist(p, clean, id, viewer)
	case len(parts) == 2 && parts[0] == "resource" && parts[1] != "":
		l.service.ServeResource(p, clean, id, parts[1], viewer)
	case len(parts) == 2 && parts[0] == "relay":
		n, ok := transcode.ParseSegmentName(parts[1])
		if !ok {
			http.NotFound(p, clean)
			return
		}
		l.service.ServeRelaySegment(p, clean, id, n, viewer)
	default:
		http.NotFound(p, clean)
	}
}

type livePlaylistWriter struct {
	http.ResponseWriter
	from, to          []byte
	flatSegments      bool
	sessionPrefix     string
	base              string
	buf               bytes.Buffer
	decided, playlist bool
	status            int
}

func (w *livePlaylistWriter) decide() {
	if !w.decided {
		w.decided = true
		w.playlist = strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "mpegurl")
		if w.playlist {
			w.Header().Del("Content-Length")
		}
	}
}
func (w *livePlaylistWriter) WriteHeader(status int) {
	w.decide()
	if w.playlist {
		w.status = status
	} else {
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *livePlaylistWriter) Write(p []byte) (int, error) {
	w.decide()
	if w.playlist {
		return w.buf.Write(p)
	}
	return w.ResponseWriter.Write(p)
}
func (w *livePlaylistWriter) Flush() {
	if !w.playlist {
		if f, ok := w.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
	}
}
func (w *livePlaylistWriter) finish() {
	if w.playlist {
		if w.status != 0 {
			w.ResponseWriter.WriteHeader(w.status)
		}
		if w.flatSegments {
			_, _ = w.ResponseWriter.Write(rewriteSiloLivePlaylist(w.buf.Bytes(), w.sessionPrefix, w.base))
			return
		}
		_, _ = w.ResponseWriter.Write(bytes.ReplaceAll(w.buf.Bytes(), w.from, w.to))
	}
}

func rewriteSiloLivePlaylist(body []byte, sessionPrefix, base string) []byte {
	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if !strings.HasPrefix(trim, "#") {
			lines[i] = rewriteSiloLiveURI(trim, sessionPrefix, base)
			continue
		}
		lines[i] = liveTagURI.ReplaceAllStringFunc(line, func(m string) string {
			parts := liveTagURI.FindStringSubmatch(m)
			if len(parts) < 2 {
				return m
			}
			return `URI="` + rewriteSiloLiveURI(parts[1], sessionPrefix, base) + `"`
		})
	}
	return []byte(strings.Join(lines, "\n"))
}

func rewriteSiloLiveURI(raw, sessionPrefix, base string) string {
	rel := strings.TrimSpace(raw)
	rel = strings.TrimPrefix(rel, sessionPrefix)
	rel, _, _ = strings.Cut(rel, "?")
	switch {
	case rel == "index.m3u8":
		return base + "index.m3u8"
	case strings.HasPrefix(rel, "resource/"):
		key := strings.TrimPrefix(rel, "resource/")
		if key != "" && !strings.Contains(key, "/") {
			return base + "resource-" + key
		}
	case strings.HasPrefix(rel, "relay/"):
		seg := strings.TrimPrefix(rel, "relay/")
		if seg != "" && !strings.Contains(seg, "/") {
			return base + "relay-" + seg
		}

	}
	return strings.ReplaceAll(raw, sessionPrefix, base)
}

// liveTVClientCaps supplies frontend delivery requirements to the neutral host.
func liveTVClientCaps(caps core.ClientCaps) core.ClientCaps {
	policy := frontendHostPolicy(caps.Protocol)
	if policy.ProbeLiveInput {
		caps.ProbeLiveInput = true
	}
	if policy.BestEffortLiveStart {
		caps.BestEffortLiveStart = true
	}
	caps.ProbeLiveWithoutCodecs = caps.ProbeLiveWithoutCodecs || clientreg.HasQuirk(clientreg.Identity{Product: caps.Product, Platform: caps.Platform, Device: caps.Device, Version: caps.Version}, "probe-hls-without-codecs")
	return caps
}

func (l sessionLive) LiveWindow(ctx context.Context, id string) (frontend.LiveWindow, error) {
	if l.app.liveTVRemote() {
		return callLiveTVWorker[frontend.LiveWindow](ctx, l.app, "window", liveTVWorkRequest{ID: id})
	}
	window, err := l.service.LiveWindow(ctx, id)
	if err == nil {
		window.TimeshiftMinutes = l.service.LiveTimeshiftMinutes(ctx, id)
	}
	return window, err
}

func (l sessionLive) TouchLiveSession(ctx context.Context, viewer *core.Viewer, id string) error {
	if l.app.liveTVRemote() {
		in := liveTVWorkFor(ctx, viewer)
		in.ID = id
		_, err := callLiveTVWorker[any](ctx, l.app, "touch", in)
		return err
	}
	return l.service.TouchLiveSession(ctx, viewer, id)
}
