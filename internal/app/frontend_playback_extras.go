package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extras"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type extraSurface struct {
	extras *extras.Service
	broker *sessions.Broker
}

func (s extraSurface) TrackExtraMedia(w http.ResponseWriter, r *http.Request, row core.PlaySession) (http.ResponseWriter, *http.Request, func()) {
	if s.broker == nil {
		return w, r, func() {}
	}
	return s.broker.TrackExtraMedia(w, r, row)
}

func (s extraSurface) Lookup(key core.RatingKey) (frontend.Extra, bool) {
	if s.extras == nil {
		return frontend.Extra{}, false
	}
	clip, ok := s.extras.Lookup(key)
	if !ok {
		return frontend.Extra{}, false
	}
	return frontendExtra(clip), true
}

func (s extraSurface) Open(ctx context.Context, key core.RatingKey) (string, string, map[string]string, error) {
	if s.extras == nil {
		return "", "", nil, core.ErrNotFound
	}
	clip, ok := s.extras.Lookup(key)
	if !ok {
		return "", "", nil, core.ErrNotFound
	}
	resolved, err := s.extras.Resolve(ctx, clip)
	if err != nil {
		return "", "", nil, err
	}
	if resolved.AudioURL != "" {
		return "", "", nil, extras.ErrCacheDisabled
	}
	return resolved.Container, resolved.URL, resolved.Headers, nil
}

func frontendExtra(clip extras.Extra) frontend.Extra {
	return frontend.Extra{Key: clip.Key, ParentKey: clip.ParentKey, Title: clip.Title, Kind: clip.Subtype, Source: clip.Site, SourceID: clip.SiteKey, Language: clip.Language, Official: clip.Official, PublishedAt: clip.PublishedAt, Duration: clip.Duration, Height: clip.Size, ClientOnly: clip.Source == extras.SourceClientYouTube}
}

func toExtraClip(e extras.Extra) frontend.ExtraClip {
	return frontend.ExtraClip{
		Key:         e.Key,
		ParentKey:   e.ParentKey,
		ParentTitle: e.ParentTitle,
		Title:       e.Title,
		Subtype:     e.Subtype,
		ExtraType:   e.ExtraType,
		Site:        e.Site,
		SiteKey:     e.SiteKey,
		DiscoverKey: e.DiscoverKey,
		Language:    e.Language,
		Official:    e.Official,
		PublishedAt: e.PublishedAt,
		Size:        e.Size,
		Duration:    e.Duration,
		Source:      e.Source,
	}
}

func (s extraSurface) Enabled() bool {
	return s.extras != nil && s.extras.Enabled()
}

func (s extraSurface) ClientYouTubeAvailable() bool {
	return s.extras != nil && s.extras.ClientYouTubeAvailable()
}

func (s extraSurface) List(ctx context.Context, parent *core.Title, lang string) ([]frontend.ExtraClip, error) {
	if s.extras == nil {
		return nil, nil
	}
	list, err := s.extras.List(ctx, parent, lang)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	out := make([]frontend.ExtraClip, len(list))
	for i, clip := range list {
		out[i] = toExtraClip(clip)
	}
	return out, nil
}

func (s extraSurface) Clip(key core.RatingKey) (frontend.ExtraClip, bool) {
	if s.extras == nil {
		return frontend.ExtraClip{}, false
	}
	clip, ok := s.extras.Lookup(key)
	if !ok {
		return frontend.ExtraClip{}, false
	}
	return toExtraClip(clip), true
}

