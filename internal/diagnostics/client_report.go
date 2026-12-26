package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const (
	ClientMaxBytes    = core.ClientDiagnosticsMaxBytes
	ClientMinInterval = core.ClientDiagnosticsMinInterval
)

var ErrInvalidClientReport = errors.New("invalid client diagnostics report")

type ClientReport struct {
	Generation int    `json:"generation"`
	Category   string `json:"category"`
	Note       string `json:"note,omitempty"`
	App        struct {
		Version  string `json:"version"`
		Build    any    `json:"build"`
		Platform string `json:"platform"`
		Skin     string `json:"skin"`
	} `json:"app"`
	Device struct {
		Manufacturer string `json:"manufacturer"`
		Model        string `json:"model"`
		OS           string `json:"os"`
		OSVersion    string `json:"osVersion"`
		ABI          string `json:"abi"`
		MemoryMB     int64  `json:"memoryMb"`
		Display      struct {
			Width   int      `json:"width"`
			Height  int      `json:"height"`
			Density float64  `json:"density"`
			HDR     []string `json:"hdr"`
		} `json:"display"`
	} `json:"device"`
	Decoders []struct {
		MIME      string `json:"mime"`
		Name      string `json:"name"`
		Hardware  bool   `json:"hardware"`
		MaxWidth  int    `json:"maxWidth"`
		MaxHeight int    `json:"maxHeight"`
		Profiles  []any  `json:"profiles"`
	} `json:"decoders"`
	Audio struct {
		Passthrough []string `json:"passthrough"`
		Channels    int      `json:"channels"`
	} `json:"audio"`
	Playback []struct {
		At        string `json:"at"`
		SessionID any    `json:"sessionId"`
		TitleID   any    `json:"titleId"`
		PathKind  string `json:"pathKind"`
		Delivery  string `json:"delivery"`
		Phase     string `json:"phase"`
		Error     *struct {
			Class   string `json:"class"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
		Renditions any `json:"renditions"`
		ReadyState any `json:"readyState"`
	} `json:"playback"`
	Log []struct {
		At      string `json:"at"`
		Level   string `json:"level"`
		Tag     string `json:"tag"`
		Message string `json:"message"`
	} `json:"log"`
}

type ClientSubmission struct {
	DeviceKey  string
	ViewerID   int64
	ViewerName string
	Credential string
	Body       []byte
}

type ClientCaptureInfo struct {
	ReportID   string `json:"reportId"`
	Viewer     string `json:"viewer"`
	Device     string `json:"device"`
	AppVersion string `json:"appVersion"`
}

type ClientReceipt struct {
	ReportID   string    `json:"reportId"`
	ReceivedAt time.Time `json:"receivedAt"`
}

type ClientRateLimit struct{ RetryAfter time.Duration }

func (ClientRateLimit) Error() string { return "client diagnostics rate limit" }

func (r *Recorder) ClientReportsAvailable() bool {
	return r != nil && r.deps.SaveClientCapture != nil
}

// ClientCapture reads a device-sent capture after the caller has checked owner access.
func (r *Recorder) ClientCapture(ctx context.Context, id string) (CaptureView, error) {
	if r.deps.LoadClientCapture == nil {
		return CaptureView{}, ErrNotFound
	}
	return r.deps.LoadClientCapture(ctx, id)
}

// ClientArchive reads a device-sent archive after the caller has checked owner access.
func (r *Recorder) ClientArchive(ctx context.Context, id string) ([]byte, error) {
	if r.deps.LoadClientArchive == nil {
		return nil, ErrNotFound
	}
	return r.deps.LoadClientArchive(ctx, id)
}

// RecordClient creates a sealed support capture from authenticated device
// evidence. Client submissions never enter the owner recording slots.
func (r *Recorder) RecordClient(ctx context.Context, in ClientSubmission) (ClientReceipt, error) {
	if r.deps.SaveClientCapture == nil || in.DeviceKey == "" || in.ViewerID <= 0 {
		return ClientReceipt{}, ErrNotFound
	}
	now := r.now()
	if r.deps.CheckClientRate != nil {
		if err := r.deps.CheckClientRate(ctx, in.DeviceKey, now); err != nil {
			return ClientReceipt{}, err
		}
	}
	uses := r.secretUses()
	receiptUses, _ := prepareSecrets([]string{in.Credential})
	receiptUses = append(uses, receiptUses...)
	var names []string
	if r.deps.ClientSourceNames != nil {
		names = r.deps.ClientSourceNames()
	}
	clean := func(s string) string { return redactClientText(s, names, receiptUses) }
	report, clientJSON, err := decodeClientReport(in.Body, clean)
	if err != nil {
		return ClientReceipt{}, err
	}
	id, err := newID()
	if err != nil {
		return ClientReceipt{}, err
	}
	info := ClientCaptureInfo{
		Viewer: clientClip(in.ViewerName, 200, clean), Device: clipRunes(report.Device.Model, 200),
		AppVersion: clipRunes(report.App.Version, 100),
	}
	key, _ := boundKey(in.DeviceKey)
	r.mu.Lock()
	c := &capture{
		id: id, deviceKey: key, confirmed: true, viewerID: in.ViewerID,
		category: report.Category, note: report.Note, started: now, deadline: now.Add(maxDuration),
		state: "recording", fromClient: true, history: r.history.snapshot(now),
	}
	r.seedLocked(c, now)
	r.finishLocked(c, now)
	// The grant supplies the identity. The existing ring's raw device label
	// can have been set by a different client, so use the redacted report label.
	c.deviceSnap = DeviceInfo{ID: devicePublicID(key), Product: "Vela", Model: info.Device, Version: info.AppVersion, LastSeen: now}
	events := c.evidenceCopy(now.Add(-preRoll), now)
	snap := finishSnap{
		id: id, started: now, finished: now, deviceKey: key,
		events: events, uncorr: c.uncorrelated, note: report.Note,
		view: r.viewWithEventsLocked(c, events), limit: r.testArchiveLimit, clientJSON: clientJSON,
	}
	r.mu.Unlock()

	// Use the scoped journal and log projection for device submissions.
	logs, gaps := r.collectCaptureLogs(snap, receiptUses)
	blob, files, identity, archiveGaps := buildZip(snap, logs, append(snap.view.Coverage, gaps...), receiptUses)
	if len(blob) == 0 || !slices.Contains(files, "client.json") {
		return ClientReceipt{}, errArchiveLimit
	}
	snap.view.Preview.Files, snap.view.Preview.Identity = files, identity
	snap.view.Coverage = append(snap.view.Coverage, gaps...)
	snap.view.Coverage = append(snap.view.Coverage, archiveGaps...)
	snap.view.Client = &info
	receipt, err := r.deps.SaveClientCapture(ctx, in.DeviceKey, snap.view, blob)
	if err == nil && r.deps.ClientReceived != nil {
		class, code := latestClientError(report)
		r.deps.ClientReceived(ctx, receipt, info, class, code)
	}
	return receipt, err
}

func decodeClientReport(body []byte, clean func(string) string) (ClientReport, []byte, error) {
	var report ClientReport
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if !json.Valid(body) || dec.Decode(&report) != nil || report.Generation != 1 {
		return report, nil, ErrInvalidClientReport
	}
	report.Category = boundCategory(report.Category)
	report.Playback = keepLatest(report.Playback, 10)
	report.Log = keepLatest(report.Log, 500)
	report.Decoders = keepLatest(report.Decoders, 256)
	report.Device.Display.HDR = keepLatest(report.Device.Display.HDR, 32)
	report.Audio.Passthrough = keepLatest(report.Audio.Passthrough, 32)
	// Re-encode the schema to drop unknown fields even inside objects before
	// traversing all retained strings, including opaque rendition facts.
	wire, err := json.Marshal(report)
	if err != nil {
		return report, nil, ErrInvalidClientReport
	}
	var value any
	dec = json.NewDecoder(bytes.NewReader(wire))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return report, nil, ErrInvalidClientReport
	}
	wire, err = json.Marshal(cleanClientValue(value, clean, 0))
	if err != nil || len(wire) > 2*ClientMaxBytes {
		return report, nil, ErrInvalidClientReport
	}
	report = ClientReport{}
	dec = json.NewDecoder(bytes.NewReader(wire))
	dec.UseNumber()
	if err := dec.Decode(&report); err != nil {
		return report, nil, ErrInvalidClientReport
	}
	report.Category = boundCategory(report.Category)
	report.Note = clipRunes(report.Note, 500)
	wire, err = json.Marshal(report)
	return report, wire, err
}

func cleanClientValue(v any, clean func(string) string, depth int) any {
	if depth > 14 {
		return nil
	}
	switch x := v.(type) {
	case map[string]any:
		for key, val := range x {
			if depth == 0 && key == "category" {
				continue
			}
			normalized := strings.Map(func(r rune) rune {
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					return unicode.ToLower(r)
				}
				return -1
			}, key)
			if strings.Contains(normalized, "origin") || normalized == "sourcelabel" || normalized == "sourcename" ||
				(depth > 0 && (normalized == "auth" || normalized != "code" && normalized != "tag" && logredact.Sensitive(key))) ||
				(depth > 1 && clean(key) != key) {
				delete(x, key)
				continue
			}
			x[key] = cleanClientValue(val, clean, depth+1)
		}
	case []any:
		x = keepLatest(x, 500)
		for i := range x {
			x[i] = cleanClientValue(x[i], clean, depth+1)
		}
		return x
	case string:
		return clean(x)
	}
	return v
}

func keepLatest[T any](items []T, limit int) []T {
	return items[max(0, len(items)-limit):]
}

func clipRunes(s string, limit int) string {
	for i := range s {
		if limit == 0 {
			return s[:i]
		}
		limit--
	}
	return s
}

func clientClip(s string, limit int, clean func(string) string) string {
	return clipRunes(clean(s), limit)
}

var (
	clientURL        = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*:)?//[^\s"'<>\x60]+|\bmagnet:\?[^\s"'<>\x60]+`)
	clientEncodedURL = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*%3a%2f%2f|magnet%3a%3f)[^\s"'<>\x60]+`)
	clientQuery      = regexp.MustCompile(`[?#][^\s"'<>\x60]*`)
	clientAuth       = regexp.MustCompile(`(?i)\b(?:proxy[-_ ]?authorization|authorization|auth|cookies?|set-cookie|[a-z0-9_-]*token|api[-_ ]?key|password|credentials?)["']?\s*[:=][^\r\n]*|\b(?:basic|bearer)\s+[^\s,;"']+`)
	clientOrigin     = regexp.MustCompile(`(?i)\b(?:[a-z]+[ _-]?)?(?:origin(?:[ _-]?(?:label|name|host|url|id))?|source[ _-]?(?:label|name))["']?\s*[:=][^\r\n]*`)
	clientSecretPath = regexp.MustCompile(`(?i)(/(?:vela/v0/(?:images|download|read|themes)|sessions/media)/)[^/\s]+`)
)

func clientPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return logredact.Mask
	}
	if u.Path == "" {
		return "/"
	}
	return u.Path
}

