package plex

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// setArtworkHeaders keeps remote SVG (or an upstream HTML error page) from
// executing on Ether's origin when opened directly. Plex and the owner UI share
// an origin, and the latter stores its owner credential in localStorage. Image
// requests can carry a viewer's query token, so viewer authentication alone does
// not make an active artwork document safe for the owner's browser.
func setArtworkHeaders(h http.Header, contentType string) {
	h.Set("Content-Type", contentType)
	h.Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
}

// ---------------------------------------------------------------------------
// Artwork cache: an in-memory LRU of fetched TMDB images, with request
// coalescing so a grid of posters is fetched once.

func tmdbSize(w int) string { return kitimages.TMDBSize(w) }

var tmdbSizeRe = regexp.MustCompile(`/t/p/(w\d+|h\d+|original)/`)

// resizeTMDBURL rewrites the size segment of a TMDB image URL.
func resizeTMDBURL(u string, width int) string {
	if !tmdbSizeRe.MatchString(u) {
		return u
	}
	return tmdbSizeRe.ReplaceAllString(u, "/t/p/"+tmdbSize(width)+"/")
}

// ---------------------------------------------------------------------------
// Handlers

// refreshingArtworkCatalog keeps the primary title for the lifetime of one
// artwork request. Parent and collection member reads use the same element.
type refreshingArtworkCatalog struct {
	frontend.Catalog
	element string
	key     frontend.RatingKey
	loaded  bool
	title   *frontend.Title
	err     error
}

func (c *refreshingArtworkCatalog) StoredTitle(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
	if key != c.key {
		return c.lookup(ctx, key)
	}
	if !c.loaded {
		c.title, c.err = c.lookup(ctx, key)
		c.loaded = true
	}
	return c.title, c.err
}

// titleArtworkPath matches the title's own art selection before parent fallback.
func titleArtworkPath(t *frontend.Title, element string) string {
	switch element {
	case "art", "background":
		return t.BackdropPath
	case "clearLogo", "logo":
		return t.LogoPath
	case "banner":
		return ""
	default:
		if t.Type == frontend.TypeEpisode && t.StillPath != "" {
			return t.StillPath
		}
		return t.PosterPath
	}
}

// memoryTitles is the catalogue's read of titles held without a row
// (catalog.MemoryTitle).
type memoryTitles interface {
	MemoryTitle(context.Context, frontend.RatingKey) (*frontend.Title, bool, error)
}

// lookup refreshes a stale row through Get when the mirrored row lacks the
// requested artwork. When it already has the requested path and passes the
// catalogue's visibility gates (CachedGet: release, season and adult
// checks), poster grids read it without waiting on a live metadata refresh.
// A hidden, missing or artless row still goes through Get, which decides.
// A search or list hit without a row is read from memory so fetching its
// thumbnail never promotes it into the library.
func (c *refreshingArtworkCatalog) lookup(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
	if m, ok := c.Catalog.(memoryTitles); ok {
		t, stored, err := m.MemoryTitle(ctx, key)
		switch {
		case err != nil:
			return nil, err
		case t != nil:
			return t, nil
		case !stored:
			return nil, frontend.ErrNotFound
		}
	}
	if cached, ok := c.Catalog.(frontend.CachedTitleReader); ok {
		if t, err := cached.CachedGet(ctx, key); err == nil && t != nil && t.Key == key &&
			titleArtworkPath(t, c.element) != "" {
			return t, nil
		}
	}
	return c.Get(ctx, key)
}

// UndatedSearchHit forwards catalog.UndatedSearchHit to the artwork source.
func (c *refreshingArtworkCatalog) UndatedSearchHit(ctx context.Context, key frontend.RatingKey) bool {
	u, ok := c.Catalog.(frontend.UndatedSearchHitCatalog)
	return ok && u.UndatedSearchHit(ctx, key)
}

// serveGeneratedPoster serves Ether's poster for a movie or show the viewer
// may see that has no artwork. Seasons and episodes point at their show's
// thumb, so they reach this through the show.
func (s *Server) serveGeneratedPoster(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, element string, width int, catalog *refreshingArtworkCatalog) bool {
	if s.svc().generatedPosters == nil || (element != "thumb" && element != "poster") || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindShow) {
		return false
	}
	ctx := r.Context()
	t, err := catalog.StoredTitle(ctx, key)
	if err != nil || t == nil || t.Key != key || t.Adult || s.futurePlaybackTitle(t) || !s.visibleOrWatchlistTitle(ctx, FromContext(ctx), t) {
		return false
	}
	if width == 0 {
		width = photoCanvasWidth(r, false)
		if width == 0 {
			width = unsizedImageWidth(r, element, 0)
		}
	}
	data, ct, ok, err := frontend.RenderTitlePoster(ctx, s.svc().generatedPosters, t, kitimages.PosterWidthBucket(width))
	if !ok || err != nil {
		return false
	}
	if data, ct, err = s.transformPhoto(r, data, ct); err != nil {
		return false
	}
	h := w.Header()
	h.Add("Vary", "X-Plex-Product")
	h.Add("Vary", "X-Plex-Token")
	writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
	return true
}

