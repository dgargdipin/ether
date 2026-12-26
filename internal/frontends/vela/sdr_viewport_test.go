package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestVelaAdvertisesSDRViewport(t *testing.T) {
	movie := frontend.MovieKey(603)
	handler := mountVersionsVela(t, movie, &versionsEditionsFake{}, &versionsHandlesFake{item: movie}, &versionsSessionsFake{})
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/vela/v0/capabilities", ""},
		{http.MethodPost, "/vela/v0/negotiate", `{"idempotencyKey":"viewport-negotiate","client":{"protocolVersions":[0],"device":{"id":"dev-1","appVersion":"0.2.0"}}}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, velaReq(tc.method, tc.path, tc.body))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			type capabilities struct {
				Features map[string]json.RawMessage `json:"features"`
			}
			var doc struct {
				capabilities
				Negotiated capabilities `json:"capabilities"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			caps := doc.capabilities
			if tc.method == http.MethodPost {
				caps = doc.Negotiated
			}
			if feature := caps.Features["sdrViewport"]; string(feature) != `{"available":true}` {
				t.Fatalf("sdrViewport = %s, want {\"available\":true}", feature)
			}
		})
	}
}

func TestPlaybackSDRViewportFollowsResolvedVersion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		remembered bool
		wantHeight int
	}{
		{name: "auto without a choice", wantHeight: 1080},
		{name: "active remembered choice", remembered: true, wantHeight: 2160},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDVHarness()
			w, _ := h.post("/playback", object{
				"titleId":         ids.RatingKeyGUID(core.MovieKey(1)),
				"positionSeconds": 0,
				"client":          dvClient([]string{}, nil),
				"sdrViewport":     object{"maxWidth": 1920, "maxHeight": 1080},
			})
			if w.Code != http.StatusOK || len(h.plans) != 1 {
				t.Fatalf("playback status = %d, plans = %d, body = %s", w.Code, len(h.plans), w.Body.String())
			}
			release := core.Release{ID: "usenet:dv", RememberedVersion: tc.remembered}
			plan := brokerPlanForRelease(t, h.plans[0], dvSource("5"), release)
			if d := plan.Decision; !d.ToneMap || d.MaxHeight != tc.wantHeight {
				t.Fatalf("expected SDR tone mapping at %dp, got %+v", tc.wantHeight, d)
			}
		})
	}
}

type resumeViewportPlayback struct {
	dvBrokerPlayback
	choiceViewer  int64
	choiceTitle   core.RatingKey
	choiceRelease string
	reuse         bool
}

func (p resumeViewportPlayback) RememberedVersionMatches(_ context.Context, userID int64, title *core.Title, release core.Release) bool {
	return userID == p.choiceViewer && title.Key == p.choiceTitle && release.ID == p.choiceRelease
}

func (p resumeViewportPlayback) SessionForSurface(_ string, userID int64, clientID string, key core.RatingKey, _ string, _ bool) (*core.PlaySession, bool) {
	if p.reuse {
		return p.SessionFor(userID, clientID, key)
	}
	return nil, false
}

func (p resumeViewportPlayback) PrepareSurface(ctx context.Context, viewer *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if ps, ok := p.SessionForSurface(string(caps.Protocol), viewer.ID, caps.ClientID, key, release, exact); ok {
		return ps, nil
	}
	return p.dvBrokerPlayback.PrepareSurface(ctx, viewer, key, caps, release, exact)
}

