package vela

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type grantQuota struct{ frontend.ViewerPolicy }

func (grantQuota) OfflineDownloadReceipt(context.Context, *frontend.Viewer, string) (frontend.OfflineDownloadBinding, error) {
	return frontend.OfflineDownloadBinding{}, nil
}

func (grantQuota) AdmitOfflineDownload(context.Context, *frontend.Viewer, frontend.RatingKey, string, frontend.OfflineDownloadBinding, string, int64) (frontend.DownloadLimitDecision, error) {
	return frontend.DownloadLimitDecision{Allowed: true}, nil
}

func (grantQuota) RemainingDailyDownloads(context.Context, *frontend.Viewer) (int, int, bool) {
	return 0, 0, false
}

type grantOpener struct {
	declared *frontend.OriginalPlaybackCapabilities
	media    frontend.MediaInfo
}

func (o *grantOpener) ReleaseBlocked(context.Context, string) (bool, error) { return false, nil }

const grantSubtitle = "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nExample\n"

type grantSubtitleCatalog struct {
	frontend.SubtitleCatalog
	t *testing.T
}

func (f grantSubtitleCatalog) CachedDownloadSidecars(_ context.Context, title *frontend.Title, viewer *frontend.Viewer, source *frontend.OfflineDownloadSource) []frontend.StreamInfo {
	f.t.Helper()
	if title.Key != core.EpisodeKey(1, 1, 2) || viewer.ID != 1 || source.Release != "selected-release" {
		f.t.Fatal("subtitle lookup was not scoped to the download's title, viewer and source")
	}
	return []frontend.StreamInfo{
		{Index: 4, Type: "subtitle", Codec: "srt", Language: "fra", External: true, ExternalURL: "ether-subtitle:local"},
		{Index: 5, Type: "subtitle", Codec: "srt", External: true, ExternalURL: "https://invalid.example/unavailable"},
	}
}

func (f grantSubtitleCatalog) OpenFormatFrom(id, format, source string) (io.ReadCloser, string, error) {
	f.t.Helper()
	if id != "ether-subtitle:local" || format != "vtt" || source != "selected-release" {
		f.t.Fatal("request opened a subtitle outside the granted representation")
	}
	return io.NopCloser(strings.NewReader(grantSubtitle)), "vtt", nil
}

func (o *grantOpener) OpenOfflineDownload(_ context.Context, _ *frontend.Viewer, _ *frontend.Title, _ frontend.ClientCaps, _ string, declared *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	o.declared = declared
	return &frontend.OfflineDownloadSource{
		ReaderAt: strings.NewReader("video"), Release: "selected-release", Name: "episode.mkv",
		Size: 5, ETag: `"selected-file"`, Media: o.media,
	}, nil
}

