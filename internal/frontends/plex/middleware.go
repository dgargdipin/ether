package plex

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/requestlog"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/go-chi/chi/v5"
)

type acceptanceContextKey struct{}

func withAcceptance(ctx context.Context, a frontend.CredentialAcceptance) context.Context {
	return context.WithValue(ctx, acceptanceContextKey{}, a)
}

func acceptanceFrom(ctx context.Context) (frontend.CredentialAcceptance, bool) {
	a, ok := ctx.Value(acceptanceContextKey{}).(frontend.CredentialAcceptance)
	return a, ok && a.Valid()
}

const corsAllowHeaders = "Accept, Accept-Language, Content-Type, Range, X-Plex-Token, X-Plex-Client-Identifier, X-Plex-Product, " +
	"X-Plex-Version, X-Plex-Platform, X-Plex-Platform-Version, X-Plex-Device, X-Plex-Device-Name, X-Plex-Device-Vendor, " +
	"X-Plex-Device-Screen-Resolution, X-Plex-Device-Pixel-Ratio, X-Plex-Model, X-Plex-Language, X-Plex-Features, X-Plex-Provides, X-Plex-Drm, " +
	"X-Plex-Container-Start, X-Plex-Container-Size, X-Plex-Client-Profile-Extra, X-Plex-Client-Profile-Name, " +
	"X-Plex-Client-Capabilities, X-Plex-Session-Identifier, X-Plex-Pms-Api-Version, X-Plex-Text-Format, X-Plex-Restriction-Profile, " +
	"X-Plex-Marketplace, X-Plex-Sync-Version, X-Plex-Http-Pipeline"

const corsExposeHeaders = "Content-Length, Content-Range, Content-Type, Date, Location, X-Plex-Protocol, " +
	"X-Plex-Container-Start, X-Plex-Container-Total-Size, X-Plex-Content-Original-Length, X-Plex-Content-Compressed-Length, X-Plex-Activity, " +
	frontend.EncoderPacedHeader

// commonHeaders sets X-Plex-Protocol and CORS on every response and answers
// preflights.
// isCORSPreflight reports whether an OPTIONS request is a browser CORS
// preflight rather than a direct OPTIONS call.
func isCORSPreflight(r *http.Request) bool {
	return r.Header.Get("Origin") != "" && r.Header.Get("Access-Control-Request-Method") != ""
}

