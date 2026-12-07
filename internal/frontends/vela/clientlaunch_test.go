package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type launchTestHost struct {
	calls    int
	origin   clientnet.RequestOrigin
	parent   string
	intent   frontend.ClientLaunchIntent
	problem  bool
	retry    *frontend.ClientLaunchRetry
	deviceID string
}

func (s *launchTestHost) Scoped(path string) bool { return strings.HasPrefix(path, "/vela/v0/launch/") }
func (s *launchTestHost) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}
func (s *launchTestHost) Launch(_ context.Context, _ *frontend.Viewer, _ frontend.RatingKey, titleID string, origin clientnet.RequestOrigin, request frontend.ClientLaunchRequest) (json.RawMessage, int, string, string) {
	s.calls++
	s.origin = origin
	s.parent = request.ParentOrigin
	s.intent = request.Intent
	s.retry, s.deviceID = request.Retry, request.DeviceID
	if s.problem {
		return nil, 409, "setup_required", "Add the required file."
	}
	result, _ := json.Marshal(map[string]string{"titleId": titleID})
	return result, 200, "", ""
}

func TestClientLaunchUsesTitleAuthAndPreservesProxyPrefix(t *testing.T) {
	titleKey := core.PluginKey(1)
	backend := &launchTestHost{}
	inst, err := (Frontend{ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
		Identity: identityFake{},
		Sessions: frontendtest.Sessions{},
		Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != titleKey {
				return frontend.ItemDetail{}, core.ErrNotFound
			}
			return frontend.ItemDetail{Title: core.Title{Key: titleKey}}, nil
		}},
		ClientLaunch: backend,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	request := func(auth, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://internal/vela/v0/titles/"+ids.RatingKeyGUID(titleKey)+"/launch", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-Host", "ether.example")
		r.Header.Set("X-Forwarded-Prefix", "/prefix")
		r.Header.Set("Authorization", auth)
		r.Header.Set("X-Vela-Device-Id", "dev1")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request("", "https://vela.example", `{}`); w.Code != 401 || backend.calls != 0 {
		t.Fatalf("anonymous launch: %d", w.Code)
	}
	if w := request("Bearer tok", "https://vela.example", `{"parentOrigin":"https://wrong.example"}`); w.Code != 400 || backend.calls != 0 {
		t.Fatalf("invalid parent: %d", w.Code)
	}
	w := request("Bearer tok", "https://vela.example", `{"parentOrigin":"https://vela.example"}`)
	if w.Code != 200 || backend.calls != 1 || backend.intent != frontend.LaunchPlay || backend.parent != "https://vela.example" || backend.origin.BaseURL("") != "https://ether.example/prefix" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("launch response: HTTP %d, origin %+v, parent %s", w.Code, backend.origin, backend.parent)
	}
	if w := request("Bearer tok", "vela-app://app", `{"parentOrigin":"vela-app://app"}`); w.Code != http.StatusOK || backend.parent != "vela-app://app" {
		t.Fatalf("desktop did not launch: HTTP %d", w.Code)
	}
	if w := request("Bearer tok", "vela-app://elsewhere", `{"parentOrigin":"vela-app://elsewhere"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected custom frame parent accepted: HTTP %d", w.Code)
	}
	if w := request("Bearer tok", "https://vela.example", `{"intent":"prefetch"}`); w.Code != http.StatusOK || backend.intent != frontend.LaunchPrefetch {
		t.Fatalf("prefetch intent: HTTP %d, %q", w.Code, backend.intent)
	}
	calls := backend.calls
	if w := request("Bearer tok", "https://vela.example", `{"intent":"unknown"}`); w.Code != http.StatusBadRequest || backend.calls != calls {
		t.Fatalf("unknown intent: HTTP %d", w.Code)
	}
	if w := request("Bearer tok", "https://vela.example", `{"intent":"prefetch","retry":{"ticket":"previous","reason":"source_download_timeout"}}`); w.Code != http.StatusBadRequest || backend.calls != calls {
		t.Fatalf("prefetch retry: HTTP %d", w.Code)
	}
	w = request("Bearer tok", "https://vela.example", `{"intent":"play","deviceId":"spoofed","retry":{"ticket":"previous","reason":"source_download_timeout"}}`)
	if w.Code != http.StatusOK || backend.retry == nil || backend.retry.Ticket != "previous" || backend.deviceID != "dev1" {
		t.Fatalf("retry or authenticated device was lost: HTTP %d, retry=%+v device=%q", w.Code, backend.retry, backend.deviceID)
	}
	backend.problem = true
	w = request("Bearer tok", "https://vela.example", `{"parentOrigin":"https://vela.example"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"message":"Add the required file."`) || !strings.Contains(w.Body.String(), `"code":"setup_required"`) {
		t.Fatalf("launch problem: HTTP %d, %s", w.Code, w.Body.String())
	}

}

type launchResumeTestHost struct{ launchTestHost }

func (*launchResumeTestHost) RecentResumeTitles(context.Context, *frontend.Viewer, frontend.Device, int) []frontend.Title {
	return []frontend.Title{{Key: core.MovieKey(2), Title: "Saved game", Type: core.TypeMovie}}
}

func (*launchResumeTestHost) ResumeDetails(context.Context, *frontend.Viewer, frontend.RatingKey) (frontend.ClientResume, bool) {
	return frontend.ClientResume{}, false
}

func (*launchResumeTestHost) ResumeRevision() uint64 { return 1 }

type launchHomePages struct{ frontend.ProfileRowPages }

func (launchHomePages) ViewerHomeLayoutStamp() string { return "saved" }

func TestClientResumeKeepsDesignerHomeMembership(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	i := &instance{host: frontend.Host{
		ClientLaunch: &launchResumeTestHost{},
		Experience: frontendtest.Experience{
			RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
				return []frontend.Row{
					{ID: "home.continue", Title: "Continue Watching", Purpose: frontend.RowContinue, Items: []frontend.Title{{Key: core.MovieKey(1), Title: "Movie", Type: core.TypeMovie}}},
					{ID: "home.trending", Title: "Trending Today", Items: []frontend.Title{{Key: core.MovieKey(3), Title: "Trending movie", Type: core.TypeMovie}}},
				}, nil
			},
			UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
				return nil, nil
			},
		},
	}}
	check := func(want []string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/vela/v0/rows", nil)
		rows, _, err := i.homeVisit(req, viewer, "", false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range rows {
			got = append(got, row["name"].(string))
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Home rows = %v, want %v", got, want)
		}
	}
	check([]string{"Continue Watching", "Continue playing", "Trending Today"})
	i.host.ProfileRowPages = launchHomePages{}
	check([]string{"Continue Watching", "Trending Today"})
}
