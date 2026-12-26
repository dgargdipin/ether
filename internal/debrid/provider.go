package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// Provider errors. Callers classify with errors.Is.
var (
	errDuplicateTorrent = errors.New("debrid: torrent already exists")
	// ErrAuth is a rejected API key or an account that cannot use the API
	// (expired premium). A configuration problem: never a release failure.
	// It is core.ErrDebridAuth so a playback error can name the cause.
	ErrAuth = core.ErrDebridAuth
	// ErrRateLimited is HTTP 429 or the provider's equivalent.
	ErrRateLimited = errors.New("debrid: rate limited")
	// ErrGone is a torrent, file or link the provider no longer has; the
	// payload's stable identifiers can usually re-add it.
	ErrGone = errors.New("debrid: torrent or link no longer available")
	// ErrBlocked is a file the provider holds but refuses to serve, such
	// as Real-Debrid's infringing_file answer to a cached torrent. Re-adding
	// the torrent cannot help, so on this provider it counts as not cached;
	// another provider may still serve it.
	ErrBlocked     = fmt.Errorf("debrid: blocked by the provider: %w", core.ErrNotCached)
	ErrBlockedHash = fmt.Errorf("debrid: the provider blocks this hash: %w", ErrBlocked)
	ErrBlockedFile = fmt.Errorf("debrid: the provider blocks this file: %w", ErrBlocked)
	ErrTransport   = errors.New("debrid: provider transport failure")
	// ErrTransient is a non-answer: the provider could not say whether a
	// release is cached or servable right now (a degraded upstream, a
	// transient aggregator state). The release is skipped for now and
	// must never be remembered as not cached.
	ErrTransient = fmt.Errorf("debrid: transient non-answer: %w", core.ErrSourceUnavailable)
	ErrPending   = fmt.Errorf("debrid: provider is still processing the torrent: %w", core.ErrSourceUnavailable)
	// ErrAddRefused is a temporary refusal to add a torrent. The release is
	// skipped on that provider for now and repeated refusals pause adds.
	// Permanent per-release rejections (including infringing_file) use
	// ErrBlocked and must not pause unrelated releases on the account.
	ErrAddRefused = fmt.Errorf("debrid: the provider refused to add the torrent: %w", core.ErrNotCached)
	// ErrDownloadLimit is the account at its active-download limit
	// (Real-Debrid too_many_active_downloads, TorBox ACTIVE_LIMIT): it adds
	// no new torrent for now, cached or not. The provider still answers and
	// serves what it holds, so this is not an outage.
	ErrDownloadLimit = fmt.Errorf("debrid: %w", core.ErrDownloadLimit)
	// ErrStoredLimit is ErrDownloadLimit for an account that holds as many
	// items as it may store (AllDebrid MAGNET_TOO_MANY).
	ErrStoredLimit = fmt.Errorf("debrid: %w", core.ErrStoredLimit)
	// ErrTooLarge is a torrent that exceeds the provider's or account plan's
	// maximum torrent size (e.g. TorBox DOWNLOAD_TOO_LARGE, Real-Debrid 29,
	// AllDebrid MAGNET_TOO_LARGE, Debrid-Link torrentTooBig). Another
	// provider may still serve it, and it is not a provider outage.
	ErrTooLarge = fmt.Errorf("debrid: torrent exceeds provider size limit: %w", core.ErrNotCached)
	// errProviderZipped is a torrent that the provider only holds collapsed
	// into a single server-side zip archive instead of its individual files.
	// Another provider may still hold the unzipped files.
	errProviderZipped = fmt.Errorf("debrid: provider holds torrent only as a single zip archive: %w", core.ErrNotCached)
	// ErrNoProvider means no debrid provider is enabled.
	ErrNoProvider = errors.New("debrid: no debrid provider is enabled")
	// ErrUnsupported is an operation a provider does not offer.
	ErrUnsupported = errors.New("debrid: not supported by this provider")
	// errNoVideo is a torrent without a playable file (or without the
	// wanted episode): a property of the release, not of a provider.
	errNoVideo error = releaseNoUsableError{msg: "debrid: no playable video file: " + core.ErrReleaseRejected.Error()}
	// errNoUsableNonVideo is a torrent without a usable non-video file for a
	// plugin release request.
	errNoUsableNonVideo error = releaseNoUsableError{msg: "debrid: no usable non-video file: " + core.ErrReleaseRejected.Error()}
	// errFileMissing is a payload's file absent from its torrent.
	errFileMissing = fmt.Errorf("debrid: file is no longer in the torrent: %w", ErrGone)
)

type releaseNoUsableError struct {
	msg string
}

func (e releaseNoUsableError) Error() string { return e.msg }
func (e releaseNoUsableError) Unwrap() []error {
	return []error{core.ErrReleaseRejected, core.ErrNoUsableFile}
}

// rateLimitError carries the provider's Retry-After hint.
type rateLimitError struct{ retryAfter time.Duration }

// RateLimitResponse carries a provider's Retry-After without retaining the response.
func RateLimitResponse(header string) error {
	return &rateLimitError{retryAfter: retryAfter(header)}
}

func (e *rateLimitError) Error() string { return ErrRateLimited.Error() }
func (e *rateLimitError) Unwrap() error { return ErrRateLimited }

// pendingError is core.ErrNotCached for a torrent that stays on the account
// unfinished (left to download, or an earlier download still running): a
// later Acquire passes TorrentID to follow that download instead of adding
// the torrent a second time.
type pendingError struct {
	torrentID string
	err       error
}

// untrackedPending marks a successful submission by a provider that does not
// return a torrent id usable by Acquire. Availability can still be rechecked.
type untrackedPending struct{ err error }

func (e *untrackedPending) Error() string { return e.err.Error() }
func (e *untrackedPending) Unwrap() error { return e.err }

// queuedPending is core.ErrNotCached for a torrent the provider placed in its
// own queue instead of starting immediately (TorBox returning queued_id with
// no torrent_id when active slots are full). A later check looks the hash up
// on the account until the provider promotes it to an active torrent.
type queuedPending struct {
	queuedID        string
	hash            string
	activeDownloads *int
	err             error
}

func (e *queuedPending) Error() string { return e.err.Error() }
func (e *queuedPending) Unwrap() error { return e.err }

func queued(queuedID, hash string, activeDownloads *int, err error) error {
	if queuedID == "" {
		return err
	}
	return &queuedPending{
		queuedID:        queuedID,
		hash:            strings.ToLower(strings.TrimSpace(hash)),
		activeDownloads: activeDownloads,
		err:             err,
	}
}

func pendingQueue(err error) (*queuedPending, bool) {
	var qp *queuedPending
	if errors.As(err, &qp) && qp != nil && qp.queuedID != "" {
		return qp, true
	}
	return nil, false
}

func (e *pendingError) Error() string   { return e.err.Error() }
func (e *pendingError) Unwrap() []error { return []error{e.err, ErrPending} }

// pending marks an acquisition error as a download left on the account.
func pending(torrentID string, err error) error {
	if torrentID == "" {
		return err
	}
	return &pendingError{torrentID: torrentID, err: err}
}

// pendingTorrent is the torrent id a pendingError names, or "".
func pendingTorrent(err error) string {
	var pe *pendingError
	if errors.As(err, &pe) {
		return pe.torrentID
	}
	return ""
}

// File is one file of a torrent as a provider lists it.
type File struct {
	ID   string // provider file id ("" when the provider has none)
	Path string
	Size int64
	// MIMEType is optional provider metadata; generic binary types defer to Path.
	MIMEType string
	// Link is the provider-side link for the file (Real-Debrid hoster
	// link, AllDebrid file link, Premiumize, Debrid-Link and Offcloud
	// direct link).
	Link     string
	Zip      *ZipMember                 // non-nil when Path/Size name a member inside a provider server-side ZIP
	selected bool                       // Real-Debrid: already selected in a reused torrent
	parsed   *releaseparse.PackPathInfo // reused when checking the same file against many episodes
}

// WithParsedPath prepares a torrent file for repeated episode selection.
func (f File) WithParsedPath() File {
	parsed := releaseparse.ParsePackPath(f.Path)
	f.parsed = &parsed
	return f
}

func (f File) parsedPath() releaseparse.PackPathInfo {
	if f.parsed != nil {
		return *f.parsed
	}
	return releaseparse.ParsePackPath(f.Path)
}

func (f File) sized() releaseparse.PackSizedFile {
	return releaseparse.PackSizedFile{Path: f.Path, Size: f.Size, Parsed: f.parsed}
}

// AcquireRequest asks a provider to make a torrent available.
type AcquireRequest struct {
	mediaEngine       *Engine
	mediaAccount      string
	provider          Provider
	reconcileTransfer bool // an unconfirmed transfer permits only a cache hit
	cachedOnlyBefore  bool // CachedOnly before reconciliation forced it (handedBack restores it)
	InfoHash          string
	Magnet            string
	torrentData       []byte
	// TorrentID reuses a torrent already on the account ("" adds anew).
	TorrentID string
	// Choose picks the wanted file; providers that select files (Real-Debrid)
	// call it before selection.
	Choose          func([]File) (File, error)
	CachedOnly      bool
	RemoveUncached  bool
	Private         bool
	privateChecked  bool
	selectedFiles   func([]File)
	rememberedFiles []answerFile
	// AllowCompressedZip permits selecting a compressed member inside
	// a provider's server-side ZIP archive (used for non-video release sources
	// decoded by kindstream and for file-list inspection).
	AllowCompressedZip bool
	// MayRemove, when set, is asked before a torrent this call added is
	// removed again (RemoveUncached); false keeps it on the account because
	// a cluster node is streaming from it.
	MayRemove func(ctx context.Context, torrentID string) bool
	// skipAdd forbids adding the torrent (the owner's Real-Debrid name list
	// matched the release): a provider answers errAddNameSkipped instead of
	// sending an add request. A torrent already on the account is used.
	skipAdd bool
	// claims records each add this request sends (claims.go); nil records
	// nothing.
	claims *claimScope
}

