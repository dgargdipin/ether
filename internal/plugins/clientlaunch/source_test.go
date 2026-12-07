package clientlaunch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScopedLaunchPrefetchOnlyBlocksContentBytes(t *testing.T) {
	opens := 0
	s := &Service{
		Check: func(context.Context, int64, string) (Access, error) { return Access{LibraryKey: "sample"}, nil },
		Open: func(context.Context, Access, Plan, string) (Resource, error) {
			opens++
			return Resource{}, &ResourceProblem{Status: 507, Code: "source_too_large", Message: "File exceeds the media cache budget."}
		},
	}
	route := "payload.bin"
	plan := Plan{
		Descriptor: json.RawMessage(`{}`), Script: "entry.mjs", PrefetchOnly: true, CacheOnly: true,
		Resources: map[string]BlobSpec{route: {PlayRequired: true}},
	}
	response := issueTestLaunch(t, s, 1, "fixture", plan)
	if !response.PrefetchOnly {
		t.Fatal("missing prefetchOnly")
	}
	content := func(method string, reply launchResponse) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, strings.TrimSuffix(reply.PlayerURL, "player/")+route, nil)
		req.Header.Set("Origin", "null")
		s.ServeHTTP(w, req)
		return w
	}
	w := content(http.MethodGet, response)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "play_required") || opens != 0 {
		t.Fatalf("prefetch attempted source bytes: status %d, opens %d, body %s", w.Code, opens, w.Body)
	}
	plan.PrefetchOnly, plan.CacheOnly = false, false
	plan.Resources[route] = BlobSpec{Release: &ReleaseSpec{NZBRef: "opaque", File: "single.bin", MaxBytes: 5}}
	play := issueTestLaunch(t, s, 1, "fixture", plan)
	if play.PrefetchOnly || play.PlayerURL == response.PlayerURL {
		t.Fatal("Play reused an incomplete prefetch ticket")
	}
	if head := content(http.MethodHead, play); head.Code != http.StatusNoContent || opens != 0 {
		t.Fatalf("HEAD opened a source: %d, %d", head.Code, opens)
	}
	w = content(http.MethodGet, play)
	if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "source_too_large") || opens != 1 {
		t.Fatalf("wrong source error: %d, %d, %s", w.Code, opens, w.Body)
	}
}
