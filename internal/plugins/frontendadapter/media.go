package frontendadapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// KindMediaPath is the server-wide media ticket endpoint.
const KindMediaPath = "/ether/v1/kind-media/"

// AdapterMediaPath is the reserved ticket path relative to an adapter mount.
const AdapterMediaPath = "/.ether-media/"

// MediaDeps are the seams the kind-media endpoint needs. The app fills them
// from pluginitems + the kind resolver; the endpoint never touches tables.
type MediaDeps struct {
	// Tickets redeems the scoped, short-lived grant.
	Tickets *TicketIssuer
	// Viewer loads the current policy user by id, so the library and rating
	// checks use live restrictions rather than a stale ticket snapshot.
	Viewer func(ctx context.Context, id int64) (*core.Viewer, error)
	// Open opens one plugin item ref for the granted viewer, honouring the
	// request's accepted MIME types. It runs the same authorization path
	// kind playback uses.
	Open func(ctx context.Context, viewer *core.Viewer, itemRef string, accept []string) (*frontend.KindMedia, error)
	// OpenPart opens one zero-based part of a multi-part plugin item ref for
	// the granted viewer (#576). Used when the ticket is part-scoped or when
	// the request names ?part=<n>.
	OpenPart func(ctx context.Context, viewer *core.Viewer, itemRef string, partIndex int, accept []string) (*frontend.KindMedia, error)
	// OpenSource opens a named resolver source (and optional zero-based part)
	// for a source-scoped ticket. The grant controls whether other sources can play.
	OpenSource func(ctx context.Context, viewer *core.Viewer, itemRef string, partIndex *int, source string, fallback bool, accept []string) (*frontend.KindMedia, error)
	// PrepareTicket prepares shared range playback for a redeemed ticket.
	// A nil handler and nil error leave the ticket on the raw byte path.
	PrepareTicket func(ctx context.Context, viewer *core.Viewer, grant StreamGrant, token string, accept []string) (*PreparedTicket, error)
	// TrackRawTicket starts accounting once a raw GET delivers its first bytes.
	TrackRawTicket func(context.Context, *core.Viewer, StreamGrant, string, []string, *frontend.KindMedia) func() *RawTicketDelivery
	// TrackWait adds an active preparation wait to plugin diagnostics.
	TrackWait func(pluginID string, budget time.Duration, cancel context.CancelFunc) func()
	// ReportOpenFailure records terminal raw playback failures outside shared sessions.
	ReportOpenFailure func(context.Context, *core.Viewer, StreamGrant, error)
	// Log records refusals and stream read failures (optional).
	Log *slog.Logger
}

// PreparedTicket serves a prepared play. Live reports whether the ticket
// still has a live play, including any part and Accept variants.
type PreparedTicket struct {
	http.Handler
	Live func() bool
}

// MediaHandler serves /ether/v1/kind-media/{ticket}: it redeems the ticket,
// loads the viewer, and serves the item or part with Range support. Eligible
// playback tickets use a shared session. The ticket is the only credential
// the request needs.
type MediaHandler struct {
	deps MediaDeps
}

// NewMediaHandler builds the endpoint handler. It returns nil when the
// dependencies are incomplete, so app wiring can leave the route unmounted.
func NewMediaHandler(deps MediaDeps) *MediaHandler {
	if deps.Tickets == nil || deps.Viewer == nil || deps.Open == nil {
		return nil
	}
	return &MediaHandler{deps: deps}
}

func (h *MediaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.ServeTicket(w, r, KindMediaPath, "", "")
}

// ServeTicket validates a ticket and optionally restricts it to its issuing adapter.
func (h *MediaHandler) ServeTicket(w http.ResponseWriter, r *http.Request, prefix, pluginID, adapterKey string) {
	token, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok || token == "" || strings.Contains(token, "/") {
		h.refuse(w, http.StatusNotFound, "ticket_invalid", "The media ticket is missing or malformed.", nil, "")
		return
	}
	grant, err := h.deps.Tickets.Redeem(token)
	if err == nil && pluginID != "" && (grant.Adapter != pluginID || grant.AdapterKey != adapterKey) {
		err = ErrTicketInvalid
	}
	if err != nil {
		h.refuse(w, http.StatusNotFound, "ticket_invalid", "The media ticket is unknown, expired or out of scope.", err, "")
		return
	}
	h.serveGrant(w, r, grant, token)
}