func (s extraSurface) Resolve(ctx context.Context, e frontend.ExtraClip) (frontend.ResolvedExtra, error) {
	if s.extras == nil {
		return frontend.ResolvedExtra{}, core.ErrNotFound
	}
	clip, ok := s.extras.Lookup(e.Key)
	if !ok {
		clip = extras.Extra{
			Key:         e.Key,
			ParentKey:   e.ParentKey,
			ParentTitle: e.ParentTitle,
			Title:       e.Title,
			Subtype:     e.Subtype,
			ExtraType:   e.ExtraType,
			Site:        e.Site,
			SiteKey:     e.SiteKey,
			DiscoverKey: e.DiscoverKey,
			Language:    e.Language,
			Official:    e.Official,
			PublishedAt: e.PublishedAt,
			Size:        e.Size,
			Duration:    e.Duration,
			Source:      e.Source,
		}
	}
	cached, err := s.extras.CacheExtra(ctx, clip)
	if extraCacheBypass(err) {
		r, resolveErr := s.extras.Resolve(ctx, clip)
		if resolveErr != nil {
			return frontend.ResolvedExtra{}, resolveErr
		}
		if r.AudioURL != "" {
			return frontend.ResolvedExtra{}, err
		}
		return frontend.ResolvedExtra{URL: r.URL, Container: r.Container, Headers: r.Headers, Expires: r.Expires}, nil
	}
	if err != nil {
		return frontend.ResolvedExtra{}, err
	}
	return frontend.ResolvedExtra{LocalPath: cached.Path, Container: "mp4"}, nil
}

// ServeTrailer is called after the frontend has authorized the parent item.
func (s extraSurface) ServeTrailer(w http.ResponseWriter, r *http.Request, key core.RatingKey, identityPrefix string, allowURL func(string) bool) bool {
	if s.extras == nil {
		return false
	}
	clip, ok := s.extras.Lookup(key)
	if !ok || !clip.IsTrailer() {
		return false
	}
	ctx := r.Context()
	if s.extras.CanStreamExtra(clip) {
		if err := rangefile.ServeExtra(w, r, s, key, identityPrefix); err == nil {
			return true
		}
	} else {
		if file, mime, err := s.OpenCachedExtra(ctx, key); err == nil {
			defer file.Close()
			w.Header().Set("Content-Type", mime)
			if err := rangefile.ServeFile(w, r, "trailer.mp4", identityPrefix+filepath.Base(file.Name()), time.Time{}, file); err == nil {
				return true
			}
			w.Header().Del("Content-Type")
		}
	}
	_, serve := s.extras.DirectTrailer(clip, allowURL)
	serveTrailerRelay(w, r, serve)
	return true
}

func serveTrailerRelay(w http.ResponseWriter, r *http.Request, serve func(http.ResponseWriter, *http.Request) error) {
	if r.Context().Err() != nil {
		panic(http.ErrAbortHandler)
	}
	if err := serve(w, r); err != nil {
		if r.Context().Err() != nil {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s extraSurface) CinemaReady(ctx context.Context, key core.RatingKey) bool {
	if s.extras == nil {
		return false
	}
	clip, ok := s.extras.Lookup(key)
	return ok && s.extras.CinemaReady(ctx, clip)
}

func (s extraSurface) PrewarmBytes() int64 {
	if s.extras == nil {
		return 0
	}
	return s.extras.PrewarmBytes()
}

// cinemaSurface serves the same preroll selection Plex prepends to a movie,
// using viewer-authorized similar and library rows. A title the viewer cannot
// open is omitted, so a restricted viewer never receives its trailer.
type cinemaSurface struct {
	exp    frontend.Experience
	extras *extras.Service
}

func (s cinemaSurface) Trailers(ctx context.Context, viewer *core.Viewer, device core.Device, feature core.RatingKey, limit int) ([]frontend.Extra, error) {
	if s.exp == nil || s.extras == nil || !s.extras.Enabled() || limit <= 0 {
		return nil, nil
	}
	// A plugin library item (an adult scene, a sports event, an audiobook) has
	// no related catalogue films; the fallback picked popular movie trailers to
	// play before it.
	if feature.IsPluginKey() {
		return nil, nil
	}
	detail, err := s.exp.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: feature})
	if err != nil {
		return nil, err
	}
	if detail.Title.Type != core.TypeMovie {
		return nil, nil
	}
	titles, err := s.candidates(ctx, viewer, device, feature)
	if err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(titles))
	for _, title := range titles {
		keys = append(keys, title.Key)
	}
	watched := map[core.RatingKey]bool{}
	if len(keys) > 0 {
		status, err := s.exp.UserData(ctx, viewer, keys)
		if err != nil {
			return nil, err
		}
		for key, row := range status {
			watched[key] = row.ViewCount > 0
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	streams := extraSurface{extras: s.extras}
	return frontend.SelectCinemaTrailers(ctx, detail.Title, titles, limit,
		func(_ int, title core.Title) bool { return watched[title.Key] },
		func(_ int, title core.Title) []frontend.Extra {
			item, err := s.exp.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: title.Key})
			if err != nil {
				return nil
			}
			return item.Extras
		},
		func(key core.RatingKey) bool { return streams.CinemaReady(ctx, key) },
	), nil
}