func TestDownloadGrantClientDeclaration(t *testing.T) {
	item := core.EpisodeKey(1, 1, 2)
	declaration := func(audio string) client {
		return client{
			Device:          device{ID: "download-device"},
			SubtitleFormats: []string{"ass"},
			OriginalPlayback: &frontend.OriginalPlaybackCapabilities{
				Version: 1, Range: true, DemuxContainers: []string{"mkv"},
				VideoDecoders: []string{"h264"}, AudioDecoders: []string{audio},
			},
		}
	}
	for _, tc := range []struct {
		name, requestAudio, negotiatedAudio, wantAudio string
	}{
		{name: "request declaration on cold cache", requestAudio: "eac3", wantAudio: "eac3"},
		{name: "cached declaration for existing client", negotiatedAudio: "ac3", wantAudio: "ac3"},
		{name: "request takes precedence", requestAudio: "eac3", negotiatedAudio: "ac3", wantAudio: "eac3"},
		{name: "no declaration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opener := &grantOpener{media: frontend.MediaInfo{Container: "mkv", Duration: time.Minute, Streams: []frontend.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true},
				{Index: 2, Type: "subtitle", Codec: "ass", Language: "eng", Forced: true},
				{Index: 3, Type: "subtitle", Codec: "pgs"},
			}}}
			now := time.Unix(1_700_000_000, 0)
			i := &instance{mux: http.NewServeMux(), host: frontend.Host{
				Identity: identityFake{}, ViewerPolicy: grantQuota{}, OfflineDownloads: opener,
				Capabilities: frontendtest.Capabilities{},
				Now:          func() time.Time { return now },
				Subtitles:    grantSubtitleCatalog{t: t},
				SkipMarkers: skipMarkersFake{key: item, ranges: []frontend.MarkerRange{
					{Type: "intro", StartMS: 1000, EndMS: 3000},
					{Type: "credits", StartMS: 58000, EndMS: 60000, Final: true},
				}},
				HostConfig: func() frontend.HostConfig {
					var cfg frontend.HostConfig
					cfg.Downloads.Enabled, cfg.Downloads.AllowFriends = true, true
					return cfg
				},
				Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: core.TypeEpisode}}, nil
				}},
			}}
			t.Cleanup(i.downloads.close)
			i.routes()
			body := object{"idempotencyKey": "episode-download"}
			if tc.requestAudio != "" {
				body["client"] = declaration(tc.requestAudio)
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			id := ids.RatingKeyGUID(item)
			r := httptest.NewRequest("POST", "/vela/v0/titles/"+id+"/download", bytes.NewReader(raw))
			r.Header.Set("Authorization", "Bearer access")
			r.Header.Set("X-Vela-Device-Id", "download-device")
			if tc.negotiatedAudio != "" {
				i.rememberNegotiatedClient(r, declaration(tc.negotiatedAudio))
			}
			w := httptest.NewRecorder()
			i.Handler().ServeHTTP(w, r)
			if tc.wantAudio == "" {
				var refusal struct {
					Error struct{ Code, Message string }
				}
				if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusConflict || refusal.Error.Code != "capabilities_unknown" ||
					!strings.HasSuffix(refusal.Error.Message, ".") || opener.declared != nil {
					t.Fatalf("wanted capabilities_unknown before opening a source, got %d %s", w.Code, w.Body)
				}
				return
			}
			if w.Code != http.StatusOK || !opener.declared.Valid() || !reflect.DeepEqual(opener.declared.AudioDecoders, []string{tc.wantAudio}) {
				t.Fatalf("wanted grant with %s declaration, got %d %s", tc.wantAudio, w.Code, w.Body)
			}
			var grant downloadGrant
			if err := json.Unmarshal(w.Body.Bytes(), &grant); err != nil {
				t.Fatal(err)
			}
			// These are source indices and delivery facts from the opened file.
			wantAudio := []object{{"id": "1", "streamIndex": float64(1), "kind": "audio", "codec": "eac3", "language": "eng", "name": "", "channels": float64(6), "default": true, "forced": false}}
			wantSubs := []object{{"id": "2", "streamIndex": float64(2), "kind": "subtitle", "codec": "ass", "language": "eng", "name": "", "default": false, "forced": true, "delivery": map[string]any{"kind": "embedded"}}}
			subtitleURL := grant.URL + "/subtitles/4.vtt"
			wantSubs = append(wantSubs, object{
				"id": "4", "streamIndex": float64(4), "kind": "subtitle", "codec": "webvtt", "language": "fra",
				"name": "", "default": false, "forced": false, "url": subtitleURL,
				"delivery": map[string]any{"kind": "external", "format": "webvtt", "url": subtitleURL},
			})
			wantMarkers := []object{
				{"kind": "intro", "startSeconds": float64(1), "endSeconds": float64(3)},
				{"kind": "credits", "startSeconds": float64(58), "endSeconds": float64(60), "final": true},
			}
			if !reflect.DeepEqual(grant.AudioTracks, wantAudio) || !reflect.DeepEqual(grant.SubtitleTracks, wantSubs) ||
				grant.Container != "mkv" || grant.Chapters == nil || grant.OriginalVideo["codec"] != "h264" ||
				grant.SourceID != "\"selected-file\"" || !reflect.DeepEqual(grant.Markers, wantMarkers) {
				t.Fatalf("unexpected original file metadata: %s", w.Body)
			}
			request := func(method, url string, status int) *httptest.ResponseRecorder {
				t.Helper()
				w := httptest.NewRecorder()
				i.Handler().ServeHTTP(w, httptest.NewRequest(method, url, nil))
				if w.Code != status {
					t.Fatalf("%s %s returned %d, want %d", method, url, w.Code, status)
				}
				return w
			}
			if got := request("GET", subtitleURL, http.StatusOK); got.Body.String() != grantSubtitle ||
				got.Header().Get("Content-Type") != "text/vtt; charset=utf-8" {
				t.Fatalf("unexpected sidecar response: %s", got.Body)
			}
			if got := request("HEAD", subtitleURL, http.StatusOK); got.Body.Len() != 0 || got.Header().Get("Content-Length") == "" {
				t.Fatal("HEAD must return sidecar headers without a body")
			}
			request("GET", grant.URL+"/subtitles/5.vtt", http.StatusNotFound)
			request("GET", "/vela/v0/download/unknown/subtitles/4.vtt", http.StatusNotFound)
			now = grant.ExpiresAt
			request("GET", subtitleURL, http.StatusNotFound)
			request("GET", grant.URL, http.StatusNotFound)
		})
	}
}

// receiptQuota keeps one viewer's receipts like the safety store: a new
// receipt is dated, a replay must match, and a rebind must name the current
// ETag of an unpinned receipt that has not rebound yet. A rebind records the
// release it replaced. HandleIssued is stored on a new receipt and on a
// replay before the rebind, and the rebind keeps it. charges counts new
// receipts and rebinds; rebound, when set, runs after a rebind is stored,
// and admitting, when set, runs before an admission.
type receiptQuota struct {
	grantQuota
	mu        sync.Mutex
	receipts  map[string]frontend.OfflineDownloadBinding
	expected  []string
	charges   int
	rebound   func(frontend.OfflineDownloadBinding)
	admitting func(b frontend.OfflineDownloadBinding, expected string)
}

func (q *receiptQuota) OfflineDownloadReceipt(_ context.Context, _ *frontend.Viewer, receipt string) (frontend.OfflineDownloadBinding, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.receipts[receipt], nil
}