// mayRemove reports whether a torrent added by this request may be removed.
func (r AcquireRequest) mayRemove(ctx context.Context, torrentID string) bool {
	return r.MayRemove == nil || r.MayRemove(ctx, torrentID)
}

// cleanupAdded removes only items owned by this acquire, after checking
// active use. reason is recorded on the item's claim with the outcome.
func (r AcquireRequest) cleanupAdded(ctx context.Context, reason claimReason, added bool, id string, remove func(context.Context, string) error) bool {
	att := r.claims.attemptFor(id)
	att.noteTrial(reason)
	if !added {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removalTimeout)
	defer cancel()
	return r.removeTrial(ctx, att, reason, id, r.mayRemove, remove)
}

// finishCancelledTrial settles an acknowledged, unfinished add when its caller
// stops waiting. Preserve the cancellation and name the pending item only if
// cleanup leaves it on the account. Use the provider's regular cleanup so
// the removal gate has the same ownership checks and detached context.
func (r AcquireRequest) finishCancelledTrial(ctx context.Context, err error, id string, unfinishedAdd bool, cleanup func(claimReason) bool) error {
	if !unfinishedAdd || !acquireCancelled(ctx, err) {
		return err
	}
	if !r.CachedOnly {
		r.claims.attemptFor(id).noteTrial(reasonUncachedTrial)
	} else if cleanup(reasonUncachedTrial) {
		return err
	}
	return pending(id, err)
}

func acquireCancelled(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(err, context.Cause(ctx)))
}

// recordPositionalCache leaves unanswered hashes unknown.
func recordPositionalCache(out map[string]bool, hashes []string, verdict func(int) *bool) {
	for i, hash := range hashes {
		if value := verdict(i); value != nil {
			out[strings.ToLower(hash)] = *value
		}
	}
}

// Acquired is a torrent made available by a provider.
type Acquired struct {
	TorrentID string
	File      File
	// Added reports whether this call added the torrent to the account.
	Added bool
	// maybeHeld marks an add whose answer may name an item that was already
	// on the account: it is never removed as this call's own.
	maybeHeld bool
	direct    *DirectLink // when acquisition already obtained the signed URL
}

// Handle identifies a file for link generation.
type Handle struct {
	TorrentID, FileID, Path, Link, Magnet, InfoHash string
	Size                                            int64
	Private                                         bool
}

// DirectLink is a time-limited HTTPS URL for a file.
type DirectLink struct {
	URL     string
	Size    int64
	Expires time.Time
	// refreshAt is a short link's own refresh point (shortLinkRefresh);
	// zero keeps linkMargin before Expires.
	refreshAt time.Time
	noCache   bool // valid for the active source only
	// redirectable: the provider vouches that a player can fetch URL
	// itself (Debridge's "redirectable"). TorBox needs no such mark.
	redirectable    bool
	torBoxTokenHost string
}

// Account is what the admin test reports.
type Account struct {
	User    string
	Premium bool
	Expires time.Time
	Warning string // degraded upstreams on an otherwise usable account
}

// Provider is one debrid service. Implementations must never wait for an
// actual torrent download: Acquire returns core.ErrNotCached for a torrent
// the service cannot serve instantly (removing a torrent it just added when
// req.CachedOnly and req.RemoveUncached are set). A torrent that stays on
// the account unfinished is reported with pending(id, err), so the download
// is followed rather than added again.
type Provider interface {
	Kind() string
	// CheckCached reports which hashes are cached; ErrUnsupported when the
	// service has no bulk availability check. The result is tri-state per
	// hash: present and true means cached, present and false means
	// definitively not cached, and absent means unknown (the provider
	// could not answer for that hash). Unknown must never be treated as
	// not cached.
	CheckCached(ctx context.Context, hashes []string) (map[string]bool, error)
	// Find returns the id of a torrent with this hash already on the
	// account ("" when none), so re-adds are avoided; ErrUnsupported when
	// the service keeps no torrent list.
	Find(ctx context.Context, infoHash string) (string, error)
	Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error)
	// Link returns a direct URL for a file; ErrGone when the torrent or
	// file must be re-acquired first.
	Link(ctx context.Context, h Handle) (DirectLink, error)
	Remove(ctx context.Context, torrentID string) error
	Account(ctx context.Context) (Account, error)
}

// ProviderOptions are shared by provider constructors (tests point BaseURL
// at an httptest server and shorten the polls).
type ProviderOptions struct {
	paces           *accountPaces
	customAPIClient bool
	HTTPClient      *http.Client
	// MediaHTTPClient overrides the guarded client for provider media reads.
	MediaHTTPClient *http.Client
	BaseURL         string
	PollInterval    time.Duration // 0 = 500ms
	ReadyPolls      int           // 0 = 6: how long a cached torrent may take to report ready
	Now             func() time.Time
	// UserIP is the viewer's public address for providers that pick a CDN
	// edge by it (TorBox user_ip). Empty leaves the provider to route by the
	// requesting host.
	UserIP string
	// RealDebridAddSpacing overrides the configured production interval in
	// focused provider tests. Zero follows config (whose zero means 20s).
	RealDebridAddSpacing time.Duration
}

// newDebridClient is shared by provider APIs and their specialized HTTP clients.
func newDebridClient(timeout time.Duration) *http.Client {
	return egress.Client(egress.CapDebrid, timeout)
}