func (s *Server) commonHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Plex-Protocol", "1.0")
		// Plex routes serve data and upstream media, never the owner SPA
		// (which is mounted separately at /ether/). A provider can return
		// HTML/SVG even from a media URL; direct navigation must not execute
		// it on the origin that holds the owner's localStorage credential.
		// Leave media/image sources unrestricted for ordinary playback.
		// Artwork handlers replace this with their stricter image policy.
		h.Set("Content-Security-Policy", "script-src 'none'; object-src 'none'; base-uri 'none'; sandbox")
		h.Set("X-Content-Type-Options", "nosniff")
		// Like PMS, CORS headers are only sent to cross-origin (browser)
		// requests.
		if origin := r.Header.Get("Origin"); origin != "" {
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Expose-Headers", corsExposeHeaders)
		}
		if r.Method == http.MethodOptions {
			// PMS leaves subtitle-search/upload OPTIONS unimplemented, even
			// though the rest of the API accepts generic CORS preflights.
			// A real browser preflight (Origin and Access-Control-Request-Method)
			// is still answered: the subtitle pick is a PUT with X-Plex headers,
			// so web-based players (Plex Web, Plex Desktop) always preflight it,
			// and a 404 makes them fail with "Unable to download subtitles"
			// without ever sending the PUT.
			if strings.HasPrefix(r.URL.Path, "/library/metadata/") && ((strings.HasSuffix(r.URL.Path, "/subtitles") && !isCORSPreflight(r)) || strings.HasSuffix(r.URL.Path, "/tree")) {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, HEAD, OPTIONS")
			if req := r.Header.Get("Access-Control-Request-Headers"); req != "" {
				h.Set("Access-Control-Allow-Headers", req)
			} else {
				h.Set("Access-Control-Allow-Headers", corsAllowHeaders)
			}
			h.Set("Access-Control-Max-Age", "1209600")
			h.Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// recoverer turns handler panics into 500s.
func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("handler panic", "path", r.URL.Path, "panic", v)
				writeHTTPError(w, http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) startUnauthorizedSummary() {
	s.unauthorized.Swap(requestlog.NewUnauthorizedSummary(s.log)).Close()
}

// requestLog logs requests at debug level and summarizes noisy 401 failures.
func (s *Server) requestLog(next http.Handler) http.Handler {
	log := s.log
	if log == nil {
		log = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		failures := s.unauthorized.Load()
		samplePath := supportDocumentPath(r.URL.Path)
		sample := s.svc().support != nil && samplePath && s.svc().support.BeginSample(FromContext(r.Context()).ClientID)
		if sample {
			defer s.svc().support.EndSample()
		}
		sr := &requestlog.Recorder{ResponseWriter: w, Sampling: sample}
		var attempt *playAttempt
		if isPlayAttemptRequest(r) {
			attempt = &playAttempt{}
			r = r.WithContext(context.WithValue(r.Context(), playAttemptKey{}, attempt))
		}
		next.ServeHTTP(sr, r)
		if attempt != nil {
			s.reportPlayResponseFailure(r, sr.Status, sr.Header(), attempt)
		}
		// Routes registered directly on chi, including client mutations, do
		// not pass through the read and wildcard trace wrappers.
		if trace := perftrace.FromContext(r.Context()); trace != nil && trace.Registration == "" {
			if route := chi.RouteContext(r.Context()); route != nil && route.RoutePattern() != "" {
				perftrace.Route(r, r.Method, route.RoutePattern())
			}
		}
		s.observeRequest(r, sr, time.Since(start))
		s.notifyRequestLog(r, sr.Status)
		if sr.Status == http.StatusUnauthorized {
			pr := FromContext(r.Context())
			peer := pr.RemoteIP
			if !peer.IsValid() {
				peer, _ = clientnet.PeerAddr(r)
			}
			safe := func(value string) string { return plexDiagnosticField(pr.Token, value) }
			device := requestlog.UnauthorizedDevice{
				ClientID: safe(pr.ClientID), Product: safe(pr.Product), Platform: safe(pr.Platform),
				Device: safe(pr.Device), DeviceName: safe(pr.DeviceName),
			}
			if failures != nil {
				failures.RecordDevice(peer, device)
			}
			if log.Enabled(r.Context(), slog.LevelDebug) {
				log.DebugContext(r.Context(), "request unauthorized", "method", r.Method,
					"path", safe(r.URL.Path), "params", safe(queryParamNames(r.URL.Query())),
					"agent", safe(r.UserAgent()), "peer", peer.String(), "client", device.ClientID,
					"product", device.Product, "platform", device.Platform, "device", device.Device,
					"deviceName", device.DeviceName)
			}
			return
		}
		pr := FromContext(r.Context())
		if s.tracePlaybackEnabled() && traceTranscodePath(r.URL.Path) {
			status := sr.Status
			if status == 0 {
				status = http.StatusOK
			}
			s.log.Info("hls request", "method", r.Method, "path", r.URL.Path, "query", frontend.SafeDiagnosticQuery(r.URL.Query()),
				"range", r.Header.Get("Range"), "status", status, "bytes", sr.Bytes, "duration", time.Since(start))
		}
		s.log.Debug("request", "method", r.Method, "path", r.URL.Path, "status", sr.Status,
			"dur", time.Since(start).Round(time.Millisecond), "product", pr.Product, "client", pr.ClientID,
			"range", r.Header.Get("Range"), "contentRange", sr.Header().Get("Content-Range"),
			"bytes", sr.Bytes, "contentLength", sr.Header().Get("Content-Length"),
			"pageStart", pr.Start, "pageSize", pr.Size, "paged", pr.HasPage, "format", pr.Format, "includeChildren", r.URL.Query().Get("includeChildren"),
			"model", pr.Model, "device", pr.Device, "version", pr.Version, "platformVersion", pr.PlatformVersion, "peer", pr.RemoteIP.String())
	})
}

// traceTranscodePath reports Plex HLS and session playlist/segment routes.
func traceTranscodePath(path string) bool {
	return strings.HasPrefix(path, "/video/:/transcode/") ||
		strings.HasPrefix(path, "/music/:/transcode/") ||
		strings.HasPrefix(path, "/audio/:/transcode/") ||
		strings.Contains(path, "/:/transcode/universal/session/")
}

func traceSecretQuery(k string) bool {
	switch strings.ToLower(k) {
	case "x-plex-token", "token", "accesstoken", "access_token",
		strings.ToLower(streamGrantParam), strings.ToLower(readCapParam), strings.ToLower(deliveryGrantParam):
		return true
	default:
		return false
	}
}

// parse attaches the parsed request context.
func (s *Server) parse(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.cfg()
		server := cfg.Server
		pr := parseRequest(r, clientnet.ProxyPrefixes(server.EffectiveTrustedProxyCIDRs()), server.HomeNetworks)
		showCounts := cfg.Plex.ShowUnwatchedEpisodeCounts
		pr.hideUnwatchedEpisodeCounts = showCounts != nil && !*showCounts && !requiresEpisodeCounts(pr.Product)
		pr.wideCardOverlays = s.wideCardOverlaysAvailable()
		if pr.pagingInvalid {
			writeHTTPError(w, http.StatusInternalServerError)
			return
		}
		ctx := withRequest(r.Context(), pr)
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			ctx = frontend.WithClientRead(ctx)
		}
		ctx = frontend.WithBrowseScope(ctx, browseScope(r, pr))
		if s.plexMetaOn() {
			ctx = frontend.WithPlexSaferRating(ctx)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// publicPaths need no token.
var publicPaths = map[string]bool{
	"/identity": true,
}

// authenticate maps the token to a user. Requests without a valid token get
// PMS's 401 body.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perftrace.CataloguePhase(r.Context(), "authentication")
		// The bare read has no representation, even before authentication.
		if r.URL.Path == "/downloadQueue" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if !s.routeExists(r) {
			s.handleUnknown(w, r)
			return
		}
		if publicPaths[trimSlash(r.URL.Path)] || strings.HasPrefix(r.URL.Path, signedLogoPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		pr := FromContext(r.Context())
		if pr.Token == "" && r.URL.Path == "/photo/:/transcode" {
			if u, err := url.Parse(photoQueryValue(r.URL.Query(), "url")); err == nil {
				if signedLiveLogoMatch(u) != nil {
					next.ServeHTTP(w, r)
					return
				}
				// Some clients attach their token only to the nested image
				// URL. Accept it for local plugin artwork when the outer
				// request supplies no token, then run normal authentication.
				local := u.Scheme == "" && u.Host == ""
				sameHost := (u.Scheme == "http" || u.Scheme == "https") &&
					strings.EqualFold(withoutDefaultPort(u.Scheme, u.Host), withoutDefaultPort(u.Scheme, r.Host))
				if u.User == nil && (local || sameHost) && pluginMetadataImagePath(u.Path) {
					pr.Token = u.Query().Get("X-Plex-Token")
				}
			}
		}
		if pr.Token != "" && s.getHost().Identity != nil {
			u, receipt, err := s.acceptToken(r.Context(), pr.Token)
			switch {
			case err == nil && u != nil:
				if policy, ok := s.policy().(frontend.UserPolicySource); ok {
					u = policy.UserPolicy(u)
				}
				if id := transcodeSessionID(r.URL.Path); id != "" {
					e, ok := s.transcodes.get(id)
					if !ok {
						// A valid local token is not permission for this stream. Only a
						// bounded terminal transfer to its exact owner may decide access;
						// the original public owner handler reauthenticates all credentials.
						if remoteID, eligible := missingPlexMediaID(r); eligible && remoteID == id && s.currentPlexEncoder() != nil {
							checked := r
							if receipt.Valid() {
								checked = r.WithContext(withAcceptance(r.Context(), receipt))
							}
							if !s.acceptanceCurrent(checked) {
								refusePlexSignIn(w, r)
								return
							}
							if s.forwardPlexMedia(w, checked, id) {
								return
							}
						}
						writeHTTPError(w, http.StatusNotFound)
						return
					}
					if e.userID != u.ID {
						writeHTTPError(w, http.StatusForbidden)
						return
					}
				}
				pr.User = u
				if receipt.Valid() {
					r = r.WithContext(withAcceptance(r.Context(), receipt))
				}
				if !s.acceptanceCurrent(r) {
					refusePlexSignIn(w, r)
					return
				}
				if !s.forwardedOwnerPolicy(r, pr) {
					writeHTTPError(w, http.StatusForbidden)
					return
				}
				// Companion registers devices in its own bounded relay. Do not
				// learn arbitrary poll identifiers as playback devices.
				if strings.HasPrefix(r.URL.Path, "/player/") {
					next.ServeHTTP(w, withAuthenticatedViewer(r, pr))
					return
				}
				s.noteAuthenticatedClient(r, pr)
				frontend.ServeCatalogueViewer(w, withAuthenticatedViewer(r, pr), u.ID, next)
				return
			case errors.Is(err, frontend.ErrPlexUnreachable):
				writeHTTPError(w, http.StatusServiceUnavailable)
				return
			case err == nil, errors.Is(err, frontend.ErrUnauthorized), errors.Is(err, frontend.ErrNotFound):
				// Stale or unknown token: playlist/segment reads may still
				// pass with a live stream grant or minted read capability.
			case errors.Is(err, r.Context().Err()):
				return
			default:
				s.log.Warn("Plex authentication is temporarily unavailable")
				writeHTTPError(w, http.StatusServiceUnavailable)
				return
			}
		}
		authorized := s.authenticateStreamGrant(r, pr) || s.authenticateSessionRead(r, pr) || s.authenticateLiveGrant(r, pr) || s.authenticateDeliveryGrant(r, pr)
		if !authorized {
			if refetch, ok := s.authenticateManifestRefetch(r, pr); ok {
				r, authorized = refetch, true
			} else if refetch, ok := s.authenticateLiveManifestRefetch(r, pr); ok {
				r, authorized = refetch, true
			}
		}
		if authorized {
			if !s.acceptanceCurrent(r) {
				refusePlexSignIn(w, r)
				return
			}
			if !s.forwardedOwnerPolicy(r, pr) {
				writeHTTPError(w, http.StatusForbidden)
				return
			}
			if pr.Remote && s.svc().remoteClientSeen != nil {
				s.svc().remoteClientSeen(pr.RemoteIP.String())
			}
			s.observePlaybackRequestStart(r, pr)
			next.ServeHTTP(w, withAuthenticatedViewer(r, pr))
			return
		}
		if s.forwardMissingPlexGrant(w, r, pr) {
			return
		}
		if u := s.lanSignIn(r, pr); u != nil {
			pr.User = u
			w.Header().Set("Cache-Control", "private, no-store")
			r = r.WithContext(frontend.WithLocalPlayback(r.Context()))
			if !strings.HasPrefix(r.URL.Path, "/player/") {
				s.noteAuthenticatedClient(r, pr)
			}
			frontend.ServeCatalogueViewer(w, withAuthenticatedViewer(r, pr), u.ID, next)
			return
		}
		refusePlexSignIn(w, r)
	})
}