func (q *receiptQuota) AdmitOfflineDownload(_ context.Context, _ *frontend.Viewer, _ frontend.RatingKey, receipt string, b frontend.OfflineDownloadBinding, expected string, _ int64) (frontend.DownloadLimitDecision, error) {
	if q.admitting != nil {
		q.admitting(b, expected)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expected = append(q.expected, expected)
	old := q.receipts[receipt]
	issued := b.HandleIssued && old.PreviousRelease == ""
	if old.ETag != "" {
		b.Day, b.PreviousRelease, b.HandleIssued = old.Day, old.PreviousRelease, old.HandleIssued
	}
	switch {
	case old.ETag == "":
		b.Day = "2026-11-28"
		q.charges++
	case old == b:
		b.HandleIssued = old.HandleIssued || issued
	case expected == "" || expected != old.ETag || old.VersionID != "" || old.Day == "" || old.PreviousRelease != "":
		return frontend.DownloadLimitDecision{}, frontend.ErrSourceChanged
	default:
		b.PreviousRelease = old.Release
		q.charges++
		if q.rebound != nil {
			defer q.rebound(b)
		}
	}
	q.receipts[receipt] = b
	return frontend.DownloadLimitDecision{Allowed: true}, nil
}

// listedHandles derives one handle per release (and per configured slot,
// such as frontend.KindAutoVersionID) and resolves those it offers. A
// release in uuids gets that UUID as its handle, matched in any case and
// with or without hyphens like the real handles; resolveErr fails every
// resolution.
type listedHandles struct {
	frontend.VersionHandles
	offers     []string
	uuids      map[string]string
	resolveErr error
}

func (h listedHandles) ListedHandle(_ frontend.VersionScope, _ frontend.RatingKey, release string) string {
	if id, ok := h.uuids[release]; ok {
		return id
	}
	return "listed-" + release
}

func (listedHandles) ResolveListed(context.Context, frontend.VersionScope, frontend.RatingKey, string) (frontend.VersionTarget, error) {
	return frontend.VersionTarget{}, frontend.ErrNotFound
}

func (h listedHandles) ResolveOfflineVersion(_ context.Context, _ frontend.VersionScope, item frontend.RatingKey, handle string) (frontend.VersionTarget, error) {
	if h.resolveErr != nil {
		return frontend.VersionTarget{}, h.resolveErr
	}
	for _, release := range h.offers {
		if id, ok := h.uuids[release]; ok && strings.ReplaceAll(strings.ToLower(handle), "-", "") == strings.ReplaceAll(id, "-", "") {
			return frontend.VersionTarget{Item: item, Release: release}, nil
		}
		if handle == "listed-"+release {
			return frontend.VersionTarget{Item: item, Release: release}, nil
		}
	}
	return frontend.VersionTarget{}, frontend.ErrNotFound
}

// retryOpener serves each release's file and records which release every
// open asked for. Auto ("" or the Auto slot) opens auto.
type retryOpener struct {
	auto     string
	openErr  error
	blocked  map[string]bool
	blockErr error
	opens    []string
}

func (o *retryOpener) OpenOfflineDownload(_ context.Context, _ *frontend.Viewer, _ *frontend.Title, _ frontend.ClientCaps, release string, _ *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	o.opens = append(o.opens, release)
	if o.openErr != nil {
		return nil, o.openErr
	}
	if frontend.IsAutoVersionSelector(release) {
		release = o.auto
	}
	return &frontend.OfflineDownloadSource{ReaderAt: strings.NewReader("video"), Release: release, Name: "movie.mkv", Size: 5, ETag: `"` + release + `"`}, nil
}

func (o *retryOpener) ReleaseBlocked(_ context.Context, release string) (bool, error) {
	return o.blocked[release], o.blockErr
}

func TestDownloadGrantRetryRebindsUnpinnedBlockedRelease(t *testing.T) {
	item := core.MovieKey(7)
	dated := func(release, version string) frontend.OfflineDownloadBinding {
		return frontend.OfflineDownloadBinding{Release: release, VersionID: version, ETag: `"` + release + `"`, Day: "2026-11-27"}
	}
	// issued is an unpinned receipt that answered with its release's handle.
	issued := func(release string) frontend.OfflineDownloadBinding {
		b := dated(release, "")
		b.HandleIssued = true
		return b
	}
	rebound := func(release, previous string) frontend.OfflineDownloadBinding {
		b := dated(release, "")
		b.PreviousRelease = previous
		return b
	}
	issuedRebound := rebound("r2", "r1")
	issuedRebound.HandleIssued = true
	// autoHandle is the Auto slot's row in the version menu, the
	// selectedVersionId Vela sends when the viewer did not pick a version.
	autoHandle := "listed-" + frontend.KindAutoVersionID
	const autoUUID, r1UUID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", "1b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"
	slots := []string{frontend.KindAutoVersionID, "r1", "r2"}
	type step struct {
		version   string
		resend    bool   // send the versionId of the previous grant
		auto      string // Auto resolves to this release from this step on
		block     string // the release is blocklisted from this step on
		status    int
		code      string
		etag      string
		versionID string
		opens     []string
		expected  string
	}
	for _, tc := range []struct {
		name     string
		receipt  frontend.OfflineDownloadBinding
		offers   []string
		handles  listedHandles
		opener   retryOpener
		steps    []step
		receipts frontend.OfflineDownloadBinding
	}{
		{
			name:     "listed auto stores an empty version",
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{""}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28", HandleIssued: true},
		},
		{
			name:     "omitted version answers with the auto slot",
			offers:   slots,
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: autoHandle, opens: []string{""}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:   "auto slot handle is not a pin and survives a rebind",
			offers: slots,
			opener: retryOpener{auto: "r1", blocked: map[string]bool{}},
			steps: []step{
				{version: autoHandle, status: http.StatusOK, etag: `"r1"`, versionID: autoHandle, opens: []string{frontend.KindAutoVersionID}},
				{resend: true, auto: "r2", block: "r1", status: http.StatusOK, etag: `"r2"`, versionID: autoHandle, opens: []string{""}, expected: `"r1"`},
				{resend: true, status: http.StatusOK, etag: `"r2"`, versionID: autoHandle, opens: []string{"r2"}},
				{version: "listed-r2", status: http.StatusOK, etag: `"r2"`, versionID: autoHandle, opens: []string{"r2"}},
				{version: "listed-r1", status: http.StatusConflict, code: "version_changed"},
			},
			receipts: frontend.OfflineDownloadBinding{Release: "r2", ETag: `"r2"`, Day: "2026-11-28", PreviousRelease: "r1"},
		},
		{
			name:    "auto slot handle in another case or without hyphens",
			handles: listedHandles{offers: slots, uuids: map[string]string{frontend.KindAutoVersionID: autoUUID, "r1": r1UUID}},
			opener:  retryOpener{auto: "r1"},
			steps: []step{
				{version: strings.ToUpper(autoUUID), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{frontend.KindAutoVersionID}},
				{version: strings.ToUpper(autoUUID), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{"r1"}},
				{version: strings.ReplaceAll(autoUUID, "-", ""), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{"r1"}},
				{version: strings.ToUpper(strings.ReplaceAll(r1UUID, "-", "")), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{"r1"}},
			},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:     "title without an auto slot answers with the listed release",
			offers:   []string{"r1", "r2"},
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{""}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28", HandleIssued: true},
		},
		{
			name:    "auto slot lookup error fails a new grant before opening",
			handles: listedHandles{offers: slots, resolveErr: errors.New("database is locked")},
			opener:  retryOpener{auto: "r1"},
			steps:   []step{{status: http.StatusServiceUnavailable}},
		},
		{
			name:     "auto slot lookup error fails a replay before opening",
			receipt:  dated("r1", ""),
			handles:  listedHandles{offers: slots, resolveErr: errors.New("database is locked")},
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusServiceUnavailable}},
			receipts: dated("r1", ""),
		},
		{
			name:     "concrete handle stays a pin",
			offers:   slots,
			opener:   retryOpener{auto: "r2"},
			steps:    []step{{version: "listed-r1", status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{"r1"}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", VersionID: "listed-r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:     "pinned retry omits its version",
			receipt:  dated("r1", "pinned"),
			opener:   retryOpener{auto: "r2"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: "pinned", opens: []string{"r1"}}},
			receipts: dated("r1", "pinned"),
		},
		{
			name:    "healthy unpinned replay keeps release and etag",
			receipt: dated("r1", ""),
			opener:  retryOpener{auto: "r2"},
			steps: []step{
				{status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{"r1"}},
				{version: "listed-r1", status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{"r1"}},
				{version: autoHandle, status: http.StatusOK, etag: `"r1"`, versionID: autoHandle, opens: []string{"r1"}},
				{version: "listed-r2", status: http.StatusConflict, code: "version_changed"},
			},
			receipts: issued("r1"),
		},
		{
			name:    "unpinned blocked rebinds and then stays",
			receipt: dated("r1", ""),
			opener:  retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps: []step{
				{version: "listed-r1", status: http.StatusOK, etag: `"r2"`, versionID: "listed-r2", opens: []string{""}, expected: `"r1"`},
				{status: http.StatusOK, etag: `"r2"`, versionID: "listed-r2", opens: []string{"r2"}},
			},
			receipts: rebound("r2", "r1"),
		},
		{
			name:    "retry naming the replaced release after a lost response",
			receipt: issued("r1"),
			offers:  []string{"r1", "r2", "r3"},
			opener:  retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps: []step{
				{version: "listed-r1", status: http.StatusOK, etag: `"r2"`, versionID: "listed-r2", opens: []string{""}, expected: `"r1"`},
				{version: "listed-r1", status: http.StatusOK, etag: `"r2"`, versionID: "listed-r2", opens: []string{"r2"}},
				{version: "listed-r3", status: http.StatusConflict, code: "version_changed"},
				{version: "listed-r2", status: http.StatusOK, etag: `"r2"`, versionID: "listed-r2", opens: []string{"r2"}},
			},
			receipts: issuedRebound,
		},
		{
			name:     "rebound receipt whose replacement is blocked",
			receipt:  issuedRebound,
			offers:   []string{"r1", "r2", "r3"},
			opener:   retryOpener{auto: "r3", blocked: map[string]bool{"r1": true, "r2": true}},
			steps:    []step{{version: "listed-r1", status: http.StatusConflict, code: "version_unavailable"}, {status: http.StatusConflict, code: "version_unavailable"}},
			receipts: issuedRebound,
		},
		{
			name:     "pinned receipt does not accept another release",
			receipt:  frontend.OfflineDownloadBinding{Release: "r2", VersionID: "listed-r2", ETag: `"r2"`, Day: "2026-11-27", PreviousRelease: "r1"},
			offers:   []string{"r1", "r2"},
			opener:   retryOpener{auto: "r2"},
			steps:    []step{{version: "listed-r1", status: http.StatusConflict, code: "version_changed"}},
			receipts: frontend.OfflineDownloadBinding{Release: "r2", VersionID: "listed-r2", ETag: `"r2"`, Day: "2026-11-27", PreviousRelease: "r1"},
		},
		{
			name:     "two blocked releases",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r2", blocked: map[string]bool{"r1": true, "r2": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable", opens: []string{""}}},
			receipts: dated("r1", ""),
		},
		{
			name:     "replacement is the blocked release",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r1", blocked: map[string]bool{"r1": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable", opens: []string{""}}},
			receipts: dated("r1", ""),
		},
		{
			name:     "pinned blocked with alternates",
			receipt:  dated("r1", "pinned"),
			opener:   retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable"}},
			receipts: dated("r1", "pinned"),
		},
		{
			name:   "initial concrete pin is blocked",
			offers: slots,
			opener: retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps:  []step{{version: "listed-r1", status: http.StatusConflict, code: "version_unavailable"}},
		},
		{
			name:     "undated receipt keeps exact replay",
			receipt:  frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`},
			opener:   retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable"}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`},
		},
		{
			name:     "transient open error does not switch",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r2", openErr: errors.New("upstream timeout")},
			steps:    []step{{status: http.StatusServiceUnavailable, opens: []string{"r1"}}},
			receipts: dated("r1", ""),
		},
		{
			name:     "blocklist lookup error",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r2", blockErr: errors.New("database is locked")},
			steps:    []step{{status: http.StatusServiceUnavailable}},
			receipts: dated("r1", ""),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{}}
			const idempotency = "movie-download"
			receipt := hashJSON([]string{item.String(), idempotency})
			if tc.receipt.ETag != "" {
				quota.receipts[receipt] = tc.receipt
			}
			opener := &tc.opener
			handles := tc.handles
			if handles.offers == nil {
				handles.offers = tc.offers
			}
			now := time.Unix(1_700_000_000, 0)
			i := &instance{mux: http.NewServeMux(), host: frontend.Host{
				Identity: identityFake{}, ViewerPolicy: quota, OfflineDownloads: opener,
				Capabilities: frontendtest.Capabilities{}, VersionHandles: handles,
				Now: func() time.Time { return now },
				HostConfig: func() frontend.HostConfig {
					var cfg frontend.HostConfig
					cfg.Downloads.Enabled, cfg.Downloads.AllowFriends = true, true
					return cfg
				},
				Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: core.TypeMovie}}, nil
				}},
			}}
			t.Cleanup(i.downloads.close)
			i.routes()
			previous := ""
			for n, st := range tc.steps {
				opener.opens, quota.expected = nil, nil
				if st.auto != "" {
					opener.auto = st.auto
				}
				if st.block != "" {
					opener.blocked[st.block] = true
				}
				if st.resend {
					st.version = previous
				}
				body := object{"idempotencyKey": idempotency, "client": client{
					Device: device{ID: "download-device"},
					OriginalPlayback: &frontend.OriginalPlaybackCapabilities{
						Version: 1, Range: true, DemuxContainers: []string{"mkv"}, VideoDecoders: []string{"h264"}, AudioDecoders: []string{"aac"},
					},
				}}
				if st.version != "" {
					body["versionId"] = st.version
				}
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest("POST", "/vela/v0/titles/"+ids.RatingKeyGUID(item)+"/download", bytes.NewReader(raw))
				r.Header.Set("Authorization", "Bearer access")
				r.Header.Set("X-Vela-Device-Id", "download-device")
				w := httptest.NewRecorder()
				i.Handler().ServeHTTP(w, r)
				if w.Code != st.status || !reflect.DeepEqual(opener.opens, st.opens) {
					t.Fatalf("step %d: %d %s after opening %q; want %d after opening %q", n, w.Code, w.Body, opener.opens, st.status, st.opens)
				}
				if st.code != "" {
					var refusal struct{ Error struct{ Code string } }
					if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || refusal.Error.Code != st.code {
						t.Fatalf("step %d: refusal %s, want %s", n, w.Body, st.code)
					}
				}
				if st.status != http.StatusOK {
					if quota.expected != nil {
						t.Fatalf("step %d: refused grant was admitted with expected ETags %q", n, quota.expected)
					}
					continue
				}
				var grant downloadGrant
				if err := json.Unmarshal(w.Body.Bytes(), &grant); err != nil {
					t.Fatal(err)
				}
				if grant.ETag != st.etag || grant.SourceID != st.etag || grant.VersionID != st.versionID || grant.ByteLength != 5 || grant.URL == "" {
					t.Fatalf("step %d: grant %s, want etag %s and version %q", n, w.Body, st.etag, st.versionID)
				}
				previous = grant.VersionID
				if !reflect.DeepEqual(quota.expected, []string{st.expected}) {
					t.Fatalf("step %d: admitted with expected ETags %q, want %q", n, quota.expected, st.expected)
				}
			}
			if got := quota.receipts[receipt]; got != tc.receipts {
				t.Fatalf("receipt = %+v, want %+v", got, tc.receipts)
			}
		})
	}
}

