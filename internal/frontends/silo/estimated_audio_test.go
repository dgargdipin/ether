package silo

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// An unprobed version lists its known audio languages by name alone, and a
// position picked from that list starts playback in that language even when a
// probe has replaced the list with the file's differently ordered tracks.
func TestEstimatedAudioPickSurvivesProbe(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	key := frontend.RatingKey(1000000000000001)
	estimate := frontend.MediaInfo{Estimated: true, Streams: []frontend.StreamInfo{
		{Type: "video", Codec: "h264", Height: 1080},
		{Type: "audio", Index: 1, Language: "en", Codec: "eac3", Channels: 6, ChannelLayout: "5.1", BitrateKbps: 640, Default: true},
		{Type: "audio", Index: 2, Language: "eng", Codec: "aac"},
		{Type: "audio", Index: 3},
		{Type: "audio", Index: 4, Language: "fre", Codec: "eac3", Title: "guess"},
	}}
	probed := frontend.MediaInfo{Container: "mp4", Duration: time.Minute, Size: 123, Streams: []frontend.StreamInfo{
		{Type: "video", Codec: "h264", Height: 1080},
		{Type: "audio", Index: 1, Language: "ger", Codec: "aac", Channels: 2, Default: true},
		{Type: "audio", Index: 2, Language: "fre", Codec: "aac", Channels: 2},
		{Type: "audio", Index: 3, Language: "eng", Codec: "aac", Channels: 2},
	}}
	media := estimate
	preferred := []string{"fr"}
	issued := map[string]frontend.SourceOffer{}
	offers := testSourceOffers{issue: func(_ frontend.VersionScope, targets []frontend.SourceOfferTarget) ([]frontend.SourceOffer, error) {
		out := make([]frontend.SourceOffer, len(targets))
		for n, target := range targets {
			for _, offer := range issued {
				if offer.Target == target {
					out[n] = offer
				}
			}
			if out[n].ID == "" {
				out[n] = frontend.SourceOffer{ID: strconv.Itoa(101 + len(issued)), Target: target}
				issued[out[n].ID] = out[n]
			}
		}
		return out, nil
	}, resolve: func(_ frontend.VersionScope, id string) (frontend.SourceOffer, error) {
		if offer, ok := issued[id]; ok {
			return offer, nil
		}
		return frontend.SourceOffer{}, frontend.ErrSourceGone
	}}
	var intent frontend.PlayIntent
	sessions := frontendtest.Sessions{
		PlanFunc: func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
			intent = req.Intent
			return frontend.PlayPlan{ID: "plan", Media: probed, Decision: frontend.Decision{Kind: frontend.DecisionDirectPlay}}, nil
		},
		OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "session"}, nil
		},
		StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
			return "/sessions/media/session/grant/file", nil
		},
	}
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Released: time.Unix(10000, 0)}, Versions: []frontend.Version{{ID: "release", Media: media}}}, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:   testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer),
		Experience: exp, Sessions: sessions, SourceOffers: offers, VersionHandles: testVersionHandles{},
		Capabilities: frontendtest.Capabilities{}, PickAudio: frontend.PickAudio,
		AudioOrder: func([]string, string, string, bool) []string { return preferred },
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	type version struct {
		FileID    string           `json:"file_id"`
		Audio     []map[string]any `json:"audio_tracks"`
		Effective *int             `json:"effective_audio_track_index"`
	}
	detail := func() version {
		t.Helper()
		w := call("GET", "/api/v2/catalog/items/"+ids.RatingKeyGUID(key), "")
		var body struct {
			Versions []version `json:"versions"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); w.Code != 200 || err != nil || len(body.Versions) != 1 {
			t.Fatalf("detail %d %v %s", w.Code, err, w.Body.String())
		}
		return body.Versions[0]
	}
	start := func(id string, position int) {
		t.Helper()
		intent = frontend.PlayIntent{}
		w := call("POST", "/api/v2/playback/start", `{"protocol_version":3,"file_id":"`+id+`","profile_id":"7","installation_id":"`+inst.(*instance).installationID()+`","playback_attempt_id":"attempt","audio_track_index":`+strconv.Itoa(position)+`}`)
		if w.Code != 201 {
			t.Fatalf("start %d %s", w.Code, w.Body.String())
		}
	}

	before := detail()
	if want := []map[string]any{{"language": "en"}, {"language": "fr"}}; !reflect.DeepEqual(before.Audio, want) {
		t.Fatalf("estimated tracks = %v, want %v", before.Audio, want)
	}
	if before.Effective == nil || *before.Effective != 1 {
		t.Fatalf("effective estimate = %v, want the viewer's French", before.Effective)
	}
	// None of the viewer's languages is listed: name no default, or clients
	// would send the first language back as if the viewer had chosen it.
	preferred = []string{"ja"}
	if got := detail(); got.Effective != nil {
		t.Fatalf("effective estimate = %d without a preferred language", *got.Effective)
	}

	media = probed // the probe finishes between the detail page and Play
	after := detail()
	if after.FileID == before.FileID || len(after.Audio) != 3 {
		t.Fatalf("probed version = %+v, before %+v", after, before)
	}
	start(before.FileID, 1)
	if intent.AudioOrdinal != nil || intent.AudioLanguage != "fr" || intent.AudioSet {
		t.Fatalf("estimated pick = %+v, want French by language", intent)
	}
	start(before.FileID, 9)
	if intent.AudioOrdinal != nil || intent.AudioLanguage != "" {
		t.Fatalf("position outside the estimate = %+v, want no choice", intent)
	}
	start(after.FileID, 1)
	if intent.AudioOrdinal == nil || *intent.AudioOrdinal != 1 || intent.AudioLanguage != "" {
		t.Fatalf("probed pick = %+v, want the exact track", intent)
	}
}
