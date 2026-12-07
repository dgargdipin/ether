package clientlaunch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLaunchRetryRequiresScopedPreparingAndMatchesDevice(t *testing.T) {
	const base = "https://ether.example"
	now := time.Now()
	s := Service{
		Now:   func() time.Time { return now },
		Check: func(context.Context, int64, string) (Access, error) { return Access{}, nil },
		Open: func(context.Context, Access, Plan, string) (Resource, error) {
			return Resource{}, &ResourceProblem{Status: http.StatusServiceUnavailable, Code: SourceQueued}
		},
	}
	plan := Plan{
		Script: "entry.mjs", Descriptor: json.RawMessage(`{}`),
		Resources: map[string]BlobSpec{"payload": {Release: &ReleaseSpec{
			TorrentRef: "opaque", File: "payload.bin", MaxBytes: 64, CandidateRef: "candidate-1",
		}}},
	}
	issue := func(device string) launchResponse {
		t.Helper()
		raw, err := s.Issue(8, "item", "title", plan, base, base, "", device)
		if err != nil {
			t.Fatal(err)
		}
		var reply launchResponse
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	first := issue("device-a")
	second := issue("device-b")
	if first.PlayerURL == second.PlayerURL {
		t.Fatal("devices shared one retry ticket")
	}
	token := strings.TrimSuffix(strings.TrimPrefix(first.PlayerURL, base+Prefix), "/player/")
	try := func(viewer int64, device, item, title string) (PreviousAttempt, func(bool), bool) {
		return s.BeginRetry(viewer, device, item, title, token, DownloadTimeout)
	}
	if _, _, ok := try(8, "device-a", "item", "title"); ok {
		t.Fatal("unattempted ticket may not be retried")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, base+Prefix+token+"/payload", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("scoped status %d", w.Code)
	}
	for _, scope := range []struct {
		viewer              int64
		device, item, title string
	}{{9, "device-a", "item", "title"}, {8, "device-b", "item", "title"}, {8, "device-a", "item", "other"}} {
		if _, _, ok := try(scope.viewer, scope.device, scope.item, scope.title); ok {
			t.Fatalf("mismatched retry scope accepted: %+v", scope)
		}
	}
	previous, finish, ok := try(8, "device-a", "item", "title")
	if !ok || previous.CandidateRef != "candidate-1" || previous.Reason != DownloadTimeout {
		t.Fatalf("retry result: %+v accepted=%t", previous, ok)
	}
	if _, _, ok := try(8, "device-a", "item", "title"); ok {
		t.Fatal("parallel retry accepted")
	}
	finish(false) // a preparing launch POST may be polled
	_, finish, ok = try(8, "device-a", "item", "title")
	if !ok {
		t.Fatal("pending retry could not be polled")
	}
	finish(true)
	if _, _, ok := try(8, "device-a", "item", "title"); ok {
		t.Fatal("terminal retry was accepted again")
	}
	token = strings.TrimSuffix(strings.TrimPrefix(second.PlayerURL, base+Prefix), "/player/")
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, base+Prefix+token+"/payload", nil))
	now = now.Add(lifetime + time.Second)
	if _, _, ok := try(8, "device-b", "item", "title"); ok {
		t.Fatal("expired retry accepted")
	}
}
