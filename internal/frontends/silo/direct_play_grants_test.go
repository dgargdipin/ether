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

type directPlayBase = frontendtest.Sessions

type directPlayTestSessions struct {
	directPlayBase
	available bool
	issues    int
	renews    int
	issue     func(context.Context, frontend.DirectPlayGrantRequest) (frontend.DirectPlayGrant, error)
	renew     func(context.Context, frontend.DirectPlayRenewRequest) (frontend.DirectPlayGrant, error)
}

func (s *directPlayTestSessions) IssueDirectPlayGrant(ctx context.Context, req frontend.DirectPlayGrantRequest) (frontend.DirectPlayGrant, error) {
	s.issues++
	if s.issue != nil {
		return s.issue(ctx, req)
	}
	return frontend.DirectPlayGrant{}, nil
}

func (s *directPlayTestSessions) RenewDirectPlayGrant(ctx context.Context, req frontend.DirectPlayRenewRequest) (frontend.DirectPlayGrant, error) {
	s.renews++
	if s.renew != nil {
		return s.renew(ctx, req)
	}
	return frontend.DirectPlayGrant{}, nil
}

func (s *directPlayTestSessions) DirectPlayGrantsAvailable() bool { return s.available }

func (s *directPlayTestSessions) ServeMediaAccess(http.ResponseWriter, *http.Request, frontend.SessionAccess) {
}

func directPlayTestGrant(selection, itemID string) frontend.DirectPlayGrant {
	server := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	return frontend.DirectPlayGrant{
		Revision:         1,
		GrantID:          "g_opaque",
		Kind:             "direct_original",
		Selection:        selection,
		ItemID:           itemID,
		EditionID:        "ed_opaque",
		RepresentationID: "rep_opaque",
		ByteLength:       48219384721,
		StrongETag:       `"a13fc921b7"`,
		ContentEncoding:  "identity",
		MediaURL:         "https://approved-media.example/signed-resource",
		ExpiresAt:        server.Add(15 * time.Minute),
		ServerTime:       server,
		RenewalHandle:    "rh_opaque",
	}
}

func mountDirectPlayGrantTest(t *testing.T, viewer *frontend.Viewer, sessions frontend.Sessions, offers frontend.SourceOffers, directToClient bool) *instance {
	t.Helper()
	host := frontend.Host{
		Identity: testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return viewer, nil
		}}, viewer),
		Sessions:     sessions,
		SourceOffers: offers,
		Capabilities: frontendtest.Capabilities{BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{Client: frontend.ClientCaps{Protocol: "silo", VideoCodecs: req.Device.VideoCodecs}}, nil
		}},
		HostConfig: func() frontend.HostConfig {
			cfg := frontend.HostConfig{}
			cfg.Debrid.DirectToClient = directToClient
			return cfg
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*instance)
}

func directPlayGrantCall(t *testing.T, inst *instance, path, body, token, device, profile string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if device != "" {
		r.Header.Set("X-Silo-Device-Id", device)
	}
	if profile != "" {
		r.Header.Set("X-Profile-Id", profile)
	}
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	return w
}

func TestPlaybackCapabilitiesAdvertisesDirectPlayGrantsOnlyWhenConfigured(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7, IsOwner: true}
	call := func(sessions frontend.Sessions, directToClient bool) string {
		t.Helper()
		inst := mountDirectPlayGrantTest(t, viewer, sessions, nil, directToClient)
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
	svc := &directPlayTestSessions{available: true}
	on := call(svc, true)
	for _, want := range []string{`"ether_direct_delivery_only_v1"`, `"ether_direct_play_grants_v1"`, `"direct_play_grants":{"revision":1}`} {
		if !strings.Contains(on, want) {
			t.Fatalf("capability missing %s: %s", want, on)
		}
	}
	off := call(svc, false)
	for _, absent := range []string{`"ether_direct_delivery_only_v1"`, `"ether_direct_play_grants_v1"`, `"direct_play_grants"`} {
		if strings.Contains(off, absent) {
			t.Fatalf("capability advertised while direct delivery off (%s): %s", absent, off)
		}
	}
	unavailable := call(&directPlayTestSessions{available: false}, true)
	if strings.Contains(unavailable, `"ether_direct_play_grants_v1"`) || strings.Contains(unavailable, `"direct_play_grants"`) || !strings.Contains(unavailable, `"ether_direct_delivery_only_v1"`) {
		t.Fatalf("unavailable grant service capability: %s", unavailable)
	}
	legacy := call(testScopedMedia{frontendtest.Sessions{}}, true)
	if strings.Contains(legacy, `"ether_direct_play_grants_v1"`) || !strings.Contains(legacy, `"ether_direct_delivery_only_v1"`) {
		t.Fatalf("legacy host capability: %s", legacy)
	}
}