// retryGrants serves grants for one movie and receipt with the given quota,
// opener and listed handles (no Auto slot), on the clock *now.
func retryGrants(t *testing.T, quota *receiptQuota, opener frontend.OfflineDownloadSources, offers []string, now *time.Time) (*instance, func(version string) *httptest.ResponseRecorder) {
	t.Helper()
	i := &instance{mux: http.NewServeMux(), host: frontend.Host{
		Identity: identityFake{}, ViewerPolicy: quota, OfflineDownloads: opener,
		Capabilities: frontendtest.Capabilities{}, VersionHandles: listedHandles{offers: offers},
		Now: func() time.Time { return *now },
		HostConfig: func() frontend.HostConfig {
			var cfg frontend.HostConfig
			cfg.Downloads.Enabled, cfg.Downloads.AllowFriends = true, true
			return cfg
		},
		Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: core.TypeMovie}}, nil
		}},
	}}
	t.Cleanup(i.downloads.close)
	i.routes()
	return i, func(version string) *httptest.ResponseRecorder {
		body := object{"idempotencyKey": "movie-download", "client": client{
			Device: device{ID: "download-device"},
			OriginalPlayback: &frontend.OriginalPlaybackCapabilities{
				Version: 1, Range: true, DemuxContainers: []string{"mkv"}, VideoDecoders: []string{"h264"}, AudioDecoders: []string{"aac"},
			},
		}}
		if version != "" {
			body["versionId"] = version
		}
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/vela/v0/titles/"+ids.RatingKeyGUID(core.MovieKey(7))+"/download", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer access")
		r.Header.Set("X-Vela-Device-Id", "download-device")
		w := httptest.NewRecorder()
		i.Handler().ServeHTTP(w, r)
		return w
	}
}

