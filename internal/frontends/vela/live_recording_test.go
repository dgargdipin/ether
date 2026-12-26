package vela

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/store"
)

type liveRecorderFake struct {
	frontend.LiveTV
	access    error
	scheduled []frontend.LiveRecording
	rules     []frontend.LiveRecordingRule
	cancelled []string
	from      time.Time
}

func (f *liveRecorderFake) VisibleTo(context.Context, *frontend.User) bool { return true }
func (f *liveRecorderFake) GuidePage(context.Context, *frontend.Viewer, frontend.LiveGuidePageQuery) (frontend.LiveGuidePage, error) {
	return frontend.LiveGuidePage{}, nil
}
func (f *liveRecorderFake) LiveRecordAccess(context.Context, *frontend.Viewer) error { return f.access }
func (f *liveRecorderFake) LiveRecordings(_ context.Context, _ *frontend.Viewer, from, _ time.Time) ([]frontend.LiveRecording, []frontend.LiveRecordingRule, error) {
	if f.access != nil {
		return nil, nil, f.access
	}
	f.from = from
	return f.scheduled, f.rules, nil
}
func (f *liveRecorderFake) RecordLiveProgramme(_ context.Context, _ *frontend.Viewer, id string) (frontend.LiveRecording, error) {
	if f.access != nil {
		return frontend.LiveRecording{}, f.access
	}
	switch id {
	case "gone":
		return frontend.LiveRecording{}, core.ErrNotFound
	case "ended":
		return frontend.LiveRecording{}, frontend.ErrLiveRecordingInvalid
	case "boom":
		return frontend.LiveRecording{}, errors.New("database locked")
	}
	rec := frontend.LiveRecording{ID: "job-1", ProgrammeID: id, ChannelID: "news", Title: "News at ten",
		Start: time.Date(2026, 12, 8, 22, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC), Status: "scheduled"}
	f.scheduled = append(f.scheduled, rec)
	return rec, nil
}
func (f *liveRecorderFake) RecordLiveSeries(_ context.Context, _ *frontend.Viewer, id string) (frontend.LiveRecordingRule, error) {
	if f.access != nil {
		return frontend.LiveRecordingRule{}, f.access
	}
	rule := frontend.LiveRecordingRule{ID: "rule-1", Title: "News at ten", ProgrammeID: id}
	f.rules = append(f.rules, rule)
	return rule, nil
}
func (f *liveRecorderFake) CreateLiveRecordingRule(ctx context.Context, v *frontend.Viewer, id string) (frontend.LiveRecordingRuleResult, error) {
	if id == "ended" {
		return frontend.LiveRecordingRuleResult{}, frontend.ErrLiveProgrammeEnded
	}
	rule, err := f.RecordLiveSeries(ctx, v, id)
	if err != nil {
		return frontend.LiveRecordingRuleResult{}, err
	}
	result := frontend.LiveRecordingRuleResult{Rule: rule}
	if id == "already-recorded" {
		result.Outcome = "already_recorded"
		return result, err
	}
	rec, err := f.RecordLiveProgramme(ctx, v, id)
	rec.RuleID, rec.Status = rule.ID, "conflict"
	result.Recording = &rec
	return result, err
}

func (f *liveRecorderFake) CancelLiveRecording(_ context.Context, _ *frontend.Viewer, id string) error {
	if f.access != nil {
		return f.access
	}
	if id == "elsewhere" {
		return frontend.ErrLiveRecordingElsewhere
	}
	f.cancelled = append(f.cancelled, id)
	return nil
}
func (f *liveRecorderFake) DeleteLiveRecordingRule(_ context.Context, _ *frontend.Viewer, id string) error {
	if f.access != nil {
		return f.access
	}
	if id != "rule-1" {
		return core.ErrNotFound
	}
	f.cancelled = append(f.cancelled, id)
	return nil
}