func (o ProviderOptions) withDefaults(base string) ProviderOptions {
	o.customAPIClient = o.HTTPClient != nil
	if o.BaseURL == "" {
		o.BaseURL = base
	}
	o.BaseURL = strings.TrimRight(o.BaseURL, "/")
	if o.HTTPClient == nil {
		o.HTTPClient = newProviderAPIClient(o.BaseURL, 20*time.Second)
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 500 * time.Millisecond
	}
	if o.ReadyPolls <= 0 {
		o.ReadyPolls = 6
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// NewProvider builds the provider for a config entry via the registry
// (registry.go).
func NewProvider(cfg config.DebridProvider, opts ProviderOptions) (Provider, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, fmt.Errorf("debrid provider %q has no API key: %w", displayName(cfg), ErrAuth)
	}
	info, ok := LookupKind(cfg.Kind)
	if !ok {
		return nil, fmt.Errorf("debrid: unknown provider kind %q", cfg.Kind)
	}
	if !config.DebridKindAllowed(cfg.Kind) {
		return nil, fmt.Errorf("debrid: provider kind %q is not allowed by operator policy", cfg.Kind)
	}
	return info.factory(cfg.WithEffectiveBaseURL(), opts)
}

// displayName names an account in logs and errors: the owner's name for it,
// else its service ("Real-Debrid"), never the internal id.
func displayName(cfg config.DebridProvider) string {
	if label, ok := kindLabel(cfg.Kind); ok {
		if cfg.Name == "" || strings.EqualFold(cfg.Name, cfg.Kind) {
			return label
		}
	}
	if cfg.Name != "" {
		return cfg.Name
	}
	return "A provider"
}

// kindLabel resolves a kind's display label from the registry
// (lazily, since package vars initialise before init registers kinds).
var kindLabels = sync.OnceValue(func() map[string]string {
	m := map[string]string{}
	for _, k := range KindInfos() {
		m[k.Kind] = k.Label
	}
	return m
})

func kindLabel(kind string) (string, bool) {
	label, ok := kindLabels()[kind]
	return label, ok
}

// ---------------------------------------------------------------------------
// HTTP plumbing shared by providers.

var errAPIResponseTooLarge = errors.New("debrid: provider response exceeded its byte budget")

// apiRequest is one provider API call.
type apiRequest struct {
	slot             admission
	dispatched       *bool
	wroteRequest     func()             // optional observation of a successful request write
	maxResponseBytes int64              // optional endpoint-specific response limit
	classify429      func([]byte) error // optional account quota errors that share HTTP 429 with API throttling
	retryDelay       *time.Duration
	reply            *apiReply // when set, receives the response status, headers and body
	pace             *accountPacer
	retry            bool
	paced            bool
	method           string
	path             string
	query            url.Values
	form             url.Values // urlencoded body
	body             io.Reader  // raw body (with contentType)
	ctype            string
	hash             string // the add's info hash, for Real-Debrid decline tracking
}

// writeTorrentFile attaches the original metainfo using a fixed filename.
func writeTorrentFile(w *multipart.Writer, field string, data []byte) {
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="release.torrent"`, field))
	h.Set("Content-Type", "application/x-bittorrent")
	// Callers use a bytes.Buffer, which cannot fail a write.
	part, _ := w.CreatePart(h)
	_, _ = part.Write(data)
}

func torrentUpload(path, field string, data []byte) apiRequest {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	writeTorrentFile(w, field, data)
	_ = w.Close()
	return apiRequest{method: http.MethodPost, path: path, body: &body, ctype: w.FormDataContentType()}
}

// apiReply is the status, headers and body of a provider response.
type apiReply struct {
	size   int64
	status int
	header http.Header
	body   []byte
}

type diagnosticKey struct{}
type providerDiagnostic struct {
	log                     *slog.Logger
	provider, release, hash string
}

var diagnosticURL = regexp.MustCompile(`(?i)\b(?:https?|udp|magnet)(?::|%3a)[^\s"']+`)
var diagnosticCredential = regexp.MustCompile(`(?i)(bearer\s+|(?:api[_-]?key|access[_-]?token|passkey|token|password)\s*(?:[=:]|%3[ad])\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;"']+)`)

type trackerRedactionKey struct{}

// withTrackerRedaction also covers providers that echo only the tracker
// credential, without its URL. Tracker credentials can live in path segments,
// query values or userinfo.
func withTrackerRedaction(ctx context.Context, magnet string) context.Context {
	if _, ok := ctx.Value(trackerRedactionKey{}).([]string); ok {
		return ctx
	}
	m, err := url.Parse(magnet)
	if err != nil || !strings.EqualFold(m.Scheme, "magnet") {
		return ctx
	}
	var secrets []string
	for _, tracker := range m.Query()["tr"] {
		if u, err := url.Parse(tracker); err == nil {
			secrets = append(secrets, tracker)
			secrets = append(secrets, strings.Split(u.Path, "/")...)
			for _, values := range u.Query() {
				secrets = append(secrets, values...)
			}
			if u.User != nil {
				password, _ := u.User.Password()
				secrets = append(secrets, u.User.Username(), password)
			}
		}
	}
	var forms []string
	for _, secret := range secrets {
		forms = appendDiagnosticSecretForms(forms, secret)
	}
	if len(forms) == 0 {
		return ctx
	}
	slices.Sort(forms)
	forms = slices.Compact(forms)
	sort.SliceStable(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })
	return context.WithValue(ctx, trackerRedactionKey{}, forms)
}

func cleanProviderDiagnostic(ctx context.Context, s, key string) string {
	forms, _ := ctx.Value(trackerRedactionKey{}).([]string)
	return cleanDiagnosticValues(s, key, forms)
}

func cleanDiagnostic(s, key string) string {
	return cleanDiagnosticValues(s, key, nil)
}

func cleanDiagnosticValues(s, key string, trackerForms []string) string {
	s = diagnosticURL.ReplaceAllString(s, "[redacted-url]")
	s = diagnosticCredential.ReplaceAllString(s, "${1}[redacted]")
	for _, secret := range trackerForms {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	var keyForms [3]string
	for _, secret := range appendDiagnosticSecretForms(keyForms[:0], key) {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	if providerCredentialEcho(key, s) {
		s = "[redacted provider response]"
	}
	if len(s) > 512 {
		s = textclip.Bytes(s, 512)
	}
	return s
}

func appendDiagnosticSecretForms(forms []string, secret string) []string {
	// A short value can be ordinary text. URLs and labeled credentials are
	// scrubbed separately, regardless of the length of any value they contain.
	if utf8.RuneCountInString(secret) < 4 {
		return forms
	}
	forms = append(forms, secret)
	query, path := url.QueryEscape(secret), url.PathEscape(secret)
	if query != secret {
		forms = append(forms, query)
	}
	if path != secret && path != query {
		forms = append(forms, path)
	}
	return forms
}

type scrubbedProviderError struct {
	message string
	cause   error
}

func (e scrubbedProviderError) Error() string { return e.message }
func (e scrubbedProviderError) Unwrap() error { return e.cause }

func scrubProviderError(ctx context.Context, err *error, key string) {
	if *err != nil {
		if message := cleanProviderDiagnostic(ctx, (*err).Error(), key); message != (*err).Error() {
			*err = scrubbedProviderError{message: message, cause: *err}
		}
	}
}

var errProviderCredentialEcho = fmt.Errorf("debrid: provider returned an unsafe response: %w", ErrTransient)
var errMalformedProviderLink = fmt.Errorf("debrid: provider returned a malformed URL: %w", ErrTransient)

type providerResponseCredentialKey struct{}

// Match the configured credential in a provider response, including URL
// escapes. Treat short credentials as whole values or URL components.
func providerCredentialEcho(key, value string) bool {
	if key == "" || value == "" {
		return false
	}
	contains := func(s string) bool {
		if len(key) >= 4 {
			return strings.Contains(s, key)
		}
		return s == key || slices.Contains(strings.FieldsFunc(s, func(r rune) bool {
			return strings.ContainsRune("/&=?@:#", r)
		}), key)
	}
	if contains(value) {
		return true
	}
	if strings.Contains(value, "%") {
		if decoded := decodeValidPercentEscapes(value); contains(decoded) ||
			decoded != value && strings.Contains(decoded, "%") && contains(decodeValidPercentEscapes(decoded)) {
			return true
		}
	}
	if strings.Contains(value, "+") {
		if decoded := decodeValidPercentEscapes(strings.ReplaceAll(value, "+", " ")); contains(decoded) {
			return true
		}
	}
	return false
}

// Decode each valid escape for redaction even when another part of the
// response has an invalid escape. URL admission still rejects malformed URLs.
func decodeValidPercentEscapes(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				out.WriteByte(byte(b))
				i += 2
				continue
			}
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

func guardProviderURL(key, raw string, absolute bool) error {
	if raw == "" {
		return nil
	}
	if providerCredentialEcho(key, raw) {
		return errProviderCredentialEcho
	}
	// url.Parse checks escapes in the path but leaves query escapes alone.
	if strings.Contains(raw, "%") {
		if _, err := url.PathUnescape(raw); err != nil {
			return errMalformedProviderLink
		}
	}
	u, err := url.Parse(raw)
	if err != nil || absolute && (u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http") {
		return errMalformedProviderLink
	}
	return nil
}

func guardProviderFiles(key string, files []File) error {
	for _, f := range files {
		if providerCredentialEcho(key, f.ID) || providerCredentialEcho(key, f.Path) ||
			providerCredentialEcho(key, f.MIMEType) {
			return errProviderCredentialEcho
		}
		if err := guardProviderURL(key, f.Link, false); err != nil {
			return err
		}
	}
	return nil
}

func readProviderAccount(ctx context.Context, p Provider, key string) (Account, error) {
	a, err := p.Account(ctx)
	scrubProviderError(ctx, &err, key)
	if providerCredentialEcho(key, a.User) {
		// A redacted ID must never be used to match accounts across keys.
		if err == nil {
			err = errProviderCredentialEcho
		}
		return Account{}, err
	}
	a.Warning = cleanProviderDiagnostic(ctx, a.Warning, key)
	return a, err
}

// logProviderResponse records a failed provider response only when a playback
// acquisition supplies release context. Never log a request or raw body.
func logProviderResponse(ctx context.Context, key string, status int, code, msg string) {
	d, ok := ctx.Value(diagnosticKey{}).(providerDiagnostic)
	if !ok {
		return
	}
	clean := func(s string) string { return cleanProviderDiagnostic(ctx, s, key) }
	if code == "" {
		code = fmt.Sprintf("HTTP %d", status)
	}
	if msg == "" {
		msg = code
	}
	d.log.Warn("debrid provider rejected request", "provider", clean(d.provider), "code", clean(code), "message", clean(msg), "release", clean(d.release), "infohash", clean(d.hash))
}

// A rate-limited response is returned by call before provider decoding so its
// Retry-After survives. Extract its diagnostic fields without logging the body.
func logProviderHTTPError(ctx context.Context, key string, status int, body []byte) {
	var v struct {
		ErrorCode   json.Number     `json:"error_code"`
		Error       json.RawMessage `json:"error"`
		Message     string          `json:"message"`
		Detail      string          `json:"detail"`
		Description string          `json:"error_description"`
	}
	_ = json.Unmarshal(body, &v)
	code, msg := v.ErrorCode.String(), v.Detail
	if msg == "" {
		msg = v.Message
	}
	if msg == "" {
		msg = v.Description
	}
	var simple string
	if json.Unmarshal(v.Error, &simple) == nil {
		if code == "" {
			code = simple
		} else if msg == "" {
			msg = simple
		}
	} else {
		var nested struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(v.Error, &nested)
		if code == "" {
			code = nested.Code
		}
		if msg == "" {
			msg = nested.Message
		}
	}
	logProviderResponse(ctx, key, status, code, msg)
}

// lastCheck is every provider mutation's last check, where the request
// leaves: after pacing and the claim writes, before every attempt. An add
// (or a Debridge stream, which provisions) passes the dispatch guard and
// queues its claim row; a selection passes Keep's selection boundary; a
// delete the removal rule allowed is checked a last time. A Play's request
// meets only the checks it met before (no Keep ticket: no Keep check).
func lastCheck(ctx context.Context, r apiRequest, class string) error {
	if t := keepTicketOf(ctx); t != nil && (class == "add" || class == "select" || r.path == "/v1/streams") {
		if err := t.admittedHere(ctx); err != nil {
			return t.deny(err)
		}
		if r.pace != nil && r.pace != t.pacer {
			// The request is paced by another account than the admitted add's.
			return t.deny(errKeepOtherOp)
		}
	}
	if class == "add" || r.path == "/v1/streams" {
		if err := guardDispatch(ctx); err != nil {
			return err
		}
		if r.dispatched != nil {
			*r.dispatched = true
		}
		claimSend(ctx) // queues the add's claim row right before it leaves; never waits
	}
	if class == "select" {
		if err := guardSelect(ctx, r); err != nil {
			return err
		}
		if r.dispatched != nil {
			*r.dispatched = true
		}
	}
	return guardRemove(ctx)
}

// call performs an API request and returns the status and body. Errors
// never include the request URL: several providers take the key as a
// query parameter.
func call(ctx context.Context, hc *http.Client, base string, r apiRequest, auth func(*http.Request)) (status int, _ []byte, callErr error) {
	// Cached-only adds still create account entries. File selection can
	// start a waiting Real-Debrid download, and Debridge provisions its
	// upstream stream through the same endpoint used for link refreshes.
	class := endpointClass(r)
	if (class == "add" || class == "select" || r.path == "/v1/streams") && !addAllowed(ctx, lane.SiteCallAdd, addClass(r.path)) {
		return 0, nil, errBackgroundUndecided
	}
	if d, ok := ctx.Value(diagnosticKey{}).(providerDiagnostic); ok && d.log != nil && d.log.Enabled(ctx, slog.LevelDebug) {
		start := time.Now()
		// Log only the endpoint class, which excludes provider URL and credentials.
		defer func() {
			d.log.DebugContext(ctx, "debrid API call", "provider", d.provider, "release", d.release,
				"step", class, "status", status,
				"took", time.Since(start), "ok", callErr == nil)
		}()
	}
	if err := core.SpendBackground(ctx, "debrid", base, 1); err != nil {
		return 0, nil, err
	}
	u := base + r.path
	if len(r.query) > 0 {
		u += "?" + r.query.Encode()
	}
	var body io.Reader
	ctype := r.ctype
	switch {
	case r.form != nil:
		body = strings.NewReader(r.form.Encode())
		ctype = "application/x-www-form-urlencoded"
	case r.body != nil:
		body = r.body
	}
	ctx = safefetch.WithTrustedOriginFor(ctx, base, u)
	req, err := http.NewRequestWithContext(ctx, r.method, u, body)
	if err != nil {
		return 0, nil, errors.New("debrid: invalid request")
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	if auth != nil {
		auth(req)
	}
	mutation := req.Method != http.MethodGet && req.Method != http.MethodHead
	// A Keep mutation leaves once, paced or not: the transport may not
	// replay it on its own.
	once := r.paced || mutation && keepSent(ctx)
	if once && mutation {
		req.GetBody = nil
	}
	pace := r.pace
	if pace != nil {
		if err := pace.cooldown(); err != nil {
			return 0, nil, err
		}
		if pace.separateKeepReads() {
			release, err := pace.enterRead(ctx, r.path)
			if err != nil {
				return 0, nil, err
			}
			defer release()
		}
		pace.noteAttempt(ctx, class, r.retry)
	}
	if pace != nil || once && mutation || r.wroteRequest != nil {
		replayCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		var connectionSeen atomic.Bool
		trace := &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) {
				if !connectionSeen.Swap(true) {
					return
				}
				// net/http can internally replay on a reused connection.
				// Mutations must return control to the provider adapter.
				if once && mutation {
					cancel(fmt.Errorf("%w: API mutation replay interrupted", ErrTransport))
					return
				}
				if pace == nil {
					return
				}
				if r.paced {
					_, release, err := pace.reserve(replayCtx, false)
					if err != nil {
						cancel(err)
						return
					}
					release()
				}
				if pace.separateKeepReads() && core.KeepWork(ctx) {
					pace.mu.Lock()
					err := pace.reserveRead(replayCtx, r.path, true)
					pace.mu.Unlock()
					if err != nil {
						cancel(err)
						return
					}
				}
				pace.noteAttempt(ctx, class, true)
			},
		}
		if r.wroteRequest != nil {
			trace.WroteRequest = func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					r.wroteRequest()
				}
			}
		}
		req = req.WithContext(httptrace.WithClientTrace(replayCtx, trace))
	}
	// Provider API endpoints are fixed. Redirects would bypass pacing and
	// could forward authentication to an unintended endpoint.
	claimed := class == "add" || r.path == "/v1/streams"
	if err := lastCheck(ctx, r, class); err != nil {
		return 0, nil, err
	}
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resource := "debrid"
	if class == "add" || r.path == "/v1/streams" {
		resource = "account_add"
	}
	core.RecordBackgroundSpend(ctx, resource, req.URL.Hostname(), 1)
	resp, err := client.Do(req)
	if err != nil {
		if cause := context.Cause(req.Context()); cause != nil && ctx.Err() == nil {
			return 0, nil, cause
		}
		return 0, nil, fmt.Errorf("%w: %w", ErrTransport, sanitize(err))
	}
	defer resp.Body.Close()
	if claimed {
		if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil && o.sent {
			o.addStatus = resp.StatusCode
		}
		date, _ := http.ParseTime(resp.Header.Get("Date"))
		claimFrom(ctx).answer(resp.StatusCode, date)
	}
	delay := retryAfter(resp.Header.Get("Retry-After"))
	if pace != nil && pace.separateKeepReads() && core.KeepWork(ctx) {
		delay, _ = retryafter.Parse(resp.Header.Get("Retry-After"), pace.clock(), 0)
	}
	if r.retryDelay != nil {
		*r.retryDelay = delay
	}
	if resp.StatusCode == http.StatusTooManyRequests && r.classify429 != nil {
		if body, err := io.ReadAll(io.LimitReader(resp.Body, 4096)); err == nil {
			if quota := r.classify429(body); quota != nil {
				return resp.StatusCode, nil, quota
			}
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable && delay > 0 &&
		(pace == nil || pace.kind != config.DebridDebridge) {
		limited := &rateLimitError{retryAfter: delay}
		if pace != nil {
			pace.noteLimit(true)
			if !r.paced {
				until := pace.pauseRead(ctx, delay)
				if core.IndexerPurpose(ctx) != core.IndexerPurposeTest {
					return resp.StatusCode, nil, fmt.Errorf("%w: %w", pace.throttleErrorAt(until), limited)
				}
			}
		}
		return resp.StatusCode, nil, limited
	}
	if r.reply != nil {
		*r.reply = apiReply{status: resp.StatusCode, header: resp.Header}
	}
	limit := int64(32 << 20)
	if r.maxResponseBytes > 0 {
		limit = r.maxResponseBytes + 1
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%w: %w", ErrTransport, sanitize(err))
	}
	if r.maxResponseBytes > 0 && int64(len(data)) > r.maxResponseBytes {
		return resp.StatusCode, nil, errAPIResponseTooLarge
	}
	if r.reply != nil {
		r.reply.size, r.reply.body = int64(len(data)), data
	}
	return resp.StatusCode, data, nil
}

// sanitize strips the URL from transport errors.
func sanitize(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return fmt.Errorf("debrid: request timed out: %w", context.DeadlineExceeded)
		}
		return fmt.Errorf("debrid: request failed: %w", ue.Err)
	}
	return err
}

// retryAfter respects the upstream deadline within the account cooldown cap.
func retryAfter(v string) time.Duration {
	d, _ := retryafter.Parse(v, time.Now(), maxAccountPause)
	return d
}

// statusError maps an unexpected HTTP status to a classified error.
func statusError(kind string, status int, msg string) error {
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%s: %s: %w", kind, msg, ErrAuth)
	case status == http.StatusNotFound || status == http.StatusGone:
		return fmt.Errorf("%s: %s: %w", kind, msg, ErrGone)
	case status == http.StatusUnavailableForLegalReasons:
		return fmt.Errorf("%s: %w", kind, ErrBlocked)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("%s: %s: %w", kind, msg, ErrRateLimited)
	}
	return fmt.Errorf("%s: HTTP %d: %s: %w", kind, status, msg, ErrTransport)
}