func (s *Server) noteAuthenticatedClient(r *http.Request, pr *Request) {
	if s.svc().clientSeen != nil {
		s.svc().clientSeen(pr.ClientID)
	}
	if s.svc().liveTV != nil {
		s.svc().liveTV.NoteClientActivity()
	}
	if pr.Remote && s.svc().remoteClientSeen != nil {
		s.svc().remoteClientSeen(pr.RemoteIP.String())
	}
	if !strings.HasSuffix(r.URL.Path, "/:/transcode/universal/decision") {
		s.observeAuthenticatedDevice(pr)
	}
	s.recentClients.recordRequest(r, pr, s.now())
	s.observePlaybackRequestStart(r, pr)
}

func (s *Server) observeAuthenticatedDevice(pr *Request) {
	dashboard := s.dashboard()
	if observer, ok := dashboard.(frontend.DeviceObserver); ok {
		observer.ObserveDevice(pr.ClientID, pr.DeviceName, pr.Platform)
	} else {
		dashboard.SeeDevice(pr.ClientID, pr.DeviceName, pr.Platform)
	}
}

// withAuthenticatedViewer attaches the authenticated user as the catalogue
// viewer. parse runs before authentication, so the request context it built
// carries no viewer, and every catalogue read would otherwise page under the
// household rules rather than the viewer's own.
func withAuthenticatedViewer(r *http.Request, pr *Request) *http.Request {
	if pr.User == nil {
		return r
	}
	return r.WithContext(frontend.WithCatalogViewer(r.Context(), pr.User))
}

