package vela

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
)

const (
	downloadTicketTTL           = time.Hour
	downloadGrantTimeout        = 12 * time.Second
	maxDownloadSources          = 64
	maxDownloadSourcesPerViewer = 16
)

type downloadCapabilityKey struct{}

type downloadGrantRequest struct {
	IdempotencyKey string `json:"idempotencyKey"`
	VersionID      string `json:"versionId"`
	Client         client `json:"client"`
}

type downloadGrant struct {
	TitleID        string    `json:"titleId"`
	VersionID      string    `json:"versionId,omitempty"`
	URL            string    `json:"url"`
	ExpiresAt      time.Time `json:"expiresAt"`
	ETag           string    `json:"etag"`
	SourceID       string    `json:"sourceId"`
	ByteLength     int64     `json:"byteLength,omitempty"`
	MIMEType       string    `json:"mimeType"`
	Filename       string    `json:"filename"`
	Container      string    `json:"container"`
	OriginalVideo  object    `json:"originalVideo,omitempty"`
	AudioTracks    []object  `json:"audioTracks"`
	SubtitleTracks []object  `json:"subtitleTracks"`
	Chapters       []object  `json:"chapters"`
	Markers        []object  `json:"markers,omitempty"`
}

type downloadCapability struct {
	Enabled        bool   `json:"enabled"`
	MaxPerDay      *int   `json:"maxPerDay,omitempty"`
	RemainingToday *int   `json:"remainingToday,omitempty"`
	Transcoded     object `json:"transcoded,omitempty"`
}

// The registry charge includes pending opens and expired tickets with active
// requests. A ticket never evicts another ticket to admit a new open.
type downloadTickets struct {
	mu       sync.Mutex
	entries  map[string]*downloadTicket
	inUse    int
	byViewer map[int64]int
	closed   bool
}

type downloadTicket struct {
	access   ticketAccess
	source   *frontend.OfflineDownloadSource
	filename string
	sidecars map[string]string

	expiresAt time.Time
	timer     *time.Timer
	readers   int
	expired   bool
}

func (i *instance) downloadPolicy(v *frontend.Viewer) (frontend.OfflineDownloadQuota, bool) {
	quota, ok := i.host.ViewerPolicy.(frontend.OfflineDownloadQuota)
	if !ok || i.host.OfflineDownloads == nil || i.host.HostConfig == nil || i.host.Capabilities == nil {
		return nil, false
	}
	cfg := i.host.HostConfig().Downloads
	return quota, frontend.DownloadsAllowed(v, cfg.Enabled, cfg.AllowFriends, i.host.ViewerPolicy)
}

func (i *instance) downloadsFeature(ctx context.Context, v *frontend.Viewer) downloadCapability {
	quota, enabled := i.downloadPolicy(v)
	out := downloadCapability{Enabled: enabled}
	if enabled {
		if i.preparedAvailable(v) {
			out.Transcoded = object{"available": true}
		}
		if limit, remaining, ok := quota.RemainingDailyDownloads(ctx, v); ok {
			out.MaxPerDay, out.RemainingToday = &limit, &remaining
		}
	}
	return out
}