func TestLiveRecordingRoutes(t *testing.T) {
	seal, err := encryption(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	fake := &liveRecorderFake{}
	i := &instance{seal: seal, host: frontend.Host{Identity: identityFake{}, Experience: frontendtest.Experience{}, LiveTV: fake}}
	call := func(h http.HandlerFunc, method, target, id string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, target, nil)
		r.Header.Set("Authorization", "Bearer token")
		r.Header.Set("X-Vela-Device-Id", "device")
		if id != "" {
			r.SetPathValue("id", id)
		}
		if payload != nil {
			raw, _ := json.Marshal(payload)
			r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(raw)))
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	decode := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%d %s: %v", w.Code, w.Body.String(), err)
		}
		return out
	}

	feature, ok := i.liveRecordingFeature(httptest.NewRequest(http.MethodGet, "/", nil), &frontend.Viewer{ID: 1}, true)
	if !ok || feature["available"] != true || feature["series"] != true || feature["version"] != 2 || feature["rules"] != true || feature["bodylessDelete"] != true {
		t.Fatalf("feature for an allowed viewer = %v", feature)
	}

	w := call(i.recordLive, http.MethodPost, "/vela/v0/live/recordings", "", map[string]any{"idempotencyKey": "a", "programmeId": "news-1"})
	if w.Code != http.StatusOK {
		t.Fatalf("record: %d %s", w.Code, w.Body.String())
	}
	rec := decode(w)["recording"].(map[string]any)
	if rec["id"] != "job-1" || rec["programmeId"] != "news-1" || rec["status"] != "scheduled" || rec["start"] != "2026-12-08T22:00:00Z" || rec["ruleId"] != nil {
		t.Fatalf("recording wire = %v", rec)
	}
	w = call(i.recordLive, http.MethodPost, "/vela/v0/live/recordings", "", map[string]any{"idempotencyKey": "b", "programmeId": "news-1", "series": true})
	if rule := decode(w)["rule"].(map[string]any); w.Code != http.StatusOK || rule["id"] != "rule-1" || rule["name"] != "News at ten" {
		t.Fatalf("series: %d %v", w.Code, rule)
	}
	if w := call(i.recordLive, http.MethodPost, "/vela/v0/live/recordings", "", map[string]any{"idempotencyKey": "c", "programmeId": "gone"}); w.Code != http.StatusNotFound {
		t.Fatalf("unknown programme: %d", w.Code)
	}
	if w := call(i.recordLive, http.MethodPost, "/vela/v0/live/recordings", "", map[string]any{"idempotencyKey": "c2", "programmeId": "ended"}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid programme: %d %s", w.Code, w.Body.String())
	}
	if w := call(i.recordLive, http.MethodPost, "/vela/v0/live/recordings", "", map[string]any{"idempotencyKey": "c3", "programmeId": "boom"}); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("internal error should not map to 400: %d %s", w.Code, w.Body.String())
	}
	if w := call(i.recordLive, http.MethodPost, "/vela/v0/live/recordings", "", map[string]any{"idempotencyKey": "d"}); w.Code != http.StatusBadRequest {
		t.Fatalf("missing programme: %d", w.Code)
	}

	w = call(i.liveRecordings, http.MethodGet, "/vela/v0/live/recordings?from=2026-12-08T20:00:00Z&until=2026-12-09T02:00:00Z", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	list := decode(w)
	if len(list["items"].([]any)) != 1 || len(list["rules"].([]any)) != 1 || !fake.from.Equal(time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)) {
		t.Fatalf("list = %v", list)
	}
	if w := call(i.liveRecordings, http.MethodGet, "/vela/v0/live/recordings?from=2026-12-01T00:00:00Z&until=2026-12-09T00:00:00Z", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("an eight-day window: %d", w.Code)
	}

	if w := call(i.cancelLiveRecording, http.MethodDelete, "/vela/v0/live/recordings/job-1", "job-1", map[string]any{"idempotencyKey": "e"}); w.Code != http.StatusOK || decode(w)["accepted"] != true {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	if w := call(i.cancelLiveRecording, http.MethodDelete, "/vela/v0/live/recordings/elsewhere", "elsewhere", map[string]any{"idempotencyKey": "f"}); w.Code != http.StatusConflict {
		t.Fatalf("running on another node: %d", w.Code)
	}
	if w := call(i.deleteLiveRecordingRule, http.MethodDelete, "/vela/v0/live/recording-rules/rule-1", "rule-1", map[string]any{"idempotencyKey": "g"}); w.Code != http.StatusOK {
		t.Fatalf("delete rule: %d", w.Code)
	}
	if w := call(i.deleteLiveRecordingRule, http.MethodDelete, "/vela/v0/live/recording-rules/other", "other", map[string]any{"idempotencyKey": "h"}); w.Code != http.StatusNotFound {
		t.Fatalf("another viewer's rule: %d", w.Code)
	}

	// A viewer the owner has not allowed: the feature says why, every route refuses.
	fake.access = frontend.ErrLiveRecordingNotAllowed
	feature, _ = i.liveRecordingFeature(httptest.NewRequest(http.MethodGet, "/", nil), &frontend.Viewer{ID: 1}, true)
	if feature["available"] != false || feature["reason"] != "not_allowed" {
		t.Fatalf("feature for a viewer without permission = %v", feature)
	}
	if w := call(i.recordLive, http.MethodPost, "/vela/v0/live/recordings", "", map[string]any{"idempotencyKey": "i", "programmeId": "news-1"}); w.Code != http.StatusForbidden {
		t.Fatalf("record without permission: %d", w.Code)
	}
	if w := call(i.liveRecordings, http.MethodGet, "/vela/v0/live/recordings?from=2026-12-08T20:00:00Z&until=2026-12-09T02:00:00Z", "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("list without permission: %d", w.Code)
	}
	fake.access = frontend.ErrLiveRecordingOff
	if feature, _ = i.liveRecordingFeature(httptest.NewRequest(http.MethodGet, "/", nil), &frontend.Viewer{ID: 1}, true); feature["reason"] != "dvr_off" {
		t.Fatalf("feature with no recorder = %v", feature)
	}
}