func TestPlaybackResumeSDRViewportAfterExplicitPick(t *testing.T) {
	const playedRelease = "usenet:hdr10"
	movie := core.MovieKey(1)
	for _, tc := range []struct {
		name       string
		choice     string
		reuse      bool
		wantHeight int
	}{
		{name: "reopened remembered release", choice: playedRelease, wantHeight: 2160},
		{name: "reused explicit source", choice: playedRelease, reuse: true, wantHeight: 2160},
		{name: "last played without a choice", wantHeight: 1080},
		{name: "different remembered release", choice: "usenet:other", wantHeight: 1080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDVHarness()
			w, _ := h.post("/playback", object{
				"titleId":         ids.RatingKeyGUID(movie),
				"positionSeconds": 120,
				"client":          dvClient([]string{}, nil),
				"sdrViewport":     object{"maxWidth": 1920, "maxHeight": 1080},
			})
			if w.Code != http.StatusOK || len(h.plans) != 1 {
				t.Fatalf("resume status = %d, plans = %d, body = %s", w.Code, len(h.plans), w.Body.String())
			}

			// The saved choice comes from an explicit pick. The reopened
			// source record and the original session both lack its marker.
			req := h.plans[0]
			if req.Version != "" || req.Intent.Position != 120*time.Second {
				t.Fatalf("expected plain Resume, got version %q at %v", req.Version, req.Intent.Position)
			}
			info := dvSource("8.1")
			info.Streams[0] = core.StreamInfo{Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084"}
			playback := resumeViewportPlayback{
				dvBrokerPlayback: dvBrokerPlayback{
					mvBrokerPlaybackFake: &mvBrokerPlaybackFake{},
					info:                 info,
					release:              core.Release{ID: playedRelease},
				},
				choiceViewer:  req.Viewer.ID,
				choiceTitle:   movie,
				choiceRelease: tc.choice,
				reuse:         tc.reuse,
			}
			if tc.reuse {
				if _, err := playback.Prepare(t.Context(), req.Viewer, movie, req.Caps); err != nil {
					t.Fatal(err)
				}
			}
			plan := brokerPlanWithPlayback(t, req, playback)
			if d := plan.Decision; !d.ToneMap || d.MaxHeight != tc.wantHeight {
				t.Fatalf("expected SDR tone mapping at %dp, got %+v", tc.wantHeight, d)
			}
		})
	}
}

func TestPlaybackSDRViewportDeclaration(t *testing.T) {
	movie := frontend.MovieKey(603)
	for _, tc := range []struct {
		name, hdr, viewport   string
		wantWidth, wantHeight int
	}{
		{"omitted", "", "", 0, 0},
		{"SDR", `,"hdr":[]`, `,"sdrViewport":{"maxWidth":1920,"maxHeight":1080}`, 1920, 1080},
		{"HDR10", `,"hdr":["hdr10"]`, `,"sdrViewport":{"maxWidth":1920,"maxHeight":1080}`, 0, 0},
		{"HLG", `,"hdr":["hlg"]`, `,"sdrViewport":{"maxWidth":1920,"maxHeight":1080}`, 0, 0},
		{"Dolby Vision", `,"hdr":["dv"]`, `,"sdrViewport":{"maxWidth":1920,"maxHeight":1080}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := &versionsSessionsFake{}
			handler := mountVersionsVela(t, movie, &versionsEditionsFake{}, &versionsHandlesFake{item: movie}, sessions)
			called := false
			sessions.planFunc = func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
				called = true
				opts := req.Intent.Options
				if opts.SDRViewportMaxWidth != tc.wantWidth || opts.SDRViewportMaxHeight != tc.wantHeight {
					t.Errorf("viewport options = %dx%d, want %dx%d", opts.SDRViewportMaxWidth, opts.SDRViewportMaxHeight, tc.wantWidth, tc.wantHeight)
				}
				if opts.MaxWidth != 3840 || opts.MaxHeight != 2160 {
					t.Errorf("ordinary size limits changed: %+v", opts)
				}
				return retryPlayPlan(), nil
			}
			body := `{"idempotencyKey":"viewport","titleId":"` + ids.RatingKeyGUID(movie) +
				`","positionSeconds":0,"client":{"device":{"id":"dev-1"},"maxWidth":3840,"maxHeight":2160` + tc.hdr + `}` + tc.viewport + `}`
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, velaReq(http.MethodPost, "/vela/v0/playback", body))
			if !called || w.Code != http.StatusOK {
				t.Fatalf("playback did not reach the plan successfully: status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}
