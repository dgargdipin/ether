package vela

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type catchUpHandoffFake struct {
	*frontendtest.CatchUpLive
	brokerLive   *mvBrokerLiveFake
	archiveCount int
	archiveGone  atomic.Bool
}

type handoffEventRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w handoffEventRecorder) Write(p []byte) (int, error) {
	defer w.cancel()
	return w.ResponseRecorder.Write(p)
}

func (f *catchUpHandoffFake) StartCatchUp(ctx context.Context, v *frontend.Viewer, req frontend.CatchUpRequest, caps frontend.ClientCaps, device string) (frontend.CatchUpInfo, error) {
	info, err := f.CatchUpLive.StartCatchUp(ctx, v, req, caps, device)
	f.archiveCount++
	if f.archiveCount > 1 {
		// Like the real host, the next Start over supersedes the live tune.
		_ = f.brokerLive.Stop(ctx, v, "live-2")
	}
	info.ID = fmt.Sprintf("archive-%d", f.archiveCount)
	info.StartOver, info.ProgrammeEnd = req.StartOver, info.End
	f.archiveGone.Store(false)
	return info, err
}

func (f *catchUpHandoffFake) TuneWithSession(ctx context.Context, v *frontend.Viewer, channel string, caps frontend.ClientCaps, device string) (frontend.LiveTVSessionInfo, error) {
	f.archiveGone.Store(true)
	id, err := f.brokerLive.Tune(ctx, v, channel, caps, device)
	return frontend.LiveTVSessionInfo{ID: id, Channel: frontend.LiveTVChannel{ID: channel, Name: "News channel"}}, err
}

func (f *catchUpHandoffFake) Session(context.Context, string, *frontend.Viewer) (frontend.LiveTVSessionInfo, error) {
	return frontend.LiveTVSessionInfo{}, nil
}

func (f *catchUpHandoffFake) TouchLiveSession(ctx context.Context, v *frontend.Viewer, id string) error {
	if strings.HasPrefix(id, "archive-") {
		if f.archiveGone.Load() {
			return frontend.ErrNotFound
		}
		return nil
	}
	return f.brokerLive.TouchLiveSession(ctx, v, id)
}

func (f *catchUpHandoffFake) CatchUpLiveWindow(ctx context.Context, id string) (frontend.LiveWindow, error) {
	return f.brokerLive.LiveWindow(ctx, id)
}

func (f *catchUpHandoffFake) ServeLiveSessionMedia(w http.ResponseWriter, r *http.Request, _ *frontend.Viewer, id, file string) {
	if id != "live-2" || f.brokerLive.count() != 1 {
		http.Error(w, "wrong live tune", http.StatusBadGateway)
		return
	}
	switch file {
	case "index.m3u8":
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nrelay/25.m4s\n")
	case "relay/25.m4s":
		_, _ = io.WriteString(w, "live-2 segment")
	default:
		http.NotFound(w, r)
	}
}

