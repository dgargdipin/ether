package sessions

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	defaultDirectPlayGrantTTL   = 15 * time.Minute
	defaultDirectPlayRenewalTTL = 24 * time.Hour
	directPlayReplayWindow      = 5 * time.Minute
	directPlayProbeTimeout      = 12 * time.Second
	directPlayMaxRedirects      = 5
	directPlayBindingRetention  = 30 * 24 * time.Hour
)

func init() {
	store.Register("sessions_direct_play_bindings", 1, `CREATE TABLE sessions_direct_play_bindings (
		edition_id TEXT NOT NULL,
		representation_id TEXT NOT NULL,
		item_id BIGINT NOT NULL,
		item_wire TEXT NOT NULL,
		selection TEXT NOT NULL,
		release_id TEXT NOT NULL,
		edition_record TEXT NOT NULL,
		representation_record TEXT NOT NULL,
		byte_length BIGINT NOT NULL,
		content_encoding TEXT NOT NULL,
		strong_etag TEXT NOT NULL,
		expires_at BIGINT NOT NULL,
		PRIMARY KEY(edition_id, representation_id)
	); CREATE INDEX sessions_direct_play_bindings_expiry ON sessions_direct_play_bindings(expires_at);`)
}

type directPlayScope struct {
	ViewerID int64
	DeviceID string
	Protocol frontend.Protocol
}

type directPlayBindingRecord struct {
	Item                 core.RatingKey
	ItemID               string
	Selection            string
	ReleaseID            string
	Release              *core.Release
	EditionRecord        string
	RepresentationRecord string
	EditionID            string
	RepresentationID     string
	ByteLength           int64
	ContentEncoding      string
	StrongETag           string
	expiresAt            time.Time
}

type directPlayGrantRecord struct {
	GrantID           string
	RenewalHandle     string
	Binding           *directPlayBindingRecord
	Scope             directPlayScope
	Selection         string
	MediaURL          string
	ExpiresAt         time.Time
	RenewalExpiresAt  time.Time
	ServerTime        time.Time
	Response          frontend.DirectPlayGrant
	Revoked           bool
	SupersededBy      string
	ReplayKey         string
	ReplayUntil       time.Time
	SuccessorResponse *frontend.DirectPlayGrant
}

func directPlayErr(reason string) error {
	return frontend.NewDirectPlayError(reason)
}

func asDirectPlayError(err error) bool {
	var target *frontend.DirectPlayError
	return errors.As(err, &target)
}

func (b *Broker) directPlayNow() time.Time {
	if b != nil && b.deps.Now != nil {
		return b.deps.Now()
	}
	return time.Now()
}

func (b *Broker) directPlayGrantTTL() time.Duration {
	if b != nil && b.deps.DirectPlayGrantTTL > 0 {
		return b.deps.DirectPlayGrantTTL
	}
	return defaultDirectPlayGrantTTL
}

func (b *Broker) directPlayRenewalTTL() time.Duration {
	if b != nil && b.deps.DirectPlayRenewalTTL > 0 {
		return b.deps.DirectPlayRenewalTTL
	}
	return defaultDirectPlayRenewalTTL
}

func (b *Broker) directPlayOriginValidator() func(context.Context, string) error {
	if b != nil && b.deps.DirectPlayOriginValidator != nil {
		return b.deps.DirectPlayOriginValidator
	}
	return func(ctx context.Context, raw string) error {
		return (&safefetch.Guard{}).ValidatePublicURL(ctx, raw)
	}
}

func (b *Broker) directPlayHTTPClient() *http.Client {
	var base *http.Client
	if b != nil && b.deps.DirectPlayHTTPClient != nil {
		c := *b.deps.DirectPlayHTTPClient
		base = &c
	} else {
		base = (&safefetch.Guard{}).Client(&http.Client{Timeout: directPlayProbeTimeout})
	}
	if base.Timeout <= 0 {
		base.Timeout = directPlayProbeTimeout
	}
	validator := b.directPlayOriginValidator()
	inner := base.CheckRedirect
	base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= directPlayMaxRedirects {
			return &directPlayTrustedOriginError{err: errors.New("too many redirects")}
		}
		if err := validateDirectPlayURL(req.Context(), req.URL, validator); err != nil {
			return err
		}
		if inner != nil {
			return inner(req, via)
		}
		return nil
	}
	return base
}

type directPlayTrustedOriginError struct{ err error }

func (e *directPlayTrustedOriginError) Error() string { return "direct play: untrusted origin" }
func (e *directPlayTrustedOriginError) Unwrap() error { return e.err }

func validateDirectPlayURL(ctx context.Context, u *url.URL, validator func(context.Context, string) error) error {
	if u == nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return &directPlayTrustedOriginError{err: errors.New("not a plain https URL")}
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return &directPlayTrustedOriginError{err: errors.New("invalid port")}
		}
	}
	if validator != nil {
		if err := validator(ctx, u.String()); err != nil {
			return &directPlayTrustedOriginError{err: err}
		}
	}
	return nil
}

func (b *Broker) directPlayKeyBytes() []byte {
	b.directPlayMu.Lock()
	defer b.directPlayMu.Unlock()
	if len(b.directPlayKey) == 0 {
		if len(b.deps.DirectPlayKey) >= 16 {
			b.directPlayKey = append([]byte(nil), b.deps.DirectPlayKey...)
		} else {
			b.directPlayKey = make([]byte, 32)
			if _, err := rand.Read(b.directPlayKey); err != nil {
				// rand.Read on supported platforms never fails; a zero key
				// still stays process-local and opaque.
				copy(b.directPlayKey, []byte("ether-direct-play-fallback-key"))
			}
		}
	}
	return b.directPlayKey
}

func (b *Broker) directPlayOpaqueID(prefix, domain, record string) string {
	key := b.directPlayKeyBytes()
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(domain))
	mac.Write([]byte{0})
	mac.Write([]byte(record))
	return prefix + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:18])
}

func directPlayRandom(prefix string, n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf)
}

func (b *Broker) directPlayBindingKey(editionID, representationID string) string {
	return editionID + "\x00" + representationID
}

func encodeDirectPlayRecordForDB(raw string) string {
	if strings.IndexByte(raw, 0) < 0 && !strings.HasPrefix(raw, "b64:") {
		return raw
	}
	return "b64:" + base64.RawStdEncoding.EncodeToString([]byte(raw))
}