func (i *instance) grantDownload(w http.ResponseWriter, r *http.Request) {
	if i.host.HostConfig != nil && !i.host.HostConfig().OperatorPolicy().AdmitHTTP(w, frontend.OperatorDownloads) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), downloadGrantTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	k, keyErr := key(r)
	logRefusal := func(reason string) {
		slog.DebugContext(r.Context(), "Vela download grant refused", "title_key", k, "reason", reason)
	}
	refuse := func(status int, class, code string, after int) {
		logRefusal(code)
		downloadProblem(w, status, class, code, downloadProblemMessage(code, requestDevice(r).Language), after)
	}
	conflict := func(code string) { refuse(http.StatusConflict, "source", code, 0) }
	failed := func(stage string, err error) {
		logRefusal(stage)
		fail(w, err, r)
	}
	v, credential, err := i.viewer(r)
	if err != nil {
		failed("authentication_failed", err)
		return
	}
	quota, allowed := i.downloadPolicy(v)
	if !allowed {
		refuse(http.StatusForbidden, "policy", "download_not_allowed", 0)
		return
	}
	var req downloadGrantRequest
	if body(r, &req) != nil {
		refuse(http.StatusBadRequest, "request", "invalid_request", 0)
		return
	}
	if header := strings.TrimSpace(r.Header.Get("Idempotency-Key")); header != "" {
		req.IdempotencyKey = header
	}
	if req.IdempotencyKey == "" || len(req.IdempotencyKey) > 256 || len(req.VersionID) > frontend.MaxVersionHandleLength {
		refuse(http.StatusBadRequest, "request", "invalid_request", 0)
		return
	}
	if keyErr != nil {
		refuse(http.StatusNotFound, "not-found", "not_found", 0)
		return
	}
	if k.Kind() != frontend.KindMovie && k.Kind() != frontend.KindEpisode && !k.IsPluginKey() && !k.IsLocalFileKey() {
		conflict("not_downloadable_kind")
		return
	}
	ctx = frontend.WithLiveApp(ctx, "vela")
	dev := requestDevice(r)
	grant, err := i.grantScope(ctx, credential, dev)
	if err != nil {
		failed("grant_scope_failed", err)
		return
	}
	access := ticketAccess{viewerID: v.ID, scope: grant, device: dev, key: k}
	declared := req.Client
	if !declared.OriginalPlayback.Valid() {
		declared = i.negotiatedClientFor(r, dev)
	}
	// Keep device-specific owner rules tied to the authenticated device.
	declared.Device.ID = dev.ID
	capability, err := i.clientCapabilities(r, v, declared)
	if err != nil {
		failed("capability_build_failed", err)
		return
	}
	caps := capability.Client
	if p, ok := i.host.ViewerPolicy.(frontend.PlaybackConfirmationPolicy); ok {
		v, err = p.ConfirmPlayback(ctx, v, caps.Remote, i.serverNow())
		if err != nil || v == nil {
			refuse(http.StatusForbidden, "policy", "cannot_play_now", 0)
			return
		}
	} else if p, ok := i.host.ViewerPolicy.(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(v, caps.Remote, i.serverNow()) {
		refuse(http.StatusForbidden, "policy", "cannot_play_now", 0)
		return
	}
	detail, err := i.downloadItem(ctx, access.itemRequest(v))
	if ctx.Err() != nil {
		failed("title_lookup_failed", ctx.Err())
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, frontend.ErrUnreleased):
			conflict("title_unavailable")
		case errors.Is(err, frontend.ErrNotFound):
			refuse(http.StatusNotFound, "not-found", "not_found", 0)
		default:
			failed("title_lookup_failed", err)
		}
		return
	}
	switch {
	case detail.Title.Key != k:
		conflict("title_unavailable")
		return
	case detail.Title.Type == frontend.TypeShow || detail.Title.Type == frontend.TypeSeason || reading.IsBookTitle(detail.Title):
		conflict("not_downloadable_kind")
		return
	case detail.Unavailable != nil || detail.Title.IsFutureRelease(i.serverNow()):
		conflict("title_unavailable")
		return
	case detail.CanPlay != nil && !*detail.CanPlay:
		conflict("cannot_play_now")
		return
	case !declared.OriginalPlayback.Valid():
		conflict("capabilities_unknown")
		return
	}
	receipt := hashJSON([]string{k.String(), req.IdempotencyKey})
	if runtime, ok := i.host.Sessions.(frontend.SessionRuntime); ok && runtime.LifecycleGates() != nil {
		unlock, err := runtime.LifecycleGates().Acquire(ctx, "vela-download/"+strconv.FormatInt(v.ID, 10)+"/"+receipt)
		if err != nil {
			failed("receipt_lock_failed", err)
			return
		}
		defer unlock()
	}
	binding, err := quota.OfflineDownloadReceipt(ctx, v, receipt)
	if err != nil {
		failed("receipt_lookup_failed", err)
		return
	}
	scope := frontend.VersionScope{Viewer: v, Device: dev, Protocol: "vela", Caps: caps}
	listed := func(id string) string {
		if handles, ok := i.host.VersionHandles.(frontend.ListedVersionHandles); ok {
			return handles.ListedHandle(scope, k, id)
		}
		return ""
	}
	// The receipt stores the version the viewer asked for, empty for Auto:
	// an omitted versionId or the Auto slot's handle, which Vela sends when
	// the viewer did not pick a version. expectedETag is set only when an
	// Auto receipt's release has since been blocklisted and the grant
	// resolves a replacement file.
	autoHandle := ""
	if !k.IsPluginKey() && !k.IsLocalPersonalKey() {
		autoHandle = listed(frontend.KindAutoVersionID)
	}
	viaAuto := autoHandle != "" && sameVersionHandle(req.VersionID, autoHandle)
	// matches reports whether the request names the version receipt b holds.
	// A retry of a rebound Auto receipt that names the release it was bound
	// to before is the same request when the receipt issued that release's
	// handle: its response was lost, or a competing retry rebound the
	// receipt first.
	matches := func(b frontend.OfflineDownloadBinding) bool {
		version := b.VersionID
		if version == "" {
			version = listed(b.Release)
		}
		viaPrevious := b.VersionID == "" && b.PreviousRelease != "" && b.HandleIssued &&
			sameVersionHandle(req.VersionID, listed(b.PreviousRelease))
		return req.VersionID == "" || sameVersionHandle(req.VersionID, version) || b.VersionID == "" && viaAuto || viaPrevious
	}
	release, expectedETag := binding.Release, ""
	if binding.ETag != "" {
		if !matches(binding) {
			conflict("version_changed")
			return
		}
		if !k.IsPluginKey() && !k.IsLocalPersonalKey() {
			blocked, err := i.host.OfflineDownloads.ReleaseBlocked(ctx, binding.Release)
			if err != nil {
				failed("blocklist_lookup_failed", err)
				return
			}
			// A receipt rebinds once: with its replacement blocked as well,
			// no other file is tried.
			if blocked && (binding.VersionID != "" || binding.Day == "" || binding.PreviousRelease != "") {
				conflict("version_unavailable")
				return
			}
			if blocked {
				release, expectedETag = "", binding.ETag
			}
		}
	} else if req.VersionID != "" {
		target, err := i.resolveDownloadVersion(ctx, scope, k, req.VersionID)
		switch {
		case errors.Is(err, frontend.ErrNotFound), errors.Is(err, frontend.ErrVersionUnavailable):
			conflict("version_not_found")
			return
		case err != nil:
			failed("version_lookup_failed", err)
			return
		case target.Item != k || target.Release == "":
			conflict("version_not_found")
			return
		}
		release = target.Release
		if autoHandle == "" || !frontend.IsAutoVersionSelector(target.Release) {
			binding.VersionID = req.VersionID
		}
		if !k.IsPluginKey() && !k.IsLocalPersonalKey() && release != "" && !strings.HasPrefix(release, frontend.VersionSelectorPrefix) {
			blocked, err := i.host.OfflineDownloads.ReleaseBlocked(ctx, release)
			if err != nil {
				failed("blocklist_lookup_failed", err)
				return
			}
			if blocked {
				conflict("version_unavailable")
				return
			}
		}
	}
	// An Auto receipt answers with the Auto slot's handle when the title
	// lists one, so the client can resend it before and after a rebind; only
	// a title confirmed to list no Auto slot answers with the release's own
	// handle.
	answerAuto := viaAuto
	if !answerAuto && binding.VersionID == "" && autoHandle != "" {
		target, err := i.resolveDownloadVersion(ctx, scope, k, autoHandle)
		switch {
		case err == nil:
			answerAuto = frontend.IsAutoVersionSelector(target.Release)
		case errors.Is(err, frontend.ErrNotFound), errors.Is(err, frontend.ErrVersionUnavailable):
		default:
			failed("version_lookup_failed", err)
			return
		}
	}
	if !i.downloads.reserve(access.viewerID) {
		refuse(http.StatusServiceUnavailable, "capacity", "resource_capacity", 5)
		return
	}
	var source *frontend.OfflineDownloadSource
	issued := false
	defer func() {
		if !issued {
			i.downloads.closeSource(access.viewerID, source)
		}
	}()

	if policy, ok := i.host.ViewerPolicy.(frontend.DownloadLimitPolicy); ok {
		caps.MaxHeight = lowerDownloadHeight(caps.MaxHeight, policy.DownloadAllowance(v).MaxHeight)
	}
	caps.MaxHeight = lowerDownloadHeight(caps.MaxHeight, i.host.HostConfig().Downloads.MaxHeight)
	token, err := mintReadTicketToken()
	if err != nil {
		failed("ticket_mint_failed", err)
		return
	}
	replaced := binding.Release
	var decision frontend.DownloadLimitDecision
	var versionID string
	var openErr error
	for retried := false; ; retried = true {
		source, openErr = i.host.OfflineDownloads.OpenOfflineDownload(ctx, v, &detail.Title, caps, release, declared.OriginalPlayback)
		if openErr == nil {
			if source == nil || source.ReaderAt == nil || source.Size <= 0 || source.Release == "" || source.ETag == "" {
				conflict("version_unavailable")
				return
			}
			if expectedETag != "" {
				// Only another file that is not blocked itself replaces the bad one.
				if source.Release == binding.Release {
					conflict("version_unavailable")
					return
				}
				blocked, err := i.host.OfflineDownloads.ReleaseBlocked(ctx, source.Release)
				if err != nil {
					failed("blocklist_lookup_failed", err)
					return
				}
				if blocked {
					conflict("version_unavailable")
					return
				}
			} else if binding.ETag != "" && (binding.ETag != source.ETag || binding.Release != source.Release) {
				conflict("version_changed")
				return
			}
			binding.Release, binding.ETag = source.Release, source.ETag
			// The receipt records the release's own handle only when this
			// response returns it.
			versionID = binding.VersionID
			if answerAuto {
				versionID = autoHandle
			} else if versionID == "" {
				versionID = listed(source.Release)
			}
			binding.HandleIssued = binding.VersionID == "" && !answerAuto && versionID != ""
			decision, err = quota.AdmitOfflineDownload(ctx, v, k, receipt, binding, expectedETag, source.Size)
		}
		// An exact replay can lose the old source while opening it, before
		// admission can detect that another node already rebound the receipt.
		followRebind := errors.Is(err, frontend.ErrSourceChanged)
		if openErr != nil {
			followRebind = expectedETag == "" && binding.VersionID == "" && binding.Day != "" && binding.PreviousRelease == "" &&
				(errors.Is(openErr, frontend.ErrSourceChanged) || errors.Is(openErr, frontend.ErrVersionUnavailable) || errors.Is(openErr, frontend.ErrNotAvailable))
		}
		if retried || !followRebind {
			break
		}
		// A competing retry rebound the receipt away from the same release
		// first, whether this request rebinds too or replays it. Discard this
		// file and answer with the one it chose, if the request still names
		// the rebound receipt's version.
		current, lookupErr := quota.OfflineDownloadReceipt(ctx, v, receipt)
		if lookupErr != nil {
			failed("receipt_lookup_failed", lookupErr)
			return
		}
		if replaced == "" || current.ETag == "" || current.VersionID != "" || current.PreviousRelease != replaced {
			break
		}
		if !matches(current) {
			conflict("version_changed")
			return
		}
		// The owner may have blocked the winner's file since.
		blocked, err := i.host.OfflineDownloads.ReleaseBlocked(ctx, current.Release)
		if err != nil {
			failed("blocklist_lookup_failed", err)
			return
		}
		if blocked {
			conflict("version_unavailable")
			return
		}
		if source != nil && source.Closer != nil {
			_ = source.Close()
		}
		source = nil
		binding, release, expectedETag = current, current.Release, ""
	}
	if openErr != nil {
		switch {
		case errors.Is(openErr, context.Canceled), errors.Is(openErr, context.DeadlineExceeded), errors.Is(openErr, frontend.ErrPreparing):
			failed("source_open_failed", openErr)
		case errors.Is(openErr, frontend.ErrUnreleased):
			conflict("title_unavailable")
		case errors.Is(openErr, frontend.ErrSourceChanged):
			conflict("version_changed")
		case errors.Is(openErr, frontend.ErrVersionUnavailable), errors.Is(openErr, frontend.ErrNotAvailable):
			conflict("version_unavailable")
		default:
			failed("source_open_failed", openErr)
		}
		return
	}
	if errors.Is(err, frontend.ErrSourceChanged) {
		conflict("version_changed")
		return
	}
	if err != nil {
		failed("quota_admission_failed", err)
		return
	}
	if !decision.Allowed {
		wait := decision.ResetAt.Sub(i.serverNow())
		retry := max(1, int((wait+time.Second-1)/time.Second))
		refuse(http.StatusTooManyRequests, "policy", "download_limit", retry)
		return
	}
	url := "/vela/v0/download/" + token
	audio, subs := offlineDownloadTracks(source.Media, declared.SubtitleFormats)
	external, sidecars := i.downloadSidecars(ctx, v, &detail.Title, source, url)
	markers := i.skipMarkers(ctx, k, source.Media, req.Client.Features.RecapPreviewMarkers || declared.Features.RecapPreviewMarkers)
	expires := i.serverNow().Truncate(time.Second).Add(downloadTicketTTL)
	filename := downloadFilename(source.Name, detail.Title.Title)
	issued = i.downloads.issue(token, &downloadTicket{access: access, source: source, expiresAt: expires, filename: filename, sidecars: sidecars}, expires.Sub(i.serverNow()))
	if !issued {
		refuse(http.StatusForbidden, "policy", "feature_unavailable", 0)
		return
	}
	send(w, http.StatusOK, downloadGrant{
		TitleID: ids.RatingKeyGUID(k), VersionID: versionID, URL: url,
		ExpiresAt: expires, ETag: source.ETag, SourceID: source.ETag, ByteLength: source.Size, MIMEType: source.MIME, Filename: filename,
		Container: source.Media.Container, OriginalVideo: originalVideo(source.Media),
		AudioTracks: audio, SubtitleTracks: append(subs, external...), Chapters: chapters(source.Media), Markers: markers,
	})
}