func TestDirectPlayGrantIssueShapeAndNoManagedSideEffects(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7, IsOwner: true}
	sideEffects := 0
	var gotReq frontend.DirectPlayGrantRequest
	svc := &directPlayTestSessions{
		available: true,
		directPlayBase: frontendtest.Sessions{
			PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
				sideEffects++
				return frontend.PlayPlan{}, nil
			},
			OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
				sideEffects++
				return frontend.Session{}, nil
			},
			StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
				sideEffects++
				return "", nil
			},
			StopFunc: func(context.Context, frontend.SessionAccess, string) error { sideEffects++; return nil },
			ReportFunc: func(context.Context, frontend.SessionAccess, string, frontend.Timeline) error {
				sideEffects++
				return nil
			},
		},
		issue: func(_ context.Context, req frontend.DirectPlayGrantRequest) (frontend.DirectPlayGrant, error) {
			gotReq = req
			return directPlayTestGrant(req.Selection, req.ItemID), nil
		},
	}
	inst := mountDirectPlayGrantTest(t, viewer, svc, nil, true)
	body := `{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"12345","selection":"auto"}`
	w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", body, "grant", "tv", "")
	if w.Code != http.StatusCreated {
		t.Fatalf("issue %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("issue headers: %v", w.Header())
	}
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"revision", "grant_id", "kind", "selection", "item_id", "edition_id", "representation_id", "byte_length", "strong_etag", "content_encoding", "media_url", "expires_at", "server_time", "renewal_handle"} {
		if _, ok := doc[field]; !ok {
			t.Fatalf("response missing %s: %s", field, w.Body.String())
		}
	}
	if doc["revision"] != float64(1) || doc["kind"] != "direct_original" || doc["selection"] != "auto" || doc["item_id"] != "12345" || doc["content_encoding"] != "identity" || doc["byte_length"] != float64(48219384721) || doc["strong_etag"] != `"a13fc921b7"` {
		t.Fatalf("grant fields: %s", w.Body.String())
	}
	if gotReq.Selection != "auto" || gotReq.Item != frontend.RatingKey(12345) || gotReq.ItemID != "12345" || gotReq.Device.ID != "tv" || gotReq.Protocol != "silo" || gotReq.Viewer.ID != 7 {
		t.Fatalf("service request: %+v", gotReq)
	}
	if sideEffects != 0 || svc.issues != 1 || svc.renews != 0 {
		t.Fatalf("managed side effects=%d issues=%d renews=%d", sideEffects, svc.issues, svc.renews)
	}
}