func retryReceipt() string { return hashJSON([]string{core.MovieKey(7).String(), "movie-download"}) }

// candidateOpener opens an automatic request the way the playback manager
// fails over: it walks its candidates in order, passes over blocked ones and
// ones that fail to open, and returns the first that opens. opens records
// the release each call asked for, tried every candidate it attempted.
type candidateOpener struct {
	candidates []string
	failing    map[string]bool
	blocked    map[string]bool
	opens      []string
	tried      []string
}

func (o *candidateOpener) OpenOfflineDownload(_ context.Context, _ *frontend.Viewer, _ *frontend.Title, _ frontend.ClientCaps, release string, _ *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	o.opens = append(o.opens, release)
	for _, candidate := range o.candidates {
		if release != "" && candidate != release {
			continue
		}
		if release == "" && o.blocked[candidate] {
			continue
		}
		o.tried = append(o.tried, candidate)
		if o.failing[candidate] {
			continue
		}
		return &frontend.OfflineDownloadSource{ReaderAt: strings.NewReader("video"), Release: candidate, Name: "movie.mkv", Size: 5, ETag: `"` + candidate + `"`}, nil
	}
	return nil, frontend.ErrVersionUnavailable
}

func (o *candidateOpener) ReleaseBlocked(_ context.Context, release string) (bool, error) {
	return o.blocked[release], nil
}