func (i *instance) resolveDownloadVersion(ctx context.Context, scope frontend.VersionScope, key frontend.RatingKey, version string) (frontend.VersionTarget, error) {
	handles, ok := i.host.VersionHandles.(frontend.OfflineVersionHandles)
	if !ok {
		return frontend.VersionTarget{}, frontend.ErrVersionUnavailable
	}
	return handles.ResolveOfflineVersion(ctx, scope, key, version)
}

// sameVersionHandle compares version ids in the canonical form
// ResolveOfflineVersion accepts: a UUID in any case, with or without
// hyphens. Anything else must match exactly.
func sameVersionHandle(a, b string) bool {
	canonical := func(id string) string {
		hexID := id
		if len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' {
			hexID = strings.ReplaceAll(id, "-", "")
		}
		if raw, err := hex.DecodeString(hexID); err == nil && len(raw) == 16 {
			return hex.EncodeToString(raw)
		}
		return id
	}
	return canonical(a) == canonical(b)
}

func lowerDownloadHeight(current, limit int) int {
	if limit > 0 && (current == 0 || limit < current) {
		return limit
	}
	return current
}

func downloadFilename(name, title string) string {
	clean := func(s string) string {
		return strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, path.Base(strings.ReplaceAll(s, "\\", "/"))))
	}
	if name = clean(name); name != "" && name != "." && name != ".." && name != "/" {
		return name
	}
	if title = clean(title); title != "" && title != "." && title != ".." && title != "/" {
		return title
	}
	return "video"
}