func TestDirectPlayGrantExplicitSelectionPassesResolvedOffer(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7, IsOwner: true}
	var gotReq frontend.DirectPlayGrantRequest
	svc := &directPlayTestSessions{available: true, issue: func(_ context.Context, req frontend.DirectPlayGrantRequest) (frontend.DirectPlayGrant, error) {
		gotReq = req
		return directPlayTestGrant(req.Selection, req.ItemID), nil
	}}
	offers := testSourceOffers{resolve: func(scope frontend.VersionScope, id string) (frontend.SourceOffer, error) {
		if id != "67890" || scope.Device.ID != "tv" || scope.Protocol != "silo" || scope.Viewer != viewer {
			t.Fatalf("offer scope/id: %+v %q", scope, id)
		}
		return frontend.SourceOffer{ID: id, Target: frontend.SourceOfferTarget{Item: 1000000000000001, VersionHandle: "handle", ListedRelease: "rel-b"}}, nil
	}}
	inst := mountDirectPlayGrantTest(t, viewer, svc, offers, true)
	body := `{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"1000000000000001","selection":"explicit","file_id":"67890"}`
	w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", body, "grant", "tv", "")
	if w.Code != http.StatusCreated {
		t.Fatalf("explicit issue %d %s", w.Code, w.Body.String())
	}
	if gotReq.Selection != "explicit" || gotReq.FileID != "67890" || gotReq.VersionHandle != "handle" || gotReq.ListedRelease != "rel-b" || gotReq.DetailSource != "" {
		t.Fatalf("explicit service request: %+v", gotReq)
	}
	for _, raw := range []string{
		`{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"1000000000000001","selection":"auto","file_id":"67890"}`,
		`{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"1000000000000001","selection":"explicit","file_id":"67890","edition_id":"ed","representation_id":"rep","byte_length":1,"strong_etag":"\"e\""}`,
		`{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"1000000000000001","selection":"explicit"}`,
	} {
		w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", raw, "grant", "tv", "")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"reason":"INVALID_SELECTION"`) {
			t.Fatalf("ambiguous selector: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestDirectPlayGrantAuthOwnerAndProfileEnforcement(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7, IsOwner: true}
	svc := &directPlayTestSessions{available: true, issue: func(_ context.Context, req frontend.DirectPlayGrantRequest) (frontend.DirectPlayGrant, error) {
		return directPlayTestGrant(req.Selection, req.ItemID), nil
	}}
	inst := mountDirectPlayGrantTest(t, viewer, svc, nil, true)
	body := `{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"12345","selection":"auto"}`
	if w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", body, "", "tv", ""); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"reason":"AUTH_REQUIRED"`) {
		t.Fatalf("missing auth: %d %s", w.Code, w.Body.String())
	}
	if w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", body, "wrong", "tv", ""); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"reason":"AUTH_REVOKED"`) {
		t.Fatalf("bad token: %d %s", w.Code, w.Body.String())
	}
	if w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", body, "grant", "tv", "999"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"reason":"SCOPE_MISMATCH"`) {
		t.Fatalf("profile mismatch: %d %s", w.Code, w.Body.String())
	}
	viewer.IsOwner = false
	if w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", body, "grant", "tv", ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"reason":"DIRECT_PLAY_FORBIDDEN"`) {
		t.Fatalf("non-owner: %d %s", w.Code, w.Body.String())
	}
	if svc.issues != 0 {
		t.Fatalf("service called on auth failure: %d", svc.issues)
	}
}

func TestDirectPlayGrantRejectsWeakETagAndNonIdentityEncoding(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7, IsOwner: true}
	svc := &directPlayTestSessions{available: true}
	inst := mountDirectPlayGrantTest(t, viewer, svc, nil, true)
	prefix := `{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"12345","selection":"explicit","edition_id":"ed_opaque","representation_id":"rep_opaque","byte_length":10,`
	for _, tc := range []struct {
		name, extra, reason string
		status              int
	}{
		{"weak etag", `"strong_etag":"W/\"abc\"","content_encoding":"identity"}`, "STRONG_ETAG_REQUIRED", 422},
		{"unquoted etag", `"strong_etag":"abc","content_encoding":"identity"}`, "STRONG_ETAG_REQUIRED", 422},
		{"missing etag", `"strong_etag":"","content_encoding":"identity"}`, "STRONG_ETAG_REQUIRED", 422},
		{"gzip encoding", `"strong_etag":"\"abc\"","content_encoding":"gzip"}`, "IDENTITY_ENCODING_REQUIRED", 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", prefix+tc.extra, "grant", "tv", "")
			if w.Code != tc.status || !strings.Contains(w.Body.String(), `"reason":"`+tc.reason+`"`) {
				t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body.String())
			}
			if w.Header().Get("Content-Type") != "application/problem+json" {
				t.Fatalf("problem content type: %v", w.Header())
			}
		})
	}
	if svc.issues != 0 {
		t.Fatalf("service called on invalid grant fields: %d", svc.issues)
	}
}