// ServeGrant serves raw bytes for a grant without a ticket. Callers that
// authenticated the viewer themselves (a frontend adapter answering with a
// FrontendMedia descriptor) use it after re-checking plugin ownership and
// library visibility.
func (h *MediaHandler) ServeGrant(w http.ResponseWriter, r *http.Request, grant StreamGrant) {
	h.serveGrant(w, r, grant, "")
}

func (h *MediaHandler) serveGrant(w http.ResponseWriter, r *http.Request, grant StreamGrant, token string) {
	var err error
	var partIdx *int
	if rawPart := strings.TrimSpace(r.URL.Query().Get("part")); rawPart != "" {
		n, perr := strconv.Atoi(rawPart)
		if perr != nil || n < 0 {
			h.refuse(w, http.StatusBadRequest, "invalid_part", "The requested part index must be a non-negative integer.", perr, grant.ItemID)
			return
		}
		if grant.PartIndex != nil && *grant.PartIndex != n {
			h.refuse(w, http.StatusNotFound, "ticket_invalid", "The media ticket is unknown, expired or out of scope.", ErrTicketInvalid, grant.ItemID)
			return
		}
		partIdx = &n
	} else if grant.PartIndex != nil {
		n := *grant.PartIndex
		partIdx = &n
	}

	viewer, err := h.deps.Viewer(r.Context(), grant.ViewerID)
	if err != nil || viewer == nil {
		h.refuse(w, http.StatusForbidden, "viewer_invalid", "The viewer this ticket was issued to can no longer play.", err, grant.ItemID)
		return
	}
	accept := parseAccept(r.Header.Get("Accept"))
	// Downloads and strict source picks keep their original byte contract.
	if token != "" && h.deps.PrepareTicket != nil && grant.Wait == 0 && (grant.Source == "" || grant.Fallback) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		grant.PartIndex = partIdx
		play, err := h.deps.PrepareTicket(r.Context(), viewer, grant, token, accept)
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			h.refuseOpen(w, r, err, grant.ItemID)
			return
		}
		if play != nil {
			SetSandboxHeaders(w.Header())
			policy := core.RangeResponse{FilterContentType: func(ct string) string {
				return safeMediaType(w.Header(), ct)
			}}
			response := &ticketResponse{ResponseWriter: w, served: func() {
				h.deps.Tickets.renew(token, play.Live)
			}}
			play.ServeHTTP(response, r.WithContext(core.WithRangeResponse(r.Context(), policy)))
			return
		}
	}
	var open func(context.Context) (*frontend.KindMedia, error)
	switch {
	case grant.Source != "":
		if h.deps.OpenSource == nil {
			h.refuse(w, http.StatusConflict, "no_source", "The item has no playable source.", core.ErrNotAvailable, grant.ItemID)
			return
		}
		open = func(ctx context.Context) (*frontend.KindMedia, error) {
			return h.deps.OpenSource(ctx, viewer, grant.ItemID, partIdx, grant.Source, grant.Fallback, accept)
		}
	case partIdx != nil:
		if h.deps.OpenPart == nil {
			h.refuse(w, http.StatusNotFound, "item_not_found", "The requested item part is not available.", core.ErrNotFound, grant.ItemID)
			return
		}
		open = func(ctx context.Context) (*frontend.KindMedia, error) {
			return h.deps.OpenPart(ctx, viewer, grant.ItemID, *partIdx, accept)
		}
	default:
		open = func(ctx context.Context) (*frontend.KindMedia, error) {
			return h.deps.Open(ctx, viewer, grant.ItemID, accept)
		}
	}
	ctx := r.Context()
	if grant.Wait > 0 && h.deps.Tickets.waits.acquire(grant.Adapter) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(plugins.WithFrontendPreparationHold(ctx))
		defer cancel() // The returned stream may still use this context.
		openOnce := open
		open = func(ctx context.Context) (*frontend.KindMedia, error) {
			defer h.deps.Tickets.waits.release(grant.Adapter)
			return h.waitForMedia(ctx, cancel, grant.Adapter, min(grant.Wait, maxDownloadWait), openOnce)
		}
	}
	media, err := open(ctx)
	if r.Context().Err() != nil {
		if media != nil {
			_ = media.Closer.Close()
		}
		return
	}
	if err != nil || media == nil {
		if r.Method == http.MethodGet && grant.Wait == 0 && h.deps.ReportOpenFailure != nil {
			if err == nil {
				err = core.ErrNotAvailable
			}
			h.deps.ReportOpenFailure(r.Context(), viewer, grant, err)
		}
		h.refuseOpen(w, r, err, grant.ItemID)
		return
	}
	defer media.Closer.Close()
	if token != "" && r.Method == http.MethodGet && h.deps.TrackRawTicket != nil {
		grant.PartIndex = partIdx
		if track := h.deps.TrackRawTicket(r.Context(), viewer, grant, token, accept, media); track != nil {
			response := &rawTicketResponse{ResponseWriter: w, start: func() *RawTicketDelivery {
				delivery := track()
				if delivery != nil {
					h.deps.Tickets.renew(token, delivery.Live)
				}
				return delivery
			}}
			defer response.close()
			w = response
		}
	}
	h.serve(w, r, media, grant.ItemID)
}