// Error codes are localizable by the client. No source diagnostics or
// provider identifiers are included in the download response.
func downloadProblem(w http.ResponseWriter, status int, class, code, message string, after int) {
	if after <= 0 {
		problemMessage(w, status, class, code, message)
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(after))
	retry := object{"allowed": true, "afterSeconds": after}
	send(w, status, object{"error": object{"class": class, "code": code, "message": message, "retry": retry}})
}

func (i *instance) downloadItem(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
	if stored, ok := i.host.Experience.(interface {
		StoredItem(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error)
	}); ok && !req.Key.IsLocalPersonalKey() {
		return stored.StoredItem(ctx, req)
	}
	return i.host.Experience.Item(ctx, req)
}

// acquireDownload checks the same binding and policy for the file and its sidecars.
func (i *instance) acquireDownload(w http.ResponseWriter, r *http.Request) *downloadTicket {
	if i.host.HostConfig != nil && !i.host.HostConfig().OperatorPolicy().AdmitHTTP(w, frontend.OperatorDownloads) {
		return nil
	}
	ticket := i.downloads.acquire(r.PathValue("ticket"), i.serverNow())
	if ticket != nil {
		if i.downloadAccessible(r.Context(), ticket.access) {
			return ticket
		}
		i.downloads.release(ticket)
	}
	http.NotFound(w, r)
	return nil
}