func TestDirectPlayGrantProblemsMapFrozenReasons(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7, IsOwner: true}
	cases := []struct {
		reason string
		status int
	}{
		{frontend.DirectPlayReasonEditionUnavailable, 409},
		{frontend.DirectPlayReasonEditionChanged, 409},
		{frontend.DirectPlayReasonRepresentationChanged, 409},
		{frontend.DirectPlayReasonGrantSuperseded, 409},
		{frontend.DirectPlayReasonGrantNotFound, 404},
		{frontend.DirectPlayReasonRenewalExpired, 410},
		{frontend.DirectPlayReasonGrantRevoked, 410},
		{frontend.DirectPlayReasonValidatorChanged, 412},
		{frontend.DirectPlayReasonLengthChanged, 412},
		{frontend.DirectPlayReasonOriginInvalidResponse, 502},
		{frontend.DirectPlayReasonProviderUnavailable, 503},
		{frontend.DirectPlayReasonResolutionTimeout, 504},
		{frontend.DirectPlayReasonRateLimited, 429},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			svc := &directPlayTestSessions{available: true, issue: func(context.Context, frontend.DirectPlayGrantRequest) (frontend.DirectPlayGrant, error) {
				return frontend.DirectPlayGrant{}, frontend.NewDirectPlayError(tc.reason)
			}}
			inst := mountDirectPlayGrantTest(t, viewer, svc, nil, true)
			body := `{"revision":1,"installation_id":"` + inst.installationID() + `","item_id":"12345","selection":"auto"}`
			w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", body, "grant", "tv", "")
			if w.Code != tc.status || !strings.Contains(w.Body.String(), `"reason":"`+tc.reason+`"`) || !strings.Contains(w.Body.String(), `"type":"/problems/direct_play/`+strings.ToLower(tc.reason)+`"`) {
				t.Fatalf("%s: %d %s", tc.reason, w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "http") {
				t.Fatalf("problem leaked details: %s", w.Body.String())
			}
		})
	}
	var gotRenew frontend.DirectPlayRenewRequest
	svc := &directPlayTestSessions{available: true, renew: func(_ context.Context, req frontend.DirectPlayRenewRequest) (frontend.DirectPlayGrant, error) {
		gotRenew = req
		g := directPlayTestGrant("auto", req.Pin.ItemID)
		g.GrantID = "g_next"
		g.RenewalHandle = "rh_next"
		return g, nil
	}}
	inst := mountDirectPlayGrantTest(t, viewer, svc, nil, true)
	renew := `{"revision":1,"installation_id":"` + inst.installationID() + `","grant_id":"g_opaque","renewal_handle":"rh_opaque","item_id":"12345","edition_id":"ed_opaque","representation_id":"rep_opaque","byte_length":48219384721,"strong_etag":"\"a13fc921b7\"","content_encoding":"identity"}`
	w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants/renew", renew, "grant", "tv", "")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("renew: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	if gotRenew.GrantID != "g_opaque" || gotRenew.RenewalHandle != "rh_opaque" || gotRenew.Pin.EditionID != "ed_opaque" || gotRenew.Pin.RepresentationID != "rep_opaque" || gotRenew.Pin.ByteLength != 48219384721 || gotRenew.Pin.StrongETag != `"a13fc921b7"` || gotRenew.Pin.ContentEncoding != "identity" || gotRenew.Item != 12345 {
		t.Fatalf("renew service request: %+v", gotRenew)
	}
	if w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", `{"revision":2,"installation_id":"`+inst.installationID()+`","item_id":"12345","selection":"auto"}`, "grant", "tv", ""); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"reason":"UNSUPPORTED_REVISION"`) {
		t.Fatalf("revision: %d %s", w.Code, w.Body.String())
	}
	if w := directPlayGrantCall(t, inst, "/api/v2/direct-play/grants", `{"revision":1,"installation_id":"other","item_id":"12345","selection":"auto"}`, "grant", "tv", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"reason":"INSTALLATION_CHANGED"`) {
		t.Fatalf("installation: %d %s", w.Code, w.Body.String())
	}
}