func (s cinemaSurface) candidates(ctx context.Context, viewer *core.Viewer, device core.Device, feature core.RatingKey) ([]core.Title, error) {
	page, err := s.exp.Similar(ctx, viewer, device, feature, frontend.ItemQuery{Limit: 24, Types: []core.MediaType{core.TypeMovie}})
	if err != nil {
		return nil, err
	}
	titles := append([]core.Title(nil), page.Page.Items...)
	if len(titles) > 0 {
		return titles, nil
	}
	library, err := s.exp.LibraryItems(ctx, viewer, device, "1", frontend.ItemQuery{Limit: 24, Types: []core.MediaType{core.TypeMovie}, Sort: core.SortPopularity, Desc: true})
	if err != nil {
		return nil, err
	}
	return library.Items, nil
}

type subtitleSurface struct {
	app     *App
	exp     frontend.Experience
	surface string
}

func (s subtitleSurface) Enabled() bool {
	return s.app != nil && s.app.subtitles != nil && s.app.subtitles.Enabled()
}

func (s subtitleSurface) Search(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey, language string) ([]frontend.SubtitleOffer, error) {
	if !s.Enabled() || s.exp == nil {
		return nil, nil
	}
	detail, err := s.exp.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: key})
	if err != nil {
		return nil, err
	}
	release := ""
	if s.app.playback != nil && viewer != nil && device.ID != "" {
		if session := s.app.playSessionOn(s.surface, viewer.ID, device.ID, key); session != nil && session.Resolution != nil {
			release = session.Resolution.Release.Name
		}
	}
	languages, err := s.subtitleSearchLanguages(ctx, &detail.Title, viewer, language, device.ID)
	if err != nil {
		return nil, err
	}
	var hash string
	var size int64
	if len(languages) > 0 {
		release, hash, size = s.subtitleSearchSource(ctx, &detail.Title, viewer, device.ID, release)
	}
	found, err := s.app.subtitles.SearchOnDemandLanguagesWithHash(ctx, &detail.Title, languages, release, hash, size)
	if err != nil {
		return nil, err
	}
	out := make([]frontend.SubtitleOffer, 0, len(found))
	for _, candidate := range found {
		name := candidate.Release
		if name == "" {
			name = candidate.FileName
		}
		lang := candidate.Language
		if lang == "" {
			lang = language
		}
		provider := candidate.Provider
		if provider == "" {
			provider = "OpenSubtitles"
		}
		out = append(out, frontend.SubtitleOffer{
			ID: strconv.FormatInt(candidate.FileID, 10), Language: lang, Name: name,
			Provider: provider, Format: "srt", Author: candidate.Uploader, Downloads: candidate.DownloadCount,
			Rating: candidate.Ratings, HearingImpaired: candidate.HearingImp, Forced: candidate.Forced,
			HashMatch: candidate.HashMatch, AITranslated: candidate.AITranslated,
		})
	}
	return out, nil
}

func (s subtitleSurface) Download(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey, offerID string) (int, error) {
	return s.DownloadForPlayback(ctx, frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: frontend.Protocol(s.surface)}, key, offerID, frontend.SubtitlePlaybackTarget{})
}