func decodeJSON(kind string, data []byte, out any) error {
	if err := json.Unmarshal(bytes.TrimSpace(data), out); err != nil {
		return fmt.Errorf("%s: unexpected response", kind)
	}
	return nil
}

// sleep waits d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// listCache remembers a provider's torrent list (hash -> id) briefly so
// reuse lookups cost at most one list call per minute.
type listCache struct {
	mu             sync.Mutex
	at             time.Time
	nextBackground time.Time
	byHash         map[string]string
	flight         *listFlight
	// heldAt and held describe the last account listing: when it was asked
	// for and every hash it held, in any state (see showedHeld).
	heldAt time.Time
	held   map[string]struct{}
}

const listTTL = time.Minute

// known returns a fresh local listing without waiting behind an account refresh.
func (c *listCache) known(now time.Time, hash string) string {
	if hash == "" {
		return ""
	}
	if !c.mu.TryLock() {
		return ""
	}
	defer c.mu.Unlock()
	if now.Sub(c.at) > listTTL {
		return ""
	}
	return c.byHash[strings.ToLower(hash)]
}

// listFlight publishes one shared refresh without holding mu during I/O.
type listFlight struct {
	cancelKeep context.CancelFunc
	done       chan struct{}
	background bool
	err        error
	items      map[string]string
	added      map[string]string
	removed    map[string]struct{}
}