func redactClientText(s string, names []string, uses []secretUse) string {
	// Scrub URL credentials while the host and encoded path are still intact.
	s = redactString(s, uses)
	s = clientURL.ReplaceAllStringFunc(s, clientPath)
	s = clientEncodedURL.ReplaceAllStringFunc(s, func(raw string) string {
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			return logredact.Mask
		}
		return clientPath(redactString(decoded, uses))
	})
	s = clientQuery.ReplaceAllString(s, "")
	for range 3 {
		decoded, err := url.PathUnescape(s)
		if err != nil || decoded == s {
			break
		}
		s = decoded
	}
	s = clientAuth.ReplaceAllString(s, logredact.Mask)
	s = clientOrigin.ReplaceAllString(s, logredact.Mask)
	s = clientURL.ReplaceAllStringFunc(redactString(s, uses), clientPath)
	s = clientQuery.ReplaceAllString(s, "")
	s = clientSecretPath.ReplaceAllString(s, "${1}"+logredact.Mask)
	lower := strings.ToLower(s)
	for _, name := range names {
		if delimitedContains(lower, name) {
			return logredact.Mask
		}
	}
	return s
}

func latestClientError(report ClientReport) (string, string) {
	var at time.Time
	var class, code string
	for _, entry := range report.Playback {
		if entry.Error == nil {
			continue
		}
		t, _ := time.Parse(time.RFC3339Nano, entry.At)
		if t.Before(at) {
			continue
		}
		at, class = t, entry.Error.Class
		code = ""
		switch v := entry.Error.Code.(type) {
		case string:
			code = v
		case json.Number:
			code = v.String()
		}
	}
	return clipRunes(class, 100), clipRunes(code, 100)
}