// The opener chooses the replacement itself, past failing candidates, so it
// never hands back a blocked file. The receipt's history still stops a second
// rebind: once the replacement is blocked too, the grant is refused before
// anything is opened, though another candidate would open.
func TestDownloadGrantRebindsOnceWhateverTheOpenerReturns(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{}}
	opener := &candidateOpener{candidates: []string{"a", "x", "b", "y", "c"}, failing: map[string]bool{"x": true, "y": true}, blocked: map[string]bool{}}
	_, grant := retryGrants(t, quota, opener, []string{"a", "b", "c"}, &now)
	versionOf := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		var g downloadGrant
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &g) != nil {
			t.Fatalf("grant %d %s", w.Code, w.Body)
		}
		return g.VersionID + " " + g.ETag
	}
	if got := versionOf(grant("")); got != `listed-a "a"` {
		t.Fatalf("first grant = %s", got)
	}
	opener.blocked["a"] = true
	opener.opens, opener.tried = nil, nil
	if got := versionOf(grant("listed-a")); got != `listed-b "b"` || !reflect.DeepEqual(opener.tried, []string{"x", "b"}) {
		t.Fatalf("rebind = %s after trying %q", got, opener.tried)
	}
	if got := quota.receipts[retryReceipt()]; got.Release != "b" || got.PreviousRelease != "a" {
		t.Fatalf("rebound receipt = %+v", got)
	}
	opener.blocked["b"] = true
	opener.opens, opener.tried = nil, nil
	for _, version := range []string{"listed-b", "listed-a", ""} {
		w := grant(version)
		var refusal struct{ Error struct{ Code string } }
		if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Error.Code != "version_unavailable" || opener.opens != nil {
			t.Fatalf("grant %q with the replacement blocked = %d %s after opening %q; want version_unavailable before opening", version, w.Code, w.Body, opener.opens)
		}
	}
	if got := quota.receipts[retryReceipt()]; got.Release != "b" || got.PreviousRelease != "a" || quota.charges != 2 {
		t.Fatalf("receipt = %+v after %d charges", got, quota.charges)
	}
}

// A retry after a lost response resends the handle of the release it was
// granted before the rebind. It gets the current file, no new charge, and a
// ticket with its own expiry.
func TestDownloadGrantRetryAfterLostResponse(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	receipt := retryReceipt()
	quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{
		receipt: {Release: "r1", ETag: `"r1"`, Day: "2026-11-27", HandleIssued: true},
	}}
	opener := &retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}}
	i, grant := retryGrants(t, quota, opener, []string{"r1", "r2"}, &now)
	decode := func(w *httptest.ResponseRecorder) downloadGrant {
		t.Helper()
		var g downloadGrant
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &g) != nil || g.ETag != `"r2"` || g.VersionID != "listed-r2" {
			t.Fatalf("grant %d %s, want r2", w.Code, w.Body)
		}
		return g
	}
	lost := decode(grant("listed-r1"))
	now = now.Add(20 * time.Minute)
	retry := decode(grant("listed-r1"))
	if lost.URL == retry.URL || !retry.ExpiresAt.Equal(lost.ExpiresAt.Add(20*time.Minute)) {
		t.Fatalf("tickets %s until %s and %s until %s, want two with their own expiry", lost.URL, lost.ExpiresAt, retry.URL, retry.ExpiresAt)
	}
	if !reflect.DeepEqual(opener.opens, []string{"", "r2"}) || quota.charges != 1 {
		t.Fatalf("opened %q with %d charges, want the replacement once and one charge", opener.opens, quota.charges)
	}
	now = lost.ExpiresAt
	for url, status := range map[string]int{lost.URL: http.StatusNotFound, retry.URL: http.StatusOK} {
		w := httptest.NewRecorder()
		i.Handler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != status {
			t.Fatalf("GET %s at %s = %d, want %d", url, now, w.Code, status)
		}
	}
}

// raceOpener lets two automatic opens of a blocked receipt pick different
// replacements, holding both until each has picked. closed counts sources
// closed before their tickets were issued; blockErr fails the blocklist
// lookup of a release.
type raceOpener struct {
	mu              sync.Mutex
	picks           []string
	blocked         map[string]bool
	blockErr        map[string]error
	beforeExactOpen func(string) error
	opens           []string
	closed          int
	arrived         chan struct{}
	proceed         chan struct{}
}

func (o *raceOpener) OpenOfflineDownload(_ context.Context, _ *frontend.Viewer, _ *frontend.Title, _ frontend.ClientCaps, release string, _ *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	o.mu.Lock()
	o.opens = append(o.opens, release)
	if release == "" {
		release, o.picks = o.picks[0], o.picks[1:]
		o.mu.Unlock()
		o.arrived <- struct{}{}
		<-o.proceed
	} else {
		o.mu.Unlock()
		if o.beforeExactOpen != nil {
			if err := o.beforeExactOpen(release); err != nil {
				return nil, err
			}
		}
	}
	return &frontend.OfflineDownloadSource{ReaderAt: strings.NewReader("video"), Closer: closerFunc(func() error {
		o.mu.Lock()
		o.closed++
		o.mu.Unlock()
		return nil
	}), Release: release, Name: "movie.mkv", Size: 5, ETag: `"` + release + `"`}, nil
}