// shared starts a bounded refresh or joins the one already running. Detached
// refreshes retain admission policy but outlive a speculative caller's cancel,
// so foreground duplicate recovery can use the same account listing.
func (c *listCache) shared(ctx context.Context, now time.Time, load func(context.Context) (map[string]string, error)) *listFlight {
	if active := c.flight; active != nil {
		if active.cancelKeep == nil || yieldsToPlay(ctx) {
			return active
		}
		// Foreground work starts its own read. The old result must never
		// replace a newer listing, even if the transport ignores cancellation.
		active.cancelKeep()
	}
	f := &listFlight{done: make(chan struct{}), background: yieldsToPlay(ctx)}
	c.flight = f
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerOpTimeout)
	if f.background && (core.KeepAdd(ctx) || core.KeptBackground(ctx)) {
		f.cancelKeep = cancel
	}
	go func() {
		defer cancel()
		m, err := load(ctx)
		c.mu.Lock()
		if c.flight != f {
			f.err = core.ErrBudgetExhausted
			c.mu.Unlock()
			close(f.done)
			return
		}
		defer c.mu.Unlock()
		if err == nil {
			if m == nil {
				m = map[string]string{}
			}
			for h, id := range m {
				if _, gone := f.removed[id]; gone {
					delete(m, h)
				}
			}
			for h, id := range f.added {
				m[h] = id
			}
			c.byHash, c.at = m, now
		} else {
			var limited *rateLimitError
			var wait time.Duration
			switch {
			case errors.As(err, &limited):
				wait = max(limited.retryAfter, listTTL)
			case errors.Is(err, ErrRateLimited), errors.Is(err, core.ErrDebridThrottled):
				wait = listTTL
			case errors.Is(err, ErrAuth):
				wait = authBackoff
			}
			if wait > 0 {
				if next := now.Add(wait); next.After(c.nextBackground) {
					c.nextBackground = next
				}
			}
		}
		f.items, f.err = m, err
		c.flight = nil
		close(f.done)
	}()
	return f
}

// warmForPlay starts the normal account lookup while the indexers search.
func (c *listCache) warmForPlay(ctx context.Context, e *entry, now time.Time, load func(context.Context) (map[string]string, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.flight != nil || (c.byHash != nil && now.Sub(c.at) <= listTTL) ||
		now.Before(c.nextBackground) || !e.sem.tryAcquire(0) {
		return
	}
	c.shared(ctx, now, func(ctx context.Context) (map[string]string, error) {
		defer e.release()
		return load(ctx)
	})
}

// background returns only fresh local state; a cold snapshot is fetched once
// alongside the caller at low priority. Holding mu never entails waiting on network I/O.
func (c *listCache) background(ctx context.Context, now time.Time, hash string, load func(context.Context) (map[string]string, error)) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byHash != nil && now.Sub(c.at) <= listTTL {
		if hash == "" {
			return ""
		}
		return c.byHash[strings.ToLower(hash)]
	}
	if c.flight == nil && !now.Before(c.nextBackground) {
		c.nextBackground = now.Add(listTTL)
		warmCtx, _ := core.WithSpeculative(ctx)
		c.shared(warmCtx, now, load)
	}
	return ""
}

// reuse waits only for an already-running refresh, and returns a positive
// fresh hint. A negative snapshot never substitutes for duplicate recovery.
func (c *listCache) reuse(ctx context.Context, now time.Time, hash string) (string, error) {
	if hash == "" {
		return "", nil
	}
	c.mu.Lock()
	f := c.flight
	if f != nil && f.cancelKeep != nil && !yieldsToPlay(ctx) {
		f = nil
	}
	c.mu.Unlock()
	if f != nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-f.done:
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byHash != nil && now.Sub(c.at) <= listTTL {
		return c.byHash[strings.ToLower(hash)], nil
	}
	return "", nil
}

func (c *listCache) find(ctx context.Context, now time.Time, hash string, load func(context.Context) (map[string]string, error)) (string, error) {
	if hash == "" {
		return "", nil
	}
	key := strings.ToLower(hash)
	for attempt := 0; attempt < 2; attempt++ {
		c.mu.Lock()
		if c.byHash != nil && now.Sub(c.at) <= listTTL {
			id := c.byHash[key]
			c.mu.Unlock()
			return id, nil
		}
		f := c.shared(ctx, now, load)
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-f.done:
		}
		if f.err != nil {
			// A foreground lookup that joined a low-priority background warm
			// retries once at its own priority when that warm yields or fails.
			if attempt == 0 && f.background && !yieldsToPlay(ctx) {
				continue
			}
			return "", f.err
		}
		c.mu.Lock()
		id := f.items[key]
		c.mu.Unlock()
		return id, nil
	}
	return "", nil
}

// remember records an id the provider just returned.
func (c *listCache) remember(hash, id string) {
	if hash == "" || id == "" {
		return
	}
	key := strings.ToLower(hash)
	c.mu.Lock()
	if c.byHash != nil {
		c.byHash[key] = id
	}
	if c.held != nil {
		c.held[key] = struct{}{}
	}
	if c.flight != nil {
		if c.flight.added == nil {
			c.flight.added = map[string]string{}
		}
		c.flight.added[key] = id
		delete(c.flight.removed, id)
	}
	c.mu.Unlock()
}

// forget drops a removed torrent.
func (c *listCache) forget(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	for h, v := range c.byHash {
		if v == id {
			delete(c.byHash, h)
		}
	}
	if c.flight != nil {
		if c.flight.removed == nil {
			c.flight.removed = map[string]struct{}{}
		}
		c.flight.removed[id] = struct{}{}
		for h, v := range c.flight.added {
			if v == id {
				delete(c.flight.added, h)
			}
		}
	}
	c.mu.Unlock()
}

// recentLinks holds the direct URL a provider listed while acquiring a
// torrent, so the Link call that immediately follows needs no second
// listing. Providers whose listed URL is already the direct link (and that
// document no expiry for it) must not trust a stored URL later: a removed
// torrent would hand out a dead link on every refresh. An entry is used
// once, within recentLinkTTL.
type recentLinks struct {
	mu sync.Mutex
	m  map[string]recentLink
}

type recentLink struct {
	link DirectLink
	at   time.Time
}

const recentLinkTTL = time.Minute

func (r *recentLinks) put(torrentID, fileID, u string, now time.Time) {
	r.putLink(torrentID, fileID, DirectLink{URL: u}, now)
}

func (r *recentLinks) putLink(torrentID, fileID string, link DirectLink, now time.Time) {
	if link.URL == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]recentLink{}
	}
	for k, v := range r.m {
		if now.Sub(v.at) > recentLinkTTL {
			delete(r.m, k)
		}
	}
	r.m[torrentID+"\x00"+fileID] = recentLink{link: link, at: now}
}

func (r *recentLinks) take(torrentID, fileID string, now time.Time) string {
	return r.takeLink(torrentID, fileID, now).URL
}

func (r *recentLinks) takeLink(torrentID, fileID string, now time.Time) DirectLink {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := torrentID + "\x00" + fileID
	v, ok := r.m[k]
	if !ok {
		return DirectLink{}
	}
	delete(r.m, k)
	if now.Sub(v.at) > recentLinkTTL {
		return DirectLink{}
	}
	return v.link
}

func (r *recentLinks) forget(torrentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.m {
		if strings.HasPrefix(k, torrentID+"\x00") {
			delete(r.m, k)
		}
	}
}

// ---------------------------------------------------------------------------
// File selection.

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true, ".ts": true,
	".m2ts": true, ".webm": true, ".wmv": true, ".mpg": true, ".mpeg": true,
}

func isVideo(p string) bool {
	return videoExts[strings.ToLower(path.Ext(p))]
}

// mediaVideo requires a supported extension and an agreeing provider MIME
// type. Providers commonly report generic binary data for valid videos.
func mediaVideo(f File) bool {
	if !isVideo(f.Path) || f.Size <= 0 {
		return false
	}
	if strings.TrimSpace(f.MIMEType) == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(f.MIMEType)
	return err == nil && (strings.HasPrefix(mediaType, "video/") ||
		mediaType == "application/octet-stream" || mediaType == "binary/octet-stream")
}

// isExtra reports samples, trailers and featurettes.
func isExtra(p string) bool {
	info := nzb.Classify(p)
	return info.Sample || info.Extra || info.PossibleExtra
}