func (i *instance) downloadAccessible(ctx context.Context, access ticketAccess) bool {
	viewer, err := access.currentViewer(ctx, i.host.Identity)
	if err != nil {
		return false
	}
	if _, allowed := i.downloadPolicy(viewer); !allowed {
		return false
	}
	detail, err := i.downloadItem(ctx, access.itemRequest(viewer))
	return err == nil && detail.Title.Key == access.key && detail.Unavailable == nil &&
		!detail.Title.IsFutureRelease(i.serverNow()) && (detail.CanPlay == nil || *detail.CanPlay)
}

func (i *instance) downloadFile(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.PathValue("ticket"), preparedTicketPrefix) {
		i.servePrepared(w, r)
		return
	}
	ticket := i.acquireDownload(w, r)
	if ticket == nil {
		return
	}
	defer i.downloads.release(ticket)
	source := ticket.source
	mediasafety.SetHeaders(w)
	w.Header().Set("ETag", source.ETag)
	w.Header().Set("Content-Type", source.MIME)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": ticket.filename}))
	ctx, cancel := i.watchProfileScope(r.Context(), ticket.access.scope, ticket.access.device)
	defer cancel()
	r = r.WithContext(frontend.WithDownloadRange(ctx))
	rangefile.ServeChecked(w, r, ticket.filename, "", source.Size, time.Time{}, source.ReaderAt, source.ReadFailed)
}