func (o *raceOpener) ReleaseBlocked(_ context.Context, release string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.blocked[release], o.blockErr[release]
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// Two retries of a blocked receipt race and open different replacements.
// The first to commit wins; the other discards its file and is answered with
// the winner's, with one charge and a ticket of its own.
func TestDownloadGrantRacingRetriesShareTheRebind(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	receipt := retryReceipt()
	quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{
		receipt: {Release: "r1", ETag: `"r1"`, Day: "2026-11-27", HandleIssued: true},
	}}
	opener := &raceOpener{picks: []string{"r2", "r3"}, blocked: map[string]bool{"r1": true}, arrived: make(chan struct{}, 2), proceed: make(chan struct{})}
	_, grant := retryGrants(t, quota, opener, []string{"r1", "r2", "r3"}, &now)
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- grant("listed-r1") }()
	}
	<-opener.arrived
	<-opener.arrived
	close(opener.proceed)
	var grants []downloadGrant
	for range 2 {
		w := <-results
		var g downloadGrant
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &g) != nil {
			t.Fatalf("racing grant %d %s", w.Code, w.Body)
		}
		grants = append(grants, g)
	}
	won := quota.receipts[receipt]
	if won.PreviousRelease != "r1" || quota.charges != 1 {
		t.Fatalf("receipt %+v after %d charges, want one rebind from r1", won, quota.charges)
	}
	for _, g := range grants {
		if g.ETag != won.ETag || g.VersionID != "listed-"+won.Release {
			t.Fatalf("grant %+v, want the winning %s", g, won.Release)
		}
	}
	if grants[0].URL == grants[1].URL {
		t.Fatal("racing grants share one ticket")
	}
	opener.mu.Lock()
	defer opener.mu.Unlock()
	if opener.closed != 1 || len(opener.opens) != 3 || opener.opens[2] != won.Release {
		t.Fatalf("opened %q and closed %d before issuing, want the loser to discard its file and open %s", opener.opens, opener.closed, won.Release)
	}
}

// A retry that lost the race is answered with the winner's file only while
// that file is not blocked itself: blocked after the winner's admission, the
// loser gets version_unavailable without opening anything more, and a failed
// lookup fails the grant.
func TestDownloadGrantRacingLoserChecksTheWinnersBlock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		block  func(o *raceOpener, release string)
		status int
		code   string
	}{
		{"blocked", func(o *raceOpener, release string) { o.blocked[release] = true }, http.StatusConflict, "version_unavailable"},
		{"lookup error", func(o *raceOpener, release string) { o.blockErr[release] = errors.New("database is locked") }, http.StatusServiceUnavailable, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			receipt := retryReceipt()
			quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{
				receipt: {Release: "r1", ETag: `"r1"`, Day: "2026-11-27", HandleIssued: true},
			}}
			opener := &raceOpener{picks: []string{"r2", "r3"}, blocked: map[string]bool{"r1": true}, blockErr: map[string]error{}, arrived: make(chan struct{}, 2), proceed: make(chan struct{})}
			quota.rebound = func(b frontend.OfflineDownloadBinding) {
				opener.mu.Lock()
				defer opener.mu.Unlock()
				tc.block(opener, b.Release)
			}
			_, grant := retryGrants(t, quota, opener, []string{"r1", "r2", "r3"}, &now)
			results := make(chan *httptest.ResponseRecorder, 2)
			for range 2 {
				go func() { results <- grant("") }()
			}
			<-opener.arrived
			<-opener.arrived
			close(opener.proceed)
			var ok, refused []*httptest.ResponseRecorder
			for range 2 {
				if w := <-results; w.Code == http.StatusOK {
					ok = append(ok, w)
				} else {
					refused = append(refused, w)
				}
			}
			won := quota.receipts[receipt]
			if len(ok) != 1 || len(refused) != 1 || won.PreviousRelease != "r1" || quota.charges != 1 {
				t.Fatalf("%d granted, %d refused, receipt %+v after %d charges; want the winner granted and the loser refused", len(ok), len(refused), won, quota.charges)
			}
			var refusal struct{ Error struct{ Code string } }
			if w := refused[0]; w.Code != tc.status || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Error.Code != tc.code && tc.code != "" {
				t.Fatalf("loser %d %s, want %d %s", w.Code, w.Body, tc.status, tc.code)
			}
			opener.mu.Lock()
			defer opener.mu.Unlock()
			if opener.closed != 1 || len(opener.opens) != 2 {
				t.Fatalf("opened %q and closed %d before issuing, want the loser to discard its file and open nothing more", opener.opens, opener.closed)
			}
		})
	}
}

// An exact replay that opened the receipt's file, then lost it to a rebind
// committed by another retry before its own admission, is answered with the
// winner's file once when the request still matches the rebound receipt: it
// discards its file and checks the winner's block first. A handle the
// receipt never issued gets version_changed.
func TestDownloadGrantReplayRacingARebind(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		issued      bool
		blockWinner bool
		openErr     error
		status      int
		code        string
		opens       []string
	}{
		{"issued handle", "listed-r1", true, false, nil, http.StatusOK, "", []string{"r1", "", "r2"}},
		{"no version", "", false, false, nil, http.StatusOK, "", []string{"r1", "", "r2"}},
		{"handle never issued", "listed-r1", false, false, nil, http.StatusConflict, "version_changed", []string{"r1", ""}},
		{"winner blocked", "listed-r1", true, true, nil, http.StatusConflict, "version_unavailable", []string{"r1", ""}},
		{"old release stops opening", "listed-r1", true, false, frontend.ErrSourceChanged, http.StatusOK, "", []string{"r1", "", "r2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			receipt := retryReceipt()
			quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{
				receipt: {Release: "r1", ETag: `"r1"`, Day: "2026-11-27", HandleIssued: tc.issued},
			}}
			proceed := make(chan struct{})
			opener := &raceOpener{picks: []string{"r2"}, blocked: map[string]bool{}, arrived: make(chan struct{}, 1), proceed: proceed}
			close(proceed)
			paused, resume := make(chan struct{}), make(chan struct{})
			wantClosed := 1
			if tc.openErr != nil {
				wantClosed = 0
				opener.beforeExactOpen = func(release string) error {
					if release != "r1" {
						return nil
					}
					close(paused)
					<-resume
					return tc.openErr
				}
			} else {
				quota.admitting = func(b frontend.OfflineDownloadBinding, expected string) {
					if b.Release == "r1" && expected == "" {
						close(paused)
						<-resume
					}
				}
			}
			quota.rebound = func(b frontend.OfflineDownloadBinding) {
				opener.mu.Lock()
				defer opener.mu.Unlock()
				opener.blocked[b.Release] = tc.blockWinner
			}
			_, grant := retryGrants(t, quota, opener, []string{"r1", "r2"}, &now)
			replay := make(chan *httptest.ResponseRecorder, 1)
			go func() { replay <- grant(tc.version) }()
			<-paused
			opener.mu.Lock()
			opener.blocked["r1"] = true
			opener.mu.Unlock()
			if w := grant(""); w.Code != http.StatusOK {
				t.Fatalf("rebinding grant %d %s", w.Code, w.Body)
			}
			close(resume)
			w := <-replay
			var g downloadGrant
			var refusal struct{ Error struct{ Code string } }
			if w.Code != tc.status ||
				tc.status == http.StatusOK && (json.Unmarshal(w.Body.Bytes(), &g) != nil || g.ETag != `"r2"` || g.VersionID != "listed-r2") ||
				tc.status != http.StatusOK && (json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Error.Code != tc.code) {
				t.Fatalf("replay %d %s, want %d %s", w.Code, w.Body, tc.status, tc.code)
			}
			if got := quota.receipts[receipt]; got.Release != "r2" || got.PreviousRelease != "r1" || got.HandleIssued != tc.issued || quota.charges != 1 {
				t.Fatalf("receipt %+v after %d charges, want one rebind from r1", got, quota.charges)
			}
			opener.mu.Lock()
			defer opener.mu.Unlock()
			if !reflect.DeepEqual(opener.opens, tc.opens) || opener.closed != wantClosed {
				t.Fatalf("opened %q and closed %d before issuing, want %q and %d closes", opener.opens, opener.closed, tc.opens, wantClosed)
			}
		})
	}
}