// chooseNonVideoFile selects a non-video file (or single-volume wrapper
// archive for downstream extraction) from a torrent file list when a plugin
// release target carries AllowNonVideo with a member selector or media MIME.
func chooseNonVideoFile(files []File, target *core.ReleaseTarget) (File, error) {
	var nonEmpty []File
	var names []string
	for _, f := range files {
		if f.Size <= 0 {
			continue
		}
		nonEmpty = append(nonEmpty, f)
		names = append(names, f.Path)
	}
	if len(nonEmpty) == 0 {
		return File{}, fmt.Errorf("debrid: no non-empty files (%s): %w", torrentFileSummary(files), errNoUsableNonVideo)
	}

	singleArchive := func() (File, bool) {
		type archiveSetKey struct {
			kind nzb.Kind
			name string
		}
		setCounts := make(map[archiveSetKey]int)
		infos := make([]nzb.FileInfo, len(nonEmpty))
		for i, f := range nonEmpty {
			info := nzb.Classify(path.Base(strings.ReplaceAll(f.Path, "\\", "/")))
			infos[i] = info
			if info.Kind.IsArchive() {
				setCounts[archiveSetKey{kind: info.Kind, name: info.SetName}]++
			}
		}
		best := -1
		for i, f := range nonEmpty {
			info := infos[i]
			if !info.Kind.IsArchive() || info.Kind == nzb.KindSplit {
				continue
			}
			// Debrid serves one file per Acquire; skip multi-volume archive
			// sets that cannot be opened from a single HTTP volume.
			if setCounts[archiveSetKey{kind: info.Kind, name: info.SetName}] != 1 || info.Volume > 0 {
				continue
			}
			if best < 0 || f.Size > nonEmpty[best].Size || (f.Size == nonEmpty[best].Size && f.Path < nonEmpty[best].Path) {
				best = i
			}
		}
		if best >= 0 {
			return nonEmpty[best], true
		}
		return File{}, false
	}

	if want := strings.TrimSpace(target.Member); want != "" {
		if idx, ok, ambig := nzb.MatchPathIndex(names, want); ok {
			return nonEmpty[idx], nil
		} else if ambig {
			return File{}, fmt.Errorf("debrid: member %q matched multiple files: %w", want, core.ErrWrongContent)
		}
		if arc, ok := singleArchive(); ok {
			return arc, nil
		}
		return File{}, fmt.Errorf("debrid: no file or archive matching %q (%s): %w", want, torrentFileSummary(files), errNoUsableNonVideo)
	}

	if target.MemberIndex != nil {
		if arc, ok := singleArchive(); ok {
			return arc, nil
		}
		return File{}, fmt.Errorf("debrid: no archive for memberIndex %d (%s): %w", *target.MemberIndex, torrentFileSummary(files), errNoUsableNonVideo)
	}

	if th := coreTrackToNZB(target.Track); th != nil {
		if idx, ok, ambig := nzb.MatchTrackIndex(names, *th, target.MIME); ok {
			return nonEmpty[idx], nil
		} else if ambig {
			return File{}, fmt.Errorf("debrid: track hint (disc=%d number=%d title=%q) matched multiple files: %w", th.Disc, th.Number, th.Title, core.ErrWrongContent)
		}
		if arc, ok := singleArchive(); ok {
			return arc, nil
		}
		return File{}, fmt.Errorf("debrid: no file or archive matching track hint (disc=%d number=%d title=%q) (%s): %w", th.Disc, th.Number, th.Title, torrentFileSummary(files), errNoUsableNonVideo)
	}

	best := -1
	bestRank := 0
	for i, f := range nonEmpty {
		rank := nzb.NonVideoMatchRank(f.Path, target.MIME)
		if rank == 0 {
			continue
		}
		if rank > bestRank ||
			(rank == bestRank && (best < 0 || f.Size > nonEmpty[best].Size || (f.Size == nonEmpty[best].Size && f.Path < nonEmpty[best].Path))) {
			best = i
			bestRank = rank
		}
	}
	if best >= 0 {
		return nonEmpty[best], nil
	}
	if arc, ok := singleArchive(); ok {
		return arc, nil
	}
	return File{}, fmt.Errorf("debrid: no usable %s file (%s): %w", target.MIME, torrentFileSummary(files), errNoUsableNonVideo)
}

// ChooseFile selects an explicitly named file (including non-video files when
// target.AllowNonVideo is set) or picks the main playable video: the target
// episode or largest video.
func ChooseFile(files []File, target *core.ReleaseTarget) (File, error) {
	return chooseFile(files, target, true)
}