func (d *downloadTickets) reserve(viewerID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.inUse >= maxDownloadSources || d.byViewer[viewerID] >= maxDownloadSourcesPerViewer {
		return false
	}
	if d.byViewer == nil {
		d.byViewer = make(map[int64]int)
	}
	d.inUse++
	d.byViewer[viewerID]++
	return true
}

func (d *downloadTickets) issue(token string, entry *downloadTicket, ttl time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	if d.entries == nil {
		d.entries = make(map[string]*downloadTicket)
	}
	d.entries[token] = entry
	entry.timer = time.AfterFunc(ttl, func() { d.expire(token) })
	return true
}

func (d *downloadTickets) acquire(token string, now time.Time) *downloadTicket {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.entries[token]
	if d.closed || entry == nil || !now.Before(entry.expiresAt) {
		return nil
	}
	entry.readers++
	return entry
}

func (d *downloadTickets) release(entry *downloadTicket) {
	d.mu.Lock()
	entry.readers--
	closeNow := entry.expired && entry.readers == 0
	d.mu.Unlock()
	if closeNow {
		d.closeSource(entry.access.viewerID, entry.source)
	}
}

func (d *downloadTickets) expire(token string) {
	d.mu.Lock()
	entry := d.entries[token]
	delete(d.entries, token)
	closeNow := false
	if entry != nil {
		entry.timer.Stop()
		entry.expired = true
		closeNow = entry.readers == 0
	}
	d.mu.Unlock()
	if closeNow {
		d.closeSource(entry.access.viewerID, entry.source)
	}
}

func (d *downloadTickets) close() {
	d.mu.Lock()
	d.closed = true
	tokens := make([]string, 0, len(d.entries))
	for token := range d.entries {
		tokens = append(tokens, token)
	}
	d.mu.Unlock()
	for _, token := range tokens {
		d.expire(token)
	}
}

func (d *downloadTickets) closeSource(viewerID int64, source *frontend.OfflineDownloadSource) {
	if source != nil && source.Closer != nil {
		_ = source.Close()
	}
	d.mu.Lock()
	d.inUse--
	d.byViewer[viewerID]--
	if d.byViewer[viewerID] == 0 {
		delete(d.byViewer, viewerID)
	}
	d.mu.Unlock()
}