func (s subtitleSurface) DownloadForPlayback(ctx context.Context, access frontend.SessionAccess, key core.RatingKey, offerID string, target frontend.SubtitlePlaybackTarget) (int, error) {
	viewer, device := access.Viewer, access.Device
	if !s.Enabled() || s.exp == nil {
		return 0, core.ErrNotFound
	}
	fileID, err := strconv.ParseInt(offerID, 10, 64)
	if err != nil || fileID <= 0 {
		return 0, core.ErrNotFound
	}
	detail, err := s.exp.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: key})
	if err != nil {
		return 0, err
	}
	if viewer == nil {
		return 0, core.ErrUnauthorized
	}
	var broker *sessions.Broker
	if s.app.frontends != nil {
		broker = s.app.frontends.broker
	}
	var playSessionID, revision string
	var lease *playback.SubtitleSource
	if broker == nil && target.SessionID != "" {
		return 0, core.ErrSourceChanged
	}
	if broker != nil {
		err = broker.WithManualSubtitleSource(ctx, access, key, target, func(sessionID string, ps *core.PlaySession) error {
			if ps == nil {
				return nil
			}
			playSessionID, revision = sessionID, core.SourceRevision(ps)
			var err error
			lease, err = s.app.playback.LeaseManualSubtitleSource(ctx, ps.ID, revision)
			return err
		})
		if err != nil {
			return 0, err
		}
		if lease != nil {
			defer lease.Close()
		}
	}

	var commit frontend.CommitSubtitleDownload
	if s.app.db != nil {
		commit, err = sessions.NewSubtitleIntents(s.app.db).BeginDownload(ctx, viewer.ID, key)
		if err != nil {
			return 0, err
		}
	}
	info, err := s.app.subtitles.DownloadOnDemand(ctx, &detail.Title, fileID)
	if err != nil {
		return 0, err
	}
	if commit != nil {
		if err := commit(ctx); err != nil {
			return 0, err
		}
	}
	if lease != nil {
		target.SessionID = playSessionID
		var published core.StreamInfo
		err = broker.WithManualSubtitleSource(ctx, access, key, target, func(_ string, current *core.PlaySession) error {
			if current == nil || current.ID != lease.Session.ID || core.SourceRevision(current) != revision {
				return core.ErrSourceChanged
			}
			var err error
			published, err = lease.Attach(ctx, info)
			return err
		})
		if err != nil {
			return 0, err
		}
		release := ""
		if lease.Session.Resolution != nil {
			release = lease.Session.Resolution.Release.Name
		}
		s.app.subtitles.StartCorrection(lease.Context, &detail.Title, info.ExternalURL, s.app.subtitleLeaseAccess(lease, release))
		return published.Index, nil
	}
	embedded := []core.StreamInfo{}
	if s.app.playback != nil {
		embedded = s.app.playback.Estimate(ctx, &detail.Title, core.ClientCaps{ClientID: device.ID, Product: device.Product, Platform: device.Platform, DeviceName: device.DeviceName, Version: device.Version}).Streams
	}
	for _, stream := range s.app.subtitles.CachedSidecars(&detail.Title, s.app.subtitleUser(ctx, viewer), embedded) {
		if stream.ExternalURL != "" && stream.ExternalURL == info.ExternalURL {
			return stream.Index, nil
		}
	}
	return info.Index, nil
}

func extraCacheBypass(err error) bool {
	return errors.Is(err, extras.ErrCacheUnsupported) || errors.Is(err, extras.ErrCacheDisabled) ||
		errors.Is(err, extras.ErrCacheTooLarge) || errors.Is(err, extras.ErrCachePreparing)
}

func (s extraSurface) OpenCachedExtra(ctx context.Context, key core.RatingKey) (*os.File, string, error) {
	if s.extras == nil {
		return nil, "", core.ErrNotAvailable
	}
	clip, ok := s.extras.Lookup(key)
	if !ok {
		return nil, "", core.ErrNotAvailable
	}
	cached, err := s.extras.CacheExtra(ctx, clip)
	if extraCacheBypass(err) {
		return nil, "", core.ErrNotAvailable
	}
	if err != nil {
		return nil, "", err
	}
	f, err := s.extras.OpenCachedTrailer(cached)
	return f, cached.MIMEType, err
}

func (s extraSurface) CanStreamExtra(e frontend.ExtraClip) bool {
	return s.extras != nil && s.extras.CanStreamExtra(extras.Extra{Source: e.Source})
}

func (s extraSurface) OpenExtraStream(ctx context.Context, key core.RatingKey, progressive bool) (*os.File, io.ReadCloser, error) {
	if s.extras == nil {
		return nil, nil, frontend.ErrNotAvailable
	}
	clip, ok := s.extras.Lookup(key)
	if !ok {
		return nil, nil, frontend.ErrNotAvailable
	}
	file, live, err := s.extras.OpenExtraStream(ctx, clip, progressive)
	if extraCacheBypass(err) {
		return nil, nil, frontend.ErrNotAvailable
	}
	return file, live, err
}