func decodeDirectPlayRecordFromDB(stored string) string {
	if !strings.HasPrefix(stored, "b64:") {
		return stored
	}
	decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, "b64:"))
	if err != nil {
		return stored
	}
	return string(decoded)
}

func directPlayRecordMatches(stored, actual string) bool {
	if stored == actual {
		return true
	}
	// Legacy rows persisted before b64 encoding had NUL (\x00) separators
	// stripped by store/text_values.go on TEXT write. Callers always also
	// verify the HMAC-SHA256 edition_id / representation_id over `actual`.
	return strings.IndexByte(stored, 0) < 0 && strings.ReplaceAll(actual, "\x00", "") == stored
}

func (b *Broker) storeDirectPlayBinding(ctx context.Context, rec *directPlayBindingRecord) error {
	if rec == nil {
		return directPlayErr(frontend.DirectPlayReasonImmutableBinding)
	}
	b.directPlayMu.Lock()
	if b.directPlayBindings == nil {
		b.directPlayBindings = map[string]*directPlayBindingRecord{}
	}
	b.directPlayBindings[b.directPlayBindingKey(rec.EditionID, rec.RepresentationID)] = rec
	b.directPlayMu.Unlock()
	if b.deps.DB == nil {
		return nil
	}
	_, err := b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_direct_play_bindings(edition_id,representation_id,item_id,item_wire,selection,release_id,edition_record,representation_record,byte_length,content_encoding,strong_etag,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(edition_id,representation_id) DO UPDATE SET item_id=excluded.item_id,item_wire=excluded.item_wire,selection=excluded.selection,release_id=excluded.release_id,edition_record=excluded.edition_record,representation_record=excluded.representation_record,byte_length=excluded.byte_length,content_encoding=excluded.content_encoding,strong_etag=excluded.strong_etag,expires_at=excluded.expires_at`,
		rec.EditionID, rec.RepresentationID, int64(rec.Item), rec.ItemID, rec.Selection, rec.ReleaseID,
		encodeDirectPlayRecordForDB(rec.EditionRecord), encodeDirectPlayRecordForDB(rec.RepresentationRecord),
		rec.ByteLength, rec.ContentEncoding, rec.StrongETag,
		rec.expiresAt.UnixMilli())
	if err != nil && b.deps.Logger != nil {
		b.deps.Logger.Warn("direct-play binding persist failed", "err", err)
	}
	return nil
}

func (b *Broker) loadDirectPlayBinding(ctx context.Context, editionID, representationID string) (*directPlayBindingRecord, error) {
	key := b.directPlayBindingKey(editionID, representationID)
	b.directPlayMu.Lock()
	if rec := b.directPlayBindings[key]; rec != nil {
		b.directPlayMu.Unlock()
		return rec, nil
	}
	b.directPlayMu.Unlock()
	if b.deps.DB == nil {
		return nil, nil
	}
	var rec directPlayBindingRecord
	var item, expires int64
	err := b.deps.DB.QueryRowContext(ctx, `SELECT item_id,item_wire,selection,release_id,edition_record,representation_record,byte_length,content_encoding,strong_etag,expires_at FROM sessions_direct_play_bindings WHERE edition_id=? AND representation_id=? AND expires_at>?`,
		editionID, representationID, b.directPlayNow().UnixMilli()).Scan(
		&item, &rec.ItemID, &rec.Selection, &rec.ReleaseID, &rec.EditionRecord, &rec.RepresentationRecord,
		&rec.ByteLength, &rec.ContentEncoding, &rec.StrongETag, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Item = core.RatingKey(item)
	rec.EditionRecord = decodeDirectPlayRecordFromDB(rec.EditionRecord)
	rec.RepresentationRecord = decodeDirectPlayRecordFromDB(rec.RepresentationRecord)
	rec.EditionID, rec.RepresentationID = editionID, representationID
	rec.expiresAt = time.UnixMilli(expires)
	b.directPlayMu.Lock()
	if b.directPlayBindings == nil {
		b.directPlayBindings = map[string]*directPlayBindingRecord{}
	}
	b.directPlayBindings[key] = &rec
	b.directPlayMu.Unlock()
	return &rec, nil
}

func (b *Broker) loadDirectPlayEdition(ctx context.Context, editionID string) ([]*directPlayBindingRecord, error) {
	var out []*directPlayBindingRecord
	now := b.directPlayNow()
	b.directPlayMu.Lock()
	for _, rec := range b.directPlayBindings {
		if rec != nil && rec.EditionID == editionID && (rec.expiresAt.IsZero() || rec.expiresAt.After(now)) {
			out = append(out, rec)
		}
	}
	b.directPlayMu.Unlock()
	if len(out) > 0 || b.deps.DB == nil {
		return out, nil
	}
	rows, err := b.deps.DB.QueryContext(ctx, `SELECT item_id,item_wire,selection,release_id,edition_record,representation_record,byte_length,content_encoding,strong_etag,expires_at,representation_id FROM sessions_direct_play_bindings WHERE edition_id=? AND expires_at>?`,
		editionID, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rec directPlayBindingRecord
		var item, expires int64
		if err := rows.Scan(&item, &rec.ItemID, &rec.Selection, &rec.ReleaseID, &rec.EditionRecord, &rec.RepresentationRecord, &rec.ByteLength, &rec.ContentEncoding, &rec.StrongETag, &expires, &rec.RepresentationID); err != nil {
			return nil, err
		}
		rec.Item = core.RatingKey(item)
		rec.EditionRecord = decodeDirectPlayRecordFromDB(rec.EditionRecord)
		rec.RepresentationRecord = decodeDirectPlayRecordFromDB(rec.RepresentationRecord)
		rec.EditionID = editionID
		rec.expiresAt = time.UnixMilli(expires)
		out = append(out, &rec)
	}
	return out, rows.Err()
}

func (b *Broker) directPlayAuthorize(ctx context.Context, viewerIn *frontend.Viewer, device core.Device, protocol frontend.Protocol, caps frontend.ClientCaps) (*frontend.Viewer, frontend.ClientCaps, error) {
	if b == nil {
		return nil, caps, directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
	}
	if protocol != "silo" || device.ID == "" || len(device.ID) > 512 {
		return nil, caps, directPlayErr(frontend.DirectPlayReasonScopeMismatch)
	}
	viewer, err := b.viewer(ctx, viewerIn)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, caps, directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
		}
		return nil, caps, directPlayErr(frontend.DirectPlayReasonAuthRevoked)
	}
	if !viewer.IsOwner || viewer.Delegated {
		return nil, caps, directPlayErr(frontend.DirectPlayReasonForbidden)
	}
	caps.Protocol = protocol
	caps.ClientID = clientKey(protocol, device)
	confirmed, err := b.confirm(ctx, viewer, caps)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, caps, directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
		}
		if errors.Is(err, core.ErrUnauthorized) {
			return nil, caps, directPlayErr(frontend.DirectPlayReasonForbidden)
		}
		return nil, caps, directPlayErr(frontend.DirectPlayReasonForbidden)
	}
	return confirmed, caps, nil
}

func (b *Broker) directPlayTitle(ctx context.Context, viewer *frontend.Viewer, device core.Device, protocol frontend.Protocol, item core.RatingKey) (*frontend.Title, error) {
	lookup := b.deps.MediaLookup
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	if lookup == nil || item == 0 {
		return nil, directPlayErr(frontend.DirectPlayReasonItemNotFound)
	}
	title, err := lookup(core.WithLiveApp(ctx, string(protocol)), viewer, device, item)
	if err != nil {
		if errors.Is(err, core.ErrUnauthorized) {
			return nil, directPlayErr(frontend.DirectPlayReasonForbidden)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
		}
		return nil, directPlayErr(frontend.DirectPlayReasonItemNotFound)
	}
	if title == nil || title.Key != item || title.Type == core.TypeShow || title.Type == core.TypeSeason {
		return nil, directPlayErr(frontend.DirectPlayReasonItemNotFound)
	}
	if b.titleUnreleased(ctx, title) {
		return nil, directPlayErr(frontend.DirectPlayReasonEditionUnavailable)
	}
	return title, nil
}

func (b *Broker) directPlayReleaseMeta(item core.RatingKey, releaseID string) *core.Release {
	if b == nil || b.deps.LookupVersionRelease == nil || releaseID == "" {
		return nil
	}
	if rel, ok := b.deps.LookupVersionRelease(item, releaseID); ok {
		relCopy := rel
		return &relCopy
	}
	return nil
}

func (b *Broker) resolveDirectPlayOffer(ctx context.Context, scope frontend.VersionScope, req frontend.DirectPlayGrantRequest) (string, *core.Release, error) {
	if req.AutoSelector {
		return "", nil, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
	}
	if req.DetailSource != "" {
		if req.VersionHandle != "" || req.ListedRelease != "" {
			return "", nil, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
		}
		record, err := b.resolveDetailSource(ctx, scope, req.DetailSource)
		if err != nil {
			if errors.Is(err, frontend.ErrSourceGone) {
				return "", nil, directPlayErr(frontend.DirectPlayReasonOfferExpired)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return "", nil, directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
			}
			return "", nil, directPlayErr(frontend.DirectPlayReasonOfferNotFound)
		}
		if record.item != req.Item {
			return "", nil, directPlayErr(frontend.DirectPlayReasonOfferNotFound)
		}
		if req.SourceETag != "" && record.revision != req.SourceETag {
			return "", nil, directPlayErr(frontend.DirectPlayReasonEditionChanged)
		}
		return record.release, b.directPlayReleaseMeta(req.Item, record.release), nil
	}
	if req.VersionHandle == "" && req.ListedRelease == "" {
		return "", nil, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
	}
	listed := req.ListedRelease
	if listed != "" && (core.IsAutoVersionSelector(listed) || core.IsExplicitVersionSlotSelector(listed)) {
		return "", nil, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
	}
	if req.VersionHandle != "" {
		if b.deps.DB == nil {
			if b.deps.Logger != nil {
				b.deps.Logger.Warn("direct-play offer not found", "stage", "no_db", "item", req.Item)
			}
			return "", nil, directPlayErr(frontend.DirectPlayReasonOfferNotFound)
		}
		h := b.versionHandles(req.Protocol)
		item, stored, err := h.lookupRow(ctx, scope, req.VersionHandle)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return "", nil, directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
			}
			if b.deps.Logger != nil {
				b.deps.Logger.Warn("direct-play offer not found", "stage", "lookup_version_handle", "item", req.Item, "err", err)
			}
			return "", nil, directPlayErr(frontend.DirectPlayReasonOfferNotFound)
		}
		if item != req.Item {
			if b.deps.Logger != nil {
				b.deps.Logger.Warn("direct-play offer not found", "stage", "item_mismatch", "item", req.Item, "handle_item", item)
			}
			return "", nil, directPlayErr(frontend.DirectPlayReasonOfferNotFound)
		}
		// A logical Auto/placeholder slot presented as an explicit edition is
		// never a concrete edition choice.
		if core.IsAutoVersionSelector(stored) || core.IsExplicitVersionSlotSelector(stored) {
			return "", nil, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
		}
		if listed == "" {
			listed = stored
		}
	}
	if listed == "" {
		return "", nil, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
	}
	return listed, b.directPlayReleaseMeta(req.Item, listed), nil
}

func mapDirectPlaySourceError(err error, renewal bool) error {
	if err == nil {
		return nil
	}
	if asDirectPlayError(err) {
		return err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
	case errors.Is(err, core.ErrUnauthorized):
		return directPlayErr(frontend.DirectPlayReasonAuthRevoked)
	case errors.Is(err, core.ErrNotFound):
		if renewal {
			return directPlayErr(frontend.DirectPlayReasonEditionUnavailable)
		}
		return directPlayErr(frontend.DirectPlayReasonItemNotFound)
	case errors.Is(err, core.ErrDirectPlayEditionChanged):
		return directPlayErr(frontend.DirectPlayReasonEditionChanged)
	case errors.Is(err, core.ErrDirectPlayRepresentationChanged):
		return directPlayErr(frontend.DirectPlayReasonRepresentationChanged)
	case errors.Is(err, core.ErrDirectPlayEditionUnavailable), errors.Is(err, core.ErrVersionUnavailable):
		return directPlayErr(frontend.DirectPlayReasonEditionUnavailable)
	case errors.Is(err, core.ErrDirectPlayIdentityEncodingRequired):
		return directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	case errors.Is(err, core.ErrDirectPlayImmutableBindingUnavailable):
		return directPlayErr(frontend.DirectPlayReasonImmutableBinding)
	case errors.Is(err, core.ErrDirectPlayGrantRevoked):
		return directPlayErr(frontend.DirectPlayReasonGrantRevoked)
	case errors.Is(err, core.ErrDirectPlayResolutionTimeout):
		return directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
	case errors.Is(err, core.ErrDirectPlayProviderUnavailable), errors.Is(err, core.ErrNotCached),
		errors.Is(err, core.ErrDebridThrottled), errors.Is(err, core.ErrDownloadQueued),
		errors.Is(err, core.ErrPreparing), errors.Is(err, core.ErrPrepareSlow):
		return directPlayErr(frontend.DirectPlayReasonProviderUnavailable)
	case errors.Is(err, core.ErrDirectPlayDirectOriginalUnavailable), errors.Is(err, core.ErrNotAvailable),
		errors.Is(err, core.ErrReleaseRejected), errors.Is(err, core.ErrWrongContent):
		return directPlayErr(frontend.DirectPlayReasonDirectOriginalUnavailable)
	case errors.Is(err, context.Canceled):
		return directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
	default:
		return directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
	}
}

type directPlayOriginObservation struct {
	StrongETag      string
	ByteLength      int64
	ContentEncoding string
}

type directPlayOriginExpectation struct {
	ByteLength      int64
	StrongETag      string
	ContentEncoding string
	Locked          bool
}

func parseDirectPlayStrongETag(values []string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	tag := strings.TrimSpace(values[0])
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return "", false
	}
	if strings.HasPrefix(tag, "W/") || strings.HasPrefix(tag, "w/") {
		return "", false
	}
	inner := tag[1 : len(tag)-1]
	if strings.IndexFunc(inner, func(c rune) bool {
		return c <= ' ' || c == '"' || c == 0x7f
	}) != -1 {
		return "", false
	}
	return tag, true
}

func parseDirectPlayContentRange(v string) (int64, bool, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false, true // missing/unknown range
	}
	unit, rest, ok := strings.Cut(v, " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, false, false
	}
	rangePart, totalPart, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, false, false
	}
	if totalPart == "*" {
		return 0, false, true
	}
	if !strings.HasPrefix(rangePart, "0-0") || len(rangePart) != 3 {
		return 0, false, false
	}
	if totalPart == "" || totalPart[0] == '0' || totalPart[0] == '+' || totalPart[0] == '-' {
		return 0, false, false
	}
	for i := range len(totalPart) {
		if totalPart[i] < '0' || totalPart[i] > '9' {
			return 0, false, false
		}
	}
	total, err := strconv.ParseInt(totalPart, 10, 64)
	if err != nil || total <= 0 {
		return 0, false, false
	}
	return total, true, false
}

func (b *Broker) probeDirectPlayOrigin(ctx context.Context, mediaURL, ifMatch string) (directPlayOriginObservation, error) {
	var zero directPlayOriginObservation
	u, err := url.Parse(strings.TrimSpace(mediaURL))
	if err != nil {
		return zero, directPlayErr(frontend.DirectPlayReasonUntrustedOrigin)
	}
	validator := b.directPlayOriginValidator()
	if err := validateDirectPlayURL(ctx, u, validator); err != nil {
		return zero, directPlayErr(frontend.DirectPlayReasonUntrustedOrigin)
	}
	client := b.directPlayHTTPClient()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return zero, directPlayErr(frontend.DirectPlayReasonUntrustedOrigin)
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return zero, directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
			}
			return zero, directPlayErr(frontend.DirectPlayReasonResolutionTimeout)
		}
		var untrusted *directPlayTrustedOriginError
		if errors.As(err, &untrusted) || errors.Is(err, safefetch.ErrBlocked) {
			return zero, directPlayErr(frontend.DirectPlayReasonUntrustedOrigin)
		}
		return zero, directPlayErr(frontend.DirectPlayReasonProviderUnavailable)
	}
	defer resp.Body.Close()
	if resp.Request != nil && resp.Request.URL != nil {
		if err := validateDirectPlayURL(ctx, resp.Request.URL, validator); err != nil {
			return zero, directPlayErr(frontend.DirectPlayReasonUntrustedOrigin)
		}
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusPreconditionFailed:
		if ifMatch != "" {
			return zero, directPlayErr(frontend.DirectPlayReasonValidatorChanged)
		}
		return zero, directPlayErr(frontend.DirectPlayReasonOriginInvalidResponse)
	case http.StatusOK, http.StatusNoContent, http.StatusRequestedRangeNotSatisfiable,
		http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return zero, directPlayErr(frontend.DirectPlayReasonRangeUnsupported)
	default:
		if resp.StatusCode >= 400 || resp.StatusCode/100 == 3 {
			return zero, directPlayErr(frontend.DirectPlayReasonProviderUnavailable)
		}
		return zero, directPlayErr(frontend.DirectPlayReasonOriginInvalidResponse)
	}
	// Content-Encoding must be absent or exactly identity.
	encodings := resp.Header.Values("Content-Encoding")
	if len(encodings) > 1 {
		return zero, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	encoding := ""
	if len(encodings) == 1 {
		encoding = strings.TrimSpace(encodings[0])
		if encoding != "" && !strings.EqualFold(encoding, "identity") {
			return zero, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
		}
		encoding = strings.ToLower(encoding)
		if encoding == "" {
			encoding = "identity"
		}
	} else {
		encoding = "identity"
	}
	etag, ok := parseDirectPlayStrongETag(resp.Header.Values("ETag"))
	if !ok {
		if b.deps.Logger != nil {
			b.deps.Logger.Warn("direct-play origin rejected strong etag",
				"host", u.Hostname(),
				"status", resp.StatusCode,
				"etag_count", len(resp.Header.Values("ETag")),
				"etag", strings.Join(resp.Header.Values("ETag"), ","),
				"content_encoding", resp.Header.Get("Content-Encoding"),
				"content_range", resp.Header.Get("Content-Range"),
				"content_length", resp.Header.Get("Content-Length"),
				"server", resp.Header.Get("Server"),
				"cf_ray", resp.Header.Get("CF-Ray"),
				"if_match_set", ifMatch != "")
		}
		return zero, directPlayErr(frontend.DirectPlayReasonStrongETagRequired)
	}
	total, exact, unknown := parseDirectPlayContentRange(resp.Header.Get("Content-Range"))
	if unknown {
		return zero, directPlayErr(frontend.DirectPlayReasonLengthRequired)
	}
	if !exact {
		return zero, directPlayErr(frontend.DirectPlayReasonOriginInvalidResponse)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err != nil || n != 1 {
			return zero, directPlayErr(frontend.DirectPlayReasonOriginInvalidResponse)
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2))
	if err != nil {
		var untrusted *directPlayTrustedOriginError
		if errors.As(err, &untrusted) || errors.Is(err, safefetch.ErrBlocked) {
			return zero, directPlayErr(frontend.DirectPlayReasonUntrustedOrigin)
		}
		return zero, directPlayErr(frontend.DirectPlayReasonOriginInvalidResponse)
	}
	if len(body) != 1 {
		return zero, directPlayErr(frontend.DirectPlayReasonOriginInvalidResponse)
	}
	return directPlayOriginObservation{StrongETag: etag, ByteLength: total, ContentEncoding: encoding}, nil
}

func (b *Broker) qualifyDirectPlayWithAlternates(ctx context.Context, primaryURL string, alternates []string, expected directPlayOriginExpectation, renewal bool) (directPlayOriginObservation, string, error) {
	observed, primaryErr := b.qualifyDirectPlayOrigin(ctx, primaryURL, expected, renewal)
	if primaryErr == nil {
		return observed, primaryURL, nil
	}
	if len(alternates) == 0 {
		return directPlayOriginObservation{}, "", primaryErr
	}
	var dpErr *frontend.DirectPlayError
	if !errors.As(primaryErr, &dpErr) || (dpErr.Reason != frontend.DirectPlayReasonStrongETagRequired &&
		dpErr.Reason != frontend.DirectPlayReasonProviderUnavailable) {
		return directPlayOriginObservation{}, "", primaryErr
	}
	fromHost := ""
	if u, perr := url.Parse(primaryURL); perr == nil {
		fromHost = u.Hostname()
	}
	for _, alt := range alternates {
		if ctx.Err() != nil {
			break
		}
		obs, aerr := b.qualifyDirectPlayOrigin(ctx, alt, expected, renewal)
		if aerr == nil {
			if b.deps.Logger != nil {
				toHost := ""
				if u, perr := url.Parse(alt); perr == nil {
					toHost = u.Hostname()
				}
				b.deps.Logger.Info("direct-play alternate edge succeeded",
					"from_host", fromHost,
					"to_host", toHost,
					"reason_recovered", dpErr.Reason)
			}
			return obs, alt, nil
		}
	}
	return directPlayOriginObservation{}, "", primaryErr
}

func (b *Broker) qualifyDirectPlayOrigin(ctx context.Context, mediaURL string, expected directPlayOriginExpectation, renewal bool) (directPlayOriginObservation, error) {
	if mediaURL == "" {
		return directPlayOriginObservation{}, directPlayErr(frontend.DirectPlayReasonDirectOriginalUnavailable)
	}
	if expected.ContentEncoding != "" && !strings.EqualFold(expected.ContentEncoding, "identity") {
		return directPlayOriginObservation{}, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	first, err := b.probeDirectPlayOrigin(ctx, mediaURL, expected.StrongETag)
	if err != nil {
		return directPlayOriginObservation{}, err
	}
	if first.ContentEncoding != "identity" {
		return directPlayOriginObservation{}, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	if expected.StrongETag != "" && first.StrongETag != expected.StrongETag {
		return directPlayOriginObservation{}, directPlayErr(frontend.DirectPlayReasonValidatorChanged)
	}
	if expected.ByteLength > 0 && first.ByteLength != expected.ByteLength {
		if expected.Locked {
			return directPlayOriginObservation{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
		}
		return directPlayOriginObservation{}, directPlayErr(frontend.DirectPlayReasonOriginInvalidResponse)
	}
	// Validate conditional range behavior with If-Match. On first issuance the
	// validator was observed above; probe once more conditionally. On renewal
	// the first probe already carried If-Match.
	if expected.StrongETag == "" || !renewal {
		second, err := b.probeDirectPlayOrigin(ctx, mediaURL, first.StrongETag)
		if err != nil {
			return directPlayOriginObservation{}, err
		}
		if second.StrongETag != first.StrongETag || second.ByteLength != first.ByteLength || second.ContentEncoding != "identity" {
			return directPlayOriginObservation{}, directPlayErr(frontend.DirectPlayReasonValidatorChanged)
		}
	}
	return first, nil
}

func validateDirectPlayPinShape(pin *frontend.DirectPlayPin) error {
	if pin == nil || pin.EditionID == "" || pin.RepresentationID == "" {
		return directPlayErr(frontend.DirectPlayReasonInvalidSelection)
	}
	if pin.ByteLength <= 0 {
		return directPlayErr(frontend.DirectPlayReasonLengthRequired)
	}
	if pin.ContentEncoding != frontend.DirectPlayContentEncoding {
		return directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	if pin.StrongETag == "" || func() bool {
		_, ok := parseDirectPlayStrongETag([]string{pin.StrongETag})
		return !ok
	}() {
		return directPlayErr(frontend.DirectPlayReasonStrongETagRequired)
	}
	return nil
}

func (b *Broker) IssueDirectPlayGrant(ctx context.Context, req frontend.DirectPlayGrantRequest) (frontend.DirectPlayGrant, error) {
	viewer, caps, err := b.directPlayAuthorize(ctx, req.Viewer, req.Device, req.Protocol, req.Caps)
	if err != nil {
		return frontend.DirectPlayGrant{}, err
	}
	title, err := b.directPlayTitle(ctx, viewer, req.Device, req.Protocol, req.Item)
	if err != nil {
		return frontend.DirectPlayGrant{}, err
	}
	if b.deps.ContentGuideDecision != nil {
		if err := b.deps.ContentGuideDecision(ctx, viewer, title); err != nil {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonForbidden)
		}
	}
	scope := frontend.VersionScope{Viewer: viewer, Device: req.Device, Protocol: req.Protocol, Caps: caps}
	selection := req.Selection
	if selection != frontend.DirectPlayGrantSelectionAuto && selection != frontend.DirectPlayGrantSelectionExpl {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
	}
	playback, ok := b.deps.Playback.(core.DirectPlaySourceResolver)
	if !ok {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
	}
	var (
		sourceReq core.DirectPlaySourceRequest
		existing  *directPlayBindingRecord
		locked    bool
	)
	switch selection {
	case frontend.DirectPlayGrantSelectionAuto:
		if req.FileID != "" || req.VersionHandle != "" || req.ListedRelease != "" || req.DetailSource != "" || req.Pinned != nil {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
		}
		sourceReq = core.DirectPlaySourceRequest{Title: title, Viewer: viewer, Caps: caps, Auto: true}
	case frontend.DirectPlayGrantSelectionExpl:
		if req.Pinned != nil {
			if req.FileID != "" || req.VersionHandle != "" || req.ListedRelease != "" || req.DetailSource != "" {
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
			}
			if err := validateDirectPlayPinShape(req.Pinned); err != nil {
				return frontend.DirectPlayGrant{}, err
			}
			load, err := b.loadDirectPlayBinding(ctx, req.Pinned.EditionID, req.Pinned.RepresentationID)
			if err != nil {
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
			}
			if load == nil {
				edition, err := b.loadDirectPlayEdition(ctx, req.Pinned.EditionID)
				if err != nil {
					return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
				}
				if len(edition) > 0 {
					return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonRepresentationChanged)
				}
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonEditionUnavailable)
			}
			if load.Item != req.Item {
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonItemNotFound)
			}
			if req.Pinned.ContentEncoding != frontend.DirectPlayContentEncoding {
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
			}
			if req.Pinned.ByteLength != load.ByteLength {
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
			}
			if req.Pinned.StrongETag != load.StrongETag {
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonValidatorChanged)
			}
			existing, locked = load, true
			sourceReq = core.DirectPlaySourceRequest{Title: title, Viewer: viewer, Caps: caps, ReleaseID: load.ReleaseID, Release: load.Release}
		} else {
			releaseID, releaseMeta, err := b.resolveDirectPlayOffer(ctx, scope, req)
			if err != nil {
				return frontend.DirectPlayGrant{}, err
			}
			sourceReq = core.DirectPlaySourceRequest{Title: title, Viewer: viewer, Caps: caps, ReleaseID: releaseID, Release: releaseMeta}
		}
	}
	if sourceReq.ReleaseID == "" && !sourceReq.Auto && selection == frontend.DirectPlayGrantSelectionExpl {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonInvalidSelection)
	}
	result, err := playback.ResolveDirectPlaySource(ctx, sourceReq)
	if err != nil {
		mapped := mapDirectPlaySourceError(err, false)
		if b.deps.Logger != nil {
			b.deps.Logger.Warn("direct-play source resolve failed",
				"item", req.Item,
				"selection", selection,
				"release_id", sourceReq.ReleaseID,
				"pinned", req.Pinned != nil,
				"mapped_err", mapped,
				"err", err)
		}
		return frontend.DirectPlayGrant{}, mapped
	}
	if result.EditionRecord == "" || result.RepresentationRecord == "" {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonImmutableBinding)
	}
	if result.ByteLength <= 0 {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthRequired)
	}
	if result.ContentEncoding != "" && !strings.EqualFold(result.ContentEncoding, frontend.DirectPlayContentEncoding) {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	if result.ReleaseID == "" {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonEditionUnavailable)
	}
	if !sourceReq.Auto && sourceReq.ReleaseID != "" && result.ReleaseID != sourceReq.ReleaseID {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonEditionChanged)
	}
	editionID := b.directPlayOpaqueID("ed_", "edition:v1", result.EditionRecord)
	representationID := b.directPlayOpaqueID("rep_", "representation:v1", result.RepresentationRecord)
	if existing != nil {
		if !directPlayRecordMatches(existing.EditionRecord, result.EditionRecord) || existing.EditionID != editionID {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonEditionChanged)
		}
		if !directPlayRecordMatches(existing.RepresentationRecord, result.RepresentationRecord) || existing.RepresentationID != representationID {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonRepresentationChanged)
		}
		if existing.ByteLength != result.ByteLength {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
		}
		// Self-heal legacy NUL-stripped rows once HMAC + record match is proven.
		if existing.EditionRecord != result.EditionRecord || existing.RepresentationRecord != result.RepresentationRecord {
			existing.EditionRecord = result.EditionRecord
			existing.RepresentationRecord = result.RepresentationRecord
			_ = b.storeDirectPlayBinding(ctx, existing)
		}
	} else {
		// Reuse an already qualified binding for the same immutable
		// representation so the validator stays pinned across grants.
		if prior, err := b.loadDirectPlayBinding(ctx, editionID, representationID); err == nil && prior != nil {
			if prior.ByteLength != result.ByteLength {
				return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
			}
			if prior.EditionRecord != result.EditionRecord || prior.RepresentationRecord != result.RepresentationRecord {
				if directPlayRecordMatches(prior.EditionRecord, result.EditionRecord) &&
					directPlayRecordMatches(prior.RepresentationRecord, result.RepresentationRecord) {
					prior.EditionRecord = result.EditionRecord
					prior.RepresentationRecord = result.RepresentationRecord
					_ = b.storeDirectPlayBinding(ctx, prior)
				}
			}
			existing, locked = prior, true
		}
	}
	expected := directPlayOriginExpectation{
		ByteLength:      result.ByteLength,
		ContentEncoding: frontend.DirectPlayContentEncoding,
		Locked:          locked,
	}
	if existing != nil {
		expected.StrongETag = existing.StrongETag
		expected.Locked = true
	}
	observed, chosenURL, err := b.qualifyDirectPlayWithAlternates(ctx, result.MediaURL, result.AlternateURLs, expected, false)
	if err != nil {
		if b.deps.Logger != nil {
			b.deps.Logger.Warn("direct-play origin qualify failed",
				"item", req.Item,
				"selection", selection,
				"release_id", result.ReleaseID,
				"expected_len", expected.ByteLength,
				"locked", expected.Locked,
				"has_expected_etag", expected.StrongETag != "",
				"alternates_tried", len(result.AlternateURLs),
				"err", err)
		}
		return frontend.DirectPlayGrant{}, err
	}
	result.MediaURL = chosenURL
	now := b.directPlayNow()
	var binding *directPlayBindingRecord
	if existing != nil {
		if existing.StrongETag != observed.StrongETag {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonValidatorChanged)
		}
		if existing.ByteLength != observed.ByteLength {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
		}
		binding = existing
	} else {
		binding = &directPlayBindingRecord{
			Item:                 req.Item,
			ItemID:               req.ItemID,
			Selection:            selection,
			ReleaseID:            result.ReleaseID,
			Release:              result.Release,
			EditionRecord:        result.EditionRecord,
			RepresentationRecord: result.RepresentationRecord,
			EditionID:            editionID,
			RepresentationID:     representationID,
			ByteLength:           observed.ByteLength,
			ContentEncoding:      observed.ContentEncoding,
			StrongETag:           observed.StrongETag,
			expiresAt:            now.Add(directPlayBindingRetention),
		}
		if err := b.storeDirectPlayBinding(ctx, binding); err != nil {
			return frontend.DirectPlayGrant{}, err
		}
	}
	expires := now.Add(b.directPlayGrantTTL())
	if !result.MediaExpiresAt.IsZero() && result.MediaExpiresAt.Before(expires) {
		expires = result.MediaExpiresAt
	}
	if !expires.After(now) {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonProviderUnavailable)
	}
	renewalExpires := now.Add(b.directPlayRenewalTTL())
	if !renewalExpires.After(expires) {
		renewalExpires = expires.Add(b.directPlayRenewalTTL())
	}
	grantID := directPlayRandom("g_", 24)
	handle := directPlayRandom("rh_", 32)
	if grantID == "" || handle == "" {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
	}
	grant := frontend.DirectPlayGrant{
		Revision:         frontend.DirectPlayGrantRevision,
		GrantID:          grantID,
		Kind:             frontend.DirectPlayGrantKind,
		Selection:        selection,
		ItemID:           req.ItemID,
		EditionID:        binding.EditionID,
		RepresentationID: binding.RepresentationID,
		ByteLength:       binding.ByteLength,
		StrongETag:       binding.StrongETag,
		ContentEncoding:  binding.ContentEncoding,
		MediaURL:         result.MediaURL,
		ExpiresAt:        expires,
		ServerTime:       now,
		RenewalHandle:    handle,
	}
	rec := &directPlayGrantRecord{
		GrantID:          grantID,
		RenewalHandle:    handle,
		Binding:          binding,
		Scope:            directPlayScope{ViewerID: viewer.ID, DeviceID: req.Device.ID, Protocol: req.Protocol},
		Selection:        selection,
		MediaURL:         result.MediaURL,
		ExpiresAt:        expires,
		RenewalExpiresAt: renewalExpires,
		ServerTime:       now,
		Response:         grant,
	}
	b.directPlayMu.Lock()
	if b.directPlayGrants == nil {
		b.directPlayGrants = map[string]*directPlayGrantRecord{}
	}
	if b.directPlayHandles == nil {
		b.directPlayHandles = map[string]*directPlayGrantRecord{}
	}
	b.directPlayGrants[grantID] = rec
	b.directPlayHandles[handle] = rec
	b.directPlayMu.Unlock()
	return grant, nil
}

func (b *Broker) RenewDirectPlayGrant(ctx context.Context, req frontend.DirectPlayRenewRequest) (frontend.DirectPlayGrant, error) {
	viewer, caps, err := b.directPlayAuthorize(ctx, req.Viewer, req.Device, req.Protocol, req.Caps)
	if err != nil {
		return frontend.DirectPlayGrant{}, err
	}
	now := b.directPlayNow()
	b.directPlayMu.Lock()
	storedRec := b.directPlayHandles[req.RenewalHandle]
	if storedRec == nil || storedRec.GrantID == "" || req.GrantID == "" || storedRec.GrantID != req.GrantID ||
		subtle.ConstantTimeCompare([]byte(storedRec.RenewalHandle), []byte(req.RenewalHandle)) != 1 {
		b.directPlayMu.Unlock()
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonGrantNotFound)
	}
	if b.directPlayGrants == nil {
		b.directPlayGrants = map[string]*directPlayGrantRecord{}
	}
	if b.directPlayHandles == nil {
		b.directPlayHandles = map[string]*directPlayGrantRecord{}
	}
	recCopy := *storedRec
	b.directPlayMu.Unlock()
	rec := &recCopy
	if rec.Scope.ViewerID != viewer.ID {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonGrantNotFound)
	}
	if rec.Scope.DeviceID != req.Device.ID || rec.Scope.Protocol != req.Protocol {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonScopeMismatch)
	}
	if rec.Revoked {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonGrantRevoked)
	}
	if req.Item != 0 && req.Item != rec.Binding.Item {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonItemNotFound)
	}
	if req.Pin.ContentEncoding != frontend.DirectPlayContentEncoding {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	if req.Pin.EditionID != rec.Binding.EditionID {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonEditionChanged)
	}
	if req.Pin.RepresentationID != rec.Binding.RepresentationID {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonRepresentationChanged)
	}
	if req.Pin.ByteLength != rec.Binding.ByteLength {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
	}
	if req.Pin.StrongETag != rec.Binding.StrongETag {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonValidatorChanged)
	}
	if rec.SupersededBy != "" {
		key := directPlayRenewReplayKey(viewer.ID, req)
		b.directPlayMu.Lock()
		current := b.directPlayGrants[rec.GrantID]
		if current != nil && current.SupersededBy != "" && current.ReplayKey == key &&
			now.Before(current.ReplayUntil) && current.SuccessorResponse != nil {
			response := *current.SuccessorResponse
			b.directPlayMu.Unlock()
			return response, nil
		}
		b.directPlayMu.Unlock()
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonGrantSuperseded)
	}
	if !now.Before(rec.RenewalExpiresAt) {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonRenewalExpired)
	}
	title, err := b.directPlayTitle(ctx, viewer, req.Device, req.Protocol, req.Item)
	if err != nil {
		return frontend.DirectPlayGrant{}, err
	}
	if b.deps.ContentGuideDecision != nil {
		if err := b.deps.ContentGuideDecision(ctx, viewer, title); err != nil {
			return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonForbidden)
		}
	}
	playback, ok := b.deps.Playback.(core.DirectPlaySourceResolver)
	if !ok {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
	}
	binding := rec.Binding
	result, err := playback.ResolveDirectPlaySource(ctx, core.DirectPlaySourceRequest{
		Title: title, Viewer: viewer, Caps: caps, ReleaseID: binding.ReleaseID, Release: binding.Release,
	})
	if err != nil {
		return frontend.DirectPlayGrant{}, mapDirectPlaySourceError(err, true)
	}
	if result.ReleaseID != binding.ReleaseID {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonEditionChanged)
	}
	editionID := b.directPlayOpaqueID("ed_", "edition:v1", result.EditionRecord)
	representationID := b.directPlayOpaqueID("rep_", "representation:v1", result.RepresentationRecord)
	if !directPlayRecordMatches(binding.EditionRecord, result.EditionRecord) || editionID != binding.EditionID {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonEditionChanged)
	}
	if !directPlayRecordMatches(binding.RepresentationRecord, result.RepresentationRecord) || representationID != binding.RepresentationID {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonRepresentationChanged)
	}
	if binding.EditionRecord != result.EditionRecord || binding.RepresentationRecord != result.RepresentationRecord {
		binding.EditionRecord = result.EditionRecord
		binding.RepresentationRecord = result.RepresentationRecord
		_ = b.storeDirectPlayBinding(ctx, binding)
	}
	if result.ByteLength != binding.ByteLength {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
	}
	if result.ContentEncoding != "" && !strings.EqualFold(result.ContentEncoding, frontend.DirectPlayContentEncoding) {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	observed, chosenURL, err := b.qualifyDirectPlayWithAlternates(ctx, result.MediaURL, result.AlternateURLs, directPlayOriginExpectation{
		ByteLength:      binding.ByteLength,
		StrongETag:      binding.StrongETag,
		ContentEncoding: frontend.DirectPlayContentEncoding,
		Locked:          true,
	}, true)
	if err != nil {
		return frontend.DirectPlayGrant{}, err
	}
	result.MediaURL = chosenURL
	if observed.StrongETag != binding.StrongETag {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonValidatorChanged)
	}
	if observed.ByteLength != binding.ByteLength {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonLengthChanged)
	}
	if observed.ContentEncoding != frontend.DirectPlayContentEncoding {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonIdentityEncodingRequired)
	}
	expires := now.Add(b.directPlayGrantTTL())
	if !result.MediaExpiresAt.IsZero() && result.MediaExpiresAt.Before(expires) {
		expires = result.MediaExpiresAt
	}
	if !expires.After(now) {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonProviderUnavailable)
	}
	renewalExpires := now.Add(b.directPlayRenewalTTL())
	if !renewalExpires.After(expires) {
		renewalExpires = expires.Add(b.directPlayRenewalTTL())
	}
	grantID := directPlayRandom("g_", 24)
	handle := directPlayRandom("rh_", 32)
	if grantID == "" || handle == "" {
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonDirectPlayUnavailable)
	}
	response := frontend.DirectPlayGrant{
		Revision:         frontend.DirectPlayGrantRevision,
		GrantID:          grantID,
		Kind:             frontend.DirectPlayGrantKind,
		Selection:        rec.Selection,
		ItemID:           binding.ItemID,
		EditionID:        binding.EditionID,
		RepresentationID: binding.RepresentationID,
		ByteLength:       binding.ByteLength,
		StrongETag:       binding.StrongETag,
		ContentEncoding:  binding.ContentEncoding,
		MediaURL:         result.MediaURL,
		ExpiresAt:        expires,
		ServerTime:       now,
		RenewalHandle:    handle,
	}
	successor := &directPlayGrantRecord{
		GrantID:          grantID,
		RenewalHandle:    handle,
		Binding:          binding,
		Scope:            rec.Scope,
		Selection:        rec.Selection,
		MediaURL:         result.MediaURL,
		ExpiresAt:        expires,
		RenewalExpiresAt: renewalExpires,
		ServerTime:       now,
		Response:         response,
	}
	replayKey := directPlayRenewReplayKey(viewer.ID, req)
	b.directPlayMu.Lock()
	current := b.directPlayGrants[rec.GrantID]
	if current != nil && current.SupersededBy != "" {
		if current.ReplayKey == replayKey && now.Before(current.ReplayUntil) && current.SuccessorResponse != nil {
			replay := *current.SuccessorResponse
			b.directPlayMu.Unlock()
			return replay, nil
		}
		b.directPlayMu.Unlock()
		return frontend.DirectPlayGrant{}, directPlayErr(frontend.DirectPlayReasonGrantSuperseded)
	}
	if current != nil {
		current.SupersededBy = grantID
		current.ReplayKey = replayKey
		current.ReplayUntil = now.Add(directPlayReplayWindow)
		copied := response
		current.SuccessorResponse = &copied
	}
	b.directPlayGrants[grantID] = successor
	b.directPlayHandles[handle] = successor
	b.directPlayMu.Unlock()
	return response, nil
}

func directPlayRenewReplayKey(viewerID int64, req frontend.DirectPlayRenewRequest) string {
	raw := fmt.Sprintf("%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s",
		viewerID, req.Device.ID, req.Protocol, req.Item, req.GrantID, req.RenewalHandle,
		req.Pin.EditionID, req.Pin.ByteLength, req.Pin.RepresentationID, req.Pin.StrongETag, req.Pin.ContentEncoding)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// DirectPlayGrantsAvailable reports whether this broker has a source
// resolver able to enforce immutable direct-play bindings.
func (b *Broker) DirectPlayGrantsAvailable() bool {
	if b == nil {
		return false
	}
	_, ok := b.deps.Playback.(core.DirectPlaySourceResolver)
	return ok
}

// RevokeDirectPlayGrant revokes one grant generation. Later renewals of that
// generation answer GRANT_REVOKED without revealing other viewers' grants.
func (b *Broker) RevokeDirectPlayGrant(grantID string) bool {
	if b == nil || grantID == "" {
		return false
	}
	b.directPlayMu.Lock()
	defer b.directPlayMu.Unlock()
	rec := b.directPlayGrants[grantID]
	if rec == nil {
		return false
	}
	rec.Revoked = true
	return true
}