// handle_issued records what a grant returned: with no version handles
// mounted the grant omits versionId and leaves it unset, and the first
// replay that returns the release's own handle sets it.
func TestDownloadGrantRecordsOnlyAReturnedHandle(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{}}
	opener := &retryOpener{auto: "r1", blocked: map[string]bool{}}
	i, grant := retryGrants(t, quota, opener, []string{"r1"}, &now)
	i.host.VersionHandles = nil
	for n, want := range []struct {
		versionID string
		issued    bool
	}{{"", false}, {"", false}, {"listed-r1", true}} {
		if n == 2 {
			i.host.VersionHandles = listedHandles{offers: []string{"r1"}}
		}
		w := grant("")
		var g downloadGrant
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &g) != nil || g.VersionID != want.versionID || g.ETag != `"r1"` {
			t.Fatalf("grant %d: %d %s, want versionId %q", n, w.Code, w.Body, want.versionID)
		}
		if got := quota.receipts[retryReceipt()]; got.HandleIssued != want.issued {
			t.Fatalf("grant %d: receipt %+v, want handle_issued %v", n, got, want.issued)
		}
	}
	if quota.charges != 1 {
		t.Fatalf("%d charges, want one", quota.charges)
	}
}

// Whether a rebound receipt accepts its previous release's handle depends
// on what the receipt answered with, not on today's menu: a handle it issued
// still works after the owner adds an Auto slot, and one it never issued
// stays refused after the slot goes away.
func TestDownloadGrantRetryIdentityFollowsTheIssuedHandle(t *testing.T) {
	autoHandle := "listed-" + frontend.KindAutoVersionID
	withSlot, withoutSlot := []string{frontend.KindAutoVersionID, "r1", "r2", "r3"}, []string{"r1", "r2", "r3"}
	type step struct {
		version   string
		offers    []string // the menu from this step on
		status    int
		code      string
		versionID string
		etag      string
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"issued handle survives an added auto slot", []step{
			{offers: withoutSlot, status: http.StatusOK, versionID: "listed-r1", etag: `"r1"`},
			{version: "listed-r1", status: http.StatusOK, versionID: "listed-r2", etag: `"r2"`}, // the response is lost
			{version: "listed-r1", offers: withSlot, status: http.StatusOK, versionID: autoHandle, etag: `"r2"`},
			{version: "listed-r3", status: http.StatusConflict, code: "version_changed"},
		}},
		{"never issued handle stays refused after the slot goes", []step{
			{offers: withSlot, status: http.StatusOK, versionID: autoHandle, etag: `"r1"`},
			{version: autoHandle, status: http.StatusOK, versionID: autoHandle, etag: `"r2"`},
			{version: "listed-r1", offers: withoutSlot, status: http.StatusConflict, code: "version_changed"},
			{version: "listed-r3", status: http.StatusConflict, code: "version_changed"},
			{version: "listed-r2", status: http.StatusOK, versionID: "listed-r2", etag: `"r2"`},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{}}
			opener := &retryOpener{auto: "r1", blocked: map[string]bool{}}
			i, grant := retryGrants(t, quota, opener, nil, &now)
			for n, st := range tc.steps {
				if st.offers != nil {
					i.host.VersionHandles = listedHandles{offers: st.offers}
				}
				if n == 1 {
					opener.auto, opener.blocked["r1"] = "r2", true
				}
				w := grant(st.version)
				var g downloadGrant
				var refusal struct{ Error struct{ Code string } }
				if w.Code != st.status ||
					st.status == http.StatusOK && (json.Unmarshal(w.Body.Bytes(), &g) != nil || g.VersionID != st.versionID || g.ETag != st.etag) ||
					st.status != http.StatusOK && (json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Error.Code != st.code) {
					t.Fatalf("step %d %q: %d %s; want %d %s%s %s", n, st.version, w.Code, w.Body, st.status, st.code, st.versionID, st.etag)
				}
			}
			if got := quota.receipts[retryReceipt()]; got.Release != "r2" || got.PreviousRelease != "r1" || quota.charges != 2 {
				t.Fatalf("receipt %+v after %d charges, want one admission and one rebind", got, quota.charges)
			}
		})
	}
}