func (s *Server) artPath(ctx context.Context, key frontend.RatingKey, element string, catalog *refreshingArtworkCatalog) (string, int, error) {
	cfg := (FrontendArtwork{Server: s}).cfg()
	cfg.Catalog = catalog
	pr := FromContext(ctx)
	cfg.CollectionDevice = pr.Device
	return frontend.NewArtworkSource(cfg).ArtPath(ctx, frontend.ArtworkRequest{Viewer: pr.User, Item: key, Device: frontend.Device{Product: pr.Product, Platform: pr.Platform}}, element)
}

// handleImage serves /library/metadata/{key}/{element}[/{ts}] and the
// collection/playlist equivalents.
func (s *Server) handleImage(w http.ResponseWriter, r *http.Request) {
	key, err := frontend.ParseRatingKey(chi.URLParam(r, "key"))
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	element := chi.URLParam(r, "element")
	switch element {
	case "thumb", "art", "poster", "banner", "clearLogo", "logo", "background", "composite", "squareArt":
	default:
		s.handleUnknown(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/library/metadata/") && !r.URL.Query().Has("ranked") && r.URL.Query().Get(wideCardImageParam) != "1" {
		if _, kind, lang, ok := decodeDiscoveryArtworkToken(chi.URLParam(r, "ts")); ok && discoveryElementMatchesKind(element, kind) {
			s.serveDiscoveryPoster(w, r, key, kind, lang)
			return
		}
	}
	s.serveItemImage(w, r, key, element, chi.URLParam(r, "ts"))
}

func (s *Server) serveItemImage(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, element, stamp string) {
	r = r.WithContext(kitimages.TrackCachePolicy(r.Context()))
	requestedWidth, height := photoDimensions(r)
	width := photoSourceWidth(r, element == "art" || element == "background" || (element == "thumb" && key.Kind() == frontend.KindEpisode))
	if r.URL.Query().Get("collectionCard") == "1" && key.Kind() == frontend.KindSmart {
		s.serveCardArtwork(w, r, key, element, width)
		return
	}
	if r.URL.Query().Has("ranked") {
		w.Header().Add("Vary", "X-Plex-Product, X-Plex-Platform")
		pr := FromContext(r.Context())
		wide := r.URL.Query().Get("rankshape") == "wide" && rankedHeroArt(pr)
		// An explicit image box overrides the shape on a previously issued URL.
		if requestedWidth > 0 && height > 0 && requestedWidth != height {
			wide = requestedWidth > height
		}
		plain := plainRankedArtwork(pr)
		if !plain && s.serveRankedArtwork(w, r, key, requestedWidth, wide) {
			return
		}
		if element != "art" || !wide || plain {
			element = "thumb"
			width = photoSourceWidth(r, false)
		}
		stamp = ""
		if original, err := url.Parse(r.URL.Query().Get("rv")); err == nil && original.Query().Has("collection") {
			r = r.Clone(r.Context())
			q := r.URL.Query()
			q.Set("collection", original.Query().Get("collection"))
			q.Set("studio", original.Query().Get("studio"))
			r.URL.RawQuery = q.Encode()
		}
	}
	if r.URL.Query().Get(wideCardImageParam) == "1" {
		if s.serveWideCardArtwork(w, r, key, requestedWidth) {
			return
		}
	}
	if element == "thumb" || element == "poster" {
		switch key.Kind() {
		case frontend.KindMovie, frontend.KindShow, frontend.KindSeason:
			r = r.WithContext(context.WithValue(r.Context(), posterPhotoKey{}, itemPosterPhoto))
		}
	}
	catalog := &refreshingArtworkCatalog{Catalog: s.catalog(), key: key, element: element}
	var pluginTitle *frontend.Title
	musicCover := false
	if s.isExpKindKey(key) {
		pr := FromContext(r.Context())
		title, err := s.kindItem(r.Context(), pr, key)
		if err != nil || !s.canSeePluginTitle(r.Context(), pr.User, title) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		pluginTitle = title
		musicCover = s.isMusicCover(r.Context(), title, element)
		if musicCover || (element == "art" || element == "background") && s.isMusicCover(r.Context(), title, "thumb") {
			r = r.WithContext(context.WithValue(r.Context(), musicCoverPhotoKey{}, true))
		}
	}
	if tag, ok := strings.CutPrefix(stamp, artworkChoicePrefix); ok && (element == "thumb" || element == "art" || element == "clearLogo") {
		s.serveArtworkChoice(w, r, key, element, tag)
		return
	}
	if key.Kind() == frontend.KindPlaylist && (element == "thumb" || element == "poster" || element == "composite" || element == "squareArt") && stamp != playlistDefaultPosterStamp {
		if s.servePlaylistPoster(w, r, key, stamp) {
			return
		}
	}
	if reader, ok := s.getHost().Artwork.(frontend.OwnerArtworkReader); ok && key.Kind() != frontend.KindPlaylist {
		kind := ""
		switch element {
		case "poster", "thumb":
			kind = frontend.ImagePoster
			if key.Kind() == frontend.KindEpisode {
				kind = frontend.ImageStill
			}
		case "art", "background":
			kind = frontend.ImageBackdrop
		case "clearLogo", "logo":
			kind = frontend.ImageLogo
		}
		if kind != "" {
			ctx := r.Context()
			var title *frontend.Title
			if key.IsTitleKey() || key.Kind() == frontend.KindSeason || key.Kind() == frontend.KindEpisode {
				t, err := catalog.StoredTitle(ctx, key)
				if err == nil && t != nil && t.Key == key {
					title = t
					ctx = frontend.WithArtworkTitle(ctx, t)
				}
			}
			pr := FromContext(ctx)
			req := frontend.ArtworkRequest{Viewer: pr.User, Item: key}
			d := s.discovery()
			if policy, ok := reader.(frontend.ArtworkPosterOrdering); ok && policy.UsesOrderedPosters() &&
				kind == frontend.ImagePoster && title != nil && !key.IsPluginKey() &&
				(title.Type == frontend.TypeMovie || title.Type == frontend.TypeShow) && d != nil &&
				d.SelectArtwork(ctx, pr.User, title, pr.Language).PosterVersion != "" {
				s.serveDiscoveryPoster(w, r, key, "poster", pr.Language)
				return
			}
			data, ct, err := reader.OwnerArtwork(ctx, req, kind)
			if err != nil && kind == frontend.ImageStill {
				data, ct, err = reader.OwnerArtwork(ctx, req, frontend.ImagePoster)
			}
			if err == nil {
				if d != nil && (kind == frontend.ImagePoster || kind == frontend.ImageStill) &&
					d.SelectArtwork(ctx, req.Viewer, title, pr.Language).Enabled {
					sourceWidth := photoSourceWidth(r, kind == frontend.ImageStill)
					if rendered, renderedType, renderErr := d.RenderArtworkSized(ctx, req.Viewer, title, "poster", pr.Language, sourceWidth); renderErr == nil {
						data, ct = rendered, renderedType
					}
				}
				data, ct, err = s.transformPhoto(r, data, ct)
				if err == nil && len(data) != 0 {
					w.Header().Add("Vary", "X-Plex-Product")
					w.Header().Add("Vary", "X-Plex-Token")
					writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
					return
				}
				if err != nil && !musicCover {
					writeHTTPError(w, http.StatusBadGateway)
					return
				}
			}
		}
	}

	if key.IsPreroll() && s.prerollThumb(w, r, key) {
		return
	}
	if element == "composite" || element == "squareArt" {
		element = "thumb"
	}
	if pluginTitle != nil {
		if musicCover {
			s.serveMusicCover(w, r, pluginTitle, element, width)
			return
		}
		s.servePluginItemImage(w, r, pluginTitle, element, width)
		return
	}
	raw := r.URL.Query().Get("collection")
	if raw == "" && s.serveCollectionArtwork(w, r, key, element, width) {
		return
	}
	path, defWidth, err := s.artPath(r.Context(), key, element, catalog)
	if (key.Kind() == frontend.KindSeason || key.Kind() == frontend.KindEpisode) && (element == "thumb" || element == "poster") {
		d := s.discovery()
		t := catalog.title
		pr := FromContext(r.Context())
		if d != nil && t != nil && t.Key == key && !t.IsFutureRelease(s.now()) && s.visibleTitle(r.Context(), pr.User, t) {
			if pin := d.SelectArtwork(r.Context(), pr.User, t, pr.Language).PinnedChildPath; pin != "" {
				path, err = pin, nil
			}
		}
	}
	if err == nil && path != "" && (element == "art" || element == "background") {
		// A client loading the backdrop shows its UltraBlur colours next:
		// compute them now if they are not known (the title read is the
		// one artPath made).
		if t, terr := catalog.StoredTitle(r.Context(), key); terr == nil && t != nil && t.Key == key && ultraBlurType(t.Type) {
			s.ultraBlurFor(key, t.BackdropPath, t.ItemRef.Plugin(), true)
		}
	}
	if raw != "" || err != nil || path == "" {
		t, _, e := s.lookupPlaceholder(r.Context(), FromContext(r.Context()), key, raw)
		if e != nil && raw == "" {
			t, e = s.scheduledEpisode(r.Context(), FromContext(r.Context()), key)
		}
		if e != nil && raw == "" && key.Kind() == frontend.KindEpisode {
			ctx, pr := r.Context(), FromContext(r.Context())
			if episode, err := s.artworkTitle(withStoredPolicy(ctx), key); err == nil {
				if waiting := s.gatedEpisode(ctx, pr, episode); waiting != nil {
					t, e = waiting, nil
				}
			}
		}
		if e != nil && raw == "" && key.IsTitleKey() {
			if wt, werr := catalog.StoredTitle(r.Context(), key); werr == nil && wt != nil && wt.Key == key && s.watchlistArtworkAllowed(r.Context(), FromContext(r.Context()), wt) {
				t, e = wt, nil
			}
		}
		if e != nil {
			if s.servePlexOverlayImage(w, r, key, element, catalog.StoredTitle) || (raw == "" && s.serveGeneratedPoster(w, r, key, element, width, catalog)) {
				return
			}
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if raw != "" && r.URL.Query().Get("studio") != "" && (element == "thumb" || element == "poster") {
			if data, ct, err := s.renderPlaceholderStudio(r, t, width); err == nil {
				data, ct, err = s.transformPhoto(r, data, ct)
				if err == nil {
					w.Header().Set("Vary", "X-Plex-Token, X-Plex-Language, X-Plex-Product")
					writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
					return
				}
			}
		}
		path := t.PosterPath
		if t.Type == frontend.TypeEpisode {
			path = t.StillPath
		}
		if element == "art" || element == "background" {
			path = t.BackdropPath
		}
		if element != "thumb" && element != "poster" && element != "art" && element != "background" {
			path = ""
		}
		if path == "" {
			if s.servePlexOverlayImage(w, r, key, element, catalog.StoredTitle) || (raw == "" && s.serveGeneratedPoster(w, r, key, element, width, catalog)) {
				return
			}
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if width <= 0 && height == 0 {
			r, width = unsizedRemoteImage(r, element, 500)
		}
		s.serveTitleArtwork(w, r, key, t, element, path, width)
		return
	}
	if t := catalog.title; t != nil && t.Key == key && titleArtworkPath(t, element) == path {
		r = r.WithContext(s.withArtworkStamp(r.Context(), t, element, stamp))
	}
	if width <= 0 && height == 0 {
		r, width = unsizedRemoteImage(r, element, defWidth)
	}
	s.serveTitleArtwork(w, r, key, catalog.title, element, path, width)
}

// Both catalogue hits and authorized fallback titles can carry automatic
// posters. Use the same quality-aware source in both cases.
func (s *Server) serveTitleArtwork(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, t *frontend.Title, element, path string, width int) {
	if t != nil && t.Key == key && (element == "poster" || element == "thumb") &&
		(t.Type == frontend.TypeMovie || t.Type == frontend.TypeShow) && t.PosterPath == path {
		r = r.WithContext(context.WithValue(r.Context(), catalogPosterKey{}, catalogPoster{t, width}))
	}
	s.serveRemoteImage(w, r, s.svc().imageURL(path, tmdbSize(width)))
}

type catalogPosterKey struct{}

type catalogPoster struct {
	title *frontend.Title
	width int
}

// Direct backdrop URLs have no fit parameters. Serve a TV-sized variant
// through the same cache as explicitly sized photo requests.
func unsizedRemoteImage(r *http.Request, element string, def int) (*http.Request, int) {
	if element != "art" && element != "background" {
		return r, unsizedImageWidth(r, element, def)
	}
	r = r.Clone(r.Context())
	q := r.URL.Query()
	q.Set("width", "1920")
	r.URL.RawQuery = q.Encode()
	return r, 1920
}

// unsizedImageWidth is the source width for an image request that names no
// size. Clients such as Plezy load /thumb and /art without transcode
// parameters; the TMDB original is a 2-8 MB 4K file that took up to 8 s per
// image. Serve what a 1080p TV can show instead: w1280 art, w780 for posters
// and stills, or the artwork source's own smaller default.
func unsizedImageWidth(r *http.Request, element string, def int) int {
	if element == "art" || element == "background" {
		return 1280
	}
	pr := FromContext(r.Context())
	if (element == "thumb" || element == "poster") && frontend.ClassifyDevice(pr.Product, pr.Platform, pr.Device) == "tv" {
		return 780
	}
	if def > 0 && def <= 780 {
		return def
	}
	return 780
}

// servePlexOverlayImage is the last-resort artwork path: only when the owner
// toggle is on and this key already has a cached overlay URL for the element.
func (s *Server) servePlexOverlayImage(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, element string,
	loadTitle func(context.Context, frontend.RatingKey) (*frontend.Title, error),
) bool {
	remote := s.plexMetaRemoteImage(r.Context(), key, element)
	if remote == "" {
		return false
	}
	// This runs when the catalogue art path refused or had nothing, which
	// includes titles this viewer may not see: check before serving.
	t, err := loadTitle(r.Context(), key)
	if err != nil || t == nil || t.Adult || !t.IsReleased(s.now()) || !s.visibleOrWatchlistTitle(r.Context(), FromContext(r.Context()), t) {
		return false
	}
	if err := s.writeRemoteImage(w, r, remote); err != nil {
		writeHTTPError(w, http.StatusNotFound)
	}
	return true
}

func (s *Server) serveRemoteImage(w http.ResponseWriter, r *http.Request, u string) {
	if err := s.writeRemoteImage(w, r, u); err != nil {
		if errors.Is(err, frontend.ErrNotFound) || s.svc().images != nil && s.svc().images.IsNotFound(err) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if r.Context().Err() == nil {
			s.log.Debug("image fetch failed", "url", u, "err", err)
		}
		writeHTTPError(w, http.StatusBadGateway)
	}
}

func (s *Server) writeRemoteImage(w http.ResponseWriter, r *http.Request, u string) error {
	r = r.WithContext(kitimages.TrackCachePolicy(r.Context()))
	width, height := photoDimensions(r)
	if width > 0 || height > 0 {
		r = r.WithContext(kitimages.WithRasterFit(r.Context()))
	}
	var img *frontend.ArtworkRemoteImage
	var err error
	if poster, ok := r.Context().Value(catalogPosterKey{}).(catalogPoster); ok {
		if cache, ok := s.svc().images.(frontend.CatalogPosterCache); ok {
			data, ct, readErr := cache.GetCatalogPoster(r.Context(), poster.title, poster.title.PosterPath, FromContext(r.Context()).Language, poster.width)
			if readErr == nil {
				img = &frontend.ArtworkRemoteImage{Data: data, ContentType: ct}
			}
		}
	}
	if img == nil {
		img, err = s.svc().images.Get(r.Context(), u, s.now())
		if err != nil {
			return err
		}
	}
	if img == nil || len(img.Data) == 0 {
		return frontend.ErrNotFound
	}
	// When the sharper original was wanted but could not be fetched, the
	// smaller image is a stand-in: it must keep revalidating, whatever
	// freshness the URL or stamp would otherwise earn, so the sharper image
	// shows up on a later request.
	smallerFallback := false
	if original, fit := largerPhotoSource(r, u, img.Data, img.ContentType); original != "" {
		if larger, fetchErr := s.svc().images.Get(r.Context(), original, s.now()); fetchErr != nil {
			smallerFallback = true
		} else if r.Context().Value(posterPhotoKey{}) != itemPosterPhoto || fit.improves(larger.Data) {
			img = larger
		}
	}
	data, ct, err := s.transformPhoto(r, img.Data, img.ContentType)
	if err != nil {
		return err
	}
	h := w.Header()
	h.Add("Vary", "X-Plex-Product")
	h.Add("Vary", "X-Plex-Token")
	cacheControl := kitimages.Revalidate
	if smallerFallback {
		// keep revalidating
	} else if explicit, _ := r.Context().Value(explicitPhotoURLKey{}).(bool); explicit {
		if cache, ok := s.svc().images.(frontend.ArtworkImmutableURLCache); ok && cache.IsImmutableURL(u) {
			cacheControl = kitimages.Immutable
		}
	} else if stamped, _ := r.Context().Value(stampedArtworkKey{}).(bool); stamped {
		if cache, ok := s.svc().images.(frontend.ArtworkImmutableURLCache); ok && cache.IsImmutableURL(u) {
			cacheControl = stampedArtworkCacheControl
		}
	}
	writeArtworkBytes(w, r, data, ct, cacheControl)
	return nil
}

type explicitPhotoURLKey struct{}
type stampedArtworkKey struct{}

// stampedArtworkCacheControl lets Plex clients cache content-stamped artwork
// URLs (/library/metadata/{key}/{element}/{ts}) locally for 7 days while
// keeping responses private per viewer (Vary: X-Plex-Product, X-Plex-Token).
const stampedArtworkCacheControl = "private, max-age=604800"

// withArtworkStamp grants seven-day freshness to the provider artwork named
// by the current stamp. An owner's stamp remains revalidating when the owner
// file is unavailable and the provider artwork is served in its place.
func (s *Server) withArtworkStamp(ctx context.Context, t *frontend.Title, element, ts string) context.Context {
	if ts == "" || ts == "1" || strings.HasPrefix(ts, "1-p") {
		return ctx
	}
	var issued, kind string
	switch element {
	case "thumb", "poster", "composite", "squareArt":
		issued = s.stampedThumbURL(t, imageStamp(t))
		kind = frontend.ImagePoster
	case "art", "background":
		issued = s.stampedArtURL(t, imageStamp(t))
		kind = frontend.ImageBackdrop
	}
	if issued == "" || issued[strings.LastIndexByte(issued, '/')+1:] != ts || s.ownerArtworkVersion(t, kind) != "" {
		return ctx
	}
	return context.WithValue(ctx, stampedArtworkKey{}, true)
}

func (s *Server) servePlaylistPoster(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, stamp string) bool {
	tag, candidate := strings.CutPrefix(stamp, playlistPosterPreviewPrefix)
	if !candidate {
		tag = ""
	}
	if store, ok := s.getHost().Artwork.(frontend.PlaylistPosterArtwork); ok {
		req := frontend.ArtworkRequest{Viewer: FromContext(r.Context()).User, Item: key}
		if data, ct, err := store.ReadPlaylistPoster(r.Context(), req, tag); err == nil {
			data, ct, err = s.transformPhoto(r, data, ct)
			if err != nil {
				writeHTTPError(w, http.StatusBadGateway)
				return true
			}
			w.Header().Add("Vary", "X-Plex-Token")
			writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
			return true
		}
	}
	if candidate {
		writeHTTPError(w, http.StatusNotFound)
	}
	return candidate
}

func writeArtworkBytes(w http.ResponseWriter, r *http.Request, data []byte, contentType, cacheControl string) {
	h := w.Header()
	setArtworkHeaders(h, contentType)
	if width, height := photoDimensions(r); width == 0 && height == 0 {
		h.Add("Vary", "X-Plex-Platform, X-Plex-Device")
	}
	h.Set("Cache-Control", cacheControl)
	if kitimages.NoStore(r.Context()) {
		h.Set("Cache-Control", "private, no-store")
	} else if kitimages.NotModified(w, r, kitimages.ETagFor(r.Context(), data, contentType)) {
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// Person artwork is scoped to one title so authorization requires one catalog lookup.
func (s *Server) servePersonImage(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, kind, identity string) {
	r = r.WithContext(kitimages.TrackCachePolicy(r.Context()))
	width, height := photoDimensions(r)
	if r.Context().Err() != nil {
		return
	}
	t, err := s.artworkTitle(r.Context(), key)
	if r.Context().Err() != nil || err != nil || t == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if s.isExpKindKey(key) {
		if !s.canSeePluginTitle(r.Context(), FromContext(r.Context()).User, t) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
	} else if !t.IsReleased(s.now()) || !s.visibleOrWatchlistTitle(r.Context(), FromContext(r.Context()), t) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	var people []frontend.Person
	switch kind {
	case "actor":
		people = t.Cast
	case "director":
		people = t.Directors
	case "writer":
		people = t.Writers
	case "producer":
		people = t.Crew
	default:
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(identity)
	if err != nil || len(raw) == 0 {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	var (
		imagePath     string
		matchedPerson frontend.Person
	)
	for _, person := range people {
		if person.ThumbPath == string(raw) {
			imagePath = person.ThumbPath
			matchedPerson = person
			break
		}
	}
	if imagePath == "" {
		if ov, ok := s.plexMetaCached(r.Context(), key); ok {
			for _, person := range overlayPeople(ov, kind) {
				if person.Thumb == string(raw) {
					imagePath = person.Thumb
					break
				}
			}
		}
	}
	if imagePath == "" {
		if credits, ok := s.plexCreditsCached(r.Context(), key); ok && credits.HasThumb(string(raw)) {
			imagePath = string(raw)
		}
	}
	if imagePath == "" {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if key.IsPluginKey() && (strings.HasPrefix(imagePath, "https://") || strings.HasPrefix(imagePath, "http://")) {
		pluginID := ""
		if matchedPerson.ThumbPath != "" {
			pluginID = t.ItemRef.Plugin()
		}
		s.servePluginPersonImage(w, r, key, matchedPerson.TMDB, pluginID, imagePath, width)
		return
	}
	if plexImageURL(imagePath) {
		s.serveRemoteImage(w, r, imagePath)
		return
	}
	size := "w185"
	if width > 0 || height > 0 {
		size = tmdbSize(width)
	}
	s.serveRemoteImage(w, r, s.svc().imageURL(imagePath, size))
}

func (s *Server) handlePersonImage(w http.ResponseWriter, r *http.Request) {
	key, err := frontend.ParseRatingKey(chi.URLParam(r, "key"))
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	s.servePersonImage(w, r, key, chi.URLParam(r, "kind"), chi.URLParam(r, "identity"))
}

var personImageRe = regexp.MustCompile(`^/library/metadata/(\d+)/person/(actor|director|writer|producer)/([A-Za-z0-9_-]+)$`)

var metadataImageRe = regexp.MustCompile(`^/library/(?:metadata|collections)/(\d+)/(thumb|art|poster|banner|clearLogo|logo|background|composite|squareArt)(?:/([A-Za-z0-9_-]+))?$`)

func pluginMetadataImagePath(path string) bool {
	if !strings.HasPrefix(path, "/library/metadata/") {
		return false
	}
	m := metadataImageRe.FindStringSubmatch(path)
	if m == nil {
		return false
	}
	key, err := frontend.ParseRatingKey(m[1])
	return err == nil && key.IsPluginKey()
}

var playlistImageRe = regexp.MustCompile(`^/playlists/(\d+)/(composite|thumb|art|background|poster|squareArt)(?:/([A-Za-z0-9_-]+))?$`)
var discoveryImageRe = regexp.MustCompile(`^/library/metadata/(\d+)/discoveryPoster/[^/]+$`)
var partIndexFrameRe = regexp.MustCompile(`^/library/parts/(\d+)/indexes/([^/]+)/(\d+)$`)

// handlePhotoTranscode serves /photo/:/transcode. The url parameter may be
// one of our own artwork paths (relative, or absolute on this server) or an
// absolute TMDB image URL. Each source handler authorizes its artwork
// before transforming the returned bytes.
func (s *Server) handlePhotoTranscode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	// PMS validates dimensions before resolving the image.
	for _, name := range []string{"width", "height"} {
		if q.Has(name) {
			if _, err := strconv.Atoi(photoQueryValue(q, name)); err != nil {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
		}
	}
	// Validate even options handled by the upstream image service.
	for _, name := range []string{"minSize", "upscale", "opacity", "quality", "blur"} {
		if raw, present := firstQuery(q, name); present {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || ((name == "minSize" || name == "upscale") && n != 0 && n != 1) {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			if name == "blur" && n < 0 {
				writeHTTPError(w, http.StatusInternalServerError)
				return
			}
		}
	}
	raw := photoQueryValue(q, "url")
	if !q.Has("url") {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if raw == "" {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	width := photoSourceWidth(r, false)
	u, err := url.Parse(raw)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if m := signedLiveLogoMatch(u); m != nil {
		s.serveSignedLiveLogo(w, r, m[1], m[2])
		return
	}
	if m := accountAvatarPath.FindStringSubmatch(u.Path); m != nil && (u.Scheme == "" || u.Scheme == "http" || u.Scheme == "https") {
		s.serveAccountAvatar(w, r, m[1], m[2])
		return
	}
	// Android can reuse a nested URL from a different server address.
	// Resolve the route under the outer viewer without dialing that address.
	httpURL := u.Scheme == "http" || u.Scheme == "https"
	if ref, ok := strings.CutPrefix(u.Path, liveProgrammeArtPrefix); ok &&
		(!u.IsAbs() && u.Host == "" || httpURL && (s.isSelfHost(r, u.Scheme, u.Host) || plexAndroidClient(FromContext(r.Context())))) {
		id, kind, _ := strings.Cut(ref, "/")
		s.serveLiveProgrammeArt(w, r, id, kind)
		return
	}
	if m := catchUpArtRe.FindStringSubmatch(u.Path); m != nil &&
		(!u.IsAbs() && u.Host == "" || httpURL && (s.isSelfHost(r, u.Scheme, u.Host) || plexAndroidClient(FromContext(r.Context())))) {
		s.serveCatchUpArt(w, r, m[1], m[2])
		return
	}
	if u.IsAbs() && s.allowedImageHost(u.Host) {
		if !s.remoteArtworkAllowed(r, u) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		s.serveRemoteImage(w, r.WithContext(context.WithValue(r.Context(), explicitPhotoURLKey{}, true)), resizeTMDBURL(u.String(), width))
		return
	}
	// Android may wrap an artwork URL from a previous local/remote/relay
	// connection. Resolve only known server artwork routes under the OUTER
	// viewer; never dial that hostname or use credentials from the nested URL.
	androidLocal := plexAndroidClient(FromContext(r.Context())) && (u.Scheme == "http" || u.Scheme == "https") &&
		(metadataImageRe.MatchString(u.Path) || discoveryImageRe.MatchString(u.Path) || personImageRe.MatchString(u.Path) || playlistImageRe.MatchString(u.Path) || liveChannelLogoRe.MatchString(u.Path))
	// Plexamp and iOS can also keep plugin artwork URLs across connection
	// changes. Only resolve a recognized plugin key, under the current viewer.
	pluginLocal := httpURL && u.User == nil && pluginMetadataImagePath(u.Path)
	if !u.IsAbs() || s.isSelfHost(r, u.Scheme, u.Host) || androidLocal || pluginLocal {
		path := u.Path
		if m := liveChannelLogoRe.FindStringSubmatch(path); m != nil {
			s.serveLiveLogo(w, r, m[1], true)
			return
		}
		if m := discoveryImageRe.FindStringSubmatch(path); m != nil {
			key, err := frontend.ParseRatingKey(m[1])
			if err != nil {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			params := u.Query()
			s.serveDiscoveryPoster(w, r.WithContext(frontend.WithDirectLookup(r.Context())), key, params.Get("kind"), params.Get("lang"))
			return
		}
		if m := personImageRe.FindStringSubmatch(path); m != nil {
			key, err := frontend.ParseRatingKey(m[1])
			if err != nil {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			s.servePersonImage(w, r.WithContext(frontend.WithDirectLookup(r.Context())), key, m[2], m[3])
			return
		}
		if m := metadataImageRe.FindStringSubmatch(path); m != nil {
			key, err := frontend.ParseRatingKey(m[1])
			if err != nil {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			ctx := r.Context()
			if strings.HasPrefix(path, "/library/metadata/") {
				ctx = frontend.WithDirectLookup(ctx)
			}
			r = r.WithContext(ctx)
			inner := u.Query()
			if strings.HasPrefix(path, "/library/metadata/") && !inner.Has("ranked") && !inner.Has(wideCardImageParam) {
				if _, kind, lang, ok := decodeDiscoveryArtworkToken(m[3]); ok && discoveryElementMatchesKind(m[2], kind) {
					s.serveDiscoveryPoster(w, r, key, kind, lang)
					return
				}
			}
			// The inner URL carries the variant (collection scope, Top 10 rank
			// and shape). Clients such as Plex for Apple TV fetch every poster
			// through this transcoder, so the variant must survive the hop.
			if inner.Has("collection") || inner.Has("ranked") || inner.Has("collectionCard") || inner.Has("studio") || inner.Has(wideCardImageParam) {
				r = r.Clone(r.Context())
				q := r.URL.Query()
				for _, name := range []string{"collection", "ranked", "rankshape", rankedStyleParam, "rv", "collectionCard", "studio", wideCardImageParam} {
					if v := inner.Get(name); v != "" {
						q.Set(name, v)
					}
				}
				r.URL.RawQuery = q.Encode()
			}
			s.serveItemImage(w, r, key, m[2], m[3])
			return
		}
		if m := playlistImageRe.FindStringSubmatch(path); m != nil {
			key, err := frontend.ParseRatingKey(m[1])
			if err != nil {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			s.serveItemImage(w, r, key, m[2], m[3])
			return
		}
		if m := partIndexFrameRe.FindStringSubmatch(path); m != nil {
			partID, err1 := strconv.ParseInt(m[1], 10, 64)
			offsetMS, err2 := strconv.ParseInt(m[3], 10, 64)
			if err1 != nil || err2 != nil {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			s.serveIndexFrame(w, r, partID, m[2], offsetMS)
			return
		}
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if !s.allowedImageHost(u.Host) {
		if (httpURL && s.serveKnownAccountAvatar(w, r, raw)) || s.servePlexCloudAvatar(w, r, u) || s.servePublishedLiveLogo(w, r, raw) {
			return
		}
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	s.serveRemoteImage(w, r.WithContext(context.WithValue(r.Context(), explicitPhotoURLKey{}, true)), resizeTMDBURL(u.String(), width))
}

var liveChannelLogoRe = regexp.MustCompile(`^/livetv/channels/([^/]+)/logo\.(?:svg|png)$`)

var signedLogoRe = regexp.MustCompile(`^/livetv/logos/([^/]+)/([A-Za-z0-9_-]+)\.png$`)

// The signature authorizes the local channel lookup. The nested host is
// never contacted, so a cached logo URL survives a change of server address.
func signedLiveLogoMatch(u *url.URL) []string {
	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return nil
	}
	return signedLogoRe.FindStringSubmatch(u.Path)
}

// isSelfHost reports whether host refers to this server.
func (s *Server) isSelfHost(r *http.Request, scheme, host string) bool {
	host = withoutDefaultPort(scheme, host)
	if origin := s.getHost().PublicOrigin; origin != nil {
		if u, err := url.Parse(origin()); err == nil && u.Host != "" && strings.EqualFold(withoutDefaultPort(u.Scheme, u.Host), host) {
			return true
		}
	}
	h := strings.ToLower(host)
	if h == "" || strings.EqualFold(h, withoutDefaultPort(scheme, r.Host)) {
		return true
	}
	name := h
	if i := strings.LastIndexByte(h, ':'); i > 0 && !strings.HasSuffix(h, "]") {
		name = h[:i]
	}
	name = strings.Trim(name, "[]")
	return name == "localhost" || name == "127.0.0.1" || name == "::1" || strings.HasSuffix(name, ".plex.direct")
}

// withoutDefaultPort drops the scheme's default port, so a nested URL that
// names "https://host:443" matches the server reached as "host" (#801).
func withoutDefaultPort(scheme, host string) string {
	switch {
	case strings.EqualFold(scheme, "https") && strings.HasSuffix(host, ":443"):
		return strings.TrimSuffix(host, ":443")
	case strings.EqualFold(scheme, "http") && strings.HasSuffix(host, ":80"):
		return strings.TrimSuffix(host, ":80")
	}
	return host
}

// allowedImageHost limits the proxy to the artwork CDN, so it is not an
// open proxy.
func (s *Server) allowedImageHost(host string) bool {
	if frontend.MetadataImageHost(host) {
		return true
	}
	ref, err := url.Parse(s.svc().imageURL("/x.jpg", "original"))
	if err != nil {
		return false
	}
	return strings.EqualFold(ref.Host, host)
}

// photoQueryValue follows PMS duplicate-parameter semantics, including an empty
// final value.
func photoQueryValue(q url.Values, name string) string {
	vs := q[name]
	if len(vs) == 0 {
		return ""
	}
	return vs[len(vs)-1]
}

func androidPhotoOutputFormat(r *http.Request) string {
	if !plexAndroidClient(FromContext(r.Context())) {
		return ""
	}
	format := strings.ToLower(photoQueryValue(r.URL.Query(), "format"))
	if format == "jpg" {
		format = "jpeg"
	}
	if format == "jpeg" || format == "png" || format == "webp" {
		return format
	}
	return ""
}