func TestLiveRecordingReplayRefusedAfterRevocation(t *testing.T) {
	db := store.OpenTest(t)
	cfg := config.Config{Frontends: map[string]config.Frontend{}}
	fake := &liveRecorderFake{}
	id := scopedTestIdentity{Identity: frontendtest.Identity{
		ResolveDeviceFunc: func(_ context.Context, cred string, _ frontend.Device) (*frontend.Viewer, time.Time, error) {
			if cred == "tok-viewer" {
				return &frontend.Viewer{ID: 2, Username: "alice"}, time.Now().Add(time.Hour), nil
			}
			return nil, time.Time{}, frontend.ErrUnauthorized
		},
	}}
	fe := Frontend{DB: db, ReplayKey: make([]byte, 32)}
	mounted, err := fe.Mount(t.Context(), frontend.Host{
		Identity:   id,
		Experience: frontendtest.Experience{},
		Sessions:   frontendtest.Sessions{},
		LiveTV:     fake,
		HostConfig: func() config.Config { return cfg },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	h := mounted.Handler()

	send := func(method, target, body string, headerKey ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if len(headerKey) > 0 {
			req.Header.Set("Idempotency-Key", headerKey[0])
		}
		req.Header.Set("Authorization", "Bearer tok-viewer")
		req.Header.Set("X-Vela-Device-Id", "dev-alice")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Execute all three recording mutations while permission is granted.
	const (
		postBody = `{"idempotencyKey":"rec-1","programmeId":"news-1"}`
		delJob   = `{"idempotencyKey":"cancel-1"}`
		delRule  = `{"idempotencyKey":"del-rule-1"}`
	)
	if w := send(http.MethodPost, "/vela/v0/live/recordings", postBody); w.Code != http.StatusOK {
		t.Fatalf("initial record: %d %s", w.Code, w.Body.String())
	}
	if w := send(http.MethodDelete, "/vela/v0/live/recordings/job-1", delJob); w.Code != http.StatusOK {
		t.Fatalf("initial cancel: %d %s", w.Code, w.Body.String())
	}
	if w := send(http.MethodDelete, "/vela/v0/live/recording-rules/rule-1", delRule); w.Code != http.StatusOK {
		t.Fatalf("initial delete rule: %d %s", w.Code, w.Body.String())
	}

	const rulesPath = "/vela/v0/live/recording-rules"
	const ruleBody = `{"idempotencyKey":"rule-1","programmeId":"news-1"}`
	first := send(http.MethodPost, rulesPath, ruleBody)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"ruleId":"rule-1"`) ||
		!strings.Contains(first.Body.String(), `"status":"conflict"`) {
		t.Fatalf("create rule with selected airing: %d %s", first.Code, first.Body.String())
	}
	if replay := send(http.MethodPost, rulesPath, ruleBody); replay.Code != first.Code ||
		replay.Body.String() != first.Body.String() || len(fake.rules) != 1 {
		t.Fatalf("create rule replay: %d %s (rules: %d)", replay.Code, replay.Body.String(), len(fake.rules))
	}
	if omitted := send(http.MethodPost, rulesPath, `{"idempotencyKey":"rule-2","programmeId":"already-recorded"}`); omitted.Code != http.StatusOK ||
		!strings.Contains(omitted.Body.String(), `"outcome":"already_recorded"`) || strings.Contains(omitted.Body.String(), `"recording"`) {
		t.Fatalf("create rule with omitted airing: %d %s", omitted.Code, omitted.Body.String())
	}
	if ended := send(http.MethodPost, rulesPath, `{"idempotencyKey":"rule-3","programmeId":"ended"}`); ended.Code != http.StatusBadRequest ||
		!strings.Contains(ended.Body.String(), `"programme_ended"`) {
		t.Fatalf("ended programme: %d %s", ended.Code, ended.Body.String())
	}
	deletePaths := []string{"/vela/v0/live/recordings/job-1", rulesPath + "/rule-1"}
	for _, path := range deletePaths {
		calls := len(fake.cancelled)
		for range 2 {
			w := send(http.MethodDelete, path, "", "bodyless-1")
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accepted":true`) {
				t.Fatalf("bodyless delete %s: %d %s", path, w.Code, w.Body.String())
			}
		}
		if len(fake.cancelled) != calls+1 {
			t.Fatalf("bodyless delete %s dispatched %d times", path, len(fake.cancelled)-calls)
		}
	}

	// Revoke Can record: replaying the exact same idempotency keys must be refused with 403.
	fake.access = frontend.ErrLiveRecordingNotAllowed
	for _, path := range deletePaths {
		if w := send(http.MethodDelete, path, "", "bodyless-1"); w.Code != http.StatusForbidden {
			t.Errorf("replay bodyless delete %s after revocation: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct{ method, target, body string }{
		{http.MethodPost, "/vela/v0/live/recordings", postBody},
		{http.MethodPost, rulesPath, ruleBody},
		{http.MethodDelete, "/vela/v0/live/recordings/job-1", delJob},
		{http.MethodDelete, "/vela/v0/live/recording-rules/rule-1", delRule},
	} {
		if w := send(tc.method, tc.target, tc.body); w.Code != http.StatusForbidden {
			t.Errorf("replay %s %s after revocation = %d %s, want 403", tc.method, tc.target, w.Code, w.Body.String())
		}
	}
}
