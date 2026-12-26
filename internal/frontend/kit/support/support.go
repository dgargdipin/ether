// Package support connects frontend requests to the owner's bounded
// diagnostics recorder. Bodies are sampled only for bound devices.
package support

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/go-chi/chi/v5/middleware"
)

type subject struct {
	user   *frontend.Viewer
	device frontend.Device
}
type bag struct {
	mu        sync.Mutex
	value     subject
	receipt   diagnostics.Event
	sessionID string
}
type bagKey struct{}

// SeenRequest binds an authenticated device only when Wrap is observing the request.
func SeenRequest(r *http.Request, rec *diagnostics.Recorder, protocol string, user *frontend.Viewer, device frontend.Device) {
	if _, ok := r.Context().Value(bagKey{}).(*bag); ok {
		Seen(r, rec, protocol, user, device)
	}
}

// BindSession links the request evidence to a session the adapter has already
// opened or verified belongs to the authenticated device.
func BindSession(r *http.Request, id string) {
	if b, ok := r.Context().Value(bagKey{}).(*bag); ok {
		b.mu.Lock()
		b.sessionID = id
		b.mu.Unlock()
	}
}

// RequestDeviceKey returns the support key only for a verified viewer and device.
func RequestDeviceKey(r *http.Request, protocol frontend.Protocol) string {
	if b, ok := r.Context().Value(bagKey{}).(*bag); ok {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.value.user != nil && b.value.device.ID != "" {
			return frontend.PlaybackClientID(protocol, b.value.device.ID)
		}
	}
	return ""
}

// Sighting feeds the owner device picker without retaining request data.
func Sighting(rec *diagnostics.Recorder, protocol string, device frontend.Device) {
	if rec == nil || device.ID == "" {
		return
	}
	rec.Observe(diagnostics.Event{Kind: diagnostics.KindDevice, DeviceKey: frontend.PlaybackClientID(frontend.Protocol(protocol), device.ID), Product: device.Product, Platform: device.Platform, DeviceName: device.DeviceName, AppVersion: device.Version})
}

// Seen is called only after the adapter has authenticated the viewer and
// checked its device binding. Raw credentials never cross this interface.
func Seen(r *http.Request, rec *diagnostics.Recorder, protocol string, user *frontend.Viewer, device frontend.Device) {
	if rec == nil || user == nil {
		return
	}
	if device.ID != "" {
		rec.Observe(diagnostics.Event{Kind: diagnostics.KindDevice, Protocol: protocol, DeviceKey: frontend.PlaybackClientID(frontend.Protocol(protocol), device.ID), ViewerID: user.ID, Product: device.Product, Platform: device.Platform, DeviceName: device.DeviceName, AppVersion: device.Version})
	}
	if b, ok := r.Context().Value(bagKey{}).(*bag); ok {
		b.mu.Lock()
		b.value = subject{user: user, device: device}
		receipt := b.receipt
		b.receipt = diagnostics.Event{}
		b.mu.Unlock()
		if receipt.Kind != "" {
			receipt.ViewerID = user.ID
			if device.ID != "" {
				receipt.DeviceKey = frontend.PlaybackClientID(frontend.Protocol(protocol), device.ID)
			}
			rec.ObservePlayback(receipt)
		}
	}
}

type sample struct {
	buf       bytes.Buffer
	truncated bool
}

func (s *sample) Write(p []byte) (int, error) {
	const limit = 1 << 20
	available := limit - s.buf.Len()
	if available < len(p) {
		s.truncated = true
	}
	if available > 0 {
		n := len(p)
		if n > available {
			n = available
		}
		_, _ = s.buf.Write(p[:n])
	}
	return len(p), nil
}