func (s *Server) acceptToken(ctx context.Context, token string) (*frontend.User, frontend.CredentialAcceptance, error) {
	return s.getHost().Identity.Accept(ctx, token)
}

// acceptanceCurrent rechecks a receipt minted for this request. Requests that
// did not mint one, including stream grants, stay on their own check.
func (s *Server) acceptanceCurrent(r *http.Request) bool {
	receipt, ok := acceptanceFrom(r.Context())
	if !ok {
		return true
	}
	if s.getHost().Identity == nil {
		return false
	}
	return s.getHost().Identity.ReceiptCurrent(r.Context(), receipt) == nil
}

func (s *Server) authenticateLiveGrant(r *http.Request, pr *Request) bool {
	if s.svc().liveTV == nil {
		return false
	}
	if !capabilityPathOK(r) {
		return false
	}
	u, ok := s.svc().liveTV.AuthenticateMediaGrant(r, s.activeViewer)
	if !ok {
		return false
	}
	u = s.confirmMediaViewer(r.Context(), u, pr.Remote)
	if u == nil {
		return false
	}
	pr.User = u
	pr.Capability = true
	return true
}

// ownerOnly restricts a handler to the server owner.
func (s *Server) ownerOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if u := FromContext(r.Context()).User; u == nil || !u.IsOwner || u.Delegated {
			writeHTTPError(w, http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

// writeHTTPError writes PMS's minimal HTML error body.
func writeHTTPError(w http.ResponseWriter, code int) {
	text := http.StatusText(code)
	body := "<html><head><title>" + text + "</title></head><body><h1>" + strconv.Itoa(code) + " " + text + "</h1></body></html>"
	h := w.Header()
	h.Set("Content-Type", "text/html")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Del("Content-Encoding")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// write encodes a response model in the client's format, gzip-compressed
// when the client accepts it and the body is worth compressing.
func (s *Server) write(w http.ResponseWriter, r *http.Request, v any) {
	s.writeStatus(w, r, http.StatusOK, v)
}

func (s *Server) writeStatus(w http.ResponseWriter, r *http.Request, status int, v any) bool {
	pr := FromContext(r.Context())
	if err := pr.versionErr; err != nil {
		s.log.Warn("version flow unavailable", "err", err)
		writeHTTPError(w, http.StatusServiceUnavailable)
		return false
	}
	if pr.episodeBrowsePartial || (pr.enrichment != nil && (pr.enrichment.partial.Load() || pr.enrichment.unavailable.Load())) {
		w.Header().Set("Cache-Control", "no-store")
	}
	if pr.enrichment != nil && pr.enrichment.unavailable.Load() {
		// A Plex detail page never errors for missing viewer state. Serve it
		// uncached so the client fetches it again once the state is readable.
		s.log.WarnContext(r.Context(), "detail served without required viewer state", "path", r.URL.Path)
	}
	body, err := s.encodeResponse(r, v)
	if err != nil {
		s.log.Error("encode response", "path", r.URL.Path, "err", err)
		writeHTTPError(w, http.StatusInternalServerError)
		return false
	}
	var offset, total *int
	if mc, ok := v.(*model.MediaContainer); ok {
		offset, total = mc.Offset, mc.TotalSize
	}
	return s.writeBody(w, r, status, body, nil, offset, total)
}

// encodeResponse renders a response model in the client's format.
func (s *Server) encodeResponse(r *http.Request, v any) ([]byte, error) {
	pr := FromContext(r.Context())
	// allowSync on library containers follows the viewer's download
	// permission; containers that don't carry the attribute keep not
	// carrying it.
	q := r.URL.Query()
	if mc, ok := v.(*model.MediaContainer); ok {
		if q.Get(episodeCountShelfParam) == "1" && isEpisodeCountShelfLink(r.URL.Path, q.Get("etherHub")) {
			copy := *mc
			copy.Metadata = withoutRowEpisodeCounts(mc.Metadata)
			mc, v = &copy, &copy
		}
		if len(mc.Metadata) > 0 && q.Get(wideShelfParam) == "1" && q.Get(rankedShelfParam) != "1" && !plainRankedArtwork(pr) && rankedCoverArt(pr) {
			// A hub's item links carry Wide through refresh and paging. Render
			// only the response copy, leaving detail and shared artwork intact.
			items := append([]model.Metadata(nil), mc.Metadata...)
			landscapeMetadata(items, true)
			if s.wideCardOverlaysAvailable() && q.Get(cleanBackdropShelfParam) != "1" {
				wideCardMetadata(items)
			}
			mc.Metadata = items
			h := model.Hub{Type: items[0].Type, Metadata: items, Meta: mc.Meta}
			mc.Meta = wideDisplayImageMeta(pr, h)
		}
		if r.URL.Path == "/hubs" || strings.HasPrefix(r.URL.Path, "/hubs/") {
			switch {
			case strings.HasSuffix(r.URL.Path, "/postplay"):
				mc.SetSyncProjection(false)
			case strings.HasPrefix(r.URL.Path, "/hubs/search"), strings.HasPrefix(r.URL.Path, "/hubs/items"):
				mc.AllowSync = nil
			default:
				mc.SetSyncProjection(true)
			}
		}
		if mc.AllowSync != nil {
			if !s.downloadsAllowedByOperator() {
				*mc.AllowSync = false
			} else if mc.HasSyncProjection() {
				if policy, ok := s.policy().(frontend.DownloadAccessPolicy); ok && !policy.AllowDownloads(pr.User) {
					*mc.AllowSync = false
				}
				// A context capability is distinct from permission to fetch a file.
				// Restricted viewers must still retain their own download grant.
				if pr.User == nil || !pr.User.IsOwner || !s.cfg().Plex.Claimed {
					*mc.AllowSync = *mc.AllowSync && s.downloadsAllowed(pr.User)
				}
			} else {
				*mc.AllowSync = s.downloadsAllowed(pr.User)
			}
		}

		// PMS exposes playlist syncing to clients that declare the sync
		// protocol. Keep Ether's download permission as the authority.
		if r.Header.Get("X-Plex-Sync-Version") != "" && strings.HasPrefix(r.URL.Path, "/playlists") {
			allowed := s.downloadsAllowed(pr.User)
			for i := range mc.Metadata {
				if mc.Metadata[i].Type == "playlist" {
					mc.Metadata[i].AllowSync = model.Ptr(allowed)
				}
			}
			if strings.HasSuffix(r.URL.Path, "/items") {
				mc.AllowSync = model.Ptr(allowed)
			}
		}
	}
	playlist := strings.HasPrefix(r.URL.Path, "/playlists")
	queueOrPlaylist := playlist || strings.HasPrefix(r.URL.Path, "/playQueues")
	excluded := excludedElements(q)
	var fields, elements map[string]bool
	if queueOrPlaylist {
		// Queues and playlists accept the full set of serializer names.
		fields, elements = queryNames(q, "excludeFields"), excluded
	}
	if mc, ok := v.(*model.MediaContainer); ok {
		if r.URL.Path == "/hubs" {
			s.applyHubDetailOptions(r.Context(), mc, q)
		}
		if playlist && r.Method != http.MethodGet && r.Method != http.MethodHead && pr.HasPage {
			total := len(mc.Metadata)
			lo, hi := pr.window(total)
			mc.Metadata = mc.Metadata[lo:hi]
			mc.Size = len(mc.Metadata)
			mc.SetPage(lo, total)
		}
		if !queueOrPlaylist {
			fields, elements = responseExclusions(r, q, excluded)
		}
		omitChapters := !strings.HasSuffix(r.URL.Path, "/decision") && !metadataOptionOn(q.Get("includeChapters"))
		// Queue builders already handle Media exclusion on their own rows.
		// For both route families the writer supplies counts for excluded Parts.
		projectResponseRows(mc, omitChapters, !queueOrPlaylist && elements["Media"], elements["Part"] && !elements["Media"], excluded)
		if pm4kClient(pr) {
			v = pm4kResponse(r.URL.Path, mc)
		}
	}
	return marshalResponse(localizeDecisionResponse(r, v), pr, fields, elements)
}

// writeBody writes an encoded body, gzip-compressed when the client accepts
// it and the body is worth compressing. gz, when set, is body already
// compressed (a cached Home screen).
func (s *Server) writeBody(w http.ResponseWriter, r *http.Request, status int, body, gz []byte, offset, total *int) bool {
	pr := FromContext(r.Context())
	h := w.Header()
	h.Set("Content-Type", pr.Format.ContentType())
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-cache")
	}
	if offset != nil {
		h.Set("X-Plex-Container-Start", strconv.Itoa(*offset))
		if total != nil {
			h.Set("X-Plex-Container-Total-Size", strconv.Itoa(*total))
		}
	}
	if len(body) > 1024 {
		h.Add("Vary", "Accept-Encoding")
	}
	if len(body) > 1024 && acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		h.Set("X-Plex-Content-Original-Length", strconv.Itoa(len(body)))
		if gz != nil {
			h.Set("Content-Length", strconv.Itoa(len(gz)))
		} else {
			h.Del("Content-Length")
		}
		w.WriteHeader(status)
		if r.Method == http.MethodHead {
			return true
		}
		if gz != nil {
			n, err := w.Write(gz)
			return err == nil && n == len(gz)
		}
		return writeGzip(w, body) == nil
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		n, err := w.Write(body)
		return err == nil && n == len(body)
	}
	return true
}

func acceptsGzip(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept-Encoding") {
		for _, p := range strings.Split(v, ",") {
			name, params, _ := strings.Cut(strings.TrimSpace(p), ";")
			if strings.EqualFold(strings.TrimSpace(name), "gzip") && !zeroQuality(params) {
				return true
			}
		}
	}
	return false
}