func chooseFile(files []File, target *core.ReleaseTarget, allowUnnumbered bool) (File, error) {
	if target != nil && target.FileSelector != nil {
		paths := make([]string, len(files))
		for i, file := range files {
			if file.Size > 0 {
				paths[i] = file.Path
			}
		}
		if index := target.FileSelector.Best(paths, true); index >= 0 {
			return files[index], nil
		}
		return File{}, fmt.Errorf("debrid: %w: %w", core.ErrNoMatchingReleaseFile, core.ErrWrongContent)
	}
	exactMatch := func(f File) bool {
		return target.MatchesExactFile(f.Path)
	}
	if target != nil && target.AllowNonVideo && (target.FileIndex != nil || target.ExactFile != "") {
		if target.FileIndex != nil {
			i := *target.FileIndex
			if i < 0 || i >= len(files) {
				return File{}, fmt.Errorf("debrid: fileIndex %d outside file list of %d (%s): %w", i, len(files), torrentFileSummary(files), core.ErrWrongContent)
			}
			f := files[i]
			if !exactMatch(f) {
				return File{}, fmt.Errorf("debrid: selected file %q does not match target %q (%s): %w", f.Path, target.ExactFile, torrentFileSummary(files), core.ErrWrongContent)
			}
			if f.Size <= 0 {
				return File{}, fmt.Errorf("debrid: selected file %q is empty: %w", f.Path, core.ErrReleaseRejected)
			}
			return f, nil
		}
		var chosen File
		count := 0
		for _, f := range files {
			if exactMatch(f) {
				chosen = f
				count++
			}
		}
		if count == 0 {
			cleanWant := strings.TrimPrefix(strings.ReplaceAll(target.ExactFile, "\\", "/"), "/")
			if strings.Contains(cleanWant, "/") {
				suffix := "/" + cleanWant
				for _, f := range files {
					cleanName := strings.TrimPrefix(strings.ReplaceAll(f.Path, "\\", "/"), "/")
					if strings.HasSuffix(cleanName, suffix) {
						chosen = f
						count++
					}
				}
			}
		}
		if count != 1 {
			return File{}, fmt.Errorf("debrid: file %q matched %d files (%s): %w", target.ExactFile, count, torrentFileSummary(files), core.ErrWrongContent)
		}
		if chosen.Size <= 0 {
			return File{}, fmt.Errorf("debrid: selected file %q is empty: %w", chosen.Path, core.ErrReleaseRejected)
		}
		return chosen, nil
	}

	if target != nil && target.AllowNonVideo &&
		(target.Member != "" || target.MemberIndex != nil || coreTrackToNZB(target.Track) != nil || nzb.IsNonVideoMIME(target.MIME)) {
		return chooseNonVideoFile(files, target)
	}

	var features []File
	explicitVideo := make([]bool, len(files))
	possible, possibleCount := 0, 0
	for i, f := range files {
		if !mediaVideo(f) {
			continue
		}
		info := nzb.Classify(f.Path)
		if info.Sample || info.Extra {
			continue
		}
		if info.PossibleExtra {
			// An exact file can carry a supplemental word in its name.
			// Keep such files behind features for automatic selection.
			explicitVideo[i] = target != nil && target.ExactFile != ""
			possible, possibleCount = i, possibleCount+1
			continue
		}
		explicitVideo[i] = true
		features = append(features, f)
	}
	if len(features) == 0 && possibleCount == 1 {
		explicitVideo[possible] = true
		features = append(features, files[possible])
	}
	movieMatches := func(f File) bool {
		return len(features) <= 1 || (target != nil && target.OwnerOverride && target.ExactFile != "") || movieFileMatches(f.Path, target)
	}

	if target != nil && (target.FileIndex != nil || target.ExactFile != "") {
		if target.FileIndex != nil {
			i := *target.FileIndex
			if i < 0 || i >= len(files) {
				return File{}, fmt.Errorf("debrid: fileIndex %d outside file list of %d (%s): %w", i, len(files), torrentFileSummary(files), core.ErrWrongContent)
			}
			f := files[i]
			if !explicitVideo[i] {
				return File{}, fmt.Errorf("debrid: selected file %q is not a main video: %w", f.Path, errNoVideo)
			}
			if !exactMatch(f) || !movieMatches(f) || contradictsBroadcastFile(f.Path, target) {
				return File{}, fmt.Errorf("debrid: selected file %q does not match target (%s): %w", f.Path, torrentFileSummary(files), core.ErrWrongContent)
			}
			return f, nil
		}
		var chosen File
		count := 0
		for i, f := range files {
			if !exactMatch(f) {
				continue
			}
			if !explicitVideo[i] {
				return File{}, fmt.Errorf("debrid: selected file %q is not a main video: %w", f.Path, errNoVideo)
			}
			if movieMatches(f) && !contradictsBroadcastFile(f.Path, target) {
				chosen = f
				count++
			}
		}
		if count != 1 {
			return File{}, fmt.Errorf("debrid: file %q matched %d files (%s): %w", target.ExactFile, count, torrentFileSummary(files), core.ErrWrongContent)
		}
		return chosen, nil
	}

	if len(features) == 0 {
		return File{}, fmt.Errorf("%w (%s)", errNoVideo, torrentFileSummary(files))
	}
	if target != nil && target.CrosswalkPack != nil {
		var matches []File
		for _, f := range features {
			if !fileIdentityMatches(f, target) {
				continue
			}
			normPath := strings.ReplaceAll(f.Path, "\\", "/")
			base := path.Base(normPath)
			info := releaseparse.Parse(base)
			if len(info.Seasons) == 0 {
				info.Seasons = releaseparse.FolderSeasons(normPath)
			}
			if releaseparse.CrosswalkPackFileMatches(info, base, target.CrosswalkPack) {
				matches = append(matches, f)
			}
		}
		if len(matches) != 1 {
			return File{}, fmt.Errorf("debrid: different series or episode title (%s): %w", torrentFileSummary(files), core.ErrWrongContent)
		}
		return matches[0], nil
	}

	if target != nil && target.Season == 0 && target.AddonSpecialEpisode > 0 {
		copy := *target
		copy.Episode = target.AddonSpecialEpisode
		target = &copy
	}
	if f, ok := sourceNamedFile(features, target); ok && !releaseparse.IsStereo(releaseparse.StereoName(f.Path)) {
		return f, nil
	}
	var videos []File
	for _, f := range features {
		if target != nil && (!movieMatches(f) || !fileCourMatchesTarget(f.Path, target) || !fileIdentityMatches(f, target)) {
			continue
		}
		videos = append(videos, f)
	}
	if len(videos) == 0 {
		// A mismatch must never permanently blacklist a torrent for another title.
		return File{}, fmt.Errorf("debrid: different series or episode title (%s): %w", torrentFileSummary(files), core.ErrWrongContent)
	}
	stereo := make(map[string]bool, len(videos))
	for _, f := range videos {
		stereo[f.Path] = releaseparse.IsStereo(releaseparse.StereoName(f.Path))
	}
	sort.SliceStable(videos, func(i, j int) bool {
		if stereo[videos[i].Path] != stereo[videos[j].Path] {
			return !stereo[videos[i].Path]
		}
		return videos[i].Size > videos[j].Size
	})
	if target != nil && target.BroadcastDate != "" {
		for _, f := range videos {
			info := releaseparse.Parse(path.Base(strings.ReplaceAll(f.Path, "\\", "/")))
			if match, _ := releaseparse.BroadcastFileMatch(info, target); match {
				return f, nil
			}
		}
	}
	if target == nil || target.Episode <= 0 {
		if target != nil && len(videos) > 1 && len(target.WantedLanguages) > 0 {
			mc := make([]releaseparse.MovieCandidate, len(videos))
			for i, v := range videos {
				mc[i] = releaseparse.MovieCandidate{Path: v.Path, Size: v.Size}
			}
			order := releaseparse.OrderMovieCandidates(mc, target.MovieTitles, target.OriginalLanguage, target.WantedLanguages)
			return videos[order[0]], nil
		}
		return videos[0], nil
	}
	if target.Season == 0 {
		for _, f := range videos {
			var info core.ReleaseInfo
			var base string
			if f.parsed != nil {
				base, info = f.parsed.BaseName, f.parsed.Base
			} else {
				base = path.Base(strings.ReplaceAll(f.Path, "\\", "/"))
				info = releaseparse.Parse(base)
			}
			if releaseparse.EpisodeMatches(info, 0, target.Episode) ||
				(len(info.Seasons) == 0 && len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 && releaseparse.SpecialTitleEvidence(base, target.EpisodeTitle, target.ShowTitles...)) {
				return f, nil
			}
		}
		return File{}, fmt.Errorf("debrid: no verified special S00E%02d: %w", target.Episode, core.ErrWrongContent)
	}
	for _, cand := range targetEpisodeCandidates(target) {
		candCour := target.Cour
		if cand.Season != target.Season || cand.Episode != target.Episode {
			candCour = 0
		}
		sizeGate := episodeSizeGateForSeason(videos, cand.Season, candCour)
		// seasonCounted is a file in the target's cour numbered within the
		// season ("S04.Part.2/S04E17"), used only when no file carries the
		// cour-relative number.
		var seasonCounted *File
		// Pass 1: explicit season + episode match on base name, or on full path
		// when the base name carries no episode number of its own.
		for _, f := range videos {
			if !sizeGate.AcceptFile(f.sized()) {
				continue
			}
			parsed := f.parsedPath()
			baseInfo, fullInfo := parsed.Base, parsed.Full
			// The file's own season, else the one its nearest season
			// folder names: in a range pack "Show.S01-S05/S02/..." the
			// whole path reads as seasons 1 to 5.
			fileSeasons := baseInfo.Seasons
			if len(fileSeasons) == 0 {
				fileSeasons = parsed.FolderSeasons
			}
			fileCour, courRelative := baseInfo.Cour, baseInfo.CourRelative
			if fileCour == 0 {
				fileCour, courRelative = fullInfo.Cour, fullInfo.CourRelative
			}
			if candCour > 0 && target.CourEpisode > 0 && fileCour > 0 {
				seasonOK := len(fileSeasons) == 0 || slices.Contains(fileSeasons, cand.Season)
				if fileCour == candCour && seasonOK &&
					(slices.Contains(baseInfo.Episodes, target.CourEpisode) ||
						releaseparse.EpisodeMatchesAbsolute(baseInfo, target.CourEpisode)) {
					return f, nil
				}
				if seasonCounted == nil && fileCour == candCour && seasonOK && !baseInfo.CourRelative &&
					slices.Contains(baseInfo.Episodes, cand.Episode) {
					seasonCounted = &f
				}
				continue
			}
			if !releaseparse.SeasonNumberingUnderCour(fileCour, courRelative, target.Cour, target.Anime) {
				continue
			}
			// Absolute anime numbers are authoritative file identities. Never let
			// a parent pack's episode range or the single-file fallback override one.
			if len(baseInfo.AbsoluteEpisodes) > 0 {
				if (len(fileSeasons) == 0 || len(fileSeasons) == 1 && fileSeasons[0] == cand.Season) && releaseparse.EpisodeMatchesAbsolute(baseInfo, target.AbsoluteEpisode) {
					return f, nil
				}
				// In an explicitly numbered season folder, a bare file number is
				// local to that season (the folder supplies the missing Sxx).
				if len(fileSeasons) == 1 && fileSeasons[0] == cand.Season && releaseparse.EpisodeMatchesAbsolute(baseInfo, cand.Episode) {
					return f, nil
				}
				continue
			}
			baseInfo.Seasons = fileSeasons
			if len(fileSeasons) > 0 {
				fullInfo.Seasons = fileSeasons
			}
			if releaseparse.EpisodeMatches(baseInfo, cand.Season, cand.Episode) ||
				(len(baseInfo.Episodes) == 0 && (len(videos) == 1 || len(fullInfo.Episodes) == 1) && releaseparse.EpisodeMatches(fullInfo, cand.Season, cand.Episode)) ||
				(cand.Season > 0 && len(baseInfo.Episodes) == 0 && len(baseInfo.AbsoluteEpisodes) == 0 && releaseparse.EpisodeMatchesAirDateString(baseInfo, target.AirDate)) {
				return ownShowFile(f, videos, target, cand, func(o File) bool {
					return stereo[o.Path] == stereo[f.Path] && sizeGate.Accept(o.Path, o.Size)
				}), nil
			}
		}
		if seasonCounted != nil {
			return *seasonCounted, nil
		}
		// Pass 2: classic pack numbering ("Season 2/05 - Title.mkv", "205 - Title.avi",
		// or miniseries "Part 2 - Title.mkv") when no standard SxxExx matched.
		if len(videos) > 1 {
			for _, f := range videos {
				if sizeGate.AcceptFile(f.sized()) && classicPackEpisodeMatches(f.Path, cand.Season, cand.Episode) {
					return f, nil
				}
			}
		}
	}
	// A single-episode torrent whose file name carries no episode number.
	// A file that names a different episode (a partial pack) never stands
	// in for the wanted one.
	if allowUnnumbered && len(videos) == 1 {
		parsed := videos[0].parsedPath()
		baseInfo, info := parsed.Base, parsed.Full
		seasons := baseInfo.Seasons
		if len(seasons) == 0 {
			seasons = parsed.FolderSeasons
		}
		// Nor does one that sits in (or names) another season.
		if len(baseInfo.AbsoluteEpisodes) == 0 && len(baseInfo.Episodes) == 0 && len(info.Episodes) == 0 && targetAllowsSeason(target, seasons) && !namesOtherClassicEpisodeForTarget(videos[0].Path, target) {
			return videos[0], nil
		}
	}
	return File{}, fmt.Errorf("debrid: no file for S%02dE%02d in torrent (%s): %w", target.Season, target.Episode, torrentFileSummary(files), core.ErrWrongContent)
}

// sourceNamedFile accepts a unique basename hint only after the normal identity
// checks. Numbered files still go through the regular selector so the hint
// cannot override episode, absolute, season, or cour numbering.
func sourceNamedFile(files []File, target *core.ReleaseTarget) (File, bool) {
	if target == nil || target.Episode <= 0 || target.FileName == "" {
		return File{}, false
	}
	basename := func(p string) string {
		p = path.Base(strings.ReplaceAll(p, "\\", "/"))
		if isVideo(p) {
			p = strings.TrimSuffix(p, path.Ext(p))
		}
		return p
	}
	var match File
	count := 0
	for _, f := range files {
		if strings.EqualFold(basename(f.Path), basename(target.FileName)) {
			match = f
			count++
		}
	}
	if count != 1 || !fileCourMatchesTarget(match.Path, target) || !fileIdentityMatches(match, target) {
		return File{}, false
	}
	var peers []File
	for _, f := range files {
		if fileCourMatchesTarget(f.Path, target) && fileIdentityMatches(f, target) {
			peers = append(peers, f)
		}
	}
	if !episodeSizeGate(peers, target).Accept(match.Path, match.Size) {
		return File{}, false
	}
	info := releaseparse.Parse(path.Base(strings.ReplaceAll(match.Path, "\\", "/")))
	if matches, dated := releaseparse.BroadcastFileMatch(info, target); dated {
		return match, matches
	}
	if len(info.Seasons) > 0 && !targetAllowsSeason(target, info.Seasons) {
		return File{}, false
	}
	if len(info.Episodes) > 0 || len(info.AbsoluteEpisodes) > 0 || len(info.Seasons) > 0 || namesOtherClassicEpisodeForTarget(match.Path, target) {
		copyTarget := *target
		copyTarget.FileName = "" // avoid applying the hint again
		_, err := ChooseFile([]File{match}, &copyTarget)
		return match, err == nil
	}
	// Even a title-only file must not contradict an explicitly named season
	// folder. A collection folder with several seasons supplies no such proof.
	if folder := releaseparse.FolderSeasons(match.Path); len(folder) == 1 && !targetAllowsSeason(target, folder) {
		return File{}, false
	}
	return match, true
}