// Wrap observes playback outside an active recording. Authentication and
// the device binding are checked before a response can be sampled.
func Wrap(rec *diagnostics.Recorder, protocol string, authenticate func(*http.Request) (*frontend.Viewer, frontend.Device), safePath func(string) string, next http.Handler) http.Handler {
	if rec == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recording := rec.Recording()
		playbackRoute := diagnostics.PlaybackTrafficRoute(protocol, r.URL.Path)
		if !recording && playbackRoute == "" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		b := &bag{}
		r = r.WithContext(context.WithValue(r.Context(), bagKey{}, b))
		var viewer *frontend.Viewer
		var d frontend.Device
		var attempt string
		if playbackRoute != "" {
			attempt = rand.Text()
		}
		mediaBrowser := protocol == "emby" || protocol == "jellyfin"
		if recording || mediaBrowser {
			// Media Browser has already authenticated its principal in the
			// outer middleware. Its callback only checks the viewer scope.
			viewer, d = authenticate(r)
		}
		if !recording {
			b.receipt = diagnostics.Event{
				Time: start, Kind: diagnostics.KindRequestStarted, Protocol: protocol, Method: r.Method, Route: playbackRoute,
				AttemptKey: attempt,
			}
			if playbackRoute == "/sessions/lazy/*" || (mediaBrowser && viewer == nil) {
				rec.ObservePlayback(b.receipt)
				b.receipt = diagnostics.Event{}
			}
		}
		if viewer != nil {
			Seen(r, rec, protocol, viewer, d)
		}
		path := playbackRoute
		if recording && (protocol != "stremio" || playbackRoute == "") {
			path = safePath(r.URL.Path)
		}
		ev := diagnostics.Event{Protocol: protocol, Method: r.Method, Route: path, AttemptKey: attempt}
		if recording && playbackRoute != "" {
			receipt := ev
			receipt.Time, receipt.Kind = start, diagnostics.KindRequestStarted
			if viewer != nil {
				receipt.ViewerID = viewer.ID
				if d.ID != "" {
					receipt.DeviceKey = frontend.PlaybackClientID(frontend.Protocol(protocol), d.ID)
				}
			} else {
				receipt.Route = playbackRoute
			}
			rec.Observe(receipt)
		}
		sampleBody := recording && viewer != nil && d.ID != "" && sampleable(protocol, r) && rec.BeginSample(frontend.PlaybackClientID(frontend.Protocol(protocol), d.ID))
		if sampleBody {
			defer rec.EndSample()
		}
		sw := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		var data sample
		if sampleBody {
			sw.Tee(&data)
		}
		next.ServeHTTP(sw, r)
		b.mu.Lock()
		subject := b.value
		pending := b.receipt
		sessionID := b.sessionID
		b.mu.Unlock()
		if pending.Kind != "" {
			rec.ObservePlayback(pending)
		}
		if (subject.user == nil || subject.device.ID == "") && playbackRoute == "" {
			return
		}
		ev.Time, ev.Kind = time.Now(), diagnostics.KindRequest
		ev.Status, ev.Bytes, ev.Duration = sw.Status(), int64(sw.BytesWritten()), time.Since(start)
		ev.Cancelled = r.Context().Err() != nil
		if subject.user != nil {
			ev.ViewerID = subject.user.ID
		}
		if subject.user != nil && subject.device.ID != "" {
			d := subject.device
			ev.DeviceKey = frontend.PlaybackClientID(frontend.Protocol(protocol), d.ID)
			if recording {
				ev.SessionKey = sessionID
				ev.Product, ev.Platform, ev.DeviceName, ev.Device, ev.AppVersion = d.Product, d.Platform, d.DeviceName, d.Client, d.Version
				ev.Username = subject.user.Username
				ev.Query = diagnostics.SafeQuery(r.URL.Query())
			}
		} else {
			ev.Route = playbackRoute
		}
		if ev.Status == 0 {
			ev.Status = http.StatusOK
			if ev.Cancelled {
				ev.Status = 499
			}
		}
		if stats := store.QueryStatsFrom(r.Context()); stats != nil {
			ev.DBQueries = stats.Queries()
			ev.DBTime = stats.DBTime()
		}
		if !recording {
			rec.ObservePlayback(ev)
			return
		}
		// A response sample is usable only when its pre-auth claim was verified.
		if sampleBody && d.ID == subject.device.ID && viewer != nil && viewer.ID == subject.user.ID {
			ev.Response = summarize(data.buf.Bytes(), data.truncated, sw.Header().Get("Content-Encoding"))
			if ev.Response == nil && sw.Header().Get("X-Application-Error-Code") == "NoCompatibleStream" {
				ev.Response = &diagnostics.ResponseSummary{Decision: "failed", ErrorCode: "NoCompatibleStream"}
			}
		}
		rec.Observe(ev)
	})
}

func sampleable(protocol string, r *http.Request) bool {
	p := strings.ToLower(r.URL.Path)
	if protocol == "vela" {
		return r.Method == http.MethodPost && p == "/vela/v0/playback"
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return false
	}
	for _, skip := range []string{"/images/", "/image/", "/videos/", "/audio/", "/sessions/", "/download", "/auth/keys", "/users/new", "/password"} {
		if strings.Contains(p, skip) {
			return false
		}
	}
	if protocol != "stremio" && strings.Contains(p, "/stream/") {
		return false
	}
	return true
}