// zeroQuality reports whether Accept-Encoding parameters carry q=0 (the
// coding is refused); "q=0.5" still accepts it.
func zeroQuality(params string) bool {
	for _, p := range strings.Split(params, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil && q == 0
	}
	return false
}

// container returns a MediaContainer with the attributes PMS puts on
// library responses.
func libraryContainer() *model.MediaContainer {
	return &model.MediaContainer{
		AllowSync:       model.Ptr(false),
		Identifier:      model.LibraryIdentifier,
		MediaTagPrefix:  model.MediaTagPrefix,
		MediaTagVersion: model.MediaTagVersion,
	}
}

// hubContainer is the container PMS uses for hub lists.
func hubContainer() *model.MediaContainer {
	mc := &model.MediaContainer{Identifier: model.LibraryIdentifier}
	mc.SetSyncProjection(true)
	return mc
}

// writeEmpty writes an empty MediaContainer.
func (s *Server) writeEmpty(w http.ResponseWriter, r *http.Request) {
	s.write(w, r, &model.MediaContainer{})
}

// notAvailableRetryAfter is the Retry-After (seconds) sent with a 503 for a
// title that cannot play right now.
const notAvailableRetryAfter = "30"

// writeErr maps a component error to an HTTP status.
func (s *Server) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	if frontend.WritePlaybackSourceProblem(w, err, notificationLanguage(r)) {
		return
	}
	var bedtime *frontend.ErrBedtime
	if errors.As(err, &bedtime) {
		http.Error(w, bedtime.Error(), http.StatusUnauthorized)
		return
	}

	if frontend.WritePlaybackPending(w, err, notificationLanguage(r)) {
		return
	}

	switch {
	case frontend.SearchWasSuperseded(r.Context()):
		// The client's next keystroke replaced this search: answer empty,
		// never an error a client might retry with the stale query.
		mc := libraryContainer()
		s.write(w, r, mc)
	case errors.Is(err, frontend.ErrNotFound):
		writeHTTPError(w, http.StatusNotFound)
	case errors.Is(err, frontend.ErrForbidden):
		writeHTTPError(w, http.StatusForbidden)
	case errors.Is(err, frontend.ErrUnauthorized):
		writeHTTPError(w, http.StatusUnauthorized)
	case errors.Is(err, frontend.ErrStreamLimit), errors.Is(err, frontend.ErrTooManyTranscodes):
		w.Header().Set("Retry-After", "5")
		if code, _, message := frontend.PlaybackSourceProblem(err, notificationLanguage(r)); code == frontend.PlaybackCapacityCode {
			http.Error(w, message, http.StatusServiceUnavailable)
			return
		}
		writeHTTPError(w, http.StatusServiceUnavailable)
	case errors.Is(err, frontend.ErrArchiveUnstreamable):
		s.log.Warn("archive format or compression method cannot be streamed", "path", r.URL.Path, "err", err)
		http.Error(w, "This archive format or compression method cannot be streamed.", http.StatusUnprocessableEntity)
	case errors.Is(err, frontend.ErrReleaseRejected), errors.Is(err, frontend.ErrArticleMissing), errors.Is(err, frontend.ErrArticleCorrupt):
		s.log.Warn("source incomplete or cannot be played", "path", r.URL.Path, "err", err)
		http.Error(w, "The source is incomplete or cannot be played.", http.StatusUnprocessableEntity)
	case errors.Is(err, frontend.ErrJobsBusy):
		w.Header().Set("Retry-After", strconv.Itoa(frontend.JobsBusyRetrySeconds(err, 5)))
		w.Header().Set("X-Ether-Media-Error", "jobs_busy")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(frontend.JobsBusyErrorBody(err))
	case errors.Is(err, frontend.ErrNotAvailable), errors.Is(err, frontend.ErrUnreleased), errors.Is(err, frontend.ErrDebridAuth), errors.Is(err, frontend.ErrSourceUnavailable), errors.Is(err, context.DeadlineExceeded):
		// The title exists; nothing can play it right now (no release yet,
		// nothing cached, no sources, a rejected debrid key). A 404 here
		// reads as "this item is gone" and Plex apps show a bare "404
		// error"; 503 says "temporarily", and the reason travels in the
		// decision response the client fetched first.
		w.Header().Set("Retry-After", notAvailableRetryAfter)
		writeHTTPError(w, http.StatusServiceUnavailable)
	case errors.Is(err, r.Context().Err()):
		// client gone; nothing useful to write
	case errors.Is(err, context.Canceled):
		w.Header().Set("Retry-After", notAvailableRetryAfter)
		writeHTTPError(w, http.StatusServiceUnavailable)
	default:
		s.log.Warn("request failed", "path", r.URL.Path, "err", err)
		writeHTTPError(w, http.StatusInternalServerError)
	}
}

// queryParamNames lists a query's parameter names, never their values.
func queryParamNames(q url.Values) string {
	names := make([]string, 0, len(q))
	for k := range q {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}