// torrentFileSummary bounds diagnostics regardless of the torrent's size.
func torrentFileSummary(files []File) string {
	names := make([]string, 0, min(5, len(files)))
	for _, f := range files[:min(5, len(files))] {
		name := path.Base(strings.ReplaceAll(f.Path, "\\", "/"))
		runes := []rune(name)
		if len(runes) > 160 {
			name = string(runes[:160]) + "…"
		}
		names = append(names, fmt.Sprintf("%q", name))
	}
	return fmt.Sprintf("%d files: %s", len(files), strings.Join(names, ", "))
}

// fileCourMatchesTarget applies to every selection path, including classic
// numbering and the unnamed single-file fallback.
func fileCourMatchesTarget(filePath string, target *core.ReleaseTarget) bool {
	return (File{Path: filePath}).courMatchesTarget(target)
}

func (f File) courMatchesTarget(target *core.ReleaseTarget) bool {
	if target == nil || target.Episode <= 0 {
		return true
	}
	parsed := f.parsedPath()
	base, full := parsed.Base, parsed.Full
	cour, courRelative := base.Cour, base.CourRelative
	if cour == 0 {
		cour, courRelative = full.Cour, full.CourRelative
	}
	if cour == 0 {
		return true
	}
	if cour > 1 && (target.Cour != cour || target.CourEpisode <= 0) &&
		!releaseparse.SeasonNumberingUnderCour(cour, courRelative, target.Cour, target.Anime) ||
		cour == 1 && target.Cour > 1 {
		return false
	}
	folder := parsed.FolderSeasons
	return (len(base.Seasons) == 0 || targetAllowsSeason(target, base.Seasons)) &&
		(len(folder) == 0 || targetAllowsSeason(target, folder))
}

func chosenFileMatchesTarget(filePath string, target *core.ReleaseTarget) bool {
	if target != nil && target.OwnerOverride && target.ExactFile != "" {
		return target.MatchesExactFile(filePath)
	}
	if !fileCourMatchesTarget(filePath, target) {
		return false
	}
	if target == nil || target.Episode <= 0 || filePath == "" {
		return true
	}
	if target.Season != 0 {
		for _, cand := range targetEpisodeCandidates(target) {
			if classicPackEpisodeMatches(filePath, cand.Season, cand.Episode) {
				return true
			}
		}
	}
	_, err := ChooseFile([]File{{Path: filePath, Size: 1}}, target)
	return err == nil
}

var (
	rePartEpisode = regexp.MustCompile(`(?i)\b(?:Part|Pt)\.?\s*(\d{1,2})\b`)
)

func classicPackEpisodeMatches(filePath string, wantSeason, wantEp int) bool {
	return releaseparse.ClassicPackEpisodeMatches(filePath, wantSeason, wantEp)
}

func namesOtherClassicEpisode(filePath string, wantSeason, wantEp int) bool {
	base := path.Base(strings.ReplaceAll(filePath, "\\", "/"))
	if wantSeason == 1 {
		if m := rePartEpisode.FindStringSubmatch(base); m != nil {
			if ep, err := strconv.Atoi(m[1]); err == nil && ep > 0 && ep != wantEp {
				return true
			}
		}
	}
	return false
}

// renewalFile requires exact file identity when either service uses the
// cached file path as its only stable ID. Other services retain their
// compatibility with provider-specific root folders.
func renewalFile(p Payload, kind string) func([]File) (File, error) {
	if !cachedPlaybackOnly(p.Kind) && !cachedPlaybackOnly(kind) {
		return sameFile(p)
	}
	return func(files []File) (File, error) { return exactFile(files, p.Path, p.Size) }
}

func exactFile(files []File, path string, size int64) (File, error) {
	var match File
	n := 0
	for _, f := range files {
		if f.Path == path && f.Size == size {
			match = f
			n++
		}
	}
	if n == 1 {
		return match, nil
	}
	return File{}, errFileMissing
}

// sameFile matches by path and size, with a fallback for providers that
// expose different root folders or filenames for the same torrent.
func sameFile(p Payload) func([]File) (File, error) {
	return func(files []File) (File, error) {
		name := strings.ToLower(p.Name())
		want := strings.ReplaceAll(p.Path, "\\", "/")
		var exact, byName, bySize []File
		for _, f := range files {
			if f.Size != p.Size {
				continue
			}
			pathname := strings.ReplaceAll(f.Path, "\\", "/")
			if pathname == want {
				exact = append(exact, f)
			}
			if strings.ToLower(path.Base(pathname)) == name {
				byName = append(byName, f)
			}
			bySize = append(bySize, f)
		}
		switch {
		case len(exact) == 1:
			return exact[0], nil
		case len(exact) == 0 && len(byName) == 1:
			return byName[0], nil
		case len(bySize) == 1:
			return bySize[0], nil
		}
		return File{}, fmt.Errorf("%s: %w", p.Name(), errFileMissing)
	}
}

func contradictsBroadcastFile(file string, target *core.ReleaseTarget) bool {
	if target == nil || target.BroadcastDate == "" {
		return false
	}
	info := releaseparse.Parse(path.Base(strings.ReplaceAll(file, "\\", "/")))
	match, dated := releaseparse.BroadcastFileMatch(info, target)
	return dated && !match
}

func fileIdentityMatches(f File, target *core.ReleaseTarget) bool {
	if target == nil {
		return true
	}
	if target.OwnerOverride && target.ExactFile != "" {
		// The owner bound this exact path to the catalogue item. A release
		// folder year commonly names the season ("Show (2010) S3 ..."), so
		// the series-year and episode-title guards would reject a correct
		// mapping; the exact path is the identity here.
		return true
	}
	if len(target.MovieTitles) > 0 {
		return true // movie identity is arbitrated only with the complete multi-file list
	}
	idMatch, idConflict := releaseparse.CompareTitleIDs(target.ReportedIDs, target.ExpectedIDs)
	if idConflict {
		return false
	}
	if target.CrosswalkPack == nil && target.Season == 0 && target.Episode > 0 {
		if !releaseparse.SpecialMatches(f.Path, target.EpisodeTitle, target.SpecialTitles, target.ShowTitles) {
			return false
		}
	}
	parsed := f.parsedPath()
	base, baseInfo, year := parsed.BaseName, parsed.Base, releaseparse.EpisodeSeriesYear(parsed.FullName, parsed.Full.Year)
	if target.BroadcastDate != "" {
		if matches, dated := releaseparse.BroadcastFileMatch(baseInfo, target); dated {
			return matches && releaseparse.SeriesYearMatches(year, target.ShowYear)
		}
	}
	return releaseparse.SeriesYearMatches(year, target.ShowYear) && (target.Season == 0 || year != 0 || idMatch || releaseparse.EpisodeTitleMatches(base, target.EpisodeTitle))
}

func targetEpisodeCandidates(target *core.ReleaseTarget) []core.EpisodeNumber {
	if target == nil || target.Episode <= 0 {
		return nil
	}
	var out []core.EpisodeNumber
	add := func(s, e int) {
		if s <= 0 || e <= 0 {
			return
		}
		n := core.EpisodeNumber{Season: s, Episode: e}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	add(target.Season, target.Episode)
	for _, a := range target.Aliases {
		add(a.Season, a.Episode)
	}
	if target.PackID == "" {
		add(target.CanonicalSeason, target.CanonicalEpisode)
	}
	return out
}

func targetAllowsSeason(target *core.ReleaseTarget, seasons []int) bool {
	if target == nil || len(seasons) == 0 {
		return true
	}
	for _, cand := range targetEpisodeCandidates(target) {
		if slices.Contains(seasons, cand.Season) {
			return true
		}
	}
	return false
}

func namesOtherClassicEpisodeForTarget(filePath string, target *core.ReleaseTarget) bool {
	if target == nil {
		return false
	}
	cands := targetEpisodeCandidates(target)
	if len(cands) == 0 {
		return namesOtherClassicEpisode(filePath, target.Season, target.Episode)
	}
	other := false
	for _, cand := range cands {
		if namesOtherClassicEpisode(filePath, cand.Season, cand.Episode) {
			other = true
		} else if cand.Season == 1 {
			return false
		}
	}
	return other
}

func episodeSizeGate(videos []File, target *core.ReleaseTarget) releaseparse.PackEpisodeSizeGate {
	if target == nil || target.Season <= 0 || target.Episode <= 0 {
		return releaseparse.PackEpisodeSizeGate{}
	}
	return episodeSizeGateForSeason(videos, target.Season, target.Cour)
}

func episodeSizeGateForSeason(videos []File, season, cour int) releaseparse.PackEpisodeSizeGate {
	if season <= 0 {
		return releaseparse.PackEpisodeSizeGate{}
	}
	sized := make([]releaseparse.PackSizedFile, len(videos))
	for i, f := range videos {
		sized[i] = f.sized()
	}
	return releaseparse.NewPackEpisodeSizeGate(sized, season, cour)
}

func movieFileMatches(name string, target *core.ReleaseTarget) bool {
	return target == nil || len(target.MovieTitles) == 0 || releaseparse.MovieFileMatches(name, target.MovieTitles, target.MovieYear)
}