func summarize(raw []byte, truncated bool, encoding string) *diagnostics.ResponseSummary {
	if truncated {
		return &diagnostics.ResponseSummary{BodyIncomplete: true, Truncated: true}
	}
	raw, ok := DecodeResponseBody(raw, encoding)
	if !ok {
		return &diagnostics.ResponseSummary{BodyIncomplete: true, Truncated: true}
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		switch strings.TrimSpace(string(raw)) {
		case "Playback unavailable", "Selected track unavailable", "Track source unavailable":
			return &diagnostics.ResponseSummary{Decision: "failed", ErrorCode: strings.TrimSpace(string(raw))}
		}
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) != nil || list == nil {
			return nil
		}
		doc = map[string]json.RawMessage{"items": raw}
	}
	out := &diagnostics.ResponseSummary{}
	matched := false
	if raw, ok := doc["ErrorCode"]; ok {
		var code string
		if json.Unmarshal(raw, &code) == nil && code == "NoCompatibleStream" {
			out.ErrorCode = code
			matched = true
		}
	}
	if raw, ok := doc["detail"]; ok {
		var detail string
		if json.Unmarshal(raw, &detail) == nil && len(detail) <= 512 {
			out.Error = detail
			matched = true
		}
	}
	if raw, ok := doc["Chapters"]; ok {
		var chapters []json.RawMessage
		if json.Unmarshal(raw, &chapters) == nil && chapters != nil {
			count := len(chapters)
			out.ChapterCount = &count
			matched = true
		}
	}
	if raw, ok := doc["MediaSources"]; ok {
		var sources []struct {
			DirectPlay   bool `json:"SupportsDirectPlay"`
			DirectStream bool `json:"SupportsDirectStream"`
			Transcode    bool `json:"SupportsTranscoding"`
		}
		if json.Unmarshal(raw, &sources) == nil && sources != nil {
			matched = true
			out.Size = new(len(sources))
			out.ItemCount = new(len(sources))
			if len(sources) > 0 {
				switch {
				case sources[0].DirectPlay:
					out.Decision = "direct play offered"
				case sources[0].DirectStream:
					out.Decision = "direct stream offered"
				case sources[0].Transcode:
					out.Decision = "transcode offered"
				}
			}
		}
	}
	if raw, ok := doc["playback_plan"]; ok {
		var plan struct {
			Delivery string `json:"delivery"`
		}
		if json.Unmarshal(raw, &plan) == nil {
			switch plan.Delivery {
			case "original_http", "server_transcode_hls", "server_remux_hls":
				out.Decision = plan.Delivery
				matched = true
			}
		}
	}
	var list []json.RawMessage
	for _, key := range []string{"Items", "items", "metas", "streams", "results", "playlists"} {
		if v, ok := doc[key]; ok {
			var items []json.RawMessage
			if json.Unmarshal(v, &items) == nil && items != nil {
				list = items
				break
			}
		}
	}
	if raw, ok := doc["page"]; ok {
		var page struct {
			HasMore *bool `json:"has_more"`
		}
		if json.Unmarshal(raw, &page) == nil {
			out.More = page.HasMore
		}
	}
	for _, key := range []string{"TotalRecordCount", "totalRecordCount", "total"} {
		if raw, ok := doc[key]; ok {
			var n *int
			if json.Unmarshal(raw, &n) == nil && n != nil {
				out.TotalSize = n
				break
			}
		}
	}
	if list == nil {
		if matched || out.TotalSize != nil || out.More != nil {
			return out
		}
		return nil
	}
	out.Size, out.ItemCount = new(len(list)), new(len(list))
	for _, raw := range list {
		var item struct {
			Name  string            `json:"Name"`
			Title string            `json:"title"`
			ID    string            `json:"id"`
			Type  string            `json:"section_type"`
			Items []json.RawMessage `json:"items"`
		}
		if json.Unmarshal(raw, &item) == nil {
			title := item.Name
			if title == "" {
				title = item.Title
			}
			if title != "" {
				out.Items = append(out.Items, title)
			}
			if item.Items != nil {
				hub := diagnostics.HubSummary{Identifier: item.ID, Title: title, Type: item.Type, Size: new(len(item.Items)), ItemCount: new(len(item.Items))}
				for _, child := range item.Items {
					var c struct {
						Name  string `json:"name"`
						Title string `json:"title"`
					}
					if json.Unmarshal(child, &c) == nil {
						if c.Title != "" {
							hub.Items = append(hub.Items, c.Title)
						} else if c.Name != "" {
							hub.Items = append(hub.Items, c.Name)
						}
					}
				}
				out.Hubs = append(out.Hubs, hub)
			}
		}
	}
	projected := out.LimitSamples()
	return &projected
}

// DecodeResponseBody decodes a captured response, bounding decompressed gzip
// payloads so diagnostic capture cannot expand them beyond one MiB.
func DecodeResponseBody(raw []byte, encoding string) ([]byte, bool) {
	if !strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
		return raw, true
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, false
	}
	defer gz.Close()
	decoded, err := io.ReadAll(io.LimitReader(gz, (1<<20)+1))
	return decoded, err == nil && len(decoded) <= 1<<20
}