func TestStartOverGoLiveKeepsOneTune(t *testing.T) {
	brokerLive := newMVBrokerLiveFake()
	window := frontend.LiveWindow{
		Anchor:          frontend.LiveAnchor{MediaSequence: 25, WindowStartSeconds: 96},
		LiveEdgeSeconds: 100, TimeshiftMinutes: 60,
	}
	brokerLive.windows["live-1"], brokerLive.windows["live-2"] = window, window
	live := &catchUpHandoffFake{CatchUpLive: frontendtest.NewCatchUpLive(), brokerLive: brokerLive}
	h, _ := newVelaLiveHarness(t, brokerLive, live)

	var requestNumber int
	newRequest := func(method, path string, payload object) *http.Request {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		target := path
		if !strings.HasPrefix(path, "/sessions/media/") {
			target = "/vela/v0" + path
		}
		r := httptest.NewRequest(method, target, bytes.NewReader(body))
		requestNumber++
		r.Header.Set("Idempotency-Key", strconv.Itoa(requestNumber))
		r.Header.Set("Authorization", "Bearer tok-1")
		r.Header.Set("X-Vela-Device-Id", "web-1")
		r.Header.Set("X-Vela-Version", "0.2.45")
		return r
	}
	request := func(method, path string, payload object, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, newRequest(method, path, payload))
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		return w
	}
	decode := func(w *httptest.ResponseRecorder) object {
		t.Helper()
		var doc object
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	pathFor := func(plan object) map[string]any {
		t.Helper()
		path := plan["paths"].([]any)[0].(map[string]any)
		if path["id"] != plan["selectedPathId"] {
			t.Fatalf("unexpected selected path: %v", plan)
		}
		return path
	}
	play := object{"channelId": live.Item.Programme.ChannelID, "client": object{
		"device": object{"id": "web-1", "platform": "web"}, "mse": true,
		"containers": []string{"mp4"}, "videoCodecs": []string{"h264"}, "audioCodecs": []string{"aac"},
	}}
	plain := decode(request("POST", "/playback", play, 200))
	command := func(plan object, kind string, status int) object {
		t.Helper()
		return decode(request("POST", "/sessions/"+plan["sessionId"].(string)+"/commands", object{
			"kind": kind, "sourceGeneration": plan["sourceGeneration"], "seekGeneration": plan["seekGeneration"],
		}, status))
	}
	command(plain, "stop", 200)

	play["programmeId"], play["from"] = live.Item.Programme.ID, "start"
	archive := decode(request("POST", "/playback", play, 200))
	oldURL := pathFor(archive)["url"].(string)
	request("GET", oldURL, nil, 200)

	// The old tune has already been superseded inside Tune. A 404 here makes
	// Vela recover the old archive, which stops the freshly created live tune.
	brokerLive.onTune = func(id, _ string, caps frontend.ClientCaps) {
		if id != "live-2" || caps.ClientID != frontend.PlaybackClientID("vela", "web-1") {
			t.Fatalf("unexpected handoff tune %s for client %q", id, caps.ClientID)
		}
		request("POST", "/sessions/"+archive["sessionId"].(string)+"/observations", object{
			"sourceGeneration": archive["sourceGeneration"], "seekGeneration": archive["seekGeneration"],
			"sequence": 1, "positionSeconds": 2100, "selectedPathId": archive["selectedPathId"], "state": "playing",
		}, 200)
	}
	atLive := command(archive, "goLive", 200)
	if atLive["sessionId"] != archive["sessionId"] || atLive["title"] != "News channel" ||
		atLive["sourceGeneration"] != float64(2) || atLive["seekGeneration"] != float64(2) || atLive["catchUp"] != nil {
		t.Fatalf("unexpected Go live plan: %v", atLive)
	}
	for _, field := range []string{"live", "channelId", "positionSeconds", "selectedPathId"} {
		if !reflect.DeepEqual(atLive[field], plain[field]) {
			t.Fatalf("%s after Go live = %v, plain live = %v", field, atLive[field], plain[field])
		}
	}
	snapshot := decode(request("GET", "/sessions/"+atLive["sessionId"].(string), nil, 200))
	if !reflect.DeepEqual(snapshot["plan"], map[string]any(atLive)) {
		t.Fatalf("snapshot differs from Go live response: %v", snapshot["plan"])
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := handoffEventRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	eventRequest := newRequest("GET", "/sessions/"+atLive["sessionId"].(string)+"/events?cursor=1", nil)
	h.ServeHTTP(events, eventRequest.WithContext(ctx))
	_, eventJSON, _ := strings.Cut(events.Body.String(), "\ndata: ")
	eventJSON, _, _ = strings.Cut(eventJSON, "\n")
	var event object
	if err := json.Unmarshal([]byte(eventJSON), &event); err != nil || event["type"] != "plan" ||
		!reflect.DeepEqual(event["plan"], map[string]any(atLive)) {
		t.Fatalf("published plan differs from Go live response: %s", events.Body.String())
	}
	if atLive["positionSeconds"] != float64(100) || atLive["live"].(map[string]any)["behindLiveSeconds"] != float64(0) {
		t.Fatalf("Go live did not land at the live edge: %v", atLive)
	}
	path := pathFor(atLive)
	for _, field := range []string{"transport", "kind", "timelineOriginSeconds"} {
		if path[field] != pathFor(plain)[field] {
			t.Fatalf("unexpected Go live path %s: %v", field, path)
		}
	}
	liveURL := path["url"].(string)
	playlist := request("GET", liveURL, nil, 200)
	base, err := url.Parse(liveURL)
	if err != nil {
		t.Fatal(err)
	}
	segmentURI := strings.Split(strings.TrimSpace(playlist.Body.String()), "\n")[2]
	segment, err := base.Parse(segmentURI)
	if err != nil {
		t.Fatal(err)
	}
	if got := request("GET", segment.String(), nil, 200).Body.String(); got != "live-2 segment" {
		t.Fatalf("handoff segment: %q", got)
	}
	if brokerLive.seq != 2 || brokerLive.count() != 1 {
		t.Fatalf("expected one Go live tune after the plain tune, got %d total", brokerLive.seq)
	}
	request("GET", oldURL, nil, 404)
	stale := command(archive, "pause", 409)["error"].(map[string]any)
	if stale["code"] != "stale_generation" || !reflect.DeepEqual(stale["currentGenerations"], map[string]any{
		"sourceGeneration": atLive["sourceGeneration"], "seekGeneration": atLive["seekGeneration"],
	}) {
		t.Fatalf("unexpected stale-generation response: %v", stale)
	}
	command(atLive, "pause", 200)

	again := decode(request("POST", "/playback", play, 200))
	if again["live"].(map[string]any)["mode"] != "startOver" || brokerLive.count() != 0 {
		t.Fatalf("second Start over failed to replace live: %v", again)
	}
	request("GET", pathFor(again)["url"].(string), nil, 200)
}
