package silo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type strictStartCapture struct {
	stream           frontend.StreamRequest
	planned, opened  int
	started, stopped int
}

func newStrictStart(t *testing.T, viewer *frontend.Viewer, decision string, startErr error) (*instance, *strictStartCapture) {
	t.Helper()
	capture := &strictStartCapture{}
	sessions := frontendtest.Sessions{
		PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			capture.planned++
			return frontend.PlayPlan{
				ID: "plan",
				Media: frontend.MediaInfo{Container: "mp4", Duration: time.Hour, Streams: []frontend.StreamInfo{
					{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Type: "audio", Index: 1, Codec: "aac", Channels: 2},
				}},
				Decision: frontend.Decision{Kind: frontend.DecisionKind(decision), VideoCopy: true, AudioCopy: true, AudioStream: 1},
			}, nil
		},
		OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			capture.opened++
			return frontend.Session{ID: "session"}, nil
		},
		StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, r frontend.StreamRequest) (string, error) {
			capture.started++
			capture.stream = r
			if startErr != nil {
				return "", startErr
			}
			return "/sessions/media/session/grant/file", nil
		},
		StopFunc: func(context.Context, frontend.SessionAccess, string) error {
			capture.stopped++
			return nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:       testDeviceIdentity(frontendtest.Identity{}, viewer),
		Sessions:       sessions,
		SourceOffers:   testSourceOffers{},
		VersionHandles: testVersionHandles{},
		Capabilities: frontendtest.Capabilities{BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{Client: frontend.ClientCaps{VideoCodecs: req.Device.VideoCodecs}}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*instance), capture
}

func strictStart(t *testing.T, inst *instance, features []string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"protocol_version":3,"file_id":"101","profile_id":"7","installation_id":"` + inst.installationID() + `","playback_attempt_id":"attempt","client_features":[` + quoted(features) + `],"client_capabilities":{"codecs_video":["h264"]}}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Silo-Device-Id", "tv")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	return w
}

func quoted(values []string) string {
	out := make([]string, len(values))
	for n, value := range values {
		out[n] = `"` + value + `"`
	}
	return strings.Join(out, ",")
}

func TestPlaybackCapabilitiesAdvertisesDirectDeliveryOnly(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	call := func(cfg func() frontend.HostConfig) string {
		t.Helper()
		inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
			Identity: testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
				return viewer, nil
			}}, viewer),
			Sessions:     testScopedMedia{frontendtest.Sessions{}},
			Capabilities: frontendtest.Capabilities{},
			HostConfig:   cfg,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v2/playback/capabilities", nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("capabilities %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	on := frontend.HostConfig{}
	on.Debrid.DirectToClient = true
	if body := call(func() frontend.HostConfig { return on }); !strings.Contains(body, `"ether_direct_delivery_only_v1"`) {
		t.Fatalf("capability missing with direct delivery on: %s", body)
	}
	if body := call(func() frontend.HostConfig { return frontend.HostConfig{} }); strings.Contains(body, `"ether_direct_delivery_only_v1"`) {
		t.Fatalf("capability advertised with direct delivery off: %s", body)
	}
}

func TestStrictStartPassesModeAndMarksURL(t *testing.T) {
	inst, capture := newStrictStart(t, &frontend.Viewer{ID: 7, IsOwner: true}, "directplay", nil)
	w := strictStart(t, inst, []string{etherDirectDeliveryOnlyFeature})
	if w.Code != http.StatusCreated {
		t.Fatalf("start %d %s", w.Code, w.Body.String())
	}
	if !capture.stream.RequireProviderRedirect || capture.stream.Format != frontend.StreamDirect {
		t.Fatalf("stream request %+v", capture.stream)
	}
	var doc struct {
		Plan struct {
			Stream struct {
				URL string `json:"url"`
			} `json:"stream"`
		} `json:"playback_plan"`
	}
	if json.Unmarshal(w.Body.Bytes(), &doc) != nil || doc.Plan.Stream.URL != "/api/v2/stream/session?ether_delivery=redirect_only" {
		t.Fatalf("stream url %q body %s", doc.Plan.Stream.URL, w.Body.String())
	}
}

func TestOrdinaryStartKeepsItsRoute(t *testing.T) {
	inst, capture := newStrictStart(t, &frontend.Viewer{ID: 7, IsOwner: true}, "directplay", nil)
	w := strictStart(t, inst, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("start %d %s", w.Code, w.Body.String())
	}
	if capture.stream.RequireProviderRedirect {
		t.Fatal("ordinary start opted into strict delivery")
	}
	if !strings.Contains(w.Body.String(), `"url":"/api/v2/stream/session"`) {
		t.Fatalf("ordinary url changed: %s", w.Body.String())
	}
}

func TestStrictStartDeniesBeforePlanning(t *testing.T) {
	inst, capture := newStrictStart(t, &frontend.Viewer{ID: 7}, "directplay", nil)
	w := strictStart(t, inst, []string{etherDirectDeliveryOnlyFeature})
	if w.Code != http.StatusForbidden || capture.planned != 0 || capture.started != 0 {
		t.Fatalf("non-owner start %d planned=%d started=%d body=%s", w.Code, capture.planned, capture.started, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"code":"direct_delivery_unavailable"`) || !strings.Contains(w.Body.String(), `"reason":"owner_required"`) {
		t.Fatalf("non-owner problem %s", w.Body.String())
	}
}

func TestStrictStartRejectsPlannedConversion(t *testing.T) {
	inst, capture := newStrictStart(t, &frontend.Viewer{ID: 7, IsOwner: true}, "transcode", nil)
	w := strictStart(t, inst, []string{etherDirectDeliveryOnlyFeature})
	if w.Code != http.StatusConflict || capture.opened != 0 || capture.started != 0 {
		t.Fatalf("conversion start %d opened=%d started=%d body=%s", w.Code, capture.opened, capture.started, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"reason":"original_file_required"`) {
		t.Fatalf("conversion problem %s", w.Body.String())
	}
}

func TestStrictStartMapsBrokerRefusal(t *testing.T) {
	inst, capture := newStrictStart(t, &frontend.Viewer{ID: 7, IsOwner: true}, "directplay", &frontend.DirectDeliveryUnavailableError{Reason: frontend.DirectDeliveryProviderUnavailable})
	w := strictStart(t, inst, []string{etherDirectDeliveryOnlyFeature})
	if w.Code != http.StatusConflict || capture.stopped != 1 {
		t.Fatalf("broker refusal %d stopped=%d body=%s", w.Code, capture.stopped, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"code":"direct_delivery_unavailable"`) || !strings.Contains(w.Body.String(), `"reason":"provider_unavailable"`) {
		t.Fatalf("broker refusal problem %s", w.Body.String())
	}
}