// RawTicketDelivery accounts one raw HTTP response against its play session.
type RawTicketDelivery struct {
	Bytes func(int)
	Close func()
	Live  func() bool
}

type rawTicketResponse struct {
	http.ResponseWriter
	status   int
	start    func() *RawTicketDelivery
	delivery *RawTicketDelivery
}

func (w *rawTicketResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *rawTicketResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 && (w.status == 0 || w.status >= 200 && w.status < 300) {
		if w.start != nil {
			w.delivery = w.start()
			w.start = nil
		}
		if w.delivery != nil {
			w.delivery.Bytes(n)
		}
	}
	return n, err
}

func (w *rawTicketResponse) close() {
	if w.delivery != nil {
		w.delivery.Close()
	}
}

func (w *rawTicketResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Refresh when successful headers are committed so a concurrent seek can
// redeem the ticket while the response body is still streaming.
type ticketResponse struct {
	http.ResponseWriter
	served func()
}

func (w *ticketResponse) WriteHeader(status int) {
	if status >= 200 && w.served != nil {
		if status < 300 {
			w.served()
		}
		w.served = nil
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *ticketResponse) Write(p []byte) (int, error) {
	if w.served != nil {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *ticketResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (h *MediaHandler) refuseOpen(w http.ResponseWriter, r *http.Request, err error, item string) {
	if frontend.WritePlaybackPending(w, err, r.Header.Get("Accept-Language")) {
		return
	}
	if errors.Is(err, core.ErrJobsBusy) {
		w.Header().Set("Retry-After", strconv.Itoa(core.JobsBusyRetrySeconds(err, 5)))
	} else if errors.Is(err, plugins.ErrBusy) {
		w.Header().Set("Retry-After", "5")
	}
	status, code, message := openFailure(err, r.Header.Get("Accept-Language"))
	h.refuse(w, status, code, message, err, item)
}

// refuse answers a failed kind-media request in the API's error shape, with
// the code in X-Ether-Media-Error, and logs the cause host-side. Upstream
// error text stays in the log: it can name internal hosts or paths.
func (h *MediaHandler) refuse(w http.ResponseWriter, status int, code, message string, err error, item string) {
	if h.deps.Log != nil {
		args := []any{"code", code, "status", status, "message", message}
		if item != "" {
			args = append(args, "item", item)
		}
		if err != nil {
			args = append(args, "err", err)
		}
		h.deps.Log.Info("kind media refused", args...)
	}
	w.Header().Set("X-Ether-Media-Error", code)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// openFailure classifies why an authorized item could not be opened.
func openFailure(err error, languages ...string) (int, string, string) {
	if code, status, message := frontend.PlaybackSourceProblem(err, languages...); message != "" {
		return status, code, message
	}
	switch {
	case errors.Is(err, core.ErrStreamLimit):
		return http.StatusTooManyRequests, "stream_limit", frontend.PlaybackUnavailableMessage(languages...)
	case errors.Is(err, core.ErrJobsBusy):
		return http.StatusServiceUnavailable, "jobs_busy", core.JobsBusyMessage(err)
	case err == nil, errors.Is(err, core.ErrNotAvailable):
		return http.StatusConflict, "no_source", "The item has no playable source."
	case errors.Is(err, core.ErrNotFound):
		return http.StatusNotFound, "item_not_found", "The item is not in a library this viewer can open."
	case errors.Is(err, core.ErrArchiveUnstreamable):
		return http.StatusUnprocessableEntity, "archive_unstreamable", "This archive format or compression method cannot be streamed."
	case errors.Is(err, core.ErrReleaseRejected), errors.Is(err, core.ErrNoUsableFile), errors.Is(err, core.ErrArticleMissing), errors.Is(err, core.ErrArticleCorrupt):
		return http.StatusUnprocessableEntity, "source_unplayable", "The item's source is incomplete or cannot be played."
	case errors.Is(err, core.ErrSourceUnavailable), errors.Is(err, plugins.ErrBusy):
		return http.StatusServiceUnavailable, "source_unavailable", "The item's source is temporarily unavailable."
	default:
		return http.StatusBadGateway, "open_failed", "The item's source could not be opened."
	}
}

// serve streams the media with Range support. ServeContent needs an
// io.ReadSeeker, so the ReaderAt is wrapped in a SectionReader over the
// whole object.
func (h *MediaHandler) serve(w http.ResponseWriter, r *http.Request, media *frontend.KindMedia, item string) {
	SetSandboxHeaders(w.Header())
	w.Header().Set("Content-Type", safeMediaType(w.Header(), media.MIME))
	if media.Size <= 0 {
		// Unknown size: stream once, no Range.
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, io.NewSectionReader(media.ReaderAt, 0, 1<<62))
		}
		return
	}
	name := media.Name
	if name == "" {
		name = "media"
	}
	// One read-ahead buffer per response: ServeContent copies 32 KiB at a
	// time, and a range source would otherwise make one upstream request
	// per copy (#666).
	ra := kindstream.ReadAhead(r.Context(), media.ReaderAt, media.Size)
	if h.deps.Log != nil {
		ra = mediaReadLogger{ReaderAt: ra, ctx: r.Context(), log: h.deps.Log, item: item}
	}
	rangefile.Serve(w, r, name, cmp.Or(media.Release.ID, name), media.Size, media.Release.PubDate, io.NewSectionReader(ra, 0, media.Size))
}

func safeMediaType(headers http.Header, contentType string) string {
	mimeType := strings.TrimSpace(contentType)
	base, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		mimeType = "application/octet-stream"
	}
	switch base {
	case "text/html", "application/xhtml+xml", "image/svg+xml",
		"application/javascript", "text/javascript", "application/ecmascript", "text/ecmascript":
		mimeType = "application/octet-stream"
		headers.Set("Content-Disposition", "attachment")
	}
	return mimeType
}

// ServeContent discards copy errors. Observe source read failures while
// preserving the response's range and conditional request semantics.
type mediaReadLogger struct {
	io.ReaderAt
	ctx  context.Context
	log  *slog.Logger
	item string
}

func (r mediaReadLogger) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	if err != nil && r.ctx.Err() == nil {
		r.log.WarnContext(r.ctx, "kind media read failed", "item", logredact.Source(r.item),
			"offset", off+int64(n), "err", logredact.SourceError(err))
	}
	return n, err
}

// parseAccept splits an Accept header into media types, lowercased and
// trimmed; a plugin's resolver uses it to pick a format.
func parseAccept(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	parts := strings.Split(header, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if mt := strings.TrimSpace(strings.SplitN(p, ";", 2)[0]); mt != "" {
			out = append(out, mt)
		}
	}
	return out
}
