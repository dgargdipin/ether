package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestBroadcastOpeningReadsCommittedChannelBeforeLineupRefresh(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	channel, err := s.SaveChannel(ctx, testChannel())
	if err != nil {
		t.Fatal(err)
	}
	viewer := core.User{ID: 1, IsOwner: true}
	ss := &session{info: SessionInfo{Channel: channel}, user: viewer}

	if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	tags := []any{(*broadcastPolicyTag)(nil)}
	opening, err := s.readBroadcastPolicy(ctx, ss, &viewer, true)
	if err != nil || !s.broadcastTagsAllowed(opening, ss, tags) {
		t.Fatalf("a lineup revision alone blocked an enabled channel: %v", err)
	}

	// Another node can commit a channel edit without publishing this node's
	// in-memory lineup. Keep that gap open while the new tune reads policy.
	channel.Enabled = false
	raw, err := marshalStoredChannel(channel)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE livetv_channels SET data=? WHERE id=?`, raw, channel.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	opening, err = s.readBroadcastPolicy(ctx, ss, &viewer, true)
	if err != nil {
		t.Fatalf("cold tune could not check the committed channel: %v", err)
	}
	if s.broadcastTagsAllowed(opening, ss, tags) {
		t.Fatal("cold tune used the stale enabled channel")
	}
}

func TestOwnerPreviewPlaysThroughTheOwnerAPI(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\nvariant/720.m3u8\n")
		case "/live/variant/720.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg1.ts\n")
		case "/live/variant/seg1.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			fmt.Fprint(w, "TSDATA")
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	tc := &compatibilityTranscoder{info: core.MediaInfo{Container: "hls", Duration: time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1280, Height: 720},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Default: true},
	}}}
	s := testService(t, Options{HTTPClient: up.Client(), Transcoder: tc})
	c, err := s.SaveChannel(context.Background(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/live/master.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}

	var p PreviewSession
	if code := ownerJSON(t, s, "POST", "/channels/"+c.ID+"/play", "", &p); code != 200 {
		t.Fatalf("play: %d", code)
	}
	if p.ID == "" || p.Playlist != "sessions/"+p.ID+"/index.m3u8" || p.ActiveSourceName == "" {
		t.Fatalf("preview session: %+v", p)
	}
	// Mounted like the admin API: nested URIs must land back under this mount.
	master := httptest.NewRecorder()
	h := http.StripPrefix("/ether/api/livetv", s.Handler())
	h.ServeHTTP(master, httptest.NewRequest("GET", "/ether/api/livetv/"+p.Playlist, nil))
	body := master.Body.String()
	if master.Code != 200 || strings.Contains(body, "/0/") || strings.Contains(body, up.URL) {
		t.Fatalf("master playlist: %d %s", master.Code, body)
	}
	segment := ""
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "/ether/api/livetv/sessions/"+p.ID+"/relay/") {
			segment = strings.TrimPrefix(line, "/ether/api/livetv")
		}
	}
	if segment == "" || strings.Contains(body, "STREAM-INF") {
		t.Fatalf("owned playlist not rewritten onto the owner API: %s", body)
	}
	if seg := get(segment); seg.Code != 200 || seg.Body.String() != "TSDATA" {
		t.Fatalf("segment: %d %q", seg.Code, seg.Body.String())
	}

	if code := ownerJSON(t, s, "DELETE", "/sessions/"+p.ID, "", nil); code != 200 {
		t.Fatalf("stop: %d", code)
	}
	if rec := get("/" + p.Playlist); rec.Code == 200 {
		t.Fatal("stopped preview still serves its playlist")
	}
}

func TestOwnerPreviewExplainsDisabledChannel(t *testing.T) {
	s := testService(t, Options{})
	c, err := s.SaveChannel(context.Background(), Channel{Name: "Disabled", Number: "1", Kind: "iptv", StreamURL: "https://example.invalid/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		language, want string
	}{
		{"en", "This channel is off air. Enable “On air”"},
		{"fr-CA,fr;q=0.9,en;q=0.8", "Cette chaîne n’est pas à l’antenne. Activez « À l’antenne »"},
	} {
		req := httptest.NewRequest("POST", "/channels/"+c.ID+"/play", nil)
		req.Header.Set("Accept-Language", tc.language)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) || strings.Contains(rec.Body.String(), "example.invalid") {
			t.Fatalf("disabled preview for %s: %d %s", tc.language, rec.Code, rec.Body.String())
		}
	}
}

func TestPreviewProbeErrorsDescribeStageWithoutProviderData(t *testing.T) {
	for _, tc := range []struct {
		stage string
		err   error
		want  string
	}{
		{"input_sniff", context.DeadlineExceeded, "start of the stream"},
		{"probe", context.DeadlineExceeded, "took too long"},
		{"probe", fmt.Errorf("secret-provider-url"), "could not identify"},
	} {
		msg := Diagnose(tc.stage, tc.err).Error()
		if !strings.Contains(msg, tc.want) || strings.Contains(msg, "secret") {
			t.Fatalf("unexpected message: %s", msg)
		}
	}
}
